package restapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

// scheduleForRouteFixedClock is the mock-clock instant used across schedule-for-route
// tests; 2025-06-12 12:00 UTC corresponds to a known service date in the RABA test data.
var scheduleForRouteFixedClock = time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

func newScheduleForRouteAPI(t *testing.T) *RestAPI {
	t.Helper()
	return createTestApiWithClock(t, clock.NewMockClock(scheduleForRouteFixedClock))
}

func scheduleForRouteURL(routeID, date string) string {
	u := "/api/where/schedule-for-route/" + routeID + ".json?key=TEST"
	if date != "" {
		u += "&date=" + date
	}
	return u
}

func assertScheduleOK(t *testing.T, resp *http.Response, model ScheduleForRouteResponse) {
	t.Helper()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
}

func assertScheduleErr(t *testing.T, resp *http.Response, model ScheduleForRouteResponse, wantCode int, wantText string) {
	t.Helper()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, wantCode, model.Code)
	assert.Equal(t, wantText, model.Text)
}

func agencyDate(t *testing.T, ymd string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	d, err := time.ParseInLocation("2006-01-02", ymd, loc)
	require.NoError(t, err)
	return d
}

func TestScheduleForRouteHandler(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID

	t.Run("Valid route", func(t *testing.T) {
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))

		assertScheduleOK(t, resp, model)

		expectedScheduleDate := agencyDate(t, "2025-06-12")

		entry := model.Data.Entry
		assert.Equal(t, routeID, entry.RouteID)
		assert.Equal(t, expectedScheduleDate.UnixMilli(), entry.ScheduleDate)

		require.NotEmpty(t, entry.ServiceIDs)

		require.NotEmpty(t, entry.StopTripGroupings)

		firstGrouping := entry.StopTripGroupings[0]
		assert.NotEmpty(t, firstGrouping.DirectionID)
		assert.NotEmpty(t, firstGrouping.TripHeadsigns)
		assert.NotEmpty(t, firstGrouping.StopIDs)
		assert.NotEmpty(t, firstGrouping.TripIDs)
		require.NotEmpty(t, firstGrouping.TripsWithStopTimes)

		firstTripWithStops := firstGrouping.TripsWithStopTimes[0]
		require.Contains(t, firstTripWithStops.TripID, "_", "TripID should be combined with agency prefix")

		require.NotEmpty(t, firstTripWithStops.StopTimes)

		st0 := firstTripWithStops.StopTimes[0]
		assert.True(t, st0.ArrivalEnabled)
		assert.True(t, st0.DepartureEnabled)
		assert.GreaterOrEqual(t, st0.DepartureTime.Duration, st0.ArrivalTime.Duration)

		assert.NotEmpty(t, model.Data.References.StopTimes)
		firstRefST := model.Data.References.StopTimes[0]
		require.Contains(t, firstRefST.TripID, "_", "tripId should be a combined ID")
		require.Contains(t, firstRefST.StopID, "_", "stopId should be a combined ID")
	})

	t.Run("Invalid route", func(t *testing.T) {
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID+"notexist", ""))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, model.Code)
	})
}

func TestScheduleForRouteHandlerDateParam(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID

	t.Run("No date param uses current date", func(t *testing.T) {
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, ""))

		assertScheduleOK(t, resp, model)

		// Clock is 2025-06-12 12:00 UTC = 2025-06-12 05:00 PDT, so start of day in LA is 2025-06-12.
		expectedScheduleDate := agencyDate(t, "2025-06-12")
		assert.Equal(t, expectedScheduleDate.UnixMilli(), model.Data.Entry.ScheduleDate)
	})

	t.Run("Invalid date format returns 400 with fieldErrors", func(t *testing.T) {
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025/06/12"))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, http.StatusBadRequest, model.Code)
		assert.Contains(t, model.Data.FieldErrors, "date", "fieldErrors should contain a 'date' key")
	})

	t.Run("Epoch ms date parsed as Java OBA compatibility", func(t *testing.T) {
		// date=0 → epoch start (1970-01-01) → before the route's planned span → ServiceDateOutOfRange
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "0"))
		assertScheduleErr(t, resp, model, 200, "ServiceDateOutOfRange")
	})

	t.Run("Epoch ms for valid service date returns schedule", func(t *testing.T) {
		// 1749711600000 = 2025-06-12 00:00:00 PDT (America/Los_Angeles), which has RABA service.
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "1749711600000"))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.NotEqual(t, "NoServiceThatDay", model.Text)
		assert.NotEmpty(t, model.Data.Entry.StopTripGroupings)
	})
}

func TestScheduleForRouteHandlerDateValidationPrecedesLookup(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	knownRouteID := testdata.Route1.ID

	tests := []struct {
		name             string
		routeID          string
		date             string
		expectedStatus   int
		expectFieldError bool
	}{
		{
			name:             "unknown agency with an invalid date",
			routeID:          "99_1001",
			date:             "garbage",
			expectedStatus:   http.StatusBadRequest,
			expectFieldError: true,
		},
		{
			name:             "known route with an invalid date",
			routeID:          knownRouteID,
			date:             "garbage",
			expectedStatus:   http.StatusBadRequest,
			expectFieldError: true,
		},
		{
			name:           "unknown agency with a valid date",
			routeID:        "99_1001",
			date:           "2025-06-12",
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "unknown route with a valid date",
			routeID:        "25_9999999",
			date:           "2025-06-12",
			expectedStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(tt.routeID, tt.date))

			assert.Equal(t, tt.expectedStatus, resp.StatusCode)
			assert.Equal(t, tt.expectedStatus, model.Code)

			if !tt.expectFieldError {
				return
			}

			assert.Contains(t, model.Data.FieldErrors, "date")
			assert.NotEmpty(t, model.Data.FieldErrors["date"])
		})
	}
}

// Regression for #790: serviceIds must be derived from the route's actual
// trips, not from the agency's active service IDs for the day. Route 25_1885
// uses only c_868_b_79978_d_31, while several other services are active on
// the same weekday — the response must include only the route-scoped set.
func TestScheduleForRouteHandler_ServiceIDsScopedToRoute(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := utils.FormCombinedID("25", "1885")
	expectedServiceID := utils.FormCombinedID("25", "c_868_b_79978_d_31")

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	assert.ElementsMatch(t, []string{expectedServiceID}, model.Data.Entry.ServiceIDs,
		"serviceIds must be scoped to the route's trips, not agency-wide active services")
}

func TestScheduleForRouteHandler_DirectionIDMatchesCSV(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := utils.FormCombinedID("25", "1885")
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	groupings := model.Data.Entry.StopTripGroupings
	require.Len(t, groupings, 2, "route 25_1885 has trips in both directions")

	tripDirByID := make(map[string]string, len(model.Data.References.Trips))
	for _, tr := range model.Data.References.Trips {
		tripDirByID[tr.ID] = tr.DirectionID
	}

	assert.Equal(t, "0", groupings[0].DirectionID)
	assert.Equal(t, "1", groupings[1].DirectionID)

	for _, g := range groupings {
		require.NotEmpty(t, g.TripIDs)
		for _, tid := range g.TripIDs {
			assert.Equal(t, g.DirectionID, tripDirByID[tid],
				"group %q trip %q should have CSV direction_id %q, got %q", g.DirectionID, tid, g.DirectionID, tripDirByID[tid])
		}
	}
}

func TestScheduleForRouteHandler_TripsWithoutDirectionGroupedSeparately(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("25_15", "2025-06-12"))
	assertScheduleOK(t, resp, model)

	tripIDsByDirection := make(map[string][]string)
	for _, grouping := range model.Data.Entry.StopTripGroupings {
		tripIDsByDirection[grouping.DirectionID] = grouping.TripIDs
	}
	require.Len(t, tripIDsByDirection, 3)

	tripsWithoutDirection := []string{"25_Route 15 Northbound 2 Vets Home", "25_Route 15 Southbound"}
	assert.Equal(t, tripsWithoutDirection, tripIDsByDirection[""])
	for _, tripID := range tripsWithoutDirection {
		assert.NotContains(t, tripIDsByDirection["0"], tripID)
	}
}

func TestScheduleForRouteHandler_WithReferences(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.References.Agencies)
	require.NotEmpty(t, model.Data.References.Routes)
	require.NotEmpty(t, model.Data.References.Trips)
	require.NotEmpty(t, model.Data.References.Stops)
	require.NotEmpty(t, model.Data.References.StopTimes)
}

func TestScheduleForRouteWithoutReferences(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID
	url := scheduleForRouteURL(routeID, "2025-06-12") + "&includeReferences=false"
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Schedule entry should still be populated
	entry := model.Data.Entry
	assert.Equal(t, routeID, entry.RouteID)
	assert.NotEmpty(t, entry.ServiceIDs)
	assert.NotEmpty(t, entry.StopTripGroupings)

	// All reference collections should be empty
	refs := model.Data.References
	assert.Empty(t, refs.Agencies)
	assert.Empty(t, refs.Routes)
	assert.Empty(t, refs.Trips)
	assert.Empty(t, refs.Stops)
	assert.Empty(t, refs.StopTimes)
}

func TestScheduleForRouteHandler_StopRouteIDsResolve(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	refs := model.Data.References
	routes := make(map[string]bool, len(refs.Routes))
	for _, rt := range refs.Routes {
		routes[rt.ID] = true
	}
	agencies := make(map[string]bool, len(refs.Agencies))
	for _, ag := range refs.Agencies {
		agencies[ag.ID] = true
	}

	require.NotEmpty(t, refs.Stops)
	var stop2000RouteIDs, stop2000StaticRouteIDs []string
	for _, stop := range refs.Stops {
		if stop.ID == "25_2000" {
			stop2000RouteIDs, stop2000StaticRouteIDs = stop.RouteIDs, stop.StaticRouteIDs
		}
		for _, rid := range stop.RouteIDs {
			assert.True(t, routes[rid], "stop %s routeId %s missing from references.routes", stop.ID, rid)
		}
		for _, rid := range stop.StaticRouteIDs {
			assert.True(t, routes[rid], "stop %s staticRouteId %s missing from references.routes", stop.ID, rid)
		}
	}

	// Stop references are full stop records: 25_2000 lists every route serving it.
	require.NotNil(t, stop2000RouteIDs, "stop 25_2000 missing from references.stops")
	assert.Subset(t, stop2000RouteIDs, []string{"25_151", "25_24", "25_157"})
	assert.Subset(t, stop2000StaticRouteIDs, []string{"25_151", "25_24", "25_157"})

	for _, rt := range refs.Routes {
		assert.True(t, agencies[rt.AgencyID], "route %s agency %s missing from references.agencies", rt.ID, rt.AgencyID)
	}
}

func TestScheduleForRouteHandler_TripIDsSorted(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))

	require.Equal(t, http.StatusOK, resp.StatusCode)

	for _, grouping := range model.Data.Entry.StopTripGroupings {
		assert.IsNonDecreasing(t, grouping.TripIDs, "tripIDs should be sorted lexicographically")
	}
}

func TestScheduleForRouteHandler_ServiceDateOutOfRange(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID

	t.Run("Future date beyond route service returns ServiceDateOutOfRange with partial body", func(t *testing.T) {
		// 2099-01-01 is after the route's planned service span, so the reason is
		// ServiceDateOutOfRange. Per the Implementation Decisions the body uses
		// code 200 with an empty-schedule body.
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2099-01-01"))
		assertScheduleErr(t, resp, model, 200, "ServiceDateOutOfRange")

		entry := model.Data.Entry
		assert.NotEmpty(t, entry.RouteID, "routeId should be present in ServiceDateOutOfRange")
		assert.Empty(t, entry.ServiceIDs)
		assert.Empty(t, entry.StopTripGroupings)

		refs := model.Data.References
		assert.NotEmpty(t, refs.Agencies, "references.agencies should be populated for ServiceDateOutOfRange")
		assert.NotEmpty(t, refs.Routes, "references.routes should be populated for ServiceDateOutOfRange")
	})

	t.Run("ServiceDateOutOfRange with includeReferences=false returns empty references", func(t *testing.T) {
		url := scheduleForRouteURL(routeID, "2099-01-01") + "&includeReferences=false"
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, url)
		assertScheduleErr(t, resp, model, 200, "ServiceDateOutOfRange")

		refs := model.Data.References
		assert.Empty(t, refs.Agencies, "references.agencies should be empty when includeReferences=false")
		assert.Empty(t, refs.Routes, "references.routes should be empty when includeReferences=false")
	})

	t.Run("Garbage date string returns 400 with fieldErrors", func(t *testing.T) {
		resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "not-a-date"))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, http.StatusBadRequest, model.Code)
		assert.Contains(t, model.Data.FieldErrors, "date", "fieldErrors should contain a 'date' key")
	})
}

func TestScheduleForRouteHandler_EmptyScheduleReason(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// RABA route 25_151 services span 20240101–20251231 (issue #2190).
	routeID := testdata.Route1.ID

	tests := []struct {
		name string
		date string
		want string
	}{
		{"day before span", "2023-12-31", "ServiceDateOutOfRange"},
		{"day after span", "2026-01-01", "ServiceDateOutOfRange"},
		{"early date before span", "1970-01-01", "ServiceDateOutOfRange"},
		{"in-span Christmas removal", "2024-12-25", "NoServiceThatDay"},
		{"in-span Sunday no weekday", "2025-06-15", "NoServiceThatDay"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, tt.date))
			assertScheduleErr(t, resp, model, 200, tt.want)

			entry := model.Data.Entry
			assert.NotEmpty(t, entry.RouteID)
			assert.Empty(t, entry.ServiceIDs)
			assert.Empty(t, entry.StopTripGroupings)

			refs := model.Data.References
			assert.NotEmpty(t, refs.Agencies)
			assert.NotEmpty(t, refs.Routes)
		})
	}
}

func TestScheduleForRouteHandler_TripReferenceCombinedIDs(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	routeID := testdata.Route1.ID
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(routeID, "2025-06-12"))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.References.Trips)

	for _, tr := range model.Data.References.Trips {
		assert.Contains(t, tr.RouteID, "_", "trip reference routeId must be a combined ID")
		assert.Contains(t, tr.ServiceID, "_", "trip reference serviceId must be a combined ID")
	}
}

func TestScheduleForRouteHandlerWithMalformedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("1110", ""))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "Status code should be 400 Bad Request")
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func setupHeadsignlessTrip(t *testing.T, api *RestAPI) (combinedRouteID, expectedHeadsign string) {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID     = "hsagency"
		routeID      = "hsroute"
		serviceID    = "hssvc"
		tripID       = "hstrip"
		lastStopName = "Final Destination"
	)

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Headsign Test Agency", Url: "http://hs.test", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3, ShortName: nulls.String("HS"),
	})
	require.NoError(t, err)

	// Active on Thursdays; the tests query 2025-06-12, which is a Thursday.
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Thursday: 1, StartDate: "20250101", EndDate: "20251231",
	})
	require.NoError(t, err)

	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: "hsstopone", Name: nulls.String("First Stop"), Lat: 40.0, Lon: -120.0,
	})
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: "hsstoptwo", Name: nulls.String(lastStopName), Lat: 40.1, Lon: -120.1,
	})
	require.NoError(t, err)

	// Trip with NO headsign: TripHeadsign is left as a zero-value (invalid) NullString.
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
		DirectionID: nulls.Int64(0),
	})
	require.NoError(t, err)

	createStopTime(t, ctx, q, tripID, "hsstopone", 1, 8*3600)
	createStopTime(t, ctx, q, tripID, "hsstoptwo", 2, 9*3600)

	return utils.FormCombinedID(agencyID, routeID), lastStopName
}

func createStopTime(t *testing.T, ctx context.Context, q *gtfsdb.Queries, tripID, stopID string, seq, secs int64) {
	t.Helper()
	ns := secs * int64(time.Second)
	_, err := q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: seq,
		ArrivalTime: ns, DepartureTime: ns,
	})
	require.NoError(t, err)
}

func TestScheduleForRouteHandler_HeadsignFallbackToLastStop(t *testing.T) {
	api := newScheduleForRouteAPI(t)
	defer api.Shutdown()

	combinedRouteID, expectedHeadsign := setupHeadsignlessTrip(t, api)

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL(combinedRouteID, "2025-06-12"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.Entry.StopTripGroupings)

	g := model.Data.Entry.StopTripGroupings[0]
	assert.Contains(t, g.TripHeadsigns, expectedHeadsign,
		"trip with no headsign should fall back to the last stop's name")
}

func TestScheduleForRouteOrdersStopsAcrossTripVariants(t *testing.T) {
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

	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "schedule-stop-order-variants.zip", files)

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("A1_r1", "2025-06-12"))

	assertScheduleOK(t, resp, model)
	require.Len(t, model.Data.Entry.StopTripGroupings, 1)
	assert.Equal(t,
		[]string{"A1_sA", "A1_sB", "A1_sC", "A1_sD", "A1_sE", "A1_sF"},
		model.Data.Entry.StopTripGroupings[0].StopIDs)
}

func TestScheduleForRouteBoardingFollowsPickupAndDropOff(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"sfr,Schedule Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"sfr-route,sfr,SFR,Schedule Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20200101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"midnight,Midnight,37.7000,-122.4000\n" +
			"no-pickup,No Pickup,37.7100,-122.4000\n" +
			"no-dropoff,No Drop Off,37.7200,-122.4000\n" +
			"arranged,Arranged,37.7300,-122.4000\n" +
			"omitted,Omitted,37.7400,-122.4000\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"sfr-route,svc,t1,Downtown,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence,pickup_type,drop_off_type\n" +
			"t1,00:00:00,00:00:00,midnight,1,0,0\n" +
			"t1,01:00:00,01:00:00,no-pickup,2,1,0\n" +
			"t1,02:00:00,02:00:00,no-dropoff,3,0,1\n" +
			"t1,03:00:00,03:00:00,arranged,4,2,3\n" +
			"t1,04:00:00,04:00:00,omitted,5,,\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(scheduleForRouteFixedClock), "schedule-route-boarding.zip", files)
	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("sfr_sfr-route", "2025-06-12"))

	assertScheduleOK(t, resp, model)
	require.Len(t, model.Data.Entry.StopTripGroupings, 1)
	require.Len(t, model.Data.Entry.StopTripGroupings[0].TripsWithStopTimes, 1)

	byStop := map[string]models.RouteStopTime{}
	for _, st := range model.Data.Entry.StopTripGroupings[0].TripsWithStopTimes[0].StopTimes {
		byStop[st.StopID] = st
	}

	tests := []struct {
		stopID     string
		arrival    bool
		departure  bool
		arrivalSec time.Duration
	}{
		{stopID: "sfr_midnight", arrival: true, departure: true, arrivalSec: 0},
		{stopID: "sfr_no-pickup", arrival: true, departure: false, arrivalSec: time.Hour},
		{stopID: "sfr_no-dropoff", arrival: false, departure: true, arrivalSec: 2 * time.Hour},
		{stopID: "sfr_arranged", arrival: true, departure: true, arrivalSec: 3 * time.Hour},
		{stopID: "sfr_omitted", arrival: true, departure: true, arrivalSec: 4 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.stopID, func(t *testing.T) {
			st, ok := byStop[tc.stopID]
			require.True(t, ok, "stop %s missing from schedule", tc.stopID)
			assert.Equal(t, tc.arrival, st.ArrivalEnabled)
			assert.Equal(t, tc.departure, st.DepartureEnabled)
			assert.Equal(t, tc.arrivalSec, st.ArrivalTime.Duration)
			assert.Equal(t, tc.arrivalSec, st.DepartureTime.Duration)
		})
	}
}

func TestScheduleForRouteKeepsStopsOfTripsWithoutDirection(t *testing.T) {
	api := newScheduleForRouteAPI(t)

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("25_15", "2025-06-12"))

	assertScheduleOK(t, resp, model)
	var direction0, noDirection []string
	for _, grouping := range model.Data.Entry.StopTripGroupings {
		switch grouping.DirectionID {
		case "0":
			direction0 = grouping.StopIDs
		case "":
			noDirection = grouping.StopIDs
		}
	}
	require.NotNil(t, noDirection, "expected a stop trip grouping for trips without a direction")
	assert.Contains(t, noDirection, "25_1504")
	assert.NotContains(t, direction0, "25_1504")
}

func TestScheduleForRouteTripReferencesLeaveRouteShortNameEmpty(t *testing.T) {
	api := newScheduleForRouteAPI(t)

	resp, model := callAPIHandler[ScheduleForRouteResponse](t, api, scheduleForRouteURL("25_161", "2025-06-12"))

	assertScheduleOK(t, resp, model)
	require.NotEmpty(t, model.Data.References.Trips)

	hasTripShortName := false
	for _, trip := range model.Data.References.Trips {
		assert.Equal(t, "", trip.RouteShortName, "trip %s should not copy trip_short_name into routeShortName", trip.ID)
		if trip.TripShortName != "" {
			hasTripShortName = true
		}
	}
	assert.True(t, hasTripShortName, "expected RABA route 161 trips to have tripShortName set")
}
