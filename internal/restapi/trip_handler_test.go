package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

// tripURL builds the /trip endpoint URL with key=TEST baked in. Tests that
// want a different key (auth checks) build their URL inline.
func tripURL(tripID string) string {
	return "/api/where/trip/" + tripID + ".json?key=TEST"
}

func TestTripHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[TripEntryResponse](t, api,
		"/api/where/trip/invalid.json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

// GTFS IDs are free text. RABA has trips such as "Route 15 Southbound",
// and Maglev returns those IDs from other endpoints (schedule-for-route),
// so /trip must accept them back.
func TestTripHandlerAcceptsTripIDWithSpaces(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tripID := utils.FormCombinedID(testdata.Raba.ID, "Route 15 Southbound")
	resp, model := callAPIHandler[TripEntryResponse](t, api, tripURL(url.PathEscape(tripID)))

	require.Equal(t, http.StatusOK, resp.StatusCode, model.Text)
	assert.Equal(t, tripID, model.Data.Entry.ID)
}

func TestTripHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	trip := mustGetTrip(t, api)
	combinedTripID := utils.FormCombinedID(testdata.Raba.ID, trip.ID)

	route, err := api.GtfsManager.GtfsDB.Queries.GetRoute(context.Background(), trip.RouteID)
	require.NoError(t, err)

	resp, model := callAPIHandler[TripEntryResponse](t, api, tripURL(combinedTripID))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	entry := model.Data.Entry
	assert.Equal(t, combinedTripID, entry.ID)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, trip.RouteID), entry.RouteID)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, trip.ServiceID), entry.ServiceID)
	assert.Equal(t, fmt.Sprintf("%d", nulls.Int64OrDefault(trip.DirectionID, 0)), entry.DirectionID)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, nulls.StringOrEmpty(trip.BlockID)), entry.BlockID)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, nulls.StringOrEmpty(trip.ShapeID)), entry.ShapeID)
	assert.Equal(t, nulls.StringOrEmpty(trip.TripHeadsign), entry.TripHeadsign)
	assert.Equal(t, nulls.StringOrEmpty(trip.TripShortName), entry.TripShortName)
	// entry.routeShortName is the trip's own per-trip route short name, not the
	// route's. Maglev does not store that column, so it is always empty (parity
	// with the Java reference). Clients fall back to the route reference's shortName.
	assert.Equal(t, "", entry.RouteShortName)

	// Route reference: id is combined, agencyId matches, shortName echoes the DB.
	require.NotEmpty(t, model.Data.References.Routes)
	routeRef := model.Data.References.Routes[0]
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, trip.RouteID), routeRef.ID)
	assert.Equal(t, testdata.Raba.ID, routeRef.AgencyID)
	assert.Equal(t, nulls.StringOrEmpty(route.ShortName), routeRef.ShortName)

	// Agency reference: the RABA fixture should be exactly one entry.
	assert.Contains(t, model.Data.References.Agencies, testdata.Raba)
}

func TestTripHandler_IncludeReferences(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	trip := mustGetTrip(t, api)
	combinedTripID := utils.FormCombinedID(testdata.Raba.ID, trip.ID)

	t.Run("includeReferences=false returns empty references", func(t *testing.T) {
		resp, model := callAPIHandler[TripEntryResponse](t, api,
			tripURL(combinedTripID)+"&includeReferences=false")

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)

		// Entry is still fully populated.
		assert.Equal(t, combinedTripID, model.Data.Entry.ID)

		// All references sub-arrays are empty.
		assert.Empty(t, model.Data.References.Agencies)
		assert.Empty(t, model.Data.References.Routes)
		assert.Empty(t, model.Data.References.Stops)
		assert.Empty(t, model.Data.References.Trips)
		assert.Empty(t, model.Data.References.Situations)
	})

	t.Run("includeReferences=true populates references", func(t *testing.T) {
		resp, model := callAPIHandler[TripEntryResponse](t, api,
			tripURL(combinedTripID)+"&includeReferences=true")

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.NotEmpty(t, model.Data.References.Routes)
		assert.NotEmpty(t, model.Data.References.Agencies)
	})

	t.Run("absent includeReferences defaults to true", func(t *testing.T) {
		resp, model := callAPIHandler[TripEntryResponse](t, api, tripURL(combinedTripID))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.NotEmpty(t, model.Data.References.Routes)
		assert.NotEmpty(t, model.Data.References.Agencies)
	})
}

func TestTripHandler_NotFoundAndMalformed(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name           string
		tripID         string
		expectedStatus int
		expectedText   string
	}{
		{
			"Unknown trip code",
			utils.FormCombinedID(testdata.Raba.ID, "invalid"),
			http.StatusNotFound,
			"resource not found",
		},
		{
			"Malformed (no agency separator)",
			"1110",
			http.StatusBadRequest,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripEntryResponse](t, api, tripURL(tt.tripID))

			assert.Equal(t, tt.expectedStatus, resp.StatusCode)
			assert.Equal(t, tt.expectedStatus, model.Code)
			if tt.expectedText != "" {
				assert.Equal(t, tt.expectedText, model.Text)
			}
		})
	}
}

func TestTripHandler_BlocklessTripUsesTripIDAsBlockID(t *testing.T) {
	files := basicTripsForRouteFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
		tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "," + tripsForRouteHeadsign + ",0,\n"
	api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "blockless.zip", files)

	combinedTripID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteTripID)

	_, trip := callAPIHandler[TripEntryResponse](t, api, tripURL(combinedTripID))
	assert.Equal(t, combinedTripID, trip.Data.Entry.BlockID)

	_, details := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/"+combinedTripID+".json?key=TEST")
	require.Len(t, details.Data.References.Trips, 1)
	assert.Equal(t, combinedTripID, details.Data.References.Trips[0].BlockID)
}

func TestTripHandler_WheelchairAccessible(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "WAAgency"
		routeID   = "WARoute"
		serviceID = "WAService"
	)

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "WA Transit", Url: "http://wa.example.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, ShortName: nulls.String("1"), Type: 3,
	})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20250101", EndDate: "20991231",
	})
	require.NoError(t, err)

	cases := []struct {
		name     string
		tripID   string
		dbVal    sql.NullInt64
		expected string
	}{
		{name: "accessible", tripID: "trip_acc", dbVal: nulls.Int64(1), expected: models.Accessible},
		{name: "not accessible", tripID: "trip_noacc", dbVal: nulls.Int64(2), expected: models.NotAccessible},
		{name: "unknown omitted", tripID: "trip_unk", dbVal: sql.NullInt64{}, expected: ""},
	}

	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: "wa_stop", Name: nulls.String("WA Stop"), Lat: 40.5865, Lon: -122.3917,
	})
	require.NoError(t, err)

	for i, tc := range cases {
		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:                   tc.tripID,
			RouteID:              routeID,
			ServiceID:            serviceID,
			WheelchairAccessible: tc.dbVal,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID:        tc.tripID,
			StopID:        "wa_stop",
			StopSequence:  1,
			ArrivalTime:   int64(28800 + i*600),
			DepartureTime: int64(28800 + i*600),
		})
		require.NoError(t, err)
	}

	rebuildStopIndexes(t, api)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripEntryResponse](t, api,
				"/api/where/trip/"+utils.FormCombinedID(agencyID, tc.tripID)+".json?key=TEST")
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.expected, model.Data.Entry.WheelchairAccessible)
		})
	}

	t.Run("arrivals-and-departures-for-stop trip references include wheelchairAccessible", func(t *testing.T) {
		type arrivalsRefEnvelope struct {
			Data struct {
				References struct {
					Trips []models.Trip `json:"trips"`
				} `json:"references"`
			} `json:"data"`
		}
		resp, model := callAPIHandler[arrivalsRefEnvelope](t, api,
			"/api/where/arrivals-and-departures-for-stop/"+utils.FormCombinedID(agencyID, "wa_stop")+".json?key=TEST&minutesBefore=1440&minutesAfter=1440")
		require.Equal(t, http.StatusOK, resp.StatusCode)

		byID := make(map[string]models.Trip)
		for _, tr := range model.Data.References.Trips {
			byID[tr.ID] = tr
		}
		for _, tc := range cases {
			assert.Equal(t, tc.expected, byID[utils.FormCombinedID(agencyID, tc.tripID)].WheelchairAccessible)
		}
	})
}

func TestTripHandler_BikesAllowed(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "AAgency"
		routeID   = "ARoute"
		serviceID = "AService"
	)

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "A Transit", Url: "http://wa.example.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, ShortName: nulls.String("1"), Type: 3,
	})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20250101", EndDate: "20991231",
	})
	require.NoError(t, err)

	cases := []struct {
		name     string
		tripID   string
		dbVal    sql.NullInt64
		expected string
	}{
		{name: "allowed", tripID: "bike_trip_acc", dbVal: nulls.Int64(1), expected: models.Allowed},
		{name: "not allowed", tripID: "bike_trip_noacc", dbVal: nulls.Int64(2), expected: models.NotAllowed},
		{name: "unknown omitted", tripID: "bike_trip_unk", dbVal: sql.NullInt64{}, expected: ""},
	}

	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: "a_stop", Name: nulls.String("A Stop"), Lat: 40.5865, Lon: -122.3917,
	})
	require.NoError(t, err)

	for i, tc := range cases {
		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID:           tc.tripID,
			RouteID:      routeID,
			ServiceID:    serviceID,
			BikesAllowed: tc.dbVal,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID:        tc.tripID,
			StopID:        "a_stop",
			StopSequence:  1,
			ArrivalTime:   int64(28800 + i*600),
			DepartureTime: int64(28800 + i*600),
		})
		require.NoError(t, err)
	}

	rebuildStopIndexes(t, api)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripEntryResponse](t, api,
				"/api/where/trip/"+utils.FormCombinedID(agencyID, tc.tripID)+".json?key=TEST")
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.expected, model.Data.Entry.BikesAllowed)
		})
	}

	t.Run("arrivals-and-departures-for-stop trip references include bikesAllowed", func(t *testing.T) {
		type arrivalsRefEnvelope struct {
			Data struct {
				References struct {
					Trips []models.Trip `json:"trips"`
				} `json:"references"`
			} `json:"data"`
		}
		resp, model := callAPIHandler[arrivalsRefEnvelope](t, api,
			"/api/where/arrivals-and-departures-for-stop/"+utils.FormCombinedID(agencyID, "a_stop")+".json?key=TEST&minutesBefore=1440&minutesAfter=1440")
		require.Equal(t, http.StatusOK, resp.StatusCode)

		byID := make(map[string]models.Trip)
		for _, tr := range model.Data.References.Trips {
			byID[tr.ID] = tr
		}
		for _, tc := range cases {
			tripRef, ok := byID[utils.FormCombinedID(agencyID, tc.tripID)]
			require.True(t, ok, "missing trip reference for %s", tc.tripID)
			assert.Equal(t, tc.expected, tripRef.BikesAllowed)
		}
	})
}
