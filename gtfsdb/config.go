package gtfsdb

import (
	"fmt"
	"strings"

	"maglev.onebusaway.org/internal/appconf"
)

const (
	// sqliteMaxVariables is the hard upper bound on bound parameters per SQLite
	// statement (SQLITE_MAX_VARIABLE_NUMBER).
	sqliteMaxVariables = 32766
)

// Config holds configuration options for the Client
type Config struct {
	// Database configuration
	DBPath string              // Path to SQLite database file
	Env    appconf.Environment // Environment name: development, test, production.
	// Optional recorder for DB query metrics.
	QueryMetricsRecorder DBQueryMetricsRecorder
}

// DBQueryMetricsRecorder is a minimal abstraction used to emit per-query metrics
// without coupling gtfsdb to a specific metrics implementation.
type DBQueryMetricsRecorder interface {
	RecordDBQuery(queryName, op string, err error)
}

func NewConfig(dbPath string, env appconf.Environment) Config {
	return Config{
		DBPath: dbPath,
		Env:    env,
	}
}

// SafeBatchSize returns the maximum safe number of rows per multi-row INSERT given
// the number of parameters bound per row. SQLite enforces a hard upper bound of
// SQLITE_MAX_VARIABLE_NUMBER (32766) bound parameters per statement, so the safe
// maximum is 32766 / fieldsPerRow.
// Panics if fieldsPerRow <= 0 as this always indicates a programming error —
// fieldsPerRow is a compile-time constant that must match the INSERT column list.
func (c Config) SafeBatchSize(fieldsPerRow int) int {
	if fieldsPerRow <= 0 {
		panic(fmt.Sprintf("SafeBatchSize: fieldsPerRow must be > 0, got %d", fieldsPerRow))
	}
	return sqliteMaxVariables / fieldsPerRow
}

// maxOpenConnections is the most connections the pool of a file database
// opens at once (configureConnectionPool).
const maxOpenConnections = 25

// connectionCacheKiB is the SQLite page cache of each pooled connection, in
// KiB. The pool has up to maxOpenConnections connections, so this bounds
// SQLite's page cache at maxOpenConnections times this value. It equals
// SQLite's built-in default and is set explicitly so that the bound doesn't
// depend on how a driver's SQLite was compiled. A larger cache didn't lower
// latency under the k6 load test, because the operating system already caches
// the database file.
const connectionCacheKiB = 2000

// connectionBusyTimeoutMs is how long, in milliseconds, a connection waits for
// a lock held by another connection before it returns SQLITE_BUSY. Both
// drivers set it in their DSN, so they behave the same even if a driver's own
// default changes.
const connectionBusyTimeoutMs = 5000

// connectionStmtCacheSize is the number of prepared statements the CGo driver
// caches per connection. The mattn/go-sqlite3 driver leaves its statement cache
// off unless its DSN enables it. Request handlers run the same small set of
// queries repeatedly, so caching the compiled statements avoids recompiling
// them through CGo on every call. The pure-Go driver has no equivalent option.
//
// Keep this small: SQLite's default per-connection lookaside pool has 100
// slots, and cached statements prepared without SQLITE_PREPARE_PERSISTENT use
// those slots. A large cache fills the pool, so FTS5 queries spill to the heap
// and BenchmarkQuerySearchStopsByName regresses. Raise this once go-sqlite3
// prepares cached statements with SQLITE_PREPARE_PERSISTENT.
const connectionStmtCacheSize = 4

// DSN returns the connection string for path with foreign key enforcement,
// recursive triggers, the page cache size and the busy timeout set, plus the
// prepared-statement cache in the CGo driver. These settings are
// connection-scoped and not persistent, so setting them via PRAGMA on a single
// connection leaves the rest of the pool without them; they have to ride the
// DSN. Each driver file spells the settings in its own connectionParams.
//
// recursive_triggers makes SQLite fire DELETE triggers for the implicit delete
// of INSERT OR REPLACE. Without it a feed that repeats a stop_id leaves the
// first row's stops_rtree and stops_fts entries behind, pointing at a rowid
// that no longer exists. A feed that repeats a route_id does the same to
// routes_fts, so the replaced route's name keeps matching. The setting is
// global, so a trigger that writes to its own table re-fires itself. Every
// trigger in schema.sql writes to a different table; keep it that way or guard
// against the recursion in new triggers.
func DSN(path string) string {
	return dsn(path, connectionCacheKiB)
}

// dsn returns the connection string for path with a page cache of cacheKiB
// KiB. Tests use it to set a cache size that differs from SQLite's default.
func dsn(path string, cacheKiB int) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + connectionParams(cacheKiB)
}
