package gtfsdb

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

func TestBlockTripQueriesTieBreakByTripID(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx := context.Background()
	_, err = client.DB.ExecContext(ctx, `
		INSERT INTO agencies (id, name, url, timezone)
		VALUES ('A1', 'Agency 1', 'http://example.com', 'America/Los_Angeles');
		INSERT INTO routes (id, agency_id, type) VALUES ('R1', 'A1', 3);
		INSERT INTO calendar (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		VALUES ('SVC1', 1, 1, 1, 1, 1, 1, 1, '20260101', '20261231');
		INSERT INTO stops (id, lat, lon)
		VALUES ('STOP-A', 40, -120), ('STOP-B', 40, -120), ('STOP-C', 40, -120);
	`)
	require.NoError(t, err)

	for _, tripID := range []string{"trip-C", "trip-B", "trip-A"} {
		_, err = client.DB.ExecContext(ctx, `
			INSERT INTO trips (id, route_id, service_id, block_id, min_arrival_time, max_departure_time)
			VALUES (?, 'R1', 'SVC1', 'BLOCK1', 36000, 36000)`, tripID)
		require.NoError(t, err)

		stopID := "STOP-" + tripID[len(tripID)-1:]
		_, err = client.DB.ExecContext(ctx, `
			INSERT INTO stop_times (trip_id, stop_id, stop_sequence, arrival_time, departure_time)
			VALUES (?, ?, 1, 36000, 36000)`, tripID, stopID)
		require.NoError(t, err)
	}

	blockID := sql.NullString{String: "BLOCK1", Valid: true}
	serviceIDs := []string{"SVC1"}

	t.Run("GetTripsByBlockIDOrdered", func(t *testing.T) {
		trips, err := client.Queries.GetTripsByBlockIDOrdered(ctx, GetTripsByBlockIDOrderedParams{
			BlockID: blockID, AgencyID: "A1", ServiceIds: serviceIDs,
		})
		require.NoError(t, err)
		require.Len(t, trips, 3)
		assert.Equal(t, []string{"trip-A", "trip-B", "trip-C"}, []string{
			trips[0].ID, trips[1].ID, trips[2].ID,
		})
	})

	t.Run("GetTripSpansForBlocks", func(t *testing.T) {
		spans, err := client.Queries.GetTripSpansForBlocks(ctx, GetTripSpansForBlocksParams{
			BlockIds: []sql.NullString{blockID}, ServiceIds: serviceIDs,
		})
		require.NoError(t, err)
		require.Len(t, spans, 3)
		assert.Equal(t, []string{"trip-A", "trip-B", "trip-C"}, []string{
			spans[0].ID, spans[1].ID, spans[2].ID,
		})
	})

	t.Run("GetBlockTripSequence", func(t *testing.T) {
		sequence, err := client.Queries.GetBlockTripSequence(ctx, GetBlockTripSequenceParams{
			TripID: "trip-A", BlockID: blockID, ServiceIds: serviceIDs,
		})
		require.NoError(t, err)
		assert.EqualValues(t, 0, sequence)
	})

	t.Run("GetNextAndPreviousTripsInBlock", func(t *testing.T) {
		trips, err := client.Queries.GetNextAndPreviousTripsInBlock(ctx, GetNextAndPreviousTripsInBlockParams{
			TripID: "trip-B", BlockID: blockID, ServiceIds: serviceIDs,
		})
		require.NoError(t, err)
		assert.Equal(t, "trip-A", trips.PrevTripID)
		assert.Equal(t, "trip-C", trips.NextTripID)
	})

	t.Run("GetFirstStopOfNextTripInBlock", func(t *testing.T) {
		stopTime, err := client.Queries.GetFirstStopOfNextTripInBlock(ctx, GetFirstStopOfNextTripInBlockParams{
			TripID: "trip-B", BlockID: blockID, ServiceIds: serviceIDs,
		})
		require.NoError(t, err)
		assert.Equal(t, "trip-C", stopTime.TripID)
		assert.Equal(t, "STOP-C", stopTime.StopID)
	})
}
