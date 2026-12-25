package restapi

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
)

// The window covers loop-trip today and tomorrow, so it holds two runs.
const (
	tripRunBefore = time.Hour
	tripRunAfter  = 25 * time.Hour
)

// assertOneStatusPerRun checks that arrivals share a trip status exactly when
// they share a service date, while each keeps the distance to its own stop.
func assertOneStatusPerRun(t *testing.T, arrivals []models.ArrivalAndDeparture, wantPerRun int) {
	t.Helper()
	statuses := map[int64]*models.TripStatus{}
	distances := map[int64]map[float64]bool{}
	for _, arrival := range arrivals {
		require.NotNil(t, arrival.TripStatus)
		serviceDate := arrival.ServiceDate.UnixMilli()
		if statuses[serviceDate] == nil {
			statuses[serviceDate] = arrival.TripStatus
			distances[serviceDate] = map[float64]bool{}
		}
		assert.Same(t, statuses[serviceDate], arrival.TripStatus)
		assert.Equal(t, serviceDate, arrival.TripStatus.ServiceDate.UnixMilli())
		distances[serviceDate][arrival.DistanceFromStop] = true
	}
	require.Len(t, statuses, 2)
	for serviceDate, perStop := range distances {
		assert.Len(t, perStop, wantPerRun, "service date %d", serviceDate)
	}
}

func TestArrivalsShareOneTripStatusPerRun(t *testing.T) {
	for _, withVehicle := range []bool{false, true} {
		name := "scheduled"
		if withVehicle {
			name = "with vehicle"
		}
		t.Run(name, func(t *testing.T) {
			api := createTestApiWithLoopTripData(t)
			if withVehicle {
				timestamp := loopFixtureClock
				api.GtfsManager.MockAddVehicleWithOptions("loop-bus", loopTripID, loopRouteID, internalgtfs.MockVehicleOptions{Timestamp: &timestamp})
				// Predictions are skipped when the feed has no trip updates at all.
				api.GtfsManager.MockAddTripUpdate("another-trip", nil, nil)
			}
			ctx := context.Background()

			t.Run("for stop", func(t *testing.T) {
				result, err := api.arrivalsForStop(ctx, stopArrivalsInput{
					StopCode: loopStopHubID, AgencyID: loopAgencyID, Location: time.UTC,
					QueryTime: loopFixtureClock, Before: tripRunBefore, After: tripRunAfter,
				}, newArrivalsAccumulator())
				require.NoError(t, err)
				require.Len(t, result.Arrivals, 4)
				assertOneStatusPerRun(t, result.Arrivals, 2)
			})

			t.Run("for location", func(t *testing.T) {
				acc := newArrivalsAccumulator()
				arrivals, pending := finishedArrivalsForStops(t, api, loopFixtureClock, acc,
					loopStopOriginID, loopStopHubID, loopStopFarID, loopStopEndID)
				require.Len(t, arrivals, 2*loopTripStopCount())
				assertOneStatusPerRun(t, arrivals, loopTripStopCount())

				// Rows of a resolved run must not repeat its work. No read memo is
				// installed here, so a repeat would reach the database.
				counter := swapInQueryCounter(t, api)
				prepared := pending[0].input.run.prepared
				require.NoError(t, api.applyLocationArrivalPredictions(ctx, pending, acc.deviationSamples))
				require.NoError(t, api.finishArrivalTripStatus(ctx, arrivals, pending, acc))
				assert.Same(t, prepared, pending[0].input.run.prepared)
				assert.Zero(t, counter.count.Load())
			})
		})
	}
}

// finishedArrivalsForStops runs the arrivals-for-location steps up to a complete
// trip status, without sorting or trimming.
func finishedArrivalsForStops(t *testing.T, api *RestAPI, now time.Time, acc *arrivalsAccumulator, stopIDs ...string) ([]models.ArrivalAndDeparture, []statusPendingArrival) {
	t.Helper()
	ctx := context.Background()
	var stops []gtfsdb.Stop
	for _, id := range stopIDs {
		stop, err := api.GtfsManager.GtfsDB.Queries.GetStop(ctx, id)
		require.NoError(t, err)
		stops = append(stops, stop)
	}
	agencies, err := api.agenciesForStops(ctx, stops)
	require.NoError(t, err)

	result, err := api.arrivalsForStops(ctx, multiStopArrivalsInput{
		Stops: stops, Agencies: agencies,
		QueryTime: now, Before: tripRunBefore, After: tripRunAfter,
	}, acc)
	require.NoError(t, err)
	arrivals := make([]models.ArrivalAndDeparture, len(result.Arrivals))
	for i := range result.Arrivals {
		arrivals[i] = result.Arrivals[i].arrival
	}
	require.NoError(t, api.finishArrivalTripStatus(ctx, arrivals, result.Arrivals, acc))
	return arrivals, result.Arrivals
}

// TestArrivalsKeepRunsInDifferentTimezonesApart covers a New York trip that also
// calls at a stop owned by a Los Angeles agency.
func TestArrivalsKeepRunsInDifferentTimezonesApart(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2025, time.June, 12, 8, 12, 0, 0, losAngeles)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "trip-in-two-timezones.zip", map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"west,West,http://example.com,America/Los_Angeles\n" +
			"zeast,East,http://example.com,America/New_York\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"west-route,west,W,West,3\n" +
			"east-route,zeast,E,East,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"daily,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"shared,Shared,37.0,-122.0\n" +
			"east-only,East Only,37.003,-122.0\n" +
			"west-only,West Only,37.001,-122.0\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\n" +
			"west-route,daily,west-trip,west-block\n" +
			"east-route,daily,east-trip,east-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"west-trip,08:00:00,08:00:00,shared,1\n" +
			"west-trip,08:10:00,08:10:00,west-only,2\n" +
			"east-trip,11:05:00,11:05:00,shared,1\n" +
			"east-trip,11:35:00,11:35:00,east-only,2\n",
	})

	arrivals, _ := finishedArrivalsForStops(t, api, now, newArrivalsAccumulator(), "shared", "east-only")

	serviceDates := map[string]map[int64]bool{}
	for _, arrival := range arrivals {
		require.NotNil(t, arrival.TripStatus)
		assert.Equal(t, arrival.ServiceDate.UnixMilli(), arrival.TripStatus.ServiceDate.UnixMilli(), arrival.StopID)
		if serviceDates[arrival.TripID] == nil {
			serviceDates[arrival.TripID] = map[int64]bool{}
		}
		serviceDates[arrival.TripID][arrival.ServiceDate.UnixMilli()] = true
	}
	june12 := time.Date(2025, time.June, 12, 0, 0, 0, 0, losAngeles)
	assert.Contains(t, serviceDates["zeast_east-trip"], june12.UnixMilli())
	assert.Contains(t, serviceDates["zeast_east-trip"], june12.Add(-3*time.Hour).UnixMilli())
}
