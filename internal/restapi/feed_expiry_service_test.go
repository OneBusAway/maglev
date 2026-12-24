package restapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

func expiryFixtureFiles() map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nMetro,Metro,https://example.com,UTC\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_long_name,route_type\nr,Metro,1,Local,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,1,1,20261201,20261216\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,t\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\na,First,47.60,-122.30\nb,Middle,47.61,-122.30\nc,Last,47.62,-122.30\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt,08:00:00,08:00:00,a,10\nt,08:10:00,08:10:00,b,20\nt,08:20:00,08:20:00,c,30\n",
	}
}

func TestFeedExpiryIgnoresServicesWithoutTrips(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name            string
		unusedCalendar  string
		unusedException string
	}{
		{name: "control"},
		{name: "future regular service without trips", unusedCalendar: "unused,1,1,1,1,1,1,1,20261217,20261231\n"},
		{name: "future added date without trips", unusedException: "unused,20261231,1\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := expiryFixtureFiles()
			files["calendar.txt"] += tt.unusedCalendar
			if tt.unusedException != "" {
				files["calendar_dates.txt"] = "service_id,date,exception_type\n" + tt.unusedException
			}
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "unused-calendar.zip", files)
			trips, err := api.GtfsManager.GetTrips(t.Context(), 10)
			require.NoError(t, err)
			require.Len(t, trips, 1)
			require.Equal(t, "s", trips[0].ServiceID)

			healthResp, health := callAPIHandler[HealthResponse](t, api, "/healthz")
			require.Equal(t, http.StatusOK, healthResp.StatusCode)
			routeResp, _ := callAPIHandler[EntryResponse[models.Route]](t, api, "/api/where/route/Metro_r.json?key=TEST")
			require.Equal(t, http.StatusOK, routeResp.StatusCode)
			assert.True(t, health.DataExpired)
			assert.Equal(t, "2026-12-16T23:59:59Z", health.FeedExpiresAt)
			assert.Equal(t, "true", routeResp.Header.Get("X-Data-Expired"))
		})
	}
}
