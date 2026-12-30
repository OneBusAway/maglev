package gtfsdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/geometry"
)

func storeZip(t *testing.T, client *Client, gtfsZip []byte, source string) {
	t.Helper()
	parsed, err := ParseGtfsData(gtfsZip, source)
	require.NoError(t, err)
	_, err = client.StoreGtfsData(context.Background(), parsed)
	require.NoError(t, err)
}

func TestBuildTripGeometry_PopulatesRABAEquivalently(t *testing.T) {
	client := newTestClientWithRABA(t)
	ctx := context.Background()

	var shapeCount, derivedShapeCount, tripCount, tripGeomCount, stopTimeCount, stopDistCount int
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shapes`).Scan(&shapeCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shape_derived_distances`).Scan(&derivedShapeCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trips`).Scan(&tripCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_geometry`).Scan(&tripGeomCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM stop_times`).Scan(&stopTimeCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_stop_distances`).Scan(&stopDistCount))

	assert.Equal(t, shapeCount, derivedShapeCount, "every shape point must have a derived cumulative distance")
	assert.Equal(t, tripCount, tripGeomCount, "every trip must have a trip_geometry row")
	assert.Equal(t, stopTimeCount, stopDistCount, "every stop_time must have a trip_stop_distances row")

	// Spot-check exact equivalence for memoTestTripID against runtime geometry.
	shapeRows, err := client.Queries.GetShapePointsByTripID(ctx, memoTestTripID)
	require.NoError(t, err)
	require.Greater(t, len(shapeRows), 2)

	pts := make([]gtfs.ShapePoint, len(shapeRows))
	for i, r := range shapeRows {
		require.True(t, r.CumulativeDistanceM.Valid)
		pts[i] = gtfs.ShapePoint{Latitude: r.Lat, Longitude: r.Lon}
	}
	wantCum := geometry.PreCalculateCumulativeDistances(pts)
	for i, r := range shapeRows {
		assert.InDelta(t, wantCum[i], r.CumulativeDistanceM.Float64, 1e-9, "shape point %d", i)
	}

	stopTimes, err := client.Queries.GetStopTimesForTrip(ctx, memoTestTripID)
	require.NoError(t, err)
	stopIDs := make([]string, len(stopTimes))
	for i, st := range stopTimes {
		stopIDs[i] = st.StopID
	}
	stops, err := client.Queries.GetStopsByIDs(ctx, stopIDs)
	require.NoError(t, err)
	stopCoords := make(map[string]geometry.StopCoord, len(stops))
	for _, s := range stops {
		stopCoords[s.ID] = geometry.StopCoord{Lat: s.Lat, Lon: s.Lon}
	}
	wantDists := geometry.ProjectStopsInSequence(stopIDs, stopCoords, pts, wantCum)

	gotRows, err := client.Queries.GetTripStopDistancesForTrip(ctx, memoTestTripID)
	require.NoError(t, err)
	require.Len(t, gotRows, len(stopTimes))
	for i, r := range gotRows {
		assert.Equal(t, stopTimes[i].StopSequence, r.StopSequence)
		assert.InDelta(t, wantDists[i], r.DistanceAlongTripM, 1e-9, "stop %d", i)
	}
}

func TestBuildTripGeometry_EdgeCases(t *testing.T) {
	// Synthetic GTFS feed covering:
	// 1. Repeated stop / loop route (stop S1 visited at seq 1 and seq 3)
	// 2. Two trips sharing shape SH_LOOP with different stop patterns
	// 3. Publisher-supplied bogus shape_dist_traveled (must be ignored)
	// 4. Missing shape_id (shapeless haversine fallback)
	// 5. Single-point shape (shapeless haversine fallback, endpoints preserved)
	// 6. Antimeridian-crossing shape and stops
	// 7. Repeated shape points, and a shape that is one point repeated
	gtfsZip := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Test Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nSVC1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"S1,Loop Start,0.0,0.0\n" +
			"S2,Loop Mid,0.0,0.01\n" +
			"S3,Loop Far,0.0,0.02\n" +
			"AM1,West of Date Line,0.0,179.999\n" +
			"AM2,East of Date Line,0.0,-179.999\n",
		"shapes.txt": "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence,shape_dist_traveled\n" +
			"SH_LOOP,0.0,0.0,1,999999\n" +
			"SH_LOOP,0.0,0.01,2,888888\n" +
			"SH_LOOP,0.0,0.02,3,777777\n" +
			"SH_LOOP,0.0,0.0,4,666666\n" +
			"SH_ONE,1.0,2.0,1,0\n" +
			"SH_AM,0.0,179.998,1,0\n" +
			"SH_AM,0.0,-179.998,2,0\n" +
			"SH_DUP,0.0,0.0,1,0\n" +
			"SH_DUP,0.0,0.01,2,0\n" +
			"SH_DUP,0.0,0.01,3,0\n" +
			"SH_DUP,0.0,0.02,4,0\n" +
			"SH_SAME,1.0,2.0,1,0\n" +
			"SH_SAME,1.0,2.0,2,0\n",
		"trips.txt": "route_id,service_id,trip_id,shape_id\n" +
			"R1,SVC1,T_LOOP,SH_LOOP\n" +
			"R1,SVC1,T_SHORT,SH_LOOP\n" +
			"R1,SVC1,T_SHAPELESS,\n" +
			"R1,SVC1,T_ONEPT,SH_ONE\n" +
			"R1,SVC1,T_AM,SH_AM\n" +
			"R1,SVC1,T_DUP,SH_DUP\n" +
			"R1,SVC1,T_SAME,SH_SAME\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence,shape_dist_traveled\n" +
			"T_LOOP,08:00:00,08:00:00,S1,1,12345\n" +
			"T_LOOP,08:05:00,08:05:00,S2,2,23456\n" +
			"T_LOOP,08:10:00,08:10:00,S3,3,34567\n" +
			"T_LOOP,08:15:00,08:15:00,S1,4,45678\n" +
			"T_SHORT,09:00:00,09:00:00,S1,1,0\n" +
			"T_SHORT,09:05:00,09:05:00,S3,2,0\n" +
			"T_SHAPELESS,10:00:00,10:00:00,S1,1,0\n" +
			"T_SHAPELESS,10:05:00,10:05:00,S2,2,0\n" +
			"T_ONEPT,11:00:00,11:00:00,S1,1,0\n" +
			"T_ONEPT,11:05:00,11:05:00,S2,2,0\n" +
			"T_AM,12:00:00,12:00:00,AM1,1,0\n" +
			"T_AM,12:05:00,12:05:00,AM2,2,0\n" +
			"T_DUP,13:00:00,13:00:00,S1,1,0\n" +
			"T_DUP,13:05:00,13:05:00,S3,2,0\n" +
			"T_SAME,14:00:00,14:00:00,S1,1,0\n" +
			"T_SAME,14:05:00,14:05:00,S2,2,0\n",
	})

	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	storeZip(t, client, gtfsZip, "edge-cases.zip")

	// 1. Loop trip: repeated stop S1 at seq 1 (0m) and seq 4 (end of loop > seq 3).
	loopDists, err := client.Queries.GetTripStopDistancesForTrip(ctx, "T_LOOP")
	require.NoError(t, err)
	require.Len(t, loopDists, 4)
	assert.InDelta(t, 0.0, loopDists[0].DistanceAlongTripM, 1e-3)
	assert.Greater(t, loopDists[1].DistanceAlongTripM, loopDists[0].DistanceAlongTripM)
	assert.Greater(t, loopDists[2].DistanceAlongTripM, loopDists[1].DistanceAlongTripM)
	assert.Greater(t, loopDists[3].DistanceAlongTripM, loopDists[2].DistanceAlongTripM, "second visit to S1 must be at loop end, not 0")
	// Bogus publisher shape_dist_traveled (12345..45678) must not leak into derived distances.
	assert.Less(t, loopDists[3].DistanceAlongTripM, 10000.0)

	// 2. T_SHORT shares SH_LOOP with a different stop pattern (S1 -> S3).
	shortDists, err := client.Queries.GetTripStopDistancesForTrip(ctx, "T_SHORT")
	require.NoError(t, err)
	require.Len(t, shortDists, 2)
	assert.InDelta(t, 0.0, shortDists[0].DistanceAlongTripM, 1e-3)
	assert.InDelta(t, loopDists[2].DistanceAlongTripM, shortDists[1].DistanceAlongTripM, 1e-3)

	// 3. Shapeless trip uses haversine fallback and records has_shape = 0.
	var shapelessTotal float64
	var shapelessHasShape int
	var startLat sql.NullFloat64
	require.NoError(t, client.DB.QueryRowContext(ctx,
		`SELECT total_distance_m, has_shape, shape_start_lat FROM trip_geometry WHERE trip_id = 'T_SHAPELESS'`,
	).Scan(&shapelessTotal, &shapelessHasShape, &startLat))
	assert.Equal(t, 0, shapelessHasShape)
	assert.False(t, startLat.Valid)
	assert.InDelta(t, geometry.Distance(0, 0, 0, 0.01), shapelessTotal, 1e-3)

	// 4. Single-point shape falls back to haversine (has_shape = 0) but keeps shape endpoints.
	var onePtHasShape int
	var onePtStartLat, onePtStartLon sql.NullFloat64
	require.NoError(t, client.DB.QueryRowContext(ctx,
		`SELECT has_shape, shape_start_lat, shape_start_lon FROM trip_geometry WHERE trip_id = 'T_ONEPT'`,
	).Scan(&onePtHasShape, &onePtStartLat, &onePtStartLon))
	assert.Equal(t, 0, onePtHasShape)
	assert.True(t, onePtStartLat.Valid)
	assert.InDelta(t, 1.0, onePtStartLat.Float64, 1e-9)
	assert.InDelta(t, 2.0, onePtStartLon.Float64, 1e-9)

	// 5. Antimeridian crossing: AM1 -> AM2 are ~222m apart, not halfway around Earth.
	amDists, err := client.Queries.GetTripStopDistancesForTrip(ctx, "T_AM")
	require.NoError(t, err)
	require.Len(t, amDists, 2)
	assert.Greater(t, amDists[1].DistanceAlongTripM, amDists[0].DistanceAlongTripM)
	assert.Less(t, amDists[1].DistanceAlongTripM-amDists[0].DistanceAlongTripM, 500.0)

	// 6. A repeated point keeps a row with the distance of the point it repeats.
	dupRows, err := client.Queries.GetShapePointsByTripID(ctx, "T_DUP")
	require.NoError(t, err)
	require.Len(t, dupRows, 4)
	segment := geometry.Distance(0, 0, 0, 0.01)
	for i, want := range []float64{0, segment, segment, 2 * segment} {
		assert.InDelta(t, want, dupRows[i].CumulativeDistanceM.Float64, 1e-3, "shape point %d", i)
	}
	dupDists, err := client.Queries.GetTripStopDistancesForTrip(ctx, "T_DUP")
	require.NoError(t, err)
	require.Len(t, dupDists, 2)
	assert.InDelta(t, 2*segment, dupDists[1].DistanceAlongTripM, 1e-3)

	// 7. One point repeated has no segments, so it counts as a 1-point shape.
	var sameHasShape int
	var sameTotal float64
	require.NoError(t, client.DB.QueryRowContext(ctx,
		`SELECT has_shape, total_distance_m FROM trip_geometry WHERE trip_id = 'T_SAME'`,
	).Scan(&sameHasShape, &sameTotal))
	assert.Equal(t, 0, sameHasShape)
	assert.InDelta(t, segment, sameTotal, 1e-3)
}

func TestTripGeometry_UnchangedFeedIsReimportedAfterUpgrade(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	client, err := NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	require.NoError(t, err)

	ctx := context.Background()
	gtfsZip := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nST1,One,40.0,-122.0\nST2,Two,40.01,-122.0\n",
		"shapes.txt":   "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nSH1,40.0,-122.0,1\nSH1,40.01,-122.0,2\n",
		"trips.txt":    "route_id,service_id,trip_id,shape_id\nR1,S1,T1,SH1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T1,08:00:00,08:00:00,ST1,1\nT1,08:10:00,08:10:00,ST2,2\n",
	})
	storeZip(t, client, gtfsZip, "feed.zip")

	// Simulate a database from schema version 6, before the geometry tables.
	_, err = client.DB.ExecContext(ctx, `
		DROP TABLE trip_stop_distances;
		DROP TABLE trip_geometry;
		DROP TABLE shape_derived_distances;
		PRAGMA user_version = 6;
	`)
	require.NoError(t, err)
	require.NoError(t, client.Close())

	// The migration clears the stored feed hash, so storing the same feed again
	// must import it and fill the geometry tables.
	reopened, err := NewClient(Config{DBPath: dbPath, Env: appconf.Development})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	parsed, err := ParseGtfsData(gtfsZip, "feed.zip")
	require.NoError(t, err)
	changed, err := reopened.StoreGtfsData(ctx, parsed)
	require.NoError(t, err)
	assert.True(t, changed, "the upgrade must force a re-import of the unchanged feed")

	var userVersion, shapeCount, tripCount, stopDistCount int
	require.NoError(t, reopened.DB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion))
	require.NoError(t, reopened.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shape_derived_distances`).Scan(&shapeCount))
	require.NoError(t, reopened.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_geometry`).Scan(&tripCount))
	require.NoError(t, reopened.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_stop_distances`).Scan(&stopDistCount))

	assert.Equal(t, schemaVersion, userVersion)
	assert.Equal(t, 2, shapeCount)
	assert.Equal(t, 1, tripCount)
	assert.Equal(t, 2, stopDistCount)
}

func TestBuildTripGeometry_ReloadReplacesDerivedRowsWithoutOrphans(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	feedV1 := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nST1,One,40.0,-122.0\nST2,Two,40.01,-122.0\n",
		"shapes.txt":   "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nSH1,40.0,-122.0,1\nSH1,40.01,-122.0,2\n",
		"trips.txt":    "route_id,service_id,trip_id,shape_id\nR1,S1,T_OLD,SH1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T_OLD,08:00:00,08:00:00,ST1,1\nT_OLD,08:10:00,08:10:00,ST2,2\n",
	})
	storeZip(t, client, feedV1, "feed.zip")

	feedV2 := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nST1,One,40.0,-122.0\nST2,Two,40.02,-122.0\n",
		"shapes.txt":   "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nSH2,40.0,-122.0,1\nSH2,40.02,-122.0,2\n",
		"trips.txt":    "route_id,service_id,trip_id,shape_id\nR1,S1,T_NEW,SH2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T_NEW,09:00:00,09:00:00,ST1,1\nT_NEW,09:15:00,09:15:00,ST2,2\n",
	})
	storeZip(t, client, feedV2, "feed.zip")

	var oldShapeCount, oldTripCount, newTripCount int
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shape_derived_distances WHERE shape_id = 'SH1'`).Scan(&oldShapeCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_geometry WHERE trip_id = 'T_OLD'`).Scan(&oldTripCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_geometry WHERE trip_id = 'T_NEW'`).Scan(&newTripCount))

	assert.Equal(t, 0, oldShapeCount, "old shape derived distances must be cleared on reload")
	assert.Equal(t, 0, oldTripCount, "old trip geometry must be cleared on reload")
	assert.Equal(t, 1, newTripCount, "new trip geometry must be populated on reload")
}

func TestBuildTripGeometry_RollbackPreservesPriorData(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx := context.Background()
	feedV1 := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nST1,One,40.0,-122.0\nST2,Two,40.01,-122.0\n",
		"shapes.txt":   "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nSH1,40.0,-122.0,1\nSH1,40.01,-122.0,2\n",
		"trips.txt":    "route_id,service_id,trip_id,shape_id\nR1,S1,T_KEEP,SH1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T_KEEP,08:00:00,08:00:00,ST1,1\nT_KEEP,08:10:00,08:10:00,ST2,2\n",
	})
	storeZip(t, client, feedV1, "feed.zip")

	// Force a failure during replacement import when inserting derived stop distances.
	_, err = client.DB.ExecContext(ctx, `
		CREATE TRIGGER fail_trip_stop_distances_insert
		BEFORE INSERT ON trip_stop_distances
		BEGIN
			SELECT RAISE(ABORT, 'forced geometry build failure');
		END;
	`)
	require.NoError(t, err)

	feedV2 := writeGTFSZip(t, map[string]string{
		"agency.txt":   "agency_id,agency_name,agency_url,agency_timezone\nA1,Agency,https://example.com,UTC\n",
		"routes.txt":   "route_id,agency_id,route_short_name,route_long_name,route_type\nR1,A1,1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nS1,1,1,1,1,1,1,1,20250101,20261231\n",
		"stops.txt":    "stop_id,stop_name,stop_lat,stop_lon\nST1,One,40.0,-122.0\nST2,Two,40.02,-122.0\n",
		"shapes.txt":   "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nSH2,40.0,-122.0,1\nSH2,40.02,-122.0,2\n",
		"trips.txt":    "route_id,service_id,trip_id,shape_id\nR1,S1,T_FAIL,SH2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"T_FAIL,09:00:00,09:00:00,ST1,1\nT_FAIL,09:15:00,09:15:00,ST2,2\n",
	})
	parsedV2, err := ParseGtfsData(feedV2, "feed.zip")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(ctx, parsedV2)
	require.Error(t, err, "replacement import must fail when derived geometry insert fails")

	_, err = client.DB.ExecContext(ctx, `DROP TRIGGER fail_trip_stop_distances_insert`)
	require.NoError(t, err)

	var shapeCount, tripCount, stopDistCount, baseTripCount int
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trips WHERE id = 'T_KEEP'`).Scan(&baseTripCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shape_derived_distances WHERE shape_id = 'SH1'`).Scan(&shapeCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_geometry WHERE trip_id = 'T_KEEP'`).Scan(&tripCount))
	require.NoError(t, client.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM trip_stop_distances WHERE trip_id = 'T_KEEP'`).Scan(&stopDistCount))
	assert.Equal(t, 1, baseTripCount)
	assert.Equal(t, 2, shapeCount)
	assert.Equal(t, 1, tripCount)
	assert.Equal(t, 2, stopDistCount)
}
