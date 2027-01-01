package gtfsdb

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

// newTestClientWithRABA builds a fresh in-memory client populated from testdata/raba.zip.
func newTestClientWithRABA(t *testing.T) *Client {
	t.Helper()

	client, err := NewClient(Config{
		DBPath: ":memory:",
		Env:    appconf.Test,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	rabaBytes, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)

	parsed, err := ParseGtfsData(rabaBytes, "test-raba")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(context.Background(), parsed)
	require.NoError(t, err)

	return client
}

func TestBuildBlockLayoverIndex_PopulatesTable(t *testing.T) {
	client := newTestClientWithRABA(t)
	ctx := context.Background()

	var total int
	err := client.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM block_layover").Scan(&total)
	require.NoError(t, err)
	assert.Greater(t, total, 0, "RABA feed should produce at least one block layover")

	// NOT NULL and the layover_start <= layover_end invariant are enforced by the
	// table schema. Here we only verify the builder doesn't emit empty-string keys
	// (NOT NULL still allows "").
	rows, err := client.DB.QueryContext(ctx, `
		SELECT block_id, route_id, service_id, layover_stop_id, next_trip_id
		FROM block_layover`)
	require.NoError(t, err)
	defer rows.Close()

	checked := 0
	for rows.Next() {
		var blockID, routeID, serviceID, stopID, nextTripID string
		require.NoError(t, rows.Scan(&blockID, &routeID, &serviceID, &stopID, &nextTripID))

		assert.NotEmpty(t, blockID)
		assert.NotEmpty(t, routeID)
		assert.NotEmpty(t, serviceID)
		assert.NotEmpty(t, stopID)
		assert.NotEmpty(t, nextTripID)
		checked++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, total, checked)
}

func TestBuildBlockLayoverIndex_RebuildOnReimport(t *testing.T) {
	client := newTestClientWithRABA(t)
	ctx := context.Background()

	var first int
	require.NoError(t, client.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM block_layover").Scan(&first))
	require.Greater(t, first, 0)

	// Reimport the same feed; the builder clears the table first, so the row
	// count must stay identical (not double).
	rabaBytes, err := os.ReadFile("../testdata/raba.zip")
	require.NoError(t, err)
	parsed, err := ParseGtfsData(rabaBytes, "test-raba-reimport")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(ctx, parsed)
	require.NoError(t, err)

	var second int
	require.NoError(t, client.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM block_layover").Scan(&second))
	assert.Equal(t, first, second, "reimport must not accumulate duplicate layover rows")
}

// TestBuildBlockLayoverIndex_BoundsMatchJava drives the builder with two
// hand-crafted trips in the same block that share a terminal stop with real
// scheduled dwell time, and pins the recorded window to Java's
// BlockTripLayoverTimeComparator definition: layover_start = prev trip's
// last-stop DEPARTURE, layover_end = next trip's first-stop ARRIVAL. Under
// the previous (wrong) code, layover_start used the last-stop ARRIVAL and
// layover_end used the first-stop DEPARTURE, widening the window by the
// dwell at both ends — which caused trips-for-route to falsely report the
// block as in layover while the vehicle was still running its scheduled trip.
func TestBuildBlockLayoverIndex_BoundsMatchJava(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	route := &gtfs.Route{Id: "R1"}
	svc := &gtfs.Service{Id: "SVC-WEEKDAY"}
	terminalStop := &gtfs.Stop{Id: "TERMINAL"}
	otherStop := &gtfs.Stop{Id: "OTHER"}

	// Trip A: OTHER 09:00 → TERMINAL, arrives 10:00, departs 10:20 (20-min dwell).
	// Trip B: TERMINAL, arrives 10:35, departs 10:40 (5-min dwell) → OTHER 11:00.
	// Java's window: [10:20, 10:35] (15 min). Old-buggy window: [10:00, 10:40] (40 min).
	trips := []gtfs.ScheduledTrip{
		{
			ID: "trip-A", Route: route, Service: svc, BlockID: "BLOCK-1",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: otherStop, StopSequence: 1, ArrivalTime: 9 * time.Hour, DepartureTime: 9 * time.Hour},
				{Stop: terminalStop, StopSequence: 2,
					ArrivalTime:   10*time.Hour + 0*time.Minute,
					DepartureTime: 10*time.Hour + 20*time.Minute},
			},
		},
		{
			ID: "trip-B", Route: route, Service: svc, BlockID: "BLOCK-1",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: terminalStop, StopSequence: 1,
					ArrivalTime:   10*time.Hour + 35*time.Minute,
					DepartureTime: 10*time.Hour + 40*time.Minute},
				{Stop: otherStop, StopSequence: 2, ArrivalTime: 11 * time.Hour, DepartureTime: 11 * time.Hour},
			},
		},
	}
	staticData := &gtfs.Static{Trips: trips}

	seedBlockTrips(t, client, "BLOCK-1", "trip-A", "trip-B")

	require.NoError(t, client.buildBlockLayoverIndex(context.Background(), tripEndsOf(staticData.Trips), nil))

	var start, end int64
	var recordedStopID, recordedNextTripID string
	err = client.DB.QueryRow(`
		SELECT layover_stop_id, next_trip_id, layover_start, layover_end
		FROM block_layover WHERE block_id = 'BLOCK-1'`,
	).Scan(&recordedStopID, &recordedNextTripID, &start, &end)
	require.NoError(t, err)

	assert.Equal(t, "TERMINAL", recordedStopID)
	assert.Equal(t, "trip-B", recordedNextTripID)

	expectedStart := int64((10*time.Hour + 20*time.Minute))
	expectedEnd := int64((10*time.Hour + 35*time.Minute))
	assert.Equal(t, expectedStart, start,
		"layover_start must be prev trip's last-stop DEPARTURE (10:20), not arrival (10:00)")
	assert.Equal(t, expectedEnd, end,
		"layover_end must be next trip's first-stop ARRIVAL (10:35), not departure (10:40)")
}

// TestBuildBlockLayoverIndex_SkipsOverlappingTrips exercises the guard at
// helpers.go where next-trip first-stop ARRIVAL precedes prev-trip last-stop
// DEPARTURE (a schedule anomaly). buildBlockLayoverIndex must silently skip
// the pair so the CHECK (layover_start <= layover_end) constraint never fires.
func TestBuildBlockLayoverIndex_SkipsOverlappingTrips(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	route := &gtfs.Route{Id: "R1"}
	svc := &gtfs.Service{Id: "SVC-WEEKDAY"}
	terminalStop := &gtfs.Stop{Id: "TERMINAL"}
	otherStop := &gtfs.Stop{Id: "OTHER"}

	// Trip A departs TERMINAL at 10:20; Trip B arrives at 10:10 (before A departs).
	// Overlap → layoverStart(10:20) > layoverEnd(10:10) → row must be skipped.
	trips := []gtfs.ScheduledTrip{
		{
			ID: "trip-A", Route: route, Service: svc, BlockID: "BLOCK-OVERLAP",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: otherStop, StopSequence: 1, ArrivalTime: 9 * time.Hour, DepartureTime: 9 * time.Hour},
				{Stop: terminalStop, StopSequence: 2,
					ArrivalTime:   10*time.Hour + 0*time.Minute,
					DepartureTime: 10*time.Hour + 20*time.Minute},
			},
		},
		{
			ID: "trip-B", Route: route, Service: svc, BlockID: "BLOCK-OVERLAP",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: terminalStop, StopSequence: 1,
					ArrivalTime:   10*time.Hour + 10*time.Minute,
					DepartureTime: 10*time.Hour + 15*time.Minute},
				{Stop: otherStop, StopSequence: 2, ArrivalTime: 11 * time.Hour, DepartureTime: 11 * time.Hour},
			},
		},
	}
	staticData := &gtfs.Static{Trips: trips}

	seedBlockTrips(t, client, "BLOCK-OVERLAP", "trip-A", "trip-B")

	require.NoError(t, client.buildBlockLayoverIndex(context.Background(), tripEndsOf(staticData.Trips), nil))

	var count int
	err = client.DB.QueryRow(
		`SELECT COUNT(*) FROM block_layover WHERE block_id = 'BLOCK-OVERLAP'`,
	).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "overlapping trip pair must produce no block_layover row")
}

func TestGetActiveLayoverBlockIDsForRoute_MatchesWindow(t *testing.T) {
	client := newTestClientWithRABA(t)
	ctx := context.Background()

	// Pull a real layover from the built index to drive the query with known-good inputs.
	var routeID, serviceID, blockID string
	var start, end int64
	err := client.DB.QueryRowContext(ctx,
		`SELECT route_id, service_id, block_id, layover_start, layover_end FROM block_layover LIMIT 1`,
	).Scan(&routeID, &serviceID, &blockID, &start, &end)
	require.NoError(t, err)

	// Window that straddles the layover: [start-1s, end+1s] must match.
	hits, err := client.Queries.GetActiveLayoverBlockIDsForRoute(ctx, GetActiveLayoverBlockIDsForRouteParams{
		RouteID:        routeID,
		ServiceIds:     []string{serviceID},
		TimeRangeStart: start - 1_000_000_000,
		TimeRangeEnd:   end + 1_000_000_000,
	})
	require.NoError(t, err)
	assert.Contains(t, hits, blockID, "block should be returned when window overlaps its layover")

	// Window entirely after the layover: [end+1s, end+2s] must NOT match.
	miss, err := client.Queries.GetActiveLayoverBlockIDsForRoute(ctx, GetActiveLayoverBlockIDsForRouteParams{
		RouteID:        routeID,
		ServiceIds:     []string{serviceID},
		TimeRangeStart: end + 1_000_000_000,
		TimeRangeEnd:   end + 2_000_000_000,
	})
	require.NoError(t, err)
	assert.NotContains(t, miss, blockID, "block must not be returned when window is after its layover")

	// Wrong route: must return empty.
	wrongRoute, err := client.Queries.GetActiveLayoverBlockIDsForRoute(ctx, GetActiveLayoverBlockIDsForRouteParams{
		RouteID:        "__not_a_real_route__",
		ServiceIds:     []string{serviceID},
		TimeRangeStart: start - 1_000_000_000,
		TimeRangeEnd:   end + 1_000_000_000,
	})
	require.NoError(t, err)
	assert.Empty(t, wrongRoute)

	// Wrong service: must return empty.
	wrongService, err := client.Queries.GetActiveLayoverBlockIDsForRoute(ctx, GetActiveLayoverBlockIDsForRouteParams{
		RouteID:        routeID,
		ServiceIds:     []string{"__not_a_real_service__"},
		TimeRangeStart: start - 1_000_000_000,
		TimeRangeEnd:   end + 1_000_000_000,
	})
	require.NoError(t, err)
	assert.Empty(t, wrongService)
}

// TestBuildBlockLayoverIndex_TiesIgnoreRowOrder covers two trips in one block
// that start at the same time. The layovers must not depend on which of them
// comes first in the feed.
func TestBuildBlockLayoverIndex_TiesIgnoreRowOrder(t *testing.T) {
	svc := &gtfs.Service{Id: "SVC-WEEKDAY"}
	terminalStop := &gtfs.Stop{Id: "TERMINAL"}
	otherStop := &gtfs.Stop{Id: "OTHER"}

	trip := func(id, routeID string, firstStop *gtfs.Stop, start, end time.Duration) gtfs.ScheduledTrip {
		return gtfs.ScheduledTrip{
			ID: id, Route: &gtfs.Route{Id: routeID}, Service: svc, BlockID: "BLOCK-TIE",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: firstStop, StopSequence: 1, ArrivalTime: start, DepartureTime: start},
				{Stop: terminalStop, StopSequence: 2, ArrivalTime: end, DepartureTime: end},
			},
		}
	}
	// B and C are loops on different routes. Both leave TERMINAL at 10:30.
	// B returns at 11:00 and C at 11:10. A arrives before them and D leaves
	// after them, so the order of B and C decides which trip each of the
	// two layovers leads into or comes from.
	tripA := trip("trip-A", "R-A", otherStop, 9*time.Hour, 10*time.Hour)
	tripB := trip("trip-B", "R-B", terminalStop, 10*time.Hour+30*time.Minute, 11*time.Hour)
	tripC := trip("trip-C", "R-C", terminalStop, 10*time.Hour+30*time.Minute, 11*time.Hour+10*time.Minute)
	tripD := trip("trip-D", "R-D", terminalStop, 11*time.Hour+30*time.Minute, 12*time.Hour)

	tests := []struct {
		name  string
		trips []gtfs.ScheduledTrip
	}{
		{"B before C", []gtfs.ScheduledTrip{tripA, tripB, tripC, tripD}},
		{"C before B", []gtfs.ScheduledTrip{tripA, tripC, tripB, tripD}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })

			seedBlockTrips(t, client, "BLOCK-TIE", "trip-A", "trip-B", "trip-C", "trip-D")

			require.NoError(t, client.buildBlockLayoverIndex(context.Background(), tripEndsOf(tt.trips), nil))

			// trip-B sorts before trip-C, so A's layover leads into B on
			// route R-B, and D's layover follows C's 11:10 return. B and C
			// overlap, so neither B→C nor C→B is a layover.
			want := []blockLayoverRow{
				{
					nextTripID: "trip-B",
					routeID:    "R-B",
					stopID:     "TERMINAL",
					start:      int64(10 * time.Hour),
					end:        int64(10*time.Hour + 30*time.Minute),
				},
				{
					nextTripID: "trip-D",
					routeID:    "R-D",
					stopID:     "TERMINAL",
					start:      int64(11*time.Hour + 10*time.Minute),
					end:        int64(11*time.Hour + 30*time.Minute),
				},
			}
			assert.Equal(t, want, queryBlockLayovers(t, client, "BLOCK-TIE"))
		})
	}
}

// TestBuildBlockLayoverIndex_OrdersTripsByFirstArrival covers a trip that
// arrives at its first stop well before it departs. The block is ordered by
// first arrival, as trips.min_arrival_time orders it in the block queries,
// not by first departure.
func TestBuildBlockLayoverIndex_OrdersTripsByFirstArrival(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	route := &gtfs.Route{Id: "R1"}
	svc := &gtfs.Service{Id: "SVC-WEEKDAY"}
	terminalStop := &gtfs.Stop{Id: "TERMINAL"}
	northStop := &gtfs.Stop{Id: "NORTH"}
	otherStop := &gtfs.Stop{Id: "OTHER"}

	// X arrives at TERMINAL at 10:20 and departs at 10:40. Y starts at
	// NORTH at 10:30. By first arrival X comes before Y, so A's layover at
	// TERMINAL leads into X. By first departure Y would come between A and
	// X, and the layover would lead into Y.
	trips := []gtfs.ScheduledTrip{
		{
			ID: "trip-A", Route: route, Service: svc, BlockID: "BLOCK-ARRIVAL",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: otherStop, StopSequence: 1, ArrivalTime: 9 * time.Hour, DepartureTime: 9 * time.Hour},
				{Stop: terminalStop, StopSequence: 2, ArrivalTime: 10 * time.Hour, DepartureTime: 10 * time.Hour},
			},
		},
		{
			ID: "trip-X", Route: route, Service: svc, BlockID: "BLOCK-ARRIVAL",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: terminalStop, StopSequence: 1, ArrivalTime: 10*time.Hour + 20*time.Minute, DepartureTime: 10*time.Hour + 40*time.Minute},
				{Stop: northStop, StopSequence: 2, ArrivalTime: 11 * time.Hour, DepartureTime: 11 * time.Hour},
			},
		},
		{
			ID: "trip-Y", Route: route, Service: svc, BlockID: "BLOCK-ARRIVAL",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: northStop, StopSequence: 1, ArrivalTime: 10*time.Hour + 30*time.Minute, DepartureTime: 10*time.Hour + 30*time.Minute},
				{Stop: northStop, StopSequence: 2, ArrivalTime: 11 * time.Hour, DepartureTime: 11 * time.Hour},
			},
		},
	}

	seedBlockTrips(t, client, "BLOCK-ARRIVAL", "trip-A", "trip-X", "trip-Y")

	require.NoError(t, client.buildBlockLayoverIndex(context.Background(), tripEndsOf(trips), nil))

	want := []blockLayoverRow{{
		nextTripID: "trip-X",
		routeID:    "R1",
		stopID:     "TERMINAL",
		start:      int64(10 * time.Hour),
		end:        int64(10*time.Hour + 20*time.Minute),
	}}
	assert.Equal(t, want, queryBlockLayovers(t, client, "BLOCK-ARRIVAL"))
}

// TestBuildBlockLayoverIndex_TripsWithoutSharedStop covers a bus that starts
// its next trip at another stop, as Java's createLayoverIndices does.
func TestBuildBlockLayoverIndex_TripsWithoutSharedStop(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	svc := &gtfs.Service{Id: "SVC-WEEKDAY"}
	trip := func(id, routeID, firstStop, lastStop string, start, end time.Duration) gtfs.ScheduledTrip {
		return gtfs.ScheduledTrip{
			ID: id, Route: &gtfs.Route{Id: routeID}, Service: svc, BlockID: "BLOCK-MOVE",
			StopTimes: []gtfs.ScheduledStopTime{
				{Stop: &gtfs.Stop{Id: firstStop}, StopSequence: 1, ArrivalTime: start, DepartureTime: start},
				{Stop: &gtfs.Stop{Id: lastStop}, StopSequence: 2, ArrivalTime: end, DepartureTime: end},
			},
		}
	}
	trips := []gtfs.ScheduledTrip{
		trip("trip-A", "R-A", "NORTH", "EAST", 9*time.Hour, 10*time.Hour),
		trip("trip-B", "R-B", "WEST", "SOUTH", 10*time.Hour+30*time.Minute, 11*time.Hour),
	}
	seedBlockTrips(t, client, "BLOCK-MOVE", "trip-A", "trip-B")

	require.NoError(t, client.buildBlockLayoverIndex(t.Context(), tripEndsOf(trips), nil))

	assert.Equal(t, []blockLayoverRow{{
		nextTripID: "trip-B",
		routeID:    "R-B",
		stopID:     "WEST",
		start:      int64(10 * time.Hour),
		end:        int64(10*time.Hour + 30*time.Minute),
	}}, queryBlockLayovers(t, client, "BLOCK-MOVE"))
}

// blockLayoverRow holds the block_layover columns the ordering tests compare.
type blockLayoverRow struct {
	nextTripID, routeID, stopID string
	start, end                  int64
}

// queryBlockLayovers returns the layovers of blockID in time order.
func queryBlockLayovers(t *testing.T, client *Client, blockID string) []blockLayoverRow {
	t.Helper()
	rows, err := client.DB.Query(`SELECT next_trip_id, route_id, layover_stop_id, layover_start, layover_end
		FROM block_layover WHERE block_id = ?
		ORDER BY layover_start, next_trip_id`, blockID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var layovers []blockLayoverRow
	for rows.Next() {
		var l blockLayoverRow
		require.NoError(t, rows.Scan(&l.nextTripID, &l.routeID, &l.stopID, &l.start, &l.end))
		layovers = append(layovers, l)
	}
	require.NoError(t, rows.Err())
	return layovers
}

// seedBlockTrips inserts the trips a block_layover row can point to. Foreign
// keys are off while it does, so the test doesn't need the routes and
// calendar rows the trips would otherwise reference. PRAGMA foreign_keys
// applies to one connection only, so every statement runs on the same
// pinned connection from the pool.
func seedBlockTrips(t *testing.T, client *Client, blockID string, tripIDs ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := client.DB.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)
	for _, tripID := range tripIDs {
		_, err = conn.ExecContext(ctx, `INSERT INTO trips (id, route_id, service_id, block_id) VALUES (?, 'R1', 'SVC-WEEKDAY', ?)`, tripID, blockID)
		require.NoError(t, err)
	}
	_, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)
	require.NoError(t, err)
}

func TestTripEndsOf(t *testing.T) {
	route := &gtfs.Route{Id: "R1"}
	svc := &gtfs.Service{Id: "S1"}
	stop := func(id string) *gtfs.Stop { return &gtfs.Stop{Id: id} }
	trips := []gtfs.ScheduledTrip{
		{ID: "no-stop-times", Route: route, Service: svc},
		{ID: "one-stop", Route: route, Service: svc, BlockID: "B1", StopTimes: []gtfs.ScheduledStopTime{
			{Stop: stop("A"), ArrivalTime: time.Hour, DepartureTime: time.Hour + time.Minute},
		}},
		{ID: "three-stops", Route: route, Service: svc, StopTimes: []gtfs.ScheduledStopTime{
			{Stop: stop("A"), ArrivalTime: 2 * time.Hour, DepartureTime: 2*time.Hour + time.Minute},
			{Stop: stop("B"), ArrivalTime: 3 * time.Hour, DepartureTime: 3 * time.Hour},
			{Stop: stop("C"), ArrivalTime: 4 * time.Hour, DepartureTime: 4*time.Hour + 5*time.Minute},
		}},
	}

	assert.Equal(t, []tripEnds{
		{tripID: "one-stop", routeID: "R1", serviceID: "S1", blockID: "B1",
			firstStopID: "A", firstArrival: time.Hour, firstDeparture: time.Hour + time.Minute,
			lastDeparture: time.Hour + time.Minute},
		{tripID: "three-stops", routeID: "R1", serviceID: "S1",
			firstStopID: "A", firstArrival: 2 * time.Hour, firstDeparture: 2*time.Hour + time.Minute,
			lastDeparture: 4*time.Hour + 5*time.Minute},
	}, tripEndsOf(trips))
}

// tripEndsOf returns the ends of every trip that has stop times, in trip
// order, the way a streamed import collects them.
func tripEndsOf(trips []gtfs.ScheduledTrip) []tripEnds {
	ends := make([]tripEnds, 0, len(trips))
	for i := range trips {
		stopTimes := trips[i].StopTimes
		if len(stopTimes) == 0 {
			continue
		}
		ends = append(ends, newTripEnds(&trips[i], stopTimes[0], stopTimes[len(stopTimes)-1]))
	}
	return ends
}
