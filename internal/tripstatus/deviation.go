package tripstatus

// PROTOTYPE: copied from internal/restapi (trip_updates_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"math"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/utils"
)

// deviations answers: how early or late is a bus, given its trip updates?
type deviations struct {
	manager   *internalgtfs.Manager // for live data
	timetable *timetable
}

// recordDeviation resolves a deviation from one record's already scoped, fresh updates.
func (ds *deviations) recordDeviation(ctx context.Context, tripUpdates []tripUpdateForTrip, serviceDate, currentTime time.Time) (deviation int, ok, discarded bool) {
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
	if dev, ok := ds.pickClosestSTUDeviation(ctx, tripUpdates, serviceDate, ds.deviationPickTime(tripUpdates, currentTime)); ok {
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
func (ds *deviations) deviationPickTime(tripUpdates []tripUpdateForTrip, currentTime time.Time) time.Time {
	for i := len(tripUpdates) - 1; i >= 0; i-- {
		if tripUpdates[i].tu.Timestamp == nil {
			continue
		}
		if seenAt, ok := ds.manager.TripUpdateFirstSeen(tripUpdates[i].tripID); ok {
			return seenAt
		}
		return *tripUpdates[i].tu.Timestamp
	}
	return currentTime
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
func (ds *deviations) loadScheduledForTrips(ctx context.Context, tripIDs []string) map[string]map[string][]schedEntry {
	out := make(map[string]map[string][]schedEntry, len(tripIDs))
	for _, id := range tripIDs {
		out[id] = map[string][]schedEntry{}
	}
	if len(tripIDs) == 0 {
		return out
	}
	stopTimes, err := ds.timetable.stopTimesForTrips(ctx, tripIDs)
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
func (ds *deviations) pickClosestSTUDeviation(ctx context.Context, tripUpdates []tripUpdateForTrip, serviceDate, currentTime time.Time) (int, bool) {
	scheduled := ds.loadScheduledForTrips(ctx, uniqueTripIDs(tripUpdates))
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
