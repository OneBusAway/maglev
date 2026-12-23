package restapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

func TestShouldIncludeReferences(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		expected bool
	}{
		{
			name:     "omitted parameter defaults to true",
			url:      "/api/where/route/1.json?key=TEST",
			expected: true,
		},
		{
			name:     "empty value returns false",
			url:      "/api/where/route/1.json?key=TEST&includeReferences=",
			expected: false,
		},
		{
			name:     "bare parameter returns false",
			url:      "/api/where/route/1.json?key=TEST&includeReferences",
			expected: false,
		},
		{
			name:     "explicit true returns true",
			url:      "/api/where/route/1.json?key=TEST&includeReferences=true",
			expected: true,
		},
		{
			name:     "explicit false returns false",
			url:      "/api/where/route/1.json?key=TEST&includeReferences=false",
			expected: false,
		},
		{
			name:     "garbage string defaults to true",
			url:      "/api/where/route/1.json?key=TEST&includeReferences=banana",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.url, nil)
			actual, errors := ShouldIncludeReferences(req, nil)
			assert.Equal(t, strings.Contains(tt.url, "banana"), len(errors) > 0)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestBuildReferencedTrips_CrossAgencyRouteID(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Agency One,http://agency1.com,America/Los_Angeles\n" +
			"A2,Agency Two,http://agency2.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r100,A1,100-A1,Route 100 For Agency 1,3\n" +
			"r300,A2,300-A2,Route 300 For Agency 2,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,37.7749,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"r100,svc1,t1,Headsign,0\n" +
			"r300,svc1,t2,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s1,2\n" +
			"t2,09:00:00,09:00:00,s1,1\n" +
			"t2,09:05:00,09:05:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "cross-agency-referenced-trips.zip", files)
	ctx := context.Background()

	trips, err := api.buildReferencedTrips(ctx, "A1", []string{"A1_t2"})
	require.NoError(t, err)
	require.Len(t, trips, 1)

	// The linked trip runs on A2's route, so its routeId has to carry A2 for the
	// reference to resolve, even though the request was scoped to A1.
	assert.Equal(t, "A2_r300", trips[0].RouteID)

	refs := &models.ReferencesModel{Trips: []models.Trip{*trips[0]}}
	require.NoError(t, api.references().AppendTripRouteReferences(ctx, refs, "A1"))
	require.Len(t, refs.Routes, 1)
	assert.Equal(t, trips[0].RouteID, refs.Routes[0].ID)
}

func TestEndpoints_ReferencesNeverContainNullArrays(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	// Endpoints tested with empty, missing, or standard queries to verify reference arrays.
	// Uses key=org.onebusaway.iphone because it is exempt from rate limits (the "TEST" key
	// is capped at 5 requests/sec).
	endpoints := []struct {
		name string
		url  string
	}{
		{
			name: "search/route with no matches",
			url:  "/api/where/search/route.json?key=org.onebusaway.iphone&input=nomatchxyz999",
		},
		{
			name: "search/stop with no matches",
			url:  "/api/where/search/stop.json?key=org.onebusaway.iphone&input=nomatchxyz999",
		},
		{
			name: "stops-for-location empty area",
			url:  "/api/where/stops-for-location.json?key=org.onebusaway.iphone&lat=0.0&lon=0.0&latSpan=0.01&lonSpan=0.01",
		},
		{
			name: "stops-for-agency",
			url:  "/api/where/stops-for-agency/25.json?key=org.onebusaway.iphone",
		},
		{
			name: "routes-for-agency",
			url:  "/api/where/routes-for-agency/25.json?key=org.onebusaway.iphone",
		},
		{
			name: "agency by ID",
			url:  "/api/where/agency/25.json?key=org.onebusaway.iphone",
		},
	}

	for _, tt := range endpoints {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Get(server.URL + tt.url)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, http.StatusOK, resp.StatusCode)

			var body map[string]any
			err = json.NewDecoder(resp.Body).Decode(&body)
			require.NoError(t, err)

			data, ok := body["data"].(map[string]any)
			require.True(t, ok, "response should have a data object")

			refs, ok := data["references"].(map[string]any)
			require.True(t, ok, "response should have a references object")

			// The 6 required reference lists per OpenAPI schema
			expectedLists := []string{"agencies", "routes", "situations", "stopTimes", "stops", "trips"}
			for _, listName := range expectedLists {
				val, exists := refs[listName]
				assert.True(t, exists, "references.%s should exist in response", listName)
				assert.NotNil(t, val, "references.%s must serialize as [] and not null", listName)
			}
		})
	}
}
