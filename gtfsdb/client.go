package gtfsdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Client is the main entry point for the library
type Client struct {
	config        Config
	DB            *sql.DB
	Queries       *Queries
	importRuntime time.Duration
}

// NewClient creates a new Client with the provided configuration
func NewClient(config Config) (*Client, error) {
	db, err := createDB(config)
	if err != nil {
		return nil, fmt.Errorf("unable to create DB: %w", err)
	}
	slog.Default().Debug("successfully created DB")

	// Wrap DB for query interception (optional metrics).
	var dbtx DBTX = db
	if config.QueryMetricsRecorder != nil {
		wrapper := newMetricsWrapper(db)
		wrapper.queryMetrics = config.QueryMetricsRecorder
		dbtx = wrapper
	}
	queries := New(dbtx)

	client := &Client{
		config:  config,
		DB:      db,
		Queries: queries,
	}

	if err := client.backfillEmptyStopCodes(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to backfill empty stop codes: %w", err)
	}

	if err := client.backfillEmptyBlockIDs(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to backfill empty block IDs: %w", err)
	}

	// Route lookups for stops read this index with no fallback, so an empty one would
	// drop route references from every response that lists them. It runs first because
	// stop_agencies is built from it.
	if err := client.backfillStopRouteIndex(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to backfill stop route index: %w", err)
	}

	// The search-stop handler reads a stop's agency straight from this index with no
	// fallback, so a missing or stale index yields an empty combined ID rather than a
	// merely degraded one - this must succeed before the client is usable.
	if err := client.dropCalendarDateOrderCheck(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to drop the calendar date order check: %w", err)
	}

	if err := client.backfillStopAgencyIndex(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to backfill stop agency index: %w", err)
	}

	// The version advances last, once every startup step has succeeded. A
	// database left behind by an interrupted upgrade then still reports the
	// version an older binary accepts, and the next start finishes the work.
	if err := client.stampSchemaVersionIfBehind(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("unable to record the schema version: %w", err)
	}

	return client, nil
}

// backfillEmptyBlockIDs normalizes empty block IDs left by older imports.
// StoreGtfsData may skip an unchanged feed, so these rows otherwise remain
// empty after an upgrade. Both updates run in one transaction to maintain data integrity.
func (c *Client) backfillEmptyBlockIDs(ctx context.Context) error {
	return c.withTransaction(ctx, nil, "backfill_empty_block_ids", func(tx *sql.Tx) error {
		qtx := c.Queries.WithTx(tx)
		if err := qtx.BackfillTripsBlockID(ctx); err != nil {
			return fmt.Errorf("error backfilling trips block_id: %w", err)
		}
		if err := qtx.BackfillBlockTripEntryBlockID(ctx); err != nil {
			return fmt.Errorf("error backfilling block_trip_entry block_id: %w", err)
		}
		return nil
	})
}

// backfillStopAgencyIndex builds stop_agencies for a database imported before the table
// existed, or before it held one row per agency serving a stop. An import is skipped when
// the feed hash is unchanged, so such a database would otherwise keep stale data for as
// long as its feed stays the same.
//
// The legacy check and the indexed/joinable checks are read-only and run outside any
// transaction; the rebuild and the rebuild alone runs inside one, so a failure partway
// through never leaves stop_agencies dropped or half-populated.
func (c *Client) backfillStopAgencyIndex(ctx context.Context) error {
	legacy, err := c.hasLegacyStopAgenciesTable(ctx)
	if err != nil {
		return fmt.Errorf("failed to inspect stop_agencies schema: %w", err)
	}

	if !legacy {
		var indexed, joinable int
		// joinable checks the stop_routes rows BuildStopAgencies reads, not merely that
		// stop_times has rows: stop times with a dangling trip_id or route_id produce no
		// stop_routes rows, so BuildStopAgencies would insert nothing every time, leaving
		// indexed permanently 0 and triggering a full rebuild on every NewClient forever.
		err := c.DB.QueryRowContext(ctx, `
			SELECT
				(SELECT EXISTS (SELECT 1 FROM stop_agencies)),
				(SELECT EXISTS (SELECT 1 FROM stop_routes))
		`).Scan(&indexed, &joinable)
		if err != nil {
			return fmt.Errorf("failed to check stop agency index: %w", err)
		}
		if indexed > 0 || joinable == 0 {
			return nil
		}
	}

	slog.Default().Info("rebuilding stop agency index", "reason_legacy_schema", legacy)
	return c.withTransaction(ctx, nil, "backfill_stop_agency_index", func(tx *sql.Tx) error {
		if legacy {
			if err := recreateStopAgenciesTable(ctx, tx); err != nil {
				return err
			}
		}
		return buildStopAgencyIndex(ctx, c.Queries.WithTx(tx))
	})
}

// backfillStopRouteIndex builds stop_routes for a database imported before the table
// existed. An import is skipped when the feed hash is unchanged, so such a database would
// otherwise keep an empty index for as long as its feed stays the same. It rebuilds only
// when some stop_time joins to a route, so a feed whose stop_times resolve to nothing
// doesn't rebuild on every start.
func (c *Client) backfillStopRouteIndex(ctx context.Context) error {
	var indexed, joinable int
	err := c.DB.QueryRowContext(ctx, `
		SELECT
			(SELECT EXISTS (SELECT 1 FROM stop_routes)),
			(SELECT EXISTS (
				SELECT 1
				FROM stop_times
				JOIN trips ON stop_times.trip_id = trips.id
				JOIN routes ON trips.route_id = routes.id
			))
	`).Scan(&indexed, &joinable)
	if err != nil {
		return fmt.Errorf("failed to check stop route index: %w", err)
	}
	if indexed > 0 || joinable == 0 {
		return nil
	}

	slog.Default().Info("rebuilding stop route index")
	return c.withTransaction(ctx, nil, "backfill_stop_route_index", func(tx *sql.Tx) error {
		return buildStopRouteIndex(ctx, c.Queries.WithTx(tx))
	})
}

// backfillEmptyStopCodes normalizes empty codes left by older imports. StoreGtfsData
// may skip an unchanged feed, so these rows otherwise remain empty after an upgrade.
func (c *Client) backfillEmptyStopCodes(ctx context.Context) error {
	_, err := c.DB.ExecContext(ctx, "UPDATE stops SET code = NULL WHERE code = ''")
	if err != nil {
		return fmt.Errorf("failed to backfill empty stop codes: %w", err)
	}
	return nil
}

// hasLegacyStopAgenciesTable reports whether stop_agencies still has the single-column
// primary key from before this table held one row per agency serving a stop.
// CREATE TABLE IF NOT EXISTS in schema.sql cannot reshape an already-existing table, so a
// database from an earlier revision of this branch is stuck on the old shape otherwise.
func (c *Client) hasLegacyStopAgenciesTable(ctx context.Context) (bool, error) {
	var pkColumns int
	err := c.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('stop_agencies') WHERE pk > 0`,
	).Scan(&pkColumns)
	if err != nil {
		return false, err
	}
	return pkColumns == 1, nil
}

// recreateStopAgenciesTable drops and rebuilds stop_agencies with the composite primary
// key, inside the caller's transaction so the drop and the schema it's replaced with
// commit or roll back together.
func recreateStopAgenciesTable(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DROP TABLE stop_agencies"); err != nil {
		return fmt.Errorf("failed to drop legacy stop_agencies table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE stop_agencies (
			stop_id TEXT NOT NULL,
			agency_id TEXT NOT NULL,
			PRIMARY KEY (stop_id, agency_id),
			FOREIGN KEY (stop_id) REFERENCES stops (id),
			FOREIGN KEY (agency_id) REFERENCES agencies (id)
		) STRICT
	`); err != nil {
		return fmt.Errorf("failed to recreate stop_agencies table: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"CREATE INDEX idx_stop_agencies_agency ON stop_agencies (agency_id, stop_id)",
	); err != nil {
		return fmt.Errorf("failed to recreate stop_agencies index: %w", err)
	}
	return nil
}

func (c *Client) Close() error {
	return c.DB.Close()
}

// Ping verifies a connection to the database is still alive, establishing a
// connection if necessary.
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.DB == nil {
		return errors.New("database client is not initialized")
	}
	return c.DB.PingContext(ctx)
}

// Stats returns database connection pool statistics.
func (c *Client) Stats() sql.DBStats {
	if c == nil || c.DB == nil {
		return sql.DBStats{}
	}
	return c.DB.Stats()
}

// dropCalendarDateOrderCheck removes the start_date <= end_date check from a calendar
// table built before an inverted range was allowed. CREATE TABLE IF NOT EXISTS in
// schema.sql cannot reshape an existing table, so a database created by an earlier
// build keeps the check, and a feed whose calendar.txt holds one inverted row still
// fails the whole import there. SQLite cannot drop a constraint, so the table is
// rebuilt without it. Nothing else about the table changes, and the schema version is
// not advanced here: NewClient records it once every startup step has succeeded.
func (c *Client) dropCalendarDateOrderCheck(ctx context.Context) error {
	var createSQL string
	err := c.DB.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'calendar'`,
	).Scan(&createSQL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("failed to inspect calendar schema: %w", err)
	}
	if !strings.Contains(createSQL, calendarDateOrderCheck) {
		// Nothing to rebuild.
		return nil
	}

	slog.Default().Info("rebuilding calendar without the date order check")
	return c.recreateCalendarTableWithoutDateOrderCheck(ctx)
}

// recreateCalendarTableWithoutDateOrderCheck rebuilds calendar without the date order
// check, copying every row across. trips and calendar_dates hold foreign keys to
// calendar, so foreign key enforcement is switched off on this one connection for the
// duration of the rebuild and switched back on afterwards; the copy, the drop and the
// rename commit together or not at all.
func (c *Client) recreateCalendarTableWithoutDateOrderCheck(ctx context.Context) error {
	conn, err := c.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to take a connection for the calendar rebuild: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("failed to disable foreign keys for the calendar rebuild: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin the calendar rebuild transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE calendar_rebuild (
			id TEXT PRIMARY KEY,
			monday INTEGER NOT NULL CHECK (monday IN (0, 1)),
			tuesday INTEGER NOT NULL CHECK (tuesday IN (0, 1)),
			wednesday INTEGER NOT NULL CHECK (wednesday IN (0, 1)),
			thursday INTEGER NOT NULL CHECK (thursday IN (0, 1)),
			friday INTEGER NOT NULL CHECK (friday IN (0, 1)),
			saturday INTEGER NOT NULL CHECK (saturday IN (0, 1)),
			sunday INTEGER NOT NULL CHECK (sunday IN (0, 1)),
			start_date TEXT NOT NULL,
			end_date TEXT NOT NULL
		) STRICT
	`); err != nil {
		return fmt.Errorf("failed to create the replacement calendar table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO calendar_rebuild (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		SELECT id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date FROM calendar
	`); err != nil {
		return fmt.Errorf("failed to copy calendar rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE calendar"); err != nil {
		return fmt.Errorf("failed to drop the old calendar table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "ALTER TABLE calendar_rebuild RENAME TO calendar"); err != nil {
		return fmt.Errorf("failed to rename the replacement calendar table: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit the calendar rebuild: %w", err)
	}
	return nil
}

// stampSchemaVersionIfBehind records the current schema version when a rebuild
// has already happened but the version was never advanced, for example after an
// interrupted startup.
func (c *Client) stampSchemaVersionIfBehind(ctx context.Context) error {
	var current int
	if err := c.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("failed to read the schema version: %w", err)
	}
	if current >= schemaVersion {
		return nil
	}
	if _, err := c.DB.ExecContext(ctx,
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("failed to record the schema version: %w", err)
	}
	return nil
}
