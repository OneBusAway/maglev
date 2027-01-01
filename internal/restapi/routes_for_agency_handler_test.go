package restapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/restapi/testdata"
)

func TestRoutesForAgencyHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/25.json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestRoutesForAgencyHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/25.json?key=TEST")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	assert.ElementsMatch(t, testdata.RabaRoutes, model.Data.List)
	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
}

func TestRoutesForAgencyHandlerInvalidID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	malformedID := "11%0910"
	endpoint := "/api/where/routes-for-agency/" + malformedID + ".json?key=TEST"

	resp, model := callAPIHandler[RoutesResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "Status code should be 400 Bad Request")
	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Contains(t, model.Text, "invalid")
}

func TestRoutesForAgencyHandlerNonExistentAgency(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/non-existent-agency.json?key=TEST")

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
	assert.Equal(t, "resource not found", model.Text)
}

func TestRoutesForAgencyHandlerReturnsCompoundRouteIDs(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/25.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List)

	for _, route := range model.Data.List {
		assert.True(t, strings.HasPrefix(route.ID, "25_"), "route id must be in {agencyId}_{routeId} format")
	}
}

func TestRoutesForAgencyHandlerIncludeReferencesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api,
		"/api/where/routes-for-agency/25.json?key=TEST&includeReferences=false")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.ElementsMatch(t, testdata.RabaRoutes, model.Data.List, "list must still be populated")
	assert.Empty(t, model.Data.References.Agencies, "references must be suppressed when includeReferences=false")
}

func TestRoutesForAgencyHandlerIncludeReferencesDefault(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api,
		"/api/where/routes-for-agency/25.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies,
		"references default to populated when includeReferences is absent")
}

// TestRoutesForAgencyHandler_LimitExceededAlwaysFalse verifies the endpoint
// returns all routes with limitExceeded=false (no result cap).
func TestRoutesForAgencyHandler_LimitExceededAlwaysFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/25.json?key=TEST")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, model.Data.LimitExceeded, "limitExceeded must always be false")
	assert.ElementsMatch(t, testdata.RabaRoutes, model.Data.List, "all matching routes must be returned")
}

// TestRoutesForAgencyHandler_IgnoresPaginationParams verifies that limit, maxCount,
// and offset do not truncate the result; all routes are returned.
func TestRoutesForAgencyHandler_IgnoresPaginationParams(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[RoutesResponse](t, api,
		"/api/where/routes-for-agency/25.json?key=TEST&limit=5&maxCount=1&offset=1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, model.Data.LimitExceeded, "limitExceeded must remain false")
	assert.ElementsMatch(t, testdata.RabaRoutes, model.Data.List, "pagination params must not truncate the result")
}

// TestRoutesForAgencyHandler_EmptyListOmitsAgencyReference verifies that an
// agency with no routes returns an empty list and an empty references.agencies
// array, matching Java's BeanFactoryV2 and vehicles-for-agency.
func TestRoutesForAgencyHandler_EmptyListOmitsAgencyReference(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Agency One,http://agency1.com,America/Los_Angeles\n" +
			"A2,Agency Two,http://agency2.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r100,A1,100,Route 100,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop One,37.7749,-122.4194\n" +
			"s2,Stop Two,37.7750,-122.4195\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"r100,svc1,t1,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s2,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "empty-agency-routes.zip", files)

	resp, model := callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/A2.json?key=TEST")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Empty(t, model.Data.List)
	assert.Empty(t, model.Data.References.Agencies, "empty list must not include agency in references")

	resp, model = callAPIHandler[RoutesResponse](t, api, "/api/where/routes-for-agency/A1.json?key=TEST")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Len(t, model.Data.List, 1)
	require.Len(t, model.Data.References.Agencies, 1)
	assert.Equal(t, "A1", model.Data.References.Agencies[0].ID)
}
