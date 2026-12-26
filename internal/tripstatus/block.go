package tripstatus

// PROTOTYPE: copied from internal/restapi (scheduled_block_helper.go, trip_updates_helper.go, trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"slices"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// blocks answers: which trips does one bus run in a row, and where does the
// timetable put it at a given moment? It ignores live data.
//
// It remembers its answers for the request, since every trip in a block needs the
// same ones.
type blocks struct {
	manager   *internalgtfs.Manager
	timetable *timetable

	// snapshots is keyed by time and service date as well as trip, because a
	// snapshot's interpolation depends on both. Every trip in a snapshot's shift
	// shares its entry.
	snapshots map[snapshotCacheEntryKey]*scheduledBlockSnapshot
	// activeTripSequences memoizes a block-trip sequence lookup, which trips on
	// one block all make for the same active trip.
	activeTripSequences map[activeTripSequenceKey]int
	// shiftTripIDs memoizes blockShiftTripIDsSortedByStartTime, which the vehicle
	// lookup, the cancellation check and the deviation each make.
	shiftTripIDs map[blockShiftKey][]string
}

func newBlocks(manager *internalgtfs.Manager, timetable *timetable) *blocks {
	return &blocks{
		manager:             manager,
		timetable:           timetable,
		snapshots:           make(map[snapshotCacheEntryKey]*scheduledBlockSnapshot),
		activeTripSequences: make(map[activeTripSequenceKey]int),
		shiftTripIDs:        make(map[blockShiftKey][]string),
	}
}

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
	ActiveTripID                string
	ActiveTripShape             *shapematch.Shape
	ActiveTripScheduledDistance float64 // within-active-trip distance at currentTime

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
	id           string
	stopTimes    []gtfsdb.GetBlockStopTimesForTripIDsRow
	shape        *shapematch.Shape // nil if the trip has none
	firstSeconds int64
	lastSeconds  int64
}

// stopIDs returns the trip's stop IDs in stop_sequence order.
func (t blockTripData) stopIDs() []string {
	stopIDs := make([]string, len(t.stopTimes))
	for i, stopTime := range t.stopTimes {
		stopIDs[i] = stopTime.StopID
	}
	return stopIDs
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

func makeSnapshotCacheKey(tripID string, currentTime, serviceDate time.Time) snapshotCacheEntryKey {
	return snapshotCacheEntryKey{
		tripID:          tripID,
		currentTimeUnix: currentTime.UnixNano(),
		serviceDateUnix: serviceDate.UnixNano(),
	}
}

// computeScheduledBlockSnapshot builds a snapshot for the block that contains
// targetTripID. Trips with no block are treated as a one-trip block. Returns
// nil when no stop times can be loaded.
//
// Cost per uncached call is a handful of batched DB round-trips rather than
// one per block trip: blockTripIDsForServiceDate, loadBlockTripData (stop
// times plus each distinct shape, see loadBlockShapes), and emitBlockStops →
// GetStopsByIDs (batched across every block-trip).
// Block-mates of a snapshot already built for the same time and service date
// share it, at no cost.
func (bs *blocks) computeScheduledBlockSnapshot(
	ctx context.Context,
	targetTripID string,
	currentTime time.Time,
	serviceDate time.Time,
) *scheduledBlockSnapshot {
	if hit, ok := bs.snapshots[makeSnapshotCacheKey(targetTripID, currentTime, serviceDate)]; ok {
		return hit
	}

	trips := bs.loadShiftTrips(ctx, targetTripID, serviceDate)
	if len(trips) == 0 {
		return nil
	}

	stops, tripOffsets := bs.emitBlockStops(ctx, trips)
	if len(stops) == 0 {
		return nil
	}
	accumulateBlockSlack(stops, trips, tripOffsets)

	snap := buildSnapshotFromStops(stops, trips, currentTime, serviceDate)
	assignActiveTrip(snap, trips, tripOffsets)
	for _, trip := range trips {
		bs.snapshots[makeSnapshotCacheKey(trip.id, currentTime, serviceDate)] = snap
	}
	return snap
}

// loadShiftTrips resolves targetTripID's block, loads every trip's stop
// times / shape / bounds, sorts by first-stop time, and narrows to the
// shift (contiguous run of non-overlapping trips) that contains
// targetTripID. Returns nil when any stage produces no usable trips —
// mirrors Java's per-shift BlockConfigurationEntry split for feeds that
// reuse one block_id across every bus in a day.
func (bs *blocks) loadShiftTrips(ctx context.Context, targetTripID string, serviceDate time.Time) []blockTripData {
	blockTrips := bs.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	if len(blockTrips) == 0 {
		return nil
	}
	trips := bs.loadBlockTripData(ctx, blockTrips)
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
	if position, orientation := s.ActiveTripShape.PositionAt(s.ActiveTripScheduledDistance); position != nil {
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
	position, orientation := shapematch.Between(*previous.Location, *next.Location, ratio)
	return &position, orientation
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
func assignActiveTrip(snap *scheduledBlockSnapshot, trips []blockTripData, tripOffsets []float64) {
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
	snap.ActiveTripShape = active.shape
	snap.ActiveTripScheduledDistance = math.Max(0, snap.DistanceAlongBlock-tripOffsets[activeIdx])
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
func (bs *blocks) emitBlockStops(ctx context.Context, trips []blockTripData) ([]blockStopMetric, []float64) {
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
	stopByID, _ := bs.timetable.fetchStopCoords(ctx, unionStopIDs)

	projections := newBlockProjectionCache(stopByID)
	var cumulativeBlockDist float64
	var blockSeq int
	for i, t := range trips {
		tripOffsets[i] = cumulativeBlockDist
		var tripStopDistances []float64
		var tripLength float64
		if t.shape.IsLine() {
			tripStopDistances = projections.distances(t, stopIDsByTrip[i])
			tripLength = t.shape.Length()
		} else {
			// Shapeless trip (missing shape_id, unresolvable shape, or shape
			// has <2 points). Java's StopTimeEntriesFactory.ensureStopTimes
			// HaveShapeDistanceTraveledSet:266-280 falls back to cumulative
			// haversine between consecutive stops; we do the same so the
			// trip contributes a real length to the block cursor and every
			// stop gets a distinct DistanceAlongBlock. Without this the
			// trip collapses to zero and every later trip in the block is
			// short by this trip's length.
			tripStopDistances, tripLength = shapematch.StraightStopDistances(stopIDsByTrip[i], stopByID)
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
	byShape  map[*shapematch.Shape][]blockProjection
}

type blockProjection struct {
	stopIDs   []string
	distances []float64
}

func newBlockProjectionCache(stopByID map[string]gtfsdb.Stop) *blockProjectionCache {
	return &blockProjectionCache{stopByID: stopByID, byShape: make(map[*shapematch.Shape][]blockProjection)}
}

// distances returns each stop's distance along the trip's shape, projecting
// only the first trip with this shape and stop pattern. Trips on one shape share
// one Shape: see loadBlockShapes.
func (cache *blockProjectionCache) distances(trip blockTripData, stopIDs []string) []float64 {
	for _, projection := range cache.byShape[trip.shape] {
		if slices.Equal(projection.stopIDs, stopIDs) {
			return projection.distances
		}
	}
	distances := trip.shape.StopDistances(stopIDs, cache.stopByID)
	cache.byShape[trip.shape] = append(cache.byShape[trip.shape], blockProjection{stopIDs: stopIDs, distances: distances})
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
				trips[i-1].shape.GapTo(trip.shape) +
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
// block and are active on serviceDate. Falls back to [targetTripID] when the
// trip has no block or block lookup fails.
func (bs *blocks) blockTripIDsForServiceDate(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) []string {
	blockTrips := bs.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	ids := make([]string, len(blockTrips))
	for i, blockTrip := range blockTrips {
		ids[i] = blockTrip.id
	}
	return ids
}

// blockTripsForServiceDate is blockTripIDsForServiceDate with each trip's
// shape ID, read from the same rows, so loading the block's shapes needs no
// further trip lookup.
func (bs *blocks) blockTripsForServiceDate(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) []blockTripRef {
	// Distinguish "this trip legitimately has no block" (sql.ErrNoRows + invalid
	// nullable) from "DB blip" so that infrastructure problems don't silently
	// degrade the snapshot to single-trip mode. The single-trip fallback IS
	// the right behaviour for the not-found cases — it just shouldn't be
	// reached on real DB errors without a warning.
	q := bs.manager.GtfsDB.Queries.Memo(ctx)

	trip, err := q.GetTrip(ctx, targetTripID)
	if err != nil {
		logging.WarnIfRealDBError(err, "blockTripIDsForServiceDate: GetTrip failed, degrading to single-trip mode",
			slog.String("trip_id", targetTripID))
		return []blockTripRef{{id: targetTripID}}
	}
	fallback := []blockTripRef{{id: targetTripID, shapeID: nulls.StringOrEmpty(trip.ShapeID)}}
	blockIDStr := nulls.StringOrEmpty(trip.BlockID)
	if blockIDStr == "" {
		return fallback
	}
	blockTrips, err := q.GetTripsByBlockID(ctx, trip.BlockID)
	if err != nil {
		logging.WarnIfRealDBError(err, "blockTripIDsForServiceDate: GetTripsByBlockID failed, degrading to single-trip mode",
			slog.String("trip_id", targetTripID), slog.String("block_id", blockIDStr))
		return fallback
	}
	if len(blockTrips) == 0 {
		return fallback
	}
	activeServiceIDs, err := q.GetActiveServiceIDsForDate(ctx, serviceDate.Format("20060102"))
	if err != nil {
		logging.WarnIfRealDBError(err, "blockTripIDsForServiceDate: GetActiveServiceIDsForDate failed, degrading to single-trip mode",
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
// leave shape nil; emitBlockStops falls back to straight
// lines between stops (shapematch.StraightStopDistances) so shapeless trips still contribute
// a real length to the block cursor. Trip is still appended so
// block_sequence stays consistent.
func (bs *blocks) loadBlockTripData(ctx context.Context, blockTrips []blockTripRef) []blockTripData {
	if len(blockTrips) == 0 {
		return nil
	}
	q := bs.manager.GtfsDB.Queries
	tripIDs := make([]string, len(blockTrips))
	for i, blockTrip := range blockTrips {
		tripIDs[i] = blockTrip.id
	}

	stopTimeRows, err := q.GetBlockStopTimesForTripIDs(ctx, tripIDs)
	if err != nil {
		return nil
	}
	stopTimesByTrip := make(map[string][]gtfsdb.GetBlockStopTimesForTripIDsRow, len(tripIDs))
	for _, st := range stopTimeRows {
		stopTimesByTrip[st.TripID] = append(stopTimesByTrip[st.TripID], st)
	}

	shapesByTrip := bs.loadBlockShapes(ctx, blockTrips)

	out := make([]blockTripData, 0, len(tripIDs))
	for _, id := range tripIDs {
		stopTimes := stopTimesByTrip[id]
		if len(stopTimes) == 0 {
			continue
		}
		out = append(out, blockTripData{
			id:           id,
			stopTimes:    stopTimes,
			shape:        shapesByTrip[id],
			firstSeconds: utils.EffectiveStopTimeSeconds(stopTimes[0].ArrivalTime, stopTimes[0].DepartureTime),
			lastSeconds: utils.EffectiveStopTimeSeconds(
				stopTimes[len(stopTimes)-1].ArrivalTime,
				stopTimes[len(stopTimes)-1].DepartureTime,
			),
		})
	}
	return out
}

// loadBlockShapes returns each trip's shape keyed by trip ID; a trip with no
// shape is absent. Block-mates usually run the same few shapes, so each
// distinct shape is loaded and measured once and shared between its trips.
//
// Shape errors are non-fatal: emitBlockStops falls back to haversine, still
// correct just less precise. Real DB errors are logged so an operator sees
// the degradation instead of silently losing shape-based precision.
func (bs *blocks) loadBlockShapes(ctx context.Context, blockTrips []blockTripRef) map[string]*shapematch.Shape {
	shapeIDs := make([]string, 0, len(blockTrips))
	for _, blockTrip := range blockTrips {
		if blockTrip.shapeID != "" && !slices.Contains(shapeIDs, blockTrip.shapeID) {
			shapeIDs = append(shapeIDs, blockTrip.shapeID)
		}
	}
	pointsByShapeID, err := bs.timetable.shapePointsByShapeIDs(ctx, shapeIDs)
	if err != nil {
		logging.WarnIfRealDBError(err, "loadBlockShapes: shape lookup failed, degrading every trip to haversine fallback",
			slog.Int("trip_count", len(blockTrips)))
		return nil
	}

	shapesByID := make(map[string]*shapematch.Shape, len(pointsByShapeID))
	for shapeID, points := range pointsByShapeID {
		shapesByID[shapeID] = shapematch.New(points)
	}

	shapesByTrip := make(map[string]*shapematch.Shape, len(blockTrips))
	for _, blockTrip := range blockTrips {
		if shape, ok := shapesByID[blockTrip.shapeID]; ok {
			shapesByTrip[blockTrip.id] = shape
		}
	}
	return shapesByTrip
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

// blockTripIDsSortedByStartTime returns the block's trip IDs sorted by each
// trip's earliest scheduled arrival time — the order Java iterates them in
// applyTripUpdatesToRecord. Uses the cached trips.min_arrival_time column
// (populated at import time — see gtfsdb/schema.sql:294) via a single
// batched query, so this is one DB round-trip regardless of block size
// instead of N GetStopTimesForTrip calls. Falls back to input order on
// DB error or when any trip is missing a cached start time.
func (bs *blocks) blockTripIDsSortedByStartTime(ctx context.Context, tripIDs []string) []string {
	if len(tripIDs) <= 1 {
		return tripIDs
	}
	rows, err := bs.manager.GtfsDB.Queries.GetTripTimeBoundsByIDs(ctx, tripIDs)
	if err != nil {
		// A real DB error on a partial sort would silently scramble
		// block-trip order — pickTripLevelDeviation depends on that order
		// ("last delay wins"). Warn and bail to input order.
		logging.WarnIfRealDBError(err, "blockTripIDsSortedByStartTime: GetTripTimeBoundsByIDs failed, returning input order",
			slog.Int("trip_count", len(tripIDs)))
		return tripIDs
	}
	startByID := make(map[string]int64, len(rows))
	for _, r := range rows {
		if !r.MinArrivalTime.Valid {
			continue
		}
		startByID[r.ID] = r.MinArrivalTime.Int64
	}
	// Any trip missing a cached min_arrival_time -- a partial sort would
	// order the others but leave the missing IDs at their default 0 key,
	// silently promoting them to "earliest" and scrambling the deviation
	// picker's "last delay wins" contract. Per-ID membership check
	// (instead of len(startByID) < len(tripIDs)) makes intent explicit and
	// is robust to any future map-population change.
	for _, id := range tripIDs {
		if _, ok := startByID[id]; !ok {
			return tripIDs
		}
	}
	out := make([]string, len(tripIDs))
	copy(out, tripIDs)
	slices.SortFunc(out, func(a, b string) int { return cmp.Compare(startByID[a], startByID[b]) })
	return out
}

// blockShiftTripIDsSortedByStartTime resolves targetTripID's block trips for
// serviceDate, applies the same keepShiftContainingTrip split that
// computeScheduledBlockSnapshot uses, and returns the shift's trip IDs in
// start-time order. Callers that pass the raw block-trip list to
// GetScheduleDeviationForBlock end up with an evening-bus delay landing on
// a morning arrival when a feed reuses one block_id across an entire day.
// The shift filter matches the snapshot's own filtering so the deviation
// picker sees the same trips the block snapshot does.
//
// Uses the cached trips.min_arrival_time / max_departure_time columns via a
// single batched query — no per-trip stop_times fetch.
//
// The result is memoized per trip and service date.
func (bs *blocks) blockShiftTripIDsSortedByStartTime(ctx context.Context, targetTripID string, serviceDate time.Time) []string {
	serviceDateUnix := serviceDate.UnixNano()
	key := blockShiftKey{tripID: targetTripID, serviceDateUnix: serviceDateUnix}
	tripIDs, cached := bs.shiftTripIDs[key]
	if !cached {
		var resolved bool
		tripIDs, resolved = bs.loadBlockShiftTripIDs(ctx, targetTripID, serviceDate)
		bs.shiftTripIDs[key] = tripIDs
		if resolved {
			bs.shareShift(tripIDs, serviceDate)
		}
	}
	return slices.Clone(tripIDs)
}

// shareShift records tripIDs as the shift of every trip in it, so that a sibling
// doesn't look it up again.
func (bs *blocks) shareShift(tripIDs []string, serviceDate time.Time) {
	for _, id := range tripIDs {
		bs.shiftTripIDs[blockShiftKey{tripID: id, serviceDateUnix: serviceDate.UnixNano()}] = tripIDs
	}
}

func (bs *blocks) loadBlockShiftTripIDs(ctx context.Context, targetTripID string, serviceDate time.Time) ([]string, bool) {
	rawTripIDs := bs.blockTripIDsForServiceDate(ctx, targetTripID, serviceDate)
	if len(rawTripIDs) <= 1 {
		return rawTripIDs, true
	}
	rows, err := bs.manager.GtfsDB.Queries.GetTripTimeBoundsByIDs(ctx, rawTripIDs)
	if err != nil {
		logging.WarnIfRealDBError(err, "blockShiftTripIDsSortedByStartTime: GetTripTimeBoundsByIDs failed, falling back to unfiltered sort",
			slog.Int("trip_count", len(rawTripIDs)))
		return bs.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
	}
	// Build minimal blockTripData rows — keepShiftContainingTrip needs only
	// id, firstSeconds, lastSeconds. Any trip missing a cached bound is
	// skipped from the shift resolution but retained in the output so the
	// deviation picker still considers it (matches
	// blockTripIDsSortedByStartTime's degraded-mode behaviour).
	minimal := make([]blockTripData, 0, len(rows))
	for _, r := range rows {
		if !r.MinArrivalTime.Valid || !r.MaxDepartureTime.Valid {
			continue
		}
		minimal = append(minimal, blockTripData{
			id:           r.ID,
			firstSeconds: r.MinArrivalTime.Int64 / int64(time.Second),
			lastSeconds:  r.MaxDepartureTime.Int64 / int64(time.Second),
		})
	}
	// Missing a bound anywhere → the shift split would exclude those trips
	// silently. Per-ID membership check (instead of len(minimal) <
	// len(rawTripIDs)) makes intent explicit and stays correct if
	// GetTripTimeBoundsByIDs ever returns extra or duplicate rows.
	presentIDs := make(map[string]struct{}, len(minimal))
	for _, m := range minimal {
		presentIDs[m.id] = struct{}{}
	}
	for _, id := range rawTripIDs {
		if _, ok := presentIDs[id]; !ok {
			return bs.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
		}
	}
	slices.SortFunc(minimal, func(a, b blockTripData) int {
		return cmp.Compare(a.firstSeconds, b.firstSeconds)
	})
	shift := keepShiftContainingTrip(minimal, targetTripID)
	if len(shift) == 0 {
		// Target isn't in the block-trip list (shouldn't happen — target's
		// own trip drives the lookup — but keepShiftContainingTrip returns
		// nil rather than panic if it slips). Preserve current behaviour.
		return bs.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
	}
	out := make([]string, len(shift))
	for i, t := range shift {
		out[i] = t.id
	}
	return out, true
}

// calculateBlockTripSequence calculates the index of a trip within its block's ordered trip sequence
// for trips that are active on the given service date.
// Returns 0 when the sequence is unavailable, for callers that treat 0 as "no data".
func (bs *blocks) calculateBlockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	seq, ok := bs.blockTripSequence(ctx, tripID, serviceDate)
	if !ok {
		return 0
	}
	return seq
}

// activeTripBlockSequence is calculateBlockTripSequence, memoized for the
// request.
func (bs *blocks) activeTripBlockSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	key := activeTripSequenceKey{tripID: tripID, serviceDateUnix: serviceDate.UnixNano()}
	if sequence, ok := bs.activeTripSequences[key]; ok {
		return sequence
	}
	sequence := bs.calculateBlockTripSequence(ctx, tripID, serviceDate)
	bs.activeTripSequences[key] = sequence
	return sequence
}

// blockTripSequence returns the zero-based index of a trip within its block's
// ordered sequence for the given service date, and whether it was resolved.
// Uses GetBlockTripSequence with ROW_NUMBER() window function instead of fetching all trips and looping.
func (bs *blocks) blockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) (int, bool) {
	trip, err := bs.manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("blockTripSequence: failed to get trip",
				slog.String("trip_id", tripID),
				slog.String("error", err.Error()))
		}
		return 0, false
	}

	if !trip.BlockID.Valid {
		return 0, false
	}

	// Map local-midnight/Start instants back to the intended service date on
	// DST spring-forward days that skip 00:00 (where Go resolves midnight to 23:00
	// of the previous calendar day).
	formattedDate := servicedate.FromInstant(serviceDate, serviceDate.Location()).String()
	activeServiceIDs, err := bs.manager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, formattedDate)
	if err != nil {
		slog.Warn("blockTripSequence: failed to get active service IDs",
			slog.String("trip_id", tripID),
			slog.String("date", formattedDate),
			slog.String("error", err.Error()))
		return 0, false
	}
	if len(activeServiceIDs) == 0 {
		return 0, false
	}

	// Use optimized query with ROW_NUMBER() window function
	seq, err := bs.manager.GtfsDB.Queries.Memo(ctx).GetBlockTripSequence(ctx, gtfsdb.GetBlockTripSequenceParams{
		TripID:     tripID,
		BlockID:    trip.BlockID,
		ServiceIds: activeServiceIDs,
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("blockTripSequence: failed to get block trip sequence",
				slog.String("trip_id", tripID),
				slog.String("block_id", nulls.StringOrEmpty(trip.BlockID)),
				slog.String("error", err.Error()))
		}
		return 0, false
	}

	return int(seq), true
}
