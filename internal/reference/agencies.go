package reference

import (
	"context"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

func BuildAgencyReferences(agencies []gtfsdb.Agency) []models.AgencyReference {
	refs := make([]models.AgencyReference, 0, len(agencies))
	for _, agency := range agencies {
		refs = append(refs, models.AgencyReferenceFromDatabase(&agency))
	}
	return refs
}

// AgencyReferencesForStops deduplicates the rows returned by GetAgenciesForStops into
// AgencyReference objects, reusing AgencyReferenceFromDatabase for the field mapping.
func AgencyReferencesForStops(agencyRows []gtfsdb.GetAgenciesForStopsRow) []models.AgencyReference {
	agenciesMap := make(map[string]models.AgencyReference)
	for _, row := range agencyRows {
		if _, exists := agenciesMap[row.ID]; exists {
			continue
		}

		agenciesMap[row.ID] = models.AgencyReferenceFromDatabase(&gtfsdb.Agency{
			ID:       row.ID,
			Name:     row.Name,
			Url:      row.Url,
			Timezone: row.Timezone,
			Lang:     row.Lang,
			Phone:    row.Phone,
			FareUrl:  row.FareUrl,
			Email:    row.Email,
		})
	}

	return utils.MapValues(agenciesMap)
}

// AppendRouteAgencyReference adds a route's own agency to references when it is not
// the agency the request was scoped to, so the agencyId a cross-agency route
// reference carries resolves against references.agencies. A lookup that fails costs
// the reference rather than the response, as with the route itself. Safe to call once
// per route even when several routes share the same foreign agency — an agency
// already present in references is never added twice.
func (b *Builder) AppendRouteAgencyReference(ctx context.Context, references *models.ReferencesModel, routeAgencyID, requestAgencyID string) {
	if routeAgencyID == requestAgencyID {
		return
	}
	for _, existing := range references.Agencies {
		if existing.ID == routeAgencyID {
			return
		}
	}

	reqLogger := logging.ForComponent(ctx, "http_server")
	routeAgency, err := b.manager.GtfsDB.Queries.GetAgency(ctx, routeAgencyID)
	if err != nil {
		reqLogger.Warn("failed to fetch route agency for reference",
			"agencyID", routeAgencyID, "error", err)
		return
	}

	references.Agencies = append(references.Agencies, models.AgencyReferenceFromDatabase(&routeAgency))
}
