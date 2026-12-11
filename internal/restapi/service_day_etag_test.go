package restapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScheduleETag_ExplicitDateVariesPerDate pins #2388: the schedule endpoints
// answer with a different timetable per date, so the validator has to name the
// date. A conditional request for another date must not get a 304.
func TestScheduleETag_ExplicitDateVariesPerDate(t *testing.T) {
	api := createTestApi(t)
	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	tests := []struct {
		name     string
		friday   string
		saturday string
	}{
		{
			name:     "schedule-for-stop",
			friday:   "/api/where/schedule-for-stop/25_1033.json?key=TEST&date=2025-06-13",
			saturday: "/api/where/schedule-for-stop/25_1033.json?key=TEST&date=2025-06-14",
		},
		{
			name:     "schedule-for-route",
			friday:   "/api/where/schedule-for-route/25_151.json?key=TEST&date=2025-06-13",
			saturday: "/api/where/schedule-for-route/25_151.json?key=TEST&date=2025-06-14",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, fridayETag := scheduleGetWithETag(t, server.URL+tt.friday, "")
			require.Equal(t, http.StatusOK, status)
			require.Contains(t, fridayETag, "-20250613", "the validator names the requested date")

			status, saturdayETag := scheduleGetWithETag(t, server.URL+tt.saturday, fridayETag)
			assert.Equal(t, http.StatusOK, status, "another date's validator must not return 304")
			assert.Contains(t, saturdayETag, "-20250614")
		})
	}
}

// TestStopsForRouteETag_VariesByServiceDay pins the stops-for-route half of
// #2388: the response is filtered to the service day of the requested time, so
// that day belongs in the validator.
func TestStopsForRouteETag_VariesByServiceDay(t *testing.T) {
	api := createTestApi(t)
	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	// 2025-06-13T15:00Z is 08:00 in the agency's zone, inside the feed's service
	// window. time=0 is 1970, which is 1969-12-31 in the agency zone, a day with no service.
	const (
		inService  = "/api/where/stops-for-route/25_151.json?key=TEST&time=1749826800000"
		sameDay    = "/api/where/stops-for-route/25_151.json?key=TEST&time=1749830400000"
		noService  = "/api/where/stops-for-route/25_151.json?key=TEST&time=0"
		withoutDay = "/api/where/stops-for-route/25_151.json?key=TEST"
	)

	status, inServiceETag := scheduleGetWithETag(t, server.URL+inService, "")
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, inServiceETag, "-20250613", "the validator names the service day of time")

	status, noServiceETag := scheduleGetWithETag(t, server.URL+noService, inServiceETag)
	assert.Equal(t, http.StatusOK, status, "another service day's validator must not return 304")
	assert.Contains(t, noServiceETag, "-19691231")

	status, _ = scheduleGetWithETag(t, server.URL+sameDay, inServiceETag)
	assert.Equal(t, http.StatusNotModified, status, "the same service day still revalidates")

	// With no time the handler returns stops across every service date, so the
	// static feed ETag is the whole representation.
	status, noTimeETag := scheduleGetWithETag(t, server.URL+withoutDay, "")
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, noTimeETag, "-20250613")
	assert.NotContains(t, noTimeETag, "-19691231")
}
