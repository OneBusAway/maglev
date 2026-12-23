package reference

import (
	"context"
	"slices"
	"strings"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// BuildRouteReferences resolves the route references for the given stops,
// scoped to the requested agency. Only routes whose combined ID matches one
// of the stop's StaticRouteIDs are returned, each carrying its own agency
// rather than being overwritten with the caller's.
func (b *Builder) BuildRouteReferences(ctx context.Context, agencyID string, stops []models.Stop) ([]models.Route, error) {
	expectedCombinedIDs, originalRouteIDs, err := expectedRouteIDsForStops(ctx, stops, agencyID)
	if err != nil {
		return nil, err
	}
	if len(originalRouteIDs) == 0 {
		return []models.Route{}, nil
	}

	routes, err := utils.QueryInBatches(ctx, originalRouteIDs, b.manager.GtfsDB.Queries.GetRoutesByIDs)
	if err != nil {
		return nil, err
	}

	// The query orders each batch by ID. Preserve that ordering across batches.
	if len(originalRouteIDs) > utils.IDsPerBatchedQuery {
		slices.SortFunc(routes, func(a, b gtfsdb.Route) int { return strings.Compare(a.ID, b.ID) })
	}
	filteredRoutes := filterRoutesByExpectedCombinedID(routes, expectedCombinedIDs, agencyID)
	return buildRouteModels(ctx, agencyID, filteredRoutes)
}

// candidateRouteIDs returns all possible bare route IDs for a route ID string,
// including every underscore-separated suffix and the full string itself.
func candidateRouteIDs(routeID string) []string {
	parts := strings.Split(routeID, "_")
	candidates := make([]string, 0, len(parts))
	for i := 1; i < len(parts); i++ {
		bareID := strings.Join(parts[i:], "_")
		if !slices.Contains(candidates, bareID) {
			candidates = append(candidates, bareID)
		}
	}
	if !slices.Contains(candidates, routeID) {
		candidates = append(candidates, routeID)
	}
	return candidates
}

// recordRouteCandidates records routeID and its agency-qualified variant into
// expectedCombinedIDs, and appends previously unseen bare candidates to
// candidateIDs using seen for deduplication.
func recordRouteCandidates(
	routeID, agencyID string,
	expectedCombinedIDs map[string]bool,
	seen map[string]bool,
	candidateIDs []string,
) []string {
	if routeID == "" {
		return candidateIDs
	}
	expectedCombinedIDs[routeID] = true
	if !strings.Contains(routeID, "_") && agencyID != "" {
		expectedCombinedIDs[utils.FormCombinedID(agencyID, routeID)] = true
	}
	for _, candID := range candidateRouteIDs(routeID) {
		if !seen[candID] {
			seen[candID] = true
			candidateIDs = append(candidateIDs, candID)
		}
	}
	return candidateIDs
}

// expectedRouteIDsForStops walks every stop's StaticRouteIDs and returns the
// set of agency-combined IDs a route must match to be a legitimate reference,
// plus the deduplicated bare route IDs to query the database for. A
// cancelled context aborts the walk and surfaces ctx.Err() to the caller.
func expectedRouteIDsForStops(ctx context.Context, stops []models.Stop, agencyID string) (map[string]bool, []string, error) {
	routeIDSet := make(map[string]bool)
	expectedCombinedIDs := make(map[string]bool)
	originalRouteIDs := make([]string, 0)

	for _, stop := range stops {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		for _, routeID := range stop.StaticRouteIDs {
			originalRouteIDs = recordRouteCandidates(routeID, agencyID, expectedCombinedIDs, routeIDSet, originalRouteIDs)
		}
	}

	return expectedCombinedIDs, originalRouteIDs, nil
}

// filterRoutesByExpectedCombinedID keeps only the routes whose real,
// agency-qualified ID (not the caller's agency) was actually requested by a
// stop, deduplicating by that combined ID. This is what discards a route
// that only matched by a bare-ID collision with an unrelated agency.
func filterRoutesByExpectedCombinedID(routes []gtfsdb.Route, expectedCombinedIDs map[string]bool, agencyID string) []gtfsdb.Route {
	filtered := make([]gtfsdb.Route, 0, len(routes))
	seenCombinedIDs := make(map[string]bool)
	for _, route := range routes {
		targetAgencyID := route.AgencyID
		if targetAgencyID == "" {
			targetAgencyID = agencyID
		}

		combinedID := utils.FormCombinedID(targetAgencyID, route.ID)
		if !expectedCombinedIDs[combinedID] || seenCombinedIDs[combinedID] {
			continue
		}

		seenCombinedIDs[combinedID] = true
		filtered = append(filtered, route)
	}
	return filtered
}

// buildRouteModels converts a slice of database routes into model routes.
// It is the single source of truth for mapping gtfsdb.Route → models.Route.
func buildRouteModels(ctx context.Context, agencyID string, routes []gtfsdb.Route) ([]models.Route, error) {
	modelRoutes := make([]models.Route, 0, len(routes))
	for _, route := range routes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		targetAgencyID := route.AgencyID
		if targetAgencyID == "" {
			targetAgencyID = agencyID
		}

		combinedID := utils.FormCombinedID(targetAgencyID, route.ID)

		routeModel := models.NewRoute(
			combinedID,
			targetAgencyID,
			nulls.StringOrEmpty(route.ShortName),
			nulls.StringOrEmpty(route.LongName),
			nulls.StringOrEmpty(route.Desc),
			models.RouteType(route.Type),
			nulls.StringOrEmpty(route.Url),
			nulls.StringOrEmpty(route.Color),
			nulls.StringOrEmpty(route.TextColor),
		)
		modelRoutes = append(modelRoutes, routeModel)
	}

	return modelRoutes, nil
}

// routeReferenceByID builds the Route reference for a single route, looked up by
// its bare (agency-less) route ID. The reference is labelled with the route's own
// agency, which need not be the agency of the entity that referenced it.
func (b *Builder) routeReferenceByID(ctx context.Context, routeID string) (models.Route, error) {
	route, err := b.manager.GtfsDB.Queries.GetRoute(ctx, routeID)
	if err != nil {
		return models.Route{}, err
	}

	routeModels, err := buildRouteModels(ctx, route.AgencyID, []gtfsdb.Route{route})
	if err != nil {
		return models.Route{}, err
	}

	return routeModels[0], nil
}

// RouteReferenceFromStopRow builds a Route reference from a stops-derived route row,
// labelled with the route's own agency rather than the agency that was queried, so
// results spanning multiple agencies stay resolvable.
func RouteReferenceFromStopRow(row gtfsdb.GetRoutesForStopsRow) models.Route {
	return models.NewRoute(
		utils.FormCombinedID(row.AgencyID, row.ID),
		row.AgencyID,
		nulls.StringOrEmpty(row.ShortName),
		nulls.StringOrEmpty(row.LongName),
		nulls.StringOrEmpty(row.Desc),
		models.RouteType(row.Type),
		nulls.StringOrEmpty(row.Url),
		nulls.StringOrEmpty(row.Color),
		nulls.StringOrEmpty(row.TextColor))
}

// RouteReferencesForStops deduplicates the rows returned by GetRoutesForStops into Route
// reference objects, keyed by each row's own agency ID so results spanning multiple
// agencies are handled correctly.
func RouteReferencesForStops(routesRows []gtfsdb.GetRoutesForStopsRow) []models.Route {
	routesMap := make(map[string]models.Route)
	for _, row := range routesRows {
		combinedRouteID := utils.FormCombinedID(row.AgencyID, row.ID)
		if _, exists := routesMap[combinedRouteID]; exists {
			continue
		}

		routesMap[combinedRouteID] = RouteReferenceFromStopRow(row)
	}

	return utils.MapValues(routesMap)
}

// RouteReferenceForTrip returns the Route reference for the route a trip runs on.
// A route already resolved for the trip's stop references is preferred over a fresh
// lookup, since a trip's own route commonly also serves its closest and next stops.
func (b *Builder) RouteReferenceForTrip(ctx context.Context, routeID string, stopRoutes map[string]gtfsdb.GetRoutesForStopsRow) (models.Route, error) {
	for _, row := range stopRoutes {
		if row.ID == routeID {
			return RouteReferenceFromStopRow(row), nil
		}
	}

	return b.routeReferenceByID(ctx, routeID)
}

// tripRouteCandidates collects expected combined route IDs and bare route ID
// candidates for trips whose route is not already present in references.Routes.
func tripRouteCandidates(trips []models.Trip, present map[string]bool, requestAgencyID string) (map[string]bool, []string) {
	expectedCombinedIDs := make(map[string]bool)
	candidateSet := make(map[string]bool)
	candidateIDs := make([]string, 0)

	for _, trip := range trips {
		if trip.RouteID == "" || present[trip.RouteID] {
			continue
		}
		candidateIDs = recordRouteCandidates(trip.RouteID, requestAgencyID, expectedCombinedIDs, candidateSet, candidateIDs)
	}

	return expectedCombinedIDs, candidateIDs
}

// AppendTripRouteReferences adds the route of every referenced trip whose routeId
// is not already in references.routes, plus that route's agency when it is not
// requestAgencyID. A route that no longer exists costs the reference, not the
// response.
func (b *Builder) AppendTripRouteReferences(ctx context.Context, references *models.ReferencesModel, requestAgencyID string) error {
	present := make(map[string]bool, len(references.Routes))
	for _, route := range references.Routes {
		present[route.ID] = true
	}

	expectedCombinedIDs, candidateIDs := tripRouteCandidates(references.Trips, present, requestAgencyID)
	if len(candidateIDs) == 0 {
		return nil
	}

	routes, err := utils.QueryInBatches(ctx, candidateIDs, b.manager.GtfsDB.Queries.GetRoutesByIDs)
	if err != nil {
		return err
	}

	filteredRoutes := filterRoutesByExpectedCombinedID(routes, expectedCombinedIDs, requestAgencyID)
	routeModels, err := buildRouteModels(ctx, requestAgencyID, filteredRoutes)
	if err != nil {
		return err
	}

	for _, routeModel := range routeModels {
		if present[routeModel.ID] {
			continue
		}
		present[routeModel.ID] = true
		references.Routes = append(references.Routes, routeModel)
		b.AppendRouteAgencyReference(ctx, references, routeModel.AgencyID, requestAgencyID)
	}

	return nil
}

// MergeParentRouteReferences appends any parent-station routes not already present in
// routes, so parent stop references never point at an absent route.
func MergeParentRouteReferences(routes []models.Route, parentRoutes map[string]gtfsdb.GetRoutesForStopsRow) []models.Route {
	seen := make(map[string]bool, len(routes))
	for _, route := range routes {
		seen[route.ID] = true
	}

	for combinedRouteID, row := range parentRoutes {
		if seen[combinedRouteID] {
			continue
		}
		routes = append(routes, models.NewRoute(
			combinedRouteID,
			row.AgencyID,
			nulls.StringOrEmpty(row.ShortName),
			nulls.StringOrEmpty(row.LongName),
			nulls.StringOrEmpty(row.Desc),
			models.RouteType(row.Type),
			nulls.StringOrEmpty(row.Url),
			nulls.StringOrEmpty(row.Color),
			nulls.StringOrEmpty(row.TextColor)))
		seen[combinedRouteID] = true
	}

	return routes
}

func routeRowsByCombinedID(rows []gtfsdb.GetRoutesForStopsRow) map[string]gtfsdb.GetRoutesForStopsRow {
	byID := make(map[string]gtfsdb.GetRoutesForStopsRow, len(rows))
	for _, row := range rows {
		byID[utils.FormCombinedID(row.AgencyID, row.ID)] = row
	}
	return byID
}

// RouteFromStopRow copies the route columns of a stops-derived row.
func RouteFromStopRow(row gtfsdb.GetRoutesForStopsRow) gtfsdb.Route {
	return gtfsdb.Route{
		ID:        row.ID,
		AgencyID:  row.AgencyID,
		ShortName: row.ShortName,
		LongName:  row.LongName,
		Desc:      row.Desc,
		Type:      row.Type,
		Url:       row.Url,
		Color:     row.Color,
		TextColor: row.TextColor,
	}
}
