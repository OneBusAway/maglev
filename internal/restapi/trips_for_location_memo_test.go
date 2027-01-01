package restapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/utils"
)

// tripsForLocationMemoURL covers the stops around arrivalsForLocationCenter.
func tripsForLocationMemoURL(key, query string) string {
	return "/api/where/trips-for-location.json?" + key +
		"&lat=40.539367&lon=-122.34952&latSpan=0.04&lonSpan=0.04" + query
}

// TestTripsForLocationQueryBudget fails when a change makes trips-for-location
// run more queries, which benchmarks alone would not catch. It loads its own
// copy of the feed: the endpoint does work for every agency, and other tests
// leave agencies behind in the shared database.
func TestTripsForLocationQueryBudget(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
	counter := swapInQueryCounter(t, api)
	mux := http.NewServeMux()
	api.SetRoutes(mux)

	tests := []struct {
		name       string
		query      string
		maxQueries int64
	}{
		{name: "default options", query: "", maxQueries: 39},
		{name: "status only", query: "&includeStatus=true", maxQueries: 49},
		{name: "schedule only", query: "&includeSchedule=true", maxQueries: 46},
		{name: "status and schedule", query: "&includeStatus=true&includeSchedule=true", maxQueries: 54},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counter.count.Store(0)
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tripsForLocationMemoURL("key=TEST", tt.query), nil))

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			assert.LessOrEqual(t, counter.count.Load(), tt.maxQueries)
		})
	}
}

// TestTripsForLocationQueryBudget_FreshVehicles fails when trips with fresh,
// undated vehicle positions cost a query each without includeStatus. Dating
// their entries by that data must reuse the frequencies the endpoint reads for
// every trip in one batch.
func TestTripsForLocationQueryBudget_FreshVehicles(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
	url := "/api/where/trips-for-location.json?key=TEST&lat=40.58&lon=-122.38&latSpan=0.3&lonSpan=0.3"
	_, listed := callAPIHandler[TripsForLocationResponse](t, api, url)
	require.Len(t, listed.Data.List, 12)
	now := arrivalsTestClock
	for i, entry := range listed.Data.List {
		tripID, err := utils.ExtractCodeID(entry.TripId)
		require.NoError(t, err)
		trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripID)
		require.NoError(t, err)
		api.GtfsManager.MockAddVehicleWithOptions(fmt.Sprintf("fresh-%d", i), trip.ID, trip.RouteID, gtfs.MockVehicleOptions{Timestamp: &now})
	}
	counter := swapInQueryCounter(t, api)
	mux := http.NewServeMux()
	api.SetRoutes(mux)

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, url, nil))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.LessOrEqual(t, counter.count.Load(), int64(98))
}

// TestTripsForLocationLeavesMemoizedRowsUnchanged runs a request with a memo
// it can inspect afterwards, then checks the rows memoized for every trip in
// the response still match a fresh query. Like the budget test, it loads its
// own copy of the feed.
func TestTripsForLocationLeavesMemoizedRowsUnchanged(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, filepath.Join("../../testdata", "raba.zip"), clock.NewMockClock(arrivalsTestClock))
	direct := api.GtfsManager.GtfsDB.Queries
	counter := swapInQueryCounter(t, api)
	mux := http.NewServeMux()
	api.SetRoutes(mux)
	agencyLocation := mustLoadAgencyLocation(t, api)

	ctx := gtfsdb.WithReadMemo(context.Background())
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tripsForLocationMemoURL("key=TEST", "&includeStatus=true&includeSchedule=true"), nil).WithContext(ctx))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var response TripsForLocationResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	trips := make([]memoTrip, 0, len(response.Data.List))
	for _, entry := range response.Data.List {
		tripID, err := utils.ExtractCodeID(entry.TripId)
		require.NoError(t, err)
		serviceDate := time.UnixMilli(entry.ServiceDate).In(agencyLocation).Format("20060102")
		trips = append(trips, memoTrip{tripID: tripID, serviceDate: serviceDate})
	}
	// Trip status reads each trip's rows through the memo, and the endpoint
	// stores there the frequencies it reads for every trip in one batch.
	assertMemoMatchesFresh(t, ctx, counter, direct, trips, memoCheckOptions{})
}
