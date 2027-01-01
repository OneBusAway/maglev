package restapi

import (
	"net/http"

	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// agenciesWithCoverageHandler returns all transit agencies along with their geographic coverage areas.
func (api *RestAPI) agenciesWithCoverageHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, referenceErrors := ShouldIncludeReferences(r, nil)
	if len(referenceErrors) > 0 {
		api.validationErrorResponse(w, r, referenceErrors)
		return
	}

	// maxCount is the documented cap for this endpoint, so it is validated the way
	// the other paginated endpoints validate it. ParsePaginationParams ignores a
	// value that is not a positive integer and leaves the list unlimited, which
	// answers a different request from the one asked for; a field error tells the
	// caller instead.
	maxCount, maxCountErrors := utils.ParseMaxCountClamped(r.URL.Query(), -1, nil)
	if len(maxCountErrors) > 0 {
		api.validationErrorResponse(w, r, maxCountErrors)
		return
	}

	ctx := r.Context()

	// Check if context is already cancelled
	if ctx.Err() != nil {
		api.clientCanceledResponse(w, r, ctx.Err())
		return
	}

	agencies, err := api.GtfsManager.GtfsDB.Queries.ListAgencies(ctx)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Apply pagination
	offset, limit := utils.ParsePaginationParams(r)
	if maxCount > 0 {
		limit = maxCount
	}
	agencies, limitExceeded := utils.PaginateSlice(agencies, offset, limit)

	boundsMap := api.GtfsManager.GetRegionBounds()
	// Important to use an empty slice rather than nil so that empty json responses don't return nil.
	agenciesWithCoverage := make([]models.AgencyCoverage, 0)
	for _, a := range agencies {
		bounds := boundsMap[a.ID]
		agenciesWithCoverage = append(
			agenciesWithCoverage,
			models.NewAgencyCoverage(a.ID, bounds.Lat, bounds.LatSpan, bounds.Lon, bounds.LonSpan),
		)
	}

	references := models.NewEmptyReferences()

	if includeReferences {
		references.Agencies = buildAgencyReferences(agencies)
	}

	response := models.NewListResponse(agenciesWithCoverage, *references, limitExceeded, api.Clock)
	api.sendResponse(w, r, response)
}
