package reference

import (
	"context"
	"errors"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

// Build loads everything in mentions, plus what those records name in turn. It
// doesn't change mentions. When a lookup fails it returns what it could build
// along with the error, so that a caller can fail the request or log and send the
// rest.
func (b *Builder) Build(ctx context.Context, mentions *Mentions) (*models.ReferencesModel, error) {
	q := b.manager.GtfsDB.Queries
	var all Mentions // grows as the records name more
	all.Merge(mentions)
	refs := models.NewEmptyReferences()
	var errs []error

	trips, err := utils.QueryInBatches(ctx, all.trips.ids, q.GetTripsByIDs)
	errs = append(errs, err)
	tripByID := make(map[string]gtfsdb.Trip, len(trips))
	for _, t := range trips {
		tripByID[t.ID] = t
		all.AddRoute(t.RouteID)
	}

	refs.Stops, err = b.buildStops(ctx, &all)
	errs = append(errs, err)

	routes, err := utils.QueryInBatches(ctx, all.routes.ids, q.GetRoutesByIDs)
	errs = append(errs, err)
	agencyOfRoute := make(map[string]string, len(routes))
	for _, r := range routes {
		agencyOfRoute[r.ID] = r.AgencyID
		all.AddAgency(r.AgencyID)
		refs.Routes = append(refs.Routes, routeModel(r))
	}

	agencies, err := utils.QueryInBatches(ctx, all.agencies.ids, q.GetAgenciesByIDs)
	errs = append(errs, err)
	for _, a := range agencies {
		refs.Agencies = append(refs.Agencies, models.AgencyReferenceFromDatabase(&a))
	}

	for _, id := range all.trips.ids {
		t, found := tripByID[id]
		agencyID, ok := agencyOfRoute[t.RouteID]
		if found && ok {
			refs.Trips = append(refs.Trips, tripModel(agencyID, t))
		} else {
			logging.ForComponent(ctx, "http_server").Warn("leaving out trip reference", "tripID", id, "routeID", t.RouteID)
		}
	}
	refs.Situations = situation.BuildReferences(ctx, b.manager, situation.DedupeRefs(all.situations))
	return refs, errors.Join(errs...)
}

// buildStops builds the stops in all, then their parent stations, and so on up. It
// adds those stations, and the routes that serve each stop, to all.
func (b *Builder) buildStops(ctx context.Context, all *Mentions) ([]models.Stop, error) {
	q := b.manager.GtfsDB.Queries
	built := []models.Stop{}
	var errs []error
	for next := 0; next < len(all.stops); {
		pending := all.stops[next:]
		next = len(all.stops)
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
			all.AddRoute(r.RouteID)
			routeIDs[r.StopID] = append(routeIDs[r.StopID], utils.FormCombinedID(r.AgencyID, r.RouteID))
		}
		for _, k := range pending {
			stop, ok := stopByID[k.id]
			if !ok {
				continue
			}
			direction := b.directions.CalculateStopDirection(ctx, stop.ID, stop.Direction)
			built = append(built, stopModel(k.agencyID, stop, direction, routeIDs[k.id]))
			all.AddStop(k.agencyID, nulls.StringOrEmpty(stop.ParentStation))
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
