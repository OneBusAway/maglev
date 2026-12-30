package restapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"maglev.onebusaway.org/internal/clock"
)

// serveWithAPIKeyHeader sends a GET through the real routes and compression
// middleware. An empty headerKey sends no X-API-Key header.
func serveWithAPIKeyHeader(api *RestAPI, target, headerKey string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	api.SetRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, target, nil)
	if headerKey != "" {
		req.Header.Set("X-API-Key", headerKey)
	}
	rec := httptest.NewRecorder()
	CompressionMiddleware(mux).ServeHTTP(rec, req)
	return rec
}

func TestAPIKeyHeader(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	const (
		public    = "/api/where/current-time.json"
		protected = "/api/where/problem-reports-for-stop/25_1.json"
	)

	tests := []struct {
		name       string
		target     string
		headerKey  string
		wantStatus int
	}{
		{name: "valid header", target: public, headerKey: "TEST", wantStatus: http.StatusOK},
		{name: "invalid header", target: public, headerKey: "invalid", wantStatus: http.StatusUnauthorized},
		{name: "no key", target: public, wantStatus: http.StatusUnauthorized},
		{name: "valid parameter wins over invalid header", target: public + "?key=TEST", headerKey: "invalid", wantStatus: http.StatusOK},
		{name: "invalid parameter wins over valid header", target: public + "?key=invalid", headerKey: "TEST", wantStatus: http.StatusUnauthorized},
		{name: "protected endpoint, protected header", target: protected, headerKey: "PROTECTED-TEST", wantStatus: http.StatusOK},
		{name: "protected endpoint, standard header", target: protected, headerKey: "TEST", wantStatus: http.StatusUnauthorized},
		{name: "protected endpoint, standard parameter wins over protected header", target: protected + "?key=TEST", headerKey: "PROTECTED-TEST", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serveWithAPIKeyHeader(api, tt.target, tt.headerKey)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.ElementsMatch(t, []string{"Accept-Encoding", "X-API-Key"}, rec.Header().Values("Vary"))
		})
	}
}

func TestAPIKeyHeader_NotModifiedVaries(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	mux := http.NewServeMux()
	api.SetRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/where/agencies-with-coverage.json", nil)
	req.Header.Set("X-API-Key", "TEST")
	req.Header.Set("If-None-Match", "*")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotModified, rec.Code)
	assert.Equal(t, []string{"X-API-Key"}, rec.Header().Values("Vary"))
}

func TestRateLimitMiddleware_ExemptsKeyInHeader(t *testing.T) {
	middleware := NewRateLimitMiddleware(1, time.Second, []string{"exempt"}, clock.RealClock{})
	handler := middleware.Handler()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	get := func(target, headerKey string) int {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-API-Key", headerKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	for range 3 {
		assert.Equal(t, http.StatusOK, get("/", "exempt"))
	}
	assert.Equal(t, http.StatusOK, get("/", "other"))
	assert.Equal(t, http.StatusTooManyRequests, get("/", "other"))
	assert.Equal(t, http.StatusTooManyRequests, get("/?key=other", "exempt"), "the key parameter wins over an exempt header")
}
