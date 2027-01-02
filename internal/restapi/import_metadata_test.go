package restapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
)

type metadataQueryCounter struct {
	gets int
}

func (r *metadataQueryCounter) RecordDBQuery(queryName, _ string, _ error) {
	if queryName == "GetImportMetadata" {
		r.gets++
	}
}

func newMetadataTestAPI(t *testing.T, now time.Time) (*RestAPI, *metadataQueryCounter) {
	t.Helper()
	recorder := &metadataQueryCounter{}
	client, err := gtfsdb.NewClient(gtfsdb.Config{
		DBPath:               ":memory:",
		Env:                  appconf.Test,
		QueryMetricsRecorder: recorder,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	_, err = client.DB.Exec(
		`INSERT OR REPLACE INTO import_metadata (id, file_hash, import_time, file_source, feed_expires_at)
		 VALUES (1, 'feedhash', ?, 'test', ?)`,
		time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC).UnixNano(),
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix(),
	)
	require.NoError(t, err)
	_, err = client.DB.Exec(
		`INSERT INTO agencies (id, name, url, timezone) VALUES ('A', 'Agency', 'https://example.com', 'America/Los_Angeles')`,
	)
	require.NoError(t, err)

	application := &app.Application{
		Config: appconf.Config{
			ApiKeys:   []string{"TEST"},
			RateLimit: 100,
		},
		GtfsManager: &gtfs.Manager{GtfsDB: client},
		Clock:       clock.NewMockClock(now),
	}
	api := NewRestAPI(application)
	t.Cleanup(api.Shutdown)
	return api, recorder
}

func serveMetadataChain(api *RestAPI, wrap func(http.Handler) http.Handler, req *http.Request) *httptest.ResponseRecorder {
	dummy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := api.FreshnessMiddleware(GtfsExpiryMiddleware(api.GtfsManager, api.Clock)(wrap(dummy)))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestImportMetadataReadOncePerRequest(t *testing.T) {
	now := time.Date(2025, time.June, 13, 23, 30, 0, 0, time.UTC)

	t.Run("middleware without ETag", func(t *testing.T) {
		api, recorder := newMetadataTestAPI(t, now)
		req := httptest.NewRequest(http.MethodGet, "/api/where/current-time.json", nil)
		rr := serveMetadataChain(api, func(h http.Handler) http.Handler { return h }, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "2026-11-02T12:00:00Z", rr.Header().Get("X-Data-Last-Updated"))
		assert.Equal(t, 1, recorder.gets)
	})

	t.Run("static ETag", func(t *testing.T) {
		api, recorder := newMetadataTestAPI(t, now)
		req := httptest.NewRequest(http.MethodGet, "/api/where/agency/A", nil)
		rr := serveMetadataChain(api, func(h http.Handler) http.Handler {
			return http.HandlerFunc(etagStatic(api, h.ServeHTTP))
		}, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, `W/"feedhash"`, rr.Header().Get("ETag"))
		assert.Equal(t, 1, recorder.gets)

		recorder.gets = 0
		conditional := httptest.NewRequest(http.MethodGet, "/api/where/agency/A", nil)
		conditional.Header.Set("If-None-Match", `W/"feedhash"`)
		rr = serveMetadataChain(api, func(h http.Handler) http.Handler {
			return http.HandlerFunc(etagStatic(api, h.ServeHTTP))
		}, conditional)
		assert.Equal(t, http.StatusNotModified, rr.Code)
		assert.Equal(t, `W/"feedhash"`, rr.Header().Get("ETag"))
		assert.Equal(t, 1, recorder.gets)
	})

	t.Run("schedule with explicit date", func(t *testing.T) {
		api, recorder := newMetadataTestAPI(t, now)
		req := httptest.NewRequest(http.MethodGet, "/api/where/schedule-for-stop/A_1.json?date=2025-06-13", nil)
		req.SetPathValue("id", "A_1")
		rr := serveMetadataChain(api, func(h http.Handler) http.Handler {
			return http.HandlerFunc(etagSchedule(api, h.ServeHTTP))
		}, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, `W/"feedhash"`, rr.Header().Get("ETag"))
		assert.Equal(t, 1, recorder.gets)
	})

	t.Run("schedule with omitted date", func(t *testing.T) {
		api, recorder := newMetadataTestAPI(t, now)
		req := httptest.NewRequest(http.MethodGet, "/api/where/schedule-for-stop/A_1.json", nil)
		req.SetPathValue("id", "A_1")
		rr := serveMetadataChain(api, func(h http.Handler) http.Handler {
			return http.HandlerFunc(etagSchedule(api, h.ServeHTTP))
		}, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Contains(t, rr.Header().Get("ETag"), "-20250613")
		assert.Equal(t, 1, recorder.gets)
	})

	t.Run("config handler through the full route chain", func(t *testing.T) {
		api, recorder := newMetadataTestAPI(t, now)
		req := httptest.NewRequest(http.MethodGet, "/api/where/config.json?key=TEST", nil)
		rr := httptest.NewRecorder()
		api.SetupAPIRoutes().ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 1, recorder.gets)
	})
}

func TestImportMetadataMissingRowIsReadOnce(t *testing.T) {
	api, recorder := newMetadataTestAPI(t, time.Date(2025, time.June, 13, 12, 0, 0, 0, time.UTC))
	_, err := api.GtfsManager.GtfsDB.DB.Exec("DELETE FROM import_metadata")
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/where/agency/A"), nil)
	rr := serveMetadataChain(api, func(h http.Handler) http.Handler {
		return http.HandlerFunc(etagStatic(api, h.ServeHTTP))
	}, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Empty(t, rr.Header().Get("X-Data-Last-Updated"))
	assert.Empty(t, rr.Header().Get("X-Data-Expired"))
	assert.Empty(t, rr.Header().Get("ETag"))
	assert.Equal(t, 1, recorder.gets)
}
