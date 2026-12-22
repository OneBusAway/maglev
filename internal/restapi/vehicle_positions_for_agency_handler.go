package restapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/utils"
)

// gtfsRealtimeExtension is the only format the GTFS-RT exports serve.
// Java's .pbtext text format has no known caller.
const gtfsRealtimeExtension = ".pb"

// gtfsRealtimeExportParams holds the validated path and query parameters for
// the GTFS-RT agency export endpoints.
type gtfsRealtimeExportParams struct {
	agencyID string
	// routeFilterID is a route's GTFS ID, without an agency prefix.
	routeFilterID   string
	removeAgencyIDs bool
}

func (p gtfsRealtimeExportParams) isDefault() bool {
	return p.routeFilterID == "" && p.removeAgencyIDs
}

// vehiclePositionsForAgencyHandler republishes the realtime vehicles
// attributed to an agency as a GTFS-RT feed. An unknown agency gets a feed
// with no entities.
func (api *RestAPI) vehiclePositionsForAgencyHandler(w http.ResponseWriter, r *http.Request) {
	params, ok := api.parseGtfsRealtimeExportParams(w, r)
	if !ok {
		return
	}

	positions := api.GtfsManager.VehiclePositionsForAgency(params.agencyID)
	feed := newVehiclePositionsFeed(positions)
	if err := api.applyTripExportParams(r.Context(), feed, params); err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	body, err := encodeGtfsRealtimeFeed(feed)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	writeGtfsRealtimeFeed(w, r, body)
}

// applyTripExportParams applies params to a feed of vehicles or trip updates,
// looking up the static route of each trip whose descriptor has none when
// routeFilterId is set.
func (api *RestAPI) applyTripExportParams(ctx context.Context, feed *gtfsrt.FeedMessage, params gtfsRealtimeExportParams) error {
	var tripRoutes map[string]string
	if tripIDs := tripIDsWithoutRoute(feed); params.routeFilterID != "" && len(tripIDs) > 0 {
		trips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByIDs(ctx, tripIDs)
		if err != nil {
			return err
		}
		tripRoutes = make(map[string]string, len(trips))
		for _, trip := range trips {
			tripRoutes[trip.ID] = trip.RouteID
		}
	}
	applyGtfsRealtimeExportParams(feed, params, tripRoutes)
	return nil
}

// parseGtfsRealtimeExportParams reads and validates the agency ID, suffix,
// time, routeFilterId, and removeAgencyIds parameters of a GTFS-RT export
// request. On failure it has already written the error response, and ok is
// false.
func (api *RestAPI) parseGtfsRealtimeExportParams(w http.ResponseWriter, r *http.Request) (gtfsRealtimeExportParams, bool) {
	agencyID, isProtobuf := strings.CutSuffix(r.PathValue("id"), gtfsRealtimeExtension)
	if !isProtobuf {
		api.sendNotFound(w, r)
		return gtfsRealtimeExportParams{}, false
	}
	if err := utils.ValidateID(agencyID); err != nil {
		api.validationErrorResponse(w, r, map[string][]string{"id": {err.Error()}})
		return gtfsRealtimeExportParams{}, false
	}
	query := r.URL.Query()
	if err := utils.ValidateGtfsRealtimeTime(query.Get("time")); err != nil {
		api.validationErrorResponse(w, r, map[string][]string{"time": {err.Error()}})
		return gtfsRealtimeExportParams{}, false
	}

	params := gtfsRealtimeExportParams{
		agencyID:        agencyID,
		removeAgencyIDs: true,
	}

	if rawRoute := query.Get("routeFilterId"); rawRoute != "" {
		if err := utils.ValidateID(rawRoute); err != nil {
			api.validationErrorResponse(w, r, map[string][]string{"routeFilterId": {err.Error()}})
			return gtfsRealtimeExportParams{}, false
		}
		params.routeFilterID = rawRoute
	}

	if rawRemove := query.Get("removeAgencyIds"); rawRemove != "" {
		parsed, err := strconv.ParseBool(rawRemove)
		if err != nil {
			api.validationErrorResponse(w, r, map[string][]string{"removeAgencyIds": {"must be a boolean"}})
			return gtfsRealtimeExportParams{}, false
		}
		params.removeAgencyIDs = parsed
	}

	return params, true
}

// writeGtfsRealtimeFeed sends a serialized feed with its ETag, or 304 when
// the client already has it.
func writeGtfsRealtimeFeed(w http.ResponseWriter, r *http.Request, body []byte) {
	etag := weakETag(body)
	w.Header().Set("ETag", etag)
	if ifNoneMatchHits(r, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", gtfsRealtimeContentType)
	w.WriteHeader(http.StatusOK)
	// The 200 is already sent, so a failed write can only be logged.
	if _, err := w.Write(body); err != nil {
		logging.LogError(logging.ForComponent(r.Context(), "http_server"), "write GTFS-RT feed", err,
			slog.String("path", r.URL.Path))
	}
}
