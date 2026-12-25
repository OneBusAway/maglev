package tripstatus

// PROTOTYPE: copied from internal/restapi (trip_updates_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/utils"
)

// stopDelayInfo represents the arrival and departure delays (in seconds,
// positive = late) reported by a GTFS-RT TripUpdate for a single stop-time.
// A value of 0 means the schedule is being met exactly; nothing here
// distinguishes "no update" from "on-time" — callers gate on presence of the
// enclosing map entry.
type stopDelayInfo struct {
	ArrivalDelay   int64
	DepartureDelay int64
}

// recordDeviation resolves a deviation from one record's already scoped, fresh updates.
func (ts *Trips) recordDeviation(ctx context.Context, tripUpdates []tripUpdateForTrip, serviceDate, currentTime time.Time) (deviation int, ok, discarded bool) {
	if len(tripUpdates) == 0 {
		return 0, false, false
	}
	// Java sets no deviation when the block's last update is canceled
	// (GtfsRealtimeTripLibrary.java:953, :1104).
	lastUpdate := tripUpdates[len(tripUpdates)-1].tu
	if lastUpdate.ID.ScheduleRelationship == gtfsrt.TripDescriptor_CANCELED {
		return 0, false, false
	}
	dev, ok, discard := pickTripLevelDeviation(tripUpdates)
	if discard {
		// Java's blockNotActive guard fired: the entire VehicleLocationRecord
		// would be discarded. We must NOT fall through to STU/per-stop paths —
		// that would silently recover RT data Java treats as poisoned.
		return 0, false, true
	}
	if ok {
		return dev, true, false
	}
	if dev, ok := ts.pickClosestSTUDeviation(ctx, tripUpdates, serviceDate, ts.deviationPickTime(tripUpdates, currentTime)); ok {
		if exceedsBlockNotActiveThreshold(dev) {
			return 0, false, true
		}
		return dev, true, false
	}
	if dev, ok := pickFirstAvailableSTUDelay(tripUpdates); ok {
		if exceedsBlockNotActiveThreshold(dev) {
			return 0, false, true
		}
		return dev, true, false
	}
	// Java builds a record from any trip update, with a zero deviation when it
	// has no times (GtfsRealtimeTripLibrary.java:1104-1105). Live Tampa reports
	// these, whose stops are all SKIPPED, as predicted and on schedule.
	return 0, true, false
}

// deviationPickTime is the moment a block's deviation is chosen for. Java keeps
// a record until its timestamp advances, and chooses at the feed's time when it
// processes the new one (GtfsRealtimeSource.java:645, :742), so the choice stays
// put between updates. An update with no timestamp falls back to the request's time.
func (ts *Trips) deviationPickTime(tripUpdates []tripUpdateForTrip, currentTime time.Time) time.Time {
	for i := len(tripUpdates) - 1; i >= 0; i-- {
		if tripUpdates[i].tu.Timestamp == nil {
			continue
		}
		if seenAt, ok := ts.manager.TripUpdateFirstSeen(tripUpdates[i].tripID); ok {
			return seenAt
		}
		return *tripUpdates[i].tu.Timestamp
	}
	return currentTime
}

// blockRecordTime is the time of the vehicle record Java builds from a block's
// trip updates: the last timestamp in block order
// (GtfsRealtimeTripLibrary.java:948-950).
func blockRecordTime(tripUpdates []tripUpdateForTrip) (time.Time, bool) {
	var recordTime time.Time
	found := false
	for _, t := range tripUpdates {
		if t.tu.Timestamp != nil {
			recordTime, found = *t.tu.Timestamp, true
		}
	}
	return recordTime, found
}

// blockNotActiveThresholdSeconds mirrors Java's blockNotActive filter
// (GtfsRealtimeSource.java:811-821): a schedule deviation whose absolute
// value exceeds 1h causes the entire VehicleLocationRecord to be discarded.
// Every consumer that derives a schedule deviation or a prediction offset
// from a TripUpdate must gate on this same threshold — otherwise the two
// halves of a response (tripStatus.scheduleDeviation from BuildTripStatus
// and predictedArrivalTime from getPredictedTimes) diverge and contradict
// each other when a real-time feed reports an outlier delay.
const blockNotActiveThresholdSeconds = 60 * 60

func exceedsBlockNotActiveThreshold(deviationSeconds int) bool {
	return deviationSeconds > blockNotActiveThresholdSeconds ||
		deviationSeconds < -blockNotActiveThresholdSeconds
}

// tripUpdateMaxAge mirrors Java's _predictionCacheMaxOffset
// (BlockLocationServiceImpl.java:88): a vehicle record is used only within this
// long of its timestamp.
const tripUpdateMaxAge = 5 * time.Minute

// tripUpdateExpired reports whether Java would have stopped using a trip update.
// Java checks the record against the current time, not a request's target time,
// and a record's time comes from its trip update when that has a timestamp
// (GtfsRealtimeTripLibrary.java:1106-1108), so a newer position does not refresh
// it. Ingestion fills in a missing timestamp from the feed's time.
func (ts *Trips) tripUpdateExpired(tripUpdate gtfs.Trip) bool {
	return tripUpdate.Timestamp != nil && ts.recordTimeExpired(*tripUpdate.Timestamp)
}

func (ts *Trips) recordTimeExpired(recordTime time.Time) bool {
	age := ts.clock.Now().Sub(recordTime)
	return age < -tripUpdateMaxAge || age > tripUpdateMaxAge
}

// tripUpdateVehicleHasPosition reports whether a trip update's named or assigned
// vehicle reports positions, so it is found as a position vehicle instead. Vehicle IDs
// are only unique within an agency, so a position vehicle attributed to another
// agency than tripID's is a different vehicle.
func (ts *Trips) tripUpdateVehicleHasPosition(ctx context.Context, tripUpdate gtfs.Trip, tripID string, serviceDate time.Time) bool {
	if !namesVehicle(tripUpdate) {
		return ts.preferredPositionVehicle(ctx, tripID, serviceDate) != nil
	}
	tripAgencyID, known := ts.tripAgencyID(ctx, tripID)
	if !known {
		return false
	}
	vehicle, err := ts.manager.GetVehicleByID(tripAgencyID, tripUpdate.Vehicle.ID.ID)
	return err == nil && vehicle != nil && !isTripUpdateVehicle(vehicle)
}

type tripUpdateForTrip struct {
	tripID string
	tu     gtfs.Trip
}

// blockTripUpdates flattens every TripUpdate matching any tripID into a slice in
// the order they appear, preserving block-trip-start order when the caller passes
// a sorted slice.
func (ts *Trips) blockTripUpdates(tripIDs []string) []tripUpdateForTrip {
	var out []tripUpdateForTrip
	for _, id := range tripIDs {
		for _, tu := range ts.manager.GetTripUpdatesForTrip(id) {
			out = append(out, tripUpdateForTrip{tripID: id, tu: tu})
		}
	}
	return out
}

// deviationRecordKey separates records that share a block, including the own-trip
// anonymous updates a named vehicle can consume.
type deviationRecordKey struct {
	agencyID  string
	vehicleID string
	tripID    string
}

func uniqueTripIDs(tripUpdates []tripUpdateForTrip) []string {
	tripIDs := make([]string, 0, len(tripUpdates))
	seen := make(map[string]struct{}, len(tripUpdates))
	for _, t := range tripUpdates {
		if _, ok := seen[t.tripID]; ok {
			continue
		}
		seen[t.tripID] = struct{}{}
		tripIDs = append(tripIDs, t.tripID)
	}
	return tripIDs
}

// scheduleEntryForSTU resolves the scheduled arrival and departure, in
// seconds since the service date, of the stop time a StopTimeUpdate targets.
// It returns zeroes when the update matches no scheduled stop time.
func scheduleEntryForSTU(schedMap map[string][]schedEntry, stu gtfs.StopTimeUpdate, serviceDate, currentTime time.Time) (schedArr, schedDep int64) {
	switch {
	case stu.StopID != nil:
		refTime := stuReferenceTime(stu, serviceDate, currentTime)
		return matchScheduleEntry(schedMap[*stu.StopID], stu.StopSequence, refTime)
	case stu.StopSequence != nil:
		// stop_id is optional in GTFS-RT when stop_sequence is given.
		// schedMap is keyed by stop_id, so such an update has no key to
		// look under and would otherwise contribute a zero scheduled time.
		return matchScheduleEntryBySequence(schedMap, *stu.StopSequence)
	}
	return 0, 0
}

// pickTripLevelDeviation implements Java's unconditional overwrite: LAST
// trip-level delay across the block wins. Return values:
//
//   - (deviation, true,  false): valid trip-level delay, use it.
//   - (0,         false, true):  Java's blockNotActive guard fired
//     (|delay| > 1h). Caller must DISCARD — do not fall through to STU/per-stop
//     paths, since Java drops the entire VehicleLocationRecord in this case.
//   - (0,         false, false): no trip-level delay was seen; caller may try
//     other strategies (closest-in-time STU, reverse-walk fallback).
func pickTripLevelDeviation(tripUpdates []tripUpdateForTrip) (int, bool, bool) {
	var (
		deviation int
		found     bool
	)
	for _, t := range tripUpdates {
		if t.tu.Delay != nil {
			deviation = int(t.tu.Delay.Seconds())
			found = true
		}
	}
	if !found {
		return 0, false, false
	}
	if exceedsBlockNotActiveThreshold(deviation) {
		return 0, false, true
	}
	return deviation, true, false
}

// schedEntry captures one stop time for a stop_id; loop/lasso trips need
// multiple entries per stop_id. position is the stop's zero-based index in its
// trip, which seq (the GTFS stop_sequence) need not equal.
type schedEntry struct{ seq, position, arr, dep int64 }

// loadScheduledForTrips batch-loads every trip's scheduled stop-time entries
// (keyed by stop_id, with multiple entries per stop_id for loop trips) via
// one GetStopTimesForTripIDs call instead of one GetStopTimesForTrip per
// trip in a lazy loader loop. Missing trips get an empty map so callers
// don't need to nil-check.
func (ts *Trips) loadScheduledForTrips(ctx context.Context, tripIDs []string) map[string]map[string][]schedEntry {
	out := make(map[string]map[string][]schedEntry, len(tripIDs))
	for _, id := range tripIDs {
		out[id] = map[string][]schedEntry{}
	}
	if len(tripIDs) == 0 {
		return out
	}
	stopTimes, err := ts.manager.GtfsDB.Queries.GetStopTimesForTripIDs(ctx, tripIDs)
	if err != nil {
		return out
	}
	positionInTrip := make(map[string]int64, len(tripIDs))
	for _, st := range stopTimes {
		m := out[st.TripID]
		m[st.StopID] = append(m[st.StopID], schedEntry{
			seq:      st.StopSequence,
			position: positionInTrip[st.TripID],
			arr:      st.ArrivalTime / int64(time.Second),
			dep:      st.DepartureTime / int64(time.Second),
		})
		positionInTrip[st.TripID]++
	}
	return out
}

// matchScheduleEntryBySequence resolves the scheduled arrival and departure for
// a StopTimeUpdate that carries a stop_sequence but no stop_id. The caller's
// map is keyed by stop_id, so the sequence has to be found by scanning. Stop
// sequences are unique within a trip, so at most one entry can match and the
// map's iteration order does not affect the result. Returns zeroes when the
// sequence is not in the static schedule, which the caller treats as no data.
func matchScheduleEntryBySequence(entries map[string][]schedEntry, stuSeq uint32) (schedArr, schedDep int64) {
	for _, stopEntries := range entries {
		for _, e := range stopEntries {
			if e.seq == int64(stuSeq) {
				return e.arr, e.dep
			}
		}
	}
	return 0, 0
}

// matchScheduleEntry resolves the right scheduled (arr, dep) for an STU
// against a stop_id's entries. Mirrors Java's getBlockStopTimeForStopTimeUpdate
// (GtfsRealtimeTripLibrary.java:1125-1188):
//
//  1. If the STU has stop_sequence, prefer the entry with that sequence.
//  2. Otherwise (loop trips, STU without sequence), pick the occurrence whose
//     scheduled arr/dep is closest to stuRefSeconds — Java does
//     Min<>(|stopTime.arrivalTime − time|, |stopTime.departureTime − time|).
//  3. stuRefSeconds<=0 falls back to the first occurrence.
func matchScheduleEntry(entries []schedEntry, stuSeq *uint32, stuRefSeconds int64) (schedArr, schedDep int64) {
	if len(entries) == 0 {
		return 0, 0
	}
	if stuSeq != nil {
		for _, e := range entries {
			if e.seq == int64(*stuSeq) {
				return e.arr, e.dep
			}
		}
	}
	if len(entries) == 1 || stuRefSeconds <= 0 {
		return entries[0].arr, entries[0].dep
	}
	picked := entries[0]
	bestDelta := minAbs(picked.arr-stuRefSeconds, picked.dep-stuRefSeconds)
	for _, e := range entries[1:] {
		d := minAbs(e.arr-stuRefSeconds, e.dep-stuRefSeconds)
		if d < bestDelta {
			bestDelta = d
			picked = e
		}
	}
	return picked.arr, picked.dep
}

// stuReferenceTime returns the STU's approximate target time in seconds
// since service-date midnight, used to disambiguate loop-trip stop_id
// matches when no stop_sequence is provided. Mirrors Java's
// getTimeForStopTimeUpdate (GtfsRealtimeTripLibrary.java:1197-1224).
//
// All arms use utils.CalculateSecondsSinceServiceDate so wall-clock semantics
// (not raw Unix-epoch subtraction) drive the result, keeping post-midnight
// stop times and cross-DST spans consistent.
func stuReferenceTime(stu gtfs.StopTimeUpdate, serviceDate, currentTime time.Time) int64 {
	if stu.Arrival != nil {
		if stu.Arrival.Time != nil {
			return utils.CalculateSecondsSinceServiceDate(*stu.Arrival.Time, serviceDate)
		}
		if stu.Arrival.Delay != nil {
			return utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate) - int64(stu.Arrival.Delay.Seconds())
		}
	}
	if stu.Departure != nil {
		if stu.Departure.Time != nil {
			return utils.CalculateSecondsSinceServiceDate(*stu.Departure.Time, serviceDate)
		}
		if stu.Departure.Delay != nil {
			return utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate) - int64(stu.Departure.Delay.Seconds())
		}
	}
	return -1
}

func minAbs(a, b int64) int64 {
	a, b = absInt64(a), absInt64(b)
	if a < b {
		return a
	}
	return b
}

// stuPredictedFromEvent computes the predicted seconds-since-midnight for a
// single GTFS-RT StopTimeEvent (arrival or departure -- they share the same
// struct shape). Returns 0 when nothing useful is set. Uses utils.CalculateSeconds
// SinceServiceDate for the Time path so wall-clock semantics stay correct
// across DST transitions and post-midnight stop times.
func stuPredictedFromEvent(event *gtfs.StopTimeEvent, sched int64, serviceDate time.Time) int64 {
	if event == nil || sched <= 0 {
		return 0
	}
	switch {
	case event.Time != nil:
		return utils.CalculateSecondsSinceServiceDate(*event.Time, serviceDate)
	case event.Delay != nil:
		return sched + int64(event.Delay.Seconds())
	}
	return 0
}

// pickClosestSTUDeviation implements Java's updateBestScheduleDeviation:
// across every STU in every block trip's TripUpdate, pick the one whose
// predicted stop-time is closest to currentTime, or the first still in the
// future once the incumbent is past: see shouldReplace.
func (ts *Trips) pickClosestSTUDeviation(ctx context.Context, tripUpdates []tripUpdateForTrip, serviceDate, currentTime time.Time) (int, bool) {
	scheduled := ts.loadScheduledForTrips(ctx, uniqueTripIDs(tripUpdates))
	picker := newSTUDeviationPicker(utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate))

	for _, t := range tripUpdates {
		for _, stu := range t.tu.StopTimeUpdates {
			schedArr, schedDep := scheduleEntryForSTU(scheduled[t.tripID], stu, serviceDate, currentTime)
			picker.consider(schedArr, stuPredictedFromEvent(stu.Arrival, schedArr, serviceDate))
			picker.consider(schedDep, stuPredictedFromEvent(stu.Departure, schedDep, serviceDate))
		}
	}
	if !picker.found {
		return 0, false
	}
	return picker.bestDeviation, true
}

type stuDeviationPicker struct {
	currentSeconds int64
	bestDelta      int64
	bestDeviation  int
	bestIsInPast   bool
	found          bool
}

func newSTUDeviationPicker(currentSeconds int64) stuDeviationPicker {
	return stuDeviationPicker{
		currentSeconds: currentSeconds,
		bestDelta:      int64(math.MaxInt64),
		bestIsInPast:   true,
	}
}

func (p *stuDeviationPicker) consider(scheduledSec, predictedSec int64) {
	if scheduledSec <= 0 || predictedSec <= 0 {
		return
	}
	delta := absInt64(predictedSec - p.currentSeconds)
	isInPast := predictedSec < p.currentSeconds
	if p.shouldReplace(delta, isInPast) {
		p.bestDelta = delta
		p.bestDeviation = int(predictedSec - scheduledSec)
		p.bestIsInPast = isInPast
		p.found = true
	}
}

// shouldReplace mirrors Java's updateBestScheduleDeviation
// (GtfsRealtimeTripLibrary.java:1266): a strictly-closer candidate wins, and so
// does the first upcoming candidate over a past incumbent, however far away it
// is. A bus that has already served a stop reports its delay from the next one.
func (p *stuDeviationPicker) shouldReplace(delta int64, isInPast bool) bool {
	return delta < p.bestDelta || (!isInPast && p.bestIsInPast)
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// pickFirstAvailableSTUDelay is the final fallback when schedule lookup
// failed (missing static stop_times, real-time-only trip IDs, sparse feeds)
// and Java's closest-in-time picker cannot run.
//
// Java's updateBestScheduleDeviation picks the STU whose predicted stop-time
// is nearest to now (GtfsRealtimeTripLibrary.java:1256-1272). We can't do
// that here without schedule times, so we approximate: return the delay of
// the FIRST STU with one, in block-iteration order.
//
// Rationale: real-world feeds publish delays in stop-sequence order and
// typically only for upcoming stops, so the first STU is the freshest
// signal for "the bus's current deviation." Terminal STUs are the worst
// choice — schedules bake recovery time into the last leg, so end-of-line
// delays decay toward 0 even for a bus that is currently very late.
func pickFirstAvailableSTUDelay(tripUpdates []tripUpdateForTrip) (int, bool) {
	for _, t := range tripUpdates {
		for _, stu := range t.tu.StopTimeUpdates {
			if stu.Arrival != nil && stu.Arrival.Delay != nil {
				return int(stu.Arrival.Delay.Seconds()), true
			}
			if stu.Departure != nil && stu.Departure.Delay != nil {
				return int(stu.Departure.Delay.Seconds()), true
			}
		}
	}
	return 0, false
}

// blockTripIDsSortedByStartTime returns the block's trip IDs sorted by each
// trip's earliest scheduled arrival time — the order Java iterates them in
// applyTripUpdatesToRecord. Uses the cached trips.min_arrival_time column
// (populated at import time — see gtfsdb/schema.sql:294) via a single
// batched query, so this is one DB round-trip regardless of block size
// instead of N GetStopTimesForTrip calls. Falls back to input order on
// DB error or when any trip is missing a cached start time.
func (ts *Trips) blockTripIDsSortedByStartTime(ctx context.Context, tripIDs []string) []string {
	if len(tripIDs) <= 1 {
		return tripIDs
	}
	rows, err := ts.manager.GtfsDB.Queries.GetTripTimeBoundsByIDs(ctx, tripIDs)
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
// A request-scoped snapshotCache memoizes the result per
// trip and service date.
func (ts *Trips) blockShiftTripIDsSortedByStartTime(ctx context.Context, targetTripID string, serviceDate time.Time) []string {
	cache := ts.cache
	if cache == nil {
		tripIDs, _ := ts.loadBlockShiftTripIDs(ctx, targetTripID, serviceDate)
		return tripIDs
	}
	serviceDateUnix := serviceDate.UnixNano()
	key := blockShiftKey{tripID: targetTripID, serviceDateUnix: serviceDateUnix}
	tripIDs, cached := cache.blockShiftTripIDs[key]
	if !cached {
		var resolved bool
		tripIDs, resolved = ts.loadBlockShiftTripIDs(ctx, targetTripID, serviceDate)
		cache.blockShiftTripIDs[key] = tripIDs
		if resolved {
			for _, id := range tripIDs {
				cache.blockShiftTripIDs[blockShiftKey{tripID: id, serviceDateUnix: serviceDateUnix}] = tripIDs
			}
		}
	}
	return slices.Clone(tripIDs)
}

func (ts *Trips) loadBlockShiftTripIDs(ctx context.Context, targetTripID string, serviceDate time.Time) ([]string, bool) {
	rawTripIDs := ts.blockTripIDsForServiceDate(ctx, targetTripID, serviceDate)
	if len(rawTripIDs) <= 1 {
		return rawTripIDs, true
	}
	rows, err := ts.manager.GtfsDB.Queries.GetTripTimeBoundsByIDs(ctx, rawTripIDs)
	if err != nil {
		logging.WarnIfRealDBError(err, "blockShiftTripIDsSortedByStartTime: GetTripTimeBoundsByIDs failed, falling back to unfiltered sort",
			slog.Int("trip_count", len(rawTripIDs)))
		return ts.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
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
			return ts.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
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
		return ts.blockTripIDsSortedByStartTime(ctx, rawTripIDs), false
	}
	out := make([]string, len(shift))
	for i, t := range shift {
		out[i] = t.id
	}
	return out, true
}

// stopDelaysByStop holds the per-stop-visit delays from a TripUpdate. Entries are
// keyed by stop_sequence when the feed provides it, because stop_id alone
// cannot tell two visits to the same stop apart on a loop trip. The stop_id
// map is the fallback for feeds that omit stop_sequence, matching the order
// matchScheduleEntry uses for the same problem.
type stopDelaysByStop struct {
	bySequence map[int64]stopDelayInfo
	byStopID   map[string]stopDelayInfo
}

// For returns the delay for one scheduled stop-time, trying stop_sequence
// before stop_id. The zero value is safe to query and reports nothing.
func (d stopDelaysByStop) For(stopID string, stopSequence int64) (stopDelayInfo, bool) {
	if info, ok := d.bySequence[stopSequence]; ok {
		return info, true
	}
	info, ok := d.byStopID[stopID]
	return info, ok
}

// stopDelaysFromTripUpdates returns the per-stop delay information (arrival
// and departure delays in seconds) derived from the GTFS-RT StopTimeUpdates for
// the given trip. A StopTimeUpdate needs either stop_sequence or stop_id to be
// usable; one with neither is skipped. stopTimes is the trip's static schedule,
// used to check that an update's stop_sequence and stop_id agree. Returns an
// empty value when no real-time data is available.
func (ts *Trips) stopDelaysFromTripUpdates(tripID string, stopTimes []*gtfsdb.StopTime) stopDelaysByStop {
	delays := stopDelaysByStop{
		bySequence: make(map[int64]stopDelayInfo),
		byStopID:   make(map[string]stopDelayInfo),
	}

	tripUpdates := ts.manager.GetTripUpdatesForTrip(tripID)
	if len(tripUpdates) == 0 || ts.tripUpdateExpired(tripUpdates[0]) {
		return delays
	}

	staticStops := staticStopsBySequence(stopTimes)
	for _, stu := range tripUpdates[0].StopTimeUpdates {
		if stu.StopID == nil && stu.StopSequence == nil {
			continue
		}

		info := stopDelayInfo{}
		if stu.Arrival != nil && stu.Arrival.Delay != nil {
			info.ArrivalDelay = int64(stu.Arrival.Delay.Seconds())
		}
		if stu.Departure != nil && stu.Departure.Delay != nil {
			info.DepartureDelay = int64(stu.Departure.Delay.Seconds())
		}

		// An update whose stop_sequence names a visit to its own stop must not also
		// seed the stop_id fallback, or another visit to that stop on a loop trip
		// would read its delay.
		if sequenceIdentifiesVisit(stu, staticStops) {
			delays.bySequence[int64(*stu.StopSequence)] = info
		} else if stu.StopID != nil {
			delays.byStopID[*stu.StopID] = info
		}
	}

	return delays
}

// staticStopsBySequence maps each stop_sequence in a trip's static schedule to
// its stop_id.
func staticStopsBySequence(stopTimes []*gtfsdb.StopTime) map[int64]string {
	stops := make(map[int64]string, len(stopTimes))
	for _, st := range stopTimes {
		stops[st.StopSequence] = st.StopID
	}
	return stops
}

// sequenceIdentifiesVisit reports whether a StopTimeUpdate's stop_sequence can
// be trusted to name a static visit. GTFS-RT requires stop_sequence and stop_id
// to agree when both are present, so an update whose sequence is outside the
// schedule, or points at a different stop, is matched by stop_id instead, as
// Java's getBlockStopTimeForStopTimeUpdate does. With no static schedule to
// check against, the sequence is trusted.
func sequenceIdentifiesVisit(stu gtfs.StopTimeUpdate, staticStops map[int64]string) bool {
	if stu.StopSequence == nil {
		return false
	}
	if stu.StopID == nil || len(staticStops) == 0 {
		return true
	}
	staticStop, ok := staticStops[int64(*stu.StopSequence)]
	return ok && staticStop == *stu.StopID
}
