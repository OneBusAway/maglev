package restapi

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

var (
	sharedBlockServiceDate = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	// 18:00 is inside a1's and b2's shared 17:30-20:30 span.
	sharedBlockNow = sharedBlockServiceDate.Add(18 * time.Hour)
)

// sharedBlockIDFiles is a feed where agencies A and B share nothing but
// block_id 100. Agency B's trips start before a1 and end after a2, so merging
// the two blocks changes a1's sequence and moves both ends of A's block.
func sharedBlockIDFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A,Agency A,http://example.com,UTC\n" +
			"B,Agency B,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ra,A,A,Route A,3\n" +
			"rb,B,B,Route B,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svcA,1,1,1,1,1,1,1,20260101,20261231\n" +
			"svcB,1,1,1,1,1,1,1,20260101,20261231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"sa1,Stop A1,10.00,10.00\n" +
			"sa2,Stop A2,10.10,10.10\n" +
			"sb1,Stop B1,20.00,20.00\n" +
			"sb2,Stop B2,20.10,20.10\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\n" +
			"ra,svcA,a1,100\n" +
			"ra,svcA,a2,100\n" +
			"rb,svcB,b1,100\n" +
			"rb,svcB,b2,100\n" +
			"rb,svcB,b3,100\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"a1,17:30:00,17:30:00,sa1,1\n" +
			"a1,20:30:00,20:30:00,sa2,2\n" +
			"a2,21:00:00,21:00:00,sa1,1\n" +
			"a2,21:30:00,21:30:00,sa2,2\n" +
			"b1,16:00:00,16:00:00,sb1,1\n" +
			"b1,17:00:00,17:00:00,sb2,2\n" +
			"b2,17:30:00,17:30:00,sb1,1\n" +
			"b2,20:30:00,20:30:00,sb2,2\n" +
			"b3,22:00:00,22:00:00,sb1,1\n" +
			"b3,22:30:00,22:30:00,sb2,2\n",
	}
}

// createSharedBlockIDApi serves sharedBlockIDFiles with agency B's bus running
// b2 two minutes late.
func createSharedBlockIDApi(t *testing.T) *RestAPI {
	t.Helper()
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(sharedBlockNow), "shared-block-id.zip", sharedBlockIDFiles())

	now := sharedBlockNow
	lat, lon := float32(20.02), float32(20.02)
	delay := 2 * time.Minute
	busB := gogtfs.Vehicle{
		ID:        &gogtfs.VehicleID{ID: "busB"},
		Timestamp: &now,
		Position:  &gogtfs.Position{Latitude: &lat, Longitude: &lon},
		Trip:      &gogtfs.Trip{ID: gogtfs.TripID{ID: "b2", RouteID: "rb"}},
	}
	api.GtfsManager.MockSetAgencyVehicles("feed-b", "B", []gogtfs.Vehicle{busB})
	api.GtfsManager.MockSetAgencyTripUpdates("feed-b", "B", []gogtfs.Trip{{
		ID:              gogtfs.TripID{ID: "b2", RouteID: "rb"},
		Vehicle:         &gogtfs.Vehicle{ID: &gogtfs.VehicleID{ID: "busB"}},
		StopTimeUpdates: []gogtfs.StopTimeUpdate{{StopID: new("sb2"), Arrival: &gogtfs.StopTimeEvent{Delay: &delay}}},
	}})
	return api
}

type sharedBlockStatus struct {
	ActiveTripID      string          `json:"activeTripId"`
	BlockTripSequence int             `json:"blockTripSequence"`
	Position          models.Location `json:"position"`
	Predicted         bool            `json:"predicted"`
	VehicleID         string          `json:"vehicleId"`
}

func TestSharedBlockID_TripDetails(t *testing.T) {
	api := createSharedBlockIDApi(t)

	type response struct {
		Data struct {
			Entry struct {
				Schedule struct {
					NextTripID     string `json:"nextTripId"`
					PreviousTripID string `json:"previousTripId"`
				} `json:"schedule"`
				Status sharedBlockStatus `json:"status"`
			} `json:"entry"`
		} `json:"data"`
	}

	t.Run("agency A's trip ignores agency B's bus", func(t *testing.T) {
		resp, model := callAPIHandler[response](t, api, "/api/where/trip-details/A_a1.json?key=TEST")
		require.Equal(t, 200, resp.StatusCode)

		status := model.Data.Entry.Status
		assert.Empty(t, status.VehicleID)
		assert.False(t, status.Predicted)
		assert.Equal(t, "A_a1", status.ActiveTripID)
		assert.Equal(t, 0, status.BlockTripSequence)
		assert.InDelta(t, 10.0, status.Position.Lat, 0.2, "the position is on a1's route")
		assert.Equal(t, "A_a2", model.Data.Entry.Schedule.NextTripID)
		assert.Empty(t, model.Data.Entry.Schedule.PreviousTripID)
	})

	t.Run("agency B's trip keeps its bus", func(t *testing.T) {
		resp, model := callAPIHandler[response](t, api, "/api/where/trip-details/B_b2.json?key=TEST")
		require.Equal(t, 200, resp.StatusCode)

		status := model.Data.Entry.Status
		assert.Equal(t, "B_busB", status.VehicleID)
		assert.True(t, status.Predicted)
		assert.Equal(t, "B_b2", status.ActiveTripID)
		assert.Equal(t, 1, status.BlockTripSequence)
		assert.Equal(t, "B_b3", model.Data.Entry.Schedule.NextTripID)
		assert.Equal(t, "B_b1", model.Data.Entry.Schedule.PreviousTripID)
	})
}

func TestSharedBlockID_ArrivalAndDepartureForStop(t *testing.T) {
	api := createSharedBlockIDApi(t)

	resp, model := callAPIHandler[struct {
		Data struct {
			Entry struct {
				BlockTripSequence    int               `json:"blockTripSequence"`
				Predicted            bool              `json:"predicted"`
				PredictedArrivalTime int64             `json:"predictedArrivalTime"`
				TripStatus           sharedBlockStatus `json:"tripStatus"`
				VehicleID            string            `json:"vehicleId"`
			} `json:"entry"`
		} `json:"data"`
	}](t, api, fmt.Sprintf("/api/where/arrival-and-departure-for-stop/A_sa2.json?key=TEST&tripId=A_a1&serviceDate=%d",
		sharedBlockServiceDate.UnixMilli()))
	require.Equal(t, 200, resp.StatusCode)

	entry := model.Data.Entry
	assert.Empty(t, entry.VehicleID)
	assert.False(t, entry.Predicted)
	assert.Zero(t, entry.PredictedArrivalTime)
	assert.Equal(t, 0, entry.BlockTripSequence)
	assert.Equal(t, "A_a1", entry.TripStatus.ActiveTripID)
	assert.Empty(t, entry.TripStatus.VehicleID)
}

func TestSharedBlockID_ScheduleForStop(t *testing.T) {
	api := createSharedBlockIDApi(t)

	type enabled struct{ arrival, departure bool }
	tests := []struct {
		stopID string
		want   map[string]enabled
	}{
		{"A_sa1", map[string]enabled{
			"A_a1": {arrival: false, departure: true}, // starts A's block
			"A_a2": {arrival: true, departure: true},
		}},
		{"A_sa2", map[string]enabled{
			"A_a1": {arrival: true, departure: true},
			"A_a2": {arrival: true, departure: false}, // ends A's block
		}},
	}
	for _, tt := range tests {
		t.Run(tt.stopID, func(t *testing.T) {
			resp, model := callAPIHandler[struct {
				Data struct {
					Entry struct {
						StopRouteSchedules []struct {
							StopRouteDirectionSchedules []struct {
								ScheduleStopTimes []models.ScheduleStopTime `json:"scheduleStopTimes"`
							} `json:"stopRouteDirectionSchedules"`
						} `json:"stopRouteSchedules"`
					} `json:"entry"`
				} `json:"data"`
			}](t, api, fmt.Sprintf("/api/where/schedule-for-stop/%s.json?key=TEST&date=2026-01-05", tt.stopID))
			require.Equal(t, 200, resp.StatusCode)

			got := make(map[string]enabled)
			for _, route := range model.Data.Entry.StopRouteSchedules {
				for _, direction := range route.StopRouteDirectionSchedules {
					for _, stopTime := range direction.ScheduleStopTimes {
						got[stopTime.TripID] = enabled{stopTime.ArrivalEnabled, stopTime.DepartureEnabled}
					}
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestSharedBlockID_ResolveActiveTrip covers the block lookup behind a vehicle's
// active trip. At 16:30 only b1 runs, so a1 must not resolve to it.
func TestSharedBlockID_ResolveActiveTrip(t *testing.T) {
	api := createSharedBlockIDApi(t)
	at := sharedBlockServiceDate.Add(16*time.Hour + 30*time.Minute)

	tripID, _ := api.resolveActiveTripID(context.Background(), "a1", at)
	assert.Equal(t, "a1", tripID)

	tripID, _ = api.resolveActiveTripID(context.Background(), "b2", at)
	assert.Equal(t, "b1", tripID)

	// A start_date takes its own path to the block.
	dated := gogtfs.TripID{ID: "a1", HasStartDate: true, StartDate: sharedBlockServiceDate}
	tripID, _ = api.resolveVehicleActiveTrip(context.Background(), dated, at)
	assert.Equal(t, "a1", tripID)

	dated.ID = "b2"
	tripID, _ = api.resolveVehicleActiveTrip(context.Background(), dated, at)
	assert.Equal(t, "b1", tripID)
}

// TestSharedBlockID_TripListsKeepCrossAgencyLayover verifies that trips-for-route
// and trips-for-location still follow a bus from one agency's trip to the next
// agency's trip on the same block_id: they opt in to WithMergedAgencyBlocks. The
// bus still reports a1 while the schedule has moved on to b1.
func TestSharedBlockID_TripListsKeepCrossAgencyLayover(t *testing.T) {
	files := sharedBlockIDFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,block_id\n" +
		"ra,svcA,a1,100\n" +
		"rb,svcB,b1,100\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"a1,08:00:00,08:00:00,sa1,1\n" +
		"a1,09:00:00,09:00:00,sa2,2\n" +
		"b1,10:00:00,10:00:00,sa2,1\n" +
		"b1,11:00:00,11:00:00,sa1,2\n"
	layover := sharedBlockServiceDate.Add(9*time.Hour + 30*time.Minute)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(layover), "shared-block-id-layover.zip", files)
	lat, lon := float32(10.09), float32(10.09)
	api.GtfsManager.MockSetAgencyVehicles("feed-a", "A", []gogtfs.Vehicle{{
		ID:        &gogtfs.VehicleID{ID: "bus"},
		Timestamp: &layover,
		Position:  &gogtfs.Position{Latitude: &lat, Longitude: &lon},
		Trip:      &gogtfs.Trip{ID: gogtfs.TripID{ID: "a1", RouteID: "ra"}},
	}})

	type listEntry struct {
		TripID string             `json:"tripId"`
		Status *sharedBlockStatus `json:"status"`
	}
	tests := []struct {
		name, path, wantTripID string
	}{
		{"trips-for-route, finished trip's route", "trips-for-route/A_ra.json?key=TEST&includeStatus=true", "A_a1"},
		{"trips-for-route, next trip's route", "trips-for-route/B_rb.json?key=TEST&includeStatus=true", "B_b1"},
		{"trips-for-location", "trips-for-location.json?key=TEST&lat=10.05&lon=10.05&latSpan=0.3&lonSpan=0.3&includeStatus=true", "B_b1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[struct {
				Data struct {
					List []listEntry `json:"list"`
				} `json:"data"`
			}](t, api, "/api/where/"+tt.path)
			require.Equal(t, 200, resp.StatusCode)

			// trips-for-location also lists a1, the trip the bus reports.
			index := slices.IndexFunc(model.Data.List, func(e listEntry) bool { return e.TripID == tt.wantTripID })
			require.GreaterOrEqual(t, index, 0, "%s is listed", tt.wantTripID)
			entry := model.Data.List[index]
			require.NotNil(t, entry.Status)
			assert.Equal(t, "B_b1", entry.Status.ActiveTripID)
			assert.Equal(t, "B_bus", entry.Status.VehicleID)
			assert.True(t, entry.Status.Predicted)
			assert.Equal(t, 1, entry.Status.BlockTripSequence)
		})
	}
}
