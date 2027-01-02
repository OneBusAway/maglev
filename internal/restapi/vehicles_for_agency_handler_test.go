package restapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// vehiclesForAgencyURL builds the /vehicles-for-agency URL with key=TEST baked in.
// Extra query params are merged from optional url.Values arguments.
func vehiclesForAgencyURL(agencyID string, params ...url.Values) string {
	q := url.Values{"key": {"TEST"}}
	for _, p := range params {
		maps.Copy(q, p)
	}
	return "/api/where/vehicles-for-agency/" + agencyID + ".json?" + q.Encode()
}

// fetchRawData returns the response "data" object as raw JSON keys so tests can
// assert field presence, not just decoded zero values.
func fetchRawData(t testing.TB, api *RestAPI, endpoint string) map[string]json.RawMessage {
	t.Helper()
	type rawDataEnvelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}

	_, envelope := callAPIHandler[rawDataEnvelope](t, api, endpoint)
	return envelope.Data
}

func TestVehiclesForAgencyHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api,
		"/api/where/vehicles-for-agency/"+testdata.Raba.ID+".json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestVehiclesForAgencyHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	require.NotNil(t, api.GtfsManager, "api.GtfsManager should not be nil!")

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	// Without injected real-time vehicles, the handler returns an empty list.
	assert.Empty(t, model.Data.List)
	assert.Empty(t, model.Data.References.Agencies, "an empty list references no agency")
}

func TestVehiclesForAgencyHandler_OutOfRangeOnNormalPath(t *testing.T) {
	tests := []struct {
		name         string
		addVehicle   bool
		wantAgencies int
	}{
		{name: "empty list", addVehicle: false, wantAgencies: 0},
		{name: "with a vehicle", addVehicle: true, wantAgencies: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			if tt.addVehicle {
				trip := mustGetTrip(t, api)
				api.GtfsManager.MockAddVehicleWithOptions("v_out_of_range", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
			}

			data := fetchRawData(t, api, vehiclesForAgencyURL(testdata.Raba.ID))
			raw, ok := data["outOfRange"]
			require.True(t, ok, "outOfRange key must be present in the response payload")
			assert.JSONEq(t, "false", string(raw))

			_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
			assert.Len(t, model.Data.References.Agencies, tt.wantAgencies)
		})
	}
}

func TestVehiclesForAgencyHandlerWithNonExistentAgency(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("nonexistent"))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.Empty(t, model.Data.List)

	data := fetchRawData(t, api, vehiclesForAgencyURL("nonexistent"))
	raw, ok := data["outOfRange"]
	require.True(t, ok, "outOfRange key must be present in the response payload")
	assert.JSONEq(t, "false", string(raw), "unknown agency must return outOfRange=false (Extension 3a)")
}

// TestVehiclesForAgencyHandler_OccupancyPropagation verifies that when a vehicle
// has OccupancyStatus set, the value is propagated to both vehicleStatus.occupancyStatus
// and tripStatus.occupancyStatus. Tested here with an injected mock vehicle, since
// RABA fixtures lack occupancy data.
func TestVehiclesForAgencyHandler_OccupancyPropagation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	occ := gtfsrt.VehiclePosition_OccupancyStatus(gtfsrt.VehiclePosition_MANY_SEATS_AVAILABLE)
	api.GtfsManager.MockAddVehicleWithOptions("v_occ_test", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		OccupancyStatus: &occ,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	var vehicle *models.VehicleStatus
	for i := range model.Data.List {
		if model.Data.List[i].VehicleID == "v_occ_test" {
			vehicle = &model.Data.List[i]
			break
		}
	}
	require.NotNil(t, vehicle, "occupancy mock vehicle not returned by VehiclesForAgencyID")
	assert.Equal(t, "MANY_SEATS_AVAILABLE", vehicle.OccupancyStatus,
		"vehicleStatus.occupancyStatus must receive the GTFS-RT value")
	require.NotNil(t, vehicle.TripStatus, "tripStatus must be present when vehicle has a trip")
	assert.Equal(t, "MANY_SEATS_AVAILABLE", vehicle.TripStatus.OccupancyStatus,
		"tripStatus.occupancyStatus must receive the same GTFS-RT value")
}

// TestVehiclesForAgencyHandler_OccupancyDefaultsUnavailable verifies that when
// occupancy capacity and count are unavailable, both the top-level VehicleStatus
// and nested TripStatus default to -1.
func TestVehiclesForAgencyHandler_OccupancyDefaultsUnavailable(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	const vehicleID = "v_occ_defaults"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	vehicle := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, vehicle, "mock vehicle not returned by VehiclesForAgencyID")
	assert.Equal(t, -1, vehicle.OccupancyCapacity,
		"vehicleStatus.occupancyCapacity must default to -1 when unavailable")
	assert.Equal(t, -1, vehicle.OccupancyCount,
		"vehicleStatus.occupancyCount must default to -1 when unavailable")
	require.NotNil(t, vehicle.TripStatus, "tripStatus must be present when vehicle has a trip")
	assert.Equal(t, -1, vehicle.TripStatus.OccupancyCapacity,
		"tripStatus.occupancyCapacity must default to -1 when unavailable")
	assert.Equal(t, -1, vehicle.TripStatus.OccupancyCount,
		"tripStatus.occupancyCount must default to -1 when unavailable")
}

// TestVehiclesForAgencyHandler_VehicleWithoutTrip verifies the invariant that vehicles
// with Trip == nil are excluded from the vehicles-for-agency response.
func TestVehiclesForAgencyHandler_VehicleWithoutTrip(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	// Inject a vehicle with Trip == nil. It shares a routeID with static data so that
	// if the nil-Trip filter is removed, the vehicle would propagate to the handler.
	const noTripVehicleID = "v_no_trip_regression"
	api.GtfsManager.MockAddVehicleWithOptions(noTripVehicleID, "", trip.RouteID, gtfs.MockVehicleOptions{
		NoTrip: true,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	for _, v := range model.Data.List {
		assert.NotEqual(t, noTripVehicleID, v.VehicleID,
			"vehicle with Trip==nil must be excluded by VehiclesForAgencyID before reaching the handler")
	}
}

func TestVehiclesForAgencyHandler_VehicleWithNilID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		NoID: true,
	})

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	for _, v := range model.Data.List {
		assert.NotEqual(t, "", v.VehicleID, "vehicle with nil ID must be skipped, not returned with empty vehicleId")
	}
}

// TestVehiclesForAgencyHandler_SituationsPopulatedInReferences verifies that route-level
// alerts are reflected in references.situations for vehicles serving that route.
func TestVehiclesForAgencyHandler_SituationsPopulatedInReferences(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	rawTripID := trip.ID
	rawRouteID := trip.RouteID

	const alertID = "alert-vehicles-test"
	situationID := utils.FormCombinedID(testdata.Raba.ID, alertID)
	// MockAddAlert must precede MockAddVehicleWithOptions: it triggers rebuildMergedRealtimeLocked,
	// which republishes the merged snapshot from feedVehicles (empty), wiping any vehicle added first.
	api.GtfsManager.MockAddAlert("feed-0", gogtfs.Alert{
		ID: alertID,
		InformedEntities: []gogtfs.AlertInformedEntity{
			{RouteID: &rawRouteID},
		},
	})
	api.GtfsManager.MockAddVehicleWithOptions("v_situation_test", rawTripID, rawRouteID, gtfs.MockVehicleOptions{})

	require.NotEmpty(t, api.GtfsManager.GetAlertsForRoute(rawRouteID), "seeded alert is not visible for the route")

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	require.NotEmpty(t, model.Data.List, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotEmpty(t, model.Data.References.Situations, "expected at least one situation in references")
	found := false
	for _, sit := range model.Data.References.Situations {
		if sit.ID == situationID {
			found = true
			break
		}
	}
	assert.True(t, found, "expected situation with id %q in references.situations", situationID)

	var situationIDs []string
	for _, v := range model.Data.List {
		if v.TripStatus != nil {
			situationIDs = append(situationIDs, v.TripStatus.SituationIDs...)
		}
	}
	assert.Contains(t, situationIDs, situationID)
}

// TestVehiclesForAgencyHandler_AgencySituationsPopulatedInReferences verifies that
// agency-wide alerts are reflected in references.situations.
func TestVehiclesForAgencyHandler_AgencySituationsPopulatedInReferences(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	agencyID := testdata.Raba.ID

	const alertID = "alert-agency-wide-test"
	situationID := utils.FormCombinedID(agencyID, alertID)
	api.GtfsManager.MockAddAlert("feed-0", gogtfs.Alert{
		ID: alertID,
		InformedEntities: []gogtfs.AlertInformedEntity{
			{AgencyID: &agencyID},
		},
	})
	api.GtfsManager.MockAddVehicleWithOptions("v_agency_alert_test", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	require.NotEmpty(t, api.GtfsManager.GetAlertsByIDs("", "", agencyID), "seeded alert is not visible for the agency")

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(agencyID))

	require.NotEmpty(t, model.Data.List, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotEmpty(t, model.Data.References.Situations, "expected agency-wide alert in references.situations")
	found := false
	for _, sit := range model.Data.References.Situations {
		if sit.ID == situationID {
			found = true
			break
		}
	}
	assert.True(t, found, "expected situation with id %q in references.situations", situationID)

	var situationIDs []string
	for _, v := range model.Data.List {
		if v.TripStatus != nil {
			situationIDs = append(situationIDs, v.TripStatus.SituationIDs...)
		}
	}
	assert.Contains(t, situationIDs, situationID)
}

func TestVehiclesForAgencyHandler_RouteIDUsesCombinedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_route_id_test", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	require.NotEmpty(t, model.Data.References.Trips,
		"expected at least one trip reference — mock vehicle was not returned by VehiclesForAgencyID")
	expectedRouteID := testdata.Raba.ID + "_" + trip.RouteID
	found := false
	for _, tr := range model.Data.References.Trips {
		if tr.RouteID == expectedRouteID {
			found = true
			break
		}
	}
	assert.True(t, found,
		"expected a trip reference with routeId=%q (combined agencyID_routeID format)", expectedRouteID)
}

// findVehicleStatusByID returns the entry with the given vehicleId, or nil.
func findVehicleStatusByID(list []models.VehicleStatus, vehicleID string) *models.VehicleStatus {
	for i := range list {
		if list[i].VehicleID == vehicleID {
			return &list[i]
		}
	}
	return nil
}

// TestVehiclesForAgencyHandler_LimitExceededAlwaysFalse verifies the endpoint
// returns all vehicles with limitExceeded=false (no result cap).
func TestVehiclesForAgencyHandler_LimitExceededAlwaysFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_le_1", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	api.GtfsManager.MockAddVehicleWithOptions("v_le_2", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	api.GtfsManager.MockAddVehicleWithOptions("v_le_3", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	assert.False(t, model.Data.LimitExceeded, "limitExceeded must always be false")
	assert.Len(t, model.Data.List, 3, "all matching vehicles must be returned")
}

// TestVehiclesForAgencyHandler_IgnoresMaxCountAndOffset verifies that maxCount and
// offset do not truncate the result; all vehicles are returned.
func TestVehiclesForAgencyHandler_IgnoresMaxCountAndOffset(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_pg_1", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	api.GtfsManager.MockAddVehicleWithOptions("v_pg_2", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	api.GtfsManager.MockAddVehicleWithOptions("v_pg_3", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	params := url.Values{"maxCount": {"1"}, "offset": {"1"}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.False(t, model.Data.LimitExceeded, "limitExceeded must remain false")
	assert.Len(t, model.Data.List, 3, "maxCount/offset must not truncate the result")
}

// vehiclesForAgencyContainsID reports whether the response list contains a vehicle
// with the given ID.
func vehiclesForAgencyContainsID(list []models.VehicleStatus, vehicleID string) bool {
	for i := range list {
		if list[i].VehicleID == vehicleID {
			return true
		}
	}
	return false
}

// fetchVehiclesForAgencyRawList returns the data.list entries as raw JSON maps so
// tests can assert field presence, not just decoded zero values.
func fetchVehiclesForAgencyRawList(t testing.TB, api *RestAPI, endpoint string) []map[string]json.RawMessage {
	t.Helper()
	server := httptest.NewServer(api.SetupAPIRoutes())
	defer server.Close()

	resp, err := http.Get(server.URL + endpoint)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	var envelope struct {
		Data struct {
			List []map[string]json.RawMessage `json:"list"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&envelope))
	return envelope.Data.List
}

// rawEntryByVehicleID returns the raw entry whose vehicleId matches, or nil.
func rawEntryByVehicleID(t testing.TB, list []map[string]json.RawMessage, vehicleID string) map[string]json.RawMessage {
	t.Helper()
	for _, entry := range list {
		if string(entry["vehicleId"]) == `"`+vehicleID+`"` {
			return entry
		}
	}
	return nil
}

// findVehicleInList returns the entry with the given vehicleId, or nil.
func findVehicleInList(list []models.VehicleStatus, vehicleID string) *models.VehicleStatus {
	for i := range list {
		if list[i].VehicleID == vehicleID {
			return &list[i]
		}
	}
	return nil
}

// findTripWithBlock returns the first trip with a non-empty BlockID satisfying
// pred, searching up to 200 trips. Returns the zero value if none match.
func findTripWithBlock(t testing.TB, api *RestAPI, ctx context.Context, pred func(gtfsdb.Trip) bool) gtfsdb.Trip {
	t.Helper()
	trips, err := api.GtfsManager.GetTrips(ctx, 200)
	require.NoError(t, err)

	for _, tr := range trips {
		if !tr.BlockID.Valid || tr.BlockID.String == "" {
			continue
		}
		if pred(tr) {
			return tr
		}
	}
	return gtfsdb.Trip{}
}

// TestVehiclesForAgencyHandler_BlockTripSequenceResolved verifies that a vehicle on
// a trip with a block active on the reference date gets a resolved (>= 0) sequence.
func TestVehiclesForAgencyHandler_BlockTripSequenceResolved(t *testing.T) {
	// Monday within the RABA dataset's active service period.
	serviceDate := time.Date(2024, 11, 4, 12, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(serviceDate))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := context.Background()
	blockTrip := findTripWithBlock(t, api, ctx, func(row gtfsdb.Trip) bool {
		_, ok := api.blockTripSequence(ctx, row.ID, serviceDate)
		return ok
	})
	require.NotEmpty(t, blockTrip.ID, "need a trip with a resolvable block sequence in test data")

	const vehicleID = "v_block_seq"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, blockTrip.ID, blockTrip.RouteID, gtfs.MockVehicleOptions{Timestamp: &serviceDate})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	assert.GreaterOrEqual(t, entry.TripStatus.BlockTripSequence, 0,
		"blockTripSequence must be a resolved zero-based index")
}

// TestVehiclesForAgencyHandler_BlockTripSequenceUnavailable verifies that a vehicle
// whose trip has no resolvable block sequence gets blockTripSequence = -1.
func TestVehiclesForAgencyHandler_BlockTripSequenceUnavailable(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	// A synthetic trip ID that does not exist in the DB has no block.
	const vehicleID = "v_block_seq_none"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "nonexistent-trip", trip.RouteID, gtfs.MockVehicleOptions{})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	assert.Equal(t, -1, entry.TripStatus.BlockTripSequence,
		"blockTripSequence must be -1 when the sequence is unavailable")
}

// TestVehiclesForAgencyHandler_BlockTripSequenceUsesRequestedTime verifies that
// blockTripSequence is resolved against the request's `time` parameter rather
// than the server's wall-clock "now".
func TestVehiclesForAgencyHandler_BlockTripSequenceUsesRequestedTime(t *testing.T) {
	// "Now" is set far outside the RABA feed's service calendar (2024-2025), so no
	// trip's block sequence can resolve against api.Clock.Now().
	farFutureNow := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(farFutureNow))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// The requested reference time, which does fall within the active service
	// window and has a resolvable block sequence.
	requestedTime := time.Date(2024, 11, 4, 12, 0, 0, 0, time.UTC)

	ctx := context.Background()
	blockTrip := findTripWithBlock(t, api, ctx, func(row gtfsdb.Trip) bool {
		_, ok := api.blockTripSequence(ctx, row.ID, requestedTime)
		return ok
	})
	require.NotEmpty(t, blockTrip.ID, "need a trip with a block sequence resolvable on requestedTime in test data")

	const vehicleID = "v_block_seq_reftime"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, blockTrip.ID, blockTrip.RouteID, gtfs.MockVehicleOptions{Timestamp: &requestedTime})

	params := url.Values{"time": {strconv.FormatInt(requestedTime.UnixMilli(), 10)}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	assert.GreaterOrEqual(t, entry.TripStatus.BlockTripSequence, 0,
		"blockTripSequence must resolve using the requested `time` parameter, not api.Clock.Now()")
}

// TestVehiclesForAgencyHandler_BlockTripSequenceUsesAgencyLocalDate verifies that,
// when no `time` parameter is supplied, blockTripSequence resolves against the
// agency's local calendar date rather than the server clock's own timezone.
func TestVehiclesForAgencyHandler_BlockTripSequenceUsesAgencyLocalDate(t *testing.T) {
	// 2024-11-09 04:00 UTC is Saturday in UTC, but still Friday 20:00 in RABA's
	// agency timezone (America/Los_Angeles, UTC-8 in November).
	mockNow := time.Date(2024, 11, 9, 4, 0, 0, 0, time.UTC)
	agencyLocalFriday := time.Date(2024, 11, 8, 12, 0, 0, 0, time.UTC)

	api := createTestApiWithClock(t, clock.NewMockClock(mockNow))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := context.Background()
	blockTrip := findTripWithBlock(t, api, ctx, func(row gtfsdb.Trip) bool {
		_, resolvesFriday := api.blockTripSequence(ctx, row.ID, agencyLocalFriday)
		_, resolvesSaturday := api.blockTripSequence(ctx, row.ID, mockNow)
		return resolvesFriday && !resolvesSaturday
	})
	require.NotEmpty(t, blockTrip.ID,
		"need a trip whose block resolves Friday but not Saturday in test data")

	const vehicleID = "v_block_seq_tz"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, blockTrip.ID, blockTrip.RouteID, gtfs.MockVehicleOptions{Timestamp: &mockNow})

	// No `time` param: the handler must localize "now" to the agency's timezone
	// (still Friday locally), not use the un-localized UTC instant (already
	// Saturday).
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	assert.GreaterOrEqual(t, entry.TripStatus.BlockTripSequence, 0,
		"blockTripSequence must resolve against the agency's local calendar date, not the server clock's UTC date")
}

// ageFilterClock is a fixed reference time used by the ageInSeconds tests so the
// fresh/stale vehicle timestamps are deterministic relative to api.Clock.Now().
var ageFilterClock = time.Date(2025, 6, 8, 21, 10, 0, 0, time.UTC)

// TestVehiclesForAgencyHandler_AgeInSecondsFiltersStale verifies that a positive
// ageInSeconds excludes vehicles whose last update is older than the cutoff while
// retaining fresh ones.
func TestVehiclesForAgencyHandler_AgeInSecondsFiltersStale(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(ageFilterClock))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	freshTS := ageFilterClock.Add(-30 * time.Second)
	staleTS := ageFilterClock.Add(-10 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions("v_fresh", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		Timestamp: &freshTS,
	})
	api.GtfsManager.MockAddVehicleWithOptions("v_stale", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		Timestamp: &staleTS,
	})

	params := url.Values{"ageInSeconds": {"60"}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.True(t, vehiclesForAgencyContainsID(model.Data.List, "v_fresh"),
		"vehicle updated within ageInSeconds must be retained")
	assert.False(t, vehiclesForAgencyContainsID(model.Data.List, "v_stale"),
		"vehicle older than ageInSeconds must be excluded")
}

// TestVehiclesForAgencyHandler_AgeInSecondsZeroFiltersStrictly verifies that an
// explicit ageInSeconds=0 applies a strict 0-second cutoff, excluding stale vehicles.
func TestVehiclesForAgencyHandler_AgeInSecondsZeroFiltersStrictly(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(ageFilterClock))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	staleTS := ageFilterClock.Add(-10 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions("v_stale_zero", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		Timestamp: &staleTS,
	})

	params := url.Values{"ageInSeconds": {"0"}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.False(t, vehiclesForAgencyContainsID(model.Data.List, "v_stale_zero"),
		"ageInSeconds=0 must apply a strict cutoff and exclude stale vehicles")
}

// TestVehiclesForAgencyHandler_AgeInSecondsNegativeNoFilter verifies that a
// negative ageInSeconds disables the staleness filter.
func TestVehiclesForAgencyHandler_AgeInSecondsNegativeNoFilter(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(ageFilterClock))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	staleTS := ageFilterClock.Add(-10 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions("v_stale_neg", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		Timestamp: &staleTS,
	})

	params := url.Values{"ageInSeconds": {"-5"}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.True(t, vehiclesForAgencyContainsID(model.Data.List, "v_stale_neg"),
		"negative ageInSeconds must disable the filter and return all vehicles")
}

// TestVehiclesForAgencyHandler_AgeInSecondsAbsentNoFilter verifies that omitting
// ageInSeconds returns all vehicles regardless of staleness.
func TestVehiclesForAgencyHandler_AgeInSecondsAbsentNoFilter(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(ageFilterClock))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	staleTS := ageFilterClock.Add(-10 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions("v_stale_absent", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		Timestamp: &staleTS,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	assert.True(t, vehiclesForAgencyContainsID(model.Data.List, "v_stale_absent"),
		"absent ageInSeconds must return all vehicles regardless of age")
}

// TestVehiclesForAgencyHandler_AgeInSecondsValidation verifies that invalid or
// out-of-range ageInSeconds values return HTTP 400 with a field error, while
// values within 32-bit signed integer bounds are accepted.
func TestVehiclesForAgencyHandler_AgeInSecondsValidation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	api.rateLimiter = NewRateLimitMiddleware(10000, time.Second, nil, api.Clock)

	tests := []struct {
		name       string
		val        string
		shouldFail bool
	}{
		{"malformed string", "notanumber", true},
		{"floating point", "12.34", true},
		{"whitespace padded", " 60 ", true},
		{"int32 overflow", "2147483648", true},
		{"64-bit int overflow", "99999999999", true},
		{"int32 underflow", "-2147483649", true},
		{"max int32 accepted", "2147483647", false},
		{"min int32 accepted", "-2147483648", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := url.Values{"ageInSeconds": {tt.val}}
			resp, model := callAPIHandler[strictValidationResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))
			if tt.shouldFail {
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
				assert.Equal(t, http.StatusBadRequest, model.Code)
				require.Contains(t, model.Data.FieldErrors, "ageInSeconds")
				assert.Equal(t, `Invalid field value for field "ageInSeconds".`, model.Data.FieldErrors["ageInSeconds"][0])
			} else {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, http.StatusOK, model.Code)
			}
		})
	}

	t.Run("unknown agency with invalid ageInSeconds returns 400", func(t *testing.T) {
		params := url.Values{"ageInSeconds": {"invalid"}}
		resp, model := callAPIHandler[strictValidationResponse](t, api, vehiclesForAgencyURL("unknown_agency", params))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, http.StatusBadRequest, model.Code)
		require.Contains(t, model.Data.FieldErrors, "ageInSeconds")
		assert.Equal(t, `Invalid field value for field "ageInSeconds".`, model.Data.FieldErrors["ageInSeconds"][0])
	})
}

// TestVehiclesForAgencyHandler_UpdateTimesZeroWhenNoUpdate verifies that
// lastUpdateTime / lastLocationUpdateTime are emitted as 0 when the vehicle has
// no update time, on both the outer entry and tripStatus.
func TestVehiclesForAgencyHandler_UpdateTimesZeroWhenNoUpdate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_no_ts", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{
		NoTimestamp: true,
	})

	list := fetchVehiclesForAgencyRawList(t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := rawEntryByVehicleID(t, list, "v_no_ts")
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")

	assert.Equal(t, "0", string(entry["lastUpdateTime"]), "outer lastUpdateTime must be 0 when no update")
	assert.Equal(t, "0", string(entry["lastLocationUpdateTime"]), "outer lastLocationUpdateTime must be 0 when no update")

	var tripStatus map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(entry["tripStatus"], &tripStatus))
	assert.Equal(t, "0", string(tripStatus["lastUpdateTime"]), "tripStatus.lastUpdateTime must be 0 when no update")
	assert.Equal(t, "0", string(tripStatus["lastLocationUpdateTime"]), "tripStatus.lastLocationUpdateTime must be 0 when no update")
}

// TestVehiclesForAgencyHandler_UpdateTimesPresentWhenSet verifies that
// lastUpdateTime / lastLocationUpdateTime are present (Unix ms) when the vehicle
// has an update time, on both the outer entry and tripStatus.
func TestVehiclesForAgencyHandler_UpdateTimesPresentWhenSet(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_with_ts", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	list := fetchVehiclesForAgencyRawList(t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := rawEntryByVehicleID(t, list, "v_with_ts")
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")

	updateRaw, hasUpdate := entry["lastUpdateTime"]
	locRaw, hasLocUpdate := entry["lastLocationUpdateTime"]
	require.True(t, hasUpdate, "outer lastUpdateTime must be present when set")
	require.True(t, hasLocUpdate, "outer lastLocationUpdateTime must be present when set")
	assert.NotEqual(t, "0", string(updateRaw), "lastUpdateTime must be a real timestamp, not 0")
	assert.NotEqual(t, "0", string(locRaw), "lastLocationUpdateTime must be a real timestamp, not 0")

	var tripStatus map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(entry["tripStatus"], &tripStatus))
	tsUpdateRaw, hasTSUpdate := tripStatus["lastUpdateTime"]
	tsLocRaw, hasTSLocUpdate := tripStatus["lastLocationUpdateTime"]
	require.True(t, hasTSUpdate, "tripStatus.lastUpdateTime must be present when set")
	require.True(t, hasTSLocUpdate, "tripStatus.lastLocationUpdateTime must be present when set")
	assert.NotEqual(t, "0", string(tsUpdateRaw), "tripStatus.lastUpdateTime must be a real timestamp, not 0")
	assert.NotEqual(t, "0", string(tsLocRaw), "tripStatus.lastLocationUpdateTime must be a real timestamp, not 0")
}

// TestVehiclesForAgencyHandler_TimeParameterEpochMs verifies the `time` parameter sets the reference time,
// asserting against tripStatus.serviceDate as it deterministically reflects this time.
func TestVehiclesForAgencyHandler_TimeParameterEpochMs(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	const vehicleID = "v_time_epoch_test"
	refTime := time.Date(2024, 3, 15, 12, 0, 0, 0, time.UTC)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{Timestamp: &refTime})
	params := url.Values{"time": {strconv.FormatInt(refTime.UnixMilli(), 10)}}

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	vehicle := findVehicleInList(model.Data.List, vehicleID)
	require.NotNil(t, vehicle, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, vehicle.TripStatus, "tripStatus must be present when vehicle has a trip")

	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	ref := refTime.In(loc)
	expectedMidnight := time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, loc)
	assert.Equal(t, expectedMidnight.UnixMilli(), vehicle.TripStatus.ServiceDate.UnixMilli(),
		"tripStatus.serviceDate must be midnight of the supplied time in the agency timezone")
}

// TestVehiclesForAgencyHandler_TimeParameterAbsentUsesClock verifies that when no
// `time` parameter is supplied, the server's clock is used as the reference time.
func TestVehiclesForAgencyHandler_TimeParameterAbsentUsesClock(t *testing.T) {
	mockTime := time.Date(2025, 6, 8, 21, 10, 0, 0, time.UTC)
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(mockTime))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	const vehicleID = "v_time_absent_test"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{Timestamp: &mockTime})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	vehicle := findVehicleInList(model.Data.List, vehicleID)
	require.NotNil(t, vehicle, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, vehicle.TripStatus, "tripStatus must be present when vehicle has a trip")

	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	ref := mockTime.In(loc)
	expectedMidnight := time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, loc)
	assert.Equal(t, expectedMidnight.UnixMilli(), vehicle.TripStatus.ServiceDate.UnixMilli(),
		"tripStatus.serviceDate must be midnight of the server clock in the agency timezone when time is absent")

	params := url.Values{"time": {"0"}}
	zeroResp, zeroModel := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))
	assert.Equal(t, http.StatusOK, zeroResp.StatusCode)
	zeroVehicle := findVehicleInList(zeroModel.Data.List, vehicleID)
	require.NotNil(t, zeroVehicle, "mock vehicle must also be returned when time=0")
	require.NotNil(t, zeroVehicle.TripStatus, "tripStatus must be present when time=0")
	assert.Equal(t, vehicle.TripStatus.ServiceDate.UnixMilli(), zeroVehicle.TripStatus.ServiceDate.UnixMilli(),
		"time=0 must use the same reference time as an absent time parameter")
}

// TestVehiclesForAgencyHandler_TimeParameterInvalid verifies that an unparseable
// `time` parameter yields an HTTP 400 validation error.
func TestVehiclesForAgencyHandler_TimeParameterInvalid(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	params := url.Values{"time": {"notatime"}}
	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

// TestVehiclesForAgencyHandlerParamValidationPrecedesLookup verifies that format
// errors are caught before the agency lookup, so an unknown agency with an invalid
// time parameter returns a field error (400) instead of 200 (empty list).
func TestVehiclesForAgencyHandlerParamValidationPrecedesLookup(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name           string
		agencyID       string
		query          string
		expectedStatus int
		expectFieldKey string
	}{
		{
			name:           "unknown agency with an invalid time",
			agencyID:       "99_nonesuch",
			query:          "time=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "time",
		},
		{
			name:           "known agency with an invalid time",
			agencyID:       testdata.Raba.ID,
			query:          "time=invalid",
			expectedStatus: http.StatusBadRequest,
			expectFieldKey: "time",
		},
		{
			name:           "unknown agency with a valid time",
			agencyID:       "99_nonesuch",
			query:          "time=0",
			expectedStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := vehiclesForAgencyURL(tt.agencyID)
			if tt.query != "" {
				u += "&" + tt.query
			}
			resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, u)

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

// TestVehiclesForAgencyHandler_ServiceDateIsMidnight verifies tripStatus.serviceDate
// is midnight of the reference date in the agency timezone, not the reference time.
func TestVehiclesForAgencyHandler_ServiceDateIsMidnight(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	const vehicleID = "v_service_date_midnight"
	refTime := time.Date(2024, 3, 15, 14, 37, 42, 0, time.UTC)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{Timestamp: &refTime})
	params := url.Values{"time": {strconv.FormatInt(refTime.UnixMilli(), 10)}}

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))
	vehicle := findVehicleInList(model.Data.List, vehicleID)
	require.NotNil(t, vehicle, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, vehicle.TripStatus, "tripStatus must be present when vehicle has a trip")

	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	ref := refTime.In(loc)
	expectedMidnight := time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, loc)

	assert.Equal(t, expectedMidnight.UnixMilli(), vehicle.TripStatus.ServiceDate.UnixMilli(),
		"serviceDate must be midnight in the agency timezone")
	assert.NotEqual(t, refTime.UnixMilli(), vehicle.TripStatus.ServiceDate.UnixMilli(),
		"serviceDate must not be the raw reference timestamp")
}

// TestVehiclesForAgencyHandler_IncludeReferencesFalse verifies that
// includeReferences=false empties the references block while keeping the list.
func TestVehiclesForAgencyHandler_IncludeReferencesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockAddVehicleWithOptions("v_refs_false", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	params := url.Values{"includeReferences": {"false"}}
	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, params))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.List, "list must still be populated when includeReferences=false")

	refs := model.Data.References
	assert.Empty(t, refs.Agencies, "agencies should be empty when includeReferences=false")
	assert.Empty(t, refs.Routes, "routes should be empty when includeReferences=false")
	assert.Empty(t, refs.Trips, "trips should be empty when includeReferences=false")
	assert.Empty(t, refs.Stops, "stops should be empty when includeReferences=false")
	assert.Empty(t, refs.Situations, "situations should be empty when includeReferences=false")
}

// TestVehiclesForAgencyHandler_IncludeReferencesDefault verifies that references
// are populated when includeReferences is absent or explicitly true.
func TestVehiclesForAgencyHandler_IncludeReferencesDefault(t *testing.T) {
	tests := []struct {
		name   string
		params []url.Values
	}{
		{"absent", nil},
		{"explicit true", []url.Values{{"includeReferences": {"true"}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			trip := mustGetTrip(t, api)
			api.GtfsManager.MockAddVehicleWithOptions("v_refs_default", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

			_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID, tc.params...))

			assert.NotEmpty(t, model.Data.References.Agencies,
				"agencies should be populated when includeReferences is true/absent")
		})
	}
}

// vehiclesRealTimeDataClock is pinned just past the latest timestamp in
// testdata/raba-vehicle-positions.pb (2025-06-08 21:08:26 UTC) so vehicles fall
// inside the handler's 15-minute stale-vehicle window. With clock.RealClock{},
// the .pb data is hours/days stale and every vehicle is filtered out — defeating
// the point of the test.
var vehiclesRealTimeDataClock = time.Date(2025, 6, 8, 21, 10, 0, 0, time.UTC)

// TestVehiclesForAgencyHandlerWithRealTimeData verifies that .pb file loading
// integrates with the handler end-to-end: vehicles parse, get filtered by the
// stale-vehicle window, and pass the handler's per-vehicle validation.
func TestVehiclesForAgencyHandlerWithRealTimeData(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(vehiclesRealTimeDataClock))
	defer cleanup()

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
	require.NotEmpty(t, model.Data.List, "expected real-time vehicles when clock is inside the .pb fixture window")

	validStatuses := []string{"INCOMING_AT", "STOPPED_AT", "IN_TRANSIT_TO", "SCHEDULED", ""}
	validPhases := []string{"approaching", "stopped", "in_progress", "scheduled", ""}
	for i, vehicle := range model.Data.List {
		assert.NotEmpty(t, vehicle.VehicleID, "list[%d].vehicleId", i)
		assert.Contains(t, validStatuses, vehicle.Status, "list[%d].status", i)
		assert.Contains(t, validPhases, vehicle.Phase, "list[%d].phase", i)
		if vehicle.TripStatus != nil {
			assert.NotEmpty(t, vehicle.TripID, "list[%d].tripId should be non-empty when tripStatus is present", i)
			assert.NotEmpty(t, vehicle.TripStatus.ActiveTripID, "list[%d].tripStatus.activeTripId", i)
			assert.GreaterOrEqual(t, vehicle.TripStatus.Orientation, float64(0), "list[%d].tripStatus.orientation >= 0", i)
			assert.LessOrEqual(t, vehicle.TripStatus.Orientation, float64(360), "list[%d].tripStatus.orientation <= 360", i)
		}
	}
}

// createTestApiWithRealTimeData creates a test API with real-time GTFS-RT data served
// from local .pb files.
func createTestApiWithRealTimeData(t testing.TB, c clock.Clock) (*RestAPI, func()) {
	t.Helper()
	tripUpdates, err := os.ReadFile(filepath.Join("../../testdata", "raba-trip-updates.pb"))
	require.NoError(t, err)
	return createTestApiWithTripUpdates(t, c, tripUpdates)
}

func createTestApiWithTripUpdates(t testing.TB, c clock.Clock, tripUpdates []byte) (*RestAPI, func()) {
	t.Helper()
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("/vehicle-positions", func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join("../../testdata", "raba-vehicle-positions.pb"))
		if err != nil {
			t.Logf("Failed to read vehicle positions file: %v", err)
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, err = w.Write(data)
		require.NoError(t, err)
	})
	mux.HandleFunc("/trip-updates", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, err := w.Write(tripUpdates)
		require.NoError(t, err)
	})

	server := httptest.NewServer(mux)

	gtfsConfig := gtfs.Config{
		GtfsURL:      filepath.Join("../../testdata", "raba.zip"),
		GTFSDataPath: ":memory:",
		RTFeeds: []gtfs.RTFeedConfig{
			{
				ID:                  "test-feed",
				TripUpdatesURL:      server.URL + "/trip-updates",
				VehiclePositionsURL: server.URL + "/vehicle-positions",
				RefreshInterval:     30,
				Enabled:             true,
			},
		},
	}

	gtfsManager, err := gtfs.InitGTFSManager(ctx, gtfsConfig)
	require.NoError(t, err)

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
		Clock:               c,
	}

	api := NewRestAPI(application)

	cleanup := func() {
		api.Shutdown()
		server.Close()
		gtfsManager.Shutdown(context.Background())
	}
	return api, cleanup
}

// findInterliningScenario returns a nominal trip, the trip executing at the
// returned reference time, and that reference time, for a block in the fixture
// where the two trips differ. It prefers a cross-route scenario so route-level
// behaviour is exercised, falling back to any interlining.
func findInterliningScenario(t *testing.T, api *RestAPI) (string, string, time.Time) {
	t.Helper()
	ctx := context.Background()

	// The handler resolves reference time in the agency's timezone, so the test
	// must build reference times in the same location for the windows to line up.
	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, loc)

	formattedDate := serviceDate.Format("20060102")
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, formattedDate)
	require.NoError(t, err)
	trips, err := api.GtfsManager.GetTrips(ctx, 200)
	require.NoError(t, err)

	var nominalID, resolvedActiveID string
	var refTime time.Time
	var crossRoute bool
	seen := make(map[string]bool)
	for _, tr := range trips {
		row, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, tr.ID)
		if err != nil || !row.BlockID.Valid || row.BlockID.String == "" || seen[row.BlockID.String] {
			continue
		}
		seen[row.BlockID.String] = true
		ordered, err := api.GtfsManager.GtfsDB.Queries.GetTripsByBlockIDOrdered(ctx, gtfsdb.GetTripsByBlockIDOrderedParams{
			BlockID:    row.BlockID,
			ServiceIds: serviceIDs,
		})
		if err != nil || len(ordered) < 2 {
			continue
		}
		nominal := ordered[0]
		for _, candidate := range ordered[1:] {
			if !candidate.EarliestTime.Valid || !candidate.LatestTime.Valid {
				continue
			}
			midNs := (candidate.EarliestTime.Int64 + candidate.LatestTime.Int64) / 2
			rt := serviceDate.Add(time.Duration(midNs))
			got, _ := api.resolveActiveTripID(ctx, nominal.ID, rt)
			if got == nominal.ID {
				continue
			}
			// Record the first interlining scenario; upgrade to a cross-route one if found.
			gotRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, got)
			if err != nil {
				continue
			}
			isCrossRoute := row.RouteID != gotRow.RouteID
			if resolvedActiveID == "" || (isCrossRoute && !crossRoute) {
				nominalID, resolvedActiveID, refTime, crossRoute = nominal.ID, got, rt, isCrossRoute
			}
			if crossRoute {
				break
			}
		}
		if crossRoute {
			break
		}
	}
	require.NotEmpty(t, resolvedActiveID, "need an interlining scenario in test data")

	return nominalID, resolvedActiveID, refTime
}

// TestVehiclesForAgencyHandler_InterliningActiveTrip verifies that when a vehicle's
// nominal trip differs from the trip executing at the reference time (interlining),
// tripStatus.activeTripId reflects the executing trip and both trips appear in
// references.trips.
func TestVehiclesForAgencyHandler_InterliningActiveTrip(t *testing.T) {
	ctx := context.Background()

	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	nominalID, resolvedActiveID, refTime := findInterliningScenario(t, api)

	api.Clock = clock.NewMockClock(refTime)

	nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, nominalID)
	require.NoError(t, err)

	// Vehicle's GTFS-RT trip is the nominal trip.
	const vehicleID = "v_interlining"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, nominalID, nominalRow.RouteID, gtfs.MockVehicleOptions{Timestamp: &refTime})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)

	expectedActive := testdata.Raba.ID + "_" + resolvedActiveID
	expectedNominal := testdata.Raba.ID + "_" + nominalID
	assert.Equal(t, expectedActive, entry.TripStatus.ActiveTripID,
		"activeTripId must reflect the executing (interlined) trip")
	assert.Equal(t, expectedNominal, entry.TripID,
		"outer tripId must remain the nominal trip")
	assert.NotEqual(t, entry.TripID, entry.TripStatus.ActiveTripID,
		"interlining: activeTripId must differ from the outer tripId")

	// blockTripSequence must reflect the active (interlined) trip's position in the
	// block, not the nominal trip's — the two necessarily differ since they are
	// distinct trips in the same ordered block.
	expectedSeq, ok := api.blockTripSequence(ctx, resolvedActiveID, refTime)
	require.True(t, ok, "expected the active trip to have a resolvable block sequence")
	assert.Equal(t, expectedSeq, entry.TripStatus.BlockTripSequence,
		"blockTripSequence must reflect the active trip's position in the block, not the nominal trip's")

	nominalSeq, nominalOk := api.blockTripSequence(ctx, nominalID, refTime)
	require.True(t, nominalOk, "expected the nominal trip to have a resolvable block sequence")
	assert.NotEqual(t, nominalSeq, entry.TripStatus.BlockTripSequence,
		"blockTripSequence must differ from the nominal trip's own position when interlining is in play")

	activeRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, resolvedActiveID)
	require.NoError(t, err)
	expectedNominalRoute := testdata.Raba.ID + "_" + nominalRow.RouteID
	expectedActiveRoute := testdata.Raba.ID + "_" + activeRow.RouteID

	// Both trips must appear in references.trips with the correct routeId.
	refTrips := make(map[string]string) // trip id -> route id
	for _, tr := range model.Data.References.Trips {
		refTrips[tr.ID] = tr.RouteID
	}
	require.Contains(t, refTrips, expectedNominal, "nominal trip must be in references.trips")
	require.Contains(t, refTrips, expectedActive, "active trip must be in references.trips")
	assert.Equal(t, expectedNominalRoute, refTrips[expectedNominal],
		"nominal trip reference must carry its routeId")
	assert.Equal(t, expectedActiveRoute, refTrips[expectedActive],
		"active trip reference must carry its routeId")

	// Both referenced routes must appear in references.routes.
	refRouteIDs := make(map[string]bool)
	for _, rt := range model.Data.References.Routes {
		refRouteIDs[rt.ID] = true
	}
	assert.True(t, refRouteIDs[expectedNominalRoute], "nominal route must be in references.routes")
	assert.True(t, refRouteIDs[expectedActiveRoute], "active route must be in references.routes")
}

// TestVehiclesForAgencyHandler_InterliningKeepsNominalTripSituations verifies that
// an alert informed about the nominal trip still reaches the entry when the vehicle
// is interlined onto another trip. The response reports the nominal trip as tripId,
// so a rider tracking it would otherwise lose the alert that applies to it.
func TestVehiclesForAgencyHandler_InterliningKeepsNominalTripSituations(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	nominalID, resolvedActiveID, refTime := findInterliningScenario(t, api)
	api.Clock = clock.NewMockClock(refTime)

	nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), nominalID)
	require.NoError(t, err)

	const alertID = "alert-nominal-trip-interlining"
	situationID := utils.FormCombinedID(testdata.Raba.ID, alertID)
	// MockAddAlert must precede MockAddVehicleWithOptions: it triggers rebuildMergedRealtimeLocked,
	// which rebuilds realTimeVehicles from feedVehicles (empty), wiping any vehicle added first.
	api.GtfsManager.MockAddAlert("feed-0", gogtfs.Alert{
		ID: alertID,
		InformedEntities: []gogtfs.AlertInformedEntity{
			{TripID: &gogtfs.TripID{ID: nominalID}},
		},
	})

	const vehicleID = "v_interlining_situation"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, nominalID, nominalRow.RouteID, gtfs.MockVehicleOptions{Timestamp: &refTime})

	// The alert is scoped to the nominal trip alone, so resolving from the active
	// trip cannot reach it and the assertions below pin the nominal path itself.
	require.NotEmpty(t, api.GtfsManager.GetAlertsByIDs(nominalID, "", ""),
		"seeded alert is not visible for the nominal trip")
	require.Empty(t, api.GtfsManager.GetAlertsByIDs(resolvedActiveID, "", ""),
		"seeded alert must not be reachable from the active trip")

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	require.NotEqual(t, entry.TripID, entry.TripStatus.ActiveTripID,
		"interlining: activeTripId must differ from the outer tripId")

	assert.Contains(t, entry.TripStatus.SituationIDs, situationID,
		"nominal trip's alert must stay on the entry when interlined")

	situationIDs := make([]string, 0, len(model.Data.References.Situations))
	for _, situation := range model.Data.References.Situations {
		situationIDs = append(situationIDs, situation.ID)
	}
	assert.Contains(t, situationIDs, situationID,
		"nominal trip's alert must appear in references.situations")
}

// TestVehiclesForAgencyHandler_InterlinedAcrossRoutes drives an interlining
// scenario whose two trips run on different routes. No block in the RABA
// fixture spans two routes, so findInterliningScenario always settles for a
// same-route block, which leaves the nominal and active route identical and
// every route-level assertion in TestVehiclesForAgencyHandler_InterliningActiveTrip
// satisfied by one entry. The block here is synthetic so the routes really differ.
func TestVehiclesForAgencyHandler_InterlinedAcrossRoutes(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := t.Context()

	routes := mustGetRoutes(t, api)
	require.GreaterOrEqual(t, len(routes), 2, "need two routes in the fixture")
	nominalRouteID, activeRouteID := routes[0].ID, routes[1].ID
	require.NotEqual(t, nominalRouteID, activeRouteID,
		"the two trips must run on different routes or this test proves nothing")

	loc, err := time.LoadLocation(testdata.Raba.Timezone)
	require.NoError(t, err)
	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, loc)
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, serviceDate.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs, "need an active RABA service on the chosen date")

	blockID := nulls.String("xroute-block")
	_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:               "xroute-nominal",
		RouteID:          nominalRouteID,
		ServiceID:        serviceIDs[0],
		BlockID:          blockID,
		MinArrivalTime:   nulls.Int64(8 * int64(time.Hour)),
		MaxDepartureTime: nulls.Int64(8*int64(time.Hour) + int64(30*time.Minute)),
	})
	require.NoError(t, err)

	_, err = api.GtfsManager.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:               "xroute-active",
		RouteID:          activeRouteID,
		ServiceID:        serviceIDs[0],
		BlockID:          blockID,
		MinArrivalTime:   nulls.Int64(10 * int64(time.Hour)),
		MaxDepartureTime: nulls.Int64(10*int64(time.Hour) + int64(30*time.Minute)),
	})
	require.NoError(t, err)

	refTime := time.Date(2024, 11, 4, 10, 15, 0, 0, loc)
	api.Clock = clock.NewMockClock(refTime)

	const alertID = "alert-active-route-xroute"
	situationID := utils.FormCombinedID(testdata.Raba.ID, alertID)
	informedRoute := activeRouteID
	// MockAddAlert must precede MockAddVehicleWithOptions: it triggers rebuildMergedRealtimeLocked,
	// which rebuilds realTimeVehicles from feedVehicles (empty), wiping any vehicle added first.
	api.GtfsManager.MockAddAlert("feed-0", gogtfs.Alert{
		ID: alertID,
		InformedEntities: []gogtfs.AlertInformedEntity{
			{RouteID: &informedRoute},
		},
	})

	const vehicleID = "v_xroute"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "xroute-nominal", nominalRouteID, gtfs.MockVehicleOptions{Timestamp: &refTime})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	require.Equal(t, utils.FormCombinedID(testdata.Raba.ID, "xroute-active"), entry.TripStatus.ActiveTripID,
		"the block's later trip runs at the reference time, so it is the active one")

	refRouteIDs := make(map[string]bool, len(model.Data.References.Routes))
	for _, route := range model.Data.References.Routes {
		refRouteIDs[route.ID] = true
	}
	assert.True(t, refRouteIDs[utils.FormCombinedID(testdata.Raba.ID, nominalRouteID)],
		"the nominal route must be in references.routes")
	assert.True(t, refRouteIDs[utils.FormCombinedID(testdata.Raba.ID, activeRouteID)],
		"the active trip's own route must be in references.routes")

	assert.Contains(t, entry.TripStatus.SituationIDs, situationID,
		"an alert on the active trip's route must reach the entry")
}

// TestAddRouteReference verifies a gtfsdb.Route is keyed by its combined
// agencyID_routeID and its nullable fields are mapped through.
func TestAddRouteReference(t *testing.T) {
	routeRefs := make(map[string]models.Route)
	addRouteReference(routeRefs, gtfsdb.Route{
		ID:        "R1",
		AgencyID:  "40",
		ShortName: nulls.String("10"),
		LongName:  nulls.String("Downtown"),
		Type:      3,
		Color:     nulls.String("FF0000"),
	})

	ref, ok := routeRefs["40_R1"]
	require.True(t, ok, "route must be keyed by combined agencyID_routeID")
	assert.Equal(t, "40_R1", ref.ID)
	assert.Equal(t, "40", ref.AgencyID)
	assert.Equal(t, "10", ref.ShortName)
	assert.Equal(t, "Downtown", ref.LongName)
	assert.Equal(t, "FF0000", ref.Color)
	assert.Equal(t, "", ref.TextColor, "unset nullable fields map to empty string")
}

// firstStopOnTripWithShape returns a trip usable for a tripStatus test together with
// the coordinates of its first stop, so a mock vehicle can be placed somewhere the
// shape projection has real work to do.
//
// Every condition here is one the distance fields depend on, and the shared fixture
// this package reuses carries trips from other tests that fail one or another of
// them: a shape_id with no shapes rows behind it, or a service that is not running on
// the date the caller asked for. Picking one of those leaves the distances at zero.
func firstStopOnTripWithShape(t testing.TB, api *RestAPI, serviceDate time.Time) (tripID string, lat, lon float64) {
	t.Helper()
	ctx := context.Background()

	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(
		ctx, serviceDate.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, activeServiceIDs, "fixture should have service on %s", serviceDate.Format("20060102"))

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(activeServiceIDs)), ",")
	args := make([]any, 0, len(activeServiceIDs))
	for _, id := range activeServiceIDs {
		args = append(args, id)
	}

	err = api.GtfsManager.GtfsDB.DB.QueryRowContext(ctx,
		`SELECT t.id, s.lat, s.lon
		   FROM trips t
		   JOIN stop_times st ON st.trip_id = t.id
		   JOIN stops s ON s.id = st.stop_id
		  WHERE t.shape_id IS NOT NULL AND t.shape_id != ''
		    AND (SELECT COUNT(*) FROM shapes WHERE shape_id = t.shape_id) >= 2
		    AND t.service_id IN (`+placeholders+`)
		  ORDER BY t.id, st.stop_sequence
		  LIMIT 1`, args...,
	).Scan(&tripID, &lat, &lon)
	require.NoError(t, err, "fixture should contain a trip with a populated shape and active service")
	return tripID, lat, lon
}

// tripStatusSpecFieldsFiles is a one-trip feed with a block and a populated shape,
// tracing an L east then north. It stands on its own rather than using the shared
// RABA fixture because the distance fields come from the block snapshot, and other
// tests in this package add trips to RABA's blocks, which leaves those fields at
// zero depending on what else has run.
func tripStatusSpecFieldsFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"TA,Spec Transit,https://spec.test,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R1,TA,1,Spec Route,3\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"P1,First,40.000,-122.000\n" +
			"P2,Second,40.000,-121.990\n" +
			"P3,Third,40.010,-121.980\n" +
			"P4,Fourth,40.020,-121.980\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"WD,1,1,1,1,1,0,0,20250101,20251231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,shape_id,block_id\n" +
			"R1,WD,T1,Outbound,SH1,B1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence,shape_dist_traveled\n" +
			"T1,12:00:00,12:00:00,P1,1,0\n" +
			"T1,12:10:00,12:10:00,P2,2,900\n" +
			"T1,12:20:00,12:20:00,P3,3,2000\n" +
			"T1,12:30:00,12:30:00,P4,4,3000\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence,shape_dist_traveled\n" +
			"SH1,40.000,-122.000,1,0\n" +
			"SH1,40.000,-121.995,2,450\n" +
			"SH1,40.000,-121.990,3,900\n" +
			"SH1,40.005,-121.985,4,1400\n" +
			"SH1,40.010,-121.980,5,2000\n" +
			"SH1,40.015,-121.980,6,2500\n" +
			"SH1,40.020,-121.980,7,3000\n",
	}
}

// The spec defines these tripStatus fields and this handler left every one of them at
// its zero value, because it built tripStatus inline instead of going through the
// builder the other real-time endpoints use (#1195).
func TestVehiclesForAgencyHandler_TripStatusSpecFields(t *testing.T) {
	// A Monday inside the fixture's service period, mid-trip. The handler resolves
	// its reference time in the agency's timezone, so the clock has to be built
	// there or the trip has not started yet in service terms.
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2025, 6, 2, 12, 15, 0, 0, loc)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
		"tripstatus-spec-fields.zip", tripStatusSpecFieldsFiles())
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// A trip update running 120s late, so scheduleDeviation and the stop offsets
	// have a real value to carry rather than zero. Trips go in before the vehicle,
	// since both are published under the same synthetic feed.
	delay := 120 * time.Second
	targetStopID, targetSequence := "P3", uint32(3)
	api.GtfsManager.SetRealTimeTripsForTest([]gogtfs.Trip{{
		ID: gogtfs.TripID{ID: "T1"},
		StopTimeUpdates: []gogtfs.StopTimeUpdate{{
			StopID:       &targetStopID,
			StopSequence: &targetSequence,
			Arrival:      &gogtfs.StopTimeEvent{Delay: &delay},
			Departure:    &gogtfs.StopTimeEvent{Delay: &delay},
		}},
	}})

	const vehicleID = "v_spec_fields"
	// Parked at the third stop, past the turn, so the projection has real work.
	vehicleLat, vehicleLon := float32(40.010), float32(-121.980)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "T1", "R1", gtfs.MockVehicleOptions{
		Position: &gogtfs.Position{Latitude: &vehicleLat, Longitude: &vehicleLon},
		// Matching the clock keeps the vehicle fresh, so the real-time branch runs
		// and predicted comes back true.
		Timestamp: &now,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("TA"))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	status := entry.TripStatus

	// The fixture is fully determined, so these are exact. At 12:15 the vehicle sits
	// between P2 (12:10) and P3 (12:20), and the 120s deviation pushes both offsets
	// that much later than the schedule alone would put them.
	assert.Equal(t, "TA_P2", status.ClosestStop)
	assert.Equal(t, -180, status.ClosestStopTimeOffset, "P2 was due 300s ago, running 120s late")
	assert.Equal(t, "TA_P3", status.NextStop)
	assert.Equal(t, 420, status.NextStopTimeOffset, "P3 is due in 300s, running 120s late")
	assert.Equal(t, 120, status.ScheduleDeviation, "comes from the trip update")

	// Distances are derived from the shape, so they are compared with a tolerance
	// rather than pinned to the last decimal.
	assert.InDelta(t, 3364.43, status.TotalDistanceAlongTrip, 1.0, "the shape's full length")
	assert.InDelta(t, 2252.13, status.DistanceAlongTrip, 1.0, "the vehicle's position along the shape")
	assert.InDelta(t, 1272.01, status.ScheduledDistanceAlongTrip, 1.0, "where the schedule alone would put it")

	assert.True(t, status.Predicted, "a fresh vehicle is real-time tracked")
	assert.False(t, status.Scheduled, "scheduled must stay the inverse of predicted")

	// The stop-relative fields are useless to a client if the IDs they name are not
	// dereferenceable, which is why #1195 asks for them in references.stops.
	referencedStops := make(map[string]struct{}, len(model.Data.References.Stops))
	for _, stop := range model.Data.References.Stops {
		referencedStops[stop.ID] = struct{}{}
	}
	assert.Contains(t, referencedStops, status.ClosestStop, "closestStop must appear in references.stops")
	assert.Contains(t, referencedStops, status.NextStop, "nextStop must appear in references.stops")

	// A stop reference lists the routes serving it, so those must resolve too.
	referencedRoutes := make(map[string]struct{}, len(model.Data.References.Routes))
	for _, route := range model.Data.References.Routes {
		referencedRoutes[route.ID] = struct{}{}
	}
	for _, stop := range model.Data.References.Stops {
		for _, routeID := range stop.RouteIDs {
			assert.Contains(t, referencedRoutes, routeID,
				"route %s named by stop %s must appear in references.routes", routeID, stop.ID)
		}
	}
}

// This endpoint uses the reported GPS position and timestamp in tripStatus.
func TestVehiclesForAgencyHandler_KeepsEndpointOwnedStatusFields(t *testing.T) {
	now := time.Date(2024, 11, 4, 12, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	tripID, lat, lon := firstStopOnTripWithShape(t, api, now)
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripID)
	require.NoError(t, err)

	const vehicleID = "v_reported_position"
	vehicleLat, vehicleLon := float32(lat), float32(lon)
	timestamp := now.Add(-5 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripID, trip.RouteID, gtfs.MockVehicleOptions{
		Position:  &gogtfs.Position{Latitude: &vehicleLat, Longitude: &vehicleLon},
		Timestamp: &timestamp,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)
	status := entry.TripStatus

	assert.InDelta(t, lat, status.Position.Lat, 0.0001, "tripStatus.position must stay the reported GPS position")
	assert.InDelta(t, lon, status.Position.Lon, 0.0001, "tripStatus.position must stay the reported GPS position")
	require.NotNil(t, entry.Location)
	assert.InDelta(t, entry.Location.Lat, status.Position.Lat, 0.0001,
		"tripStatus.position must agree with the entry's own location")

	assert.Equal(t, entry.Status, status.Status, "status is mirrored from the entry")
	assert.Equal(t, entry.Phase, status.Phase, "phase is mirrored from the entry")
	assert.Equal(t, timestamp.UnixMilli(), status.LastUpdateTime.Time.UnixMilli(),
		"lastUpdateTime comes from the vehicle timestamp")
}

func TestVehiclesForAgencyHandler_InterlinedTripOmittedWhenStale(t *testing.T) {
	ctx := context.Background()
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	nominalID, resolvedActiveID, refTime := findInterliningScenario(t, api)
	require.NotEqual(t, nominalID, resolvedActiveID, "need a vehicle whose active trip differs")
	api.Clock = clock.NewMockClock(refTime)

	nominalRow, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, nominalID)
	require.NoError(t, err)

	const vehicleID = "v_interlined_staleness"
	entryFor := func(t *testing.T, timestamp time.Time) *models.VehicleStatus {
		t.Helper()
		api.GtfsManager.MockResetRealTimeData()
		ts := timestamp
		api.GtfsManager.MockAddVehicleWithOptions(vehicleID, nominalID, nominalRow.RouteID,
			gtfs.MockVehicleOptions{Timestamp: &ts})

		_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
		entry := findVehicleStatusByID(model.Data.List, vehicleID)
		require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
		return entry
	}

	fresh := entryFor(t, refTime)
	require.NotNil(t, fresh.TripStatus)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, nominalID), fresh.TripID)
	assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, resolvedActiveID), fresh.TripStatus.ActiveTripID)

	stale := entryFor(t, refTime.Add(-2*time.Hour))
	assert.Empty(t, stale.TripID)
	assert.Nil(t, stale.TripStatus)
}

// A feed without bearings is common (Puget Sound's agency 40 feed has none), and
// the other real-time endpoints infer the heading from the shape for it. This one
// left orientation at 0, which reads as East, and dropped lastKnownLocation (#2483).
func TestVehiclesForAgencyHandler_OrientationAndLastKnownLocationWithoutBearing(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2025, 6, 2, 12, 15, 0, 0, loc)

	// Halfway along the shape's north-east leg, between its 4th and 5th points.
	vehicleLat, vehicleLon := float32(40.0075), float32(-121.9825)

	statusFor := func(t *testing.T, opts gtfs.MockVehicleOptions) (*models.TripStatus, *models.TripStatus) {
		t.Helper()
		api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
			"tripstatus-spec-fields.zip", tripStatusSpecFieldsFiles())
		t.Cleanup(api.Shutdown)
		t.Cleanup(api.GtfsManager.MockResetRealTimeData)

		const vehicleID = "v_no_bearing"
		opts.Position.Latitude, opts.Position.Longitude = &vehicleLat, &vehicleLon
		api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "T1", "R1", opts)

		_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("TA"))
		entry := findVehicleStatusByID(model.Data.List, vehicleID)
		require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")

		_, details := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/TA_T1.json?key=TEST")
		require.NotNil(t, details.Data.Entry.Status)
		return entry.TripStatus, details.Data.Entry.Status
	}

	t.Run("fresh vehicle without bearing", func(t *testing.T) {
		status, tripDetails := statusFor(t, gtfs.MockVehicleOptions{
			Position:  &gogtfs.Position{},
			Timestamp: &now,
		})

		require.NotNil(t, status)
		assert.InDelta(t, 45.0, status.Orientation, 0.0001, "heading of the north-east leg, inferred from the shape")
		assert.InDelta(t, tripDetails.Orientation, status.Orientation, 0.0001, "must match trip-details for the same vehicle")

		require.NotNil(t, status.LastKnownLocation, "lastKnownLocation must be set for a fresh vehicle")
		assert.InDelta(t, float64(vehicleLat), status.LastKnownLocation.Lat, 0.0001)
		assert.InDelta(t, float64(vehicleLon), status.LastKnownLocation.Lon, 0.0001)
	})

	t.Run("fresh vehicle with bearing keeps the converted bearing", func(t *testing.T) {
		bearing := float32(180) // due south, which the shape never heads
		status, _ := statusFor(t, gtfs.MockVehicleOptions{
			Position:  &gogtfs.Position{Bearing: &bearing},
			Timestamp: &now,
		})

		require.NotNil(t, status)
		assert.InDelta(t, 270.0, status.Orientation, 0.0001, "GTFS bearing 180 is OBA orientation 270")
		require.NotNil(t, status.LastKnownLocation, "lastKnownLocation does not depend on the bearing")
		assert.InDelta(t, float64(vehicleLat), status.LastKnownLocation.Lat, 0.0001)
		assert.InDelta(t, float64(vehicleLon), status.LastKnownLocation.Lon, 0.0001)
	})

	t.Run("stale vehicle without bearing has no trip status", func(t *testing.T) {
		stale := now.Add(-2 * time.Hour)
		status, _ := statusFor(t, gtfs.MockVehicleOptions{
			Position:  &gogtfs.Position{},
			Timestamp: &stale,
		})

		assert.Nil(t, status)
	})
}

// sharedStopTwoAgencyFiles adds a second agency whose route also serves P3, the stop
// the vehicle's nextStop points at, so the stop reference lists a route belonging to
// an agency other than the one requested.
func sharedStopTwoAgencyFiles() map[string]string {
	files := tripStatusSpecFieldsFiles()
	files["agency.txt"] += "TB,Other Transit,https://other.test,America/Los_Angeles\n"
	files["routes.txt"] += "R2,TB,2,Other Route,3\n"
	files["trips.txt"] += "R2,WD,T2,Other Outbound,,\n"
	files["stop_times.txt"] += "T2,13:00:00,13:00:00,P3,1,\n" +
		"T2,13:10:00,13:10:00,P4,2,\n"
	return files
}

// Stops are shared between agencies, so pulling the stops' routes into
// references.routes can introduce a route whose agencyId is not the requested one.
// That agency has to be referenced too, or the route entries point at an agency that
// is not in the response. Java does the same: vehicles-for-agency/1 on Puget Sound
// returns agencies 1, 40, 29 and 23 because its stops list other operators' routes.
func TestVehiclesForAgencyHandler_ReferencesAgenciesOfSharedStopRoutes(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2025, 6, 2, 12, 15, 0, 0, loc)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
		"shared-stop-two-agency.zip", sharedStopTwoAgencyFiles())
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const vehicleID = "v_shared_stop"
	vehicleLat, vehicleLon := float32(40.010), float32(-121.980)
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "T1", "R1", gtfs.MockVehicleOptions{
		Position:  &gogtfs.Position{Latitude: &vehicleLat, Longitude: &vehicleLon},
		Timestamp: &now,
	})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("TA"))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
	require.NotNil(t, entry.TripStatus)

	// The premise: a referenced stop really does list the other agency's route.
	routesByStop := make(map[string][]string, len(model.Data.References.Stops))
	for _, stop := range model.Data.References.Stops {
		routesByStop[stop.ID] = stop.RouteIDs
	}
	require.Contains(t, routesByStop, "TA_P3")
	require.Contains(t, routesByStop["TA_P3"], "TB_R2",
		"the shared stop should list the second agency's route")

	referencedRoutes := make(map[string]struct{}, len(model.Data.References.Routes))
	for _, route := range model.Data.References.Routes {
		referencedRoutes[route.ID] = struct{}{}
	}
	assert.Contains(t, referencedRoutes, "TB_R2", "the shared stop's route must be referenced")

	referencedAgencies := make(map[string]struct{}, len(model.Data.References.Agencies))
	for _, agency := range model.Data.References.Agencies {
		referencedAgencies[agency.ID] = struct{}{}
	}
	assert.Contains(t, referencedAgencies, "TA", "the requested agency")
	assert.Contains(t, referencedAgencies, "TB",
		"an agency owning a referenced route must itself be referenced")

	// Every route named anywhere in references must resolve to a referenced agency.
	for _, route := range model.Data.References.Routes {
		assert.Contains(t, referencedAgencies, route.AgencyID,
			"route %s names agency %s, which must be referenced", route.ID, route.AgencyID)
	}
}

// TestVehiclesForAgencyHandler_PastMidnightTripUsesPreviousServiceDate checks
// that a vehicle on a trip from the previous service day, still running after
// midnight, reports that day's service date, block trip sequence and next stop,
// also when it is running late and its scheduled window has already ended.
// Each service has no trips on the current day, so today's date gives -1.
func TestVehiclesForAgencyHandler_PastMidnightTripUsesPreviousServiceDate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timezone string
		days     string // calendar.txt monday..sunday
		date     servicedate.Date
		minutes  int // minutes past midnight on the day after date
		noBlock  bool
		wantSeq  int
		wantNext string
	}{
		{"weekday service on Saturday", "UTC", "1,1,1,1,1,0,0", servicedate.New(2024, time.June, 7), 10, false, 0, tripsForRouteStop2ID},
		{"running late after its last stop time", "UTC", "1,1,1,1,1,0,0", servicedate.New(2024, time.June, 7), 25, false, 0, ""},
		{"no block", "UTC", "1,1,1,1,1,0,0", servicedate.New(2024, time.June, 7), 10, true, 0, tripsForRouteStop2ID},
		// Chile's clocks go from 00:00 to 01:00 on 2026-09-06, so that Sunday has no 00:10.
		{"previous day skips midnight", "America/Santiago", "0,0,0,0,0,0,1", servicedate.New(2026, time.September, 6), 10, false, 0, tripsForRouteStop2ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.timezone)
			require.NoError(t, err)

			files := basicTripsForRouteFiles()
			files["agency.txt"] = "agency_id,agency_name,agency_url,agency_timezone\n" +
				tripsForRouteAgencyID + ",Test Agency,http://example.com," + tc.timezone + "\n"
			files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
				"tfr-svc," + tc.days + ",20240101,20991231\n"
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				tripsForRouteTripID + ",23:55:00,23:55:00," + tripsForRouteStop1ID + ",1\n" +
				tripsForRouteTripID + ",24:20:00,24:20:00," + tripsForRouteStop2ID + ",2\n"

			if tc.noBlock {
				files["trips.txt"] = "route_id,service_id,trip_id\n" +
					tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "\n"
			}

			// The trip is scheduled from 23:55 to 24:20.
			now := tc.date.AddDays(1).Midnight(loc).Add(time.Duration(tc.minutes) * time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "past-midnight.zip", files)
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			const vehicleID = "v_past_midnight"
			api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripsForRouteTripID, tripsForRouteRouteID, gtfs.MockVehicleOptions{})

			_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(tripsForRouteAgencyID))
			entry := findVehicleStatusByID(model.Data.List, vehicleID)
			require.NotNil(t, entry, "mock vehicle not returned by VehiclesForAgencyID")
			require.NotNil(t, entry.TripStatus)

			assert.Equal(t, tc.date.Midnight(loc).UnixMilli(), entry.TripStatus.ServiceDate.UnixMilli(),
				"serviceDate must be the day the trip started")
			assert.Equal(t, tc.wantSeq, entry.TripStatus.BlockTripSequence,
				"the block trip sequence must be looked up on the previous day's services")
			if tc.wantNext == "" {
				assert.Empty(t, entry.TripStatus.NextStop)
				return
			}
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, tc.wantNext), entry.TripStatus.NextStop)
			assert.Equal(t, 600, entry.TripStatus.NextStopTimeOffset)
		})
	}
}

// TestVehiclesForAgencyUsesVehicleStartDate checks that a vehicle whose trip
// names a start_date is reported on that day's trip instance, as
// trip-for-vehicle reports it. The trip runs only on Saturdays, just after
// midnight; on Friday at 23:55 the schedule alone would place it on Friday.
func TestVehiclesForAgencyUsesVehicleStartDate(t *testing.T) {
	friday := time.Date(2025, 6, 13, 23, 55, 0, 0, time.UTC)
	saturday := time.Date(2025, 6, 14, 0, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(friday), "start-date-trip.zip", map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\ne,Early,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\nr,e,E1,Early,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"sat,0,0,0,0,0,1,0,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id\nr,sat,early\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\ns1,A,47.60,-122.33\ns2,B,47.70,-122.32\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"early,00:10:00,00:10:00,s1,1\nearly,00:50:00,00:50:00,s2,2\n",
	})
	api.GtfsManager.MockSetAgencyVehicles("_test", "e", []gogtfs.Vehicle{{
		ID:        &gogtfs.VehicleID{ID: "v1"},
		Trip:      &gogtfs.Trip{ID: gogtfs.TripID{ID: "early", RouteID: "r", HasStartDate: true, StartDate: saturday}},
		Timestamp: &friday,
	}})

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("e"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	status := model.Data.List[0].TripStatus
	require.NotNil(t, status)
	assert.Equal(t, saturday.UnixMilli(), status.ServiceDate.UnixMilli(), "serviceDate follows the vehicle's start_date")
	assert.Equal(t, "e_early", status.ActiveTripID)

	resp, tripForVehicle := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-for-vehicle/e_v1.json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, tripForVehicle.Data.Entry.ServiceDate.UnixMilli(), status.ServiceDate.UnixMilli(),
		"vehicles-for-agency and trip-for-vehicle agree on the service date")
}

// TestVehiclesForAgencyStartDateResolvesInterlinedTrip checks that with a
// start_date the trip actually running is still found in the same day's block:
// the vehicle reports the block's first trip while running its second.
func TestVehiclesForAgencyStartDateResolvesInterlinedTrip(t *testing.T) {
	saturday := time.Date(2025, 6, 14, 0, 0, 0, 0, time.UTC)
	now := time.Date(2025, 6, 14, 1, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "start-date-block.zip", map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\ne,Early,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\nr,e,E1,Early,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"sat,0,0,0,0,0,1,0,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\nr,sat,first,b1\nr,sat,second,b1\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\ns1,A,47.60,-122.33\ns2,B,47.70,-122.32\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"first,00:10:00,00:10:00,s1,1\nfirst,00:50:00,00:50:00,s2,2\n" +
			"second,01:00:00,01:00:00,s2,1\nsecond,01:40:00,01:40:00,s1,2\n",
	})
	api.GtfsManager.MockSetAgencyVehicles("_test", "e", []gogtfs.Vehicle{{
		ID:        &gogtfs.VehicleID{ID: "v1"},
		Trip:      &gogtfs.Trip{ID: gogtfs.TripID{ID: "first", RouteID: "r", HasStartDate: true, StartDate: saturday}},
		Timestamp: &now,
	}})

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("e"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	status := model.Data.List[0].TripStatus
	require.NotNil(t, status)
	assert.Equal(t, "e_second", status.ActiveTripID)
	assert.Equal(t, 1, status.BlockTripSequence)
	assert.Equal(t, saturday.UnixMilli(), status.ServiceDate.UnixMilli())
}

// TestVehiclesForAgencyStartDateBlocklessTripSharesBlockID checks that a
// blockless trip reported with a start_date uses the block named after its own
// ID (#1995), as it does without a start_date.
func TestVehiclesForAgencyStartDateBlocklessTripSharesBlockID(t *testing.T) {
	saturday := time.Date(2025, 6, 14, 0, 0, 0, 0, time.UTC)
	now := time.Date(2025, 6, 14, 1, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "start-date-blockless.zip", map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\ne,Early,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\nr,e,E1,Early,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"sat,0,0,0,0,0,1,0,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\nr,sat,b1,\nr,sat,second,b1\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\ns1,A,47.60,-122.33\ns2,B,47.70,-122.32\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"b1,00:10:00,00:10:00,s1,1\nb1,00:50:00,00:50:00,s2,2\n" +
			"second,01:00:00,01:00:00,s2,1\nsecond,01:40:00,01:40:00,s1,2\n",
	})
	api.GtfsManager.MockSetAgencyVehicles("_test", "e", []gogtfs.Vehicle{{
		ID:        &gogtfs.VehicleID{ID: "v1"},
		Trip:      &gogtfs.Trip{ID: gogtfs.TripID{ID: "b1", RouteID: "r", HasStartDate: true, StartDate: saturday}},
		Timestamp: &now,
	}})

	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("e"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 1)
	status := model.Data.List[0].TripStatus
	require.NotNil(t, status)
	assert.Equal(t, "e_second", status.ActiveTripID)
	assert.Equal(t, saturday.UnixMilli(), status.ServiceDate.UnixMilli())
}

func TestVehiclesForAgency_ActiveTripIDUsesRouteAgency(t *testing.T) {
	now := time.Date(2026, 1, 5, 8, 25, 0, 0, time.UTC)
	api := createTestApiWithFeedAndClock(t, models.GetFixturePath(t, "two-agency-block.zip"), clock.NewMockClock(now))

	// The vehicle reports Y's tB, but its block is still serving X's tA.
	api.GtfsManager.MockAddVehicleWithOptions("v1", "tB", "RY", gtfs.MockVehicleOptions{Timestamp: &now})
	resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("Y"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	vehicle := findVehicleStatusByID(model.Data.List, "v1")
	require.NotNil(t, vehicle)
	require.NotNil(t, vehicle.TripStatus)
	assert.Equal(t, "X_tA", vehicle.TripStatus.ActiveTripID)

	for _, trip := range model.Data.References.Trips {
		if trip.ID == "X_tA" {
			assert.Equal(t, "X_RX", trip.RouteID)
			return
		}
	}
	t.Fatal("references.trips is missing X_tA")
}

// A vehicle on its nominal trip keeps one ID for it, even when the feed's
// route_id names another agency's route.
func TestVehiclesForAgency_ActiveTripIDResolvesWithWrongRouteID(t *testing.T) {
	now := time.Date(2026, 1, 5, 8, 25, 0, 0, time.UTC)
	api := createTestApiWithFeedAndClock(t, models.GetFixturePath(t, "two-agency-block.zip"), clock.NewMockClock(now))

	api.GtfsManager.MockAddVehicleWithOptions("v1", "tA", "RY", gtfs.MockVehicleOptions{Timestamp: &now})
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("Y"))
	vehicle := findVehicleStatusByID(model.Data.List, "v1")
	require.NotNil(t, vehicle)
	require.NotNil(t, vehicle.TripStatus)

	tripIDs := make([]string, 0, len(model.Data.References.Trips))
	for _, trip := range model.Data.References.Trips {
		tripIDs = append(tripIDs, trip.ID)
	}
	assert.Contains(t, tripIDs, vehicle.TripStatus.ActiveTripID)
}

func mustGetTripWithFullReferenceFields(t testing.TB, api *RestAPI) gtfsdb.Trip {
	t.Helper()
	var tripID string
	err := api.GtfsManager.GtfsDB.DB.QueryRowContext(context.Background(), `
		SELECT id FROM trips
		WHERE block_id IS NOT NULL AND block_id != ''
		  AND shape_id IS NOT NULL AND shape_id != ''
		  AND trip_headsign IS NOT NULL AND trip_headsign != ''
		  AND service_id IS NOT NULL AND service_id != ''
		  AND direction_id IS NOT NULL
		LIMIT 1`).Scan(&tripID)
	require.NoError(t, err, "test data should contain a trip with full reference fields")
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripID)
	require.NoError(t, err)
	return trip
}

func TestVehiclesForAgencyHandler_FullTripReferences(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	trip := mustGetTripWithFullReferenceFields(t, api)
	const vehicleID = "v_full_trip_refs"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})

	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	require.NotNil(t, findVehicleStatusByID(model.Data.List, vehicleID),
		"mock vehicle not returned by VehiclesForAgencyID")

	agencyID := testdata.Raba.ID
	expectedID := utils.FormCombinedID(agencyID, trip.ID)
	tripRef := tripReferenceByID(t, model.Data.References.Trips, expectedID)

	assert.Equal(t, utils.FormCombinedID(agencyID, trip.RouteID), tripRef.RouteID)
	assert.Equal(t, utils.FormCombinedID(agencyID, trip.ServiceID), tripRef.ServiceID)
	assert.Equal(t, utils.FormCombinedID(agencyID, trip.BlockID.String), tripRef.BlockID)
	assert.Equal(t, utils.FormCombinedID(agencyID, trip.ShapeID.String), tripRef.ShapeID)
	assert.Equal(t, strconv.FormatInt(trip.DirectionID.Int64, 10), tripRef.DirectionID)
	assert.Equal(t, trip.TripHeadsign.String, tripRef.TripHeadsign)
}

func TestVehiclesForAgencyHandler_TripReferenceWheelchairAccessible(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTripWithFullReferenceFields(t, api)
	_, err := api.GtfsManager.GtfsDB.DB.ExecContext(context.Background(),
		"UPDATE trips SET wheelchair_accessible = 1 WHERE id = ?", trip.ID)
	require.NoError(t, err)
	trip, err = api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), trip.ID)
	require.NoError(t, err)

	const vehicleID = "v_trip_ref_wheelchair"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry)

	tripRef := tripReferenceByID(t, model.Data.References.Trips, entry.TripID)
	assert.Equal(t, models.Accessible, tripRef.WheelchairAccessible)
}

func tripReferenceByID(t testing.TB, references []models.Trip, id string) models.Trip {
	t.Helper()
	for _, trip := range references {
		if trip.ID == id {
			return trip
		}
	}
	require.FailNow(t, "trip reference not found", "id: %s", id)
	return models.Trip{}
}

func TestVehiclesForAgencyHandler_BlocklessTripReferenceUsesTripIDAsBlock(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.RealClock{})
	trip := mustGetTrip(t, api)
	_, err := api.GtfsManager.GtfsDB.DB.ExecContext(context.Background(),
		"UPDATE trips SET block_id = NULL WHERE id = ?", trip.ID)
	require.NoError(t, err)
	trip, err = api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), trip.ID)
	require.NoError(t, err)
	api.GtfsManager.MockAddVehicleWithOptions("v_blockless_ref", trip.ID, trip.RouteID, gtfs.MockVehicleOptions{})
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, "v_blockless_ref")
	require.NotNil(t, entry)
	ref := tripReferenceByID(t, model.Data.References.Trips, entry.TripID)
	assert.Equal(t, utils.FormBlockID(testdata.Raba.ID, "", trip.ID), ref.BlockID)
}

func TestVehiclesForAgencyHandler_MissingStaticTripKeepsStubReference(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.RealClock{})
	trip := mustGetTrip(t, api)
	const tripID = "added-trip-without-static-data"
	api.GtfsManager.MockAddVehicleWithOptions("v_missing_static_ref", tripID, trip.RouteID,
		gtfs.MockVehicleOptions{ScheduleRelationship: gtfsrt.TripDescriptor_ADDED})
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(testdata.Raba.ID))
	entry := findVehicleStatusByID(model.Data.List, "v_missing_static_ref")
	require.NotNil(t, entry)
	expectedID := utils.FormCombinedID(testdata.Raba.ID, tripID)
	assert.Equal(t, expectedID, entry.TripID)
	assert.Equal(t, expectedID, entry.TripStatus.ActiveTripID)
	assert.Equal(t, models.Trip{
		ID:      expectedID,
		RouteID: utils.FormCombinedID(testdata.Raba.ID, trip.RouteID),
	}, tripReferenceByID(t, model.Data.References.Trips, expectedID))
}

func TestVehiclesForAgencyHandler_InterlinedTripUsesRouteAgency(t *testing.T) {
	files := interlineFiles()
	files["agency.txt"] += "A2,Agency Two,http://example.com,UTC\n"
	files["routes.txt"] = strings.Replace(files["routes.txt"],
		"tfr-route-otr,"+tripsForRouteAgencyID+",", "tfr-route-otr,A2,", 1)
	now := time.Date(2024, time.January, 2, 12, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "cross-agency-interline.zip", files)
	api.GtfsManager.MockAddVehicleWithOptions("v_interlined_other_agency", "tfr-trip-a", tripsForRouteRouteID,
		gtfs.MockVehicleOptions{Timestamp: &now})
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(tripsForRouteAgencyID))
	entry := findVehicleStatusByID(model.Data.List, "v_interlined_other_agency")
	require.NotNil(t, entry)
	require.NotNil(t, entry.TripStatus)
	assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-a"), entry.TripID)
	assert.Equal(t, "A2_tfr-trip-b", entry.TripStatus.ActiveTripID)
	assert.Equal(t, entry.TripID, tripReferenceByID(t, model.Data.References.Trips, entry.TripID).ID)
	activeRef := tripReferenceByID(t, model.Data.References.Trips, "A2_tfr-trip-b")
	assert.Equal(t, "A2_tfr-route-otr", activeRef.RouteID)
	assert.Equal(t, "A2_tfr-svc", activeRef.ServiceID)
	assert.Equal(t, "A2_tfr-interline", activeRef.BlockID)
}
