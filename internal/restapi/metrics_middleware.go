package restapi

import (
	"net/http"
	"strconv"
	"time"

	"maglev.onebusaway.org/internal/metrics"
)

// otherMethodLabel is the metrics label for any request method outside
// standardMethods.
const otherMethodLabel = "OTHER"

// standardMethods are the request methods recorded under their own metrics
// label. Go's server accepts any token as a method, so labeling raw methods
// would let a client create unbounded Prometheus series.
var standardMethods = map[string]bool{
	http.MethodGet:     true,
	http.MethodHead:    true,
	http.MethodPost:    true,
	http.MethodPut:     true,
	http.MethodPatch:   true,
	http.MethodDelete:  true,
	http.MethodConnect: true,
	http.MethodOptions: true,
	http.MethodTrace:   true,
}

// methodLabel returns the request method as a metrics label, or
// otherMethodLabel for a non-standard method.
func methodLabel(method string) string {
	if standardMethods[method] {
		return method
	}
	return otherMethodLabel
}

// MetricsHandler returns middleware that records HTTP metrics.
// If m is nil, returns a pass-through middleware that does nothing.
func MetricsHandler(m *metrics.Metrics) func(http.Handler) http.Handler {
	// Return no-op middleware if metrics is nil
	if m == nil {
		return func(next http.Handler) http.Handler {
			return next
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Wrap response writer to capture status code
			wrapped := newStatusCapturingWriter(w)

			next.ServeHTTP(wrapped, r)

			// Use r.Pattern for path (Go 1.22+) to avoid cardinality issues
			path := r.Pattern
			if path == "" {
				path = "unmatched"
			}

			duration := time.Since(start).Seconds()
			status := strconv.Itoa(wrapped.statusCode)
			method := methodLabel(r.Method)

			m.HTTPRequestsTotal.WithLabelValues(method, path, status).Inc()
			m.HTTPRequestDuration.WithLabelValues(method, path).Observe(duration)
		})
	}
}
