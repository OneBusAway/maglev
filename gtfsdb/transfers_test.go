package gtfsdb

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/nulls"
)

// everyTransferType has one rule of each transfer_type: stop to stop,
// route to route, a timed transfer with a minimum time, a forbidden one, and
// linked trips with and without stops.
const everyTransferType = "from_stop_id,to_stop_id,from_route_id,to_route_id,from_trip_id,to_trip_id,transfer_type,min_transfer_time\n" +
	"st1,st2,,,,,0,\n" +
	"st2,st2,r1,r2,,,1,\n" +
	"st2,st3,,,,,2,180\n" +
	"st3,st1,,,,,3,\n" +
	"st3,st3,,,t1,t2,4,\n" +
	",,,,t1,t2,5,0\n"

// feedWithTransfers builds a feed whose trip t1 on route r1 ends at st3, where
// trip t2 on route r2 starts on the same block, with transfers.txt holding
// transfers unless it is empty.
func feedWithTransfers(t *testing.T, transfers string) []byte {
	t.Helper()
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_type\nr1,a,3\nr2,a,3\n",
		"stops.txt":  "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\nst3,Three,47.8,-122.5\n",
		"trips.txt":  "route_id,service_id,trip_id,block_id\nr1,s,t1,b\nr2,s,t2,b\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\nt1,08:20:00,08:20:00,st3,3\n" +
			"t2,08:25:00,08:25:00,st3,1\nt2,08:35:00,08:35:00,st1,2\n",
	}
	if transfers != "" {
		files["transfers.txt"] = transfers
	}
	return smallFeed(t, files)
}

// storeTransferFeed parses feed under hash and stores it in client.
func storeTransferFeed(t *testing.T, client *Client, feed []byte, hash string) {
	t.Helper()
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: hash, Source: "source"})
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)
}

// storedTransfers returns every transfers row, ordered by transfer_type.
func storedTransfers(t *testing.T, client *Client) []CreateTransferParams {
	t.Helper()
	rows, err := client.DB.QueryContext(t.Context(), `SELECT from_stop_id, to_stop_id, from_route_id, to_route_id,
		from_trip_id, to_trip_id, transfer_type, min_transfer_time FROM transfers ORDER BY transfer_type`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var result []CreateTransferParams
	for rows.Next() {
		var r CreateTransferParams
		require.NoError(t, rows.Scan(&r.FromStopID, &r.ToStopID, &r.FromRouteID, &r.ToRouteID,
			&r.FromTripID, &r.ToTripID, &r.TransferType, &r.MinTransferTime))
		result = append(result, r)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestStoreGtfsData_StoresEveryTransferType(t *testing.T) {
	client := newTestClient(t)
	storeTransferFeed(t, client, feedWithTransfers(t, everyTransferType), smallFeedHash)

	assert.Equal(t, []CreateTransferParams{
		{FromStopID: nulls.String("st1"), ToStopID: nulls.String("st2"), TransferType: 0},
		{
			FromStopID: nulls.String("st2"), ToStopID: nulls.String("st2"),
			FromRouteID: nulls.String("r1"), ToRouteID: nulls.String("r2"), TransferType: 1,
		},
		{FromStopID: nulls.String("st2"), ToStopID: nulls.String("st3"), TransferType: 2, MinTransferTime: nulls.Int64(180)},
		{FromStopID: nulls.String("st3"), ToStopID: nulls.String("st1"), TransferType: 3},
		{
			FromStopID: nulls.String("st3"), ToStopID: nulls.String("st3"),
			FromTripID: nulls.String("t1"), ToTripID: nulls.String("t2"), TransferType: 4,
		},
		{FromTripID: nulls.String("t1"), ToTripID: nulls.String("t2"), TransferType: 5, MinTransferTime: nulls.Int64(0)},
	}, storedTransfers(t, client))
}

func TestStoreGtfsData_StoresRABATransfers(t *testing.T) {
	client := newTestClientWithRABA(t)

	transfers := storedTransfers(t, client)
	require.Len(t, transfers, 4)
	for _, transfer := range transfers {
		assert.Equal(t, int64(1), transfer.TransferType, "RABA's transfers are all timed")
		assert.Equal(t, transfer.FromStopID, transfer.ToStopID, "RABA's transfers stay at one stop")
	}
}

func TestStoreGtfsData_ReimportReplacesTransfers(t *testing.T) {
	client := newTestClient(t)
	storeTransferFeed(t, client, feedWithTransfers(t, everyTransferType), "first-feed-hash")

	storeTransferFeed(t, client, feedWithTransfers(t, ""), "second-feed-hash")

	assert.Empty(t, storedTransfers(t, client), "a reimport must not keep the previous feed's transfers")
}

func TestGetTransfersForStop(t *testing.T) {
	client := newTestClient(t)
	storeTransferFeed(t, client, feedWithTransfers(t, everyTransferType), smallFeedHash)

	rows, err := client.Queries.GetTransfersForStop(t.Context(), nulls.String("st1"))
	require.NoError(t, err)
	require.Len(t, rows, 2, "st1 is the origin of one transfer and the destination of another")
	assert.Equal(t, "st1", rows[0].FromStopID.String)
	assert.Equal(t, "st3", rows[1].FromStopID.String)

	rows, err = client.Queries.GetTransfersForStop(t.Context(), nulls.String("st2"))
	require.NoError(t, err)
	require.Len(t, rows, 3)
	routeTransfer := rows[1]
	assert.Equal(t, "r1", routeTransfer.FromRouteID.String)
	assert.Equal(t, nulls.String("a"), routeTransfer.FromRouteAgencyID)
	assert.Equal(t, nulls.String("a"), routeTransfer.ToRouteAgencyID)

	rows, err = client.Queries.GetTransfersForStop(t.Context(), nulls.String("st3"))
	require.NoError(t, err)
	linked := rows[len(rows)-1]
	assert.Equal(t, int64(4), linked.TransferType)
	assert.Equal(t, nulls.String("a"), linked.FromTripAgencyID, "a trip takes its route's agency")
	assert.Equal(t, nulls.String("a"), linked.ToTripAgencyID)
}

// A rule naming a station applies to each of its platforms, so a platform's
// transfers include it.
func TestGetTransfersForStop_IncludesParentStationRules(t *testing.T) {
	feed := smallFeed(t, map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
			"stn,Station,47.6,-122.3,1,\n" +
			"plat,Platform,47.6,-122.3,0,stn\n" +
			"st2,Two,47.7,-122.4,0,\n",
		"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,plat,1\nt1,08:10:00,08:10:00,st2,2\n",
		"transfers.txt": "from_stop_id,to_stop_id,transfer_type,min_transfer_time\nstn,st2,2,120\n",
	})
	client := newTestClient(t)
	storeTransferFeed(t, client, feed, smallFeedHash)

	rows, err := client.Queries.GetTransfersForStop(t.Context(), nulls.String("plat"))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, nulls.String("stn"), rows[0].FromStopID, "the rule keeps the station's ID")
	assert.Equal(t, nulls.String("st2"), rows[0].ToStopID)

	rows, err = client.Queries.GetTransfersForStop(t.Context(), nulls.String("st2"))
	require.NoError(t, err)
	assert.Len(t, rows, 1, "a stop without a parent station only matches its own ID")
}

// TestDatabaseMigration_TransfersInvalidatesImportSource checks that an
// existing database gaining the transfers table re-imports its feed on the
// next startup, so the table is filled without waiting for the feed to change.
func TestDatabaseMigration_TransfersInvalidatesImportSource(t *testing.T) {
	const source = "https://example.com/gtfs.zip"
	tests := []struct {
		name           string
		hasTransfers   bool
		wantFileSource string
	}{
		{name: "new transfers table forces a re-import", wantFileSource: ""},
		{name: "existing transfers table keeps the import", hasTransfers: true, wantFileSource: source},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "v2.db"))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			_, err = db.ExecContext(ctx, `
				CREATE TABLE import_metadata (
					id INTEGER PRIMARY KEY CHECK (id = 1),
					file_hash TEXT NOT NULL,
					import_time INTEGER NOT NULL,
					file_source TEXT NOT NULL,
					feed_expires_at INTEGER
				) STRICT;
				INSERT INTO import_metadata (id, file_hash, import_time, file_source)
				VALUES (1, 'abc12345', 1000, '`+source+`');
				PRAGMA user_version = 2;
			`)
			require.NoError(t, err)
			if tt.hasTransfers {
				_, err = db.ExecContext(ctx, `CREATE TABLE transfers (from_stop_id TEXT, to_stop_id TEXT)`)
				require.NoError(t, err)
			}

			require.NoError(t, performDatabaseMigration(ctx, db))

			var fileHash, fileSource string
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT file_hash, file_source FROM import_metadata WHERE id = 1`,
			).Scan(&fileHash, &fileSource))
			assert.Equal(t, "abc12345", fileHash, "migration should preserve file_hash")
			assert.Equal(t, tt.wantFileSource, fileSource)
		})
	}
}
