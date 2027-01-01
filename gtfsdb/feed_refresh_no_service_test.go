package gtfsdb

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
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

// twoTripStopTimes gives two trips the stop times they need to survive the filter.
const twoTripStopTimes = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
	"t1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n" +
	"t2,09:00:00,09:00:00,st1,1\nt2,09:10:00,09:10:00,st2,2\n"

// parseCalendarFeed parses the feed without storing it. A refresh is refused by
// StoreGtfsData, not by the parser, so the parse has to succeed first.
func parseCalendarFeed(t *testing.T, files map[string]string, hashByte string) *GtfsData {
	t.Helper()
	feed := zipFiles(t, files)
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat(hashByte, 64), Source: "source"})
	require.NoError(t, err, "the feed parses; only the refresh is refused")
	return data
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

// A first import has no stored schedule to protect, so a feed whose only service is an
// inverted row loads the way it always has, even though that row plans no date.
func TestStoreGtfsDataLoadsAnInvertedOnlyFeedOnFirstImport(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "a")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the first import stores the row it was given")
}

// The same feed arriving as a refresh must not replace a working schedule with one that
// plans no service.
func TestStoreGtfsDataRefusesAnInvertedOnlyRefresh(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	data := parseCalendarFeed(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "b")
	_, err = client.StoreGtfsData(t.Context(), data)
	require.ErrorContains(t, err, "plan no service", "an inverted-only feed is not a feed with service")

	ids, err = client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused feed leaves the stored calendar alone")
}

// A service can enable a weekday its own range never reaches. A Monday-only row whose
// start and end are the same Sunday plans no operating date. On a first import the feed
// still loads; on a refresh made of it and an inverted row, it is refused.
func TestStoreGtfsDataRefusesAServiceWhoseEnabledWeekdayIsOutsideItsRange(t *testing.T) {
	rows := "bad,1,1,1,1,1,0,0,20251231,20240101\n" +
		"monday_only,1,0,0,0,0,0,0,20250601,20250601\n"
	files := calendarFeed(rows, "monday_only")
	files["trips.txt"] = "route_id,service_id,trip_id\nr,monday_only,t1\nr,bad,t2\n"
	files["stop_times.txt"] = twoTripStopTimes

	// First import: no stored feed, so the feed loads.
	client := importCalendarFeed(t, files, "d")

	// Refresh: the same feed would replace a working schedule with one that runs nothing.
	good := calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good")
	client2 := importCalendarFeed(t, good, "a")
	data := parseCalendarFeed(t, files, "d")
	_, err := client2.StoreGtfsData(t.Context(), data)
	require.ErrorContains(t, err, "plan no service",
		"a weekday the range never reaches is not an operating date")
	require.ErrorContains(t, err, "1 with no enabled weekday inside their date range")

	var calendarRows int
	require.NoError(t, client2.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused refresh leaves the stored calendar alone")
	_ = client
}

// A calendar row with no weekday flags plans no regular day, so on its own it is not
// service, even when a type-2 removal names it. A first import still loads it.
func TestStoreGtfsDataLoadsARemovalOnlyFeedOnFirstImport(t *testing.T) {
	files := calendarFeedWithExceptions("no_days,0,0,0,0,0,0,0,20240101,20251231\n", "no_days", "no_days,20250602,2\n")

	client := importCalendarFeed(t, files, "f")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the first import stores the row it was given")
}

// The same removal-only feed arriving as a refresh is refused.
func TestStoreGtfsDataRefusesARemovalOnlyRefresh(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	files := calendarFeedWithExceptions("no_days,0,0,0,0,0,0,0,20240101,20251231\n", "no_days", "no_days,20250602,2\n")
	data := parseCalendarFeed(t, files, "f")
	_, err := client.StoreGtfsData(t.Context(), data)
	require.ErrorContains(t, err, "plan no service", "a row with no weekday flags plans nothing, and a removal adds nothing")
}

// The same feed arriving as a refresh must not replace a working schedule with one that
// plans no service. The refusal happens before StoreGtfsData clears anything, so the
// stored schedule keeps serving.
func TestStoreGtfsDataKeepsTheStoredFeedWhenTheReplacementPlansNoService(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	data := parseCalendarFeed(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "b")
	_, err = client.StoreGtfsData(t.Context(), data)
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
	data := parseCalendarFeed(t, calendarFeed(rows, "bad"), "e")
	_, err = client.StoreGtfsData(t.Context(), data)
	require.ErrorContains(t, err, "no trip references a service that plans an operating date",
		"a calendar row nothing uses is not service")

	ids, err = client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	assert.Contains(t, ids, "good", "the stored feed keeps serving")

	var calendarRows int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM calendar`).Scan(&calendarRows))
	assert.Equal(t, 1, calendarRows, "the refused feed leaves the stored calendar alone")
}

// The refusal names how many services the trips use, not how many trips there are.
func TestStoreGtfsDataCountsDistinctServicesInTheRefusal(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	rows := "bad,1,1,1,1,1,0,0,20251231,20240101\nunused,1,1,1,1,1,0,0,20240101,20251231\n"
	files := calendarFeed(rows, "bad")
	files["trips.txt"] = "route_id,service_id,trip_id\nr,bad,t1\nr,bad,t2\n"
	files["stop_times.txt"] = twoTripStopTimes

	data := parseCalendarFeed(t, files, "c")
	_, err := client.StoreGtfsData(t.Context(), data)
	require.ErrorContains(t, err, "the 1 service(s) the trips use plan none",
		"two trips on one unplanned service are one service")
}

// A type-2 exception removes service and adds none, so it is not service on its own: an
// inverted row whose only companion is a removal still plans nothing and is refused.
func TestStoreGtfsDataRefusesAnInvertedRowWhoseOnlyOtherEntryIsARemoval(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	ids, err := client.Queries.GetActiveServiceIDsForDate(t.Context(), "20250602")
	require.NoError(t, err)
	require.Contains(t, ids, "good")

	data := parseCalendarFeed(t, calendarFeedWithExceptions("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad", "bad,20250602,2\n"), "b")
	_, err = client.StoreGtfsData(t.Context(), data)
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

// go-gtfs drops a trip whose service id has no calendar row while it parses, so such a
// feed still imports. This pins that the compatibility is real rather than assumed.
func TestStoreGtfsDataAcceptsAFeedWithATripOnAnUndefinedService(t *testing.T) {
	files := calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good")
	files["trips.txt"] = "route_id,service_id,trip_id\nr,good,t1\nr,nosuchservice,t2\n"
	files["stop_times.txt"] = twoTripStopTimes

	client := importCalendarFeed(t, files, "9")

	trips, err := client.Queries.ListTrips(t.Context())
	require.NoError(t, err)
	require.Len(t, trips, 1, "only the trip with a calendar row is stored")
	assert.Equal(t, "t1", trips[0].ID)
}

// The undefined-service branch only sees data assembled in memory, because go-gtfs
// drops those trips first. It logs rather than refuses, so such a feed still imports.
func TestValidateAndFilterGTFSDataLogsATripOnAnUndefinedService(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	route := &gtfs.Route{Id: "r"}
	service := &gtfs.Service{Id: "good"}
	data := &gtfs.Static{
		Agencies: []gtfs.Agency{{Id: "a"}},
		Routes:   []gtfs.Route{*route},
		Stops:    []gtfs.Stop{{Id: "st1"}},
		Services: []gtfs.Service{{
			Id:        service.Id,
			Monday:    true,
			StartDate: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
			EndDate:   time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC),
		}},
		Trips: []gtfs.ScheduledTrip{
			{ID: "t1", Route: route, Service: service},
			{ID: "t2", Route: route, Service: &gtfs.Service{Id: "nosuchservice"}},
		},
	}

	err := validateAndFilterGTFSData(data, nil, func(int) string { return "" })
	require.NoError(t, err, "an undefined service reference is not fatal")

	out := buf.String()
	require.Contains(t, out, "trips reference service ids with no calendar or calendar_dates row")
	require.Contains(t, out, "trips=1")
}

// A refused refresh is marked as such, so a caller holding a stored feed can tell the
// refusal apart from a feed it cannot read and keep serving what it has.
func TestStoreGtfsDataMarksARefusedRefresh(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	data := parseCalendarFeed(t, calendarFeed("bad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "b")
	_, err := client.StoreGtfsData(t.Context(), data)
	require.ErrorIs(t, err, ErrRefreshRefused)
}

// The other refusal: the feed defines a service that plans operating dates, but every trip
// uses a service that plans none, so the refresh would replace the stored schedule with one
// where nothing ever runs. It carries the same sentinel, so startup can serve the stored one.
func TestStoreGtfsDataRefusesARefreshWhoseTripsAllUseAnUnplannedService(t *testing.T) {
	client := importCalendarFeed(t, calendarFeed("good,1,1,1,1,1,0,0,20240101,20251231\n", "good"), "a")

	data := parseCalendarFeed(t, calendarFeed("planned,1,1,1,1,1,0,0,20240101,20251231\nbad,1,1,1,1,1,0,0,20251231,20240101\n", "bad"), "b")
	_, err := client.StoreGtfsData(t.Context(), data)
	require.ErrorIs(t, err, ErrRefreshRefused)
}
