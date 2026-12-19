package gtfsdb

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// calendarFeed builds a minimal feed whose calendar.txt holds calendarRows and whose
// single trip uses the service named by serviceID.
func calendarFeed(calendarRows, serviceID string) map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" + calendarRows,
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr," + serviceID + ",t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	}
}

func importCalendarFeed(t *testing.T, files map[string]string, hashByte string) *Client {
	t.Helper()
	feed := zipFiles(t, files)
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat(hashByte, 64), Source: "source"})
	require.NoError(t, err)
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err, "the feed still imports")
	return client
}

// A calendar row whose end_date is before its start_date is stored rather than aborting
// the import, and it contributes no regular service days.
func TestStoreGtfsDataImportsCalendarRowWithEndBeforeStart(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "a")

	calendar, err := client.Queries.GetCalendarByServiceID(t.Context(), "bad")
	require.NoError(t, err)
	assert.Equal(t, "20251231", calendar.StartDate)
	assert.Equal(t, "20240101", calendar.EndDate)

	var trips int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM trips WHERE service_id = 'bad'`).Scan(&trips))
	assert.Equal(t, 1, trips, "the trip using the service still imports")

	for _, date := range []string{"20250601", "20240102", "20251230"} {
		ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), date)
		require.NoError(t, err)
		assert.NotContains(t, ids, "bad", "an inverted range has no regular service days")
	}
}

// A valid service in the same feed keeps its service days, and the inverted row neither
// rolls it back nor takes its days.
func TestStoreGtfsDataKeepsValidServicesAlongsideAnInvertedRow(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed(
		"good,1,1,1,1,1,0,0,20240101,20251231\nbad,1,1,1,1,1,0,0,20251231,20240101\n", "good"), "b")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 2, calendarRows)

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good")
	assert.NotContains(t, ids, "bad")
}

// A calendar table built before this change still carries the date order check, and
// opening the client rebuilds it so the row above can be stored there too.
func TestCalendarTableIsRebuiltWithoutTheDateOrderCheck(t *testing.T) {
	client := newTestClient(t)

	// Put the pre-change shape back, the way an existing database would have it.
	_, err := client.DB.Exec(`DROP TABLE calendar`)
	require.NoError(t, err)
	_, err = client.DB.Exec(`
		CREATE TABLE calendar (
			id TEXT PRIMARY KEY,
			monday INTEGER NOT NULL CHECK (monday IN (0, 1)),
			tuesday INTEGER NOT NULL CHECK (tuesday IN (0, 1)),
			wednesday INTEGER NOT NULL CHECK (wednesday IN (0, 1)),
			thursday INTEGER NOT NULL CHECK (thursday IN (0, 1)),
			friday INTEGER NOT NULL CHECK (friday IN (0, 1)),
			saturday INTEGER NOT NULL CHECK (saturday IN (0, 1)),
			sunday INTEGER NOT NULL CHECK (sunday IN (0, 1)),
			start_date TEXT NOT NULL,
			end_date TEXT NOT NULL,
			CHECK (start_date <= end_date)
		) STRICT
	`)
	require.NoError(t, err)
	_, err = client.DB.Exec(`INSERT INTO calendar (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		VALUES ('s', 1, 1, 1, 1, 1, 0, 0, '20240101', '20251231')`)
	require.NoError(t, err)

	require.NoError(t, client.dropCalendarDateOrderCheck(t.Context()))

	var createSQL string
	require.NoError(t, client.DB.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'calendar'`).Scan(&createSQL))
	assert.NotContains(t, createSQL, "start_date <= end_date")

	var id, startDate, endDate string
	require.NoError(t, client.DB.QueryRow(`SELECT id, start_date, end_date FROM calendar`).Scan(&id, &startDate, &endDate))
	assert.Equal(t, "s", id, "the rebuild carries existing rows over")
	assert.Equal(t, "20240101", startDate)
	assert.Equal(t, "20251231", endDate)

	// Foreign key enforcement is back on after the rebuild.
	_, err = client.DB.Exec(`INSERT INTO trips (id, route_id, service_id) VALUES ('t_orphan', 'nosuchroute', 'nosuchservice')`)
	assert.Error(t, err, "foreign keys are enforced again after the rebuild")
}
