package restapi

import (
	"context"
	"net/http"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

// scheduleLinkedTripIDs returns the combined IDs of the trips a schedule block
// links to, skipping the ones it leaves empty.
func scheduleLinkedTripIDs(schedule *models.Schedule) []string {
	if schedule == nil {
		return nil
	}
	linked := make([]string, 0, 2)
	for _, id := range []string{schedule.NextTripID, schedule.PreviousTripID} {
		if id != "" {
			linked = append(linked, id)
		}
	}
	return linked
}

// ShouldIncludeReferences parses the "includeReferences" query parameter from the request.
// Absent values default to true; empty values are false; invalid values append a field error.
func ShouldIncludeReferences(r *http.Request, fieldErrors map[string][]string) (bool, map[string][]string) {
	return utils.ParseBoolParam(r.URL.Query(), "includeReferences", true, fieldErrors)
}

func (rb *referenceBuilder) getAgenciesList() []models.AgencyReference {
	agencies := make([]models.AgencyReference, 0, len(rb.presentAgencies))
	for _, agency := range rb.presentAgencies {
		agencies = append(agencies, agency)
	}
	return agencies
}

func (rb *referenceBuilder) getRoutesList() []models.Route {
	routes := make([]models.Route, 0, len(rb.presentRoutes))
	for _, route := range rb.presentRoutes {
		if route.ID != "" {
			routes = append(routes, route)
		}
	}
	return routes
}

// TripSituations returns a trip's situation IDs together with the matching
// situation references, so an entry's situationIds always resolve.
func (api *RestAPI) TripSituations(ctx context.Context, tripID string) ([]string, []models.Situation) {
	return api.situationsFromRefs(ctx, api.situationRefsForTrip(ctx, tripID))
}

// situationsFromRefs splits already-resolved references into the entry IDs and
// the reference block built from the same lookup.
func (api *RestAPI) situationsFromRefs(ctx context.Context, refs []situation.Ref) ([]string, []models.Situation) {
	return situation.IDsFromRefs(refs), situation.BuildReferences(ctx, api.GtfsManager, refs)
}

// tripSituationsFor returns a trip's situations, reusing the references
// BuildTripStatus already resolved for the same trip rather than querying for
// them a second time. Extras is nil when the caller skipped the status.
func (api *RestAPI) tripSituationsFor(ctx context.Context, tripID string, extras *tripStatusExtras) ([]string, []models.Situation) {
	if extras == nil {
		return api.TripSituations(ctx, tripID)
	}
	return api.situationsFromRefs(ctx, extras.situations)
}

type tripScheduleAndStatus struct {
	schedule *models.TripsSchedule
	status   *models.TripStatus
}

// stopsReferencedBySchedulesAndStatuses fetches the stops the response refers to:
// those on each trip's schedule, plus the active trip's closest and next stops
func (api *RestAPI) stopsReferencedBySchedulesAndStatuses(ctx context.Context, schedulesAndStatuses []tripScheduleAndStatus) ([]gtfsdb.Stop, map[string][]string, error) {
	// maps bareID to combined agency IDs. In interlined cross-agency blocks,
	// the same bare stop may be referenced by multiple agencies.
	stopIDsByBareID := make(map[string][]string)

	for _, entry := range schedulesAndStatuses {
		collectStopIDsFromSchedule(entry.schedule, stopIDsByBareID)
		if entry.status == nil {
			continue
		}
		// in cross-agency interlined blocks, the active trip may be
		// on a different route, served by a different agency.
		for _, combinedID := range []string{entry.status.ClosestStop, entry.status.NextStop} {
			_, bareID, err := utils.ExtractAgencyIDAndCodeID(combinedID)
			if err != nil {
				continue
			}
			appendUniqueStopID(stopIDsByBareID, bareID, combinedID)
		}
	}

	if len(stopIDsByBareID) == 0 {
		return nil, nil, nil
	}

	bareIDs := make([]string, 0, len(stopIDsByBareID))
	for bareID := range stopIDsByBareID {
		bareIDs = append(bareIDs, bareID)
	}

	stops, err := utils.QueryInBatches(ctx, bareIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	return stops, stopIDsByBareID, err
}

// appendUniqueStopID builds a list of unique combined stop IDs for each bare stop ID.
func appendUniqueStopID(stopIDsByBareID map[string][]string, bareID, combinedID string) {
	for _, existingID := range stopIDsByBareID[bareID] {
		if existingID == combinedID {
			return
		}
	}
	stopIDsByBareID[bareID] = append(stopIDsByBareID[bareID], combinedID)
}
