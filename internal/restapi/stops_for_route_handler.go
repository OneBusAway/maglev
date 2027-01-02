package restapi

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// stopsForRouteHandler returns all stops served by a route, grouped by direction
// with optional encoded polyline shapes.
func (api *RestAPI) stopsForRouteHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, fieldErrors := ShouldIncludeReferences(r, nil)
	includePolylines, fieldErrors := utils.ParseBoolParam(r.URL.Query(), "includePolylines", true, fieldErrors)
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

	agencyID, routeID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	currentAgency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, agencyID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	currentLocation, err := loadAgencyLocation(currentAgency.ID, currentAgency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// The service-date filter is only applied when a time is supplied. With no
	// time, the endpoint returns stops/shapes across all service dates, matching
	// the Java reference default (display.serviceDateFiltering defaults to off).
	// it also accepts both date and time with date taking precedence.
	dateParam := r.URL.Query().Get("date")
	timeParam := r.URL.Query().Get("time")
	filterByDate := timeParam != "" || dateParam != ""

	var serviceIDs []string
	if filterByDate {
		var serviceDay servicedate.Date
		var err error
		fieldErrors := make(map[string][]string)
		if timeParam != "" {
			serviceDay, err = utils.ParseServiceDate(timeParam, currentLocation)
			if err != nil {
				fieldErrors["time"] = []string{`Invalid field value for field "time".`}
			}
		}

		if dateParam != "" {
			serviceDay, err = utils.ParseServiceDate(dateParam, currentLocation)
			if err != nil {
				fieldErrors["date"] = []string{`Invalid field value for field "date".`}
			}
		}

		if len(fieldErrors) > 0 {
			api.validationErrorResponse(w, r, fieldErrors)
			return
		}

		serviceIDs, err = api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, serviceDay.String())
		if err != nil {
			api.serverErrorResponse(w, r, err)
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

	result, stopsList, err := api.processRouteStops(ctx, agencyID, routeID, serviceIDs, filterByDate, includePolylines)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	api.buildAndSendResponse(w, r, ctx, result, stopsList, currentAgency, route, includeReferences)
}

func (api *RestAPI) processRouteStops(ctx context.Context, agencyID string, routeID string, serviceIDs []string, filterByDate bool, includePolylines bool) (models.RouteEntry, []models.Stop, error) {
	var stopGroupings []models.StopGrouping

	var effectiveTrips []gtfsdb.Trip
	var err error
	if filterByDate {
		// A time was supplied: restrict to trips active on that service date.
		effectiveTrips, err = api.GtfsManager.GtfsDB.Queries.GetTripsForRouteInActiveServiceIDs(ctx, gtfsdb.GetTripsForRouteInActiveServiceIDsParams{
			RouteID:    routeID,
			ServiceIds: serviceIDs,
		})
	} else {
		// No time: use every trip for the route, across all service dates.
		effectiveTrips, err = api.GtfsManager.GtfsDB.Queries.GetAllTripsForRoute(ctx, routeID)
	}
	if err != nil {
		return models.RouteEntry{}, nil, err
	}

	sequences, stops, err := api.loadRouteStopSequences(ctx, effectiveTrips)
	if err != nil {
		return models.RouteEntry{}, nil, err
	}

	var shapeIDs []string
	var shapePoints map[string][]coordPoint
	if includePolylines {
		shapeIDs = distinctShapeIDs(effectiveTrips)
		rows, err := utils.QueryInBatches(ctx, shapeIDs, api.GtfsManager.GtfsDB.Queries.GetShapePointsByIDs)
		if err != nil {
			return models.RouteEntry{}, nil, err
		}
		shapePoints = make(map[string][]coordPoint, len(shapeIDs))
		for _, row := range rows {
			shapePoints[row.ShapeID] = append(shapePoints[row.ShapeID], coordPoint{lat: row.Lat, lon: row.Lon})
		}
	}
	if err := processTripGroups(ctx, agencyID, effectiveTrips, &stopGroupings, sequences, shapePoints); err != nil {
		return models.RouteEntry{}, nil, err
	}

	// Entry-level polylines are an independent merge over the shapes of every
	// qualifying trip, mirroring Java's getEncodedPolylinesForRoute.
	entryPolylines, err := mergePolylinesForShapeIDs(ctx, shapeIDs, shapePoints)
	if err != nil {
		return models.RouteEntry{}, nil, err
	}

	stopsList, err := buildStopsList(ctx, api, agencyID, stops)
	if err != nil {
		return models.RouteEntry{}, nil, err
	}

	result := models.RouteEntry{
		Polylines:     entryPolylines,
		RouteID:       utils.FormCombinedID(agencyID, routeID),
		StopGroupings: stopGroupings,
		StopIds:       formatStopIDs(agencyID, stops),
	}

	return result, stopsList, nil
}

// routeStopSequences is the ordered stop list of every qualifying trip, plus
// the coordinates of the stops those trips visit, loaded once per request.
type routeStopSequences struct {
	byTrip      map[string][]string
	coordinates map[string]models.Location
}

// loadRouteStopSequences reads the stop times of the given trips and the stops
// they visit. It returns the per-trip stop sequences and the visited stops.
func (api *RestAPI) loadRouteStopSequences(ctx context.Context, trips []gtfsdb.Trip) (routeStopSequences, []gtfsdb.Stop, error) {
	tripIDs := make([]string, len(trips))
	for i, trip := range trips {
		tripIDs[i] = trip.ID
	}
	// Only the trip and stop IDs are needed. Rows arrive ordered by trip then
	// stop_sequence, so appending preserves each trip's travel order.
	stopTimes, err := utils.QueryInBatches(ctx, tripIDs, api.GtfsManager.GtfsDB.Queries.GetStopIDsForTripIDs)
	if err != nil {
		return routeStopSequences{}, nil, err
	}

	sequences := routeStopSequences{
		byTrip:      make(map[string][]string, len(trips)),
		coordinates: make(map[string]models.Location),
	}
	var stopIDs []string
	for _, stopTime := range stopTimes {
		sequences.byTrip[stopTime.TripID] = append(sequences.byTrip[stopTime.TripID], stopTime.StopID)
		if _, seen := sequences.coordinates[stopTime.StopID]; !seen {
			sequences.coordinates[stopTime.StopID] = models.Location{}
			stopIDs = append(stopIDs, stopTime.StopID)
		}
	}

	stops, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		return routeStopSequences{}, nil, err
	}
	for _, stop := range stops {
		sequences.coordinates[stop.ID] = models.Location{Lat: stop.Lat, Lon: stop.Lon}
	}
	return sequences, stops, nil
}

func buildStopsList(ctx context.Context, api *RestAPI, agencyID string, stops []gtfsdb.Stop) ([]models.Stop, error) {
	stopIDs := make([]string, 0, len(stops))
	for _, stop := range stops {
		stopIDs = append(stopIDs, stop.ID)
	}

	routeRows, err := api.GtfsManager.GtfsDB.Queries.GetRouteIDsForStops(ctx, stopIDs)
	if err != nil {
		return nil, err
	}
	utils.SortRouteIDsForStopsRowsByName(routeRows)

	// Organize Routes in Memory
	routesMap := make(map[string][]string)
	for _, row := range routeRows {
		routesMap[row.StopID] = append(routesMap[row.StopID], utils.FormCombinedID(row.AgencyID, row.RouteID))
	}

	stopsList := make([]models.Stop, 0, len(stops))

	for _, stop := range stops {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		direction := api.DirectionCalculator.CalculateStopDirection(ctx, stop.ID, stop.Direction)

		routeIdsString := routesMap[stop.ID]
		if routeIdsString == nil {
			routeIdsString = []string{}
		} else {
			routeIdsString = append([]string(nil), routeIdsString...)
		}

		stopsList = append(stopsList, models.Stop{
			Code:               nulls.StringOrNonEmpty(stop.Code, stop.ID),
			Direction:          direction,
			ID:                 utils.FormCombinedID(agencyID, stop.ID),
			Lat:                stop.Lat,
			LocationType:       int(stop.LocationType.Int64),
			Lon:                stop.Lon,
			Name:               nulls.StringOrEmpty(stop.Name),
			Parent:             parentStationID(agencyID, stop),
			RouteIDs:           routeIdsString,
			StaticRouteIDs:     routeIdsString,
			TTSStopName:        nulls.StringOrEmpty(stop.TtsStopName),
			WheelchairBoarding: utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stop.WheelchairBoarding)),
		})
	}
	return stopsList, nil
}

func (api *RestAPI) buildAndSendResponse(w http.ResponseWriter, r *http.Request, ctx context.Context, result models.RouteEntry, stopsList []models.Stop, currentAgency gtfsdb.Agency, route gtfsdb.Route, includeReferences bool) {

	references := models.NewEmptyReferences()

	// When includeReferences=false the references block is present but empty.
	if includeReferences {
		agencyRef := models.AgencyReferenceFromDatabase(&currentAgency)

		addedParents, _, err := api.missingParentStops(ctx, stopsList)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		stopsList = append(stopsList, addedParents...)

		routes, err := api.BuildRouteReferences(ctx, currentAgency.ID, stopsList)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		routes, err = withQueriedRoute(ctx, routes, route)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		references.Agencies = []models.AgencyReference{agencyRef}
		references.Routes = routes
		references.Stops = stopsList

		// A route in routes can belong to a different agency than the one
		// queried here (a stop can be served by more than one agency's routes).
		// Every such route's agencyId must resolve against references.agencies too.
		for _, route := range routes {
			api.appendRouteAgencyReference(ctx, references, route.AgencyID, currentAgency.ID)
		}
	}

	response := models.NewEntryResponse(result, *references, api.Clock)
	api.sendResponse(w, r, response)
}

// withQueriedRoute adds the queried route to routes unless one of its stops
// already brought it in. The stop-derived routes miss it when the route has
// no stops for the request; Java references the queried route regardless.
func withQueriedRoute(ctx context.Context, routes []models.Route, queried gtfsdb.Route) ([]models.Route, error) {
	queriedModels, err := buildRouteModels(ctx, queried.AgencyID, []gtfsdb.Route{queried})
	if err != nil {
		return nil, err
	}
	queriedRoute := queriedModels[0]
	alreadyReferenced := slices.ContainsFunc(routes, func(route models.Route) bool {
		return route.ID == queriedRoute.ID
	})
	if alreadyReferenced {
		return routes, nil
	}
	return append(routes, queriedRoute), nil
}

func processTripGroups(
	ctx context.Context,
	agencyID string,
	trips []gtfsdb.Trip,
	stopGroupings *[]models.StopGrouping,
	sequences routeStopSequences,
	shapePoints map[string][]coordPoint,
) error {
	dirGroups := groupTripsByDirection(trips)
	noDirectionGroupID := noDirectionStopGroupID(dirGroups)

	routeStopGroups := make([]routeStopGroup, 0, len(dirGroups))
	for _, group := range dirGroups {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stopGroup, err := buildStopGroup(ctx, agencyID, group, sequences, shapePoints)
		if err != nil {
			return err
		}
		noDirection := !group.DirectionID.Valid
		if noDirection {
			stopGroup.ID = noDirectionGroupID
		}
		routeStopGroups = append(routeStopGroups, routeStopGroup{StopGroup: stopGroup, noDirection: noDirection})
	}

	disambiguateGroupNames(routeStopGroups)

	allStopGroups := make([]models.StopGroup, 0, len(routeStopGroups))
	for _, group := range routeStopGroups {
		allStopGroups = append(allStopGroups, group.StopGroup)
	}
	slices.SortFunc(allStopGroups, func(a, b models.StopGroup) int {
		return cmp.Compare(a.Name.Name, b.Name.Name)
	})

	*stopGroupings = append(*stopGroupings, models.StopGrouping{
		Ordered:    true,
		StopGroups: allStopGroups,
		Type:       "direction",
	})
	return nil
}

// buildStopGroup assembles a single direction's StopGroup: its ordered stop IDs,
// most-common headsign name, and merged polylines.
func buildStopGroup(ctx context.Context, agencyID string, group directionGroup, sequences routeStopSequences, shapePoints map[string][]coordPoint) (models.StopGroup, error) {
	headsignCounts := countHeadsigns(group.Trips)
	orderedStopIDs := orderedStopIDsForGroup(group, sequences)

	// groupPolylines stays a non-nil empty slice so it serializes as [] (not null)
	// when includePolylines is false or a group has no shapes. The polylines are
	// merged from the distinct shapes of this direction's trips, mirroring Java's
	// getShapeIdsForStopSequenceBlock + merge.
	groupPolylines := []models.Polyline{}
	if shapePoints != nil {
		var err error
		groupPolylines, err = mergePolylinesForShapeIDs(ctx, distinctShapeIDs(group.Trips), shapePoints)
		if err != nil {
			return models.StopGroup{}, err
		}
	}

	formattedStopIDs := make([]string, len(orderedStopIDs))
	for idx, id := range orderedStopIDs {
		formattedStopIDs[idx] = utils.FormCombinedID(agencyID, id)
	}

	groupHeadsign := mostCommonHeadsign(headsignCounts)
	return models.StopGroup{
		ID: group.GroupID,
		Name: models.StopGroupName{
			Name:  groupHeadsign,
			Names: []string{groupHeadsign},
			Type:  "destination",
		},
		StopIds:   formattedStopIDs,
		Polylines: groupPolylines,
	}, nil
}

// countHeadsigns counts how many of a direction's trips carry each headsign.
// Trips without one are skipped, like Java (StopSequenceCollectionServiceImpl
// .constructCollections), so they can't leave the direction without a name.
func countHeadsigns(trips []gtfsdb.Trip) map[string]int {
	headsignCounts := make(map[string]int)
	for _, trip := range trips {
		if headsign := nulls.StringOrEmpty(trip.TripHeadsign); headsign != "" {
			headsignCounts[headsign]++
		}
	}
	return headsignCounts
}

// orderedStopIDsForGroup returns the stop IDs of a direction in canonical route
// sequence, inferred from the stop sequences of the direction's trips. Stop
// sequence numbers are only comparable within one trip, so the order is derived
// from stop adjacency across trips rather than from stop_sequence values.
func orderedStopIDsForGroup(group directionGroup, sequences routeStopSequences) []string {
	tripSequences := make([][]string, 0, len(group.Trips))
	for _, trip := range group.Trips {
		tripSequences = append(tripSequences, sequences.byTrip[trip.ID])
	}
	return utils.OrderStopsAlongRoute(tripSequences, sequences.coordinates)
}

// noDirectionStopGroupID returns the stop group id for the route's trips without
// a direction_id: the next integer after the real direction ids, or "0" when the
// route has none. Stop group ids are integer strings in the spec and clients
// parse them as such; Java's clustering fallback numbers the group the same way
// for routes whose trips all lack a direction_id.
func noDirectionStopGroupID(dirGroups []directionGroup) string {
	var nextID int64
	for _, group := range dirGroups {
		if group.DirectionID.Valid && group.DirectionID.Int64 >= nextID {
			nextID = group.DirectionID.Int64 + 1
		}
	}
	return strconv.FormatInt(nextID, 10)
}

// routeStopGroup is a StopGroup together with whether it holds the route's
// trips without a direction_id, which its numeric id alone cannot tell.
type routeStopGroup struct {
	models.StopGroup
	noDirection bool
}

// disambiguateGroupNames keeps direction groups distinguishable. A direction
// group whose name is shared with another direction group has its direction id
// appended ("Shasta Lake" -> "Shasta Lake - 0"). The group of trips without a
// direction_id never takes a name from a direction group: when its name is
// shared with any other group it is labelled instead
// ("Northbound" -> "Northbound - no direction"), and the direction groups keep
// their names unless they also collide with each other. A name that is already
// unique is left untouched. The check is repeated against the *resulting*
// names, so a generated name that happens to equal an originally-unique name
// (e.g. a literal "A - 0" headsign) is disambiguated further rather than left
// duplicated. Direction ids are unique and there is at most one group without a
// direction, so colliding groups always separate on the next pass and the loop
// is bounded by the group count; the final names are a function of the groups
// alone, independent of input order, which also makes the later name-based
// sort deterministic. (The Java reference suffixes every group whenever any
// collision exists; leaving unique names alone is a deliberate, less noisy
// divergence.)
func disambiguateGroupNames(groups []routeStopGroup) {
	for range groups {
		nameCounts := make(map[string]int, len(groups))
		directionNameCounts := make(map[string]int, len(groups))
		for _, group := range groups {
			nameCounts[group.Name.Name]++
			if !group.noDirection {
				directionNameCounts[group.Name.Name]++
			}
		}

		collision := false
		for i := range groups {
			var disambiguated string
			switch {
			case groups[i].noDirection && nameCounts[groups[i].Name.Name] > 1:
				disambiguated = groups[i].Name.Name + " - no direction"
			case !groups[i].noDirection && directionNameCounts[groups[i].Name.Name] > 1:
				disambiguated = groups[i].Name.Name + " - " + groups[i].ID
			default:
				continue
			}
			collision = true
			groups[i].Name.Name = disambiguated
			groups[i].Name.Names = []string{disambiguated}
		}
		if !collision {
			return
		}
	}
}

// mostCommonHeadsign returns the headsign with the highest count, breaking ties by
// the lexicographically smaller headsign.
func mostCommonHeadsign(headsignCounts map[string]int) string {
	groupHeadsign := ""
	maxCount := 0
	for headsign, count := range headsignCounts {
		if count > maxCount || (count == maxCount && headsign < groupHeadsign) {
			groupHeadsign = headsign
			maxCount = count
		}
	}
	return groupHeadsign
}

// distinctShapeIDs returns the unique, non-empty shape IDs of the given trips in
// sorted order. Java iterates a HashSet of shape IDs (unspecified order); we sort
// for deterministic output.
func distinctShapeIDs(trips []gtfsdb.Trip) []string {
	seen := make(map[string]bool)
	var shapeIDs []string
	for _, trip := range trips {
		shapeID := nulls.StringOrEmpty(trip.ShapeID)
		if shapeID == "" || seen[shapeID] {
			continue
		}
		seen[shapeID] = true
		shapeIDs = append(shapeIDs, shapeID)
	}
	slices.Sort(shapeIDs)
	return shapeIDs
}

// coordPoint is an exact-valued lat/lon used as a map key for edge de-duplication.
type coordPoint struct {
	lat float64
	lon float64
}

// edgeKey is an undirected edge between two coordinate points, normalized so that
// (a,b) and (b,a) compare equal — matching Java's Edge class in ShapeBeanServiceImpl.
type edgeKey struct {
	a coordPoint
	b coordPoint
}

func makeEdge(p, q coordPoint) edgeKey {
	if p.lat < q.lat || (p.lat == q.lat && p.lon <= q.lon) {
		return edgeKey{a: p, b: q}
	}
	return edgeKey{a: q, b: p}
}

// mergePolylinesForShapeIDs ports Java's ShapeBeanServiceImpl.getMergedPolylinesForShapeIds.
// It walks the ordered points of each shape while maintaining a shared set of
// undirected edges. Consecutive duplicate points are dropped; when an edge has
// already been seen, the current line is flushed as one polyline and a new line
// begins, de-overlapping shared track. Each line is floor-encoded via
// utils.EncodePolyline with length = the merged line's point count.
func mergePolylinesForShapeIDs(ctx context.Context, shapeIDs []string, shapePoints map[string][]coordPoint) ([]models.Polyline, error) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	merger := newPolylineMerger()
	for _, shapeID := range shapeIDs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		points := shapePoints[shapeID]
		if len(points) == 0 {
			reqLogger.Warn("no shape points for shape", "shape_id", shapeID)
			continue
		}
		merger.addShape(points)
	}
	return merger.polylines, nil
}

// polylineMerger accumulates shape points into de-overlapped polylines, tracking a
// shared undirected edge set across all shapes added to it.
type polylineMerger struct {
	edges       map[edgeKey]struct{}
	currentLine [][2]float64
	polylines   []models.Polyline
}

func newPolylineMerger() *polylineMerger {
	return &polylineMerger{
		edges:     make(map[edgeKey]struct{}),
		polylines: []models.Polyline{},
	}
}

// flush emits the current line as a polyline (if it has at least one segment) and
// starts a new one.
func (m *polylineMerger) flush() {
	if len(m.currentLine) > 1 {
		m.polylines = append(m.polylines, models.Polyline{
			Length: len(m.currentLine),
			Levels: "",
			Points: utils.EncodePolyline(m.currentLine),
		})
	}
	m.currentLine = nil
}

// addShape walks a shape's ordered points, dropping consecutive duplicates and
// flushing whenever an already-seen edge is encountered.
func (m *polylineMerger) addShape(points []coordPoint) {
	var prev coordPoint
	havePrev := false
	for _, loc := range points {
		if havePrev && prev != loc {
			edge := makeEdge(prev, loc)
			if _, seen := m.edges[edge]; seen {
				m.flush()
			} else {
				m.edges[edge] = struct{}{}
			}
		}
		if !havePrev || prev != loc {
			m.currentLine = append(m.currentLine, [2]float64{loc.lat, loc.lon})
		}
		prev = loc
		havePrev = true
	}
	m.flush()
}

func formatStopIDs(agencyID string, stops []gtfsdb.Stop) []string {
	stopIDs := make([]string, 0, len(stops))
	for _, stop := range stops {
		stopIDs = append(stopIDs, utils.FormCombinedID(agencyID, stop.ID))
	}
	slices.Sort(stopIDs)

	return stopIDs
}
