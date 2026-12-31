package restapi

import (
	"context"
	"database/sql"
	"strings"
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

// visitMetrics is how far one loop-trip visit is from the bus.
type visitMetrics struct {
	distance  float64
	stopsAway int
}

// loopMetricsFromStart gives each visit's metrics, by scheduled offset, for a
// bus still at the first stop. The hub's 08:10 and 08:30 visits differ in both.
var loopMetricsFromStart = map[time.Duration]visitMetrics{
	8 * time.Hour:                {0, 0},
	8*time.Hour + 10*time.Minute: {111.195, 1},
	8*time.Hour + 20*time.Minute: {252.930, 2},
	8*time.Hour + 30*time.Minute: {394.666, 3},
	8*time.Hour + 40*time.Minute: {633.794, 4},
}

// wantLoopMetrics returns the metrics expected at loopFixtureClock. Today's bus
// is halfway from the first stop to the hub, and tomorrow's has not started.
func wantLoopMetrics(t *testing.T, serviceDate time.Time, offset time.Duration) visitMetrics {
	t.Helper()
	want, ok := loopMetricsFromStart[offset]
	require.True(t, ok, "no loop-trip visit at %s", offset)
	if serviceDate.Equal(loopFixtureServiceDate) {
		want.distance -= loopMetricsFromStart[8*time.Hour+10*time.Minute].distance / 2
		want.stopsAway--
	}
	return want
}

// assertOneStatusPerRun checks that arrivals share a trip status exactly when
// they share a service date, while each visit keeps its own stop's metrics.
func assertOneStatusPerRun(t *testing.T, arrivals []models.ArrivalAndDeparture, wantPerRun int) {
	t.Helper()
	statuses := map[int64]*models.TripStatus{}
	visits := map[int64]map[time.Duration]bool{}
	for _, arrival := range arrivals {
		require.NotNil(t, arrival.TripStatus)
		serviceDate := arrival.ServiceDate.UnixMilli()
		if statuses[serviceDate] == nil {
			statuses[serviceDate] = arrival.TripStatus
			visits[serviceDate] = map[time.Duration]bool{}
		}
		assert.Same(t, statuses[serviceDate], arrival.TripStatus)
		assert.Equal(t, serviceDate, arrival.TripStatus.ServiceDate.UnixMilli())

		offset := arrival.ScheduledArrivalTime.Sub(arrival.ServiceDate.Time)
		want := wantLoopMetrics(t, arrival.ServiceDate.Time, offset)
		assert.InDelta(t, want.distance, arrival.DistanceFromStop, 0.01, "distanceFromStop at %s", offset)
		assert.Equal(t, want.stopsAway, arrival.NumberOfStopsAway, "numberOfStopsAway at %s", offset)
		visits[serviceDate][offset] = true
	}
	require.Len(t, statuses, 2)
	for serviceDate, perRun := range visits {
		assert.Len(t, perRun, wantPerRun, "service date %d", serviceDate)
	}
}

// addLoopVehicle puts a bus without a position on loop-trip.
func addLoopVehicle(api *RestAPI) {
	timestamp := loopFixtureClock
	api.GtfsManager.MockAddVehicleWithOptions("loop-bus", loopTripID, loopRouteID, internalgtfs.MockVehicleOptions{Timestamp: &timestamp})
	// Predictions are skipped when the feed has no trip updates at all.
	api.GtfsManager.MockAddTripUpdate("another-trip", nil, nil)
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
				addLoopVehicle(api)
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
				arrivals, pending := finishedArrivalsForStops(t, api, loopFixtureClock, tripRunAfter, acc,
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

// queryNamesDB counts the reads of each named sqlc query.
type queryNamesDB struct {
	gtfsdb.DBTX
	reads map[string]int
}

func (db *queryNamesDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db.reads[strings.Fields(query)[2]]++
	return db.DBTX.QueryContext(ctx, query, args...)
}

func (db *queryNamesDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db.reads[strings.Fields(query)[2]]++
	return db.DBTX.QueryRowContext(ctx, query, args...)
}

// TestArrivalsReadTripStatusOncePerRun checks that a second visit to the hub in
// the same run adds no reads. The context has no read memo or snapshot cache,
// so a status built again for that visit would reach the database.
func TestArrivalsReadTripStatusOncePerRun(t *testing.T) {
	forStop := func(t *testing.T, api *RestAPI, after time.Duration) int {
		result, err := api.arrivalsForStop(context.Background(), stopArrivalsInput{
			StopCode: loopStopHubID, AgencyID: loopAgencyID, Location: time.UTC,
			QueryTime: loopFixtureClock, Before: tripRunBefore, After: after,
		}, newArrivalsAccumulator())
		require.NoError(t, err)
		return len(result.Arrivals)
	}
	forLocation := func(t *testing.T, api *RestAPI, after time.Duration) int {
		arrivals, _ := finishedArrivalsForStops(t, api, loopFixtureClock, after, newArrivalsAccumulator(), loopStopHubID)
		return len(arrivals)
	}
	tests := []struct {
		name        string
		withVehicle bool
		arrivals    func(t *testing.T, api *RestAPI, after time.Duration) int
	}{
		{"for stop, scheduled", false, forStop},
		{"for stop, with vehicle", true, forStop},
		{"for location, scheduled", false, forLocation},
		{"for location, with vehicle", true, forLocation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithLoopTripData(t)
			if tt.withVehicle {
				addLoopVehicle(api)
			}
			original := api.GtfsManager.GtfsDB.Queries
			t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = original })
			readsFor := func(after time.Duration, wantVisits int) map[string]int {
				counter := &queryNamesDB{DBTX: api.GtfsManager.GtfsDB.DB, reads: map[string]int{}}
				api.GtfsManager.GtfsDB.Queries = gtfsdb.New(counter)
				require.Equal(t, wantVisits, tt.arrivals(t, api, after))
				return counter.reads
			}

			oneVisit := readsFor(10*time.Minute, 1)
			twoVisits := readsFor(30*time.Minute, 2)

			// Only the trip status reads the block sequence.
			assert.Equal(t, 1, oneVisit["GetBlockTripSequence"])
			assert.Equal(t, oneVisit, twoVisits)
		})
	}
}

// finishedArrivalsForStops runs the arrivals-for-location steps up to a complete
// trip status, without sorting or trimming.
func finishedArrivalsForStops(t *testing.T, api *RestAPI, now time.Time, after time.Duration, acc *arrivalsAccumulator, stopIDs ...string) ([]models.ArrivalAndDeparture, []statusPendingArrival) {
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
		QueryTime: now, Before: tripRunBefore, After: after,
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

	arrivals, _ := finishedArrivalsForStops(t, api, now, tripRunAfter, newArrivalsAccumulator(), "shared", "east-only")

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
