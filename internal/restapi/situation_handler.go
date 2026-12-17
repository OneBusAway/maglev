package restapi

import (
	"net/http"

	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// situationHandler returns one service alert as a situation. The id is the
// agency-qualified form other endpoints put in situationIds. A raw alert id
// is also accepted when that id is itself a combined id.
func (api *RestAPI) situationHandler(w http.ResponseWriter, r *http.Request) {
	agencyID, codeID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	// Every alert's published id is compared, so resolve the prefix for all of
	// them before the search rather than reporting a miss after a failed read.
	alerts := api.GtfsManager.Alerts()
	fallback := api.newSituationAgencyFallback()
	firstStaticAgencyID := fallback.forAlerts(r.Context(), alerts)
	if err := fallback.err(); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	alert, found := findSituationAlert(alerts, firstStaticAgencyID, utils.FormCombinedID(agencyID, codeID))
	if !found {
		api.sendNotFound(w, r)
		return
	}

	refs := situationRefsFromAlerts([]internalgtfs.FeedAlert{alert}, firstStaticAgencyID)
	situations := api.situationReferences(r.Context(), refs)
	api.sendResponse(w, r, models.NewEntryResponse(situations[0], *models.NewEmptyReferences(), api.Clock))
}

// findSituationAlert returns the alert whose published situation id is
// requested, otherwise the first alert whose raw id is. Published ids are
// checked first so an earlier alert whose raw id equals another alert's
// published id does not hide it. firstStaticAgencyID is the prefix an alert
// gets when neither it nor its feed names an agency, as in the list endpoints.
func findSituationAlert(alerts []internalgtfs.FeedAlert, firstStaticAgencyID, requested string) (internalgtfs.FeedAlert, bool) {
	if requested == "" {
		return internalgtfs.FeedAlert{}, false
	}
	var rawMatch internalgtfs.FeedAlert
	foundRaw := false
	for _, alert := range alerts {
		if alert.ID == "" {
			continue
		}
		if internalgtfs.SituationID(alert.ID, agencyIDForAlert(alert, firstStaticAgencyID)) == requested {
			return alert, true
		}
		if !foundRaw && alert.ID == requested {
			rawMatch = alert
			foundRaw = true
		}
	}
	if foundRaw {
		return rawMatch, true
	}
	return internalgtfs.FeedAlert{}, false
}
