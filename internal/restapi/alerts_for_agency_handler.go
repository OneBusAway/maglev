package restapi

import (
	"net/http"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"google.golang.org/protobuf/proto"
)

// alertsForAgencyHandler republishes the service alerts attributed to an
// agency as a GTFS-RT feed. The default feed is serialized when the realtime
// snapshot is rebuilt, so a request only sends its bytes. An unknown agency
// gets a feed with no entities.
func (api *RestAPI) alertsForAgencyHandler(w http.ResponseWriter, r *http.Request) {
	params, ok := api.parseGtfsRealtimeExportParams(w, r)
	if !ok {
		return
	}
	// Java's alert export ignores removeAgencyIds.
	params.removeAgencyIDs = true

	body, err := api.GtfsManager.AlertFeedForAgency(params.agencyID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	if !params.isDefault() {
		feed := &gtfsrt.FeedMessage{}
		if err := proto.Unmarshal(body, feed); err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		applyGtfsRealtimeExportParams(feed, params, nil)
		body, err = encodeGtfsRealtimeFeed(feed)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}
	writeGtfsRealtimeFeed(w, r, body)
}
