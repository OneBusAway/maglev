package restapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
)

// DefaultAdmissionQueueTimeout is how long an API request waits for an
// in-flight slot when admission control is enabled without an explicit wait.
const DefaultAdmissionQueueTimeout = 50 * time.Millisecond

// AdmissionControl bounds API concurrency and sheds excess requests with 503
// instead of letting a queue grow without limit.
type AdmissionControl struct {
	slots        chan struct{}
	maxQueued    int
	queueTimeout time.Duration
	queued       atomic.Int64
	clock        clock.Clock
}

// NewAdmissionControl returns middleware state for maxInFlight concurrent API
// requests and at most maxQueued requests waiting up to queueTimeout for a
// slot. maxInFlight <= 0 disables admission control and returns nil.
func NewAdmissionControl(maxInFlight, maxQueued int, queueTimeout time.Duration, clk clock.Clock) *AdmissionControl {
	if maxInFlight <= 0 {
		return nil
	}
	if maxQueued < 0 {
		maxQueued = 0
	}
	if queueTimeout <= 0 {
		queueTimeout = DefaultAdmissionQueueTimeout
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &AdmissionControl{
		slots:        make(chan struct{}, maxInFlight),
		maxQueued:    maxQueued,
		queueTimeout: queueTimeout,
		clock:        clk,
	}
}

// Middleware wraps next with admission control for /api/ paths. Health checks,
// metrics, and UI routes bypass it even while API capacity is saturated.
func (ac *AdmissionControl) Middleware(next http.Handler) http.Handler {
	if ac == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}

		select {
		case ac.slots <- struct{}{}:
			defer func() { <-ac.slots }()
			next.ServeHTTP(w, r)
			return
		default:
		}

		if ac.maxQueued == 0 {
			ac.writeOverloaded(w, r)
			return
		}
		if ac.queued.Add(1) > int64(ac.maxQueued) {
			ac.queued.Add(-1)
			ac.writeOverloaded(w, r)
			return
		}

		timer := time.NewTimer(ac.queueTimeout)
		defer timer.Stop()

		select {
		case ac.slots <- struct{}{}:
			// The request has left the queue before it starts running, so later
			// arrivals can wait behind it even while it still holds a slot.
			ac.queued.Add(-1)
			// The slot and the timeout/cancellation can be ready together.
			// Recheck before entering the handler so an expired or canceled
			// waiter never runs or keeps a slot.
			if r.Context().Err() != nil {
				<-ac.slots
				w.WriteHeader(statusClientClosedRequest)
				return
			}
			if !timer.Stop() {
				<-ac.slots
				ac.writeOverloaded(w, r)
				return
			}
			defer func() { <-ac.slots }()
			next.ServeHTTP(w, r)
		case <-timer.C:
			ac.queued.Add(-1)
			ac.writeOverloaded(w, r)
		case <-r.Context().Done():
			ac.queued.Add(-1)
			// The client is gone; do not occupy a slot or write a response body.
			w.WriteHeader(statusClientClosedRequest)
		}
	})
}

const statusClientClosedRequest = 499

func (ac *AdmissionControl) writeOverloaded(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(int(admissionRetryAfter.Seconds())))
	w.WriteHeader(http.StatusServiceUnavailable)

	errorResponse := map[string]any{
		"code": http.StatusServiceUnavailable,
		"text": "Service temporarily overloaded. Please try again later.",
		"data": map[string]any{
			"entry": nil,
			"references": map[string]any{
				"agencies":  []any{},
				"routes":    []any{},
				"stops":     []any{},
				"trips":     []any{},
				"stopTimes": []any{},
			},
		},
		"currentTime": ac.clock.Now().UnixMilli(),
		"version":     models.APIVersion,
	}
	if err := json.NewEncoder(w).Encode(errorResponse); err != nil {
		reqLogger := logging.ForComponent(r.Context(), "admission_middleware")
		logging.LogError(reqLogger, "failed to encode admission control response", err)
	}
}

const admissionRetryAfter = time.Second

// WithAdmissionControl wraps h with admission control when enabled, returning
// h unchanged when ac is nil.
func WithAdmissionControl(ac *AdmissionControl, h http.Handler) http.Handler {
	if ac == nil {
		return h
	}
	return ac.Middleware(h)
}
