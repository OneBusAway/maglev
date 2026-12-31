package gtfs

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
)

// feedPlanningNoService builds a small GTFS zip whose only calendar row is the one in
// calendarRows, and whose single trip uses serviceID. An inverted row, whose end date
// precedes its start date, plans no operating date at all.
func feedPlanningNoService(t *testing.T, calendarRows, serviceID string) []byte {
	t.Helper()
	files := map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" + calendarRows,
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr," + serviceID + ",t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range files {
		out, err := w.Create(name)
		require.NoError(t, err)
		_, err = out.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// writeFeed writes feed under dir and returns its path.
func writeFeed(t *testing.T, dir, name string, feed []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, feed, 0o644))
	return path
}

// A first import has no stored feed to protect and nothing to fall back on, so a feed
// whose only service plans no operating date loads the way it does on main.
func TestInit_FirstImportOfAFeedThatPlansNoServiceLoads(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := writeFeed(t, dir, "bad.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))

	manager, err := InitGTFSManager(ctx, Config{
		GtfsURL:      path,
		GTFSDataPath: filepath.Join(dir, "gtfs.db"),
		Env:          appconf.Development,
	})
	require.NoError(t, err, "a first import has no stored feed to protect")
	defer manager.Shutdown(context.Background())

	agencies, err := manager.GtfsDB.Queries.ListAgencies(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, agencies, "the first import stored the feed")
}

// A refresh does have one: the same feed arriving over a stored schedule is refused, and
// the stored feed keeps serving.
func TestReload_RefusesARefreshThatPlansNoService(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	good := writeFeed(t, dir, "good.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	manager, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: filepath.Join(dir, "gtfs.db"),
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	defer manager.Shutdown(context.Background())

	agencies, err := manager.GtfsDB.Queries.ListAgencies(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, agencies)

	bad := writeFeed(t, dir, "bad.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	manager.SetGtfsURL(bad)

	_, err = manager.ReloadStatic(ctx)
	require.ErrorContains(t, err, "plan no service", "a refresh that plans no service is refused")

	ids, err := manager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")
	assert.NotContains(t, ids, "bad")
}

// A refused replacement is refused for its content, so a restart with one configured must
// not take the API down: the stored schedule keeps serving and the refusal is logged.
func TestInitGTFSManager_RestartServesTheStoredScheduleWhenTheConfiguredFeedIsRefused(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	first, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	ids, err := first.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")
	require.NoError(t, first.Shutdown(ctx))

	logs := captureStructuredLogOutput(t)

	bad := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	second, err := InitGTFSManager(ctx, Config{
		GtfsURL:      bad,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err, "a refused replacement must not stop the API from starting")
	defer second.Shutdown(context.Background())

	ids, err = second.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored schedule keeps serving")
	assert.NotContains(t, ids, "bad")

	out := logs.String()
	assert.Contains(t, out, `"level":"ERROR"`, "the refusal is logged as an error")
	assert.Contains(t, out, "serving the stored schedule", "the refusal is logged")
	assert.Contains(t, out, "plan no service", "the log names what was refused")
	assert.NotEmpty(t, second.FirstStaticAgencyID(), "the stored feed is published, not left empty")
	assert.NotEmpty(t, second.GetRegionBounds(), "the stored region bounds are published")
	latest, known := second.LatestTripDeparture()
	assert.True(t, known, "the stored departure bound is published")
	assert.Greater(t, latest, time.Duration(0))
}

// A refused replacement over HTTP is not retried: the fetch happens once, and the stored
// schedule is published with its region and departure bounds. A local file cannot show
// this, because a local source gets a single attempt either way.
func TestInitGTFSManager_RestartServesTheStoredScheduleOverHTTPWithoutRetrying(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good")
	bad := feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad")

	var mu sync.Mutex
	served := good
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		body := served
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	config := Config{
		GtfsURL:        server.URL + "/feed.zip",
		GTFSDataPath:   dbPath,
		Env:            appconf.Development,
		StartupRetries: []time.Duration{time.Millisecond, time.Millisecond},
	}

	first, err := InitGTFSManager(ctx, config)
	require.NoError(t, err)
	require.NoError(t, first.Shutdown(ctx))

	mu.Lock()
	served = bad
	requests = 0
	mu.Unlock()

	second, err := InitGTFSManager(ctx, config)
	require.NoError(t, err)
	defer second.Shutdown(context.Background())

	mu.Lock()
	fetches := requests
	mu.Unlock()
	assert.Equal(t, 1, fetches, "a refused replacement is fetched once, not retried")

	ids, err := second.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored schedule keeps serving")
	assert.NotEmpty(t, second.GetRegionBounds(), "the stored region bounds are published")
	latest, known := second.LatestTripDeparture()
	assert.True(t, known, "the stored departure bound is published")
	assert.Greater(t, latest, time.Duration(0))
}

// Serving the stored schedule is only honest when its publication inputs can be read. A
// stored database that cannot be read must stop startup with the reason, not publish an
// empty schedule and report ready.
func TestInitGTFSManager_RestartFailsWhenTheStoredScheduleCannotBeRead(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	first, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err)

	require.NoError(t, first.Shutdown(ctx))

	// Leave the import metadata in place, so startup still takes the fallback, and empty the
	// stop table, so the stored schedule has no region bounds to publish.
	raw, err := sql.Open(gtfsdb.DriverName, gtfsdb.DSN(dbPath))
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	_, err = raw.ExecContext(ctx, "PRAGMA foreign_keys=OFF")
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, "DELETE FROM stops")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	logs := captureStructuredLogOutput(t)

	bad := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	_, err = InitGTFSManager(ctx, Config{
		GtfsURL:      bad,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.Error(t, err, "an unreadable stored schedule must not be served as if healthy")
	assert.Contains(t, err.Error(), "serving the stored schedule")
	assert.Contains(t, err.Error(), "region bounds")

	out := logs.String()
	assert.Contains(t, out, `"level":"ERROR"`, "the failure is logged as an error")
	assert.Contains(t, out, "cannot serve the stored schedule")
}

// The departure bound is required on the startup path for the same reason: an unknown bound
// sends every arrivals request to a per-stop lookup, and startup publishes once with no
// later reload to correct it.
func TestInitGTFSManager_RestartFailsWhenTheStoredDepartureBoundCannotBeRead(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	first, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	require.NoError(t, first.Shutdown(ctx))

	// Leave the import metadata, the stops and the agencies in place, so startup reaches the
	// departure read, and rename the column it reads so only that lookup fails.
	raw, err := sql.Open(gtfsdb.DriverName, gtfsdb.DSN(dbPath))
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	_, err = raw.ExecContext(ctx, "ALTER TABLE trips RENAME COLUMN max_departure_time TO renamed_max_departure_time")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	logs := captureStructuredLogOutput(t)

	bad := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	_, err = InitGTFSManager(ctx, Config{
		GtfsURL:      bad,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.Error(t, err, "an unreadable departure bound must not be served as if healthy")
	assert.Contains(t, err.Error(), "serving the stored schedule")
	assert.Contains(t, err.Error(), "latest trip departure")

	out := logs.String()
	assert.Contains(t, out, `"level":"ERROR"`, "the failure is logged as an error")
	assert.Contains(t, out, "cannot serve the stored schedule")
}

// Only a refusal is served from the stored schedule. A configured feed that cannot be
// parsed is still a startup failure, so a broken source cannot pass for a refused one.
func TestInitGTFSManager_RestartStillFailsWhenTheConfiguredFeedCannotBeParsed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := writeFeed(t, dir, "feed.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	first, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	require.NoError(t, first.Shutdown(ctx))

	corrupt := filepath.Join(dir, "feed.zip")
	require.NoError(t, os.WriteFile(corrupt, []byte("not a zip"), 0o644))

	_, err = InitGTFSManager(ctx, Config{
		GtfsURL:      corrupt,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.Error(t, err, "a feed that cannot be parsed is not a refused replacement")
}

// The stored schedule may be another agency's when it came from another source, so a
// refused feed must not start the API with it.
func TestInitGTFSManager_RestartFailsWhenTheStoredScheduleCameFromAnotherSource(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gtfs.db")
	good := writeFeed(t, dir, "good.zip", feedPlanningNoService(t, "good,1,1,1,1,1,0,0,20240101,20251231\n", "good"))

	first, err := InitGTFSManager(ctx, Config{
		GtfsURL:      good,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.NoError(t, err)
	require.NoError(t, first.Shutdown(ctx))

	bad := writeFeed(t, dir, "bad.zip", feedPlanningNoService(t, "bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	_, err = InitGTFSManager(ctx, Config{
		GtfsURL:      bad,
		GTFSDataPath: dbPath,
		Env:          appconf.Development,
	})
	require.ErrorIs(t, err, gtfsdb.ErrRefreshRefused)
}
