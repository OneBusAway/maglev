package gtfsdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/nulls"
)

func TestPerformDatabaseMigration_Idempotency(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	assert.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("failed to close database: %v", err)
		}
	})

	ctx := context.Background()

	// 1. First run should succeed and create tables
	err = performDatabaseMigration(ctx, db)
	assert.NoError(t, err, "First migration should succeed")

	// 2. Second run should also succeed without error (idempotent IF NOT EXISTS clauses)
	err = performDatabaseMigration(ctx, db)
	assert.NoError(t, err, "Second migration should be idempotent and succeed")
}

func TestNewClient_DoesNotChangeSchemaOnReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "migration.db")
	client, err := NewClient(Config{
		DBPath: dbPath,
		Env:    appconf.Development,
	})
	require.NoError(t, err)
	var versionBefore int
	err = client.DB.QueryRowContext(
		ctx,
		"PRAGMA schema_version",
	).Scan(&versionBefore)
	require.NoError(t, err)
	var userVersionBefore int
	err = client.DB.QueryRowContext(
		ctx,
		"PRAGMA user_version",
	).Scan(&userVersionBefore)

	require.NoError(t, err)
	require.Equal(t, schemaVersion, userVersionBefore)
	require.NoError(t, client.Close())
	client, err = NewClient(Config{
		DBPath: dbPath,
		Env:    appconf.Development,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})
	var versionAfter int
	err = client.DB.QueryRowContext(
		ctx,
		"PRAGMA schema_version",
	).Scan(&versionAfter)
	require.NoError(t, err)
	require.Equal(t, versionBefore, versionAfter,
		"reopening an initialized database should not change its schema")
	var userVersionAfter int
	err = client.DB.QueryRowContext(
		ctx,
		"PRAGMA user_version",
	).Scan(&userVersionAfter)

	require.NoError(t, err)
	require.Equal(t, userVersionBefore, userVersionAfter)
}

func TestPerformDatabaseMigration_ErrorHandling(t *testing.T) {
	db, err := sql.Open(DriverName, DSN(filepath.Join(t.TempDir(), "rollback.db")))
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("failed to close database: %v", err)
		}
	})

	// This test mutates the package-level ddl variable.
	// Do NOT add t.Parallel() to this test or any test that calls performDatabaseMigration.
	originalDDL := ddl
	defer func() { ddl = originalDDL }()

	// Inject malformed SQL to simulate a corrupted migration file
	ddl = "CREATE TABLE valid_table (id INT); -- migrate\n THIS IS INVALID SQL;"

	ctx := context.Background()
	err = performDatabaseMigration(ctx, db)

	require.Error(t, err, "Migration should fail on invalid SQL")
	assert.ErrorContains(t, err, "error executing DDL statement")
	var tableCount int
	err = db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'valid_table'",
	).Scan(&tableCount)

	require.NoError(t, err)
	assert.Zero(t, tableCount, "Partial schema changes should be rolled back")

	// Verify a failed migration did not advance the schema version.
	var version int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)

	require.NoError(t, err)
	assert.Zero(t, version, "Failed migration should not advance user_version")
}

func TestPerformDatabaseMigration_RecreatesTriggers(t *testing.T) {
	// File-backed so the second migration runs against an existing database.
	db, err := sql.Open(DriverName, DSN(filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("failed to close database: %v", err)
		}
	})

	ctx := t.Context()
	require.NoError(t, performDatabaseMigration(ctx, db))

	exec := func(query string) {
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, query)
	}
	count := func(query string) int {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&n), query)
		return n
	}

	// Rows for the update and delete checks, inserted while the real triggers
	// exist so those checks do not depend on the insert triggers.
	exec(`INSERT INTO stops (id, lat, lon) VALUES ('s-upd', 20.0, -122.0), ('s-del', 10.0, -122.0)`)
	exec(`INSERT INTO agencies (id, name, url, timezone) VALUES ('a', 'A', 'http://a', 'UTC')`)
	exec(`INSERT INTO routes (id, agency_id, long_name, type) VALUES ('r-upd', 'a', 'updold', 3), ('r-del', 'a', 'delword', 3)`)

	// Replace each trigger with a no-op, as an older schema.sql would have left it.
	stubs := []string{
		`DROP TRIGGER IF EXISTS routes_fts_ai; CREATE TRIGGER routes_fts_ai AFTER INSERT ON routes BEGIN SELECT 1; END;`,
		`DROP TRIGGER IF EXISTS routes_fts_ad; CREATE TRIGGER routes_fts_ad AFTER DELETE ON routes BEGIN SELECT 1; END;`,
		`DROP TRIGGER IF EXISTS routes_fts_au; CREATE TRIGGER routes_fts_au AFTER UPDATE ON routes BEGIN SELECT 1; END;`,
		`DROP TRIGGER IF EXISTS stops_rtree_insert_trigger; CREATE TRIGGER stops_rtree_insert_trigger AFTER INSERT ON stops BEGIN SELECT 1; END;`,
		`DROP TRIGGER IF EXISTS stops_rtree_update_trigger; CREATE TRIGGER stops_rtree_update_trigger AFTER UPDATE ON stops BEGIN SELECT 1; END;`,
		`DROP TRIGGER IF EXISTS stops_rtree_delete_trigger; CREATE TRIGGER stops_rtree_delete_trigger AFTER DELETE ON stops BEGIN SELECT 1; END;`,
	}
	for _, stub := range stubs {
		exec(stub)
	}
	// Simulate a legacy database that needs a schema upgrade.
	exec("PRAGMA user_version = 0")
	require.NoError(t, performDatabaseMigration(ctx, db))

	exec(`INSERT INTO stops (id, lat, lon) VALUES ('s-ins', 30.0, -122.0)`)
	assert.Equal(t, 1, count(`SELECT COUNT(*) FROM stops_rtree WHERE min_lat = 30.0`), "stops_rtree_insert_trigger")
	exec(`UPDATE stops SET lat = 21.0 WHERE id = 's-upd'`)
	assert.Equal(t, 1, count(`SELECT COUNT(*) FROM stops_rtree WHERE min_lat = 21.0`), "stops_rtree_update_trigger")
	exec(`DELETE FROM stops WHERE id = 's-del'`)
	assert.Equal(t, 0, count(`SELECT COUNT(*) FROM stops_rtree WHERE min_lat = 10.0`), "stops_rtree_delete_trigger")

	exec(`INSERT INTO routes (id, agency_id, long_name, type) VALUES ('r-ins', 'a', 'insword', 3)`)
	assert.Equal(t, 1, count(`SELECT COUNT(*) FROM routes_fts WHERE routes_fts MATCH 'insword'`), "routes_fts_ai")
	exec(`UPDATE routes SET long_name = 'updnew' WHERE id = 'r-upd'`)
	assert.Equal(t, 1, count(`SELECT COUNT(*) FROM routes_fts WHERE routes_fts MATCH 'updnew'`), "routes_fts_au")
	exec(`DELETE FROM routes WHERE id = 'r-del'`)
	assert.Equal(t, 0, count(`SELECT COUNT(*) FROM routes_fts WHERE routes_fts MATCH 'delword'`), "routes_fts_ad")
}

func TestProcessAndStoreGTFSData_ValidationFailurePreservesData(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	assert.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("failed to close database: %v", err)
		}
	})

	ctx := context.Background()
	err = performDatabaseMigration(ctx, db)
	assert.NoError(t, err)

	client := &Client{
		DB:      db,
		Queries: New(db),
		config:  Config{Env: appconf.Test},
	}

	// 1. Read and load valid GTFS bytes
	validBytes, err := os.ReadFile("../testdata/gtfs.zip")
	if err != nil {
		t.Skip("Skipping test: testdata/gtfs.zip not found")
	}

	parsedValid, err := ParseGtfsData(validBytes, "test-source-valid")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), parsedValid)
	assert.NoError(t, err, "First import should succeed")

	counts, err := client.TableCounts()
	assert.NoError(t, err)
	assert.Greater(t, counts["routes"], 0, "Valid data should be imported")
	originalRouteCount := counts["routes"]

	// 2. Create a GTFS feed that passes the parser but fails OUR structural validation
	// We do this by creating a trip that has no stop times.
	files := map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\n1,BrokenFeed,http://test.com,America/Los_Angeles",
		"routes.txt":     "route_id,agency_id,route_short_name,route_type\n1,1,BrokenRoute,3",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\n1,BrokenStop,47.6,-122.3",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n1,1,1,1,1,1,1,1,20230101,20240101",
		"trips.txt":      "route_id,service_id,trip_id\n1,1,trip_1",                     // Trip exists
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n", // But has NO stop times
	}

	invalidBytes := writeGTFSZip(t, files)

	// 3. Attempt to parse+validate structurally invalid data.
	// Validation now happens during ParseGtfsData, before the DB is touched,
	// so the original working data must remain intact.
	_, err = ParseGtfsData(invalidBytes, "test-source-invalid")
	assert.Error(t, err, "Parse should fail structural validation")
	assert.Contains(t, err.Error(), "validation failed")

	// 4. Verify original data was NOT cleared
	countsAfter, err := client.TableCounts()
	assert.NoError(t, err)
	assert.Equal(t, originalRouteCount, countsAfter["routes"], "Database should remain intact after validation failure")
}

type queryMetricCall struct {
	queryName string
	op        string
	hadErr    bool
}

type testQueryMetricsRecorder struct {
	calls []queryMetricCall
}

func (r *testQueryMetricsRecorder) RecordDBQuery(queryName, op string, err error) {
	r.calls = append(r.calls, queryMetricCall{
		queryName: queryName,
		op:        op,
		hadErr:    err != nil,
	})
}

func TestSlowQueryDB_RecordsQueryMetrics(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	recorder := &testQueryMetricsRecorder{}

	wrapper := newMetricsWrapper(db)
	wrapper.queryMetrics = recorder

	_, err = wrapper.QueryContext(ctx, "-- name: ListAgencies :many\nSELECT 1")
	require.NoError(t, err)

	_, err = wrapper.ExecContext(ctx, "-- name: BrokenExec :exec\nTHIS IS INVALID SQL")
	require.Error(t, err)

	row := wrapper.QueryRowContext(ctx, "SELECT 1")
	var n int
	require.NoError(t, row.Scan(&n))
	assert.Equal(t, 1, n)

	require.Len(t, recorder.calls, 3)
	assert.Equal(t, queryMetricCall{queryName: "ListAgencies", op: "query", hadErr: false}, recorder.calls[0])
	assert.Equal(t, queryMetricCall{queryName: "BrokenExec", op: "exec", hadErr: true}, recorder.calls[1])
	assert.Equal(t, queryMetricCall{queryName: "unknown", op: "query_row", hadErr: false}, recorder.calls[2])
}

func TestNewClient_RecordsQueryMetricsWhenOnlyMetricsEnabled(t *testing.T) {
	originalDDL := ddl
	ddl = `
	CREATE TABLE IF NOT EXISTS agencies (
        id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        url TEXT NOT NULL,
        timezone TEXT NOT NULL,
        lang TEXT,
        phone TEXT,
        fare_url TEXT,
        email TEXT
    );
    CREATE TABLE IF NOT EXISTS stop_agencies (
        stop_id TEXT NOT NULL,
        agency_id TEXT NOT NULL,
        PRIMARY KEY (stop_id, agency_id)
    );
    CREATE TABLE IF NOT EXISTS stop_routes (
        stop_id TEXT NOT NULL,
        route_id TEXT NOT NULL,
        PRIMARY KEY (stop_id, route_id)
    );
    CREATE TABLE IF NOT EXISTS routes (
        id TEXT PRIMARY KEY
    );
    CREATE TABLE IF NOT EXISTS trips (
        id TEXT PRIMARY KEY,
        route_id TEXT NOT NULL,
		block_id TEXT,
		service_id TEXT NOT NULL
    );
	CREATE TABLE IF NOT EXISTS block_trip_entry (
        trip_id TEXT NOT NULL,
        block_id TEXT
    );
    CREATE TABLE IF NOT EXISTS stop_times (
        trip_id TEXT NOT NULL
    );
	CREATE TABLE IF NOT EXISTS stops (
    	id TEXT PRIMARY KEY,
    	code TEXT
	);
`
	t.Cleanup(func() {
		ddl = originalDDL
	})

	recorder := &testQueryMetricsRecorder{}
	config := Config{
		DBPath:               ":memory:",
		Env:                  appconf.Test,
		QueryMetricsRecorder: recorder,
	}

	client, err := NewClient(config)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})

	agencies, err := client.Queries.ListAgencies(context.Background())
	require.NoError(t, err)
	assert.Empty(t, agencies)

	require.Len(t, recorder.calls, 1)
	assert.Equal(t, queryMetricCall{queryName: "ListAgencies", op: "query", hadErr: false}, recorder.calls[0])
}

func TestExtractQueryName(t *testing.T) {
	testCases := []struct {
		name     string
		query    string
		expected string
	}{
		{
			name:     "sqlc header present",
			query:    "-- name: GetTrip :one\nSELECT * FROM trips",
			expected: "GetTrip",
		},
		{
			name:     "leading blank lines before sqlc header",
			query:    "\n\n-- name: ListStops :many\nSELECT * FROM stops",
			expected: "ListStops",
		},
		{
			name:     "non-sqlc comment only",
			query:    "-- hello\nSELECT 1",
			expected: "unknown",
		},
		{
			name:     "no header",
			query:    "SELECT 1",
			expected: "unknown",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, extractQueryName(tc.query))
		})
	}
}

// TestTrimQuery verifies whitespace collapse and truncation.
func TestTrimQuery(t *testing.T) {
	long := "SELECT " + string(make([]byte, 200))
	result := trimQuery(long)
	assert.LessOrEqual(t, len(result), 124, "trimQuery must truncate to ≤120 chars + ellipsis")
	assert.True(t, len(trimQuery("  SELECT\n  1  ")) < len("  SELECT\n  1  "),
		"trimQuery must collapse whitespace")
}

func newFeedExpiryTestDB(t *testing.T) (*sql.DB, *Queries) {
	t.Helper()
	db, err := sql.Open(DriverName, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })

	_, err = db.Exec(`
		CREATE TABLE agencies (
			id TEXT PRIMARY KEY, name TEXT, url TEXT, timezone TEXT,
			lang TEXT, phone TEXT, fare_url TEXT, email TEXT
		);
		INSERT INTO agencies (id, name, url, timezone) VALUES ('1', 'Test', 'https://example.com', 'UTC');
		CREATE TABLE calendar (
			id TEXT NOT NULL DEFAULT 'used',
			end_date TEXT,
			monday INTEGER NOT NULL DEFAULT 1,
			tuesday INTEGER NOT NULL DEFAULT 1,
			wednesday INTEGER NOT NULL DEFAULT 1,
			thursday INTEGER NOT NULL DEFAULT 1,
			friday INTEGER NOT NULL DEFAULT 1,
			saturday INTEGER NOT NULL DEFAULT 1,
			sunday INTEGER NOT NULL DEFAULT 1
		);
		CREATE TABLE calendar_dates (service_id TEXT NOT NULL DEFAULT 'used', date TEXT, exception_type INTEGER);
		CREATE TABLE trips (service_id TEXT NOT NULL, max_departure_time INTEGER);
		INSERT INTO trips (service_id) VALUES ('used');
		CREATE TABLE import_metadata (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			file_hash TEXT NOT NULL,
			import_time INTEGER NOT NULL,
			file_source TEXT NOT NULL,
			feed_expires_at INTEGER
		);
		INSERT INTO import_metadata (id, file_hash, import_time, file_source) VALUES (1, '', 0, '');
		CREATE TABLE feed_info (
			feed_id TEXT NOT NULL PRIMARY KEY,
			publisher_name TEXT NOT NULL,
			publisher_url TEXT NOT NULL,
			lang TEXT NOT NULL,
			default_lang TEXT,
			start_date TEXT,
			end_date TEXT,
			version TEXT,
			contact_email TEXT,
			contact_url TEXT
		);
	`)
	require.NoError(t, err)
	return db, New(db)
}

func TestCoalesceYYYYMMDD(t *testing.T) {
	s, err := CoalesceYYYYMMDD(nil)
	require.NoError(t, err)
	assert.Empty(t, s)

	s, err = CoalesceYYYYMMDD("20240101")
	require.NoError(t, err)
	assert.Equal(t, "20240101", s)

	s, err = CoalesceYYYYMMDD([]byte("20251231"))
	require.NoError(t, err)
	assert.Equal(t, "20251231", s)

	_, err = CoalesceYYYYMMDD(42)
	require.ErrorContains(t, err, "unexpected type for YYYYMMDD column")
}

func TestUpdateFeedExpiresAtFromCalendar(t *testing.T) {
	ctx := context.Background()
	db, q := newFeedExpiryTestDB(t)
	readExpiresAt := func(t *testing.T) sql.NullInt64 {
		t.Helper()
		md, err := q.GetImportMetadata(ctx)
		require.NoError(t, err)
		return md.FeedExpiresAt
	}

	// 1. Empty calendar → feed_expires_at stays NULL.
	require.NoError(t, updateFeedExpiresAtFromCalendar(ctx, q))
	assert.False(t, readExpiresAt(t).Valid, "Should be NULL when no calendar dates exist")

	// 2. Valid calendar end date → parse and persist.
	_, err := db.Exec("INSERT INTO calendar (end_date) VALUES ('20260401')")
	require.NoError(t, err)
	require.NoError(t, updateFeedExpiresAtFromCalendar(ctx, q))
	expected, _ := time.Parse("20060102150405", "20260401235959")
	got := readExpiresAt(t)
	require.True(t, got.Valid)
	assert.Equal(t, expected.Unix(), got.Int64)

	// 3. A row with no weekday flags plans no regular service, so it cannot
	// move the expiry. That is how a calendar row whose end_date came before
	// its start_date is stored.
	_, err = db.Exec(`INSERT INTO calendar
		(end_date, monday, tuesday, wednesday, thursday, friday, saturday, sunday)
		VALUES ('20280401', 0, 0, 0, 0, 0, 0, 0)`)
	require.NoError(t, err)
	require.NoError(t, updateFeedExpiresAtFromCalendar(ctx, q))
	assert.Equal(t, expected.Unix(), readExpiresAt(t).Int64,
		"a calendar row with no weekday flags must not extend the feed's expiry")

	// 4. Re-running with empty calendar resets to NULL.
	_, err = db.Exec("DELETE FROM calendar")
	require.NoError(t, err)
	require.NoError(t, updateFeedExpiresAtFromCalendar(ctx, q))
	assert.False(t, readExpiresAt(t).Valid, "Should reset to NULL after empty re-import")

	// 4. calendar_dates exception_type=1 with later date overrides calendar end_date.
	_, err = db.Exec("INSERT INTO calendar (end_date) VALUES ('20260401')")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO calendar_dates (date, exception_type) VALUES ('20260405', 1)")
	require.NoError(t, err)
	// exception_type=2 (removed) should NOT extend the expiry.
	_, err = db.Exec("INSERT INTO calendar_dates (date, exception_type) VALUES ('20260410', 2)")
	require.NoError(t, err)

	require.NoError(t, updateFeedExpiresAtFromCalendar(ctx, q))
	expected2, _ := time.Parse("20060102150405", "20260405235959")
	got = readExpiresAt(t)
	require.True(t, got.Valid)
	assert.Equal(t, expected2.Unix(), got.Int64)
}

func blocklessTripFeedZip(t *testing.T) []byte {
	t.Helper()

	files := map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nA,Test,http://example.com,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_type\nR1,A,1,3\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nS1,Stop 1,47.60,-122.30\nS2,Stop 2,47.61,-122.31\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nWK,1,1,1,1,1,1,1,20250101,20351231\n",
		"trips.txt":      "route_id,service_id,trip_id,block_id\nR1,WK,T1,\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nT1,08:00:00,08:00:00,S1,1\nT1,08:10:00,08:10:00,S2,2\n",
	}

	return writeGTFSZip(t, files)
}

func TestStoreGtfsData_BlocklessTripStoresNullBlockID(t *testing.T) {
	ctx := context.Background()

	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	data, err := ParseGtfsData(blocklessTripFeedZip(t), "test-blockless")
	require.NoError(t, err)

	_, err = client.StoreGtfsData(ctx, data)
	require.NoError(t, err)

	var blockIDIsNull bool
	err = client.DB.QueryRowContext(ctx,
		"SELECT block_id IS NULL FROM trips WHERE id = 'T1'").Scan(&blockIDIsNull)
	require.NoError(t, err)
	assert.True(t, blockIDIsNull, "a trip with no block_id should be stored as NULL, not ''")

	tripIDs, err := client.Queries.GetActiveTripsWithNullBlockForRoute(ctx,
		GetActiveTripsWithNullBlockForRouteParams{
			RouteID:        "R1",
			ServiceIds:     []string{"WK"},
			TimeRangeStart: nulls.Int64(0),
			TimeRangeEnd:   nulls.Int64(int64(24 * time.Hour)),
		})
	require.NoError(t, err)
	assert.Equal(t, []string{"T1"}, tripIDs, "the null-block query should find the blockless trip")

	var entryBlockIDIsNull bool
	err = client.DB.QueryRowContext(ctx,
		"SELECT block_id IS NULL FROM block_trip_entry WHERE trip_id = 'T1'").Scan(&entryBlockIDIsNull)
	require.NoError(t, err)
	assert.True(t, entryBlockIDIsNull, "block_trip_entry should also store NULL for a blockless trip")
}

func TestUpdateFeedExpiresAtFromCalendar_Timezones(t *testing.T) {
	tests := []struct {
		name           string
		date           string
		timezones      []string
		pastMidnightNs int64 // non-zero: insert into trips so feed uses this departure time
		want           string
	}{
		{"New York winter", "20270313", []string{"America/New_York"}, 0, "2027-03-14T04:59:59Z"},
		{"Seattle summer", "20270701", []string{"America/Los_Angeles"}, 0, "2027-07-02T06:59:59Z"},
		{"east of UTC", "20270313", []string{"Asia/Tokyo"}, 0, "2027-03-13T14:59:59Z"},
		{"fractional offset", "20270313", []string{"Asia/Kolkata"}, 0, "2027-03-13T18:29:59Z"},
		{"spring forward", "20270314", []string{"America/New_York"}, 0, "2027-03-15T03:59:59Z"},
		// fall back: noon on 2027-11-07 is EST (UTC-5) since transition was at 2 AM;
		// noon EST − 12h = midnight EDT + 1h (05:00Z) + 23h59m59s = 04:59:59Z.
		{"fall back", "20271107", []string{"America/New_York"}, 0, "2027-11-08T04:59:59Z"},
		{"multiple zones", "20270313", []string{"Asia/Tokyo", "America/Los_Angeles", "America/New_York", "America/Los_Angeles"}, 0, "2027-03-14T07:59:59Z"},
		{"trimmed timezone", "20270313", []string{" America/New_York "}, 0, "2027-03-14T04:59:59Z"},
		// DST-eve: trip runs past midnight into the DST transition day.
		// spring forward eve: svc 2027-03-13 LA, dep 26:30 → noon PST(UTC-8)−12h=08:00Z+26h30m=10:30Z
		{"spring forward eve", "20270313", []string{"America/Los_Angeles"}, int64(26*time.Hour + 30*time.Minute), "2027-03-14T10:30:00Z"},
		// fall back eve: svc 2027-11-06 NY, dep 25:30 → noon EDT(UTC-4)−12h=04:00Z+25h30m=05:30Z
		{"fall back eve", "20271106", []string{"America/New_York"}, int64(25*time.Hour + 30*time.Minute), "2027-11-07T05:30:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, q := newFeedExpiryTestDB(t)
			_, err := db.Exec("DELETE FROM agencies")
			require.NoError(t, err)
			for i, tz := range tt.timezones {
				_, err = db.Exec("INSERT INTO agencies (id, name, url, timezone) VALUES (?, 'Test', 'https://example.com', ?)", i, tz)
				require.NoError(t, err)
			}
			_, err = db.Exec("INSERT INTO calendar (end_date) VALUES (?)", tt.date)
			require.NoError(t, err)
			if tt.pastMidnightNs > 0 {
				_, err = db.Exec("UPDATE trips SET max_departure_time = ? WHERE service_id = 'used'", tt.pastMidnightNs)
				require.NoError(t, err)
			}
			require.NoError(t, updateFeedExpiresAtFromCalendar(t.Context(), q))
			metadata, err := q.GetImportMetadata(t.Context())
			require.NoError(t, err)
			require.True(t, metadata.FeedExpiresAt.Valid)
			assert.Equal(t, tt.want, time.Unix(metadata.FeedExpiresAt.Int64, 0).UTC().Format(time.RFC3339))
		})
	}
}

func TestUpdateFeedExpiresAtFromCalendar_InvalidTimezonePreservesExpiry(t *testing.T) {
	for _, tz := range []string{"", "Invalid/Timezone"} {
		t.Run(tz, func(t *testing.T) {
			db, q := newFeedExpiryTestDB(t)
			_, err := db.Exec("INSERT INTO calendar (end_date) VALUES ('20270313')")
			require.NoError(t, err)
			require.NoError(t, updateFeedExpiresAtFromCalendar(t.Context(), q))
			before, err := q.GetImportMetadata(t.Context())
			require.NoError(t, err)
			_, err = db.Exec("UPDATE agencies SET timezone = ?", tz)
			require.NoError(t, err)
			require.ErrorContains(t, updateFeedExpiresAtFromCalendar(t.Context(), q), "timezone")
			after, err := q.GetImportMetadata(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.FeedExpiresAt, after.FeedExpiresAt)
		})
	}
}

// TestUpdateFeedExpiresAtFromCalendar_PastMidnightTrip verifies that when the
// feed contains a trip with a departure after midnight (departure time > 24h),
// the expiry is set beyond the end-of-day floor.
func TestUpdateFeedExpiresAtFromCalendar_PastMidnightTrip(t *testing.T) {
	db, q := newFeedExpiryTestDB(t)
	// Trip departs at 25:30 (1:30 AM next day) = 25h30m from midnight.
	pastMidnightNs := int64(25*time.Hour + 30*time.Minute)
	_, err := db.Exec("INSERT INTO calendar (end_date) VALUES ('20270313')")
	require.NoError(t, err)
	_, err = db.Exec("UPDATE trips SET max_departure_time = ? WHERE service_id = 'used'", pastMidnightNs)
	require.NoError(t, err)

	require.NoError(t, updateFeedExpiresAtFromCalendar(t.Context(), q))

	metadata, err := q.GetImportMetadata(t.Context())
	require.NoError(t, err)
	require.True(t, metadata.FeedExpiresAt.Valid)
	// Default agency timezone is UTC: noon UTC − 12h = 00:00Z, plus 25h30m = 2027-03-14T01:30:00Z.
	assert.Equal(t, "2027-03-14T01:30:00Z",
		time.Unix(metadata.FeedExpiresAt.Int64, 0).UTC().Format(time.RFC3339))
}

func TestStoreGtfsData_UnchangedFeedRefreshesExpiry(t *testing.T) {
	db, q := newFeedExpiryTestDB(t)
	_, err := db.Exec(`
		UPDATE agencies SET timezone = 'America/New_York';
		INSERT INTO calendar (end_date) VALUES ('20270313');
		UPDATE import_metadata SET file_hash = 'unchanged-hash', file_source = 'test',
			import_time = 123;
	`)
	require.NoError(t, err)
	oldExpiry := time.Date(2027, time.March, 13, 23, 59, 59, 0, time.UTC)
	require.NoError(t, q.UpdateFeedExpiresAt(t.Context(), sql.NullInt64{Int64: oldExpiry.Unix(), Valid: true}))
	before, err := q.GetImportMetadata(t.Context())
	require.NoError(t, err)
	client := &Client{DB: db, Queries: q}
	changed, err := client.StoreGtfsData(t.Context(), &GtfsData{Hash: before.FileHash, Source: before.FileSource})
	require.NoError(t, err)
	assert.False(t, changed, "Expiry refresh should not trigger a full reimport")
	after, err := q.GetImportMetadata(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "2027-03-14T04:59:59Z", time.Unix(after.FeedExpiresAt.Int64, 0).UTC().Format(time.RFC3339))
	after.FeedExpiresAt = before.FeedExpiresAt
	assert.Equal(t, before, after, "Other import metadata should be preserved")
}

func TestUpdateFeedExpiresAtFromCalendar_MissingAgency(t *testing.T) {
	db, q := newFeedExpiryTestDB(t)
	_, err := db.Exec("DELETE FROM agencies; INSERT INTO calendar (end_date) VALUES ('20270313')")
	require.NoError(t, err)
	require.ErrorContains(t, updateFeedExpiresAtFromCalendar(t.Context(), q), "without an agency timezone")
}

func TestStoreGtfsData_UnchangedFeedExpiryFailure(t *testing.T) {
	db, q := newFeedExpiryTestDB(t)
	_, err := db.Exec(`
		UPDATE import_metadata SET file_hash = 'unchanged-hash', file_source = 'test';
		UPDATE agencies SET timezone = 'Invalid/Timezone';
		INSERT INTO calendar (end_date) VALUES ('20270313');
	`)
	require.NoError(t, err)
	client := &Client{DB: db, Queries: q}
	changed, err := client.StoreGtfsData(t.Context(), &GtfsData{Hash: "unchanged-hash", Source: "test"})
	require.ErrorContains(t, err, "failed to refresh feed expiry")
	assert.False(t, changed)
	metadata, err := q.GetImportMetadata(t.Context())
	require.NoError(t, err)
	assert.False(t, metadata.FeedExpiresAt.Valid)
}

func TestGtfsDirectionIDToDB(t *testing.T) {
	tests := []struct {
		name     string
		input    gtfs.DirectionID
		expected sql.NullInt64
	}{
		{
			name:     "DirectionID_True maps to 1",
			input:    gtfs.DirectionID_True,
			expected: sql.NullInt64{Int64: 1, Valid: true},
		},
		{
			name:     "DirectionID_False maps to 0",
			input:    gtfs.DirectionID_False,
			expected: sql.NullInt64{Int64: 0, Valid: true},
		},
		{
			name:     "DirectionID_Empty/unknown maps to invalid",
			input:    gtfs.DirectionID(0),
			expected: sql.NullInt64{Valid: false},
		},
		{
			name:     "arbitrary invalid enum maps to invalid",
			input:    gtfs.DirectionID(99),
			expected: sql.NullInt64{Valid: false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gtfsDirectionIDToDB(tt.input)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestBoolToInt(t *testing.T) {
	assert.Equal(t, int64(1), boolToInt(true))
	assert.Equal(t, int64(0), boolToInt(false))
}

func TestToNullInt64(t *testing.T) {
	assert.Equal(t, sql.NullInt64{Valid: false}, toNullInt64(0))
	assert.Equal(t, sql.NullInt64{Int64: 42, Valid: true}, toNullInt64(42))
	assert.Equal(t, sql.NullInt64{Int64: -1, Valid: true}, toNullInt64(-1))
}

func TestPickFirstAvailable(t *testing.T) {
	assert.Equal(t, "primary", pickFirstAvailable("primary", "fallback"))
	assert.Equal(t, "fallback", pickFirstAvailable("", "fallback"))
	assert.Equal(t, "", pickFirstAvailable("", ""))
}

func TestLatestAgencyExpiry(t *testing.T) {
	serviceDate := time.Date(2025, 6, 15, 0, 0, 0, 0, time.UTC)

	t.Run("empty agencies returns error", func(t *testing.T) {
		_, err := latestAgencyExpiry(serviceDate, nil, 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot calculate feed expiry without an agency timezone")
	})

	t.Run("empty timezone returns error", func(t *testing.T) {
		agencies := []Agency{
			{ID: "agency_1", Timezone: "   "},
		}
		_, err := latestAgencyExpiry(serviceDate, agencies, 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `agency "agency_1" has empty timezone`)
	})

	t.Run("invalid timezone returns error", func(t *testing.T) {
		agencies := []Agency{
			{ID: "agency_1", Timezone: "Invalid/Not_A_Timezone"},
		}
		_, err := latestAgencyExpiry(serviceDate, agencies, 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `agency "agency_1" has invalid timezone`)
	})

	t.Run("single agency calculates end of day in its timezone", func(t *testing.T) {
		agencies := []Agency{
			{ID: "agency_1", Timezone: "America/Los_Angeles"},
		}
		expiry, err := latestAgencyExpiry(serviceDate, agencies, 0)
		require.NoError(t, err)

		loc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)
		expected := time.Date(2025, 6, 15, 23, 59, 59, 0, loc)
		assert.Equal(t, expected, expiry)
	})

	t.Run("multiple agencies picks latest UTC expiry", func(t *testing.T) {
		// America/Los_Angeles (UTC-7 in summer) ends later in UTC than America/New_York (UTC-4 in summer)
		agencies := []Agency{
			{ID: "ny_agency", Timezone: "America/New_York"},
			{ID: "la_agency", Timezone: "America/Los_Angeles"},
			{ID: "ny_agency_dup", Timezone: "America/New_York"},
		}
		expiry, err := latestAgencyExpiry(serviceDate, agencies, 0)
		require.NoError(t, err)

		locLA, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)
		expected := time.Date(2025, 6, 15, 23, 59, 59, 0, locLA)
		assert.Equal(t, expected, expiry)
	})

	t.Run("past-midnight trip extends expiry beyond end of day", func(t *testing.T) {
		agencies := []Agency{
			{ID: "agency_1", Timezone: "America/Los_Angeles"},
		}
		// A trip that runs until 25:30:00 = 25.5 h in nanoseconds since midnight.
		pastMidnightNs := int64(25*time.Hour + 30*time.Minute)
		expiry, err := latestAgencyExpiry(serviceDate, agencies, pastMidnightNs)
		require.NoError(t, err)

		loc, err := time.LoadLocation("America/Los_Angeles")
		require.NoError(t, err)
		midnight := time.Date(2025, 6, 15, 0, 0, 0, 0, loc)
		expected := midnight.Add(time.Duration(pastMidnightNs))
		assert.Equal(t, expected, expiry)
	})
}
func TestSchemaVersion_MatchesSchemaHash(t *testing.T) {
	// Append a new entry when bumping schemaVersion.
	// Do not overwrite hashes for existing versions.
	knownHashes := map[int]string{
		1: "1194bf134b12563b4ad12469c952b7587ab70c9ef247ba3a788fc4357158288a",
		2: "540f7b8ed47dfbd577c92cdbb714c7ccf15624c35104364c344fd8167e30c860",
		3: "bd90ef298ace8c323d453757da97b710befe91efdedd5a5c8e20e85afec087cd",
		4: "fd3f4cbf4a2c8f7152b192d19895aa0eb12441cd0193e4f3ad992fb28cc7ac83",
		5: "fd3f4cbf4a2c8f7152b192d19895aa0eb12441cd0193e4f3ad992fb28cc7ac83",
		6: "fd3f4cbf4a2c8f7152b192d19895aa0eb12441cd0193e4f3ad992fb28cc7ac83",
		7: "1a5f2f5129b604dfa0a9db349d9942861a2d127c52c98b892a8937902bddcadd",
		8: "c714fa9d86be4b592bd6470755191c4ed8732b29596b2084e3081d398fc6119e",
	}

	expectedHash, ok := knownHashes[schemaVersion]
	require.True(t, ok, "schemaVersion %d has no recorded hash", schemaVersion)

	hash := sha256.Sum256([]byte(ddl))
	actualHash := hex.EncodeToString(hash[:])

	require.Equal(t, expectedHash, actualHash,
		"schema.sql changed: bump schemaVersion and add a new hash entry")
}
func TestStoreGtfsDataTranslationsImportAndReimport(t *testing.T) {
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	baseFiles := map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"stop_1,Central Station,47.6062,-122.3321\n" +
			"stop_2,North Station,47.6162,-122.3321\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign\n" +
			"r,s,t1,Downtown\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,stop_1,1\n" +
			"t1,08:10:00,08:10:00,stop_2,2\n",
	}

	initialFiles := maps.Clone(baseFiles)
	initialFiles["translations.txt"] = "table_name,field_name,language,translation,record_id,record_sub_id,field_value\n" +
		"stops,stop_name,es,Estacion Central,stop_1,,\n" +
		"trips,trip_headsign,es,Centro,,,Downtown\n"

	parsed, err := ParseGtfsData(smallFeed(t, initialFiles), "test-source")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), parsed)
	require.NoError(t, err)

	got, err := client.Queries.GetAllTranslations(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 2)

	assert.True(t, got[0].RecordID.Valid)
	assert.Equal(t, "stop_1", got[0].RecordID.String)
	assert.False(t, got[0].RecordSubID.Valid)
	assert.False(t, got[0].FieldValue.Valid)

	assert.False(t, got[1].RecordID.Valid)
	assert.False(t, got[1].RecordSubID.Valid)
	assert.True(t, got[1].FieldValue.Valid)
	assert.Equal(t, "Downtown", got[1].FieldValue.String)

	reimportFiles := maps.Clone(baseFiles)
	reimportFiles["translations.txt"] = "table_name,field_name,language,translation,record_id,record_sub_id,field_value\n" +
		"stops,stop_name,fr,Gare Centrale,stop_1,,\n"

	parsedReimport, err := ParseGtfsData(smallFeed(t, reimportFiles), "test-source-v2")
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), parsedReimport)
	require.NoError(t, err)

	gotAfter, err := client.Queries.GetAllTranslations(t.Context())
	require.NoError(t, err)
	require.Len(t, gotAfter, 1)
	assert.True(t, gotAfter[0].RecordID.Valid)
	assert.False(t, gotAfter[0].RecordSubID.Valid)
	assert.False(t, gotAfter[0].FieldValue.Valid)
	assert.Equal(t, "fr", gotAfter[0].Language)
	assert.Equal(t, "Gare Centrale", gotAfter[0].Translation)
	assert.Equal(t, "stop_1", gotAfter[0].RecordID.String)
}

// TestDatabaseMigration_RebuildsSearchIndexes checks that a version 3 database,
// whose tokenizer split words at combining marks, gets its search indexes
// rebuilt from the names already stored, without a new import.
func TestDatabaseMigration_RebuildsSearchIndexes(t *testing.T) {
	ctx := context.Background()
	client, err := NewClient(Config{DBPath: filepath.Join(t.TempDir(), "v3.db"), Env: appconf.Development})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	_, err = client.DB.ExecContext(ctx, `
		DROP TABLE routes_fts;
		CREATE VIRTUAL TABLE routes_fts USING fts5 (
			id UNINDEXED, agency_id UNINDEXED, short_name, long_name, desc,
			content = 'routes', content_rowid = 'rowid'
		);
		DROP TABLE stops_fts;
		CREATE VIRTUAL TABLE stops_fts USING fts5 (id UNINDEXED, stop_name, tokenize = 'unicode61');
		INSERT INTO agencies (id, name, url, timezone) VALUES ('a', 'A', 'http://a.example', 'UTC');
		INSERT INTO routes (id, agency_id, long_name, type) VALUES ('r1', 'a', 'की लाइन', 3), ('r2', 'a', 'कुतुब लाइन', 3);
		INSERT INTO stops (id, name, lat, lon) VALUES ('s1', 'की बाज़ार', 28.6, 77.2), ('s2', 'कुतुब मीनार', 28.6, 77.2);
		PRAGMA user_version = 3;
	`)
	require.NoError(t, err)

	matches := func(table string) []string {
		rows, err := client.DB.QueryContext(ctx, fmt.Sprintf(`SELECT id FROM %[1]s WHERE %[1]s MATCH '"की"*' ORDER BY id`, table))
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var ids []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}
	require.Equal(t, []string{"r1", "r2"}, matches("routes_fts"))
	require.Equal(t, []string{"s1", "s2"}, matches("stops_fts"))

	require.NoError(t, performDatabaseMigration(ctx, client.DB))

	assert.Equal(t, []string{"r1"}, matches("routes_fts"))
	assert.Equal(t, []string{"s1"}, matches("stops_fts"))
}

func TestDatabaseMigration_LegacyAddsTTSStopName(t *testing.T) {
	for _, startVersion := range []int{0, 1} {
		t.Run(fmt.Sprintf("user_version_%d", startVersion), func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), fmt.Sprintf("v%d.db", startVersion))

			db, err := sql.Open(DriverName, dbPath)
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			_, err = db.ExecContext(ctx, fmt.Sprintf(`
				CREATE TABLE stops (
					id TEXT PRIMARY KEY,
					code TEXT,
					name TEXT,
					desc TEXT,
					lat REAL NOT NULL,
					lon REAL NOT NULL,
					zone_id TEXT,
					url TEXT,
					location_type INTEGER DEFAULT 0,
					timezone TEXT,
					wheelchair_boarding INTEGER DEFAULT 0,
					platform_code TEXT,
					direction TEXT,
					parent_station TEXT
				) STRICT;
				CREATE TABLE import_metadata (
					id INTEGER PRIMARY KEY CHECK (id = 1),
					file_hash TEXT NOT NULL,
					import_time INTEGER NOT NULL,
					file_source TEXT NOT NULL,
					feed_expires_at INTEGER
				) STRICT;
				INSERT INTO import_metadata (id, file_hash, import_time, file_source)
				VALUES (1, 'abc12345', 1000, 'https://example.com/gtfs.zip');
				PRAGMA user_version = %d;
			`, startVersion))
			require.NoError(t, err)

			require.NoError(t, performDatabaseMigration(ctx, db))

			var userVersion int
			require.NoError(t, db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion))
			assert.Equal(t, schemaVersion, userVersion)

			var colCount int
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM pragma_table_info('stops') WHERE name = 'tts_stop_name'`,
			).Scan(&colCount))
			assert.Equal(t, 1, colCount)

			var fileSource string
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT file_source FROM import_metadata WHERE id = 1`,
			).Scan(&fileSource))
			assert.Empty(t, fileSource, "migration should invalidate file_source to trigger re-import")

			// Verify a subsequent StoreGtfsData re-imports cleanly without panicking on FileHash[:8].
			require.NoError(t, db.Close())
			client, err := NewClient(Config{DBPath: dbPath, Env: appconf.Development})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			rabaBytes, err := os.ReadFile("../testdata/raba.zip")
			require.NoError(t, err)
			parsed, err := ParseGtfsData(rabaBytes, "https://example.com/gtfs.zip")
			require.NoError(t, err)
			imported, err := client.StoreGtfsData(ctx, parsed)
			require.NoError(t, err)
			assert.True(t, imported)
		})
	}
}

func TestStopTTSStopNamePersistence(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t)

	_, err := client.Queries.CreateStop(ctx, CreateStopParams{
		ID:          "s_tts",
		Name:        nulls.String("MLK Jr Way"),
		Lat:         47.6,
		Lon:         -122.3,
		TtsStopName: nulls.NonEmptyString("Martin Luther King Junior Way"),
	})
	require.NoError(t, err)

	_, err = client.Queries.CreateStop(ctx, CreateStopParams{
		ID:          "s_no_tts",
		Name:        nulls.String("Plain Stop"),
		Lat:         47.61,
		Lon:         -122.31,
		TtsStopName: nulls.NonEmptyString(""),
	})
	require.NoError(t, err)

	stopWithTTS, err := client.Queries.GetStop(ctx, "s_tts")
	require.NoError(t, err)
	assert.True(t, stopWithTTS.TtsStopName.Valid)
	assert.Equal(t, "Martin Luther King Junior Way", stopWithTTS.TtsStopName.String)

	stopWithoutTTS, err := client.Queries.GetStop(ctx, "s_no_tts")
	require.NoError(t, err)
	assert.False(t, stopWithoutTTS.TtsStopName.Valid)
}

func setupMigrationTestDB(t *testing.T, ctx context.Context, version int, extraDDL string) *sql.DB {
	t.Helper()

	db, err := sql.Open(DriverName, DSN(":memory:"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, fmt.Sprintf(`
		%s
		CREATE TABLE stop_times (
			trip_id TEXT NOT NULL,
			arrival_time INTEGER NOT NULL,
			departure_time INTEGER NOT NULL,
			stop_id TEXT NOT NULL,
			stop_sequence INTEGER NOT NULL CHECK (stop_sequence >= 0),
			stop_headsign TEXT,
			pickup_type INTEGER DEFAULT 0 CHECK (
				pickup_type IS NULL
				OR pickup_type BETWEEN 0 AND 3
			),
			drop_off_type INTEGER DEFAULT 0 CHECK (
				drop_off_type IS NULL
				OR drop_off_type BETWEEN 0 AND 3
			),
			shape_dist_traveled REAL,
			timepoint INTEGER DEFAULT 1 CHECK (timepoint IN (0, 1)),
			CHECK (arrival_time <= departure_time),
			PRIMARY KEY (trip_id, stop_sequence)
		);
		CREATE TABLE import_metadata (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			file_hash TEXT NOT NULL,
			import_time INTEGER NOT NULL,
			file_source TEXT NOT NULL,
			feed_expires_at INTEGER
		);
		INSERT INTO import_metadata (id, file_hash, import_time, file_source) VALUES (1, 'old-hash', 0, 'old-source');
		PRAGMA user_version = %d;
	`, extraDDL, version))
	require.NoError(t, err)

	return db
}

func TestMigrationClearsImportMetadataFromV1(t *testing.T) {
	ctx := t.Context()
	db := setupMigrationTestDB(t, ctx, 1, `CREATE TABLE stops (id TEXT PRIMARY KEY, code TEXT);`)

	err := performDatabaseMigration(ctx, db)
	require.NoError(t, err)

	var fileHash, fileSource string
	err = db.QueryRowContext(ctx, `SELECT file_hash, file_source FROM import_metadata`).Scan(&fileHash, &fileSource)
	require.NoError(t, err)
	assert.Empty(t, fileHash)
	assert.Empty(t, fileSource)
}

func TestMigrationClearsImportMetadataFromV2ThroughV4(t *testing.T) {
	for _, version := range []int{2, 3, 4} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx := t.Context()
			db := setupMigrationTestDB(t, ctx, version, `CREATE TABLE stops (id TEXT PRIMARY KEY, code TEXT, tts_stop_name TEXT);`)
			require.NoError(t, performDatabaseMigration(ctx, db))

			var fileHash string
			err := db.QueryRowContext(ctx, `SELECT file_hash FROM import_metadata`).Scan(&fileHash)
			require.NoError(t, err)
			assert.Empty(t, fileHash)
		})
	}
}

func TestDatabaseMigration_DropsRedundantPrefixIndexes(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("failed to close database: %v", err)
		}
	})

	ctx := t.Context()
	require.NoError(t, performDatabaseMigration(ctx, db))

	droppedIndexes := []string{
		"idx_stop_times_trip_id",
		"idx_calendar_dates_service_id",
		"idx_shapes_shape_id",
		"idx_frequencies_trip_id",
	}
	for _, idx := range droppedIndexes {
		var count int
		err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idx,
		).Scan(&count)
		require.NoError(t, err)
		assert.Zero(t, count, "expected index %s to be absent after migration", idx)
	}

	createStmts := []string{
		`CREATE INDEX idx_stop_times_trip_id ON stop_times (trip_id)`,
		`CREATE INDEX idx_calendar_dates_service_id ON calendar_dates (service_id)`,
		`CREATE INDEX idx_shapes_shape_id ON shapes (shape_id)`,
		`CREATE INDEX idx_frequencies_trip_id ON frequencies (trip_id)`,
	}
	for _, stmt := range createStmts {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	for _, idx := range droppedIndexes {
		var count int
		err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idx,
		).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 1, count, "expected index %s to exist before simulated v7 upgrade", idx)
	}

	_, err = db.ExecContext(ctx, `PRAGMA user_version = 7`)
	require.NoError(t, err)

	require.NoError(t, performDatabaseMigration(ctx, db))

	for _, idx := range droppedIndexes {
		var count int
		err := db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idx,
		).Scan(&count)
		require.NoError(t, err)
		assert.Zero(t, count, "expected index %s to be dropped on upgrade from v7", idx)
	}

	var version int
	err = db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	require.NoError(t, err)
	assert.Equal(t, 8, version)
}
