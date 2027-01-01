package gtfs

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/singleflight"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/compass"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

const (
	defaultStandardDeviationThreshold = 0.7
)

// AdvancedDirectionCalculator implements the OneBusAway Java algorithm for stop direction calculation
type AdvancedDirectionCalculator struct {
	queries                    *gtfsdb.Queries
	standardDeviationThreshold float64
	cache                      atomic.Pointer[directionCache]
	recentShapes               *recentShapes      // optional; only for a calculator that lives for one import, since ClearCache doesn't empty it
	shapeLoads                 singleflight.Group // merges concurrent reads of one shape into recentShapes
}

// Each calculation retains its generation so work in flight during a reload cannot
// populate the new caches or share a singleflight result with new requests.
type directionCache struct {
	directionResults sync.Map // stopID -> string, including unknown directions
	tripDistances    sync.Map // tripID -> bool, including unusable sequences
	requestGroup     singleflight.Group
	tripGroup        singleflight.Group
}

// NewAdvancedDirectionCalculator creates a new advanced direction calculator
func NewAdvancedDirectionCalculator(queries *gtfsdb.Queries) *AdvancedDirectionCalculator {
	calculator := &AdvancedDirectionCalculator{
		queries:                    queries,
		standardDeviationThreshold: defaultStandardDeviationThreshold,
	}
	calculator.cache.Store(&directionCache{})
	return calculator
}

// ClearCache replaces direction and trip validation caches after a GTFS reload.
// In-flight calculations can only write to the retired generation.
func (adc *AdvancedDirectionCalculator) ClearCache() {
	adc.cache.Store(&directionCache{})
}

// shapeDistancesCanLocateAStop reports whether a shape's shape_dist_traveled values
// are usable for finding where along it a stop sits.
//
// GTFS requires the values to increase with shape_pt_sequence, but some feeds fill
// the column with a constant placeholder instead of leaving it out. Matching against
// a column like that puts every stop on the same point, so the whole trip reports the
// orientation of one segment. Two distinct increasing values are the minimum that can
// place a stop, since a single reference distance matches everything equally.
//
// Points without a distance are skipped rather than disqualifying the shape: a feed
// that supplies the column for most points and omits a few is still usable.
func shapeDistancesCanLocateAStop(points []gtfsdb.GetShapePointsWithDistanceRow) bool {
	withDistance := 0
	previous := 0.0
	for _, point := range points {
		if !point.ShapeDistTraveled.Valid {
			continue
		}
		value := point.ShapeDistTraveled.Float64

		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}

		if withDistance > 0 && value <= previous {
			return false
		}

		previous = value
		withDistance++
	}
	return withDistance >= 2
}

// stopDistancesCanLocateStops checks supplied distances in stop_sequence order.
// Missing values do not disqualify increasing supplied values; those occurrences
// still use geographic matching. A single value cannot establish trip progress.
func stopDistancesCanLocateStops(rows []gtfsdb.StopTime) bool {
	count := 0
	previous := 0.0
	for _, row := range rows {
		distance := row.ShapeDistTraveled
		if !distance.Valid {
			continue
		}
		value := distance.Float64
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
		if count > 0 && value <= previous {
			return false
		}
		previous = value
		count++
	}
	return count >= 2
}

func (adc *AdvancedDirectionCalculator) tripStopDistancesUsable(ctx context.Context, tripID string, cache *directionCache) (bool, error) {
	if cached, ok := cache.tripDistances.Load(tripID); ok {
		return cached.(bool), nil
	}
	value, err, _ := cache.tripGroup.Do(tripID, func() (any, error) {
		if cached, ok := cache.tripDistances.Load(tripID); ok {
			return cached.(bool), nil
		}
		rows, err := adc.queries.GetStopTimesForTrip(ctx, tripID)
		if err != nil {
			return false, err
		}
		usable := stopDistancesCanLocateStops(rows)
		cache.tripDistances.Store(tripID, usable)
		return usable, nil
	})
	if err != nil {
		return false, err
	}
	return value.(bool), nil
}

// CalculateStopDirection computes the direction for a stop using the Java algorithm
func (adc *AdvancedDirectionCalculator) CalculateStopDirection(ctx context.Context, stopID string, gtfsDirection ...sql.NullString) string {
	if len(gtfsDirection) > 0 {
		if rawDirection := nulls.StringOrEmpty(gtfsDirection[0]); rawDirection != "" {
			if direction := adc.translateGtfsDirection(rawDirection); direction != "" {
				return direction
			}
		}
	}

	// Check the in-memory result cache (includes negative cache for empty results)
	cache := adc.cache.Load()
	if cached, ok := cache.directionResults.Load(stopID); ok {
		return cached.(string)
	}

	// Fall back to computing from shapes, protected by singleflight
	// This ensures concurrent requests for the SAME stopID don't hit the DB multiple times.
	v, _, _ := cache.requestGroup.Do(stopID, func() (any, error) {
		// Double-check cache inside the singleflight in case another goroutine just finished it
		if cached, ok := cache.directionResults.Load(stopID); ok {
			return cached.(string), nil
		}

		// Actually compute it (Hits the DB)
		computedDir, err := adc.computeFromShapesWithCache(context.WithoutCancel(ctx), stopID, cache)

		// Only cache when there was no transient error. A transient error (e.g. DB
		// connection lost) must not permanently poison the cache; omitting it here
		// means the next request will retry the DB.
		if err == nil {
			cache.directionResults.Store(stopID, computedDir)
		}

		// Intentionally return nil so singleflight shares the empty fallback result with concurrent callers.
		// Since we skip caching on error, future requests will safely retry the DB.
		return computedDir, nil
	})

	return v.(string)
}

// translateGtfsDirection converts a stops.txt direction value to a compass
// direction; see compass.FromStopDirection.
func (adc *AdvancedDirectionCalculator) translateGtfsDirection(direction string) string {
	return compass.FromStopDirection(direction)
}

// computeFromShapes calculates direction from shape data using the Java algorithm.
// Returns (direction, nil) on success, ("", nil) when there is legitimately no shape
// data for the stop (safe to cache), or ("", err) on a transient database error
// (must NOT be cached so the next request retries the DB).
func (adc *AdvancedDirectionCalculator) computeFromShapes(ctx context.Context, stopID string) (string, error) {
	return adc.computeFromShapesWithCache(ctx, stopID, adc.cache.Load())
}

func (adc *AdvancedDirectionCalculator) computeFromShapesWithCache(ctx context.Context, stopID string, cache *directionCache) (string, error) {
	stopTrips, err := adc.queries.GetStopsWithShapeContext(ctx, stopID)
	if err != nil {
		slog.Warn("failed to get stop shape context",
			slog.String("stopID", stopID),
			slog.String("error", err.Error()))
		return "", err
	}

	// One orientation per distinct (shape, distance), as in Java's
	// getAllOrientationsForStop. A shape with many trips counts no more than a
	// shape with one.
	counted := make(map[shapeOrientationKey]bool)
	var orientations []float64

	var lastTransientErr error

	for _, stopTrip := range stopTrips {
		if !stopTrip.ShapeID.Valid {
			continue
		}

		key, err := adc.orientationKeyForTrip(ctx, stopTrip, cache)
		if err != nil {
			return "", err
		}
		if counted[key] {
			continue
		}

		// Calculate orientation at this stop location using shape point window
		orientation, err := adc.calculateOrientationAtStop(ctx, key.shapeID, key.distTraveled, stopTrip.Lat, stopTrip.Lon)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				slog.Warn("failed to calculate orientation at stop",
					slog.String("stopID", stopID),
					slog.String("shapeID", key.shapeID),
					slog.String("error", err.Error()))
				lastTransientErr = err
			}
			continue
		}

		counted[key] = true
		orientations = append(orientations, orientation)
	}

	if len(orientations) == 0 {
		return "", lastTransientErr
	}
	return adc.directionFromOrientations(orientations), nil
}

type shapeOrientationKey struct {
	shapeID      string
	distTraveled float64
	useGeo       bool
}

func (adc *AdvancedDirectionCalculator) orientationKeyForTrip(ctx context.Context, stopTrip gtfsdb.GetStopsWithShapeContextRow, cache *directionCache) (shapeOrientationKey, error) {
	key := shapeOrientationKey{shapeID: nulls.StringOrEmpty(stopTrip.ShapeID), distTraveled: -1, useGeo: true}
	if !(stopTrip.ShapeDistTraveled.Valid && stopTrip.ShapeDistTraveled.Float64 >= 0) {
		return key, nil
	}
	usable, err := adc.tripStopDistancesUsable(ctx, stopTrip.TripID, cache)
	if err != nil {
		return key, err
	}
	if usable {
		key.distTraveled = stopTrip.ShapeDistTraveled.Float64
		key.useGeo = false
	}
	return key, nil
}

func (adc *AdvancedDirectionCalculator) directionFromOrientations(orientations []float64) string {
	// Single orientation - return it directly
	if len(orientations) == 1 {
		return adc.getAngleAsDirection(orientations[0])
	}

	// Calculate mean orientation vector
	var xs, ys []float64
	for _, orientation := range orientations {
		xs = append(xs, math.Cos(orientation))
		ys = append(ys, math.Sin(orientation))
	}

	xMu := mean(xs)
	yMu := mean(ys)

	// Intentional improvement over Java's exact == 0.0 comparison;
	// floating-point mean of cos/sin values is unlikely to be exactly zero.
	if math.Abs(xMu) < 1e-6 && math.Abs(yMu) < 1e-6 {
		return ""
	}

	// Calculate standard deviation and compare against threshold
	xVariance := variance(xs, xMu)
	yVariance := variance(ys, yMu)

	xStdDev := math.Sqrt(xVariance)
	yStdDev := math.Sqrt(yVariance)
	if xStdDev > adc.standardDeviationThreshold || yStdDev > adc.standardDeviationThreshold {
		return "" // Too much variance
	}

	// Calculate median orientation
	thetaMu := math.Atan2(yMu, xMu)
	var normalizedThetas []float64

	for _, orientation := range orientations {
		delta := orientation - thetaMu

		// Normalize delta to [-π, π)
		for delta < -math.Pi {
			delta += 2 * math.Pi
		}
		for delta >= math.Pi {
			delta -= 2 * math.Pi
		}

		normalizedThetas = append(normalizedThetas, thetaMu+delta)
	}

	slices.Sort(normalizedThetas)
	thetaMedian := median(normalizedThetas)

	return adc.getAngleAsDirection(thetaMedian)
}

// shapePoints reads a shape's points from the database, through recentShapes
// when the calculator has one. Cache hits return before singleflight, which
// only merges concurrent reads of a shape that isn't cached.
func (adc *AdvancedDirectionCalculator) shapePoints(ctx context.Context, shapeID string) ([]gtfsdb.GetShapePointsWithDistanceRow, error) {
	if adc.recentShapes == nil {
		return adc.queries.GetShapePointsWithDistance(ctx, shapeID)
	}
	if points, ok := adc.recentShapes.get(shapeID); ok {
		return points, nil
	}
	loaded, err, _ := adc.shapeLoads.Do(shapeID, func() (any, error) {
		// A read that finished after the get above has already cached the shape.
		if points, ok := adc.recentShapes.peek(shapeID); ok {
			return points, nil
		}
		points, err := adc.queries.GetShapePointsWithDistance(ctx, shapeID)
		if err != nil {
			return nil, err
		}
		adc.recentShapes.add(shapeID, points)
		return points, nil
	})
	if err != nil {
		return nil, err
	}
	return loaded.([]gtfsdb.GetShapePointsWithDistanceRow), nil
}

// calculateOrientationAtStop calculates the orientation at a stop using a window of shape points
// If distTraveled is < 0, it uses stopLat/stopLon for geographic matching (when shape_dist_traveled is unavailable)
func (adc *AdvancedDirectionCalculator) calculateOrientationAtStop(ctx context.Context, shapeID string, distTraveled float64, stopLat, stopLon float64) (float64, error) {
	shapePoints, err := adc.shapePoints(ctx, shapeID)
	if err != nil {
		return 0, err
	}
	rawPoints := shapePoints
	shapePoints = withoutRepeatedPoints(shapePoints)
	if len(shapePoints) < 2 {
		// Insufficient points is a data condition, not a transient error.
		// Return ErrNoRows so the caller treats this the same as "no shape data".
		return 0, sql.ErrNoRows
	}

	closestIdx := 0
	minDiff := math.MaxFloat64

	// Use shape_dist_traveled if available (distTraveled >= 0). Check the
	// distances after dropping repeated points: a repeat usually has the same
	// distance as the point before it, and that should not make the whole
	// shape fall back to matching by place.
	locatedByDistance := distTraveled >= 0 && shapeDistancesCanLocateAStop(shapePoints)
	if locatedByDistance {
		// Find the closest shape point using shape_dist_traveled
		for i, point := range shapePoints {
			if point.ShapeDistTraveled.Valid {
				diff := math.Abs(point.ShapeDistTraveled.Float64 - distTraveled)
				if diff < minDiff {
					minDiff = diff
					closestIdx = i
				}
			}
		}
	}

	// Stop coordinates are non-nullable; zero is a valid latitude or longitude.
	if minDiff == math.MaxFloat64 {
		for i, point := range shapePoints {
			distance := utils.Distance(stopLat, stopLon, point.Lat, point.Lon)
			if distance < minDiff {
				minDiff = distance
				closestIdx = i
			}
		}
	}

	// If still no match found, fall back to first point
	if minDiff == math.MaxFloat64 {
		closestIdx = 0
	}

	// Match the Java reference: the orientation is the bearing of the single shape
	// segment the stop lies on. Java's DistanceTraveledShapePointIndex computes
	// computeOrientation(index-1, index) over the segment bracketing the stop — NOT
	// a wide multi-point chord. A wide chord rotates the bearing on curves and
	// produces adjacent-bucket (±45°) divergences from the reference.
	n := len(shapePoints)
	var fromIdx, toIdx int
	switch {
	case closestIdx <= 0:
		fromIdx, toIdx = 0, 1
	case closestIdx >= n-1:
		fromIdx, toIdx = n-2, n-1
	default:
		// Pick whichever adjacent segment (prev→closest or closest→next) the stop
		// lies nearest to — i.e. the segment the stop is actually on.
		prevD := distanceToSegment(stopLat, stopLon,
			shapePoints[closestIdx-1].Lat, shapePoints[closestIdx-1].Lon,
			shapePoints[closestIdx].Lat, shapePoints[closestIdx].Lon)
		nextD := distanceToSegment(stopLat, stopLon,
			shapePoints[closestIdx].Lat, shapePoints[closestIdx].Lon,
			shapePoints[closestIdx+1].Lat, shapePoints[closestIdx+1].Lon)
		turnsBack := turnsBackOnItself(shapePoints[closestIdx-1], shapePoints[closestIdx], shapePoints[closestIdx+1])
		switch {
		case turnsBack && locatedByDistance && shapePoints[closestIdx].ShapeDistTraveled.Valid:
			// The shape turns back on itself here, so both segments lie on the
			// same line and the stop's location can't tell them apart. Pick the
			// one the stop's distance along the shape falls in, as Java does.
			if distTraveled <= shapePoints[closestIdx].ShapeDistTraveled.Float64 {
				fromIdx, toIdx = closestIdx-1, closestIdx
			} else {
				fromIdx, toIdx = closestIdx, closestIdx+1
			}
		case locatedByDistance && shapePoints[closestIdx].ShapeDistTraveled.Valid &&
			distTraveled == shapePoints[closestIdx].ShapeDistTraveled.Float64 &&
			repeatsInShape(rawPoints, shapePoints[closestIdx]):
			// The stop sits exactly at the distance of a point the shape repeats.
			// Java's binary search finds the point and uses the segment that ends
			// at it, so do the same rather than let the geometry pick the next
			// segment by a hair.
			fromIdx, toIdx = closestIdx-1, closestIdx
		case prevD <= nextD:
			fromIdx, toIdx = closestIdx-1, closestIdx
		default:
			fromIdx, toIdx = closestIdx, closestIdx+1
		}
	}

	fromPoint := shapePoints[fromIdx]
	toPoint := shapePoints[toIdx]

	// Use raw lon/lat deltas with NO cos(latitude) scaling, matching the Java
	// reference (SphericalGeometryLibrary.getOrientation). A cos-lat correction
	// would be more geographically accurate but diverges from the reference values
	// clients expect, so we intentionally omit it.
	dx := toPoint.Lon - fromPoint.Lon
	dy := toPoint.Lat - fromPoint.Lat

	return math.Atan2(dy, dx), nil
}

// withoutRepeatedPoints drops each point that is at the same place as the point
// before it, keeping the first one, as Java's ShapePointHelper does before it
// works out stop directions. Otherwise a stop on a repeated point can get the
// zero-length segment, and atan2(0, 0) = 0 reads as East. If the kept point has
// no shape_dist_traveled, it takes the first one a dropped copy has, so the
// shape can still be matched by distance. The input may be the shared cached
// slice, so it is never changed; a new slice is built only when there is a
// repeat.
func withoutRepeatedPoints(points []gtfsdb.GetShapePointsWithDistanceRow) []gtfsdb.GetShapePointsWithDistanceRow {
	for i := 1; i < len(points); i++ {
		if !samePlace(points[i], points[i-1]) {
			continue
		}
		kept := make([]gtfsdb.GetShapePointsWithDistanceRow, i, len(points)-1)
		copy(kept, points[:i])
		for _, point := range points[i:] {
			last := &kept[len(kept)-1]
			if !samePlace(point, *last) {
				kept = append(kept, point)
			} else if !last.ShapeDistTraveled.Valid {
				last.ShapeDistTraveled = point.ShapeDistTraveled
			}
		}
		return kept
	}
	return points
}

// turnsBackOnItself reports whether the shape reverses at mid, so the segment
// into mid and the segment out of it lie on the same line in opposite
// directions. The points on either side need not be the same place.
//
// The segments count as one line when the sine of the angle between them is at
// most 1e-6 (about 0.00006°). Subtracting real coordinates such as 47.6 and
// -122.3 leaves rounding error, so on a short segment a much tighter bound would
// miss a real turn-back.
func turnsBackOnItself(before, mid, after gtfsdb.GetShapePointsWithDistanceRow) bool {
	inLat, inLon := mid.Lat-before.Lat, mid.Lon-before.Lon
	outLat, outLon := after.Lat-mid.Lat, after.Lon-mid.Lon
	dot := inLat*outLat + inLon*outLon
	if dot >= 0 {
		return false
	}
	cross := inLat*outLon - inLon*outLat
	return math.Abs(cross) <= 1e-6*math.Hypot(inLat, inLon)*math.Hypot(outLat, outLon)
}

// repeatsInShape reports whether point, which withoutRepeatedPoints kept, is
// the first of a run of repeated points in points. It matches by sequence, not
// by place, so a later visit to the same place does not count.
func repeatsInShape(points []gtfsdb.GetShapePointsWithDistanceRow, point gtfsdb.GetShapePointsWithDistanceRow) bool {
	for i := 0; i+1 < len(points); i++ {
		if points[i].ShapePtSequence == point.ShapePtSequence {
			return samePlace(points[i+1], points[i])
		}
	}
	return false
}

func samePlace(a, b gtfsdb.GetShapePointsWithDistanceRow) bool {
	return a.Lat == b.Lat && a.Lon == b.Lon
}

// distanceToSegment returns the (planar) distance from point (plat, plon) to the
// segment (alat, alon)–(blat, blon). Used only to decide which adjacent shape
// segment a stop lies on, so a flat lat/lon approximation is sufficient.
func distanceToSegment(plat, plon, alat, alon, blat, blon float64) float64 {
	dx := blon - alon
	dy := blat - alat
	if dx == 0 && dy == 0 {
		return math.Hypot(plon-alon, plat-alat)
	}
	t := ((plon-alon)*dx + (plat-alat)*dy) / (dx*dx + dy*dy)
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	projLon := alon + t*dx
	projLat := alat + t*dy
	return math.Hypot(plon-projLon, plat-projLat)
}

// getAngleAsDirection converts a radian angle to compass direction; see
// compass.FromAngle.
func (adc *AdvancedDirectionCalculator) getAngleAsDirection(theta float64) string {
	return compass.FromAngle(theta)
}

// Statistical helper functions

func mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}

func variance(values []float64, mean float64) float64 {
	if len(values) <= 1 {
		return 0
	}
	sumSquares := 0.0
	for _, v := range values {
		diff := v - mean
		sumSquares += diff * diff
	}
	return sumSquares / float64(len(values)-1)
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	n := len(values)
	if n%2 == 0 {
		return (values[n/2-1] + values[n/2]) / 2.0
	}
	return values[n/2]
}
