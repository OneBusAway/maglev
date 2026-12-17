package restapi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// stopsForLocationHandler returns stops near a geographic location, specified by
// lat/lon coordinates with an optional radius or latSpan/lonSpan bounding box.
func (api *RestAPI) stopsForLocationHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, fieldErrors := ShouldIncludeReferences(r, nil)
	queryParams := r.URL.Query()

	loc, fieldErrors := api.parseLocationParams(r, fieldErrors)
	maxCount, fieldErrors := utils.ParseMaxCountClamped(queryParams, models.DefaultMaxCountForStops, fieldErrors)
	query := queryParams.Get("query")

	var routeTypes []int
	if routeTypeStr := queryParams.Get("routeType"); routeTypeStr != "" {
		routeTypeStrs := strings.Split(routeTypeStr, ",")

		const maxRouteTypeTokens = 100

		if len(routeTypeStrs) > maxRouteTypeTokens {
			if fieldErrors == nil {
				fieldErrors = make(map[string][]string)
			}
			fieldErrors["routeType"] = []string{
				fmt.Sprintf("too many route types (maximum %d allowed)", maxRouteTypeTokens),
			}
		} else {
			for _, rtStr := range routeTypeStrs {
				rtStr = strings.TrimSpace(rtStr)
				if rtStr != "" {
					rt, err := strconv.ParseInt(rtStr, 10, 32)
					if err != nil {
						if fieldErrors == nil {
							fieldErrors = make(map[string][]string)
						}
						if _, exists := fieldErrors["routeType"]; !exists {
							fieldErrors["routeType"] = []string{
								`Invalid field value for field "routeType".`,
							}
						}
					} else {
						routeTypes = append(routeTypes, int(rt))
					}
				}
			}
		}
	}

	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	// Sanitize query
	query = utils.SanitizeInput(query)

	ctx := r.Context()

	// Check if context is already cancelled
	if ctx.Err() != nil {
		api.clientCanceledResponse(w, r, ctx.Err())
		return
	}

	allAgencies, err := api.GtfsManager.GetAgencies(ctx)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Bounds that miss every agency's coverage area yield an empty list, so no search
	// runs — otherwise a stop-code query would fall back to its closest match worldwide.
	// Query mode searches a wider default radius than geospatial mode, so this check must
	// consider the same widened bounds GetStopsForLocation's stop-code path searches with.
	outOfRangeLoc := loc
	if query != "" {
		outOfRangeLoc = gtfs.CodeQueryLocation(loc)
	}
	outOfRange := api.GtfsManager.CheckIfOutOfBounds(outOfRangeLoc)

	var stops []gtfsdb.Stop
	var limitExceeded bool
	if !outOfRange {
		stops, limitExceeded, err = api.GtfsManager.GetStopsForLocation(ctx, loc, query, maxCount, routeTypes)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}

	results := []models.Stop{}

	stopIDs := make([]string, 0, len(stops))
	stopMap := make(map[string]gtfsdb.Stop)
	for _, stop := range stops {
		stopIDs = append(stopIDs, stop.ID)
		stopMap[stop.ID] = stop
	}

	if len(stopIDs) == 0 {
		// Return empty response if no stops found
		// This response has no situationIds, so situation references remain empty.
		references := models.NewEmptyReferences()
		response := models.NewListResponseWithRange(results, *references, outOfRange, api.Clock, false)
		api.sendResponse(w, r, response)
		return
	}

	currentDate := api.queryTimeForStops(ctx, queryParams.Get("time"), allAgencies).Format("20060102")
	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, currentDate)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	stopRouteIDs, err := api.routeIDsByStop(ctx, stopIDs, query, activeServiceIDs)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	var servesRouteType map[string]bool
	if len(routeTypes) > 0 && query == "" {
		activeRoutesByStop := make(map[string]map[string]bool, len(stopRouteIDs))
		for stopID, rids := range stopRouteIDs {
			m := make(map[string]bool, len(rids))
			for _, r := range rids {
				m[utils.FormCombinedID(r.agencyID, r.routeID)] = true
			}
			activeRoutesByStop[stopID] = m
		}
		servesRouteType, err = api.stopsServingRouteTypes(ctx, stopIDs, routeTypes, activeRoutesByStop)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}

	// Batch query to get agencies for all stops
	agenciesForStops, err := api.GtfsManager.GtfsDB.Queries.GetAgenciesForStops(ctx, stopIDs)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	stopAgency := make(map[string]*gtfsdb.GetAgenciesForStopsRow)

	// Group agencies by stop (take the first agency for each stop)
	for _, agencyRow := range agenciesForStops {
		stopID := agencyRow.StopID
		if _, exists := stopAgency[stopID]; !exists {
			stopAgency[stopID] = &agencyRow
		}
	}

	isLimitExceeded := limitExceeded
	var resultRawStopIDs []string

	// Build results using the pre-fetched data
	for _, stopID := range stopIDs {
		if ctx.Err() != nil {
			api.clientCanceledResponse(w, r, ctx.Err())
			return
		}

		stop := stopMap[stopID]
		rids := stopRouteIDs[stopID]
		agency := stopAgency[stopID]

		// A stop-code lookup still resolves the stop when nothing is scheduled that day.
		if agency == nil || (len(rids) == 0 && query == "") {
			continue
		}
		if servesRouteType != nil && !servesRouteType[stopID] {
			continue
		}

		resultRawStopIDs = append(resultRawStopIDs, stopID)

		combinedRouteIDs := make([]string, 0, len(rids))
		for _, r := range rids {
			combinedRouteIDs = append(combinedRouteIDs, utils.FormCombinedID(r.agencyID, r.routeID))
		}
		results = append(results, api.buildSearchStopModel(ctx, agency.ID, stop, combinedRouteIDs))
	}

	if ctx.Err() != nil {
		api.clientCanceledResponse(w, r, ctx.Err())
		return
	}

	// Bounds searches are capped upstream; route-type searches cap here instead,
	// after inactive stops are dropped.
	if len(routeTypes) > 0 && len(results) > maxCount {
		results = results[:maxCount]
		resultRawStopIDs = resultRawStopIDs[:maxCount]
		isLimitExceeded = true
	}

	// Spec Extension 5a: when the active-service filter leaves nothing, the response
	// is an empty list with limitExceeded false. The flag above comes from the
	// geospatial query, which caps its candidates before that filter runs.
	if len(results) == 0 {
		isLimitExceeded = false
	}

	// Spec: results are ordered lexicographically by combined stop ID.
	slices.SortStableFunc(results, func(a, b models.Stop) int {
		return cmp.Compare(a.ID, b.ID)
	})

	// This response has no situationIds, so situation references remain empty.
	references := models.NewEmptyReferences()

	// When includeReferences=false the references block is present but empty.
	if includeReferences {
		// References describe the returned stops, so they are collected after capping.
		parentStops, parentRouteIDs, err := api.parentStationReferences(ctx, resultRawStopIDs, stopMap, stopAgency)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		references.Stops = parentStops

		routeIDs := map[string]bool{}
		agencyIDs := map[string]bool{}

		for _, stopID := range resultRawStopIDs {
			collectRouteReferenceIDs(stopRouteIDs[stopID], routeIDs, agencyIDs)
		}
		for _, stationRouteIDs := range parentRouteIDs {
			collectRouteReferenceIDs(stationRouteIDs, routeIDs, agencyIDs)
		}

		agencies := utils.FilterAgencies(allAgencies, agencyIDs)
		routes, err := utils.FilterRoutes(api.GtfsManager.GtfsDB.Queries, ctx, routeIDs)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		references.Agencies = agencies
		references.Routes = routes
	}

	response := models.NewListResponseWithRange(results, *references, outOfRange, api.Clock, isLimitExceeded)
	api.sendResponse(w, r, response)
}

// parentStationID returns the combined ID of the stop's parent station under
// agencyID, or "" when the stop has no parent station.
func parentStationID(agencyID string, stop gtfsdb.Stop) string {
	parentStation := nulls.StringOrEmpty(stop.ParentStation)
	if parentStation == "" {
		return ""
	}
	return utils.FormCombinedID(agencyID, parentStation)
}

// parentStationReferences builds stop references for the parent stations of
// the given stops, labelled with the same combined IDs the stops' parent
// fields carry. It also returns the stopRoute pairs serving each station,
// keyed by bare station ID, so their routes can be referenced too.
func (api *RestAPI) parentStationReferences(
	ctx context.Context,
	stopIDs []string,
	stopMap map[string]gtfsdb.Stop,
	stopAgency map[string]*gtfsdb.GetAgenciesForStopsRow,
) ([]models.Stop, map[string][]stopRoute, error) {
	parentIDsByBareID := make(map[string][]string)
	for _, stopID := range stopIDs {
		stop := stopMap[stopID]
		parentID := parentStationID(stopAgency[stopID].ID, stop)
		bareParentID := nulls.StringOrEmpty(stop.ParentStation)
		if parentID == "" || slices.Contains(parentIDsByBareID[bareParentID], parentID) {
			continue
		}
		parentIDsByBareID[bareParentID] = append(parentIDsByBareID[bareParentID], parentID)
	}
	if len(parentIDsByBareID) == 0 {
		return []models.Stop{}, nil, nil
	}

	bareParentIDs := slices.Sorted(maps.Keys(parentIDsByBareID))
	parents, err := utils.QueryInBatches(ctx, bareParentIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		return nil, nil, err
	}

	parentStops, routesByStop, err := api.stopReferences(ctx, parents, parentIDsByBareID)
	if err != nil {
		return nil, nil, fmt.Errorf("build parent stop references: %w", err)
	}
	return parentStops, routesByStop, nil
}

// collectRouteReferenceIDs marks each route ID, and the agency that
// owns it, for inclusion in the references block.
func collectRouteReferenceIDs(routes []stopRoute, routeIDs, agencyIDs map[string]bool) {
	for _, r := range routes {
		agencyIDs[r.agencyID] = true
		routeIDs[utils.FormCombinedID(r.agencyID, r.routeID)] = true
	}
}

// queryTimeForStops resolves the time that selects which service date's routes are
// considered active. A service date is a local calendar date, so both an explicit
// time parameter and the current-time fallback are read in the agency's timezone,
// as in trips-for-location. A value that does not parse falls back to the current
// time rather than failing the request, which is what legacy does with one.
func (api *RestAPI) queryTimeForStops(ctx context.Context, timeParam string, agencies []gtfsdb.Agency) time.Time {
	if len(agencies) == 0 {
		return api.Clock.Now()
	}

	reqLogger := logging.ForComponent(ctx, "http_server")
	location, err := loadAgencyLocation(agencies[0].ID, agencies[0].Timezone)
	if err != nil {
		reqLogger.Warn("failed to load agency timezone for time parameter",
			"agencyID", agencies[0].ID, "error", err)
		return api.Clock.Now()
	}

	_, parsedTime, _, ok := utils.ParseTimeParameterOrNow(timeParam, location, api.Clock)
	if !ok {
		return api.Clock.Now().In(location)
	}
	return parsedTime
}

// routeIDsByStop maps each stop to the routes serving it. Stop-code queries report every
// route serving the stop, matching legacy; geospatial searches report only the routes
// active within the service interval on the queried date.
func (api *RestAPI) routeIDsByStop(
	ctx context.Context,
	stopIDs []string,
	stopCodeQuery string,
	activeServiceIDs []string,
) (map[string][]stopRoute, error) {
	byStop := make(map[string][]stopRoute)
	collect := func(stopID, agencyID, routeID string) {
		byStop[stopID] = append(byStop[stopID], stopRoute{agencyID: agencyID, routeID: routeID})
	}

	if stopCodeQuery != "" {
		rows, err := api.GtfsManager.GtfsDB.Queries.GetRouteIDsForStops(ctx, stopIDs)
		if err != nil {
			return nil, err
		}
		utils.SortRouteIDsForStopsRowsByName(rows)
		for _, row := range rows {
			collect(row.StopID, row.AgencyID, row.RouteID)
		}
		return byStop, nil
	}

	if len(activeServiceIDs) == 0 {
		return byStop, nil
	}

	rows, err := api.GtfsManager.GtfsDB.Queries.GetActiveRouteIDsForStopsInInterval(ctx, gtfsdb.GetActiveRouteIDsForStopsInIntervalParams{
		IntervalEnd: int64(defaultServiceIntervalEnd),
		StopIds:     stopIDs,
		ServiceIds:  activeServiceIDs,
	})
	if err != nil {
		return nil, err
	}
	utils.SortActiveRouteIDsForStopsInIntervalRowsByName(rows)
	for _, row := range rows {
		collect(row.StopID, row.AgencyID, row.RouteID)
	}
	return byStop, nil
}
