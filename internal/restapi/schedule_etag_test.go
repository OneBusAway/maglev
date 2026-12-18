package restapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

// scheduleGetWithETag performs a GET, sending ifNoneMatch when it is non-empty,
// and returns the status and the ETag the server answers with.
func scheduleGetWithETag(t *testing.T, serverURL, ifNoneMatch string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, serverURL, nil)
	require.NoError(t, err)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("ETag")
}

// TestScheduleETag_OmittedDateRevalidatesAfterMidnight pins #1514: a conditional
// request for the implicit (today's) schedule must not validate yesterday's
// response once the agency-local service day has rolled over.
func TestScheduleETag_OmittedDateRevalidatesAfterMidnight(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	friday := time.Date(2025, time.June, 13, 23, 30, 0, 0, la)
	saturday := time.Date(2025, time.June, 14, 0, 30, 0, 0, la)

	endpoints := []string{
		"/api/where/schedule-for-stop/25_1033.json?key=TEST",
		"/api/where/schedule-for-route/25_151.json?key=TEST",
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint, func(t *testing.T) {
			mockClock := clock.NewMockClock(friday)
			api := createTestApiWithClock(t, mockClock)
			server := httptest.NewServer(api.SetupAPIRoutes())
			defer server.Close()

			status, fridayETag := scheduleGetWithETag(t, server.URL+endpoint, "")
			require.Equal(t, http.StatusOK, status)
			require.Contains(t, fridayETag, "-20250613", "the validator carries Friday's service day")

			mockClock.Set(saturday)
			status, saturdayETag := scheduleGetWithETag(t, server.URL+endpoint, fridayETag)
			assert.Equal(t, http.StatusOK, status, "yesterday's validator must not return 304")
			assert.Contains(t, saturdayETag, "-20250614", "the validator carries Saturday's service day")
		})
	}
}

// TestScheduleETag_ExplicitDateKeepsValidator checks that an explicit date still
// validates on the static feed's ETag, since its response does not depend on the clock.
func TestScheduleETag_ExplicitDateKeepsValidator(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	friday := time.Date(2025, time.June, 13, 23, 30, 0, 0, la)
	saturday := time.Date(2025, time.June, 14, 0, 30, 0, 0, la)

	mockClock := clock.NewMockClock(friday)
	api := createTestApiWithClock(t, mockClock)
	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	url := fmt.Sprintf("%s/api/where/schedule-for-stop/25_1033.json?key=TEST&date=2025-06-13", server.URL)
	status, etag := scheduleGetWithETag(t, url, "")
	require.Equal(t, http.StatusOK, status)

	mockClock.Set(saturday)
	status, _ = scheduleGetWithETag(t, url, etag)
	assert.Equal(t, http.StatusNotModified, status, "an explicit date validates on the static ETag")
}

// TestScheduleETag_DifferentExplicitDatesDoNotReturn304 verifies #2388:
// schedule-for-stop and schedule-for-route must include the requested date in
// their ETag so a conditional request for a different date does not return 304.
func TestScheduleETag_DifferentExplicitDatesDoNotReturn304(t *testing.T) {
	endpoints := []string{
		"/api/where/schedule-for-stop/25_1033.json?key=TEST",
		"/api/where/schedule-for-route/25_151.json?key=TEST",
	}
	for _, endpoint := range endpoints {
		t.Run(endpoint, func(t *testing.T) {
			api := createTestApi(t)
			server := httptest.NewServer(api.SetupAPIRoutes())
			defer server.Close()

			status, day1ETag := scheduleGetWithETag(t, server.URL+endpoint+"&date=2025-06-13", "")
			require.Equal(t, http.StatusOK, status)
			require.Contains(t, day1ETag, "-20250613")

			status, day2ETag := scheduleGetWithETag(t, server.URL+endpoint+"&date=2025-06-14", day1ETag)
			assert.Equal(t, http.StatusOK, status, "validator from 2025-06-13 must not return 304 for 2025-06-14")
			assert.NotEqual(t, day1ETag, day2ETag)
			assert.Contains(t, day2ETag, "-20250614")
		})
	}
}

// TestStopsForRouteETag_DifferentServiceDaysDoNotReturn304 verifies #2388:
// stops-for-route varies by the service day resolved from `time`, so requests
// on different service days must produce distinct ETags and not return 304,
// while two timestamps on the same service day still revalidate with 304.
func TestStopsForRouteETag_DifferentServiceDaysDoNotReturn304(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	api := createTestApi(t)
	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	day1Morning := time.Date(2025, time.June, 13, 8, 0, 0, 0, la).UnixMilli()
	day1Evening := time.Date(2025, time.June, 13, 20, 0, 0, 0, la).UnixMilli()
	day2Morning := time.Date(2025, time.June, 14, 8, 0, 0, 0, la).UnixMilli()

	base := server.URL + "/api/where/stops-for-route/25_151.json?key=TEST"

	status, day1ETag := scheduleGetWithETag(t, fmt.Sprintf("%s&time=%d", base, day1Morning), "")
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, day1ETag, "-20250613")

	status, _ = scheduleGetWithETag(t, fmt.Sprintf("%s&time=%d", base, day1Evening), day1ETag)
	assert.Equal(t, http.StatusNotModified, status, "same service day should return 304")

	status, day2ETag := scheduleGetWithETag(t, fmt.Sprintf("%s&time=%d", base, day2Morning), day1ETag)
	assert.Equal(t, http.StatusOK, status, "validator from 2025-06-13 must not return 304 for 2025-06-14")
	assert.NotEqual(t, day1ETag, day2ETag)
	assert.Contains(t, day2ETag, "-20250614")
}
