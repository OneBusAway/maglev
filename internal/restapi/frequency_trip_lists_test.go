package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/utils"
)

const (
	headwayAgencyID    = "headway-agency"
	headwayRouteID     = "headway-route"
	headwayTripID      = "headway-trip"       // no block
	headwayBlockTripID = "headway-block-trip" // shares its block with timetableBlockTrip
	timetableTripID    = "timetable-trip"
	timetableBlockTrip = "timetable-block-trip"
)

// createTestApiWithOvernightHeadwayData builds a feed whose frequency-based trips
// have template stop times from 06:00 to 06:15 and run every 10 minutes from 23:00
// to 25:00, so the last run ends at 25:15. The timetable trips run from 05:50 to
// 06:20 and, in the block, from 07:00 to 07:15.
func createTestApiWithOvernightHeadwayData(t *testing.T) *RestAPI {
	t.Helper()
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			headwayAgencyID + ",Headway Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			headwayRouteID + "," + headwayAgencyID + ",H,Late Shuttle,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"daily,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"downtown,Downtown,47.60,-122.33\n" +
			"northgate,Northgate,47.70,-122.32\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"line,47.60,-122.33,1\nline,47.70,-122.32,2\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,block_id,shape_id\n" +
			headwayRouteID + ",daily," + headwayTripID + ",Northgate,,line\n" +
			headwayRouteID + ",daily," + headwayBlockTripID + ",Northgate,mixed-block,line\n" +
			headwayRouteID + ",daily," + timetableTripID + ",Northgate,,line\n" +
			headwayRouteID + ",daily," + timetableBlockTrip + ",Northgate,mixed-block,line\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			headwayTripID + ",06:00:00,06:00:00,downtown,1\n" +
			headwayTripID + ",06:15:00,06:15:00,northgate,2\n" +
			headwayBlockTripID + ",06:00:00,06:00:00,downtown,1\n" +
			headwayBlockTripID + ",06:15:00,06:15:00,northgate,2\n" +
			timetableTripID + ",05:50:00,05:50:00,downtown,1\n" +
			timetableTripID + ",06:20:00,06:20:00,northgate,2\n" +
			timetableBlockTrip + ",07:00:00,07:00:00,downtown,1\n" +
			timetableBlockTrip + ",07:15:00,07:15:00,northgate,2\n",
		"frequencies.txt": "trip_id,start_time,end_time,headway_secs,exact_times\n" +
			headwayTripID + ",23:00:00,25:00:00,600,0\n" +
			headwayBlockTripID + ",23:00:00,25:00:00,600,0\n",
	}
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)),
		"overnight-headway-fixture.zip", files)
}

// TestFrequencyTrips_FollowTheirWindows checks that trips-for-route and
// trips-for-location list a frequency-based trip while one of its runs can be in
// progress, not at its template stop times, and that both and trip-details give it
// the service date its window belongs to.
func TestFrequencyTrips_FollowTheirWindows(t *testing.T) {
	api := createTestApiWithOvernightHeadwayData(t)
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	june12 := time.Date(2025, 6, 12, 0, 0, 0, 0, losAngeles)
	june13 := june12.AddDate(0, 0, 1)
	headwayTrips := map[string]time.Time{headwayTripID: june12, headwayBlockTripID: june12}
	tests := []struct {
		name string
		at   time.Time
		// want maps each listed trip to its service date.
		want map[string]time.Time
	}{
		{"template time, no window open", june12.Add(6*time.Hour + 5*time.Minute), map[string]time.Time{timetableTripID: june12}},
		{"timetable trip of the mixed block", june12.Add(7*time.Hour + 5*time.Minute), map[string]time.Time{timetableBlockTrip: june12}},
		{"before the window", june12.Add(22*time.Hour + 55*time.Minute), nil},
		{"window open", june12.Add(23*time.Hour + 5*time.Minute), headwayTrips},
		{"window open after midnight", june13.Add(20 * time.Minute), headwayTrips},
		{"last run after the window", june13.Add(time.Hour + 10*time.Minute), headwayTrips},
		{"after the last run", june13.Add(time.Hour + 20*time.Minute), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lists := map[string]string{
				"trips-for-route": fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&time=%d",
					utils.FormCombinedID(headwayAgencyID, headwayRouteID), tt.at.UnixMilli()),
				"trips-for-location": fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=47.65&lon=-122.325&latSpan=0.2&lonSpan=0.2&time=%d",
					tt.at.UnixMilli()),
			}
			want := make(map[string]int64, len(tt.want))
			for tripID, serviceDate := range tt.want {
				want[utils.FormCombinedID(headwayAgencyID, tripID)] = serviceDate.UnixMilli()
			}
			for endpoint, url := range lists {
				resp, model := callAPIHandler[TripsForRouteResponse](t, api, url)
				require.Equal(t, http.StatusOK, resp.StatusCode, endpoint)
				got := make(map[string]int64, len(model.Data.List))
				for _, entry := range model.Data.List {
					got[entry.TripId] = entry.ServiceDate
				}
				assert.Equal(t, want, got, endpoint)
			}

			resp, details := callAPIHandler[TripDetailsResponse](t, api, fmt.Sprintf(
				"/api/where/trip-details/%s.json?key=TEST&time=%d", utils.FormCombinedID(headwayAgencyID, headwayTripID), tt.at.UnixMilli()))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			serviceDate, running := tt.want[headwayTripID]
			assert.Equal(t, running, details.Data.Entry.Status != nil, "trip-details status present")
			if running {
				assert.Equal(t, serviceDate.UnixMilli(), details.Data.Entry.ServiceDate.UnixMilli(), "trip-details")
			}
		})
	}
}
