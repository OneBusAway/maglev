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

// calendarFeedWithExceptions adds calendar_dates.txt rows to calendarFeed's feed.
func calendarFeedWithExceptions(calendarRows, serviceID, exceptionRows string) map[string]string {
	files := calendarFeed(calendarRows, serviceID)
	files["calendar_dates.txt"] = "service_id,date,exception_type\n" + exceptionRows
	return files
}

// importCalendarFeed imports the feed and returns the client, so a test can check
// that a refused refresh left the stored schedule alone.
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

// A feed whose only service is an inverted row plans no service on any date, so it is
// refused. Importing it would leave the database with no planned service at all.
func TestStoreGtfsDataRefusesAFeedWhoseOnlyServiceIsInverted(t *testing.T) {
	client := newTestClient(t)
	feed := zipFiles(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	_, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("a", 64), Source: "source"})
	require.ErrorContains(t, err, "plan no service", "an inverted-only feed is not a feed with service")

	var calendarRows, trips int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM trips`).Scan(&trips))
	assert.Zero(t, calendarRows)
	assert.Zero(t, trips)
}

// The same feed arriving as a refresh must not replace a working schedule with one that
// plans no service: the previous feed stays in place and the refresh fails.
func TestStoreGtfsDataKeepsTheStoredFeedWhenTheReplacementPlansNoService(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	feed := zipFiles(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"))
	_, err = ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("b", 64), Source: "source"})
	require.ErrorContains(t, err, "plan no service", "the refresh is refused before the import starts")

	ids, err = client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")
	assert.NotContains(t, ids, "bad")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused feed leaves the stored calendar alone")
}

// A usable calendar row that no trip references must not keep a refresh alive: the trips
// still point at a service that plans nothing, so the stored schedule would be replaced by
// one where no trip ever runs.
func TestStoreGtfsDataRefusesARefreshWhoseTripsUseOnlyAServiceThatPlansNothing(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	rows := "bad,1,1,1,1,1,0,0,20251231,20240101\nunused,1,1,1,1,1,0,0,20240101,20251231\n"
	feed := zipFiles(t, calendarFeed(rows, "bad"))
	_, err = ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("e", 64), Source: "source"})
	require.ErrorContains(t, err, "no trip references a service that plans an operating date",
		"a calendar row nothing uses is not service")

	ids, err = client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused feed leaves the stored calendar alone")
}

// A type-2 exception removes service and adds none, so it is not service on its own: an
// inverted row whose only companion is a removal still plans nothing and is refused.
func TestStoreGtfsDataRefusesAnInvertedRowWhoseOnlyOtherEntryIsARemoval(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	feed := zipFiles(t, calendarFeedWithExceptions("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad", "bad,20250602,2\n"))
	_, err = ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("b", 64), Source: "source"})
	require.ErrorContains(t, err, "plan no service", "a removal adds no service")

	ids, err = client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused feed leaves the stored calendar alone")
}

// A type-1 exception is service on its own, with no calendar.txt row behind it.
func TestStoreGtfsDataAcceptsAServiceWhoseOnlyEntryIsAnAddedDate(t *testing.T) {
	client := importCalendarFeed(t, calendarFeedWithExceptions("", "add", "add,20250602,1\n"), "c")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "add")
}
