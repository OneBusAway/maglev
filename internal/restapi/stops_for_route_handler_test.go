package restapi

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/restapi/testdata"
)

func TestStopsForRouteHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	entry := model.Data.Entry
	assert.Equal(t, testdata.Route1.ID, entry.RouteID)

	// Entry-level polylines are an independent merge over both direction shapes
	// (shared undirected edge set), so opposite directions that retrace the same
	// track de-overlap into multiple segments.
	assert.Len(t, entry.Polylines, 21)
	assert.Equal(t, 47, entry.Polylines[0].Length)
	assert.Equal(t, "", entry.Polylines[0].Levels)
	assert.Contains(t, entry.Polylines[0].Points, "_luvFxw_jV")

	assert.Len(t, entry.StopIds, 39)

	require.Len(t, entry.StopGroupings, 1)
	grouping := entry.StopGroupings[0]
	assert.True(t, grouping.Ordered)
	assert.Equal(t, "direction", grouping.Type)

	require.Len(t, grouping.StopGroups, 2)

	// Both RABA directions share the headsign "Shasta Lake", so each group's
	// name is disambiguated with its direction id (and the sort is deterministic).
	outbound := grouping.StopGroups[0]
	assert.Equal(t, "0", outbound.ID)
	assert.Equal(t, "Shasta Lake - 0", outbound.Name.Name)
	assert.Equal(t, "destination", outbound.Name.Type)
	assert.Equal(t, []string{"Shasta Lake - 0"}, outbound.Name.Names)
	assert.Len(t, outbound.StopIds, 21)
	// Direction-0 shape retraces two of its own edges, splitting into 3 polylines.
	require.Len(t, outbound.Polylines, 3)
	assert.Equal(t, 47, outbound.Polylines[0].Length)
	assert.Equal(t, 31, outbound.Polylines[1].Length)
	assert.Equal(t, 162, outbound.Polylines[2].Length)
	assert.Contains(t, outbound.Polylines[0].Points, "_luvFxw_jV")

	inbound := grouping.StopGroups[1]
	assert.Equal(t, "1", inbound.ID)
	assert.Equal(t, "Shasta Lake - 1", inbound.Name.Name)
	assert.Equal(t, "destination", inbound.Name.Type)
	assert.Equal(t, []string{"Shasta Lake - 1"}, inbound.Name.Names)
	assert.Len(t, inbound.StopIds, 22)
	// Direction-1 shape retraces one of its own edges, splitting into 2 polylines.
	require.Len(t, inbound.Polylines, 2)
	assert.Equal(t, 23, inbound.Polylines[0].Length)
	assert.Equal(t, 208, inbound.Polylines[1].Length)

	refs := model.Data.References
	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, refs.Agencies)

	assert.Len(t, refs.Routes, len(testdata.RabaRoutes))
	assert.Len(t, refs.Stops, 39)
	assert.Empty(t, refs.Situations)
	assert.Empty(t, refs.StopTimes)
	assert.Empty(t, refs.Trips)
}

type routeShapeReadCounter struct {
	gtfsdb.DBTX
	reads int
}

func (db *routeShapeReadCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "-- name: GetShapeByID ") || strings.HasPrefix(query, "-- name: GetShapePointsByIDs ") {
		db.reads++
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

func TestStopsForRouteReadsShapesOnce(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "raba.zip"))
	db := &routeShapeReadCounter{DBTX: api.GtfsManager.GtfsDB.DB}
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(db)
	url := "/api/where/stops-for-route/25_15.json?key=TEST"

	response, model := callAPIHandler[StopsForRouteResponse](t, api, url)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.NotEmpty(t, model.Data.Entry.Polylines)
	require.NotEmpty(t, model.Data.Entry.StopGroupings[0].StopGroups[0].Polylines)
	assert.Equal(t, 1, db.reads)

	db.reads = 0
	response, model = callAPIHandler[StopsForRouteResponse](t, api, url+"&includePolylines=false")
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Empty(t, model.Data.Entry.Polylines)
	assert.Equal(t, 0, db.reads)
}

// TestStopsForRouteIncludeReferencesFalse verifies that includeReferences=false
// returns a references block that is present but empty.
func TestStopsForRouteIncludeReferencesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&includeReferences=false")

	refs := model.Data.References
	assert.Empty(t, refs.Agencies)
	assert.Empty(t, refs.Routes)
	assert.Empty(t, refs.Stops)
	assert.Empty(t, refs.Trips)
	assert.Empty(t, refs.Situations)
	assert.Empty(t, refs.StopTimes)

	// The entry payload is still populated.
	assert.Equal(t, testdata.Route1.ID, model.Data.Entry.RouteID)
	assert.NotEmpty(t, model.Data.Entry.StopIds)
}

// TestStopsForRouteIncludeReferencesDefault verifies that references are populated
// when includeReferences is omitted (defaults to true).
func TestStopsForRouteIncludeReferencesDefault(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST")

	refs := model.Data.References
	assert.NotEmpty(t, refs.Agencies)
	assert.NotEmpty(t, refs.Routes)
	assert.NotEmpty(t, refs.Stops)
}

// TestStopsForRouteIncludePolylinesDefault verifies that with includePolylines
// omitted (default true) the entry and every direction group carry polylines.
func TestStopsForRouteIncludePolylinesDefault(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST")

	entry := model.Data.Entry
	assert.NotEmpty(t, entry.Polylines, "default should return entry-level polylines")

	require.Len(t, entry.StopGroupings, 1)
	for _, g := range entry.StopGroupings[0].StopGroups {
		assert.NotEmpty(t, g.Polylines, "group %s should carry polylines by default", g.ID)
	}
}

// TestStopsForRouteIncludePolylinesFalse verifies that includePolylines=false
// empties both the entry-level and every group-level polylines, and that they
// serialize as [] (not null).
func TestStopsForRouteIncludePolylinesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&includePolylines=false")

	entry := model.Data.Entry
	assert.NotNil(t, entry.Polylines, "entry polylines should be [] not null")
	assert.Empty(t, entry.Polylines, "entry polylines should be empty when includePolylines=false")

	require.Len(t, entry.StopGroupings, 1)
	for _, g := range entry.StopGroupings[0].StopGroups {
		assert.NotNil(t, g.Polylines, "group %s polylines should be [] not null", g.ID)
		assert.Empty(t, g.Polylines, "group %s polylines should be empty when includePolylines=false", g.ID)
	}
}

func TestStopsForRouteEmptyBooleanFlags(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	for _, flag := range []string{"includeReferences", "includePolylines"} {
		t.Run(flag, func(t *testing.T) {
			endpoint := "/api/where/stops-for-route/" + testdata.Route1.ID + ".json?key=TEST&" + flag + "="
			resp, model := callAPIHandler[StopsForRouteResponse](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, model.Data.Entry.StopIds)
			if flag == "includeReferences" {
				assert.Empty(t, model.Data.References.Agencies)
				assert.Empty(t, model.Data.References.Routes)
				assert.Empty(t, model.Data.References.Stops)
				assert.NotEmpty(t, model.Data.Entry.Polylines)
				return
			}
			assert.NotEmpty(t, model.Data.References.Agencies)
			assert.Empty(t, model.Data.Entry.Polylines)
			require.NotEmpty(t, model.Data.Entry.StopGroupings)
			for _, group := range model.Data.Entry.StopGroupings[0].StopGroups {
				assert.Empty(t, group.Polylines)
			}
		})
	}
}

// TestStopsForRouteTimeFilter_ActiveDate verifies that supplying a time parameter
// restricts results to trips active on that service date.
func TestStopsForRouteTimeFilter_ActiveDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// 2025-01-06 is a Monday; RABA route 151 runs Mon–Fri (service c_1658_b_18260_d_31).
	_, model := callAPIHandler[StopsForRouteResponse](t, api,
		"/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&time=2025-01-06")

	entry := model.Data.Entry
	assert.NotEmpty(t, entry.StopIds, "weekday date should return stops")
	require.Len(t, entry.StopGroupings, 1)
	assert.NotEmpty(t, entry.StopGroupings[0].StopGroups, "weekday date should produce direction groups")
}

// TestStopsForRouteTimeFilter_NoServiceDate verifies that when the requested date
// has no active service the stop list and direction groups are empty, but the
// direction grouping element is still present.
func TestStopsForRouteTimeFilter_NoServiceDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// 2025-01-05 is a Sunday; RABA route 151 has no Sunday service.
	_, model := callAPIHandler[StopsForRouteResponse](t, api,
		"/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&time=2025-01-05")

	entry := model.Data.Entry
	assert.Empty(t, entry.StopIds, "no-service date should return empty stop list")
	require.Len(t, entry.StopGroupings, 1, "direction grouping element must still be present")
	assert.Empty(t, entry.StopGroupings[0].StopGroups, "no-service date should return empty direction groups")
}

// TestStopsForRouteReferencesQueriedRoute verifies that references.routes holds
// the queried route exactly once, including when no stops are returned, as
// Java's BeanFactoryV2.getStopsForRoute adds it before any stops.
func TestStopsForRouteReferencesQueriedRoute(t *testing.T) {
	tests := []struct {
		name      string
		query     string
		wantStops bool
	}{
		// 2025-01-06 is a Monday; RABA route 151 runs Mon–Fri.
		{name: "service date", query: "&time=2025-01-06", wantStops: true},
		// 2025-01-05 is a Sunday; RABA route 151 has no Sunday service.
		{name: "no-service date", query: "&time=2025-01-05", wantStops: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			_, model := callAPIHandler[StopsForRouteResponse](t, api,
				"/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST"+tt.query)

			assert.Equal(t, tt.wantStops, len(model.Data.Entry.StopIds) > 0)

			queriedRoutes := 0
			for _, route := range model.Data.References.Routes {
				if route.ID == testdata.Route1.ID {
					queriedRoutes++
					assert.Equal(t, testdata.Route1, route)
				}
			}
			assert.Equal(t, 1, queriedRoutes, "references.routes must hold the queried route exactly once")
		})
	}
}

// TestStopsForRouteTimeFilter_EpochMillis verifies that supplying an epoch millisecond
// timestamp resolves to the service date in the agency's timezone.
func TestStopsForRouteTimeFilter_EpochMillis(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// 2025-01-06 noon in America/Los_Angeles (1736193600000). RABA route 151 has weekday service.
	_, model := callAPIHandler[StopsForRouteResponse](t, api,
		"/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&time=1736193600000")

	entry := model.Data.Entry
	assert.NotEmpty(t, entry.StopIds, "weekday epoch timestamp should return stops")
	require.Len(t, entry.StopGroupings, 1)
	assert.NotEmpty(t, entry.StopGroupings[0].StopGroups, "weekday epoch timestamp should produce direction groups")
}

// TestStopsForRouteTimeFilter_InvalidTime verifies that unparseable time parameters
// return HTTP 400 Bad Request with a "time" field error.
func TestStopsForRouteTimeFilter_InvalidTime(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api,
		"/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST&time=garbage")

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Equal(t, `Invalid field value for field "time".`, model.Text)
}

// TestStopsForRouteNoDuplicateStopGroups guards against the regression where
// trips with different headsigns in the same direction produced duplicate group
// IDs (e.g. "0", "0", "1" instead of "0", "1").
func TestStopsForRouteNoDuplicateStopGroups(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/"+testdata.Route1.ID+".json?key=TEST")

	require.Len(t, model.Data.Entry.StopGroupings, 1)
	stopGroups := model.Data.Entry.StopGroupings[0].StopGroups
	require.Len(t, stopGroups, 2, "expected exactly 2 stop groups (one per direction)")

	ids := make(map[string]bool)
	for _, g := range stopGroups {
		assert.False(t, ids[g.ID], "duplicate stop group ID: %s", g.ID)
		ids[g.ID] = true
	}
	assert.True(t, ids["0"], "expected stop group with id '0'")
	assert.True(t, ids["1"], "expected stop group with id '1'")
}

func TestStopsForRouteHandlerInvalidRouteID(t *testing.T) {
	_, resp, _ := serveAndRetrieveEndpoint(t, "/api/where/stops-for-route/invalid_route.json?key=TEST")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestStopsForRouteHandlerMissingRouteIDComponent(t *testing.T) {
	_, resp, _ := serveAndRetrieveEndpoint(t, "/api/where/stops-for-route/_FMS.json?key=TEST")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestStopsForRouteHandlerNonExistentAgency(t *testing.T) {
	_, resp, _ := serveAndRetrieveEndpoint(t, "/api/where/stops-for-route/fake_Raba.json?key=TEST")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestStopsForRouteHandlerWithInvalidTimeFormats(t *testing.T) {
	invalidFormats := []string{
		"yesterday",       // Relative time
		"16868172xx",      // Invalid epoch
		"not-a-timestamp", // Random string
	}

	for _, param := range []string{"time", "date"} {
		for _, format := range invalidFormats {
			t.Run(param+" invalid format: "+format, func(t *testing.T) {
				_, resp, _ := serveAndRetrieveEndpoint(t, "/api/where/stops-for-route/25_151.json?key=TEST&"+param+"="+format)

				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
	}
}

func TestStopsForRouteHandlerWithMalformedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/1110.json?key=TEST")

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

// createTestApiWithNullDirectionID creates a RestAPI backed by a minimal in-memory
// GTFS dataset whose trips intentionally omit direction_id (NULL in the database).
func createTestApiWithNullDirectionID(t *testing.T) *RestAPI {
	t.Helper()
	ctx := context.Background()

	// Build a minimal GTFS zip. Omitting direction_id from trips.txt causes the
	// column to be NULL in the database, which is the case we need to guard against.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)

	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"agencyA,Test Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"routeA,agencyA,RA,Route A,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"stopA1,Stop One,37.7749,-122.4194\n" +
			"stopA2,Stop Two,37.7849,-122.4094\n" +
			"stopA3,Stop Three,37.7949,-122.3994\n",
		// No direction_id column — all trips will have NULL direction_id in the DB.
		// tripB shares stopA1 but adds stopA3, which tripA never visits: the union
		// of both trips' stops must be returned, not just the first trip's.
		"trips.txt": "route_id,service_id,trip_id,trip_headsign\n" +
			"routeA,svc1,tripA,Downtown\n" +
			"routeA,svc1,tripB,Downtown\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tripA,08:00:00,08:00:00,stopA1,1\n" +
			"tripA,08:10:00,08:10:00,stopA2,2\n" +
			"tripB,09:00:00,09:00:00,stopA1,1\n" +
			"tripB,09:10:00,09:10:00,stopA3,2\n",
	}

	for name, content := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	zipPath := filepath.Join(t.TempDir(), "null-direction.zip")
	require.NoError(t, os.WriteFile(zipPath, buf.Bytes(), 0600))

	gtfsConfig := gtfs.Config{
		GtfsURL:      zipPath,
		GTFSDataPath: ":memory:",
	}

	gtfsManager, err := gtfs.InitGTFSManager(ctx, gtfsConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gtfsManager.Shutdown(context.Background()) })

	dirCalc := gtfs.NewAdvancedDirectionCalculator(gtfsManager.GtfsDB.Queries)

	application := &app.Application{
		Config: appconf.Config{
			Env:       appconf.EnvFlagToEnvironment("test"),
			ApiKeys:   []string{"TEST"},
			RateLimit: 100,
		},
		GtfsConfig:          gtfsConfig,
		GtfsManager:         gtfsManager,
		DirectionCalculator: dirCalc,
		Clock:               clock.RealClock{},
	}

	api := NewRestAPI(application)
	t.Cleanup(api.Shutdown)

	return api
}

// TestStopsForRouteNullDirectionID guards against the regression where agencies
// that omit direction_id in their GTFS feed receive an empty or incomplete stop
// list. When direction_id is NULL, the SQL condition `t.direction_id = NULL`
// evaluates to UNKNOWN (not TRUE), so we fall back to ordering by the group's
// trips directly — collecting the union of stops across every trip, not just the
// first. The fixture's tripB adds stopA3, which tripA never visits.
func TestStopsForRouteNullDirectionID(t *testing.T) {
	api := createTestApiWithNullDirectionID(t)

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/agencyA_routeA.json?key=TEST")

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	wantStops := []string{"agencyA_stopA1", "agencyA_stopA2", "agencyA_stopA3"}
	assert.ElementsMatch(t, wantStops, entry.StopIds,
		"flat stopIds must be the union of stops across all trips, not just the first")

	require.Len(t, entry.StopGroupings, 1)
	stopGroups := entry.StopGroupings[0].StopGroups
	require.Len(t, stopGroups, 1, "expected one stop group for the single NULL direction_id")
	assert.Equal(t, "0", stopGroups[0].ID)
	assert.ElementsMatch(t, wantStops, stopGroups[0].StopIds,
		"the group must contain every stop served across all trips")
}

// TestStopsForRouteNameSkipsEmptyHeadsigns checks that trips without a headsign
// don't leave their direction unnamed. In direction 0 of this RABA route, six
// trips have no headsign and one has "Northbound".
func TestStopsForRouteNameSkipsEmptyHeadsigns(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/25_6446.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Len(t, model.Data.Entry.StopGroupings, 1)
	groups := model.Data.Entry.StopGroupings[0].StopGroups
	require.Len(t, groups, 2)
	assert.Equal(t, "Northbound", groups[0].Name.Name)
	assert.Equal(t, []string{"Northbound"}, groups[0].Name.Names)
	assert.Equal(t, "Southbound", groups[1].Name.Name)
}

func TestDisambiguateGroupNames(t *testing.T) {
	group := func(id, name string) routeStopGroup {
		return routeStopGroup{StopGroup: models.StopGroup{ID: id, Name: models.StopGroupName{Name: name, Names: []string{name}}}}
	}
	noDirectionGroup := func(id, name string) routeStopGroup {
		g := group(id, name)
		g.noDirection = true
		return g
	}

	tests := []struct {
		name      string
		groups    []routeStopGroup
		wantNames []string
	}{
		{
			name:      "distinct names are left untouched",
			groups:    []routeStopGroup{group("0", "Downtown"), group("1", "Airport")},
			wantNames: []string{"Downtown", "Airport"},
		},
		{
			name:      "shared name is disambiguated with the direction id",
			groups:    []routeStopGroup{group("0", "Shasta Lake"), group("1", "Shasta Lake")},
			wantNames: []string{"Shasta Lake - 0", "Shasta Lake - 1"},
		},
		{
			name:      "only colliding groups are suffixed, unique name is left alone",
			groups:    []routeStopGroup{group("0", "Loop"), group("1", "Loop"), group("2", "Express")},
			wantNames: []string{"Loop - 0", "Loop - 1", "Express"},
		},
		{
			name:      "group without a direction id is labelled, direction group keeps its name",
			groups:    []routeStopGroup{group("1", "Northbound"), noDirectionGroup("2", "Northbound")},
			wantNames: []string{"Northbound", "Northbound - no direction"},
		},
		{
			name:      "group without a direction id keeps a unique name",
			groups:    []routeStopGroup{group("0", "Southbound"), noDirectionGroup("1", "Northbound")},
			wantNames: []string{"Southbound", "Northbound"},
		},
		{
			name:      "direction groups sharing a name with each other and the group without a direction",
			groups:    []routeStopGroup{group("0", "Loop"), group("1", "Loop"), noDirectionGroup("2", "Loop")},
			wantNames: []string{"Loop - 0", "Loop - 1", "Loop - no direction"},
		},
		{
			name:      "label of the group without a direction collides with a direction group's name",
			groups:    []routeStopGroup{group("1", "A"), group("2", "A - no direction"), noDirectionGroup("3", "A")},
			wantNames: []string{"A", "A - no direction", "A - no direction - no direction"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disambiguateGroupNames(tt.groups)
			for i, want := range tt.wantNames {
				assert.Equal(t, want, tt.groups[i].Name.Name)
				assert.Equal(t, []string{want}, tt.groups[i].Name.Names)
			}
		})
	}
}

func TestNoDirectionStopGroupID(t *testing.T) {
	tests := []struct {
		name   string
		groups []directionGroup
		want   string
	}{
		{
			name:   "no direction groups at all",
			groups: []directionGroup{{DirectionID: nullDir()}},
			want:   "0",
		},
		{
			name:   "follows the last of directions 0 and 1",
			groups: []directionGroup{{DirectionID: dir(0)}, {DirectionID: dir(1)}, {DirectionID: nullDir()}},
			want:   "2",
		},
		{
			name:   "follows the highest direction id, not the count",
			groups: []directionGroup{{DirectionID: dir(1)}, {DirectionID: nullDir()}},
			want:   "2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, noDirectionStopGroupID(tt.groups))
		})
	}
}

// TestDisambiguateGroupNamesCollidesWithUniqueName covers the case where suffixing
// a duplicated name produces a string that already exists as another group's
// unique name ("A", "A", "A - 0"): the generated "A - 0" must be pushed further
// so every final name stays unique. It also asserts the outcome is independent of
// input order, which is what makes the later name-based sort stable.
func TestDisambiguateGroupNamesCollidesWithUniqueName(t *testing.T) {
	newGroups := func() []routeStopGroup {
		mk := func(id, name string) routeStopGroup {
			return routeStopGroup{StopGroup: models.StopGroup{ID: id, Name: models.StopGroupName{Name: name, Names: []string{name}}}}
		}
		return []routeStopGroup{mk("0", "A"), mk("1", "A"), mk("2", "A - 0")}
	}

	// Final name per direction id, regardless of the order groups arrive in.
	wantByID := map[string]string{
		"0": "A - 0 - 0",
		"1": "A - 1",
		"2": "A - 0 - 2",
	}

	assertResolved := func(t *testing.T, groups []routeStopGroup) {
		seen := make(map[string]bool)
		for _, g := range groups {
			assert.Equal(t, wantByID[g.ID], g.Name.Name, "group %s", g.ID)
			assert.Equal(t, []string{wantByID[g.ID]}, g.Name.Names, "group %s names", g.ID)
			assert.False(t, seen[g.Name.Name], "duplicate final name %q", g.Name.Name)
			seen[g.Name.Name] = true
		}
	}

	ordered := newGroups()
	disambiguateGroupNames(ordered)
	assertResolved(t, ordered)

	// Reversed input must yield the same per-group names (order independence).
	reversed := newGroups()
	slices.Reverse(reversed)
	disambiguateGroupNames(reversed)
	assertResolved(t, reversed)
}

// TestStopsForRouteIncludesCrossAgencyRouteOwner covers the same
// response-level invariant as TestStopsForAgencyIncludesCrossAgencyRouteOwner
// (stops_for_agency_handler_test.go), for the stops-for-route endpoint: a
// stop served by more than one agency's routes must have every one of those
// agencies present in references.agencies, not just the queried route's own.
func TestStopsForRouteIncludesCrossAgencyRouteOwner(t *testing.T) {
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
			"s1,Shared Stop,37.7749,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"r100,svc1,t1,A1 Headsign,0\n" +
			"r300,svc1,t2,A2 Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s1,2\n" +
			"t2,09:00:00,09:00:00,s1,1\n" +
			"t2,09:05:00,09:05:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "cross-agency-stops-for-route.zip", files)

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/A1_r100.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)

	agencyIDs := make(map[string]bool)
	for _, a := range model.Data.References.Agencies {
		agencyIDs[a.ID] = true
	}
	assert.True(t, agencyIDs["A1"], "references.agencies must include the queried route's own agency")
	assert.True(t, agencyIDs["A2"], "references.agencies must include A2, which owns a route also serving the shared stop")

	require.NotEmpty(t, model.Data.References.Routes, "expected route references for the shared stop")
	for _, route := range model.Data.References.Routes {
		assert.True(t, agencyIDs[route.AgencyID],
			"route %s has agencyId %s which is not present in references.agencies", route.ID, route.AgencyID)
	}
}

// TestStopsForRouteKeepsStopsOfTripsWithoutDirection guards against dropping
// stops that only trips with a NULL direction_id serve.
func TestStopsForRouteKeepsStopsOfTripsWithoutDirection(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/25_15.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	assert.Contains(t, entry.StopIds, "25_1504")

	require.Len(t, entry.StopGroupings, 1)
	stopIDsByGroup := make(map[string][]string)
	namesByGroup := make(map[string]string)
	for _, group := range entry.StopGroupings[0].StopGroups {
		stopIDsByGroup[group.ID] = group.StopIds
		namesByGroup[group.ID] = group.Name.Name
	}
	require.Len(t, stopIDsByGroup, 3)
	require.Contains(t, stopIDsByGroup, "2", "trips without a direction_id get the id after directions 0 and 1")
	assert.Equal(t, []string{"25_2000", "25_1801", "25_1501", "25_1505", "25_1504"}, stopIDsByGroup["2"])
	assert.Equal(t, "Northbound - no direction", namesByGroup["2"])
	assert.Equal(t, "Northbound", namesByGroup["1"])
	assert.NotContains(t, stopIDsByGroup["0"], "25_1504")
	assert.Equal(t, "Southbound", namesByGroup["0"])
}

// TestStopsForRouteNoDirectionGroupHasIDZero covers a route none of whose trips
// carry a direction_id (RABA 44X): its single stop group keeps the numeric id
// "0", as Java's clustering fallback assigns, so clients that parse group ids
// as integers do not drop it.
func TestStopsForRouteNoDirectionGroupHasIDZero(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/25_44X.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Len(t, model.Data.Entry.StopGroupings, 1)
	stopGroups := model.Data.Entry.StopGroupings[0].StopGroups
	require.Len(t, stopGroups, 1)
	assert.Equal(t, "0", stopGroups[0].ID)
	assert.NotEmpty(t, stopGroups[0].StopIds)
}

// TestStopsForRouteOrdersStopsAcrossTripVariants guards the canonical stop
// order of a direction group when trip variants number stop_sequence
// differently. The full trip runs A→E numbered 1–5; the short-turn variant
// starts at C, is numbered from 1 again, and continues past E to F. Ordering
// by the largest stop_sequence seen per stop puts F (4) before E (5) even
// though every trip that serves both reaches E first. The order must instead
// follow the stop adjacency of the trips themselves.
func TestStopsForRouteOrdersStopsAcrossTripVariants(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Agency One,http://agency1.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r1,A1,1,Route One,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"sA,Stop A,37.7000,-122.4000\n" +
			"sB,Stop B,37.7100,-122.4000\n" +
			"sC,Stop C,37.7200,-122.4000\n" +
			"sD,Stop D,37.7300,-122.4000\n" +
			"sE,Stop E,37.7400,-122.4000\n" +
			"sF,Stop F,37.7500,-122.4000\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"r1,svc1,full,Downtown,0\n" +
			"r1,svc1,short,Downtown,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"full,08:00:00,08:00:00,sA,1\n" +
			"full,08:05:00,08:05:00,sB,2\n" +
			"full,08:10:00,08:10:00,sC,3\n" +
			"full,08:15:00,08:15:00,sD,4\n" +
			"full,08:20:00,08:20:00,sE,5\n" +
			"short,09:00:00,09:00:00,sC,1\n" +
			"short,09:05:00,09:05:00,sD,2\n" +
			"short,09:10:00,09:10:00,sE,3\n" +
			"short,09:15:00,09:15:00,sF,4\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "stop-order-variants.zip", files)

	resp, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/A1_r1.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.Entry.StopGroupings, 1)
	require.Len(t, model.Data.Entry.StopGroupings[0].StopGroups, 1)

	wantOrder := []string{"A1_sA", "A1_sB", "A1_sC", "A1_sD", "A1_sE", "A1_sF"}
	assert.Equal(t, wantOrder, model.Data.Entry.StopGroupings[0].StopGroups[0].StopIds)
	assert.Equal(t, wantOrder, model.Data.Entry.StopIds, "flat stopIds sort lexicographically")
}

func TestStopsForRouteDateAndTimePrecedence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// 2025-01-06 is a Monday (RABA route 151 has active service);
	// 2025-01-05 is a Sunday (RABA route 151 has no service).
	const activeDate = "2025-01-06"
	const noServiceDate = "2025-01-05"
	const invalidDate = "invalid"

	tests := []struct {
		name         string
		dateParam    string
		timeParam    string
		wantStatus   int
		expectActive bool
	}{
		{
			name:         "date only",
			dateParam:    activeDate,
			wantStatus:   http.StatusOK,
			expectActive: true,
		},
		{
			name:         "time only",
			timeParam:    activeDate,
			wantStatus:   http.StatusOK,
			expectActive: true,
		},
		{
			name:         "both valid date takes precedence",
			dateParam:    activeDate,
			timeParam:    noServiceDate,
			wantStatus:   http.StatusOK,
			expectActive: true,
		},
		{
			name:         "reverse precedence inactive date beats active time",
			dateParam:    noServiceDate,
			timeParam:    activeDate,
			wantStatus:   http.StatusOK,
			expectActive: false,
		},
		{
			name:       "both invalid times",
			dateParam:  invalidDate,
			timeParam:  invalidDate,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			url := "/api/where/stops-for-route/" + testdata.Route1.ID + ".json?key=TEST"
			if tc.dateParam != "" {
				url += "&date=" + tc.dateParam
			}
			if tc.timeParam != "" {
				url += "&time=" + tc.timeParam
			}

			resp, model := callAPIHandler[StopsForRouteResponse](t, api, url)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			if tc.wantStatus != http.StatusOK {
				assert.Equal(t, []string{`Invalid field value for field "date".`}, model.Data.FieldErrors["date"])
				assert.Equal(t, []string{`Invalid field value for field "time".`}, model.Data.FieldErrors["time"])
				return
			}

			entry := model.Data.Entry
			require.Len(t, entry.StopGroupings, 1)
			if tc.expectActive {
				assert.NotEmpty(t, entry.StopIds)
				assert.NotEmpty(t, entry.StopGroupings[0].StopGroups)
			} else {
				assert.Empty(t, entry.StopIds)
				assert.Empty(t, entry.StopGroupings[0].StopGroups)
			}
		})
	}
}
