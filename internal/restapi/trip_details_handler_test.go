package restapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

func TestResolveTripQueryTime(t *testing.T) {
	now := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)
	loc := time.FixedZone("agency", -7*60*60)
	explicitTime := now.Add(-time.Hour)
	api := &RestAPI{Application: &app.Application{Clock: clock.NewMockClock(now)}}

	tests := []struct {
		name      string
		queryTime *time.Time
		want      time.Time
	}{
		{name: "omitted uses clock in agency timezone", want: now.In(loc)},
		{name: "explicit time is preserved", queryTime: &explicitTime, want: explicitTime},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := api.resolveTripQueryTime(tt.queryTime, loc)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTripDetailsHandlerRequiresValidApiKey(t *testing.T) {
	_, resp, model := serveAndRetrieveEndpoint(t, "/api/where/trip-details/invalid.json?key=invalid")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestTripDetailsHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	loc, err := time.LoadLocation(agency.Timezone)
	require.NoError(t, err)

	resp, model := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/"+tripID+".json?key=TEST")

	now := time.UnixMilli(model.CurrentTime).In(loc)
	y, m, d := now.Date()
	expectedServiceDate := time.Date(y, m, d, 0, 0, 0, 0, loc)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	entry := model.Data.Entry
	assert.Equal(t, tripID, entry.TripID)
	assert.Equal(t, expectedServiceDate.UnixMilli(), entry.ServiceDate.UnixMilli())

	assert.NotNil(t, entry.SituationIDs)

	require.NotNil(t, entry.Schedule)
	assert.NotEmpty(t, entry.Schedule.TimeZone)
	if len(entry.Schedule.StopTimes) > 0 {
		st := entry.Schedule.StopTimes[0]
		assert.NotEmpty(t, st.StopID)
		assert.NotZero(t, st.ArrivalTime)
		assert.NotZero(t, st.DepartureTime)
	}

	if entry.Status != nil {
		assert.NotZero(t, entry.Status.ServiceDate)
		assert.Contains(t, []string{"scheduled", "in_progress", "completed"}, entry.Status.Phase)
		assert.NotNil(t, entry.Status.Predicted)
	}

	refs := model.Data.References
	require.NotEmpty(t, refs.Trips)
	assert.Equal(t, tripID, refs.Trips[0].ID)
	assert.Equal(t, utils.FormCombinedID(agency.ID, trip.RouteID), refs.Trips[0].RouteID)
	assert.Equal(t, utils.FormCombinedID(agency.ID, trip.ServiceID), refs.Trips[0].ServiceID)

	require.NotEmpty(t, refs.Routes)
	require.NotEmpty(t, refs.Agencies)
	assert.Equal(t, agency.ID, refs.Agencies[0].ID)
	assert.Equal(t, agency.Name, refs.Agencies[0].Name)

	if len(refs.Stops) > 0 {
		stop := refs.Stops[0]
		assert.NotEmpty(t, stop.ID)
		assert.NotEmpty(t, stop.Name)
		assert.NotZero(t, stop.Lat)
		assert.NotZero(t, stop.Lon)
	}
}

func TestTripDetailsHandlerResolvesOvernightServiceDate(t *testing.T) {
	location, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	queryTime := time.Date(2025, time.June, 13, 0, 20, 0, 0, location)
	queryDay := time.Date(2025, time.June, 13, 0, 0, 0, 0, location)
	previousDay := queryDay.AddDate(0, 0, -1)

	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"td-agency,Test Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"td-route,td-agency,TD,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"td-daily,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"td-stop-x,Stop X,37.7749,-122.4194\n" +
			"td-stop-y,Stop Y,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			"td-route,td-daily,td-overnight,Overnight,0,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"td-overnight,23:30:00,23:30:00,td-stop-x,1\n" +
			"td-overnight,24:40:00,24:40:00,td-stop-y,2\n",
	}
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "trip-details-overnight.zip", files)

	tripID := utils.FormCombinedID("td-agency", "td-overnight")
	tests := []struct {
		name            string
		at              time.Time
		serviceDate     string
		vehicleID       string
		wantStatus      int
		wantServiceDate time.Time
		wantTripStatus  bool
	}{
		{
			name:            "omitted service date resolves the running previous-day instance",
			at:              queryTime,
			wantStatus:      http.StatusOK,
			wantServiceDate: previousDay,
			wantTripStatus:  true,
		},
		{
			name:            "explicit previous service date is unchanged",
			at:              queryTime,
			serviceDate:     "2025-06-12",
			wantStatus:      http.StatusOK,
			wantServiceDate: previousDay,
			wantTripStatus:  true,
		},
		{
			name:            "no running instance falls back to the query day",
			at:              time.Date(2025, time.June, 13, 12, 0, 0, 0, location),
			wantStatus:      http.StatusOK,
			wantServiceDate: queryDay,
		},
		{
			name:       "vehicle filter keeps its existing no-match behavior",
			at:         queryTime,
			vehicleID:  utils.FormCombinedID("td-agency", "unknown"),
			wantStatus: http.StatusNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := url.Values{
				"key":  {"TEST"},
				"time": {strconv.FormatInt(tt.at.UnixMilli(), 10)},
			}
			if tt.serviceDate != "" {
				query.Set("serviceDate", tt.serviceDate)
			}
			if tt.vehicleID != "" {
				query.Set("vehicleId", tt.vehicleID)
			}

			resp, model := callAPIHandler[TripDetailsResponse](t, api,
				"/api/where/trip-details/"+tripID+".json?"+query.Encode())
			require.Equal(t, tt.wantStatus, resp.StatusCode)
			require.Equal(t, tt.wantStatus, model.Code)
			if tt.wantStatus != http.StatusOK {
				return
			}

			entry := model.Data.Entry
			require.Equal(t, tt.wantServiceDate.UnixMilli(), entry.ServiceDate.UnixMilli())
			if tt.wantTripStatus {
				require.NotNil(t, entry.Status)
			} else {
				assert.Nil(t, entry.Status)
			}
		})
	}
}

func TestTripDetailsHandlerWithInvalidTripID(t *testing.T) {
	_, resp, model := serveAndRetrieveEndpoint(t, "/api/where/trip-details/agency_invalid.json?key=TEST")

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
	assert.Equal(t, "resource not found", model.Text)
}

func TestTripDetailsHandlerWithInvalidAgencyPrefix(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := context.Background()
	trip := mustGetTrip(t, api)
	route, err := api.GtfsManager.GtfsDB.Queries.GetRoute(ctx, trip.RouteID)
	require.NoError(t, err)

	// Create a second valid agency in the DB so "OTHER" is a known but mismatched agency
	_, err = api.GtfsManager.GtfsDB.Queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID:       "OTHER",
		Name:     "Other Transit Agency",
		Url:      "https://example.com/other",
		Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	tests := []struct {
		name     string
		agencyID string
	}{
		{"unknown agency not in database", "UNKNOWN"},
		{"known agency mismatched from route agency", "OTHER"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotEqual(t, route.AgencyID, tt.agencyID)

			tripID := utils.FormCombinedID(tt.agencyID, trip.ID)
			resp, model := callAPIHandler[TripDetailsResponse](t, api,
				"/api/where/trip-details/"+tripID+".json?key=TEST")

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			assert.Equal(t, http.StatusNotFound, model.Code)
			assert.Equal(t, "resource not found", model.Text)
		})
	}
}

func TestTripDetailsHandlerWithServiceDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	// Use a fixed date known to be within the test GTFS calendar range (Mon-Fri, 2024-01-01 to 2025-12-31).
	// 2025-06-11 is a Wednesday.
	agencyLoc, err := time.LoadLocation(agency.Timezone)
	require.NoError(t, err)
	validDate := time.Date(2025, 6, 11, 12, 0, 0, 0, agencyLoc)
	serviceDateMs := validDate.UnixMilli()
	expectedMidnight := time.Date(2025, 6, 11, 0, 0, 0, 0, agencyLoc)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&serviceDate="+
			strconv.FormatInt(serviceDateMs, 10))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, expectedMidnight.UnixMilli(), model.Data.Entry.ServiceDate.UnixMilli())
}

// TestTripDetailsHandlerWithInvalidServiceDate verifies that when serviceDate is
// explicitly provided but the trip does not operate on that date, HTTP 404 is returned.
func TestTripDetailsHandlerWithInvalidServiceDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	// Use a date far in the past that is definitely outside any service calendar.
	invalidDate := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	serviceDateMs := invalidDate.UnixMilli()

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&serviceDate="+
			strconv.FormatInt(serviceDateMs, 10))

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
}

func TestTripDetailsHandlerWithServiceDateString(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	agencyLoc, err := time.LoadLocation(agency.Timezone)
	require.NoError(t, err)
	// 2025-07-21 is a Monday, within the test GTFS calendar range (Mon-Fri).
	expectedMidnight := time.Date(2025, 7, 21, 0, 0, 0, 0, agencyLoc)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&serviceDate=2025-07-21")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, expectedMidnight.UnixMilli(), model.Data.Entry.ServiceDate.UnixMilli())
}

func TestTripDetailsHandlerWithIncludeTrip(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeTrip=false&includeStatus=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	for _, refTrip := range model.Data.References.Trips {
		assert.NotEqual(t, tripID, refTrip.ID,
			"main trip should not be included in references when includeTrip=false")
	}
}

func TestTripDetailsHandlerIncludeTripFalseKeepsBlockTrips(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	_, withTrip := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeTrip=true&includeSchedule=true&includeStatus=false")

	resp, withoutTrip := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeTrip=false&includeSchedule=true&includeStatus=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Collect block trip IDs (excluding the main trip) from the includeTrip=true response.
	expectedBlockTrips := map[string]bool{}
	for _, refTrip := range withTrip.Data.References.Trips {
		if refTrip.ID != tripID {
			expectedBlockTrips[refTrip.ID] = true
		}
	}

	assert.NotEmpty(t, expectedBlockTrips,
		"test fixture should include preceding/following trips to meaningfully test this behavior")

	gotTrips := map[string]bool{}
	for _, refTrip := range withoutTrip.Data.References.Trips {
		gotTrips[refTrip.ID] = true
		assert.NotEqual(t, tripID, refTrip.ID,
			"main trip should be excluded when includeTrip=false")
	}

	for blockTripID := range expectedBlockTrips {
		assert.True(t, gotTrips[blockTripID],
			"block trip %s should still be referenced when includeTrip=false", blockTripID)
	}
}

func TestTripDetailsHandlerActiveTripReference(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(blockSequenceClock),
		"trip-details-block-sequence.zip", blockSequenceFiles())
	router := api.SetupAPIRoutes()

	previousTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-1")
	activeTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2")
	nextTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-3")
	tests := []struct {
		name            string
		includeTrip     bool
		includeSchedule bool
		includeStatus   bool
		wantTripIDs     []string
	}{
		{
			name:            "schedule and status without requested trip",
			includeSchedule: true,
			includeStatus:   true,
			wantTripIDs:     []string{nextTripID, previousTripID, activeTripID},
		},
		{
			name:          "status only",
			includeStatus: true,
			wantTripIDs:   []string{activeTripID},
		},
		{
			name:            "requested trip with schedule and status",
			includeTrip:     true,
			includeSchedule: true,
			includeStatus:   true,
			wantTripIDs:     []string{activeTripID, nextTripID, previousTripID},
		},
		{
			name:            "schedule only",
			includeSchedule: true,
			wantTripIDs:     []string{nextTripID, previousTripID},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := url.Values{
				"key":             {"TEST"},
				"time":            {strconv.FormatInt(blockSequenceClock.UnixMilli(), 10)},
				"serviceDate":     {blockSequenceClock.Format(serviceDateLayout)},
				"includeTrip":     {strconv.FormatBool(tt.includeTrip)},
				"includeSchedule": {strconv.FormatBool(tt.includeSchedule)},
				"includeStatus":   {strconv.FormatBool(tt.includeStatus)},
			}
			endpoint := "/api/where/trip-details/" + activeTripID + ".json?" + query.Encode()
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, endpoint, nil))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

			var model TripDetailsResponse
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &model))
			entry := model.Data.Entry
			if tt.includeSchedule {
				require.NotNil(t, entry.Schedule)
				assert.Equal(t, previousTripID, entry.Schedule.PreviousTripID)
				assert.Equal(t, nextTripID, entry.Schedule.NextTripID)
			} else {
				assert.Nil(t, entry.Schedule)
			}
			if tt.includeStatus {
				require.NotNil(t, entry.Status)
				assert.Equal(t, activeTripID, entry.Status.ActiveTripID)
			} else {
				assert.Nil(t, entry.Status)
			}

			trips := model.Data.References.Trips
			gotTripIDs := make([]string, 0, len(trips))
			for _, trip := range trips {
				gotTripIDs = append(gotTripIDs, trip.ID)
				if trip.ID == activeTripID {
					assert.Equal(t, "Headsign 2", trip.TripHeadsign)
				}
			}
			assert.Equal(t, tt.wantTripIDs, gotTripIDs)
		})
	}
}

func TestTripDetailsHandlerVehicleFilterMatchesBlockInstance(t *testing.T) {
	const (
		previousTrip = "tfr-trip-1"
		activeTrip   = "tfr-trip-2"
		busID        = "hunt-bus"
		serviceDay   = "2025-06-12"
	)
	files := blockSequenceFiles()
	files["trips.txt"] += "tfr-route,tfr-svc,other-block-trip,Other block,0,other-block\n" +
		"tfr-route,tfr-svc,other-shift-trip,Other shift,0,tfr-seq-block\n"
	files["stop_times.txt"] += "other-block-trip,09:40:00,09:40:00,tfr-stop1,1\n" +
		"other-block-trip,10:10:00,10:10:00,tfr-stop2,2\n" +
		"other-shift-trip,10:00:00,10:00:00,tfr-stop1,1\n" +
		"other-shift-trip,10:08:00,10:08:00,tfr-stop2,2\n"

	tests := []struct {
		name          string
		tripID        string
		filter        string
		serviceDate   string
		omitStatus    bool
		competingBus  bool
		namedUpdate   bool
		recordAge     time.Duration
		missingBounds bool
		relationship  gtfs.TripScheduleRelationship
		wantCode      int
	}{
		{name: "previous trip without filter", tripID: previousTrip, serviceDate: serviceDay, wantCode: http.StatusOK},
		{name: "previous trip with returned vehicle", tripID: previousTrip, filter: busID, serviceDate: serviceDay, wantCode: http.StatusOK},
		{name: "current trip with vehicle", tripID: activeTrip, filter: busID, serviceDate: serviceDay, wantCode: http.StatusOK},
		{name: "previous trip without explicit service date", tripID: previousTrip, filter: busID, wantCode: http.StatusOK},
		{name: "previous trip without status", tripID: previousTrip, filter: busID, serviceDate: serviceDay, omitStatus: true, wantCode: http.StatusOK},
		{name: "requested vehicle differs from automatic selection", tripID: previousTrip, filter: busID, serviceDate: serviceDay, competingBus: true, wantCode: http.StatusOK},
		{name: "requested trip update names a different vehicle", tripID: previousTrip, filter: busID, serviceDate: serviceDay, competingBus: true, namedUpdate: true, wantCode: http.StatusNotFound},
		{name: "fresh sibling record on exact ID fallback", tripID: previousTrip, filter: busID, serviceDate: serviceDay, competingBus: true, recordAge: time.Minute, wantCode: http.StatusOK},
		{name: "expired sibling record", tripID: previousTrip, filter: busID, serviceDate: serviceDay, recordAge: 20 * time.Minute, wantCode: http.StatusNotFound},
		{name: "expired sibling record on exact ID fallback", tripID: previousTrip, filter: busID, serviceDate: serviceDay, competingBus: true, recordAge: 20 * time.Minute, wantCode: http.StatusNotFound},
		{name: "different block", tripID: "other-block-trip", filter: busID, serviceDate: serviceDay, wantCode: http.StatusNotFound},
		{name: "overlapping shift in same block", tripID: "other-shift-trip", filter: busID, serviceDate: serviceDay, wantCode: http.StatusNotFound},
		{name: "different service date", tripID: previousTrip, filter: busID, serviceDate: "2025-06-13", wantCode: http.StatusNotFound},
		{name: "added trip runs its own schedule", tripID: previousTrip, filter: busID, serviceDate: serviceDay, relationship: gtfsrt.TripDescriptor_ADDED, wantCode: http.StatusNotFound},
		{name: "shift cannot be resolved with missing trip bounds", tripID: previousTrip, filter: busID, serviceDate: serviceDay, missingBounds: true, wantCode: http.StatusNotFound},
		{name: "unknown vehicle", tripID: previousTrip, filter: "unknown", serviceDate: serviceDay, wantCode: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := blockSequenceClock
			startDate := servicedate.Of(now).Midnight(time.UTC)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "trip-details-vehicle-block.zip", files)
			lat, lon := float32(37.78), float32(-122.415)
			api.GtfsManager.MockSetAgencyVehicles("_test", tripsForRouteAgencyID, []gtfs.Vehicle{{
				ID: &gtfs.VehicleID{ID: busID},
				Trip: &gtfs.Trip{ID: gtfs.TripID{
					ID: activeTrip, RouteID: tripsForRouteRouteID, HasStartDate: true, StartDate: startDate,
					ScheduleRelationship: tt.relationship,
				}},
				Timestamp:         &now,
				Position:          &gtfs.Position{Latitude: &lat, Longitude: &lon},
				IsEntityInMessage: true,
			}})
			if tt.competingBus {
				api.GtfsManager.MockAddVehicleWithOptions("other-bus", previousTrip, tripsForRouteRouteID,
					internalgtfs.MockVehicleOptions{Timestamp: &now})
			}
			if tt.namedUpdate {
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID:        gtfs.TripID{ID: previousTrip, HasStartDate: true, StartDate: startDate},
					Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "other-bus"}},
					Timestamp: &now,
				})
			}
			if tt.recordAge > 0 {
				recordTime := now.Add(-tt.recordAge)
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID:        gtfs.TripID{ID: activeTrip, HasStartDate: true, StartDate: startDate},
					Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: busID}},
					Timestamp: &recordTime,
				})
			}
			if tt.missingBounds {
				_, err := api.GtfsManager.GtfsDB.Queries.CreateTrip(context.Background(), gtfsdb.CreateTripParams{
					ID: "no-stop-times", RouteID: tripsForRouteRouteID, ServiceID: "tfr-svc", BlockID: nulls.String("tfr-seq-block"),
				})
				require.NoError(t, err)
			}

			tripID := utils.FormCombinedID(tripsForRouteAgencyID, tt.tripID)
			query := url.Values{"key": {"TEST"}, "time": {strconv.FormatInt(now.UnixMilli(), 10)}}
			if tt.serviceDate != "" {
				query.Set("serviceDate", tt.serviceDate)
			}
			if tt.filter != "" {
				query.Set("vehicleId", utils.FormCombinedID(tripsForRouteAgencyID, tt.filter))
			}
			if tt.omitStatus {
				query.Set("includeStatus", "false")
			}
			endpoint := "/api/where/trip-details/" + tripID + ".json?" + query.Encode()
			recorder := httptest.NewRecorder()
			api.SetupAPIRoutes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, endpoint, nil))
			require.Equal(t, tt.wantCode, recorder.Code, recorder.Body.String())
			var model TripDetailsResponse
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &model))
			require.Equal(t, tt.wantCode, model.Code)
			if tt.wantCode != http.StatusOK {
				return
			}

			entry := model.Data.Entry
			assert.Equal(t, tripID, entry.TripID)
			assert.Equal(t, startDate.UnixMilli(), entry.ServiceDate.UnixMilli())
			require.NotNil(t, entry.Schedule)
			if tt.tripID == previousTrip {
				assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, activeTrip), entry.Schedule.NextTripID)
			}
			if tt.omitStatus {
				assert.Nil(t, entry.Status)
				return
			}
			require.NotNil(t, entry.Status)
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, busID), entry.Status.VehicleID)
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, activeTrip), entry.Status.ActiveTripID)
		})
	}
}

func TestTripDetailsHandlerWithIncludeSchedule(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeSchedule=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Nil(t, model.Data.Entry.Schedule)
	assert.Empty(t, model.Data.References.Stops)
}

func TestTripDetailsHandlerWithIncludeStatus(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeStatus=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Nil(t, model.Data.Entry.Status)
}

// runningTripAt returns a trip whose schedule has it running at t, with t's service date
// active for it.
func runningTripAt(t *testing.T, api *RestAPI, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, at.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs)

	offset := at.Sub(servicedate.OffsetBase(at)).Nanoseconds()
	for _, serviceID := range serviceIDs {
		var tripID string
		err := api.GtfsManager.GtfsDB.DB.QueryRowContext(ctx,
			"SELECT id FROM trips WHERE service_id = ? AND min_arrival_time <= ? AND max_departure_time >= ? LIMIT 1",
			serviceID, offset, offset).Scan(&tripID)
		if err == nil {
			return tripID
		}
	}
	t.Fatalf("no trip running at %v", at)
	return ""
}

// Java reports where the schedule puts a running trip even with no tracking record,
// so an untracked trip mid-run still gets a status.
func TestTripDetailsHandlerScheduledStatusWhileRunningUntracked(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	tripID := utils.FormCombinedID(agency.ID, runningTripAt(t, api, arrivalsTestClock))

	tests := []struct {
		name  string
		query string
	}{
		{"service date from query time", ""},
		{"explicit service date", "&serviceDate=" + arrivalsTestClock.Format(serviceDateLayout)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripDetailsResponse](t, api,
				"/api/where/trip-details/"+tripID+".json?key=TEST&includeStatus=true"+tc.query)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotNil(t, model.Data.Entry.Status, "a running trip has a schedule-derived status")
			assert.False(t, model.Data.Entry.Status.Predicted)
			assert.Equal(t, tripID, model.Data.Entry.Status.ActiveTripID)
			assert.NotEmpty(t, model.Data.Entry.Status.ClosestStop)
		})
	}
}

// tripInWindowButInactiveAt returns a trip whose stop-time span covers at but whose
// service does not run on at's date.
func tripInWindowButInactiveAt(t *testing.T, api *RestAPI, at time.Time) string {
	t.Helper()
	ctx := context.Background()
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, at.Format("20060102"))
	require.NoError(t, err)

	offset := at.Sub(servicedate.OffsetBase(at)).Nanoseconds()
	rows, err := api.GtfsManager.GtfsDB.DB.QueryContext(ctx,
		"SELECT id, service_id FROM trips WHERE min_arrival_time <= ? AND max_departure_time >= ?",
		offset, offset)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tripID, serviceID string
		require.NoError(t, rows.Scan(&tripID, &serviceID))
		if !slices.Contains(serviceIDs, serviceID) {
			return tripID
		}
	}
	require.NoError(t, rows.Err())
	t.Skipf("fixture has no in-window trip inactive at %v", at)
	return ""
}

// A trip whose service does not run on the query date is not running, even when the
// time of day falls within its stop-time span.
func TestTripDetailsHandlerStatusOmittedWhenServiceInactive(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	tripID := utils.FormCombinedID(agency.ID, tripInWindowButInactiveAt(t, api, arrivalsTestClock))

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeStatus=true")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Nil(t, model.Data.Entry.Status, "a trip not in service that day has no status")
}

// TestTripDetailsHandlerStatusOmittedWhenNoTracking: with no tracking record and the
// trip not running at the query time, the status key is absent entirely.
func TestTripDetailsHandlerStatusOmittedWhenNoTracking(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	// No vehicle, no trip updates — purely scheduled, no tracking record.
	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeStatus=true")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Nil(t, model.Data.Entry.Status,
		"status must be absent when the trip is untracked and not running")

	// Verify at the raw JSON level that "status" key is truly absent, not just null.
	// assert.Nil passes for both absent and null after unmarshal; the spec requires absence.
	_, rawModel := callAPIHandler[map[string]any](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeStatus=true")
	data := rawModel["data"].(map[string]any)
	entry := data["entry"].(map[string]any)
	_, hasStatus := entry["status"]
	assert.False(t, hasStatus,
		"status key must not be present in JSON (not even as null)")
}

func TestTripDetailsHandlerWithTimeParameter(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	timeMs := time.Now().Add(1*time.Hour).Unix() * 1000

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&time="+strconv.FormatInt(timeMs, 10))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.NotEmpty(t, model.Data.Entry.TripID)
}

func TestTripDetailsHandlerWithAllParametersFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeTrip=false&includeSchedule=false&includeStatus=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	assert.Equal(t, tripID, entry.TripID)
	assert.NotZero(t, entry.ServiceDate.UnixMilli())
	assert.Nil(t, entry.Schedule)
	assert.Nil(t, entry.Status)

	assert.Empty(t, model.Data.References.Routes)
	assert.NotEmpty(t, model.Data.References.Agencies)
}

func TestTripDetailsHandlerWithMalformedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/1110.json?key=TEST")

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestTripDetailsHandlerWithInvalidParams(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	t.Run("invalid serviceDate", func(t *testing.T) {
		resp, _ := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&serviceDate=invalid")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("invalid time", func(t *testing.T) {
		resp, _ := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&time=invalid")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
}

func TestTripDetailsHandlerParamValidationPrecedesLookup(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	knownTripID := utils.FormCombinedID(agency.ID, trip.ID)
	unknownTripID := utils.FormCombinedID(agency.ID, "nonesuch")

	tests := []struct {
		name           string
		tripID         string
		query          string
		expectedStatus int
		expectFieldKey string
	}{
		{
			name:           "unknown agency with an invalid serviceDate",
			tripID:         "99_nonesuch",
			query:          "serviceDate=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "serviceDate",
		},
		{
			name:           "unknown agency with an invalid time",
			tripID:         "99_nonesuch",
			query:          "time=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "time",
		},
		{
			name:           "known trip with an invalid serviceDate",
			tripID:         knownTripID,
			query:          "serviceDate=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "serviceDate",
		},
		{
			name:           "unknown agency with a valid serviceDate",
			tripID:         "99_nonesuch",
			query:          "serviceDate=2025-06-12",
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "unknown trip with a valid serviceDate",
			tripID:         unknownTripID,
			query:          "serviceDate=2025-06-12",
			expectedStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := "/api/where/trip-details/" + tt.tripID + ".json?key=TEST"
			if tt.query != "" {
				u += "&" + tt.query
			}
			resp, model := callAPIHandler[TripDetailsResponse](t, api, u)

			assert.Equal(t, tt.expectedStatus, resp.StatusCode)
			assert.Equal(t, tt.expectedStatus, model.Code)

			if tt.expectFieldKey == "" {
				return
			}

			assert.Contains(t, model.Data.FieldErrors, tt.expectFieldKey)
			assert.NotEmpty(t, model.Data.FieldErrors[tt.expectFieldKey])
		})
	}
}

func TestParseTripIdDetailsParams_Unit(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	t.Run("empty booleans override endpoint defaults", func(t *testing.T) {
		for _, defaults := range []TripParamDefaults{{}, {IncludeTrip: true, IncludeSchedule: true}} {
			req := httptest.NewRequest(http.MethodGet, "/?includeTrip=&includeSchedule=&includeStatus=", nil)
			params, fieldErrors := api.parseTripParams(req, defaults)
			require.Empty(t, fieldErrors)
			assert.False(t, params.IncludeTrip)
			assert.False(t, params.IncludeSchedule)
			assert.False(t, params.IncludeStatus)
		}
	})

	t.Run("explicit params", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?includeTrip=false&includeSchedule=false&serviceDate=1609459200000", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		assert.False(t, params.IncludeTrip)
		assert.False(t, params.IncludeSchedule)
		assert.NotNil(t, params.ServiceDate)
	})

	t.Run("serviceDate yyyy-MM-dd format", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?serviceDate=2024-06-15", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		require.NotNil(t, params.ServiceDate)
		assert.Equal(t, 2024, params.ServiceDate.Year())
		assert.Equal(t, time.June, params.ServiceDate.Month())
		assert.Equal(t, 15, params.ServiceDate.Day())
	})

	t.Run("defaults", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		assert.True(t, params.IncludeTrip)
		assert.True(t, params.IncludeStatus)
		assert.True(t, params.IncludeSchedule)
	})

	t.Run("invalid params return field errors", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?time=invalid&serviceDate=invalid", nil)

		_, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.NotNil(t, errs)
		assert.Contains(t, errs, "time")
		assert.Contains(t, errs, "serviceDate")
		assert.Equal(t, "must be a valid Unix timestamp in milliseconds or a datetime in yyyy-MM-dd_HH-mm-ss format", errs["time"][0])
	})

	t.Run("time yyyy-MM-dd_HH-mm-ss format", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?time=2024-06-15_14-30-00", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		require.NotNil(t, params.Time)
		assert.Equal(t, 2024, params.Time.Year())
		assert.Equal(t, time.June, params.Time.Month())
		assert.Equal(t, 15, params.Time.Day())
		assert.Equal(t, 14, params.Time.Hour())
		assert.Equal(t, 30, params.Time.Minute())
		assert.Equal(t, 0, params.Time.Second())
	})

	t.Run("vehicleId is parsed", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?vehicleId=40_v123", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		assert.Equal(t, "40_v123", params.VehicleID)
	})

	t.Run("vehicleId defaults to empty", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{IncludeTrip: true, IncludeSchedule: true})

		assert.Nil(t, errs)
		assert.Equal(t, "", params.VehicleID)
	})
}

func TestTripDetailsHandlerWithVehicleId(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	t.Run("unknown vehicleId returns 404", func(t *testing.T) {
		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&vehicleId="+agency.ID+"_nonexistent")

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, model.Code)
	})

	t.Run("malformed vehicleId returns 404", func(t *testing.T) {
		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&vehicleId=malformed")

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, model.Code)
	})

	t.Run("valid vehicleId returns 200", func(t *testing.T) {
		api.GtfsManager.MockAddVehicle("test-vehicle", trip.ID, trip.RouteID)

		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&vehicleId="+agency.ID+"_test-vehicle")

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.Equal(t, tripID, model.Data.Entry.TripID)
	})

	t.Run("vehicleId on an unrelated trip returns 404", func(t *testing.T) {
		api.GtfsManager.MockAddVehicle("mismatched-vehicle", "some-other-trip-id", trip.RouteID)

		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			"/api/where/trip-details/"+tripID+".json?key=TEST&vehicleId="+agency.ID+"_mismatched-vehicle")

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, model.Code)
	})
}

// Guards the handler currentTime -> StaleDetector wiring at the endpoint (#1169).
func TestTripDetailsHandler_StaleVehicleFallbackForPastTime(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	vehicleTS := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	lat, lon := float32(40.0), float32(-122.0)
	api.GtfsManager.MockAddVehicleWithOptions("stale-fallback-vehicle", trip.ID, trip.RouteID, internalgtfs.MockVehicleOptions{
		Timestamp: &vehicleTS,
		Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
	})
	base := "/api/where/trip-details/" + tripID + ".json?key=TEST&includeStatus=true&vehicleId=" +
		utils.FormCombinedID(agency.ID, "stale-fallback-vehicle")

	t.Run("query at vehicle time keeps the live status", func(t *testing.T) {
		_, model := callAPIHandler[TripDetailsResponse](t, api,
			base+"&time="+strconv.FormatInt(vehicleTS.UnixMilli(), 10))
		require.NotNil(t, model.Data.Entry.Status, "fresh vehicle must produce a tracked status")
		assert.NotEqual(t, "default", model.Data.Entry.Status.Status)
		assert.NotNil(t, model.Data.Entry.Status.LastKnownLocation)
	})

	t.Run("query one hour before vehicle time falls back to schedule", func(t *testing.T) {
		staleMs := strconv.FormatInt(vehicleTS.Add(-1*time.Hour).UnixMilli(), 10)
		_, model := callAPIHandler[TripDetailsResponse](t, api, base+"&time="+staleMs)
		assert.Nil(t, model.Data.Entry.Status, "vehicle newer than query time by >15m must be stale")

		_, raw := callAPIHandler[map[string]any](t, api, base+"&time="+staleMs)
		entry := raw["data"].(map[string]any)["entry"].(map[string]any)
		_, hasStatus := entry["status"]
		assert.False(t, hasStatus, "status key must be absent (not null) on schedule fallback")
	})
}

// TestTripDetailsHandlerWithIncludeReferencesFalse verifies that when includeReferences=false,
// the response includes data.references with empty collections for agencies, routes, trips, stops,
// and situations, while the entry data is still fully populated.
func TestTripDetailsHandlerWithIncludeReferencesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeReferences=false")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)

	assert.Equal(t, tripID, model.Data.Entry.TripID)
	assert.NotZero(t, model.Data.Entry.ServiceDate.UnixMilli())
	require.NotNil(t, model.Data.Entry.Schedule)

	refs := model.Data.References
	assert.Empty(t, refs.Agencies, "agencies should be empty when includeReferences=false")
	assert.Empty(t, refs.Trips, "trips should be empty when includeReferences=false")
	assert.Empty(t, refs.Routes, "routes should be empty when includeReferences=false")
	assert.Empty(t, refs.Stops, "stops should be empty when includeReferences=false")
	assert.Empty(t, refs.Situations, "situations should be empty when includeReferences=false")
}

// TestTripDetailsHandlerWithIncludeReferencesDefault verifies that the default behaviour
// (includeReferences absent or explicitly true) returns populated references.
func TestTripDetailsHandlerWithIncludeReferencesDefault(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	tests := []struct {
		name string
		url  string
	}{
		{"absent", "/api/where/trip-details/" + tripID + ".json?key=TEST"},
		{"explicit true", "/api/where/trip-details/" + tripID + ".json?key=TEST&includeReferences=true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripDetailsResponse](t, api, tt.url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, model.Data.References.Agencies,
				"agencies should be populated when includeReferences is true/absent")
			assert.Equal(t, agency.ID, model.Data.References.Agencies[0].ID)
		})
	}
}

func TestTripDetailsHandlerWithTimeParameterString(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&time=2025-07-20_14-30-00")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.NotEmpty(t, model.Data.Entry.TripID)
}

func TestTripDetailsHandler_ReferencesResolveWithoutSchedule(t *testing.T) {
	api, _ := setupTestApiWithMockVehicle(t)

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)

	_, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+tripID+".json?key=TEST&includeSchedule=false")

	status := model.Data.Entry.Status
	require.NotNil(t, status, "the mock vehicle gives the trip a status block")
	require.NotEmpty(t, status.ClosestStop)

	stopRefs := map[string]bool{}
	for _, s := range model.Data.References.Stops {
		stopRefs[s.ID] = true
	}
	for _, stopID := range []string{status.ClosestStop, status.NextStop} {
		if stopID != "" {
			assert.True(t, stopRefs[stopID], "status stop %s is missing from references.stops", stopID)
		}
	}

	routeRefs := map[string]bool{}
	for _, r := range model.Data.References.Routes {
		routeRefs[r.ID] = true
	}
	require.NotEmpty(t, model.Data.References.Trips)
	for _, tr := range model.Data.References.Trips {
		assert.True(t, routeRefs[tr.RouteID], "route %s of trip %s is missing from references.routes", tr.RouteID, tr.ID)
	}
}

func TestTripDetailsHandlerAcceptsTripIDWithSpaces(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tripID := utils.FormCombinedID(testdata.Raba.ID, "Route 15 Southbound")
	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+url.PathEscape(tripID)+".json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode, model.Text)
	assert.Equal(t, tripID, model.Data.Entry.TripID)
}

func TestTripSpanCovers(t *testing.T) {
	absoluteTemplate := gtfsdb.Trip{
		MinArrivalTime:   nulls.Int64(int64(6 * time.Hour)),
		MaxDepartureTime: nulls.Int64(int64(6*time.Hour + 30*time.Minute)),
	}
	relativeTemplate := gtfsdb.Trip{
		MinArrivalTime:   nulls.Int64(0),
		MaxDepartureTime: nulls.Int64(int64(30 * time.Minute)),
	}
	freqs := []gtfsdb.Frequency{{StartTime: int64(6 * time.Hour), EndTime: int64(10 * time.Hour)}}

	tests := []struct {
		name   string
		trip   gtfsdb.Trip
		freqs  []gtfsdb.Frequency
		offset time.Duration
		want   bool
	}{
		{"within stop-time span", absoluteTemplate, nil, 6*time.Hour + 10*time.Minute, true},
		{"after stop-time span, no frequencies", absoluteTemplate, nil, 8 * time.Hour, false},
		{"within frequency window", absoluteTemplate, freqs, 8 * time.Hour, true},
		{"last frequency run still underway", absoluteTemplate, freqs, 10*time.Hour + 20*time.Minute, true},
		{"after last frequency run", absoluteTemplate, freqs, 10*time.Hour + 40*time.Minute, false},
		{"relative template times, outside window", relativeTemplate, freqs, 10 * time.Minute, false},
		{"relative template times, within window", relativeTemplate, freqs, 8 * time.Hour, true},
		{"relative template times, last run underway", relativeTemplate, freqs, 10*time.Hour + 20*time.Minute, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tripSpanCovers(tc.trip, tc.freqs, tc.offset))
		})
	}
}

func TestTripDetailsTripReferencesLeaveRouteShortNameEmpty(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/25_84f4520e-88b6-4ee6-8975-856799bc1359.json?key=TEST&time=1749740400000")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.References.Trips)
	for _, trip := range model.Data.References.Trips {
		assert.Equal(t, "", trip.RouteShortName, "trip %s should not copy route short_name into routeShortName", trip.ID)
	}
}

func TestTripDetailsHandlerAcceptsTripIDWithParentheses(t *testing.T) {
	tripCodeID := "0700 - Copy (10)"

	files := basicTripsForRouteFiles()

	files["trips.txt"] =
		"route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			tripsForRouteRouteID + ",tfr-svc," +
			tripCodeID + "," + tripsForRouteHeadsign + ",0,tfr-block\n"

	files["stop_times.txt"] =
		"trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripCodeID + ",11:55:00,11:55:00," +
			tripsForRouteStop1ID + ",1\n" +
			tripCodeID + ",12:05:00,12:05:00," +
			tripsForRouteStop2ID + ",2\n"

	api := createTestApiWithGTFSFixture(
		t,
		clock.NewMockClock(tripsForRouteTestClock),
		"trip-parentheses.zip",
		files,
	)

	combinedTripID := utils.FormCombinedID(
		tripsForRouteAgencyID,
		tripCodeID,
	)

	endpoint := "/api/where/trip-details/" +
		url.PathEscape(combinedTripID) +
		".json?key=TEST"

	resp, model := callAPIHandler[TripDetailsResponse](
		t, api, endpoint,
	)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, combinedTripID, model.Data.Entry.TripID)
}
