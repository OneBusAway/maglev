package restapi

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

// tripForVehicleURL builds the /trip-for-vehicle URL with key=TEST baked in.
// Extra query params are merged from optional url.Values arguments.
func tripForVehicleURL(vehicleID string, params ...url.Values) string {
	q := url.Values{"key": {"TEST"}}
	for _, p := range params {
		maps.Copy(q, p)
	}
	return "/api/where/trip-for-vehicle/" + vehicleID + ".json?" + q.Encode()
}

// addMockVehicle adds a mock vehicle pointing at the first static trip and returns
// the vehicle's combined ID.
func addMockVehicle(t *testing.T, api *RestAPI) string {
	t.Helper()
	trip := mustGetTrip(t, api)
	const mockVehicleID = "MOCK_VEHICLE_1"
	combinedRouteID := utils.FormCombinedID(testdata.Raba.ID, trip.RouteID)

	api.GtfsManager.MockAddAgency(testdata.Raba.ID, "unitrans")
	api.GtfsManager.MockAddRoute(combinedRouteID, testdata.Raba.ID, combinedRouteID)
	// Deliberately no MockAddTrip: the trip already exists in the fixture DB, and
	// MockAddTrip is an INSERT OR REPLACE that would wipe its block and shape IDs
	// in the package-shared test database for every test that runs afterwards.
	api.GtfsManager.MockAddVehicle(mockVehicleID, trip.ID, combinedRouteID)

	return utils.FormCombinedID(testdata.Raba.ID, mockVehicleID)
}

// setupTestApiWithMockVehicle builds an API with a mock vehicle pointing at the
// first static trip and returns the API plus the vehicle's combined ID.
func setupTestApiWithMockVehicle(t *testing.T) (api *RestAPI, vehicleCombinedID string) {
	t.Helper()
	api = createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	vehicleCombinedID = addMockVehicle(t, api)
	return api, vehicleCombinedID
}

func TestTripForVehicleHandler_UnattributedVehicleNotFound(t *testing.T) {
	api, combinedID := setupTestApiWithMockVehicle(t)
	agencyID, vehicleID, err := utils.ExtractAgencyIDAndCodeID(combinedID)
	require.NoError(t, err)
	vehicle, err := api.GtfsManager.GetVehicleByID(agencyID, vehicleID)
	require.NoError(t, err)

	// Replace the attributed fixture with the same vehicle without an agency.
	api.GtfsManager.MockResetRealTimeData()
	api.GtfsManager.MockSetAgencyVehicles("_test", "", []gtfs.Vehicle{*vehicle})
	_, err = api.GtfsManager.GetVehicleByID("", vehicleID)
	require.NoError(t, err, "the unattributed vehicle must exist")

	resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(combinedID))
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
}

func TestTripForVehicleHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-for-vehicle/invalid.json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestTripForVehicleHandlerEndToEnd(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(vehicleID))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.Equal(t, models.APIVersion, model.Version)
	assert.NotZero(t, model.CurrentTime)

	entry := model.Data.Entry
	assert.NotEmpty(t, entry.TripID)

	// serviceDate defaults to today midnight in the agency timezone.
	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	now := time.UnixMilli(model.CurrentTime).In(loc)
	y, m, d := now.Date()
	expectedServiceDate := time.Date(y, m, d, 0, 0, 0, 0, loc)
	assert.Equal(t, expectedServiceDate.UnixMilli(), entry.ServiceDate.UnixMilli())

	if entry.Status != nil {
		assert.Contains(t, []string{"scheduled", "in_progress", "completed"}, entry.Status.Phase)
		assert.NotZero(t, entry.Status.ServiceDate)
	}

	refs := model.Data.References
	assert.NotEmpty(t, refs.Agencies)
	require.NotEmpty(t, refs.Routes)
	require.NotEmpty(t, refs.Trips)

	// Trip ref must have a non-empty id/routeId.
	trip := refs.Trips[0]
	assert.NotEmpty(t, trip.ID)
	assert.NotEmpty(t, trip.RouteID)

	// Agency ref must have a populated id; other fields are checked structurally
	// in the per-stop loop below.
	for _, a := range refs.Agencies {
		assert.NotEmpty(t, a.ID)
	}

	// Stop refs (when present) must have populated id/name/lat/lon.
	for _, stop := range refs.Stops {
		assert.NotEmpty(t, stop.ID)
		assert.NotEmpty(t, stop.Name)
		assert.NotZero(t, stop.Lat)
		assert.NotZero(t, stop.Lon)
	}
}

func TestTripForVehicleHandler_KeepsRequestedVehicleOnSharedTrip(t *testing.T) {
	now := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	t.Cleanup(api.Shutdown)
	trip := mustGetTrip(t, api)
	tripID := utils.FormCombinedID(testdata.Raba.ID, trip.ID)
	vehicles := []struct {
		id       string
		lat, lon float32
	}{
		{"shared-trip-v1", 40.58, -122.39},
		{"shared-trip-v2", 40.60, -122.37},
	}
	const feedA, feedZ = "shared-trip-a", "shared-trip-z"
	for _, order := range []struct {
		name  string
		feeds [2]string
	}{
		{"V1 in first feed", [2]string{feedA, feedZ}},
		{"V2 in first feed", [2]string{feedZ, feedA}},
	} {
		t.Run(order.name, func(t *testing.T) {
			for i, v := range vehicles {
				feed := order.feeds[i]
				api.GtfsManager.MockSetAgencyVehicles(feed, testdata.Raba.ID, []gtfs.Vehicle{{
					ID:        &gtfs.VehicleID{ID: v.id},
					Trip:      &gtfs.Trip{ID: gtfs.TripID{ID: trip.ID, RouteID: trip.RouteID}},
					Timestamp: &now,
					Position:  &gtfs.Position{Latitude: &v.lat, Longitude: &v.lon},
				}})
				t.Cleanup(func() { api.GtfsManager.MockSetAgencyVehicles(feed, testdata.Raba.ID, nil) })
			}

			for _, v := range vehicles {
				t.Run(v.id, func(t *testing.T) {
					vehicleID := utils.FormCombinedID(testdata.Raba.ID, v.id)
					endpoint := tripForVehicleURL(vehicleID, url.Values{"includeStatus": {"true"}})
					resp, model := callAPIHandler[TripDetailsResponse](t, api, endpoint)

					require.Equal(t, http.StatusOK, resp.StatusCode)
					assert.Equal(t, tripID, model.Data.Entry.TripID)
					status := model.Data.Entry.Status
					require.NotNil(t, status)
					assert.Equal(t, vehicleID, status.VehicleID)
					require.NotNil(t, status.LastKnownLocation)
					assert.InDelta(t, float64(v.lat), status.LastKnownLocation.Lat, 0.00001)
					assert.InDelta(t, float64(v.lon), status.LastKnownLocation.Lon, 0.00001)
				})
			}
		})
	}
}

// TestTripForVehicleWithFrequency verifies the TripDetails entry carries the
// trip's frequency data when the vehicle's trip is frequency-based, and that a
// non-frequency trip keeps the frequency field absent.
func TestTripForVehicleWithFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const mockVehicleID = "FREQ_VEHICLE_1"
	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)

	api.GtfsManager.MockAddAgency(freqAgencyID, "frequency-agency")
	api.GtfsManager.MockAddRoute(combinedRouteID, freqAgencyID, combinedRouteID)
	api.GtfsManager.MockAddTrip(freqTripID, freqAgencyID, combinedRouteID)
	producedAt := frequencyFixtureClock
	api.GtfsManager.MockAddVehicleWithOptions(mockVehicleID, freqTripID, combinedRouteID, internalgtfs.MockVehicleOptions{Timestamp: &producedAt})

	vehicleID := utils.FormCombinedID(freqAgencyID, mockVehicleID)
	resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(vehicleID))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	entry := model.Data.Entry
	require.NotNil(t, entry.Frequency, "frequency should be populated for a frequency-based trip")
	assert.Equal(t, 0, entry.Frequency.ExactTimes)
	assert.Equal(t, 600*time.Second, entry.Frequency.Headway.Duration)
	// Clock at 2025-06-12 08:00 UTC → default serviceDate is 2025-06-12;
	// the fixture window spans 06:00–09:00 UTC. Compare instants (millis):
	// ModelTime round-trips through JSON in time.Local.
	assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.StartTime.UnixMilli())
	assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.EndTime.UnixMilli())
}

// TestTripForVehicle_MultiWindowFrequency verifies that a trip with multiple
// frequencies.txt windows selects the active window at currentTime across
// entry.Frequency, entry.Status.Frequency, and entry.Schedule.Frequency.
func TestTripForVehicle_MultiWindowFrequency(t *testing.T) {
	files := frequencyFixtureFiles()
	files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" +
		freqTripID + ",06:00:00,09:00:00,600,0\n" +
		freqTripID + ",09:00:00,12:00:00,900,0\n"

	secondWindowTime := time.Date(2025, 6, 12, 10, 0, 0, 0, time.UTC)
	wantStart := time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli()
	wantEnd := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC).UnixMilli()
	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)
	const mockVehicleID = "FREQ_MULTI_WINDOW_VEHICLE"
	vehicleID := utils.FormCombinedID(freqAgencyID, mockVehicleID)

	tests := []struct {
		name      string
		clockTime time.Time
		queryTime *time.Time
	}{
		{
			name:      "time omitted uses clock in second window",
			clockTime: secondWindowTime,
		},
		{
			name:      "explicit time selects second window",
			clockTime: frequencyFixtureClock,
			queryTime: &secondWindowTime,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tc.clockTime), "multi-window-freq-vehicle.zip", files)
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			api.GtfsManager.MockAddAgency(freqAgencyID, "frequency-agency")
			api.GtfsManager.MockAddRoute(combinedRouteID, freqAgencyID, combinedRouteID)
			api.GtfsManager.MockAddTrip(freqTripID, freqAgencyID, combinedRouteID)
			api.GtfsManager.MockAddVehicleWithOptions(mockVehicleID, freqTripID, combinedRouteID, internalgtfs.MockVehicleOptions{Timestamp: &tc.clockTime})

			params := url.Values{"includeSchedule": {"true"}}
			if tc.queryTime != nil {
				params.Set("time", fmt.Sprintf("%d", tc.queryTime.UnixMilli()))
			}

			resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(vehicleID, params))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, http.StatusOK, model.Code)

			entry := model.Data.Entry
			require.NotNil(t, entry.Frequency, "entry.Frequency should be populated")
			assert.Equal(t, 900*time.Second, entry.Frequency.Headway.Duration)
			assert.Equal(t, wantStart, entry.Frequency.StartTime.UnixMilli())
			assert.Equal(t, wantEnd, entry.Frequency.EndTime.UnixMilli())

			require.NotNil(t, entry.Status, "entry.Status should be populated")
			require.NotNil(t, entry.Status.Frequency, "entry.Status.Frequency should be populated")
			assert.Equal(t, 900*time.Second, entry.Status.Frequency.Headway.Duration)
			assert.Equal(t, wantStart, entry.Status.Frequency.StartTime.UnixMilli())
			assert.Equal(t, wantEnd, entry.Status.Frequency.EndTime.UnixMilli())

			require.NotNil(t, entry.Schedule, "entry.Schedule should be populated")
			require.NotNil(t, entry.Schedule.Frequency, "entry.Schedule.Frequency should be populated")
			assert.Equal(t, 900*time.Second, entry.Schedule.Frequency.Headway.Duration)
			assert.Equal(t, wantStart, entry.Schedule.Frequency.StartTime.UnixMilli())
			assert.Equal(t, wantEnd, entry.Schedule.Frequency.EndTime.UnixMilli())
		})
	}
}

// TestTripForVehicle_NonFrequencyTripNoFrequency verifies a vehicle whose trip
// has no frequency entry still yields a nil frequency field (no regression).
func TestTripForVehicle_NonFrequencyTripNoFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const mockVehicleID = "FREQ_VEHICLE_2"
	combinedRouteID := utils.FormCombinedID(freqAgencyID, freqRouteID)

	api.GtfsManager.MockAddAgency(freqAgencyID, "frequency-agency")
	api.GtfsManager.MockAddRoute(combinedRouteID, freqAgencyID, combinedRouteID)
	api.GtfsManager.MockAddTrip(freqNormalTripD, freqAgencyID, combinedRouteID)
	api.GtfsManager.MockAddVehicle(mockVehicleID, freqNormalTripD, combinedRouteID)

	vehicleID := utils.FormCombinedID(freqAgencyID, mockVehicleID)
	resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(vehicleID))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	assert.Nil(t, model.Data.Entry.Frequency, "non-frequency trips must not carry frequency data")
}

// TestTripForVehicleHandler_NotFoundCases verifies that 404 is returned for
// vehicle IDs that resolve to no live trip — unknown vehicle, idle vehicle
// (Trip.ID == ""), vehicle referencing a non-existent trip, and a vehicle
// scoped under an unknown agency.
func TestTripForVehicleHandler_NotFoundCases(t *testing.T) {
	api, _ := setupTestApiWithMockVehicle(t)

	// Add an idle vehicle (vehicle with empty trip ID) and a ghost-trip vehicle.
	const (
		idleVehicleID  = "IDLE_VEHICLE"
		ghostVehicleID = "GHOST_TRIP_VEHICLE"
	)
	api.GtfsManager.MockAddVehicle(idleVehicleID, "", "")
	api.GtfsManager.MockAddVehicle(ghostVehicleID, "TRIP_THAT_DOES_NOT_EXIST", "some_route")

	tests := []struct {
		name      string
		vehicleID string
	}{
		{"Unknown vehicle ID", utils.FormCombinedID(testdata.Raba.ID, "invalid")},
		{"Vehicle with empty trip", utils.FormCombinedID(testdata.Raba.ID, idleVehicleID)},
		{"Vehicle referencing non-existent trip", utils.FormCombinedID(testdata.Raba.ID, ghostVehicleID)},
		{"Unknown agency with known vehicle", utils.FormCombinedID("UNKNOWN", "MOCK_VEHICLE_1")},
		{"Unknown agency with underscore in ID", utils.FormCombinedID("INVALID_AGENCY", "MOCK_VEHICLE_1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(tt.vehicleID))

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			assert.Equal(t, http.StatusNotFound, model.Code)
		})
	}
}

// TestTripForVehicleHandler_AttributedAgency checks that, like Java, a vehicle
// is found only under the agency it was attributed to at ingestion: another
// agency's prefix gives 404 even when that agency exists.
func TestTripForVehicleHandler_AttributedAgency(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const (
		otherAgencyID = "OTHER"
		vehicleID     = "ATTRIBUTED_VEHICLE"
	)
	api.GtfsManager.MockAddAgency(otherAgencyID, "Other Agency")
	t.Cleanup(func() {
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(context.Background(), `DELETE FROM agencies WHERE id = ?`, otherAgencyID)
	})

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: vehicleID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: trip.ID, RouteID: trip.RouteID}},
	}})

	tests := []struct {
		name       string
		agencyID   string
		wantStatus int
	}{
		{"the vehicle's own agency", testdata.Raba.ID, http.StatusOK},
		{"another existing agency", otherAgencyID, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[TripDetailsResponse](t, api,
				tripForVehicleURL(utils.FormCombinedID(tt.agencyID, vehicleID)))

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			assert.Equal(t, tt.wantStatus, model.Code)
		})
	}
}

// TestTripForVehicleHandler_IncludeToggles exercises the includeTrip,
// includeSchedule, and includeStatus query params.
func TestTripForVehicleHandler_IncludeToggles(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	t.Run("includeStatus=false omits status", func(t *testing.T) {
		_, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{"includeStatus": {"false"}}))

		assert.Nil(t, model.Data.Entry.Status, "status should be omitted when includeStatus=false")
	})

	t.Run("includeSchedule=true keeps response well-formed", func(t *testing.T) {
		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{"includeSchedule": {"true"}}))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.NotEmpty(t, model.Data.Entry.TripID)

		schedule := model.Data.Entry.Schedule
		require.NotNil(t, schedule, "schedule should be present when includeSchedule=true")
		require.NotEmpty(t, schedule.StopTimes, "the fixture trip should have stop times")

		referencedStops := make(map[string]struct{}, len(model.Data.References.Stops))
		for _, stop := range model.Data.References.Stops {
			referencedStops[stop.ID] = struct{}{}
		}
		for _, stopTime := range schedule.StopTimes {
			assert.Contains(t, referencedStops, stopTime.StopID,
				"every schedule stop must be dereferenceable in references.stops")
		}
	})

	t.Run("includeReferences=false empties the references block", func(t *testing.T) {
		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{"includeReferences": {"false"}}))

		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, model.Data.Entry.TripID, "the entry must still be populated")

		// Every collection must serialize as [] rather than null: the block stays
		// present and merely empty, so a nil slice here would be a wire-format
		// regression rather than a reference the handler chose not to populate.
		refs := model.Data.References
		emptyCollections := map[string]any{
			"agencies":   refs.Agencies,
			"routes":     refs.Routes,
			"trips":      refs.Trips,
			"stops":      refs.Stops,
			"situations": refs.Situations,
			"stopTimes":  refs.StopTimes,
		}
		for name, collection := range emptyCollections {
			assert.NotNil(t, collection, "%s must be present when includeReferences=false", name)
			assert.Empty(t, collection, "%s must be empty when includeReferences=false", name)
		}
	})

	t.Run("all-false strips schedule/status/trip refs", func(t *testing.T) {
		resp, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{
				"includeTrip":     {"false"},
				"includeSchedule": {"false"},
				"includeStatus":   {"false"},
			}))
		require.Equal(t, http.StatusOK, resp.StatusCode)

		entry := model.Data.Entry
		assert.NotEmpty(t, entry.TripID)
		assert.NotZero(t, entry.ServiceDate.UnixMilli())
		assert.Nil(t, entry.Schedule)
		assert.Nil(t, entry.Status)
		assert.Empty(t, model.Data.References.Trips)
		// The active trip's route rides along with the trip reference, so it is
		// absent for the same reason: no status block, and includeTrip=false.
		assert.Empty(t, model.Data.References.Routes)
		assert.NotEmpty(t, model.Data.References.Agencies)
	})
}

// insertStubTrip adds a bare trip row for tests that need a trip the fixture does
// not have. Foreign keys are disabled for the insert so the trip may point at a
// route or service that does not exist. SQLite tracks the setting per connection
// and only the connection that applied the schema has it on, so the pragma and the
// insert have to share one pinned connection — which is also why MockAddTrip,
// issuing both on the pool, fails or succeeds depending on the connection it draws.
func insertStubTrip(t *testing.T, api *RestAPI, tripID, routeID string) {
	t.Helper()
	ctx := context.Background()

	conn, err := api.GtfsManager.GtfsDB.DB.Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()

	var foreignKeysWereOn bool
	require.NoError(t, conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeysWereOn))

	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)
	defer func() {
		if foreignKeysWereOn {
			_, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
			require.NoError(t, err)
		}
	}()

	_, err = conn.ExecContext(ctx,
		`INSERT INTO trips (id, route_id, service_id) VALUES (?, ?, '')`, tripID, routeID)
	require.NoError(t, err)
}

// TestTripForVehicleHandler_MissingRoute verifies that a trip pointing at a
// route which is not in the database is still served: the response is a 200
// carrying the trip, with only the unresolvable route reference absent.
func TestTripForVehicleHandler_MissingRoute(t *testing.T) {
	api, _ := setupTestApiWithMockVehicle(t)

	const (
		orphanTripID    = "TRIP_WITH_MISSING_ROUTE"
		orphanVehicleID = "ORPHAN_ROUTE_VEHICLE"
		missingRouteID  = "ROUTE_THAT_DOES_NOT_EXIST"
	)

	insertStubTrip(t, api, orphanTripID, missingRouteID)
	// Keep the vehicle attributed even though its route cannot be resolved.
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: orphanVehicleID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: orphanTripID, RouteID: missingRouteID}},
	}})

	// The trip row lands in the package-shared fixture database, so take it back
	// out rather than leaving a routeless trip behind for later tests.
	t.Cleanup(func() {
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(context.Background(),
			`DELETE FROM trips WHERE id = ?`, orphanTripID)
	})

	// includeTrip=true so the route lookup is reached even though the orphaned
	// trip has no real-time status to build.
	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		tripForVehicleURL(utils.FormCombinedID(testdata.Raba.ID, orphanVehicleID),
			url.Values{"includeTrip": {"true"}}))

	require.Equal(t, http.StatusOK, resp.StatusCode,
		"a dangling route reference must not fail the request")
	assert.Equal(t, http.StatusOK, model.Code)

	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, orphanTripID), model.Data.Entry.TripID,
		"the trip the vehicle is running is still served")
	assert.NotEmpty(t, model.Data.References.Trips,
		"the trip reference survives even though its route cannot be resolved")
	assert.Empty(t, model.Data.References.Routes,
		"the unresolvable route is simply absent from references")
}

// TestTripForVehicleHandler_RouteFromAnotherAgency covers a vehicle running a
// trip whose route belongs to a different agency: the route reference must keep
// its own agency prefix, or the trip's routeId points at a route the client
// cannot resolve.
func TestTripForVehicleHandler_RouteFromAnotherAgency(t *testing.T) {
	api, _ := setupTestApiWithMockVehicle(t)

	const (
		otherAgencyID    = "OTHERAGENCY"
		otherRouteID     = "OTHERROUTE"
		crossAgencyTrip  = "TRIP_ON_OTHER_AGENCY_ROUTE"
		crossAgencyVehID = "CROSS_AGENCY_VEHICLE"
	)

	api.GtfsManager.MockAddAgency(otherAgencyID, "Other Agency")
	api.GtfsManager.MockAddRoute(otherRouteID, otherAgencyID, "Cross-agency route")
	insertStubTrip(t, api, crossAgencyTrip, otherRouteID)
	// Explicitly model a vehicle namespace distinct from its route's agency;
	// do not rely on an unattributed record matching an arbitrary prefix.
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: crossAgencyVehID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: crossAgencyTrip, RouteID: otherRouteID}},
	}})

	// These rows land in the package-shared fixture database, so take them back
	// out rather than leaving them behind for later tests.
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `DELETE FROM trips WHERE id = ?`, crossAgencyTrip)
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `DELETE FROM routes WHERE id = ?`, otherRouteID)
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `DELETE FROM agencies WHERE id = ?`, otherAgencyID)
	})

	// includeTrip=true so the route lookup is reached even though the mock trip
	// has no real-time status to build.
	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		tripForVehicleURL(utils.FormCombinedID(testdata.Raba.ID, crossAgencyVehID),
			url.Values{"includeTrip": {"true"}}))

	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Len(t, model.Data.References.Trips, 1)
	require.Len(t, model.Data.References.Routes, 1)

	referencedAgencies := make([]string, 0, len(model.Data.References.Agencies))
	for _, agency := range model.Data.References.Agencies {
		referencedAgencies = append(referencedAgencies, agency.ID)
	}
	assert.Contains(t, referencedAgencies, testdata.Raba.ID, "the vehicle's own agency")
	assert.Contains(t, referencedAgencies, otherAgencyID,
		"the route's agency must be dereferenceable too, or references.routes[0].agencyId resolves to nothing")

	routeRef := model.Data.References.Routes[0]
	assert.Equal(t, otherAgencyID, routeRef.AgencyID,
		"the route reference carries the route's own agency, not the vehicle's")
	assert.Equal(t, utils.FormCombinedID(otherAgencyID, otherRouteID), routeRef.ID)
	assert.Equal(t, routeRef.ID, model.Data.References.Trips[0].RouteID,
		"the trip's routeId must resolve against references.routes")
}

// TestTripForVehicleHandler_TripReferences covers where the active trip's
// reference comes from: the status path adds it whenever the status block is
// present, and includeTrip only matters once includeStatus=false.
func TestTripForVehicleHandler_TripReferences(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	t.Run("includeTrip=false still yields trip refs via the status path", func(t *testing.T) {
		_, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{"includeTrip": {"false"}}))

		require.NotNil(t, model.Data.Entry.Status, "status is present by default")
		assert.NotEmpty(t, model.Data.References.Trips,
			"the active trip reaches references via the status path regardless of includeTrip")
		assert.NotEmpty(t, model.Data.References.Routes,
			"the active trip's route accompanies it in references")
	})

	t.Run("includeStatus=false with includeTrip=false omits trip refs", func(t *testing.T) {
		_, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{
				"includeStatus": {"false"},
				"includeTrip":   {"false"},
			}))

		assert.Empty(t, model.Data.References.Trips,
			"with no status block and includeTrip=false nothing adds the trip")
	})

	t.Run("includeTrip=true with includeStatus=false yields trip refs", func(t *testing.T) {
		_, model := callAPIHandler[TripDetailsResponse](t, api,
			tripForVehicleURL(vehicleID, url.Values{
				"includeStatus": {"false"},
				"includeTrip":   {"true"},
			}))

		assert.NotEmpty(t, model.Data.References.Trips,
			"includeTrip is what adds the trip when there is no status block")
	})
}

func TestTripForVehicleHandlerWithServiceDate(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	// Pin to a fixed future-but-bounded date so the test doesn't drift over the
	// years. The handler resolves serviceDate to midnight in the agency's
	// timezone, so we compute the expected midnight against testdata.Raba.Timezone.
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)
	agencyLoc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	sdInAgencyTz := serviceDate.In(agencyLoc)
	expectedMidnight := time.Date(sdInAgencyTz.Year(), sdInAgencyTz.Month(), sdInAgencyTz.Day(), 0, 0, 0, 0, agencyLoc)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		tripForVehicleURL(vehicleID, url.Values{"serviceDate": {fmt.Sprintf("%d", serviceDate.UnixMilli())}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, expectedMidnight.UnixMilli(), model.Data.Entry.ServiceDate.UnixMilli())
}

func TestTripForVehicleHandlerWithTimeParameter(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)
	// Fixed timestamp (Jan 1 2025 12:00 UTC), well inside RABA's calendar window.
	timeMs := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC).UnixMilli()

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		tripForVehicleURL(vehicleID, url.Values{"time": {fmt.Sprintf("%d", timeMs)}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.NotEmpty(t, model.Data.Entry.TripID)
}

func TestTripForVehicleHandlerWithMalformedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-for-vehicle/1110.json?key=TEST")

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestTripForVehicleHandlerWithInvalidParams(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	tests := []struct {
		name  string
		param url.Values
	}{
		{"invalid serviceDate", url.Values{"serviceDate": {"invalid"}}},
		{"invalid time", url.Values{"time": {"invalid"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, _ := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(vehicleID, tt.param))
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// TestTripForVehicleHandlerParamValidationPrecedesLookup verifies that format
// errors are caught before the vehicle lookup, so an unknown vehicle with invalid
// params returns a field error (400) instead of 404.
func TestTripForVehicleHandlerParamValidationPrecedesLookup(t *testing.T) {
	api := createTestApiForValidationTests(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	knownVehicleID := addMockVehicle(t, api)

	unknownVehicleID := utils.FormCombinedID(testdata.Raba.ID, "invalid")
	unknownAgencyVehicleID := utils.FormCombinedID("INVALID_AGENCY", "MOCK_VEHICLE_1")

	tests := []struct {
		name           string
		vehicleID      string
		query          string
		expectedStatus int
		expectFieldKey string
	}{
		{
			name:           "unknown agency with an invalid serviceDate",
			vehicleID:      unknownAgencyVehicleID,
			query:          "serviceDate=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "serviceDate",
		},
		{
			name:           "unknown agency with an invalid time",
			vehicleID:      unknownAgencyVehicleID,
			query:          "time=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "time",
		},
		{
			name:           "known vehicle with an invalid serviceDate",
			vehicleID:      knownVehicleID,
			query:          "serviceDate=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "serviceDate",
		},
		{
			name:           "unknown vehicle with a valid serviceDate",
			vehicleID:      unknownVehicleID,
			query:          "serviceDate=2025-06-12",
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "unknown agency with invalid includeStatus",
			vehicleID:      unknownAgencyVehicleID,
			query:          "includeStatus=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "includeStatus",
		},
		{
			name:           "unknown agency with invalid includeSchedule",
			vehicleID:      unknownAgencyVehicleID,
			query:          "includeSchedule=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "includeSchedule",
		},
		{
			name:           "unknown agency with invalid includeTrip",
			vehicleID:      unknownAgencyVehicleID,
			query:          "includeTrip=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "includeTrip",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := "/api/where/trip-for-vehicle/" + tt.vehicleID + ".json?key=TEST"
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

func TestParseTripForVehicleParams_Unit(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	t.Run("explicit params", func(t *testing.T) {
		// The millisecond remainder is deliberate: it is what a truncating
		// seconds-based conversion would drop.
		const timeMillis = 1609459200123
		req := httptest.NewRequest("GET",
			fmt.Sprintf("/?includeStatus=false&time=%d", timeMillis), nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{})

		assert.Nil(t, errs)
		assert.False(t, params.IncludeStatus)
		require.NotNil(t, params.Time)
		assert.Equal(t, int64(timeMillis), params.Time.UnixMilli())
	})

	t.Run("defaults for trip-for-vehicle", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)

		params, errs := api.parseTripParams(req, TripParamDefaults{})

		assert.Nil(t, errs)
		assert.False(t, params.IncludeTrip)
		assert.False(t, params.IncludeSchedule)
		assert.True(t, params.IncludeStatus)
	})

	t.Run("invalid params return field errors", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/?serviceDate=invalid&time=invalid", nil)

		_, errs := api.parseTripParams(req, TripParamDefaults{})

		require.NotNil(t, errs)
		assert.Contains(t, errs, "serviceDate")
		assert.Contains(t, errs, "time")
		assert.Equal(t, "must be a valid Unix timestamp in milliseconds or a date in yyyy-MM-dd format", errs["serviceDate"][0])
	})
}

// TestReferencedStopIDs_Unit covers the stop IDs collected for the references
// block: which entry fields contribute, that absent stops are skipped, and that
// an unparseable combined ID surfaces an error for the handler to report.
func TestReferencedStopIDs_Unit(t *testing.T) {
	combined := func(stopID string) string {
		return utils.FormCombinedID(testdata.Raba.ID, stopID)
	}

	tests := []struct {
		name     string
		status   *models.TripStatus
		schedule *models.Schedule
		want     []string
		wantErr  bool
	}{
		{
			name: "no status or schedule yields no stops",
			want: []string{},
		},
		{
			name:   "closest and next stops are collected",
			status: &models.TripStatus{ClosestStop: combined("1"), NextStop: combined("2")},
			want:   []string{"1", "2"},
		},
		{
			name:   "absent status stops are skipped",
			status: &models.TripStatus{ClosestStop: "", NextStop: combined("2")},
			want:   []string{"2"},
		},
		{
			name:   "schedule stops are collected alongside status stops",
			status: &models.TripStatus{ClosestStop: combined("1")},
			schedule: &models.Schedule{StopTimes: []models.StopTime{
				{StopID: combined("2")}, {StopID: combined("3")},
			}},
			want: []string{"1", "2", "3"},
		},
		{
			name: "absent schedule stop IDs are skipped",
			schedule: &models.Schedule{StopTimes: []models.StopTime{
				{StopID: ""}, {StopID: combined("2")},
			}},
			want: []string{"2"},
		},
		{
			name:    "malformed status stop ID returns an error",
			status:  &models.TripStatus{ClosestStop: "missing-separator"},
			wantErr: true,
		},
		{
			name: "malformed schedule stop ID returns an error",
			schedule: &models.Schedule{StopTimes: []models.StopTime{
				{StopID: "missing-separator"},
			}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := referencedStopIDs(tt.status, tt.schedule)

			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, got, "no stop IDs should be returned alongside an error")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTripForVehicleHandler_ScheduleTripsResolve(t *testing.T) {
	api, vehicleID := setupTestApiWithMockVehicle(t)

	_, model := callAPIHandler[TripDetailsResponse](t, api,
		tripForVehicleURL(vehicleID, url.Values{"includeSchedule": {"true"}}))

	schedule := model.Data.Entry.Schedule
	require.NotNil(t, schedule)

	linked := []string{}
	for _, id := range []string{schedule.NextTripID, schedule.PreviousTripID} {
		if id != "" {
			linked = append(linked, id)
		}
	}
	require.NotEmpty(t, linked, "the fixture trip has a neighbour in its block")

	tripRefs := map[string]string{}
	for _, tr := range model.Data.References.Trips {
		tripRefs[tr.ID] = tr.RouteID
	}
	routeRefs := map[string]bool{}
	for _, r := range model.Data.References.Routes {
		routeRefs[r.ID] = true
	}
	for _, id := range linked {
		routeID, ok := tripRefs[id]
		if assert.True(t, ok, "schedule trip %s is missing from references.trips", id) {
			assert.True(t, routeRefs[routeID], "route %s of trip %s is missing from references.routes", routeID, id)
		}
	}
}

// TestTripForVehicleHandler_SharedVehicleAcrossAgencies reproduces #2050:
// two feeds attributed to different agencies report the same vehicle ID.
// trip-for-vehicle returns each agency's own trip (both 200), and a third prefix returns 404.
func TestTripForVehicleHandler_SharedVehicleAcrossAgencies(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const (
		agency1   = "agency1"
		agency2   = "agency2"
		agency3   = "agency3"
		vehicleID = "SHARED"
		trip1ID   = "SHARED_TRIP_1"
		trip2ID   = "SHARED_TRIP_2"
	)

	api.GtfsManager.MockAddAgency(agency1, "Agency One")
	api.GtfsManager.MockAddAgency(agency2, "Agency Two")
	api.GtfsManager.MockAddAgency(agency3, "Agency Three")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `DELETE FROM agencies WHERE id IN (?, ?, ?)`, agency1, agency2, agency3)
		_, _ = api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `DELETE FROM trips WHERE id IN (?, ?)`, trip1ID, trip2ID)
		api.GtfsManager.MockSetAgencyVehicles("feed-1", "", nil)
		api.GtfsManager.MockSetAgencyVehicles("feed-2", "", nil)
	})

	insertStubTrip(t, api, trip1ID, "route1")
	insertStubTrip(t, api, trip2ID, "route2")

	now := time.Now()
	veh1 := gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: vehicleID},
		Timestamp: &now,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ID: trip1ID, RouteID: "route1"},
		},
	}
	veh2 := gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: vehicleID},
		Timestamp: &now,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{ID: trip2ID, RouteID: "route2"},
		},
	}

	api.GtfsManager.MockSetAgencyVehicles("feed-1", agency1, []gtfs.Vehicle{veh1})
	api.GtfsManager.MockSetAgencyVehicles("feed-2", agency2, []gtfs.Vehicle{veh2})

	// 1. Query with agency1 prefix -> 200 with agency1's trip
	resp1, model1 := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(utils.FormCombinedID(agency1, vehicleID)))
	assert.Equal(t, http.StatusOK, resp1.StatusCode)
	assert.Equal(t, utils.FormCombinedID(agency1, trip1ID), model1.Data.Entry.TripID)

	// 2. Query with agency2 prefix -> 200 with agency2's trip
	resp2, model2 := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(utils.FormCombinedID(agency2, vehicleID)))
	assert.Equal(t, http.StatusOK, resp2.StatusCode)
	assert.Equal(t, utils.FormCombinedID(agency2, trip2ID), model2.Data.Entry.TripID)

	// 3. Query with agency3 prefix -> 404
	resp3, _ := callAPIHandler[TripDetailsResponse](t, api, tripForVehicleURL(utils.FormCombinedID(agency3, vehicleID)))
	assert.Equal(t, http.StatusNotFound, resp3.StatusCode)
}

func TestTripForVehicleHandler_RouteReferencesSorted(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	baseTrip := mustGetTrip(t, api)
	agencyID := testdata.Raba.ID

	const (
		routeLinkedID = "SORT_TEST_ROUTE_1"
		routeMapAID   = "SORT_TEST_ROUTE_2"
		routeMapBID   = "SORT_TEST_ROUTE_10"
		routeMapCID   = "SORT_TEST_ROUTE_20"

		stopPrimaryID = "SORT_TEST_STOP_1"
		stopLinkedID  = "SORT_TEST_STOP_2"

		tripActiveID = "SORT_TEST_TRIP_ACTIVE"
		tripNextID   = "SORT_TEST_TRIP_NEXT"
		blockID      = "SORT_TEST_BLOCK"
		vehicleID    = "SORT_TEST_VEHICLE"
	)

	api.GtfsManager.MockAddRoute(routeLinkedID, agencyID, "1")
	api.GtfsManager.MockAddRoute(routeMapAID, agencyID, "2")
	api.GtfsManager.MockAddRoute(routeMapBID, agencyID, "10")
	api.GtfsManager.MockAddRoute(routeMapCID, agencyID, "20")

	ctx := context.Background()
	db := api.GtfsManager.GtfsDB.DB

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id IN (?, ?)`, tripActiveID, tripNextID)
		_, _ = db.ExecContext(ctx, `DELETE FROM trips WHERE id IN (?, ?)`, tripActiveID, tripNextID)
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_routes WHERE stop_id IN (?, ?)`, stopPrimaryID, stopLinkedID)
		_, _ = db.ExecContext(ctx, `DELETE FROM stop_agencies WHERE stop_id IN (?, ?)`, stopPrimaryID, stopLinkedID)
		_, _ = db.ExecContext(ctx, `DELETE FROM stops WHERE id IN (?, ?)`, stopPrimaryID, stopLinkedID)
		_, _ = db.ExecContext(ctx, `DELETE FROM routes WHERE id IN (?, ?, ?, ?)`, routeLinkedID, routeMapAID, routeMapBID, routeMapCID)
	})

	_, err := db.ExecContext(ctx,
		`INSERT INTO stops (id, name, lat, lon) VALUES (?, 'Sort Stop 1', 40.58, -122.39), (?, 'Sort Stop 2', 40.59, -122.38)`,
		stopPrimaryID, stopLinkedID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx,
		`INSERT INTO stop_agencies (stop_id, agency_id) VALUES (?, ?), (?, ?)`,
		stopPrimaryID, agencyID, stopLinkedID, agencyID)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx,
		`INSERT INTO stop_routes (stop_id, route_id) VALUES (?, ?), (?, ?), (?, ?), (?, ?)`,
		stopPrimaryID, routeMapAID,
		stopPrimaryID, routeMapBID,
		stopPrimaryID, routeMapCID,
		stopLinkedID, routeLinkedID)
	require.NoError(t, err)

	activeStart := int64(9 * time.Hour)
	activeEnd := int64(9*time.Hour + 10*time.Minute)
	nextStart := int64(10 * time.Hour)
	nextEnd := int64(10*time.Hour + 10*time.Minute)

	_, err = db.ExecContext(ctx,
		`INSERT INTO trips (id, route_id, service_id, block_id, min_arrival_time, max_departure_time)
		 VALUES (?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?)`,
		tripActiveID, routeMapCID, baseTrip.ServiceID, blockID, activeStart, activeEnd,
		tripNextID, routeLinkedID, baseTrip.ServiceID, blockID, nextStart, nextEnd)
	require.NoError(t, err)

	_, err = db.ExecContext(ctx,
		`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence)
		 VALUES (?, ?, ?, ?, 1), (?, ?, ?, ?, 1)`,
		tripActiveID, activeStart, activeStart, stopPrimaryID,
		tripNextID, nextStart, nextStart, stopLinkedID)
	require.NoError(t, err)

	api.GtfsManager.MockSetAgencyVehicles("_test", agencyID, []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: vehicleID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: tripActiveID, RouteID: routeMapCID}},
	}})

	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	queryTime := time.Date(2025, 1, 1, 9, 5, 0, 0, loc)
	reqURL := tripForVehicleURL(
		utils.FormCombinedID(agencyID, vehicleID),
		url.Values{
			"includeSchedule": {"true"},
			"time":            {fmt.Sprintf("%d", queryTime.UnixMilli())},
		},
	)

	expectedRouteIDs := []string{
		utils.FormCombinedID(agencyID, routeLinkedID),
		utils.FormCombinedID(agencyID, routeMapAID),
		utils.FormCombinedID(agencyID, routeMapBID),
		utils.FormCombinedID(agencyID, routeMapCID),
	}

	for attempt := 0; attempt < 5; attempt++ {
		resp, model := callAPIHandler[TripDetailsResponse](t, api, reqURL)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, http.StatusOK, model.Code)
		require.NotNil(t, model.Data.Entry.Schedule)
		require.Equal(t, utils.FormCombinedID(agencyID, tripNextID), model.Data.Entry.Schedule.NextTripID)

		gotRouteIDs := make([]string, len(model.Data.References.Routes))
		for i, r := range model.Data.References.Routes {
			gotRouteIDs[i] = r.ID
		}
		require.Equal(t, expectedRouteIDs, gotRouteIDs, "attempt %d: references.routes must be deterministically sorted", attempt+1)
	}
}
