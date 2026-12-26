package restapi

import (
	"net/http"

	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
)

// sendEntry sends a response with one entry. If the client wants references, it
// builds them from what the entry mentions. If that fails, it sends an error.
func (api *RestAPI) sendEntry(w http.ResponseWriter, r *http.Request, entry any, mentions *reference.Mentions, includeReferences bool) {
	references := models.NewEmptyReferences()
	if includeReferences {
		var err error
		if references, err = api.references().Build(r.Context(), mentions); err != nil {
			api.lookupErrorResponse(w, r, err)
			return
		}
	}
	api.sendResponse(w, r, models.NewEntryResponse(entry, *references, api.Clock))
}
