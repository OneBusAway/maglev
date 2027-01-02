package restapi

import (
	"context"
	"math"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// StaleDetector checks whether a vehicle's real-time data is too old to trust.
//
// Java reference: GtfsRealtimeSource.handleCombinedUpdates()
// onebusaway-transit-data-federation/src/main/java/org/onebusaway/transit_data_federation/impl/realtime/gtfs_realtime/GtfsRealtimeSource.java
//
// The Java implementation removes vehicle records from the active map when their
// last update time is more than 15 minutes in the past. We mirror that threshold
// here so stale vehicles are treated as absent rather than as live vehicles.
type StaleDetector struct {
	threshold time.Duration
}

func NewStaleDetector() *StaleDetector {
	return &StaleDetector{threshold: 15 * time.Minute}
}

func (d *StaleDetector) Check(vehicle *gtfs.Vehicle, currentTime time.Time) bool {
	if vehicle == nil {
		return true
	}
	if vehicle.Timestamp == nil {
		return vehicle.Position == nil
	}
	// Absolute gap: currentTime may precede vehicle.Timestamp when a `time` query param is set.
	return (currentTime.Sub(*vehicle.Timestamp)).Abs() > d.threshold
}

var defaultStaleDetector = NewStaleDetector()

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

// GetVehicleStatusAndPhase returns the OBA status and phase for a vehicle.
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
func GetVehicleStatusAndPhase(vehicle *gtfs.Vehicle) (status string, phase string) {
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

func (api *RestAPI) BuildVehicleStatus(
	ctx context.Context,
	vehicle *gtfs.Vehicle,
	tripID string,
	agencyID string,
	status *models.TripStatus,
	currentTime time.Time,
) {
	if vehicle == nil || defaultStaleDetector.Check(vehicle, currentTime) {
		status.Status, status.Phase = GetVehicleStatusAndPhase(nil)
		return
	}

	lastUpdateTime := api.GtfsManager.GetVehicleLastUpdateTime(vehicle)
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

	status.Status, status.Phase = GetVehicleStatusAndPhase(vehicle)

	if vehicle.Trip != nil && vehicle.Trip.ID.ID != "" {
		activeAgency := agencyID
		if vehicle.Trip.ID.ID != tripID {
			activeAgency = api.activeTripAgencyID(ctx, vehicle.Trip.ID.ID, agencyID)
		}
		status.ActiveTripID = utils.FormCombinedID(activeAgency, vehicle.Trip.ID.ID)
	} else {
		status.ActiveTripID = utils.FormCombinedID(agencyID, tripID)
	}
}

// resolveActiveTripID returns the trip actually being executed at referenceTime
// within nominalTripID's block (interlining, spec Extension 5b), and the service
// calendar date it runs on. That date is the previous day's when the
// match is a trip from the previous service day running past 24:00. A blockless
// trip uses the block named after its own ID. When no block trip's window
// contains referenceTime, it falls back to nominalTripID on the date trip-details
// reports for it, which also allows for a trip running late.
func (api *RestAPI) resolveActiveTripID(ctx context.Context, nominalTripID string, referenceTime time.Time) (string, servicedate.Date) {
	serviceDay := servicedate.Of(referenceTime)
	nominalTrip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, nominalTripID)
	if err != nil {
		return nominalTripID, serviceDay
	}

	loc := referenceTime.Location()

	block, err := api.blockKeyOf(ctx, nominalTrip)
	if err != nil {
		return nominalTripID, api.nominalTripServiceDate(ctx, nominalTrip, referenceTime)
	}

	// Check the current service day, then the previous day for trips whose windows
	// run past 24:00 (GTFS allows e.g. 25:30:00). Each day's offset is measured from
	// its own Start, because two Starts are 23h or 25h apart when the clocks change.
	if tripID, ok := api.activeTripInBlockAt(ctx, block, serviceDay, int64(referenceTime.Sub(serviceDay.Start(loc)))); ok {
		return tripID, serviceDay
	}
	// Step back by calendar date: subtracting a day from referenceTime can land in
	// a skipped midnight hour, which Go moves to the day before.
	prevDay := serviceDay.AddDays(-1)
	if tripID, ok := api.activeTripInBlockAt(ctx, block, prevDay, int64(referenceTime.Sub(prevDay.Start(loc)))); ok {
		return tripID, prevDay
	}

	return nominalTripID, api.nominalTripServiceDate(ctx, nominalTrip, referenceTime)
}

// resolveVehicleActiveTrip is resolveActiveTripID for a vehicle's reported
// trip. A trip with a start_date names its own service day, as
// vehicleServiceDate does for trip-for-vehicle, so only that day's block is
// searched for the trip running at referenceTime. Without a start_date the
// day is inferred from the schedule.
func (api *RestAPI) resolveVehicleActiveTrip(ctx context.Context, tripID gtfs.TripID, referenceTime time.Time) (string, servicedate.Date) {
	if !tripID.HasStartDate {
		return api.resolveActiveTripID(ctx, tripID.ID, referenceTime)
	}
	serviceDay := servicedate.Of(tripID.StartDate)
	nominalTrip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, tripID.ID)
	if err != nil {
		return tripID.ID, serviceDay
	}
	block, err := api.blockKeyOf(ctx, nominalTrip)
	if err != nil {
		return tripID.ID, serviceDay
	}
	offset := int64(referenceTime.Sub(serviceDay.Start(referenceTime.Location())))
	if activeTripID, ok := api.activeTripInBlockAt(ctx, block, serviceDay, offset); ok {
		return activeTripID, serviceDay
	}
	return tripID.ID, serviceDay
}

// nominalTripServiceDate returns the calendar date of the
// instance of trip running at referenceTime, or referenceTime's date when the
// calendar can't be read.
func (api *RestAPI) nominalTripServiceDate(ctx context.Context, trip gtfsdb.Trip, referenceTime time.Time) servicedate.Date {
	date, err := api.runningServiceDateForTrip(ctx, trip, referenceTime, referenceTime.Location())
	if err != nil {
		return servicedate.Of(referenceTime)
	}
	return date
}

// blockKeyOf returns the key of trip's block: the agency of its route and its
// effective block ID.
func (api *RestAPI) blockKeyOf(ctx context.Context, trip gtfsdb.Trip) (blockTripsKey, error) {
	route, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetRoute(ctx, trip.RouteID)
	if err != nil {
		return blockTripsKey{}, err
	}
	return blockTripsKey{agencyID: route.AgencyID, blockID: nulls.StringOrEmpty(gtfsdb.EffectiveBlockID(trip))}, nil
}

// activeTripInBlockAt returns the block trip whose scheduled window contains
// offsetNs on serviceDay's active services, if any.
func (api *RestAPI) activeTripInBlockAt(ctx context.Context, block blockTripsKey, serviceDay servicedate.Date, offsetNs int64) (string, bool) {
	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, serviceDay.String())
	if err != nil || len(serviceIDs) == 0 {
		return "", false
	}

	blockTrips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByBlockIDOrdered(ctx, gtfsdb.GetTripsByBlockIDOrderedParams{
		BlockID:    nulls.String(block.blockID),
		AgencyID:   block.agencyID,
		ServiceIds: serviceIDs,
	})
	if err != nil {
		return "", false
	}

	for _, bt := range blockTrips {
		if !bt.EarliestTime.Valid || !bt.LatestTime.Valid {
			continue
		}
		if offsetNs >= bt.EarliestTime.Int64 && offsetNs <= bt.LatestTime.Int64 {
			return bt.ID, true
		}
	}

	return "", false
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
	dist, _, projLat, projLon := projectOntoSegment(px, py, x1, y1, x2, y2)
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
		d, ratio, _, _ := projectOntoSegment(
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

// tripRouteRef pairs a trip with the route it runs on. Interlining puts the two
// trips of one entry on different routes, so a lookup that reused one route for
// both would ask for alerts on a route the other trip never serves.
type tripRouteRef struct {
	tripID  string
	routeID string
}

// vehicleSituationRefs resolves the alerts affecting one vehicle, taking each
// route's agency from the routes already batch-fetched for the response so the
// per-vehicle path issues no lookups of its own. A route absent from that batch
// falls back to resolving the trip's route directly.
//
// Interlining puts the vehicle on a trip other than the one it reports, and the
// response still carries the nominal trip and its route, so alerts informed
// about either trip belong on the entry.
func (api *RestAPI) vehicleSituationRefs(ctx context.Context, active, nominal tripRouteRef, routeByID map[string]gtfsdb.Route) []situationRef {
	refsFor := func(ref tripRouteRef) []situationRef {
		route, indexed := routeByID[ref.routeID]
		if !indexed {
			return api.situationRefsForTrip(ctx, ref.tripID)
		}

		return situationRefsFromAlerts(api.GtfsManager.GetAlertsByIDs(ref.tripID, ref.routeID, route.AgencyID), api.GtfsManager.FirstStaticAgencyID())
	}

	refs := refsFor(active)
	if nominal == active {
		return refs
	}

	return dedupeSituationRefs(append(refs, refsFor(nominal)...))
}
