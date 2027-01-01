package restapi

import (
	"net/http"
	"testing"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/clock"
)

func juneTwelfth(hour, minute, second int) time.Time {
	return time.Date(2025, 6, 12, hour, minute, second, 0, time.UTC)
}

// liveBus is a bus reporting a position on tripID at the given time.
func liveBus(tripID string, at time.Time) gogtfs.Vehicle {
	lat, lon := float32(37.7800), float32(-122.4140)
	return gogtfs.Vehicle{
		ID:                &gogtfs.VehicleID{ID: "veh-1"},
		Timestamp:         &at,
		Position:          &gogtfs.Position{Latitude: &lat, Longitude: &lon},
		Trip:              &gogtfs.Trip{ID: gogtfs.TripID{ID: tripID}},
		IsEntityInMessage: true,
	}
}

// tripDelay is a trip update that names no vehicle and delays the whole trip.
func tripDelay(tripID string, at time.Time, delay time.Duration) gogtfs.Trip {
	return gogtfs.Trip{ID: gogtfs.TripID{ID: tripID}, Timestamp: &at, Delay: &delay, IsEntityInMessage: true}
}

// tripsForRouteEntries returns the list of a trips-for-route response.
func tripsForRouteEntries(t *testing.T, api *RestAPI) []map[string]any {
	t.Helper()
	resp, model := serveApiAndRetrieveEndpoint(t, api, "/api/where/trips-for-route/tfr-agency_tfr-route.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var entries []map[string]any
	for _, entry := range model.Data.(map[string]any)["list"].([]any) {
		entries = append(entries, entry.(map[string]any))
	}
	return entries
}

func tripIDsOf(entries []map[string]any) []string {
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry["tripId"].(string))
	}
	return ids
}

// The block is scheduled from 11:55 to 12:05. A live bus keeps it listed until 30
// minutes after its end and from 10 minutes before its start; the schedule alone
// does not.
func TestTripsForRoute_LiveBlockStaysListedOutsideScheduledSpan(t *testing.T) {
	tests := []struct {
		name       string
		at         time.Time
		delay      time.Duration
		wantLive   bool
		wantStatic bool
	}{
		{"mid-trip", juneTwelfth(12, 0, 0), 15 * time.Minute, true, true},
		{"late", juneTwelfth(12, 15, 0), 15 * time.Minute, true, false},
		{"early", juneTwelfth(11, 50, 0), -10 * time.Minute, true, false},
		{"30 minutes after the end", juneTwelfth(12, 35, 0), 30 * time.Minute, true, false},
		{"past the late window", juneTwelfth(12, 35, 1), 30 * time.Minute, false, false},
		{"10 minutes before the start", juneTwelfth(11, 45, 0), -10 * time.Minute, true, false},
		{"before the early window", juneTwelfth(11, 44, 59), -10 * time.Minute, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.at), "running-block.zip", basicTripsForRouteFiles())
			assert.Len(t, tripsForRouteEntries(t, api), boolToCount(tt.wantStatic), "schedule only")

			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{liveBus("tfr-trip", tt.at)})
			api.GtfsManager.MockAddFullTripUpdate(tripDelay("tfr-trip", tt.at, tt.delay))

			entries := tripsForRouteEntries(t, api)
			require.Len(t, entries, boolToCount(tt.wantLive), "live bus")
			if !tt.wantLive {
				return
			}
			assert.Equal(t, "tfr-agency_tfr-trip", entries[0]["tripId"])
			status := entries[0]["status"].(map[string]any)
			assert.Equal(t, "tfr-agency_tfr-trip", status["activeTripId"])
			assert.Equal(t, "tfr-agency_veh-1", status["vehicleId"])
			assert.Equal(t, true, status["predicted"])
			assert.EqualValues(t, tt.delay.Seconds(), status["scheduleDeviation"])
		})
	}
}

func boolToCount(listed bool) int {
	if listed {
		return 1
	}
	return 0
}

func TestTripsForRoute_BlockOutsideScheduledSpanNeedsItsOwnFreshBus(t *testing.T) {
	at := juneTwelfth(12, 15, 0)
	onTrip := func(change func(*gogtfs.Vehicle)) gogtfs.Vehicle {
		bus := liveBus("tfr-trip", at)
		change(&bus)
		return bus
	}

	tests := []struct {
		name string
		bus  gogtfs.Vehicle
		want []string
	}{
		{"position without a trip update", liveBus("tfr-trip", at), []string{"tfr-agency_tfr-trip"}},
		{"stale position", liveBus("tfr-trip", at.Add(-20*time.Minute)), nil},
		{"yesterday's run", onTrip(func(bus *gogtfs.Vehicle) {
			bus.Trip.ID.HasStartDate = true
			bus.Trip.ID.StartDate = time.Date(2025, 6, 11, 0, 0, 0, 0, time.UTC)
		}), nil},
		{"added trip", onTrip(func(bus *gogtfs.Vehicle) {
			bus.Trip.ID.ScheduleRelationship = gtfsrt.TripDescriptor_ADDED
		}), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "running-block.zip", basicTripsForRouteFiles())
			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{tt.bus})

			assert.Equal(t, tt.want, tripIDsOf(tripsForRouteEntries(t, api)))
		})
	}
}

// A feed with only trip updates gives the block a vehicle with no position.
func TestTripsForRoute_LateBlockWithOnlyATripUpdateStaysListed(t *testing.T) {
	at := juneTwelfth(12, 15, 0)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "running-block.zip", basicTripsForRouteFiles())
	update := tripDelay("tfr-trip", at, 15*time.Minute)
	update.Vehicle = &gogtfs.Vehicle{ID: &gogtfs.VehicleID{ID: "veh-1"}}
	api.GtfsManager.MockAddFullTripUpdate(update)

	assert.Equal(t, []string{"tfr-agency_tfr-trip"}, tripIDsOf(tripsForRouteEntries(t, api)))
}

// The block's trips end at 10:30 (tfr-gap-b) and 10:50 (tfr-gap-c). At 10:55 the bus
// can still be on either one, and the block is listed once, for the trip it reports.
func TestTripsForRoute_LateBlockIsListedOnceForTheTripItsBusReports(t *testing.T) {
	at := juneTwelfth(10, 55, 0)
	for tripID, delay := range map[string]time.Duration{
		"tfr-gap-b": 26 * time.Minute,
		"tfr-gap-c": 10 * time.Minute,
	} {
		t.Run(tripID, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "running-block.zip", gapFiles())
			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{liveBus(tripID, at)})
			api.GtfsManager.MockAddFullTripUpdate(tripDelay(tripID, at, delay))

			entries := tripsForRouteEntries(t, api)
			require.Len(t, entries, 1)
			assert.Equal(t, "tfr-agency_tfr-gap-c", entries[0]["tripId"], "tfr-gap-b is on another route")
			assert.Equal(t, "tfr-agency_"+tripID, entries[0]["status"].(map[string]any)["activeTripId"])
		})
	}
}

// A trip without a block follows the same rules as a block, late or early.
func TestTripsForRoute_LiveBlocklessTripStaysListedOutsideScheduledSpan(t *testing.T) {
	files := basicTripsForRouteFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,block_id\ntfr-route,tfr-svc,tfr-trip,\n"

	for name, tt := range map[string]struct {
		at    time.Time
		delay time.Duration
	}{
		"late":  {juneTwelfth(12, 15, 0), 15 * time.Minute},
		"early": {juneTwelfth(11, 50, 0), -10 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.at), "running-block.zip", files)
			assert.Empty(t, tripsForRouteEntries(t, api), "schedule only")

			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{liveBus("tfr-trip", tt.at.Add(-20*time.Minute))})
			assert.Empty(t, tripsForRouteEntries(t, api), "stale position")

			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{liveBus("tfr-trip", tt.at)})
			assert.Equal(t, []string{"tfr-agency_tfr-trip"}, tripIDsOf(tripsForRouteEntries(t, api)), "fresh position")

			api.GtfsManager.MockResetRealTimeData()
			update := tripDelay("tfr-trip", tt.at, tt.delay)
			update.Vehicle = &gogtfs.Vehicle{ID: &gogtfs.VehicleID{ID: "veh-1"}}
			api.GtfsManager.MockAddFullTripUpdate(update)
			assert.Equal(t, []string{"tfr-agency_tfr-trip"}, tripIDsOf(tripsForRouteEntries(t, api)), "trip update only")
		})
	}
}

// At 00:15 the bus is still on yesterday's 23:55 trip, and today's first trip of the
// same block starts at 00:20. The trip must keep yesterday's service date.
func TestTripsForRoute_BusOnYesterdaysTripKeepsItsServiceDate(t *testing.T) {
	files := basicTripsForRouteFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,block_id\n" +
		"tfr-route,tfr-svc,tfr-first,tfr-block\n" +
		"tfr-route,tfr-svc,tfr-last,tfr-block\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"tfr-first,00:20:00,00:20:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-first,00:30:00,00:30:00," + tripsForRouteStop2ID + ",2\n" +
		"tfr-last,23:55:00,23:55:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-last,24:18:00,24:18:00," + tripsForRouteStop2ID + ",2\n"
	at := time.Date(2025, 6, 13, 0, 15, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "yesterdays-trip.zip", files)
	api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{liveBus("tfr-last", at)})

	entries := tripsForRouteEntries(t, api)
	require.Equal(t, []string{"tfr-agency_tfr-last"}, tripIDsOf(entries))
	yesterday := juneTwelfth(0, 0, 0).UnixMilli()
	assert.EqualValues(t, yesterday, entries[0]["serviceDate"])
	status := entries[0]["status"].(map[string]any)
	assert.EqualValues(t, yesterday, status["serviceDate"])
	assert.Equal(t, "tfr-agency_tfr-last", status["activeTripId"])
}

// The block starts at 11:55, and its bus already reports the block's second trip.
func TestTripsForRoute_EarlyBusReportingALaterTripKeepsBlockListed(t *testing.T) {
	files := basicTripsForRouteFiles()
	files["trips.txt"] += "tfr-route,tfr-svc,tfr-second,Second,0,tfr-block\n"
	files["stop_times.txt"] += "tfr-second,12:30:00,12:30:00," + tripsForRouteStop1ID + ",1\n" +
		"tfr-second,12:50:00,12:50:00," + tripsForRouteStop2ID + ",2\n"
	at := juneTwelfth(11, 50, 0)

	for name, startDate := range map[string]time.Time{"with start date": juneTwelfth(0, 0, 0), "without start date": {}} {
		t.Run(name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "later-trip.zip", files)
			bus := liveBus("tfr-second", at)
			bus.Trip.ID.HasStartDate = !startDate.IsZero()
			bus.Trip.ID.StartDate = startDate
			api.GtfsManager.SetRealTimeVehiclesForTest([]gogtfs.Vehicle{bus})
			assert.Equal(t, []string{"tfr-agency_tfr-second"}, tripIDsOf(tripsForRouteEntries(t, api)))
		})
	}
}
