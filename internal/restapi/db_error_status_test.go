package restapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

// apiWithClosedDB builds an API over its own in-memory database and then closes
// it, so every query fails with something that is not sql.ErrNoRows. It
// deliberately does not use createTestApi, whose GTFS manager is shared across
// the whole package and must not be closed.
func apiWithClosedDB(t *testing.T) *RestAPI {
	t.Helper()
	manager := newTestManagerNoData(t)
	manager.MarkReady()
	require.NoError(t, manager.GtfsDB.Close())

	application := &app.Application{
		Config: appconf.Config{
			Env:       appconf.EnvFlagToEnvironment("test"),
			ApiKeys:   []string{"TEST"},
			RateLimit: 100,
		},
		GtfsManager: manager,
		Clock:       clock.RealClock{},
	}
	api := NewRestAPI(application)
	return api
}

// CONTRIBUTING.md asks handlers to distinguish "not found" from "the query
// itself failed", so a database failure must not be reported to the client as a
// missing entity.
func TestDatabaseFailureIsNotReportedAsNotFound(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
	}{
		{name: "shapes", endpoint: shapeURL("agency_shape")},
		{name: "schedule-for-route", endpoint: scheduleForRouteURL("agency_route", "")},
		{name: "trip", endpoint: tripURL("agency_trip")},
		{name: "trip-details", endpoint: "/api/where/trip-details/agency_trip.json?key=TEST"},
		{name: "stop", endpoint: stopURL("agency_stop")},
		{name: "schedule-for-stop", endpoint: "/api/where/schedule-for-stop/agency_stop.json?key=TEST"},
		{name: "stops-for-route", endpoint: "/api/where/stops-for-route/agency_route.json?key=TEST"},
		{name: "arrivals-and-departures-for-stop", endpoint: "/api/where/arrivals-and-departures-for-stop/agency_stop.json?key=TEST"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[models.ResponseModel](t, apiWithClosedDB(t), tt.endpoint)

			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, http.StatusInternalServerError, model.Code)
		})
	}
}

// Subsequent lookups that follow an initial successful check (e.g., GetAgency or
// GetBlockDetails) must also report database failures as 500 rather than
// 404. We drop the downstream table on a RABA fixture so the initial lookup
// succeeds and only the second lookup encounters the database failure.
func TestSubsequentDatabaseFailureIsNotReportedAsNotFound(t *testing.T) {
	tests := []struct {
		name      string
		dropTable string
		endpoint  string
	}{
		{
			name:      "stops-for-route",
			dropTable: "routes",
			endpoint:  "/api/where/stops-for-route/25_151.json?key=TEST",
		},
		{
			name:      "schedule-for-stop",
			dropTable: "stops",
			endpoint:  "/api/where/schedule-for-stop/25_4062.json?key=TEST",
		},
		{
			name:      "block",
			dropTable: "stop_routes",
			endpoint:  blockURL("25_1"),
		},
		{
			name:      "routes-for-location text search",
			dropTable: "routes_fts",
			endpoint:  "/api/where/routes-for-location.json?lat=40.589123&lon=-122.390830&radius=5000&query=Redding&key=TEST",
		},
		// The stored agency bounds are read after the main query, so a failed read
		// must not be reported as "in range" or as an agency with no coverage.
		{
			name:      "agencies-with-coverage bounds",
			dropTable: "agency_region_bounds",
			endpoint:  "/api/where/agencies-with-coverage.json?key=TEST",
		},
		{
			name:      "routes-for-location bounds",
			dropTable: "agency_region_bounds",
			endpoint:  "/api/where/routes-for-location.json?lat=40.589123&lon=-122.390830&radius=5000&key=TEST",
		},
		{
			name:      "stops-for-location bounds",
			dropTable: "agency_region_bounds",
			endpoint:  "/api/where/stops-for-location.json?lat=40.589123&lon=-122.390830&radius=5000&key=TEST",
		},
		{
			name:      "trips-for-location bounds",
			dropTable: "agency_region_bounds",
			endpoint:  "/api/where/trips-for-location.json?lat=40.589123&lon=-122.390830&latSpan=0.05&lonSpan=0.05&key=TEST",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithFeed(t, models.GetFixturePath(t, "raba.zip"))
			_, err := api.GtfsManager.GtfsDB.DB.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DROP TABLE "+tt.dropTable)
			require.NoError(t, err)

			resp, model := callAPIHandler[models.ResponseModel](t, api, tt.endpoint)

			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, http.StatusInternalServerError, model.Code)
		})
	}
}

func TestLocationSpatialQueryFailure(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "raba.zip"))
	api.Clock = clock.NewMockClock(arrivalsTestClock)

	req := httptest.NewRequest(http.MethodGet, arrivalsForLocationURL(arrivalsForLocationCenter), nil)
	params, fieldErrors := api.parseArrivalsForLocationParams(req)
	require.Empty(t, fieldErrors)
	stops, err := api.GtfsManager.GetStopsInBounds(t.Context(), params.Location, 0, true)
	require.NoError(t, err)
	require.NotEmpty(t, stops)
	agencies, err := api.agenciesForStops(t.Context(), stops)
	require.NoError(t, err)

	// Break only spatial queries, leaving agency and other lookups operational.
	// This fixture has its own database; the shared RABA database stays intact.
	_, err = api.GtfsManager.GtfsDB.DB.ExecContext(t.Context(), "DROP TABLE stops_rtree")
	require.NoError(t, err)

	tests := []struct {
		name     string
		endpoint string
	}{
		{
			name:     "arrivals-and-departures-for-location",
			endpoint: arrivalsForLocationURL(arrivalsForLocationCenter),
		},
		{
			name:     "arrivals-and-departures-for-location with emptyReturnsNotFound",
			endpoint: arrivalsForLocationURL(arrivalsForLocationCenter) + "&emptyReturnsNotFound=true",
		},
		{
			name:     "trips-for-location",
			endpoint: tripsForLocationURL(0.1, 0.1),
		},
		{
			name:     "routes-for-location",
			endpoint: "/api/where/routes-for-location.json?lat=40.589123&lon=-122.390830&radius=5000&key=TEST",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[models.ResponseModel](t, api, tt.endpoint)
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, http.StatusInternalServerError, model.Code)
			assert.Equal(t, "internal server error", model.Text)
		})
	}

	t.Run("nearby stops", func(t *testing.T) {
		nearby, err := api.nearbyStopsForLocation(t.Context(), stops, agencies, params)
		require.ErrorContains(t, err, "stops_rtree")
		assert.Nil(t, nearby)
	})
}

// TestStopsForLocationRoutesQueryFailure verifies that a database failure during
// route reference lookup returns an internal server error response.
func TestStopsForLocationRoutesQueryFailure(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "raba.zip"))
	api.Clock = clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))

	// Break ListRoutes by renaming a column it selects, leaving other queries operational.
	_, err := api.GtfsManager.GtfsDB.DB.ExecContext(t.Context(),
		`ALTER TABLE routes RENAME COLUMN continuous_pickup TO continuous_pickup_broken`)
	require.NoError(t, err)

	endpoint := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500"
	resp, model := callAPIHandler[models.ResponseModel](t, api, endpoint)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, http.StatusInternalServerError, model.Code)
	assert.Equal(t, "internal server error", model.Text)
}
