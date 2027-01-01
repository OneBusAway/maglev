package gtfs

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
)

type importMetadataRecorder struct {
	count int
}

func (r *importMetadataRecorder) RecordDBQuery(queryName, _ string, _ error) {
	if queryName == "GetImportMetadata" {
		r.count++
	}
}

func newRecordingMetadataManager(t *testing.T) (*Manager, *importMetadataRecorder) {
	t.Helper()
	recorder := &importMetadataRecorder{}
	client, err := gtfsdb.NewClient(gtfsdb.Config{
		DBPath:               ":memory:",
		Env:                  appconf.Test,
		QueryMetricsRecorder: recorder,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return &Manager{GtfsDB: client}, recorder
}

func seedImportMetadata(t *testing.T, manager *Manager, hash string, importedAt, expiresAt time.Time) {
	t.Helper()
	_, err := manager.GtfsDB.DB.Exec(
		`INSERT OR REPLACE INTO import_metadata (id, file_hash, import_time, file_source, feed_expires_at)
		 VALUES (1, ?, ?, 'test', ?)`,
		hash, importedAt.UnixNano(), expiresAt.Unix(),
	)
	require.NoError(t, err)
}

func TestWithImportMetadataReusesSnapshotWithinRequest(t *testing.T) {
	manager, recorder := newRecordingMetadataManager(t)
	importedAt := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	expiresAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	seedImportMetadata(t, manager, "abc123", importedAt, expiresAt)

	ctx := manager.WithImportMetadata(context.Background())

	metadata, err := manager.ImportMetadata(ctx)
	require.NoError(t, err)
	assert.Equal(t, "abc123", metadata.FileHash)
	assert.Equal(t, `W/"abc123"`, manager.GetSystemETag(ctx))
	assert.Equal(t, expiresAt, manager.FeedExpiresAt(ctx))
	assert.Equal(t, importedAt, manager.GetStaticLastUpdated(ctx))
	assert.Equal(t, 1, recorder.count, "the request snapshot must be reused by every metadata accessor")
}

func TestWithImportMetadataIsRequestScoped(t *testing.T) {
	manager, recorder := newRecordingMetadataManager(t)
	importedAt := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	expiresAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	seedImportMetadata(t, manager, "oldhash", importedAt, expiresAt)

	firstCtx := manager.WithImportMetadata(context.Background())
	assert.Equal(t, `W/"oldhash"`, manager.GetSystemETag(firstCtx))

	// An independent loader publishes a new feed; the old request keeps its
	// snapshot, while the next request reads the new row from the database.
	nextImport := importedAt.Add(time.Hour)
	nextExpiry := expiresAt.Add(24 * time.Hour)
	seedImportMetadata(t, manager, "newhash", nextImport, nextExpiry)

	assert.Equal(t, `W/"oldhash"`, manager.GetSystemETag(firstCtx))
	assert.Equal(t, expiresAt, manager.FeedExpiresAt(firstCtx))

	secondCtx := manager.WithImportMetadata(context.Background())
	assert.Equal(t, `W/"newhash"`, manager.GetSystemETag(secondCtx))
	assert.Equal(t, nextExpiry, manager.FeedExpiresAt(secondCtx))
	assert.Equal(t, nextImport, manager.GetStaticLastUpdated(secondCtx))

	// Calls outside a prepared request still read directly from the database,
	// so no process-wide cache can serve stale metadata.
	assert.Equal(t, `W/"newhash"`, manager.GetSystemETag(context.Background()))
	assert.Equal(t, 3, recorder.count)
}
