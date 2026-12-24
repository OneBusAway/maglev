package restapi

import (
	"encoding/json"
	"net/http"

	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
)

type metadataResponse struct {
	DataFreshness
	RealtimeSourceTimestamps map[string]gtfs.FeedSourceTimestamps `json:"realtimeSourceTimestamps,omitempty"`
}

// metadataHandler returns system metadata including data freshness indicators.
func (api *RestAPI) metadataHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if api.GtfsManager == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status": "unavailable",
			"detail": "GTFS Manager not initialized",
		})
		return
	}

	feedUpdates, sourceTimestamps := api.GtfsManager.GetRealtimeFeedTimestamps()
	freshness, err := api.dataFreshness(r.Context(), feedUpdates)
	if err != nil {
		logging.LogError(logging.ForComponent(r.Context(), "http_server"), "reading data freshness failed", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status": "unavailable",
			"detail": "reading data freshness failed",
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(metadataResponse{
		DataFreshness:            freshness,
		RealtimeSourceTimestamps: sourceTimestamps,
	})
}
