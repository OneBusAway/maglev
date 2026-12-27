package restapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/nulls"
)

// MetadataResponse is the /api/v2/metadata.json body: data freshness and the
// feed_info.txt of each loaded static feed.
type MetadataResponse struct {
	DataFreshness
	FeedInfo []FeedInfoMetadata `json:"feedInfo"`
}

// FeedInfoMetadata is one static feed's feed_info.txt, for operators.
// Dates are YYYYMMDD, as in the file.
type FeedInfoMetadata struct {
	FeedID        string `json:"feedId"`
	PublisherName string `json:"publisherName"`
	PublisherURL  string `json:"publisherUrl"`
	Lang          string `json:"lang"`
	DefaultLang   string `json:"defaultLang,omitempty"`
	StartDate     string `json:"startDate,omitempty"`
	EndDate       string `json:"endDate,omitempty"`
	Version       string `json:"version,omitempty"`
	ContactEmail  string `json:"contactEmail,omitempty"`
	ContactURL    string `json:"contactUrl,omitempty"`
}

const metadataFreshnessError = "reading data freshness failed"

// metadataHandler returns system metadata including data freshness indicators.
func (api *RestAPI) metadataHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if api.GtfsManager == nil || api.GtfsManager.GtfsDB == nil {
		writeMetadataUnavailable(w, "GTFS Manager not initialized")
		return
	}

	// Read import_metadata and feed_info from one snapshot so a concurrent
	// static reload cannot pair an old hash with new feed_info rows.
	tx, err := api.GtfsManager.GtfsDB.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		logging.LogError(logging.ForComponent(r.Context(), "http_server"), "starting metadata transaction failed", err)
		writeMetadataUnavailable(w, metadataFreshnessError)
		return
	}
	defer func() { _ = tx.Rollback() }()

	qtx := api.GtfsManager.GtfsDB.Queries.WithTx(tx)

	freshness, err := api.dataFreshnessWithQueries(r.Context(), qtx)
	if err != nil {
		logging.LogError(logging.ForComponent(r.Context(), "http_server"), metadataFreshnessError, err)
		writeMetadataUnavailable(w, metadataFreshnessError)
		return
	}

	// Clients also read staticGtfsHash from this response, so a feed_info
	// read failure must not hide the freshness fields.
	feedInfo, err := feedInfoMetadata(r.Context(), qtx)
	if err != nil {
		logging.LogError(logging.ForComponent(r.Context(), "http_server"), "reading feed info failed", err)
		feedInfo = []FeedInfoMetadata{}
	}

	// Ensure the map isn't nil for JSON serialization
	if freshness.RealtimeFeeds == nil {
		freshness.RealtimeFeeds = make(map[string]time.Time)
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(MetadataResponse{DataFreshness: freshness, FeedInfo: feedInfo})
}

// feedInfoMetadata reads the stored feed_info rows. A feed without
// feed_info.txt has no row, so the list may be empty but is never nil.
func feedInfoMetadata(ctx context.Context, queries *gtfsdb.Queries) ([]FeedInfoMetadata, error) {
	rows, err := queries.ListFeedInfo(ctx)
	if err != nil {
		return nil, err
	}
	feedInfo := make([]FeedInfoMetadata, 0, len(rows))
	for _, row := range rows {
		feedInfo = append(feedInfo, FeedInfoMetadata{
			FeedID:        row.FeedID,
			PublisherName: row.PublisherName,
			PublisherURL:  row.PublisherUrl,
			Lang:          row.Lang,
			DefaultLang:   nulls.StringOrEmpty(row.DefaultLang),
			StartDate:     nulls.StringOrEmpty(row.StartDate),
			EndDate:       nulls.StringOrEmpty(row.EndDate),
			Version:       nulls.StringOrEmpty(row.Version),
			ContactEmail:  nulls.StringOrEmpty(row.ContactEmail),
			ContactURL:    nulls.StringOrEmpty(row.ContactUrl),
		})
	}
	return feedInfo, nil
}

func writeMetadataUnavailable(w http.ResponseWriter, detail string) {
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status": "unavailable",
		"detail": detail,
	})
}
