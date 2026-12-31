package gtfsdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

// closeAtCleanup closes this client even if the caller's variable is reassigned,
// as when a test reopens the database.
func closeAtCleanup(t *testing.T, client *Client) {
	t.Helper()
	t.Cleanup(func() { _ = client.Close() })
}

func TestBackfillStopDirections(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-stop-directions.db")

	client, err := NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	require.NoError(t, err)
	closeAtCleanup(t, client)

	// Imports before stops.txt directions were translated stored them as
	// written, and the precomputer left a value it couldn't replace.
	_, err = client.DB.ExecContext(ctx, `
		INSERT INTO stops (id, direction, lat, lon) VALUES
			('raw-text', 'North', 47.6, -122.3),
			('raw-text-too', 'North', 47.6, -122.3),
			('raw-degrees', '270', 47.6, -122.3),
			('untranslatable', 'Inbound', 47.6, -122.3),
			('compass', 'SE', 47.6, -122.3),
			('unknown', NULL, 47.6, -122.3)
	`)
	require.NoError(t, err)
	require.NoError(t, client.Close())

	// Reopen through NewClient: an unchanged feed skips the import, so only the
	// startup backfill rewrites these rows.
	client, err = NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	require.NoError(t, err)
	closeAtCleanup(t, client)

	want := map[string]sql.NullString{
		"raw-text":       {String: "N", Valid: true},
		"raw-text-too":   {String: "N", Valid: true},
		"raw-degrees":    {String: "W", Valid: true},
		"untranslatable": {},
		"compass":        {String: "SE", Valid: true},
		"unknown":        {},
	}
	for id, expected := range want {
		var direction sql.NullString
		require.NoError(t, client.DB.QueryRowContext(ctx,
			"SELECT direction FROM stops WHERE id = ?", id).Scan(&direction))
		assert.Equal(t, expected, direction, "stop %s", id)
	}
}

func TestBackfillStopDirections_ErrorsWhenBackfillFails(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rejected-stop-direction-backfill.db")

	client, err := NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	require.NoError(t, err)
	closeAtCleanup(t, client)

	_, err = client.DB.ExecContext(ctx, `
		INSERT INTO stops (id, direction, lat, lon) VALUES ('raw-text', 'North', 47.6, -122.3);
		CREATE TRIGGER reject_stop_direction_backfill
		BEFORE UPDATE OF direction ON stops
		BEGIN
			SELECT RAISE(ABORT, 'reject stop direction backfill');
		END;
	`)
	require.NoError(t, err)
	require.NoError(t, client.Close())

	client, err = NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	assert.Nil(t, client, "client should be nil when the startup backfill fails")
	assert.ErrorContains(t, err, "unable to backfill stop directions")
}
