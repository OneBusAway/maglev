package restapi

import (
	"context"
	"fmt"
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
}
