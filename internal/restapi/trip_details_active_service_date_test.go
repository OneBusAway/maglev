package restapi

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// Night-trip fixture: one daily trip from 23:30:00 to 24:40:00, so between
// midnight and 00:40 the running instance belongs to the previous service date.
const (
	nightAgencyID = "night-agency"
	nightTripID   = "night-trip"
)

// createTestApiWithNightTripData builds the night-trip fixture in timezone,
// running on the calendar.txt weekday flags given (Monday first).
func createTestApiWithNightTripData(t *testing.T, timezone, weekdays string) *RestAPI {
	t.Helper()
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			nightAgencyID + ",Night Agency,http://example.com," + timezone + "\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"night-route," + nightAgencyID + ",N1,Night Owl,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"night-service," + weekdays + ",20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign\n" +
			"night-route,night-service," + nightTripID + ",Northgate\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"night-downtown,Downtown,47.60,-122.33\n" +
			"night-northgate,Northgate,47.70,-122.32\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			nightTripID + ",23:30:00,23:30:00,night-downtown,1\n" +
			nightTripID + ",24:40:00,24:40:00,night-northgate,2\n",
	}
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)),
		"night-trip-fixture.zip", files)
}

// TestTripDetailsHandler_OmittedServiceDateResolvesRunningInstance covers a
// request without serviceDate or vehicleId: the response should describe the
// instance running at the query time, which after midnight belongs to the
// previous service date, and keep the query day when no instance is running.
func TestTripDetailsHandler_OmittedServiceDateResolvesRunningInstance(t *testing.T) {
	api := createTestApiWithNightTripData(t, "America/Los_Angeles", "1,1,1,1,1,1,1")
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	june12 := time.Date(2025, 6, 12, 0, 0, 0, 0, losAngeles)
	june13 := time.Date(2025, 6, 13, 0, 0, 0, 0, losAngeles)
	tests := []struct {
		name            string
		queryTime       time.Time
		wantServiceDate time.Time
		wantStatus      bool
	}{
		{name: "after midnight the previous day's instance is running", queryTime: june13.Add(20 * time.Minute), wantServiceDate: june12, wantStatus: true},
		{name: "before midnight the same day's instance is running", queryTime: june12.Add(23*time.Hour + 40*time.Minute), wantServiceDate: june12, wantStatus: true},
		{name: "no instance running keeps the query day", queryTime: june13.Add(12 * time.Hour), wantServiceDate: june13, wantStatus: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tripID := utils.FormCombinedID(nightAgencyID, nightTripID)
			url := "/api/where/trip-details/" + tripID + ".json?key=TEST&includeStatus=true&time=" +
				strconv.FormatInt(tt.queryTime.UnixMilli(), 10)
			resp, model := callAPIHandler[TripDetailsResponse](t, api, url)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			entry := model.Data.Entry
			assert.Equal(t, tt.wantServiceDate.UnixMilli(), entry.ServiceDate.UnixMilli())
			assert.Equal(t, tt.wantStatus, entry.Status != nil, "status present")
		})
	}
}

// TestTripDetailsHandler_OmittedServiceDateOnDayWithoutMidnight covers the
// query-day fallback on 2025-09-07 in America/Santiago, where clocks jump from
// 00:00 to 01:00. A Sunday-only night trip has no instance running at 01:20
// (Saturday's service is inactive, Sunday's starts at 23:30), so the response
// keeps the query day, September 7, rather than the day before.
func TestTripDetailsHandler_OmittedServiceDateOnDayWithoutMidnight(t *testing.T) {
	api := createTestApiWithNightTripData(t, "America/Santiago", "0,0,0,0,0,0,1")
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)

	queryTime := time.Date(2025, 9, 7, 1, 20, 0, 0, santiago)
	tripID := utils.FormCombinedID(nightAgencyID, nightTripID)
	url := "/api/where/trip-details/" + tripID + ".json?key=TEST&includeStatus=true&time=" +
		strconv.FormatInt(queryTime.UnixMilli(), 10)
	resp, model := callAPIHandler[TripDetailsResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	september7 := servicedate.Date{Year: 2025, Month: time.September, Day: 7}
	assert.Equal(t, september7.Midnight(santiago).UnixMilli(), model.Data.Entry.ServiceDate.UnixMilli())
	assert.Nil(t, model.Data.Entry.Status)
}
