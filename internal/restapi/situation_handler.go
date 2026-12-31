package restapi

import (
	"net/http"
	"strings"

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

	ctx := r.Context()
	fallback := api.newSituationAgencyFallback()
	alert, found := findSituationAlert(api.GtfsManager.Alerts(), utils.FormCombinedID(agencyID, codeID),
		func() string { return fallback.agencyID(ctx) })

	var situations []models.Situation
	if found {
		refs := fallback.refs(ctx, []internalgtfs.FeedAlert{alert})
		situations = api.situationReferences(ctx, refs, fallback)
	}
	// Checked before the miss: a failed read can hide the requested alert.
	if err := fallback.err(); err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}
	if !found {
		api.sendNotFound(w, r)
		return
	}
	api.sendResponse(w, r, models.NewEntryResponse(situations[0], *models.NewEmptyReferences(), api.Clock))
}

// findSituationAlert returns the alert whose published situation id is
// requested, otherwise the first alert whose raw id is. Published ids are
// checked first so an earlier alert whose raw id equals another alert's
// published id does not hide it. firstStaticAgencyID gives the prefix of an
// alert when neither it nor its feed names an agency, as in the list endpoints.
// It is called only for such an alert whose id could then be the requested one.
func findSituationAlert(alerts []internalgtfs.FeedAlert, requested string, firstStaticAgencyID func() string) (internalgtfs.FeedAlert, bool) {
	if requested == "" {
		return internalgtfs.FeedAlert{}, false
	}
	var rawMatch internalgtfs.FeedAlert
	foundRaw := false
	for _, alert := range alerts {
		if alert.ID == "" {
			continue
		}
		agencyID := agencyIDForAlert(alert, "")
		if agencyID == "" && (alert.ID == requested || strings.HasSuffix(requested, "_"+alert.ID)) {
			agencyID = firstStaticAgencyID()
		}
		if internalgtfs.SituationID(alert.ID, agencyID) == requested {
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
