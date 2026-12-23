package reference

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// StopRoute pairs a route with the agency that owns it.
type StopRoute struct {
	AgencyID string
	RouteID  string
}

// BuildStopReferencesAndRouteIDsForStops builds full stop references and collects unique routes for the given stop IDs.
// Parent stations named by those records are included, with their own route lists.
func (b *Builder) BuildStopReferencesAndRouteIDsForStops(ctx context.Context, agencyID string, stopIDs []string) ([]models.Stop, map[string]gtfsdb.GetRoutesForStopsRow, error) {
	stops, routes, err := b.StopModelsByIDs(ctx, agencyID, stopIDs)
	if err != nil {
		return nil, nil, err
	}
	added, parentRoutes, err := b.MissingParentStops(ctx, stops)
	if err != nil {
		return nil, nil, err
	}
	stops = append(stops, added...)
	for _, row := range parentRoutes {
		routes[utils.FormCombinedID(row.AgencyID, row.ID)] = row
	}
	return stops, routes, nil
}

// StopModelsByIDs builds stop records for the requested IDs without walking parent stations.
func (b *Builder) StopModelsByIDs(ctx context.Context, agencyID string, stopIDs []string) ([]models.Stop, map[string]gtfsdb.GetRoutesForStopsRow, error) {
	if len(stopIDs) == 0 {
		return []models.Stop{}, map[string]gtfsdb.GetRoutesForStopsRow{}, nil
	}

	uniqueStopIDs := dedupeStrings(stopIDs)

	stopsDB, err := utils.QueryInBatches(ctx, uniqueStopIDs, b.manager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		return nil, nil, err
	}
	stopMap := make(map[string]gtfsdb.Stop, len(stopsDB))
	for _, stop := range stopsDB {
		stopMap[stop.ID] = stop
	}

	allRoutes, err := utils.QueryInBatches(ctx, uniqueStopIDs, b.manager.GtfsDB.Queries.GetRoutesForStops)
	if err != nil {
		return nil, nil, err
	}
	routesByStop, uniqueRouteMap := groupRoutesByStop(allRoutes)

	modelStops := make([]models.Stop, 0, len(uniqueStopIDs))
	for _, stopID := range uniqueStopIDs {
		stop, exists := stopMap[stopID]
		if !exists {
			continue
		}
		combinedRouteIDs := combinedRouteIDsForStop(routesByStop[stopID])
		modelStops = append(modelStops, b.BuildStopModel(ctx, agencyID, stop, combinedRouteIDs))
	}

	return modelStops, uniqueRouteMap, nil
}

// MissingParentStops returns full records for parent stations named by stops
// that are not already in the slice, including parents of those parents.
// Each added record carries its own route list. The route rows are returned
// so callers can add them to references.routes.
func (b *Builder) MissingParentStops(ctx context.Context, stops []models.Stop) ([]models.Stop, []gtfsdb.GetRoutesForStopsRow, error) {
	return b.MissingParentStopsWithAgencies(ctx, stops, nil)
}

// MissingParentStopsWithAgencies is MissingParentStops for callers that know which
// agency each stop ID belongs to.
//
// agenciesByReferenceID is a request-local map of known stop namespaces.
// When present, carry each fetched parent's namespace into the next lookup.
func (b *Builder) MissingParentStopsWithAgencies(ctx context.Context, stops []models.Stop, agenciesByReferenceID map[string]string) ([]models.Stop, []gtfsdb.GetRoutesForStopsRow, error) {
	seen := seenStopIDs(stops)
	var added []models.Stop
	var parentRoutes []gtfsdb.GetRoutesForStopsRow
	pending := stops
	for len(pending) > 0 {
		byAgency := parentIDsByAgency(pending, seen, agenciesByReferenceID)
		if len(byAgency) == 0 {
			break
		}
		next, routes, err := b.fetchParentStops(ctx, byAgency, agenciesByReferenceID)
		if err != nil {
			return nil, nil, err
		}
		added = append(added, next...)
		parentRoutes = append(parentRoutes, routes...)
		pending = next
	}
	return added, parentRoutes, nil
}

func seenStopIDs(stops []models.Stop) map[string]struct{} {
	seen := make(map[string]struct{}, len(stops))
	for _, stop := range stops {
		if stop.ID != "" {
			seen[stop.ID] = struct{}{}
		}
	}
	return seen
}

// parentIDsByAgency groups parent station IDs that still need a record.
// A parent is marked seen even when it cannot be parsed, so a bad ID is not retried.
func parentIDsByAgency(stops []models.Stop, seen map[string]struct{}, agenciesByReferenceID map[string]string) map[string][]string {
	byAgency := make(map[string][]string)
	for _, stop := range stops {
		if stop.Parent == "" {
			continue
		}
		if _, ok := seen[stop.Parent]; ok {
			continue
		}
		seen[stop.Parent] = struct{}{}
		agencyID := agenciesByReferenceID[stop.ID]
		var rawID string
		if agencyID == "" {
			agencyID, rawID, _ = utils.ExtractAgencyIDAndCodeID(stop.Parent)
		} else {
			rawID = utils.ExtractBareEntityID(stop.Parent, agencyID)
		}
		if agencyID == "" || rawID == "" {
			continue
		}
		byAgency[agencyID] = append(byAgency[agencyID], rawID)
	}
	return byAgency
}

func (b *Builder) fetchParentStops(ctx context.Context, byAgency map[string][]string, agenciesByReferenceID map[string]string) ([]models.Stop, []gtfsdb.GetRoutesForStopsRow, error) {
	var stops []models.Stop
	var parentRoutes []gtfsdb.GetRoutesForStopsRow
	for _, agencyID := range slices.Sorted(maps.Keys(byAgency)) {
		refs, routes, err := b.StopModelsByIDs(ctx, agencyID, byAgency[agencyID])
		if err != nil {
			return nil, nil, err
		}
		if agenciesByReferenceID != nil {
			for _, ref := range refs {
				if ref.Parent != "" {
					agenciesByReferenceID[ref.ID] = agencyID
				}
			}
		}
		stops = append(stops, refs...)
		for _, row := range routes {
			parentRoutes = append(parentRoutes, row)
		}
	}
	return stops, parentRoutes, nil
}

// dedupeStrings returns the input slice with duplicates removed, preserving order.
func dedupeStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, v := range values {
		if _, exists := seen[v]; !exists {
			seen[v] = struct{}{}
			unique = append(unique, v)
		}
	}
	return unique
}

// groupRoutesByStop groups the routes returned by GetRoutesForStops by their stop ID and
// builds a map of unique routes keyed by each route's own agency-combined ID.
func groupRoutesByStop(allRoutes []gtfsdb.GetRoutesForStopsRow) (map[string][]gtfsdb.Route, map[string]gtfsdb.GetRoutesForStopsRow) {
	routesByStop := make(map[string][]gtfsdb.Route)
	uniqueRouteMap := make(map[string]gtfsdb.GetRoutesForStopsRow)
	for _, routeRow := range allRoutes {
		route := RouteFromStopRow(routeRow)
		routesByStop[routeRow.StopID] = append(routesByStop[routeRow.StopID], route)
		combinedID := utils.FormCombinedID(routeRow.AgencyID, routeRow.ID)
		uniqueRouteMap[combinedID] = routeRow
	}
	return routesByStop, uniqueRouteMap
}

// combinedRouteIDsForStop sorts the routes serving a stop into a stable, human-friendly
// order and returns their agency-combined IDs, each keyed by its own agency.
func combinedRouteIDsForStop(routesForStop []gtfsdb.Route) []string {
	// Sort naturally by ShortName (falling back to LongName, then AgencyID, then ID) so the
	// route IDs are returned in a stable, human-friendly order.
	utils.SortRoutesByName(routesForStop)
	combinedRouteIDs := make([]string, len(routesForStop))
	for i, rt := range routesForStop {
		combinedRouteIDs[i] = utils.FormCombinedID(rt.AgencyID, rt.ID)
	}
	return combinedRouteIDs
}

// BuildStopModel converts a database stop into a models.Stop with the given combined route IDs.
func (b *Builder) BuildStopModel(ctx context.Context, agencyID string, stop gtfsdb.Stop, combinedRouteIDs []string) models.Stop {
	if combinedRouteIDs == nil {
		combinedRouteIDs = []string{}
	}
	return models.Stop{
		ID:                 utils.FormCombinedID(agencyID, stop.ID),
		Name:               nulls.StringOrEmpty(stop.Name),
		Lat:                stop.Lat,
		Lon:                stop.Lon,
		Code:               nulls.StringOrNonEmpty(stop.Code, stop.ID),
		Direction:          b.directions.CalculateStopDirection(ctx, stop.ID, stop.Direction),
		LocationType:       int(nulls.Int64OrDefault(stop.LocationType, 0)),
		WheelchairBoarding: utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stop.WheelchairBoarding)),
		RouteIDs:           combinedRouteIDs,
		StaticRouteIDs:     combinedRouteIDs,
		TTSStopName:        nulls.StringOrEmpty(stop.TtsStopName),
		Parent:             ParentStationID(agencyID, stop),
	}
}

// ParentStationID returns the combined ID of the stop's parent station under
// agencyID, or "" when the stop has no parent station.
func ParentStationID(agencyID string, stop gtfsdb.Stop) string {
	parentStation := nulls.StringOrEmpty(stop.ParentStation)
	if parentStation == "" {
		return ""
	}
	return utils.FormCombinedID(agencyID, parentStation)
}

// StopReferences builds the stop reference block for a set of list entries,
// labelling each stop with the combined ID the entries actually referred to it
// by — the referring trip's agency need not own the stop's first route. A stop
// whose routes do not resolve still gets a reference, with an empty route list,
// so every stop ID an entry emits resolves in the block.
//
// The routes each stop serves are returned alongside the references, for callers
// that collect route references from them. idsByBareId is a map of a bare stop id
// to combined agencyId_stopId
func (b *Builder) StopReferences(ctx context.Context, stops []gtfsdb.Stop, idsByBareID map[string][]string) ([]models.Stop, map[string][]StopRoute, error) {
	routesByStop, err := b.routeIDsForStops(ctx, stops)
	if err != nil {
		return nil, nil, err
	}

	stopList := make([]models.Stop, 0, len(stops))
	for _, stop := range stops {
		routes := routesByStop[stop.ID]
		routeIDs := make([]string, 0, len(routes))
		for _, r := range routes {
			routeIDs = append(routeIDs, utils.FormCombinedID(r.AgencyID, r.RouteID))
		}

		// Build the stop-specific fields once through BuildStopModel so direction
		// and code follow the same rules as every other stop builder. The agency
		// argument only feeds ID, which the loop below overwrites with each
		// referring combined ID, so it is left empty here.
		stopInfo := b.BuildStopModel(ctx, "", stop, routeIDs)

		for _, combinedID := range idsByBareID[stop.ID] {
			agencyStop := stopInfo
			parentID := ""
			if parentStation := nulls.StringOrEmpty(stop.ParentStation); parentStation != "" {
				agencyID, err := utils.ExtractAgencyID(combinedID)
				if err == nil {
					parentID = utils.FormCombinedID(agencyID, parentStation)
				}
			}
			agencyStop.ID = combinedID
			agencyStop.Parent = parentID
			stopList = append(stopList, agencyStop)
		}
	}

	added, err := b.appendResolvedParents(ctx, stopList, routesByStop)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve parent stop references: %w", err)
	}
	return append(stopList, added...), routesByStop, nil
}

// appendResolvedParents adds parent-station records that stopList names but does
// not already contain, and records their route IDs for reference collection.
func (b *Builder) appendResolvedParents(ctx context.Context, stopList []models.Stop, routeIDsByStop map[string][]StopRoute) ([]models.Stop, error) {
	added, parentRoutes, err := b.MissingParentStops(ctx, stopList)
	if err != nil {
		return nil, err
	}
	for _, r := range parentRoutes {
		routeIDsByStop[r.StopID] = append(routeIDsByStop[r.StopID], StopRoute{
			AgencyID: r.AgencyID,
			RouteID:  r.ID,
		})
	}
	return added, nil
}

// routeIDsForStops maps each stop to the routes serving it.
func (b *Builder) routeIDsForStops(ctx context.Context, stops []gtfsdb.Stop) (map[string][]StopRoute, error) {
	routeIDsByStop := make(map[string][]StopRoute)
	if len(stops) == 0 {
		return routeIDsByStop, nil
	}

	stopIDs := make([]string, len(stops))
	for i, stop := range stops {
		stopIDs[i] = stop.ID
	}

	rows, err := utils.QueryInBatches(ctx, stopIDs, b.manager.GtfsDB.Queries.GetRouteIDsForStops)
	if err != nil {
		return nil, fmt.Errorf("fetch routes for stop references: %w", err)
	}
	utils.SortRouteIDsForStopsRowsByName(rows)
	for _, row := range rows {
		routeIDsByStop[row.StopID] = append(routeIDsByStop[row.StopID], StopRoute{
			AgencyID: row.AgencyID,
			RouteID:  row.RouteID,
		})
	}
	return routeIDsByStop, nil
}

// MergeParentStopsIntoReferences appends full parent records for stops and any
// routes those parents serve that are not already referenced. A parent route
// whose agency cannot be loaded is logged and left out.
func (b *Builder) MergeParentStopsIntoReferences(ctx context.Context, references *models.ReferencesModel, stops []models.Stop, requestAgencyID string) error {
	added, parentRoutes, err := b.MissingParentStops(ctx, stops)
	if err != nil {
		return err
	}
	references.Stops = append(references.Stops, added...)

	present := make(map[string]struct{}, len(references.Routes))
	for _, route := range references.Routes {
		present[route.ID] = struct{}{}
	}
	references.Routes = MergeParentRouteReferences(references.Routes, routeRowsByCombinedID(parentRoutes))
	for _, route := range references.Routes {
		if _, ok := present[route.ID]; ok {
			continue
		}
		b.AppendRouteAgencyReference(ctx, references, route.AgencyID, requestAgencyID)
	}
	return nil
}
