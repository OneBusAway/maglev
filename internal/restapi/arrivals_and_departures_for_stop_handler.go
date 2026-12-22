package restapi

import (
	"context"
	"net/http"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// Define params structure for the plural handler
type ArrivalsStopParams struct {
	After             time.Duration
	Before            time.Duration
	FrequencyBefore   time.Duration
	FrequencyAfter    time.Duration
	Time              time.Time
	TimeParam         string
	IncludeReferences bool
}

// parseArrivalsAndDeparturesParams parses and validates parameters.
func (api *RestAPI) parseArrivalsAndDeparturesParams(r *http.Request) (ArrivalsStopParams, map[string][]string) {
	// Cap at one service day. Java doesn't cap; we do to bound per-request
	// work — the handler iterates only ±1 day of stop_times anyway.
	const maxBefore = 24 * time.Hour
	const maxAfter = 24 * time.Hour

	params := ArrivalsStopParams{
		After:             35 * time.Minute, // Default
		Before:            5 * time.Minute,  // Default
		FrequencyBefore:   defaultFrequencyBefore,
		FrequencyAfter:    defaultFrequencyAfter,
		Time:              api.Clock.Now(), // Default to current time
		IncludeReferences: true,            // Default
	}

	var fieldErrors map[string][]string

	addError := func(field, msg string) {
		if fieldErrors == nil {
			fieldErrors = make(map[string][]string)
		}
		fieldErrors[field] = append(fieldErrors[field], msg)
	}

	query := r.URL.Query()

	params.After = parseMinutesValue(query, "minutesAfter", params.After, maxAfter, addError)
	params.Before = parseMinutesValue(query, "minutesBefore", params.Before, maxBefore, addError)
	params.FrequencyBefore = parseMinutesValue(query, "frequencyMinutesBefore", params.FrequencyBefore, maxArrivalWindow, addError)
	params.FrequencyAfter = parseMinutesValue(query, "frequencyMinutesAfter", params.FrequencyAfter, maxArrivalWindow, addError)

	params.TimeParam, fieldErrors = utils.ParseArrivalTimeParam(query.Get("time"), fieldErrors)
	if params.TimeParam != "" {
		if ms, ok := utils.ParseEpochMillis(params.TimeParam); ok {
			params.Time = time.UnixMilli(ms)
		}
	}

	params.IncludeReferences, fieldErrors = ShouldIncludeReferences(r, fieldErrors)

	return params, fieldErrors
}

func (api *RestAPI) arrivalsAndDeparturesForStopHandler(w http.ResponseWriter, r *http.Request) {
	stopAgencyID, stopCode, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}
	stopID := utils.FormCombinedID(stopAgencyID, stopCode)

	// Install a request-scoped snapshot cache so BuildTripStatus, called
	// per-arrival, shares block snapshots across every row whose trip is
	// in the same shift. Without this each row pays for the full compute
	// chain (blockTripIDsForServiceDate + loadBlockTripData + emitBlock
	// Stops), amplifying to thousands of round-trips on wide time windows.
	// The read memo does the same for the trip, route and stop-time rows that
	// rows on different shifts still look up again.
	ctx := WithSnapshotCache(gtfsdb.WithReadMemo(r.Context()), newSnapshotCache())

	// Capture parsing errors
	params, fieldErrors := api.parseArrivalsAndDeparturesParams(r)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	stop, err := api.GtfsManager.GtfsDB.Queries.GetStop(ctx, stopCode)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	agency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, stopAgencyID)
	if err != nil {
		// Unknown agency (e.g. wrong-case agency in the URL) is a client
		// error — surface 404 instead of 500.
		api.dbErrorResponse(w, r, err)
		return
	}

	loc, err := loadAgencyLocation(agency.ID, agency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	params.Time = utils.ResolveArrivalTime(params.TimeParam, loc, api.Clock.Now())

	acc := newArrivalsAccumulator(api.newSituationAgencyFallback())
	references := models.NewEmptyReferences()

	result, err := api.arrivalsForStop(ctx, stopArrivalsInput{
		StopCode:        stopCode,
		AgencyID:        stopAgencyID,
		Location:        loc,
		QueryTime:       params.Time,
		Before:          params.Before,
		After:           params.After,
		FrequencyBefore: params.FrequencyBefore,
		FrequencyAfter:  params.FrequencyAfter,
	}, acc)
	if err != nil {
		api.canceledOrServerErrorResponse(w, r, ctx, err)
		return
	}

	// Sort after the arrivals are built so predicted times are already filled in.
	sortArrivalsByBestTime(result.Arrivals)

	// Entry situations stay separate from arrival-carried ones (location does
	// the same). Java's entry list is the stop's own alerts plus alerts for
	// routes serving it — not trip / route+stop / trip+stop refs from arrivals.
	entrySituations := newSituationCollector()
	if err := api.addRouteAlertsForStops(ctx, []string{stopCode}, entrySituations, acc.fallback); err != nil {
		api.canceledOrServerErrorResponse(w, r, ctx, err)
		return
	}

	// Java looks up nearby stops whether or not the window has arrivals.
	nearbyStopIDs, bareNearbyStopIDs, stopAgencies, err := getNearbyStopIDs(api, ctx, stop.Lat, stop.Lon, stopCode, stopAgencyID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// With nothing scheduled in the window, the requested stop is still a
	// reference, along with its routes (Java builds these regardless of arrivals).
	if !result.Matched {
		acc.stopIDs[stopCode] = true
	}

	if params.IncludeReferences {
		addNearbyStopRefs(acc, bareNearbyStopIDs)

		references, err = api.buildArrivalsReferences(ctx, arrivalsReferencesInput{
			fallbackAgencyID: stopAgencyID,
			stopAgencies:     stopAgencies,
			primaryAgency:    &agency,
		}, acc)
		if err != nil {
			api.canceledOrServerErrorResponse(w, r, ctx, err)
			return
		}
	}

	topLevelSituationIDs := api.addStopSituations(ctx, references, acc, entrySituations, stopCode, stopAgencyID, params.IncludeReferences)
	if err := acc.fallback.err(); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	response := models.NewArrivalsAndDepartureResponse(result.Arrivals, *references, nearbyStopIDs, topLevelSituationIDs, stopID, api.Clock)
	api.sendResponse(w, r, response)
}

// addNearbyStopRefs records bare stop IDs for nearby stops to ensure they
// and their serving routes and agencies are included in response references.
func addNearbyStopRefs(acc *arrivalsAccumulator, bareNearbyStopIDs []string) {
	for _, sid := range bareNearbyStopIDs {
		acc.stopIDs[sid] = true
	}
}

// addStopSituations records the stop's own and agency-wide alerts onto
// entrySituations, merges those with arrival-carried refs into
// references.situations, and returns only the entry IDs (stop + serving-route).
// Arrival situationIds still resolve because their refs stay in acc.situations.
// When includeReferences is false it returns the entry IDs without touching
// references, leaving the caller's empty references block intact.
func (api *RestAPI) addStopSituations(ctx context.Context, references *models.ReferencesModel, acc *arrivalsAccumulator, entrySituations *situationCollector, stopCode, stopAgencyID string, includeReferences bool) []string {
	entrySituations.addRefs(acc.fallback.refs(ctx, api.GtfsManager.GetAlertsForStop(stopCode, stopAgencyID)))
	if !includeReferences {
		return situationIDsFromRefs(entrySituations.refs)
	}
	refSituations := newSituationCollector()
	refSituations.addRefs(entrySituations.refs)
	refSituations.addRefs(acc.situations.refs)
	references.Situations = append(references.Situations, api.situationReferences(ctx, refSituations.refs)...)
	return situationIDsFromRefs(entrySituations.refs)
}

// getNearbyStopIDs returns the combined IDs and bare IDs of the other stops within 100m,
// along with a map of bare stop ID to agency ID, or empty slices when there
// are none. A failed spatial query returns an error so that the caller doesn't
// report a broken lookup as an isolated stop.
func getNearbyStopIDs(api *RestAPI, ctx context.Context, lat, lon float64, stopID, fallbackAgencyID string) ([]string, []string, map[string]string, error) {
	// Mirrors Java: StopWithArrivalsAndDeparturesBeanServiceImpl calls
	// NearbyStopsBeanService with radius=100 m and no count limit
	// (StopWithArrivalsAndDeparturesBeanServiceImpl.java:74-75 +
	// NearbyStopsBeanServiceImpl.java:60-72). LatSpan/LonSpan must stay
	// zero so BoundsFromParams uses Radius — otherwise span-in-degrees
	// takes precedence and produces a city-sized bounding box.
	const nearbyRadiusMeters = 100
	const nearbyLimit = 0 // 0 = no cap
	loc := &internalgtfs.LocationParams{Lat: lat, Lon: lon, Radius: nearbyRadiusMeters}
	nearbyIDs, err := api.GtfsManager.GetStopIDsWithinBounds(ctx, loc, nearbyLimit)
	if err != nil {
		return nil, nil, nil, err
	}

	// Exclude the current stop from nearby results
	var candidateIDs []string
	for _, id := range nearbyIDs {
		if id != stopID {
			candidateIDs = append(candidateIDs, id)
		}
	}
	if len(candidateIDs) == 0 {
		return []string{}, []string{}, nil, nil
	}

	reqLogger := logging.ForComponent(ctx, "http_server")
	// Batch-resolve the owning agency for each nearby stop so that
	// multi-agency feeds produce correct combined IDs.
	stopAgencyMap := make(map[string]string, len(candidateIDs))
	agencyRows, err := api.GtfsManager.GtfsDB.Queries.GetAgenciesForStops(ctx, candidateIDs)
	if err != nil {
		reqLogger.Warn("failed to resolve agencies for nearby stops, using fallback",
			"error", err, "fallbackAgencyID", fallbackAgencyID)
	} else {
		for _, row := range agencyRows {
			// First agency wins; a stop served by multiple agencies uses the first one found.
			if _, exists := stopAgencyMap[row.StopID]; !exists {
				stopAgencyMap[row.StopID] = row.ID
			}
		}
	}

	nearbyStopIDs := make([]string, 0, len(candidateIDs))
	for _, sid := range candidateIDs {
		agency := fallbackAgencyID
		if resolved, ok := stopAgencyMap[sid]; ok {
			agency = resolved
		}
		nearbyStopIDs = append(nearbyStopIDs, utils.FormCombinedID(agency, sid))
	}
	return nearbyStopIDs, candidateIDs, stopAgencyMap, nil
}
