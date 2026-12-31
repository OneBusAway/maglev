package restapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

type ArrivalAndDepartureParams struct {
	MinutesAfter  int
	MinutesBefore int
	Time          *time.Time
	TimeParam     string
	TripID        string
	ServiceDate   *time.Time
	VehicleID     string
	StopSequence  *int
}

// parseArrivalAndDepartureParams parses and validates request parameters.
// Returns parameters and a map of validation errors if any.
func parseArrivalAndDepartureParams(r *http.Request, loc ...*time.Location) (ArrivalAndDepartureParams, map[string][]string) {
	params := ArrivalAndDepartureParams{
		MinutesAfter:  30, // Default 30 minutes after
		MinutesBefore: 5,  // Default 5 minutes before
	}

	// Initialize errors map
	fieldErrors := make(map[string][]string)

	// Validate minutesAfter
	if minutesAfterStr := r.URL.Query().Get("minutesAfter"); minutesAfterStr != "" {
		if minutesAfter, err := strconv.ParseInt(minutesAfterStr, 10, 32); err == nil {
			if minutesAfter < 0 {
				fieldErrors["minutesAfter"] = []string{"must be a non-negative integer"}
			} else if minutesAfter > maxArrivalWindowMinutes {
				params.MinutesAfter = maxArrivalWindowMinutes
			} else {
				params.MinutesAfter = int(minutesAfter)
			}
		} else {
			fieldErrors["minutesAfter"] = []string{`Invalid field value for field "minutesAfter".`}
		}
	}

	// Validate minutesBefore
	if minutesBeforeStr := r.URL.Query().Get("minutesBefore"); minutesBeforeStr != "" {
		if minutesBefore, err := strconv.ParseInt(minutesBeforeStr, 10, 32); err == nil {
			if minutesBefore < 0 {
				fieldErrors["minutesBefore"] = []string{"must be a non-negative integer"}
			} else if minutesBefore > maxArrivalWindowMinutes {
				params.MinutesBefore = maxArrivalWindowMinutes
			} else {
				params.MinutesBefore = int(minutesBefore)
			}
		} else {
			fieldErrors["minutesBefore"] = []string{`Invalid field value for field "minutesBefore".`}
		}
	}

	// Validate time
	params.TimeParam, fieldErrors = utils.ParseArrivalTimeParam(r.URL.Query().Get("time"), fieldErrors)
	if params.TimeParam != "" {
		if ms, ok := utils.ParseEpochMillis(params.TimeParam); ok {
			t := time.UnixMilli(ms)
			params.Time = &t
		}
	}

	// Check TripID (Assignment only, required check is in handler)
	if tripIDStr := r.URL.Query().Get("tripId"); tripIDStr != "" {
		params.TripID = tripIDStr
	}

	params.ServiceDate = parseServiceDateField(r.URL.Query(), resolveLocation(loc...), fieldErrors)

	// Optional vehicleId parameter
	if vehicleIDStr := r.URL.Query().Get("vehicleId"); vehicleIDStr != "" {
		params.VehicleID = vehicleIDStr
	}

	// Validate stopSequence
	if stopSequenceStr := r.URL.Query().Get("stopSequence"); stopSequenceStr != "" {
		if stopSequence, err := strconv.ParseInt(stopSequenceStr, 10, 32); err == nil {
			seq := int(stopSequence)
			params.StopSequence = &seq
		} else {
			fieldErrors["stopSequence"] = []string{`Invalid field value for field "stopSequence".`}
		}
	}

	// Return errors if any existed
	if len(fieldErrors) > 0 {
		return params, fieldErrors
	}

	// If a timezone location was provided, localize serviceDate and time so that
	// callers receive times in the agency's timezone by default. This prevents the
	// bug where time.Unix(ms/1000, 0) creates a UTC time and downstream
	// Year()/Month()/Day()/Format() calls extract the wrong calendar date for
	// agencies in positive UTC offsets.
	if len(loc) > 0 && loc[0] != nil {
		if params.ServiceDate != nil {
			localized := params.ServiceDate.In(loc[0])
			params.ServiceDate = &localized
		}
		if params.TimeParam != "" {
			resolved := utils.ResolveArrivalTime(params.TimeParam, loc[0], time.Time{})
			params.Time = &resolved
		}
	}

	return params, nil
}

// arrivalAndDepartureForStopHandler returns arrival and departure information for a stop.
// It handles both the single arrival-and-departure and the list arrivals-and-departures endpoints,
// merging scheduled stop times with real-time predictions when available.
func (api *RestAPI) arrivalAndDepartureForStopHandler(w http.ResponseWriter, r *http.Request) {
	stopAgencyID, stopCode, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}
	stopID := utils.FormCombinedID(stopAgencyID, stopCode)

	// The vehicle lookup, cancellation check, predictions and status each build
	// the same block trip list and snapshot, so they share one request cache.
	// The read memo fetches the trip, route, stop-time and frequency rows they
	// look up once.
	ctx := WithSnapshotCache(gtfsdb.WithReadMemo(r.Context()), newSnapshotCache())
	reqLogger := logging.ForComponent(ctx, "http_server")

	// Capture parsing errors (syntax validation only — localization happens below
	// once we know the agency timezone).
	params, fieldErrors := parseArrivalAndDepartureParams(r)
	includeReferences, fieldErrors := ShouldIncludeReferences(r, fieldErrors)

	var tripAgencyID, tripID string
	var err error

	if params.TripID == "" {
		fieldErrors["tripId"] = []string{"missingRequiredField"}
	} else {
		tripAgencyID, tripID, err = utils.ExtractAgencyIDAndCodeID(params.TripID)
		if err != nil {
			fieldErrors["tripId"] = []string{err.Error()}
		}
	}

	_, exists := fieldErrors["serviceDate"]
	if params.ServiceDate == nil && !exists {
		fieldErrors["serviceDate"] = []string{"missingRequiredField"}
	}

	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	stop, err := api.GtfsManager.GtfsDB.Queries.GetStop(ctx, stopCode)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	stopAgency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, stopAgencyID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	// Interpret a timezone-less query time in the stop agency's timezone.
	loc, err := loadAgencyLocation(stopAgency.ID, stopAgency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	if params.TimeParam != "" {
		resolved := utils.ResolveArrivalTime(params.TimeParam, loc, api.Clock.Now())
		params.Time = &resolved
	}

	trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	route, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetRoute(ctx, trip.RouteID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	if tripAgencyID != route.AgencyID {
		api.sendNotFound(w, r)
		return
	}

	// If the trip belongs to an agency with a different timezone than the stop's agency,
	// use the trip agency's timezone to compute its schedule.
	// A lookup failure here must not silently fall back to the stop agency's timezone:
	// that returns 200 with times computed from the wrong midnight.
	if route.AgencyID != "" && route.AgencyID != stopAgency.ID {
		routeAgency, agencyErr := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, route.AgencyID)
		if agencyErr != nil {
			api.dbErrorResponse(w, r, agencyErr)
			return
		}
		tripLoc, locErr := loadAgencyLocation(routeAgency.ID, routeAgency.Timezone)
		if locErr != nil {
			api.serverErrorResponse(w, r, locErr)
			return
		}
		loc = tripLoc
		if params.Time != nil {
			localized := params.Time.In(loc)
			params.Time = &localized
		}
	}

	// Java treats time=0 as not supplied on this endpoint only
	// (ArrivalAndDepartureForStopAction.java:105-106) and uses the current
	// time. The plural arrivals-and-departures-for-stop endpoint does not:
	// a supplied 0 stays 1970.
	var currentTime time.Time
	if params.Time != nil && params.Time.UnixMilli() != 0 {
		currentTime = *params.Time
	} else {
		currentTime = api.Clock.Now().In(loc)
	}

	// Interpret the validated calendar date at trip-local midnight. Converting
	// the initial UTC parse to loc could put it on the previous service day.
	params.ServiceDate = parseServiceDateField(r.URL.Query(), loc, fieldErrors)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}
	serviceDate := servicedate.FromInstant(*params.ServiceDate, loc)
	serviceMidnight := serviceDate.Midnight(loc)
	active, err := api.serviceActiveOn(ctx, trip.ServiceID, serviceDate)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	if !active {
		api.sendNotFound(w, r)
		return
	}
	serviceStart := serviceDate.Start(loc)

	orderedStopTimes, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, tripID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	queryOffset := int64(currentTime.Sub(serviceStart))

	matchedStopTime, matchedIdx, found := findStopTimeForTripStop(orderedStopTimes, stopCode, params.StopSequence, queryOffset)
	if !found {
		api.sendNotFound(w, r)
		return
	}

	// Arrival time is stored in nanoseconds since midnight → convert to duration
	// arrival and departure time is stored in nanoseconds (sqlite)
	arrivalOffset := time.Duration(matchedStopTime.ArrivalTime)
	departureOffset := time.Duration(matchedStopTime.DepartureTime)

	scheduledArrivalTime := serviceStart.Add(arrivalOffset)
	scheduledDepartureTime := serviceStart.Add(departureOffset)

	// Get real-time data for this trip if available.
	//
	// numberOfStopsAway is initialized to 0, matching the plural handler and
	// the spec's "no block location available → distanceFromStop,
	// numberOfStopsAway, vehicleId, predicted, lastUpdateTime, and tripStatus
	// are absent or zero" (arrivals-and-departures-for-stop §11a). A real
	// negative value (vehicle already past this stop) comes back from
	// snapshot.metricsForStop and overrides the zero init — the sentinel
	// -1 collided with that legitimate signal.
	var (
		predicted         bool
		vehicleID         string
		tripStatus        *models.TripStatus
		distanceFromStop  float64
		numberOfStopsAway int
	)

	// If vehicleId is provided, validate it matches the trip's block instance:
	// the plural endpoint reports a vehicle that is still on an earlier trip.
	var vehicle *gtfs.Vehicle
	var vehicleErr error
	if params.VehicleID != "" {
		vehicle, vehicleErr = api.requestedVehicleForTrip(ctx, params.VehicleID, route.AgencyID, tripID, serviceMidnight)
	} else {
		// If vehicleId is not provided, get the vehicle for the trip
		vehicle, vehicleErr = api.vehicleForTrip(ctx, tripID, serviceMidnight)
	}
	if vehicleErr != nil {
		api.dbErrorResponse(w, r, vehicleErr)
		return
	}
	if params.VehicleID != "" && vehicle == nil {
		api.sendNotFound(w, r)
		return
	}

	// Java returns no arrival for a canceled trip by default (hideCanceledTrips,
	// ArrivalsAndDeparturesBeanServiceImpl.java:267), as the wiki's SD-03 adopts.
	if api.arrivalCanceled(ctx, tripID, vehicle, serviceMidnight) {
		api.sendNotFound(w, r)
		return
	}

	predictedArrival, predictedDeparture, isPredicted, skipped := api.getPredictedTimes(
		ctx, tripID, stopCode, matchedStopTime.StopSequence,
		scheduledTimes{arrival: scheduledArrivalTime, departure: scheduledDepartureTime},
		predictionClock{queryTime: currentTime, serviceDate: serviceMidnight})
	if skipped {
		api.sendNotFound(w, r)
		return
	}

	if vehicle != nil && vehicle.Trip != nil {
		// Matches tripStatus.vehicleId (set by BuildTripStatus below), and clients
		// round-trip it into /trip-for-vehicle/{id} and /trip-details/{id}?vehicleId=...
		vehicleID = api.combinedVehicleID(ctx, vehicle, route.AgencyID, tripID)
		predicted = true
	}

	// Fetch the trip's frequency rows once and share them with BuildTripStatus.
	freqRows, freqErr := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
	if freqErr != nil {
		api.serverErrorResponse(w, r, freqErr)
		return
	}
	frequencyRow := frequencyStop{
		arrival:        matchedStopTime.ArrivalTime,
		departure:      matchedStopTime.DepartureTime,
		firstDeparture: orderedStopTimes[0].DepartureTime,
	}
	frequency := singleArrivalFrequency(frequencyRow, freqRows, serviceStart, currentTime, defaultFrequencyBefore, defaultFrequencyAfter)
	freqMap := map[string][]gtfsdb.Frequency{tripID: freqRows}
	if frequency != nil {
		freqMap[tripID] = []gtfsdb.Frequency{*frequency}
	}

	// Use serviceMidnight (not the raw user-supplied serviceDate, which may
	// carry a wall-clock time portion) for all schedule math — matches Java's
	// BlockInstance contract ("midnight time relative to stop times"; see
	// BlockInstance.java:69-72) and the plural handler's convention.
	fallback := api.newSituationAgencyFallback()
	status, statusExtras, statusErr := api.buildTripStatusForVehicle(ctx, route.AgencyID, tripID, vehicle, serviceMidnight, currentTime, tripStatusShared{freqMap: freqMap, fallback: fallback})
	if statusErr != nil {
		reqLogger.Warn("BuildTripStatus failed",
			"tripID", tripID, "error", statusErr)
	}

	var predictedArrivalTime, predictedDepartureTime time.Time
	if status != nil {
		startTripStatusAtServiceStart(status, freqMap, tripID, serviceStart, currentTime)
		tripStatus = status

		discarded := statusExtras != nil && statusExtras.recordDiscarded
		if isPredicted && !discarded {
			predictedArrivalTime = predictedArrival
			predictedDepartureTime = predictedDeparture
			predicted = true
		} else {
			predictedArrivalTime, predictedDepartureTime, predicted = api.predictedTimesFromScheduleDeviation(ctx, scheduleDeviationFallback{
				status:             status,
				extras:             statusExtras,
				tripID:             tripID,
				stopSequence:       matchedStopTime.StopSequence,
				stopArrivalSeconds: utils.NanosToSeconds(matchedStopTime.ArrivalTime),
				serviceMidnight:    serviceMidnight,
				currentTime:        currentTime,
				scheduledArrival:   scheduledArrivalTime,
				scheduledDeparture: scheduledDepartureTime,
			})
		}

		// Reuse the snapshot BuildTripStatus already computed for this trip.
		// It applies the same schedule-deviation shift internally, so
		// recomputing here just to run metricsForStop was duplicating work.
		if statusExtras.snapshot != nil {
			if d, n, ok := statusExtras.snapshot.metricsForStop(tripID, int(matchedStopTime.StopSequence)); ok {
				distanceFromStop = d
				numberOfStopsAway = n
			}
		}
	}

	totalStopsInTrip := len(orderedStopTimes)

	blockTripSequence := api.calculateBlockTripSequence(ctx, tripID, serviceMidnight)

	lastUpdateTime := api.GtfsManager.GetVehicleLastUpdateTime(vehicle)
	// Composites go on the arrival only. TripStatus.SituationIDs stays the
	// vehicle-journey set BuildTripStatus stored.
	mergedSituations := api.appendStopScopedSituationRefs(ctx, statusExtras.situations, tripID, route.ID, stopCode, fallback)
	situationIDs := situationIDsFromRefs(mergedSituations)

	var occupancyStatus string
	if tripStatus != nil {
		occupancyStatus = tripStatus.OccupancyStatus
	}

	tripHeadsignAtStop := nulls.StringOrNonEmpty(matchedStopTime.StopHeadsign, nulls.StringOrEmpty(trip.TripHeadsign))

	arrival := models.NewArrivalAndDeparture(
		utils.FormCombinedID(route.AgencyID, route.ID), // routeID
		nulls.StringOrEmpty(route.ShortName),           // routeShortName
		nulls.StringOrEmpty(route.LongName),            // routeLongName
		utils.FormCombinedID(route.AgencyID, tripID),   // tripID
		tripHeadsignAtStop,                             // tripHeadsign
		stopID,                                         // stopID
		vehicleID,                                      // vehicleID
		serviceStart,                                   // serviceDate
		scheduledArrivalTime,                           // scheduledArrivalTime
		scheduledDepartureTime,                         // scheduledDepartureTime
		predictedArrivalTime,                           // predictedArrivalTime
		predictedDepartureTime,                         // predictedDepartureTime
		lastUpdateTime,                                 // lastUpdateTime
		predicted,                                      // predicted
		true,                                           // arrivalEnabled
		true,                                           // departureEnabled
		matchedIdx,                                     // stopSequence (Zero-based position in the trip's stop list)
		totalStopsInTrip,                               // totalStopsInTrip
		numberOfStopsAway,                              // numberOfStopsAway
		blockTripSequence,                              // blockTripSequence
		distanceFromStop,                               // distanceFromStop
		"default",                                      // status
		occupancyStatus,                                // occupancyStatus
		"",                                             // predictedOccupancy
		"",                                             // historicalOccupancy
		tripStatus,                                     // tripStatus
		situationIDs,                                   // situationIds
	)
	applyVehicleRecordUpdateTime(arrival, status, statusExtras)

	// The arrival and its trip status report the same frequency.
	applyFrequency(arrival, frequencyRow, frequency, serviceStart, currentTime, defaultFrequencyBefore)

	references := models.NewEmptyReferences()

	if !includeReferences {
		if err := fallback.err(); err != nil {
			api.dbErrorResponse(w, r, err)
			return
		}
		response := models.NewEntryResponse(arrival, *references, api.Clock)
		api.sendResponse(w, r, response)
		return
	}
	agencyIDSet := make(map[string]struct{})

	// Add Stop Agency Reference
	agencyIDSet[stopAgency.ID] = struct{}{}

	// Add Route Agency Reference if different from Stop Agency
	if route.AgencyID != stopAgency.ID {
		agencyIDSet[route.AgencyID] = struct{}{}
	}

	tripRef := models.NewTripReference(
		utils.FormCombinedID(route.AgencyID, tripID),
		utils.FormCombinedID(route.AgencyID, trip.RouteID),
		utils.FormCombinedID(route.AgencyID, trip.ServiceID),
		nulls.StringOrEmpty(trip.TripHeadsign),
		"", // trip short name
		nulls.DirectionIDString(trip.DirectionID),
		utils.FormBlockID(route.AgencyID, nulls.StringOrEmpty(trip.BlockID), trip.ID),
		utils.FormCombinedID(route.AgencyID, nulls.StringOrEmpty(trip.ShapeID)),
	)
	tripRef.WheelchairAccessible = utils.MapTripWheelchairAccessible(trip.WheelchairAccessible)
	references.Trips = append(references.Trips, *tripRef)

	// Include active trip if it's different from the parameter trip and trip status is not null
	if tripStatus != nil && tripStatus.ActiveTripID != "" {
		_, activeTripID, err := utils.ExtractAgencyIDAndCodeID(tripStatus.ActiveTripID)
		if err == nil && activeTripID != tripID {
			activeTrip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, activeTripID)
			if err == nil {
				activeRoute, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetRoute(ctx, activeTrip.RouteID)
				if err != nil {
					reqLogger.Warn("failed to fetch route for active trip reference", "tripID", activeTripID, "error", err)
				} else {
					activeTripRef := models.NewTripReference(
						utils.FormCombinedID(activeRoute.AgencyID, activeTripID),
						utils.FormCombinedID(activeRoute.AgencyID, activeTrip.RouteID),
						utils.FormCombinedID(activeRoute.AgencyID, activeTrip.ServiceID),
						nulls.StringOrEmpty(activeTrip.TripHeadsign),
						"", // trip short name
						nulls.DirectionIDString(activeTrip.DirectionID),
						utils.FormBlockID(activeRoute.AgencyID, nulls.StringOrEmpty(activeTrip.BlockID), activeTrip.ID),
						utils.FormCombinedID(activeRoute.AgencyID, nulls.StringOrEmpty(activeTrip.ShapeID)),
					)
					activeTripRef.WheelchairAccessible = utils.MapTripWheelchairAccessible(activeTrip.WheelchairAccessible)
					references.Trips = append(references.Trips, *activeTripRef)
				}
			}
		}
	}

	// Build stops references
	stopIDSet := make(map[string]bool)
	routeIDSet := make(map[string]*gtfsdb.Route)

	stopIDSet[stop.ID] = true

	// Include the next and closest stops if trip status is not null to stops reference
	if tripStatus != nil {
		if tripStatus.NextStop != "" {
			_, nextStopID, err := utils.ExtractAgencyIDAndCodeID(tripStatus.NextStop)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}

			stopIDSet[nextStopID] = true
		}
		if tripStatus.ClosestStop != "" {
			_, closestStopID, err := utils.ExtractAgencyIDAndCodeID(tripStatus.ClosestStop)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}
			stopIDSet[closestStopID] = true
		}
	}
	// batch fetch
	stopIDsSlice := make([]string, 0, len(stopIDSet))
	for sid := range stopIDSet {
		stopIDsSlice = append(stopIDsSlice, sid)
	}

	batchedStops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, stopIDsSlice)
	if err != nil {
		reqLogger.Warn("failed to batch fetch stops for references", "error", err)
		batchedStops = nil
	}

	stopDataMap := make(map[string]gtfsdb.Stop)
	for _, s := range batchedStops {
		stopDataMap[s.ID] = s
	}

	batchedRoutesForStops, err := api.GtfsManager.GtfsDB.Queries.GetRoutesForStops(ctx, stopIDsSlice)
	if err != nil {
		reqLogger.Warn("failed to batch fetch routes for stops", "error", err)
		batchedRoutesForStops = nil
	}
	utils.SortRoutesForStopsRowsByName(batchedRoutesForStops)

	routesByStopID := make(map[string][]gtfsdb.GetRoutesForStopsRow)
	for _, routeRow := range batchedRoutesForStops {
		agencyIDSet[routeRow.AgencyID] = struct{}{}
		routesByStopID[routeRow.StopID] = append(routesByStopID[routeRow.StopID], routeRow)
	}

	for _, sid := range stopIDsSlice {
		stopData, exists := stopDataMap[sid]
		if !exists {
			continue
		}

		routesForThisStop := routesByStopID[sid]
		combinedRouteIDs := make([]string, len(routesForThisStop))
		for i, route := range routesForThisStop {
			combinedRouteIDs[i] = utils.FormCombinedID(route.AgencyID, route.ID)
			if _, exists := routeIDSet[route.ID]; exists {
				continue
			}
			routeCopy := routeFromStopRow(route)
			routeIDSet[route.ID] = &routeCopy
		}

		stopRef := models.Stop{
			ID:                 utils.FormCombinedID(stopAgencyID, stopData.ID),
			Name:               nulls.StringOrEmpty(stopData.Name),
			Lat:                stopData.Lat,
			Lon:                stopData.Lon,
			Code:               nulls.StringOrNonEmpty(stopData.Code, stopData.ID),
			Parent:             parentStationID(stopAgencyID, stopData),
			Direction:          api.DirectionCalculator.CalculateStopDirection(ctx, stopData.ID, stopData.Direction),
			LocationType:       int(stopData.LocationType.Int64),
			WheelchairBoarding: utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stopData.WheelchairBoarding)),
			RouteIDs:           combinedRouteIDs,
			StaticRouteIDs:     combinedRouteIDs,
			TTSStopName:        nulls.StringOrEmpty(stopData.TtsStopName),
		}
		references.Stops = append(references.Stops, stopRef)
	}

	addedParents, parentRoutes, err := api.missingParentStops(ctx, references.Stops)
	if err != nil {
		reqLogger.Warn("failed to resolve parent stops", "error", err)
	} else {
		references.Stops = append(references.Stops, addedParents...)
		for _, route := range parentRoutes {
			agencyIDSet[route.AgencyID] = struct{}{}
			if _, exists := routeIDSet[route.ID]; exists {
				continue
			}
			routeCopy := routeFromStopRow(route)
			routeIDSet[route.ID] = &routeCopy
		}
	}

	// Build routes references
	routeRefs := make(map[string]models.Route, len(routeIDSet))
	for _, route := range routeIDSet {
		combinedID := utils.FormCombinedID(route.AgencyID, route.ID)
		routeRefs[combinedID] = models.NewRoute(
			combinedID,
			route.AgencyID,
			nulls.StringOrEmpty(route.ShortName),
			nulls.StringOrEmpty(route.LongName),
			nulls.StringOrEmpty(route.Desc),
			models.RouteType(route.Type),
			nulls.StringOrEmpty(route.Url),
			nulls.StringOrEmpty(route.Color),
			nulls.StringOrEmpty(route.TextColor))
	}
	references.Routes = utils.MapValues(routeRefs)

	situationRefs := api.situationReferences(ctx, mergedSituations, fallback)
	references.Situations = append(references.Situations, situationRefs...)
	if err := fallback.err(); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	agencyIDs := make([]string, 0)
	for agencyID := range agencyIDSet {
		agencyIDs = append(agencyIDs, agencyID)
	}

	agencies, err := api.GtfsManager.GtfsDB.Queries.GetAgenciesByIDs(ctx, agencyIDs)
	if err != nil {
		reqLogger.Warn("failed to batch fetch agencies", "error", err)
		references.Agencies = append(references.Agencies, models.AgencyReferenceFromDatabase(&stopAgency))
	} else {
		references.Agencies = buildAgencyReferences(agencies)
	}

	response := models.NewEntryResponse(arrival, *references, api.Clock)
	api.sendResponse(w, r, response)
}

// departureDeviationAtQuery is Java's calculateDepartureDeviation
// (ArrivalAndDepartureServiceImpl) for a vehicle that has not reached the
// stop. Slack is the scheduled dwell, floored at zero. A late bus spends that
// slack before the departure moves. Once the query time minus the deviation
// is past the scheduled departure, the full deviation is kept. While that
// instant falls inside the dwell, the remaining slack shrinks by the time
// already spent there. The query time is truncated to the second, matching
// Java's whole-second schedule math. A zero queryTime is before any
// scheduled arrival and leaves the full slack. An early bus keeps its early
// departure. Slack from earlier stops is applied separately, by
// deviationsAfterAccumulatedSlack, when the block snapshot is available.
func departureDeviationAtQuery(deviation time.Duration, queryTime, scheduledArrival, scheduledDeparture time.Time) time.Duration {
	slack := scheduledDeparture.Sub(scheduledArrival)
	if slack < 0 {
		slack = 0
	}
	if deviation > 0 {
		effective := queryTime.Truncate(time.Second).Add(-deviation)
		if effective.After(scheduledDeparture) {
			return deviation
		}
		if !effective.Before(scheduledArrival) {
			slack -= effective.Sub(scheduledArrival)
		}
	}
	if slack > 0 && deviation > 0 {
		if deviation <= slack {
			return 0
		}
		return deviation - slack
	}
	return deviation
}

// deviationsAfterAccumulatedSlack applies Java's calculateArrivalDeviation
// and calculateDepartureDeviation when the block snapshot can be built.
// Slack accumulated at earlier stops, including layovers, comes off both the
// arrival and the departure. The stop's own dwell comes off the departure.
// ok is false when that snapshot is unavailable or the block record was
// discarded, and the caller then uses this stop's dwell alone.
func (api *RestAPI) deviationsAfterAccumulatedSlack(
	ctx context.Context,
	tripID string,
	targetStopSequence int64,
	deviation time.Duration,
	queryTime, serviceDate time.Time,
) (arrivalDeviation, departureDeviation time.Duration, ok bool) {
	if serviceDate.IsZero() || queryTime.IsZero() || deviation <= 0 {
		return 0, 0, false
	}
	snap := api.computeScheduledBlockSnapshot(ctx, tripID, queryTime, serviceDate)
	if snap == nil {
		return 0, 0, false
	}
	target := scheduledStopKey{TripID: tripID, StopSequenceInTrip: int(targetStopSequence)}
	if _, found := snap.StopIndex[target]; !found {
		return 0, 0, false
	}
	deviationSeconds := int(deviation / time.Second)
	// Stop seconds in the snapshot are GTFS times since midnight, and
	// CalculateSecondsSinceServiceDate keys off the service date's calendar
	// day. Callers pass midnight, which is that day. ServiceDate.Start can
	// fall on the previous calendar day when the spring-forward gap moves
	// noon-minus-12h, so it is not the base here.
	queryTime = queryTime.Truncate(time.Second)
	currentSeconds := utils.CalculateSecondsSinceServiceDate(queryTime, serviceDate)
	effectiveSeconds := currentSeconds - int64(deviationSeconds)
	blockTripIDs := api.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceDate)
	blockDeviation, blockOK := api.GetScheduleDeviationForBlock(ctx, blockTripIDs, serviceDate, queryTime)
	if !blockOK {
		return 0, 0, false
	}
	blockSeconds := currentSeconds - int64(blockDeviation)
	arrivalSeconds, departureSeconds := absorbSlack(snap, slackPosition{
		target:                   target,
		blockScheduleSeconds:     blockSeconds,
		effectiveScheduleSeconds: effectiveSeconds,
	}, deviationSeconds)
	return time.Duration(arrivalSeconds) * time.Second, time.Duration(departureSeconds) * time.Second, true
}

// dwellAbsorbsLateness reports whether Java would run calculateDepartureDeviation
// for this stop. That runs only when the stop has no timepoint record. An update
// for the stop itself is a record. A single stop-time update is expanded to a
// full-delay record for the other stops. A trip delay with two or more updates
// only builds those records for stops before the earliest update
// (predictedDepartureTime < tprStartTime in applyTripUpdatesToRecord), so a
// later stop still absorbs. With no trip delay, a prior-stop delay absorbs once
// the feed has two or more updates.
func dwellAbsorbsLateness(foundTarget bool, stuCount int, hasTripDelay, targetPastEarliestSTU bool) bool {
	if foundTarget {
		return false
	}
	if hasTripDelay {
		if stuCount == 0 {
			return true
		}
		if stuCount == 1 {
			return false
		}
		return targetPastEarliestSTU
	}
	return stuCount >= 2
}

// predictionClock is the query instant and the service-date midnight used to
// place that instant on the block. Grouped so getPredictedTimes stays within
// SonarCloud's parameter limit.
//
// dwellOnly skips accumulated slack. The window check uses it so a block
// snapshot is built only when the scheduled-to-predicted span can meet the
// window. The service date is still set, so a predicted Time is measured
// from the offset base.
type predictionClock struct {
	queryTime   time.Time
	serviceDate time.Time
	dwellOnly   bool
}

// priorStopSelection remembers the closest earlier updates. The delay is
// derived later, and only when a path reads it, so a predicted Time does not
// load the trip's stop times when the target stop already has its own.
type priorStopSelection struct {
	target      int64
	earliest    *int64
	explicit    *gtfs.StopTimeUpdate
	explicitSeq int64
	timed       *gtfs.StopTimeUpdate
	timedSeq    int64
}

// notePriorStop records the earliest update, the closest one with a Delay,
// and the closest one with only a predicted Time. An update with neither
// does not take a slot, so a trip delay is kept.
func notePriorStop(stu *gtfs.StopTimeUpdate, trackedSeq int64, sel *priorStopSelection) {
	if trackedSeq == -1 || stu.ScheduleRelationship == gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED {
		return
	}
	if *sel.earliest == -1 || trackedSeq < *sel.earliest {
		*sel.earliest = trackedSeq
	}
	if trackedSeq >= sel.target {
		return
	}
	if eventHasDelay(stu.Departure) || eventHasDelay(stu.Arrival) {
		if sel.explicit == nil || trackedSeq > sel.explicitSeq {
			sel.explicit = stu
			sel.explicitSeq = trackedSeq
		}
		return
	}
	if eventHasTime(stu.Departure) || eventHasTime(stu.Arrival) {
		if sel.timed == nil || trackedSeq > sel.timedSeq {
			sel.timed = stu
			sel.timedSeq = trackedSeq
		}
	}
}

func eventHasDelay(event *gtfs.StopTimeEvent) bool {
	return event != nil && event.Delay != nil
}

func eventHasTime(event *gtfs.StopTimeEvent) bool {
	return event != nil && event.Time != nil
}

// priorDelay is the closest earlier delay. A predicted Time is measured only
// when it is closer than an explicit Delay, so a target that already has its
// own time never pays for that read.
func (api *RestAPI) priorDelay(ctx context.Context, tripID string, serviceDate time.Time, schedule **staticSchedule, sel *priorStopSelection) (time.Duration, bool) {
	if sel.timed != nil && (sel.explicit == nil || sel.timedSeq > sel.explicitSeq) {
		if delay, ok := api.propagatedStopDelay(ctx, tripID, sel.timed, sel.timedSeq, serviceDate, schedule); ok {
			return delay, true
		}
	}
	if sel.explicit == nil {
		return 0, false
	}
	return api.propagatedStopDelay(ctx, tripID, sel.explicit, sel.explicitSeq, serviceDate, schedule)
}

// propagatedStopDelay is the delay an earlier stop-time update passes on.
// It reports false when the update names a stop but carries no delay and no
// predicted time.
func (api *RestAPI) propagatedStopDelay(ctx context.Context, tripID string, stu *gtfs.StopTimeUpdate, seq int64, serviceDate time.Time, schedule **staticSchedule) (time.Duration, bool) {
	if stu.Departure != nil && stu.Departure.Delay != nil {
		return *stu.Departure.Delay, true
	}
	if stu.Arrival != nil && stu.Arrival.Delay != nil {
		return *stu.Arrival.Delay, true
	}
	if delay, ok := api.delayFromPredictedTime(ctx, tripID, stu.Departure, seq, serviceDate, schedule, false); ok {
		return delay, true
	}
	return api.delayFromPredictedTime(ctx, tripID, stu.Arrival, seq, serviceDate, schedule, true)
}

// delayFromPredictedTime derives a delay from a predicted Time and the static
// stop time. arrival selects the scheduled arrival; otherwise the departure.
func (api *RestAPI) delayFromPredictedTime(ctx context.Context, tripID string, event *gtfs.StopTimeEvent, seq int64, serviceDate time.Time, schedule **staticSchedule, arrival bool) (time.Duration, bool) {
	if event == nil || event.Time == nil {
		return 0, false
	}
	visit, ok := api.loadStaticSchedule(ctx, tripID, schedule).bySequence[seq]
	if !ok {
		return 0, false
	}
	nanos := visit.departure
	if arrival {
		nanos = visit.arrival
	}
	// Stop-time offsets are added to the service date's offset base. On a
	// daylight-saving transition that base is not local midnight.
	return event.Time.Sub(servicedate.OffsetBase(serviceDate).Add(time.Duration(nanos))), true
}

// scheduledTimes is one stop's scheduled arrival and departure. Grouped so
// getPredictedTimes stays within SonarCloud's parameter limit.
type scheduledTimes struct {
	arrival   time.Time
	departure time.Time
}

// getPredictedTimes computes predicted arrival/departure times from GTFS-RT TripUpdate data.
// It implements a 3-tier fallback strategy matching the plural handler's behavior:
//  1. Exact stop match — uses per-stop arrival/departure time or delay directly
//  2. Propagated delay — uses delay from the closest prior stop in the trip
//  3. Trip-level delay — falls back to TripUpdate.Delay when no per-stop data exists
//
// A skipped visit has no prediction and must be omitted from arrivals.
//
// The update expires with its vehicle's record. A later update from the same
// vehicle can refresh it, but another vehicle's update cannot.
func (api *RestAPI) getPredictedTimes(
	ctx context.Context,
	tripID, stopCode string,
	targetStopSequence int64,
	scheduled scheduledTimes,
	clock predictionClock,
) (predictedArrivalTime, predictedDepartureTime time.Time, predicted, skipped bool) {
	realTimeTrip, _ := api.GtfsManager.GetTripUpdateByID(tripID)
	if realTimeTrip == nil || (len(realTimeTrip.StopTimeUpdates) == 0) && realTimeTrip.Delay == nil {
		return time.Time{}, time.Time{}, false, false
	}
	if !tripUpdateOnServiceDate(*realTimeTrip, clock.serviceDate) {
		return time.Time{}, time.Time{}, false, false
	}
	if api.vehicleRecordExpired(api.predictionRecordUpdates(ctx, *realTimeTrip, tripID, clock.serviceDate)) {
		return time.Time{}, time.Time{}, false, false
	}

	var arrivalOffset, departureOffset *time.Duration
	var earliestSTUSequence int64 = -1
	var foundTarget bool

	// A stop_id can be visited more than once on a loop trip, so matching on
	// stop_id alone can bind an update belonging to a different visit. Prefer
	// the update whose stop_sequence matches the requested one, and fall back
	// to stop_id for updates whose sequence doesn't name a visit to this stop.
	// A skipped visit requires a matching sequence when the update supplies one.
	var target, stopIDFallback *gtfs.StopTimeUpdate
	var schedule *staticSchedule
	selection := priorStopSelection{target: targetStopSequence, earliest: &earliestSTUSequence}
	// earliestSTUSequence matters only for a trip delay with two or more
	// updates. Stop-id-only updates resolve a sequence in that case alone,
	// so other feeds do not load the trip's stop times.
	resolveUniqueStop := realTimeTrip.Delay != nil && len(realTimeTrip.StopTimeUpdates) >= 2

	for i := range realTimeTrip.StopTimeUpdates {
		stu := &realTimeTrip.StopTimeUpdates[i]
		seq := int64(-1)
		if stu.StopSequence != nil {
			seq = int64(*stu.StopSequence)
		}
		matchesStop := stu.StopID != nil && *stu.StopID == stopCode

		switch {
		case seq == targetStopSequence && (stu.StopID == nil || matchesStop):
			if target == nil {
				target = stu
			}
		case matchesStop && stopIDFallback == nil:
			if stu.StopSequence != nil && stu.ScheduleRelationship == gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED {
				continue
			}
			var stopIDs map[int64]string
			if seq != -1 {
				stopIDs = api.loadStaticSchedule(ctx, tripID, &schedule).stopIDs
			}
			if !sequenceIdentifiesVisit(*stu, stopIDs) {
				stopIDFallback = stu
			}
		}

		trackedSeq := seq
		if trackedSeq == -1 && resolveUniqueStop && stu.StopID != nil {
			if resolved, ok := api.uniqueStopSequence(ctx, tripID, *stu.StopID, &schedule); ok {
				trackedSeq = resolved
			}
		}
		notePriorStop(stu, trackedSeq, &selection)
	}

	// A predicted Time is measured from the static schedule. Do that only
	// once a path below actually reads the prior delay.
	var propagatedDelay time.Duration
	var havePrior bool
	var priorResolved bool
	resolvePrior := func() {
		if priorResolved {
			return
		}
		priorResolved = true
		if delay, ok := api.priorDelay(ctx, tripID, clock.serviceDate, &schedule, &selection); ok {
			propagatedDelay = delay
			havePrior = true
		}
	}

	if target == nil {
		target = stopIDFallback
	}
	if target != nil {
		if target.ScheduleRelationship == gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED {
			skipsVisit := realTimeTrip.ID.HasStartDate || api.undatedSkipMatchesServiceDate(ctx, *realTimeTrip, tripID, clock.serviceDate)
			return time.Time{}, time.Time{}, false, skipsVisit
		}
		foundTarget = true
		if target.Arrival != nil {
			if target.Arrival.Time != nil {
				offset := target.Arrival.Time.Sub(scheduled.arrival)
				arrivalOffset = &offset
			} else if target.Arrival.Delay != nil {
				offset := *target.Arrival.Delay
				arrivalOffset = &offset
			}
		}
		if target.Departure != nil {
			if target.Departure.Time != nil {
				offset := target.Departure.Time.Sub(scheduled.departure)
				departureOffset = &offset
			} else if target.Departure.Delay != nil {
				offset := *target.Departure.Delay
				departureOffset = &offset
			}
		}
	}

	// CHANGED: Restructured fallback chain to include trip-level Delay (Tier 3)
	// Previously this returned (0, 0) when !foundTarget && closestPriorSequence == -1,
	// ignoring trip-level delay entirely
	if !foundTarget {
		resolvePrior()
		if havePrior {
			// Fallback 1: Propagated delay from closest prior stop
			arr := propagatedDelay
			dep := propagatedDelay
			arrivalOffset = &arr
			departureOffset = &dep
		} else if realTimeTrip.Delay != nil {
			// Fallback 2: Trip-level delay — matches plural handler behavior
			delay := *realTimeTrip.Delay
			arrivalOffset = &delay
			departureOffset = &delay
		} else {
			return time.Time{}, time.Time{}, false, false
		}
	}

	// Fill a missing side from the side the feed did send, or from the
	// propagated delay when neither side did. Mixing in an earlier stop's
	// delay when one side of this stop is already known produces a negative
	// dwell, so propagatedDelay is only used when both sides are nil.
	//
	// Dwell absorbs lateness only when Java would call calculateDepartureDeviation,
	// which is when this stop has no timepoint record. A departure the feed
	// sent, an arrival-only update, and a single stop-time update keep the full
	// delay. A trip delay keeps it for stops before the earliest update, and
	// absorbs it for stops after that update. Once the query time shows the
	// vehicle has left the stop, or has already spent part of the dwell, the
	// remaining slack shrinks to match calculateDepartureDeviation.
	if arrivalOffset == nil && departureOffset != nil {
		arrivalOffset = departureOffset
	} else if arrivalOffset == nil {
		resolvePrior()
		arrivalOffset = &propagatedDelay
	}
	if departureOffset == nil && arrivalOffset != nil {
		departureOffset = arrivalOffset
	} else if departureOffset == nil {
		resolvePrior()
		departureOffset = &propagatedDelay
	}
	targetPastEarliestSTU := earliestSTUSequence >= 0 && targetStopSequence > earliestSTUSequence
	// A feed departure is only recorded on the target stop, and
	// dwellAbsorbsLateness already returns false when that stop was found.
	if dwellAbsorbsLateness(foundTarget, len(realTimeTrip.StopTimeUpdates), realTimeTrip.Delay != nil, targetPastEarliestSTU) {
		var arrivalDeviation, departureDeviation time.Duration
		ok := false
		if !clock.dwellOnly {
			arrivalDeviation, departureDeviation, ok = api.deviationsAfterAccumulatedSlack(ctx, tripID, targetStopSequence, *arrivalOffset, clock.queryTime, clock.serviceDate)
		}
		if ok {
			arrivalOffset = &arrivalDeviation
			departureOffset = &departureDeviation
		} else {
			adjusted := departureDeviationAtQuery(*arrivalOffset, clock.queryTime, scheduled.arrival, scheduled.departure)
			departureOffset = &adjusted
		}
	}

	// Java's ±1h blockNotActive filter (GtfsRealtimeSource.java:711-752)
	// lives at RT ingestion — it stops the VehicleLocationRecord from
	// becoming a BlockLocation. Once a BlockLocation exists, Java's
	// setPredictedTimesFromScheduleDeviation (ArrivalAndDepartureService
	// Impl.java:772-805) applies the deviation unconditionally, no cap.
	// Applying the guard HERE silently drops predictions for genuinely
	// severely-late buses (which is exactly when riders most need to see
	// the delay), so we skip the cap on this path and let the offset flow
	// through. Block-level scheduleDeviation may still be gated upstream
	// by GetScheduleDeviationForBlock — that's the appropriate location.

	// Arrival and departure each take their own offset, matching Java's
	// setPredictedTimesFromTimepointPredictionRecords.
	predictedArrival := scheduled.arrival.Add(*arrivalOffset)
	predictedDeparture := scheduled.departure.Add(*departureOffset)

	return predictedArrival, predictedDeparture, true, false
}

// Resolve an undated skip to the trip's running service date, including trips
// that continue past midnight, before removing a scheduled visit.
func (api *RestAPI) undatedSkipMatchesServiceDate(ctx context.Context, update gtfs.Trip, tripID string, serviceDate time.Time) bool {
	trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		return false
	}
	at := api.Clock.Now()
	if update.Timestamp != nil {
		at = *update.Timestamp
	}
	location := serviceDate.Location()
	runningDate, err := api.runningServiceDateForTrip(ctx, trip, at, location)
	return err == nil && runningDate.Midnight(location).Equal(serviceDate)
}

// findStopTimeForTripStop locates the stop_time row for stopCode within an
// already-ordered (by stop_sequence) slice of a trip's stop_times.
//
// If requestedIndex is nil, it mirrors Java's ArrivalAndDepartureServiceImpl
// .getBlockStopTime (no-stopSequence branch): among all visits of stopCode
// on this trip, pick the one whose arrival or departure time is closest to
// queryOffset (nanoseconds since the service day start).
//
// If requestedIndex is non-nil, it is treated as the 0-based position of the
// stop within the trip's stop list (per the OBA API spec — NOT the raw GTFS
// stop_sequence value), We return whichever visit sits closest to that position, so a slightly
// stale position (a stop added/removed since the client last saw this
// trip) still resolves instead of 404ing.
func findStopTimeForTripStop(stopTimes []gtfsdb.StopTime, stopCode string, requestedIndex *int, queryOffset int64) (gtfsdb.StopTime, int, bool) {
	// when no position is given: a stop can appear twice on a loop trip, so pick
	// whichever visit's arrival/departure is closest to the query time
	// (matches Java's behavior , not just "first match").
	if requestedIndex == nil || *requestedIndex < 0 {
		return findClosestStopTime(stopTimes, stopCode, queryOffset)
	}

	return findStopTimeByPosition(stopTimes, stopCode, *requestedIndex)
}

func findClosestStopTime(stopTimes []gtfsdb.StopTime, stopCode string, queryOffset int64) (gtfsdb.StopTime, int, bool) {
	found := false
	var best gtfsdb.StopTime
	var bestDelta int64
	var bestIdx int

	for i, st := range stopTimes {
		if st.StopID != stopCode {
			continue
		}
		a := absInt64(queryOffset - st.ArrivalTime)
		b := absInt64(queryOffset - st.DepartureTime)
		delta := min(a, b)
		if !found || delta < bestDelta {
			found = true
			best = st
			bestIdx = i
			bestDelta = delta
		}
	}
	return best, bestIdx, found
}

// findStopTimeByPosition returns the visit of stopCode whose index is
// closest to requestedIndex, and that index. Ties go to the lower index,
// since delta only improves strictly as we scan left to right. One pass
// over stopTimes, so a wildly out-of-range requestedIndex costs no more
// than a valid one.
func findStopTimeByPosition(stopTimes []gtfsdb.StopTime, stopCode string, requestedIndex int) (gtfsdb.StopTime, int, bool) {
	n := len(stopTimes)
	if n == 0 {
		return gtfsdb.StopTime{}, 0, false
	}
	idx := requestedIndex

	// Clamp oversized indexes to the last position.
	idx = min(idx, n-1)

	// Exact hit at the requested position can't be beaten by any other
	// occurrence, so return immediately without scanning the rest.
	if stopTimes[idx].StopID == stopCode {
		return stopTimes[idx], idx, true
	}

	found := false
	bestIdx := 0
	bestDist := 0

	for i, st := range stopTimes {
		if st.StopID != stopCode {
			continue
		}
		dist := int(absInt64(int64(i - idx)))
		if !found || dist < bestDist {
			found = true
			bestIdx = i
			bestDist = dist
		}
	}

	if !found {
		return gtfsdb.StopTime{}, 0, false
	}
	return stopTimes[bestIdx], bestIdx, true
}
