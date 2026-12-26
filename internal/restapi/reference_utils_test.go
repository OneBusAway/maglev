package restapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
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

func TestDedupeStrings(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{"empty", []string{}, []string{}},
		{"no duplicates", []string{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"duplicates removed preserving order", []string{"b", "a", "b", "c", "a"}, []string{"b", "a", "c"}},
		{"all duplicates", []string{"x", "x", "x"}, []string{"x"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, dedupeStrings(tt.input))
		})
	}
}

func TestRecordRouteCandidates(t *testing.T) {
	expected := make(map[string]bool)
	seen := make(map[string]bool)
	var candidates []string

	// Empty route ID is skipped
	candidates = recordRouteCandidates("", "AGENCY", expected, seen, candidates)
	assert.Empty(t, candidates)
	assert.Empty(t, expected)

	// Route ID without underscore gets agency-qualified variant added to expected
	candidates = recordRouteCandidates("100", "AGENCY", expected, seen, candidates)
	assert.True(t, expected["100"])
	assert.True(t, expected["AGENCY_100"])
	assert.Equal(t, []string{"100"}, candidates)

	// Route ID with underscore generates suffix candidates and does not add agency prefix
	candidates = recordRouteCandidates("AGENCY_200", "AGENCY", expected, seen, candidates)
	assert.True(t, expected["AGENCY_200"])
	assert.Contains(t, candidates, "200")
	assert.Contains(t, candidates, "AGENCY_200")

	// Deduplication: re-recording the same route ID does not add duplicates
	countBefore := len(candidates)
	candidates = recordRouteCandidates("100", "AGENCY", expected, seen, candidates)
	assert.Equal(t, countBefore, len(candidates))
}

func TestTripRouteCandidates(t *testing.T) {
	present := map[string]bool{"AGENCY_R1": true}
	trips := []models.Trip{
		{ID: "t0", RouteID: ""},
		{ID: "t1", RouteID: "AGENCY_R1"}, // already present
		{ID: "t2", RouteID: "AGENCY_R2"},
		{ID: "t3", RouteID: "R3"},
	}

	expectedCombinedIDs, candidates := tripRouteCandidates(trips, present, "AGENCY")
	assert.False(t, expectedCombinedIDs["AGENCY_R1"])
	assert.True(t, expectedCombinedIDs["AGENCY_R2"])
	assert.True(t, expectedCombinedIDs["R3"])
	assert.True(t, expectedCombinedIDs["AGENCY_R3"])
	assert.Contains(t, candidates, "R2")
	assert.Contains(t, candidates, "AGENCY_R2")
	assert.Contains(t, candidates, "R3")
}

// firstRabaStopIDs returns raw (un-combined) stop IDs from the RABA test data.
func firstRabaStopIDs(t *testing.T, api *RestAPI, limit int) []string {
	t.Helper()
	rows, err := api.GtfsManager.GtfsDB.DB.QueryContext(context.Background(),
		`SELECT id FROM stops WHERE location_type = 0 OR location_type IS NULL LIMIT ?`, limit)
	require.NoError(t, err)
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, ids, "RABA test data should contain stops")
	return ids
}

func TestBuildStopReferencesAndRouteIDsForStops_Empty(t *testing.T) {
	api := createTestApi(t)
	agency := mustGetAgencies(t, api)[0]

	stops, routeMap, err := BuildStopReferencesAndRouteIDsForStops(api, context.Background(), agency.ID, []string{})
	require.NoError(t, err)
	assert.Empty(t, stops)
	assert.Empty(t, routeMap)
	assert.NotNil(t, stops, "should return a non-nil empty slice")
	assert.NotNil(t, routeMap, "should return a non-nil empty map")
}

func TestBuildStopReferencesAndRouteIDsForStops(t *testing.T) {
	api := createTestApi(t)
	agency := mustGetAgencies(t, api)[0]
	stopIDs := firstRabaStopIDs(t, api, 3)

	stops, routeMap, err := BuildStopReferencesAndRouteIDsForStops(api, context.Background(), agency.ID, stopIDs)
	require.NoError(t, err)
	require.Len(t, stops, len(stopIDs), "should return one model per unique stop ID")

	for _, stop := range stops {
		// IDs are agency-combined.
		assert.True(t, strings.HasPrefix(stop.ID, agency.ID+"_"), "stop ID %q should be agency-combined", stop.ID)

		// RouteIDs and StaticRouteIDs mirror each other and are agency-combined.
		assert.Equal(t, stop.RouteIDs, stop.StaticRouteIDs)
		for _, rid := range stop.RouteIDs {
			assert.True(t, strings.HasPrefix(rid, agency.ID+"_"), "route ID %q should be agency-combined", rid)
		}

		// Route IDs are sorted in natural order (no duplicates, stable ordering).
		assert.True(t, slices.IsSortedFunc(stop.RouteIDs, func(a, b string) int {
			return utils.NaturalCompare(a, b)
		}), "route IDs for stop %q should be naturally sorted: %v", stop.ID, stop.RouteIDs)
	}

	// Every combined route ID referenced by a stop appears in the returned route map.
	for _, stop := range stops {
		for _, rid := range stop.RouteIDs {
			_, ok := routeMap[rid]
			assert.True(t, ok, "route %q referenced by stop should be present in routeMap", rid)
		}
	}
}

func TestStopReferences(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()

	servedStopID := firstRabaStopIDs(t, api, 1)[0]
	servedStop, err := api.GtfsManager.GtfsDB.Queries.GetStop(ctx, servedStopID)
	require.NoError(t, err)

	// No stop_times point at this stop, so no route resolves for it.
	routelessStop := gtfsdb.Stop{
		ID:            "stop-served-by-no-route",
		Lat:           40.5,
		Lon:           -122.3,
		LocationType:  nulls.Int64(1),
		ParentStation: nulls.String("parent-station"),
	}
	defaultStop := gtfsdb.Stop{ID: "default-stop", Lat: 40.6, Lon: -122.4}
	malformedReferenceStop := gtfsdb.Stop{
		ID:            "malformed-reference-stop",
		Lat:           40.7,
		Lon:           -122.5,
		ParentStation: nulls.String("parent-station"),
	}

	referringIDs := map[string][]string{
		servedStopID:              {utils.FormCombinedID("referring-agency", servedStopID)},
		routelessStop.ID:          {utils.FormCombinedID("referring-agency", routelessStop.ID)},
		defaultStop.ID:            {utils.FormCombinedID("referring-agency", defaultStop.ID)},
		malformedReferenceStop.ID: {"malformed-reference-id"},
	}

	refs, routeIDsByStop, err := api.stopReferences(ctx,
		[]gtfsdb.Stop{servedStop, routelessStop, defaultStop, malformedReferenceStop}, referringIDs)
	require.NoError(t, err)
	require.Len(t, refs, 4, "a stop with no resolvable routes still gets a reference")

	assert.Equal(t, referringIDs[servedStopID][0], refs[0].ID, "the referring entry's ID labels the reference")
	assert.NotEmpty(t, refs[0].RouteIDs)
	expectedRouteIDs := make([]string, len(routeIDsByStop[servedStopID]))
	for i, r := range routeIDsByStop[servedStopID] {
		expectedRouteIDs[i] = utils.FormCombinedID(r.agencyID, r.routeID)
	}
	assert.Equal(t, expectedRouteIDs, refs[0].RouteIDs)

	assert.Equal(t, referringIDs[routelessStop.ID][0], refs[1].ID)
	assert.Equal(t, 1, refs[1].LocationType)
	assert.Equal(t, utils.FormCombinedID("referring-agency", "parent-station"), refs[1].Parent)
	assert.Empty(t, refs[1].RouteIDs)
	assert.NotNil(t, refs[1].RouteIDs, "an unresolved route list is empty, not null")
	assert.Equal(t, refs[1].RouteIDs, refs[1].StaticRouteIDs)
	// No stop_times and no shape, so nothing supports a direction. Java copies
	// the empty narrative direction, so this must be "" and not "UNKNOWN".
	assert.Equal(t, "", refs[1].Direction)

	assert.Equal(t, 0, refs[2].LocationType)
	assert.Empty(t, refs[2].Parent)

	assert.Equal(t, 0, refs[3].LocationType)
	assert.Empty(t, refs[3].Parent)
}

func TestStopReferences_DirectionAndCodeMatchBuildStopModel(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()

	const referringAgencyID = "agency"

	tests := []struct {
		name          string
		stop          gtfsdb.Stop
		wantDirection string
		wantCode      string
	}{
		{
			name:          "no direction and no stop_code",
			stop:          gtfsdb.Stop{ID: "no-code-stop", Lat: 40.5, Lon: -122.3},
			wantDirection: "",
			wantCode:      "no-code-stop",
		},
		{
			name:          "stop_code is kept when present",
			stop:          gtfsdb.Stop{ID: "coded-stop", Code: nulls.String("C03"), Lat: 40.6, Lon: -122.4},
			wantDirection: "",
			wantCode:      "C03",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			referringIDs := map[string][]string{
				tt.stop.ID: {utils.FormCombinedID(referringAgencyID, tt.stop.ID)},
			}

			refs, _, err := api.stopReferences(ctx, []gtfsdb.Stop{tt.stop}, referringIDs)
			require.NoError(t, err)
			require.Len(t, refs, 1)

			assert.Equal(t, tt.wantDirection, refs[0].Direction)
			assert.Equal(t, tt.wantCode, refs[0].Code)

			// The reference must agree with the canonical stop builder.
			canonical := api.buildStopModel(ctx, referringAgencyID, tt.stop, []string{})
			assert.Equal(t, canonical.Direction, refs[0].Direction)
			assert.Equal(t, canonical.Code, refs[0].Code)
		})
	}
}

func TestBuildStopReferencesAndRouteIDsForStops_DeduplicatesStopIDs(t *testing.T) {
	api := createTestApi(t)
	agency := mustGetAgencies(t, api)[0]
	stopIDs := firstRabaStopIDs(t, api, 2)

	// Pass duplicates; the result should contain each stop only once.
	withDupes := append([]string{}, stopIDs...)
	withDupes = append(withDupes, stopIDs...)

	stops, _, err := BuildStopReferencesAndRouteIDsForStops(api, context.Background(), agency.ID, withDupes)
	require.NoError(t, err)
	assert.Len(t, stops, len(stopIDs), "duplicate stop IDs should be collapsed")
}

// TestBuildRouteReferences_Empty verifies that passing no stops returns an empty,
// non-nil slice without touching the database.
func TestBuildRouteReferences_Empty(t *testing.T) {
	api := createTestApi(t)
	routes, err := api.BuildRouteReferences(context.Background(), "25", []models.Stop{})
	require.NoError(t, err)
	assert.Empty(t, routes)
	assert.NotNil(t, routes, "should return a non-nil empty slice")
}

// TestBuildRouteReferences_ContextCancellation verifies that a cancelled context
// causes BuildRouteReferences to return immediately with context.Canceled.
func TestBuildRouteReferences_ContextCancellation(t *testing.T) {
	api := createTestApi(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	stops := []models.Stop{
		{
			ID:             "25_stop1",
			StaticRouteIDs: []string{"25_route1"},
		},
	}

	_, err := api.BuildRouteReferences(ctx, "25", stops)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
}

// TestBuildRouteReferences_MultiAgencyScopingAndCollision exercises the agency
// filtering introduced in BuildRouteReferences: only routes whose combined ID
// (agency_routeID) matches a referenced stop are returned, each carrying its
// own agency. It also covers the fallback branch for route IDs without an
// underscore (the ExtractAgencyIDAndCodeID error path).
func TestBuildRouteReferences_MultiAgencyScopingAndCollision(t *testing.T) {
	// Build a multi-agency fixture where Agency "A1" has routes r100, r200
	// and Agency "A2" has routes r300, r400.
	multiAgencyFiles := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Agency One,http://agency1.com,America/Los_Angeles\n" +
			"A2,Agency Two,http://agency2.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r100,A1,100-A1,Route 100 For Agency 1,3\n" +
			"r200,A1,200-A1,Route 200 For Agency 1,3\n" +
			"r300,A2,300-A2,Route 300 For Agency 2,3\n" +
			"r400,A2,400-A2,Route 400 For Agency 2,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,37.7749,-122.4194\n" +
			"s2,Stop 2,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"r100,svc1,t1,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s2,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "multi-agency-routes.zip", multiAgencyFiles)
	ctx := context.Background()

	t.Run("route candidates exceed SQLite bind limit", func(t *testing.T) {
		routeIDs := []string{"A1_r200"}
		for i := 0; i < 9000; i++ {
			routeIDs = append(routeIDs, "A1_missing_route_"+strconv.Itoa(i))
		}
		routeIDs = append(routeIDs, "A1_r100")

		routes, err := api.BuildRouteReferences(ctx, "A1", []models.Stop{{StaticRouteIDs: routeIDs}})
		require.NoError(t, err)
		require.Len(t, routes, 2)
		assert.Equal(t, "A1_r100", routes[0].ID)
		assert.Equal(t, "A1_r200", routes[1].ID)
	})

	t.Run("Only referenced agency routes are returned", func(t *testing.T) {
		// Stop only references A1's route r100
		stops := []models.Stop{
			{
				ID:             "A1_s1",
				StaticRouteIDs: []string{"A1_r100"},
			},
		}

		routes, err := api.BuildRouteReferences(ctx, "A1", stops)
		require.NoError(t, err)
		require.Len(t, routes, 1, "Must return exactly 1 route reference for A1_r100")

		r := routes[0]
		assert.Equal(t, "A1_r100", r.ID, "Route ID must be agency-combined for A1")
		assert.Equal(t, "A1", r.AgencyID, "AgencyID must strictly be A1")
		assert.Equal(t, "100-A1", r.ShortName)
		assert.Equal(t, "Route 100 For Agency 1", r.LongName)
		assert.Equal(t, models.RouteType(3), r.Type)
	})

	t.Run("Multi-agency stop returns all referenced routes with true agency IDs", func(t *testing.T) {
		// Stop served by both Agency 1 and Agency 2
		stops := []models.Stop{
			{
				ID:             "A1_s1",
				StaticRouteIDs: []string{"A1_r100", "A2_r300"},
			},
		}

		routes, err := api.BuildRouteReferences(ctx, "A1", stops)
		require.NoError(t, err)
		require.Len(t, routes, 2, "Must return both referenced routes")

		routesByID := make(map[string]models.Route)
		for _, r := range routes {
			routesByID[r.ID] = r
		}

		r1, ok1 := routesByID["A1_r100"]
		require.True(t, ok1, "A1_r100 must be in references")
		assert.Equal(t, "A1", r1.AgencyID)
		assert.Equal(t, "100-A1", r1.ShortName)

		r2, ok2 := routesByID["A2_r300"]
		require.True(t, ok2, "A2_r300 must be in references with its authentic AgencyID")
		assert.Equal(t, "A2", r2.AgencyID, "A2's route must retain A2 as its AgencyID, not overwritten to A1")
		assert.Equal(t, "300-A2", r2.ShortName)
	})

	t.Run("Duplicate route references are deduplicated across multiple stops", func(t *testing.T) {
		stops := []models.Stop{
			{ID: "A1_s1", StaticRouteIDs: []string{"A1_r100", "A1_r200"}},
			{ID: "A1_s2", StaticRouteIDs: []string{"A1_r100", "A1_r200"}},
		}

		routes, err := api.BuildRouteReferences(ctx, "A1", stops)
		require.NoError(t, err)
		assert.Len(t, routes, 2, "Duplicate route references across multiple stops must be deduplicated")
	})

	t.Run("Handles route ID without underscore", func(t *testing.T) {
		// Mock a route in the DB without an underscore in its ID
		_, err := api.GtfsManager.GtfsDB.DB.Exec("INSERT INTO routes (id, agency_id, short_name, type) VALUES ('r999', 'A1', '999', 3)")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = api.GtfsManager.GtfsDB.DB.Exec("DELETE FROM routes WHERE id = 'r999'")
		})

		stops := []models.Stop{{ID: "A1_s1", StaticRouteIDs: []string{"r999"}}}
		routes, err := api.BuildRouteReferences(ctx, "A1", stops)
		require.NoError(t, err)
		require.Len(t, routes, 1)
		// Expected: A1_r999 because buildRouteModels prepends agencyID for routes
		// without an underscore (the ExtractAgencyIDAndCodeID fallback path).
		assert.Equal(t, "A1_r999", routes[0].ID)
	})
}

func TestAppendTripRouteReferences(t *testing.T) {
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

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "trip-route-references.zip", files)
	ctx := context.Background()

	t.Run("adds a same-agency route missing from references", func(t *testing.T) {
		refs := &models.ReferencesModel{Trips: []models.Trip{{ID: "A1_t1", RouteID: "A1_r100"}}}

		require.NoError(t, api.appendTripRouteReferences(ctx, refs, "A1"))

		require.Len(t, refs.Routes, 1)
		assert.Equal(t, "A1_r100", refs.Routes[0].ID)
		assert.Empty(t, refs.Agencies)
	})

	t.Run("adds a cross-agency route together with its agency", func(t *testing.T) {
		// buildReferencedTrips files a trip's routeId under the route's own agency,
		// so a cross-agency trip carries A2_r300 rather than the request agency.
		refs := &models.ReferencesModel{Trips: []models.Trip{{ID: "A1_t2", RouteID: "A2_r300"}}}

		require.NoError(t, api.appendTripRouteReferences(ctx, refs, "A1"))

		require.Len(t, refs.Routes, 1)
		assert.Equal(t, refs.Trips[0].RouteID, refs.Routes[0].ID, "the trip's routeId must resolve in references.routes")
		require.Len(t, refs.Agencies, 1)
		assert.Equal(t, "A2", refs.Agencies[0].ID)
	})

	t.Run("skips present and unknown routes", func(t *testing.T) {
		refs := &models.ReferencesModel{
			Routes: []models.Route{{ID: "A1_r100"}},
			Trips: []models.Trip{
				{ID: "A1_t1", RouteID: "A1_r100"},
				{ID: "A1_t9", RouteID: "A1_missing"},
			},
		}

		require.NoError(t, api.appendTripRouteReferences(ctx, refs, "A1"))

		assert.Len(t, refs.Routes, 1)
		assert.Empty(t, refs.Agencies)
	})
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
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id,shape_id,wheelchair_accessible\n" +
			"r100,svc1,t1,Headsign,0,blk1,,\n" +
			"r300,svc1,t2,Headsign,0,blk1,shp2,1\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"shp2,37.7749,-122.4194,1\n" +
			"shp2,37.7849,-122.4094,2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s1,2\n" +
			"t2,09:00:00,09:00:00,s1,1\n" +
			"t2,09:05:00,09:05:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "cross-agency-referenced-trips.zip", files)
	ctx := context.Background()

	trips, err := api.buildReferencedTrips(ctx, []string{"A1_t2"})
	require.NoError(t, err)
	require.Len(t, trips, 1)

	// The linked trip runs on A2's route, so its routeId has to carry A2 for the
	// reference to resolve, even though the request was scoped to A1. Its
	// serviceId, shapeId and blockId follow the same route agency; see
	// buildReferencedTrips for where that matches Java and where it doesn't.
	assert.Equal(t, "A2_r300", trips[0].RouteID)
	assert.Equal(t, "A2_svc1", trips[0].ServiceID)
	assert.Equal(t, "A2_shp2", trips[0].ShapeID)
	assert.Equal(t, "A2_blk1", trips[0].BlockID)
	assert.Equal(t, models.Accessible, trips[0].WheelchairAccessible)

	refs := &models.ReferencesModel{Trips: []models.Trip{*trips[0]}}
	require.NoError(t, api.appendTripRouteReferences(ctx, refs, "A1"))
	require.Len(t, refs.Routes, 1)
	assert.Equal(t, trips[0].RouteID, refs.Routes[0].ID)
}

func TestStopReferences_AgencyWithUnderscore(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"AGENCY_ONE,Agency One,http://agency1.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ROUTE_100,AGENCY_ONE,100,Route 100,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,37.7749,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"ROUTE_100,svc1,t1,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "agency-with-underscore-stop-refs.zip", files)
	ctx := context.Background()

	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{"s1"})
	require.NoError(t, err)
	require.Len(t, stops, 1)

	referringIDs := map[string][]string{
		"s1": {"AGENCY_ONE_s1"},
	}

	refs, routesByStop, err := api.stopReferences(ctx, stops, referringIDs)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, []string{"AGENCY_ONE_ROUTE_100"}, refs[0].RouteIDs)

	routes, ok := routesByStop["s1"]
	require.True(t, ok)
	require.Len(t, routes, 1)
	assert.Equal(t, "AGENCY_ONE", routes[0].agencyID)
	assert.Equal(t, "ROUTE_100", routes[0].routeID)

	// Verify BuildRouteReferences resolves static route IDs for an agency containing an underscore
	routeRefs, err := api.BuildRouteReferences(ctx, "AGENCY_ONE", refs)
	require.NoError(t, err)
	require.Len(t, routeRefs, 1)
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", routeRefs[0].ID)
	assert.Equal(t, "AGENCY_ONE", routeRefs[0].AgencyID)

	// Verify appendTripRouteReferences resolves a trip whose routeId belongs to an agency with an underscore
	tripRefs := &models.ReferencesModel{
		Trips: []models.Trip{
			{ID: "AGENCY_ONE_t1", RouteID: "AGENCY_ONE_ROUTE_100"},
		},
	}
	require.NoError(t, api.appendTripRouteReferences(ctx, tripRefs, "AGENCY_ONE"))
	require.Len(t, tripRefs.Routes, 1)
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", tripRefs.Routes[0].ID)
	assert.Equal(t, "AGENCY_ONE", tripRefs.Routes[0].AgencyID)
}

func TestBuildRouteReferences_OverlappingAgencies(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"AGENCY,Agency Primary,http://agency.org,America/Los_Angeles\n" +
			"AGENCY_SUB,Agency Sub,http://agencysub.org,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ROUTE_A,AGENCY_SUB,RA,Route A,3\n" +
			"SUB_ROUTE_B,AGENCY,RB,Route B,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,37.7749,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"ROUTE_A,svc1,t1,Headsign 1,0\n" +
			"SUB_ROUTE_B,svc1,t2,Headsign 2,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:05:00,08:05:00,s1,2\n" +
			"t2,08:30:00,08:30:00,s1,1\n" +
			"t2,08:35:00,08:35:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "overlapping-agencies.zip", files)
	ctx := context.Background()

	stops := []models.Stop{
		{ID: "AGENCY_s1", StaticRouteIDs: []string{"AGENCY_SUB_ROUTE_A", "AGENCY_SUB_ROUTE_B"}},
	}

	routes, err := api.BuildRouteReferences(ctx, "AGENCY", stops)
	require.NoError(t, err)
	require.Len(t, routes, 2)

	routesByID := make(map[string]models.Route, len(routes))
	for _, r := range routes {
		routesByID[r.ID] = r
	}

	routeA, ok := routesByID["AGENCY_SUB_ROUTE_A"]
	require.True(t, ok)
	assert.Equal(t, "AGENCY_SUB", routeA.AgencyID)

	routeB, ok := routesByID["AGENCY_SUB_ROUTE_B"]
	require.True(t, ok)
	assert.Equal(t, "AGENCY", routeB.AgencyID)

	// Verify appendTripRouteReferences resolves trips across both overlapping agencies
	tripRefs := &models.ReferencesModel{
		Trips: []models.Trip{
			{ID: "AGENCY_SUB_t1", RouteID: "AGENCY_SUB_ROUTE_A"},
			{ID: "AGENCY_t2", RouteID: "AGENCY_SUB_ROUTE_B"},
		},
	}
	require.NoError(t, api.appendTripRouteReferences(ctx, tripRefs, "AGENCY"))
	require.Len(t, tripRefs.Routes, 2)

	tripRoutesByID := make(map[string]models.Route, len(tripRefs.Routes))
	for _, r := range tripRefs.Routes {
		tripRoutesByID[r.ID] = r
	}

	tripRouteA, ok := tripRoutesByID["AGENCY_SUB_ROUTE_A"]
	require.True(t, ok)
	assert.Equal(t, "AGENCY_SUB", tripRouteA.AgencyID)

	tripRouteB, ok := tripRoutesByID["AGENCY_SUB_ROUTE_B"]
	require.True(t, ok)
	assert.Equal(t, "AGENCY", tripRouteB.AgencyID)
}

func TestBuildSituationReferences_Parity(t *testing.T) {
	api := &RestAPI{}
	agency := "40"
	route := "2LINE"
	stop := "20770"
	trip := "TRIP1"

	prefixedRoute := "40_2LINE"
	prefixedStop := "40_20770"
	tripWithRoute := "TRIP_WITH_ROUTE"
	otherRoute := "OTHER_ROUTE"

	alerts := []gtfs.Alert{
		{
			ID:     "alert-full",
			Cause:  gtfs.AlertCause(3),  // TECHNICAL_PROBLEM
			Effect: gtfs.AlertEffect(4), // DETOUR -> condition "", empty conditionDetails
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
					StopID:   &stop,
					TripID:   &gtfs.TripID{ID: trip},
				},
			},
		},
		{
			ID: "alert-already-prefixed",
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &prefixedRoute,
					StopID:   &prefixedStop,
					TripID:   &gtfs.TripID{ID: "40_TRIP1"},
				},
			},
		},
		{
			ID:     "alert-unknown-effect",
			Effect: gtfs.UnknownEffect, // 8 -> proto default / absent effect
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
					TripID: &gtfs.TripID{
						ID:      tripWithRoute,
						RouteID: otherRoute, // should NOT overwrite routeID because trip_id is present
					},
				},
			},
		},
		{
			ID:        "alert-explicit-unknown-effect",
			Effect:    gtfs.UnknownEffect, // explicit UNKNOWN_EFFECT in protobuf
			HasEffect: true,
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
				},
			},
		},
		{
			ID:     "alert-no-effect",
			Effect: gtfs.NoEffect, // 10 -> NO_EFFECT: Java GtfsRealtimeAlertLibrary emits consequence for any effect present
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
				},
			},
		},
		{
			ID:     "alert-trip-route-only",
			Effect: gtfs.AlertEffect(4),
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					TripID: &gtfs.TripID{
						ID:      "", // empty trip_id, so trip.route_id should be used
						RouteID: otherRoute,
					},
				},
			},
		},
	}

	situations := api.BuildSituationReferences(context.Background(), feedAlertsForTest("", alerts))
	require.Len(t, situations, 6)

	// First alert: IDs are prefixed with agency
	require.Len(t, situations[0].AllAffects, 1)
	affect1 := situations[0].AllAffects[0]
	assert.Equal(t, "40", affect1.AgencyID)
	assert.Equal(t, "40_2LINE", affect1.RouteID)
	assert.Equal(t, "40_20770", affect1.StopID)
	assert.Equal(t, "40_TRIP1", affect1.TripID)

	require.Len(t, situations[0].Consequences, 1)
	assert.Equal(t, "", situations[0].Consequences[0].Condition)
	consequenceJSON, err := json.Marshal(situations[0].Consequences[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"condition":"","conditionDetails":{"diversionPath":{"length":0,"levels":"","points":""},"diversionStopIds":[]}}`, string(consequenceJSON))
	assert.Equal(t, "TECHNICAL_PROBLEM", situations[0].Reason)
	assert.Equal(t, "noImpact", situations[0].Severity)

	// Second alert: Already prefixed IDs should not be double-prefixed
	require.Len(t, situations[1].AllAffects, 1)
	affect2 := situations[1].AllAffects[0]
	assert.Equal(t, "40_2LINE", affect2.RouteID)
	assert.Equal(t, "40_20770", affect2.StopID)
	assert.Equal(t, "40_TRIP1", affect2.TripID)
	assert.Empty(t, situations[1].Consequences)

	// Third alert: absent effect (UNKNOWN_EFFECT with HasEffect=false) produces empty consequences,
	// and trip.route_id does not overwrite routeID
	require.Len(t, situations[2].AllAffects, 1)
	affect3 := situations[2].AllAffects[0]
	assert.Equal(t, "40_2LINE", affect3.RouteID)
	assert.Equal(t, "40_TRIP_WITH_ROUTE", affect3.TripID)
	assert.Empty(t, situations[2].Consequences)

	// Fourth alert: explicit UNKNOWN_EFFECT emits consequence matching Java alert.hasEffect()
	require.Len(t, situations[3].Consequences, 1)
	assert.Equal(t, "", situations[3].Consequences[0].Condition)
	explicitUnknownJSON, err := json.Marshal(situations[3].Consequences[0].ConditionDetails)
	require.NoError(t, err)
	assert.JSONEq(t, `{"diversionPath":{"length":0,"levels":"","points":""},"diversionStopIds":[]}`, string(explicitUnknownJSON))

	// Fifth alert: NO_EFFECT emits consequence with empty condition and conditionDetails matching Java
	require.Len(t, situations[4].Consequences, 1)
	assert.Equal(t, "", situations[4].Consequences[0].Condition)
	noEffectJSON, err := json.Marshal(situations[4].Consequences[0].ConditionDetails)
	require.NoError(t, err)
	assert.JSONEq(t, `{"diversionPath":{"length":0,"levels":"","points":""},"diversionStopIds":[]}`, string(noEffectJSON))

	// Sixth alert: trip.route_id is used when trip_id is empty
	require.Len(t, situations[5].AllAffects, 1)
	affect6 := situations[5].AllAffects[0]
	assert.Equal(t, "40_OTHER_ROUTE", affect6.RouteID)
	assert.Empty(t, affect6.TripID)
}

func TestExtractRawEntityIDs(t *testing.T) {
	route := "R1"
	stop := "S1"

	// 1. Both route and trip.route_id present: entity.RouteID wins
	entity1 := gtfs.AlertInformedEntity{
		RouteID: &route,
		StopID:  &stop,
		TripID:  &gtfs.TripID{ID: "T1", RouteID: "TRIP_R"},
	}
	r, s, tr := extractRawEntityIDs(entity1)
	assert.Equal(t, "R1", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "T1", tr)

	// 2. Empty trip_id, route_id not set: falls back to trip.route_id
	entity2 := gtfs.AlertInformedEntity{
		StopID: &stop,
		TripID: &gtfs.TripID{ID: "", RouteID: "TRIP_R"},
	}
	r, s, tr = extractRawEntityIDs(entity2)
	assert.Equal(t, "TRIP_R", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "", tr)

	// 3. Non-empty trip_id, route_id not set: does not fall back to trip.route_id
	entity3 := gtfs.AlertInformedEntity{
		StopID: &stop,
		TripID: &gtfs.TripID{ID: "T1", RouteID: "TRIP_R"},
	}
	r, s, tr = extractRawEntityIDs(entity3)
	assert.Equal(t, "", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "T1", tr)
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

func TestMapAlertCauseToReason(t *testing.T) {
	tests := []struct {
		name  string
		cause gtfs.AlertCause
		want  string
	}{
		{name: "UNKNOWN_CAUSE", cause: 1, want: "UNKNOWN_CAUSE"},
		{name: "OTHER_CAUSE", cause: 2, want: "OTHER_CAUSE"},
		{name: "TECHNICAL_PROBLEM", cause: 3, want: "TECHNICAL_PROBLEM"},
		{name: "STRIKE", cause: 4, want: "STRIKE"},
		{name: "DEMONSTRATION", cause: 5, want: "DEMONSTRATION"},
		{name: "ACCIDENT", cause: 6, want: "ACCIDENT"},
		{name: "HOLIDAY", cause: 7, want: "HOLIDAY"},
		{name: "WEATHER", cause: 8, want: "WEATHER"},
		{name: "MAINTENANCE", cause: 9, want: "MAINTENANCE"},
		{name: "CONSTRUCTION", cause: 10, want: "CONSTRUCTION"},
		{name: "POLICE_ACTIVITY", cause: 11, want: "POLICE_ACTIVITY"},
		{name: "MEDICAL_EMERGENCY", cause: 12, want: "MEDICAL_EMERGENCY"},
		{name: "zero falls back to UNKNOWN_CAUSE", cause: 0, want: "UNKNOWN_CAUSE"},
		{name: "out-of-range falls back to UNKNOWN_CAUSE", cause: 999, want: "UNKNOWN_CAUSE"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mapAlertCauseToReason(tc.cause))
		})
	}
}
