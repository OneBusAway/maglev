package restapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
)

// createTripGeometry stores the geometry rows an import would build for the
// trips. Tests that insert trips by hand skip the import, and without these
// rows every distance along their trips is zero. A trip's shape, if it has one,
// must come from an imported feed. Call it after the trips' stops and stop
// times are final.
func createTripGeometry(t *testing.T, api *RestAPI, tripIDs ...string) {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	for _, tripID := range tripIDs {
		stopTimes, err := q.GetStopTimesForTrip(ctx, tripID)
		require.NoError(t, err)
		stopByID, err := api.fetchStopCoords(ctx, stopIDsOf(stopTimes))
		require.NoError(t, err)
		distances, length := geometry.HaversineStopDistances(stopIDsOf(stopTimes), stopCoordsFromDB(stopIDsOf(stopTimes), stopByID))
		trip := gtfsdb.CreateTripGeometryParams{TripID: tripID, TotalDistanceM: length}
		if shape, cumulative := api.loadTripShape(ctx, tripID); len(shape) >= 2 {
			distances = projectStopsInSequence(stopIDsOf(stopTimes), stopByID, shape, cumulative)
			trip.HasShape, trip.TotalDistanceM = 1, cumulative[len(cumulative)-1]
		}
		require.NoError(t, q.CreateTripGeometry(ctx, trip))
		for i, stopTime := range stopTimes {
			require.NoError(t, q.CreateTripStopDistance(ctx, gtfsdb.CreateTripStopDistanceParams{
				TripID: tripID, StopSequence: stopTime.StopSequence, DistanceAlongTripM: distances[i],
			}))
		}
		t.Cleanup(func() {
			db := api.GtfsManager.GtfsDB.DB
			_, err := db.ExecContext(ctx, "DELETE FROM trip_stop_distances WHERE trip_id = ?", tripID)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "DELETE FROM trip_geometry WHERE trip_id = ?", tripID)
			require.NoError(t, err)
		})
	}
}
