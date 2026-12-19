package restapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

// An inverted calendar row plans no regular service, so it must not stretch the
// route's planned span: a date after the last real service is out of range, not a
// day with no trips.
func TestScheduleForRouteHandler_InvertedCalendarRowKeepsSpan(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"ic-agency,Test Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_type\n" +
			"ic-route,ic-agency,IC,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"cal-ok,1,1,1,1,1,0,0,20240101,20251231\n" +
			"cal-bad,1,1,1,1,1,0,0,20290101,20281231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"ic-stop-1,Stop One,37.7749,-122.4194\n" +
			"ic-stop-2,Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"ic-route,cal-ok,ic-trip-1\n" +
			"ic-route,cal-bad,ic-trip-2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"ic-trip-1,08:00:00,08:00:00,ic-stop-1,1\n" +
			"ic-trip-1,08:10:00,08:10:00,ic-stop-2,2\n" +
			"ic-trip-2,09:00:00,09:00:00,ic-stop-1,1\n" +
			"ic-trip-2,09:10:00,09:10:00,ic-stop-2,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "inverted-calendar.zip", files)
	defer api.Shutdown()

	// 2026-06-01 is after the last real service (2025-12-31) and inside the span
	// the inverted row would create (2028-12-31).
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("ic-agency_ic-route", "2026-06-01"))
	assertScheduleErr(t, resp, model, 200, "ServiceDateOutOfRange")
	assert.Empty(t, model.Data.Entry.ServiceIDs)

	// A date inside the real service still answers normally.
	resp, model = callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("ic-agency_ic-route", "2025-06-02"))
	require.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, 200, model.Code)
	assert.NotEmpty(t, model.Data.Entry.ServiceIDs)
}
