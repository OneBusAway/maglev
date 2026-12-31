package gtfs

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/nulls"
)

func TestShapeCacheFallbackToDatabase(t *testing.T) {
	// Setup test database
	config := gtfsdb.Config{
		DBPath: ":memory:",
		Env:    appconf.Test,
	}

	client, err := gtfsdb.NewClient(config)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	ctx := context.Background()

	// Insert test shapes
	shapes := []gtfsdb.CreateShapeParams{
		{ShapeID: "db_shape", Lat: 40.0, Lon: -74.0, ShapePtSequence: 0, ShapeDistTraveled: sql.NullFloat64{Float64: 0, Valid: true}},
		{ShapeID: "db_shape", Lat: 40.01, Lon: -74.01, ShapePtSequence: 1, ShapeDistTraveled: sql.NullFloat64{Float64: 100, Valid: true}},
	}

	for _, s := range shapes {
		_, err = client.Queries.CreateShape(ctx, s)
		require.NoError(t, err)
	}

	// Create calculator WITHOUT setting cache
	calc := NewAdvancedDirectionCalculator(client.Queries)

	// Should fall back to database query
	orientation, err := calc.calculateOrientationAtStop(ctx, "db_shape", 0.0, 40.0, -74.0)
	assert.NoError(t, err, "Should fall back to database successfully")
	assert.NotZero(t, orientation, "Should return orientation from database")
}

func TestRecentShapesEvictsLeastRecentlyUsedPoints(t *testing.T) {
	points := func(n int) []gtfsdb.GetShapePointsWithDistanceRow {
		rows := make([]gtfsdb.GetShapePointsWithDistanceRow, n)
		for i := range rows {
			rows[i] = gtfsdb.GetShapePointsWithDistanceRow{Lat: float64(i), Lon: float64(i), ShapePtSequence: int64(i)}
		}
		return rows
	}
	cache := newRecentShapes(5)
	cache.add("A", points(2))
	cache.add("B", points(2))

	// Reading A makes B the least recently used, so adding C (2 points, 6 in
	// total) evicts B.
	_, ok := cache.get("A")
	assert.True(t, ok)
	cache.add("C", points(2))

	_, ok = cache.get("B")
	assert.False(t, ok, "B should have been evicted")
	_, ok = cache.get("A")
	assert.True(t, ok)
	_, ok = cache.get("C")
	assert.True(t, ok)
	assert.Equal(t, 4, cache.totalPoints)

	// A shape larger than the whole budget is kept on its own.
	cache.add("huge", points(10))
	assert.Equal(t, 1, cache.order.Len())
	_, ok = cache.get("huge")
	assert.True(t, ok)
}

// TestRecentShapesReplacesAShapeAddedTwice checks that adding a cached shape
// again replaces it rather than keeping a second copy that a later eviction
// would remove together with the live entry.
func TestRecentShapesReplacesAShapeAddedTwice(t *testing.T) {
	distinct := func(n int) []gtfsdb.GetShapePointsWithDistanceRow {
		rows := make([]gtfsdb.GetShapePointsWithDistanceRow, n)
		for i := range rows {
			rows[i] = gtfsdb.GetShapePointsWithDistanceRow{Lat: float64(i), Lon: float64(i), ShapePtSequence: int64(i)}
		}
		return rows
	}
	cache := newRecentShapes(5)
	cache.add("A", distinct(2))
	cache.add("A", distinct(3))
	assert.Equal(t, 1, cache.order.Len())
	assert.Equal(t, 3, cache.totalPoints)

	cache.add("B", distinct(2))
	cached, ok := cache.get("A")
	assert.True(t, ok)
	assert.Len(t, cached.points, 3)
	assert.Equal(t, 5, cache.totalPoints)
}

// TestRecentShapesKeepsNoSpareCapacity checks that the cache copies a shape's
// points, so the spare capacity of the query result is not kept in memory.
func TestRecentShapesKeepsNoSpareCapacity(t *testing.T) {
	cache := newRecentShapes(100)
	rows := make([]gtfsdb.GetShapePointsWithDistanceRow, 3, 64)
	for i := range rows {
		rows[i] = gtfsdb.GetShapePointsWithDistanceRow{Lat: float64(i), Lon: float64(i), ShapePtSequence: int64(i)}
	}
	cache.add("A", rows)
	cached, ok := cache.get("A")
	require.True(t, ok)
	assert.Equal(t, 3, cap(cached.points))
}

// TestRecentShapesDeduplicatesOnce checks that consecutive repeated points are
// dropped when stored in the cache, the kept point inherits the first valid
// shape_dist_traveled without mutating the input slice, and repeatedSeqs tracks
// only the sequences that started a run of repeats.
func TestRecentShapesDeduplicatesOnce(t *testing.T) {
	cache := newRecentShapes(100)
	input := []gtfsdb.GetShapePointsWithDistanceRow{
		{Lat: 0, Lon: 0, ShapePtSequence: 1},
		{Lat: 0, Lon: 0, ShapePtSequence: 2, ShapeDistTraveled: sql.NullFloat64{Float64: 5, Valid: true}},
		{Lat: 0, Lon: 1, ShapePtSequence: 3, ShapeDistTraveled: sql.NullFloat64{Float64: 100, Valid: true}},
		{Lat: 0, Lon: 0, ShapePtSequence: 4, ShapeDistTraveled: sql.NullFloat64{Float64: 200, Valid: true}},
	}
	cache.add("A", input)

	cached, ok := cache.get("A")
	require.True(t, ok)
	require.Len(t, cached.points, 3)
	assert.Equal(t, 3, cache.totalPoints)
	assert.Equal(t, sql.NullFloat64{Float64: 5, Valid: true}, cached.points[0].ShapeDistTraveled)
	assert.False(t, input[0].ShapeDistTraveled.Valid)
	assert.True(t, cached.repeats(cached.points[0]))
	assert.False(t, cached.repeats(cached.points[1]))
	assert.False(t, cached.repeats(cached.points[2]))

	// Uncached callers reuse duplicate-free input slices without copying.
	clean := []gtfsdb.GetShapePointsWithDistanceRow{
		{Lat: 0, Lon: 0, ShapePtSequence: 1},
		{Lat: 0, Lon: 1, ShapePtSequence: 2},
	}
	res := dedupShapePointsWithDistance(clean, false)
	assert.Equal(t, &clean[0], &res.points[0])
	assert.Nil(t, res.repeatedSeqs)
}

// shapeReadCountingDB counts reads of a shape's points, and fails them while
// fail is set.
type shapeReadCountingDB struct {
	gtfsdb.DBTX
	reads atomic.Int64
	fail  atomic.Bool
}

func (db *shapeReadCountingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(query, "-- name: GetShapePointsWithDistance :many") {
		db.reads.Add(1)
		if db.fail.Load() {
			return nil, errors.New("temporary shape read failure")
		}
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

// TestPrecomputeReadsEachShapeOnce checks that the precomputer's workers share
// shapes: all four stops lie on one shape, which must be read once. The
// directions it stores must be the ones the uncached calculator computes.
func TestPrecomputeReadsEachShapeOnce(t *testing.T) {
	client := directionTestClient(t, buildDirectionFeed(t, []string{"0", "900", "2000", "3000"}, increasingDirectionShape))
	db := &shapeReadCountingDB{DBTX: client.DB}

	precomputer := NewDirectionPrecomputer(gtfsdb.New(db), client.DB)
	require.NoError(t, precomputer.PrecomputeAllDirections(context.Background()))

	assert.EqualValues(t, 1, db.reads.Load())
	stats := precomputer.calculator.recentShapes.lookupStats()
	assert.Equal(t, 1, stats.reads)
	assert.LessOrEqual(t, stats.hits+stats.reads, stats.lookups)
	for stopID, expected := range map[string]string{"S1": "E", "S2": "E", "S3": "NE", "S4": "N"} {
		stop, err := client.Queries.GetStop(context.Background(), stopID)
		require.NoError(t, err)
		assert.Equal(t, expected, nulls.StringOrEmpty(stop.Direction), stopID)
	}
}

// TestShapePointsReadErrorIsNotCached checks that a failed read is retried on
// the next lookup instead of being remembered, and that the cache counts
// only the successful read.
func TestShapePointsReadErrorIsNotCached(t *testing.T) {
	client := directionTestClient(t, buildDirectionFeed(t, []string{"0", "900", "2000", "3000"}, increasingDirectionShape))
	db := &shapeReadCountingDB{DBTX: client.DB}
	calculator := NewAdvancedDirectionCalculator(gtfsdb.New(db))
	calculator.recentShapes = newRecentShapes(precomputeShapeCachePoints)

	db.fail.Store(true)
	_, err := calculator.shapePoints(context.Background(), "SH1")
	require.Error(t, err)

	db.fail.Store(false)
	shape, err := calculator.shapePoints(context.Background(), "SH1")
	require.NoError(t, err)
	assert.Len(t, shape.points, len(increasingDirectionShape))
	assert.EqualValues(t, 2, db.reads.Load())

	// The third lookup is a hit and doesn't read. The failed read isn't
	// counted as one.
	_, err = calculator.shapePoints(context.Background(), "SH1")
	require.NoError(t, err)
	assert.EqualValues(t, 2, db.reads.Load())
	assert.Equal(t, shapeCacheStats{lookups: 3, hits: 1, reads: 1}, calculator.recentShapes.lookupStats())
}
