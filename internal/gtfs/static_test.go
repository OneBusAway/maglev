package gtfs

import (
	"archive/zip"
	"context"
	"database/sql"
	"log/slog"
	"os"
  "net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/metrics"
	"maglev.onebusaway.org/internal/models"
)

func TestNewGTFSDBConfig_QueryMetricsRecorder(t *testing.T) {
	t.Run("leaves recorder nil when metrics are disabled", func(t *testing.T) {
		dbConfig := newGTFSDBConfig(":memory:", Config{
			Env: appconf.Test,
		})

		assert.Nil(t, dbConfig.QueryMetricsRecorder)
	})

	t.Run("wires recorder when metrics are enabled", func(t *testing.T) {
		m := metrics.New()
		dbConfig := newGTFSDBConfig(":memory:", Config{
			Env:     appconf.Test,
			Metrics: m,
		})

		assert.Same(t, m, dbConfig.QueryMetricsRecorder)
	})
}

// logMessageCounter is a slog.Handler that counts records by message.
type logMessageCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (c *logMessageCounter) Enabled(context.Context, slog.Level) bool { return true }
func (c *logMessageCounter) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *logMessageCounter) WithGroup(string) slog.Handler            { return c }
func (c *logMessageCounter) Handle(_ context.Context, record slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[record.Message]++
	return nil
}

func (c *logMessageCounter) count(message string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[message]
}

// countLogMessages routes the default logger to a counter for the rest of the
// test.
func countLogMessages(t *testing.T) *logMessageCounter {
	counter := &logMessageCounter{counts: map[string]int{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(counter))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return counter
}

// TestReloadStaticPrecomputesOnlyWhenChanged checks that stop directions are
// precomputed after an import that changed the data, and not after a reload
// that found the same feed.
func TestReloadStaticPrecomputesOnlyWhenChanged(t *testing.T) {
	counter := countLogMessages(t)
	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      models.GetFixturePath(t, "raba.zip"),
		GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"),
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	require.Equal(t, 1, counter.count("precomputing_stop_directions_started"))

	var withDirection int
	require.NoError(t, manager.GtfsDB.DB.QueryRow(`SELECT COUNT(*) FROM stops WHERE direction IS NOT NULL`).Scan(&withDirection))
	assert.Positive(t, withDirection)

	changed, err := manager.ReloadStatic(context.Background())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 1, counter.count("precomputing_stop_directions_started"))
}

// TestReloadStaticUnchangedFeedRefreshesExpiry checks that a reload that finds
// the same feed skips the parse but still recomputes feed_expires_at, so a
// database written by an older build picks up a corrected expiry.
func TestReloadStaticUnchangedFeedRefreshesExpiry(t *testing.T) {
	counter := countLogMessages(t)
	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      models.GetFixturePath(t, "raba.zip"),
		GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"),
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })

	want := manager.FeedExpiresAt(context.Background())
	require.False(t, want.IsZero())
	stale := sql.NullInt64{Int64: want.Add(-24 * time.Hour).Unix(), Valid: true}
	require.NoError(t, manager.GtfsDB.Queries.UpdateFeedExpiresAt(context.Background(), stale))

	changed, err := manager.ReloadStatic(context.Background())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 1, counter.count("gtfs_data_unchanged_skipping_import"))
	assert.Equal(t, want, manager.FeedExpiresAt(context.Background()))
}

// initManagerWithFileDB imports RABA into a database file and returns the
// manager, so a test can then change the database under a reload.
func initManagerWithFileDB(t *testing.T) *Manager {
	t.Helper()
	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      models.GetFixturePath(t, "raba.zip"),
		GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"),
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	return manager
}

// TestReloadStaticUnchangedFeedExpiryFailure checks that a reload of an
// unchanged feed reports a failure to refresh feed_expires_at, and doesn't
// fall back to parsing the feed.
func TestReloadStaticUnchangedFeedExpiryFailure(t *testing.T) {
	counter := countLogMessages(t)
	manager := initManagerWithFileDB(t)
	require.Equal(t, 1, counter.count("parsing_gtfs_data"))

	_, err := manager.GtfsDB.DB.Exec(`UPDATE agencies SET timezone = 'Invalid/Timezone'`)
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(context.Background())
	assert.ErrorContains(t, err, "failed to refresh feed expiry")
	assert.False(t, changed)
	assert.Equal(t, 1, counter.count("parsing_gtfs_data"), "a failed refresh must not parse the feed")
}

// TestReloadStaticSkipIfImportedError checks that a reload reports a failure to
// read import_metadata instead of treating the feed as new.
func TestReloadStaticSkipIfImportedError(t *testing.T) {
	manager := initManagerWithFileDB(t)

	_, err := manager.GtfsDB.DB.Exec(`DROP TABLE import_metadata`)
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(context.Background())
	assert.ErrorContains(t, err, "error checking import metadata")
	assert.False(t, changed)
}

// TestReloadStaticPreservesRegionBoundsOnQueryError checks that when
// GetStopBoundsPerAgency fails during a reload, the previously computed region
// bounds are preserved instead of being overwritten with nil.
func TestReloadStaticPreservesRegionBoundsOnQueryError(t *testing.T) {
	manager := initManagerWithFileDB(t)

	initialBounds := manager.GetRegionBounds()
	require.NotEmpty(t, initialBounds)
	farAway := &LocationParams{Lat: 0, Lon: 0, Radius: 1000}
	require.True(t, manager.CheckIfOutOfBounds(farAway))

	_, err := manager.GtfsDB.DB.Exec(`DROP TABLE stop_times`)
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(context.Background())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, initialBounds, manager.GetRegionBounds())
	assert.True(t, manager.CheckIfOutOfBounds(farAway))
}

// TestReloadStaticClearsRegionBoundsWhenStopsEmpty checks that when the query
// succeeds with zero stop bounds (no error), regionBounds is updated to nil.
func TestReloadStaticClearsRegionBoundsWhenStopsEmpty(t *testing.T) {
	manager := initManagerWithFileDB(t)
	require.NotEmpty(t, manager.GetRegionBounds())

	_, err := manager.GtfsDB.DB.Exec(`DELETE FROM stop_times`)
	require.NoError(t, err)

	changed, err := manager.ReloadStatic(context.Background())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Nil(t, manager.GetRegionBounds())
}

// TestLogFeedExpiryClassifiesFractionalDayExpiry checks that logFeedExpiry
// keeps the fractional part of the days-until-expiry calculation, so a feed
// that expired less than 24 hours ago logs "GTFS feed has expired" (matching
// what healthz and the expiry middleware report), and a feed that is a
// fractional number of days away is not counted into an earlier window.
func TestLogFeedExpiryClassifiesFractionalDayExpiry(t *testing.T) {
	counter := countLogMessages(t)
	testClock := clock.NewMockClock(time.Date(2025, time.June, 15, 0, 0, 0, 0, time.UTC))
	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      models.GetFixturePath(t, "raba.zip"),
		GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"),
		Env:          appconf.Development,
		Clock:        testClock,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })

	messages := []string{
		"GTFS feed has expired",
		"GTFS feed expires in 1 day or less",
		"GTFS feed expires in 3 days or less",
		"GTFS feed expires in 7 days or less",
		"GTFS feed valid",
	}
	snapshot := func() map[string]int {
		counts := make(map[string]int, len(messages))
		for _, message := range messages {
			counts[message] = counter.count(message)
		}
		return counts
	}

	tests := []struct {
		name   string
		offset time.Duration
		want   string
	}{
		{"half a day overdue logs expired", -12 * time.Hour, "GTFS feed has expired"},
		{"half a day ahead logs one day or less", 12 * time.Hour, "GTFS feed expires in 1 day or less"},
		{"one and a half days ahead logs three days or less", 36 * time.Hour, "GTFS feed expires in 3 days or less"},
		{"two and a half days ahead logs three days or less", 60 * time.Hour, "GTFS feed expires in 3 days or less"},
		{"three and a half days ahead logs seven days or less", 84 * time.Hour, "GTFS feed expires in 7 days or less"},
		{"seven and a half days ahead logs valid", 180 * time.Hour, "GTFS feed valid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := snapshot()
			require.NoError(t, manager.GtfsDB.Queries.UpdateFeedExpiresAt(context.Background(),
				sql.NullInt64{Int64: testClock.Now().Add(tt.offset).Unix(), Valid: true}))
			manager.logFeedExpiry(context.Background(), slog.Default())
			after := snapshot()
			for _, message := range messages {
				want := 0
				if message == tt.want {
					want = 1
				}
				assert.Equal(t, before[message]+want, after[message], "expected %q and only it", message)
			}
		})
	}
}

// TestReadLatestTripDepartureUnknownOnQueryError checks that when the lookup
// fails, the bound is unknown, so arrivals fall back to reading each stop's own
// latest departure.
func TestReadLatestTripDepartureUnknownOnQueryError(t *testing.T) {
	manager := initManagerWithFileDB(t)
	require.True(t, manager.readLatestTripDeparture(t.Context(), slog.Default()).known)

	_, err := manager.GtfsDB.DB.Exec(`ALTER TABLE trips RENAME COLUMN max_departure_time TO renamed_max_departure_time`)
	require.NoError(t, err)

	assert.False(t, manager.readLatestTripDeparture(t.Context(), slog.Default()).known)
}

// TestUpdateStaticGTFSConcurrentSetGtfsURL checks that the periodic updater
// handles feed refresh failures while the configured GTFS URL changes concurrently.
func TestUpdateStaticGTFSConcurrentSetGtfsURL(t *testing.T) {
	var requests atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "simulated feed failure", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	manager := initManagerWithFileDB(t)
	manager.config.StaticRefreshInterval = 5 * time.Millisecond
	manager.SetGtfsURL(server.URL)

	manager.wg.Add(1)
	go manager.updateStaticGTFS(context.Background())

	stopURLUpdates := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-stopURLUpdates:
				return
			case <-ticker.C:
				manager.SetGtfsURL(server.URL)
			}
		}
	}()

	t.Cleanup(func() {
		close(stopURLUpdates)
		<-done
	})
	require.Eventually(t, func() bool {
		return requests.Load() >= 5
	}, 5*time.Second, 10*time.Millisecond)
}

func TestReloadStatic_ReplacesTranslationsCache(t *testing.T) {
	zipPath := writeGTFSZip(t, map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A1,Test Agency,https://example.com,Europe/Brussels\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"S1,1,1,1,1,1,1,1,20260101,20261231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"S8815040,Bruxelles-Ouest,50.855,4.321\n" +
			"S8814001,Bruxelles-Central,50.845,4.357\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R1,A1,1,Line 1,3\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"R1,S1,T1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T1,08:00:00,08:00:00,S8815040,1\n" +
			"T1,08:10:00,08:10:00,S8814001,2\n",
		"translations.txt": "table_name,field_name,record_id,record_sub_id,field_value,language,translation\n" +
			"stops,stop_name,S8815040,,,nl,Brussel-West\n",
	})

	manager, err := InitGTFSManager(context.Background(), Config{
		GtfsURL:      zipPath,
		GTFSDataPath: ":memory:",
		Env:          appconf.Test,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })

	staleIDKey := TranslationIDKey{
		TableName: "stops",
		RecordID:  "OLD_STOP",
		SubID:     "",
		Language:  "nl",
	}
	staleCache := newTranslationCache()
	staleCache.IDCache[staleIDKey] = map[string]string{
		"stop_name": "Oude Halte",
	}
	staleCache.Languages["nl"] = struct{}{}
	manager.translationsCache.Store(staleCache)

	_, err = manager.ReloadStatic(context.Background())
	require.NoError(t, err)

	cache := manager.GetTranslations()
	require.NotNil(t, cache)

	assert.NotContains(t, cache.IDCache, staleIDKey, "stale manual translations should be cleared on reload")
	assert.Empty(t, cache.IDCache[staleIDKey]["stop_name"])

	newIDKey := TranslationIDKey{
		TableName: "stops",
		RecordID:  "S8815040",
		SubID:     "",
		Language:  "nl",
	}
	translated, ok := cache.IDCache[newIDKey]
	require.True(t, ok)
	assert.Equal(t, "Brussel-West", translated["stop_name"])
	assert.Contains(t, cache.Languages, "nl")
}

func writeGTFSZip(t *testing.T, files map[string]string) string {
	t.Helper()
	zipPath := filepath.Join(t.TempDir(), "gtfs.zip")

	f, err := os.Create(zipPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return zipPath
}
