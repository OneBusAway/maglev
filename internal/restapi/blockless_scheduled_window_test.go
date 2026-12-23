package restapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/clock"
)

// blocklessWindowFiles is a static feed with no real-time data: two identical
// trips running 10:00:00 to 10:20:00, one in a block and one with no block_id.
func blocklessWindowFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"agency,Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"route,agency,R,Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20250101,20301231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop One,37.7700,-122.4200\n" +
			"s2,Stop Two,37.7900,-122.4000\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"shape,37.7700,-122.4200,1\n" +
			"shape,37.7900,-122.4000,2\n",
		"trips.txt": "route_id,service_id,trip_id,block_id,shape_id\n" +
			"route,svc,blocked,block,shape\n" +
			"route,svc,blockless,,shape\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"blocked,10:00:00,10:00:00,s1,1\n" +
			"blocked,10:20:00,10:20:00,s2,2\n" +
			"blockless,10:00:00,10:00:00,s1,1\n" +
			"blockless,10:20:00,10:20:00,s2,2\n",
	}
}

// TestScheduledOnlyTrips_BlocklessMatchesBlockedOutsideScheduledSpan checks that
// with no real-time data a trip is listed only while the clock is inside its
// scheduled span, whether or not it has a block_id. The -30m/+10m window only
// finds candidates; it must not keep a blockless trip listed after it has
// finished or before it has started.
func TestScheduledOnlyTrips_BlocklessMatchesBlockedOutsideScheduledSpan(t *testing.T) {
	endpoints := map[string]string{
		"trips-for-route":    "/api/where/trips-for-route/agency_route.json?key=TEST",
		"trips-for-location": "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05",
	}
	cases := []struct {
		name string
		at   time.Time
		want []string
	}{
		{"mid-trip", time.Date(2025, 6, 12, 10, 10, 0, 0, time.UTC), []string{"agency_blocked", "agency_blockless"}},
		{"exactly at the scheduled start", time.Date(2025, 6, 12, 10, 0, 0, 0, time.UTC), []string{"agency_blocked", "agency_blockless"}},
		{"exactly at the scheduled end", time.Date(2025, 6, 12, 10, 20, 0, 0, time.UTC), []string{"agency_blocked", "agency_blockless"}},
		{"one second past the scheduled end", time.Date(2025, 6, 12, 10, 20, 1, 0, time.UTC), nil},
		{"after the scheduled end", time.Date(2025, 6, 12, 10, 40, 0, 0, time.UTC), nil},
		{"before the scheduled start", time.Date(2025, 6, 12, 9, 55, 0, 0, time.UTC), nil},
	}

	for _, tc := range cases {
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tc.at), "blockless-window.zip", blocklessWindowFiles())
		for name, url := range endpoints {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				resp, model := serveApiAndRetrieveEndpoint(t, api, url)
				require.Equal(t, http.StatusOK, resp.StatusCode)

				var got []string
				for _, entry := range model.Data.(map[string]any)["list"].([]any) {
					got = append(got, entry.(map[string]any)["tripId"].(string))
				}
				assert.ElementsMatch(t, tc.want, got)
			})
		}
	}
}

// TestTripsForRoute_BlocklessTripWithVehicleStaysListedWhileRunningLate checks
// that the scheduled-span test does not drop a blockless trip a live vehicle is
// running: it can finish after its scheduled end.
func TestTripsForRoute_BlocklessTripWithVehicleStaysListedWhileRunningLate(t *testing.T) {
	at := time.Date(2025, 6, 12, 10, 40, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "blockless-window.zip", blocklessWindowFiles())
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	api.GtfsManager.SetRealTimeVehiclesForTest([]gtfs.Vehicle{
		{ID: &gtfs.VehicleID{ID: "bus"}, Trip: &gtfs.Trip{ID: gtfs.TripID{ID: "blockless"}}},
	})

	resp, model := serveApiAndRetrieveEndpoint(t, api, "/api/where/trips-for-route/agency_route.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var got []string
	for _, entry := range model.Data.(map[string]any)["list"].([]any) {
		got = append(got, entry.(map[string]any)["tripId"].(string))
	}
	assert.Equal(t, []string{"agency_blockless"}, got)
}

// TestTripsForLocation_BlocklessTripWithVehicleStaysListedWhileRunningLate is the
// trips-for-location counterpart of the trips-for-route case above: a feed that
// only publishes trip updates still names a vehicle, so the trip has a vehicle
// with no position, and the span test must not drop it while that vehicle runs.
func TestTripsForLocation_BlocklessTripWithVehicleStaysListedWhileRunningLate(t *testing.T) {
	at := time.Date(2025, 6, 12, 10, 40, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(at), "blockless-window.zip", blocklessWindowFiles())
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	api.GtfsManager.SetRealTimeVehiclesForTest([]gtfs.Vehicle{
		{ID: &gtfs.VehicleID{ID: "bus"}, Trip: &gtfs.Trip{ID: gtfs.TripID{ID: "blockless"}}},
	})

	resp, model := serveApiAndRetrieveEndpoint(t, api, "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var got []string
	for _, entry := range model.Data.(map[string]any)["list"].([]any) {
		got = append(got, entry.(map[string]any)["tripId"].(string))
	}
	assert.Equal(t, []string{"agency_blockless"}, got)
}

// blocklessAfterMidnightFiles is blocklessWindowFiles with the trips running
// 23:50:00 to 24:20:00, so they cross midnight into the next service day.
func blocklessAfterMidnightFiles() map[string]string {
	files := blocklessWindowFiles()
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"blocked,23:50:00,23:50:00,s1,1\n" +
		"blocked,24:20:00,24:20:00,s2,2\n" +
		"blockless,23:50:00,23:50:00,s1,1\n" +
		"blockless,24:20:00,24:20:00,s2,2\n"
	return files
}

// TestBlocklessAfterMidnightSpan checks the span test for a trip that runs past
// midnight: hidden before it starts, listed while it runs on the next calendar
// day, and hidden again once it has ended.
func TestBlocklessAfterMidnightSpan(t *testing.T) {
	endpoints := map[string]string{
		"trips-for-route":    "/api/where/trips-for-route/agency_route.json?key=TEST",
		"trips-for-location": "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05",
	}
	cases := []struct {
		name string
		at   time.Time
		want []string
	}{
		{"before the scheduled start", time.Date(2025, 6, 12, 23, 40, 0, 0, time.UTC), nil},
		{"after midnight, still running", time.Date(2025, 6, 13, 0, 10, 0, 0, time.UTC), []string{"agency_blocked", "agency_blockless"}},
		{"after midnight, past the scheduled end", time.Date(2025, 6, 13, 0, 30, 0, 0, time.UTC), nil},
	}

	for _, tc := range cases {
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tc.at), "blockless-midnight.zip", blocklessAfterMidnightFiles())
		for name, url := range endpoints {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				resp, model := serveApiAndRetrieveEndpoint(t, api, url)
				require.Equal(t, http.StatusOK, resp.StatusCode)

				var got []string
				for _, entry := range model.Data.(map[string]any)["list"].([]any) {
					got = append(got, entry.(map[string]any)["tripId"].(string))
				}
				assert.ElementsMatch(t, tc.want, got)
			})
		}
	}
}
