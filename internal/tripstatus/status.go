package tripstatus

// PROTOTYPE: copied from internal/restapi (arrivals_core.go, trips_helper.go, scheduled_block_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// statusBuilder puts a trip's status together from the bus running it, its
// deviation, and where the timetable puts its block.
type statusBuilder struct {
	manager    *internalgtfs.Manager
	timetable  *timetable
	blocks     *blocks
	updates    *tripUpdates
	deviations *deviations
}

// applyScheduledTripPositionToStatus is the fallback for the rare case where
// the block snapshot has no active trip (currentTime falls before every block
// trip starts). It interpolates within the target trip only, so position and
// scheduledDistanceAlongTrip get reasonable zero-clamped values instead of the
// (0, 0) lat/lon default.
func (sb *statusBuilder) applyScheduledTripPositionToStatus(
	ctx context.Context,
	status *namedStatus,
	stopTimes []gtfsdb.StopTime,
	shape *shapematch.Shape,
	currentTime time.Time,
	serviceDate time.Time,
) {
	if len(stopTimes) == 0 || !shape.IsLine() {
		return
	}
	// Block metrics degrade to zero distances rather than failing the
	// snapshot; the helper logs the cause.
	stopByID, _ := sb.timetable.fetchStopCoords(ctx, stopIDsOf(stopTimes))
	pos, orient, dist := scheduledTripPosition(stopTimes, stopByID, shape, currentTime, serviceDate)
	status.ScheduledDistanceAlongTrip = dist

	if pos != nil {
		status.Position = *pos
		if orient >= 0 {
			status.Orientation = orient
		}
	}
}

// scheduledTripPosition projects a trip's schedule onto its shape at
// currentTime: where along the shape the trip should be, its orientation
// there, and the distance along the trip that position represents.
func scheduledTripPosition(
	stopTimes []gtfsdb.StopTime,
	stopByID map[string]gtfsdb.Stop,
	shape *shapematch.Shape,
	currentTime time.Time,
	serviceDate time.Time,
) (position *models.Location, orientation float64, distanceAlongTrip float64) {
	stopDistances := shape.StopDistances(stopIDsOf(stopTimes), stopByID)

	currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	distanceAlongTrip = interpolateDistanceAtScheduledTime(currentSeconds, stopTimes, stopDistances)

	position, orientation = shape.PositionAt(distanceAlongTrip)
	return position, orientation, distanceAlongTrip
}

// startTripStatusAtServiceStart reports the trip status's serviceDate and frequency from serviceStart.
func startTripStatusAtServiceStart(status *namedStatus, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceStart, queryTime time.Time) {
	status.ServiceDate = models.NewModelTime(serviceStart)
	if status.Frequency == nil {
		return
	}
	freqs := freqMap[tripID]
	if active := freqMap[status.activeTripID]; len(active) > 0 {
		freqs = active
	}
	if len(freqs) == 0 {
		return
	}
	converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqs, serviceStart, queryTime), serviceStart)
	status.Frequency = &converted
}

// namedStatus is a status being built, with the plain ID of each stop and trip it
// names. A published ID can't be split reliably, since an agency ID can contain
// an underscore. Set those fields with the methods here, so that the two agree.
type namedStatus struct {
	*models.TripStatus
	closestStopID, nextStopID, activeTripID string
}

func (s *namedStatus) setClosestStop(agencyID, stopID string, offset int) {
	s.closestStopID = stopID
	s.ClosestStop = utils.FormCombinedID(agencyID, stopID)
	s.ClosestStopTimeOffset = offset
}

func (s *namedStatus) setNextStop(agencyID, stopID string, offset int) {
	s.nextStopID = stopID
	s.NextStop = utils.FormCombinedID(agencyID, stopID)
	s.NextStopTimeOffset = offset
}

func (s *namedStatus) setActiveTrip(agencyID, tripID string) {
	s.activeTripID = tripID
	s.ActiveTripID = utils.FormCombinedID(agencyID, tripID)
}

// tripStatusExtras carries what BuildTripStatus resolved on the way to the
// status, so a caller needing the same values does not query for them again.
//
// snapshot may be nil (no live vehicle, no in-range block, etc.); callers
// should handle that case.
type tripStatusExtras struct {
	snapshot *scheduledBlockSnapshot
	// deviationResolved reports that status.ScheduleDeviation came from a
	// TripUpdate inside Java's blockNotActive window, rather than defaulting
	// to 0.
	deviationResolved bool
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
	status *namedStatus
	extras tripStatusExtras
	err    error
}

// buildTripStatusForVehicle builds status from the caller's vehicle selection
// after any record checks. A nil vehicle means the lookup found no vehicle.
func (sb *statusBuilder) buildTripStatusForVehicle(
	ctx context.Context,
	agencyID, tripID string,
	vehicle *gtfs.Vehicle,
	serviceDate time.Time,
	currentTime time.Time,
	freqMap map[string][]gtfsdb.Frequency,
) (*namedStatus, error) {
	prepared := sb.prepareTripStatus(ctx, tripStatusInput{
		agencyID: agencyID, tripID: tripID, vehicle: vehicle, serviceDate: serviceDate, currentTime: currentTime,
	}, freqMap)
	status, _, err := sb.completeTripStatus(ctx, prepared)
	return status, err
}

func (sb *statusBuilder) prepareTripStatus(ctx context.Context, input tripStatusInput, freqMap map[string][]gtfsdb.Frequency) *preparedTripStatus {
	status := &namedStatus{TripStatus: models.NewTripStatus()}
	status.setActiveTrip(input.agencyID, input.tripID)
	status.ServiceDate = models.NewModelTime(servicedate.Of(input.serviceDate).Midnight(input.serviceDate.Location()))
	prepared := &preparedTripStatus{input: input, status: status}
	applyVehicleDescriptorFields(status, input.agencyID, input.vehicle)
	sb.buildVehicleStatus(ctx, input.vehicle, input.tripID, input.agencyID, status, input.currentTime)

	// Frequencies are reported even for CANCELED trips, so resolve the DB
	// trip ID before the early-return.
	input.dbTripID = sb.timetable.statusLookupTripID(ctx, status.activeTripID, input.tripID)
	prepared.input = input

	// Reuse the batch-fetched frequencies when supplied; single-entry handlers
	// fall back to a per-trip query.
	frequency, freqErr := sb.timetable.frequencyForEntry(ctx, freqMap, input.dbTripID, input.serviceDate, input.currentTime)
	if freqErr != nil {
		prepared.err = freqErr
		return prepared
	}
	status.Frequency = frequency
	sb.applyVehicleRecord(ctx, status, &prepared.extras, input)

	// Cancellation itself is real-time information.
	if status.Status == "CANCELED" {
		vehicleHasRealtime := input.vehicle != nil && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
		status.Predicted = prepared.extras.record.present || vehicleHasRealtime
		status.Scheduled = !status.Predicted
		return prepared
	}

	sb.applyBlockDeviation(ctx, status, &prepared.extras, input)
	return prepared
}

func (sb *statusBuilder) completeTripStatus(ctx context.Context, prepared *preparedTripStatus) (*namedStatus, *tripStatusExtras, error) {
	status, extras, input := prepared.status, &prepared.extras, prepared.input
	extras.tripBlockSequence = sb.blocks.calculateBlockTripSequence(ctx, input.tripID, input.serviceDate)
	if extras.tripBlockSequence > 0 {
		status.BlockTripSequence = extras.tripBlockSequence
	}
	if prepared.err != nil || status.Status == "CANCELED" {
		return status, extras, prepared.err
	}

	scheduleDeviation := status.ScheduleDeviation
	stopTimes := sb.timetable.statusStopTimes(ctx, input.dbTripID)
	sb.applyStatusStops(ctx, status, input, stopTimes, scheduleDeviation)

	shape := sb.timetable.statusShape(ctx, input.dbTripID)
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
		snap = sb.statusBlockSnapshot(ctx, status, input, extras.record, scheduleDeviation)
	}
	sb.applySnapshotToStatus(ctx, status, extras, input, snap)
	sb.applyShapeToStatus(ctx, status, input, snap, shape, stopTimes)

	extras.snapshot = snap
	return status, extras, nil
}

// applyVehicleDescriptorFields copies the vehicle's ID and occupancy to the status.
func applyVehicleDescriptorFields(status *namedStatus, agencyID string, vehicle *gtfs.Vehicle) {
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

// applyVehicleRecord treats a fresh trip-update record as live even when its GPS
// fix is stale. buildVehicleStatus still excludes stale coordinates and location
// timestamps; record freshness must not revive those fields.
func (sb *statusBuilder) applyVehicleRecord(ctx context.Context, status *namedStatus, extras *tripStatusExtras, input tripStatusInput) {
	extras.blockTripIDs = sb.blocks.blockShiftTripIDsSortedByStartTime(ctx, input.dbTripID, input.serviceDate)
	extras.record = sb.updates.resolveVehicleRecord(ctx, input.vehicle, extras.blockTripIDs, input.serviceDate)
	if extras.record.present {
		status.LastUpdateTime = models.NewModelTime(extras.record.time)
		status.Status, status.Phase = vehicleStatusAndPhase(input.vehicle)
	}
}

// applyBlockDeviation sets the status's deviation and predicted flag from the
// block's trip updates.
func (sb *statusBuilder) applyBlockDeviation(ctx context.Context, status *namedStatus, extras *tripStatusExtras, input tripStatusInput) {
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
	updates := sb.statusRecordUpdates(ctx, input, extras.blockTripIDs)
	scheduleDeviation, hasRealtimeTripUpdate, _ := sb.deviations.recordDeviation(ctx, updates, input.serviceDate, input.currentTime)

	if hasRealtimeTripUpdate {
		status.ScheduleDeviation = scheduleDeviation
	}
	extras.deviationResolved = hasRealtimeTripUpdate
	extras.recordUpdates = updates
	extras.recordKey = deviationRecordKey{agencyID: input.agencyID, tripID: input.dbTripID}
	if input.vehicle != nil && input.vehicle.ID != nil {
		extras.recordKey.vehicleID = input.vehicle.ID.ID
		if input.vehicle.Trip != nil {
			extras.recordKey.tripID = input.vehicle.Trip.ID.ID
		}
	}

	hasVehicleRealtimeData := input.vehicle != nil && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
	status.SetPredicted(extras.record.present || hasVehicleRealtimeData || hasRealtimeTripUpdate)
}

// statusRecordUpdates uses one vehicle's fresh record. Without a vehicle there
// is no identity connecting other block trips' updates to this trip.
func (sb *statusBuilder) statusRecordUpdates(ctx context.Context, input tripStatusInput, blockTripIDs []string) []tripUpdateForTrip {
	var updates []tripUpdateForTrip
	if input.vehicle == nil {
		updates = sb.updates.blockTripUpdates([]string{input.dbTripID})
	} else {
		updates = sb.updates.vehicleRecordUpdates(ctx, sb.updates.blockTripUpdates(blockTripIDs), input.vehicle, input.serviceDate)
	}
	if sb.updates.vehicleRecordExpired(updates) {
		return nil
	}
	return updates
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
func (sb *statusBuilder) applySnapshotToStatus(
	ctx context.Context,
	status *namedStatus,
	extras *tripStatusExtras,
	input tripStatusInput,
	snap *scheduledBlockSnapshot,
) {
	if !snapshotLocatesActiveTrip(snap) {
		return
	}
	activeAgency := input.agencyID
	if snap.ActiveTripID != input.tripID {
		activeAgency = sb.timetable.activeTripAgencyID(ctx, snap.ActiveTripID, input.agencyID)
		// Java's TripStatusBeanServiceImpl reports the active trip's sequence.
		status.BlockTripSequence = sb.blocks.activeTripBlockSequence(ctx, snap.ActiveTripID, input.serviceDate)
	}
	status.setActiveTrip(activeAgency, snap.ActiveTripID)
	status.ScheduledDistanceAlongTrip = snap.ActiveTripScheduledDistance
	if length := snap.ActiveTripShape.Length(); length > 0 {
		status.TotalDistanceAlongTrip = length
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
func applySnapshotDistanceAlongTrip(status *namedStatus, extras *tripStatusExtras, input tripStatusInput, snap *scheduledBlockSnapshot) {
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
	_, distance, onShape := snap.ActiveTripShape.Nearest(gpsPos)
	return distance, onShape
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
func (sb *statusBuilder) applyShapeToStatus(
	ctx context.Context,
	status *namedStatus,
	input tripStatusInput,
	snap *scheduledBlockSnapshot,
	shape *shapematch.Shape,
	stopTimes []gtfsdb.StopTime,
) {
	if !shape.IsLine() {
		// A trip with no shape still gets the block's scheduled position,
		// between stops when no block trip has a shape either.
		if !vehicleHasLiveCoordinates(input) {
			applySnapshotPosition(status, snap)
		}
		return
	}
	// The active trip's length takes precedence; only fall back to the target's
	// when the snapshot didn't provide one.
	if status.TotalDistanceAlongTrip == 0 {
		status.TotalDistanceAlongTrip = shape.Length()
	}

	switch {
	case vehicleHasLiveCoordinates(input):
		applyVehiclePositionOnShape(status, input.vehicle, shape)
	case snapshotLocatesActiveTrip(snap):
		applySnapshotPosition(status, snap)
	case len(stopTimes) > 0:
		// currentTime is outside the shift's schedule, so fall back to
		// within-target interpolation so position / orientation are not
		// (0, 0). scheduledDistanceAlongTrip stays at its default; Java
		// leaves it unset in this case too.
		sb.applyScheduledTripPositionToStatus(
			ctx, status, stopTimes, shape, input.currentTime, input.serviceDate,
		)
	}
}

// applyVehiclePositionOnShape snaps the vehicle's reported location to the shape.
// If the feed does not provide a bearing, it infers orientation from the heading
// of the closest shape segment at the vehicle's position.
func applyVehiclePositionOnShape(status *namedStatus, vehicle *gtfs.Vehicle, shape *shapematch.Shape) {
	if status.LastKnownLocation == nil {
		return
	}
	actualPosition := *status.LastKnownLocation
	if place, _, onShape := shape.Nearest(actualPosition); onShape {
		status.Position = place
	}
	if vehicle.Position.Bearing != nil {
		return
	}
	if inferred := shape.HeadingNear(actualPosition); inferred >= 0 {
		status.Orientation = inferred
		status.LastKnownOrientation = inferred
	}
}

// applySnapshotPosition places a bus with no live vehicle at the block's
// scheduled position: along the active trip's shape, else between stops.
func applySnapshotPosition(status *namedStatus, snap *scheduledBlockSnapshot) {
	position, orientation := snap.scheduledPosition()
	if position == nil {
		return
	}
	status.Position = *position
	if orientation >= 0 {
		status.Orientation = orientation
	}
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
func (sb *statusBuilder) statusBlockSnapshot(
	ctx context.Context,
	status *namedStatus,
	input tripStatusInput,
	record vehicleRecord,
	scheduleDeviation int,
) *scheduledBlockSnapshot {
	positionTime := input.currentTime
	if record.present {
		positionTime = record.time
	}
	effectiveTime := positionTime.Add(-time.Duration(scheduleDeviation) * time.Second)

	snap := sb.blocks.computeScheduledBlockSnapshot(ctx, input.dbTripID, effectiveTime, input.serviceDate)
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
		return sb.blocks.computeScheduledBlockSnapshot(ctx, input.dbTripID, blockStart, input.serviceDate)
	}
	return snap
}

// applySnapshotStops copies the block's scheduled stops to the status, using
// the same dwell and closest-stop rules with or without a trip-update record.
func applySnapshotStops(status *namedStatus, snap *scheduledBlockSnapshot, agencyID string) {
	stops, ok := snap.closestAndNextStops()
	if !ok {
		return
	}
	status.setNextStop(agencyID, stops.nextStopID, stops.nextOffset)
	status.setClosestStop(agencyID, stops.closestStopID, stops.closestOffset)
}
