package tripstatus

// PROTOTYPE: copied from internal/restapi (position_vehicle_assignment.go, trip_update_vehicle.go, vehicles_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// positionVehicleForTrip follows the shift assignment for anonymous updates,
// rather than letting a direct trip lookup select a second bus for that record.
func (ts *Trips) positionVehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	for _, update := range ts.manager.GetTripUpdatesForTrip(tripID) {
		if !namesVehicle(update) {
			if vehicle := ts.preferredPositionVehicle(ctx, tripID, serviceDate); vehicle != nil {
				return vehicle
			}
		}
	}
	return ts.manager.GetVehicleForTrip(ctx, tripID)
}

// preferredPositionVehicle assigns anonymous updates to one live vehicle in the
// same service-date shift used by record and snapshot placement. A reused static
// block_id must not connect overlapping shifts or different service dates.
func (ts *Trips) preferredPositionVehicle(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	if _, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID); err != nil {
		logging.WarnIfRealDBError(err, "preferredPositionVehicle: GetTrip failed")
		return nil
	}
	tripIDs := ts.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	if !slices.Contains(tripIDs, tripID) {
		return nil
	}
	key := blockShiftKey{tripID: tripIDs[0], serviceDateUnix: serviceDate.UnixNano()}
	cache := ts.cache
	if cache == nil {
		return ts.preferredLivePositionVehicle(tripIDs, serviceDate)
	}
	// Sibling trips share both the assignment and the resolved shift, avoiding
	// another block/calendar/bounds query for each trip's anonymous update.
	for _, id := range tripIDs {
		cache.blockShiftTripIDs[blockShiftKey{tripID: id, serviceDateUnix: key.serviceDateUnix}] = tripIDs
	}
	if cache.positionVehiclesByShift == nil {
		cache.positionVehiclesByShift = make(map[blockShiftKey]*gtfs.Vehicle)
	}
	vehicle, found := cache.positionVehiclesByShift[key]
	if !found {
		vehicle = ts.preferredLivePositionVehicle(tripIDs, serviceDate)
		cache.positionVehiclesByShift[key] = vehicle
	}
	return vehicle
}

func (ts *Trips) preferredLivePositionVehicle(tripIDs []string, serviceDate time.Time) *gtfs.Vehicle {
	trips := make(map[string]bool, len(tripIDs))
	for _, id := range tripIDs {
		trips[id] = true
	}
	seen := make(map[string]bool)
	var preferred *gtfs.Vehicle
	for _, vehicle := range ts.manager.GetLiveRealTimeVehicles() {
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

// tripUpdateVehicleBlockWindow mirrors Java's _blockInstanceMatchingWindow
// (BlockLocationServiceImpl.java): a record only matches a block running
// within this long of the record's time.
const tripUpdateVehicleBlockWindow = time.Hour

// vehicleForTrip returns the vehicle serving a trip's block: one reporting
// positions when there is one, otherwise one known only from a trip update.
//
// A feed carrying trip updates at its vehicle positions URL makes go-gtfs list
// a position-less vehicle for each update naming one. That vehicle is skipped
// here so the trip-update path builds it with Java's record checks.
func (ts *Trips) vehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	vehicle := ts.positionVehicleForTrip(ctx, tripID, serviceDate)
	if vehicle != nil && !isTripUpdateVehicle(vehicle) &&
		ts.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
		if checked := ts.positionVehicleWithRecord(ctx, vehicle, serviceDate); checked != nil {
			return checked
		}
	}
	return ts.tripUpdateVehicleForTrip(ctx, tripID, serviceDate)
}

// vehicleMatchesTripRecord prevents a block-mate from replacing the vehicle
// identified by this trip's updates, including when that vehicle has expired.
func (ts *Trips) vehicleMatchesTripRecord(ctx context.Context, vehicle *gtfs.Vehicle, tripID string, serviceDate time.Time) bool {
	if vehicle.ID == nil {
		return false
	}
	if !isTripUpdateVehicle(vehicle) && vehicle.Trip != nil && vehicle.Trip.ID.ID == tripID {
		return true
	}
	updates := ts.manager.GetTripUpdatesForTrip(tripID)
	return len(updates) == 0 || slices.ContainsFunc(updates, func(update gtfs.Trip) bool {
		return ts.updateBelongsToVehicleRecord(ctx, tripUpdateForTrip{tripID: tripID, tu: update}, vehicle, serviceDate)
	})
}

// positionVehicleWithRecord applies a position vehicle's record to it, or returns
// nil when that record has expired.
func (ts *Trips) positionVehicleWithRecord(ctx context.Context, vehicle *gtfs.Vehicle, serviceDate time.Time) *gtfs.Vehicle {
	blockUpdates := ts.vehicleBlockTripUpdates(ctx, vehicle, serviceDate)
	if ts.vehicleRecordExpired(blockUpdates) {
		return nil
	}
	return vehicleWithRecordStatus(vehicle, blockUpdates, serviceDate)
}

// vehicleBlockTripUpdates returns the trip updates of the block a vehicle reports
// serving, which make up Java's record for it. A position-only vehicle has none.
func (ts *Trips) vehicleBlockTripUpdates(ctx context.Context, vehicle *gtfs.Vehicle, serviceDate time.Time) []tripUpdateForTrip {
	if vehicle.Trip == nil {
		return nil
	}
	return ts.vehicleRecordUpdates(ctx, ts.tripBlockUpdates(ctx, vehicle.Trip.ID.ID, serviceDate), vehicle, serviceDate)
}

// tripBlockUpdates returns a trip's block updates in block order. The trip need
// not have its own update: a named vehicle can have a record on a block-mate.
func (ts *Trips) tripBlockUpdates(ctx context.Context, tripID string, serviceDate time.Time) []tripUpdateForTrip {
	if len(ts.manager.GetAllTripUpdates()) == 0 {
		return nil
	}
	blockTripIDs := ts.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	if !slices.Contains(blockTripIDs, tripID) {
		blockTripIDs = []string{tripID}
	}
	return ts.blockTripUpdates(blockTripIDs)
}

// vehicleRecordExpired reports whether Java has dropped a vehicle's record because
// its trip updates are too old. Maglev retains a vehicle that left the feed for
// longer than that, and a position-only vehicle has no record to expire.
func (ts *Trips) vehicleRecordExpired(blockUpdates []tripUpdateForTrip) bool {
	recordTime, hasTime := blockRecordTime(blockUpdates)
	return hasTime && ts.recordTimeExpired(recordTime)
}

// vehicleWithRecordStatus cancels a vehicle whose own trip a trip update cancels.
// A position only adds a location to Java's record (GtfsRealtimeTripLibrary.java
// :1101-1102), so the update outranks the position's own descriptor. Java gives
// the record the status of the block's first update (:325), but Maglev scopes
// cancellation to one trip (wiki trip-details, SD-02): an earlier canceled trip
// does not cancel the one the bus is now running. It returns a copy because
// vehicles are shared across requests.
func vehicleWithRecordStatus(vehicle *gtfs.Vehicle, blockUpdates []tripUpdateForTrip, serviceDate time.Time) *gtfs.Vehicle {
	if vehicle.Trip == nil {
		return vehicle
	}
	canceledUpdate, found := cancelingUpdate(blockUpdates, vehicle.Trip.ID.ID, serviceDate)
	if !found || namesAnotherVehicle(canceledUpdate, vehicle) {
		return vehicle
	}
	canceledTrip := *vehicle.Trip
	canceledTrip.ID.ScheduleRelationship = gtfsrt.TripDescriptor_CANCELED
	canceledVehicle := *vehicle
	canceledVehicle.Trip = &canceledTrip
	return &canceledVehicle
}

// tripUpdateVehicleForTrip finds a vehicle named by a trip update on the trip's
// block but missing from the vehicle positions feed. Java groups trip updates
// by vehicle and builds a record even with no position (GtfsRealtimeTripLibrary
// .java:355-378), so feeds that plan a block before a bus is assigned, such as
// Swiftly's block_*_schedBasedVehicle, still produce a vehicle in its responses.
//
// The vehicle is built from the block's first update, and describes the trip its
// record is running: see applyRunningTrip.
func (ts *Trips) tripUpdateVehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	if len(ts.manager.GetAllTripUpdates()) == 0 {
		return nil
	}
	blockTripIDs := ts.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	blockUpdates := ts.blockTripUpdates(blockTripIDs)
	for _, blockUpdate := range blockUpdates {
		vehicle, recordUpdates := ts.vehicleFromTripUpdate(ctx, blockUpdate.tu, blockUpdate.tripID, blockUpdates, serviceDate)
		if vehicle == nil || !ts.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
			continue
		}
		if checked := ts.recordVehicleInService(ctx, vehicle, tripRecord{
			tripID:       blockUpdate.tripID,
			blockUpdates: recordUpdates,
			recordTime:   *vehicle.Timestamp,
			serviceDate:  serviceDate,
		}); checked != nil {
			return checked
		}
	}
	return nil
}

// tripRecord is the block record a trip-update vehicle is built from.
type tripRecord struct {
	tripID       string
	blockUpdates []tripUpdateForTrip
	recordTime   time.Time
	serviceDate  time.Time
}

// recordVehicleInService returns a trip-update vehicle with the status of the trip
// its record is running, or nil when Java discards the record. Java discards one
// over an hour off schedule (GtfsRealtimeSource.java:728) and has no location once
// the record's schedule time is past the block's last stop, unless the trip is
// canceled (AbstractBlockLocationServiceImpl.java:274). ADDED and DUPLICATED
// trips skip both, since they leave the static block schedule.
func (ts *Trips) recordVehicleInService(ctx context.Context, vehicle *gtfs.Vehicle, record tripRecord) *gtfs.Vehicle {
	if runsOwnSchedule(vehicle) {
		return vehicle
	}
	deviation, _, discarded := ts.recordDeviation(ctx, record.blockUpdates, record.serviceDate, record.recordTime)
	if discarded {
		return nil
	}
	scheduleTime := record.recordTime.Add(-time.Duration(deviation) * time.Second)
	snap := ts.computeScheduledBlockSnapshot(ctx, record.tripID, scheduleTime, record.serviceDate)
	runningTripID := record.tripID
	if snap != nil && snap.ActiveTripID != "" {
		runningTripID = snap.ActiveTripID
	}
	applyRunningTrip(vehicle, record.blockUpdates, runningTripID, record.serviceDate)
	if isCanceledVehicle(vehicle) || snap == nil {
		return vehicle
	}
	blockEnd := snap.Stops[len(snap.Stops)-1].DepartureSeconds
	if utils.CalculateSecondsSinceServiceDate(scheduleTime, record.serviceDate) > blockEnd {
		return nil
	}
	return vehicle
}

// applyRunningTrip makes a trip-update vehicle describe the trip its record is
// running. The vehicle is built from the block's first update, which may be an
// earlier trip, and a status reads its stop times, shape and stop delays from the
// vehicle's trip. The vehicle keeps the first update's vehicle descriptor, so its
// ID renders the same. Java gives the record the status of that first update
// (GtfsRealtimeTripLibrary.java:325), which can cancel an earlier trip; Maglev
// takes the running trip's own status (wiki trip-details, SD-02). The vehicle
// must be one built for this request.
func applyRunningTrip(vehicle *gtfs.Vehicle, blockUpdates []tripUpdateForTrip, runningTripID string, serviceDate time.Time) {
	if vehicle.Trip.ID.ID == runningTripID {
		return
	}
	runningTrip := *vehicle.Trip
	runningTrip.ID = gtfs.TripID{
		ID:           runningTripID,
		HasStartDate: vehicle.Trip.ID.HasStartDate,
		StartDate:    vehicle.Trip.ID.StartDate,
	}
	runningTrip.Delay = nil
	runningTrip.StopTimeUpdates = nil
	canceledUpdate, found := cancelingUpdate(blockUpdates, runningTripID, serviceDate)
	if found && !namesAnotherVehicle(canceledUpdate, vehicle) {
		runningTrip.ID.ScheduleRelationship = gtfsrt.TripDescriptor_CANCELED
	}
	vehicle.Trip = &runningTrip
}

// namesAnotherVehicle reports whether a trip update belongs to a vehicle other
// than this one, whose cancellation therefore does not apply to it.
func namesAnotherVehicle(tripUpdate gtfs.Trip, vehicle *gtfs.Vehicle) bool {
	return namesVehicle(tripUpdate) && (vehicle.ID == nil || vehicle.ID.ID != tripUpdate.Vehicle.ID.ID)
}

// cancelingUpdate returns the update in a block record that cancels tripID's run
// on serviceDate. An update for another day's run does not cancel this one.
func cancelingUpdate(blockUpdates []tripUpdateForTrip, tripID string, serviceDate time.Time) (gtfs.Trip, bool) {
	for _, blockUpdate := range blockUpdates {
		cancelsThisRun := blockUpdate.tripID == tripID &&
			blockUpdate.tu.ID.ScheduleRelationship == gtfsrt.TripDescriptor_CANCELED &&
			tripUpdateOnServiceDate(blockUpdate.tu, serviceDate)
		if cancelsThisRun {
			return blockUpdate.tu, true
		}
	}
	return gtfs.Trip{}, false
}

// tripUpdateVehicleServiceDate returns the service date a vehicle known only from
// a trip update is running tripID on. A trip past midnight belongs to the previous
// date, which is the only case that differs from the date of at.
func (ts *Trips) tripUpdateVehicleServiceDate(ctx context.Context, tripID string, at time.Time, location *time.Location) servicedate.Date {
	date, _ := ts.tripUpdateVehicleOnServiceDate(ctx, tripID, at, location)
	return date
}

// tripUpdateVehicleOnServiceDate returns tripUpdateVehicleServiceDate's date
// together with the vehicle built for it, or nil when neither date builds one,
// so a caller that needs both builds the vehicle once.
func (ts *Trips) tripUpdateVehicleOnServiceDate(ctx context.Context, tripID string, at time.Time, location *time.Location) (servicedate.Date, *gtfs.Vehicle) {
	today := servicedate.Of(at)
	if vehicle := ts.tripUpdateVehicleForTrip(ctx, tripID, today.Midnight(location)); vehicle != nil {
		return today, vehicle
	}
	yesterday := today.AddDays(-1)
	if vehicle := ts.tripUpdateVehicleForTrip(ctx, tripID, yesterday.Midnight(location)); vehicle != nil {
		return yesterday, vehicle
	}
	return today, nil
}

// requestedVehicleForTrip applies record checks and matches the explicit ID.
// A position vehicle can be selected by ID when the automatic lookup finds
// another one, as can happen with multiple vehicles on a frequency trip.
func (ts *Trips) requestedVehicleForTrip(ctx context.Context, requestedID, agencyID, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	vehicle := ts.vehicleForTrip(ctx, tripID, serviceDate)
	if vehicle == nil || vehicle.ID == nil || vehicle.Trip == nil || responseVehicleID(agencyID, vehicle) != requestedID {
		return ts.requestedPositionVehicle(ctx, requestedID, agencyID, tripID, serviceDate)
	}
	if !isTripUpdateVehicle(vehicle) && !ts.positionMatchesRequestedTrip(ctx, vehicle, tripID, serviceDate) {
		return nil
	}
	return vehicle
}

// requestedPositionVehicle finds an eligible position vehicle by its
// agency-qualified ID and applies its record, or returns nil. The ID is read after
// agencyID's prefix, since an agency ID can itself contain an underscore.
func (ts *Trips) requestedPositionVehicle(ctx context.Context, requestedID, agencyID, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	rawVehicleID, hasAgencyPrefix := strings.CutPrefix(requestedID, agencyID+"_")
	if !hasAgencyPrefix {
		return nil
	}
	vehicle, err := ts.manager.GetVehicleByID(agencyID, rawVehicleID)
	if err != nil || vehicle == nil || vehicle.Trip == nil || isTripUpdateVehicle(vehicle) {
		return nil
	}
	if !ts.positionMatchesRequestedTrip(ctx, vehicle, tripID, serviceDate) ||
		!ts.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
		return nil
	}
	return ts.positionVehicleWithRecord(ctx, vehicle, serviceDate)
}

func (ts *Trips) positionMatchesRequestedTrip(ctx context.Context, vehicle *gtfs.Vehicle, tripID string, serviceDate time.Time) bool {
	reportedTripID := vehicle.Trip.ID.ID
	if reportedTripID == tripID {
		return true
	}
	if runsOwnSchedule(vehicle) || !tripUpdateOnServiceDate(*vehicle.Trip, serviceDate) {
		return false
	}
	shiftTripIDs, resolved := ts.loadBlockShiftTripIDs(ctx, tripID, serviceDate)
	return resolved && slices.Contains(shiftTripIDs, tripID) && slices.Contains(shiftTripIDs, reportedTripID)
}

func (ts *Trips) vehicleFromTripUpdate(ctx context.Context, tripUpdate gtfs.Trip, tripID string, blockUpdates []tripUpdateForTrip, serviceDate time.Time) (*gtfs.Vehicle, []tripUpdateForTrip) {
	if !tripUpdateOnServiceDate(tripUpdate, serviceDate) || ts.tripUpdateVehicleHasPosition(ctx, tripUpdate, tripID, serviceDate) {
		return nil, nil
	}
	vehicleID := ts.tripUpdateVehicleID(ctx, tripUpdate, tripID)
	if vehicleID == nil {
		return nil, nil
	}
	vehicle := &gtfs.Vehicle{ID: vehicleID, Trip: &tripUpdate}
	recordUpdates := ts.vehicleRecordUpdates(ctx, blockUpdates, vehicle, serviceDate)
	if ts.vehicleRecordExpired(recordUpdates) {
		return nil, nil
	}
	recordTime, hasTime := blockRecordTime(recordUpdates)
	if !hasTime {
		recordTime = ts.clock.Now()
	}
	if !ts.blockRunsNear(ctx, tripID, recordTime, serviceDate) {
		return nil, nil
	}
	vehicle.Timestamp = &recordTime
	return vehicle, recordUpdates
}

// tripUpdateVehicleID returns the vehicle a trip update names. Java's record uses
// the block's ID when it names none (GtfsRealtimeTripLibrary.java:556-559).
func (ts *Trips) tripUpdateVehicleID(ctx context.Context, tripUpdate gtfs.Trip, tripID string) *gtfs.VehicleID {
	if namesVehicle(tripUpdate) {
		return tripUpdate.Vehicle.ID
	}
	trip, err := ts.manager.GtfsDB.Queries.GetTrip(ctx, tripID)
	if err != nil {
		return nil
	}
	blockID := nulls.StringOrEmpty(trip.BlockID)
	if blockID == "" {
		return nil
	}
	return &gtfs.VehicleID{ID: blockID}
}

func namesVehicle(tripUpdate gtfs.Trip) bool {
	return tripUpdate.Vehicle != nil && tripUpdate.Vehicle.ID != nil && tripUpdate.Vehicle.ID.ID != ""
}

func tripUpdateOnServiceDate(tripUpdate gtfs.Trip, serviceDate time.Time) bool {
	const yyyymmdd = "20060102"
	return !tripUpdate.ID.HasStartDate || tripUpdate.ID.StartDate.Format(yyyymmdd) == serviceDate.Format(yyyymmdd)
}

// blockRunsNear reports whether the trip's block is scheduled to run within
// tripUpdateVehicleBlockWindow of recordTime.
func (ts *Trips) blockRunsNear(ctx context.Context, tripID string, recordTime, serviceDate time.Time) bool {
	snap := ts.computeScheduledBlockSnapshot(ctx, tripID, recordTime, serviceDate)
	if snap == nil {
		return false
	}
	recordSeconds := utils.CalculateSecondsSinceServiceDate(recordTime, serviceDate)
	window := int64(tripUpdateVehicleBlockWindow.Seconds())
	blockStart := snap.Stops[0].ArrivalSeconds
	blockEnd := snap.Stops[len(snap.Stops)-1].DepartureSeconds
	return recordSeconds >= blockStart-window && recordSeconds <= blockEnd+window
}

// tripAgencyID returns the agency of tripID's route. A request-scoped
// snapshotCache memoizes it per trip.
func (ts *Trips) tripAgencyID(ctx context.Context, tripID string) (string, bool) {
	cache := ts.cache
	if cache == nil {
		return ts.loadTripAgencyID(ctx, tripID)
	}
	agency, cached := cache.tripAgencies[tripID]
	if !cached {
		agency.agencyID, agency.known = ts.loadTripAgencyID(ctx, tripID)
		cache.tripAgencies[tripID] = agency
	}
	return agency.agencyID, agency.known
}

func (ts *Trips) loadTripAgencyID(ctx context.Context, tripID string) (string, bool) {
	trip, err := ts.manager.GtfsDB.Queries.GetTrip(ctx, tripID)
	if err != nil {
		return "", false
	}
	route, err := ts.manager.GtfsDB.Queries.GetRoute(ctx, trip.RouteID)
	if err != nil {
		return "", false
	}
	return route.AgencyID, true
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

// responseVehicleID renders a vehicle's ID for an API response. Java leaves a
// trip-update-only ID as the feed sent it when it already splits into an agency
// and an ID, so live Tampa reports block_37462_schedBasedVehicle unprefixed. A
// block standing in as the vehicle is always qualified with its agency.
func responseVehicleID(agencyID string, vehicle *gtfs.Vehicle) string {
	if isTripUpdateVehicle(vehicle) && namesVehicle(*vehicle.Trip) && strings.Contains(vehicle.ID.ID, "_") {
		return vehicle.ID.ID
	}
	return utils.FormCombinedID(agencyID, vehicle.ID.ID)
}

// isCanceledVehicle reports whether a vehicle's trip is canceled. Java neither
// names the vehicle nor predicts times on such an arrival
// (ArrivalsAndDeparturesBeanServiceImpl.java:426, :449, :476).
func isCanceledVehicle(vehicle *gtfs.Vehicle) bool {
	return vehicle != nil && vehicle.Trip != nil && vehicle.Trip.ID.ScheduleRelationship == gtfsrt.TripDescriptor_CANCELED
}

// statusBlockSnapshot positions the block for a trip status at the vehicle's
// schedule time. Java's record fixes that position when it is built, with
// location interpolation off by default (AbstractBlockLocationServiceImpl.java
// :320), so a vehicle with a trip update stays where its record placed it. A
// vehicle with no record, including a position-only one, is placed by currentTime.
//
// A schedule time before the block starts is held at the block's first stop.
// Java's getScheduledBlockLocationBeforeStartOfBlock does the same however long
// before the start, so distanceFromStop and numberOfStopsAway stay meaningful.
// Pass nil status when only the snapshot is needed to predict arrival times.
func (ts *Trips) statusBlockSnapshot(
	ctx context.Context,
	status *models.TripStatus,
	input tripStatusInput,
	record vehicleRecord,
	scheduleDeviation int,
) *scheduledBlockSnapshot {
	positionTime := input.currentTime
	if record.present {
		positionTime = record.time
	}
	effectiveTime := positionTime.Add(-time.Duration(scheduleDeviation) * time.Second)

	snap := ts.computeScheduledBlockSnapshot(ctx, input.dbTripID, effectiveTime, input.serviceDate)
	if snap == nil {
		return nil
	}
	loc := input.serviceDate.Location()
	sdate := servicedate.FromInstant(input.serviceDate, loc)
	blockStart := time.Date(sdate.Year, sdate.Month, sdate.Day, 0, 0, int(snap.Stops[0].EffectiveStopSeconds), 0, loc)
	beforeBlockStart := effectiveTime.Before(blockStart) && !runsOwnSchedule(input.vehicle)

	hasNoPosition := input.vehicle == nil || input.vehicle.Position == nil
	followsBlockSchedule := hasNoPosition && !runsOwnSchedule(input.vehicle)
	if status != nil && (record.present || followsBlockSchedule) {
		applySnapshotStops(status, snap, input.agencyID)
	}
	if beforeBlockStart {
		return ts.computeScheduledBlockSnapshot(ctx, input.dbTripID, blockStart, input.serviceDate)
	}
	return snap
}

// vehicleRecord is the trip-update record Java would hold for a vehicle, which
// fixes its position and update time.
type vehicleRecord struct {
	time    time.Time
	present bool
}

// resolveVehicleRecord reads the vehicle's record once, so callers that share it
// cannot disagree about whether it expired.
func (ts *Trips) resolveVehicleRecord(ctx context.Context, vehicle *gtfs.Vehicle, blockTripIDs []string, serviceDate time.Time) vehicleRecord {
	recordTime, present := ts.vehicleRecordTime(ctx, vehicle, blockTripIDs, serviceDate)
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
func (ts *Trips) vehicleRecordTime(ctx context.Context, vehicle *gtfs.Vehicle, blockTripIDs []string, serviceDate time.Time) (time.Time, bool) {
	if vehicle == nil || vehicle.ID == nil || runsOwnSchedule(vehicle) {
		return time.Time{}, false
	}
	updates := ts.vehicleRecordUpdates(ctx, ts.blockTripUpdates(blockTripIDs), vehicle, serviceDate)
	if recordTime, ok := blockRecordTime(updates); ok {
		return recordTime, !ts.recordTimeExpired(recordTime)
	}
	// A synthesized vehicle's Timestamp may already contain another vehicle's
	// block update time. Only its own trip update is a safe fallback.
	if isTripUpdateVehicle(vehicle) && vehicle.Trip.Timestamp != nil {
		return *vehicle.Trip.Timestamp, !ts.tripUpdateExpired(*vehicle.Trip)
	}
	return time.Time{}, false
}

// vehicleRecordUpdates selects one vehicle's updates without discarding expired
// records, so retention can distinguish an expired record from no record.
func (ts *Trips) vehicleRecordUpdates(ctx context.Context, updates []tripUpdateForTrip, vehicle *gtfs.Vehicle, serviceDate time.Time) []tripUpdateForTrip {
	if vehicle == nil || vehicle.ID == nil {
		return nil
	}
	var matching []tripUpdateForTrip
	for _, update := range updates {
		if ts.updateBelongsToVehicleRecord(ctx, update, vehicle, serviceDate) {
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
func (ts *Trips) updateBelongsToVehicleRecord(ctx context.Context, update tripUpdateForTrip, vehicle *gtfs.Vehicle, serviceDate time.Time) bool {
	isBlockVehicle := isTripUpdateVehicle(vehicle) && !namesVehicle(*vehicle.Trip)
	if namesVehicle(update.tu) {
		return !isBlockVehicle && update.tu.Vehicle.ID.ID == vehicle.ID.ID
	}
	preferred := ts.preferredPositionVehicle(ctx, update.tripID, serviceDate)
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

// applySnapshotStops copies the block's scheduled stops to the status, using
// the same dwell and closest-stop rules with or without a trip-update record.
func applySnapshotStops(status *models.TripStatus, snap *scheduledBlockSnapshot, agencyID string) {
	stops, ok := snap.closestAndNextStops()
	if !ok {
		return
	}
	status.NextStop = utils.FormCombinedID(agencyID, stops.nextStopID)
	status.NextStopTimeOffset = stops.nextOffset
	status.ClosestStop = utils.FormCombinedID(agencyID, stops.closestStopID)
	status.ClosestStopTimeOffset = stops.closestOffset
}

// staleDetector checks whether a vehicle's real-time data is too old to trust.
//
// Java reference: GtfsRealtimeSource.handleCombinedUpdates()
// onebusaway-transit-data-federation/src/main/java/org/onebusaway/transit_data_federation/impl/realtime/gtfs_realtime/GtfsRealtimeSource.java
//
// The Java implementation removes vehicle records from the active map when their
// last update time is more than 15 minutes in the past. We mirror that threshold
// here so stale vehicles are treated as absent rather than as live vehicles.
type staleDetector struct {
	threshold time.Duration
}

func newStaleDetector() *staleDetector {
	return &staleDetector{threshold: 15 * time.Minute}
}

func (d *staleDetector) Check(vehicle *gtfs.Vehicle, currentTime time.Time) bool {
	if vehicle == nil {
		return true
	}
	if vehicle.Timestamp == nil {
		return vehicle.Position == nil
	}
	// Absolute gap: currentTime may precede vehicle.Timestamp when a `time` query param is set.
	return (currentTime.Sub(*vehicle.Timestamp)).Abs() > d.threshold
}

var defaultStaleDetector = newStaleDetector()

// scheduleRelationshipStatus converts a GTFS-RT TripDescriptor_ScheduleRelationship to
// the OBA status string.
//
// Java reference: GtfsRealtimeTripLibrary.java
// onebusaway-transit-data-federation/src/main/java/org/onebusaway/transit_data_federation/impl/realtime/gtfs_realtime/GtfsRealtimeTripLibrary.java
//
// Java calls record.setStatus(blockDescriptor.getScheduleRelationship().toString()), which
// produces the enum name as-is ("SCHEDULED", "CANCELED", "ADDED", "DUPLICATED"). The status
// "default" is only used when no real-time data exists at all (TripStatusBeanServiceImpl line 253).
func scheduleRelationshipStatus(sr gtfs.TripScheduleRelationship) string {
	switch sr {
	case gtfsrt.TripDescriptor_CANCELED:
		return "CANCELED"
	case gtfsrt.TripDescriptor_ADDED:
		return "ADDED"
	case gtfsrt.TripDescriptor_DUPLICATED:
		return "DUPLICATED"
	default:
		// UNSCHEDULED, REPLACEMENT, and DELETED all map to "SCHEDULED" here.
		// This matches the Java OBA behavior where only CANCELED, ADDED, and DUPLICATED
		// receive distinct statuses. A DELETED trip appearing as "SCHEDULED" is
		// intentional: the Java server does not expose a DELETED status to clients.
		return "SCHEDULED"
	}
}

// vehicleStatusAndPhase returns the OBA status and phase for a vehicle.
//
// Java reference: VehicleStatusServiceImpl.java (handleVehicleLocationRecord)
// onebusaway-transit-data-federation/src/main/java/org/onebusaway/transit_data_federation/impl/realtime/VehicleStatusServiceImpl.java
//
// The Java implementation does not map directly to GTFS-RT CurrentStatus values.
// Instead, it uses a simple rule: if a vehicle location record has been received,
// the trip is "in_progress"; otherwise it remains "scheduled". The phase is
// determined solely by the presence of the vehicle, not by its GTFS-RT stop status.
// Status comes from the trip's schedule relationship ("SCHEDULED", "CANCELED", "ADDED", "DUPLICATED").
// "default" is only returned when no real-time data exists at all.
func vehicleStatusAndPhase(vehicle *gtfs.Vehicle) (status string, phase string) {
	if vehicle == nil {
		// "default" matches the Java OBA behavior. In TripStatusBeanServiceImpl.getBlockLocationAsStatusBean()
		// (line 252-253), status is unconditionally set to "default" first. When no real-time data exists,
		// Java file: onebusaway-transit-data-federation/src/main/java/org/onebusaway/transit_data_federation/impl/beans/TripStatusBeanServiceImpl.java
		return "default", "scheduled"
	}

	sr := gtfsrt.TripDescriptor_SCHEDULED
	if vehicle.Trip != nil {
		sr = vehicle.Trip.ID.ScheduleRelationship
	}
	status = scheduleRelationshipStatus(sr)

	// Java sets phase to IN_PROGRESS whenever a vehicle location record is received,
	// regardless of GTFS-RT CurrentStatus — unless the trip is canceled.
	// For CANCELED trips phase is intentionally left as "" (empty string), matching
	// the Java OBA null-phase behavior for canceled trips.
	if sr != gtfsrt.TripDescriptor_CANCELED {
		phase = "in_progress"
	}

	return status, phase
}

func (ts *Trips) buildVehicleStatus(
	ctx context.Context,
	vehicle *gtfs.Vehicle,
	tripID string,
	agencyID string,
	status *models.TripStatus,
	currentTime time.Time,
) {
	if vehicle == nil || defaultStaleDetector.Check(vehicle, currentTime) {
		status.Status, status.Phase = vehicleStatusAndPhase(nil)
		return
	}

	lastUpdateTime := ts.manager.GetVehicleLastUpdateTime(vehicle)
	status.LastUpdateTime = models.NewModelTime(lastUpdateTime)

	if vehicle.Position != nil && vehicle.Position.Latitude != nil && vehicle.Position.Longitude != nil {
		actualPosition := models.Location{
			Lat: float64(*vehicle.Position.Latitude),
			Lon: float64(*vehicle.Position.Longitude),
		}
		status.LastKnownLocation = &actualPosition
		// Position is initially set to the raw GPS position; BuildTripStatus
		// refines it by projecting onto the route shape after fetching shape data.
		status.Position = actualPosition

		status.LastLocationUpdateTime = models.NewModelTime(lastUpdateTime)
	}

	if vehicle.Position != nil && vehicle.Position.Bearing != nil {
		obaOrientation := (90 - *vehicle.Position.Bearing)
		if obaOrientation < 0 {
			obaOrientation += 360
		}
		status.Orientation = float64(obaOrientation)
		status.LastKnownOrientation = float64(obaOrientation)
	}

	status.Status, status.Phase = vehicleStatusAndPhase(vehicle)

	if vehicle.Trip != nil && vehicle.Trip.ID.ID != "" {
		activeAgency := agencyID
		if vehicle.Trip.ID.ID != tripID {
			activeAgency = ts.activeTripAgencyID(ctx, vehicle.Trip.ID.ID, agencyID)
		}
		status.ActiveTripID = utils.FormCombinedID(activeAgency, vehicle.Trip.ID.ID)
	} else {
		status.ActiveTripID = utils.FormCombinedID(agencyID, tripID)
	}
}

// projectPositionWithShapePoints projects actualPos onto the nearest segment
// of the given shape, returning nil if no segment is within 200 m.
func projectPositionWithShapePoints(shapePoints []gtfs.ShapePoint, actualPos models.Location) *models.Location {
	if len(shapePoints) < 2 {
		return nil
	}

	minDistance := math.MaxFloat64
	var closestPoint models.Location

	for i := 0; i < len(shapePoints)-1; i++ {
		distance, projectedPoint := projectPointToSegment(
			actualPos.Lat, actualPos.Lon,
			shapePoints[i].Latitude, shapePoints[i].Longitude,
			shapePoints[i+1].Latitude, shapePoints[i+1].Longitude,
		)

		if distance < minDistance {
			minDistance = distance
			closestPoint = projectedPoint
		}
	}

	if minDistance <= 200 {
		return &closestPoint
	}

	return nil
}

func projectPointToSegment(px, py, x1, y1, x2, y2 float64) (float64, models.Location) {
	dist, _, projLat, projLon := shapematch.NearestOnSegment(px, py, x1, y1, x2, y2)
	return dist, models.Location{Lat: projLat, Lon: projLon}
}

// projectVehicleDistanceOnShape returns the vehicle's cumulative distance
// along the given shape polyline, projected from its lat/lon. Returns
// (0, false) when the shape is unusable or the projection is farther than
// 200m from every segment (matches the projectPositionWithShapePoints
// threshold — bus is off-route or the shape doesn't cover it).
//
// The caller decides what the "given shape" is. For tripStatus.distance
// AlongTrip on an arrivals row, the correct shape is the BLOCK's currently-
// active-trip shape (snap.ActiveTripShape), NOT the arrival's target trip.
// Projecting onto the target trip's shape gives a nonsense number when the
// vehicle is currently on a different trip in the same block — the shared
// polyline coincidence makes the projection succeed with a large-but-
// meaningless distance.
func projectVehicleDistanceOnShape(
	shapePoints []gtfs.ShapePoint,
	cumulativeDistances []float64,
	pos models.Location,
) (float64, bool) {
	if len(shapePoints) < 2 || len(cumulativeDistances) != len(shapePoints) {
		return 0, false
	}
	minDist := math.MaxFloat64
	bestIdx := -1
	bestRatio := 0.0
	for i := 0; i < len(shapePoints)-1; i++ {
		d, ratio, _, _ := shapematch.NearestOnSegment(
			pos.Lat, pos.Lon,
			shapePoints[i].Latitude, shapePoints[i].Longitude,
			shapePoints[i+1].Latitude, shapePoints[i+1].Longitude,
		)
		if d < minDist {
			minDist = d
			bestIdx = i
			bestRatio = ratio
		}
	}
	if bestIdx < 0 || minDist > 200 {
		return 0, false
	}
	segLen := cumulativeDistances[bestIdx+1] - cumulativeDistances[bestIdx]
	return cumulativeDistances[bestIdx] + bestRatio*segLen, true
}
