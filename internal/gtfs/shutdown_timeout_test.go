package gtfs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/metrics"
)

// A worker that never returns must not be able to block Shutdown forever.
// Before the context was honoured, wg.Wait() held the caller indefinitely.
func TestShutdownReturnsWhenContextExpires(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	blocked := make(chan struct{})
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-blocked // never closed until the assertions are done
	}()
	t.Cleanup(func() { close(blocked) })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := manager.Shutdown(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Shutdown returned nil, want a context error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Errorf("Shutdown took %v, want it bounded by the 50ms context", elapsed)
	}
}

func TestShutdownReturnsNilWhenWorkersFinish(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-manager.shutdownChan
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := manager.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown returned %v, want nil when workers exit in time", err)
	}
}

// shutdownOnce means only the first call does the work; later calls must
// still be safe to make.
func TestShutdownIsIdempotent(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := manager.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown returned %v, want nil", err)
	}
	if err := manager.Shutdown(ctx); err != nil {
		t.Errorf("second Shutdown returned %v, want nil", err)
	}
}

// The first call's failure has to survive. shutdownOnce means later calls skip
// the work, so an error held in a per-call local was reported once and then
// silently became nil for every caller after it.
func TestShutdownRepeatsTheFirstError(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	blocked := make(chan struct{})
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-blocked
	}()
	t.Cleanup(func() { close(blocked) })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	first := manager.Shutdown(ctx)
	if first == nil {
		t.Fatal("first Shutdown returned nil, want a context error")
	}

	second := manager.Shutdown(context.Background())
	if second == nil {
		t.Fatal("second Shutdown returned nil, want the first call's error")
	}
	if !errors.Is(second, context.DeadlineExceeded) {
		t.Errorf("second Shutdown error = %v, want it to wrap context.DeadlineExceeded", second)
	}
	if first.Error() != second.Error() {
		t.Errorf("second Shutdown error = %q, want the same as the first %q", second, first)
	}
}

// A worker still running when Shutdown times out keeps a usable database, and
// the database closes once that worker exits.
func TestShutdownClosesDatabaseAfterWorkersExit(t *testing.T) {
	client, err := gtfsdb.NewClient(gtfsdb.Config{DBPath: ":memory:", Env: appconf.Test})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	manager := &Manager{shutdownChan: make(chan struct{}), GtfsDB: client}

	release := make(chan struct{})
	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-release
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := manager.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want it to wrap context.DeadlineExceeded", err)
	}

	for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if err := client.DB.PingContext(context.Background()); err != nil {
			t.Fatalf("database closed while a worker was still running: %v", err)
		}
	}
	close(release)

	deadline := time.Now().Add(time.Second)
	for {
		pingErr := client.DB.PingContext(context.Background())
		if pingErr != nil && strings.Contains(pingErr.Error(), "database is closed") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("database still open after the worker exited, ping error = %v", pingErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Shutdown must cancel an in-flight pollFeed HTTP request rather than waiting
// for the per-tick 15s context or 10s HTTP client timeout to expire.
func TestShutdownCancelsInFlightRealtimeFetch(t *testing.T) {
	testDataPath, err := filepath.Abs(filepath.Join("..", "..", "testdata", "raba.zip"))
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}

	emptyFeed, err := proto.Marshal(&gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
	})
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}

	var reqCount atomic.Int32
	fetchStarted := make(chan struct{})
	var fetchOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqCount.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(emptyFeed)
			return
		}
		fetchOnce.Do(func() { close(fetchStarted) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		server.Close()
	})

	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      testDataPath,
		GTFSDataPath: ":memory:",
		Env:          appconf.Test,
		RTFeeds: []RTFeedConfig{
			{
				ID:              "slow-feed",
				TripUpdatesURL:  server.URL,
				RefreshInterval: 1,
				Enabled:         true,
			},
		},
	})
	if err != nil {
		t.Fatalf("InitGTFSManager: %v", err)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		_ = manager.Shutdown(context.Background())
		manager.wg.Wait()
	})

	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pollFeed to start in-flight request")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = manager.Shutdown(shutdownCtx)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Shutdown returned %v after %v, want nil (in-flight realtime fetch should be cancelled)", err, elapsed)
	}
}

func TestShutdownCancelNilAndConfigured(t *testing.T) {
	direct := &Manager{shutdownChan: make(chan struct{})}
	if err := direct.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown on zero-context Manager returned %v, want nil", err)
	}

	workerCtx, shutdownCancel := context.WithCancel(context.Background())
	managed := &Manager{
		shutdownChan:   make(chan struct{}),
		shutdownCancel: shutdownCancel,
	}
	if workerCtx.Err() != nil {
		t.Fatalf("workerCtx.Err() before Shutdown = %v, want nil", workerCtx.Err())
	}
	if err := managed.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown returned %v, want nil", err)
	}
	if !errors.Is(workerCtx.Err(), context.Canceled) {
		t.Errorf("workerCtx.Err() after Shutdown = %v, want context.Canceled", workerCtx.Err())
	}
}

func TestPollFeedTickShutdownCancellation(t *testing.T) {
	t.Run("canceled workerCtx skips failure logging, backoff, and error metric", func(t *testing.T) {
		fetchStarted := make(chan struct{})
		var fetchOnce sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetchOnce.Do(func() { close(fetchStarted) })
			<-r.Context().Done()
		}))
		defer server.Close()

		m := metrics.New()
		manager := &Manager{
			shutdownChan: make(chan struct{}),
			Metrics:      m,
		}
		feedCfg := RTFeedConfig{
			ID:             "slow-feed",
			TripUpdatesURL: server.URL,
			Enabled:        true,
		}
		state := &feedPollState{
			baseInterval:        30 * time.Second,
			maxInterval:         5 * time.Minute,
			lastSuccessfulFetch: time.Now(),
		}

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		workerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-fetchStarted
			cancel()
		}()

		next := manager.pollFeedTick(workerCtx, feedCfg, logger, state)
		if next != state.baseInterval {
			t.Errorf("pollFeedTick returned %v, want baseInterval %v", next, state.baseInterval)
		}
		if state.consecutiveErrors != 0 {
			t.Errorf("consecutiveErrors = %d, want 0", state.consecutiveErrors)
		}
		if got := testutil.ToFloat64(m.FeedConsecutiveErrors.WithLabelValues(feedCfg.ID)); got != 0 {
			t.Errorf("FeedConsecutiveErrors = %v, want 0", got)
		}
		logs := logBuf.String()
		if strings.Contains(logs, `"level":"ERROR"`) {
			t.Errorf("unexpected ERROR log on shutdown cancellation: %s", logs)
		}
		if strings.Contains(logs, "feed update failed, applying backoff") {
			t.Errorf("unexpected backoff warning on shutdown cancellation: %s", logs)
		}
	})

	t.Run("feed HTTP error still logs error, applies backoff, and bumps metric", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream down", http.StatusInternalServerError)
		}))
		defer server.Close()

		m := metrics.New()
		manager := &Manager{
			shutdownChan: make(chan struct{}),
			Metrics:      m,
		}
		feedCfg := RTFeedConfig{
			ID:             "failing-feed",
			TripUpdatesURL: server.URL,
			Enabled:        true,
		}
		state := &feedPollState{
			baseInterval:        30 * time.Second,
			maxInterval:         5 * time.Minute,
			lastSuccessfulFetch: time.Now(),
		}

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		manager.pollFeedTick(context.Background(), feedCfg, logger, state)
		if state.consecutiveErrors != 1 {
			t.Errorf("consecutiveErrors = %d, want 1", state.consecutiveErrors)
		}
		if got := testutil.ToFloat64(m.FeedConsecutiveErrors.WithLabelValues(feedCfg.ID)); got != 1 {
			t.Errorf("FeedConsecutiveErrors = %v, want 1", got)
		}
		logs := logBuf.String()
		if !strings.Contains(logs, `"level":"ERROR"`) {
			t.Errorf("expected ERROR log on HTTP failure, got: %s", logs)
		}
		if !strings.Contains(logs, "feed update failed, applying backoff") {
			t.Errorf("expected backoff warning on HTTP failure, got: %s", logs)
		}
	})
}
