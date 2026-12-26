package gtfs

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
