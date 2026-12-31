package restapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// tripForVehicleHandler returns trip details for the trip currently being served by a given vehicle.
func (api *RestAPI) tripForVehicleHandler(w http.ResponseWriter, r *http.Request) {
	reqLogger := logging.ForComponent(r.Context(), "http_server")
	agencyID, vehicleID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	// Format errors do not need the agency timezone. Catch them before getVehicleTripIDOr404 so
	// an unknown ID still returns a field error instead of 404. Localized parse
	// stays after the lookup, where loc is available.
	_, fieldErrors := api.parseTripParams(r, TripParamDefaults{})
	includeReferences, fieldErrors := ShouldIncludeReferences(r, fieldErrors)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	// A trip-update vehicle positions its block several times: to find the
	// active trip, its service date, and its status. They share snapshots.
	r = r.WithContext(WithSnapshotCache(r.Context(), newSnapshotCache()))

	resolved, ok := api.getVehicleTripOr404(w, r, agencyID, vehicleID)
	if !ok {
		return
	}
	agencyID, tripID := resolved.agencyID, resolved.tripID

	// BuildTripStatus and BuildTripSchedule look up the same trip, stop-time,
	// shape and frequency rows; the read memo fetches each once.
	ctx := gtfsdb.WithReadMemo(r.Context())

	agency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, agencyID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	loc, err := loadAgencyLocation(agency.ID, agency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Parse query params with the agency's timezone so that serviceDate and time
	// are localized at parse time, preventing UTC date-extraction bugs.
	params, fieldErrors := api.parseTripParams(r, TripParamDefaults{}, loc)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	currentTime := api.resolveTripQueryTime(params.Time, loc)

	var date servicedate.Date
	if params.ServiceDate != nil {
		date = servicedate.FromInstant(*params.ServiceDate, loc)
	} else {
		date, err = api.vehicleServiceDate(ctx, resolved.positionVehicle, tripID, currentTime, loc)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}
	serviceDate := date.Midnight(loc)
	serviceStart := date.Start(loc)

	vehicle := resolved.positionVehicle
	if vehicle != nil {
		vehicle = api.positionVehicleWithRecord(ctx, vehicle, serviceDate)
		if vehicle == nil {
			api.sendNotFound(w, r)
			return
		}
	}

	// Fetch the trip's frequency rows once and share them with the status builder.
	freqRows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	freqMap := map[string][]gtfsdb.Frequency{tripID: freqRows}

	var status *models.TripStatus
	var statusExtras *tripStatusExtras
	fallback := api.newSituationAgencyFallback()
	if params.IncludeStatus {
		if vehicle == nil {
			vehicle, err = api.vehicleForTrip(ctx, tripID, serviceDate)
			if err != nil {
				api.dbErrorResponse(w, r, err)
				return
			}
		}
		var statusErr error
		status, statusExtras, statusErr = api.buildTripStatusForVehicle(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, tripStatusShared{freqMap: freqMap, fallback: fallback})
		if statusErr != nil {
			reqLogger.Warn("BuildTripStatus failed",
				"tripID", tripID,
				"error", statusErr)
			status = nil
		}
		if status != nil {
			startTripStatusAtServiceStart(status, freqMap, tripID, serviceStart, currentTime)
		}
	}

	trip, ok := api.getTripOr404(ctx, w, r, agencyID, vehicleID, tripID)
	if !ok {
		return
	}

	var schedule *models.Schedule
	if params.IncludeSchedule {
		var scheduleErr error
		schedule, scheduleErr = api.BuildTripSchedule(ctx, agencyID, serviceDate, &trip, loc, currentTime)
		if scheduleErr != nil {
			api.serverErrorResponse(w, r, scheduleErr)
			return
		}
	}

	// BuildTripStatus above was given this same tripID, so when the status was
	// built its situations are this trip's and are reused here.
	situationRefs := api.tripSituationsFor(ctx, tripID, statusExtras, fallback)

	var frequency *models.Frequency
	if len(freqRows) > 0 {
		// TripDetails has one frequency field; take the window-matched row.
		converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqRows, serviceStart, currentTime), serviceStart)
		frequency = &converted
	}

	entry := &models.TripDetails{
		TripID:       utils.FormCombinedID(agencyID, tripID),
		ServiceDate:  models.NewModelTime(serviceStart),
		Frequency:    frequency,
		Status:       status,
		Schedule:     schedule,
		SituationIDs: situationIDsFromRefs(situationRefs),
	}

	references := models.NewEmptyReferences()
	// When includeReferences=false the references block is present but empty.
	if includeReferences {
		references, err = api.buildTripForVehicleReferences(ctx, agencyID, agency, trip, status, schedule, params.IncludeTrip)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		references.Situations = api.situationReferences(ctx, situationRefs, fallback)
	}

	if err := fallback.err(); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	response := models.NewEntryResponse(entry, *references, api.Clock)
	api.sendResponse(w, r, response)
}

// buildTripForVehicleReferences dereferences the IDs the entry exposes: the
// agency, the stops named by the status and schedule blocks, the routes serving
// those stops, and — when includeTrip is set or a status block was built — the
// scheduled trip record.
func (api *RestAPI) buildTripForVehicleReferences(ctx context.Context, agencyID string, agency gtfsdb.Agency, trip gtfsdb.Trip, status *models.TripStatus, schedule *models.Schedule, includeTrip bool) (*models.ReferencesModel, error) {
	references := models.NewEmptyReferences()
	reqLogger := logging.ForComponent(ctx, "http_server")
	stopIDs, err := referencedStopIDs(status, schedule)
	if err != nil {
		return nil, err
	}

	stops, uniqueRouteMap, err := BuildStopReferencesAndRouteIDsForStops(api, ctx, agencyID, stopIDs)
	if err != nil {
		return nil, err
	}
	references.Stops = stops

	routeRefs := make(map[string]models.Route, len(uniqueRouteMap))
	for combinedID, route := range uniqueRouteMap {
		routeRefs[combinedID] = routeReferenceFromStopRow(route)
	}
	references.Agencies = append(references.Agencies, models.AgencyReferenceFromDatabase(&agency))

	// The active trip belongs in references whenever the status block is present,
	// so includeTrip is only the fallback: it decides the matter solely when no
	// status block was built.
	if includeTrip || status != nil {
		// The trip's routeId must match the ID its route reference is filed under,
		// which carries the route's own agency rather than the vehicle's. The
		// vehicle-prefixed ID below is only the fallback for an unresolvable route.
		combinedRouteID := utils.FormCombinedID(agencyID, trip.RouteID)

		routeRef, err := api.routeReferenceForTrip(ctx, trip.RouteID, uniqueRouteMap)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// A dangling trips.route_id costs one reference, not the response: the
			// vehicle and its trip both resolved, and the batch reference builders
			// likewise omit rows they cannot resolve rather than failing. With no row
			// to read an agency from, the routeId keeps the vehicle's prefix.
			reqLogger.Warn("trip references non-existent route",
				"tripID", trip.ID, "routeID", trip.RouteID, "agencyID", agencyID)
		case err != nil:
			return nil, err
		default:
			combinedRouteID = routeRef.ID
			routeRefs[routeRef.ID] = routeRef
			api.appendRouteAgencyReference(ctx, references, routeRef.AgencyID, agencyID)
		}

		tripRef := models.NewTripReference(
			utils.FormCombinedID(agencyID, trip.ID),
			combinedRouteID,
			utils.FormCombinedID(agencyID, trip.ServiceID),
			nulls.StringOrEmpty(trip.TripHeadsign),
			nulls.StringOrEmpty(trip.TripShortName),
			nulls.DirectionIDString(trip.DirectionID),
			utils.FormBlockID(agencyID, nulls.StringOrEmpty(trip.BlockID), trip.ID),
			utils.FormCombinedID(agencyID, nulls.StringOrEmpty(trip.ShapeID)),
		)
		tripRef.WheelchairAccessible = utils.MapTripWheelchairAccessible(trip.WheelchairAccessible)
		references.Trips = append(references.Trips, *tripRef)
	}

	{
		linkedTripIDs := scheduleLinkedTripIDs(schedule)
		if len(linkedTripIDs) > 0 {
			linkedTrips, err := api.buildReferencedTrips(ctx, agencyID, linkedTripIDs)
			if err != nil {
				return nil, err
			}
			for _, linked := range linkedTrips {
				references.Trips = append(references.Trips, *linked)
			}
		}
	}

	references.Routes = utils.MapValues(routeRefs)

	if err := api.appendTripRouteReferences(ctx, references, agencyID); err != nil {
		return nil, err
	}

	return references, nil
}

// referencedStopIDs returns the bare stop IDs that the entry refers to and so
// need dereferencing in the response: the status block's closest and next stops,
// plus every stop the schedule block lists. Both blocks carry combined
// {agencyID}_{stopID} identifiers; the reference builders take bare ones.
func referencedStopIDs(status *models.TripStatus, schedule *models.Schedule) ([]string, error) {
	var combinedIDs []string

	if status != nil {
		combinedIDs = append(combinedIDs, status.ClosestStop, status.NextStop)
	}
	if schedule != nil {
		for _, stopTime := range schedule.StopTimes {
			combinedIDs = append(combinedIDs, stopTime.StopID)
		}
	}

	stopIDs := make([]string, 0, len(combinedIDs))
	for _, combinedID := range combinedIDs {
		if combinedID == "" {
			continue
		}

		_, stopID, err := utils.ExtractAgencyIDAndCodeID(combinedID)
		if err != nil {
			return nil, err
		}
		stopIDs = append(stopIDs, stopID)
	}

	return stopIDs, nil
}

type vehicleTripLookup struct {
	agencyID        string
	tripID          string
	positionVehicle *gtfs.Vehicle
}

// getVehicleTripOr404 returns the vehicle's trip and the agency that trip
// belongs to. The agency differs from the requested one only for a raw
// trip-update vehicle ID, whose first part is not an agency: see responseVehicleID.
//
// A vehicle known only from a trip update, including one go-gtfs lists when a
// feed serves trip updates at its vehicle positions URL, is found through its
// block record, so it gets the same record checks as the arrivals reporting it.
func (api *RestAPI) getVehicleTripOr404(w http.ResponseWriter, r *http.Request, agencyID, vehicleID string) (vehicleTripLookup, bool) {
	vehicle, err := api.GtfsManager.GetVehicleByID(agencyID, vehicleID)
	if err != nil || isTripUpdateVehicle(vehicle) {
		tripAgencyID, tripID, found := api.tripUpdateVehicleTrip(r.Context(), agencyID, vehicleID)
		if !found {
			api.sendNotFound(w, r)
		}
		return vehicleTripLookup{agencyID: tripAgencyID, tripID: tripID}, found
	}

	reqLogger := logging.ForComponent(r.Context(), "http_server")
	// Return 404 when vehicle has no associated trip (idle vehicle)
	// or when the trip ID is empty (avoiding a futile DB lookup)
	if vehicle == nil || vehicle.Trip == nil || vehicle.Trip.ID.ID == "" {
		reqLogger.Debug("vehicle has no current trip (idle)",
			"vehicleID", vehicleID, "agencyID", agencyID)
		api.sendNotFound(w, r)
		return vehicleTripLookup{}, false
	}
	return vehicleTripLookup{agencyID: agencyID, tripID: vehicle.Trip.ID.ID, positionVehicle: vehicle}, true
}

func (api *RestAPI) getTripOr404(ctx context.Context, w http.ResponseWriter, r *http.Request, agencyID, vehicleID, tripID string) (gtfsdb.Trip, bool) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		// If the trip doesn't exist in our DB (sql.ErrNoRows), return 404 instead of 500
		if errors.Is(err, sql.ErrNoRows) {
			reqLogger.Warn("vehicle references non-existent trip",
				"vehicleID", vehicleID, "tripID", tripID, "agencyID", agencyID)
			api.sendNotFound(w, r)
			return gtfsdb.Trip{}, false
		}
		reqLogger.Error("database error fetching trip",
			"error", err,
			"tripID", tripID,
			"agencyID", agencyID)
		api.serverErrorResponse(w, r, err)
		return gtfsdb.Trip{}, false
	}
	return trip, true
}
