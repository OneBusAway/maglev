package tripstatus

// PROTOTYPE: copied from internal/restapi (position_vehicle_assignment.go, trip_update_vehicle.go, trip_updates_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"slices"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
)

// tripUpdates answers: which live trip updates belong to which bus, and are they
// too old to use? Together, one bus's updates are its record.
type tripUpdates struct {
	manager   *internalgtfs.Manager
	clock     clock.Clock
	timetable *timetable
	blocks    *blocks
	// positionVehicles assigns anonymous updates to one live vehicle per
	// service-date shift, including cached nil assignments.
	positionVehicles map[blockShiftKey]*gtfs.Vehicle
}

func newTripUpdates(manager *internalgtfs.Manager, clock clock.Clock, timetable *timetable, blocks *blocks) *tripUpdates {
	return &tripUpdates{manager: manager, clock: clock, timetable: timetable, blocks: blocks, positionVehicles: make(map[blockShiftKey]*gtfs.Vehicle)}
}

// stopDelayInfo represents the arrival and departure delays (in seconds,
// positive = late) reported by a GTFS-RT TripUpdate for a single stop-time.
// A value of 0 means the schedule is being met exactly; nothing here
// distinguishes "no update" from "on-time" — callers gate on presence of the
// enclosing map entry.
type stopDelayInfo struct {
	ArrivalDelay   int64
	DepartureDelay int64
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

// tripUpdateMaxAge mirrors Java's _predictionCacheMaxOffset
// (BlockLocationServiceImpl.java:88): a vehicle record is used only within this
// long of its timestamp.
const tripUpdateMaxAge = 5 * time.Minute

// tripUpdateExpired reports whether Java would have stopped using a trip update.
// Java checks the record against the current time, not a request's target time,
// and a record's time comes from its trip update when that has a timestamp
// (GtfsRealtimeTripLibrary.java:1106-1108), so a newer position does not refresh
// it. Ingestion fills in a missing timestamp from the feed's time.
func (us *tripUpdates) tripUpdateExpired(tripUpdate gtfs.Trip) bool {
	return tripUpdate.Timestamp != nil && us.recordTimeExpired(*tripUpdate.Timestamp)
}

func (us *tripUpdates) recordTimeExpired(recordTime time.Time) bool {
	age := us.clock.Now().Sub(recordTime)
	return age < -tripUpdateMaxAge || age > tripUpdateMaxAge
}

type tripUpdateForTrip struct {
	tripID string
	tu     gtfs.Trip
}

// blockTripUpdates flattens every TripUpdate matching any tripID into a slice in
// the order they appear, preserving block-trip-start order when the caller passes
// a sorted slice.
func (us *tripUpdates) blockTripUpdates(tripIDs []string) []tripUpdateForTrip {
	var out []tripUpdateForTrip
	for _, id := range tripIDs {
		for _, tu := range us.manager.GetTripUpdatesForTrip(id) {
			out = append(out, tripUpdateForTrip{tripID: id, tu: tu})
		}
	}
	return out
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
func (us *tripUpdates) stopDelaysFromTripUpdates(tripID string, stopTimes []*gtfsdb.StopTime) stopDelaysByStop {
	delays := stopDelaysByStop{
		bySequence: make(map[int64]stopDelayInfo),
		byStopID:   make(map[string]stopDelayInfo),
	}

	tripUpdates := us.manager.GetTripUpdatesForTrip(tripID)
	if len(tripUpdates) == 0 || us.tripUpdateExpired(tripUpdates[0]) {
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

// preferredPositionVehicle assigns anonymous updates to one live vehicle in the
// same service-date shift used by record and snapshot placement. A reused static
// block_id must not connect overlapping shifts or different service dates.
func (us *tripUpdates) preferredPositionVehicle(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	if _, err := us.timetable.trip(ctx, tripID); err != nil {
		logging.WarnIfRealDBError(err, "preferredPositionVehicle: GetTrip failed")
		return nil
	}
	tripIDs := us.blocks.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	if !slices.Contains(tripIDs, tripID) {
		return nil
	}
	key := blockShiftKey{tripID: tripIDs[0], serviceDateUnix: serviceDate.UnixNano()}
	// Sibling trips share both the assignment and the resolved shift, avoiding
	// another block/calendar/bounds query for each trip's anonymous update.
	us.blocks.shareShift(tripIDs, serviceDate)
	vehicle, found := us.positionVehicles[key]
	if !found {
		vehicle = us.preferredLivePositionVehicle(tripIDs, serviceDate)
		us.positionVehicles[key] = vehicle
	}
	return vehicle
}

func (us *tripUpdates) preferredLivePositionVehicle(tripIDs []string, serviceDate time.Time) *gtfs.Vehicle {
	trips := make(map[string]bool, len(tripIDs))
	for _, id := range tripIDs {
		trips[id] = true
	}
	seen := make(map[string]bool)
	var preferred *gtfs.Vehicle
	for _, vehicle := range us.manager.GetLiveRealTimeVehicles() {
		if vehicle.ID == nil || vehicle.ID.ID == "" || vehicle.Trip == nil || isTripUpdateVehicle(&vehicle) {
			continue
		}
		// Java accepts the first position for each vehicle before assigning
		// blocks, even if the feed repeats that vehicle on another trip.
		if seen[vehicle.ID.ID] {
			continue
		}
		seen[vehicle.ID.ID] = true
		if trips[vehicle.Trip.ID.ID] && tripUpdateOnServiceDate(*vehicle.Trip, serviceDate) {
			preferred = &vehicle
		}
	}
	return preferred
}

// vehicleBlockTripUpdates returns the trip updates of the block a vehicle reports
// serving, which make up Java's record for it. A position-only vehicle has none.
func (us *tripUpdates) vehicleBlockTripUpdates(ctx context.Context, vehicle *gtfs.Vehicle, serviceDate time.Time) []tripUpdateForTrip {
	if vehicle.Trip == nil {
		return nil
	}
	return us.vehicleRecordUpdates(ctx, us.tripBlockUpdates(ctx, vehicle.Trip.ID.ID, serviceDate), vehicle, serviceDate)
}

// tripBlockUpdates returns a trip's block updates in block order. The trip need
// not have its own update: a named vehicle can have a record on a block-mate.
func (us *tripUpdates) tripBlockUpdates(ctx context.Context, tripID string, serviceDate time.Time) []tripUpdateForTrip {
	if len(us.manager.GetAllTripUpdates()) == 0 {
		return nil
	}
	blockTripIDs := us.blocks.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	if !slices.Contains(blockTripIDs, tripID) {
		blockTripIDs = []string{tripID}
	}
	return us.blockTripUpdates(blockTripIDs)
}

// vehicleRecordExpired reports whether Java has dropped a vehicle's record because
// its trip updates are too old. Maglev retains a vehicle that left the feed for
// longer than that, and a position-only vehicle has no record to expire.
func (us *tripUpdates) vehicleRecordExpired(blockUpdates []tripUpdateForTrip) bool {
	recordTime, hasTime := blockRecordTime(blockUpdates)
	return hasTime && us.recordTimeExpired(recordTime)
}

func namesVehicle(tripUpdate gtfs.Trip) bool {
	return tripUpdate.Vehicle != nil && tripUpdate.Vehicle.ID != nil && tripUpdate.Vehicle.ID.ID != ""
}

func tripUpdateOnServiceDate(tripUpdate gtfs.Trip, serviceDate time.Time) bool {
	const yyyymmdd = "20060102"
	return !tripUpdate.ID.HasStartDate || tripUpdate.ID.StartDate.Format(yyyymmdd) == serviceDate.Format(yyyymmdd)
}

// isTripUpdateVehicle reports whether a vehicle comes from a trip update alone
// rather than from a vehicle position entity. go-gtfs leaves IsEntityInMessage
// false on a vehicle only a trip update names, and every stored trip update has
// it set, so this holds for vehicleFromTripUpdate's vehicles and go-gtfs's alike.
func isTripUpdateVehicle(vehicle *gtfs.Vehicle) bool {
	return vehicle != nil &&
		!vehicle.IsEntityInMessage &&
		vehicle.Position == nil &&
		vehicle.Trip != nil &&
		vehicle.Trip.IsEntityInMessage
}

// vehicleRecord is the trip-update record Java would hold for a vehicle, which
// fixes its position and update time.
type vehicleRecord struct {
	time    time.Time
	present bool
}

// resolveVehicleRecord reads the vehicle's record once, so callers that share it
// cannot disagree about whether it expired.
func (us *tripUpdates) resolveVehicleRecord(ctx context.Context, vehicle *gtfs.Vehicle, blockTripIDs []string, serviceDate time.Time) vehicleRecord {
	recordTime, present := us.vehicleRecordTime(ctx, vehicle, blockTripIDs, serviceDate)
	return vehicleRecord{time: recordTime, present: present}
}

// vehicleRecordTime returns the time of the record Java would hold for a vehicle
// on this block. A position-only vehicle has none, since Java builds records
// from trip updates (see #1915), and neither does one on an ADDED or DUPLICATED
// trip, which leaves the static block schedule. Updates naming this vehicle
// contribute. Anonymous block updates belong to the preferred position vehicle,
// or a block stand-in when no position vehicle is assigned.
//
// Retention and deviation use the same update ownership rules. Other block-wide
// prediction and vehicle-selection behavior is tracked in #2105.
func (us *tripUpdates) vehicleRecordTime(ctx context.Context, vehicle *gtfs.Vehicle, blockTripIDs []string, serviceDate time.Time) (time.Time, bool) {
	if vehicle == nil || vehicle.ID == nil || runsOwnSchedule(vehicle) {
		return time.Time{}, false
	}
	updates := us.vehicleRecordUpdates(ctx, us.blockTripUpdates(blockTripIDs), vehicle, serviceDate)
	if recordTime, ok := blockRecordTime(updates); ok {
		return recordTime, !us.recordTimeExpired(recordTime)
	}
	// A synthesized vehicle's Timestamp may already contain another vehicle's
	// block update time. Only its own trip update is a safe fallback.
	if isTripUpdateVehicle(vehicle) && vehicle.Trip.Timestamp != nil {
		return *vehicle.Trip.Timestamp, !us.tripUpdateExpired(*vehicle.Trip)
	}
	return time.Time{}, false
}

// vehicleRecordUpdates selects one vehicle's updates without discarding expired
// records, so retention can distinguish an expired record from no record.
func (us *tripUpdates) vehicleRecordUpdates(ctx context.Context, updates []tripUpdateForTrip, vehicle *gtfs.Vehicle, serviceDate time.Time) []tripUpdateForTrip {
	if vehicle == nil || vehicle.ID == nil {
		return nil
	}
	var matching []tripUpdateForTrip
	for _, update := range updates {
		if us.updateBelongsToVehicleRecord(ctx, update, vehicle, serviceDate) {
			matching = append(matching, update)
		}
	}
	return matching
}

// updateBelongsToVehicleRecord matches named updates by vehicle ID. Anonymous
// updates belong to one preferred position vehicle per block, or a stand-in
// when no position vehicle is assigned. Without a position assignment, named
// update-only vehicles retain their own-trip anonymous matching.
// The caller must supply a non-nil vehicle with an ID and an update from its block.
//
// Named updates match by raw vehicle ID, not agency. A block's trips come from
// one static feed, so a mismatch needs two of its agencies to share a block_id
// and also reuse a vehicle ID.
func (us *tripUpdates) updateBelongsToVehicleRecord(ctx context.Context, update tripUpdateForTrip, vehicle *gtfs.Vehicle, serviceDate time.Time) bool {
	isBlockVehicle := isTripUpdateVehicle(vehicle) && !namesVehicle(*vehicle.Trip)
	if namesVehicle(update.tu) {
		return !isBlockVehicle && update.tu.Vehicle.ID.ID == vehicle.ID.ID
	}
	preferred := us.preferredPositionVehicle(ctx, update.tripID, serviceDate)
	if isBlockVehicle {
		return preferred == nil
	}
	if isTripUpdateVehicle(vehicle) {
		return preferred == nil && vehicle.Trip.ID.ID == update.tripID
	}
	return vehicle.Trip != nil && preferred != nil && preferred.ID.ID == vehicle.ID.ID
}

// runsOwnSchedule reports whether a vehicle's trip departs from the static block
// schedule, as Java's applyDynamicTripUpdatesToRecord assumes for these trips.
func runsOwnSchedule(vehicle *gtfs.Vehicle) bool {
	if vehicle == nil || vehicle.Trip == nil {
		return false
	}
	relationship := vehicle.Trip.ID.ScheduleRelationship
	return relationship == gtfsrt.TripDescriptor_ADDED || relationship == gtfsrt.TripDescriptor_DUPLICATED
}
