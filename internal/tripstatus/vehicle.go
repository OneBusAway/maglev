package tripstatus

// PROTOTYPE: copied from internal/restapi (trip_update_vehicle.go, vehicles_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// vehicles answers: which bus is running this trip?
type vehicles struct {
	manager    *internalgtfs.Manager
	clock      clock.Clock
	timetable  *timetable
	blocks     *blocks
	updates    *tripUpdates
	deviations *deviations
}

// tripUpdateVehicleHasPosition reports whether a trip update's named or assigned
// vehicle reports positions, so it is found as a position vehicle instead. Vehicle IDs
// are only unique within an agency, so a position vehicle attributed to another
// agency than tripID's is a different vehicle.
func (vs *vehicles) tripUpdateVehicleHasPosition(ctx context.Context, tripUpdate gtfs.Trip, tripID string, serviceDate time.Time) bool {
	if !namesVehicle(tripUpdate) {
		return vs.updates.preferredPositionVehicle(ctx, tripID, serviceDate) != nil
	}
	tripAgencyID, known := vs.timetable.tripAgencyID(ctx, tripID)
	if !known {
		return false
	}
	vehicle, err := vs.manager.GetVehicleByID(tripAgencyID, tripUpdate.Vehicle.ID.ID)
	return err == nil && vehicle != nil && !isTripUpdateVehicle(vehicle)
}

// positionVehicleForTrip follows the shift assignment for anonymous updates,
// rather than letting a direct trip lookup select a second bus for that record.
func (vs *vehicles) positionVehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	for _, update := range vs.manager.GetTripUpdatesForTrip(tripID) {
		if !namesVehicle(update) {
			if vehicle := vs.updates.preferredPositionVehicle(ctx, tripID, serviceDate); vehicle != nil {
				return vehicle
			}
		}
	}
	return vs.manager.GetVehicleForTrip(ctx, tripID)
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
func (vs *vehicles) vehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	vehicle := vs.positionVehicleForTrip(ctx, tripID, serviceDate)
	if vehicle != nil && !isTripUpdateVehicle(vehicle) &&
		vs.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
		if checked := vs.positionVehicleWithRecord(ctx, vehicle, serviceDate); checked != nil {
			return checked
		}
	}
	return vs.tripUpdateVehicleForTrip(ctx, tripID, serviceDate)
}

// vehicleMatchesTripRecord prevents a block-mate from replacing the vehicle
// identified by this trip's updates, including when that vehicle has expired.
func (vs *vehicles) vehicleMatchesTripRecord(ctx context.Context, vehicle *gtfs.Vehicle, tripID string, serviceDate time.Time) bool {
	if vehicle.ID == nil {
		return false
	}
	if !isTripUpdateVehicle(vehicle) && vehicle.Trip != nil && vehicle.Trip.ID.ID == tripID {
		return true
	}
	updates := vs.manager.GetTripUpdatesForTrip(tripID)
	return len(updates) == 0 || slices.ContainsFunc(updates, func(update gtfs.Trip) bool {
		return vs.updates.updateBelongsToVehicleRecord(ctx, tripUpdateForTrip{tripID: tripID, tu: update}, vehicle, serviceDate)
	})
}

// positionVehicleWithRecord applies a position vehicle's record to it, or returns
// nil when that record has expired.
func (vs *vehicles) positionVehicleWithRecord(ctx context.Context, vehicle *gtfs.Vehicle, serviceDate time.Time) *gtfs.Vehicle {
	blockUpdates := vs.updates.vehicleBlockTripUpdates(ctx, vehicle, serviceDate)
	if vs.updates.vehicleRecordExpired(blockUpdates) {
		return nil
	}
	return vehicleWithRecordStatus(vehicle, blockUpdates, serviceDate)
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
func (vs *vehicles) tripUpdateVehicleForTrip(ctx context.Context, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	if len(vs.manager.GetAllTripUpdates()) == 0 {
		return nil
	}
	blockTripIDs := vs.blocks.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	blockUpdates := vs.updates.blockTripUpdates(blockTripIDs)
	for _, blockUpdate := range blockUpdates {
		vehicle, recordUpdates := vs.vehicleFromTripUpdate(ctx, blockUpdate.tu, blockUpdate.tripID, blockUpdates, serviceDate)
		if vehicle == nil || !vs.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
			continue
		}
		if checked := vs.recordVehicleInService(ctx, vehicle, tripRecord{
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
func (vs *vehicles) recordVehicleInService(ctx context.Context, vehicle *gtfs.Vehicle, record tripRecord) *gtfs.Vehicle {
	if runsOwnSchedule(vehicle) {
		return vehicle
	}
	deviation, _, discarded := vs.deviations.recordDeviation(ctx, record.blockUpdates, record.serviceDate, record.recordTime)
	if discarded {
		return nil
	}
	scheduleTime := record.recordTime.Add(-time.Duration(deviation) * time.Second)
	snap := vs.blocks.computeScheduledBlockSnapshot(ctx, record.tripID, scheduleTime, record.serviceDate)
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
func (vs *vehicles) tripUpdateVehicleServiceDate(ctx context.Context, tripID string, at time.Time, location *time.Location) servicedate.Date {
	date, _ := vs.tripUpdateVehicleOnServiceDate(ctx, tripID, at, location)
	return date
}

// tripUpdateVehicleOnServiceDate returns tripUpdateVehicleServiceDate's date
// together with the vehicle built for it, or nil when neither date builds one,
// so a caller that needs both builds the vehicle once.
func (vs *vehicles) tripUpdateVehicleOnServiceDate(ctx context.Context, tripID string, at time.Time, location *time.Location) (servicedate.Date, *gtfs.Vehicle) {
	today := servicedate.Of(at)
	if vehicle := vs.tripUpdateVehicleForTrip(ctx, tripID, today.Midnight(location)); vehicle != nil {
		return today, vehicle
	}
	yesterday := today.AddDays(-1)
	if vehicle := vs.tripUpdateVehicleForTrip(ctx, tripID, yesterday.Midnight(location)); vehicle != nil {
		return yesterday, vehicle
	}
	return today, nil
}

// requestedVehicleForTrip applies record checks and matches the explicit ID.
// A position vehicle can be selected by ID when the automatic lookup finds
// another one, as can happen with multiple vehicles on a frequency trip.
func (vs *vehicles) requestedVehicleForTrip(ctx context.Context, requestedID, agencyID, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	vehicle := vs.vehicleForTrip(ctx, tripID, serviceDate)
	if vehicle == nil || vehicle.ID == nil || vehicle.Trip == nil || responseVehicleID(agencyID, vehicle) != requestedID {
		return vs.requestedPositionVehicle(ctx, requestedID, agencyID, tripID, serviceDate)
	}
	if !isTripUpdateVehicle(vehicle) && !vs.positionMatchesRequestedTrip(ctx, vehicle, tripID, serviceDate) {
		return nil
	}
	return vehicle
}

// requestedPositionVehicle finds an eligible position vehicle by its
// agency-qualified ID and applies its record, or returns nil. The ID is read after
// agencyID's prefix, since an agency ID can itself contain an underscore.
func (vs *vehicles) requestedPositionVehicle(ctx context.Context, requestedID, agencyID, tripID string, serviceDate time.Time) *gtfs.Vehicle {
	rawVehicleID, hasAgencyPrefix := strings.CutPrefix(requestedID, agencyID+"_")
	if !hasAgencyPrefix {
		return nil
	}
	vehicle, err := vs.manager.GetVehicleByID(agencyID, rawVehicleID)
	if err != nil || vehicle == nil || vehicle.Trip == nil || isTripUpdateVehicle(vehicle) {
		return nil
	}
	if !vs.positionMatchesRequestedTrip(ctx, vehicle, tripID, serviceDate) ||
		!vs.vehicleMatchesTripRecord(ctx, vehicle, tripID, serviceDate) {
		return nil
	}
	return vs.positionVehicleWithRecord(ctx, vehicle, serviceDate)
}

func (vs *vehicles) positionMatchesRequestedTrip(ctx context.Context, vehicle *gtfs.Vehicle, tripID string, serviceDate time.Time) bool {
	reportedTripID := vehicle.Trip.ID.ID
	if reportedTripID == tripID {
		return true
	}
	if runsOwnSchedule(vehicle) || !tripUpdateOnServiceDate(*vehicle.Trip, serviceDate) {
		return false
	}
	shiftTripIDs, resolved := vs.blocks.loadBlockShiftTripIDs(ctx, tripID, serviceDate)
	return resolved && slices.Contains(shiftTripIDs, tripID) && slices.Contains(shiftTripIDs, reportedTripID)
}

func (vs *vehicles) vehicleFromTripUpdate(ctx context.Context, tripUpdate gtfs.Trip, tripID string, blockUpdates []tripUpdateForTrip, serviceDate time.Time) (*gtfs.Vehicle, []tripUpdateForTrip) {
	if !tripUpdateOnServiceDate(tripUpdate, serviceDate) || vs.tripUpdateVehicleHasPosition(ctx, tripUpdate, tripID, serviceDate) {
		return nil, nil
	}
	vehicleID := vs.tripUpdateVehicleID(ctx, tripUpdate, tripID)
	if vehicleID == nil {
		return nil, nil
	}
	vehicle := &gtfs.Vehicle{ID: vehicleID, Trip: &tripUpdate}
	recordUpdates := vs.updates.vehicleRecordUpdates(ctx, blockUpdates, vehicle, serviceDate)
	if vs.updates.vehicleRecordExpired(recordUpdates) {
		return nil, nil
	}
	recordTime, hasTime := blockRecordTime(recordUpdates)
	if !hasTime {
		recordTime = vs.clock.Now()
	}
	if !vs.blockRunsNear(ctx, tripID, recordTime, serviceDate) {
		return nil, nil
	}
	vehicle.Timestamp = &recordTime
	return vehicle, recordUpdates
}

// tripUpdateVehicleID returns the vehicle a trip update names. Java's record uses
// the block's ID when it names none (GtfsRealtimeTripLibrary.java:556-559).
func (vs *vehicles) tripUpdateVehicleID(ctx context.Context, tripUpdate gtfs.Trip, tripID string) *gtfs.VehicleID {
	if namesVehicle(tripUpdate) {
		return tripUpdate.Vehicle.ID
	}
	trip, err := vs.manager.GtfsDB.Queries.GetTrip(ctx, tripID)
	if err != nil {
		return nil
	}
	blockID := nulls.StringOrEmpty(trip.BlockID)
	if blockID == "" {
		return nil
	}
	return &gtfs.VehicleID{ID: blockID}
}

// blockRunsNear reports whether the trip's block is scheduled to run within
// tripUpdateVehicleBlockWindow of recordTime.
func (vs *vehicles) blockRunsNear(ctx context.Context, tripID string, recordTime, serviceDate time.Time) bool {
	snap := vs.blocks.computeScheduledBlockSnapshot(ctx, tripID, recordTime, serviceDate)
	if snap == nil {
		return false
	}
	recordSeconds := utils.CalculateSecondsSinceServiceDate(recordTime, serviceDate)
	window := int64(tripUpdateVehicleBlockWindow.Seconds())
	blockStart := snap.Stops[0].ArrivalSeconds
	blockEnd := snap.Stops[len(snap.Stops)-1].DepartureSeconds
	return recordSeconds >= blockStart-window && recordSeconds <= blockEnd+window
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
