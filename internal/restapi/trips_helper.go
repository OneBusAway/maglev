package restapi

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// tripStatusExtras carries what BuildTripStatus resolved on the way to the
// status, so a caller needing the same values does not query for them again.
//
// snapshot may be nil (no live vehicle, no in-range block, etc.); callers
// should handle that case.
type tripStatusExtras struct {
	snapshot   *scheduledBlockSnapshot
	situations []situationRef
	// deviationResolved reports that status.ScheduleDeviation came from a
	// TripUpdate inside Java's blockNotActive window. A vehicle position
	// alone does not resolve a deviation.
	deviationResolved bool
	// recordDiscarded reports that the TripUpdate's deviation exceeded one
	// hour, so Java drops the VehicleLocationRecord and predicted stays false.
	recordDiscarded bool
	// blockTripIDs are the block's trips in start order, from which Java
	// builds its per-stop deviation samples.
	blockTripIDs  []string
	recordUpdates []tripUpdateForTrip
	recordKey     deviationRecordKey
	// tripBlockSequence is the queried trip's position in its block. It can
	// differ from status.BlockTripSequence, which follows the active trip.
	tripBlockSequence int
	// record is the vehicle's trip-update record, resolved once per status so
	// every step reads the same expiry decision.
	record vehicleRecord
}

// applyVehicleRecordUpdateTime reports the record's time on an arrival. Java's
// arrival reads it from the same record as its trip status.
func applyVehicleRecordUpdateTime(arrival *models.ArrivalAndDeparture, status *models.TripStatus, extras *tripStatusExtras) {
	if status != nil && extras != nil && extras.record.present {
		arrival.LastUpdateTime = status.LastUpdateTime
	}
}

// tripStatusInput holds what the steps of building one trip status read.
type tripStatusInput struct {
	agencyID string
	// tripID is the queried trip.
	tripID string
	// dbTripID is the trip whose schedule data the status reads: the vehicle's
	// active trip when the database has it, else tripID.
	dbTripID    string
	vehicle     *gtfs.Vehicle
	serviceDate time.Time
	currentTime time.Time
}

// preparedTripStatus holds the vehicle record and deviation used for both
// arrival predictions and the finished trip status.
type preparedTripStatus struct {
	input  tripStatusInput
	status *models.TripStatus
	extras tripStatusExtras
	err    error
}

// activeTripAgencyID returns the agency that owns bareTripID in the static
// GTFS (the agency of its route). That is the agency references emit the trip
// under, so combined active-trip IDs built with it always resolve — matching
// Java, which sets activeTripId from the active TripBean's own agency
// (BeanFactoryV2.getTripStatus). Falls back to fallbackAgency when the trip
// or its route is unknown.
func (api *RestAPI) activeTripAgencyID(ctx context.Context, bareTripID, fallbackAgency string) string {
	memo := api.GtfsManager.GtfsDB.Queries.Memo(ctx)
	trip, err := memo.GetTrip(ctx, bareTripID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Debug("failed to query trip for active trip agency", "trip_id", bareTripID, "error", err)
		}
		return fallbackAgency
	}
	route, err := memo.GetRoute(ctx, trip.RouteID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Debug("failed to query route for active trip agency", "route_id", trip.RouteID, "error", err)
		}
		return fallbackAgency
	}
	return route.AgencyID
}

// BuildTripStatus builds a TripStatus for the given trip.
//
// Pass a non-nil vehicle when it is already known (e.g. DUPLICATED trips, or when
// the caller has already looked up the vehicle). A supplied position-reporting
// vehicle remains usable after its trip-update record expires; a trip-update-only
// vehicle still requires a live record. Pass nil to apply automatic record-based
// retention via vehicleForTrip. A failed lookup is logged and the status is
// built without a vehicle, so one list entry degrades instead of losing its
// whole status. Single-item endpoints look the vehicle up themselves and fail.
//
// tripID is used for DB lookups (stop times, shapes, block sequence). For DUPLICATED
// trips whose synthetic ActiveTripID has no DB entry, set tripID to the base/static
// trip ID so the correct schedule data is used.
//
// It also returns the intermediate results it built along the way. Callers
// needing per-stop block metrics (distanceFromStop, numberOfStopsAway) or the
// trip's situations should reuse those instead of resolving them a second time —
// the amplification matters for the plural arrivals-and-departures endpoint
// which is called per-arrival-row across wide time windows.
//
// freqMap supplies batch-fetched frequency rows, avoiding a per-call query.
func (api *RestAPI) BuildTripStatus(
	ctx context.Context,
	agencyID, tripID string,
	vehicle *gtfs.Vehicle,
	serviceDate time.Time,
	currentTime time.Time,
	freqMap map[string][]gtfsdb.Frequency,
) (*models.TripStatus, *tripStatusExtras, error) {
	if vehicle == nil {
		var err error
		vehicle, err = api.vehicleForTrip(ctx, tripID, serviceDate)
		if err != nil {
			logQueryError(logging.ForComponent(ctx, "http_server").With("tripID", tripID),
				"vehicle lookup failed for trip status", err)
		}
	} else {
		checked := api.positionVehicleWithRecord(ctx, vehicle, serviceDate)
		if checked != nil || isTripUpdateVehicle(vehicle) {
			vehicle = checked
		}
	}
	return api.buildTripStatusForVehicle(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, freqMap)
}

// buildTripStatusForVehicle builds status from the caller's vehicle selection
// after any record checks. A nil vehicle means the lookup found no vehicle.
func (api *RestAPI) buildTripStatusForVehicle(
	ctx context.Context,
	agencyID, tripID string,
	vehicle *gtfs.Vehicle,
	serviceDate time.Time,
	currentTime time.Time,
	freqMap map[string][]gtfsdb.Frequency,
) (*models.TripStatus, *tripStatusExtras, error) {
	prepared := api.prepareTripStatus(ctx, tripStatusInput{
		agencyID: agencyID, tripID: tripID, vehicle: vehicle, serviceDate: serviceDate, currentTime: currentTime,
	}, freqMap)
	return api.completeTripStatus(ctx, prepared)
}

func (api *RestAPI) prepareTripStatus(ctx context.Context, input tripStatusInput, freqMap map[string][]gtfsdb.Frequency) *preparedTripStatus {
	status := models.NewTripStatus()
	status.ActiveTripID = utils.FormCombinedID(input.agencyID, input.tripID)
	status.ServiceDate = models.NewModelTime(servicedate.Of(input.serviceDate).Midnight(input.serviceDate.Location()))
	prepared := &preparedTripStatus{input: input, status: status}
	applyVehicleDescriptorFields(status, input.agencyID, input.vehicle)
	api.BuildVehicleStatus(ctx, input.vehicle, input.tripID, input.agencyID, status, input.currentTime)

	// Frequencies are reported even for CANCELED trips, so resolve the DB
	// trip ID before the early-return.
	_, activeTripRawID, err := utils.ExtractAgencyIDAndCodeID(status.ActiveTripID)
	if err != nil {
		prepared.err = err
		return prepared
	}
	input.dbTripID = api.statusLookupTripID(ctx, activeTripRawID, input.tripID)
	prepared.input = input

	// Reuse the batch-fetched frequencies when supplied; single-entry handlers
	// fall back to a per-trip query.
	frequency, freqErr := api.frequencyForEntry(ctx, freqMap, input.dbTripID, input.serviceDate, input.currentTime)
	if freqErr != nil {
		prepared.err = freqErr
		return prepared
	}
	status.Frequency = frequency
	api.applyVehicleRecord(ctx, status, &prepared.extras, input)

	// Cancellation itself is real-time information.
	if status.Status == "CANCELED" {
		vehicleHasRealtime := input.vehicle != nil && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
		status.Predicted = prepared.extras.record.present || vehicleHasRealtime
		status.Scheduled = !status.Predicted
		return prepared
	}

	api.applyBlockDeviation(ctx, status, &prepared.extras, input)
	return prepared
}

func (api *RestAPI) completeTripStatus(ctx context.Context, prepared *preparedTripStatus) (*models.TripStatus, *tripStatusExtras, error) {
	status, extras, input := prepared.status, &prepared.extras, prepared.input
	extras.situations = api.situationRefsForTrip(ctx, input.tripID)
	status.SituationIDs = situationIDsFromRefs(extras.situations)
	extras.tripBlockSequence = api.calculateBlockTripSequence(ctx, input.tripID, input.serviceDate)
	if extras.tripBlockSequence > 0 {
		status.BlockTripSequence = extras.tripBlockSequence
	}
	if prepared.err != nil || status.Status == "CANCELED" {
		return status, extras, prepared.err
	}

	scheduleDeviation := status.ScheduleDeviation
	stopTimes := api.statusStopTimes(ctx, input.dbTripID)
	api.applyStatusStops(ctx, status, input, stopTimes, scheduleDeviation)

	shapeRows := api.statusShapeRows(ctx, input.dbTripID)
	// Snap is built from BLOCK trip data (loadBlockTripData + emitBlockStops
	// with per-block-trip haversine fallback), so it does not require the
	// target trip's own shape. Computing it outside the target-shape gate
	// means shapeless feeds still get ActiveTripID, ScheduledDistanceAlong
	// Trip, and, most importantly, the snap that callers reuse for
	// metricsForStop, which drives numberOfStopsAway / distanceFromStop.
	//
	// Apply the same schedule-deviation shift the live-vehicle branch
	// below uses. Trip updates without vehicle positions are common;
	// without this shift the response would self-contradict, publishing
	// scheduleDeviation while placing the bus at its on-schedule position.
	// With no real-time trip update, scheduleDeviation is 0 and the shift
	// is a no-op.
	var snap *scheduledBlockSnapshot
	if len(stopTimes) > 0 {
		snap = api.statusBlockSnapshot(ctx, status, input, extras.record, scheduleDeviation)
	}
	api.applySnapshotToStatus(ctx, status, extras, input, snap)
	api.applyShapeToStatus(ctx, status, input, snap, shapeRows, stopTimes)

	extras.snapshot = snap
	return status, extras, nil
}

// applyVehicleDescriptorFields copies the vehicle's ID and occupancy to the status.
func applyVehicleDescriptorFields(status *models.TripStatus, agencyID string, vehicle *gtfs.Vehicle) {
	if vehicle == nil {
		return
	}
	if vehicle.ID != nil {
		// The OBA spec requires the combined {agencyId}_{vehicleId} form
		// here, apart from the raw IDs responseVehicleID describes. See the
		// vehicleId field on arrival-and-departure-for-stop,
		// arrivals-and-departures-for-stop, and trip-details.
		status.VehicleID = responseVehicleID(agencyID, vehicle)
	}
	if vehicle.OccupancyStatus != nil {
		status.OccupancyStatus = vehicle.OccupancyStatus.String()
	}
	// NOTE: GTFS-RT OccupancyPercentage (0-100%) has no direct equivalent in the
	// OBA TripStatus schema. The Java OBA server populates occupancyCapacity from
	// agency-provided vehicle capacity data, not from GTFS-RT percentages.
	// We intentionally leave OccupancyCapacity at its zero value (0) here, as GTFS-RT OccupancyPercentage has no direct mapping to OBA's capacity-based model.
	// See: TripStatusBeanServiceImpl.java in onebusaway-transit-data-federation.
}

// statusLookupTripID determines which trip ID to use for DB lookups (stop times,
// shapes, etc.). Usually activeTripRawID (which may differ from tripID when a
// vehicle is reassigned to a different trip in the same block). For DUPLICATED
// trips, activeTripRawID may be a synthetic ID not in the DB, so fall back to tripID.
func (api *RestAPI) statusLookupTripID(ctx context.Context, activeTripRawID, tripID string) string {
	if activeTripRawID == tripID {
		return activeTripRawID
	}
	_, lookupErr := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, activeTripRawID)
	if lookupErr == nil {
		return activeTripRawID
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		slog.Warn("BuildTripStatus: failed to resolve active trip ID, falling back to trip ID",
			slog.String("active_trip_id", activeTripRawID),
			slog.String("trip_id", tripID),
			slog.String("error", lookupErr.Error()))
	}
	return tripID
}

// applyVehicleRecord treats a fresh trip-update record as live even when its GPS
// fix is stale. BuildVehicleStatus still excludes stale coordinates and location
// timestamps; record freshness must not revive those fields.
func (api *RestAPI) applyVehicleRecord(ctx context.Context, status *models.TripStatus, extras *tripStatusExtras, input tripStatusInput) {
	extras.blockTripIDs = api.blockShiftTripIDsSortedByStartTime(ctx, input.dbTripID, input.serviceDate)
	extras.record = api.resolveVehicleRecord(ctx, input.vehicle, extras.blockTripIDs, input.serviceDate)
	if extras.record.present {
		status.LastUpdateTime = models.NewModelTime(extras.record.time)
		status.Status, status.Phase = GetVehicleStatusAndPhase(input.vehicle)
	}
}

// applyBlockDeviation sets the status's deviation and predicted flag from the
// block's trip updates.
func (api *RestAPI) applyBlockDeviation(ctx context.Context, status *models.TripStatus, extras *tripStatusExtras, input tripStatusInput) {
	// Mirror Java's applyTripUpdatesToRecord: iterate all block trips in
	// start-time order; last trip-level delay wins (Java overwrites
	// best.scheduleDeviation unconditionally each time a trip-level delay is
	// seen). This is what makes the published `scheduleDeviation` match Java's.
	//
	// blockShiftTripIDsSortedByStartTime applies the same
	// keepShiftContainingTrip split that the snapshot path uses. Without it,
	// feeds that reuse one block_id across an entire day (many physical
	// buses under one block) leak the last shift's delay into the first
	// shift's scheduleDeviation, and status.ScheduleDeviation flows onward
	// into effectiveTime / stop-offset math for every arrival on this trip.
	updates, scheduleDeviation, hasRealtimeTripUpdate, discarded := api.statusRecordDeviation(ctx, input, extras.blockTripIDs)

	if hasRealtimeTripUpdate {
		status.ScheduleDeviation = scheduleDeviation
	}
	extras.deviationResolved = hasRealtimeTripUpdate
	extras.recordDiscarded = discarded
	extras.recordUpdates = updates
	extras.recordKey = deviationRecordKey{agencyID: input.agencyID, tripID: input.dbTripID}
	if input.vehicle != nil && input.vehicle.ID != nil {
		extras.recordKey.vehicleID = input.vehicle.ID.ID
		if input.vehicle.Trip != nil {
			extras.recordKey.tripID = input.vehicle.Trip.ID.ID
		}
	}

	hasVehicleRealtimeData := input.vehicle != nil && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
	if discarded {
		status.SetPredicted(false)
	} else {
		status.SetPredicted(extras.record.present || hasVehicleRealtimeData || hasRealtimeTripUpdate)
	}
}

// statusRecordDeviation is the deviation applyBlockDeviation publishes, and the
// decision stopTimeInArrivalWindow uses to drop a row. ADDED and DUPLICATED
// vehicles leave the static block, so Java does not apply blockNotActive to
// them (GtfsRealtimeSource.handleCombinedUpdates). recordDeviation has already
// dropped a deviation past one hour, so this only keeps the predicted flag.
// Java would also keep the 90 minutes.
func (api *RestAPI) statusRecordDeviation(ctx context.Context, input tripStatusInput, blockTripIDs []string) (updates []tripUpdateForTrip, deviation int, ok, discarded bool) {
	updates = api.statusRecordUpdates(ctx, input, blockTripIDs)
	deviation, ok, discarded = api.recordDeviation(ctx, updates, input.serviceDate, input.currentTime)
	if runsOwnSchedule(input.vehicle) {
		discarded = false
	}
	return updates, deviation, ok, discarded
}

// statusRecordUpdates uses one vehicle's fresh record. Without a vehicle there
// is no identity connecting other block trips' updates to this trip.
func (api *RestAPI) statusRecordUpdates(ctx context.Context, input tripStatusInput, blockTripIDs []string) []tripUpdateForTrip {
	var updates []tripUpdateForTrip
	if input.vehicle == nil {
		updates = api.blockTripUpdates([]string{input.dbTripID})
	} else {
		updates = api.vehicleRecordUpdates(ctx, api.blockTripUpdates(blockTripIDs), input.vehicle, input.serviceDate)
	}
	updates = slices.DeleteFunc(updates, func(update tripUpdateForTrip) bool {
		return !api.realtimeOnServiceDate(ctx, update.tu, update.tu.Timestamp, input.serviceDate)
	})
	if api.vehicleRecordExpired(updates) {
		return nil
	}
	return updates
}

// statusStopTimes returns the trip's stop times. A failed query logs and returns
// none, so the status falls back to what it can report without them.
func (api *RestAPI) statusStopTimes(ctx context.Context, dbTripID string) []gtfsdb.StopTime {
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get stop times",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return stopTimes
}

// statusShapeRows returns the trip's shape points. A failed query logs and
// returns none, so the status falls back to what it can report without them.
func (api *RestAPI) statusShapeRows(ctx context.Context, dbTripID string) []gtfsdb.GetShapePointsByTripIDRow {
	shapeRows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get shape points",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return shapeRows
}

// applyStatusStops sets the status's closest and next stops from the vehicle or
// its schedule.
func (api *RestAPI) applyStatusStops(
	ctx context.Context,
	status *models.TripStatus,
	input tripStatusInput,
	stopTimes []gtfsdb.StopTime,
	scheduleDeviation int,
) {
	if len(stopTimes) > 0 {
		stopTimesPtrs := make([]*gtfsdb.StopTime, len(stopTimes))
		for i := range stopTimes {
			stopTimesPtrs[i] = &stopTimes[i]
		}
		closestStopID, closestOffset, nextStopID, nextOffset := api.findStatusStops(ctx, input, stopTimesPtrs, scheduleDeviation)
		if closestStopID != "" {
			status.ClosestStop = utils.FormCombinedID(input.agencyID, closestStopID)
			status.ClosestStopTimeOffset = closestOffset
		}
		if nextStopID != "" {
			status.NextStop = utils.FormCombinedID(input.agencyID, nextStopID)
			status.NextStopTimeOffset = nextOffset
		}
	}

	if status.ClosestStop == "" || status.NextStop == "" {
		api.fillStopsFromSchedule(ctx, status, input.dbTripID, input.currentTime, input.serviceDate, input.agencyID, stopTimes)
	}
}

// findStatusStops picks the closest and next stops: from the feed when the vehicle
// reports a position, else from the schedule shifted by the trip update's delays.
func (api *RestAPI) findStatusStops(
	ctx context.Context,
	input tripStatusInput,
	stopTimesPtrs []*gtfsdb.StopTime,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	vehicle := input.vehicle
	if vehicle != nil && vehicle.Position != nil {
		return api.findStatusStopsForPosition(ctx, input, stopTimesPtrs, scheduleDeviation)
	}
	stopDelays := api.GetStopDelaysFromTripUpdates(input.dbTripID, stopTimesPtrs)
	closestStopID, closestOffset = findClosestStopByTimeWithDelays(input.currentTime, input.serviceDate, stopTimesPtrs, stopDelays)
	nextStopID, nextOffset = findNextStopByTimeWithDelays(input.currentTime, input.serviceDate, stopTimesPtrs, stopDelays)
	return closestStopID, closestOffset, nextStopID, nextOffset
}

// findStatusStopsForPosition picks the closest and next stops for a vehicle with a
// position, from the stop or sequence it reports when it has one. The sequence is
// used when it names the reported stop, because a trip can visit a stop twice.
func (api *RestAPI) findStatusStopsForPosition(
	ctx context.Context,
	input tripStatusInput,
	stopTimesPtrs []*gtfsdb.StopTime,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	vehicle, currentTime, serviceDate := input.vehicle, input.currentTime, input.serviceDate
	if vehicle.StopID != nil && *vehicle.StopID != "" && !sequenceNamesStop(vehicle, stopTimesPtrs) {
		closestStopID = *vehicle.StopID
		closestOffset = api.calculateOffsetForStop(closestStopID, stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
		isStoppedAt := vehicle.CurrentStatus != nil && *vehicle.CurrentStatus == gtfs.CurrentStatus(1)
		if !isStoppedAt {
			return closestStopID, closestOffset, closestStopID, closestOffset
		}
		nextStopID, nextOffset = api.findNextStopAfter(closestStopID, stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
		return closestStopID, closestOffset, nextStopID, nextOffset
	}
	if vehicle.CurrentStopSequence != nil {
		closestStopID, closestOffset = api.findClosestStopBySequence(
			stopTimesPtrs, *vehicle.CurrentStopSequence, currentTime, serviceDate, scheduleDeviation,
		)
		nextStopID, nextOffset = api.findNextStopBySequence(
			ctx, stopTimesPtrs, *vehicle.CurrentStopSequence, currentTime, serviceDate, scheduleDeviation, vehicle, input.dbTripID,
		)
		return closestStopID, closestOffset, nextStopID, nextOffset
	}
	return api.findStopsByScheduleDeviation(stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
}

// sequenceNamesStop reports whether the vehicle's current_stop_sequence and
// stop_id name the same stop time.
func sequenceNamesStop(vehicle *gtfs.Vehicle, stopTimes []*gtfsdb.StopTime) bool {
	return vehicle.CurrentStopSequence != nil && slices.ContainsFunc(stopTimes, func(st *gtfsdb.StopTime) bool {
		return st.StopID == *vehicle.StopID && uint32(st.StopSequence) == *vehicle.CurrentStopSequence
	})
}

// snapshotLocatesActiveTrip reports whether the snapshot places the block on a
// trip. Mirrors Java's null-BlockLocation semantics
// (ScheduledBlockLocationServiceImpl.java:241-244): past the shift's last stop
// Java returns null and the arrivals bean leaves tripStatus position fields at
// their defaults. Before its first stop, statusBlockSnapshot has already held
// the block there.
func snapshotLocatesActiveTrip(snap *scheduledBlockSnapshot) bool {
	return snap != nil && snap.ActiveTripID != "" && snap.InRange
}

// applySnapshotToStatus sets the snapshot-derived status fields, which don't
// depend on the target trip's shape.
func (api *RestAPI) applySnapshotToStatus(
	ctx context.Context,
	status *models.TripStatus,
	extras *tripStatusExtras,
	input tripStatusInput,
	snap *scheduledBlockSnapshot,
) {
	if !snapshotLocatesActiveTrip(snap) {
		return
	}
	activeAgency := input.agencyID
	if snap.ActiveTripID != input.tripID {
		activeAgency = api.activeTripAgencyID(ctx, snap.ActiveTripID, input.agencyID)
		// Java's TripStatusBeanServiceImpl reports the active trip's sequence.
		status.BlockTripSequence = api.activeTripBlockSequence(ctx, snap.ActiveTripID, input.serviceDate)
	}
	status.ActiveTripID = utils.FormCombinedID(activeAgency, snap.ActiveTripID)
	status.ScheduledDistanceAlongTrip = snap.ActiveTripScheduledDistance
	if snap.ActiveTripTotalDistance > 0 {
		status.TotalDistanceAlongTrip = snap.ActiveTripTotalDistance
	}
	applySnapshotDistanceAlongTrip(status, extras, input, snap)
}

// applySnapshotDistanceAlongTrip sets distanceAlongTrip, a distinct field from
// scheduledDistanceAlongTrip per the OBA spec: the former is where the vehicle
// ACTUALLY is (from live GPS), the latter is where the schedule expects it to
// be. Java derives it from blockLocation.getDistanceAlongBlock() minus
// activeBlockTrip.getDistanceAlongBlock(), a live-position value pulled from the
// RT record.
//
// The correct implementation requires block-cumulative shape projection (concat
// every block-trip's polyline; project vehicle GPS onto the full assembly;
// subtract active-trip block offset). See
// summary/distance-along-shape-library-port.md, the tracked followup.
//
// A vehicle with a trip-update record always reports the scheduled distance,
// since Java's record fixes its position, and leaves LastKnownDistanceAlongTrip
// unset. Without a record, we produce a best-effort value in two tiers:
//
//  1. When snap's distance-picked active trip matches the vehicle's RT-declared
//     trip, snap.ActiveTripShape IS the vehicle's shape, so projecting the
//     vehicle's GPS onto it gives the true live position within that trip. This
//     is the correct GPS-derived value that distinguishes distanceAlongTrip from
//     scheduledDistanceAlongTrip.
//
//  2. When they don't match, projecting onto ActiveTripShape can produce
//     catastrophic errors (a loop-route vehicle 21km along the block matches
//     near a trip-start segment on a different trip's shape, yielding ~11m). Fall
//     back to the schedule value, which collapses the two fields into one number
//     but is never wildly wrong.
//
// Both are gated on the shift check to match Java's per-BlockInstance semantics.
func applySnapshotDistanceAlongTrip(status *models.TripStatus, extras *tripStatusExtras, input tripStatusInput, snap *scheduledBlockSnapshot) {
	vehicle := input.vehicle
	if vehicle == nil || vehicle.Trip == nil || snap.ShiftTripIDs == nil {
		return
	}
	_, sameShift := snap.ShiftTripIDs[vehicle.Trip.ID.ID]
	_, arrivalInShift := snap.ShiftTripIDs[input.tripID]
	if !sameShift || !arrivalInShift {
		return
	}
	if extras.record.present {
		status.DistanceAlongTrip = snap.ActiveTripScheduledDistance
		return
	}
	if distance, ok := liveVehicleDistanceOnSnapshot(input, snap); ok {
		status.DistanceAlongTrip = distance
		status.LastKnownDistanceAlongTrip = distance
		return
	}
	status.DistanceAlongTrip = snap.ActiveTripScheduledDistance
}

// liveVehicleDistanceOnSnapshot projects the vehicle's GPS onto the active trip's
// shape. A stale vehicle's GPS position is stale by definition; treating it as live
// would mint a distanceAlongTrip from a position the vehicle occupied minutes/hours
// ago. Gating the projection on freshness matches the gate on status.Predicted.
func liveVehicleDistanceOnSnapshot(input tripStatusInput, snap *scheduledBlockSnapshot) (float64, bool) {
	vehicle := input.vehicle
	isLiveOnActiveTrip := vehicleHasCoordinates(vehicle) &&
		snap.ActiveTripID == vehicle.Trip.ID.ID &&
		!defaultStaleDetector.Check(vehicle, input.currentTime)
	if !isLiveOnActiveTrip {
		return 0, false
	}
	gpsPos := models.Location{
		Lat: float64(*vehicle.Position.Latitude),
		Lon: float64(*vehicle.Position.Longitude),
	}
	return projectVehicleDistanceOnShape(snap.ActiveTripShape, snap.ActiveTripCumulativeDistances, gpsPos)
}

func vehicleHasCoordinates(vehicle *gtfs.Vehicle) bool {
	return vehicle != nil && vehicle.Position != nil &&
		vehicle.Position.Latitude != nil && vehicle.Position.Longitude != nil
}

// vehicleHasLiveCoordinates reports whether the vehicle sent coordinates recent
// enough to place it. A stale vehicle counts as absent, as Java drops its record.
func vehicleHasLiveCoordinates(input tripStatusInput) bool {
	return vehicleHasCoordinates(input.vehicle) && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
}

// applyShapeToStatus does the target-shape-dependent work: TotalDistanceAlongTrip
// default, live-vehicle position projection onto target's shape, orientation
// inference, and within-target interpolation fallback.
func (api *RestAPI) applyShapeToStatus(
	ctx context.Context,
	status *models.TripStatus,
	input tripStatusInput,
	snap *scheduledBlockSnapshot,
	shapeRows []gtfsdb.GetShapePointsByTripIDRow,
	stopTimes []gtfsdb.StopTime,
) {
	if len(shapeRows) <= 1 {
		// A trip with no shape still gets the block's scheduled position,
		// between stops when no block trip has a shape either.
		if !vehicleHasLiveCoordinates(input) {
			applySnapshotPosition(status, snap)
		}
		return
	}
	shapePoints := shapeRowsToPoints(shapeRows)
	cumulativeDistances := preCalculateCumulativeDistances(shapePoints)
	// Snap's ActiveTripTotalDistance takes precedence; only fall back to target's
	// shape total when snap didn't provide one.
	if status.TotalDistanceAlongTrip == 0 {
		status.TotalDistanceAlongTrip = cumulativeDistances[len(cumulativeDistances)-1]
	}

	switch {
	case vehicleHasLiveCoordinates(input):
		applyVehiclePositionOnShape(status, input.vehicle, shapePoints)
	case snapshotLocatesActiveTrip(snap):
		applySnapshotPosition(status, snap)
	case len(stopTimes) > 0:
		// currentTime is outside the shift's schedule, so fall back to
		// within-target interpolation so position / orientation are not
		// (0, 0). scheduledDistanceAlongTrip stays at its default; Java
		// leaves it unset in this case too.
		api.applyScheduledTripPositionToStatus(
			ctx, status, stopTimes, shapePoints, cumulativeDistances, input.currentTime, input.serviceDate,
		)
	}
}

// applyVehiclePositionOnShape snaps the vehicle's reported location to the shape.
// If the feed does not provide a bearing, it infers orientation from the heading
// of the closest shape segment at the vehicle's position.
func applyVehiclePositionOnShape(status *models.TripStatus, vehicle *gtfs.Vehicle, shapePoints []gtfs.ShapePoint) {
	if status.LastKnownLocation == nil {
		return
	}
	actualPosition := *status.LastKnownLocation
	if projected := projectPositionWithShapePoints(shapePoints, actualPosition); projected != nil {
		status.Position = *projected
	}
	if vehicle.Position.Bearing != nil {
		return
	}
	if inferred := inferOrientationFromShape(actualPosition.Lat, actualPosition.Lon, shapePoints); inferred >= 0 {
		status.Orientation = inferred
		status.LastKnownOrientation = inferred
	}
}

// applySnapshotPosition places a bus with no live vehicle at the block's
// scheduled position: along the active trip's shape, else between stops.
func applySnapshotPosition(status *models.TripStatus, snap *scheduledBlockSnapshot) {
	position, orientation := snap.scheduledPosition()
	if position == nil {
		return
	}
	status.Position = *position
	if orientation >= 0 {
		status.Orientation = orientation
	}
}

// frequencyForEntry returns the frequency row whose window contains
// currentTime (earliest when none matches), from freqMap or a per-trip
// fallback query. Empty results yield nil; DB errors propagate.
func (api *RestAPI) frequencyForEntry(ctx context.Context, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceDate, currentTime time.Time) (*models.Frequency, error) {
	freqs, ok := freqMap[tripID]
	if !ok {
		rows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
		if err != nil {
			return nil, err
		}
		freqs = rows
		if freqMap != nil {
			freqMap[tripID] = rows
		}
	}
	if len(freqs) == 0 {
		return nil, nil
	}
	converted := models.NewFrequencyFromDB(*selectFrequency(freqs, serviceDate, currentTime), serviceDate)
	return &converted, nil
}

// selectFrequency returns the row whose [start_time, end_time) window
// contains effectiveTime, falling back to freqs[0].
func selectFrequency(freqs []gtfsdb.Frequency, serviceDate, effectiveTime time.Time) *gtfsdb.Frequency {
	return selectFrequencyFromStart(freqs, servicedate.OffsetBase(serviceDate), effectiveTime)
}

// selectFrequencyFromStart is selectFrequency with the windows measured from serviceStart.
// When window bounds (before, after) are supplied, it falls back to interval overlap
// before choosing the closest entry.
func selectFrequencyFromStart(freqs []gtfsdb.Frequency, serviceStart, effectiveTime time.Time, window ...time.Duration) *gtfsdb.Frequency {
	if len(freqs) == 0 {
		return nil
	}
	q := effectiveTime.Sub(serviceStart).Nanoseconds()
	for i := range freqs {
		if q >= freqs[i].StartTime && q < freqs[i].EndTime {
			return &freqs[i]
		}
	}
	if len(window) >= 2 && (window[0] > 0 || window[1] > 0) {
		return frequencyNearWindow(freqs, q, window[0], window[1])
	}
	return &freqs[0]
}

// frequencyNearWindow returns the first row overlapping [q-before, q+after],
// or the row with the endpoint closest to q when none overlaps. q is in
// nanoseconds from the service start, and freqs must not be empty.
func frequencyNearWindow(freqs []gtfsdb.Frequency, q int64, before, after time.Duration) *gtfsdb.Frequency {
	wStart, wEnd := q-before.Nanoseconds(), q+after.Nanoseconds()
	for i := range freqs {
		if freqs[i].EndTime >= wStart && freqs[i].StartTime <= wEnd {
			return &freqs[i]
		}
	}
	best, minDist := &freqs[0], min(absInt64(q-freqs[0].StartTime), absInt64(q-freqs[0].EndTime))
	for i := 1; i < len(freqs); i++ {
		if d := min(absInt64(q-freqs[i].StartTime), absInt64(q-freqs[i].EndTime)); d < minDist {
			best, minDist = &freqs[i], d
		}
	}
	return best
}

// fetchFrequenciesForTrips batch-fetches frequency rows for tripIDs, batching
// under SQLite's bind-variable limit. Seeds the map only after the query
// succeeds; errors propagate. A feed with no frequencies runs no query.
func (api *RestAPI) fetchFrequenciesForTrips(ctx context.Context, tripIDs []string) (map[string][]gtfsdb.Frequency, error) {
	freqMap := make(map[string][]gtfsdb.Frequency, len(tripIDs))
	var allFreqs []gtfsdb.Frequency
	if api.GtfsManager.HasFrequencyTrips() {
		var err error
		allFreqs, err = utils.QueryInBatches(ctx, tripIDs, api.GtfsManager.GtfsDB.Queries.GetFrequenciesForTrips)
		if err != nil {
			return nil, err
		}
	}
	for _, tripID := range tripIDs {
		freqMap[tripID] = nil
	}
	for _, f := range allFreqs {
		freqMap[f.TripID] = append(freqMap[f.TripID], f)
	}
	return freqMap, nil
}

// withoutFrequencyTrips drops the frequency-based trips from a block's trips. Their
// stop times are a template, so the block's timeline does not say when they run: the
// list endpoints find them by their frequency windows instead.
func withoutFrequencyTrips[T any](ctx context.Context, api *RestAPI, trips []T, tripID func(T) string) ([]T, error) {
	tripIDs := make([]string, len(trips))
	for i, trip := range trips {
		tripIDs[i] = tripID(trip)
	}
	freqsByTrip, err := api.fetchFrequenciesForTrips(ctx, tripIDs)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(trips, func(trip T) bool { return len(freqsByTrip[tripID(trip)]) > 0 }), nil
}

// BuildTripSchedule returns the trip's schedule (stop times, block
// neighbors, frequency) resolved around serviceDate in the agency's timezone.
// Frequency offsets are added to servicedate.OffsetBase(serviceDate), the
// service-day start, not local midnight.
func (api *RestAPI) BuildTripSchedule(ctx context.Context, agencyID string, serviceDate time.Time, trip *gtfsdb.Trip, loc *time.Location, currentTime time.Time) (*models.Schedule, error) {
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
	if err != nil {
		return nil, err
	}

	shapeRows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, trip.ID)
	if err != nil {
		slog.Warn(
			"BuildTripSchedule: failed to get shape points",
			slog.String("trip_id", trip.ID),
			slog.String("error", err.Error()),
		)
	}

	var shapePoints []gtfs.ShapePoint
	if err == nil && len(shapeRows) > 0 {
		shapePoints = shapeRowsToPoints(shapeRows)
	}

	var nextTripID, previousTripID string
	nextTripID, previousTripID, _, err = api.GetNextAndPreviousTripIDs(ctx, trip, agencyID, serviceDate)
	if err != nil {
		return nil, err
	}

	// Batch-fetch all stop coordinates at once
	stopIDs := make([]string, len(stopTimes))
	for i, st := range stopTimes {
		stopIDs[i] = st.StopID
	}

	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, stopIDs)
	if err != nil {
		return nil, err
	}

	stopCoords := make(map[string]struct{ lat, lon float64 })
	for _, stop := range stops {
		stopCoords[stop.ID] = struct{ lat, lon float64 }{lat: stop.Lat, lon: stop.Lon}
	}

	stopTimesVals := api.calculateBatchStopDistances(stopTimes, shapePoints, stopCoords, agencyID)

	// Populate frequency data for the schedule sub-object.
	var scheduleFrequency *models.Frequency
	freqRows, freqErr := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, trip.ID)
	if freqErr != nil {
		return nil, freqErr
	}
	if len(freqRows) > 0 {
		serviceStart := servicedate.Of(serviceDate).Start(loc)
		converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqRows, serviceStart, currentTime), serviceStart)
		scheduleFrequency = &converted
	}

	return &models.Schedule{
		StopTimes:      stopTimesVals,
		TimeZone:       loc.String(),
		Frequency:      scheduleFrequency,
		NextTripID:     nextTripID,
		PreviousTripID: previousTripID,
	}, nil
}

func (api *RestAPI) GetNextAndPreviousTripIDs(ctx context.Context, trip *gtfsdb.Trip, agencyID string, serviceDate time.Time) (nextTripID string, previousTripID string, stopTimes []gtfsdb.StopTime, err error) {
	effectiveBlockID := gtfsdb.EffectiveBlockID(*trip)

	navResult, err := api.GtfsManager.GtfsDB.Queries.GetNextAndPreviousTripsInBlock(ctx, gtfsdb.GetNextAndPreviousTripsInBlockParams{
		TripID:     trip.ID,
		BlockID:    effectiveBlockID,
		ServiceIds: []string{trip.ServiceID},
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			// Real DB error (timeout, connection failure, etc.) — propagate it.
			return "", "", nil, err
		}
		// ErrNoRows: trip not in block for this service date — no prev/next, but
		// still fetch stop times so callers get the schedule for the trip itself.
		stopTimes, stopErr := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
		if stopErr != nil {
			return "", "", nil, stopErr
		}
		return "", "", stopTimes, nil
	}

	// LAG/LEAD return interface{} (nullable); type-switch to handle both string and []byte
	switch prev := navResult.PrevTripID.(type) {
	case string:
		if prev != "" {
			previousTripID = utils.FormCombinedID(agencyID, prev)
		}
	case []byte:
		if len(prev) > 0 {
			previousTripID = utils.FormCombinedID(agencyID, string(prev))
		}
	case nil:
		// Expected for the first trip in the block.
	default:
		slog.Warn("GetNextAndPreviousTripIDs: unexpected type for prev_trip_id",
			slog.String("type", fmt.Sprintf("%T", prev)),
			slog.String("trip_id", trip.ID))
	}

	switch next := navResult.NextTripID.(type) {
	case string:
		if next != "" {
			nextTripID = utils.FormCombinedID(agencyID, next)
		}
	case []byte:
		if len(next) > 0 {
			nextTripID = utils.FormCombinedID(agencyID, string(next))
		}
	case nil:
		// Expected for the last trip in the block.
	default:
		slog.Warn("GetNextAndPreviousTripIDs: unexpected type for next_trip_id",
			slog.String("type", fmt.Sprintf("%T", next)),
			slog.String("trip_id", trip.ID))
	}

	stopTimes, err = api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
	if err != nil {
		return nextTripID, previousTripID, nil, err
	}

	return nextTripID, previousTripID, stopTimes, nil
}

func (api *RestAPI) fillStopsFromSchedule(ctx context.Context, status *models.TripStatus, tripID string, currentTime time.Time, serviceDate time.Time, agencyID string, preloaded []gtfsdb.StopTime) {
	var stopTimes []gtfsdb.StopTime
	if len(preloaded) > 0 {
		stopTimes = preloaded
	} else {
		var err error
		stopTimes, err = api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, tripID)
		if err != nil {
			slog.Warn("fillStopsFromSchedule: failed to get stop times",
				slog.String("trip_id", tripID),
				slog.String("error", err.Error()))
			return
		}
	}
	if len(stopTimes) == 0 {
		return
	}

	currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	// Dereference schedule deviation safely, default to 0 if not set
	schedDev := int64(status.ScheduleDeviation)

	for i, st := range stopTimes {
		arrivalTime := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
		predictedArrival := arrivalTime + schedDev

		if predictedArrival > currentSeconds {
			if i > 0 && status.ClosestStop == "" {
				status.ClosestStop = utils.FormCombinedID(agencyID, stopTimes[i-1].StopID)
				closestArrival := utils.EffectiveStopTimeSeconds(stopTimes[i-1].ArrivalTime, stopTimes[i-1].DepartureTime)
				status.ClosestStopTimeOffset = int(closestArrival + schedDev - currentSeconds)
			}
			if status.NextStop == "" {
				status.NextStop = utils.FormCombinedID(agencyID, st.StopID)
				status.NextStopTimeOffset = int(predictedArrival - currentSeconds)
			}
			return
		}
	}

	if len(stopTimes) > 0 && status.ClosestStop == "" {
		lastStop := stopTimes[len(stopTimes)-1]
		status.ClosestStop = utils.FormCombinedID(agencyID, lastStop.StopID)
		arrivalTime := utils.EffectiveStopTimeSeconds(lastStop.ArrivalTime, lastStop.DepartureTime)
		status.ClosestStopTimeOffset = int(arrivalTime + schedDev - currentSeconds)
	}
}

// scheduleDeviationFallback carries what predictedTimesFromScheduleDeviation
// needs for one arrival. Grouped because several fields share a type.
type scheduleDeviationFallback struct {
	status       *models.TripStatus
	extras       *tripStatusExtras
	tripID       string
	stopSequence int64
	// sampleCache shares deviation samples between arrivals on the same
	// block. It may be nil.
	sampleCache deviationSampleCache
	// stopArrivalSeconds is the stop's GTFS arrival_time, in seconds since
	// the service date: the key Java looks the stop up by among the block's
	// deviation samples.
	stopArrivalSeconds int64
	serviceMidnight    time.Time
	currentTime        time.Time
	scheduledArrival   time.Time
	scheduledDeparture time.Time
}

// predictedTimesFromScheduleDeviation is the arrival-level fallback for when
// getPredictedTimes finds no per-stop prediction. It mirrors Java's
// applyBlockLocationToInstance (ArrivalAndDepartureServiceImpl.java:585-608)
// and applyBlockLocationToBean:
//
//   - Canceled trips are never predicted.
//   - A TripUpdate whose deviation exceeds one hour does not resolve a
//     deviation, so the usable-deviation check leaves it unpredicted.
//   - A fresh vehicle position with no TripUpdate is not an arrival
//     record, so predicted stays false and both predicted times stay zero.
//   - When the block's StopTimeUpdates yield deviation samples,
//     getBestScheduleDeviation takes the last sample at or before the stop
//     and refuses to propagate upstream, so a stop before every sample is
//     predicted but gets no predicted times.
//   - Without samples, which is every feed numbering stops from 1 (see
//     sampleEntryForSTU), the block-level deviation is used.
//   - The deviation is applied less any scheduled slack the vehicle can
//     absorb before reaching the stop.
func (api *RestAPI) predictedTimesFromScheduleDeviation(ctx context.Context, in scheduleDeviationFallback) (predictedArrival, predictedDeparture time.Time, predicted bool) {
	if in.status != nil && in.status.Status == "CANCELED" {
		return time.Time{}, time.Time{}, false
	}
	hasUsableDeviation := in.status != nil && in.extras != nil && in.extras.deviationResolved
	if !hasUsableDeviation {
		return time.Time{}, time.Time{}, false
	}
	deviation, propagates := api.deviationForStop(ctx, in)
	if !propagates {
		return time.Time{}, time.Time{}, true
	}

	currentSeconds := utils.CalculateSecondsSinceServiceDate(in.currentTime, in.serviceMidnight)
	arrivalDeviation, departureDeviation := absorbSlack(in.extras.snapshot, slackPosition{
		target:                   scheduledStopKey{TripID: in.tripID, StopSequenceInTrip: int(in.stopSequence)},
		blockScheduleSeconds:     currentSeconds - int64(in.status.ScheduleDeviation),
		effectiveScheduleSeconds: currentSeconds - int64(deviation),
	}, deviation)
	return in.scheduledArrival.Add(time.Duration(arrivalDeviation) * time.Second),
		in.scheduledDeparture.Add(time.Duration(departureDeviation) * time.Second),
		true
}

// deviationForStop resolves the deviation Java applies at the fallback's
// stop. It reports false when the stop is upstream of every deviation
// sample.
func (api *RestAPI) deviationForStop(ctx context.Context, in scheduleDeviationFallback) (int, bool) {
	samples := in.sampleCache.samplesFor(in.extras.blockTripIDs, in.serviceMidnight, in.extras.recordKey, func() []deviationSample {
		return api.recordDeviationSamples(ctx, in.extras.recordUpdates, in.serviceMidnight, in.currentTime)
	})
	if len(samples) == 0 {
		return in.status.ScheduleDeviation, true
	}
	return deviationAtScheduledArrival(samples, in.stopArrivalSeconds)
}

// slackPosition locates the vehicle and the target stop on the block for
// absorbSlack. Grouped because the two schedule times share a type.
type slackPosition struct {
	target scheduledStopKey
	// blockScheduleSeconds is the vehicle's schedule time from the
	// block-level deviation: Java's BlockLocation, which picks the next stop.
	blockScheduleSeconds int64
	// effectiveScheduleSeconds is the schedule time from the deviation being
	// applied at the target stop.
	effectiveScheduleSeconds int64
}

// absorbSlack mirrors Java's calculateArrivalDeviation and
// calculateDepartureDeviation (ArrivalAndDepartureServiceImpl.java:852-910).
// A late vehicle can make up time by cutting the block's scheduled slack
// between its next stop and the target stop, including layovers between
// trips, and before departing it can also cut the target stop's own dwell.
// Early vehicles are left alone.
func absorbSlack(snap *scheduledBlockSnapshot, position slackPosition, deviation int) (arrivalDeviation, departureDeviation int) {
	if deviation <= 0 || snap == nil {
		return deviation, deviation
	}
	targetIndex, found := snap.StopIndex[position.target]
	nextIndex := slices.IndexFunc(snap.Stops, func(stop blockStopMetric) bool {
		return stop.DepartureSeconds >= position.blockScheduleSeconds
	})
	// Java applies the raw deviation when the vehicle is past the block's
	// last stop or its next stop is past the target stop.
	if !found || nextIndex == -1 || nextIndex > targetIndex {
		return deviation, deviation
	}

	next, target := snap.Stops[nextIndex], snap.Stops[targetIndex]
	slack := target.AccumulatedSlack - next.AccumulatedSlack
	// Dwell already spent at the next stop can no longer be cut.
	effective := position.effectiveScheduleSeconds
	if next.ArrivalSeconds <= effective && effective <= next.DepartureSeconds {
		slack -= effective - next.ArrivalSeconds
	}
	departureSlack := slack + target.dwellSeconds()
	return reduceBySlack(deviation, slack), reduceBySlack(deviation, departureSlack)
}

func reduceBySlack(deviation int, slack int64) int {
	if slack <= 0 {
		return deviation
	}
	return deviation - int(min(int64(deviation), slack))
}

// delayedStopTimeSeconds returns the scheduled stop-time in seconds since
// service-date midnight, shifted by whatever real-time delay applies to that
// stop visit. It reports false only for a negative time, which both callers skip.
//
// A stored 0 is 00:00:00. arrival_time and departure_time are NOT NULL, so
// midnight is a real stop, not a missing one.
//
// NOTE: Intentionally prefers DepartureTime over ArrivalTime, unlike
// utils.EffectiveStopTimeSeconds which prefers arrival. When per-stop delays
// are available (from GTFS-RT StopTimeUpdates), departure delays are the more
// relevant metric for predicting when the vehicle leaves a stop.
func delayedStopTimeSeconds(st *gtfsdb.StopTime, stopDelays StopDelays) (int64, bool) {
	var stopTimeSeconds int64
	fromDeparture := false
	switch {
	case st.DepartureTime > 0:
		stopTimeSeconds = utils.NanosToSeconds(st.DepartureTime)
		fromDeparture = true
	case st.ArrivalTime > 0:
		stopTimeSeconds = utils.NanosToSeconds(st.ArrivalTime)
	case st.ArrivalTime == 0 && st.DepartureTime == 0:
		fromDeparture = true
	default:
		return 0, false
	}

	if delayInfo, exists := stopDelays.For(st.StopID, st.StopSequence); exists {
		if fromDeparture && delayInfo.DepartureDelay != 0 {
			stopTimeSeconds += delayInfo.DepartureDelay
		} else if delayInfo.ArrivalDelay != 0 {
			stopTimeSeconds += delayInfo.ArrivalDelay
		}
	}
	return stopTimeSeconds, true
}

func findClosestStopByTimeWithDelays(currentTime time.Time, serviceDate time.Time, stopTimes []*gtfsdb.StopTime, stopDelays StopDelays) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	var minTimeDiff int64 = math.MaxInt64
	var closestStopTimeSeconds int64

	for _, st := range stopTimes {
		stopTimeSeconds, usable := delayedStopTimeSeconds(st, stopDelays)
		if !usable {
			continue
		}

		timeDiff := int64(math.Abs(float64(currentTimeSeconds - stopTimeSeconds)))
		if timeDiff < minTimeDiff {
			minTimeDiff = timeDiff
			stopID = st.StopID
			closestStopTimeSeconds = stopTimeSeconds
		}
	}

	if stopID != "" {
		offset = int(closestStopTimeSeconds - currentTimeSeconds)
	}

	return
}

func findNextStopByTimeWithDelays(currentTime time.Time, serviceDate time.Time, stopTimes []*gtfsdb.StopTime, stopDelays StopDelays) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	var minTimeDiff int64 = math.MaxInt64
	var nextStopTimeSeconds int64

	for _, st := range stopTimes {
		stopTimeSeconds, usable := delayedStopTimeSeconds(st, stopDelays)
		if !usable {
			continue
		}

		if stopTimeSeconds > currentTimeSeconds {
			timeDiff := stopTimeSeconds - currentTimeSeconds
			if timeDiff < minTimeDiff {
				minTimeDiff = timeDiff
				stopID = st.StopID
				nextStopTimeSeconds = stopTimeSeconds
			}
		}
	}

	if stopID != "" {
		offset = int(nextStopTimeSeconds - currentTimeSeconds)
	}

	return
}

// calculateBlockTripSequence calculates the index of a trip within its block's ordered trip sequence
// for trips that are active on the given service date.
// Returns 0 when the sequence is unavailable, for callers that treat 0 as "no data".
func (api *RestAPI) calculateBlockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	seq, ok := api.blockTripSequence(ctx, tripID, serviceDate)
	if !ok {
		return 0
	}
	return seq
}

// activeTripBlockSequence is calculateBlockTripSequence, memoized in the
// request's snapshot cache when it has one.
func (api *RestAPI) activeTripBlockSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	cache := snapshotCacheFrom(ctx)
	if cache == nil {
		return api.calculateBlockTripSequence(ctx, tripID, serviceDate)
	}
	key := activeTripSequenceKey{tripID: tripID, serviceDateUnix: serviceDate.UnixNano()}
	if sequence, ok := cache.activeTripSequences[key]; ok {
		return sequence
	}
	sequence := api.calculateBlockTripSequence(ctx, tripID, serviceDate)
	cache.activeTripSequences[key] = sequence
	return sequence
}

// blockTripSequence returns the zero-based index of a trip within its block's
// ordered sequence for the given service date, and whether it was resolved.
// Uses GetBlockTripSequence with ROW_NUMBER() window function instead of fetching all trips and looping.
func (api *RestAPI) blockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) (int, bool) {
	trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("blockTripSequence: failed to get trip",
				slog.String("trip_id", tripID),
				slog.String("error", err.Error()))
		}
		return 0, false
	}

	effectiveBlockID := gtfsdb.EffectiveBlockID(trip)

	// Map local-midnight/Start instants back to the intended service date on
	// DST spring-forward days that skip 00:00 (where Go resolves midnight to 23:00
	// of the previous calendar day).
	formattedDate := servicedate.FromInstant(serviceDate, serviceDate.Location()).String()
	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, formattedDate)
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
	seq, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetBlockTripSequence(ctx, gtfsdb.GetBlockTripSequenceParams{
		TripID:     tripID,
		BlockID:    effectiveBlockID,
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

// preCalculateCumulativeDistances delegates to geometry.PreCalculateCumulativeDistances.
func preCalculateCumulativeDistances(shapePoints []gtfs.ShapePoint) []float64 {
	return geometry.PreCalculateCumulativeDistances(shapePoints)
}

// projectOntoSegment is the shared implementation for projecting a point onto a line segment.
// Returns the distance from point to the closest point on the segment, the projection ratio t ∈ [0,1],
func projectOntoSegment(px, py, x1, y1, x2, y2 float64) (distance, ratio float64, projLat, projLon float64) {
	dx := x2 - x1
	dy := y2 - y1

	if dx == 0 && dy == 0 {
		// Line segment is a point
		return utils.Distance(px, py, x1, y1), 0, x1, y1
	}

	// Calculate the parameter t for the projection of point onto the line
	t := ((px-x1)*dx + (py-y1)*dy) / (dx*dx + dy*dy)

	// Clamp t to [0, 1] to stay within the line segment
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}

	// Find the closest point on the line segment
	closestX := x1 + t*dx
	closestY := y1 + t*dy

	return utils.Distance(px, py, closestX, closestY), t, closestX, closestY
}

// distanceToLineSegment returns the distance from a point to the closest point on a line segment
// and the projection ratio t ∈ [0,1].
func distanceToLineSegment(px, py, x1, y1, x2, y2 float64) (distance, ratio float64) {
	d, r, _, _ := projectOntoSegment(px, py, x1, y1, x2, y2)
	return d, r
}

// appendStopScopedSituationRefs adds route+stop and trip+stop alerts for the
// arrival's stop onto the trip-scoped base refs. base may be nil. Empty stopCode
// leaves base unchanged. Index keys are bare GTFS IDs, not FormCombinedID.
func (api *RestAPI) appendStopScopedSituationRefs(base []situationRef, tripID, routeID, stopCode string) []situationRef {
	if stopCode == "" {
		return base
	}
	firstAgency := api.GtfsManager.FirstStaticAgencyID()
	merged := append([]situationRef(nil), base...)
	merged = append(merged, situationRefsFromAlerts(api.GtfsManager.GetAlertsForRouteStop(routeID, stopCode), firstAgency)...)
	merged = append(merged, situationRefsFromAlerts(api.GtfsManager.GetAlertsForTripStop(tripID, stopCode), firstAgency)...)
	return dedupeSituationRefs(merged)
}

// situationRefsForTrip resolves the alerts affecting a trip and pairs each with
// the situation ID that refers to it, so a caller needing both the entry IDs and
// the situation references gets them from one lookup.
func (api *RestAPI) situationRefsForTrip(ctx context.Context, tripID string) []situationRef {
	var routeID string
	var agencyID string

	reqLogger := logging.ForComponent(ctx, "http_server")
	if api.GtfsManager.GtfsDB != nil {
		trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
		if err == nil {
			routeID = trip.RouteID
			route, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetRoute(ctx, routeID)
			if err == nil {
				agencyID = route.AgencyID
			} else if !errors.Is(err, sql.ErrNoRows) {
				reqLogger.Warn("Failed to fetch route for alerts; degrading to trip+route matching only",
					slog.String("trip_id", tripID),
					slog.String("route_id", routeID),
					slog.Any("error", err),
				)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			reqLogger.Warn("Failed to fetch trip for alerts; degrading to trip matching only",
				slog.String("trip_id", tripID),
				slog.Any("error", err),
			)
		}
	}

	return situationRefsFromAlerts(api.GtfsManager.GetAlertsByIDs(tripID, routeID, agencyID), api.GtfsManager.FirstStaticAgencyID())
}

func (api *RestAPI) calculateOffsetForStop(
	stopID string,
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) int {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for _, st := range stopTimes {
		if st.StopID == stopID {
			stopTimeSeconds := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
			predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
			return int(predictedArrival - currentTimeSeconds)
		}
	}

	return 0
}

func (api *RestAPI) findNextStopAfter(
	currentStopID string,
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (stopID string, offset int) {
	if len(stopTimes) == 0 {
		return "", 0
	}

	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for i, st := range stopTimes {
		if st.StopID == currentStopID {
			if i+1 < len(stopTimes) {
				nextSt := stopTimes[i+1]
				stopTimeSeconds := utils.EffectiveStopTimeSeconds(nextSt.ArrivalTime, nextSt.DepartureTime)
				predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
				return nextSt.StopID, int(predictedArrival - currentTimeSeconds)
			}
			break
		}
	}

	return "", 0
}

// calculateBatchStopDistances builds a per-stop models.StopTime slice for the
// trip response, filling DistanceAlongTrip via projectStopsInSequence — the
// same sequence-aware projection the block-level path uses. Sharing that
// projection keeps distanceAlongTrip in trip-details stopTimes consistent
// with distanceFromStop in arrivals responses (they used to drift because
// each path had its own copy of the projection loop, and only one of the
// copies had the loop-route cursor advance).
func (api *RestAPI) calculateBatchStopDistances(
	timeStops []gtfsdb.StopTime,
	shapePoints []gtfs.ShapePoint,
	stopCoords map[string]struct{ lat, lon float64 },
	agencyID string,
) []models.StopTime {
	stopTimesList := make([]models.StopTime, 0, len(timeStops))

	stopByID := stopByIDFromCoords(timeStops, stopCoords)
	var distances []float64
	if len(shapePoints) >= 2 {
		cumulativeDistances := preCalculateCumulativeDistances(shapePoints)
		distances = projectStopsInSequence(stopIDsOf(timeStops), stopByID, shapePoints, cumulativeDistances)
	} else {
		// Without a usable shape, measure stop to stop as emitBlockStops does.
		distances, _ = haversineStopDistances(stopIDsOf(timeStops), stopByID)
	}

	for i, stopTime := range timeStops {
		stopTimesList = append(stopTimesList, models.StopTime{
			StopID:              utils.FormCombinedID(agencyID, stopTime.StopID),
			ArrivalTime:         models.NewModelDuration(time.Duration(stopTime.ArrivalTime)),
			DepartureTime:       models.NewModelDuration(time.Duration(stopTime.DepartureTime)),
			StopHeadsign:        nulls.StringOrEmpty(stopTime.StopHeadsign),
			DistanceAlongTrip:   distances[i],
			HistoricalOccupancy: "",
		})
	}
	return stopTimesList
}

// stopByIDFromCoords bridges calculateBatchStopDistances's stopCoords map
// (its callers pass an untyped {lat, lon} pair) to the gtfsdb.Stop shape
// projectStopsInSequence expects. Only the stops referenced in timeStops
// are added, and any stop whose coords are missing is left out — matching
// projectStopsInSequence's own "unknown stop → distance 0" branch.
func stopByIDFromCoords(
	timeStops []gtfsdb.StopTime,
	stopCoords map[string]struct{ lat, lon float64 },
) map[string]gtfsdb.Stop {
	out := make(map[string]gtfsdb.Stop, len(stopCoords))
	for _, st := range timeStops {
		if _, done := out[st.StopID]; done {
			continue
		}
		coords, ok := stopCoords[st.StopID]
		if !ok {
			continue
		}
		out[st.StopID] = gtfsdb.Stop{ID: st.StopID, Lat: coords.lat, Lon: coords.lon}
	}
	return out
}

func (api *RestAPI) findStopsByScheduleDeviation(
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	if len(stopTimes) == 0 {
		return "", 0, "", 0
	}

	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	effectiveScheduleTime := currentTimeSeconds - int64(scheduleDeviation)

	var closestStop *gtfsdb.StopTime
	var closestTimeDiff int64 = math.MaxInt64
	var closestIndex int

	for i, st := range stopTimes {
		stopTime := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)

		timeDiff := stopTime - effectiveScheduleTime
		if timeDiff < 0 {
			timeDiff = -timeDiff
		}

		if timeDiff < closestTimeDiff {
			closestTimeDiff = timeDiff
			closestStop = st
			closestIndex = i
		}
	}

	if closestStop == nil {
		return "", 0, "", 0
	}

	closestStopID = closestStop.StopID

	closestStopTime := utils.EffectiveStopTimeSeconds(closestStop.ArrivalTime, closestStop.DepartureTime)
	predictedClosestArrival := closestStopTime + int64(scheduleDeviation)
	closestOffset = int(predictedClosestArrival - currentTimeSeconds)

	if closestIndex+1 < len(stopTimes) {
		nextSt := stopTimes[closestIndex+1]
		nextStopID = nextSt.StopID

		nextStopTime := utils.EffectiveStopTimeSeconds(nextSt.ArrivalTime, nextSt.DepartureTime)
		predictedNextArrival := nextStopTime + int64(scheduleDeviation)
		nextOffset = int(predictedNextArrival - currentTimeSeconds)
	}

	return closestStopID, closestOffset, nextStopID, nextOffset
}

func (api *RestAPI) findClosestStopBySequence(
	stopTimes []*gtfsdb.StopTime,
	currentStopSequence uint32,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for _, st := range stopTimes {
		if uint32(st.StopSequence) == currentStopSequence {
			stopTimeSeconds := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
			predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
			return st.StopID, int(predictedArrival - currentTimeSeconds)
		}
	}

	return "", 0
}

func (api *RestAPI) findNextStopBySequence(
	ctx context.Context,
	stopTimes []*gtfsdb.StopTime,
	currentStopSequence uint32,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
	vehicle *gtfs.Vehicle,
	tripID string,
) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	isAtCurrentStop := vehicle != nil && vehicle.CurrentStatus != nil &&
		*vehicle.CurrentStatus == gtfs.CurrentStatus(1)

	for i, st := range stopTimes {
		if uint32(st.StopSequence) == currentStopSequence {
			var nextStop *gtfsdb.StopTime

			if isAtCurrentStop {
				if i+1 < len(stopTimes) {
					nextStop = stopTimes[i+1]
				} else {
					nextStop = api.getFirstStopOfNextTripInBlock(ctx, tripID)
				}
			} else {
				nextStop = st
			}

			if nextStop != nil {
				stopTimeSeconds := utils.EffectiveStopTimeSeconds(nextStop.ArrivalTime, nextStop.DepartureTime)
				predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
				return nextStop.StopID, int(predictedArrival - currentTimeSeconds)
			}
		}
	}

	return "", 0
}

// getFirstStopOfNextTripInBlock uses LEAD() window function to find the next trip
// in the block and directly fetches its first stop in a single SQL query.
func (api *RestAPI) getFirstStopOfNextTripInBlock(ctx context.Context, currentTripID string) *gtfsdb.StopTime {
	trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, currentTripID)
	if err != nil {
		slog.Warn("getFirstStopOfNextTripInBlock: failed to get trip",
			slog.String("trip_id", currentTripID),
			slog.String("error", err.Error()))
		return nil
	}
	effectiveBlockID := gtfsdb.EffectiveBlockID(trip)

	// Use optimized query with LEAD() window function
	stopTime, err := api.GtfsManager.GtfsDB.Queries.GetFirstStopOfNextTripInBlock(ctx, gtfsdb.GetFirstStopOfNextTripInBlockParams{
		BlockID:    effectiveBlockID,
		ServiceIds: []string{trip.ServiceID},
		TripID:     currentTripID,
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("getFirstStopOfNextTripInBlock: query failed",
				slog.String("trip_id", currentTripID),
				slog.String("block_id", nulls.StringOrEmpty(trip.BlockID)),
				slog.String("error", err.Error()))
		}
		return nil
	}

	return &stopTime
}

func interpolateDistanceAtScheduledTime(
	scheduledTime int64,
	stopTimes []gtfsdb.StopTime,
	cumulativeDistances []float64,
) float64 {
	if len(stopTimes) == 0 || len(cumulativeDistances) != len(stopTimes) {
		return 0
	}

	for i := 0; i < len(stopTimes)-1; i++ {
		fromStop := stopTimes[i]
		toStop := stopTimes[i+1]

		fromTime := utils.NanosToSeconds(fromStop.DepartureTime)
		toTime := utils.NanosToSeconds(toStop.ArrivalTime)

		if scheduledTime < fromTime && scheduledTime >= utils.NanosToSeconds(fromStop.ArrivalTime) {
			return cumulativeDistances[i]
		}

		if scheduledTime >= fromTime && scheduledTime <= toTime {
			if toTime == fromTime {
				return cumulativeDistances[i]
			}

			timeRatio := float64(scheduledTime-fromTime) / float64(toTime-fromTime)

			return cumulativeDistances[i] + timeRatio*(cumulativeDistances[i+1]-cumulativeDistances[i])
		}
	}

	if scheduledTime < utils.NanosToSeconds(stopTimes[0].ArrivalTime) {
		return 0
	}

	return cumulativeDistances[len(cumulativeDistances)-1]
}

func interpolateDistance(cumulativeDistances []float64, segmentLength float64, index int, projectionRatio float64) float64 {
	cumulativeDistance := cumulativeDistances[index]
	if index < len(cumulativeDistances)-1 {
		cumulativeDistance += segmentLength * projectionRatio
	}
	return cumulativeDistance
}

// inferOrientationFromShape computes the OBA orientation (degrees, 0=East, 90=North)
// for a vehicle at (lat, lon) by finding the closest shape segment and returning its heading.
// The geometry loader skips consecutive duplicate points.
// Returns -1 if the shape has fewer than 2 points.
func inferOrientationFromShape(lat, lon float64, shape []gtfs.ShapePoint) float64 {
	if len(shape) < 2 {
		return -1
	}

	var minDist = math.Inf(1)
	bestIdx := 0

	for i := 0; i < len(shape)-1; i++ {
		d, _ := distanceToLineSegment(lat, lon,
			shape[i].Latitude, shape[i].Longitude,
			shape[i+1].Latitude, shape[i+1].Longitude,
		)
		if d < minDist {
			minDist = d
			bestIdx = i
		}
	}

	return segmentOrientation(shape[bestIdx], shape[bestIdx+1])
}

// segmentOrientation returns the OBA orientation (degrees; 0=East, 90=North) of
// the from→to segment. Like Java's SphericalGeometryLibrary.getOrientation it
// measures the angle in latitude and longitude degrees without correcting
// longitude for latitude. The longitude difference follows the short path
// across the antimeridian.
func segmentOrientation(from, to gtfs.ShapePoint) float64 {
	dLat := to.Latitude - from.Latitude
	dLon := wrapLongitude(to.Longitude - from.Longitude)
	deg := math.Atan2(dLat, dLon) * 180 / math.Pi
	if deg < 0 {
		deg += 360
	}
	return deg
}

type directionGroup struct {
	GroupID     string
	DirectionID sql.NullInt64
	Trips       []gtfsdb.Trip
}

func groupTripsByDirection(trips []gtfsdb.Trip) []directionGroup {
	byDirID := make(map[int64][]gtfsdb.Trip)
	var tripsWithoutDirection []gtfsdb.Trip
	for _, trip := range trips {
		if !trip.DirectionID.Valid {
			tripsWithoutDirection = append(tripsWithoutDirection, trip)
			continue
		}
		byDirID[trip.DirectionID.Int64] = append(byDirID[trip.DirectionID.Int64], trip)
	}

	dirIDs := make([]int64, 0, len(byDirID))
	for dirID := range byDirID {
		dirIDs = append(dirIDs, dirID)
	}
	slices.Sort(dirIDs)

	groups := make([]directionGroup, 0, len(dirIDs)+1)
	for _, dirID := range dirIDs {
		groups = append(groups, newDirectionGroup(strconv.FormatInt(dirID, 10), byDirID[dirID]))
	}
	if len(tripsWithoutDirection) > 0 {
		groups = append(groups, newDirectionGroup("", tripsWithoutDirection))
	}
	return groups
}

func newDirectionGroup(groupID string, trips []gtfsdb.Trip) directionGroup {
	slices.SortFunc(trips, func(a, b gtfsdb.Trip) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return directionGroup{
		GroupID:     groupID,
		DirectionID: trips[0].DirectionID,
		Trips:       trips,
	}
}

// Match Java OBA: a trip counts as running now if it started up to
// runningLateWindow ago or starts within runningEarlyWindow. Trip selection and
// service-date resolution must use the same window, or a trip can be selected
// and then classified as not running.
//
// Java OBA makes these configurable; maglev hard-codes its defaults, tracked in
// https://github.com/OneBusAway/maglev/issues/800
// source:https://groups.google.com/g/onebusaway-developers/c/j-G-1UyfbXI/m/J-Su3BArKW0J
const (
	runningLate  = 30 * time.Minute // runningLateWindow
	runningEarly = 10 * time.Minute // runningEarlyWindow
)

// serviceDateResolver picks the service date a trip instance belongs to at one
// moment in time. GTFS stop times may run past 24:00:00, so a trip still
// running just after midnight belongs to the previous day's service; reporting
// the query day would put serviceDate and the trip's stop-time offsets a day
// apart. On long-distance rail the trip can belong to a day further back still.
type serviceDateResolver struct {
	queryDayMidnight     time.Time
	previousDayMidnight  time.Time
	sinceStartNs         int64
	previousSinceStartNs int64
	queryDayServices     map[string]struct{}
	previousDayServices  map[string]struct{}
	earlierDays          []serviceDay
}

// serviceIDsByDay carries the service IDs active on the query day and the day
// before it, for callers that already loaded them. EarlierDays continues back
// from there, newest first, for feeds whose trips run that long.
type serviceIDsByDay struct {
	QueryDay    []string
	PreviousDay []string
	EarlierDays [][]string
}

// newServiceDateResolverFor builds a resolver from the service IDs the caller
// already fetched for queryDay and the days before it. Offsets are measured
// from each day's start, noon minus twelve hours. queryDay comes from
// servicedate.FromInstant, not from local midnight: in zones that skip
// midnight that instant falls on the previous day.
func newServiceDateResolverFor(queryDay servicedate.Date, loc *time.Location, currentTime time.Time, services serviceIDsByDay) *serviceDateResolver {
	previousDay := queryDay.AddDays(-1)
	var earlierDays []serviceDay
	for i, serviceIDs := range services.EarlierDays {
		day := previousDay.AddDays(-1 - i)
		earlierDays = append(earlierDays, serviceDay{
			serviceIDs:   serviceIDs,
			services:     serviceIDSet(serviceIDs),
			sinceStartNs: currentTime.Sub(day.Start(loc)).Nanoseconds(),
			midnight:     day.Midnight(loc),
		})
	}
	return &serviceDateResolver{
		queryDayMidnight:     queryDay.Midnight(loc),
		previousDayMidnight:  previousDay.Midnight(loc),
		sinceStartNs:         currentTime.Sub(queryDay.Start(loc)).Nanoseconds(),
		previousSinceStartNs: currentTime.Sub(previousDay.Start(loc)).Nanoseconds(),
		queryDayServices:     serviceIDSet(services.QueryDay),
		previousDayServices:  serviceIDSet(services.PreviousDay),
		earlierDays:          earlierDays,
	}
}

func serviceIDSet(serviceIDs []string) map[string]struct{} {
	if len(serviceIDs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(serviceIDs))
	for _, serviceID := range serviceIDs {
		set[serviceID] = struct{}{}
	}
	return set
}

// serviceIDsForDays fetches the service IDs active on queryDay and the day
// before it, for a caller that wants both days' raw IDs — e.g. to also run
// a second query with the same service-ID list, the way the block lookup in
// trips-for-location does. A lookup failure is not fatal — that day comes back
// empty.
func (api *RestAPI) serviceIDsForDays(ctx context.Context, queryDay servicedate.Date) (serviceIDsByDay, error) {
	queryIDs, err := api.activeServiceIDsForServiceDate(ctx, queryDay)
	if err != nil {
		return serviceIDsByDay{}, err
	}
	prevIDs, err := api.activeServiceIDsForServiceDate(ctx, queryDay.AddDays(-1))
	if err != nil {
		return serviceIDsByDay{}, err
	}
	return serviceIDsByDay{
		QueryDay:    queryIDs,
		PreviousDay: prevIDs,
	}, nil
}

// serviceIDsForRunningTrips is serviceIDsForDays plus the earlier days, back
// to earliestOffset, that a trip can still be running from.
func (api *RestAPI) serviceIDsForRunningTrips(ctx context.Context, queryDay servicedate.Date, earliestOffset int) (serviceIDsByDay, error) {
	days, err := api.serviceIDsForDays(ctx, queryDay)
	if err != nil {
		return serviceIDsByDay{}, err
	}
	days.EarlierDays, err = api.earlierServiceIDs(ctx, queryDay, earliestOffset)
	return days, err
}

// earlierServiceIDs fetches the service IDs of the days before yesterday, back
// to earliestOffset, newest first. Most requests stop at yesterday and get
// nothing without reading the calendar.
func (api *RestAPI) earlierServiceIDs(ctx context.Context, queryDay servicedate.Date, earliestOffset int) ([][]string, error) {
	var earlier [][]string
	for offset := yesterdayOffset - 1; offset >= earliestOffset; offset-- {
		serviceIDs, err := api.activeServiceIDsForServiceDate(ctx, queryDay.AddDays(offset))
		if err != nil {
			return nil, err
		}
		earlier = append(earlier, serviceIDs)
	}
	return earlier, nil
}

// runningDayOffsetForStops returns the oldest service day, relative to
// queryDay, that a trip or block serving the stops can still be running from
// at currentTime. It is never later than yesterday. Like firstServiceDayOffset
// for arrivals, it tries the feed's longest trip first: only a feed with a
// trip that can still be running from before yesterday pays for the query,
// and then only an area such a trip or its block serves reads the extra days.
//
// It asks for the trips' ends, not their departures at the stops: a train is
// offered for as long as it runs, so the day it started on is still needed
// after it has left the last of these stops. A failed query falls back to the
// feed's longest trip.
func (api *RestAPI) runningDayOffsetForStops(ctx context.Context, queryDay servicedate.Date, loc *time.Location, currentTime time.Time, stopIDs []string) int {
	windowStart := currentTime.Add(-runningLate)
	if api.feedEndsByYesterday(queryDay, loc, windowStart) {
		return yesterdayOffset
	}
	// A trip ending before this cannot be running from before yesterday.
	minEnd := windowStart.Sub(queryDay.AddDays(yesterdayOffset - 1).Start(loc))
	latestPerBatch, err := utils.QueryInBatchesReserving(ctx, stopIDs, 1, func(ctx context.Context, batch []string) ([]int64, error) {
		latest, err := api.GtfsManager.GtfsDB.Queries.GetLatestRunningEndForStops(ctx, gtfsdb.GetLatestRunningEndForStopsParams{
			MinEnd:  nulls.Int64(int64(minEnd)),
			StopIds: batch,
		})
		return []int64{latest}, err
	})
	if err != nil {
		return api.feedRunningDayOffset(ctx, queryDay, loc, windowStart, err)
	}
	var latest int64
	for _, batchLatest := range latestPerBatch {
		latest = max(latest, batchLatest)
	}
	return earliestServiceDayOffset(queryDay, loc, windowStart, time.Duration(latest))
}

// runningDayOffsetForRoute is runningDayOffsetForStops for the route's trips
// and the trips sharing a block with them.
func (api *RestAPI) runningDayOffsetForRoute(ctx context.Context, queryDay servicedate.Date, loc *time.Location, currentTime time.Time, routeID string) int {
	windowStart := currentTime.Add(-runningLate)
	if api.feedEndsByYesterday(queryDay, loc, windowStart) {
		return yesterdayOffset
	}
	latest, err := api.GtfsManager.GtfsDB.Queries.GetLatestRunningEndForRoute(ctx, routeID)
	if err != nil {
		return api.feedRunningDayOffset(ctx, queryDay, loc, windowStart, err)
	}
	return earliestServiceDayOffset(queryDay, loc, windowStart, time.Duration(latest))
}

// feedRunningDayOffset is the lookback of the feed's longest trip, for a
// request whose own bound could not be read: too many days cost time, too few
// drop trips. An unknown longest trip stops at yesterday.
func (api *RestAPI) feedRunningDayOffset(ctx context.Context, queryDay servicedate.Date, loc *time.Location, windowStart time.Time, err error) int {
	logging.ForComponent(ctx, "http_server").Warn("failed to query the latest running end, using the feed's longest trip",
		slog.Any("error", err))
	feedLatest, _ := api.GtfsManager.LatestTripDeparture()
	return earliestServiceDayOffset(queryDay, loc, windowStart, feedLatest)
}

// latestTripEnd returns the latest end among trips, as an offset from the
// service day.
func latestTripEnd(trips []gtfsdb.Trip) time.Duration {
	var latest int64
	for _, trip := range trips {
		latest = max(latest, nulls.Int64OrDefault(trip.MaxDepartureTime, 0))
	}
	return time.Duration(latest)
}

func (api *RestAPI) activeServiceIDsForServiceDate(ctx context.Context, day servicedate.Date) ([]string, error) {
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, day.String())
	if err != nil {
		return nil, err
	}
	return serviceIDs, nil
}

// Resolve returns midnight of the service date trip belongs to, the newest one
// when several of its instances are running. freqs are the trip's frequency
// rows, empty for a trip that follows its stop times.
func (r *serviceDateResolver) Resolve(trip gtfsdb.Trip, freqs []gtfsdb.Frequency) time.Time {
	if r.runsOn(r.queryDayServices, trip, freqs, r.sinceStartNs) {
		return r.queryDayMidnight
	}
	if r.runsOn(r.previousDayServices, trip, freqs, r.previousSinceStartNs) {
		return r.previousDayMidnight
	}
	for _, day := range r.earlierDays {
		if r.runsOn(day.services, trip, freqs, day.sinceStartNs) {
			return day.midnight
		}
	}
	return r.queryDayMidnight
}

// runsOn reports whether trip's service is active in services and its scheduled
// span overlaps the running window [sinceStartNs-runningLate,
// sinceStartNs+runningEarly], measured from that service day's start.
//
// Overlap rather than containment: requiring the span to contain sinceStartNs
// would classify a just-ended previous-day trip as not running and report it
// against the wrong service date — putting its position and schedule deviation
// a day out. The window matches trips-for-route's own selection window; other
// callers may select trips by a different window and still need this overlap
// check to resolve their service date correctly.
func (r *serviceDateResolver) runsOn(services map[string]struct{}, trip gtfsdb.Trip, freqs []gtfsdb.Frequency, sinceStartNs int64) bool {
	if _, active := services[trip.ServiceID]; !active {
		return false
	}
	sinceStart := time.Duration(sinceStartNs)
	return tripSpanOverlaps(trip, freqs, sinceStart-runningLate, sinceStart+runningEarly)
}

// serviceDay pairs the services active on one day with the offset from that
// day's service-day start. Trip spans are GTFS durations from the same start.
type serviceDay struct {
	serviceIDs   []string
	services     map[string]struct{}
	sinceStartNs int64
	midnight     time.Time
}

// ServiceDays returns the query day and the days before it, newest first. A trip
// belonging to an earlier service day is matched against the query moment
// measured from that day's own start, which is 24h earlier per day only when
// the days are 24 hours long.
func (r *serviceDateResolver) ServiceDays() []serviceDay {
	return append([]serviceDay{
		{serviceIDs: serviceIDSlice(r.queryDayServices), services: r.queryDayServices, sinceStartNs: r.sinceStartNs, midnight: r.queryDayMidnight},
		{serviceIDs: serviceIDSlice(r.previousDayServices), services: r.previousDayServices, sinceStartNs: r.previousSinceStartNs, midnight: r.previousDayMidnight},
	}, r.earlierDays...)
}

func serviceIDSlice(services map[string]struct{}) []string {
	ids := make([]string, 0, len(services))
	for id := range services {
		ids = append(ids, id)
	}
	return ids
}

// scheduledPositionAtTime interpolates where a trip is along its shape at
// currentTime using its schedule alone. This is the no-real-time-vehicle
// equivalent of a GTFS-RT position; it returns nil when the trip has no usable
// shape or stop times, or when stopsByID is missing any stop the trip serves.
//
// Failing closed on a missing stop matters here specifically: this result
// feeds a bounds-membership test deciding whether a trip is included in the
// response. projectStopsInSequence defaults a missing stop's distance to 0,
// which would place the trip at the start of its shape and risk a false
// positive rather than simply a wrong displayed position.
func (api *RestAPI) scheduledPositionAtTime(
	stopTimes []gtfsdb.StopTime,
	shapePoints []gtfs.ShapePoint,
	stopsByID map[string]gtfsdb.Stop,
	currentTime time.Time,
	serviceDate time.Time,
) *models.Location {
	if len(stopTimes) == 0 || len(shapePoints) < 2 {
		return nil
	}
	for _, st := range stopTimes {
		if _, ok := stopsByID[st.StopID]; !ok {
			return nil
		}
	}

	cumulativeDistances := preCalculateCumulativeDistances(shapePoints)
	position, _, _ := scheduledTripPosition(
		stopTimes, stopsByID, shapePoints, cumulativeDistances, currentTime, serviceDate)
	return position
}
