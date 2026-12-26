package gtfsdb

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// invertedCalendarFeedZip builds a feed with two services. WEEKDAY is a valid
// Monday-to-Friday service running through 2025. INVERTED has end_date 20281231
// before start_date 20290101, so the calendar table's CHECK would reject it, and
// it also carries one add-exception on 20250601, a Sunday, which WEEKDAY does
// not run.
func invertedCalendarFeedZip(t *testing.T) []byte {
	t.Helper()
	return writeGTFSZip(t, map[string]string{
		"agency.txt": `agency_id,agency_name,agency_url,agency_timezone
TEST_AGENCY,Test Transit,https://test.com,America/Los_Angeles
`,
		"routes.txt": `route_id,agency_id,route_short_name,route_long_name,route_type
ROUTE_1,TEST_AGENCY,1,First Route,3
ROUTE_2,TEST_AGENCY,2,Second Route,3
`,
		"calendar.txt": `service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date
WEEKDAY,1,1,1,1,1,0,0,20250101,20251231
INVERTED,1,1,1,1,1,1,1,20290101,20281231
`,
		"calendar_dates.txt": `service_id,date,exception_type
INVERTED,20250601,1
`,
		"stops.txt": `stop_id,stop_name,stop_lat,stop_lon
STOP1,First Stop,40.7128,-74.0060
STOP2,Second Stop,40.7580,-73.9855
`,
		"trips.txt": `route_id,service_id,trip_id,trip_headsign
ROUTE_1,WEEKDAY,TRIP_WEEKDAY,Downtown
ROUTE_2,INVERTED,TRIP_INVERTED,Uptown
`,
		"stop_times.txt": `trip_id,arrival_time,departure_time,stop_id,stop_sequence
TRIP_WEEKDAY,08:00:00,08:00:00,STOP1,1
TRIP_WEEKDAY,08:15:00,08:15:00,STOP2,2
TRIP_INVERTED,09:00:00,09:00:00,STOP2,1
TRIP_INVERTED,09:15:00,09:15:00,STOP1,2
`,
	})
}

// importInvertedCalendarFeed imports the feed above and returns the client and
// everything the import logged, so a test can assert on the warning as well as
// on what was stored.
func importInvertedCalendarFeed(t *testing.T) (*Client, string) {
	t.Helper()

	client := newTestClient(t)

	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	parsed, err := ParseGtfsData(invertedCalendarFeedZip(t), "test-inverted-calendar")
	require.NoError(t, err)

	_, err = client.StoreGtfsData(context.Background(), parsed)
	require.NoError(t, err, "a calendar row with end_date before start_date must not abort the import")

	return client, buf.String()
}

// TestImportNormalizesCalendarRowWithEndBeforeStart covers the row itself: it is
// stored with every weekday flag cleared and the dates collapsed to the original
// end_date, so no new kind of row appears, and the import reports it once with
// the service id and both original dates.
func TestImportNormalizesCalendarRowWithEndBeforeStart(t *testing.T) {
	client, out := importInvertedCalendarFeed(t)
	ctx := context.Background()

	inverted, err := client.Queries.GetCalendarByServiceID(ctx, "INVERTED")
	require.NoError(t, err)
	require.Zero(t, inverted.Monday+inverted.Tuesday+inverted.Wednesday+inverted.Thursday+
		inverted.Friday+inverted.Saturday+inverted.Sunday,
		"an inverted row plans no regular days")
	require.Equal(t, "20281231", inverted.StartDate, "the dates collapse to the original end_date")
	require.Equal(t, "20281231", inverted.EndDate)

	weekday, err := client.Queries.GetCalendarByServiceID(ctx, "WEEKDAY")
	require.NoError(t, err)
	require.Equal(t, int64(1), weekday.Monday, "a valid service imports unchanged")
	require.Equal(t, int64(0), weekday.Sunday)
	require.Equal(t, "20250101", weekday.StartDate)
	require.Equal(t, "20251231", weekday.EndDate)

	trips, err := client.Queries.ListTrips(ctx)
	require.NoError(t, err)
	require.Len(t, trips, 2, "the trips of both services survive")

	require.Contains(t, out, "end_date before start_date")
	require.Contains(t, out, "services=1")
	require.Contains(t, out, "INVERTED start_date=20290101 end_date=20281231",
		"the warning carries the service id and both original dates")
}

// TestInvertedCalendarServiceRunsOnlyOnItsAddedDate covers what the normalized
// row means for service dates: it has no regular days, so it runs only on the
// dates calendar_dates adds, which is how Java treats the same feed.
func TestInvertedCalendarServiceRunsOnlyOnItsAddedDate(t *testing.T) {
	client, _ := importInvertedCalendarFeed(t)
	ctx := context.Background()

	// 20250601 is a Sunday, so only the add-exception can activate anything.
	sunday, err := client.Queries.GetActiveServiceIDsForDate(ctx, "20250601")
	require.NoError(t, err)
	require.Equal(t, []string{"INVERTED"}, sunday)

	// The next day is a Monday: the valid service runs and the inverted one does not.
	monday, err := client.Queries.GetActiveServiceIDsForDate(ctx, "20250602")
	require.NoError(t, err)
	require.Equal(t, []string{"WEEKDAY"}, monday)

	// 20281231 is the collapsed row's only in-range date, and its cleared weekday
	// flags are what keep it inactive there.
	collapsed, err := client.Queries.GetActiveServiceIDsForDate(ctx, "20281231")
	require.NoError(t, err)
	require.NotContains(t, collapsed, "INVERTED", "the collapsed end date must not activate the inverted service")
}

// TestInvertedCalendarRowDoesNotExtendTheFeedExpiry covers the feed's expiry:
// the inverted row carries a 2028 date, but it plans no regular service, so the
// feed still ends with the valid service in 2025.
func TestInvertedCalendarRowDoesNotExtendTheFeedExpiry(t *testing.T) {
	client, _ := importInvertedCalendarFeed(t)
	ctx := context.Background()

	val, err := client.Queries.GetFeedEndDate(ctx)
	require.NoError(t, err)
	endDate, err := CoalesceYYYYMMDD(val)
	require.NoError(t, err)
	require.Equal(t, "20251231", endDate, "the inverted row's 2028 date must not set the feed's expiry")

	metadata, err := client.Queries.GetImportMetadata(ctx)
	require.NoError(t, err)
	require.True(t, metadata.FeedExpiresAt.Valid, "the import persists an expiry")
	require.Less(t, metadata.FeedExpiresAt.Int64, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Unix(),
		"the persisted expiry comes from the valid service, not from 2028")
}
