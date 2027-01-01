package gtfsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/nulls"
)

func tripHeadsignFeed(t *testing.T) []byte {
	return writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA,Agency,https://a.example,UTC\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS,1,1,1,1,1,1,1,20260101,20271231\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nlong,A,1,Mall - Station,3\nshort,A,2,,3\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\na,Mall,47.60,-122.30\nb,Station,47.61,-122.30\n",
		"trips.txt":    "route_id,service_id,trip_id,trip_headsign\nlong,S,without,\nlong,S,with,Downtown\nshort,S,neither,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"without,08:00:00,08:00:00,a,1\nwithout,08:10:00,08:10:00,b,2\n" +
			"with,09:00:00,09:00:00,a,1\nwith,09:10:00,09:10:00,b,2\n" +
			"neither,10:00:00,10:00:00,a,1\nneither,10:10:00,10:10:00,b,2\n",
	})
}

func assertTripHeadsigns(t *testing.T, client *Client) {
	t.Helper()
	for id, want := range map[string]string{
		"without": "Mall - Station",
		"with":    "Downtown",
		"neither": "",
	} {
		trip, err := client.Queries.GetTrip(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, nulls.StringOrEmpty(trip.TripHeadsign), id)
	}
}

func TestImportFillsMissingTripHeadsignFromRouteLongName(t *testing.T) {
	assertTripHeadsigns(t, importStreamedFeed(t, tripHeadsignFeed(t)))
}

func TestTripHeadsignUpgradeReimportsAnUnchangedFeed(t *testing.T) {
	ctx := t.Context()
	feed := tripHeadsignFeed(t)
	client := newTestClient(t)
	data, err := ParseGtfsData(feed, "headsign-upgrade")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(ctx, data)
	require.NoError(t, err)
	// Emulate a version 7 import of the same bytes without the route name.
	_, err = client.DB.ExecContext(ctx, `UPDATE trips SET trip_headsign = '' WHERE id = 'without'; PRAGMA user_version = 8`)
	require.NoError(t, err)
	require.NoError(t, performDatabaseMigration(ctx, client.DB))

	data, err = ParseGtfsData(feed, "headsign-upgrade")
	require.NoError(t, err)
	changed, err := client.StoreGtfsData(ctx, data)
	require.NoError(t, err)
	require.True(t, changed)
	assertTripHeadsigns(t, client)
}
