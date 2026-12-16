package restapi

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
)

type blockTripReloadDB struct {
	gtfsdb.DBTX
}

func (db blockTripReloadDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "-- name: GetActiveServiceIDsForDate ") {
		// Simulate a feed commit after the old path read the target's block.
		if _, err := db.DBTX.ExecContext(ctx, "UPDATE trips SET block_id = 'replacement' WHERE id = ?", tripsForRouteTripID); err != nil {
			return nil, err
		}
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

func TestBlockTripSequenceUsesOneGeneration(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tripsForRouteTestClock), "block-reload.zip", basicTripsForRouteFiles())
	db := api.GtfsManager.GtfsDB
	db.Queries = gtfsdb.New(blockTripReloadDB{DBTX: db.DB})

	sequence, found := api.blockTripSequence(t.Context(), tripsForRouteTripID, tripsForRouteTestClock)
	require.True(t, found)
	assert.Zero(t, sequence)

	_, err := db.DB.ExecContext(t.Context(), "UPDATE trips SET block_id = 'replacement' WHERE id = ?", tripsForRouteTripID)
	require.NoError(t, err)
	sequence, found = api.blockTripSequence(t.Context(), tripsForRouteTripID, tripsForRouteTestClock)
	require.True(t, found)
	assert.Zero(t, sequence)
}
