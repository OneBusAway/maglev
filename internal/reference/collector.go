package reference

import (
	"context"
	"errors"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

type stopKey struct{ agencyID, id string }

// ordered is a set of IDs that remembers insertion order.
type ordered struct {
	seen map[string]struct{}
	ids  []string
}

func (o *ordered) add(ids ...string) {
	if o.seen == nil {
		o.seen = map[string]struct{}{}
	}
	for _, id := range ids {
		if _, ok := o.seen[id]; ok || id == "" {
			continue
		}
		o.seen[id] = struct{}{}
		o.ids = append(o.ids, id)
	}
}

// Collector collects what one response mentions and builds its references section.
type Collector struct {
	manager                 *gtfs.Manager
	directions              *gtfs.AdvancedDirectionCalculator
	agencies, routes, trips ordered
	stops                   []stopKey
	seenStops               map[string]struct{} // by published ID
	situations              []situation.Ref
}

// NewCollector returns an empty Collector. Use one per request.
func NewCollector(manager *gtfs.Manager, directions *gtfs.AdvancedDirectionCalculator) *Collector {
	return &Collector{manager: manager, directions: directions, seenStops: map[string]struct{}{}}
}

// AddAgency, AddRoute and AddTrip take database IDs, without an agency prefix.
func (c *Collector) AddAgency(ids ...string) { c.agencies.add(ids...) }
func (c *Collector) AddRoute(ids ...string)  { c.routes.add(ids...) }
func (c *Collector) AddTrip(ids ...string)   { c.trips.add(ids...) }

// AddStop records stops under the agency whose prefix the response gave them.
func (c *Collector) AddStop(agencyID string, ids ...string) {
	for _, id := range ids {
		published := utils.FormCombinedID(agencyID, id)
		if _, ok := c.seenStops[published]; ok || published == "" {
			continue
		}
		c.seenStops[published] = struct{}{}
		c.stops = append(c.stops, stopKey{agencyID, id})
	}
}

// AddSituations records alerts under the IDs that the response gives them.
func (c *Collector) AddSituations(refs ...situation.Ref) {
	c.situations = append(c.situations, refs...)
}

// Build loads everything added plus what those records name in turn. When a
// lookup fails it returns what it could build along with the error, so that a
// caller can fail the request or log and send the rest.
func (c *Collector) Build(ctx context.Context) (*models.ReferencesModel, error) {
	q := c.manager.GtfsDB.Queries
	refs := models.NewEmptyReferences()
	var errs []error

	trips, err := utils.QueryInBatches(ctx, c.trips.ids, q.GetTripsByIDs)
	errs = append(errs, err)
	tripByID := make(map[string]gtfsdb.Trip, len(trips))
	for _, t := range trips {
		tripByID[t.ID] = t
		c.AddRoute(t.RouteID)
	}

	refs.Stops, err = c.buildStops(ctx)
	errs = append(errs, err)

	routes, err := utils.QueryInBatches(ctx, c.routes.ids, q.GetRoutesByIDs)
	errs = append(errs, err)
	agencyOfRoute := make(map[string]string, len(routes))
	for _, r := range routes {
		agencyOfRoute[r.ID] = r.AgencyID
		c.AddAgency(r.AgencyID)
		refs.Routes = append(refs.Routes, routeModel(r))
	}

	agencies, err := utils.QueryInBatches(ctx, c.agencies.ids, q.GetAgenciesByIDs)
	errs = append(errs, err)
	for _, a := range agencies {
		refs.Agencies = append(refs.Agencies, models.AgencyReferenceFromDatabase(&a))
	}

	for _, id := range c.trips.ids {
		t, found := tripByID[id]
		agencyID, ok := agencyOfRoute[t.RouteID]
		if found && ok {
			refs.Trips = append(refs.Trips, tripModel(agencyID, t))
		} else {
			logging.ForComponent(ctx, "http_server").Warn("leaving out trip reference", "tripID", id, "routeID", t.RouteID)
		}
	}
	refs.Situations = situation.BuildReferences(ctx, c.manager, situation.DedupeRefs(c.situations))
	return refs, errors.Join(errs...)
}

// buildStops builds the added stops, then their parent stations, and so on up.
func (c *Collector) buildStops(ctx context.Context) ([]models.Stop, error) {
	q := c.manager.GtfsDB.Queries
	built := []models.Stop{}
	var errs []error
	for next := 0; next < len(c.stops); {
		pending := c.stops[next:]
		next = len(c.stops)
		var ids ordered
		for _, k := range pending {
			ids.add(k.id)
		}
		stops, err := utils.QueryInBatches(ctx, ids.ids, q.GetStopsByIDs)
		errs = append(errs, err)
		rows, err := utils.QueryInBatches(ctx, ids.ids, q.GetRouteIDsForStops)
		errs = append(errs, err)
		stopByID := make(map[string]gtfsdb.Stop, len(stops))
		for _, stop := range stops {
			stopByID[stop.ID] = stop
		}
		utils.SortRouteIDsForStopsRowsByName(rows)
		routeIDs := map[string][]string{}
		for _, r := range rows {
			c.AddRoute(r.RouteID)
			routeIDs[r.StopID] = append(routeIDs[r.StopID], utils.FormCombinedID(r.AgencyID, r.RouteID))
		}
		for _, k := range pending {
			stop, ok := stopByID[k.id]
			if !ok {
				continue
			}
			direction := c.directions.CalculateStopDirection(ctx, stop.ID, stop.Direction)
			built = append(built, stopModel(k.agencyID, stop, direction, routeIDs[k.id]))
			c.AddStop(k.agencyID, nulls.StringOrEmpty(stop.ParentStation))
		}
	}
	return built, errors.Join(errs...)
}

func stopModel(agencyID string, stop gtfsdb.Stop, direction string, routeIDs []string) models.Stop {
	if routeIDs == nil {
		routeIDs = []string{}
	}
	return models.Stop{
		ID: utils.FormCombinedID(agencyID, stop.ID), Name: nulls.StringOrEmpty(stop.Name), Lat: stop.Lat, Lon: stop.Lon,
		Code: nulls.StringOrNonEmpty(stop.Code, stop.ID), Direction: direction,
		LocationType:       int(nulls.Int64OrDefault(stop.LocationType, 0)),
		WheelchairBoarding: models.WheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stop.WheelchairBoarding)),
		RouteIDs:           routeIDs, StaticRouteIDs: routeIDs,
		TTSStopName: nulls.StringOrEmpty(stop.TtsStopName), Parent: ParentStationID(agencyID, stop),
	}
}

func routeModel(r gtfsdb.Route) models.Route {
	return models.NewRoute(utils.FormCombinedID(r.AgencyID, r.ID), r.AgencyID,
		nulls.StringOrEmpty(r.ShortName), nulls.StringOrEmpty(r.LongName), nulls.StringOrEmpty(r.Desc), models.RouteType(r.Type),
		nulls.StringOrEmpty(r.Url), nulls.StringOrEmpty(r.Color), nulls.StringOrEmpty(r.TextColor))
}

func tripModel(agencyID string, t gtfsdb.Trip) models.Trip {
	return models.Trip{
		ID: utils.FormCombinedID(agencyID, t.ID), RouteID: utils.FormCombinedID(agencyID, t.RouteID),
		ServiceID:    utils.FormCombinedID(agencyID, t.ServiceID),
		TripHeadsign: nulls.StringOrEmpty(t.TripHeadsign), TripShortName: nulls.StringOrEmpty(t.TripShortName),
		DirectionID:          nulls.DirectionIDString(t.DirectionID),
		BlockID:              utils.FormBlockID(agencyID, nulls.StringOrEmpty(t.BlockID), t.ID),
		ShapeID:              utils.FormCombinedID(agencyID, nulls.StringOrEmpty(t.ShapeID)),
		WheelchairAccessible: models.WheelchairAccessible(t.WheelchairAccessible),
	}
}
