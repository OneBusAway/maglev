package restapi

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// stopsForAgencyHandler returns all stops belonging to a given agency with full stop details.
func (api *RestAPI) stopsForAgencyHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, fieldErrors := ShouldIncludeReferences(r, nil)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	ctx := r.Context()

	// Check if context is already cancelled
	if ctx.Err() != nil {
		api.clientCanceledResponse(w, r, ctx.Err())
		return
	}

	id, ok := api.extractAndValidateID(w, r)
	if !ok {
		return
	}

	// Validate agency exists
	agency, err := api.GtfsManager.FindAgency(ctx, id)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	if agency == nil {
		api.sendNotFound(w, r)
		return
	}

	// Get all stop IDs for the agency
	stopIDs, err := api.GtfsManager.GtfsDB.Queries.GetStopIDsForAgency(ctx, id)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Build stops list with full details
	stopsList, err := api.buildStopsListForAgency(ctx, id, stopIDs)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Build references
	references := models.NewEmptyReferences()
	if includeReferences && len(stopsList) > 0 {
		// Resolve parent stations referenced by any stop into references.stops.
		parentRefs, err := api.buildParentStationReferences(ctx, id, stopsList)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		// Route references cover the listed stops and their parent stations, so a
		// route that serves only the station still resolves.
		routeSource := make([]models.Stop, 0, len(stopsList)+len(parentRefs))
		routeSource = append(routeSource, stopsList...)
		routeSource = append(routeSource, parentRefs...)
		routeRefs, err := api.BuildRouteReferences(ctx, id, routeSource)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		references.Agencies = []models.AgencyReference{models.AgencyReferenceFromDatabase(agency)}
		references.Routes = routeRefs
		references.Stops = parentRefs

		// A route in routeRefs can belong to a different agency than the one
		// requested here (a stop can be served by more than one agency's routes).
		// Every such route's agencyId must resolve against references.agencies too.
		for _, route := range routeRefs {
			api.appendRouteAgencyReference(ctx, references, route.AgencyID, id)
		}
	}

	response := models.NewListResponse(stopsList, *references, false, api.Clock)
	api.sendResponse(w, r, response)
}

// buildParentStationReferences resolves the unique parent stations referenced by
// stopsList into full Stop records for the references block.
func (api *RestAPI) buildParentStationReferences(ctx context.Context, agencyID string, stopsList []models.Stop) ([]models.Stop, error) {
	seen := make(map[string]struct{})
	var parentRawIDs []string
	for _, s := range stopsList {
		if s.Parent == "" {
			continue
		}
		rawID, ok := strings.CutPrefix(s.Parent, agencyID+"_")
		if !ok || rawID == "" {
			continue
		}
		if _, ok := seen[rawID]; ok {
			continue
		}
		seen[rawID] = struct{}{}
		parentRawIDs = append(parentRawIDs, rawID)
	}

	parentRefs, _, err := BuildStopReferencesAndRouteIDsForStops(api, ctx, agencyID, parentRawIDs)
	if err != nil {
		return nil, err
	}

	return parentRefs, nil
}

func (api *RestAPI) buildStopsListForAgency(ctx context.Context, agencyID string, stopIDs []string) ([]models.Stop, error) {
	// If no stops, return empty list
	if len(stopIDs) == 0 {
		return []models.Stop{}, nil
	}

	// Batch fetch all stops
	stops, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(stops, func(a, b gtfsdb.Stop) int {
		return cmp.Compare(a.ID, b.ID)
	})

	// Batch fetch all route IDs for these stops
	routeIDsRows, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetRouteIDsForStops)
	if err != nil {
		return nil, err
	}
	utils.SortRouteIDsForStopsRowsByName(routeIDsRows)

	// Build a map of stop ID to route IDs in memory
	routesByStop := make(map[string][]string)
	for _, row := range routeIDsRows {
		routesByStop[row.StopID] = append(routesByStop[row.StopID], utils.FormCombinedID(row.AgencyID, row.RouteID))
	}

	// Construct the stops list
	stopsList := make([]models.Stop, 0, len(stops))
	for _, stop := range stops {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		routeIdsString := routesByStop[stop.ID]
		if routeIdsString == nil {
			routeIdsString = []string{}
		}

		parentID := ""
		if parentStation := nulls.StringOrEmpty(stop.ParentStation); parentStation != "" {
			parentID = utils.FormCombinedID(agencyID, parentStation)
		}

		stopsList = append(stopsList, models.Stop{
			Code:               nulls.StringOrNonEmpty(stop.Code, stop.ID),
			Direction:          nulls.StringOrEmpty(stop.Direction),
			ID:                 utils.FormCombinedID(agencyID, stop.ID),
			Lat:                stop.Lat,
			TTSStopName:        nulls.StringOrEmpty(stop.TtsStopName),
			LocationType:       int(stop.LocationType.Int64),
			Lon:                stop.Lon,
			Name:               nulls.StringOrEmpty(stop.Name),
			Parent:             parentID,
			RouteIDs:           routeIdsString,
			StaticRouteIDs:     routeIdsString,
			WheelchairBoarding: utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stop.WheelchairBoarding)),
		})
	}

	return stopsList, nil
}
