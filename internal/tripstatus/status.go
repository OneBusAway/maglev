package tripstatus

// PROTOTYPE: copied from internal/restapi (arrivals_core.go, trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// startTripStatusAtServiceStart reports the trip status's serviceDate and frequency from serviceStart.
func startTripStatusAtServiceStart(status *models.TripStatus, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceStart, queryTime time.Time) {
	status.ServiceDate = models.NewModelTime(serviceStart)
	if status.Frequency == nil {
		return
	}
	freqs := freqMap[tripID]
	if _, activeTripID, err := utils.ExtractAgencyIDAndCodeID(status.ActiveTripID); err == nil && len(freqMap[activeTripID]) > 0 {
		freqs = freqMap[activeTripID]
	}
	if len(freqs) == 0 {
		return
	}
	converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqs, serviceStart, queryTime), serviceStart)
	status.Frequency = &converted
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
func (ts *Trips) activeTripAgencyID(ctx context.Context, bareTripID, fallbackAgency string) string {
	memo := ts.manager.GtfsDB.Queries.Memo(ctx)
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

// buildTripStatusForVehicle builds status from the caller's vehicle selection
// after any record checks. A nil vehicle means the lookup found no vehicle.
func (ts *Trips) buildTripStatusForVehicle(
	ctx context.Context,
	agencyID, tripID string,
	vehicle *gtfs.Vehicle,
	serviceDate time.Time,
	currentTime time.Time,
	freqMap map[string][]gtfsdb.Frequency,
) (*models.TripStatus, error) {
	prepared := ts.prepareTripStatus(ctx, tripStatusInput{
		agencyID: agencyID, tripID: tripID, vehicle: vehicle, serviceDate: serviceDate, currentTime: currentTime,
	}, freqMap)
	status, _, err := ts.completeTripStatus(ctx, prepared)
	return status, err
}

func (ts *Trips) prepareTripStatus(ctx context.Context, input tripStatusInput, freqMap map[string][]gtfsdb.Frequency) *preparedTripStatus {
	status := models.NewTripStatus()
	status.ActiveTripID = utils.FormCombinedID(input.agencyID, input.tripID)
	status.ServiceDate = models.NewModelTime(servicedate.Of(input.serviceDate).Midnight(input.serviceDate.Location()))
	prepared := &preparedTripStatus{input: input, status: status}
	applyVehicleDescriptorFields(status, input.agencyID, input.vehicle)
	ts.buildVehicleStatus(ctx, input.vehicle, input.tripID, input.agencyID, status, input.currentTime)

	// Frequencies are reported even for CANCELED trips, so resolve the DB
	// trip ID before the early-return.
	_, activeTripRawID, err := utils.ExtractAgencyIDAndCodeID(status.ActiveTripID)
	if err != nil {
		prepared.err = err
		return prepared
	}
	input.dbTripID = ts.statusLookupTripID(ctx, activeTripRawID, input.tripID)
	prepared.input = input

	// Reuse the batch-fetched frequencies when supplied; single-entry handlers
	// fall back to a per-trip query.
	frequency, freqErr := ts.frequencyForEntry(ctx, freqMap, input.dbTripID, input.serviceDate, input.currentTime)
	if freqErr != nil {
		prepared.err = freqErr
		return prepared
	}
	status.Frequency = frequency
	ts.applyVehicleRecord(ctx, status, &prepared.extras, input)

	// Cancellation itself is real-time information.
	if status.Status == "CANCELED" {
		vehicleHasRealtime := input.vehicle != nil && !defaultStaleDetector.Check(input.vehicle, input.currentTime)
		status.Predicted = prepared.extras.record.present || vehicleHasRealtime
		status.Scheduled = !status.Predicted
		return prepared
	}

	ts.applyBlockDeviation(ctx, status, &prepared.extras, input)
	return prepared
}

func (ts *Trips) completeTripStatus(ctx context.Context, prepared *preparedTripStatus) (*models.TripStatus, *tripStatusExtras, error) {
	status, extras, input := prepared.status, &prepared.extras, prepared.input
	extras.tripBlockSequence = ts.calculateBlockTripSequence(ctx, input.tripID, input.serviceDate)
	if extras.tripBlockSequence > 0 {
		status.BlockTripSequence = extras.tripBlockSequence
	}
	if prepared.err != nil || status.Status == "CANCELED" {
		return status, extras, prepared.err
	}

	scheduleDeviation := status.ScheduleDeviation
	stopTimes := ts.statusStopTimes(ctx, input.dbTripID)
	ts.applyStatusStops(ctx, status, input, stopTimes, scheduleDeviation)

	shapeRows := ts.statusShapeRows(ctx, input.dbTripID)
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
		snap = ts.statusBlockSnapshot(ctx, status, input, extras.record, scheduleDeviation)
	}
	ts.applySnapshotToStatus(ctx, status, extras, input, snap)
	ts.applyShapeToStatus(ctx, status, input, snap, shapeRows, stopTimes)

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
func (ts *Trips) statusLookupTripID(ctx context.Context, activeTripRawID, tripID string) string {
	if activeTripRawID == tripID {
		return activeTripRawID
	}
	_, lookupErr := ts.manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, activeTripRawID)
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
// fix is stale. buildVehicleStatus still excludes stale coordinates and location
// timestamps; record freshness must not revive those fields.
func (ts *Trips) applyVehicleRecord(ctx context.Context, status *models.TripStatus, extras *tripStatusExtras, input tripStatusInput) {
	extras.blockTripIDs = ts.blockShiftTripIDsSortedByStartTime(ctx, input.dbTripID, input.serviceDate)
	extras.record = ts.resolveVehicleRecord(ctx, input.vehicle, extras.blockTripIDs, input.serviceDate)
	if extras.record.present {
		status.LastUpdateTime = models.NewModelTime(extras.record.time)
		status.Status, status.Phase = vehicleStatusAndPhase(input.vehicle)
	}
}

// applyBlockDeviation sets the status's deviation and predicted flag from the
// block's trip updates.
func (ts *Trips) applyBlockDeviation(ctx context.Context, status *models.TripStatus, extras *tripStatusExtras, input tripStatusInput) {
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
	updates := ts.statusRecordUpdates(ctx, input, extras.blockTripIDs)
	scheduleDeviation, hasRealtimeTripUpdate, _ := ts.recordDeviation(ctx, updates, input.serviceDate, input.currentTime)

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
func (ts *Trips) statusRecordUpdates(ctx context.Context, input tripStatusInput, blockTripIDs []string) []tripUpdateForTrip {
	var updates []tripUpdateForTrip
	if input.vehicle == nil {
		updates = ts.blockTripUpdates([]string{input.dbTripID})
	} else {
		updates = ts.vehicleRecordUpdates(ctx, ts.blockTripUpdates(blockTripIDs), input.vehicle, input.serviceDate)
	}
	if ts.vehicleRecordExpired(updates) {
		return nil
	}
	return updates
}

// statusStopTimes returns the trip's stop times. A failed query logs and returns
// none, so the status falls back to what it can report without them.
func (ts *Trips) statusStopTimes(ctx context.Context, dbTripID string) []gtfsdb.StopTime {
	stopTimes, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get stop times",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return stopTimes
}

// statusShapeRows returns the trip's shape points. A failed query logs and
// returns none, so the status falls back to what it can report without them.
func (ts *Trips) statusShapeRows(ctx context.Context, dbTripID string) []gtfsdb.GetShapePointsByTripIDRow {
	shapeRows, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get shape points",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return shapeRows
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
func (ts *Trips) applySnapshotToStatus(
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
		activeAgency = ts.activeTripAgencyID(ctx, snap.ActiveTripID, input.agencyID)
		// Java's TripStatusBeanServiceImpl reports the active trip's sequence.
		status.BlockTripSequence = ts.activeTripBlockSequence(ctx, snap.ActiveTripID, input.serviceDate)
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
func (ts *Trips) applyShapeToStatus(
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
	cumulativeDistances := shapematch.CumulativeDistances(shapePoints)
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
		ts.applyScheduledTripPositionToStatus(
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
func (ts *Trips) frequencyForEntry(ctx context.Context, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceDate, currentTime time.Time) (*models.Frequency, error) {
	freqs, ok := freqMap[tripID]
	if !ok {
		rows, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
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
func selectFrequencyFromStart(freqs []gtfsdb.Frequency, serviceStart, effectiveTime time.Time) *gtfsdb.Frequency {
	for i := range freqs {
		start := serviceStart.Add(time.Duration(freqs[i].StartTime))
		end := serviceStart.Add(time.Duration(freqs[i].EndTime))
		if !effectiveTime.Before(start) && effectiveTime.Before(end) {
			return &freqs[i]
		}
	}
	return &freqs[0]
}

// calculateBlockTripSequence calculates the index of a trip within its block's ordered trip sequence
// for trips that are active on the given service date.
// Returns 0 when the sequence is unavailable, for callers that treat 0 as "no data".
func (ts *Trips) calculateBlockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	seq, ok := ts.blockTripSequence(ctx, tripID, serviceDate)
	if !ok {
		return 0
	}
	return seq
}

// activeTripBlockSequence is calculateBlockTripSequence, memoized in the
// request's snapshot cache when it has one.
func (ts *Trips) activeTripBlockSequence(ctx context.Context, tripID string, serviceDate time.Time) int {
	cache := ts.cache
	if cache == nil {
		return ts.calculateBlockTripSequence(ctx, tripID, serviceDate)
	}
	key := activeTripSequenceKey{tripID: tripID, serviceDateUnix: serviceDate.UnixNano()}
	if sequence, ok := cache.activeTripSequences[key]; ok {
		return sequence
	}
	sequence := ts.calculateBlockTripSequence(ctx, tripID, serviceDate)
	cache.activeTripSequences[key] = sequence
	return sequence
}

// blockTripSequence returns the zero-based index of a trip within its block's
// ordered sequence for the given service date, and whether it was resolved.
// Uses GetBlockTripSequence with ROW_NUMBER() window function instead of fetching all trips and looping.
func (ts *Trips) blockTripSequence(ctx context.Context, tripID string, serviceDate time.Time) (int, bool) {
	trip, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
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
	activeServiceIDs, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, formattedDate)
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
	seq, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetBlockTripSequence(ctx, gtfsdb.GetBlockTripSequenceParams{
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

// distanceToLineSegment returns the distance from a point to the closest point on a line segment
// and the projection ratio t ∈ [0,1].
func distanceToLineSegment(px, py, x1, y1, x2, y2 float64) (distance, ratio float64) {
	d, r, _, _ := shapematch.NearestOnSegment(px, py, x1, y1, x2, y2)
	return d, r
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

// inferOrientationFromShape computes the OBA orientation (degrees, 0=East, 90=North)
// for a vehicle at (lat, lon) by finding the closest shape segment and returning its heading.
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
	dLon := shapematch.WrapLongitude(to.Longitude - from.Longitude)
	deg := math.Atan2(dLat, dLon) * 180 / math.Pi
	if deg < 0 {
		deg += 360
	}
	return deg
}
