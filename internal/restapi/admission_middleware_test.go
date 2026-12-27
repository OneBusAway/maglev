package restapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

func TestAdmissionControlDisabled(t *testing.T) {
	ac := NewAdmissionControl(0, 10, time.Second, nil)
	assert.Nil(t, ac)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	WithAdmissionControl(ac, next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestAdmissionControlRejectsWhenFullAndQueueIsZero(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	ac := NewAdmissionControl(1, 0, time.Second, clock.NewMockClock(time.Unix(1700000000, 0)))
	handler := ac.Middleware(next)

	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-entered

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	assert.Equal(t, float64(http.StatusServiceUnavailable), payload["code"])
	assert.NotEmpty(t, payload["text"])
	assert.NotEmpty(t, payload["currentTime"])

	close(release)
	<-done
}

func TestAdmissionControlQueuesUntilSlotFrees(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	ac := NewAdmissionControl(1, 1, time.Second, nil)
	handler := ac.Middleware(next)

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	<-entered

	secondDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
		secondDone <- rec
	}()
	require.Eventually(t, func() bool { return ac.queued.Load() == 1 }, time.Second, time.Millisecond)

	close(release)
	<-firstDone
	rec := <-secondDone
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Zero(t, ac.queued.Load())
}

func TestAdmissionControlReleasesQueueCountBeforeHandlerRuns(t *testing.T) {
	firstEntered := make(chan struct{}, 1)
	secondEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var calls atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			firstEntered <- struct{}{}
			<-releaseFirst
		case 2:
			secondEntered <- struct{}{}
			<-releaseSecond
		}
		w.WriteHeader(http.StatusOK)
	})
	ac := NewAdmissionControl(1, 1, time.Second, nil)
	handler := ac.Middleware(next)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	<-firstEntered

	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	require.Eventually(t, func() bool { return ac.queued.Load() == 1 }, time.Second, time.Millisecond)

	close(releaseFirst)
	<-secondEntered
	assert.Zero(t, ac.queued.Load(), "an admitted request must not keep counting against the queue while it runs")

	close(releaseSecond)
	wg.Wait()
	assert.Zero(t, ac.queued.Load())
}

func TestAdmissionControlRejectsWhenQueueFull(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
	})
	ac := NewAdmissionControl(1, 1, time.Second, nil)
	handler := ac.Middleware(next)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	<-entered

	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	require.Eventually(t, func() bool { return ac.queued.Load() == 1 }, time.Second, time.Millisecond)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	close(release)
	wg.Wait()
	assert.Zero(t, ac.queued.Load())
}

func TestAdmissionControlQueueTimeoutSheds(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
	})
	ac := NewAdmissionControl(1, 8, 20*time.Millisecond, nil)
	handler := ac.Middleware(next)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	<-entered

	rec := httptest.NewRecorder()
	start := time.Now()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	elapsed := time.Since(start)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.GreaterOrEqual(t, elapsed, 15*time.Millisecond)
	assert.Less(t, elapsed, time.Second)
	assert.Zero(t, ac.queued.Load())

	close(release)
	wg.Wait()
}

func TestAdmissionControlBypassesNonAPIPaths(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	ac := NewAdmissionControl(1, 0, time.Second, nil)
	// Occupy the only slot through a direct send so /api/ requests shed.
	ac.slots <- struct{}{}
	defer func() { <-ac.slots }()

	handler := ac.Middleware(next)
	for _, path := range []string{"/healthz", "/metrics", "/"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusOK, rec.Code, path)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestAdmissionControlCanceledWaiterDoesNotLeakSlot(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	ac := NewAdmissionControl(1, 1, time.Second, nil)
	handler := ac.Middleware(next)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	canceledDone := make(chan struct{})
	go func() {
		defer close(canceledDone)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil).WithContext(ctx))
	}()
	require.Eventually(t, func() bool { return ac.queued.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	<-canceledDone
	assert.Zero(t, ac.queued.Load())

	close(release)
	wg.Wait()
	// A fresh request must acquire the slot after all earlier work finishes.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/where/config.json", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
}
