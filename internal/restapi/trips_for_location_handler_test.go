package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

const (
	tripsForLocationLat = 40.5865
	tripsForLocationLon = -122.3917
)

// tripsForLocationURL builds the query URL using the RABA-area lat/lon constants,
// the given spans, and any extra "key=value" query params.
func tripsForLocationURL(latSpan, lonSpan float64, extras ...string) string {
	url := fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f&latSpan=%f&lonSpan=%f",
		tripsForLocationLat, tripsForLocationLon, latSpan, lonSpan)
	for _, e := range extras {
		url += "&" + e
	}
	return url
}

func TestTripsForLocationHandler_DifferentAreas(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	tests := []struct {
		name        string
		latSpan     float64
		lonSpan     float64
		minExpected int
		maxExpected int
	}{
		{name: "Transit Center Area", latSpan: 1.0, lonSpan: 1.0, minExpected: 0, maxExpected: 50},
		{name: "Wide Area Coverage", latSpan: 2.0, lonSpan: 3.0, minExpected: 0, maxExpected: 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tripsForLocationURL(tt.latSpan, tt.lonSpan, "includeSchedule=true")

			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.GreaterOrEqual(t, len(model.Data.List), tt.minExpected)
			assert.LessOrEqual(t, len(model.Data.List), tt.maxExpected)

			for _, entry := range model.Data.List {
				assert.NotEmpty(t, entry.TripId)
				assert.NotNil(t, entry.SituationIds)

				if entry.Schedule != nil {
					assert.NotEmpty(t, entry.Schedule.TimeZone)
					for _, st := range entry.Schedule.StopTimes {
						assert.NotEmpty(t, st.StopID)
					}
				}
			}
		})
	}
}

func TestTripsForLocationServiceDateUsesTripAgencyTimezone(t *testing.T) {
	currentTime := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)

	assert.Equal(t,
		time.Date(2026, 8, 10, 0, 0, 0, 0, losAngeles),
		serviceDateMidnight(currentTime, losAngeles))
	assert.Equal(t,
		time.Date(2026, 8, 10, 0, 0, 0, 0, chicago),
		serviceDateMidnight(currentTime, chicago))
	assert.Equal(t, 2*time.Hour,
		serviceDateMidnight(currentTime, losAngeles).Sub(serviceDateMidnight(currentTime, chicago)),
		"a Chicago trip must not use Los Angeles midnight")
}

func TestTripsForLocationHandler_UsesEachTripAgencyTimezone(t *testing.T) {
	currentTime := time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(currentTime),
		"trips-for-location-multi-timezone.zip", multiTimezoneTripsForLocationFiles())
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	latitude := float32(tripsForLocationLat)
	longitude := float32(tripsForLocationLon)
	for _, trip := range []struct {
		tripID  string
		routeID string
	}{
		{tripID: "la-trip", routeID: "la-route"},
		{tripID: "chicago-trip", routeID: "chicago-route"},
	} {
		api.GtfsManager.MockAddVehicleWithOptions("vehicle-"+trip.tripID, trip.tripID, trip.routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &currentTime,
				Position: &gtfs.Position{
					Latitude:  &latitude,
					Longitude: &longitude,
				},
			})
	}

	url := tripsForLocationURL(0.1, 0.1,
		"includeSchedule=true",
		"includeStatus=true",
		fmt.Sprintf("time=%d", currentTime.UnixMilli()))
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 2)

	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	chicago, err := time.LoadLocation("America/Chicago")
	require.NoError(t, err)
	expectedMidnights := map[string]time.Time{
		"la_la-trip":           serviceDateMidnight(currentTime, losAngeles),
		"chicago_chicago-trip": serviceDateMidnight(currentTime, chicago),
	}
	expectedTimezones := map[string]string{
		"la_la-trip":           losAngeles.String(),
		"chicago_chicago-trip": chicago.String(),
	}

	for _, entry := range model.Data.List {
		expectedMidnight, found := expectedMidnights[entry.TripId]
		require.True(t, found, "unexpected trip %q", entry.TripId)
		assert.Equal(t, expectedMidnight.UnixMilli(), entry.ServiceDate)
		require.NotNil(t, entry.Schedule)
		assert.Equal(t, expectedTimezones[entry.TripId], entry.Schedule.TimeZone)
		assert.Empty(t, entry.Schedule.NextTripId,
			"trips with a shared block ID must remain isolated by agency")
		assert.Empty(t, entry.Schedule.PreviousTripId,
			"trips with a shared block ID must remain isolated by agency")
		require.NotNil(t, entry.Status)
		assert.Equal(t, expectedMidnight.UnixMilli(), entry.Status.ServiceDate.UnixMilli())
	}
}

// TestTripsForLocationHandler_LiveVehicleWithoutPositionStillScheduled verifies
// that a trip with a live vehicle reporting no position still falls through to
// the scheduled pass: only an actual reported position outranks the schedule,
// not merely the vehicle's existence. Without this, the trip is excluded from
// both the live path (no position to place it) and the scheduled path (deemed
// already covered by the live vehicle) and never appears at all.
func TestTripsForLocationHandler_LiveVehicleWithoutPositionStillScheduled(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(tripsForLocationServiceDayClock))
	defer api.Shutdown()

	require.Empty(t, api.GtfsManager.GetRealTimeVehicles(),
		"the baseline fetch below must reflect the schedule alone")

	url := tripsForLocationURL(2.0, 3.0)
	baselineResp, baseline := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Equal(t, http.StatusOK, baselineResp.StatusCode)
	require.NotEmpty(t, baseline.Data.List, "expected scheduled trips with no live vehicles")

	target := baseline.Data.List[0]
	_, tripID, err := utils.ExtractAgencyIDAndCodeID(target.TripId)
	require.NoError(t, err)

	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripID)
	require.NoError(t, err)

	api.GtfsManager.MockAddVehicleWithOptions("vehicle-"+tripID, tripID, trip.RouteID,
		internalgtfs.MockVehicleOptions{Timestamp: &tripsForLocationServiceDayClock})
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	found := false
	for _, entry := range model.Data.List {
		if entry.TripId == target.TripId {
			found = true
			break
		}
	}
	assert.True(t, found, "a live vehicle with no reported position must not suppress the scheduled trip")
}

// TestTripsForLocationWithFrequency verifies active trips near a location
// carry their frequency window (on the entry and the schedule) while
// non-frequency trips keep the field null. Both trips are found via
// real-time vehicles positioned inside the query bounds; the fixture stops
// sit at (37.7749, -122.4194) and (37.7849, -122.4094).
func TestTripsForLocationWithFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	latitude := float32(37.78)
	longitude := float32(-122.415)
	clockTime := frequencyFixtureClock
	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)

	api.GtfsManager.MockAddVehicleWithOptions("freq-vehicle", freqTripID, combinedRouteID,
		internalgtfs.MockVehicleOptions{
			Timestamp: &clockTime,
			Position: &gtfs.Position{
				Latitude:  &latitude,
				Longitude: &longitude,
			},
		})
	api.GtfsManager.MockAddVehicleWithOptions("normal-vehicle", freqNormalTripD, combinedRouteID,
		internalgtfs.MockVehicleOptions{
			Timestamp: &clockTime,
			Position: &gtfs.Position{
				Latitude:  &latitude,
				Longitude: &longitude,
			},
		})

	url := fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f&latSpan=%f&lonSpan=%f&includeSchedule=true&time=%d",
		37.78, -122.415, 0.1, 0.1, clockTime.UnixMilli())
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.List, 2, "both mock vehicles are inside the bounds")

	for _, entry := range model.Data.List {
		_, entryTripID, err := utils.ExtractAgencyIDAndCodeID(entry.TripId)
		require.NoError(t, err)

		require.NotNil(t, entry.Schedule, "schedule should be present when includeSchedule=true")

		if entryTripID == freqNormalTripD {
			assert.Nil(t, entry.Frequency, "non-frequency trip must not carry frequency data")
			assert.Nil(t, entry.Schedule.Frequency, "schedule for non-frequency trip must not carry frequency data")
			continue
		}

		assert.Equal(t, freqTripID, entryTripID)
		require.NotNil(t, entry.Frequency, "frequency trip %q must carry frequency data", entryTripID)
		assert.Equal(t, 0, entry.Frequency.ExactTimes)
		assert.Equal(t, 600*time.Second, entry.Frequency.Headway.Duration)

		// Fixture windows span 06:00-09:00 UTC on the 2025-06-12 service date
		// (the fixture clock); compare instants (millis) because ModelTime
		// round-trips through JSON in time.Local.
		assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.StartTime.UnixMilli())
		assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.EndTime.UnixMilli())

		require.NotNil(t, entry.Schedule.Frequency, "schedule for frequency trip %q must carry frequency data", entryTripID)
		assert.Equal(t, entry.Frequency.StartTime.UnixMilli(), entry.Schedule.Frequency.StartTime.UnixMilli())
		assert.Equal(t, entry.Frequency.EndTime.UnixMilli(), entry.Schedule.Frequency.EndTime.UnixMilli())
	}
}

func multiTimezoneTripsForLocationFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"la,Los Angeles Transit,http://example.com/la,America/Los_Angeles\n" +
			"chicago,Chicago Transit,http://example.com/chicago,America/Chicago\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"la-route,la,LA,Los Angeles Route,3\n" +
			"chicago-route,chicago,CH,Chicago Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"shared-service,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"la-stop,Los Angeles Stop,40.5865,-122.3917\n" +
			"chicago-stop,Chicago Stop,40.5865,-122.3917\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,block_id\n" +
			"la-route,shared-service,la-trip,Los Angeles,shared-block\n" +
			"chicago-route,shared-service,chicago-trip,Chicago,shared-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"la-trip,05:00:00,05:00:00,la-stop,1\n" +
			"la-trip,05:05:00,05:05:00,la-stop,2\n" +
			"chicago-trip,07:00:00,07:00:00,chicago-stop,1\n" +
			"chicago-trip,07:05:00,07:05:00,chicago-stop,2\n",
	}
}

// TestTripsForLocationHandler_ReferencesAreConsistent consolidates the previous
// per-aspect reference tests (stops/routes/agencies cross-references, combined IDs,
// orphaned stops, direction populated) into one fetch + structured assertions.
func TestTripsForLocationHandler_ReferencesAreConsistent(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=true")

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	refs := model.Data.References
	require.NotEmpty(t, refs.Stops, "expected stops in references")
	require.NotEmpty(t, refs.Trips, "expected trips in references because includeTrip defaults to true when omitted")

	routeIDs := make(map[string]bool, len(refs.Routes))
	for _, r := range refs.Routes {
		routeIDs[r.ID] = true
	}
	agencyIDs := make(map[string]bool, len(refs.Agencies))
	for _, a := range refs.Agencies {
		agencyIDs[a.ID] = true
	}

	nonEmptyDirections := 0
	for _, stop := range refs.Stops {
		assert.NotEmpty(t, stop.ID, "orphaned stop with empty ID slipped through")
		assert.Contains(t, stop.ID, "_", "stop ID %q should be in {agencyID}_{rawID} format", stop.ID)
		for _, rid := range stop.RouteIDs {
			assert.True(t, routeIDs[rid], "route %q referenced by stop %q must appear in references.routes", rid, stop.ID)
		}
		if stop.Direction != "" {
			nonEmptyDirections++
		}
	}
	assert.Greater(t, nonEmptyDirections, 0, "at least some stops should have a non-empty direction from DirectionCalculator")

	for _, route := range refs.Routes {
		assert.True(t, agencyIDs[route.AgencyID],
			"agency %q referenced by route %q must appear in references.agencies", route.AgencyID, route.ID)
	}

	for _, trip := range refs.Trips {
		assert.NotEmpty(t, trip.ID, "trip with empty ID found in references")
		assert.Contains(t, trip.ID, "_", "trip ID %q should be in {agencyID}_{rawID} format", trip.ID)
		assert.True(t, routeIDs[trip.RouteID], "route %q referenced by trip %q must appear in references.routes", trip.RouteID, trip.ID)
	}
}

func TestTripsForLocationHandler_ScheduleInclusion(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	tests := []struct {
		name            string
		includeSchedule bool
	}{
		{name: "With Schedule", includeSchedule: true},
		{name: "Without Schedule", includeSchedule: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tripsForLocationURL(0.1, 0.1, fmt.Sprintf("includeSchedule=%v", tt.includeSchedule))

			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			for _, entry := range model.Data.List {
				if tt.includeSchedule {
					if assert.NotNil(t, entry.Schedule, "schedule should be present when includeSchedule=true") {
						assert.NotEmpty(t, entry.Schedule.TimeZone)
					}
				} else {
					assert.Nil(t, entry.Schedule, "schedule should be omitted when includeSchedule=false")
				}
			}
		})
	}
}

func TestTripsForLocationHandler_StatusInclusion(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	tests := []struct {
		name           string
		statusParam    string
		expectedStatus bool
		wantStatus     int
	}{
		{name: "With Status (Explicit true)", statusParam: "includeStatus=true", expectedStatus: true, wantStatus: http.StatusOK},
		{name: "With Status (Integer 1)", statusParam: "includeStatus=1", expectedStatus: true, wantStatus: http.StatusBadRequest},
		{name: "With Status (Uppercase TRUE)", statusParam: "includeStatus=TRUE", expectedStatus: true, wantStatus: http.StatusOK},
		{name: "Without Status (Explicit false)", statusParam: "includeStatus=false", expectedStatus: false, wantStatus: http.StatusOK},
		{name: "Without Status (Invalid value)", statusParam: "includeStatus=invalid_value", expectedStatus: false, wantStatus: http.StatusBadRequest},
		{name: "Without Status (Default/Omitted)", statusParam: "", expectedStatus: false, wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tripsForLocationURL(0.2, 0.2)
			if tt.statusParam != "" {
				url += "&" + tt.statusParam
			}

			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

			require.Equal(t, tt.wantStatus, resp.StatusCode)
			if tt.wantStatus != http.StatusOK {
				return
			}
			require.NotEmpty(t, model.Data.List, "expected at least one trip in the response to verify status behavior")

			for _, entry := range model.Data.List {
				if tt.expectedStatus {
					if assert.NotNil(t, entry.Status, "expected status when includeStatus=true/TRUE") {
						assert.NotEmpty(t, entry.Status.Phase)
					}
				} else {
					assert.Nil(t, entry.Status, "expected status to be omitted when includeStatus=false/omitted")
				}
			}
		})
	}
}

func TestTripsForLocationHandler_MissingParameters(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name string
		url  string
	}{
		{"Missing lat", "/api/where/trips-for-location.json?key=TEST&lon=-122.426966&latSpan=0.01&lonSpan=0.01"},
		{"Missing lon", "/api/where/trips-for-location.json?key=TEST&lat=40.583321&latSpan=0.01&lonSpan=0.01"},
		{"Missing both", "/api/where/trips-for-location.json?key=TEST&latSpan=0.01&lonSpan=0.01"},
		{"Missing/zero coordinates (lat=0&lon=0)", "/api/where/trips-for-location.json?key=TEST&lat=0&lon=0&latSpan=0.01&lonSpan=0.01"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripsForLocationResponse](t, api, tt.url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, http.StatusOK, model.Code)
			assert.True(t, model.Data.OutOfRange)
			assert.Empty(t, model.Data.List)
		})
	}
}

func TestTripsForLocationHandler_ParseAndValidateRequest(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name                string
		queryString         string
		expectedIncludeTrip bool
		wantFieldError      bool
	}{
		{
			name:                "includeTrip omitted defaults to true",
			queryString:         "lat=40.5865&lon=-122.3917&latSpan=0.1&lonSpan=0.1",
			expectedIncludeTrip: true,
		},
		{
			name:                "includeTrip=false returns false",
			queryString:         "lat=40.5865&lon=-122.3917&latSpan=0.1&lonSpan=0.1&includeTrip=false",
			expectedIncludeTrip: false,
		},
		{
			name:                "includeTrip=true returns true",
			queryString:         "lat=40.5865&lon=-122.3917&latSpan=0.1&lonSpan=0.1&includeTrip=true",
			expectedIncludeTrip: true,
		},
		{
			name:                "includeTrip=invalid_value returns field error",
			wantFieldError:      true,
			queryString:         "lat=40.5865&lon=-122.3917&latSpan=0.1&lonSpan=0.1&includeTrip=invalid_value",
			expectedIncludeTrip: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/where/trips-for-location.json?"+tt.queryString, nil)

			parsedReq, fieldErrors, err := api.parseAndValidateRequest(req)

			assert.NoError(t, err)
			if tt.wantFieldError {
				assert.NotEmpty(t, fieldErrors["includeTrip"])
				return
			}
			require.Empty(t, fieldErrors)
			assert.Equal(t, tt.expectedIncludeTrip, parsedReq.IncludeTrip)
		})
	}
}

func TestTripsForLocationHandler_TripInclusion(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	tests := []struct {
		name         string
		includeParam string
		expected     bool
		wantStatus   int
	}{
		{name: "With Trip (Default/Omitted)", includeParam: "", expected: true, wantStatus: http.StatusOK},
		{name: "With Trip (Explicit true)", includeParam: "includeTrip=true", expected: true, wantStatus: http.StatusOK},
		{name: "Without Trip (Explicit false)", includeParam: "includeTrip=false", expected: false, wantStatus: http.StatusOK},
		{name: "Without Trip (Invalid value)", includeParam: "includeTrip=invalid_value", expected: false, wantStatus: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tripsForLocationURL(2.0, 3.0, "includeSchedule=true")
			if tt.includeParam != "" {
				url += "&" + tt.includeParam
			}

			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

			require.Equal(t, tt.wantStatus, resp.StatusCode)
			if tt.wantStatus != http.StatusOK {
				return
			}
			if tt.expected {
				assert.NotEmpty(t, model.Data.References.Trips, "trips should be present in references when includeTrip is true or omitted")
			} else {
				assert.Empty(t, model.Data.References.Trips, "trips should be omitted when includeTrip=false")
			}
		})
	}
}

func TestTripsForLocationHandler_BoundsClamping(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	tests := []struct {
		name string
		url  string
	}{
		{"Radius over 10km (15km)", "/api/where/trips-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=15000"},
		{"Radius exceeding max 20km (25km)", "/api/where/trips-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&radius=25000"},
		{"Spans exceeding max 5 degrees (6.0)", "/api/where/trips-for-location.json?key=TEST&lat=40.583321&lon=-122.426966&latSpan=6.0&lonSpan=6.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripsForLocationResponse](t, api, tt.url)

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, http.StatusOK, model.Code)
			assert.False(t, model.Data.LimitExceeded)
			assert.NotEmpty(t, model.Data.List, "clamped search should return trip results in the test area")
		})
	}
}

func TestTripsForLocationHandler_IncludeReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	// Verify standard behavior (includeReferences=true implicitly)
	urlTrue := tripsForLocationURL(2.0, 3.0, "includeSchedule=true")
	respTrue, modelTrue := callAPIHandler[TripsForLocationResponse](t, api, urlTrue)
	require.Equal(t, http.StatusOK, respTrue.StatusCode)
	require.NotEmpty(t, modelTrue.Data.List, "list must be populated when includeReferences is true or absent")
	assert.NotEmpty(t, modelTrue.Data.References.Stops, "Stops should be populated when includeReferences is true or absent")
	assert.NotEmpty(t, modelTrue.Data.References.Routes, "Routes should be populated when includeReferences is true or absent")
	assert.NotEmpty(t, modelTrue.Data.References.Agencies, "Agencies should be populated when includeReferences is true or absent")

	// Verify explicit includeReferences=false behavior
	urlFalse := tripsForLocationURL(2.0, 3.0, "includeSchedule=true", "includeReferences=false")
	respFalse, modelFalse := callAPIHandler[TripsForLocationResponse](t, api, urlFalse)
	require.Equal(t, http.StatusOK, respFalse.StatusCode)

	// Ensure the list of trip entries is preserved and matches standard behavior
	assert.NotEmpty(t, modelFalse.Data.List, "list must still be populated when includeReferences=false")
	assert.Equal(t, len(modelTrue.Data.List), len(modelFalse.Data.List), "list length must match whether includeReferences is true or false")

	// Verify the references object is present but all arrays are empty (as per spec)
	assert.Empty(t, modelFalse.Data.References.Agencies, "Agencies must be empty when includeReferences=false")
	assert.Empty(t, modelFalse.Data.References.Routes, "Routes must be empty when includeReferences=false")
	assert.Empty(t, modelFalse.Data.References.Stops, "Stops must be empty when includeReferences=false")
	assert.Empty(t, modelFalse.Data.References.StopTimes, "StopTimes must be empty when includeReferences=false")
	assert.Empty(t, modelFalse.Data.References.Trips, "Trips must be empty when includeReferences=false")
	assert.Empty(t, modelFalse.Data.References.Situations, "Situations must be empty when includeReferences=false")
}

func TestTripsForLocationHandler_TimeParameter(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	t.Run("Valid Time Parameter", func(t *testing.T) {
		loc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)

		targetTime := tripsForLocationServiceDayClock.In(loc)
		targetMidnight := time.Date(targetTime.Year(), targetTime.Month(), targetTime.Day(), 0, 0, 0, 0, loc)
		url := tripsForLocationURL(1.0, 1.0, fmt.Sprintf("includeStatus=true&time=%d", targetTime.UnixMilli()))

		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, model.Data.List, "expected at least one trip entry to verify ServiceDate")
		for _, entry := range model.Data.List {
			assert.Equal(t, targetMidnight.UnixMilli(), entry.ServiceDate, "entry.ServiceDate should match midnight of the requested time parameter")
			if entry.Status != nil {
				assert.Equal(t, targetMidnight.UnixMilli(), entry.Status.ServiceDate.UnixMilli(), "entry.Status.ServiceDate should match midnight of the requested time parameter")
			}
		}
	})

	t.Run("Invalid Time Parameter", func(t *testing.T) {
		url := tripsForLocationURL(1.0, 1.0, "time=invalid-time-format")
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, http.StatusBadRequest, model.Code)
	})

	t.Run("Zero Time Means Now", func(t *testing.T) {
		// Pin the clock to a date with service so the comparison cannot pass on two empty lists.
		mockAPI, cleanupMock := createTestApiWithRealTimeData(t, clock.NewMockClock(tripsForLocationServiceDayClock))
		defer cleanupMock()

		_, omittedModel := callAPIHandler[TripsForLocationResponse](t, mockAPI, tripsForLocationURL(1.0, 1.0, "includeStatus=true"))
		require.NotEmpty(t, omittedModel.Data.List, "the fixture date must have trips in range")
		resp, zeroModel := callAPIHandler[TripsForLocationResponse](t, mockAPI, tripsForLocationURL(1.0, 1.0, "includeStatus=true&time=0"))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, zeroModel.Data.List, len(omittedModel.Data.List), "time=0 must return the same entries as an omitted time")
		for i, entry := range zeroModel.Data.List {
			assert.Equal(t, omittedModel.Data.List[i].ServiceDate, entry.ServiceDate, "entry %d ServiceDate must match the omitted-time request", i)
		}
	})
}

func TestTripsForLocationHandler_RadiusAndPrecedence(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	t.Run("Radius Only without Spans", func(t *testing.T) {
		url := fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f&radius=5000", tripsForLocationLat, tripsForLocationLon)
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.False(t, model.Data.LimitExceeded)
		assert.False(t, model.Data.OutOfRange)
		assert.NotNil(t, model.Data.List)
	})

	t.Run("Radius Precedence over Spans", func(t *testing.T) {
		// Supplying both a very tiny radius (1m) and a very large span (2 degrees).
		// Per OBA spec, radius takes precedence over span when both are supplied.
		// A 2 degree span would return trips, but a 1m radius will return empty.
		url := fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f&radius=1&latSpan=2.0&lonSpan=2.0", tripsForLocationLat, tripsForLocationLon)
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.False(t, model.Data.OutOfRange)
		assert.Empty(t, model.Data.List, "Expected empty list since 1m radius precedence should filter out trips otherwise caught by the 2 degree span")
	})

	t.Run("Default Radius Fallback when no Spans or Radius", func(t *testing.T) {
		// When neither radius nor valid spans (>0) are specified, BoundsFromParams defaults to 10km (DefaultSearchRadiusInMeters).
		url := fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f", tripsForLocationLat, tripsForLocationLon)
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.False(t, model.Data.OutOfRange)
		assert.NotNil(t, model.Data.List)
	})
}

func TestTripsForLocationHandler_InvalidParametersAndValidationErrors(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name string
		url  string
	}{
		{"Invalid lat out of range (>90)", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=95.0&lon=-122.39&latSpan=0.1&lonSpan=0.1"},
		{"Invalid lat non-numeric", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=invalid&lon=-122.39&latSpan=0.1&lonSpan=0.1"},
		{"Invalid lon out of range (<-180)", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=40.58&lon=-185.0&latSpan=0.1&lonSpan=0.1"},
		{"Invalid lon non-numeric", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=40.58&lon=invalid&latSpan=0.1&lonSpan=0.1"},
		{"Negative radius", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=40.58&lon=-122.39&radius=-100"},
		{"Negative latSpan", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=40.58&lon=-122.39&latSpan=-1.0&lonSpan=0.1"},
		{"Negative lonSpan", "/api/where/trips-for-location.json?key=org.onebusaway.iphone&lat=40.58&lon=-122.39&latSpan=0.1&lonSpan=-1.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripsForLocationResponse](t, api, tt.url)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, http.StatusBadRequest, model.Code)
			assert.NotEmpty(t, model.Text)
			assert.Equal(t, models.APIVersion, model.Version)
		})
	}
}

func TestTripsForLocationHandler_TimeParameterVariations(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	t.Run("Date String YYYY-MM-DD_HH-mm-ss", func(t *testing.T) {
		loc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)

		dateStr := tripsForLocationServiceDayClock.In(loc).Format("2006-01-02_15-04-05")
		parsedDate, err := time.ParseInLocation("2006-01-02_15-04-05", dateStr, loc)
		require.NoError(t, err)
		targetMidnight := time.Date(parsedDate.Year(), parsedDate.Month(), parsedDate.Day(), 0, 0, 0, 0, loc)

		url := tripsForLocationURL(1.0, 1.0, fmt.Sprintf("includeStatus=true&time=%s", dateStr))
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, model.Data.List, "expected at least one trip entry to verify ServiceDate")
		for _, entry := range model.Data.List {
			assert.Equal(t, targetMidnight.UnixMilli(), entry.ServiceDate, "entry.ServiceDate should match midnight of the requested date string")
			if entry.Status != nil {
				assert.Equal(t, targetMidnight.UnixMilli(), entry.Status.ServiceDate.UnixMilli())
			}
		}
	})

	t.Run("Date String YYYY-MM-DD Rejected", func(t *testing.T) {
		url := tripsForLocationURL(1.0, 1.0, "time=2025-06-15")
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, http.StatusBadRequest, model.Code)
		assert.Equal(t, `Invalid field value for field "time".`, model.Text)
	})

	t.Run("Query Time Far Outside Service Window", func(t *testing.T) {
		// Jan 1, 2010 predates the RABA calendar, and the recorded vehicles are
		// years stale relative to it, so no trip is in service at that time.
		const historicalMillis = int64(1262332800000)
		url := tripsForLocationURL(1.0, 1.0, fmt.Sprintf("time=%d", historicalMillis))
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, http.StatusOK, model.Code)
		assert.False(t, model.Data.OutOfRange)
		assert.Empty(t, model.Data.List, "no trip runs at a time outside the service window")
	})
}

func TestTripsForLocationHandler_ZeroVehiclesOrStaticOnly(t *testing.T) {
	// Create API with only static GTFS data (no real-time vehicles injected)
	api := createTestApi(t)
	defer api.Shutdown()

	url := tripsForLocationURL(1.0, 1.0, "includeSchedule=true")
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.False(t, model.Data.OutOfRange)
	assert.Empty(t, model.Data.List, "without real-time vehicle positions, active trips list should be empty per OBA real-time behavior")
	assert.NotNil(t, model.Data.References.Stops, "references slice should not be nil even when empty")
	assert.NotNil(t, model.Data.References.Routes, "references slice should not be nil even when empty")
	assert.NotNil(t, model.Data.References.Agencies, "references slice should not be nil even when empty")
	assert.NotNil(t, model.Data.References.Trips, "references slice should not be nil even when empty")
}

func TestTripsForLocationHandler_IncludeTripFalseWithReferencesTrue(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=true", "includeTrip=false")
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.List)
	assert.NotEmpty(t, model.Data.References.Stops, "Stops should still be populated when includeTrip=false")
	assert.NotEmpty(t, model.Data.References.Routes, "Routes should still be populated when includeTrip=false")
	assert.NotEmpty(t, model.Data.References.Agencies, "Agencies should still be populated when includeTrip=false")
	assert.Empty(t, model.Data.References.Trips, "Trips should be omitted from references when includeTrip=false")
}

func TestTripsForLocationHandler_ScheduleDetailsAndDistances(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	time.Sleep(500 * time.Millisecond)

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=true")
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List)

	for _, entry := range model.Data.List {
		require.NotNil(t, entry.Schedule, "schedule should be present when includeSchedule=true")
		assert.NotEmpty(t, entry.Schedule.StopTimes, "stop times should be populated")

		var prevDist float64 = -1
		for _, st := range entry.Schedule.StopTimes {
			assert.NotEmpty(t, st.StopID)
			assert.GreaterOrEqual(t, st.DistanceAlongTrip, 0.0, "distance along trip should be non-negative")
			if prevDist >= 0 {
				assert.GreaterOrEqual(t, st.DistanceAlongTrip, prevDist, "distances should be non-decreasing along the trip sequence")
			}
			prevDist = st.DistanceAlongTrip
		}

		if entry.Schedule.NextTripId != "" {
			assert.Contains(t, entry.Schedule.NextTripId, "_", "next trip ID must be in combined {agencyID}_{rawID} format")
		}
		if entry.Schedule.PreviousTripId != "" {
			assert.Contains(t, entry.Schedule.PreviousTripId, "_", "previous trip ID must be in combined {agencyID}_{rawID} format")
		}
	}
}

func TestTripsForLocationHandler_ContextCancellation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	t.Run("Context Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Cancel immediately to simulate a client cancellation
		req := httptest.NewRequest(http.MethodGet, tripsForLocationURL(1.0, 1.0), nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		api.tripsForLocationHandler(rec, req)

		// When context is canceled, clientCanceledResponse logs Info and does not write a header or body.
		assert.Empty(t, rec.Body.String(), "no body should be written when client cancels request")
	})

	t.Run("Context Deadline Exceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 0) // Deadline already exceeded
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, tripsForLocationURL(1.0, 1.0), nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		api.tripsForLocationHandler(rec, req)

		// When context deadline is exceeded, clientCanceledResponse writes 504 Gateway Timeout.
		assert.Equal(t, http.StatusGatewayTimeout, rec.Code)
		assert.Contains(t, rec.Body.String(), "gateway timeout")
	})
}

// TestTripsForLocationHandler_SituationReferences verifies that every
// situationId emitted on a list entry resolves to an entry in
// references.situations.
func TestTripsForLocationHandler_SituationReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	// createTestApiWithRealTimeData returns before the first feed poll lands, and
	// this endpoint selects trips from live vehicles, so wait for one to arrive.
	require.Eventually(t, func() bool {
		return len(api.GtfsManager.GetRealTimeVehicles()) > 0
	}, 10*time.Second, 20*time.Millisecond, "real-time vehicles never loaded")

	// Real-time alerts carry the raw (un-prefixed) agency ID from the feed.
	rawAgencyID := "25"
	api.GtfsManager.AddAlertForTest(gtfs.Alert{
		ID:               "test-alert-trips-for-location",
		InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &rawAgencyID}},
		Header:           []gtfs.AlertText{{Text: "Test Agency Alert", Language: "en"}},
	})

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, tripsForLocationURL(2.0, 3.0))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so situation references can be asserted")

	referenced := make(map[string]bool, len(model.Data.References.Situations))
	for _, situation := range model.Data.References.Situations {
		referenced[situation.ID] = true
	}

	var emitted []string
	for _, entry := range model.Data.List {
		for _, id := range entry.SituationIds {
			emitted = append(emitted, id)
			assert.True(t, referenced[id], "situationId %q must resolve to a situation reference", id)
		}
	}
	require.Contains(t, emitted, "25_test-alert-trips-for-location",
		"expected the seeded alert to surface as a situationId")
}

// TestTripsForLocationHandler_ScheduleStopsAreReferenced verifies that every
// stop named by an entry's schedule resolves to an entry in references.stops.
func TestTripsForLocationHandler_ScheduleStopsAreReferenced(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	// createTestApiWithRealTimeData returns before the first feed poll lands, and
	// this endpoint selects trips from live vehicles, so wait for one to arrive.
	require.Eventually(t, func() bool {
		return len(api.GtfsManager.GetRealTimeVehicles()) > 0
	}, 10*time.Second, 20*time.Millisecond, "real-time vehicles never loaded")

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=true", "includeStatus=true")

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so stop references can be asserted")

	referenced := make(map[string]bool, len(model.Data.References.Stops))
	for _, stop := range model.Data.References.Stops {
		referenced[stop.ID] = true
	}

	pointedAt := make(map[string]bool)
	sawStopTime := false
	for _, entry := range model.Data.List {
		require.NotNil(t, entry.Schedule, "includeSchedule=true should populate the schedule")
		if entry.Status != nil {
			pointedAt[entry.Status.ClosestStop] = true
			pointedAt[entry.Status.NextStop] = true
		}
		for _, stopTime := range entry.Schedule.StopTimes {
			pointedAt[stopTime.StopID] = true
			sawStopTime = true
			assert.True(t, referenced[stopTime.StopID],
				"stop %q named by trip %q must appear in references.stops", stopTime.StopID, entry.TripId)
		}
	}
	require.True(t, sawStopTime, "expected at least one scheduled stop time to assert against")

	// And nothing extra: a reference stamped with an ID no entry used would
	// resolve for no one.
	for _, stop := range model.Data.References.Stops {
		assert.True(t, pointedAt[stop.ID],
			"reference %q is not the ID any entry referred to that stop by", stop.ID)
	}
}

// TestTripsForLocationHandler_StatusStopsAreReferenced covers the path where a
// status is the only thing naming a stop: with includeSchedule=false there are
// no stop times to collect, so closestStop and nextStop are the whole of what
// references.stops has to resolve.
func TestTripsForLocationHandler_StatusStopsAreReferenced(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	require.Eventually(t, func() bool {
		return len(api.GtfsManager.GetRealTimeVehicles()) > 0
	}, 10*time.Second, 20*time.Millisecond, "real-time vehicles never loaded")

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=false", "includeStatus=true")

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so status stop references can be asserted")

	referenced := make(map[string]bool, len(model.Data.References.Stops))
	for _, stop := range model.Data.References.Stops {
		referenced[stop.ID] = true
	}

	sawStatusStop := false
	for _, entry := range model.Data.List {
		require.Nil(t, entry.Schedule, "includeSchedule=false should leave the schedule out")
		if entry.Status == nil {
			continue
		}
		for _, stopID := range []string{entry.Status.ClosestStop, entry.Status.NextStop} {
			if stopID == "" {
				continue
			}
			sawStatusStop = true
			assert.True(t, referenced[stopID],
				"stop %q named by trip %q's status must appear in references.stops", stopID, entry.TripId)
		}
	}
	require.True(t, sawStatusStop, "expected at least one status stop to assert against")
}

// TestTripsForLocationHandler_UnreferencedStopsAreOmitted verifies that stops
// merely inside the search bounds are not emitted as references when nothing in
// the response points at them.
func TestTripsForLocationHandler_UnreferencedStopsAreOmitted(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	// createTestApiWithRealTimeData returns before the first feed poll lands, and
	// this endpoint selects trips from live vehicles, so wait for one to arrive.
	require.Eventually(t, func() bool {
		return len(api.GtfsManager.GetRealTimeVehicles()) > 0
	}, 10*time.Second, 20*time.Millisecond, "real-time vehicles never loaded")

	url := tripsForLocationURL(2.0, 3.0, "includeSchedule=false", "includeStatus=false")

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "expected trips so the reference set is meaningful")
	assert.Empty(t, model.Data.References.Stops,
		"no schedule or status means nothing in the response refers to a stop")
}

// TestTripsForLocationHandler_CandidateStopsAreNotCapped verifies that the
// candidate stop set passed to the scheduled pass is not truncated, which
// previously dropped trips serving only stops beyond the cap. It seeds a
// blockless, shaped scheduled trip with no live GPS position that serves only
// stops beyond the old cap: if the cap ever returns, those stops drop out of
// the candidate set and this trip disappears from the response.
func TestTripsForLocationHandler_CandidateStopsAreNotCapped(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(tripsForLocationServiceDayClock))
	defer api.Shutdown()

	require.Empty(t, api.GtfsManager.GetRealTimeVehicles(),
		"this test covers the scheduled pass, so there must be no live vehicles")

	ctx := context.Background()
	params := &internalgtfs.LocationParams{
		Lat:     tripsForLocationLat,
		Lon:     tripsForLocationLon,
		LatSpan: 2.0,
		LonSpan: 3.0,
	}

	uncapped, err := api.GtfsManager.GetStopsInBounds(ctx, params, 0, true)
	require.NoError(t, err)
	require.Greater(t, len(uncapped), models.DefaultMaxCountForStops,
		"fixture must hold more in-bounds stops than the old cap for this test to mean anything")

	cappedStopIDs := make(map[string]bool, models.DefaultMaxCountForStops)
	for _, stop := range uncapped[:models.DefaultMaxCountForStops] {
		cappedStopIDs[stop.ID] = true
	}

	lateStop, lateTrip := findTripServingOnlyLateStop(
		t, ctx, api, uncapped[models.DefaultMaxCountForStops:], cappedStopIDs, tripsForLocationServiceDayClock)

	seededTripID := seedScheduledTripOnLateStops(t, ctx, api, lateTrip)

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, tripsForLocationURL(2.0, 3.0))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	returned := make(map[string]bool, len(model.Data.List))
	for _, entry := range model.Data.List {
		_, tripID, err := utils.ExtractAgencyIDAndCodeID(entry.TripId)
		require.NoError(t, err)
		returned[tripID] = true
	}

	assert.True(t, returned[seededTripID],
		"scheduled trip %q serves only stops beyond the old %d-stop cap (including %q) and must still be returned without a live position",
		seededTripID, models.DefaultMaxCountForStops, lateStop.ID)
}

// findTripServingOnlyLateStop returns a stop past the old cap together with a
// shaped trip whose stops all lie outside cappedStopIDs and whose service runs
// on clockTime's service date.
func findTripServingOnlyLateStop(
	t *testing.T,
	ctx context.Context,
	api *RestAPI,
	lateStops []gtfsdb.Stop,
	cappedStopIDs map[string]bool,
	clockTime time.Time,
) (gtfsdb.Stop, gtfsdb.Trip) {
	t.Helper()

	queries := api.GtfsManager.GtfsDB.Queries
	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	loc, err := loadAgencyLocation(agencies[0].ID, agencies[0].Timezone)
	require.NoError(t, err)

	activeServiceIDs, err := queries.GetActiveServiceIDsForDate(ctx, clockTime.In(loc).Format("20060102"))
	require.NoError(t, err)
	activeServices := make(map[string]bool, len(activeServiceIDs))
	for _, id := range activeServiceIDs {
		activeServices[id] = true
	}

	for _, stop := range lateStops {
		rows, err := api.GtfsManager.GtfsDB.DB.QueryContext(ctx,
			`SELECT DISTINCT trip_id FROM stop_times WHERE stop_id = ?`, stop.ID)
		require.NoError(t, err)
		var tripIDs []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			tripIDs = append(tripIDs, id)
		}
		require.NoError(t, rows.Close())
		require.NoError(t, rows.Err())

		for _, candidateTripID := range tripIDs {
			trip, err := queries.GetTrip(ctx, candidateTripID)
			require.NoError(t, err)
			if !trip.ShapeID.Valid || !activeServices[trip.ServiceID] {
				continue
			}

			stopTimes, err := queries.GetStopTimesForTrip(ctx, candidateTripID)
			require.NoError(t, err)
			if len(stopTimes) == 0 {
				continue
			}

			servesCappedStop := false
			for _, stopTime := range stopTimes {
				if cappedStopIDs[stopTime.StopID] {
					servesCappedStop = true
					break
				}
			}
			if servesCappedStop {
				continue
			}

			return stop, trip
		}
	}

	require.Fail(t, "no active shaped trip in the fixture serves only stops beyond the old cap")
	return gtfsdb.Stop{}, gtfsdb.Trip{}
}

// seedScheduledTripOnLateStops inserts a blockless scheduled trip cloning
// templateTrip's route, service, shape, and stop sequence, stretched across
// the service day so the scheduled pass places it at query time without any
// live vehicle. Rows are removed via t.Cleanup.
func seedScheduledTripOnLateStops(
	t *testing.T,
	ctx context.Context,
	api *RestAPI,
	templateTrip gtfsdb.Trip,
) string {
	t.Helper()
	db := api.GtfsManager.GtfsDB.DB
	queries := api.GtfsManager.GtfsDB.Queries

	stopTimes, err := queries.GetStopTimesForTrip(ctx, templateTrip.ID)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)

	const seededTripID = "test-late-stops-scheduled-trip"
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id = ?`, seededTripID)
		_, _ = db.ExecContext(ctx, `DELETE FROM trips WHERE id = ?`, seededTripID)
	})

	const dayStartNs, dayEndNs = int64(0), int64(23*time.Hour + 59*time.Minute)
	_, err = db.ExecContext(ctx,
		`INSERT INTO trips (id, route_id, service_id, shape_id, min_arrival_time, max_departure_time)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		seededTripID, templateTrip.RouteID, templateTrip.ServiceID, templateTrip.ShapeID, dayStartNs, dayEndNs)
	require.NoError(t, err)

	n := len(stopTimes)
	for i, st := range stopTimes {
		offsetNs := dayStartNs
		if n > 1 {
			offsetNs = int64(i) * dayEndNs / int64(n-1)
		}
		_, err = db.ExecContext(ctx,
			`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence)
			 VALUES (?, ?, ?, ?, ?)`,
			seededTripID, offsetNs, offsetNs, st.StopID, st.StopSequence)
		require.NoError(t, err)
	}

	return seededTripID
}

// tripsForLocationServiceDayClock is noon Pacific on a Wednesday inside the
// RABA fixture's calendar range, when scheduled trips are actually running.
var tripsForLocationServiceDayClock = time.Date(2025, 6, 11, 19, 0, 0, 0, time.UTC)

// TestTripsForLocationHandler_ScheduledTripsWithoutVehicles verifies that trips
// in service at the query time are returned from the schedule alone, with no
// real-time feed configured.
func TestTripsForLocationHandler_ScheduledTripsWithoutVehicles(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(tripsForLocationServiceDayClock))
	defer api.Shutdown()

	require.Empty(t, api.GtfsManager.GetRealTimeVehicles(),
		"this test covers the static-only path, so there must be no live vehicles")

	shapedTripID, shapelessTripID := seedShapedAndShapelessTrips(t, api, tripsForLocationServiceDayClock)

	url := tripsForLocationURL(2.0, 3.0, "includeStatus=true")

	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List,
		"scheduled trips must be returned even with no real-time feed")

	seenTripIDs := make(map[string]bool, len(model.Data.List))
	for _, entry := range model.Data.List {
		assert.NotEmpty(t, entry.TripId)
		if assert.NotNil(t, entry.Status, "includeStatus=true should populate the status") {
			assert.False(t, entry.Status.Predicted,
				"a schedule-derived position is not a prediction")
		}
		seenTripIDs[entry.TripId] = true
	}

	assert.True(t, seenTripIDs[utils.FormCombinedID(mustGetAgencies(t, api)[0].ID, shapedTripID)],
		"a scheduled trip with a shape must be positioned and returned")
	assert.False(t, seenTripIDs[utils.FormCombinedID(mustGetAgencies(t, api)[0].ID, shapelessTripID)],
		"a scheduled trip with no shape has no position to bounds-test and must be omitted, not errored")
}

// seedShapedAndShapelessTrips inserts two otherwise-identical scheduled trips
// serving the same stop as a real trip already in service on clockTime — one
// with that trip's shape, one without — so the shapeless branch in
// scheduledTripIDsInBounds / scheduledPositionAtTime is covered by something
// other than "the list is non-empty." Both run all day, so their in-service
// window does not depend on the query clock's exact offset. Rows are removed
// via t.Cleanup.
func seedShapedAndShapelessTrips(t *testing.T, api *RestAPI, clockTime time.Time) (shapedTripID, shapelessTripID string) {
	t.Helper()
	ctx := context.Background()
	db := api.GtfsManager.GtfsDB.DB

	agencyID := mustGetAgencies(t, api)[0].ID

	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, clockTime.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs, "the fixture must have service running on this test's clock")

	// Clone the service, shape, and stop from a real in-service trip, rather
	// than combining an arbitrary shape with an arbitrary nearby stop: an
	// unrelated pairing can project outside the search box even though both
	// individually sit inside it, which would make the shaped half of this
	// fixture flaky for reasons unrelated to what it's testing. Matching
	// against every active service ID rather than assuming the first one has
	// a shaped trip keeps this independent of GetActiveServiceIDsForDate's
	// row order.
	placeholders := make([]string, len(serviceIDs))
	args := make([]any, len(serviceIDs))
	for i, id := range serviceIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	var serviceID, stopID string
	var shapeID sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT t.service_id, st.stop_id, t.shape_id
		 FROM trips t JOIN stop_times st ON st.trip_id = t.id
		 WHERE t.service_id IN (`+strings.Join(placeholders, ",")+`) AND t.shape_id IS NOT NULL
		 LIMIT 1`,
		args...,
	).Scan(&serviceID, &stopID, &shapeID))
	require.True(t, shapeID.Valid, "the fixture must have a shaped trip in service on this test's clock")

	shapedTripID = "test-shaped-trip"
	shapelessTripID = "test-shapeless-trip"

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id IN (?, ?)`, shapedTripID, shapelessTripID)
		_, _ = db.ExecContext(ctx, `DELETE FROM trips WHERE id IN (?, ?)`, shapedTripID, shapelessTripID)
		_, _ = db.ExecContext(ctx, `DELETE FROM routes WHERE id = 'test-shape-coverage-route'`)
	})

	_, err = db.ExecContext(ctx,
		`INSERT INTO routes (id, agency_id, short_name, type) VALUES ('test-shape-coverage-route', ?, 'test-shape-coverage-route', 3)`,
		agencyID)
	require.NoError(t, err)

	// The whole service day in nanoseconds since midnight, matching how
	// stop_times/trips.{arrival,departure,min_arrival,max_departure}_time are
	// stored, so in-service filtering never excludes these trips regardless
	// of exactly when the test clock falls.
	const dayStartNs, dayEndNs = 0, int64(23*time.Hour + 59*time.Minute)

	for _, trip := range []struct {
		id      string
		shapeID sql.NullString
	}{
		{id: shapedTripID, shapeID: shapeID},
		{id: shapelessTripID, shapeID: sql.NullString{}},
	} {
		_, err := db.ExecContext(ctx,
			`INSERT INTO trips (id, route_id, service_id, shape_id, min_arrival_time, max_departure_time)
			 VALUES (?, 'test-shape-coverage-route', ?, ?, ?, ?)`,
			trip.id, serviceID, trip.shapeID, dayStartNs, dayEndNs)
		require.NoError(t, err)

		_, err = db.ExecContext(ctx,
			`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence)
			 VALUES (?, ?, ?, ?, 0)`,
			trip.id, dayStartNs, dayEndNs, stopID)
		require.NoError(t, err)
	}

	return shapedTripID, shapelessTripID
}

// TestInServiceTripIDs_BatchesLargeStopSets guards against an unbatched
// regression: the in-bounds stop set inServiceTripIDs is called with is
// uncapped, and the batches must concatenate correctly rather than silently
// dropping rows from any but the first.
func TestInServiceTripIDs_BatchesLargeStopSets(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	currentTime := tripsForLocationServiceDayClock
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, currentTime.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs, "the fixture must have service running on this test's clock")

	queryDayMidnight := time.Date(currentTime.Year(), currentTime.Month(), currentTime.Day(),
		0, 0, 0, 0, currentTime.Location())
	// PreviousDay is left empty so inServiceTripIDs' second service-day layer is
	// skipped, isolating this test to the one query being batched.
	resolver := newServiceDateResolverFor(servicedate.Of(queryDayMidnight), currentTime.Location(), currentTime, serviceIDsByDay{QueryDay: serviceIDs})

	stops, err := api.GtfsManager.GtfsDB.Queries.ListStops(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, stops)

	stopIDs := make([]string, 0, utils.IDsPerBatchedQuery+len(stops))
	for len(stopIDs) <= utils.IDsPerBatchedQuery {
		for _, stop := range stops {
			stopIDs = append(stopIDs, stop.ID)
		}
	}
	require.Greater(t, len(stopIDs), utils.IDsPerBatchedQuery,
		"the input must span more than one batch for this test to mean anything")

	batched, err := api.inServiceTripIDs(ctx, stopIDs, resolver, map[string]struct{}{})
	require.NoError(t, err)

	sinceMidnightNs := int64(currentTime.Sub(servicedate.Of(currentTime).Start(currentTime.Location())))
	singleQuery, err := api.GtfsManager.GtfsDB.Queries.GetInServiceTripIDsForStops(ctx, gtfsdb.GetInServiceTripIDsForStopsParams{
		StopIds:     stopIDs[:len(stops)],
		ServiceIds:  serviceIDs,
		WindowStart: nulls.Int64(sinceMidnightNs - int64(runningLate)),
		WindowEnd:   nulls.Int64(sinceMidnightNs + int64(runningEarly)),
	})
	require.NoError(t, err)

	assert.ElementsMatch(t, singleQuery, batched)
}

func tripSpanRow(blockID, tripID string, minArrival, maxDeparture int64) gtfsdb.GetTripSpansForBlocksRow {
	return gtfsdb.GetTripSpansForBlocksRow{
		BlockID:          nulls.String(blockID),
		ID:               tripID,
		MinArrivalTime:   nulls.Int64(minArrival),
		MaxDepartureTime: nulls.Int64(maxDeparture),
	}
}

// TestTripsForLocationHandler_LayoverIsDiscoveredViaBlock verifies the core
// gap this PR closes: a bus in a scheduled layover between two block trips —
// finished the first, hasn't started the second, no live vehicle — is still
// returned with a schedule-derived position. Per-trip discovery
// (inServiceTripIDs) cannot find this case: the layover falls inside neither
// trip's own scheduled span, only the block's combined one.
//
// Splits a real shaped trip's own stops into two synthetic trips sharing one
// block, scheduled two hours apart, and queries exactly at their midpoint —
// an hour past the first trip's end and an hour before the second trip's
// start, well outside either trip's own runningLate/runningEarly grace
// window.
func TestTripsForLocationHandler_LayoverIsDiscoveredViaBlock(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(tripsForLocationServiceDayClock))
	defer api.Shutdown()
	ctx := context.Background()
	db := api.GtfsManager.GtfsDB.DB

	agencyID := mustGetAgencies(t, api)[0].ID

	// Find a real shaped trip with enough stops to split into two non-trivial
	// halves, so each synthetic trip has genuine length rather than
	// collapsing to a single degenerate point.
	var sourceTripID string
	var shapeID sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT t.id, t.shape_id FROM trips t JOIN stop_times st ON st.trip_id = t.id
		 WHERE t.shape_id IS NOT NULL GROUP BY t.id HAVING COUNT(*) >= 4 LIMIT 1`,
	).Scan(&sourceTripID, &shapeID))
	require.True(t, shapeID.Valid, "the fixture must have a shaped trip with at least 4 stops")

	rows, err := db.QueryContext(ctx,
		`SELECT stop_id FROM stop_times WHERE trip_id = ? ORDER BY stop_sequence`, sourceTripID)
	require.NoError(t, err)
	var stopIDs []string
	for rows.Next() {
		var stopID string
		require.NoError(t, rows.Scan(&stopID))
		stopIDs = append(stopIDs, stopID)
	}
	require.NoError(t, rows.Close())
	require.GreaterOrEqual(t, len(stopIDs), 4)
	firstHalf, secondHalf := stopIDs[:len(stopIDs)/2], stopIDs[len(stopIDs)/2:]

	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx,
		tripsForLocationServiceDayClock.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs, "the fixture must have service running on this test's clock")
	serviceID := serviceIDs[0]

	const (
		blockID    = "test-layover-block"
		routeID    = "test-layover-route"
		tripAID    = "test-layover-trip-a"
		tripBID    = "test-layover-trip-b"
		hour       = int64(time.Hour)
		minute     = int64(time.Minute)
		tripALast  = 11*hour + 10*minute
		tripBFirst = 13 * hour
	)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id IN (?, ?)`, tripAID, tripBID)
		_, _ = db.ExecContext(ctx, `DELETE FROM trips WHERE id IN (?, ?)`, tripAID, tripBID)
		_, _ = db.ExecContext(ctx, `DELETE FROM routes WHERE id = ?`, routeID)
	})

	_, err = db.ExecContext(ctx,
		`INSERT INTO routes (id, agency_id, short_name, type) VALUES (?, ?, 'test-layover-route', 3)`,
		routeID, agencyID)
	require.NoError(t, err)

	// The trip row goes in before its stop times: stop_times.trip_id is a
	// foreign key onto trips.id, so the reverse order only survives on a
	// connection that happens not to be enforcing foreign keys.
	insertHalf := func(tripID string, stops []string, startNs int64) {
		minArrival := startNs
		maxDeparture := startNs + int64(len(stops)-1)*minute

		_, err := db.ExecContext(ctx,
			`INSERT INTO trips (id, route_id, service_id, block_id, shape_id, min_arrival_time, max_departure_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			tripID, routeID, serviceID, blockID, shapeID, minArrival, maxDeparture)
		require.NoError(t, err)

		for i, stopID := range stops {
			ns := startNs + int64(i)*minute
			_, err := db.ExecContext(ctx,
				`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence)
				 VALUES (?, ?, ?, ?, ?)`,
				tripID, ns, ns, stopID, i)
			require.NoError(t, err)
		}
	}

	insertHalf(tripAID, firstHalf, tripALast-int64(len(firstHalf)-1)*minute)
	insertHalf(tripBID, secondHalf, tripBFirst)
	createTripGeometry(t, api, tripAID, tripBID)

	// tripsForLocationServiceDayClock is noon; the layover runs from 11:10
	// (trip A's last stop) to 13:00 (trip B's first stop), so noon is
	// squarely inside the gap and outside both trips' own grace windows.
	url := tripsForLocationURL(2.0, 3.0, "includeStatus=true")
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantTripID := utils.FormCombinedID(agencyID, tripAID)
	found := false
	for _, entry := range model.Data.List {
		if entry.TripId == wantTripID {
			found = true
			break
		}
	}
	assert.True(t, found,
		"a bus in a scheduled layover between two block trips must still be returned via the block's combined span")
}

// TestSelectBlockAnchors covers the grouping and anchor-selection logic that
// makes a scheduled layover visible: a block whose combined span brackets the
// window is kept even when no individual trip in it does.
func TestSelectBlockAnchors(t *testing.T) {
	const hour = int64(time.Hour)

	t.Run("a layover between two trips is anchored on the earlier trip", func(t *testing.T) {
		// trip-a runs 0-1h, trip-b runs 2-3h; the window (1h10m-1h20m) falls
		// in the gap between them, inside neither trip's own span, but
		// within the block's combined 0-3h span.
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 0, hour),
			tripSpanRow("block-1", "trip-b", 2*hour, 3*hour),
		}
		anchors := selectBlockAnchors(spans, hour+10*int64(time.Minute), hour+20*int64(time.Minute))
		require.Len(t, anchors, 1)
		assert.Equal(t, blockAnchor{blockID: "block-1", tripID: "trip-a"}, anchors[0],
			"the anchor must be the trip that already started, not the one still ahead")
	})

	t.Run("a block entirely before the window is dropped", func(t *testing.T) {
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 0, hour),
		}
		assert.Empty(t, selectBlockAnchors(spans, 5*hour, 6*hour))
	})

	t.Run("a block entirely after the window is dropped", func(t *testing.T) {
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 5*hour, 6*hour),
		}
		assert.Empty(t, selectBlockAnchors(spans, 0, hour))
	})

	t.Run("a single-trip block anchors on that trip", func(t *testing.T) {
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 0, hour),
		}
		anchors := selectBlockAnchors(spans, 0, hour)
		require.Len(t, anchors, 1)
		assert.Equal(t, "trip-a", anchors[0].tripID)
	})

	t.Run("the anchor is the latest trip that has already started", func(t *testing.T) {
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 0, hour),
			tripSpanRow("block-1", "trip-b", hour, 2*hour),
			tripSpanRow("block-1", "trip-c", 3*hour, 4*hour),
		}
		// windowEnd falls after trip-b has started but before trip-c has.
		anchors := selectBlockAnchors(spans, hour+30*int64(time.Minute), hour+40*int64(time.Minute))
		require.Len(t, anchors, 1)
		assert.Equal(t, "trip-b", anchors[0].tripID)
	})

	t.Run("trips tied on start time anchor on the later trip id", func(t *testing.T) {
		// Two trips of one block starting at the same time is ordinary on a feed
		// that reuses a block_id across a day. GetTripSpansForBlocks breaks the
		// tie on trip id, so trip-b is the last row and wins; with no tiebreak
		// either row could be last, and the anchor picks the shift that
		// computeScheduledBlockSnapshot loads.
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", hour, 2*hour),
			tripSpanRow("block-1", "trip-b", hour, 3*hour),
		}
		anchors := selectBlockAnchors(spans, hour+30*int64(time.Minute), hour+40*int64(time.Minute))
		require.Len(t, anchors, 1)
		assert.Equal(t, "trip-b", anchors[0].tripID,
			"the anchor must follow the trip id order the query sorts by, not the order the rows happen to arrive in")
	})

	t.Run("multiple blocks are grouped independently", func(t *testing.T) {
		spans := []gtfsdb.GetTripSpansForBlocksRow{
			tripSpanRow("block-1", "trip-a", 0, hour),
			tripSpanRow("block-2", "trip-b", 0, hour),
		}
		anchors := selectBlockAnchors(spans, 0, hour)
		require.Len(t, anchors, 2)
	})
}

// TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter verifies that the
// time parameter selects which trips are in service, not just how their status
// is calculated.
func TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(tripsForLocationServiceDayClock))
	defer api.Shutdown()

	middayURL := tripsForLocationURL(2.0, 3.0, "time=2025-06-11_12-00-00")
	deadOfNightURL := tripsForLocationURL(2.0, 3.0, "time=2025-06-11_03-00-00")

	middayResp, midday := callAPIHandler[TripsForLocationResponse](t, api, middayURL)
	nightResp, night := callAPIHandler[TripsForLocationResponse](t, api, deadOfNightURL)

	require.Equal(t, http.StatusOK, middayResp.StatusCode)
	require.Equal(t, http.StatusOK, nightResp.StatusCode)

	require.NotEmpty(t, midday.Data.List, "midday should have trips in service")
	assert.Less(t, len(night.Data.List), len(midday.Data.List),
		"fewer trips run at 3am than at midday, so time must drive selection")
}

// TestTripsForLocationHandler_ResolvesCandidatesPerAgencyZone verifies that
// candidate selection resolves each agency's own time zone rather than only
// the first configured agency's. It injects a second agency in a zone far
// from RABA's own America/Los_Angeles, with a trip scheduled for the last ten
// minutes of that agency's previous service day. At the chosen instant,
// RABA's own zone reads mid-morning (nowhere near a service-day boundary),
// while the injected agency's zone has just passed midnight — so the trip is
// only discoverable by resolving candidates in its own zone.
func TestTripsForLocationHandler_ResolvesCandidatesPerAgencyZone(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()
	db := api.GtfsManager.GtfsDB.DB

	// Pacific/Auckland does not observe DST in June (Southern winter), so it
	// is a fixed UTC+12 here: 2025-06-11 12:05 UTC is 2025-06-11 05:05 in Los
	// Angeles (PDT, UTC-7) and 2025-06-12 00:05 in Auckland.
	currentTime := time.Date(2025, 6, 11, 12, 5, 0, 0, time.UTC)

	// Reuse a real trip's shape+stop pairing, same technique as
	// seedShapedAndShapelessTrips: an arbitrary shape/stop pairing can project
	// outside the search box even though both individually sit inside it.
	var stopID string
	var shapeID sql.NullString
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT st.stop_id, t.shape_id FROM trips t JOIN stop_times st ON st.trip_id = t.id
		 WHERE t.shape_id IS NOT NULL LIMIT 1`).Scan(&stopID, &shapeID))
	require.True(t, shapeID.Valid, "the fixture must have at least one shaped trip")

	const (
		nzAgencyID  = "test-nz-agency"
		nzRouteID   = "test-nz-route"
		nzServiceID = "test-nz-daily-service"
		nzTripID    = "test-nz-midnight-trip"
	)
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id = ?`, nzTripID)
		_, _ = db.ExecContext(ctx, `DELETE FROM trips WHERE id = ?`, nzTripID)
		_, _ = db.ExecContext(ctx, `DELETE FROM routes WHERE id = ?`, nzRouteID)
		_, _ = db.ExecContext(ctx, `DELETE FROM calendar WHERE id = ?`, nzServiceID)
		_, _ = db.ExecContext(ctx, `DELETE FROM agencies WHERE id = ?`, nzAgencyID)
	})

	_, err := db.ExecContext(ctx,
		`INSERT INTO agencies (id, name, url, timezone) VALUES (?, 'NZ Test Agency', 'http://example.com', 'Pacific/Auckland')`,
		nzAgencyID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO routes (id, agency_id, short_name, type) VALUES (?, ?, 'NZ', 3)`,
		nzRouteID, nzAgencyID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO calendar (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		 VALUES (?, 1, 1, 1, 1, 1, 1, 1, '20200101', '20991231')`,
		nzServiceID)
	require.NoError(t, err)

	// 24:00:00-24:10:00 on the previous Auckland service day: the last ten
	// minutes before the calendar rolls over, expressed as nanoseconds since
	// that day's midnight (the storage convention CLAUDE.md documents).
	minArrival := int64(24 * time.Hour)
	maxDeparture := int64(24*time.Hour + 10*time.Minute)
	_, err = db.ExecContext(ctx,
		`INSERT INTO trips (id, route_id, service_id, shape_id, min_arrival_time, max_departure_time)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		nzTripID, nzRouteID, nzServiceID, shapeID, minArrival, maxDeparture)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence)
		 VALUES (?, ?, ?, ?, 0)`,
		nzTripID, minArrival, maxDeparture, stopID)
	require.NoError(t, err)

	url := tripsForLocationURL(2.0, 3.0, fmt.Sprintf("time=%d", currentTime.UnixMilli()))
	resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantTripID := utils.FormCombinedID(nzAgencyID, nzTripID)
	found := false
	for _, entry := range model.Data.List {
		if entry.TripId == wantTripID {
			found = true
			break
		}
	}
	assert.True(t, found,
		"a trip near midnight in its own agency's zone must be discovered even though another agency's zone reads mid-morning")
}

// A trip with no shape is placed on the straight line between the stops it
// is scheduled between, by time, as Java's ScheduledBlockLocationServiceImpl
// does, so trips-for-location finds it without a vehicle.
func TestTripsForLocation_PlacesShapelessScheduledTrips(t *testing.T) {
	now := time.Date(2025, 1, 1, 10, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "agency-prefix.zip", agencyPrefixFiles())

	_, model := serveApiAndRetrieveEndpoint(t, api,
		"/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.414&latSpan=0.05&lonSpan=0.05&includeStatus=true")
	require.Equal(t, http.StatusOK, model.Code)

	var found map[string]any
	for _, entry := range model.Data.(map[string]any)["list"].([]any) {
		if entry.(map[string]any)["tripId"] == "other_other-trip" {
			found = entry.(map[string]any)
		}
	}
	require.NotNil(t, found, "the shapeless trip running at 10:10 is listed")

	// A third of the way from stop-1 (37.7749,-122.4194) to stop-2 (37.7849,-122.4094).
	position := found["status"].(map[string]any)["position"].(map[string]any)
	assert.InDelta(t, 37.7749+0.01/3, position["lat"], 1e-6)
	assert.InDelta(t, -122.4194+0.01/3, position["lon"], 1e-6)
}

func TestTripsForLocationHandler_LiveVehicleInBoundsWithStopsOutside(t *testing.T) {
	now := time.Date(2025, 6, 12, 10, 15, 0, 0, time.UTC)
	const (
		agencyID = "between-agency"
		routeID  = "between-route"
		tripID   = "between-trip"
	)

	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			agencyID + ",Between Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			routeID + "," + agencyID + ",BR,Between Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"between-svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"stop-south,South Stop,37.7000,-122.4000\n" +
			"stop-north,North Stop,37.9000,-122.4000\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			routeID + ",between-svc," + tripID + ",Northbound,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripID + ",10:00:00,10:00:00,stop-south,1\n" +
			tripID + ",10:30:00,10:30:00,stop-north,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "live-between-stops.zip", files)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// Search box centered between stop-south (37.70) and stop-north (37.90):
	// latitudes 37.775..37.825 contain neither stop.
	const queryURL = "/api/where/trips-for-location.json?key=TEST&lat=37.8000&lon=-122.4000&latSpan=0.05&lonSpan=0.05&includeStatus=true&includeSchedule=true"
	wantTripID := utils.FormCombinedID(agencyID, tripID)

	t.Run("includes trip when live GPS position is inside box", func(t *testing.T) {
		api.GtfsManager.MockResetRealTimeData()
		lat := float32(37.8000)
		lon := float32(-122.4000)
		api.GtfsManager.MockAddVehicleWithOptions("veh-inside", tripID, routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})

		resp, model := callAPIHandler[TripsForLocationResponse](t, api, queryURL)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, model.Data.List, 1)

		entry := model.Data.List[0]
		assert.Equal(t, wantTripID, entry.TripId)
		require.NotNil(t, entry.Status)
		assert.False(t, entry.Status.Predicted, "a position without a trip update does not predict (#1915)")
		assert.InDelta(t, 37.8000, entry.Status.Position.Lat, 1e-5)
		assert.InDelta(t, -122.4000, entry.Status.Position.Lon, 1e-5)
		assert.NotEmpty(t, model.Data.References.Trips)
		assert.NotEmpty(t, model.Data.References.Routes)
		assert.NotEmpty(t, model.Data.References.Stops)
	})

	t.Run("omits trip when live GPS position moves outside box", func(t *testing.T) {
		api.GtfsManager.MockResetRealTimeData()
		lat := float32(37.7200)
		lon := float32(-122.4000)
		api.GtfsManager.MockAddVehicleWithOptions("veh-outside", tripID, routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})

		resp, model := callAPIHandler[TripsForLocationResponse](t, api, queryURL)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, model.Data.List)
	})

	t.Run("omits trip when live vehicle has no position and stops are outside box", func(t *testing.T) {
		api.GtfsManager.MockResetRealTimeData()
		api.GtfsManager.MockAddVehicleWithOptions("veh-nopos", tripID, routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &now,
			})

		resp, model := callAPIHandler[TripsForLocationResponse](t, api, queryURL)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, model.Data.List)
	})

	t.Run("deduplicates trip when multiple live vehicles in box report same trip", func(t *testing.T) {
		api.GtfsManager.MockResetRealTimeData()
		lat := float32(37.8000)
		lon := float32(-122.4000)
		api.GtfsManager.MockAddVehicleWithOptions("veh-dup-1", tripID, routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})
		api.GtfsManager.MockAddVehicleWithOptions("veh-dup-2", tripID, routeID,
			internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})

		resp, model := callAPIHandler[TripsForLocationResponse](t, api, queryURL)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, model.Data.List, 1)
		assert.Equal(t, wantTripID, model.Data.List[0].TripId)
	})
}

// singleTripTripsForLocationFiles is a UTC feed with one trip, tfl-trip,
// running 10:00–10:20 along a straight shape whose scheduled midpoint at
// 10:10 is (37.78, -122.41).
func singleTripTripsForLocationFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"tfl-agency,TFL Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"tfl-route,tfl-agency,1,TFL Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"tfl-svc,1,1,1,1,1,1,1,20250101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"tfl-s1,Stop 1,37.7700,-122.4200\n" +
			"tfl-s2,Stop 2,37.7900,-122.4000\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"tfl-shape,37.7700,-122.4200,1\n" +
			"tfl-shape,37.7900,-122.4000,2\n",
		"trips.txt": "route_id,service_id,trip_id,block_id,shape_id\n" +
			"tfl-route,tfl-svc,tfl-trip,tfl-block,tfl-shape\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"tfl-trip,10:00:00,10:00:00,tfl-s1,1\n" +
			"tfl-trip,10:20:00,10:20:00,tfl-s2,2\n",
	}
}

func TestTripsForLocationHandler_BlocklessTripDuringDwell(t *testing.T) {
	files := singleTripTripsForLocationFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,shape_id\n" +
		"tfl-route,tfl-svc,tfl-trip,tfl-shape\n"
	files["stops.txt"] += "tfl-mid,Middle,37.7750,-122.4150\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"tfl-trip,10:00:00,10:00:00,tfl-s1,1\n" +
		"tfl-trip,10:08:00,10:12:00,tfl-mid,2\n" +
		"tfl-trip,10:20:00,10:20:00,tfl-s2,3\n"

	now := time.Date(2025, 6, 12, 10, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "blockless-dwell.zip", files)
	const url = "/api/where/trips-for-location.json?key=TEST&latSpan=0.002&lonSpan=0.002"

	t.Run("middle stop", func(t *testing.T) {
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url+"&lat=37.775&lon=-122.415")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, model.Data.List, 1)
		assert.Equal(t, "tfl-agency_tfl-trip", model.Data.List[0].TripId)
	})
	t.Run("terminus", func(t *testing.T) {
		resp, model := callAPIHandler[TripsForLocationResponse](t, api, url+"&lat=37.79&lon=-122.40")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, model.Data.List)
	})
}

// TestTripsForLocationHandler_IgnoresStaleVehiclePositions verifies that a
// vehicle whose fix is stale relative to the request time neither places its
// trip in the box nor keeps the scheduled pass from placing it.
func TestTripsForLocationHandler_IgnoresStaleVehiclePositions(t *testing.T) {
	at := func(hour, minute int) time.Time {
		return time.Date(2025, 6, 12, hour, minute, 0, 0, time.UTC)
	}
	insideLat, insideLon := float32(37.7800), float32(-122.4100)
	outsideLat, outsideLon := float32(37.9000), float32(-122.5000)

	tests := []struct {
		name          string
		serverTime    time.Time
		vehicleTime   time.Time
		vehicleLat    float32
		vehicleLon    float32
		timeParam     string
		wantTrips     int
		wantPredicted bool
	}{
		{
			// A position without a trip update does not predict (#1915).
			name:          "fresh fix inside box",
			serverTime:    at(10, 10),
			vehicleTime:   at(10, 10),
			vehicleLat:    insideLat,
			vehicleLon:    insideLon,
			wantTrips:     1,
			wantPredicted: false,
		},
		{
			name:        "time parameter after trip ended",
			serverTime:  at(10, 10),
			vehicleTime: at(10, 10),
			vehicleLat:  insideLat,
			vehicleLon:  insideLon,
			timeParam:   "time=2025-06-12_16-00-00",
			wantTrips:   0,
		},
		{
			name:          "stale fix outside box falls back to schedule",
			serverTime:    at(10, 10),
			vehicleTime:   at(9, 40),
			vehicleLat:    outsideLat,
			vehicleLon:    outsideLon,
			wantTrips:     1,
			wantPredicted: false,
		},
		{
			name:        "stale fix inside box after trip ended",
			serverTime:  at(10, 35),
			vehicleTime: at(10, 10),
			vehicleLat:  insideLat,
			vehicleLon:  insideLon,
			wantTrips:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.serverTime),
				"trips-for-location-single-trip.zip", singleTripTripsForLocationFiles())
			api.GtfsManager.MockAddVehicleWithOptions("veh-1", "tfl-trip", "tfl-route",
				internalgtfs.MockVehicleOptions{
					Timestamp: &tt.vehicleTime,
					Position:  &gtfs.Position{Latitude: &tt.vehicleLat, Longitude: &tt.vehicleLon},
				})
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			url := "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41" +
				"&latSpan=0.05&lonSpan=0.05&includeStatus=true"
			if tt.timeParam != "" {
				url += "&" + tt.timeParam
			}
			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, model.Data.List, tt.wantTrips)
			if tt.wantTrips == 0 {
				return
			}

			entry := model.Data.List[0]
			assert.Equal(t, "tfl-agency_tfl-trip", entry.TripId)
			require.NotNil(t, entry.Status)
			assert.Equal(t, tt.wantPredicted, entry.Status.Predicted)
		})
	}
}

func TestIssue2494_BlockNeighborsAfterMidnight(t *testing.T) {
	files := singleTripTripsForLocationFiles()
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		"sat-svc,0,0,0,0,0,1,0,20250101,20991231\n" +
		"sun-svc,0,0,0,0,0,0,1,20250101,20991231\n"
	files["trips.txt"] = "route_id,service_id,trip_id,block_id,shape_id\n" +
		"tfl-route,sat-svc,trip-a,tfl-block,tfl-shape\n" +
		"tfl-route,sat-svc,trip-b,tfl-block,tfl-shape\n" +
		"tfl-route,sat-svc,trip-c,tfl-block,tfl-shape\n" +
		"tfl-route,sun-svc,trip-sun,tfl-block,tfl-shape\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"trip-a,22:30:00,22:30:00,tfl-s1,1\n" +
		"trip-a,23:15:00,23:15:00,tfl-s2,2\n" +
		"trip-b,23:30:00,23:30:00,tfl-s1,1\n" +
		"trip-b,24:45:00,24:45:00,tfl-s2,2\n" +
		"trip-c,24:50:00,24:50:00,tfl-s1,1\n" +
		"trip-c,25:30:00,25:30:00,tfl-s2,2\n" +
		"trip-sun,12:00:00,12:00:00,tfl-s1,1\n" +
		"trip-sun,12:20:00,12:20:00,tfl-s2,2\n"

	saturdayServiceDate := time.Date(2025, 6, 14, 0, 0, 0, 0, time.UTC).UnixMilli()

	tests := []struct {
		name      string
		queryTime time.Time
	}{
		{
			name:      "after midnight on Sunday",
			queryTime: time.UnixMilli(1749947400000).UTC(), // 2025-06-15T00:30:00Z
		},
		{
			name:      "before midnight on Saturday",
			queryTime: time.Date(2025, 6, 14, 23, 40, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tt.queryTime),
				"issue-2494-block-neighbors-after-midnight.zip", files)

			url := fmt.Sprintf(
				"/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05&includeSchedule=true&time=%d",
				tt.queryTime.UnixMilli(),
			)
			resp, model := callAPIHandler[TripsForLocationResponse](t, api, url)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			var found *models.TripsForLocationListEntry
			for i := range model.Data.List {
				if model.Data.List[i].TripId == "tfl-agency_trip-b" {
					found = &model.Data.List[i]
					break
				}
			}
			require.NotNil(t, found, "expected tfl-agency_trip-b in response")
			assert.Equal(t, saturdayServiceDate, found.ServiceDate)
			require.NotNil(t, found.Schedule)
			assert.Equal(t, "tfl-agency_trip-a", found.Schedule.PreviousTripId)
			assert.Equal(t, "tfl-agency_trip-c", found.Schedule.NextTripId)
		})
	}
}
