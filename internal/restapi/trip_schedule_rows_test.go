package restapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// statusExtrasFor builds tripID's status on a context without a read memo, so
// any reuse the test sees comes from the returned extras.
func statusExtrasFor(t *testing.T, api *RestAPI, tripID string) *tripStatusExtras {
	t.Helper()
	agency := mustGetAgencies(t, api)[0]
	loc := mustLoadAgencyLocation(t, api)
	now := arrivalsTestClock.In(loc)
	_, extras, err := api.BuildTripStatus(t.Context(), agency.ID, tripID, nil, serviceDateMidnight(now, loc), now, nil)
	require.NoError(t, err)
	require.NotNil(t, extras)
	return extras
}

func TestTripScheduleRowsFor(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(t.Context(), benchTripManyStops)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)
	shapeRows, err := api.GtfsManager.GtfsDB.Queries.GetShapePointsByTripID(t.Context(), benchTripManyStops)
	require.NoError(t, err)
	require.NotEmpty(t, shapeRows)
	loaded := tripScheduleRows{tripID: benchTripManyStops, stopTimes: stopTimes, stopTimesLoaded: true, shapeRows: shapeRows, shapeRowsLoaded: true}
	empty := tripScheduleRows{tripID: benchTripManyStops, stopTimesLoaded: true, shapeRowsLoaded: true}
	counter := swapInQueryCounter(t, api)

	tests := []struct {
		name    string
		extras  *tripStatusExtras
		want    tripScheduleRows
		queries int64
	}{
		{name: "reuses the status's rows", extras: statusExtrasFor(t, api, benchTripManyStops), want: loaded, queries: 0},
		{name: "reuses rows that are empty", extras: &tripStatusExtras{scheduleRows: empty}, want: empty, queries: 0},
		{name: "loads its own when the status read another trip", extras: statusExtrasFor(t, api, benchTripFewStops), want: loaded, queries: 2},
		{name: "loads when the status has no rows", extras: &tripStatusExtras{}, want: loaded, queries: 2},
		{name: "loads when there is no status", extras: nil, want: loaded, queries: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counter.count.Store(0)

			rows, err := api.tripScheduleRowsFor(t.Context(), benchTripManyStops, tt.extras)

			require.NoError(t, err)
			assert.Equal(t, tt.want, rows)
			assert.Equal(t, tt.queries, counter.count.Load())
		})
	}
}

// TestTripScheduleRowsFor_RetriesOnlyTheFailedRead fails one of the status's two
// reads, then checks that the schedule keeps the rows of the other. The shape is
// optional: when it fails again, the schedule still has its stop times.
func TestTripScheduleRowsFor_RetriesOnlyTheFailedRead(t *testing.T) {
	const stopTimesQuery, shapeQuery = "GetStopTimesForTrip", "GetShapePointsByTripID"
	tests := []struct {
		name          string
		failed        string
		keepsFailing  bool
		wantReads     map[string]int
		wantShapeRows bool
	}{
		{name: "shape read recovers", failed: shapeQuery, wantReads: map[string]int{shapeQuery: 1}, wantShapeRows: true},
		{name: "shape read fails again", failed: shapeQuery, keepsFailing: true, wantReads: map[string]int{shapeQuery: 1}},
		{name: "stop time read recovers", failed: stopTimesQuery, wantReads: map[string]int{stopTimesQuery: 1}, wantShapeRows: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
			db := swapInNamedQueryFailureDB(t, api, tt.failed)
			extras := statusExtrasFor(t, api, benchTripManyStops)
			if !tt.keepsFailing {
				db.query = ""
			}
			clear(db.reads)

			rows, err := api.tripScheduleRowsFor(t.Context(), benchTripManyStops, extras)

			require.NoError(t, err)
			assert.NotEmpty(t, rows.stopTimes)
			assert.Equal(t, tt.wantShapeRows, len(rows.shapeRows) > 0)
			assert.Equal(t, tt.wantReads, db.reads)
		})
	}
}

func swapInNamedQueryFailureDB(t *testing.T, api *RestAPI, query string) *namedQueryFailureDB {
	t.Helper()
	original := api.GtfsManager.GtfsDB.Queries
	t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = original })
	db := &namedQueryFailureDB{DBTX: api.GtfsManager.GtfsDB.DB, query: query, reads: make(map[string]int)}
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(db)
	return db
}

// namedQueryFailureDB counts the sqlc :many queries by name and fails the one
// called query.
type namedQueryFailureDB struct {
	gtfsdb.DBTX
	query string
	reads map[string]int
}

func (db *namedQueryFailureDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if fields := strings.Fields(query); len(fields) > 3 && fields[1] == "name:" && fields[3] == ":many" {
		db.reads[fields[2]]++
		if fields[2] == db.query {
			return nil, errors.New("forced query failure")
		}
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

func TestBuildTripStatus_KeepsEmptyScheduleRows(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))

	extras := statusExtrasFor(t, api, "trip-without-stop-times")

	assert.True(t, extras.scheduleRows.stopTimesLoaded)
	assert.True(t, extras.scheduleRows.shapeRowsLoaded)
	assert.Empty(t, extras.scheduleRows.stopTimes)
	assert.Empty(t, extras.scheduleRows.shapeRows)
}

// TestTripDetailsScheduleIgnoresVehicleOnAnotherTrip covers a vehicle still on
// another trip of the block: the status reads that trip's rows, and the
// schedule must not use them.
func TestTripDetailsScheduleIgnoresVehicleOnAnotherTrip(t *testing.T) {
	const blockMateTripID = "t_53248_b_18260_tn_0"
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	agencyID := mustGetAgencies(t, api)[0].ID
	addTestVehicle(t, api, blockMateTripID)
	endpoint := "/api/where/trip-details/" + utils.FormCombinedID(agencyID, benchTripFewStops) + ".json" + benchTripDetailsKey

	_, withStatus := callAPIHandler[TripDetailsResponse](t, api, endpoint)
	_, withoutStatus := callAPIHandler[TripDetailsResponse](t, api, endpoint+"&includeStatus=false")

	require.NotNil(t, withStatus.Data.Entry.Status)
	require.Equal(t, utils.FormCombinedID(agencyID, benchTripVehicleID), withStatus.Data.Entry.Status.VehicleID)
	require.NotNil(t, withoutStatus.Data.Entry.Schedule)
	require.NotEmpty(t, withoutStatus.Data.Entry.Schedule.StopTimes)
	assert.Equal(t, withoutStatus.Data.Entry.Schedule, withStatus.Data.Entry.Schedule)
}

// TestBuildTripSchedule_UsesTheGivenFrequency checks that the schedule reports
// the caller's frequency, even for a trip whose own rows would give another.
func TestBuildTripSchedule_UsesTheGivenFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(t.Context(), freqTripID)
	require.NoError(t, err)
	given := &models.Frequency{FrequencyWindow: models.FrequencyWindow{Headway: models.NewModelDuration(42 * time.Second)}}

	for _, frequency := range []*models.Frequency{given, nil} {
		schedule, err := api.BuildTripSchedule(t.Context(), freqAgencyID, frequencyFixtureClock, &trip, tripScheduleRows{}, frequency, time.UTC)

		require.NoError(t, err)
		assert.Same(t, frequency, schedule.Frequency)
	}
}

// TestSingleTripEndpointsReadFrequenciesOnce covers the endpoints that report
// one frequency in the entry, its status and its schedule.
func TestSingleTripEndpointsReadFrequenciesOnce(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	timestamp := frequencyFixtureClock
	api.GtfsManager.MockAddVehicleWithOptions("freq-bus", freqTripID, freqRouteID, gtfs.MockVehicleOptions{Timestamp: &timestamp})
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	counter := &namedQueryCountDB{DBTX: api.GtfsManager.GtfsDB.DB, query: "GetFrequenciesForTrip"}
	original := api.GtfsManager.GtfsDB.Queries
	t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = original })
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(counter)

	for _, endpoint := range []string{
		"/api/where/trip-details/" + utils.FormCombinedID(freqAgencyID, freqTripID),
		"/api/where/trip-for-vehicle/" + utils.FormCombinedID(freqAgencyID, "freq-bus"),
	} {
		t.Run(endpoint, func(t *testing.T) {
			counter.count = 0

			resp, response := callAPIHandler[TripDetailsResponse](t, api, endpoint+".json?key=TEST&includeSchedule=true&includeStatus=true")

			require.Equal(t, http.StatusOK, resp.StatusCode)
			entry := response.Data.Entry
			require.NotNil(t, entry.Frequency)
			require.NotNil(t, entry.Schedule)
			assert.Equal(t, entry.Frequency, entry.Schedule.Frequency)
			assert.Equal(t, 1, counter.count)
		})
	}
}

// namedQueryCountDB counts runs of the sqlc :many query with the given name.
type namedQueryCountDB struct {
	gtfsdb.DBTX
	query string
	count int
}

func (db *namedQueryCountDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: "+db.query+" :many") {
		db.count++
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}
