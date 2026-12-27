package restapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// wideArrivalsWindow covers enough of arrivalsTestStopID's service to include
// trips on more than one block.
var wideArrivalsWindow = url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}

// errInjectedBlockLookup is the error failingBlockTripsDB returns.
var errInjectedBlockLookup = errors.New("injected block lookup failure")

// failingBlockTripsDB fails GetTripsByBlockID for one block, standing in for a
// database error in the vehicle lookup of that block's trips.
type failingBlockTripsDB struct {
	gtfsdb.DBTX
	blockID  sql.NullString
	failures atomic.Int32
}

func (db *failingBlockTripsDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: GetTripsByBlockID :many") && slices.Contains(args, any(db.blockID)) {
		db.failures.Add(1)
		return nil, errInjectedBlockLookup
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

// failBlockTripsLookup makes GetTripsByBlockID fail for blockID until the test
// ends, then restores the shared manager's queries.
func failBlockTripsLookup(t *testing.T, api *RestAPI, blockID string) *failingBlockTripsDB {
	t.Helper()
	original := api.GtfsManager.GtfsDB.Queries
	t.Cleanup(func() {
		api.GtfsManager.GtfsDB.Queries = original
		api.GtfsManager.InvalidateStaticReadCacheForTest()
	})

	failing := &failingBlockTripsDB{
		DBTX:    api.GtfsManager.GtfsDB.DB,
		blockID: sql.NullString{String: blockID, Valid: true},
	}
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(failing)
	api.GtfsManager.InvalidateStaticReadCacheForTest()
	return failing
}

// tripBlockID returns the block ID of a combined trip ID, or "" if the trip
// has no block.
func tripBlockID(t *testing.T, api *RestAPI, combinedTripID string) string {
	t.Helper()
	_, tripID, err := utils.ExtractAgencyIDAndCodeID(combinedTripID)
	require.NoError(t, err)
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(t.Context(), tripID)
	require.NoError(t, err)
	return nulls.StringOrEmpty(trip.BlockID)
}

// arrivalBlockIDs returns each arrival's block ID, keyed by combined trip ID.
// A trip without a block maps to "".
func arrivalBlockIDs(t *testing.T, api *RestAPI, arrivals []models.ArrivalAndDeparture) map[string]string {
	t.Helper()
	blockIDs := make(map[string]string, len(arrivals))
	for _, arrival := range arrivals {
		blockIDs[arrival.TripID] = tripBlockID(t, api, arrival.TripID)
	}
	return blockIDs
}

// firstArrivalWithBlock returns the first arrival whose trip has a block.
func firstArrivalWithBlock(t *testing.T, arrivals []models.ArrivalAndDeparture, blockIDs map[string]string) models.ArrivalAndDeparture {
	t.Helper()
	for _, arrival := range arrivals {
		if blockIDs[arrival.TripID] != "" {
			return arrival
		}
	}
	require.FailNow(t, "the test stop needs an arrival on a trip with a block")
	return models.ArrivalAndDeparture{}
}

func TestSingleItemEndpointsFailWhenBlockLookupFails(t *testing.T) {
	api := createTestApi(t)
	api.Clock = clock.NewMockClock(arrivalsTestClock)
	defer api.Shutdown()

	_, list := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, wideArrivalsWindow))
	arrivals := list.Data.Entry.ArrivalsAndDepartures
	blockIDs := arrivalBlockIDs(t, api, arrivals)
	arrival := firstArrivalWithBlock(t, arrivals, blockIDs)
	serviceDate := arrival.ServiceDate.UnixMilli()

	tests := []struct {
		name     string
		endpoint string
	}{
		{
			name: "arrival-and-departure-for-stop",
			endpoint: fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
				arrivalsTestStopID, arrival.TripID, serviceDate),
		},
		{
			name:     "trip-details",
			endpoint: fmt.Sprintf("/api/where/trip-details/%s.json?key=TEST&serviceDate=%d", arrival.TripID, serviceDate),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			healthyResp, _ := serveApiAndRetrieveEndpoint(t, api, tt.endpoint)
			require.Equal(t, http.StatusOK, healthyResp.StatusCode)

			failing := failBlockTripsLookup(t, api, blockIDs[arrival.TripID])
			resp, model := serveApiAndRetrieveEndpoint(t, api, tt.endpoint)

			require.Positive(t, failing.failures.Load(), "the vehicle lookup must reach the injected error")
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, http.StatusInternalServerError, model.Code)
		})
	}
}

// A vehicle named only by a trip update has no position, so trip-for-vehicle
// finds its trip's vehicle through vehicleForTrip.
func TestTripForVehicleFailsWhenBlockLookupFails(t *testing.T) {
	serviceDate := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(8*time.Hour + 30*time.Minute)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
	addDownstreamStop(t, api, tripID)
	api.GtfsManager.MockAddFullTripUpdate(plannedVehicleTripUpdate(tripID, now))
	endpoint := fmt.Sprintf("/api/where/trip-for-vehicle/%s.json?key=TEST", plannedVehicleID)

	healthyResp, _ := callAPIHandler[TripDetailsResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, healthyResp.StatusCode)

	failing := failBlockTripsLookup(t, api, delayPropBlockID(t))
	resp, model := callAPIHandler[TripDetailsResponse](t, api, endpoint)

	require.Positive(t, failing.failures.Load(), "the vehicle lookup must reach the injected error")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, http.StatusInternalServerError, model.Code)
}

func TestArrivalsAndDeparturesForStopSkipsVehicleWhenBlockLookupFails(t *testing.T) {
	api := createTestApi(t)
	api.Clock = clock.NewMockClock(arrivalsTestClock)
	defer api.Shutdown()

	endpoint := arrivalsAndDeparturesURL(arrivalsTestStopID, wideArrivalsWindow)
	_, healthy := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
	healthyArrivals := healthy.Data.Entry.ArrivalsAndDepartures
	blockIDs := arrivalBlockIDs(t, api, healthyArrivals)
	failingBlockID := blockIDs[firstArrivalWithBlock(t, healthyArrivals, blockIDs).TripID]

	failing := failBlockTripsLookup(t, api, failingBlockID)
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)

	require.Positive(t, failing.failures.Load(), "a row's vehicle lookup must reach the injected error")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	arrivals := model.Data.Entry.ArrivalsAndDepartures
	require.Len(t, arrivals, len(healthyArrivals), "every row is still returned")

	failingRows, intactRows := 0, 0
	for i, arrival := range arrivals {
		require.Equal(t, healthyArrivals[i].TripID, arrival.TripID, "row %d", i)
		if blockIDs[arrival.TripID] == failingBlockID {
			assert.Empty(t, arrival.VehicleID, "row %d on the failing block has no vehicle", i)
			if assert.NotNil(t, arrival.TripStatus, "row %d on the failing block keeps its status", i) {
				assert.Empty(t, arrival.TripStatus.VehicleID, "row %d status has no vehicle", i)
			}
			failingRows++
			continue
		}
		assert.Equal(t, healthyArrivals[i], arrival, "row %d on another block is unchanged", i)
		intactRows++
	}
	require.Positive(t, failingRows, "the test stop needs rows on the failing block")
	require.Positive(t, intactRows, "the test stop needs rows on other blocks")
}

func TestTripsForRouteKeepsStatusWhenBlockLookupFails(t *testing.T) {
	api := createTestApi(t)
	api.Clock = clock.NewMockClock(arrivalsTestClock)
	defer api.Shutdown()

	_, list := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, wideArrivalsWindow))
	arrivals := list.Data.Entry.ArrivalsAndDepartures
	routeID := firstArrivalWithBlock(t, arrivals, arrivalBlockIDs(t, api, arrivals)).RouteID
	endpoint := fmt.Sprintf("/api/where/trips-for-route/%s.json?key=TEST&includeStatus=true", routeID)

	_, healthy := callAPIHandler[TripsForRouteResponse](t, api, endpoint)
	var tripID, blockID string
	for _, entry := range healthy.Data.List {
		if blockID = tripBlockID(t, api, entry.TripId); blockID != "" {
			tripID = entry.TripId
			require.NotNil(t, entry.Status, "a healthy entry has a status")
			break
		}
	}
	require.NotEmpty(t, tripID, "the route needs an active trip on a block")

	failing := failBlockTripsLookup(t, api, blockID)
	resp, model := callAPIHandler[TripsForRouteResponse](t, api, endpoint)

	require.Positive(t, failing.failures.Load(), "the status's vehicle lookup must reach the injected error")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, len(healthy.Data.List), "every entry is still returned")
	idx := slices.IndexFunc(model.Data.List, func(e models.TripsForRouteListEntry) bool { return e.TripId == tripID })
	require.NotEqual(t, -1, idx, "the entry on the failing block is still returned")
	status := model.Data.List[idx].Status
	require.NotNil(t, status, "the entry keeps a status built from the schedule")
	assert.Empty(t, status.VehicleID)
}
