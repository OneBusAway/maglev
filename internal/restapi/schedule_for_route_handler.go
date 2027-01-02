package restapi

import (
	"context"
	"net/http"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// pickupDropOffNotAvailable is GTFS pickup_type and drop_off_type 1:
// passengers cannot board, or cannot alight, at that stop.
const pickupDropOffNotAvailable int64 = 1

// scheduleForRouteHandler returns the full schedule for a route on a given date,
// organized by stop-trip groupings with associated service IDs.
func (api *RestAPI) scheduleForRouteHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, referenceErrors := ShouldIncludeReferences(r, nil)
	if len(referenceErrors) > 0 {
		api.validationErrorResponse(w, r, referenceErrors)
		return
	}

	agencyID, routeID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	dateParam := r.URL.Query().Get("date")
	ctx := r.Context()

	// An unparseable date is a field error even when the ID resolves to nothing, so it has
	// to be caught before the route/agency lookup below. Resolving the date to a service date
	// needs that agency's timezone, so the parse itself stays where it is.
	if dateParam != "" {
		if err := utils.ValidateServiceDate(dateParam); err != nil {
			api.validationErrorResponse(w, r, map[string][]string{"date": {err.Error()}})
			return
		}
	}

	route, err := api.GtfsManager.GtfsDB.Queries.GetRoute(ctx, routeID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	if route.ID == "" || route.AgencyID != agencyID {
		api.sendNotFound(w, r)
		return
	}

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

	now := api.Clock.Now().In(loc)
	serviceDay := serviceDayFromQueryDate(dateParam, loc, now)
	// scheduleDate is the base clients add stop-time durations to. That base is
	// the service-day start, which is not local midnight on a DST transition day.
	targetDate := serviceDay.String()
	scheduleDate := serviceDay.Start(loc).UnixMilli()

	agencyModel := models.AgencyReferenceFromDatabase(&agency)
	routeModel := models.NewRoute(
		utils.FormCombinedID(agencyID, route.ID),
		route.AgencyID,
		nulls.StringOrEmpty(route.ShortName),
		nulls.StringOrEmpty(route.LongName),
		nulls.StringOrEmpty(route.Desc),
		models.RouteType(route.Type),
		nulls.StringOrEmpty(route.Url),
		nulls.StringOrEmpty(route.Color),
		nulls.StringOrEmpty(route.TextColor))

	serviceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, targetDate)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// noTripsResponse distinguishes the two empty-schedule cases for this route
	// using the planned service span (wiki SD-01): outside [first, last] is
	// ServiceDateOutOfRange; inside with no trips that day is NoServiceThatDay.
	// Both return body code 200 with an empty-schedule body.
	noTripsResponse := func() (models.ResponseModel, error) {
		span, err := api.GtfsManager.GtfsDB.Queries.GetRouteServiceSpan(ctx, routeID)
		if err != nil {
			return models.ResponseModel{}, err
		}
		first, err := gtfsdb.CoalesceYYYYMMDD(span.FirstDate)
		if err != nil {
			return models.ResponseModel{}, err
		}
		last, err := gtfsdb.CoalesceYYYYMMDD(span.LastDate)
		if err != nil {
			return models.ResponseModel{}, err
		}
		text := "NoServiceThatDay"
		if first == "" || last == "" || targetDate < first || targetDate > last {
			text = "ServiceDateOutOfRange"
		}
		return buildNoServiceResponse(noServiceResponseParams{
			agencyID:          agencyID,
			routeID:           routeID,
			scheduleDate:      scheduleDate,
			agencyModel:       agencyModel,
			routeModel:        routeModel,
			text:              text,
			includeReferences: includeReferences,
			clk:               api.Clock,
		}), nil
	}

	if len(serviceIDs) == 0 {
		resp, err := noTripsResponse()
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		api.sendResponse(w, r, resp)
		return
	}

	trips, err := api.GtfsManager.GtfsDB.Queries.GetTripsForRouteInActiveServiceIDs(ctx, gtfsdb.GetTripsForRouteInActiveServiceIDsParams{
		RouteID:    routeID,
		ServiceIds: serviceIDs,
	})
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	if len(trips) == 0 {
		resp, err := noTripsResponse()
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		api.sendResponse(w, r, resp)
		return
	}

	routeSvcIDs := make(map[string]bool)
	combinedServiceIDs := make([]string, 0, len(trips))
	for _, trip := range trips {
		if !routeSvcIDs[trip.ServiceID] {
			routeSvcIDs[trip.ServiceID] = true
			combinedServiceIDs = append(combinedServiceIDs, utils.FormCombinedID(agencyID, trip.ServiceID))
		}
	}

	routeRefs := make(map[string]models.Route)
	tripIDsSet := make(map[string]bool)

	routeRefs[utils.FormCombinedID(agencyID, route.ID)] = routeModel

	dirGroups := groupTripsByDirection(trips)
	var stopTripGroupings []models.StopTripGrouping
	globalStopIDSet := make(map[string]struct{})
	var stopTimesRefs [][]models.RouteStopTime

	for _, group := range dirGroups {
		if ctx.Err() != nil {
			api.clientCanceledResponse(w, r, ctx.Err())
			return
		}

		tripsInGroup := group.Trips

		rawTripIDs := make([]string, 0, len(tripsInGroup))
		for _, trip := range tripsInGroup {
			rawTripIDs = append(rawTripIDs, trip.ID)
		}

		allStopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTripIDs(ctx, rawTripIDs)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		stopTimesByTrip := make(map[string][]gtfsdb.StopTime, len(tripsInGroup))
		for _, st := range allStopTimes {
			stopTimesByTrip[st.TripID] = append(stopTimesByTrip[st.TripID], st)
		}

		orderedStopIDs, err := api.orderGroupStops(ctx, tripsInGroup, stopTimesByTrip)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		for _, stopID := range orderedStopIDs {
			globalStopIDSet[stopID] = struct{}{}
		}

		// Collect headsigns; fall back to the last stop's name when a trip has no
		// recorded headsign, matching the Java reference behavior.
		seenHeadsigns := make(map[string]bool)
		var headsigns []string
		var fallbackStopIDs []string
		seenFallbackStops := make(map[string]bool)
		for _, trip := range tripsInGroup {
			hs := nulls.StringOrEmpty(trip.TripHeadsign)
			if hs != "" {
				if !seenHeadsigns[hs] {
					seenHeadsigns[hs] = true
					headsigns = append(headsigns, hs)
				}
			} else if sts := stopTimesByTrip[trip.ID]; len(sts) > 0 {
				lastStopID := sts[len(sts)-1].StopID
				if !seenFallbackStops[lastStopID] {
					seenFallbackStops[lastStopID] = true
					fallbackStopIDs = append(fallbackStopIDs, lastStopID)
				}
			}
		}
		if len(fallbackStopIDs) > 0 {
			lastStops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, fallbackStopIDs)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}
			for _, s := range lastStops {
				name := nulls.StringOrEmpty(s.Name)
				if name != "" && !seenHeadsigns[name] {
					seenHeadsigns[name] = true
					headsigns = append(headsigns, name)
				}
			}
		}

		var tripIDs []string
		var tripsWithStopTimes []models.TripStopTimes
		for _, trip := range tripsInGroup {
			stopTimes := stopTimesByTrip[trip.ID]
			if len(stopTimes) == 0 {
				continue
			}
			combinedTripID := utils.FormCombinedID(agencyID, trip.ID)
			tripIDsSet[trip.ID] = true
			tripIDs = append(tripIDs, combinedTripID)

			stopTimesList := make([]models.RouteStopTime, 0, len(stopTimes))
			for _, st := range stopTimes {
				arrivalDur := time.Duration(st.ArrivalTime)
				departureDur := time.Duration(st.DepartureTime)
				// Passengers may alight unless drop_off_type is 1, and may
				// board unless pickup_type is 1. An absent type is stored as
				// NULL, which is the GTFS default of 0. Types 0, 2, and 3
				// allow service. Java compares the clock time with > 0, so a
				// midnight stop looks unavailable and these columns are ignored.
				stopTimesList = append(stopTimesList, models.RouteStopTime{
					ArrivalEnabled:   nulls.Int64OrDefault(st.DropOffType, 0) != pickupDropOffNotAvailable,
					ArrivalTime:      models.NewModelDuration(arrivalDur),
					DepartureEnabled: nulls.Int64OrDefault(st.PickupType, 0) != pickupDropOffNotAvailable,
					DepartureTime:    models.NewModelDuration(departureDur),
					ServiceID:        utils.FormCombinedID(agencyID, trip.ServiceID),
					StopHeadsign:     nulls.StringOrEmpty(st.StopHeadsign),
					StopID:           utils.FormCombinedID(agencyID, st.StopID),
					TripID:           combinedTripID,
				})
			}
			tripsWithStopTimes = append(tripsWithStopTimes, models.TripStopTimes{
				TripID:    combinedTripID,
				StopTimes: stopTimesList,
			})
			stopTimesRefs = append(stopTimesRefs, stopTimesList)
		}

		formattedStopIDs := make([]string, len(orderedStopIDs))
		for i, sid := range orderedStopIDs {
			formattedStopIDs[i] = utils.FormCombinedID(agencyID, sid)
		}

		stopTripGroupings = append(stopTripGroupings, models.StopTripGrouping{
			DirectionID:        group.GroupID,
			TripHeadsigns:      headsigns,
			StopIDs:            formattedStopIDs,
			TripIDs:            tripIDs,
			TripsWithStopTimes: tripsWithStopTimes,
		})
	}

	var references *models.ReferencesModel
	if includeReferences {
		references, err = api.buildScheduleForRouteReferences(ctx, agencyID, agencyModel, routeRefs, tripIDsSet, globalStopIDSet, stopTimesRefs)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	} else {
		references = models.NewEmptyReferences()
	}

	entry := models.ScheduleForRouteEntry{
		RouteID:           utils.FormCombinedID(agencyID, routeID),
		ScheduleDate:      scheduleDate,
		ServiceIDs:        combinedServiceIDs,
		StopTripGroupings: stopTripGroupings,
	}
	api.sendResponse(w, r, models.NewEntryResponse(entry, *references, api.Clock))
}

// noServiceResponseParams groups parameters for buildNoServiceResponse.
type noServiceResponseParams struct {
	agencyID          string
	routeID           string
	scheduleDate      int64
	agencyModel       models.AgencyReference
	routeModel        models.Route
	text              string
	includeReferences bool
	clk               clock.Clock
}

// buildNoServiceResponse constructs the empty-schedule response for a route that has
// no service on the requested date. Per the schedule-for-route Implementation Decisions,
// the body uses code 200 — the route exists and the request succeeded, the schedule is
// simply empty — while the text carries the reason ("ServiceDateOutOfRange" or
// "NoServiceThatDay"). The body includes the route ID, schedule date, empty serviceIds
// and stopTripGroupings arrays, plus agency and route references when enabled.
func buildNoServiceResponse(p noServiceResponseParams) models.ResponseModel {
	refs := models.NewEmptyReferences()
	if p.includeReferences {
		refs.Agencies = append(refs.Agencies, p.agencyModel)
		refs.Routes = append(refs.Routes, p.routeModel)
		refs.Normalize()
	}
	entry := models.ScheduleForRouteEntry{
		RouteID:           utils.FormCombinedID(p.agencyID, p.routeID),
		ScheduleDate:      p.scheduleDate,
		ServiceIDs:        []string{},
		StopTripGroupings: []models.StopTripGrouping{},
	}
	data := map[string]any{
		"entry":      entry,
		"references": *refs,
	}
	return models.NewResponse(200, data, p.text, p.clk)
}

// buildScheduleForRouteReferences constructs the references section for schedule-for-route.
func (api *RestAPI) buildScheduleForRouteReferences(
	ctx context.Context,
	agencyID string,
	agencyModel models.AgencyReference,
	routeRefs map[string]models.Route,
	tripIDsSet map[string]bool,
	globalStopIDSet map[string]struct{},
	stopTimesRefs [][]models.RouteStopTime,
) (*models.ReferencesModel, error) {
	references := models.NewEmptyReferences()
	references.Agencies = append(references.Agencies, agencyModel)
	references.Routes = utils.MapValues(routeRefs)

	tripIDs := make([]string, 0, len(tripIDsSet))
	for tid := range tripIDsSet {
		tripIDs = append(tripIDs, tid)
	}

	if len(tripIDs) > 0 {
		tripRows, err := api.GtfsManager.GtfsDB.Queries.GetTripsByIDs(ctx, tripIDs)
		if err != nil {
			return nil, err
		}

		for _, t := range tripRows {
			combinedTripID := utils.FormCombinedID(agencyID, t.ID)
			tripRef := models.NewTripReference(
				combinedTripID,
				utils.FormCombinedID(agencyID, t.RouteID),
				utils.FormCombinedID(agencyID, t.ServiceID),
				nulls.StringOrEmpty(t.TripHeadsign),
				nulls.StringOrEmpty(t.TripShortName),
				nulls.DirectionIDString(t.DirectionID),
				utils.FormBlockID(agencyID, nulls.StringOrEmpty(t.BlockID), t.ID),
				utils.FormCombinedID(agencyID, nulls.StringOrEmpty(t.ShapeID)),
			)
			tripRef.WheelchairAccessible = utils.MapTripWheelchairAccessible(t.WheelchairAccessible)
			tripRef.BikesAllowed = utils.MapTripBikesAllowed(t.BikesAllowed)
			references.Trips = append(references.Trips, *tripRef)
		}
	}

	uniqueStopIDs := make([]string, 0, len(globalStopIDSet))
	for sid := range globalStopIDSet {
		uniqueStopIDs = append(uniqueStopIDs, sid)
	}

	if len(uniqueStopIDs) > 0 {
		modelStops, stopRoutes, err := stopModelsByIDs(api, ctx, agencyID, uniqueStopIDs)
		if err != nil {
			return nil, err
		}
		references.Stops = append(references.Stops, modelStops...)

		// Every routeId a stop reference lists must resolve in references.routes.
		for combinedID, row := range stopRoutes {
			if _, ok := routeRefs[combinedID]; ok {
				continue
			}
			references.Routes = append(references.Routes, routeReferenceFromStopRow(row))
			api.appendRouteAgencyReference(ctx, references, row.AgencyID, agencyID)
		}
		if err := api.mergeParentStopsIntoReferences(ctx, references, modelStops, agencyID); err != nil {
			return nil, err
		}
	}

	for _, sref := range stopTimesRefs {
		references.StopTimes = append(references.StopTimes, sref...)
	}

	return references, nil
}

func (api *RestAPI) orderGroupStops(ctx context.Context, trips []gtfsdb.Trip, stopTimesByTrip map[string][]gtfsdb.StopTime) ([]string, error) {
	sequences := make([][]string, 0, len(trips))
	var stopIDs []string
	seen := make(map[string]bool)
	for _, trip := range trips {
		stopTimes := stopTimesByTrip[trip.ID]
		if len(stopTimes) == 0 {
			continue
		}
		sequence := make([]string, len(stopTimes))
		for i, st := range stopTimes {
			sequence[i] = st.StopID
			if !seen[st.StopID] {
				seen[st.StopID] = true
				stopIDs = append(stopIDs, st.StopID)
			}
		}
		sequences = append(sequences, sequence)
	}

	stops, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		return nil, err
	}
	coordinates := make(map[string]models.Location, len(stops))
	for _, stop := range stops {
		coordinates[stop.ID] = models.Location{Lat: stop.Lat, Lon: stop.Lon}
	}
	return utils.OrderStopsAlongRoute(sequences, coordinates), nil
}
