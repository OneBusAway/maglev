package gtfs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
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

// A caller timeout must not become the permanent result of the manager's
// shutdown operation. Once the worker exits, another caller can wait again
// and observe successful cleanup.
func TestShutdownCanBeWaitedAgainAfterTimeout(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	blocked := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocked) }) }
	t.Cleanup(release)

	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-blocked
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	first := manager.Shutdown(ctx)
	if !errors.Is(first, context.DeadlineExceeded) {
		t.Fatalf("first Shutdown error = %v, want context deadline exceeded", first)
	}

	// Let the worker exit after the first caller has stopped waiting.
	release()

	secondCtx, secondCancel := context.WithTimeout(context.Background(), time.Second)
	defer secondCancel()
	if err := manager.Shutdown(secondCtx); err != nil {
		t.Fatalf("second Shutdown returned %v, want nil after cleanup completes", err)
	}
}

// A caller waiting indefinitely must not prevent another caller from
// respecting its own deadline.
func TestShutdownCallersHaveIndependentContexts(t *testing.T) {
	manager := &Manager{shutdownChan: make(chan struct{})}

	blocked := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocked) }) }
	t.Cleanup(release)

	manager.wg.Add(1)
	go func() {
		defer manager.wg.Done()
		<-blocked
	}()

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- manager.Shutdown(context.Background())
	}()

	// Receiving from shutdownChan proves the first caller has initiated
	// shutdown before the second caller starts waiting.
	select {
	case <-manager.shutdownChan:
	case <-time.After(time.Second):
		t.Fatal("first caller did not initiate shutdown")
	}

	secondCtx, secondCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer secondCancel()
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- manager.Shutdown(secondCtx)
	}()

	select {
	case err := <-secondDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second Shutdown error = %v, want context deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second caller was blocked by the first caller")
	}

	// Cleanup is independent of both callers' waits.
	release()
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Shutdown returned %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first caller did not observe shutdown completion")
	}

	if err := manager.Shutdown(context.Background()); err != nil {
		t.Fatalf("subsequent Shutdown returned %v, want nil", err)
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
