package restapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	gtfs "github.com/OneBusAway/go-gtfs"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// vehiclesForAgencyHandler returns real-time vehicle positions for all vehicles operated by a given agency.
func (api *RestAPI) vehiclesForAgencyHandler(w http.ResponseWriter, r *http.Request) {
	reqLogger := logging.ForComponent(r.Context(), "http_server")
	id, ok := api.extractAndValidateID(w, r)
	if !ok {
		return
	}

	includeReferences, fieldErrors := ShouldIncludeReferences(r, nil)

	var ageInSeconds *int32
	if val := r.URL.Query().Get("ageInSeconds"); val != "" {
		if parsed, err := strconv.ParseInt(val, 10, 32); err == nil {
			v := int32(parsed)
			ageInSeconds = &v
		} else {
			if fieldErrors == nil {
				fieldErrors = make(map[string][]string)
			}
			fieldErrors["ageInSeconds"] = []string{`Invalid field value for field "ageInSeconds".`}
		}
	}

	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	// Format errors do not need the agency timezone. Catch them before FindAgency so
	// an unknown ID still returns a field error instead of 200 (empty list). Localized parse
	// stays after the lookup, where loc is available.
	if timeParam := r.URL.Query().Get("time"); timeParam != "" {
		_, _, fieldErrors, ok := utils.ParseTimeParameterOrNow(timeParam, time.UTC, api.Clock)
		if !ok {
			api.validationErrorResponse(w, r, fieldErrors)
			return
		}
	}

	// Vehicles frequently share a block, and BuildTripStatus resolves the whole
	// block each time it runs. The snapshot cache lets every vehicle on a block pay
	// for that once per request instead of once per vehicle.
	ctx := WithSnapshotCache(r.Context(), newSnapshotCache())

	agency, err := api.GtfsManager.FindAgency(ctx, id)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	if agency == nil {
		// Unknown/untracked agency: empty list, outOfRange=false.
		api.sendResponse(w, r, models.NewListResponseWithRange([]any{}, *models.NewEmptyReferences(), false, api.Clock, false))
		return
	}

	// Parse requested reference time for status entries, falling back to server clock if absent.
	loc, err := loadAgencyLocation(agency.ID, agency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	referenceTime := api.Clock.Now().In(loc)
	if timeParam := r.URL.Query().Get("time"); timeParam != "" {
		_, parsedTime, fieldErrors, ok := utils.ParseTimeParameterOrNow(timeParam, loc, api.Clock)
		if !ok {
			api.validationErrorResponse(w, r, fieldErrors)
			return
		}
		referenceTime = parsedTime
	}

	vehiclesForAgency, err := api.GtfsManager.VehiclesForAgencyID(ctx, id)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// ageInSeconds: absent or negative = no filter; any value >= 0 applies a strict cutoff.
	if ageInSeconds != nil && *ageInSeconds >= 0 {
		cutoff := referenceTime.Add(-time.Duration(*ageInSeconds) * time.Second)
		filtered := vehiclesForAgency[:0]
		for _, vehicle := range vehiclesForAgency {
			if !api.GtfsManager.GetVehicleLastUpdateTime(&vehicle).Before(cutoff) {
				filtered = append(filtered, vehicle)
			}
		}
		vehiclesForAgency = filtered
	}

	vehiclesList := make([]models.VehicleStatus, 0, len(vehiclesForAgency))
	tripCutoff := referenceTime.Add(-tripUpdateMaxAge)

	// Collect unique route IDs and batch-fetch routes
	routeIDSet := make(map[string]struct{})
	for _, vehicle := range vehiclesForAgency {
		if vehicle.Trip != nil {
			routeIDSet[vehicle.Trip.ID.RouteID] = struct{}{}
		}
	}
	routeIDs := make([]string, 0, len(routeIDSet))
	for routeID := range routeIDSet {
		routeIDs = append(routeIDs, routeID)
	}
	routes, err := api.GtfsManager.GtfsDB.Queries.GetRoutesByIDs(ctx, routeIDs)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	routeByID := make(map[string]gtfsdb.Route, len(routes))
	for _, route := range routes {
		routeByID[route.ID] = route
	}

	// Maps to build references
	routeRefs := make(map[string]models.Route)
	tripIDsForRefs := make(map[string]string)
	situations := newSituationCollector()

	// Stops named by each entry's closestStop and nextStop. #1195 requires them in
	// references.stops, otherwise those IDs point at nothing.
	var stopIDs []string

	// Populated lazily by frequencyForEntry, so trips shared by several vehicles
	// are queried once per request rather than once per vehicle.
	freqMap := make(map[string][]gtfsdb.Frequency)

	for _, vehicle := range vehiclesForAgency {
		if ctx.Err() != nil {
			api.clientCanceledResponse(w, r, ctx.Err())
			return
		}

		if vehicle.ID == nil {
			reqLogger.Warn("skipping vehicle with nil ID descriptor", "agencyID", id)
			continue
		}
		vid := vehicle.ID.ID
		vehicleStatus := models.NewVehicleStatus()
		vehicleStatus.VehicleID = vid

		// Update times default to 0 when no real update exists.
		if vehicle.Timestamp != nil {
			ts := models.NewModelTime(*vehicle.Timestamp)
			vehicleStatus.LastLocationUpdateTime = ts
			vehicleStatus.LastUpdateTime = ts
		}

		// Set location if available
		if vehicle.Position != nil && vehicle.Position.Latitude != nil && vehicle.Position.Longitude != nil {
			vehicleStatus.Location = &models.Location{
				Lat: float64(*vehicle.Position.Latitude),
				Lon: float64(*vehicle.Position.Longitude),
			}
		}

		// Set status and phase based on current status
		vehicleStatus.Status, vehicleStatus.Phase = GetVehicleStatusAndPhase(&vehicle)
		if vehicle.Trip != nil && vehicle.OccupancyStatus != nil {
			vehicleStatus.OccupancyStatus = vehicle.OccupancyStatus.String()
		}

		if vehicle.Trip != nil {
			// Resolve the executing trip and its service date: the trip's
			// start_date when the vehicle sends one, else the schedule's date,
			// which allows for an overnight run.
			activeTripID, serviceDay := api.resolveVehicleActiveTrip(ctx, vehicle.Trip.ID, referenceTime)
			loc := referenceTime.Location()
			serviceDateTime := serviceDay.Midnight(loc)
			// Where midnight is skipped, Go can move it into the previous day.
			// Use an instant on the service day to match trip update start dates.
			updateServiceDate := serviceDateTime
			if servicedate.Of(updateServiceDate) != serviceDay {
				updateServiceDate = time.Date(serviceDay.Year, serviceDay.Month, serviceDay.Day, 12, 0, 0, 0, loc)
			}
			if api.agencyVehicleTripExpired(ctx, &vehicle, updateServiceDate, tripCutoff) {
				vehiclesList = append(vehiclesList, vehicleStatus)
				continue
			}

			tripAgencyID := id
			if route, ok := routeByID[vehicle.Trip.ID.RouteID]; ok && route.AgencyID != "" {
				tripAgencyID = route.AgencyID
			}
			vehicleStatus.TripID = utils.FormCombinedID(tripAgencyID, vehicle.Trip.ID.ID)
			tripStatus := models.NewTripStatus()
			tripStatus.ActiveTripID = utils.FormCombinedID(id, activeTripID)
			// Resolve the block trip sequence for the active (not nominal) trip,
			// so it reflects the position of the trip actually being executed.
			// Pass the calendar service date (local midnight), not referenceTime:
			// blockTripSequence uses servicedate.FromInstant, and on DST days that
			// skip 00:00 the day's Start instant equals 23:00 of the previous
			// calendar day — FromInstant would then look up the next day's
			// services and miss a still-active previous-day trip.
			if seq, ok := api.blockTripSequence(ctx, activeTripID, serviceDateTime); ok {
				tripStatus.BlockTripSequence = seq
			} else {
				tripStatus.BlockTripSequence = -1
			}
			tripStatus.Phase = vehicleStatus.Phase
			tripStatus.Status = vehicleStatus.Status

			// Add position information to trip status
			if vehicle.Position != nil && vehicle.Position.Latitude != nil && vehicle.Position.Longitude != nil {
				tripStatus.Position = models.Location{
					Lat: float64(*vehicle.Position.Latitude),
					Lon: float64(*vehicle.Position.Longitude),
				}
			}

			// Add orientation if available (convert from GTFS bearing to OBA orientation)
			if vehicle.Position != nil && vehicle.Position.Bearing != nil {
				// Convert from GTFS bearing (0° = North, 90° = East) to OBA orientation (0° = East, 90° = North)
				// OBA orientation = (90 - GTFS bearing) mod 360
				obaOrientation := (90 - *vehicle.Position.Bearing)
				if obaOrientation < 0 {
					obaOrientation += 360
				}
				tripStatus.Orientation = float64(obaOrientation)
			}

			// Trip status update times default to 0 when no real update exists.
			if vehicle.Timestamp != nil {
				ts := models.NewModelTime(*vehicle.Timestamp)
				tripStatus.LastUpdateTime = ts
				tripStatus.LastLocationUpdateTime = ts
			}

			tripStatus.ServiceDate = models.NewModelTime(serviceDateTime)

			tripStatus.OccupancyStatus = vehicleStatus.OccupancyStatus

			vehicleStatus.TripStatus = tripStatus

			tripIDsForRefs[vehicle.Trip.ID.ID] = vehicle.Trip.ID.RouteID

			// Add the nominal trip's route to references (from batch-fetched map).
			if route, ok := routeByID[vehicle.Trip.ID.RouteID]; ok {
				addRouteReference(routeRefs, route)
			}

			// An interlined vehicle executes a trip that can belong to another
			// route, and that route is only known once the trip below resolves.
			activeRouteID := vehicle.Trip.ID.RouteID

			// For interlining, also add the active trip and its route to references.
			if activeTripID != vehicle.Trip.ID.ID {
				if activeTrip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, activeTripID); err == nil {
					activeRouteID = activeTrip.RouteID
					activeAgencyID := api.activeTripAgencyID(ctx, activeTripID, id)
					tripStatus.ActiveTripID = utils.FormCombinedID(activeAgencyID, activeTripID)
					tripIDsForRefs[activeTripID] = activeTrip.RouteID
					activeRoute, ok := routeByID[activeTrip.RouteID]
					if !ok {
						if fetched, err := api.GtfsManager.GtfsDB.Queries.GetRoute(ctx, activeTrip.RouteID); err == nil {
							activeRoute, ok = fetched, true
							// Cache it so the situation lookup below stays free of queries.
							routeByID[activeTrip.RouteID] = fetched
						}
					}
					if ok {
						addRouteReference(routeRefs, activeRoute)
					}
				}
			}

			tripStatus.SituationIDs = situations.addRefs(api.vehicleSituationRefs(ctx,
				tripRouteRef{tripID: activeTripID, routeID: activeRouteID},
				tripRouteRef{tripID: vehicle.Trip.ID.ID, routeID: vehicle.Trip.ID.RouteID},
				routeByID,
			))

			// The vehicle's StopID and CurrentStopSequence refer to its nominal
			// trip, even if activeTripId is an interlined trip.
			api.fillTripStatusFromSharedBuilder(ctx, tripStatus, id, vehicle.Trip.ID.ID, &vehicle,
				serviceDateTime, referenceTime, freqMap)

			statusStopIDs, err := referencedStopIDs(tripStatus, nil)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}
			stopIDs = append(stopIDs, statusStopIDs...)
		} else {
			defaultTripStatus := models.NewTripStatus()
			defaultTripStatus.Status = "default"
			defaultTripStatus.Phase = "scheduled"
			vehicleStatus.TripStatus = defaultTripStatus
		}

		vehiclesList = append(vehiclesList, vehicleStatus)
	}

	// Omit references entirely when includeReferences=false.
	references := models.NewEmptyReferences()
	if includeReferences {
		if len(vehiclesList) > 0 {
			references.Agencies = []models.AgencyReference{models.AgencyReferenceFromDatabase(agency)}
		}

		stops, stopRoutes, err := BuildStopReferencesAndRouteIDsForStops(api, ctx, id, stopIDs)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		references.Stops = stops
		// A stop reference lists the routes serving it, so those routes belong here
		// too or the stop entries point at routes that are themselves absent. Stops
		// are often shared between agencies, so those routes can belong to an agency
		// other than the one requested, and that agency has to be referenced as well.
		for combinedRouteID, stopRoute := range stopRoutes {
			if _, exists := routeRefs[combinedRouteID]; !exists {
				routeRefs[combinedRouteID] = routeReferenceFromStopRow(stopRoute)
			}
			api.appendRouteAgencyReference(ctx, references, stopRoute.AgencyID, id)
		}

		// Built after the merge above so the stops' routes are included.
		routeRefList := make([]models.Route, 0, len(routeRefs))
		for _, routeRef := range routeRefs {
			routeRefList = append(routeRefList, routeRef)
		}

		references.Routes = routeRefList
		tripRefList, err := api.buildVehiclesForAgencyTripReferences(ctx, id, tripIDsForRefs, routeByID)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		references.Trips = tripRefList
		references.Situations = api.situationReferences(ctx, situations.refs)
	}

	// Spec: this endpoint returns all matching vehicles, so limitExceeded is always false.
	const outOfRange, limitExceeded = false, false
	response := models.NewListResponseWithRange(vehiclesList, *references, outOfRange, api.Clock, limitExceeded)
	api.sendResponse(w, r, response)
}

// agencyVehicleTripExpired applies the trip visibility window without
// removing the vehicle record. An undated report retains its existing trip.
func (api *RestAPI) agencyVehicleTripExpired(ctx context.Context, vehicle *gtfs.Vehicle, serviceDate, cutoff time.Time) bool {
	lastUpdate := api.GtfsManager.GetVehicleLastUpdateTime(vehicle)
	if !lastUpdate.IsZero() && !lastUpdate.Before(cutoff) {
		return false
	}
	for _, update := range api.vehicleBlockTripUpdates(ctx, vehicle, serviceDate) {
		if ts := update.tu.Timestamp; ts != nil && ts.After(lastUpdate) && tripUpdateOnServiceDate(update.tu, serviceDate) {
			lastUpdate = *ts
		}
	}
	return !lastUpdate.IsZero() && lastUpdate.Before(cutoff)
}

// fillTripStatusFromSharedBuilder populates the tripStatus fields this handler
// does not compute itself: the stop-relative fields, the distance fields,
// scheduleDeviation, predicted and lastKnownLocation, plus orientation when the
// vehicle has no bearing. Every other real-time endpoint gets them from
// BuildTripStatus; this one carried a reduced copy of the logic and left them at
// their zero values (#1195).
//
// Only those fields are copied over. This endpoint resolves activeTripId,
// blockTripSequence, status, phase, position, orientation and the update times
// itself, and several of them deliberately differ from what the builder produces:
// blockTripSequence reports -1 rather than 0 when it cannot be resolved, and
// BuildVehicleStatus returns early for a vehicle it judges stale, which would
// leave position at (0, 0) beside a real location at the top level. Copying the
// whole status and then undoing the differences would leave this endpoint's
// behaviour at the mercy of later changes to the builder, so the narrow direction
// is deliberate.
//
// A failure leaves the fields at the zero values the endpoint emitted before, so
// the entry degrades to its old shape instead of the request failing.
func (api *RestAPI) fillTripStatusFromSharedBuilder(
	ctx context.Context,
	status *models.TripStatus,
	agencyID, tripID string,
	vehicle *gtfs.Vehicle,
	serviceDate, currentTime time.Time,
	freqMap map[string][]gtfsdb.Frequency,
) {
	built, _, err := api.BuildTripStatus(ctx, agencyID, tripID, vehicle, serviceDate, currentTime, freqMap)
	if err != nil || built == nil {
		logging.ForComponent(ctx, "http_server").Warn("BuildTripStatus failed, leaving tripStatus spec fields unset",
			"tripID", tripID, "error", err)
		return
	}

	status.ClosestStop = built.ClosestStop
	status.ClosestStopTimeOffset = built.ClosestStopTimeOffset
	status.NextStop = built.NextStop
	status.NextStopTimeOffset = built.NextStopTimeOffset
	status.ScheduleDeviation = built.ScheduleDeviation
	status.ScheduledDistanceAlongTrip = built.ScheduledDistanceAlongTrip
	status.TotalDistanceAlongTrip = built.TotalDistanceAlongTrip
	status.DistanceAlongTrip = built.DistanceAlongTrip
	// SetPredicted keeps Scheduled as its inverse.
	status.SetPredicted(built.Predicted)

	// The builder only sets LastKnownLocation from a live position, so a stale
	// vehicle keeps its old output. Without a bearing, the handler has no
	// orientation of its own and the builder's is inferred from the shape (#2483).
	if built.LastKnownLocation != nil {
		status.LastKnownLocation = built.LastKnownLocation
		if vehicle.Position == nil || vehicle.Position.Bearing == nil {
			status.Orientation = built.Orientation
		}
	}
}

func (api *RestAPI) buildVehiclesForAgencyTripReferences(
	ctx context.Context,
	agencyID string,
	tripIDs map[string]string,
	routesByID map[string]gtfsdb.Route,
) ([]models.Trip, error) {
	if len(tripIDs) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(tripIDs))
	for tripID := range tripIDs {
		ids = append(ids, tripID)
	}
	trips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	tripRefList := make([]models.Trip, 0, len(trips)+len(tripIDs))
	found := make(map[string]struct{}, len(trips))
	for _, trip := range trips {
		found[trip.ID] = struct{}{}
		tripAgencyID := agencyID
		if route, ok := routesByID[trip.RouteID]; ok && route.AgencyID != "" {
			tripAgencyID = route.AgencyID
		}
		tripRefList = append(tripRefList, tripReferenceFromRow(tripAgencyID, trip))
	}
	for tripID, routeID := range tripIDs {
		if _, ok := found[tripID]; !ok {
			stubAgencyID := agencyID
			if route, ok := routesByID[routeID]; ok && route.AgencyID != "" {
				stubAgencyID = route.AgencyID
			}
			tripRefList = append(tripRefList, models.Trip{
				ID:      utils.FormCombinedID(stubAgencyID, tripID),
				RouteID: utils.FormCombinedID(stubAgencyID, routeID),
			})
		}
	}
	return tripRefList, nil
}

// addRouteReference inserts a route reference keyed by its combined agencyID_routeID.
func addRouteReference(routeRefs map[string]models.Route, route gtfsdb.Route) {
	combinedRouteID := utils.FormCombinedID(route.AgencyID, route.ID)
	routeRefs[combinedRouteID] = models.NewRoute(
		combinedRouteID, route.AgencyID,
		nulls.StringOrEmpty(route.ShortName),
		nulls.StringOrEmpty(route.LongName),
		nulls.StringOrEmpty(route.Desc),
		models.RouteType(route.Type),
		nulls.StringOrEmpty(route.Url),
		nulls.StringOrEmpty(route.Color),
		nulls.StringOrEmpty(route.TextColor),
	)
}
