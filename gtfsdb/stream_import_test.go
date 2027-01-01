package gtfsdb

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

func newTestClient(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// zipFiles builds a GTFS zip from file names and contents.
func zipFiles(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestStreamedImportSkipsTripsWithFewerThanTwoStopTimes(t *testing.T) {
	feed := zipFiles(t, map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,with_stops\nr,s,without_stops\nr,s,one_stop\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nwith_stops,08:00:00,08:00:00,st1,1\nwith_stops,08:10:00,08:10:00,st2,2\none_stop,09:00:00,09:00:00,st1,1\n",
	})
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("a", 64), Source: "source"})
	require.NoError(t, err)
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)

	var trips []string
	rows, err := client.DB.Query(`SELECT id FROM trips`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		trips = append(trips, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"with_stops"}, trips)
}

// failingReaderAt fails reads that overlap [failFrom, failTo) once fail is
// set.
type failingReaderAt struct {
	io.ReaderAt
	fail             atomic.Bool
	failFrom, failTo int64
}

func (r *failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	overlaps := off < r.failTo && off+int64(len(p)) > r.failFrom
	if r.fail.Load() && overlaps {
		return 0, errors.New("disk went away")
	}
	return r.ReaderAt.ReadAt(p, off)
}

// zipEntryRange returns the byte range of a file's data in a zip.
func zipEntryRange(t *testing.T, feed []byte, name string) (int64, int64) {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(feed), int64(len(feed)))
	require.NoError(t, err)
	for _, file := range reader.File {
		if file.Name == name {
			offset, err := file.DataOffset()
			require.NoError(t, err)
			return offset, offset + int64(file.CompressedSize64)
		}
	}
	t.Fatalf("no %s in feed", name)
	return 0, 0
}

// TestStreamedImportFailsWhenTheFeedCanNoLongerBeRead makes the feed
// unreadable after parsing, inside stop_times.txt or inside shapes.txt, and
// checks that the import fails and stores nothing.
func TestStreamedImportFailsWhenTheFeedCanNoLongerBeRead(t *testing.T) {
	raba, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)

	for _, tt := range []struct {
		file, wantErr string
	}{
		{"stop_times.txt", "unable to read stop times"},
		{"shapes.txt", "unable to read shapes"},
	} {
		t.Run(tt.file, func(t *testing.T) {
			reader := &failingReaderAt{ReaderAt: bytes.NewReader(raba)}
			reader.failFrom, reader.failTo = zipEntryRange(t, raba, tt.file)
			data, err := ParseGtfsStream(reader, int64(len(raba)), FeedIdentity{Hash: strings.Repeat("a", 64), Source: "source"})
			require.NoError(t, err)

			reader.fail.Store(true)
			client := newTestClient(t)
			_, err = client.StoreGtfsData(t.Context(), data)
			assert.ErrorContains(t, err, tt.wantErr)

			var trips int
			require.NoError(t, client.DB.QueryRow(`SELECT COUNT(*) FROM trips`).Scan(&trips))
			assert.Zero(t, trips, "a failed import must not leave a partial feed")
		})
	}
}

// TestFeedRowsStopWhenTheConsumerStops checks that a consumer that stops
// early ends the stream without recording an error.
func TestFeedRowsStopWhenTheConsumerStops(t *testing.T) {
	raba, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)
	data, err := ParseGtfsData(raba, "source")
	require.NoError(t, err)

	rows := data.rows()
	for range rows.stopTimes() {
		break
	}
	for range rows.shapes() {
		break
	}
	assert.NoError(t, rows.err)
	assert.Len(t, rows.tripEnds, 1)
}

const (
	smallFeedAgency   = "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n"
	smallFeedRoutes   = "route_id,agency_id,route_type\nr,a,3\n"
	smallFeedCalendar = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n"
	smallFeedHash     = "small-feed-hash"
)

// smallFeed builds a zip with one agency, route r and service s, plus files.
func smallFeed(t *testing.T, files map[string]string) []byte {
	t.Helper()
	all := map[string]string{
		"agency.txt":   smallFeedAgency,
		"routes.txt":   smallFeedRoutes,
		"calendar.txt": smallFeedCalendar,
	}
	maps.Copy(all, files)
	return zipFiles(t, all)
}

// importStreamedFeed parses feed as a stream and stores it in a new client.
func importStreamedFeed(t *testing.T, feed []byte) *Client {
	t.Helper()
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
	require.NoError(t, err)
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)
	return client
}

// queryStrings returns the first column of every row the query returns.
func queryStrings(t *testing.T, client *Client, query string, args ...any) []string {
	t.Helper()
	rows, err := client.DB.Query(query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	return values
}

// TestStreamedTripEndsMatchParsedFeed checks that the trip ends a streamed
// import collects are the ones a fully parsed feed gives.
func TestStreamedTripEndsMatchParsedFeed(t *testing.T) {
	raba, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)

	parsed, err := gtfs.ParseStatic(raba, gtfs.ParseStaticOptions{})
	require.NoError(t, err)
	require.NoError(t, ValidateAndFilterGTFSData(parsed, nil))
	want := tripEndsOf(parsed.Trips)

	data, err := ParseGtfsData(raba, "source")
	require.NoError(t, err)
	rows := data.rows()
	for range rows.stopTimes() {
	}
	require.NoError(t, rows.err)
	assert.ElementsMatch(t, want, rows.tripEnds)
}

// TestStreamedImportOfUngroupedFeed imports a feed whose stop times and shape
// points are neither grouped nor in sequence order, with rows that name an
// unknown stop or trip.
func TestStreamedImportOfUngroupedFeed(t *testing.T) {
	client := importStreamedFeed(t, smallFeed(t, map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"st1,One,47.6,-122.3\nst2,Two,47.7,-122.4\nst3,Three,47.8,-122.5\n",
		"trips.txt": "route_id,service_id,trip_id,block_id,shape_id\n" +
			"r,s,t1,b,sh\nr,s,t2,b,sh\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:20:00,08:20:00,st3,3\n" +
			"t2,08:40:00,08:40:00,st2,2\n" +
			"t1,08:00:00,08:00:00,st1,1\n" +
			"t1,08:30:00,08:30:00,unknown_stop,4\n" +
			"t2,08:50:00,08:50:00,st1,3\n" +
			"unknown_trip,08:00:00,08:00:00,st1,1\n" +
			"t1,08:10:00,08:10:00,st2,2\n" +
			"t2,08:30:00,08:30:00,st3,1\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
			"sh,47.3,-122.3,30\nsh,47.1,-122.1,10\nsh,47.2,-122.2,20\n",
	}))

	const stopsOfTrip = `SELECT stop_id FROM stop_times WHERE trip_id = ? ORDER BY stop_sequence`
	assert.Equal(t, []string{"st1", "st2", "st3"}, queryStrings(t, client, stopsOfTrip, "t1"))
	assert.Equal(t, []string{"st3", "st2", "st1"}, queryStrings(t, client, stopsOfTrip, "t2"))
	assert.Equal(t, []string{"t1", "t2"}, queryStrings(t, client, `SELECT DISTINCT trip_id FROM stop_times ORDER BY trip_id`),
		"the rows with an unknown stop or trip are not stored")

	assert.Equal(t, []string{"0:47.1", "1:47.2", "2:47.3"}, queryStrings(t, client,
		`SELECT shape_pt_sequence || ':' || lat FROM shapes WHERE shape_id = 'sh' ORDER BY shape_pt_sequence`),
		"shape points are renumbered in shape_pt_sequence order")

	var layovers []CreateBlockLayoverParams
	rows, err := client.DB.Query(`SELECT block_id, service_id, route_id, layover_stop_id, layover_start, layover_end, next_trip_id FROM block_layover`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var layover CreateBlockLayoverParams
		require.NoError(t, rows.Scan(&layover.BlockID, &layover.ServiceID, &layover.RouteID,
			&layover.LayoverStopID, &layover.LayoverStart, &layover.LayoverEnd, &layover.NextTripID))
		layovers = append(layovers, layover)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []CreateBlockLayoverParams{{
		BlockID:       "b",
		ServiceID:     "s",
		RouteID:       "r",
		LayoverStopID: "st3",
		LayoverStart:  int64(8*time.Hour + 20*time.Minute),
		LayoverEnd:    int64(8*time.Hour + 30*time.Minute),
		NextTripID:    "t2",
	}}, layovers, "t1 ends at st3 where t2 starts ten minutes later")
}

// TestStreamedImportSkipsStopTimesOfFilteredTrips checks that the stop times
// of a trip that validation drops are not stored.
func TestStreamedImportSkipsStopTimesOfFilteredTrips(t *testing.T) {
	client := importStreamedFeed(t, smallFeed(t, map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt": "route_id,service_id,trip_id\nr,s,kept\nmissing,s,no_route\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"kept,08:00:00,08:00:00,st1,1\nkept,08:10:00,08:10:00,st2,2\n" +
			"no_route,09:00:00,09:00:00,st1,1\nno_route,09:10:00,09:10:00,st2,2\n",
	}))

	assert.Equal(t, []string{"kept"}, queryStrings(t, client, `SELECT id FROM trips`))
	assert.Equal(t, []string{"kept"}, queryStrings(t, client, `SELECT DISTINCT trip_id FROM stop_times`))
}

// TestFailedStreamedImportKeepsPreviousFeed checks that a re-import that fails
// while reading stop_times.txt leaves the previous feed and its metadata in
// place.
func TestFailedStreamedImportKeepsPreviousFeed(t *testing.T) {
	const rabaTrips, rabaStopTimes = 282, 7346
	raba, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)
	client := newTestClient(t)
	first, err := ParseGtfsData(raba, "source")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), first)
	require.NoError(t, err)

	reader := &failingReaderAt{ReaderAt: bytes.NewReader(raba)}
	reader.failFrom, reader.failTo = zipEntryRange(t, raba, "stop_times.txt")
	second, err := ParseGtfsStream(reader, int64(len(raba)), FeedIdentity{Hash: strings.Repeat("b", 64), Source: "source"})
	require.NoError(t, err)
	reader.fail.Store(true)
	_, err = client.StoreGtfsData(t.Context(), second)
	require.Error(t, err)

	counts, err := client.TableCounts()
	require.NoError(t, err)
	assert.Equal(t, rabaTrips, counts["trips"])
	assert.Equal(t, rabaStopTimes, counts["stop_times"])
	metadata, err := client.Queries.GetImportMetadata(t.Context())
	require.NoError(t, err)
	assert.Equal(t, first.Hash, metadata.FileHash)
}

// TestStreamedImportClearsMissingParentStation checks that a stop whose
// parent_station names no stop is stored without a parent, and that clearing
// it doesn't disturb the stop times read from the stream.
func TestStreamedImportClearsMissingParentStation(t *testing.T) {
	feed := smallFeed(t, map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,parent_station\n" +
			"st1,One,47.6,-122.3,ghost\nst2,Two,47.7,-122.4,\n",
		"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	})
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
	require.NoError(t, err)
	// go-gtfs already drops a parent it can't find, so put one back and
	// validate again to reach the clearing that copies the streamed stops.
	data.Static.Stops[0].Parent = &gtfs.Stop{Id: "ghost"}
	require.NoError(t, validateAndFilterGTFSData(data.Static, nil, streamedStopTimesProblem(data.stream)))
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)

	stop, err := client.Queries.GetStop(t.Context(), "st1")
	require.NoError(t, err)
	assert.False(t, stop.ParentStation.Valid)
	assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client,
		`SELECT stop_id FROM stop_times WHERE trip_id = 't1' ORDER BY stop_sequence`))
}

// TestStreamedImportClearsCoordinatelessParentStation checks that a stop whose
// parent_station lacks coordinates (and is therefore omitted from stops) has
// its parent_station cleared instead of failing foreign key validation on commit.
func TestStreamedImportClearsCoordinatelessParentStation(t *testing.T) {
	feed := smallFeed(t, map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
			"station1,Station One,,,1,\n" +
			"st1,One,47.6,-122.3,0,station1\n" +
			"st2,Two,47.7,-122.4,0,\n",
		"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,st1,1\n" +
			"t1,08:10:00,08:10:00,st2,2\n",
	})
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
	require.NoError(t, err)

	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)

	assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client, `SELECT id FROM stops ORDER BY id`))
	stop, err := client.Queries.GetStop(t.Context(), "st1")
	require.NoError(t, err)
	assert.False(t, stop.ParentStation.Valid)
}

// TestStreamedImportSkipsStopTimesForCoordinatelessStops checks that stop_times
// referencing stops without coordinates are skipped (preventing FK failures)
// and trips left with fewer than two valid stop times are omitted.
func TestStreamedImportSkipsStopTimesForCoordinatelessStops(t *testing.T) {
	t.Run("drops coordinateless stop time from trip with enough valid stops", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type\n" +
				"st1,One,47.6,-122.3,0\n" +
				"node1,Node One,,,3\n" +
				"st2,Two,47.7,-122.4,0\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:05:00,08:05:00,node1,2\n" +
				"t1,08:10:00,08:10:00,st2,3\n",
		})
		data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
		require.NoError(t, err)

		client := newTestClient(t)
		_, err = client.StoreGtfsData(t.Context(), data)
		require.NoError(t, err)

		assert.Equal(t, []string{"t1"}, queryStrings(t, client, `SELECT id FROM trips ORDER BY id`))
		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client,
			`SELECT stop_id FROM stop_times WHERE trip_id = 't1' ORDER BY stop_sequence`))
	})

	t.Run("skips trip left with fewer than two valid stop times", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type\n" +
				"st1,One,47.6,-122.3,0\n" +
				"node1,Node One,,,3\n" +
				"st2,Two,47.7,-122.4,0\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\nr,s,short\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:10:00,08:10:00,st2,2\n" +
				"short,09:00:00,09:00:00,st1,1\n" +
				"short,09:05:00,09:05:00,node1,2\n",
		})
		data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
		require.NoError(t, err)

		client := newTestClient(t)
		_, err = client.StoreGtfsData(t.Context(), data)
		require.NoError(t, err)

		assert.Equal(t, []string{"t1"}, queryStrings(t, client, `SELECT id FROM trips ORDER BY id`))
		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client,
			`SELECT stop_id FROM stop_times WHERE trip_id = 't1' ORDER BY stop_sequence`))
	})

	t.Run("fails validation when all trips lack two coordinateless-free stop times", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type\n" +
				"st1,One,47.6,-122.3,0\n" +
				"node1,Node One,,,3\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:05:00,08:05:00,node1,2\n",
		})
		_, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
		require.ErrorContains(t, err, "every trip was filtered out")
	})
}

func TestNormalizeMissingAgencyIDs(t *testing.T) {
	agencies := []gtfs.Agency{
		{Id: "", Name: "Empty Cell Transit"},
		{Id: "Named Transit_id", Name: "Named Transit"},
		{Id: "keep-me", Name: "Explicit Transit"},
	}
	normalizeMissingAgencyIDs(agencies, false)
	assert.Equal(t, "Empty Cell Transit", agencies[0].Id)
	assert.Equal(t, "Named Transit", agencies[1].Id)
	assert.Equal(t, "keep-me", agencies[2].Id)
}

func TestNormalizeMissingAgencyIDs_SkipsCollisionWithExplicitID(t *testing.T) {
	// Pathological multi-agency feed: one agency is explicitly "Metro", another
	// looks synthesized as Metro_id. Rewriting the second would INSERT OR
	// REPLACE over the first.
	agencies := []gtfs.Agency{
		{Id: "Metro", Name: "Other"},
		{Id: "Metro_id", Name: "Metro"},
	}
	normalizeMissingAgencyIDs(agencies, false)
	assert.Equal(t, "Metro", agencies[0].Id)
	assert.Equal(t, "Metro_id", agencies[1].Id, "must not overwrite the explicit Metro agency")
}

// TestParseGtfsStream_MissingAgencyIDUsesAgencyName covers #1607: go-gtfs
// synthesizes "<name>_id" when the agency_id column is omitted, and leaves Id
// empty when the cell is blank. Either form breaks Maglev's agency_code split.
func TestParseGtfsStream_MissingAgencyIDUsesAgencyName(t *testing.T) {
	const agencyName = "Redding Area Bus Authority"
	baseFiles := map[string]string{
		"calendar.txt": smallFeedCalendar,
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":    "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,st1,1\n" +
			"t1,08:10:00,08:10:00,st2,2\n",
	}

	for _, tc := range []struct {
		name       string
		agencyTxt  string
		routesTxt  string
		wantAgency string
	}{
		{
			name:       "agency_id column missing",
			agencyTxt:  "agency_name,agency_url,agency_timezone\n" + agencyName + ",http://example.com,America/Los_Angeles\n",
			routesTxt:  "route_id,route_type\nr,3\n",
			wantAgency: agencyName,
		},
		{
			name:       "agency_id cell empty",
			agencyTxt:  "agency_id,agency_name,agency_url,agency_timezone\n," + agencyName + ",http://example.com,America/Los_Angeles\n",
			routesTxt:  "route_id,route_type\nr,3\n",
			wantAgency: agencyName,
		},
		{
			name:       "explicit agency_id unchanged",
			agencyTxt:  "agency_id,agency_name,agency_url,agency_timezone\n25," + agencyName + ",http://example.com,America/Los_Angeles\n",
			routesTxt:  "route_id,agency_id,route_type\nr,25,3\n",
			wantAgency: "25",
		},
		{
			name:       "explicit agency_id matches synthesized form",
			agencyTxt:  "\uFEFF agency_id ,agency_name,agency_url,agency_timezone\n" + agencyName + "_id," + agencyName + ",http://example.com,America/Los_Angeles\n",
			routesTxt:  "route_id,agency_id,route_type\nr," + agencyName + "_id,3\n",
			wantAgency: agencyName + "_id",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := maps.Clone(baseFiles)
			files["agency.txt"] = tc.agencyTxt
			files["routes.txt"] = tc.routesTxt
			feed := zipFiles(t, files)

			data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: smallFeedHash, Source: "source"})
			require.NoError(t, err)
			require.Len(t, data.Static.Agencies, 1)
			assert.Equal(t, tc.wantAgency, data.Static.Agencies[0].Id)
			require.NotNil(t, data.Static.Routes[0].Agency)
			assert.Equal(t, tc.wantAgency, data.Static.Routes[0].Agency.Id)

			client := newTestClient(t)
			_, err = client.StoreGtfsData(t.Context(), data)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.wantAgency}, queryStrings(t, client, `SELECT id FROM agencies`))
			assert.Equal(t, []string{tc.wantAgency}, queryStrings(t, client, `SELECT agency_id FROM routes WHERE id = 'r'`))
		})
	}
}

// TestStreamedImportSkipsStopsWithNonFiniteCoordinates checks that stops with
// NaN or Inf coordinates are omitted from stops, parent_station references to
// them are cleared, and stop_times referencing them are skipped without
// failing import.
func TestStreamedImportSkipsStopsWithNonFiniteCoordinates(t *testing.T) {
	t.Run("unused NaN and Inf stops and parent_station references", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
				"nan_lat,NaN Lat,NaN,-122.3,1,\n" +
				"nan_lon,NaN Lon,47.6,NaN,1,\n" +
				"inf_lat,Inf Lat,Inf,-122.3,1,\n" +
				"neg_inf_lon,Neg Inf Lon,47.6,-Inf,1,\n" +
				"st1,One,47.6,-122.3,0,nan_lat\n" +
				"st2,Two,47.7,-122.4,0,inf_lat\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:10:00,08:10:00,st2,2\n",
		})

		data, err := ParseGtfsData(feed, "source")
		require.NoError(t, err)
		client := newTestClient(t)
		_, err = client.StoreGtfsData(t.Context(), data)
		require.NoError(t, err)

		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client, `SELECT id FROM stops ORDER BY id`))
		for _, id := range []string{"st1", "st2"} {
			stop, err := client.Queries.GetStop(t.Context(), id)
			require.NoError(t, err)
			assert.False(t, stop.ParentStation.Valid)
		}
	})

	t.Run("drops stop_times referencing NaN and Inf stops and skips short trips", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type\n" +
				"st1,One,47.6,-122.3,0\n" +
				"nan_stop,NaN Stop,NaN,-122.3,0\n" +
				"inf_stop,Inf Stop,47.6,+Inf,0\n" +
				"st2,Two,47.7,-122.4,0\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\nr,s,short\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:05:00,08:05:00,nan_stop,2\n" +
				"t1,08:10:00,08:10:00,st2,3\n" +
				"short,09:00:00,09:00:00,st1,1\n" +
				"short,09:05:00,09:05:00,inf_stop,2\n",
		})

		client := importStreamedFeed(t, feed)

		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client, `SELECT id FROM stops ORDER BY id`))
		assert.Equal(t, []string{"t1"}, queryStrings(t, client, `SELECT id FROM trips ORDER BY id`))
		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client,
			`SELECT stop_id FROM stop_times WHERE trip_id = 't1' ORDER BY stop_sequence`))
	})

	t.Run("skips out-of-range and swapped stop coordinates", func(t *testing.T) {
		feed := smallFeed(t, map[string]string{
			"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
				"bad_lat,Bad Lat,95.0,-122.3,1,\n" +
				"bad_lon,Bad Lon,47.6,185.0,1,\n" +
				"swapped,Swapped,-122.3,47.6,0,\n" +
				"st1,One,47.6,-122.3,0,swapped\n" +
				"st2,Two,47.7,-122.4,0,bad_lat\n",
			"trips.txt": "route_id,service_id,trip_id\nr,s,t1\nr,s,short\n",
			"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,08:00:00,08:00:00,st1,1\n" +
				"t1,08:05:00,08:05:00,swapped,2\n" +
				"t1,08:10:00,08:10:00,st2,3\n" +
				"short,09:00:00,09:00:00,st1,1\n" +
				"short,09:05:00,09:05:00,bad_lon,2\n",
		})

		client := importStreamedFeed(t, feed)

		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client, `SELECT id FROM stops ORDER BY id`))
		assert.Equal(t, []string{"t1"}, queryStrings(t, client, `SELECT id FROM trips ORDER BY id`))
		assert.Equal(t, []string{"st1", "st2"}, queryStrings(t, client,
			`SELECT stop_id FROM stop_times WHERE trip_id = 't1' ORDER BY stop_sequence`))
		for _, id := range []string{"st1", "st2"} {
			stop, err := client.Queries.GetStop(t.Context(), id)
			require.NoError(t, err)
			assert.False(t, stop.ParentStation.Valid)
		}
	})
}

func TestAgencyIDUpgradeReimportsAnUnchangedFeed(t *testing.T) {
	const agencyID = "Metro_id"
	feed := smallFeed(t, map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nMetro_id,Metro,https://example.com,UTC\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,Metro_id,3\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	})
	ctx := t.Context()
	client := newTestClient(t)
	data, err := ParseGtfsData(feed, "agency-upgrade")
	require.NoError(t, err)
	// Emulate a version 5 import of the same bytes with the rewritten ID.
	data.Static.Agencies[0].Id = "Metro"
	_, err = client.StoreGtfsData(ctx, data)
	require.NoError(t, err)
	_, err = client.DB.ExecContext(ctx, "PRAGMA user_version = 5")
	require.NoError(t, err)
	require.NoError(t, performDatabaseMigration(ctx, client.DB))

	data, err = ParseGtfsData(feed, "agency-upgrade")
	require.NoError(t, err)
	changed, err := client.StoreGtfsData(ctx, data)
	require.NoError(t, err)
	require.True(t, changed)
	route, err := client.Queries.GetRoute(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, agencyID, route.AgencyID)
}

func TestStreamImportDeduplicatesConsecutiveShapePoints(t *testing.T) {
	feed := smallFeed(t, map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,Agency,https://example.com,UTC\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id,shape_id\nr,s,t1,sh1\nr,s,t2,sh2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\nt2,09:00:00,09:00:00,st1,1\nt2,09:10:00,09:10:00,st2,2\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence,shape_dist_traveled\n" +
			// sh1: seq 1 has no distance; dropped duplicate seq 2 backfills 100.
			// seq 3 is invalid, seq 4 is another duplicate, seq 5-6 move and loop back.
			"sh1,47.6,-122.3,1,\n" +
			"sh1,47.6,-122.3,2,100\n" +
			"sh1,NaN,-122.3,3,150\n" +
			"sh1,47.6,-122.3,4,175\n" +
			"sh1,47.7,-122.4,5,200\n" +
			"sh1,47.6,-122.3,6,300\n" +
			// sh2: starts where sh1 ended; must not be dropped.
			"sh2,47.6,-122.3,1,0\n" +
			"sh2,47.6,-122.3,2,10\n" +
			"sh2,47.8,-122.5,3,50\n",
	})

	client := importStreamedFeed(t, feed)

	assert.Equal(t, []string{"47.6,-122.3,100", "47.7,-122.4,200", "47.6,-122.3,300"}, queryStrings(t, client,
		`SELECT lat || ',' || lon || ',' || CAST(shape_dist_traveled AS INTEGER) FROM shapes WHERE shape_id = 'sh1' ORDER BY shape_pt_sequence`))
	assert.Equal(t, []string{"47.6,-122.3,0", "47.8,-122.5,50"}, queryStrings(t, client,
		`SELECT lat || ',' || lon || ',' || CAST(shape_dist_traveled AS INTEGER) FROM shapes WHERE shape_id = 'sh2' ORDER BY shape_pt_sequence`))
}
