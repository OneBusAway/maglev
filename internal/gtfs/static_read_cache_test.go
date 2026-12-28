package gtfs

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
)

// staticCacheCountingDB counts database round trips, so tests can tell a
// static cache hit from a query.
type staticCacheCountingDB struct {
	gtfsdb.DBTX
	count int
}

func (db *staticCacheCountingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db.count++
	return db.DBTX.QueryContext(ctx, query, args...)
}

func (db *staticCacheCountingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db.count++
	return db.DBTX.QueryRowContext(ctx, query, args...)
}

func staticReadCacheTestFeed() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A,Test Transit,https://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R2,A,2,Route Two,3\n" +
			"R1,A,1,Route One,3\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"S2,Stop Two,40.001,-122.001\n" +
			"S1,Stop One,40.000,-122.000\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"WD,1,1,1,1,1,1,1,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id,shape_id\n" +
			"R2,WD,T1,Two,0,B1,SH1\n" +
			"R1,WD,T2,One,0,B1,SH2\n" +
			"R1,WD,T3,Three,0,,SH1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T1,08:00:00,08:00:00,S2,1\n" +
			"T1,08:10:00,08:10:00,S1,2\n" +
			"T2,09:00:00,09:00:00,S1,1\n" +
			"T2,09:10:00,09:10:00,S2,2\n" +
			"T3,10:00:00,10:00:00,S2,1\n" +
			"T3,10:10:00,10:10:00,S1,2\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"SH1,40.000,-122.000,1\n" +
			"SH1,40.010,-122.010,2\n" +
			"SH2,40.020,-122.020,1\n",
		"frequencies.txt": "trip_id,start_time,end_time,headway_secs\n" +
			"T1,06:00:00,09:00:00,600\n",
	}
}

func newStaticCacheTestManager(t *testing.T) (*Manager, *staticCacheCountingDB) {
	t.Helper()
	manager := createTestManagerWithGTFSFiles(t, staticReadCacheTestFeed())
	counter := &staticCacheCountingDB{DBTX: manager.GtfsDB.DB}
	original := manager.GtfsDB.Queries
	manager.GtfsDB.Queries = gtfsdb.New(counter)
	t.Cleanup(func() { manager.GtfsDB.Queries = original })
	// Init may have cached import metadata while logging the loaded feed.
	manager.InvalidateStaticReadCacheForTest()
	return manager, counter
}

// TestStaticReadCache_RepeatedLookupsHitCache verifies every cached query
// serves its second call without touching SQLite.
func TestStaticReadCache_RepeatedLookupsHitCache(t *testing.T) {
	blockID := sql.NullString{String: "B1", Valid: true}
	tests := []struct {
		name string
		read func(context.Context, *Manager) (any, error)
	}{
		{name: "GetAgencies", read: func(ctx context.Context, m *Manager) (any, error) { return m.GetAgencies(ctx) }},
		{name: "GetAgency", read: func(ctx context.Context, m *Manager) (any, error) { return m.GetAgency(ctx, "A") }},
		{name: "GetStop", read: func(ctx context.Context, m *Manager) (any, error) { return m.GetStop(ctx, "S1") }},
		{name: "GetRoute", read: func(ctx context.Context, m *Manager) (any, error) { return m.GetRoute(ctx, "R1") }},
		{name: "GetTrip", read: func(ctx context.Context, m *Manager) (any, error) { return m.GetTrip(ctx, "T1") }},
		{name: "GetStopsByIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetStopsByIDs(ctx, []string{"S2", "S1", "S2"})
		}},
		{name: "GetRoutesByIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetRoutesByIDs(ctx, []string{"R2", "R1", "R2"})
		}},
		{name: "GetTripsByIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetTripsByIDs(ctx, []string{"T2", "T1", "T3", "T2"})
		}},
		{name: "GetAgenciesForStops", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetAgenciesForStops(ctx, []string{"S2", "S1", "S2"})
		}},
		{name: "GetRoutesForStops", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetRoutesForStops(ctx, []string{"S2", "S1", "S2"})
		}},
		{name: "GetRouteIDsForStops", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetRouteIDsForStops(ctx, []string{"S2", "S1", "S2"})
		}},
		{name: "GetActiveServiceIDsForDate", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetActiveServiceIDsForDate(ctx, "20250101")
		}},
		{name: "GetActiveRouteIDsForStopsOnDate", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetActiveRouteIDsForStopsOnDate(ctx, "20250101", []string{"S2", "S1", "S2"})
		}},
		{name: "GetActiveRouteIDsForStopsInInterval", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetActiveRouteIDsForStopsInInterval(ctx, "20250101", int64(48*time.Hour), []string{"S2", "S1", "S2"})
		}},
		{name: "GetStopTimesForTrip", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetStopTimesForTrip(ctx, "T1")
		}},
		{name: "GetStopTimesForTripIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetStopTimesForTripIDs(ctx, []string{"T2", "T1", "T2"})
		}},
		{name: "GetShapePointsByTripID", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetShapePointsByTripID(ctx, "T1")
		}},
		{name: "GetShapePointsByIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetShapePointsByIDs(ctx, []string{"SH2", "SH1", "SH2"})
		}},
		{name: "GetFrequenciesForTrip", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetFrequenciesForTrip(ctx, "T1")
		}},
		{name: "GetTripsByBlockID", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetTripsByBlockID(ctx, blockID)
		}},
		{name: "GetBlockStopTimesForTripIDs", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetBlockStopTimesForTripIDs(ctx, []string{"T2", "T1", "T2"})
		}},
		{name: "GetRoutesForStop", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.GetRoutesForStop(ctx, "S1")
		}},
		{name: "importMetadata", read: func(ctx context.Context, m *Manager) (any, error) {
			return m.importMetadata(ctx)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, counter := newStaticCacheTestManager(t)
			ctx := context.Background()

			counter.count = 0
			first, err := tt.read(ctx, manager)
			require.NoError(t, err)
			require.Positive(t, counter.count, "first call should query the database")

			counter.count = 0
			second, err := tt.read(ctx, manager)
			require.NoError(t, err)
			assert.Zero(t, counter.count, "second call should be served from the static cache")
			assert.Equal(t, first, second)
		})
	}
}

// TestStaticReadCache_RemembersIntoRequestMemo verifies cached reads populate
// the request-local memo so later memoized lookups do not hit SQLite.
func TestStaticReadCache_RemembersIntoRequestMemo(t *testing.T) {
	manager, counter := newStaticCacheTestManager(t)
	ctx := gtfsdb.WithReadMemo(context.Background())
	blockID := sql.NullString{String: "B1", Valid: true}

	_, err := manager.GetTrip(ctx, "T1")
	require.NoError(t, err)
	route, err := manager.GetRoute(ctx, "R1")
	require.NoError(t, err)
	serviceIDs, err := manager.GetActiveServiceIDsForDate(ctx, "20250101")
	require.NoError(t, err)
	_, err = manager.GetTripsByBlockID(ctx, blockID)
	require.NoError(t, err)
	_, err = manager.GetStopTimesForTrip(ctx, "T1")
	require.NoError(t, err)
	_, err = manager.GetShapePointsByTripID(ctx, "T1")
	require.NoError(t, err)
	_, err = manager.GetFrequenciesForTrip(ctx, "T1")
	require.NoError(t, err)

	counter.count = 0
	memo := manager.GtfsDB.Queries.Memo(ctx)
	trip, err := memo.GetTrip(ctx, "T1")
	require.NoError(t, err)
	assert.Equal(t, "R2", trip.RouteID)
	memoRoute, err := memo.GetRoute(ctx, "R1")
	require.NoError(t, err)
	assert.Equal(t, route, memoRoute)
	memoServiceIDs, err := memo.GetActiveServiceIDsForDate(ctx, "20250101")
	require.NoError(t, err)
	assert.Equal(t, serviceIDs, memoServiceIDs)
	_, err = memo.GetTripsByBlockID(ctx, blockID)
	require.NoError(t, err)
	_, err = memo.GetStopTimesForTrip(ctx, "T1")
	require.NoError(t, err)
	_, err = memo.GetShapePointsByTripID(ctx, "T1")
	require.NoError(t, err)
	_, err = memo.GetFrequenciesForTrip(ctx, "T1")
	require.NoError(t, err)
	assert.Zero(t, counter.count, "all lookups should hit the request memo")
}

// TestStaticReadCache_PrefersRequestMemo verifies the manager checks the
// request memo before its static cache or SQLite, and returns it even when the
// database would fail.
func TestStaticReadCache_PrefersRequestMemo(t *testing.T) {
	manager, counter := newStaticCacheTestManager(t)
	ctx := gtfsdb.WithReadMemo(context.Background())
	blockID := sql.NullString{String: "B1", Valid: true}

	counter.count = 0
	memo := manager.GtfsDB.Queries.Memo(ctx)
	trip, err := memo.GetTrip(ctx, "T1")
	require.NoError(t, err)
	route, err := memo.GetRoute(ctx, "R1")
	require.NoError(t, err)
	serviceIDs, err := memo.GetActiveServiceIDsForDate(ctx, "20250101")
	require.NoError(t, err)
	_, err = memo.GetTripsByBlockID(ctx, blockID)
	require.NoError(t, err)
	_, err = memo.GetStopTimesForTrip(ctx, "T1")
	require.NoError(t, err)
	_, err = memo.GetShapePointsByTripID(ctx, "T1")
	require.NoError(t, err)
	_, err = memo.GetFrequenciesForTrip(ctx, "T1")
	require.NoError(t, err)
	require.Positive(t, counter.count)

	// Wiping the static caches and replacing the queries shows the manager's
	// reads come from the request memo, not from the cross-request cache.
	manager.InvalidateStaticReadCacheForTest()
	freshCounter := &staticCacheCountingDB{DBTX: manager.GtfsDB.DB}
	manager.GtfsDB.Queries = gtfsdb.New(freshCounter)

	gotTrip, err := manager.GetTrip(ctx, "T1")
	require.NoError(t, err)
	assert.Equal(t, trip, gotTrip)
	gotRoute, err := manager.GetRoute(ctx, "R1")
	require.NoError(t, err)
	assert.Equal(t, route, gotRoute)
	_, err = manager.GetTripsByBlockID(ctx, blockID)
	require.NoError(t, err)
	_, err = manager.GetStopTimesForTrip(ctx, "T1")
	require.NoError(t, err)
	_, err = manager.GetShapePointsByTripID(ctx, "T1")
	require.NoError(t, err)
	_, err = manager.GetFrequenciesForTrip(ctx, "T1")
	require.NoError(t, err)
	assert.Zero(t, freshCounter.count)

	// Active service IDs are generation-scoped, so the memo entry from the
	// retired cache generation is not reused with the replacement generation.
	freshCounter.count = 0
	gotServiceIDs, err := manager.GetActiveServiceIDsForDate(ctx, "20250101")
	require.NoError(t, err)
	assert.Equal(t, serviceIDs, gotServiceIDs)
	assert.Equal(t, 1, freshCounter.count)
}

// TestStaticReadCache_RespectsCanceledContext verifies cached reads stop
// before returning data once the request context is canceled.
func TestStaticReadCache_RespectsCanceledContext(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	ctx := context.Background()
	blockID := sql.NullString{String: "B1", Valid: true}

	// Warm every cache and populate the request memo too, so the canceled
	// calls below would take the fastest path if the context were ignored.
	warmCtx := gtfsdb.WithReadMemo(ctx)
	_, err := manager.GetAgencies(warmCtx)
	require.NoError(t, err)
	_, err = manager.GetAgency(warmCtx, "A")
	require.NoError(t, err)
	_, err = manager.GetStop(warmCtx, "S1")
	require.NoError(t, err)
	_, err = manager.GetRoute(warmCtx, "R1")
	require.NoError(t, err)
	_, err = manager.GetTrip(warmCtx, "T1")
	require.NoError(t, err)
	_, err = manager.GetStopsByIDs(warmCtx, []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetRoutesByIDs(warmCtx, []string{"R1"})
	require.NoError(t, err)
	_, err = manager.GetTripsByIDs(warmCtx, []string{"T1"})
	require.NoError(t, err)
	_, err = manager.GetAgenciesForStops(warmCtx, []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetRoutesForStops(warmCtx, []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetRouteIDsForStops(warmCtx, []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetActiveServiceIDsForDate(warmCtx, "20250101")
	require.NoError(t, err)
	_, err = manager.GetActiveRouteIDsForStopsOnDate(warmCtx, "20250101", []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetActiveRouteIDsForStopsInInterval(warmCtx, "20250101", int64(48*time.Hour), []string{"S1"})
	require.NoError(t, err)
	_, err = manager.GetStopTimesForTrip(warmCtx, "T1")
	require.NoError(t, err)
	_, err = manager.GetStopTimesForTripIDs(warmCtx, []string{"T1"})
	require.NoError(t, err)
	_, err = manager.GetShapePointsByTripID(warmCtx, "T1")
	require.NoError(t, err)
	_, err = manager.GetShapePointsByIDs(warmCtx, []string{"SH1"})
	require.NoError(t, err)
	_, err = manager.GetFrequenciesForTrip(warmCtx, "T1")
	require.NoError(t, err)
	_, err = manager.GetTripsByBlockID(warmCtx, blockID)
	require.NoError(t, err)
	_, err = manager.GetBlockStopTimesForTripIDs(warmCtx, []string{"T1"})
	require.NoError(t, err)
	_, err = manager.GetRoutesForStop(warmCtx, "S1")
	require.NoError(t, err)
	_, err = manager.importMetadata(warmCtx)
	require.NoError(t, err)

	canceledCtx, cancel := context.WithCancel(warmCtx)
	cancel()
	tests := []struct {
		name string
		read func() error
	}{
		{name: "GetAgencies", read: func() error { _, err := manager.GetAgencies(canceledCtx); return err }},
		{name: "GetAgency", read: func() error { _, err := manager.GetAgency(canceledCtx, "A"); return err }},
		{name: "GetStop", read: func() error { _, err := manager.GetStop(canceledCtx, "S1"); return err }},
		{name: "GetRoute", read: func() error { _, err := manager.GetRoute(canceledCtx, "R1"); return err }},
		{name: "GetTrip", read: func() error { _, err := manager.GetTrip(canceledCtx, "T1"); return err }},
		{name: "GetStopsByIDs", read: func() error { _, err := manager.GetStopsByIDs(canceledCtx, []string{"S1"}); return err }},
		{name: "GetRoutesByIDs", read: func() error { _, err := manager.GetRoutesByIDs(canceledCtx, []string{"R1"}); return err }},
		{name: "GetTripsByIDs", read: func() error { _, err := manager.GetTripsByIDs(canceledCtx, []string{"T1"}); return err }},
		{name: "GetAgenciesForStops", read: func() error { _, err := manager.GetAgenciesForStops(canceledCtx, []string{"S1"}); return err }},
		{name: "GetRoutesForStops", read: func() error { _, err := manager.GetRoutesForStops(canceledCtx, []string{"S1"}); return err }},
		{name: "GetRouteIDsForStops", read: func() error { _, err := manager.GetRouteIDsForStops(canceledCtx, []string{"S1"}); return err }},
		{name: "GetActiveServiceIDsForDate", read: func() error {
			_, err := manager.GetActiveServiceIDsForDate(canceledCtx, "20250101")
			return err
		}},
		{name: "GetActiveRouteIDsForStopsOnDate", read: func() error {
			_, err := manager.GetActiveRouteIDsForStopsOnDate(canceledCtx, "20250101", []string{"S1"})
			return err
		}},
		{name: "GetActiveRouteIDsForStopsInInterval", read: func() error {
			_, err := manager.GetActiveRouteIDsForStopsInInterval(canceledCtx, "20250101", int64(48*time.Hour), []string{"S1"})
			return err
		}},
		{name: "GetStopTimesForTrip", read: func() error {
			_, err := manager.GetStopTimesForTrip(canceledCtx, "T1")
			return err
		}},
		{name: "GetStopTimesForTripIDs", read: func() error {
			_, err := manager.GetStopTimesForTripIDs(canceledCtx, []string{"T1"})
			return err
		}},
		{name: "GetShapePointsByTripID", read: func() error {
			_, err := manager.GetShapePointsByTripID(canceledCtx, "T1")
			return err
		}},
		{name: "GetShapePointsByIDs", read: func() error {
			_, err := manager.GetShapePointsByIDs(canceledCtx, []string{"SH1"})
			return err
		}},
		{name: "GetFrequenciesForTrip", read: func() error {
			_, err := manager.GetFrequenciesForTrip(canceledCtx, "T1")
			return err
		}},
		{name: "GetTripsByBlockID", read: func() error {
			_, err := manager.GetTripsByBlockID(canceledCtx, blockID)
			return err
		}},
		{name: "GetBlockStopTimesForTripIDs", read: func() error {
			_, err := manager.GetBlockStopTimesForTripIDs(canceledCtx, []string{"T1"})
			return err
		}},
		{name: "GetRoutesForStop", read: func() error {
			_, err := manager.GetRoutesForStop(canceledCtx, "S1")
			return err
		}},
		{name: "importMetadata", read: func() error { _, err := manager.importMetadata(canceledCtx); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorIs(t, tt.read(), context.Canceled)
		})
	}
}

// TestStaticReadCache_PreservesOrderingAndDeduplicates compares cached batch
// results with the SQL queries' ordering and checks duplicate IDs do not
// duplicate rows.
func TestStaticReadCache_PreservesOrderingAndDeduplicates(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	ctx := context.Background()
	direct := manager.GtfsDB.Queries

	t.Run("GetAgenciesForStops", func(t *testing.T) {
		got, err := manager.GetAgenciesForStops(ctx, []string{"S2", "S1", "S2"})
		require.NoError(t, err)
		want, err := direct.GetAgenciesForStops(ctx, []string{"S1", "S2"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("GetRoutesForStops", func(t *testing.T) {
		got, err := manager.GetRoutesForStops(ctx, []string{"S2", "S1", "S2"})
		require.NoError(t, err)
		want, err := direct.GetRoutesForStops(ctx, []string{"S1", "S2"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("GetStopTimesForTripIDs", func(t *testing.T) {
		got, err := manager.GetStopTimesForTripIDs(ctx, []string{"T2", "T1", "T2"})
		require.NoError(t, err)
		want, err := direct.GetStopTimesForTripIDs(ctx, []string{"T1", "T2"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("GetShapePointsByIDs", func(t *testing.T) {
		got, err := manager.GetShapePointsByIDs(ctx, []string{"SH2", "SH1", "SH2"})
		require.NoError(t, err)
		want, err := direct.GetShapePointsByIDs(ctx, []string{"SH1", "SH2"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("GetBlockStopTimesForTripIDs", func(t *testing.T) {
		got, err := manager.GetBlockStopTimesForTripIDs(ctx, []string{"T2", "T1", "T2"})
		require.NoError(t, err)
		want, err := direct.GetBlockStopTimesForTripIDs(ctx, []string{"T1", "T2"})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("GetActiveRouteIDsForStopsOnDate", func(t *testing.T) {
		got, err := manager.GetActiveRouteIDsForStopsOnDate(ctx, "20250101", []string{"S2", "S1", "S2"})
		require.NoError(t, err)
		want, err := direct.GetActiveRouteIDsForStopsOnDate(ctx, gtfsdb.GetActiveRouteIDsForStopsOnDateParams{
			StopIds:    []string{"S1", "S2"},
			ServiceIds: []string{"WD"},
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, want, got)
		assert.Len(t, got, len(want))
	})

	t.Run("GetActiveRouteIDsForStopsInInterval", func(t *testing.T) {
		got, err := manager.GetActiveRouteIDsForStopsInInterval(ctx, "20250101", int64(48*time.Hour), []string{"S2", "S1", "S2"})
		require.NoError(t, err)
		want, err := direct.GetActiveRouteIDsForStopsInInterval(ctx, gtfsdb.GetActiveRouteIDsForStopsInIntervalParams{
			StopIds:     []string{"S1", "S2"},
			ServiceIds:  []string{"WD"},
			IntervalEnd: int64(48 * time.Hour),
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, want, got)
		assert.Len(t, got, len(want))
	})
}

// assertStaticCachedSliceClipped verifies a cached slice has no spare
// capacity and that appending to a returned slice does not alter the cache.
func assertStaticCachedSliceClipped[T any](t *testing.T, read func() ([]T, error)) {
	t.Helper()
	rows, err := read()
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	assert.Equal(t, len(rows), cap(rows))
	var zero T
	_ = append(rows, zero, zero)
	again, err := read()
	require.NoError(t, err)
	assert.Equal(t, rows, again)
}

// TestStaticReadCache_CachedSlicesHaveNoSpareCapacity verifies directly cached
// slices can be appended to without writing into another caller's backing
// array.
func TestStaticReadCache_CachedSlicesHaveNoSpareCapacity(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	ctx := context.Background()
	blockID := sql.NullString{String: "B1", Valid: true}

	t.Run("GetActiveServiceIDsForDate", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]string, error) {
			return manager.GetActiveServiceIDsForDate(ctx, "20250101")
		})
	})
	t.Run("GetStopTimesForTrip", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.StopTime, error) {
			return manager.GetStopTimesForTrip(ctx, "T1")
		})
	})
	t.Run("GetShapePointsByTripID", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.GetShapePointsByTripIDRow, error) {
			return manager.GetShapePointsByTripID(ctx, "T1")
		})
	})
	t.Run("GetFrequenciesForTrip", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.Frequency, error) {
			return manager.GetFrequenciesForTrip(ctx, "T1")
		})
	})
	t.Run("GetTripsByBlockID", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.GetTripsByBlockIDRow, error) {
			return manager.GetTripsByBlockID(ctx, blockID)
		})
	})
	t.Run("GetRoutesForStop", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.GetRoutesForStopRow, error) {
			return manager.GetRoutesForStop(ctx, "S1")
		})
	})
	t.Run("GetAgencies", func(t *testing.T) {
		assertStaticCachedSliceClipped(t, func() ([]gtfsdb.Agency, error) {
			return manager.GetAgencies(ctx)
		})
	})
}

// TestStaticReadCache_DoesNotCacheErrors verifies missing rows and query
// failures stay uncached, matching the request memo's error behavior.
func TestStaticReadCache_DoesNotCacheErrors(t *testing.T) {
	manager, counter := newStaticCacheTestManager(t)
	ctx := context.Background()

	for range 2 {
		_, err := manager.GetTrip(ctx, "missing-trip")
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	assert.Equal(t, 2, counter.count)

	counter.count = 0
	for range 2 {
		stops, err := manager.GetStopsByIDs(ctx, []string{"missing-stop"})
		require.NoError(t, err)
		assert.Empty(t, stops)
	}
	assert.Equal(t, 2, counter.count)
}

func TestStaticReadCache_DoesNotCacheEmptyLookups(t *testing.T) {
	manager, counter := newStaticCacheTestManager(t)
	ctx := context.Background()

	counter.count = 0
	for range 2 {
		ids, err := manager.GetActiveServiceIDsForDate(ctx, "19000101")
		require.NoError(t, err)
		assert.Empty(t, ids)
	}
	assert.Equal(t, 2, counter.count, "empty active-service results for arbitrary dates must not be cached")

	counter.count = 0
	unknownBlock := sql.NullString{String: "UNKNOWN_BLOCK", Valid: true}
	for range 2 {
		rows, err := manager.GetTripsByBlockID(ctx, unknownBlock)
		require.NoError(t, err)
		assert.Empty(t, rows)
	}
	assert.Equal(t, 2, counter.count, "empty trip results for unknown block IDs must not be cached")
}

func TestStaticReadCache_GetRoutesForStopReturnsIndependentCopy(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	ctx := context.Background()

	first, err := manager.GetRoutesForStop(ctx, "S1")
	require.NoError(t, err)
	require.NotEmpty(t, first)
	wantFirst := first[0]

	first[0].ID = "mutated"
	first[0].ShortName = sql.NullString{String: "mutated", Valid: true}

	second, err := manager.GetRoutesForStop(ctx, "S1")
	require.NoError(t, err)
	require.NotEmpty(t, second)
	assert.Equal(t, wantFirst, second[0], "mutating a returned slice must not alter the cached routes")
}

func staticReadCacheSwitchFeed() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A,Test Transit,https://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"RX,A,X,Route X,3\n" +
			"RY,A,Y,Route Y,3\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"S1,Stop One,40.000,-122.000\n" +
			"S2,Stop Two,40.010,-122.010\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"X,1,1,1,1,1,1,1,20240101,20991231\n" +
			"Y,0,0,0,0,0,0,0,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			"RX,X,TX,Route X,0,\n" +
			"RY,Y,TY,Route Y,0,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"TX,08:00:00,08:00:00,S1,1\n" +
			"TX,08:10:00,08:10:00,S2,2\n" +
			"TY,09:00:00,09:00:00,S1,1\n" +
			"TY,09:10:00,09:10:00,S2,2\n",
	}
}

// TestStaticReadCache_RequestMemoDoesNotCrossReloadGenerations verifies active
// service IDs memoized before a reload cannot be paired with the replacement
// cache generation to publish routes for the old service.
func TestStaticReadCache_RequestMemoDoesNotCrossReloadGenerations(t *testing.T) {
	tests := []struct {
		name string
		read func(context.Context, *Manager) ([]string, error)
	}{
		{
			name: "GetActiveRouteIDsForStopsOnDate",
			read: func(ctx context.Context, manager *Manager) ([]string, error) {
				rows, err := manager.GetActiveRouteIDsForStopsOnDate(ctx, "20250101", []string{"S1"})
				if err != nil {
					return nil, err
				}
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.RouteID)
				}
				return ids, nil
			},
		},
		{
			name: "GetActiveRouteIDsForStopsInInterval",
			read: func(ctx context.Context, manager *Manager) ([]string, error) {
				rows, err := manager.GetActiveRouteIDsForStopsInInterval(ctx, "20250101", int64(48*time.Hour), []string{"S1"})
				if err != nil {
					return nil, err
				}
				ids := make([]string, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.RouteID)
				}
				return ids, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := createTestManagerWithGTFSFiles(t, staticReadCacheSwitchFeed())
			ctx := gtfsdb.WithReadMemo(context.Background())

			serviceIDs, err := manager.GetActiveServiceIDsForDate(ctx, "20250101")
			require.NoError(t, err)
			require.Equal(t, []string{"X"}, serviceIDs)

			// Flip the active service and replace the cache generation, as a
			// reload would.
			for _, stmt := range []string{
				`UPDATE calendar SET monday = 0, tuesday = 0, wednesday = 0, thursday = 0, friday = 0, saturday = 0, sunday = 0 WHERE id = 'X'`,
				`UPDATE calendar SET monday = 1, tuesday = 1, wednesday = 1, thursday = 1, friday = 1, saturday = 1, sunday = 1 WHERE id = 'Y'`,
			} {
				_, err := manager.GtfsDB.DB.ExecContext(ctx, stmt)
				require.NoError(t, err)
			}
			manager.InvalidateStaticReadCacheForTest()

			got, err := tt.read(ctx, manager)
			require.NoError(t, err)
			assert.Equal(t, []string{"RY"}, got)

			fresh, err := tt.read(context.Background(), manager)
			require.NoError(t, err)
			assert.Equal(t, []string{"RY"}, fresh)
		})
	}
}

type cancelAfterFirstErrContext struct {
	done         chan struct{}
	doneObserved chan struct{}
	errCalls     atomic.Int32
}

func newCancelAfterFirstErrContext() *cancelAfterFirstErrContext {
	return &cancelAfterFirstErrContext{
		done:         make(chan struct{}),
		doneObserved: make(chan struct{}),
	}
}

func (c *cancelAfterFirstErrContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *cancelAfterFirstErrContext) Done() <-chan struct{} {
	select {
	case <-c.doneObserved:
	default:
		close(c.doneObserved)
	}
	return c.done
}

func (c *cancelAfterFirstErrContext) Err() error {
	if c.errCalls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func (c *cancelAfterFirstErrContext) Value(any) any { return nil }

func TestStaticReadCache_ImportMetadataChecksContextAfterLockWait(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	cache := manager.readCache()
	cache.metadataLock <- struct{}{}

	ctx := newCancelAfterFirstErrContext()
	done := make(chan error, 1)
	go func() {
		_, err := manager.importMetadata(ctx)
		done <- err
	}()

	select {
	case <-ctx.doneObserved:
	case <-time.After(time.Second):
		t.Fatal("importMetadata did not reach the metadata lock wait")
	}

	cache.metadata.Store(&importMetadataEntry{value: gtfsdb.ImportMetadatum{}})
	<-cache.metadataLock

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("importMetadata did not return after the metadata lock was released")
	}
}

func TestStaticReadCache_ImportMetadataWaitHonorsContext(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	cache := manager.readCache()
	cache.metadataLock <- struct{}{}
	defer func() { <-cache.metadataLock }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := manager.importMetadata(ctx)
		done <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("importMetadata did not stop waiting when its context was canceled")
	}
}

// TestStaticReadCache_InvalidationReplacesGeneration verifies a test
// invalidation discards cached rows and reads the new database values.
func TestStaticReadCache_InvalidationReplacesGeneration(t *testing.T) {
	manager, counter := newStaticCacheTestManager(t)
	ctx := context.Background()

	stop, err := manager.GetStop(ctx, "S1")
	require.NoError(t, err)
	assert.Equal(t, "Stop One", stop.Name.String)

	_, err = manager.GtfsDB.DB.ExecContext(ctx, `UPDATE stops SET name = 'Updated' WHERE id = 'S1'`)
	require.NoError(t, err)
	require.NoError(t, manager.GtfsDB.Queries.UpdateImportTime(ctx, 999))

	counter.count = 0
	cached, err := manager.GetStop(ctx, "S1")
	require.NoError(t, err)
	assert.Equal(t, "Stop One", cached.Name.String)
	assert.Zero(t, counter.count)

	manager.InvalidateStaticReadCacheForTest()
	counter.count = 0
	fresh, err := manager.GetStop(ctx, "S1")
	require.NoError(t, err)
	assert.Equal(t, "Updated", fresh.Name.String)
	assert.Positive(t, counter.count)
}

// TestStaticReadCache_ReloadStaticInvalidates verifies a reload replaces the
// cache generation after it finishes writing static tables.
func TestStaticReadCache_ReloadStaticInvalidates(t *testing.T) {
	manager := initManagerWithFileDB(t)
	ctx := context.Background()

	agencies, err := manager.GetAgencies(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, agencies)
	id := agencies[0].ID

	_, err = manager.GtfsDB.DB.ExecContext(ctx, `UPDATE agencies SET name = 'Reloaded' WHERE id = ?`, id)
	require.NoError(t, err)
	require.NoError(t, manager.GtfsDB.Queries.UpdateFeedExpiresAt(ctx, sql.NullInt64{Int64: time.Now().Unix(), Valid: true}))

	changed, err := manager.ReloadStatic(ctx)
	require.NoError(t, err)
	assert.False(t, changed)

	fresh, err := manager.GetAgencies(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, fresh)
	assert.Equal(t, "Reloaded", fresh[0].Name)
}

// TestStaticReadCache_TestMetadataSettersInvalidate verifies the metadata test
// setters clear cached import metadata along with the database write.
func TestStaticReadCache_TestMetadataSettersInvalidate(t *testing.T) {
	manager, _ := newStaticCacheTestManager(t)
	ctx := context.Background()

	wantExpiry := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	manager.SetFeedExpiresAtForTest(ctx, wantExpiry)
	assert.Equal(t, wantExpiry, manager.FeedExpiresAt(ctx))

	wantUpdated := time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC)
	manager.SetStaticLastUpdatedForTest(ctx, wantUpdated)
	assert.Equal(t, wantUpdated, manager.GetStaticLastUpdated(ctx))
}
