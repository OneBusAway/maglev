package restapi

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// blockStopMetric is one stop on the block's timeline with cumulative block
// distance / block sequence (both 0-indexed across the block in trip-start
// order).
type blockStopMetric struct {
	TripID               string
	StopID               string
	StopSequenceInTrip   int
	BlockSequence        int
	EffectiveStopSeconds int64 // wall-clock seconds since service-date midnight
	DistanceAlongBlock   float64
	DistanceAlongTrip    float64
	ArrivalSeconds       int64
	DepartureSeconds     int64
	// AccumulatedSlack is the scheduled time, in seconds, a late vehicle can
	// make up before reaching this stop: see accumulateBlockSlack.
	AccumulatedSlack int64
	// Location is the stop's position, or nil when its coordinates could not
	// be loaded.
	Location *models.Location
}

// dwellSeconds is the stop's scheduled time between arrival and departure.
func (s blockStopMetric) dwellSeconds() int64 {
	return s.DepartureSeconds - s.ArrivalSeconds
}

// scheduledBlockSnapshot is a block's interpolated state at one currentTime —
// the no-real-time-vehicle equivalent of Java's BlockLocation.
type scheduledBlockSnapshot struct {
	Stops         []blockStopMetric
	StopIndex     map[scheduledStopKey]int
	NextStopIndex int // -1 once currentTime is past the last stop's departure

	// CurrentSeconds is the snapshot's time, in seconds since service-date midnight.
	CurrentSeconds int64

	// Block-level interpolated distance at currentTime.
	DistanceAlongBlock float64

	// InRange is true when currentTime falls within the shift's [firstStop,
	// lastStop] scheduled span (through the last stop's departure). When false, DistanceAlongBlock is clamped to
	// a block boundary and downstream code must NOT treat the derived
	// per-trip fields (ActiveTripScheduledDistance, distanceFromStop) as
	// meaningful. Mirrors Java's null-BlockLocation semantics
	// (ScheduledBlockLocationServiceImpl.java:241-244 returns null when
	// scheduleTime is past the block's last stop; the arrivals bean then
	// leaves tripStatus fields at their defaults).
	InRange bool

	// Active trip = the latest block trip whose first stop has already passed.
	// Empty when currentTime is before any block trip starts.
	ActiveTripID                  string
	ActiveTripShape               []gtfs.ShapePoint
	ActiveTripCumulativeDistances []float64
	ActiveTripScheduledDistance   float64 // within-active-trip distance at currentTime
	ActiveTripTotalDistance       float64

	// ShiftTripIDs is the set of trip IDs in the shift the snapshot was
	// built for, after keepShiftContainingTrip filtering. Callers use it to
	// decide whether a live vehicle whose declared trip differs from the
	// queried one still counts as operating this arrival's block instance
	// — Java's BlockLocation flows down to every arrival in the same
	// BlockInstance, not just the vehicle's declared-trip row.
	ShiftTripIDs map[string]struct{}
}

type scheduledStopKey struct {
	TripID             string
	StopSequenceInTrip int
}

// blockTripData bundles everything we need from one block trip so we only hit
// the DB once per trip during snapshot construction.
type blockTripData struct {
	id                     string
	shapeID                string
	stopTimes              []gtfsdb.GetBlockStopTimesForTripIDsRow
	persistedStopDistances []float64
	persistedTotalDist     float64
	hasPersistedGeometry   bool
	hasShape               bool
	shapeStart             *models.Location
	shapeEnd               *models.Location
	shapePoints            []gtfs.ShapePoint
	cumDistances           []float64
	totalDist              float64
	firstSeconds           int64
	lastSeconds            int64
}

type persistedTripMeta struct {
	totalDist  float64
	hasShape   bool
	shapeStart *models.Location
	shapeEnd   *models.Location
}

// applyPersistedGeometry populates persisted geometry fields on t. For
// shapeless trips (hasShape == false), persistedTotalDist holds the haversine
// length for advancing the block cursor in emitBlockStops, while totalDist
// stays 0 so ActiveTripTotalDistance matches the runtime fallback.
func (t *blockTripData) applyPersistedGeometry(g persistedTripMeta, stopDistances []float64) {
	t.hasPersistedGeometry = true
	t.hasShape = g.hasShape
	t.persistedTotalDist = g.totalDist
	if g.hasShape {
		t.totalDist = g.totalDist
	}
	t.persistedStopDistances = stopDistances
	t.shapeStart = g.shapeStart
	t.shapeEnd = g.shapeEnd
}

// stopIDs returns the trip's stop IDs in stop_sequence order.
func (t blockTripData) stopIDs() []string {
	stopIDs := make([]string, len(t.stopTimes))
	for i, stopTime := range t.stopTimes {
		stopIDs[i] = stopTime.StopID
	}
	return stopIDs
}

// snapshotCache memoizes computeScheduledBlockSnapshot results for the
// lifetime of a request. The plural arrivals handler processes many stop
// times whose trips often share a block; without this every row would pay
// for a fresh block snapshot (4 queries after emitBlockStops was batched)
// even though every trip in the same block produces the same snapshot.
//
// Keyed by (currentTime, serviceDate, tripID). currentTime and serviceDate
// are part of the key because the snapshot's interpolation depends on both;
// tripID is the resolvable identity of the shift. After a snapshot is built,
// every trip in the returned snapshot's Stops (block-mates that survived
// shift filtering) inherits the same cache entry so sibling lookups hit.
type snapshotCache struct {
	m map[snapshotCacheEntryKey]*scheduledBlockSnapshot
	// activeTripSequences memoizes a block-trip sequence lookup, which rows on
	// one block all make for the same active trip.
	activeTripSequences map[activeTripSequenceKey]int
	// blockShiftTripIDs memoizes blockShiftTripIDsSortedByStartTime, which the
	// vehicle lookup, the cancellation check and the deviation each make for
	// every arrival row.
	blockShiftTripIDs map[blockShiftKey][]string
	// tripAgencies memoizes tripAgencyID, which building a trip-update vehicle
	// makes for each named update on the block.
	tripAgencies map[string]tripAgency
	// positionVehiclesByShift assigns anonymous updates to one live vehicle per
	// service-date shift, including cached nil assignments.
	positionVehiclesByShift map[blockShiftKey]*gtfs.Vehicle
}

type tripAgency struct {
	agencyID string
	known    bool
}

type blockShiftKey struct {
	tripID          string
	serviceDateUnix int64
}

type activeTripSequenceKey struct {
	tripID          string
	serviceDateUnix int64
}

type snapshotCacheEntryKey struct {
	tripID          string
	currentTimeUnix int64
	serviceDateUnix int64
}

func newSnapshotCache() *snapshotCache {
	return &snapshotCache{
		m:                   make(map[snapshotCacheEntryKey]*scheduledBlockSnapshot),
		activeTripSequences: make(map[activeTripSequenceKey]int),
		blockShiftTripIDs:   make(map[blockShiftKey][]string),
		tripAgencies:        make(map[string]tripAgency),
	}
}

func makeSnapshotCacheKey(tripID string, currentTime, serviceDate time.Time) snapshotCacheEntryKey {
	return snapshotCacheEntryKey{
		tripID:          tripID,
		currentTimeUnix: currentTime.UnixNano(),
		serviceDateUnix: serviceDate.UnixNano(),
	}
}

type snapshotCacheKey struct{}

// WithSnapshotCache attaches cache to ctx so computeScheduledBlockSnapshot
// can memoize across BuildTripStatus calls without a signature change.
func WithSnapshotCache(ctx context.Context, cache *snapshotCache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, snapshotCacheKey{}, cache)
}

func snapshotCacheFrom(ctx context.Context) *snapshotCache {
	c, _ := ctx.Value(snapshotCacheKey{}).(*snapshotCache)
	return c
}

// computeScheduledBlockSnapshot builds a snapshot for the block that contains
// targetTripID. Trips with no block are treated as a one-trip block. Returns
// nil when no stop times can be loaded.
//
// Cost per uncached call is a handful of batched DB round-trips rather than
// one per block trip: blockTripIDsForServiceDate, loadBlockTripData (stop
// times plus each distinct shape, see loadBlockShapes), and emitBlockStops →
// GetStopsByIDs (batched across every block-trip).
// When ctx carries a snapshotCache (see WithSnapshotCache), block-mates of
// a previously-computed snapshot hit at zero DB cost; the plural arrivals
// handler installs one such cache per request.
func (api *RestAPI) computeScheduledBlockSnapshot(
	ctx context.Context,
	targetTripID string,
	currentTime time.Time,
	serviceDate time.Time,
) *scheduledBlockSnapshot {
	cache := snapshotCacheFrom(ctx)
	if hit, ok := lookupCachedSnapshot(cache, targetTripID, currentTime, serviceDate); ok {
		return hit
	}

	trips := api.loadShiftTrips(ctx, targetTripID, serviceDate)
	if len(trips) == 0 {
		return nil
	}

	stops, tripOffsets := api.emitBlockStops(ctx, trips)
	if len(stops) == 0 {
		return nil
	}
	accumulateBlockSlack(stops, trips, tripOffsets)

	snap := buildSnapshotFromStops(stops, trips, currentTime, serviceDate)
	api.assignActiveTrip(ctx, snap, trips, tripOffsets)
	populateSnapshotCache(cache, snap, trips, currentTime, serviceDate)
	return snap
}

// lookupCachedSnapshot returns (snap, true) when the request-scoped cache
// (see WithSnapshotCache) has a snapshot for this exact (tripID, currentTime,
// serviceDate) combo. Extracted from computeScheduledBlockSnapshot to keep
// that function's cognitive complexity under SonarCloud's threshold.
func lookupCachedSnapshot(
	cache *snapshotCache,
	targetTripID string,
	currentTime, serviceDate time.Time,
) (*scheduledBlockSnapshot, bool) {
	if cache == nil {
		return nil, false
	}
	snap, ok := cache.m[makeSnapshotCacheKey(targetTripID, currentTime, serviceDate)]
	return snap, ok
}

// loadShiftTrips resolves targetTripID's block, loads every trip's stop
// times / shape / bounds, sorts by first-stop time, and narrows to the
// shift (contiguous run of non-overlapping trips) that contains
// targetTripID. Returns nil when any stage produces no usable trips —
// mirrors Java's per-shift BlockConfigurationEntry split for feeds that
// reuse one block_id across every bus in a day.
func (api *RestAPI) loadShiftTrips(ctx context.Context, targetTripID string, serviceDate time.Time) []blockTripData {
	blockTrips := api.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	if len(blockTrips) == 0 {
		return nil
	}
	trips := api.loadBlockTripData(ctx, blockTrips)
	if len(trips) == 0 {
		return nil
	}
	slices.SortFunc(trips, func(a, b blockTripData) int {
		return cmp.Compare(a.firstSeconds, b.firstSeconds)
	})
	return keepShiftContainingTrip(trips, targetTripID)
}

// buildSnapshotFromStops assembles the block-level snapshot fields around a
// stops slice + trips list. keepShiftContainingTrip should have removed
// cross-shift overlaps that produce non-monotonic EffectiveStopSeconds, but
// a feed could still emit out-of-order stop times WITHIN a single trip.
// Never reorder — slice positions define BlockSequence — but switch
// NextStopIndex selection and interpolateBlockDistance to linear-scan
// fallbacks when monotonicity is broken so both agree on the same
// bracketing stops.
func buildSnapshotFromStops(
	stops []blockStopMetric,
	trips []blockTripData,
	currentTime, serviceDate time.Time,
) *scheduledBlockSnapshot {
	currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	stopIndex := make(map[scheduledStopKey]int, len(stops))
	for i, s := range stops {
		stopIndex[scheduledStopKey{TripID: s.TripID, StopSequenceInTrip: s.StopSequenceInTrip}] = i
	}

	monotonic := stopsAreMonotonic(stops)
	shiftTripIDs := make(map[string]struct{}, len(trips))
	for _, t := range trips {
		shiftTripIDs[t.id] = struct{}{}
	}

	nextStopIndex := findNextStopIndex(stops, currentSeconds, monotonic)
	distanceAlongBlock := interpolateBlockDistance(stops, currentSeconds, monotonic)
	// Only ordered stop times make the adjacent stop a safe dwell candidate;
	// otherwise preserve the non-monotonic interpolation fallback.
	firstStopSec := stops[0].EffectiveStopSeconds
	lastStopSec := stops[len(stops)-1].EffectiveStopSeconds
	if monotonic && dwellingAtPreviousStop(stops, nextStopIndex, currentSeconds) {
		nextStopIndex--
		distanceAlongBlock = stops[nextStopIndex].DistanceAlongBlock
	} else if dwellingAtLastStop(stops, nextStopIndex, currentSeconds) {
		nextStopIndex = len(stops) - 1
		distanceAlongBlock = stops[nextStopIndex].DistanceAlongBlock
		lastStopSec = max(lastStopSec, stops[len(stops)-1].DepartureSeconds)
	}
	return &scheduledBlockSnapshot{
		Stops:              stops,
		StopIndex:          stopIndex,
		NextStopIndex:      nextStopIndex,
		CurrentSeconds:     currentSeconds,
		DistanceAlongBlock: distanceAlongBlock,
		InRange:            currentSeconds >= firstStopSec && currentSeconds <= lastStopSec,
		ShiftTripIDs:       shiftTripIDs,
	}
}

// scheduledStops is a block's closest and next stop at one moment, with each
// stop's offset from that moment in seconds.
type scheduledStops struct {
	closestStopID string
	closestOffset int
	nextStopID    string
	nextOffset    int
}

// scheduledStopIndex finds the snapshot's time among the block's stops as
// Java's ScheduledBlockLocationServiceImpl does: the first stop whose departure
// is at or after it. atStop reports that the time falls in that stop's dwell,
// between its arrival and departure. ok is false past the last departure.
func (s *scheduledBlockSnapshot) scheduledStopIndex() (index int, atStop bool, ok bool) {
	for i, stop := range s.Stops {
		if stop.departureSeconds() >= s.CurrentSeconds {
			return i, stop.EffectiveStopSeconds <= s.CurrentSeconds, true
		}
	}
	return 0, false, false
}

// departureSeconds is the stop's departure, or its arrival when none is set.
func (m blockStopMetric) departureSeconds() int64 {
	return max(m.DepartureSeconds, m.EffectiveStopSeconds)
}

// closestAndNextStops picks the block's closest and next stops the way Java's
// ScheduledBlockLocationServiceImpl does:
//   - during a stop's dwell, both are that stop, with offsets 0;
//   - before the block starts, both are its first stop;
//   - between stops, the next is the stop ahead and the closest is the nearer
//     in time of it and the stop behind, measured from that stop's departure,
//     with ties going to the stop ahead.
//
// ok is false when the snapshot is nil or its time is past the block's end.
func (s *scheduledBlockSnapshot) closestAndNextStops() (stops scheduledStops, ok bool) {
	if s == nil {
		return scheduledStops{}, false
	}
	index, atStop, ok := s.scheduledStopIndex()
	if !ok {
		return scheduledStops{}, false
	}
	next := s.Stops[index]
	if atStop {
		return scheduledStops{closestStopID: next.StopID, nextStopID: next.StopID}, true
	}
	toOffset := int(next.EffectiveStopSeconds - s.CurrentSeconds)
	stops = scheduledStops{closestStopID: next.StopID, closestOffset: toOffset, nextStopID: next.StopID, nextOffset: toOffset}
	if index == 0 {
		return stops, true
	}
	previous := s.Stops[index-1]
	fromOffset := int(previous.departureSeconds() - s.CurrentSeconds)
	if absInt(fromOffset) < absInt(toOffset) {
		stops.closestStopID, stops.closestOffset = previous.StopID, fromOffset
	}
	return stops, true
}

// scheduledPosition places the block's active trip at the snapshot's time:
// along the active trip's shape when it has one, otherwise, as Java's
// ScheduledBlockLocationServiceImpl does, on the straight line between the
// stops before and after, by time. Returns (nil, -1) when the snapshot is nil,
// its time falls outside the block, or the stops have no coordinates.
func (s *scheduledBlockSnapshot) scheduledPosition() (*models.Location, float64) {
	if s == nil || !s.InRange {
		return nil, -1
	}
	if position, orientation := positionAndOrientationAtDistance(
		s.ActiveTripShape, s.ActiveTripCumulativeDistances, s.ActiveTripScheduledDistance,
	); position != nil {
		return position, orientation
	}
	return s.positionBetweenStops()
}

// positionBetweenStops interpolates between the stops the snapshot's time falls
// between, from the earlier stop's departure to the later one's arrival.
// During a stop's dwell, or at the block's first stop, Java reports the stop
// itself with orientation 0.
func (s *scheduledBlockSnapshot) positionBetweenStops() (*models.Location, float64) {
	index, atStop, ok := s.scheduledStopIndex()
	if !ok || s.Stops[index].Location == nil {
		return nil, -1
	}
	next := s.Stops[index]
	if atStop || index == 0 {
		return next.Location, 0
	}
	previous := s.Stops[index-1]
	departed := previous.departureSeconds()
	span := next.EffectiveStopSeconds - departed
	if previous.Location == nil || span <= 0 {
		return next.Location, 0
	}
	ratio := float64(s.CurrentSeconds-departed) / float64(span)
	from, to := *previous.Location, *next.Location
	// Unwrap the destination so both interpolation and orientation follow
	// the short segment when the stops straddle the antimeridian.
	to.Lon = from.Lon + wrapLongitude(to.Lon-from.Lon)
	position := &models.Location{
		Lat: from.Lat + ratio*(to.Lat-from.Lat),
		Lon: wrapLongitude(from.Lon + ratio*(to.Lon-from.Lon)),
	}
	orientation := segmentOrientation(
		gtfs.ShapePoint{Latitude: from.Lat, Longitude: from.Lon},
		gtfs.ShapePoint{Latitude: to.Lat, Longitude: to.Lon},
	)
	return position, orientation
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// assignActiveTrip fills snap.ActiveTrip* fields by picking the latest trip
// whose block-start offset is ≤ snap.DistanceAlongBlock. Mirrors Java's
// getScheduledBlockLocationBetweenStopTimes:337-352 — once the interpolated
// block-position crosses a later trip's start offset, that trip becomes
// active. Time-based selection drifts from Java at trip transitions when
// the vehicle is running late or early (the deviation shift moves
// DistanceAlongBlock across the boundary before clock time crosses the next
// trip's firstSeconds).
func (api *RestAPI) assignActiveTrip(ctx context.Context, snap *scheduledBlockSnapshot, trips []blockTripData, tripOffsets []float64) {
	activeIdx := -1
	for i, offset := range tripOffsets {
		if snap.DistanceAlongBlock >= offset {
			activeIdx = i
		}
	}
	if activeIdx < 0 {
		return
	}
	active := trips[activeIdx]
	snap.ActiveTripID = active.id
	snap.ActiveTripTotalDistance = active.totalDist
	snap.ActiveTripScheduledDistance = math.Max(0, snap.DistanceAlongBlock-tripOffsets[activeIdx])

	if len(active.shapePoints) > 0 {
		snap.ActiveTripShape = active.shapePoints
		snap.ActiveTripCumulativeDistances = active.cumDistances
		return
	}
	if active.hasPersistedGeometry && active.hasShape {
		pts, cumDist := api.loadTripShapeWithDerivedDistances(ctx, active.id)
		if len(pts) >= 2 {
			snap.ActiveTripShape = pts
			snap.ActiveTripCumulativeDistances = cumDist
		}
	}
}

// populateSnapshotCache indexes snap under every trip in the shift so later
// BuildTripStatus calls for block-mates within the same request skip the
// whole compute path. No-op when the request didn't install a cache.
func populateSnapshotCache(
	cache *snapshotCache,
	snap *scheduledBlockSnapshot,
	trips []blockTripData,
	currentTime, serviceDate time.Time,
) {
	if cache == nil {
		return
	}
	for _, t := range trips {
		cache.m[makeSnapshotCacheKey(t.id, currentTime, serviceDate)] = snap
	}
}

// emitBlockStops walks the block trips in order, projecting each trip's
// stops onto its shape and emitting one blockStopMetric per stop with
// cumulative DistanceAlongBlock and BlockSequence. Returns the assembled
// slice and the per-trip block-start offsets so callers can pick the
// active trip by comparing DistanceAlongBlock to those offsets — Java's
// ScheduledBlockLocationServiceImpl.getScheduledBlockLocationBetweenStop
// Times:337-352 picks by distance-along-block, not clock time.
//
// Stop coords for every block-trip are batched into a single GetStopsByIDs
// call. Block routes almost always revisit shared terminal / transfer stops,
// so deduplicating across trips before the DB round-trip both saves N-1
// queries per snapshot and shrinks the working set.
func (api *RestAPI) emitBlockStops(ctx context.Context, trips []blockTripData) ([]blockStopMetric, []float64) {
	stops := make([]blockStopMetric, 0, len(trips)*40)
	tripOffsets := make([]float64, len(trips))

	// One DB call for the union of every block-trip's stops.
	stopIDsByTrip := make([][]string, len(trips))
	unionStopIDs := make([]string, 0, len(trips)*40)
	for i, t := range trips {
		stopIDsByTrip[i] = t.stopIDs()
		unionStopIDs = append(unionStopIDs, stopIDsByTrip[i]...)
	}
	// Block metrics degrade to zero distances rather than failing the
	// snapshot; the helper logs the cause.
	stopByID, _ := api.fetchStopCoords(ctx, unionStopIDs)

	var projections *blockProjectionCache
	var cumulativeBlockDist float64
	var blockSeq int
	for i, t := range trips {
		tripOffsets[i] = cumulativeBlockDist
		var tripStopDistances []float64
		var tripLength float64
		if t.hasPersistedGeometry && len(t.persistedStopDistances) == len(t.stopTimes) {
			tripStopDistances = t.persistedStopDistances
			tripLength = t.persistedTotalDist
		} else if len(t.shapePoints) >= 2 {
			if projections == nil {
				projections = newBlockProjectionCache(stopByID)
			}
			tripStopDistances = projections.distances(t, stopIDsByTrip[i])
			tripLength = t.totalDist
		} else {
			// Shapeless trip (missing shape_id, unresolvable shape, or shape
			// has <2 points). Java's StopTimeEntriesFactory.ensureStopTimes
			// HaveShapeDistanceTraveledSet:266-280 falls back to cumulative
			// haversine between consecutive stops; we do the same so the
			// trip contributes a real length to the block cursor and every
			// stop gets a distinct DistanceAlongBlock. Without this the
			// trip collapses to zero and every later trip in the block is
			// short by this trip's length.
			tripStopDistances, tripLength = haversineStopDistances(stopIDsByTrip[i], stopByID)
		}
		for k, st := range t.stopTimes {
			var location *models.Location
			if stop, ok := stopByID[st.StopID]; ok {
				location = &models.Location{Lat: stop.Lat, Lon: stop.Lon}
			}
			stops = append(stops, blockStopMetric{
				TripID:               t.id,
				StopID:               st.StopID,
				StopSequenceInTrip:   int(st.StopSequence),
				BlockSequence:        blockSeq,
				EffectiveStopSeconds: utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime),
				DistanceAlongBlock:   cumulativeBlockDist + tripStopDistances[k],
				DistanceAlongTrip:    tripStopDistances[k],
				ArrivalSeconds:       utils.NanosToSeconds(st.ArrivalTime),
				DepartureSeconds:     utils.NanosToSeconds(st.DepartureTime),
				Location:             location,
			})
			blockSeq++
		}
		cumulativeBlockDist += tripLength
	}
	return stops, tripOffsets
}

// blockProjectionCache reuses stop projections within one block snapshot for
// trips that share a shape and an ordered stop pattern.
type blockProjectionCache struct {
	stopByID map[string]gtfsdb.Stop
	byShape  map[blockShapeKey][]blockProjection
}

// blockShapeKey identifies a trip's shape. loadBlockShapes shares immutable
// slices for a block's trips. Include the slice length so a prefix of the
// same backing array remains distinct.
type blockShapeKey struct {
	first  *gtfs.ShapePoint
	length int
}

type blockProjection struct {
	stopIDs   []string
	distances []float64
}

func newBlockProjectionCache(stopByID map[string]gtfsdb.Stop) *blockProjectionCache {
	return &blockProjectionCache{stopByID: stopByID, byShape: make(map[blockShapeKey][]blockProjection)}
}

// distances returns each stop's distance along the trip's shape, projecting
// only the first trip with this shape and stop pattern. The trip must have at
// least two shape points.
func (cache *blockProjectionCache) distances(trip blockTripData, stopIDs []string) []float64 {
	key := blockShapeKey{first: &trip.shapePoints[0], length: len(trip.shapePoints)}
	for _, projection := range cache.byShape[key] {
		if slices.Equal(projection.stopIDs, stopIDs) {
			return projection.distances
		}
	}
	distances := projectStopsInSequence(stopIDs, cache.stopByID, trip.shapePoints, trip.cumDistances)
	cache.byShape[key] = append(cache.byShape[key], blockProjection{stopIDs: stopIDs, distances: distances})
	return distances
}

// accumulateBlockSlack sets each stop's AccumulatedSlack the way Java's
// BlockConfigurationEntryImpl.computeBlockTrips does: the dwell at every
// earlier stop in the block, plus each layover between trips less the
// estimated deadhead travel time. trips and tripOffsets must be the input
// and output of the emitBlockStops call that produced stops.
func accumulateBlockSlack(stops []blockStopMetric, trips []blockTripData, tripOffsets []float64) {
	var accumulated int64
	var previousTripStops []blockStopMetric
	tripStart := 0
	for i, trip := range trips {
		tripStops := stops[tripStart : tripStart+len(trip.stopTimes)]
		tripStart += len(trip.stopTimes)
		if len(tripStops) == 0 {
			continue
		}
		if len(previousTripStops) > 0 {
			previousTripLength := tripOffsets[i] - tripOffsets[i-1]
			deadhead := previousTripLength - previousTripStops[len(previousTripStops)-1].DistanceAlongTrip +
				shapeGapDistance(trips[i-1], trip) +
				tripStops[0].DistanceAlongTrip
			accumulated += layoverSlack(previousTripStops, tripStops[0], deadhead)
		}
		for k := range tripStops {
			tripStops[k].AccumulatedSlack = accumulated
			accumulated += tripStops[k].dwellSeconds()
		}
		previousTripStops = tripStops
	}
}

// layoverSlack is the scheduled time between a trip's last departure and the
// next trip's first arrival, less the time the deadhead between them takes
// at the earlier trip's average speed.
func layoverSlack(previousTripStops []blockStopMetric, nextTripFirstStop blockStopMetric, deadheadDistance float64) int64 {
	slack := nextTripFirstStop.ArrivalSeconds - previousTripStops[len(previousTripStops)-1].DepartureSeconds
	if velocity := averageTravelVelocity(previousTripStops); velocity > 0 {
		slack -= min(int64(deadheadDistance/velocity), slack)
	}
	return slack
}

// averageTravelVelocity mirrors Java's computeAverageTripTravelVelocity:
// distance over time spent moving between stops, ignoring dwell. It is 0
// when the trip spends no time moving.
func averageTravelVelocity(tripStops []blockStopMetric) float64 {
	var travelSeconds int64
	var travelDistance float64
	for k := 1; k < len(tripStops); k++ {
		travelSeconds += tripStops[k].ArrivalSeconds - tripStops[k-1].DepartureSeconds
		travelDistance += tripStops[k].DistanceAlongTrip - tripStops[k-1].DistanceAlongTrip
	}
	if travelSeconds == 0 {
		return 0
	}
	return travelDistance / float64(travelSeconds)
}

// shapeGapDistance mirrors Java's computeGapDistancesBetweenTrips: the
// straight-line distance from the end of one trip's shape to the start of
// the next one's, or 0 when either trip has no shape.
func shapeGapDistance(from, to blockTripData) float64 {
	end, hasEnd := shapeEndPoint(from)
	start, hasStart := shapeStartPoint(to)
	if !hasEnd || !hasStart {
		return 0
	}
	return utils.Distance(end.Lat, end.Lon, start.Lat, start.Lon)
}

func shapeStartPoint(t blockTripData) (models.Location, bool) {
	if t.shapeStart != nil {
		return *t.shapeStart, true
	}
	if len(t.shapePoints) > 0 {
		p := t.shapePoints[0]
		return models.Location{Lat: p.Latitude, Lon: p.Longitude}, true
	}
	return models.Location{}, false
}

func shapeEndPoint(t blockTripData) (models.Location, bool) {
	if t.shapeEnd != nil {
		return *t.shapeEnd, true
	}
	if len(t.shapePoints) > 0 {
		p := t.shapePoints[len(t.shapePoints)-1]
		return models.Location{Lat: p.Latitude, Lon: p.Longitude}, true
	}
	return models.Location{}, false
}

// metricsForStop is the Java applyBlockLocationToBean formula:
//
//	distanceFromStop  = targetStopDistanceAlongBlock − snapshotDistanceAlongBlock
//	numberOfStopsAway = targetStopBlockSequence − nextStopBlockSequence
//
// Returns ok=false (callers leave both at zero) when:
//   - target stop isn't on the block, or
//   - NextStopIndex<0 (currentTime is past the block's last stop — Java's
//     getScheduledBlockLocationFromScheduledTime returns null, which
//     short-circuits applyBlockLocationToBean; without this guard our
//     snapshot clamps to the last stop's distance, producing "bus is 7 km
//     past your stop" for trips that ended hours ago), or
//   - !InRange (currentTime is outside the block's schedule window). Callers
//     wanting Java's position before the block starts pass the block's start
//     time: see statusBlockSnapshot.
func (s *scheduledBlockSnapshot) metricsForStop(
	tripID string,
	stopSequenceInTrip int,
) (distanceFromStop float64, numberOfStopsAway int, ok bool) {
	idx, found := s.StopIndex[scheduledStopKey{TripID: tripID, StopSequenceInTrip: stopSequenceInTrip}]
	if !found {
		return 0, 0, false
	}
	if s.NextStopIndex < 0 {
		return 0, 0, false
	}
	if !s.InRange {
		return 0, 0, false
	}
	target := s.Stops[idx]
	distanceFromStop = target.DistanceAlongBlock - s.DistanceAlongBlock
	numberOfStopsAway = target.BlockSequence - s.Stops[s.NextStopIndex].BlockSequence
	return distanceFromStop, numberOfStopsAway, true
}

// applyScheduledTripPositionToStatus is the fallback for the rare case where
// the block snapshot has no active trip (currentTime falls before every block
// trip starts). It interpolates within the target trip only, so position and
// scheduledDistanceAlongTrip get reasonable zero-clamped values instead of the
// (0, 0) lat/lon default.
func (api *RestAPI) applyScheduledTripPositionToStatus(
	ctx context.Context,
	status *models.TripStatus,
	stopTimes []gtfsdb.StopTime,
	shapePoints []gtfs.ShapePoint,
	cumulativeDistances []float64,
	currentTime time.Time,
	serviceDate time.Time,
) {
	if len(stopTimes) == 0 || len(shapePoints) < 2 || len(cumulativeDistances) != len(shapePoints) {
		return
	}
	var pos *models.Location
	var orient, dist float64
	if stopDistances, ok := api.persistedStopDistancesForStopTimes(ctx, stopTimes); ok {
		currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
		dist = interpolateDistanceAtScheduledTime(currentSeconds, stopTimes, stopDistances)
		pos, orient = positionAndOrientationAtDistance(shapePoints, cumulativeDistances, dist)
	} else {
		// Block metrics degrade to zero distances rather than failing the
		// snapshot; the helper logs the cause.
		stopByID, _ := api.fetchStopCoords(ctx, stopIDsOf(stopTimes))
		pos, orient, dist = scheduledTripPosition(
			stopTimes, stopByID, shapePoints, cumulativeDistances, currentTime, serviceDate)
	}
	status.ScheduledDistanceAlongTrip = dist

	if pos != nil {
		status.Position = *pos
		if orient >= 0 {
			status.Orientation = orient
		}
	}
}

// persistedStopDistancesForStopTimes loads persisted trip_stop_distances for
// stopTimes when available and aligned on every stop_sequence.
func (api *RestAPI) persistedStopDistancesForStopTimes(ctx context.Context, stopTimes []gtfsdb.StopTime) ([]float64, bool) {
	if len(stopTimes) == 0 || api == nil || api.GtfsManager == nil || api.GtfsManager.GtfsDB == nil {
		return nil, false
	}
	rows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTripStopDistancesForTrip(ctx, stopTimes[0].TripID)
	if err != nil || len(rows) < len(stopTimes) {
		return nil, false
	}
	bySeq := make(map[int64]float64, len(rows))
	for _, r := range rows {
		bySeq[r.StopSequence] = r.DistanceAlongTripM
	}
	out := make([]float64, len(stopTimes))
	for i, st := range stopTimes {
		d, ok := bySeq[st.StopSequence]
		if !ok {
			return nil, false
		}
		out[i] = d
	}
	return out, true
}

// persistedTripScheduleStopTimes loads stop times and derived distances for
// tripID in a single query when persisted. Shapeless trips (has_shape == 0)
// emit DistanceAlongTrip = 0 to match calculateBatchStopDistances.
func (api *RestAPI) persistedTripScheduleStopTimes(
	ctx context.Context,
	tripID, agencyID string,
) ([]models.StopTime, bool, error) {
	if api == nil || api.GtfsManager == nil || api.GtfsManager.GtfsDB == nil {
		return nil, false, nil
	}
	rows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesWithDistanceForTrip(ctx, tripID)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return []models.StopTime{}, true, nil
	}
	out := make([]models.StopTime, 0, len(rows))
	for _, r := range rows {
		if !r.HasShape.Valid {
			return nil, false, nil
		}
		var dist float64
		if r.HasShape.Int64 == 1 {
			if !r.DistanceAlongTripM.Valid {
				return nil, false, nil
			}
			dist = r.DistanceAlongTripM.Float64
		}
		out = append(out, models.StopTime{
			StopID:              utils.FormCombinedID(agencyID, r.StopID),
			ArrivalTime:         models.NewModelDuration(time.Duration(r.ArrivalTime)),
			DepartureTime:       models.NewModelDuration(time.Duration(r.DepartureTime)),
			StopHeadsign:        nulls.StringOrEmpty(r.StopHeadsign),
			DistanceAlongTrip:   dist,
			HistoricalOccupancy: "",
		})
	}
	return out, true, nil
}

// scheduledTripPosition projects a trip's schedule onto its shape at
// currentTime: where along the shape the trip should be, its orientation
// there, and the distance along the trip that position represents.
// cumulativeDistances is precalculated by the caller since some callers need
// it for more than this one projection.
func scheduledTripPosition(
	stopTimes []gtfsdb.StopTime,
	stopByID map[string]gtfsdb.Stop,
	shapePoints []gtfs.ShapePoint,
	cumulativeDistances []float64,
	currentTime time.Time,
	serviceDate time.Time,
) (position *models.Location, orientation float64, distanceAlongTrip float64) {
	stopDistances := projectStopsInSequence(stopIDsOf(stopTimes), stopByID, shapePoints, cumulativeDistances)

	currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	distanceAlongTrip = interpolateDistanceAtScheduledTime(currentSeconds, stopTimes, stopDistances)

	position, orientation = positionAndOrientationAtDistance(shapePoints, cumulativeDistances, distanceAlongTrip)
	return position, orientation, distanceAlongTrip
}

// keepShiftContainingTrip splits the time-sorted block trips at temporal
// overlaps (where a later trip starts before the previous one ends — impossible
// for a single physical bus) and returns only the contiguous "shift" that
// contains targetTripID. Returns nil if the target isn't in the slice.
// Mirrors what Java's bundle build does for BlockConfigurationEntry boundaries.
func keepShiftContainingTrip(trips []blockTripData, targetTripID string) []blockTripData {
	if len(trips) == 0 {
		return nil
	}
	start := 0
	end := len(trips)
	targetIdx := -1
	for i, t := range trips {
		if t.id == targetTripID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return nil
	}
	// Walk back from the target while consecutive trips don't overlap.
	for i := targetIdx; i > 0; i-- {
		if trips[i].firstSeconds < trips[i-1].lastSeconds {
			start = i
			break
		}
	}
	// Walk forward from the target while consecutive trips don't overlap.
	for i := targetIdx; i < len(trips)-1; i++ {
		if trips[i+1].firstSeconds < trips[i].lastSeconds {
			end = i + 1
			break
		}
	}
	return trips[start:end]
}

// blockTripRef names one block trip and the shape it runs, which is all the
// block snapshot needs before loading stop times and shapes.
type blockTripRef struct {
	id      string
	shapeID string
}

// blockTripIDsForServiceDate returns the IDs of trips that share targetTripID's
// block and are active on serviceDate. For a blockless trip, it looks up the
// block named after its own ID. Falls back to [targetTripID] when block lookup fails
// or no other trips share the block.
func (api *RestAPI) blockTripIDsForServiceDate(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) []string {
	blockTrips := api.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	ids := make([]string, len(blockTrips))
	for i, blockTrip := range blockTrips {
		ids[i] = blockTrip.id
	}
	return ids
}

// blockTripsForServiceDate is blockTripIDsForServiceDate with each trip's
// shape ID, read from the same rows, so loading the block's shapes needs no
// further trip lookup.
func (api *RestAPI) blockTripsForServiceDate(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) []blockTripRef {
	// Distinguish "this trip legitimately has no block" (sql.ErrNoRows + invalid
	// nullable) from "DB blip" so that infrastructure problems don't silently
	// degrade the snapshot to single-trip mode. The single-trip fallback IS
	// the right behaviour for the not-found cases — it just shouldn't be
	// reached on real DB errors without a warning.
	q := api.GtfsManager.GtfsDB.Queries.Memo(ctx)

	trip, err := q.GetTrip(ctx, targetTripID)
	if err != nil {
		warnIfRealDBError(err, "blockTripIDsForServiceDate: GetTrip failed, degrading to single-trip mode",
			slog.String("trip_id", targetTripID))
		return []blockTripRef{{id: targetTripID}}
	}
	fallback := []blockTripRef{{id: targetTripID, shapeID: nulls.StringOrEmpty(trip.ShapeID)}}
	effectiveBlockID := gtfsdb.EffectiveBlockID(trip)
	blockTrips, err := q.GetTripsByBlockID(ctx, effectiveBlockID)
	if err != nil {
		warnIfRealDBError(err, "blockTripIDsForServiceDate: GetTripsByBlockID failed, degrading to single-trip mode",
			slog.String("trip_id", targetTripID), slog.String("block_id", effectiveBlockID.String))
		return fallback
	}
	if len(blockTrips) == 0 {
		return fallback
	}
	activeServiceIDs, err := q.GetActiveServiceIDsForDate(ctx, serviceDate.Format("20060102"))
	if err != nil {
		warnIfRealDBError(err, "blockTripIDsForServiceDate: GetActiveServiceIDsForDate failed, degrading to single-trip mode",
			slog.String("trip_id", targetTripID), slog.String("date", serviceDate.Format("20060102")))
		return fallback
	}
	activeSet := make(map[string]struct{}, len(activeServiceIDs))
	for _, id := range activeServiceIDs {
		activeSet[id] = struct{}{}
	}
	active := make([]blockTripRef, 0, len(blockTrips))
	for _, bt := range blockTrips {
		if _, ok := activeSet[bt.ServiceID]; ok {
			active = append(active, blockTripRef{id: bt.ID, shapeID: nulls.StringOrEmpty(bt.ShapeID)})
		}
	}
	if len(active) == 0 {
		return fallback
	}
	return active
}

// loadBlockTripData fetches stop_times and shape for every tripID in batched
// queries (GetBlockStopTimesForTripIDs and loadBlockShapes) instead of per trip.
// It reads only the stop-time columns the snapshot uses.
// For a block with N trips the round-trip count no longer grows with N,
// a real handle on the plural arrivals handler's amplification.
//
// Trips with no stop_times are skipped. Shape errors / missing shapes
// leave shapePoints empty; emitBlockStops falls back to stop-only
// haversine (haversineStopDistances) so shapeless trips still contribute
// a real length to the block cursor. Trip is still appended so
// block_sequence stays consistent.
func (api *RestAPI) loadBlockTripData(ctx context.Context, blockTrips []blockTripRef) []blockTripData {
	if len(blockTrips) == 0 {
		return nil
	}
	q := api.GtfsManager.GtfsDB.Queries
	tripIDs := make([]string, len(blockTrips))
	for i, blockTrip := range blockTrips {
		tripIDs[i] = blockTrip.id
	}

	stopTimeRows, err := utils.QueryInBatches(ctx, tripIDs, q.GetBlockStopTimesWithDistanceForTripIDs)
	if err != nil {
		return nil
	}
	stopTimesByTrip := make(map[string][]gtfsdb.GetBlockStopTimesForTripIDsRow, len(tripIDs))
	persistedDistsByTrip := make(map[string][]float64, len(tripIDs))
	persistedDistsValid := make(map[string]bool, len(tripIDs))
	geomByTrip := make(map[string]persistedTripMeta, len(tripIDs))
	for _, st := range stopTimeRows {
		if _, seen := persistedDistsValid[st.TripID]; !seen {
			persistedDistsValid[st.TripID] = true
		}
		stopTimesByTrip[st.TripID] = append(stopTimesByTrip[st.TripID], gtfsdb.GetBlockStopTimesForTripIDsRow{
			TripID:        st.TripID,
			StopID:        st.StopID,
			StopSequence:  st.StopSequence,
			ArrivalTime:   st.ArrivalTime,
			DepartureTime: st.DepartureTime,
		})
		if st.DistanceAlongTripM.Valid {
			persistedDistsByTrip[st.TripID] = append(persistedDistsByTrip[st.TripID], st.DistanceAlongTripM.Float64)
		} else {
			persistedDistsValid[st.TripID] = false
		}
		if _, hasMeta := geomByTrip[st.TripID]; !hasMeta && st.TotalDistanceM.Valid && st.HasShape.Valid {
			meta := persistedTripMeta{
				totalDist: st.TotalDistanceM.Float64,
				hasShape:  st.HasShape.Int64 == 1,
			}
			if st.ShapeStartLat.Valid && st.ShapeStartLon.Valid {
				meta.shapeStart = &models.Location{Lat: st.ShapeStartLat.Float64, Lon: st.ShapeStartLon.Float64}
			}
			if st.ShapeEndLat.Valid && st.ShapeEndLon.Valid {
				meta.shapeEnd = &models.Location{Lat: st.ShapeEndLat.Float64, Lon: st.ShapeEndLon.Float64}
			}
			geomByTrip[st.TripID] = meta
		}
	}

	var fallbackRefs []blockTripRef
	for _, ref := range blockTrips {
		if len(stopTimesByTrip[ref.id]) == 0 {
			continue
		}
		_, hasGeom := geomByTrip[ref.id]
		if !hasGeom || !persistedDistsValid[ref.id] {
			fallbackRefs = append(fallbackRefs, ref)
		}
	}

	var shapesByTrip map[string]blockShape
	if len(fallbackRefs) > 0 {
		shapesByTrip = api.loadBlockShapes(ctx, fallbackRefs)
	}

	out := make([]blockTripData, 0, len(tripIDs))
	for _, ref := range blockTrips {
		id := ref.id
		stopTimes := stopTimesByTrip[id]
		if len(stopTimes) == 0 {
			continue
		}
		td := blockTripData{
			id:           id,
			shapeID:      ref.shapeID,
			stopTimes:    stopTimes,
			firstSeconds: utils.EffectiveStopTimeSeconds(stopTimes[0].ArrivalTime, stopTimes[0].DepartureTime),
			lastSeconds: utils.EffectiveStopTimeSeconds(
				stopTimes[len(stopTimes)-1].ArrivalTime,
				stopTimes[len(stopTimes)-1].DepartureTime,
			),
		}
		if g, hasGeom := geomByTrip[id]; hasGeom && persistedDistsValid[id] {
			td.applyPersistedGeometry(g, persistedDistsByTrip[id])
		} else {
			shape := shapesByTrip[id]
			td.shapePoints = shape.points
			td.cumDistances = shape.cumDistances
			td.totalDist = shape.totalDist
		}
		out = append(out, td)
	}
	return out
}

// blockShape is one shape's points with their cumulative distances, which are
// set only when the shape has at least two points.
type blockShape struct {
	points       []gtfs.ShapePoint
	cumDistances []float64
	totalDist    float64
}

// loadBlockShapes returns each trip's shape keyed by trip ID; a trip with no
// shape is absent. Block-mates usually run the same few shapes, so each
// distinct shape is loaded and measured once and shared between its trips.
// Callers must treat the shared slices as read-only.
//
// Shape errors are non-fatal: emitBlockStops falls back to haversine, still
// correct just less precise. Real DB errors are logged so an operator sees
// the degradation instead of silently losing shape-based precision.
// loadTripShapeWithDerivedDistances fetches a single trip's shape points
// along with persisted cumulative distances from shape_derived_distances.
func (api *RestAPI) loadTripShapeWithDerivedDistances(ctx context.Context, tripID string) ([]gtfs.ShapePoint, []float64) {
	rows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, tripID)
	if err != nil {
		warnIfRealDBError(err, "loadTripShapeWithDerivedDistances: shape lookup failed",
			slog.String("trip_id", tripID))
		return nil, nil
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return shapeDerivedRowsToPointsAndDistances(rows)
}

func (api *RestAPI) loadBlockShapes(ctx context.Context, blockTrips []blockTripRef) map[string]blockShape {
	shapeIDs := make([]string, 0, len(blockTrips))
	for _, blockTrip := range blockTrips {
		if blockTrip.shapeID != "" && !slices.Contains(shapeIDs, blockTrip.shapeID) {
			shapeIDs = append(shapeIDs, blockTrip.shapeID)
		}
	}
	if len(shapeIDs) == 0 {
		return map[string]blockShape{}
	}
	rows, err := utils.QueryInBatches(ctx, shapeIDs, api.GtfsManager.GtfsDB.Queries.GetShapePointsWithDerivedDistanceByIDs)
	if err != nil {
		warnIfRealDBError(err, "loadBlockShapes: shape lookup failed, degrading every trip to haversine fallback",
			slog.Int("trip_count", len(blockTrips)))
		return nil
	}

	type accShape struct {
		points   []gtfs.ShapePoint
		cumDist  []float64
		allValid bool
	}
	accByID := make(map[string]*accShape, len(shapeIDs))
	for _, row := range rows {
		acc := accByID[row.ShapeID]
		if acc == nil {
			acc = &accShape{allValid: true}
			accByID[row.ShapeID] = acc
		}
		acc.points = append(acc.points, gtfs.ShapePoint{Latitude: row.Lat, Longitude: row.Lon})
		if row.CumulativeDistanceM.Valid {
			acc.cumDist = append(acc.cumDist, row.CumulativeDistanceM.Float64)
		} else {
			acc.allValid = false
		}
	}

	shapesByID := make(map[string]blockShape, len(accByID))
	for shapeID, acc := range accByID {
		shape := blockShape{points: acc.points}
		if len(acc.points) >= 2 {
			if acc.allValid && len(acc.cumDist) == len(acc.points) {
				shape.cumDistances = acc.cumDist
			} else {
				shape.cumDistances = preCalculateCumulativeDistances(acc.points)
			}
			shape.totalDist = shape.cumDistances[len(shape.cumDistances)-1]
		}
		shapesByID[shapeID] = shape
	}

	shapesByTrip := make(map[string]blockShape, len(blockTrips))
	for _, blockTrip := range blockTrips {
		if shape, ok := shapesByID[blockTrip.shapeID]; ok {
			shapesByTrip[blockTrip.id] = shape
		}
	}
	return shapesByTrip
}

// fetchStopCoords fetches the unique stops in stopIDs, batching
// the lookup so an unbounded caller — the scheduled-position candidate set
// among them — cannot overflow the bind variable limit. Returns the error on
// failure; a request-path caller should propagate it rather than degrade
// silently. Block-snapshot callers that intentionally tolerate a degraded
// result discard the error explicitly at the call site.
func (api *RestAPI) fetchStopCoords(
	ctx context.Context,
	stopIDs []string,
) (map[string]gtfsdb.Stop, error) {
	seen := make(map[string]struct{}, len(stopIDs))
	ids := make([]string, 0, len(stopIDs))
	for _, stopID := range stopIDs {
		if _, ok := seen[stopID]; ok {
			continue
		}
		seen[stopID] = struct{}{}
		ids = append(ids, stopID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	stops, err := utils.QueryInBatches(ctx, ids, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		slog.Warn("fetchStopCoords: GetStopsByIDs failed",
			slog.Int("stop_count", len(ids)), slog.String("error", err.Error()))
		return nil, err
	}
	byID := make(map[string]gtfsdb.Stop, len(stops))
	for _, s := range stops {
		byID[s.ID] = s
	}
	return byID, nil
}

// stopIDsOf returns each stop time's stop ID, in order.
func stopIDsOf(stopTimes []gtfsdb.StopTime) []string {
	stopIDs := make([]string, len(stopTimes))
	for i, stopTime := range stopTimes {
		stopIDs[i] = stopTime.StopID
	}
	return stopIDs
}

// haversineStopDistances is the fallback used when a trip has no shape
// polyline (missing shape_id, GetShapePointsByTripID error, or fewer than
// two shape points). It accumulates the great-circle distance between
// consecutive stops using their static lat/lon and returns per-stop
// cumulative distances plus the trip's total length.
//
// Mirrors Java's StopTimeEntriesFactory.ensureStopTimesHaveShapeDistance
// TraveledSet:266-280, which does the same "make do without" cumulative
// haversine when shape data is unavailable. Without this fallback,
// shapeless trips collapse to a per-stop distance of zero and their
// entire length disappears from the block cursor — every later trip in
// the block is then short by the missing trip's length.
//
// Returns a zero-filled slice and length 0 only when a stop's static
// coordinates cannot be resolved (unknown stop_id in stopByID); at that
// point we can't do any better than the pre-fix behaviour.
func haversineStopDistances(stopIDs []string, stopByID map[string]gtfsdb.Stop) ([]float64, float64) {
	return geometry.HaversineStopDistances(stopIDs, stopCoordsFromDB(stopByID))
}

// stopsAreMonotonic reports whether every stop's EffectiveStopSeconds is
// non-decreasing along the slice. Cross-shift overlaps or malformed stop-time
// pairs can break the invariant, in which case binary search yields wrong
// bracketing pairs; callers must fall back to a linear scan.
func stopsAreMonotonic(stops []blockStopMetric) bool {
	for i := 1; i < len(stops); i++ {
		if stops[i].EffectiveStopSeconds < stops[i-1].EffectiveStopSeconds {
			return false
		}
	}
	return true
}

// findNextStopIndex returns the index of the first stop whose EffectiveStop
// Seconds is >= currentSeconds, or -1 when currentSeconds is past every stop.
// Uses binary search when stops are monotonic; falls back to a linear scan
// otherwise so the answer stays correct even on malformed inputs.
func findNextStopIndex(stops []blockStopMetric, currentSeconds int64, monotonic bool) int {
	if len(stops) == 0 {
		return -1
	}
	if monotonic {
		idx, _ := slices.BinarySearchFunc(stops, currentSeconds, func(s blockStopMetric, target int64) int {
			return cmp.Compare(s.EffectiveStopSeconds, target)
		})
		if idx < len(stops) {
			return idx
		}
		return -1
	}
	for i, s := range stops {
		if s.EffectiveStopSeconds >= currentSeconds {
			return i
		}
	}
	return -1
}

// dwellingAtPreviousStop reports whether currentSeconds falls between the arrival
// and departure of the stop before nextStopIndex. Java treats that as being at
// the stop (ScheduledBlockLocationServiceImpl.java:218), so it is still the next
// stop, and its distance is the vehicle's.
func dwellingAtPreviousStop(stops []blockStopMetric, nextStopIndex int, currentSeconds int64) bool {
	if nextStopIndex <= 0 {
		return false
	}
	previous := stops[nextStopIndex-1]
	return previous.ArrivalSeconds <= currentSeconds && currentSeconds <= previous.DepartureSeconds
}

// dwellingAtLastStop reports whether nextStopIndex is -1 (currentTime past all stops)
// and currentSeconds falls between the arrival and departure of the block's last stop.
func dwellingAtLastStop(stops []blockStopMetric, nextStopIndex int, currentSeconds int64) bool {
	if nextStopIndex != -1 || len(stops) == 0 {
		return false
	}
	last := stops[len(stops)-1]
	return last.ArrivalSeconds <= currentSeconds && currentSeconds <= last.DepartureSeconds
}

// interpolateBlockDistance linearly interpolates the block's distance-along-block
// at currentSeconds between the two surrounding stops. Clamped to the first /
// last stop when currentSeconds is outside the block's scheduled span.
//
// When monotonic is true, stops are sorted by EffectiveStopSeconds and we
// binary-search the bracketing pair in O(log N). Otherwise we linear-scan so
// the bracketing pair is still correct on out-of-order stop times.
func interpolateBlockDistance(stops []blockStopMetric, currentSeconds int64, monotonic bool) float64 {
	if len(stops) == 0 {
		return 0
	}
	if currentSeconds <= stops[0].EffectiveStopSeconds {
		return stops[0].DistanceAlongBlock
	}
	last := stops[len(stops)-1]
	if currentSeconds >= last.EffectiveStopSeconds {
		return last.DistanceAlongBlock
	}
	var from, to blockStopMetric
	if monotonic {
		// Find the first stop whose time is > currentSeconds; `to` is that
		// stop, `from` is the one before it. Guaranteed to be in
		// [1, len(stops)-1] because we already clamped both endpoints above.
		idx, _ := slices.BinarySearchFunc(stops, currentSeconds, func(s blockStopMetric, target int64) int {
			return cmp.Compare(s.EffectiveStopSeconds, target)
		})
		if idx == 0 {
			idx = 1
		}
		from = stops[idx-1]
		to = stops[idx]
	} else {
		// Linear-scan fallback: pick the last stop whose time is <=
		// currentSeconds as `from`, and the next stop as `to`.
		idx := 1
		for i := 1; i < len(stops); i++ {
			if stops[i].EffectiveStopSeconds > currentSeconds {
				idx = i
				break
			}
			idx = i
		}
		from = stops[idx-1]
		to = stops[idx]
	}
	// Java moves the vehicle only from the departure of one stop to the arrival
	// of the next, so during the from-stop's dwell it stays at that stop.
	fromSeconds := max(from.EffectiveStopSeconds, from.DepartureSeconds)
	span := to.EffectiveStopSeconds - fromSeconds
	if span <= 0 {
		return from.DistanceAlongBlock
	}
	ratio := float64(max(currentSeconds-fromSeconds, 0)) / float64(span)
	return from.DistanceAlongBlock + ratio*(to.DistanceAlongBlock-from.DistanceAlongBlock)
}

// positionAndOrientationAtDistance projects a distance-along-shape back to a
// lat/lon and infers the shape segment's heading at that point. The
// geometry loader skips consecutive duplicate points. Returns
// (nil, -1) when the shape is unusable.
func positionAndOrientationAtDistance(
	shapePoints []gtfs.ShapePoint,
	cumulativeDistances []float64,
	distance float64,
) (*models.Location, float64) {
	if len(shapePoints) < 2 || len(cumulativeDistances) != len(shapePoints) {
		return nil, -1
	}
	if distance <= 0 {
		return &models.Location{Lat: shapePoints[0].Latitude, Lon: shapePoints[0].Longitude},
			segmentOrientation(shapePoints[0], shapePoints[1])
	}
	last := cumulativeDistances[len(cumulativeDistances)-1]
	if distance >= last {
		end := shapePoints[len(shapePoints)-1]
		prev := shapePoints[len(shapePoints)-2]
		return &models.Location{Lat: end.Latitude, Lon: end.Longitude}, segmentOrientation(prev, end)
	}
	for i := 0; i < len(cumulativeDistances)-1; i++ {
		segStart, segEnd := cumulativeDistances[i], cumulativeDistances[i+1]
		if distance >= segStart && distance <= segEnd {
			span := segEnd - segStart
			if span == 0 {
				return &models.Location{Lat: shapePoints[i].Latitude, Lon: shapePoints[i].Longitude},
					segmentOrientation(shapePoints[i], shapePoints[i+1])
			}
			ratio := (distance - segStart) / span
			from, to := shapePoints[i], shapePoints[i+1]
			longitudeDelta := wrapLongitude(to.Longitude - from.Longitude)
			return &models.Location{
					Lat: from.Latitude + ratio*(to.Latitude-from.Latitude),
					Lon: wrapLongitude(from.Longitude + ratio*longitudeDelta),
				},
				segmentOrientation(from, to)
		}
	}
	return nil, -1
}
