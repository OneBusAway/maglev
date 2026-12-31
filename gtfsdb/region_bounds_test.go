package gtfsdb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

// regionBoundsFeed is a two-agency feed. agency_1 serves stops 1 and 2, whose
// coordinates have more than seven decimals, so the stored bounds show the
// rounding. agency_2 serves stops 3 and 5. Stop 4 is served by no trip, so it
// must not widen any agency's bounds.
func regionBoundsFeed() map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nagency_1,One,http://example.com,America/Los_Angeles\nagency_2,Two,http://example.org,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_type\nroute_1,agency_1,R1,3\nroute_2,agency_2,R2,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nservice_1,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nstop_1,One,47.123456789,-122.987654321\nstop_2,Two,48,-121\nstop_3,Three,10,20\nstop_4,Unserved,0,0\nstop_5,Five,12,22\n",
		"trips.txt":      "route_id,service_id,trip_id\nroute_1,service_1,trip_1\nroute_2,service_1,trip_2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\ntrip_1,06:00:00,06:00:00,stop_1,1\ntrip_1,06:10:00,06:10:00,stop_2,2\ntrip_2,07:00:00,07:00:00,stop_3,1\ntrip_2,07:10:00,07:10:00,stop_5,2\n",
	}
}

// singleAgencyFeed is a changed version of regionBoundsFeed: agency_2 is gone
// and agency_1 serves different stops.
func singleAgencyFeed() map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nagency_1,One,http://example.com,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_type\nroute_1,agency_1,R1,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nservice_1,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nstop_5,Five,30,40\nstop_6,Six,32,44\n",
		"trips.txt":      "route_id,service_id,trip_id\nroute_1,service_1,trip_1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\ntrip_1,06:00:00,06:00:00,stop_5,1\ntrip_1,06:10:00,06:10:00,stop_6,2\n",
	}
}

var regionBoundsFeedRows = []AgencyRegionBound{
	{AgencyID: "agency_1", Lat: 47.5617284, Lon: -121.9938272, LatSpan: 0.8765432, LonSpan: 1.9876543},
	{AgencyID: "agency_2", Lat: 11, Lon: 21, LatSpan: 2, LonSpan: 2},
}

func storeFeed(t *testing.T, client *Client, files map[string]string, source string) error {
	t.Helper()
	parsed, err := ParseGtfsData(writeGTFSZip(t, files), source)
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), parsed)
	return err
}

func newRegionBoundsClient(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func listRegionBounds(t *testing.T, client *Client) []AgencyRegionBound {
	t.Helper()
	rows, err := client.Queries.ListAgencyRegionBounds(context.Background())
	require.NoError(t, err)
	return rows
}

func TestStoreGtfsData_StoresAgencyRegionBounds(t *testing.T) {
	client := newRegionBoundsClient(t)
	require.NoError(t, storeFeed(t, client, regionBoundsFeed(), "feed-a"))

	assert.Equal(t, regionBoundsFeedRows, listRegionBounds(t, client))
}

// TestStoreGtfsData_SharedStopWidensEveryServingAgency has agency_2 also stop at
// agency_1's stop_2, twice. The stop must count for both agencies.
func TestStoreGtfsData_SharedStopWidensEveryServingAgency(t *testing.T) {
	feed := regionBoundsFeed()
	feed["stop_times.txt"] += "trip_2,07:20:00,07:20:00,stop_2,3\ntrip_2,07:30:00,07:30:00,stop_2,4\n"
	client := newRegionBoundsClient(t)
	require.NoError(t, storeFeed(t, client, feed, "feed-a"))

	assert.Equal(t, []AgencyRegionBound{
		regionBoundsFeedRows[0],
		{AgencyID: "agency_2", Lat: 29, Lon: -49.5, LatSpan: 38, LonSpan: 143},
	}, listRegionBounds(t, client))
}

// TestRegionBoundsUpgradeReimportsAnUnchangedFeed upgrades a version 6 database,
// which has no bounds table, and loads the same feed again. Skipping that import
// would leave the table empty, which looks like a feed with no coverage.
func TestRegionBoundsUpgradeReimportsAnUnchangedFeed(t *testing.T) {
	ctx := t.Context()
	client := newRegionBoundsClient(t)
	feed := writeGTFSZip(t, regionBoundsFeed())
	store := func() bool {
		parsed, err := ParseGtfsData(feed, "feed-a")
		require.NoError(t, err)
		changed, err := client.StoreGtfsData(ctx, parsed)
		require.NoError(t, err)
		return changed
	}
	require.True(t, store())
	require.False(t, store(), "without an upgrade the same feed is skipped")

	_, err := client.DB.ExecContext(ctx, "DROP TABLE agency_region_bounds; PRAGMA user_version = 6")
	require.NoError(t, err)
	require.NoError(t, performDatabaseMigration(ctx, client.DB))
	require.Empty(t, listRegionBounds(t, client))

	require.True(t, store())
	assert.Equal(t, regionBoundsFeedRows, listRegionBounds(t, client))
}

func TestStoreGtfsData_ReplacesAgencyRegionBoundsOnChangedFeed(t *testing.T) {
	client := newRegionBoundsClient(t)
	require.NoError(t, storeFeed(t, client, regionBoundsFeed(), "feed-a"))
	require.NoError(t, storeFeed(t, client, singleAgencyFeed(), "feed-b"))

	assert.Equal(t, []AgencyRegionBound{
		{AgencyID: "agency_1", Lat: 31, Lon: 42, LatSpan: 2, LonSpan: 4},
	}, listRegionBounds(t, client), "agency_2's row must be removed and agency_1's replaced")
}

// TestBuildAgencyRegionBounds_ClearsRowsWhenNoStopIsServed covers a rebuild that finds
// no served stops. Import validation rejects such a feed, so the stop times are deleted
// directly to reach the empty aggregate.
func TestBuildAgencyRegionBounds_ClearsRowsWhenNoStopIsServed(t *testing.T) {
	ctx := context.Background()
	client := newRegionBoundsClient(t)
	require.NoError(t, storeFeed(t, client, regionBoundsFeed(), "feed-a"))

	_, err := client.DB.ExecContext(ctx, "DELETE FROM stop_times")
	require.NoError(t, err)
	require.NoError(t, buildStopIndexes(ctx, client.Queries))
	require.NoError(t, buildAgencyRegionBounds(ctx, client.Queries))

	assert.Empty(t, listRegionBounds(t, client))
}

// TestStoreGtfsData_FailedRegionBoundsWriteRollsBackImport checks that a failure to
// write the bounds fails the whole import, so the database keeps the old feed with its
// old bounds instead of new stops with old bounds.
func TestStoreGtfsData_FailedRegionBoundsWriteRollsBackImport(t *testing.T) {
	ctx := context.Background()
	client := newRegionBoundsClient(t)
	require.NoError(t, storeFeed(t, client, regionBoundsFeed(), "feed-a"))

	_, err := client.DB.ExecContext(ctx, `
		CREATE TRIGGER fail_region_bounds BEFORE INSERT ON agency_region_bounds
		BEGIN SELECT RAISE(ABORT, 'region bounds write failed'); END`)
	require.NoError(t, err)

	err = storeFeed(t, client, singleAgencyFeed(), "feed-b")
	require.ErrorContains(t, err, "region bounds write failed")

	_, err = client.DB.ExecContext(ctx, `DROP TRIGGER fail_region_bounds`)
	require.NoError(t, err)

	metadata, err := client.Queries.GetImportMetadata(ctx)
	require.NoError(t, err)
	assert.Equal(t, "feed-a", metadata.FileSource)
	_, err = client.Queries.GetStop(ctx, "stop_1")
	require.NoError(t, err, "the old feed's stops must survive the failed import")
	assert.Equal(t, regionBoundsFeedRows, listRegionBounds(t, client))
}
