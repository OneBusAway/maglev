package restapi

import (
	"net/http"

	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

// tripUpdatesForAgencyHandler republishes the ingested trip updates
// attributed to an agency as a GTFS-RT feed. Each snapshot's default feed is
// serialized on its first request and shared by later ones. An unknown
// agency gets a feed with no entities.
func (api *RestAPI) tripUpdatesForAgencyHandler(w http.ResponseWriter, r *http.Request) {
	params, ok := api.parseGtfsRealtimeExportParams(w, r)
	if !ok {
		return
	}

	updates := api.GtfsManager.TripUpdatesForAgency(params.agencyID)
	var (
		body []byte
		err  error
	)
	if params.isDefault() {
		body, err = updates.Encoded(encodeTripUpdatesFeed)
	} else {
		feed := newTripUpdatesFeed(updates)
		if err = api.applyTripExportParams(r.Context(), feed, params); err == nil {
			body, err = encodeGtfsRealtimeFeed(feed)
		}
	}
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	writeGtfsRealtimeFeed(w, r, body)
}

func encodeTripUpdatesFeed(updates internalgtfs.AgencyTripUpdates) ([]byte, error) {
	return encodeGtfsRealtimeFeed(newTripUpdatesFeed(updates))
}
