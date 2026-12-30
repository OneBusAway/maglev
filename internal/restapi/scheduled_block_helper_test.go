package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// Pure-function tests — no DB or test API needed.
func TestInterpolateBlockDistance_EmptyStops(t *testing.T) {
	assert.Equal(t, 0.0, interpolateBlockDistance(nil, 1000, true))
}

func TestInterpolateBlockDistance_BeforeFirstStop(t *testing.T) {
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 200, DistanceAlongBlock: 500},
	}
	// currentSeconds = 50 < first.EffectiveStopSeconds → clamped to first.distance
	assert.Equal(t, 0.0, interpolateBlockDistance(stops, 50, true))
}

func TestInterpolateBlockDistance_AfterLastStop(t *testing.T) {
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 200, DistanceAlongBlock: 500},
	}
	// currentSeconds = 300 > last → clamped to last.distance
	assert.Equal(t, 500.0, interpolateBlockDistance(stops, 300, true))
}

func TestInterpolateBlockDistance_ExactStopTimes(t *testing.T) {
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 200, DistanceAlongBlock: 500},
		{EffectiveStopSeconds: 300, DistanceAlongBlock: 1500},
	}
	// Exact-match boundaries — the loop's first hit returns from-stop's distance
	assert.Equal(t, 0.0, interpolateBlockDistance(stops, 100, true))
	assert.Equal(t, 500.0, interpolateBlockDistance(stops, 200, true))
	assert.Equal(t, 1500.0, interpolateBlockDistance(stops, 300, true))
}

func TestInterpolateBlockDistance_LinearMidpoint(t *testing.T) {
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 200, DistanceAlongBlock: 1000},
	}
	// Halfway in time → halfway in distance
	assert.Equal(t, 500.0, interpolateBlockDistance(stops, 150, true))
	// Quarter-way
	assert.Equal(t, 250.0, interpolateBlockDistance(stops, 125, true))
}

// A vehicle dwelling at a stop stays at that stop until it departs, rather than
// being placed behind it.
func TestInterpolateBlockDistance_DwellAtFromStop(t *testing.T) {
	tests := []struct {
		name           string
		stops          []blockStopMetric
		currentSeconds int64
		monotonic      bool
	}{
		{
			name: "monotonic",
			stops: []blockStopMetric{
				{EffectiveStopSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
				{EffectiveStopSeconds: 100, DepartureSeconds: 200, DistanceAlongBlock: 1000},
				{EffectiveStopSeconds: 300, DepartureSeconds: 300, DistanceAlongBlock: 2000},
			},
			currentSeconds: 150,
			monotonic:      true,
		},
		{
			name: "non-monotonic at the stop's arrival",
			stops: []blockStopMetric{
				{EffectiveStopSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
				{EffectiveStopSeconds: 100, DepartureSeconds: 200, DistanceAlongBlock: 1000},
				{EffectiveStopSeconds: 300, DepartureSeconds: 300, DistanceAlongBlock: 2000},
				{EffectiveStopSeconds: 250, DepartureSeconds: 250, DistanceAlongBlock: 3000},
				{EffectiveStopSeconds: 400, DepartureSeconds: 400, DistanceAlongBlock: 4000},
			},
			currentSeconds: 100,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, 1000.0, interpolateBlockDistance(tt.stops, tt.currentSeconds, tt.monotonic))
		})
	}
}

// TestInterpolateBlockDistance_NonMonotonicUsesLinearScan pins the fallback
// path: with monotonic=false, the function must find the correct bracketing
// pair via linear scan even when EffectiveStopSeconds are out of order.
// Binary search on the same input would return a wrong bracket.
func TestInterpolateBlockDistance_NonMonotonicUsesLinearScan(t *testing.T) {
	// Out-of-order stops: middle entry has an earlier time than its neighbors.
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 50, DistanceAlongBlock: 250}, // out of order
		{EffectiveStopSeconds: 300, DistanceAlongBlock: 1000},
	}
	// Linear-scan fallback should still resolve currentSeconds=200 between
	// index 1 (t=50) and index 2 (t=300) — bracketing along slice order.
	got := interpolateBlockDistance(stops, 200, false)
	// ratio = (200-50)/(300-50) = 0.6 → 250 + 0.6*(1000-250) = 700
	assert.InDelta(t, 700.0, got, 0.001)
}

// TestFindNextStopIndex_NonMonotonicUsesLinearScan pins the same fallback
// on the NextStopIndex selection so it stays consistent with the
// interpolation path.
func TestFindNextStopIndex_NonMonotonicUsesLinearScan(t *testing.T) {
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100},
		{EffectiveStopSeconds: 50}, // out of order
		{EffectiveStopSeconds: 300},
	}
	// currentSeconds=60 — linear scan finds the first stop with time >= 60,
	// which is index 0 (t=100). Binary search on unsorted input would return
	// a different index.
	assert.Equal(t, 0, findNextStopIndex(stops, 60, false))
	assert.Equal(t, 2, findNextStopIndex(stops, 200, false))
	assert.Equal(t, -1, findNextStopIndex(stops, 400, false))
}

func TestStopsAreMonotonic(t *testing.T) {
	assert.True(t, stopsAreMonotonic(nil))
	assert.True(t, stopsAreMonotonic([]blockStopMetric{{EffectiveStopSeconds: 100}}))
	assert.True(t, stopsAreMonotonic([]blockStopMetric{
		{EffectiveStopSeconds: 100},
		{EffectiveStopSeconds: 100}, // ties are OK (non-decreasing)
		{EffectiveStopSeconds: 200},
	}))
	assert.False(t, stopsAreMonotonic([]blockStopMetric{
		{EffectiveStopSeconds: 100},
		{EffectiveStopSeconds: 50},
	}))
}

func TestInterpolateBlockDistance_ZeroSpan(t *testing.T) {
	// Two stops with identical EffectiveStopSeconds; the function must avoid /0.
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 250},
		{EffectiveStopSeconds: 100, DistanceAlongBlock: 250},
		{EffectiveStopSeconds: 200, DistanceAlongBlock: 1000},
	}
	// currentSeconds = 100 falls in the first interval [100, 100] (span 0).
	// Must not panic; returns the from-stop's distance.
	assert.Equal(t, 250.0, interpolateBlockDistance(stops, 100, true))
}

// TestHaversineStopDistances_MonotonicAndNonZero pins the shapeless-trip
// fallback (docs/scheduled_block_helper.go). When a block trip has no
// usable shape, we accumulate haversine between consecutive stop
// coordinates so every stop gets a distinct DistanceAlongBlock and the
// trip contributes a real length to the block cursor. Without this,
// shapeless trips silently collapse to zero.
func TestHaversineStopDistances_MonotonicAndNonZero(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{StopID: "A", StopSequence: 1},
		{StopID: "B", StopSequence: 2},
		{StopID: "C", StopSequence: 3},
	}
	stopByID := map[string]gtfsdb.Stop{
		"A": {ID: "A", Lat: 0.0, Lon: 0.0},
		"B": {ID: "B", Lat: 0.0, Lon: 0.00050}, // ~55.6 m east of A
		"C": {ID: "C", Lat: 0.0, Lon: 0.00100}, // ~55.6 m east of B
	}
	dists, total := haversineStopDistances(stopIDsOf(stopTimes), stopByID)
	require.Len(t, dists, 3)
	assert.Equal(t, 0.0, dists[0], "first stop is always the origin (0)")
	assert.InDelta(t, 55.6, dists[1], 1.0, "second stop ~55.6m from origin")
	assert.InDelta(t, 111.2, dists[2], 1.0, "third stop ~111.2m from origin")
	assert.InDelta(t, 111.2, total, 1.0, "total equals last stop's cumulative distance")

	// Monotonic non-decreasing — required for the block cursor to advance
	// correctly across shapeless trips.
	for i := 1; i < len(dists); i++ {
		assert.GreaterOrEqual(t, dists[i], dists[i-1],
			"cumulative distances must be non-decreasing (stop %d vs %d)", i-1, i)
	}
}

// TestHaversineStopDistances_UnknownStopSkipsGracefully covers the case
// where a stop_id in the trip's stop_times has no matching row in stopByID.
// The gap between the missing stop's neighbours is dropped; nothing panics.
func TestHaversineStopDistances_UnknownStopSkipsGracefully(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{StopID: "A", StopSequence: 1},
		{StopID: "MISSING", StopSequence: 2},
		{StopID: "C", StopSequence: 3},
	}
	stopByID := map[string]gtfsdb.Stop{
		"A": {ID: "A", Lat: 0.0, Lon: 0.0},
		"C": {ID: "C", Lat: 0.0, Lon: 0.00100},
	}
	dists, total := haversineStopDistances(stopIDsOf(stopTimes), stopByID)
	require.Len(t, dists, 3)
	assert.Equal(t, 0.0, dists[0])
	// The A→MISSING and MISSING→C legs both skip (prev/curr coord missing);
	// total stays 0 for this pair. This is degraded but doesn't panic.
	assert.Equal(t, 0.0, dists[1])
	assert.Equal(t, 0.0, dists[2])
	assert.Equal(t, 0.0, total)
}

// TestHaversineStopDistances_EmptyStopTimes ensures the empty-input case
// returns cleanly.
func TestHaversineStopDistances_EmptyStopTimes(t *testing.T) {
	dists, total := haversineStopDistances(nil, nil)
	assert.Empty(t, dists)
	assert.Equal(t, 0.0, total)
}

func TestPositionAndOrientationAtDistance_UnusableShape(t *testing.T) {
	pos, orient := positionAndOrientationAtDistance(nil, nil, 100)
	assert.Nil(t, pos)
	assert.Equal(t, -1.0, orient)

	// Mismatched lengths
	pos, orient = positionAndOrientationAtDistance(
		[]gtfs.ShapePoint{{Latitude: 1, Longitude: 1}},
		[]float64{0, 100},
		50,
	)
	assert.Nil(t, pos)
	assert.Equal(t, -1.0, orient)
}

func TestPositionAndOrientationAtDistance_ClampsBeforeStart(t *testing.T) {
	// East-pointing two-point shape ~111 km long (1° longitude at equator).
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: 1},
	}
	cum := []float64{0, 100000}
	pos, orient := positionAndOrientationAtDistance(shape, cum, -10)
	require.NotNil(t, pos)
	assert.InDelta(t, 0.0, pos.Lat, 1e-9)
	assert.InDelta(t, 0.0, pos.Lon, 1e-9)
	// Heading East corresponds to 0° in OBA's convention (0=East, 90=North).
	assert.InDelta(t, 0.0, orient, 1e-6)
}

func TestPositionAndOrientationAtDistance_ClampsAfterEnd(t *testing.T) {
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: 1},
	}
	cum := []float64{0, 100000}
	pos, _ := positionAndOrientationAtDistance(shape, cum, 999999)
	require.NotNil(t, pos)
	assert.InDelta(t, 0.0, pos.Lat, 1e-9)
	assert.InDelta(t, 1.0, pos.Lon, 1e-9)
}

func TestPositionAndOrientationAtDistance_Midsegment(t *testing.T) {
	// Two segments: (0,0) → (0,1) → (0,2)
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: 1},
		{Latitude: 0, Longitude: 2},
	}
	cum := []float64{0, 100, 200}
	// distance 150 falls in segment 1 (100..200), 50% through → lon 1.5
	pos, orient := positionAndOrientationAtDistance(shape, cum, 150)
	require.NotNil(t, pos)
	assert.InDelta(t, 0.0, pos.Lat, 1e-9)
	assert.InDelta(t, 1.5, pos.Lon, 1e-9)
	// Still heading East
	assert.InDelta(t, 0.0, orient, 1e-6)
}

func TestPositionAndOrientationAtDistance_NorthSegment(t *testing.T) {
	// Pure-north segment: heading should be ≈ 90°.
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 1, Longitude: 0},
	}
	cum := []float64{0, 111000}
	_, orient := positionAndOrientationAtDistance(shape, cum, 55500)
	assert.InDelta(t, 90.0, orient, 1e-6)
}

// TestPositionAndOrientationAtDistance_Antimeridian covers both sides of a
// crossing and the headings returned when distance clamps to either endpoint.
func TestPositionAndOrientationAtDistance_Antimeridian(t *testing.T) {
	tests := []struct {
		name                string
		fromLon, toLon      float64
		beforeLon, afterLon float64
		orientation         float64
	}{
		{"eastbound", 179.95, -179.95, 179.983333333, -179.983333333, 0},
		{"westbound", -179.95, 179.95, -179.983333333, 179.983333333, 180},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shape := []gtfs.ShapePoint{
				{Latitude: -16.8, Longitude: tt.fromLon},
				{Latitude: -16.8, Longitude: tt.toLon},
			}
			cumulative := preCalculateCumulativeDistances(shape)
			for _, sample := range []struct {
				name    string
				ratio   float64
				wantLon float64
			}{
				{"before start", -1, tt.fromLon},
				{"before crossing", 1.0 / 3, tt.beforeLon},
				{"after crossing", 2.0 / 3, tt.afterLon},
				{"after end", 2, tt.toLon},
			} {
				t.Run(sample.name, func(t *testing.T) {
					position, orientation := positionAndOrientationAtDistance(shape, cumulative, sample.ratio*cumulative[1])
					require.NotNil(t, position)
					assert.InDelta(t, -16.8, position.Lat, 1e-9)
					assert.InDelta(t, sample.wantLon, position.Lon, 1e-6)
					assert.InDelta(t, tt.orientation, orientation, 1e-6)
				})
			}
		})
	}
}

func TestMetricsForStop_TargetMissing(t *testing.T) {
	snap := &scheduledBlockSnapshot{
		Stops:     nil,
		StopIndex: map[scheduledStopKey]int{},
	}
	d, n, ok := snap.metricsForStop("trip-X", 5)
	assert.False(t, ok)
	assert.Equal(t, 0.0, d)
	assert.Equal(t, 0, n)
}

func TestMetricsForStop_SingleTripBlock(t *testing.T) {
	// 3-stop block, currentTime sits between stop 1 and stop 2.
	// Build by hand so we test ONLY the metricsForStop math.
	stops := []blockStopMetric{
		{TripID: "A", StopSequenceInTrip: 1, BlockSequence: 0, DistanceAlongBlock: 0, EffectiveStopSeconds: 100},
		{TripID: "A", StopSequenceInTrip: 2, BlockSequence: 1, DistanceAlongBlock: 500, EffectiveStopSeconds: 200},
		{TripID: "A", StopSequenceInTrip: 3, BlockSequence: 2, DistanceAlongBlock: 1500, EffectiveStopSeconds: 300},
	}
	snap := &scheduledBlockSnapshot{
		Stops:              stops,
		StopIndex:          buildStopIndex(stops),
		DistanceAlongBlock: 250, // halfway between stop 1 and stop 2
		NextStopIndex:      1,   // stop 2 (BlockSequence=1) is next
		InRange:            true,
	}

	// Target = stop 1 (BlockSeq 0, dist 0): bus has just passed it.
	d, n, ok := snap.metricsForStop("A", 1)
	require.True(t, ok)
	assert.Equal(t, 0-250.0, d) // −250 m (past)
	assert.Equal(t, 0-1, n)     // −1 stop (past)

	// Target = stop 2 (BlockSeq 1, dist 500): bus is approaching.
	d, n, ok = snap.metricsForStop("A", 2)
	require.True(t, ok)
	assert.Equal(t, 250.0, d)
	assert.Equal(t, 0, n) // 1 − 1 = 0, already at next

	// Target = stop 3 (BlockSeq 2, dist 1500).
	d, n, ok = snap.metricsForStop("A", 3)
	require.True(t, ok)
	assert.Equal(t, 1250.0, d)
	assert.Equal(t, 1, n) // 2 − 1
}

func TestMetricsForStop_MultiTripBlock_NumberOfStopsAwayCanExceedTripLength(t *testing.T) {
	// Two trips in one block. Target stop on trip B; "next stop" still on trip A.
	// This is the case the Java response showed with numberOfStopsAway > trip's stop count.
	stops := []blockStopMetric{
		{TripID: "A", StopSequenceInTrip: 1, BlockSequence: 0, DistanceAlongBlock: 0, EffectiveStopSeconds: 100},
		{TripID: "A", StopSequenceInTrip: 2, BlockSequence: 1, DistanceAlongBlock: 1000, EffectiveStopSeconds: 200},
		{TripID: "B", StopSequenceInTrip: 1, BlockSequence: 2, DistanceAlongBlock: 2000, EffectiveStopSeconds: 300},
		{TripID: "B", StopSequenceInTrip: 2, BlockSequence: 3, DistanceAlongBlock: 3000, EffectiveStopSeconds: 400},
	}
	snap := &scheduledBlockSnapshot{
		Stops:              stops,
		StopIndex:          buildStopIndex(stops),
		DistanceAlongBlock: 200, // bus is early in trip A
		NextStopIndex:      1,   // next stop is A's stop 2 (BlockSeq 1)
		InRange:            true,
	}

	// Target = B's stop 2 (BlockSeq 3). Bus is 2 block-stops away from next stop.
	d, n, ok := snap.metricsForStop("B", 2)
	require.True(t, ok)
	assert.Equal(t, 2800.0, d)
	assert.Equal(t, 2, n) // 3 − 1
}

// TestMetricsForStop_NotInRangeRefusesClampedResults pins the InRange gate:
// when currentTime is BEFORE the block's first stop, interpolateBlockDistance
// clamps DistanceAlongBlock to stops[0]=0 and findNextStopIndex returns 0 (not
// -1), so the earlier guards don't catch this case. Without the InRange gate,
// an 08:00 request for a trip departing 23:00 would be reported as "14 stops
// away / 6 km" — a bus that hasn't left the depot rendered as imminent.
func TestMetricsForStop_NotInRangeRefusesClampedResults(t *testing.T) {
	stops := []blockStopMetric{
		{TripID: "A", StopSequenceInTrip: 1, BlockSequence: 0, DistanceAlongBlock: 0, EffectiveStopSeconds: 82800},    // 23:00
		{TripID: "A", StopSequenceInTrip: 2, BlockSequence: 1, DistanceAlongBlock: 3000, EffectiveStopSeconds: 84600}, // 23:30
		{TripID: "A", StopSequenceInTrip: 14, BlockSequence: 13, DistanceAlongBlock: 6000, EffectiveStopSeconds: 86000},
	}
	// currentTime=08:00 (28800s) is BEFORE the block starts.
	// interpolateBlockDistance clamps to 0; findNextStopIndex returns 0.
	snap := &scheduledBlockSnapshot{
		Stops:              stops,
		StopIndex:          buildStopIndex(stops),
		DistanceAlongBlock: 0,
		NextStopIndex:      0,
		InRange:            false,
	}

	// Without the InRange gate this would report d=6000, n=13 — completely wrong.
	d, n, ok := snap.metricsForStop("A", 14)
	assert.False(t, ok, "!InRange must refuse the clamped snapshot")
	assert.Equal(t, 0.0, d)
	assert.Equal(t, 0, n)
}

func TestMetricsForStop_DwellAtFinalStop(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{TripID: "A", StopID: "first", StopSequenceInTrip: 1, BlockSequence: 0, EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{TripID: "A", StopID: "mid", StopSequenceInTrip: 2, BlockSequence: 1, EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 100, DistanceAlongBlock: 1000},
		{TripID: "A", StopID: "final", StopSequenceInTrip: 3, BlockSequence: 2, EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 360, DistanceAlongBlock: 2000},
	}

	currentTime := serviceDate.Add(330 * time.Second)
	snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

	// Target = final stop (Sequence 3). Bus is dwelling at this stop.
	d, n, ok := snap.metricsForStop("A", 3)
	require.True(t, ok)
	assert.InDelta(t, 0.0, d, 0.001)
	assert.Equal(t, 0, n)

	// Target = first stop (Sequence 1). Bus has passed it.
	d, n, ok = snap.metricsForStop("A", 1)
	require.True(t, ok)
	assert.InDelta(t, -2000.0, d, 0.001)
	assert.Equal(t, -2, n)
}

func TestMetricsForStop_NextStopUnset(t *testing.T) {
	// currentTime is past every stop → NextStopIndex = -1. Mirroring Java's
	// behaviour, we report ok=false so the caller leaves distanceFromStop and
	// numberOfStopsAway at zero (rather than emitting a misleading negative
	// "you're N km past your stop" value for trips that ended hours ago).
	// Java reference: ScheduledBlockLocationServiceImpl returns null when
	// scheduleTime is past the block's last stop, which then causes
	// AbstractBlockLocationServiceImpl.getBlockLocation to return null and
	// applyBlockLocationToBean to skip the field assignment entirely.
	stops := []blockStopMetric{
		{TripID: "A", StopSequenceInTrip: 1, BlockSequence: 0, DistanceAlongBlock: 0, EffectiveStopSeconds: 100},
		{TripID: "A", StopSequenceInTrip: 2, BlockSequence: 1, DistanceAlongBlock: 500, EffectiveStopSeconds: 200},
	}
	snap := &scheduledBlockSnapshot{
		Stops:              stops,
		StopIndex:          buildStopIndex(stops),
		DistanceAlongBlock: 500,
		NextStopIndex:      -1,
	}

	d, n, ok := snap.metricsForStop("A", 1)
	assert.False(t, ok, "past-block-end should report no usable metrics")
	assert.Equal(t, 0.0, d)
	assert.Equal(t, 0, n)
}

func buildStopIndex(stops []blockStopMetric) map[scheduledStopKey]int {
	idx := make(map[scheduledStopKey]int, len(stops))
	for i, s := range stops {
		idx[scheduledStopKey{TripID: s.TripID, StopSequenceInTrip: s.StopSequenceInTrip}] = i
	}
	return idx
}

// Integration tests — driven against the RABA fixture loaded by createTestApi.

// rabaServiceDate is a Monday in the RABA dataset's active service period,
// same value other tests in this package use.
var rabaServiceDate = time.Date(2024, 11, 4, 0, 0, 0, 0, time.UTC)

// findTripWithBlockAndShape returns the ID of the first RABA trip that has
// both a block_id and a shape_id — every DB-touching test needs both.
func findTripWithBlockAndShape(t testing.TB, api *RestAPI) string {
	t.Helper()
	var tripID string
	err := api.GtfsManager.GtfsDB.DB.QueryRowContext(context.Background(),
		`SELECT id FROM trips
		 WHERE block_id IS NOT NULL AND block_id != ''
		   AND shape_id IS NOT NULL AND shape_id != ''
		 LIMIT 1`,
	).Scan(&tripID)
	require.NoError(t, err, "RABA fixture should contain at least one trip with both block_id and shape_id")
	return tripID
}

// blockTripRefsFor returns refs for tripIDs, in the given order, with each
// trip's shape ID as stored in the database.
func blockTripRefsFor(t testing.TB, api *RestAPI, tripIDs ...string) []blockTripRef {
	t.Helper()
	trips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByIDs(context.Background(), tripIDs)
	require.NoError(t, err)
	shapeIDs := make(map[string]string, len(trips))
	for _, trip := range trips {
		shapeIDs[trip.ID] = nulls.StringOrEmpty(trip.ShapeID)
	}
	refs := make([]blockTripRef, len(tripIDs))
	for i, id := range tripIDs {
		refs[i] = blockTripRef{id: id, shapeID: shapeIDs[id]}
	}
	return refs
}

func TestBlockTripsForServiceDate_CarriesEachTripsShapeID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	refs := api.blockTripsForServiceDate(ctx, findTripWithBlockAndShape(t, api), rabaServiceDate)
	require.NotEmpty(t, refs)

	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.id
	}
	assert.Equal(t, blockTripRefsFor(t, api, ids...), refs)
}

func TestBlockTripsForServiceDate_FallbackCarriesTripShape(t *testing.T) {
	api := &RestAPI{Application: &app.Application{GtfsManager: newTestManagerNoData(t)}}
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "agency", Name: "Agency", Url: "https://example.com", Timezone: "UTC"})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "route", AgencyID: "agency", Type: 3})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "service", Monday: 1, StartDate: "20240101", EndDate: "20251231"})
	require.NoError(t, err)
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: "blockless", RouteID: "route", ServiceID: "service", ShapeID: sql.NullString{String: "shape", Valid: true}})
	require.NoError(t, err)

	refs := api.blockTripsForServiceDate(ctx, "blockless", rabaServiceDate)

	assert.Equal(t, []blockTripRef{{id: "blockless", shapeID: "shape"}}, refs)
}

func TestBlockTripIDsForServiceDate_ReturnsBlockMembers(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)

	ids := api.blockTripIDsForServiceDate(ctx, tripID, rabaServiceDate)
	assert.NotEmpty(t, ids)
	assert.Contains(t, ids, tripID, "target trip should be in its own block's member list")
}

func TestBlockTripIDsForServiceDate_FallsBackForUnknownTrip(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	const unknown = "trip-that-does-not-exist"
	ids := api.blockTripIDsForServiceDate(ctx, unknown, rabaServiceDate)
	assert.Equal(t, []string{unknown}, ids,
		"unknown trip should fall back to a one-trip block containing itself")
}

func TestBlockTripIDsForServiceDate_FallsBackForBlocklessTrip(t *testing.T) {
	api := &RestAPI{Application: &app.Application{GtfsManager: newTestManagerNoData(t)}}
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "agency", Name: "Agency", Url: "https://example.com", Timezone: "UTC"})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "route", AgencyID: "agency", Type: 3})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "service", Monday: 1, StartDate: "20240101", EndDate: "20251231"})
	require.NoError(t, err)
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: "blockless", RouteID: "route", ServiceID: "service"})
	require.NoError(t, err)

	ids := api.blockTripIDsForServiceDate(ctx, "blockless", rabaServiceDate)

	assert.Equal(t, []string{"blockless"}, ids, "a trip with no block is its own one-trip block")
}

func TestBlockTripIDsForServiceDate_BlocklessTripSharesID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	// Retrieve an existing active service on rabaServiceDate.
	serviceIDs, err := queries.GetActiveServiceIDsForDate(ctx, rabaServiceDate.Format("20060102"))
	require.NoError(t, err)
	require.NotEmpty(t, serviceIDs)
	serviceID := serviceIDs[0]

	// Use a dedicated route for this test to avoid polluting existing routes.
	agencies := mustGetAgencies(t, api)
	require.NotEmpty(t, agencies)
	const testRouteID = "blockless-test-route"
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID:       testRouteID,
		AgencyID: agencies[0].ID,
		Type:     3,
	})
	require.NoError(t, err)

	// Blockless trip 'X'
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        "X",
		RouteID:   testRouteID,
		ServiceID: serviceID,
		BlockID:   nulls.String(""),
	})
	require.NoError(t, err)

	// Trip 'Y' with block_id = "X"
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        "Y",
		RouteID:   testRouteID,
		ServiceID: serviceID,
		BlockID:   nulls.String("X"),
	})
	require.NoError(t, err)

	ids := api.blockTripIDsForServiceDate(ctx, "X", rabaServiceDate)
	assert.ElementsMatch(t, []string{"Y", "X"}, ids,
		"blockTripIDsForServiceDate for blockless trip X should return both trips sharing the block")
}

func TestLoadBlockTripData_PopulatesStopTimesAndShape(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)
	data := api.loadBlockTripData(ctx, blockTripRefsFor(t, api, tripID))

	require.Len(t, data, 1)
	d := data[0]
	assert.Equal(t, tripID, d.id)
	assert.NotEmpty(t, d.stopTimes, "trip should have stop times")
	assert.True(t, d.hasPersistedGeometry, "trip should use persisted geometry")
	assert.True(t, d.hasShape, "shaped trip should record hasShape=true")
	assert.Empty(t, d.shapePoints, "loadBlockTripData should skip loading full shape points when geometry is persisted")
	assert.Greater(t, d.totalDist, 0.0, "persisted total distance should be > 0")
	assert.Len(t, d.persistedStopDistances, len(d.stopTimes), "persisted stop distances should align with stop times")
	assert.NotNil(t, d.shapeStart, "shape start coordinates should be persisted")
	assert.NotNil(t, d.shapeEnd, "shape end coordinates should be persisted")
	assert.LessOrEqual(t, d.firstSeconds, d.lastSeconds, "first stop must not be after last stop")
}

// Block-mates usually run the same shape, so each distinct shape is loaded
// and measured once and its points shared, with the same values a one-trip
// load gives.
func TestLoadBlockTripData_SharesShapeAcrossBlockMates(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	var firstTripID, secondTripID string
	err := api.GtfsManager.GtfsDB.DB.QueryRowContext(ctx,
		`SELECT a.id, b.id FROM trips a
		 JOIN trips b ON b.shape_id = a.shape_id AND b.id > a.id
		 WHERE a.shape_id IS NOT NULL AND a.shape_id != ''
		 LIMIT 1`,
	).Scan(&firstTripID, &secondTripID)
	require.NoError(t, err, "RABA fixture should contain two trips sharing a shape")

	refs := blockTripRefsFor(t, api, firstTripID, secondTripID)
	shapes := api.loadBlockShapes(ctx, refs)
	require.Len(t, shapes, 2)

	for _, ref := range refs {
		alone := api.loadBlockShapes(ctx, []blockTripRef{ref})
		require.Len(t, alone, 1)
		assert.Equal(t, alone[ref.id].points, shapes[ref.id].points, "trip %s shape points", ref.id)
		assert.Equal(t, alone[ref.id].cumDistances, shapes[ref.id].cumDistances, "trip %s cumulative distances", ref.id)
		assert.Equal(t, alone[ref.id].totalDist, shapes[ref.id].totalDist, "trip %s total distance", ref.id)
	}
	firstShape, secondShape := shapes[firstTripID], shapes[secondTripID]
	require.NotEmpty(t, firstShape.points)
	assert.Same(t, &firstShape.points[0], &secondShape.points[0], "block-mates should share one copy of the shape")
	assert.Same(t, &firstShape.cumDistances[0], &secondShape.cumDistances[0], "block-mates should share one copy of the cumulative distances")
}

// A trip with no shape_id is left out of the shape map, so emitBlockStops
// falls back to haversine for it, while its shaped block-mate keeps its shape.
func TestLoadBlockShapes_OmitsShapelessTrip(t *testing.T) {
	api := &RestAPI{Application: &app.Application{GtfsManager: newTestManagerNoData(t)}}
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "agency", Name: "Agency", Url: "https://example.com", Timezone: "UTC"})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "route", AgencyID: "agency", Type: 3})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "service", Monday: 1, StartDate: "20250101", EndDate: "20251231"})
	require.NoError(t, err)
	for i, point := range []gtfs.ShapePoint{{Latitude: 40.58, Longitude: -122.39}, {Latitude: 40.59, Longitude: -122.38}} {
		_, err = q.CreateShape(ctx, gtfsdb.CreateShapeParams{ShapeID: "shape", Lat: point.Latitude, Lon: point.Longitude, ShapePtSequence: int64(i)})
		require.NoError(t, err)
	}
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: "shaped", RouteID: "route", ServiceID: "service", ShapeID: sql.NullString{String: "shape", Valid: true}})
	require.NoError(t, err)
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: "shapeless", RouteID: "route", ServiceID: "service"})
	require.NoError(t, err)

	shapes := api.loadBlockShapes(ctx, []blockTripRef{{id: "shaped", shapeID: "shape"}, {id: "shapeless"}})

	require.Contains(t, shapes, "shaped")
	assert.Len(t, shapes["shaped"].points, 2)
	assert.Len(t, shapes["shaped"].cumDistances, 2)
	assert.Greater(t, shapes["shaped"].totalDist, 0.0)
	assert.NotContains(t, shapes, "shapeless")
}

// The trips' order is the block order emitBlockStops walks, so it must follow
// the input rather than any map built along the way.
func TestLoadBlockTripData_KeepsInputOrder(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	refs := api.blockTripsForServiceDate(ctx, findTripWithBlockAndShape(t, api), rabaServiceDate)
	require.Greater(t, len(refs), 2, "need a block with several trips")
	slices.Reverse(refs)

	for range 5 {
		data := api.loadBlockTripData(ctx, refs)
		require.Len(t, data, len(refs), "every RABA block trip has stop times")
		for i, d := range data {
			require.Equal(t, refs[i].id, d.id)
		}
	}
}

// TestEmitBlockStops_ShapelessTripFromStopTimesAlone checks that a block trip's
// stop times are all emitBlockStops needs: a trip built with stop times and no
// shape gets one metric per stop, measured stop to stop.
func TestEmitBlockStops_ShapelessTripFromStopTimesAlone(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	stops, err := api.GtfsManager.GtfsDB.Queries.ListStops(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stops), 2)
	trip := blockTripData{
		id: "shapeless",
		stopTimes: []gtfsdb.GetBlockStopTimesForTripIDsRow{
			{TripID: "shapeless", StopID: stops[0].ID, StopSequence: 1},
			{TripID: "shapeless", StopID: stops[1].ID, StopSequence: 2},
		},
	}

	metrics, tripOffsets := api.emitBlockStops(ctx, []blockTripData{trip})

	require.Len(t, metrics, 2)
	assert.Equal(t, []float64{0}, tripOffsets)
	assert.Equal(t, stops[0].ID, metrics[0].StopID)
	assert.Equal(t, stops[1].ID, metrics[1].StopID)
	assert.Zero(t, metrics[0].DistanceAlongTrip)
	assert.Positive(t, metrics[1].DistanceAlongTrip, "the second stop should be measured from the first")
}

// TestPersistedShapelessTrip_PreservesZeroStatusTotalAndBlockCursor checks that
// persisted geometry for shapeless trips matches runtime fallback: the status-
// facing ActiveTripTotalDistance stays 0 while the haversine trip length still
// advances the block distance cursor for subsequent trips in the block.
func TestPersistedShapelessTrip_PreservesZeroStatusTotalAndBlockCursor(t *testing.T) {
	api := &RestAPI{Application: &app.Application{GtfsManager: newTestManagerNoData(t)}}
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "agency", Name: "Agency", Url: "https://example.com", Timezone: "UTC"})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "route", AgencyID: "agency", Type: 3})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: "service", Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20250101", EndDate: "20251231",
	})
	require.NoError(t, err)

	s1 := gtfsdb.CreateStopParams{ID: "s1", Name: sql.NullString{String: "Stop 1", Valid: true}, Lat: 40.58, Lon: -122.39}
	s2 := gtfsdb.CreateStopParams{ID: "s2", Name: sql.NullString{String: "Stop 2", Valid: true}, Lat: 40.59, Lon: -122.38}
	_, err = q.CreateStop(ctx, s1)
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, s2)
	require.NoError(t, err)

	haversineLen := utils.Distance(s1.Lat, s1.Lon, s2.Lat, s2.Lon)
	require.Positive(t, haversineLen)

	blockID := sql.NullString{String: "blk", Valid: true}
	for _, tc := range []struct {
		id         string
		start, end int64
		from, to   string
	}{
		{"t1", int64(8 * time.Hour), int64(8*time.Hour + 10*time.Minute), "s1", "s2"},
		{"t2", int64(8*time.Hour + 20*time.Minute), int64(8*time.Hour + 30*time.Minute), "s2", "s1"},
	} {
		_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
			ID: tc.id, RouteID: "route", ServiceID: "service", BlockID: blockID,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tc.id, StopID: tc.from, StopSequence: 1, ArrivalTime: tc.start, DepartureTime: tc.start,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tc.id, StopID: tc.to, StopSequence: 2, ArrivalTime: tc.end, DepartureTime: tc.end,
		})
		require.NoError(t, err)
		require.NoError(t, q.CreateTripGeometry(ctx, gtfsdb.CreateTripGeometryParams{
			TripID: tc.id, TotalDistanceM: haversineLen, HasShape: 0,
		}))
		require.NoError(t, q.CreateTripStopDistance(ctx, gtfsdb.CreateTripStopDistanceParams{
			TripID: tc.id, StopSequence: 1, DistanceAlongTripM: 0,
		}))
		require.NoError(t, q.CreateTripStopDistance(ctx, gtfsdb.CreateTripStopDistanceParams{
			TripID: tc.id, StopSequence: 2, DistanceAlongTripM: haversineLen,
		}))
	}

	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	midT1 := serviceDate.Add(8*time.Hour + 5*time.Minute)
	midT2 := serviceDate.Add(8*time.Hour + 25*time.Minute)

	persistedT1 := api.computeScheduledBlockSnapshot(ctx, "t1", midT1, serviceDate)
	require.NotNil(t, persistedT1)
	persistedT2 := api.computeScheduledBlockSnapshot(ctx, "t2", midT2, serviceDate)
	require.NotNil(t, persistedT2)

	require.NoError(t, q.ClearTripStopDistances(ctx))
	require.NoError(t, q.ClearTripGeometry(ctx))

	fallbackT1 := api.computeScheduledBlockSnapshot(ctx, "t1", midT1, serviceDate)
	require.NotNil(t, fallbackT1)
	fallbackT2 := api.computeScheduledBlockSnapshot(ctx, "t2", midT2, serviceDate)
	require.NotNil(t, fallbackT2)

	assert.Zero(t, fallbackT1.ActiveTripTotalDistance, "fallback shapeless trip should keep zero status total")
	assert.Equal(t, fallbackT1.ActiveTripTotalDistance, persistedT1.ActiveTripTotalDistance,
		"persisted shapeless trip must match fallback zero status total")
	assert.InDelta(t, fallbackT1.DistanceAlongBlock, persistedT1.DistanceAlongBlock, 1e-6)
	assert.Equal(t, fallbackT2.ActiveTripTotalDistance, persistedT2.ActiveTripTotalDistance,
		"persisted second shapeless trip must match fallback zero status total")
	assert.InDelta(t, fallbackT2.DistanceAlongBlock, persistedT2.DistanceAlongBlock, 1e-6,
		"block cursor must advance by the first shapeless trip's haversine length")
	assert.Greater(t, persistedT2.DistanceAlongBlock, haversineLen)
}

func TestLoadBlockTripData_SkipsTripsWithNoData(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	data := api.loadBlockTripData(ctx, []blockTripRef{{id: "trip-does-not-exist"}})
	assert.Empty(t, data)
}

func TestFetchStopCoords_DedupesAndReturnsMap(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)
	require.NotEmpty(t, stopTimes)

	coords, err := api.fetchStopCoords(ctx, stopIDsOf(stopTimes))
	require.NoError(t, err)
	require.NotNil(t, coords)
	for _, st := range stopTimes {
		stop, ok := coords[st.StopID]
		assert.True(t, ok, "stop %q should be in coord map", st.StopID)
		assert.NotEqual(t, 0.0, stop.Lat, "stop lat should be non-zero")
		assert.NotEqual(t, 0.0, stop.Lon, "stop lon should be non-zero")
	}
}

func TestFetchStopCoords_EmptyInput(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	coords, err := api.fetchStopCoords(context.Background(), nil)
	require.NoError(t, err)
	assert.Nil(t, coords)
}

// TestFetchStopCoords_PropagatesError guards against the lookup
// failure turning into a silent nil map: a request-path caller
// (scheduledTripIDsInBounds) must see the error and return a 500 rather than
// a plausible-looking short list.
func TestFetchStopCoords_PropagatesError(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	coords, err := api.fetchStopCoords(ctx, []string{"any-stop"})
	require.Error(t, err)
	assert.Nil(t, coords)
}

// TestFetchStopCoords_BatchesLargeStopSets guards against an
// unbatched regression: an unbounded caller — the scheduled-position
// candidate set among stop_times — can push the unique stop count past a
// batch boundary, and the batches must concatenate correctly rather than
// silently dropping rows from any but the first.
//
// RABA's fixture has only 375 unique stops, well under utils.IDsPerBatchedQuery, so
// the unique ID set is padded with synthetic stop IDs that don't exist in the
// DB (GetStopsByIDs simply returns fewer rows for those). Real stop IDs are
// interleaved before and after the synthetic block so some land in the first
// batch and some in the last — proving concatenation, not just that the loop
// ran once.
func TestFetchStopCoords_BatchesLargeStopSets(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	stops, err := api.GtfsManager.GtfsDB.Queries.ListStops(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, stops)

	half := len(stops) / 2
	var stopTimes []gtfsdb.StopTime
	for _, stop := range stops[:half] {
		stopTimes = append(stopTimes, gtfsdb.StopTime{StopID: stop.ID})
	}

	syntheticCount := utils.IDsPerBatchedQuery + 100
	for i := 0; i < syntheticCount; i++ {
		stopTimes = append(stopTimes, gtfsdb.StopTime{StopID: fmt.Sprintf("synthetic-stop-%d", i)})
	}

	for _, stop := range stops[half:] {
		stopTimes = append(stopTimes, gtfsdb.StopTime{StopID: stop.ID})
	}

	uniqueIDs := make(map[string]struct{}, len(stopTimes))
	for _, st := range stopTimes {
		uniqueIDs[st.StopID] = struct{}{}
	}
	require.Greater(t, len(uniqueIDs), utils.IDsPerBatchedQuery,
		"the deduped ID set must span more than one batch for this test to mean anything")

	coords, err := api.fetchStopCoords(ctx, stopIDsOf(stopTimes))
	require.NoError(t, err)
	require.NotNil(t, coords)
	for _, stop := range stops {
		_, ok := coords[stop.ID]
		assert.True(t, ok, "stop %q should be in coord map", stop.ID)
	}
	_, ok := coords["synthetic-stop-0"]
	assert.False(t, ok, "synthetic stop IDs don't exist in the DB and should not appear")
}

func TestComputeScheduledBlockSnapshot_BasicShape(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)

	// Pick a currentTime in the middle of the service day so we land inside the trip.
	currentTime := rabaServiceDate.Add(12 * time.Hour)
	snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
	require.NotNil(t, snap, "snapshot should be built for a real RABA trip")

	assert.NotEmpty(t, snap.Stops)
	assert.Equal(t, len(snap.Stops), len(snap.StopIndex), "StopIndex must cover every stop")

	// Stops slice is ordered by block sequence == position in slice
	for i, s := range snap.Stops {
		assert.Equal(t, i, s.BlockSequence, "BlockSequence should match slice position")
	}

	// Cumulative DistanceAlongBlock is monotonically non-decreasing.
	for i := 1; i < len(snap.Stops); i++ {
		assert.GreaterOrEqual(t, snap.Stops[i].DistanceAlongBlock, snap.Stops[i-1].DistanceAlongBlock,
			"DistanceAlongBlock must be monotonic (stop %d vs %d)", i-1, i)
	}
}

func TestComputeScheduledBlockSnapshot_ClampedBeforeBlockStarts(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)

	// 1 minute past midnight on serviceDate → before every block starts.
	currentTime := rabaServiceDate.Add(1 * time.Minute)
	snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
	require.NotNil(t, snap)

	// Block hasn't started — DistanceAlongBlock clamps to the first stop's
	// distance. Callers must gate on InRange before trusting ActiveTrip*
	// fields; matches Java's getScheduledBlockLocationBeforeStartOfBlock
	// (ScheduledBlockLocationServiceImpl.java:232-235) which still returns
	// a location with activeTrip = first block trip in the "clamped before
	// start" case.
	assert.Equal(t, snap.Stops[0].DistanceAlongBlock, snap.DistanceAlongBlock)
	assert.False(t, snap.InRange, "InRange must be false when currentTime precedes the block")
	assert.Equal(t, snap.Stops[0].TripID, snap.ActiveTripID,
		"distance-based picker resolves activeTripID to the first block trip when clamped before start")
	// NextStopIndex should point at the first stop.
	assert.GreaterOrEqual(t, snap.NextStopIndex, 0)
}

func TestComputeScheduledBlockSnapshot_ClampedAfterBlockEnds(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)

	// 1 day after the service date — way past every block.
	currentTime := rabaServiceDate.Add(48 * time.Hour)
	snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
	require.NotNil(t, snap)

	// All stops are in the past — NextStopIndex must be -1.
	assert.Equal(t, -1, snap.NextStopIndex)
	// DistanceAlongBlock clamps to the last stop.
	assert.Equal(t, snap.Stops[len(snap.Stops)-1].DistanceAlongBlock, snap.DistanceAlongBlock)
	// ActiveTripID is set to the latest trip (the block's last trip).
	assert.NotEmpty(t, snap.ActiveTripID, "after-block currentTime still picks an active trip")
}

func TestComputeScheduledBlockSnapshot_MetricsAtKnownTimes(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)

	// Build a snapshot in the middle of the service day, then use metricsForStop
	// to verify the documented sign convention.
	currentTime := rabaServiceDate.Add(12 * time.Hour)
	snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
	require.NotNil(t, snap)

	// Pick the very first stop on this trip; with currentTime at 12:00 the bus
	// has long since passed it, so distanceFromStop and numberOfStopsAway must
	// be ≤ 0.
	firstStop := snap.Stops[0]
	require.Equal(t, tripID, firstStop.TripID, "first stop of Stops should belong to the earliest block trip")

	d, n, ok := snap.metricsForStop(firstStop.TripID, firstStop.StopSequenceInTrip)
	require.True(t, ok)
	assert.LessOrEqual(t, d, 0.0, "first block stop must be behind the bus at noon")
	assert.LessOrEqual(t, n, 0, "first block stop must have numberOfStopsAway ≤ 0 at noon")
}

// TestComputeScheduledBlockSnapshot_TripStartBoundary pins Java's semantic
// (TripStatusBeanServiceImpl:283-292): ActiveTripScheduledDistance is the
// vehicle's position WITHIN the snapshot's active trip — the trip the
// vehicle is currently operating — and MUST be less than that active
// trip's total distance. Otherwise the response emits a value inconsistent
// with which trip it labels as "active" (see
// docs/scheduled_distance_boundary_bug.md).
//
// The failure mode this test catches: when the queried trip is a FUTURE
// trip in a multi-trip block and currentSeconds is before that trip
// starts, the snapshot should either (a) pick the currently-running
// earlier trip as active and report a position within its length, or
// (b) leave ActiveTripID empty. It must NOT report a value that exceeds
// ActiveTripTotalDistance, which would mean the offset math combined
// distances from different trips.
func TestComputeScheduledBlockSnapshot_TripStartBoundary(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	// Find a block with ≥3 trips so we can pick a middle one (avoids the
	// "first trip in block" edge case where activeTripOffset = 0 legitimately).
	var blockID string
	err := api.GtfsManager.GtfsDB.DB.QueryRowContext(ctx,
		`SELECT block_id FROM trips
		 WHERE block_id IS NOT NULL AND block_id != ''
		   AND shape_id IS NOT NULL AND shape_id != ''
		 GROUP BY block_id HAVING COUNT(*) >= 3
		 LIMIT 1`,
	).Scan(&blockID)
	require.NoError(t, err, "RABA should have a block with 3+ trips")

	rows, err := api.GtfsManager.GtfsDB.DB.QueryContext(ctx,
		`SELECT t.id, MIN(st.arrival_time) AS first_ns
		 FROM trips t
		 JOIN stop_times st ON st.trip_id = t.id
		 WHERE t.block_id = ?
		 GROUP BY t.id
		 ORDER BY first_ns`,
		blockID,
	)
	require.NoError(t, err)
	type tripRow struct {
		id       string
		firstSec int64
	}
	var trips []tripRow
	for rows.Next() {
		var r tripRow
		var firstNs int64
		require.NoError(t, rows.Scan(&r.id, &firstNs))
		r.firstSec = firstNs / int64(time.Second)
		trips = append(trips, r)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.GreaterOrEqual(t, len(trips), 3)

	// Target the second trip so it's neither first nor last.
	target := trips[1]
	t.Logf("block=%s target=%s firstSec=%d", blockID, target.id, target.firstSec)

	for _, offset := range []int64{-60, 0, 60} {
		currentTime := rabaServiceDate.Add(time.Duration(target.firstSec+offset) * time.Second)
		snap := api.computeScheduledBlockSnapshot(ctx, target.id, currentTime, rabaServiceDate)
		require.NotNil(t, snap, "snapshot must be non-nil at offset %+d", offset)

		if snap.ActiveTripID == "" {
			continue // Java's null-BlockLocation equivalent; downstream skips.
		}

		// The core invariant: the position within the active trip must be
		// less than that trip's total. Anything else means offset math
		// combined distances across different trips and the response would
		// emit values inconsistent with the labelled ActiveTripID.
		assert.LessOrEqual(t, snap.ActiveTripScheduledDistance, snap.ActiveTripTotalDistance+50.0,
			"offset %+ds: ActiveTripScheduledDistance=%.1f exceeds ActiveTripTotalDistance=%.1f — offset math combined trips",
			offset, snap.ActiveTripScheduledDistance, snap.ActiveTripTotalDistance)
	}
}

func TestProjectStopsInSequence_MonotonicAlongShape(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)
	refs := blockTripRefsFor(t, api, tripID)
	data := api.loadBlockTripData(ctx, refs)
	require.Len(t, data, 1)
	td := data[0]
	shape := api.loadBlockShapes(ctx, refs)[tripID]
	require.GreaterOrEqual(t, len(shape.points), 2, "trip should have a usable shape")
	require.Len(t, shape.cumDistances, len(shape.points))
	require.GreaterOrEqual(t, len(td.stopTimes), 2)

	stopByID, err := api.fetchStopCoords(ctx, td.stopIDs())
	require.NoError(t, err)
	require.NotNil(t, stopByID)

	distances := projectStopsInSequence(td.stopIDs(), stopByID, shape.points, shape.cumDistances)
	require.Len(t, distances, len(td.stopTimes))

	// Monotonicity is the key invariant — without it loop routes break.
	for i := 1; i < len(distances); i++ {
		assert.GreaterOrEqual(t, distances[i], distances[i-1],
			"distances must be monotonic in stop_sequence order (stop %d vs %d)", i-1, i)
	}
	assert.GreaterOrEqual(t, distances[0], 0.0)
	assert.LessOrEqual(t, distances[len(distances)-1], td.totalDist+1.0)
}

func TestProjectStopsInSequence_GracefulOnEmptyShape(t *testing.T) {
	// With nil shape and nil cumulative distances, projectStopsInSequence must
	// return a zeroed slice of the same length as the stop-times input rather
	// than panicking on nil dereference. Callers rely on the returned slice
	// being addressable at every index regardless of how degenerate the inputs
	// were.
	stopTimes := []gtfsdb.StopTime{{StopID: "x"}, {StopID: "y"}}
	distances := projectStopsInSequence(stopIDsOf(stopTimes), nil, nil, nil)
	require.Len(t, distances, 2)
	assert.Equal(t, 0.0, distances[0])
	assert.Equal(t, 0.0, distances[1])
}

func TestProjectStopsInSequence_FindsCloserMatchAfterSparseDetour(t *testing.T) {
	// The first segment passes about 222 m from the stop. The detour
	// takes the shape over 400 m away before returning to the stop.
	shape := []gtfs.ShapePoint{
		{Latitude: 0.002, Longitude: -0.001},
		{Latitude: 0.002, Longitude: 0.001},
		{Latitude: 0.004, Longitude: 0.004},
		{Latitude: 0.004, Longitude: -0.004},
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: -0.002},
	}
	const stopID = "detour_stop"
	stops := map[string]gtfsdb.Stop{stopID: {ID: stopID, Lat: 0, Lon: 0}}
	cumulativeDistances := preCalculateCumulativeDistances(shape)

	distances := projectStopsInSequence([]string{stopID}, stops, shape, cumulativeDistances)

	require.Len(t, distances, 1)
	assert.InDelta(t, cumulativeDistances[4], distances[0], 1.0)
}

func TestProjectStopsInSequence_KeepsStopsOnOutboundLeg(t *testing.T) {
	shape, stops := outAndBackProjectionFixture()

	distances := projectStopsInSequence([]string{"A", "B"}, stops, shape, preCalculateCumulativeDistances(shape))

	require.Len(t, distances, 2)
	assert.InDelta(t, 222.4, distances[0], 0.5)
	assert.InDelta(t, 1799.1, distances[1], 0.5)
}

func outAndBackProjectionFixture() ([]gtfs.ShapePoint, map[string]gtfsdb.Stop) {
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: 0.006},
		{Latitude: 0, Longitude: 0.018},
		{Latitude: 0.00118, Longitude: 0.018},
		{Latitude: 0.00118, Longitude: 0},
	}
	stops := map[string]gtfsdb.Stop{
		"A": {Lat: 0.00060, Lon: 0.002}, // About 67 m from outbound, 64 m from return.
		"B": {Lat: 0, Lon: 0.01618},     // On the outbound leg before the turn.
	}
	return shape, stops
}

func TestProjectStopsInSequence_HandlesRepeatedVerticesAndMissingStops(t *testing.T) {
	shape := []gtfs.ShapePoint{
		{Longitude: 0},
		{Longitude: 0.001},
		{Longitude: 0.001},
		{Longitude: 0.002},
	}
	stops := map[string]gtfsdb.Stop{
		"A": {Lon: 0.001},
		"B": {Lon: 0.002},
	}
	cumulative := preCalculateCumulativeDistances(shape)

	distances := projectStopsInSequence([]string{"A", "missing", "A", "B"}, stops, shape, cumulative)

	assert.Equal(t, []float64{cumulative[1], 0, cumulative[1], cumulative[3]}, distances)
}

// TestProjectStopsInSequence_ProjectsAllStopsGeometrically pins the
// Java-parity port: projectStopsInSequence must IGNORE the publisher's
// shape_dist_traveled entirely and always project each stop's lat/lon
// onto the shape polyline. Java's StopTimeEntriesFactory.
// ensureStopTimesHaveShapeDistanceTraveledSet overwrites the feed value
// with the projection at load time; we do the same at query time so the
// emitted distances are always metres regardless of what unit the
// publisher chose (km, miles, feet, unitless).
func TestProjectStopsInSequence_ProjectsAllStopsGeometrically(t *testing.T) {
	// Straight-line shape, 5 evenly spaced points across longitude 0..0.001.
	// utils.Distance per segment ~27.8m → cumulative ~0, 27.8, 55.6, 83.4, 111.2.
	shape := []gtfs.ShapePoint{
		{Latitude: 0.0, Longitude: 0.0},
		{Latitude: 0.0, Longitude: 0.00025},
		{Latitude: 0.0, Longitude: 0.00050},
		{Latitude: 0.0, Longitude: 0.00075},
		{Latitude: 0.0, Longitude: 0.00100},
	}
	cumDist := preCalculateCumulativeDistances(shape)
	totalDist := cumDist[len(cumDist)-1]

	// Feed publishes bogus shape_dist_traveled values (arbitrary unit,
	// nowhere near metres). Java's ensureStopTimesHaveShapeDistanceTraveledSet
	// overwrites these with projection-derived metres at load time; we do the
	// same at query time — the publisher's ShapeDistTraveled must be IGNORED
	// entirely and the stop's projected geometric distance used instead.
	stopTimes := []gtfsdb.StopTime{
		{StopID: "stop_A", StopSequence: 1, ShapeDistTraveled: sql.NullFloat64{Float64: 5000, Valid: true}},
		{StopID: "stop_B", StopSequence: 2, ShapeDistTraveled: sql.NullFloat64{Float64: 5000, Valid: true}},
		{StopID: "stop_C", StopSequence: 3, ShapeDistTraveled: sql.NullFloat64{Float64: 5000, Valid: true}},
	}
	stopByID := map[string]gtfsdb.Stop{
		"stop_A": {ID: "stop_A", Lat: 0.0, Lon: 0.0000}, // shape start
		"stop_B": {ID: "stop_B", Lat: 0.0, Lon: 0.0005}, // midpoint
		"stop_C": {ID: "stop_C", Lat: 0.0, Lon: 0.0010}, // shape end
	}

	distances := projectStopsInSequence(stopIDsOf(stopTimes), stopByID, shape, cumDist)
	require.Len(t, distances, 3)

	// Distances reflect geometry, NOT the bogus publisher-unit values.
	assert.InDelta(t, 0.0, distances[0], 1.0,
		"stop at shape start projects to ~0m regardless of ShapeDistTraveled")
	assert.InDelta(t, totalDist/2, distances[1], 1.0,
		"stop at shape midpoint projects to ~totalDist/2 regardless of ShapeDistTraveled")
	assert.InDelta(t, totalDist, distances[2], 1.0,
		"stop at shape end projects to ~totalDist regardless of ShapeDistTraveled")

	for i := 1; i < len(distances); i++ {
		assert.GreaterOrEqual(t, distances[i], distances[i-1],
			"distances must be monotonic in stop_sequence order (stop %d vs %d)", i-1, i)
	}
}

// TestProjectStopsInSequence_LoopRouteRevisitsSameCoords pins the whole
// reason projectStopsInSequence exists: when the same (lat, lon) appears
// at two different shape segments (figure-eight / lasso / Q-route loop),
// a naive global-minimum projection picks the SAME segment for both
// stops, producing equal distances and ultimately the catastrophic
// distanceFromStop outliers documented at scheduled_block_helper.go:388.
//
// Stops A and C share coordinates. Stop B, at the first lobe's far point,
// disambiguates the visit by placing C after B along the shape.
func TestProjectStopsInSequence_LoopRouteRevisitsSameCoords(t *testing.T) {
	// Figure-eight shape that passes through (0, 0) twice:
	//   point 0: (0, 0)       — start, where stop_A lives
	//   point 1: (0.0001, 0)  — far point of first lobe
	//   point 2: (0, 0)       — back at origin (midpoint crossing)
	//   point 3: (0, 0.0001)  — far point of second lobe
	//   point 4: (0, 0)       — close the loop at origin
	shape := []gtfs.ShapePoint{
		{Latitude: 0.0, Longitude: 0.0},
		{Latitude: 0.0001, Longitude: 0.0},
		{Latitude: 0.0, Longitude: 0.0},
		{Latitude: 0.0, Longitude: 0.0001},
		{Latitude: 0.0, Longitude: 0.0},
	}
	cumDist := preCalculateCumulativeDistances(shape)
	require.Len(t, cumDist, 5)
	require.Greater(t, cumDist[len(cumDist)-1], 0.0, "shape must have non-zero total distance")

	// Four stops in sequence:
	//   stop_A (seq 1, coords (0,0))     — at point 0
	//   stop_B (seq 2, coords (0.0001,0))— at point 1
	//   stop_C (seq 3, coords (0,0))     — at point 2 / midpoint crossing (SAME COORDS as stop_A!)
	//   stop_D (seq 4, coords (0,0.0001))— at point 3
	stopTimes := []gtfsdb.StopTime{
		{StopID: "stop_A", StopSequence: 1},
		{StopID: "stop_B", StopSequence: 2},
		{StopID: "stop_C", StopSequence: 3},
		{StopID: "stop_D", StopSequence: 4},
	}
	stopByID := map[string]gtfsdb.Stop{
		"stop_A": {ID: "stop_A", Lat: 0.0, Lon: 0.0},
		"stop_B": {ID: "stop_B", Lat: 0.0001, Lon: 0.0},
		"stop_C": {ID: "stop_C", Lat: 0.0, Lon: 0.0},
		"stop_D": {ID: "stop_D", Lat: 0.0, Lon: 0.0001},
	}

	distances := projectStopsInSequence(stopIDsOf(stopTimes), stopByID, shape, cumDist)
	require.Len(t, distances, 4)

	// Stop C must project to the midpoint crossing after stop B.
	for i := 1; i < len(distances); i++ {
		assert.GreaterOrEqual(t, distances[i], distances[i-1],
			"loop-route monotonicity: distances[%d]=%.2f must be ≥ distances[%d]=%.2f even when coords repeat",
			i, distances[i], i-1, distances[i-1])
	}
	assert.InDelta(t, cumDist[2], distances[2], 0.001)
}

func BenchmarkProjectStopsInSequence(b *testing.B) {
	b.Run("OutAndBack", func(b *testing.B) {
		shape, stops := outAndBackProjectionFixture()
		benchmarkStopProjection(b, []string{"A", "B"}, stops, shape, preCalculateCumulativeDistances(shape))
	})

	api := createTestApi(b)
	defer api.Shutdown()
	ctx := b.Context()
	trips := []struct {
		name string
		id   string
	}{
		{name: "RABA_38Stops_287Points", id: "00cc471e-fb35-4cdd-8c48-7c465793fe68"},
		{name: "RABA_10Stops_1050Points", id: "t_404_b_18260_tn_0"},
	}
	for _, trip := range trips {
		b.Run(trip.name, func(b *testing.B) {
			refs := blockTripRefsFor(b, api, trip.id)
			data := api.loadBlockTripData(ctx, refs)
			require.Len(b, data, 1)
			tripData := data[0]
			shape := api.loadBlockShapes(ctx, refs)[trip.id]
			stopIDs := tripData.stopIDs()
			stops, err := api.fetchStopCoords(ctx, stopIDs)
			require.NoError(b, err)
			require.NotEmpty(b, stops)
			require.GreaterOrEqual(b, len(shape.points), 2)

			benchmarkStopProjection(b, stopIDs, stops, shape.points, shape.cumDistances)
		})
	}
}

func benchmarkStopProjection(b *testing.B, stopIDs []string, stops map[string]gtfsdb.Stop, shape []gtfs.ShapePoint, cumulative []float64) {
	b.Helper()
	b.ReportAllocs()
	for b.Loop() {
		projectStopsInSequence(stopIDs, stops, shape, cumulative)
	}
	b.ReportMetric(float64(len(stopIDs)), "stops/trip")
	b.ReportMetric(float64(len(shape)), "shape-points/trip")
}

func TestApplyScheduledTripPositionToStatus_PopulatesFields(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	tripID := findTripWithBlockAndShape(t, api)
	refs := blockTripRefsFor(t, api, tripID)
	shape := api.loadBlockShapes(ctx, refs)[tripID]
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	require.NoError(t, err)

	status := models.NewTripStatus()
	// currentTime well into the trip so we get a non-zero scheduled distance.
	currentTime := rabaServiceDate.Add(12 * time.Hour)
	api.applyScheduledTripPositionToStatus(
		ctx, status, stopTimes, shape.points, shape.cumDistances, currentTime, rabaServiceDate,
	)

	assert.GreaterOrEqual(t, status.ScheduledDistanceAlongTrip, 0.0)
	assert.LessOrEqual(t, status.ScheduledDistanceAlongTrip, shape.totalDist+1.0)
	assert.NotEqual(t, models.Location{}, status.Position, "Position must be projected onto the shape, not (0, 0)")
}

func TestApplyScheduledTripPositionToStatus_NoOpOnEmptyInput(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	status := models.NewTripStatus()
	api.applyScheduledTripPositionToStatus(
		context.Background(), status, nil, nil, nil, time.Now(), rabaServiceDate,
	)
	assert.Equal(t, 0.0, status.ScheduledDistanceAlongTrip)
	assert.Equal(t, models.Location{}, status.Position)
}

// ---------------------------------------------------------------------------
// keepShiftContainingTrip — pure-function unit tests.
//
// Before this PR, the shift-splitting logic was only exercised indirectly via
// computeScheduledBlockSnapshot against RABA, which has no overlapping trips.
// The function exists specifically to handle feeds that reuse one block_id
// across multiple physical buses (overlapping trip windows), so the test
// scenarios MUST include actual overlaps to be meaningful.
// ---------------------------------------------------------------------------

func shiftTrip(id string, first, last int64) blockTripData {
	return blockTripData{id: id, firstSeconds: first, lastSeconds: last}
}

func shiftIDs(trips []blockTripData) []string {
	ids := make([]string, len(trips))
	for i, t := range trips {
		ids[i] = t.id
	}
	return ids
}

func TestKeepShiftContainingTrip(t *testing.T) {
	cases := []struct {
		name     string
		trips    []blockTripData
		target   string
		expected []string // nil means expect nil result
		reason   string
	}{
		{
			name:     "nil trips returns nil",
			trips:    nil,
			target:   "target",
			expected: nil,
		},
		{
			name:     "empty trips returns nil",
			trips:    []blockTripData{},
			target:   "target",
			expected: nil,
		},
		{
			name: "target not in block returns nil",
			trips: []blockTripData{
				shiftTrip("A", 100, 200),
				shiftTrip("B", 300, 400),
			},
			target:   "C",
			expected: nil,
			reason:   "target not in block must return nil so callers fall back gracefully",
		},
		{
			name: "no overlaps keeps entire block",
			trips: []blockTripData{
				shiftTrip("morning", 100, 200),
				shiftTrip("midday", 300, 400),
				shiftTrip("evening", 500, 600),
			},
			target:   "midday",
			expected: []string{"morning", "midday", "evening"},
			reason:   "no overlaps anywhere → no split; whole block is one shift",
		},
		{
			// "earlier" ends at 250; "target" starts at 200 — overlap. That means
			// a different physical bus is running "target" and earlier trips
			// belong to a different shift. Cut start at "target".
			name: "overlap before target cuts start",
			trips: []blockTripData{
				shiftTrip("earlier", 100, 250),
				shiftTrip("target", 200, 300),
				shiftTrip("later", 350, 450),
			},
			target:   "target",
			expected: []string{"target", "later"},
			reason:   "overlap before target must cut start; 'earlier' belongs to another shift",
		},
		{
			name: "overlap after target cuts end",
			trips: []blockTripData{
				shiftTrip("earlier", 100, 150),
				shiftTrip("target", 200, 350),
				shiftTrip("overlapping_next", 300, 400), // starts before target ends
			},
			target:   "target",
			expected: []string{"earlier", "target"},
			reason:   "overlap after target must cut end; 'overlapping_next' belongs to another shift",
		},
		{
			// Three distinct shifts. Target is in the middle one (B-shift).
			//   shift A: A1 → A2  (overlap with B1 starts here)
			//   shift B: B1 → B2  ← target=B1
			//   shift C: C1 → C2
			name: "three-shift block target in middle",
			trips: []blockTripData{
				shiftTrip("A1", 100, 250),
				shiftTrip("A2", 200, 300),
				shiftTrip("B1", 280, 380), // target — starts before A2 ends → overlap → cut
				shiftTrip("B2", 400, 500),
				shiftTrip("C1", 480, 580), // starts before B2 ends → overlap → cut
				shiftTrip("C2", 600, 700),
			},
			target:   "B1",
			expected: []string{"B1", "B2"},
			reason:   "three-shift block must isolate the B-shift; A and C belong to other physical buses",
		},
		{
			name: "target is first trip with overlapping next",
			trips: []blockTripData{
				shiftTrip("target", 100, 200),
				shiftTrip("overlapping_next", 150, 300),
				shiftTrip("after", 350, 450),
			},
			target:   "target",
			expected: []string{"target"},
			reason:   "target at start with overlapping next → just the target",
		},
		{
			// "first" and "second" overlap → shift boundary between them.
			// "target" doesn't overlap with "second" → stays in the same shift.
			name: "target is last trip after mid-block cut",
			trips: []blockTripData{
				shiftTrip("first", 100, 200),
				shiftTrip("second", 150, 300), // overlaps with "first"
				shiftTrip("target", 400, 500),
			},
			target:   "target",
			expected: []string{"second", "target"},
			reason:   "shift cut happens at overlap between 'first' and 'second'; the rest is target's shift",
		},
		{
			// trips[i].firstSeconds == trips[i-1].lastSeconds is NOT an overlap
			// (one bus arrives just as another departs). The function's test is
			// strict less-than: `trips[i].firstSeconds < trips[i-1].lastSeconds`.
			name: "back-to-back touching is not an overlap",
			trips: []blockTripData{
				shiftTrip("A", 100, 200),
				shiftTrip("B", 200, 300), // exactly back-to-back
				shiftTrip("C", 300, 400),
			},
			target:   "B",
			expected: []string{"A", "B", "C"},
			reason:   "touching boundaries (firstSeconds == prev lastSeconds) are not overlaps",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keepShiftContainingTrip(tc.trips, tc.target)
			if tc.expected == nil {
				assert.Nil(t, got, tc.reason)
				return
			}
			assert.Equal(t, tc.expected, shiftIDs(got), tc.reason)
		})
	}
}

func TestAccumulateBlockSlack(t *testing.T) {
	// Trip A covers 6000m in 600s of travel (10 m/s) and its shape runs 500m
	// past its last stop. Trip B's first stop is 500m along its shape, and
	// both shapes meet at the same point, so the deadhead is 1000m: 100s.
	tripStops := func(tripID string, stops ...blockStopMetric) []blockStopMetric {
		for i := range stops {
			stops[i].TripID = tripID
			stops[i].StopSequenceInTrip = i + 1
		}
		return stops
	}
	sharedPoint := gtfs.ShapePoint{Latitude: 47.6, Longitude: -122.3}
	tripA := blockTripData{
		id:          "A",
		stopTimes:   make([]gtfsdb.GetBlockStopTimesForTripIDsRow, 2),
		shapePoints: []gtfs.ShapePoint{{Latitude: 47.5, Longitude: -122.3}, sharedPoint},
	}
	tripB := blockTripData{
		id:          "B",
		stopTimes:   make([]gtfsdb.GetBlockStopTimesForTripIDsRow, 2),
		shapePoints: []gtfs.ShapePoint{sharedPoint, {Latitude: 47.7, Longitude: -122.3}},
	}
	tripOffsets := []float64{0, 6500}

	tests := []struct {
		name              string
		tripBStartSeconds int64
		wantSlack         []int64
	}{
		{
			name:              "layover less deadhead and dwell accumulate",
			tripBStartSeconds: 1800,
			// A dwells 60s at its first stop. The layover is 1800-660 =
			// 1140s, less 100s of deadhead. B dwells 60s at its first stop.
			wantSlack: []int64{0, 60, 1100, 1160},
		},
		{
			name:              "deadhead longer than the layover leaves no slack",
			tripBStartSeconds: 700,
			wantSlack:         []int64{0, 60, 60, 120},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stops := append(
				tripStops("A",
					blockStopMetric{ArrivalSeconds: 0, DepartureSeconds: 60, DistanceAlongTrip: 0},
					blockStopMetric{ArrivalSeconds: 660, DepartureSeconds: 660, DistanceAlongTrip: 6000},
				),
				tripStops("B",
					blockStopMetric{ArrivalSeconds: tt.tripBStartSeconds, DepartureSeconds: tt.tripBStartSeconds + 60, DistanceAlongTrip: 500},
					blockStopMetric{ArrivalSeconds: tt.tripBStartSeconds + 600, DepartureSeconds: tt.tripBStartSeconds + 600, DistanceAlongTrip: 5000},
				)...,
			)
			accumulateBlockSlack(stops, []blockTripData{tripA, tripB}, tripOffsets)

			gotSlack := make([]int64, len(stops))
			for i, stop := range stops {
				gotSlack[i] = stop.AccumulatedSlack
			}
			assert.Equal(t, tt.wantSlack, gotSlack)
		})
	}
}

func TestShapeGapDistance(t *testing.T) {
	withShape := blockTripData{shapePoints: []gtfs.ShapePoint{{Latitude: 47.6, Longitude: -122.3}}}
	nextShape := blockTripData{shapePoints: []gtfs.ShapePoint{{Latitude: 47.61, Longitude: -122.3}}}

	assert.InDelta(t, 1112, shapeGapDistance(withShape, nextShape), 1)
	assert.Zero(t, shapeGapDistance(withShape, blockTripData{}))
	assert.Zero(t, shapeGapDistance(blockTripData{}, nextShape))
}

// closestAndNextStops follows Java's ScheduledBlockLocationServiceImpl: the
// next stop is the first not yet reached, and the closest is the nearer in
// time of it and the stop before, ties going to the next stop.
func TestScheduledBlockSnapshot_ClosestAndNextStops(t *testing.T) {
	stops := []blockStopMetric{
		{StopID: "first", EffectiveStopSeconds: 1000},
		{StopID: "second", EffectiveStopSeconds: 1600},
	}
	tests := []struct {
		name           string
		currentSeconds int64
		want           scheduledStops
	}{
		{"at the first stop", 1000, scheduledStops{"first", 0, "first", 0}},
		{"nearer the stop before", 1200, scheduledStops{"first", -200, "second", 400}},
		{"halfway goes to the next stop", 1300, scheduledStops{"second", 300, "second", 300}},
		{"nearer the next stop", 1500, scheduledStops{"second", 100, "second", 100}},
		{"before the block starts", 900, scheduledStops{"first", 100, "first", 100}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := buildSnapshotFromStops(stops, nil, time.Unix(0, 0).UTC().Add(time.Duration(tt.currentSeconds)*time.Second), time.Unix(0, 0).UTC())
			got, ok := snap.closestAndNextStops()
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}

	// A stop with a dwell holds the bus from arrival to departure, and the run
	// to the next stop is measured from the departure.
	dwell := []blockStopMetric{
		{StopID: "first", EffectiveStopSeconds: 1000, DepartureSeconds: 1300},
		{StopID: "second", EffectiveStopSeconds: 1600},
	}
	for _, tt := range []struct {
		name           string
		currentSeconds int64
		want           scheduledStops
	}{
		{"during the dwell", 1200, scheduledStops{"first", 0, "first", 0}},
		{"just after departing", 1400, scheduledStops{"first", -100, "second", 200}},
		{"halfway from the departure", 1450, scheduledStops{"second", 150, "second", 150}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snap := buildSnapshotFromStops(dwell, nil, time.Unix(tt.currentSeconds, 0).UTC(), time.Unix(0, 0).UTC())
			got, ok := snap.closestAndNextStops()
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}

	outside := buildSnapshotFromStops(stops, nil, time.Unix(2000, 0).UTC(), time.Unix(0, 0).UTC())
	_, ok := outside.closestAndNextStops()
	assert.False(t, ok, "past the block's last stop")
	var none *scheduledBlockSnapshot
	_, ok = none.closestAndNextStops()
	assert.False(t, ok)
}

// Java treats a vehicle between a stop's arrival and departure as at that stop
// (ScheduledBlockLocationServiceImpl.java:218), and interpolates only from one
// stop's departure to the next stop's arrival.
func TestBuildSnapshotFromStops_DwellAtStop(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 200, DistanceAlongBlock: 1000},
		{EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 300, DistanceAlongBlock: 2000},
	}

	tests := []struct {
		name         string
		seconds      int64
		wantNext     int
		wantDistance float64
	}{
		{name: "travelling to the stop", seconds: 50, wantNext: 1, wantDistance: 500},
		{name: "arriving at the stop", seconds: 100, wantNext: 1, wantDistance: 1000},
		{name: "dwelling at the stop", seconds: 150, wantNext: 1, wantDistance: 1000},
		{name: "departing the stop", seconds: 200, wantNext: 1, wantDistance: 1000},
		{name: "travelling on after departure", seconds: 250, wantNext: 2, wantDistance: 1500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentTime := serviceDate.Add(time.Duration(tt.seconds) * time.Second)

			snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

			assert.Equal(t, tt.wantNext, snap.NextStopIndex)
			assert.InDelta(t, tt.wantDistance, snap.DistanceAlongBlock, 0.001)
		})
	}
}

func TestBuildSnapshotFromStops_NonMonotonicDwell(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 200, DistanceAlongBlock: 1000},
		{EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 300, DistanceAlongBlock: 2000},
		{EffectiveStopSeconds: 120, ArrivalSeconds: 120, DepartureSeconds: 120, DistanceAlongBlock: 3000},
	}
	currentTime := serviceDate.Add(150 * time.Second)

	snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

	// The out-of-order final stop makes interpolation clamp to the block's
	// end. The dwell at index 1 must not override that fallback position.
	assert.Equal(t, 2, snap.NextStopIndex)
	assert.Equal(t, float64(3000), snap.DistanceAlongBlock)
}

func TestBuildSnapshotFromStops_DwellAtFinalStop(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 100, DistanceAlongBlock: 1000},
		{EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 360, DistanceAlongBlock: 2000},
	}

	tests := []struct {
		name         string
		seconds      int64
		wantNext     int
		wantDistance float64
		wantInRange  bool
	}{
		{name: "arriving at final stop", seconds: 300, wantNext: 2, wantDistance: 2000, wantInRange: true},
		{name: "dwelling at final stop", seconds: 330, wantNext: 2, wantDistance: 2000, wantInRange: true},
		{name: "departing final stop", seconds: 360, wantNext: 2, wantDistance: 2000, wantInRange: true},
		{name: "past final stop departure", seconds: 361, wantNext: -1, wantDistance: 2000, wantInRange: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentTime := serviceDate.Add(time.Duration(tt.seconds) * time.Second)

			snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

			assert.Equal(t, tt.wantNext, snap.NextStopIndex)
			assert.InDelta(t, tt.wantDistance, snap.DistanceAlongBlock, 0.001)
			assert.Equal(t, tt.wantInRange, snap.InRange)
		})
	}
}

func TestBuildSnapshotFromStops_NonMonotonicFinalStopDwell(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{EffectiveStopSeconds: 200, ArrivalSeconds: 200, DepartureSeconds: 200, DistanceAlongBlock: 1000},
		{EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 100, DistanceAlongBlock: 1500},
		{EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 360, DistanceAlongBlock: 2000},
	}

	// 330 is inside final stop's arrival (300) to departure (360) window
	currentTime := serviceDate.Add(330 * time.Second)
	snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

	assert.Equal(t, 3, snap.NextStopIndex)
	assert.Equal(t, float64(2000), snap.DistanceAlongBlock)
	assert.True(t, snap.InRange)

	// After departure (370s), dwell check should not apply
	pastTime := serviceDate.Add(370 * time.Second)
	pastSnap := buildSnapshotFromStops(stops, nil, pastTime, serviceDate)

	assert.Equal(t, -1, pastSnap.NextStopIndex)
	assert.False(t, pastSnap.InRange)
}

func TestApplySnapshotStops_DwellAtStop(t *testing.T) {
	snap := &scheduledBlockSnapshot{
		NextStopIndex:  1,
		CurrentSeconds: 150,
		Stops: []blockStopMetric{
			{StopID: "before", ArrivalSeconds: 0, DepartureSeconds: 0},
			{StopID: "dwell", EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 200},
		},
	}
	status := models.NewTripStatus()

	applySnapshotStops(status, snap, "1")

	assert.Equal(t, "1_dwell", status.NextStop)
	assert.Zero(t, status.NextStopTimeOffset)
	assert.Equal(t, "1_dwell", status.ClosestStop)
	assert.Zero(t, status.ClosestStopTimeOffset)
}

func TestApplySnapshotStops_DwellAtFinalStop(t *testing.T) {
	serviceDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	stops := []blockStopMetric{
		{StopID: "first", EffectiveStopSeconds: 0, ArrivalSeconds: 0, DepartureSeconds: 0, DistanceAlongBlock: 0},
		{StopID: "mid", EffectiveStopSeconds: 100, ArrivalSeconds: 100, DepartureSeconds: 100, DistanceAlongBlock: 1000},
		{StopID: "final", EffectiveStopSeconds: 300, ArrivalSeconds: 300, DepartureSeconds: 360, DistanceAlongBlock: 2000},
	}

	currentTime := serviceDate.Add(330 * time.Second)
	snap := buildSnapshotFromStops(stops, nil, currentTime, serviceDate)

	status := models.NewTripStatus()
	applySnapshotStops(status, snap, "1")

	assert.Equal(t, "1_final", status.NextStop)
	assert.Zero(t, status.NextStopTimeOffset)
	assert.Equal(t, "1_final", status.ClosestStop)
	assert.Zero(t, status.ClosestStopTimeOffset)
}

func TestProjectionKeepsReversedStopsNearTheirPositions(t *testing.T) {
	stops := map[string]gtfsdb.Stop{"A": {Lon: .0051}, "B": {Lon: .0049}, "C": {Lon: .0048}}
	for _, shape := range [][]gtfs.ShapePoint{
		{{Longitude: 0}, {Longitude: .01}},
		{{Longitude: 0}, {Longitude: .005}, {Longitude: .005}, {Longitude: .01}},
	} {
		d := projectStopsInSequence([]string{"A", "B", "C"}, stops, shape, preCalculateCumulativeDistances(shape))
		for _, distance := range d {
			require.InDelta(t, 550, distance, 25)
		}
		require.True(t, slices.IsSorted(d))
	}
}

func TestProjectionLaterCloseParallelPass(t *testing.T) {
	// Put the parallel passes in different bounding boxes. Both passes
	// are within 50 m, and the later one is closer for all four stops.
	vertices := []gtfs.ShapePoint{
		{Latitude: .0002}, {Latitude: .0002, Longitude: .01},
		{Latitude: .02, Longitude: .01}, {Latitude: .02, Longitude: -.01},
		{Longitude: -.01}, {Longitude: .01},
	}
	const segmentsPerLeg = 40
	shape := []gtfs.ShapePoint{vertices[0]}
	for i, from := range vertices[:len(vertices)-1] {
		to := vertices[i+1]
		for j := 1; j <= segmentsPerLeg; j++ {
			ratio := float64(j) / segmentsPerLeg
			shape = append(shape, gtfs.ShapePoint{
				Latitude:  from.Latitude + ratio*(to.Latitude-from.Latitude),
				Longitude: from.Longitude + ratio*(to.Longitude-from.Longitude),
			})
		}
	}
	stops := map[string]gtfsdb.Stop{
		"A": {Lon: .002}, "B": {Lon: .004}, "C": {Lon: .006}, "D": {Lon: .008},
	}
	cumulative := preCalculateCumulativeDistances(shape)
	distances := projectStopsInSequence([]string{"A", "B", "C", "D"}, stops, shape, cumulative)
	for i, distance := range distances {
		require.InDelta(t, cumulative[4*segmentsPerLeg]+utils.Distance(0, -.01, 0, .002*float64(i+1)), distance, .01)
	}
}

func TestProjectionAtAntimeridian(t *testing.T) {
	t.Run("stop across the date line", func(t *testing.T) {
		shape := []gtfs.ShapePoint{
			{Longitude: 179.999},
			{Latitude: .001, Longitude: 179.999},
			{Latitude: .001, Longitude: 179.990},
		}
		stops := map[string]gtfsdb.Stop{"A": {Lon: -179.999}}
		distances := projectStopsInSequence([]string{"A"}, stops, shape, preCalculateCumulativeDistances(shape))
		require.Equal(t, []float64{0}, distances)
	})
	t.Run("stop on a crossing segment", func(t *testing.T) {
		shape := []gtfs.ShapePoint{{Longitude: 179.999}, {Longitude: -179.997}}
		cumulative := preCalculateCumulativeDistances(shape)
		stop := gtfsdb.Stop{Lon: -179.999}
		distances := projectStopsInSequence([]string{"A"}, map[string]gtfsdb.Stop{"A": stop}, shape, cumulative)
		require.InDelta(t, cumulative[1]/2, distances[0], .001)
	})
}

func TestProjectionSeparatesConsecutiveVisitsToSameStop(t *testing.T) {
	const stopLongitude = 127.0 / 65536
	shape := []gtfs.ShapePoint{
		{},
		{Longitude: 128.0 / 65536},
		{Latitude: .0006, Longitude: 128.0 / 65536},
		{Longitude: stopLongitude},
	}
	cumulative := preCalculateCumulativeDistances(shape)
	stops := map[string]gtfsdb.Stop{
		"A": {Lon: stopLongitude},
		"B": {Lat: shape[2].Latitude, Lon: shape[2].Longitude},
		"C": {Lon: stopLongitude},
	}
	first := utils.Distance(0, 0, 0, stopLongitude)
	for _, tt := range []struct {
		name string
		ids  []string
		want []float64
	}{
		{"return visit", []string{"A", "A"}, []float64{first, cumulative[3]}},
		{"more visits than matches", []string{"A", "A", "A"}, []float64{first, cumulative[3], cumulative[3]}},
		{"return lies after the next stop", []string{"A", "A", "B"}, []float64{first, first, cumulative[2]}},
		{"different stops at the same coordinates", []string{"A", "C"}, []float64{first, first}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			distances := projectStopsInSequence(tt.ids, stops, shape, cumulative)
			require.InDeltaSlice(t, tt.want, distances, .001)
		})
	}
}

func TestProjectionOrdersShuttleStops(t *testing.T) {
	t.Run("all stops can use a closest match", func(t *testing.T) {
		shape, ids, stops := shuttleProjectionFixture(7, 6)
		cumulative := preCalculateCumulativeDistances(shape)
		distances := projectStopsInSequence(ids, stops, shape, cumulative)
		require.InDeltaSlice(t, cumulative[1:], distances, .001)
	})
	t.Run("one traversal is missing", func(t *testing.T) {
		shape, ids, stops := shuttleProjectionFixture(6, 6)
		cumulative := preCalculateCumulativeDistances(shape)
		distances := projectStopsInSequence(ids, stops, shape, cumulative)
		require.True(t, slices.IsSorted(distances))
		var cost float64
		for i, id := range ids {
			position, _ := positionAndOrientationAtDistance(shape, cumulative, distances[i])
			cost += utils.Distance(position.Lat, position.Lon, stops[id].Lat, stops[id].Lon)
		}
		require.InDelta(t, cumulative[1], cost, .001)
	})
	t.Run("off-shape conflict shares the midpoint", func(t *testing.T) {
		shape, ids, stops := shuttleProjectionFixture(6, 6)
		offsetShuttleStops(stops)
		cumulative := preCalculateCumulativeDistances(shape)
		positions := projectStopsInSequence(ids, stops, shape, cumulative)
		require.True(t, slices.IsSorted(positions))
		var cost float64
		for i, id := range ids {
			location, _ := positionAndOrientationAtDistance(shape, cumulative, positions[i])
			stop := stops[id]
			cost += math.Hypot((location.Lon-stop.Lon)*metresPerDegree*math.Cos(stop.Lat*math.Pi/180), stop.Lat*metresPerDegree)
		}
		height := stops["A"].Lat * metresPerDegree
		halfWidth := stops["B"].Lon * metresPerDegree * math.Cos(stops["A"].Lat*math.Pi/180) / 2
		require.InDelta(t, 4*height+2*math.Hypot(halfWidth, height), cost, .001)
	})

}

// A loop trip that ends by revisiting its first stops took over 20 seconds to
// project, because the solver started from a bound that forced every stop to
// the end of the shape.
func TestProjectionBoundsLoopRevisitingFirstStops(t *testing.T) {
	const stopCount, revisits = 180, 4
	shape, ids, stops := loopProjectionFixture(stopCount, revisits)
	cumulative := preCalculateCumulativeDistances(shape)
	done := make(chan []float64, 1)
	go func() { done <- projectStopsInSequence(ids, stops, shape, cumulative) }()
	var positions []float64
	select {
	case positions = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("projecting a loop trip did not finish within 2 seconds")
	}
	require.True(t, slices.IsSorted(positions))
	for i, position := range positions[:stopCount] {
		// The first time round, each stop projects onto its own vertex.
		require.InDelta(t, cumulative[loopShapePointsPerStop*i], position, 5, "stop visit %d", i)
	}
}

const loopShapePointsPerStop = 8

// loopProjectionFixture is a closed loop with each stop just inside one of its
// vertices. The trip goes once around and then revisits its first stops.
func loopProjectionFixture(stopCount, revisits int) ([]gtfs.ShapePoint, []string, map[string]gtfsdb.Stop) {
	const lat, lon, radius, inset = 28.6, 77.2, .15, .0002
	shape := make([]gtfs.ShapePoint, loopShapePointsPerStop*stopCount+1)
	for i := range shape {
		angle := 2 * math.Pi * float64(i) / float64(len(shape)-1)
		shape[i] = gtfs.ShapePoint{Latitude: lat + radius*math.Sin(angle), Longitude: lon + radius*math.Cos(angle)}
	}
	stops := make(map[string]gtfsdb.Stop, stopCount)
	ids := make([]string, stopCount, stopCount+revisits)
	for i := range ids {
		angle := 2 * math.Pi * float64(i) / float64(stopCount)
		ids[i] = fmt.Sprint(i)
		stops[ids[i]] = gtfsdb.Stop{Lat: lat + (radius-inset)*math.Sin(angle), Lon: lon + (radius-inset)*math.Cos(angle)}
	}
	return shape, append(ids, ids[:revisits]...), stops
}

func shuttleProjectionFixture(shapePoints, stopCount int) ([]gtfs.ShapePoint, []string, map[string]gtfsdb.Stop) {
	const terminalLongitude = .002
	shape := make([]gtfs.ShapePoint, shapePoints)
	for i := 1; i < len(shape); i += 2 {
		shape[i].Longitude = terminalLongitude
	}
	ids := make([]string, stopCount)
	for i := range ids {
		// The trip begins at B, opposite the shape's first traversal.
		ids[i] = [...]string{"B", "A"}[i%2]
	}
	return shape, ids, map[string]gtfsdb.Stop{"A": {}, "B": {Lon: terminalLongitude}}
}

func offsetShuttleStops(stops map[string]gtfsdb.Stop) {
	for id, stop := range stops {
		stop.Lat = .00005
		stops[id] = stop
	}
}

func BenchmarkStopProjectionRepeatedTraversals(b *testing.B) {
	const stopsPerTrip = 200
	for _, scenario := range []struct {
		name        string
		shapePoints int
	}{
		{"TiedMinima", stopsPerTrip + 1},
		{"OrderConflict", stopsPerTrip},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			shape, ids, stops := shuttleProjectionFixture(scenario.shapePoints, stopsPerTrip)
			if scenario.name == "OrderConflict" {
				offsetShuttleStops(stops)
			}
			benchmarkStopProjection(b, ids, stops, shape, preCalculateCumulativeDistances(shape))
		})
	}
}

// Includes index construction on every iteration, with no warm projection cache.
func BenchmarkStopProjectionLarge(b *testing.B) {
	for _, scenario := range []string{"NearShape", "OffShape", "OrderConflict"} {
		b.Run(scenario, func(b *testing.B) {
			shape := make([]gtfs.ShapePoint, 4000)
			for i := range shape {
				shape[i] = gtfs.ShapePoint{Latitude: 40 + .002*math.Sin(float64(i)/35), Longitude: -121 + float64(i)*.00002}
			}
			stops := make(map[string]gtfsdb.Stop)
			ids := make([]string, 100)
			for i := range ids {
				p := shape[20+39*i]
				ids[i] = fmt.Sprint(i)
				lat := p.Latitude + .00004
				if scenario == "OffShape" {
					lat += .003
				}
				stops[ids[i]] = gtfsdb.Stop{Lat: lat, Lon: p.Longitude}
			}
			if scenario == "OrderConflict" {
				ids[50], ids[51] = ids[51], ids[50]
			}
			benchmarkStopProjection(b, ids, stops, shape, preCalculateCumulativeDistances(shape))
		})
	}
}

func TestBlockProjectionReuseSeparatesStopPatternsAndShapes(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := t.Context()
	refs := blockTripRefsFor(t, api, benchTripManyStops)
	trips := api.loadBlockTripData(ctx, refs)
	require.Len(t, trips, 1)
	shape := api.loadBlockShapes(ctx, refs)[benchTripManyStops]
	full := trips[0]
	full.hasPersistedGeometry = false
	full.persistedStopDistances = nil
	full.shapePoints = shape.points
	full.cumDistances = shape.cumDistances
	full.totalDist = shape.totalDist
	require.Greater(t, len(full.stopTimes), 3)
	require.Greater(t, len(full.shapePoints), 3)
	skip := full
	skip.stopTimes = slices.Delete(slices.Clone(full.stopTimes), 1, 2)
	short := full
	short.shapePoints = full.shapePoints[:2]
	short.cumDistances = full.cumDistances[:2]
	short.totalDist = short.cumDistances[1]
	permuted := full
	permuted.stopTimes = slices.Clone(full.stopTimes)
	last := len(permuted.stopTimes) - 1
	permuted.stopTimes[0], permuted.stopTimes[last] = permuted.stopTimes[last], permuted.stopTimes[0]
	original, _ := api.emitBlockStops(ctx, []blockTripData{full})
	reordered, _ := api.emitBlockStops(ctx, []blockTripData{permuted})
	require.False(t, slices.EqualFunc(original, reordered, func(a, b blockStopMetric) bool {
		return a.DistanceAlongTrip == b.DistanceAlongTrip
	}), "the permutation must change at least one uncached projection")
	patterns := []blockTripData{full, skip, short, permuted, full}
	batch, _ := api.emitBlockStops(ctx, patterns)
	index := 0
	for _, trip := range patterns {
		single, _ := api.emitBlockStops(ctx, []blockTripData{trip})
		for _, stop := range single {
			require.Equal(t, stop.DistanceAlongTrip, batch[index].DistanceAlongTrip)
			index++
		}
	}
	require.Len(t, batch, index)
}

func TestProjectionCanMoveEarlierStopsBack(t *testing.T) {
	const unit = 1.0 / 512
	shape := []gtfs.ShapePoint{{Longitude: 0}, {Longitude: 8 * unit}}
	cumulative := preCalculateCumulativeDistances(shape)
	stops := map[string]gtfsdb.Stop{
		"A": {Lon: 4 * unit}, "B": {Lon: 2 * unit}, "C": {Lon: unit},
	}
	distances := projectStopsInSequence([]string{"A", "B", "C"}, stops, shape, cumulative)
	for _, distance := range distances {
		require.InDelta(t, cumulative[1]/4, distance, .001)
	}
}

func TestProjectionKeepsCloserHighLatitudeVertex(t *testing.T) {
	shape := []gtfs.ShapePoint{
		{Latitude: 79.99, Longitude: .01},
		{Latitude: 80},
		{Latitude: 80.01, Longitude: -.01},
	}
	cumulative := preCalculateCumulativeDistances(shape)
	stop := gtfsdb.Stop{Lat: 80.001, Lon: -.01}
	distances := projectStopsInSequence([]string{"A"}, map[string]gtfsdb.Stop{"A": stop}, shape, cumulative)
	position, _ := positionAndOrientationAtDistance(shape, cumulative, distances[0])
	require.Less(t, utils.Distance(stop.Lat, stop.Lon, position.Lat, position.Lon),
		utils.Distance(stop.Lat, stop.Lon, shape[1].Latitude, shape[1].Longitude))
}

func TestProjectionFindsSharedInteriorMinimum(t *testing.T) {
	shape := []gtfs.ShapePoint{{Longitude: 0}, {Longitude: .01}}
	cumulative := preCalculateCumulativeDistances(shape)
	stops := map[string]gtfsdb.Stop{
		"A": {Lat: .001, Lon: .006}, "B": {Lat: .001, Lon: .004},
	}
	distances := projectStopsInSequence([]string{"A", "B"}, stops, shape, cumulative)
	for _, distance := range distances {
		require.InDelta(t, cumulative[1]/2, distance, .001)
	}
}

// Exhaustively check non-decreasing assignments on a fine grid. The
// continuous solver must do at least as well as the best grid assignment.
func TestOrderedProjectionBeatsGridSearch(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 17))
	shape := []gtfs.ShapePoint{
		{Latitude: 45}, {Latitude: 45.003, Longitude: .008},
		{Latitude: 45.002, Longitude: -.002}, {Latitude: 45.005, Longitude: .01},
	}
	cumulative := preCalculateCumulativeDistances(shape)
	const samples = 300
	for trial := range 80 {
		ids := []string{"A", "B", "C", "D", "E"}
		stops := make(map[string]gtfsdb.Stop, len(ids))
		for _, id := range ids {
			stops[id] = gtfsdb.Stop{Lat: 45 + random.Float64()*.005, Lon: random.Float64() * .01}
		}
		projected := projectStopsInSequence(ids, stops, shape, cumulative)
		require.True(t, slices.IsSorted(projected))
		var cost float64
		var grid [samples + 1]float64
		for i, id := range ids {
			stop := stops[id]
			score := func(distance float64) float64 {
				point, _ := positionAndOrientationAtDistance(shape, cumulative, distance)
				dx := (point.Lon - stop.Lon) * math.Cos(stop.Lat*math.Pi/180)
				return metresPerDegree * math.Hypot(dx, point.Lat-stop.Lat)
			}
			cost += score(projected[i])
			best := math.Inf(1)
			for j := range grid {
				best = min(best, grid[j])
				grid[j] = best + score(cumulative[len(cumulative)-1]*float64(j)/samples)
			}
		}
		require.LessOrEqual(t, cost, slices.Min(grid[:])+1e-5, "trial %d", trial)
	}
}

// Without a shape, scheduledPosition places the bus between stops by time, as
// Java does: at a stop during its dwell, then from its departure to the next
// stop's arrival.
func TestScheduledBlockSnapshot_ScheduledPositionWithoutShape(t *testing.T) {
	stops := []blockStopMetric{
		{StopID: "first", EffectiveStopSeconds: 1000, DepartureSeconds: 1200, Location: &models.Location{Lat: 47.0, Lon: -122.0}},
		{StopID: "second", EffectiveStopSeconds: 1600, Location: &models.Location{Lat: 47.4, Lon: -122.0}},
	}
	tests := []struct {
		name           string
		currentSeconds int64
		wantLat        float64
		wantAtStop     bool
	}{
		{"at the first stop", 1000, 47.0, true},
		{"during the dwell", 1100, 47.0, true},
		{"a quarter of the run after departing", 1300, 47.1, false},
		{"at the next stop", 1600, 47.4, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := buildSnapshotFromStops(stops, nil, time.Unix(tt.currentSeconds, 0).UTC(), time.Unix(0, 0).UTC())
			pos, orientation := snap.scheduledPosition()
			require.NotNil(t, pos)
			assert.InDelta(t, tt.wantLat, pos.Lat, 1e-9)
			assert.InDelta(t, -122.0, pos.Lon, 1e-9)
			if tt.wantAtStop {
				assert.Zero(t, orientation)
			} else {
				assert.InDelta(t, 90, orientation, 1e-9, "due north")
			}
		})
	}

	outside := buildSnapshotFromStops(stops, nil, time.Unix(2000, 0).UTC(), time.Unix(0, 0).UTC())
	pos, _ := outside.scheduledPosition()
	assert.Nil(t, pos, "past the block's last stop")
}

func TestRepeatedVisitsUseEarlierEquivalentPass(t *testing.T) {
	shape := []gtfs.ShapePoint{{Longitude: .45e-6 / metresPerDegree}, {Longitude: .002}, {}}
	cumulative := preCalculateCumulativeDistances(shape)
	distances := projectStopsInSequence([]string{"A", "A"}, map[string]gtfsdb.Stop{"A": {}}, shape, cumulative)
	require.Equal(t, []float64{0, cumulative[2]}, distances)
}

func TestPositionAndOrientationAtDistance_DuplicatePoints(t *testing.T) {
	tests := []struct {
		name     string
		dis      float64
		shape    []gtfsdb.GetShapePointsByTripIDRow
		expected float64
	}{
		{
			name: "Duplicates and non duplicates",
			dis:  0,
			shape: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 40.0, Lon: -122.0},
				{Lat: 40.0, Lon: -122.0},
				{Lat: 41.0, Lon: -122.0},
			},
			expected: 90.0,
		},
		{
			name: "Duplicates only",
			dis:  0,
			shape: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 40.0, Lon: -122.0},
				{Lat: 40.0, Lon: -122.0},
			},
			expected: -1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shape := shapeRowsToPoints(tc.shape)
			_, got := positionAndOrientationAtDistance(shape, preCalculateCumulativeDistances(shape), tc.dis)
			assert.InDelta(t, tc.expected, got, 1e-6)
		})
	}
}
