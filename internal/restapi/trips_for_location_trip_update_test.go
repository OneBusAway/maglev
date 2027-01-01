package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

// tripsNear returns the trips-for-location entries in a box around a point.
func tripsNear(t *testing.T, api *RestAPI, lat, lon, span float64) []models.TripsForLocationListEntry {
	t.Helper()
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, fmt.Sprintf(
		"/api/where/trips-for-location.json?key=TEST&includeStatus=true&lat=%f&lon=%f&latSpan=%f&lonSpan=%f",
		lat, lon, span, span))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return model.Data.List
}

// namedTripDelay is a trip update for a bus that reports no position.
func namedTripDelay(tripID string, at time.Time, delay time.Duration) gogtfs.Trip {
	update := tripDelay(tripID, at, delay)
	update.Vehicle = &gogtfs.Vehicle{ID: &gogtfs.VehicleID{ID: "veh-1"}}
	return update
}

func blocklessTripsForLocationFiles() map[string]string {
	files := singleTripTripsForLocationFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,block_id,shape_id\n" +
		"tfl-route,tfl-svc,tfl-trip,,tfl-shape\n"
	return files
}

// tfl-trip is scheduled from 10:00 to 10:20. With only a trip update, a late or
// early bus stays listed for as long as its delay keeps it on the road.
func TestTripsForLocation_TripUpdateKeepsLateAndEarlyTripsListed(t *testing.T) {
	tests := []struct {
		name       string
		at         time.Time
		delay      time.Duration
		wantLive   bool
		wantStatic bool
	}{
		{"late", juneTwelfth(10, 30, 0), 15 * time.Minute, true, false},
		{"early", juneTwelfth(9, 55, 0), -10 * time.Minute, true, false},
		{"late bus that has finished", juneTwelfth(10, 40, 0), 15 * time.Minute, false, false},
		{"past the late window", juneTwelfth(10, 50, 1), 40 * time.Minute, false, false},
		{"before the early window", juneTwelfth(9, 49, 59), -15 * time.Minute, false, false},
		{"more than an hour late", juneTwelfth(10, 30, 0), 61 * time.Minute, false, false},
		{"late bus that has not started", juneTwelfth(10, 2, 0), 5 * time.Minute, true, true},
	}

	for block, files := range map[string]map[string]string{
		"with a block":    singleTripTripsForLocationFiles(),
		"without a block": blocklessTripsForLocationFiles(),
	} {
		for _, tt := range tests {
			t.Run(block+"/"+tt.name, func(t *testing.T) {
				api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.at), "trip-update-location.zip", files)
				assert.Len(t, tripsNear(t, api, 37.78, -122.41, 0.05), boolToCount(tt.wantStatic), "schedule only")

				for name, update := range map[string]gogtfs.Trip{
					"named":     namedTripDelay("tfl-trip", tt.at, tt.delay),
					"anonymous": tripDelay("tfl-trip", tt.at, tt.delay),
				} {
					api.GtfsManager.MockResetRealTimeData()
					api.GtfsManager.MockAddFullTripUpdate(update)

					entries := tripsNear(t, api, 37.78, -122.41, 0.05)
					require.Len(t, entries, boolToCount(tt.wantLive), name)
					if !tt.wantLive {
						continue
					}
					assert.Equal(t, "tfl-agency_tfl-trip", entries[0].TripId)
					require.NotNil(t, entries[0].Status)
					assert.True(t, entries[0].Status.Predicted)
					assert.EqualValues(t, tt.delay.Seconds(), entries[0].Status.ScheduleDeviation)
				}
			})
		}
	}
}

// At 10:15 a bus running 10 minutes late is where the schedule puts it at 10:05, so
// only a box there lists it, and its status reports the same place. Each box holds one
// of the trip's stops, since scheduled trips are found by their stops.
func TestTripsForLocation_TripUpdateMovesTheTripAlongItsSchedule(t *testing.T) {
	at := juneTwelfth(10, 15, 0)
	for block, files := range map[string]map[string]string{
		"with a block":    singleTripTripsForLocationFiles(),
		"without a block": blocklessTripsForLocationFiles(),
	} {
		t.Run(block, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "trip-update-location.zip", files)
			assert.Len(t, tripsNear(t, api, 37.7875, -122.4025, 0.006), 1, "schedule only, 10:15 position")

			api.GtfsManager.MockAddFullTripUpdate(namedTripDelay("tfl-trip", at, 10*time.Minute))
			assert.Empty(t, tripsNear(t, api, 37.7875, -122.4025, 0.006), "10:15 position")

			entries := tripsNear(t, api, 37.7725, -122.4175, 0.006)
			require.Len(t, entries, 1, "10:05 position")
			require.NotNil(t, entries[0].Status)
			assert.InDelta(t, 37.775, entries[0].Status.Position.Lat, 0.0005)
			assert.InDelta(t, -122.415, entries[0].Status.Position.Lon, 0.0005)
		})
	}
}

// Without a fresh update for this run, the trip is placed by its schedule.
func TestTripsForLocation_UnusableTripUpdateLeavesTheSchedule(t *testing.T) {
	yesterday := juneTwelfth(0, 0, 0).AddDate(0, 0, -1)
	for name, change := range map[string]func(*gogtfs.Trip, time.Time){
		"expired": func(update *gogtfs.Trip, at time.Time) {
			old := at.Add(-20 * time.Minute)
			update.Timestamp = &old
		},
		"yesterday's run": func(update *gogtfs.Trip, _ time.Time) {
			update.ID.HasStartDate = true
			update.ID.StartDate = yesterday
		},
	} {
		t.Run(name, func(t *testing.T) {
			mock := clock.NewMockClock(juneTwelfth(10, 30, 0))
			api := createTestApiWithGTFSFixture(t, mock, "trip-update-location.zip", singleTripTripsForLocationFiles())
			for at, want := range map[time.Time]int{juneTwelfth(10, 30, 0): 0, juneTwelfth(10, 10, 0): 1} {
				mock.Set(at)
				update := namedTripDelay("tfl-trip", at, 15*time.Minute)
				change(&update, at)
				api.GtfsManager.MockResetRealTimeData()
				api.GtfsManager.MockAddFullTripUpdate(update)

				entries := tripsNear(t, api, 37.78, -122.41, 0.05)
				require.Len(t, entries, want, at)
				for _, entry := range entries {
					assert.False(t, entry.Status.Predicted)
				}
			}
		})
	}
}

// At 10:35 the schedule has the block on its second trip, but its bus is 20 minutes
// late and still on the first.
func TestTripsForLocation_TripUpdateKeepsBlockOnItsLateTrip(t *testing.T) {
	files := singleTripTripsForLocationFiles()
	files["trips.txt"] += "tfl-route,tfl-svc,tfl-second,tfl-block,tfl-shape\n"
	files["stop_times.txt"] += "tfl-second,10:30:00,10:30:00,tfl-s1,1\n" +
		"tfl-second,10:50:00,10:50:00,tfl-s2,2\n"
	at := juneTwelfth(10, 35, 0)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "trip-update-block.zip", files)

	api.GtfsManager.MockAddFullTripUpdate(namedTripDelay("tfl-trip", at, 20*time.Minute))
	entries := tripsNear(t, api, 37.78, -122.41, 0.05)
	require.Len(t, entries, 1)
	assert.Equal(t, "tfl-agency_tfl-trip", entries[0].TripId)
	assert.Equal(t, "tfl-agency_tfl-trip", entries[0].Status.ActiveTripID)
}
