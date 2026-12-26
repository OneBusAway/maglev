package restapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

func TestStopsForLocationHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=invalid&lat=47.586556&lon=-122.190396")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestStopsForLocationHandlerEndToEnd(t *testing.T) {
	// Mock clock set to Dec 26, 2025. This date was chosen by evaluating the test
	// criteria: we need a day with active stops within the queried location.
	// Any date that satisfies the test requirements against the test GTFS data can be used
	// in the test.

	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 00, 00, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	assert.NotEmpty(t, model.Data.List)

	for i, stop := range model.Data.List {
		assert.NotEmpty(t, stop.ID)
		assert.NotEmpty(t, stop.Name)
		assert.NotZero(t, stop.Lat)
		assert.NotZero(t, stop.Lon)
		assert.NotNil(t, stop.RouteIDs)
		assert.NotNil(t, stop.StaticRouteIDs)

		if i > 0 {
			assert.GreaterOrEqualf(t, stop.ID, model.Data.List[i-1].ID, "stops should be returned in sorted order by id")
		}
	}

	refs := model.Data.References
	assert.NotEmpty(t, refs.Agencies)
	assert.NotEmpty(t, refs.Routes)

	// Verify all referenced route IDs exist in references
	referencedRouteIDs := make(map[string]bool)
	for _, stop := range model.Data.List {
		for _, id := range stop.RouteIDs {
			referencedRouteIDs[id] = true
		}
		for _, id := range stop.StaticRouteIDs {
			referencedRouteIDs[id] = true
		}
	}
	require.NotEmpty(t, referencedRouteIDs, "Test data must have route references to verify")
	refRouteIDs := make(map[string]bool)
	for _, route := range refs.Routes {
		refRouteIDs[route.ID] = true
	}
	for routeID := range referencedRouteIDs {
		assert.Contains(t, refRouteIDs, routeID, "Stop routeId should reference known route")
	}

	// Verify all route agencyIds exist in references
	refAgencyIDs := make(map[string]bool)
	for _, agency := range refs.Agencies {
		refAgencyIDs[agency.ID] = true
	}
	for _, route := range refs.Routes {
		assert.Contains(t, refAgencyIDs, route.AgencyID, "Route agencyId should reference known agency")
	}

	assert.Empty(t, refs.Situations)
	assert.Empty(t, refs.StopTimes)
	assert.Empty(t, refs.Stops)
	assert.Empty(t, refs.Trips)
}

func TestStopsForLocationQuery(t *testing.T) {
	// Stop 2042 only has trips on service c_2713_b_80332_d_56 (Thu/Fri/Sat, May 22 - Sep 6, 2025).
	// Use a Friday within that range to ensure active service.
	clock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&query=2042")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	assert.Equal(t, "2042", model.Data.List[0].Code)
	assert.Equal(t, "Buenaventura Blvd at Eureka Way", model.Data.List[0].Name)
}

func TestStopsForLocationLatSpanAndLonSpan(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&latSpan=0.045&lonSpan=0.059")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.List)
}

func TestStopsForLocationRadius(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=5000")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.List)
}

func TestStopsForLocationLatAndLan(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.362535&radius=1000")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.List)
}

func TestStopsForLocationIsLimitExceeded(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.362535&radius=1000&maxCount=1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Len(t, model.Data.List, 1)
	assert.True(t, model.Data.LimitExceeded)
}

func TestStopsForLocationActiveRoutesOnly(t *testing.T) {
	futureClock := clock.NewMockClock(time.Date(2031, 1, 1, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, futureClock)

	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=5000")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.List, "Should return empty stops when no routes are active")
}

// The cap must apply after inactive stops are dropped, not before.
func TestStopsForLocationRouteTypeCapsAfterServiceFilter(t *testing.T) {
	tests := []struct {
		name        string
		maxCount    string
		expectedIDs []string
	}{
		{name: "caps at two", maxCount: "2", expectedIDs: []string{"25_2047", "25_3049"}},
		{
			name:        "caps at five",
			maxCount:    "5",
			expectedIDs: []string{"25_2033", "25_2047", "25_2048", "25_3048", "25_3049"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
			api := createTestApiWithClock(t, mockClock)

			resp, model := callAPIHandler[StopsResponse](t, api,
				"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=5000&routeType=3&maxCount="+tt.maxCount)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			ids := make([]string, 0, len(model.Data.List))
			for _, stop := range model.Data.List {
				ids = append(ids, stop.ID)
			}
			assert.Equal(t, tt.expectedIDs, ids, "the nearest route-type matches should survive the cap")
			assert.True(t, model.Data.LimitExceeded)

			usedRouteIDs := map[string]bool{}
			for _, stop := range model.Data.List {
				for _, routeID := range stop.RouteIDs {
					usedRouteIDs[routeID] = true
				}
			}
			assert.Len(t, model.Data.References.Routes, len(usedRouteIDs),
				"references should cover the returned stops only")
		})
	}
}

func TestStopsForLocationRouteTypeReportsNoOverflowUnderCap(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=5000&routeType=3&maxCount=1000")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.List)
	assert.False(t, model.Data.LimitExceeded, "everything matching fits under the cap")
}

func TestStopsForLocationHandlerValidatesParameters(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=invalid&lon=-121.74")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestStopsForLocationHandlerValidatesLatLon(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=invalid&lon=invalid")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestStopsForLocationHandlerValidatesLatLonSpan(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&latSpan=invalid&lonSpan=invalid")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestStopsForLocationHandlerValidatesRadius(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=invalid")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestStopsForLocationHandlerClampsMaxCountAboveCap(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)

	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=5000&maxCount=300")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.NotEmpty(t, model.Data.List, "clamped request should still return stops")
	assert.LessOrEqual(t, len(model.Data.List), 250, "results must not exceed the 250 cap")
}

// Raw stop IDs "2" and "9" sort opposite to their combined IDs "SortB_2" and
// "SortA_9", so this distinguishes combined-ID ordering from raw-ID ordering.
func TestStopsForLocationSortsByCombinedStopID(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	lat, lon := 40.583321, -122.426966 // inside the RABA coverage area

	for i, tc := range []struct {
		agencyID string
		stopID   string
	}{
		{"SortB", "2"},
		{"SortA", "9"},
	} {
		_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
			ID: tc.agencyID, Name: tc.agencyID, Url: "http://example.com", Timezone: "America/Los_Angeles",
		})
		require.NoError(t, err)

		routeID, svcID, tripID := tc.agencyID+"R", tc.agencyID+"Svc", tc.agencyID+"T"

		_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
			ID: routeID, AgencyID: tc.agencyID, ShortName: nulls.String("S"), Type: 3,
		})
		require.NoError(t, err)

		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: tc.stopID, Name: nulls.String("Sort Stop"), Lat: lat + float64(i)*0.001, Lon: lon,
		})
		require.NoError(t, err)

		_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
			ID: svcID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
			StartDate: "20240101", EndDate: "20241231",
		})
		require.NoError(t, err)

		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: tripID, RouteID: routeID, ServiceID: svcID})
		require.NoError(t, err)

		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: tc.stopID, StopSequence: 1,
			ArrivalTime: 12 * 3600 * int64(time.Second), DepartureTime: 12 * 3600 * int64(time.Second),
		})
		require.NoError(t, err)
	}

	rebuildStopIndexes(t, api)

	endpoint := fmt.Sprintf("/api/where/stops-for-location.json?key=TEST&lat=%f&lon=%f&radius=2000", lat, lon)
	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	ids := make([]string, 0, len(model.Data.List))
	for _, stop := range model.Data.List {
		ids = append(ids, stop.ID)
	}

	// Assert relative order only, so unrelated stops seeded nearby don't break this.
	idxA, idxB := slices.Index(ids, "SortA_9"), slices.Index(ids, "SortB_2")
	require.NotEqual(t, -1, idxA, "SortA_9 should be returned")
	require.NotEqual(t, -1, idxB, "SortB_2 should be returned")
	assert.Less(t, idxA, idxB, "combined ID order puts SortA_9 before SortB_2")
}

// Platforms inside a station must report the station as their parent, and the
// station must resolve in references.stops once, as it does for /stop/{id}.
func TestStopsForLocationReturnsParentStation(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	lat, lon := 40.585321, -122.426966 // inside the RABA coverage area
	noon := 12 * 3600 * int64(time.Second)

	const (
		agencyID         = "LocParentAgency"
		stationID        = "LocParentStation"
		routeID          = "LocParentRoute"
		stationRouteID   = "LocParentStationRoute"
		serviceID        = "LocParentService"
		pastServiceID    = "LocParentPastService"
		tripID           = "LocParentTrip"
		stationTripID    = "LocParentStationTrip"
		stationTypeValue = 1
	)
	platformIDs := []string{"LocParentPlatformA", "LocParentPlatformB"}

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Location Parent Transit", Url: "http://example.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stationID, Name: nulls.String("Central Station"), Lat: lat, Lon: lon,
		LocationType: nulls.Int64(stationTypeValue),
	})
	require.NoError(t, err)

	for _, service := range []struct{ id, start, end string }{
		{serviceID, "20240101", "20241231"},
		{pastServiceID, "20230101", "20231231"},
	} {
		_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
			ID: service.id, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
			StartDate: service.start, EndDate: service.end,
		})
		require.NoError(t, err)
	}

	for _, trip := range []struct{ routeID, tripID, serviceID string }{
		{routeID, tripID, serviceID},
		{stationRouteID, stationTripID, pastServiceID},
	} {
		_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
			ID: trip.routeID, AgencyID: agencyID, ShortName: nulls.String(trip.routeID), Type: 2,
		})
		require.NoError(t, err)
		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: trip.tripID, RouteID: trip.routeID, ServiceID: trip.serviceID})
		require.NoError(t, err)
	}

	// The station's own route is out of service today, so the station itself
	// is not listed, but its reference still names that route.
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: stationTripID, StopID: stationID, StopSequence: 1, ArrivalTime: noon, DepartureTime: noon,
	})
	require.NoError(t, err)

	for i, platformID := range platformIDs {
		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: platformID, Name: nulls.String(platformID), Lat: lat, Lon: lon + float64(i+1)*0.0001,
			ParentStation: nulls.String(stationID),
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: platformID, StopSequence: int64(i + 1), ArrivalTime: noon, DepartureTime: noon,
		})
		require.NoError(t, err)
	}

	rebuildStopIndexes(t, api)

	endpoint := fmt.Sprintf("/api/where/stops-for-location.json?key=TEST&lat=%f&lon=%f&radius=100", lat, lon)
	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	expectedParentID := utils.FormCombinedID(agencyID, stationID)
	for _, platformID := range platformIDs {
		platformIdx := slices.IndexFunc(model.Data.List, func(s models.Stop) bool {
			return s.ID == utils.FormCombinedID(agencyID, platformID)
		})
		require.NotEqual(t, -1, platformIdx, "%s should be returned", platformID)
		assert.Equal(t, expectedParentID, model.Data.List[platformIdx].Parent)
	}

	require.Len(t, model.Data.References.Stops, 1, "the shared station should be referenced once")
	station := model.Data.References.Stops[0]
	assert.Equal(t, expectedParentID, station.ID)
	assert.Equal(t, stationTypeValue, station.LocationType)

	combinedStationRouteID := utils.FormCombinedID(agencyID, stationRouteID)
	assert.Contains(t, station.RouteIDs, combinedStationRouteID)
	assert.True(t, slices.ContainsFunc(model.Data.References.Routes, func(r models.Route) bool {
		return r.ID == combinedStationRouteID
	}), "the station's routes must resolve in references.routes")
}

func TestStopsForLocationHandlerValidatesMaxCount(t *testing.T) {
	api := createTestApi(t)

	tests := []struct {
		name        string
		maxCount    string
		wantStatus  int
		wantMessage string
	}{
		{"non-numeric string", "invalid", http.StatusBadRequest, `Invalid field value for field "maxCount".`},
		{"64-bit integer overflow", "99999999999", http.StatusBadRequest, `Invalid field value for field "maxCount".`},
		{"int32 overflow 2147483648", "2147483648", http.StatusBadRequest, `Invalid field value for field "maxCount".`},
		{"int32 underflow -2147483649", "-2147483649", http.StatusBadRequest, `Invalid field value for field "maxCount".`},
		{"max int32 2147483647 accepted", "2147483647", http.StatusOK, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=1000&maxCount=" + tt.maxCount
			resp, model := callAPIHandler[models.ResponseModel](t, api, url)
			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			assert.Equal(t, tt.wantStatus, model.Code)
			if tt.wantMessage != "" {
				assert.Contains(t, maxCountFieldErrors(t, model.Data), tt.wantMessage)
			}
		})
	}
}

func TestStopsForLocationHandlerRouteTypeErrorLimit(t *testing.T) {
	invalidTypes := strings.Repeat("bad,", 14) + "bad"

	url := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&routeType=" + invalidTypes
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, url)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	routeTypeErrors := model.Data.FieldErrors["routeType"]
	assert.Len(t, routeTypeErrors, 1, "Should return a single error for invalid routeType")
	assert.Contains(t, routeTypeErrors[0], "Invalid field value for field", "Error should use standard generic message")
}

func TestStopsForLocationHandlerRouteTypeInvalidTokens(t *testing.T) {
	tests := []struct {
		name      string
		routeType string
	}{
		{
			name:      "trailing letters after digit",
			routeType: "3abc",
		},
		{
			name:      "alphanumeric identifier",
			routeType: "bus",
		},
		{
			name:      "trailing letters in list",
			routeType: "1,2,bad3",
		},
		{
			name:      "trailing underscore",
			routeType: "3_extra",
		},
		{
			name:      "64-bit integer overflow exceeding int32",
			routeType: "99999999999",
		},
		{
			name:      "int32 max plus one",
			routeType: "2147483648",
		},
		{
			name:      "int32 min minus one",
			routeType: "-2147483649",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApi(t)
			url := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&routeType=" + tt.routeType
			resp, model := callAPIHandler[StopsResponse](t, api, url)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			routeTypeErrors := model.Data.FieldErrors["routeType"]
			require.Len(t, routeTypeErrors, 1, "Should return a single error for invalid routeType")
			assert.Contains(t, routeTypeErrors[0], "Invalid field value for field", "Error should use standard generic message")
		})
	}
}

func TestStopsForLocationHandlerRouteTypeTooManyTokens(t *testing.T) {
	tokens := make([]string, 150)
	for i := range tokens {
		tokens[i] = fmt.Sprintf("%d", i)
	}
	manyTokens := strings.Join(tokens, ",")

	url := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&routeType=" + manyTokens
	api := createTestApi(t)
	resp, model := callAPIHandler[models.ResponseModel](t, api, url)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	data, ok := model.Data.(map[string]any)
	require.True(t, ok, "response data should be a map")

	fieldErrors, ok := data["fieldErrors"].(map[string]any)
	require.True(t, ok, "data should contain fieldErrors map")

	routeTypeErrors, ok := fieldErrors["routeType"].([]any)
	require.True(t, ok, "fieldErrors should contain routeType errors list")

	assert.Len(t, routeTypeErrors, 1, "Should return single error for too many tokens")

	firstError, ok := routeTypeErrors[0].(string)
	require.True(t, ok)
	assert.Contains(t, firstError, "too many route types", "Error should mention the token limit")
}

func TestStopsForLocationHandlerRouteTypeAtLimit(t *testing.T) {
	tokens := make([]string, 100)
	for i := range tokens {
		tokens[i] = fmt.Sprintf("%d", i)
	}
	validTypes := strings.Join(tokens, ",")

	url := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&routeType=" + validTypes
	api := createTestApi(t)
	resp, _ := callAPIHandler[StopsResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode, "100 tokens should be accepted (at the limit)")
}

func TestStopsForLocationHandlerRouteTypeMixedValidInvalid(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[models.ResponseModel](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&routeType=1,bad,2,invalid,3")

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	data, ok := model.Data.(map[string]any)
	require.True(t, ok, "response data should be a map")

	fieldErrors, ok := data["fieldErrors"].(map[string]any)
	require.True(t, ok, "data should contain fieldErrors map")

	routeTypeErrors, ok := fieldErrors["routeType"].([]any)
	require.True(t, ok, "fieldErrors should contain routeType errors list")

	assert.Len(t, routeTypeErrors, 1, "Should return a single error for invalid routeType")

	for _, err := range routeTypeErrors {
		errStr, ok := err.(string)
		require.True(t, ok)
		assert.Contains(t, errStr, "Invalid field value for field", "Error should use standard generic message")
	}
}

func TestStopsForLocationHandlerRouteTypeValidMultiple(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500&routeType=1,2,3")

	assert.Equal(t, http.StatusOK, resp.StatusCode, "Valid route types should be accepted")
	assert.NotNil(t, model.Data.List)
	assert.NotEmpty(t, model.Data.References.Agencies)
	assert.NotEmpty(t, model.Data.References.Routes)
}

func TestStopsForLocationHandlerRepeatedRouteType(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 12, 26, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	// RABA is a bus agency (route_type=3), so routeType=0 alone returns no stops,
	// whereas repeated routeType=0&routeType=3 must include the bus stops.
	resp0, model0 := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500&routeType=0")
	require.Equal(t, http.StatusOK, resp0.StatusCode)
	require.Empty(t, model0.Data.List)

	respBoth, modelBoth := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500&routeType=0&routeType=3")
	require.Equal(t, http.StatusOK, respBoth.StatusCode)
	assert.NotEmpty(t, modelBoth.Data.List, "repeated routeType params should be combined")

	respBad, modelBad := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500&routeType=3&routeType=garbage")
	assert.Equal(t, http.StatusBadRequest, respBad.StatusCode)
	assert.NotEmpty(t, modelBad.Data.FieldErrors["routeType"])
}

// Stop 2042 runs Thu/Fri/Sat only, so a Monday leaves it with no active service.
func TestStopsForLocationQueryIgnoresActiveService(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 6, 16, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&query=2042")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1, "stop-code lookup should not depend on the queried date")
	assert.Equal(t, "2042", model.Data.List[0].Code)
}

// A radius that excludes the match still returns it as the closest candidate.
func TestStopsForLocationQueryFallsBackToClosestMatch(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.62&lon=-122.39&radius=1&query=2042")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1, "closest code match should be returned when none are in bounds")
	assert.Equal(t, "2042", model.Data.List[0].Code)
}

// Merged feeds can repeat a stop code. DupB is seeded nearer than DupA, which sorts first by id.
func TestStopsForLocationQueryTruncatesToMaxCount(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	lat, lon := 40.583321, -122.426966
	const sharedCode = "DUPCODE"

	for i, agencyID := range []string{"DupA", "DupB"} {
		_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
			ID: agencyID, Name: agencyID, Url: "http://example.com", Timezone: "America/Los_Angeles",
		})
		require.NoError(t, err)

		routeID, svcID, tripID, stopID := agencyID+"R", agencyID+"Svc", agencyID+"T", agencyID+"S"

		_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
			ID: routeID, AgencyID: agencyID, ShortName: nulls.String("D"), Type: 3,
		})
		require.NoError(t, err)

		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: stopID, Code: nulls.String(sharedCode), Name: nulls.String("Dup Stop"),
			Lat: lat + float64(1-i)*0.001, Lon: lon,
		})
		require.NoError(t, err)

		_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
			ID: svcID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
			StartDate: "20240101", EndDate: "20241231",
		})
		require.NoError(t, err)

		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: tripID, RouteID: routeID, ServiceID: svcID})
		require.NoError(t, err)

		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: stopID, StopSequence: 1,
			ArrivalTime: 12 * 3600 * int64(time.Second), DepartureTime: 12 * 3600 * int64(time.Second),
		})
		require.NoError(t, err)
	}

	rebuildStopIndexes(t, api)

	endpoint := fmt.Sprintf(
		"/api/where/stops-for-location.json?key=TEST&lat=%f&lon=%f&radius=2000&query=%s&maxCount=1",
		lat, lon, sharedCode)
	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1, "in-bounds matches should be truncated to maxCount")
	assert.Equal(t, "DupB_DupBS", model.Data.List[0].ID, "the nearest match should survive the cap")
	assert.True(t, model.Data.LimitExceeded)
}

func TestStopsForLocationQueryOutOfArea(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)
	// Use coordinates far from the RABA service area to verify global stop code search
	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=0.0&lon=0.0&query=2042")

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// curl https://api.pugetsound.onebusaway.org/api/where/stops-for-location.json?key=TEST&lat=0.0&lon=0.0&query=10914
	// returns no results.
	assert.Empty(t, model.Data.List)
}

// A point ~3.3km north of RABA's coverage edge (max lat ~40.9373) falls within the
// 10km default radius query mode should use, but outside the 600m non-query default —
// the out-of-range check must use the same widened bounds the search itself does.
func TestStopsForLocationQueryOutOfRangeUsesWidenedRadius(t *testing.T) {
	clock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, clock)

	resp, model := callAPIHandler[StopsResponse](t, api,
		"/api/where/stops-for-location.json?key=TEST&lat=40.9673&lon=-122.098197&query=2042")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, model.Data.OutOfRange, "query mode should widen the search radius before checking range")
	require.Len(t, model.Data.List, 1)
	assert.Equal(t, "2042", model.Data.List[0].Code)
}

func TestStopsForLocationMissingLat(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lon=-122.426966")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.True(t, model.Data.OutOfRange)
	assert.Empty(t, model.Data.List)
}

func TestStopsForLocationMissingLon(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.True(t, model.Data.OutOfRange)
	assert.Empty(t, model.Data.List)
}

func TestStopsForLocationMissingBothLatAndLon(t *testing.T) {
	api := createTestApi(t)
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.True(t, model.Data.OutOfRange)
	assert.Empty(t, model.Data.List)
}

// TestStopsForLocationHandlerOmitsAmbientSituations verifies that a matching stop
// alert leaves situation references empty while preserving the stop and references.
func TestStopsForLocationHandlerOmitsAmbientSituations(t *testing.T) {
	// Setup Mock Clock
	mockClock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)

	// Add a test alert targeting a SPECIFIC STOP (Stop 2042) using the correct gtfs.Alert structure
	stopID := "2042"
	mockAlert := gtfs.Alert{
		ID: "test-alert-stop-2042",
		InformedEntities: []gtfs.AlertInformedEntity{
			{StopID: &stopID},
		},
		Description: []gtfs.AlertText{
			{Text: "Stop 2042 is closed today", Language: "en"},
		},
	}
	api.GtfsManager.AddAlertForTest(mockAlert)

	// Call the API and force it to find Stop 2042 using the query parameter
	resp, model := callAPIHandler[StopsResponse](t, api, "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&query=2042")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Len(t, model.Data.List, 1)

	assert.Equal(t, "25_2042", model.Data.List[0].ID)
	refs := model.Data.References
	assert.NotEmpty(t, refs.Agencies)
	assert.NotEmpty(t, refs.Routes)
	assert.Equal(t, []models.Situation{}, refs.Situations)
}

// TestStopsForLocationHonorsIncludeReferences verifies that includeReferences
// controls agency and route references while situation references remain empty.
func TestStopsForLocationHonorsIncludeReferences(t *testing.T) {
	tests := []struct {
		name             string
		param            string
		expectReferences bool
	}{
		{name: "omitted", param: "", expectReferences: true},
		{name: "true", param: "&includeReferences=true", expectReferences: true},
		{name: "false", param: "&includeReferences=false", expectReferences: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClock := clock.NewMockClock(time.Date(2025, 6, 13, 14, 0, 0, 0, time.UTC))
			api := createTestApiWithClock(t, mockClock)

			stopID := "2042"
			api.GtfsManager.AddAlertForTest(gtfs.Alert{
				ID:               "test-alert-stop-2042",
				InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}},
				Description:      []gtfs.AlertText{{Text: "Stop 2042 is closed today", Language: "en"}},
			})

			resp, model := callAPIHandler[StopsResponse](t, api,
				"/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&query=2042"+tt.param)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, model.Data.List, 1, "the stop itself is returned either way")

			refs := model.Data.References
			if tt.expectReferences {
				assert.NotEmpty(t, refs.Agencies)
				assert.NotEmpty(t, refs.Routes)
				assert.Equal(t, []models.Situation{}, refs.Situations)
			} else {
				assert.Empty(t, refs.Agencies)
				assert.Empty(t, refs.Routes)
				assert.Empty(t, refs.Situations)
			}
		})
	}
}

// The time parameter also accepts yyyy-MM-dd_HH-mm-ss, which was previously read as
// epoch millis and silently resolved to 1970.
func TestStopsForLocationAcceptsDocumentedTimeFormats(t *testing.T) {
	// 2025-06-13 14:00:00 in RABA's timezone, a date the fixture has service on.
	const serviceDateEpochMs = "1749848400000"

	tests := []struct {
		name        string
		timeParam   string
		expectStops bool
	}{
		{name: "epoch millis", timeParam: serviceDateEpochMs, expectStops: true},
		{name: "date and time", timeParam: "2025-06-13_14-00-00", expectStops: true},
		{name: "date only", timeParam: "2025-06-13", expectStops: false},
		{name: "malformed", timeParam: "garbage", expectStops: false},
		{name: "absent", timeParam: "", expectStops: false},
	}

	var epochStopIDs []string

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A clock outside the fixture's service dates returns nothing, so a time
			// that parses shows up as a non-empty result rather than a shifted count.
			futureClock := clock.NewMockClock(time.Date(2031, 1, 1, 12, 0, 0, 0, time.UTC))
			api := createTestApiWithClock(t, futureClock)

			endpoint := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500"
			if tt.timeParam != "" {
				endpoint += "&time=" + tt.timeParam
			}
			resp, model := callAPIHandler[StopsResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode, "an unparseable time is served, not rejected")

			stopIDs := make([]string, 0, len(model.Data.List))
			for _, stop := range model.Data.List {
				stopIDs = append(stopIDs, stop.ID)
			}

			if !tt.expectStops {
				assert.Empty(t, stopIDs, "no service is active at the clock's date")
				assert.False(t, model.Data.LimitExceeded,
					"spec Extension 5a: an empty result because no stop has active service is not a limit")
				return
			}

			require.NotEmpty(t, stopIDs)
			if epochStopIDs == nil {
				epochStopIDs = stopIDs
				return
			}
			assert.Equal(t, epochStopIDs, stopIDs, "every accepted form of the same date selects the same stops")
		})
	}
}

// Spec Extension 5a: when no stop in the search area has any active route for the
// requested time, the response is an empty list with limitExceeded and outOfRange
// both false. The geospatial query's cap is computed before the active-service
// filter, so it must not leak through as limitExceeded on an empty result.
func TestStopsForLocationDoesNotReportLimitExceededWhenNoStopHasActiveService(t *testing.T) {
	// A clock outside the fixture's service dates, so every stop is filtered out.
	futureClock := clock.NewMockClock(time.Date(2031, 1, 1, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, futureClock)

	// maxCount=1 trips the geospatial cap, which is what used to surface as
	// limitExceeded on a result the active-service filter had emptied.
	endpoint := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500&maxCount=1"

	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.List, "no service is active at the clock's date")
	assert.False(t, model.Data.LimitExceeded, "an empty result is not a truncated result")
	assert.False(t, model.Data.OutOfRange)
}

// A service date is a local calendar date, so the date is taken in the agency's
// timezone even when the server clock's own date has already rolled over.
func TestStopsForLocationUsesAgencyDateForCurrentTime(t *testing.T) {
	// Both instants are Friday 2025-06-13 in RABA's America/Los_Angeles, but the
	// second has already rolled over to the 14th in UTC.
	middayLocal := clock.NewMockClock(time.Date(2025, 6, 13, 20, 0, 0, 0, time.UTC))
	lateEveningLocal := clock.NewMockClock(time.Date(2025, 6, 14, 5, 0, 0, 0, time.UTC))

	stopIDsAt := func(c clock.Clock, timeParam string) []string {
		api := createTestApiWithClock(t, c)
		endpoint := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500"
		if timeParam != "" {
			endpoint += "&time=" + timeParam
		}
		resp, model := callAPIHandler[StopsResponse](t, api, endpoint)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		stopIDs := make([]string, 0, len(model.Data.List))
		for _, stop := range model.Data.List {
			stopIDs = append(stopIDs, stop.ID)
		}
		return stopIDs
	}

	// Each route to the fallback has to land on the agency's date.
	tests := []struct {
		name      string
		timeParam string
	}{
		{name: "absent", timeParam: ""},
		{name: "malformed", timeParam: "garbage"},
		{name: "zero epoch", timeParam: "0"},
		{name: "negative epoch", timeParam: "-5"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expected := stopIDsAt(middayLocal, tt.timeParam)
			require.NotEmpty(t, expected)
			assert.Equal(t, expected, stopIDsAt(lateEveningLocal, tt.timeParam),
				"the same local service date must select the same stops on both sides of UTC midnight")
		})
	}
}

// TestStopsForLocationNegativeEpochFallsBackToCurrentTime verifies that passing a negative
// epoch timestamp (e.g. time=-5) is treated as an unparseable time and falls back to the
// current time ("now") rather than 1969/1970, matching Java reference server behavior.
func TestStopsForLocationNegativeEpochFallsBackToCurrentTime(t *testing.T) {
	// A mock clock on a service date when RABA has active service (2025-06-13 14:00:00 local).
	serviceClock := clock.NewMockClock(time.Date(2025, 6, 13, 21, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, serviceClock)

	baseURL := "/api/where/stops-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=2500"

	respDefault, modelDefault := callAPIHandler[StopsResponse](t, api, baseURL)
	require.Equal(t, http.StatusOK, respDefault.StatusCode)
	require.NotEmpty(t, modelDefault.Data.List, "stops must be returned for active service date")

	for _, rawTime := range []string{"-5", "-1", "-0"} {
		t.Run("time="+rawTime, func(t *testing.T) {
			respNeg, modelNeg := callAPIHandler[StopsResponse](t, api, baseURL+"&time="+rawTime)
			require.Equal(t, http.StatusOK, respNeg.StatusCode)
			assert.Equal(t, modelDefault.Data.List, modelNeg.Data.List,
				"negative epoch time=%s must fall back to current time and return identical stops", rawTime)
			assert.Equal(t, modelDefault.Data.References, modelNeg.Data.References,
				"negative epoch time=%s references must match current time fallback", rawTime)
		})
	}
}

// TestStopsForLocationStopCodeFallback tests that a stop entry with no stop_code defined in the
// feed falls back to the raw stop entity id for stop.Code.
func TestStopsForLocationStopCodeFallback(t *testing.T) {
	const (
		agencyID = "A1"
		stopID   = "S1"
		routeID  = "R1"
		svcID    = "SVC1"
		tripID   = "Trip1"
		lat      = "40.583321"
		lon      = "-122.426966"
	)

	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			agencyID + ",Agency 1,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			routeID + "," + agencyID + ",A1-R1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			svcID + ",1,1,1,1,1,1,1,20240101,20241231\n",
		// The feed defines no stop_code for the stop.
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			stopID + ",No Code Stop," + lat + "," + lon + "\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			routeID + "," + svcID + "," + tripID + "\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripID + ",12:00:00,12:00:00," + stopID + ",1\n" +
			tripID + ",12:05:00,12:05:00," + stopID + ",2\n",
	}

	api := createTestApiWithGTFSFixture(t, mockClock, "no-stop-code.zip", files)

	endpoint := fmt.Sprintf("/api/where/stops-for-location.json?key=TEST&lat=%s&lon=%s&radius=100", lat, lon)
	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Len(t, model.Data.List, 1, "expected only 1 stop returned, got: %d", len(model.Data.List))

	stop := model.Data.List[0]

	assert.Equal(t, stopID, stop.Code, "stop_code should fall back to the raw stop entity id when stop_code is not defined in the feed")
}

// A stop without a stop_code can be found by the id it shows as its code, as in
// Java's stop search index. A stop with a stop_code is found only by that code.
func TestStopsForLocationQueryMatchesStopCodeFallback(t *testing.T) {
	const lat, lon = "40.583321", "-122.426966"

	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Agency 1,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R1,A1,A1-R1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"SVC1,1,1,1,1,1,1,1,20240101,20241231\n",
		"stops.txt": "stop_id,stop_code,stop_name,stop_lat,stop_lon\n" +
			"S1,,No Code Stop," + lat + "," + lon + "\n" +
			"S2,C2,Coded Stop,40.584,-122.427\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"R1,SVC1,Trip1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"Trip1,12:00:00,12:00:00,S1,1\n" +
			"Trip1,12:05:00,12:05:00,S2,2\n",
	}
	api := createTestApiWithGTFSFixture(t, mockClock, "stop-code-query.zip", files)

	for _, tt := range []struct {
		query   string
		wantIDs []string
	}{
		{"S1", []string{"A1_S1"}}, // no stop_code: matched by its id
		{"C2", []string{"A1_S2"}}, // matched by its stop_code
		{"S2", nil},               // has a stop_code, so its id isn't searchable
	} {
		t.Run(tt.query, func(t *testing.T) {
			endpoint := fmt.Sprintf("/api/where/stops-for-location.json?key=TEST&lat=%s&lon=%s&query=%s", lat, lon, tt.query)
			resp, model := callAPIHandler[StopsResponse](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			var gotIDs []string
			for _, stop := range model.Data.List {
				gotIDs = append(gotIDs, stop.ID)
			}
			assert.Equal(t, tt.wantIDs, gotIDs)
		})
	}
}

func TestStopsForLocation_AgencyWithUnderscore(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC))
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"AGENCY_ONE,Agency One,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ROUTE_100,AGENCY_ONE,100,Route 100,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20241231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,47.6062,-122.3321\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"ROUTE_100,svc1,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,12:00:00,12:00:00,s1,1\n" +
			"t1,12:05:00,12:05:00,s1,2\n",
	}

	api := createTestApiWithGTFSFixture(t, mockClock, "agency-underscore-location.zip", files)

	endpoint := "/api/where/stops-for-location.json?key=TEST&lat=47.6062&lon=-122.3321&radius=1000"
	resp, model := callAPIHandler[StopsResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)

	assert.Equal(t, []string{"AGENCY_ONE_ROUTE_100"}, model.Data.List[0].RouteIDs)

	require.Len(t, model.Data.References.Agencies, 1)
	assert.Equal(t, "AGENCY_ONE", model.Data.References.Agencies[0].ID)

	require.Len(t, model.Data.References.Routes, 1)
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", model.Data.References.Routes[0].ID)
	assert.Equal(t, "AGENCY_ONE", model.Data.References.Routes[0].AgencyID)
}

// TestStopsForLocationServiceInterval verifies that the stops-for-location endpoint
// filters stops using the service interval (00:00–24:00), matching the nearby-stops
// behaviour already tested for arrivals-and-departures.
//
// Feed layout (from nearbyIntervalFiles):
//
//	s-found  – the anchor stop visited at 10:00 (bus, inside the bounds)
//	s-2300   – visited at 23:00 by bus  → within interval → returned
//	s-2400   – visited at 24:00 by bus  → within interval → returned
//	s-2500   – visited at 25:00 by bus only → outside interval → dropped (geospatial)
//	s-mixed  – visited at 25:00 AND 10:00 by bus → has in-interval visit → returned
//	s-split  – visited at 25:00 by bus, 10:00 by tram → bus outside interval, tram inside
//	           → with routeType=3 (bus) it is dropped; without routeType it appears
//
// All stops sit within a small radius around s-found (37.7749, -122.4194) with a
// wide-enough search radius; the clock is nearbyIntervalClock (Mon noon UTC).
func TestStopsForLocationServiceInterval(t *testing.T) {
	files := nearbyIntervalFiles()
	// stops.txt in nearbyIntervalFiles does not define stop_code; add stop_code matching stop_id
	// so stop-code queries (query != "") can look up candidates by code.
	files["stops.txt"] = "stop_id,stop_code,stop_name,stop_lat,stop_lon\n" +
		"s-found,s-found,Found,37.7749,-122.4194\n" +
		"s-2300,s-2300,Visited 23:00,37.7752,-122.4194\n" +
		"s-2400,s-2400,Visited 24:00,37.7753,-122.4194\n" +
		"s-2500,s-2500,Visited 25:00 only,37.7754,-122.4194\n" +
		"s-mixed,s-mixed,Visited 25:00 and 10:00,37.7755,-122.4194\n" +
		"s-split,s-split,Bus 25:00 and tram 10:00,37.7756,-122.4194\n" +
		"s-far,s-far,Terminal,37.8749,-122.4194\n"

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "nearby-interval-sfl.zip", files)

	const (
		lat    = "37.7749"
		lon    = "-122.4194"
		radius = "1000"
	)
	baseURL := "/api/where/stops-for-location.json?key=TEST&lat=" + lat + "&lon=" + lon + "&radius=" + radius

	tests := []struct {
		name        string
		extraParams string
		wantIDs     []string            // combined stop IDs that must be present
		dontWantIDs []string            // combined stop IDs that must be absent
		wantRoutes  map[string][]string // optional: expected route IDs for specific stops
	}{
		{
			name:       "stop visited at 23:00 is within interval and included",
			wantIDs:    []string{nearbyIntervalAgencyID + "_s-2300"},
			wantRoutes: map[string][]string{nearbyIntervalAgencyID + "_s-2300": {nearbyIntervalAgencyID + "_bus"}},
		},
		{
			name:       "stop visited at 24:00 is within interval and included",
			wantIDs:    []string{nearbyIntervalAgencyID + "_s-2400"},
			wantRoutes: map[string][]string{nearbyIntervalAgencyID + "_s-2400": {nearbyIntervalAgencyID + "_bus"}},
		},
		{
			name:        "stop visited only at 25:00 is outside interval and dropped",
			dontWantIDs: []string{nearbyIntervalAgencyID + "_s-2500"},
		},
		{
			name:        "routeType=3 drops s-split whose only bus visit is at 25:00",
			extraParams: "&routeType=3",
			wantIDs:     []string{nearbyIntervalAgencyID + "_s-2400"},
			dontWantIDs: []string{nearbyIntervalAgencyID + "_s-split"},
			wantRoutes: map[string][]string{
				nearbyIntervalAgencyID + "_s-2400": {nearbyIntervalAgencyID + "_bus"},
			},
		},
		{
			name:        "stop-code query bypasses interval filter and keeps all routes",
			extraParams: "&query=s-split",
			wantIDs:     []string{nearbyIntervalAgencyID + "_s-split"},
			wantRoutes: map[string][]string{
				nearbyIntervalAgencyID + "_s-split": {nearbyIntervalAgencyID + "_bus", nearbyIntervalAgencyID + "_tram"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[StopsResponse](t, api, baseURL+tt.extraParams)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			gotIDs := make([]string, 0, len(model.Data.List))
			for _, stop := range model.Data.List {
				gotIDs = append(gotIDs, stop.ID)
			}

			for _, want := range tt.wantIDs {
				assert.Contains(t, gotIDs, want, "expected stop %q to be present", want)
			}
			for _, noWant := range tt.dontWantIDs {
				assert.NotContains(t, gotIDs, noWant, "expected stop %q to be absent", noWant)
			}

			if tt.wantRoutes != nil {
				for stopID, expectedRoutes := range tt.wantRoutes {
					for _, stop := range model.Data.List {
						if stop.ID == stopID {
							assert.ElementsMatch(t, expectedRoutes, stop.RouteIDs, "routes for stop %q", stopID)
						}
					}
				}
			}
		})
	}
}
