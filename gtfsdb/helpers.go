package gtfsdb

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/compass"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/nulls"
)

//go:embed schema.sql
var ddl string

// GtfsData bundles parsed static GTFS data with the hash that identifies the
// feed in import_metadata. The hash is used to skip reimport when the feed is
// unchanged. Make one with ParseGtfsStream or ParseGtfsData: StoreGtfsData
// reads the stop times and shape points from the stream they keep.
type GtfsData struct {
	Static *gtfs.Static
	Hash   string
	Source string
	// FeedID is the configured static feed ID that feed_info is stored under.
	FeedID string

	// stream reads the stop times and shape points, which Static lacks.
	stream *gtfs.StaticStream
}

// errNotParsed rejects a GtfsData built by hand: only one made by
// ParseGtfsStream or ParseGtfsData holds the stream StoreGtfsData reads.
var errNotParsed = errors.New("GTFS data to import must come from ParseGtfsStream or ParseGtfsData")

// FeedIdentity names a feed in import_metadata: the hash it is stored under
// and the source it came from. FeedID is the configured static feed ID.
// A stored feed_info row under a different FeedID means the feed is not
// already imported, even when the hash and source match.
type FeedIdentity struct {
	Hash   string
	Source string
	FeedID string
}

// ParseGtfsData hashes, parses, and structurally validates GTFS zip bytes.
// The given source is stored on the returned struct for later use by StoreGtfsData.
func ParseGtfsData(b []byte, source string) (*GtfsData, error) {
	sum := sha256.Sum256(b)
	return ParseGtfsStream(bytes.NewReader(b), int64(len(b)), FeedIdentity{Hash: hex.EncodeToString(sum[:]), Source: source})
}

// metricsWrapper wraps *sql.DB for metric reporting purposes
type metricsWrapper struct {
	db           *sql.DB
	logger       *slog.Logger
	queryMetrics DBQueryMetricsRecorder
}

func newMetricsWrapper(db *sql.DB) *metricsWrapper {
	return &metricsWrapper{
		db:     db,
		logger: slog.Default().With(slog.String("component", "db_metrics_wrapper")),
	}
}

func (s *metricsWrapper) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	s.recordQueryMetrics("exec", query, err)
	return res, err
}

func (s *metricsWrapper) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	// PrepareContext is not instrumented; latency-significant work happens
	// at execution time via ExecContext/QueryContext/QueryRowContext.
	return s.db.PrepareContext(ctx, query)
}

func (s *metricsWrapper) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	s.recordQueryMetrics("query", query, err)
	return rows, err
}

func (s *metricsWrapper) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := s.db.QueryRowContext(ctx, query, args...)
	// Note: QueryRowContext defers errors to row.Scan(), so err is always nil here.
	// query_row metrics always report status="ok". See PR description for follow-up plan.
	s.recordQueryMetrics("query_row", query, nil)
	return row
}

func (s *metricsWrapper) recordQueryMetrics(op, query string, err error) {
	s.queryMetrics.RecordDBQuery(extractQueryName(query), op, err)
}

func extractQueryName(query string) string {
	const prefix = "-- name:"

	for _, line := range strings.Split(query, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, prefix) {
			nameAndType := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			fields := strings.Fields(nameAndType)
			if len(fields) > 0 && fields[0] != "" {
				return fields[0]
			}
			return "unknown"
		}
		// SQL body started without a sqlc name header.
		if !strings.HasPrefix(trimmed, "--") {
			break
		}
	}

	return "unknown"
}

// trimQuery truncates a query to 120 characters for concise logging.
func trimQuery(q string) string {
	q = strings.Join(strings.Fields(q), " ") // collapse whitespace
	runes := []rune(q)
	if len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return q
}

// createDB creates a new SQLite database with tables for static GTFS data
func createDB(config Config) (*sql.DB, error) {
	if config.Env == appconf.Test && config.DBPath != ":memory:" {
		return nil, fmt.Errorf("test database must use in-memory storage, got path: %s", config.DBPath)
	}

	db, err := sql.Open(DriverName, DSN(config.DBPath))
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	err = enableWALMode(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error enabling SQLite WAL mode: %w", err)
	}

	err = performDatabaseMigration(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error performing database migration: %w", err)
	}

	// Configure connection pool settings
	configureConnectionPool(db, config)

	return db, nil
}

// Version 6 reimports cached feeds to restore explicit agency IDs.
// Version 7 adds the feed_info table. The upgrade clears file_hash, so the
// next startup re-imports the feed and fills the table.
// Version 8 adds the fare_attributes and fare_rules tables.
const schemaVersion = 8

func performDatabaseMigration(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin migration transaction: %w", err)
	}
	defer tx.Rollback()

	var currentVersion int
	err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("failed to get current schema version: %w", err)
	}

	// Do not attempt to downgrade a newer database.
	if currentVersion > schemaVersion {
		return fmt.Errorf(
			"database schema version (%d) is newer than supported version (%d)",
			currentVersion,
			schemaVersion,
		)
	}

	if currentVersion < schemaVersion {
		// CREATE ... IF NOT EXISTS keeps an existing table's old tokenizer, so
		// drop the search indexes here and refill them after the DDL.
		var searchIndexes int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('routes_fts', 'stops_fts')`,
		).Scan(&searchIndexes); err != nil {
			return fmt.Errorf("failed to inspect search indexes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS routes_fts; DROP TABLE IF EXISTS stops_fts`); err != nil {
			return fmt.Errorf("failed to drop search indexes: %w", err)
		}

		statements := strings.Split(ddl, "-- migrate")

		for _, stmt := range statements {
			trimmedStmt := strings.TrimSpace(stmt)
			if trimmedStmt == "" {
				continue
			}

			if _, err := tx.ExecContext(ctx, trimmedStmt); err != nil {
				return fmt.Errorf(
					"error executing DDL statement [%s]: %w",
					trimmedStmt,
					err,
				)
			}
		}

		if searchIndexes > 0 {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO routes_fts (routes_fts) VALUES ('rebuild');
				INSERT INTO stops_fts (rowid, id, stop_name) SELECT rowid, id, name FROM stops;
			`); err != nil {
				return fmt.Errorf("failed to rebuild search indexes: %w", err)
			}
		}

		var hasTTSStopName int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM pragma_table_info('stops') WHERE name = 'tts_stop_name'`,
		).Scan(&hasTTSStopName); err != nil {
			return fmt.Errorf("failed to inspect stops schema: %w", err)
		}
		if hasTTSStopName == 0 {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE stops ADD COLUMN tts_stop_name TEXT`); err != nil {
				return fmt.Errorf("failed to add tts_stop_name column to stops: %w", err)
			}
			if err := invalidateImportSource(ctx, tx); err != nil {
				return err
			}
		}
		if currentVersion > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE import_metadata SET file_hash = ''"); err != nil {
				return fmt.Errorf("failed to invalidate metadata table: %w", err)
			}
		}

		_, err = tx.ExecContext(
			ctx,
			fmt.Sprintf("PRAGMA user_version = %d", schemaVersion),
		)
		if err != nil {
			return fmt.Errorf("failed to update schema version: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit database migration: %w", err)
	}

	return nil
}

// tableExists reports whether the database has a table with this name.
func tableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var count int
	err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
		name,
	).Scan(&count)
	return count > 0, err
}

// invalidateImportSource clears file_source so the next startup re-imports
// the feed and fills what a migration added, while keeping file_hash intact
// (reimport logs slice FileHash[:8]). A database with no import_metadata
// table yet has nothing to invalidate.
func invalidateImportSource(ctx context.Context, tx *sql.Tx) error {
	hasImportMetadata, err := tableExists(ctx, tx, "import_metadata")
	if err != nil {
		return fmt.Errorf("failed to inspect import_metadata schema: %w", err)
	}
	if !hasImportMetadata {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE import_metadata SET file_source = ''`); err != nil {
		return fmt.Errorf("failed to invalidate import metadata source: %w", err)
	}
	return nil
}

// withTransaction executes the given function within a transaction.
// If tx is non-nil, it uses the provided transaction and does not commit.
// When tx is non-nil, the caller is responsible for committing or rolling back the transaction on error.
// If tx is nil, it starts a new transaction, ensures rollback on error, and commits on success.
func (c *Client) withTransaction(ctx context.Context, tx *sql.Tx, label string, fn func(*sql.Tx) error) error {
	if tx != nil {
		return fn(tx)
	}

	newTx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction for %s: %w", label, err)
	}

	logger := slog.Default().With(slog.String("component", "bulk_insert"))
	defer logging.SafeRollbackWithLogging(newTx, logger, label)

	if err := fn(newTx); err != nil {
		return err
	}

	if err := newTx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction for %s: %w", label, err)
	}
	return nil
}

// SkipIfImported reports whether the database already holds the feed with
// this identity, so a caller can skip parsing and storing it.
// When it does, it refreshes the feed's derived metadata, as StoreGtfsData
// does for an unchanged feed.
func (c *Client) SkipIfImported(ctx context.Context, feed FeedIdentity) (bool, error) {
	metadata, err := c.Queries.GetImportMetadata(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("error checking import metadata: %w", err)
	}
	return c.skipUnchangedFeed(ctx, metadata, feed)
}

// skipUnchangedFeed is the one rule for a feed the database already holds.
// When import_metadata describes the feed with this identity, it
// refreshes the derived metadata and reports true; otherwise it does nothing.
func (c *Client) skipUnchangedFeed(ctx context.Context, metadata ImportMetadatum, feed FeedIdentity) (bool, error) {
	if metadata.FileHash != feed.Hash || metadata.FileSource != feed.Source {
		return false, nil
	}
	rows, err := c.Queries.ListFeedInfo(ctx)
	if err != nil {
		return false, fmt.Errorf("error checking stored feed info: %w", err)
	}
	for _, row := range rows {
		if row.FeedID != feed.FeedID {
			return false, nil
		}
	}
	if err := c.refreshFeedExpiry(ctx); err != nil {
		return false, err
	}
	logger := slog.Default().With(slog.String("component", "gtfs_importer"))
	logging.LogOperation(logger, "gtfs_data_unchanged_skipping_import", slog.String("hash", feed.Hash[:8]))
	return true, nil
}

// refreshFeedExpiry recomputes feed_expires_at from the stored calendar. It
// runs when a feed is found unchanged, so existing databases pick up
// corrections to the expiry calculation on upgrade without a re-import.
func (c *Client) refreshFeedExpiry(ctx context.Context) error {
	err := c.withTransaction(ctx, nil, "refresh_feed_expiry", func(tx *sql.Tx) error {
		return updateFeedExpiresAtFromCalendar(ctx, c.Queries.WithTx(tx))
	})
	if err != nil {
		return fmt.Errorf("failed to refresh feed expiry: %w", err)
	}
	return nil
}

func (c *Client) StoreGtfsData(ctx context.Context, data *GtfsData) (bool, error) {
	logger := slog.Default().With(slog.String("component", "gtfs_importer"))

	startTime := time.Now()
	defer func() {
		endTime := time.Now()

		c.importRuntime = endTime.Sub(startTime)

		logging.LogOperation(logger, "gtfs_data_import_completed",
			slog.Duration("duration_ms", c.importRuntime),
			slog.String("source", appconf.RedactURL(data.Source)))
	}()

	// 1. Check if we already have this data imported
	var hasExisting bool
	existingMetadata, err := c.Queries.GetImportMetadata(ctx)
	if err == nil {
		hasExisting = true
		skipped, err := c.skipUnchangedFeed(ctx, existingMetadata, FeedIdentity{Hash: data.Hash, Source: data.Source, FeedID: data.FeedID})
		if err != nil {
			return false, err
		}
		if skipped {
			return false, nil
		}
	} else if err != sql.ErrNoRows {
		// Some other error occurred
		return false, fmt.Errorf("error checking import metadata: %w", err)
	}

	if data.stream == nil {
		return false, errNotParsed
	}

	// A refresh replaces the stored schedule and nothing recovers the one it replaced,
	// so refuse a feed whose services plan no operating date. A first import has
	// nothing to protect and has to load, so the check is gated on there being a
	// stored feed.
	if hasExisting {
		if err := refuseRefreshWithoutPlannedService(data.Static, logger); err != nil {
			return false, err
		}
	}

	logging.LogOperation(logger, "retrieved_static_data", slog.Int("warnings", len(data.Static.Warnings)))

	staticCounts := c.staticDataCounts(data.Static)
	for k, v := range staticCounts {
		logging.LogOperation(logger, "static_data_count", slog.String("entity_type", k), slog.Int("count", v))
	}

	logging.LogOperation(logger, "starting_database_import")

	tx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("error starting import transaction: %w", err)
	}
	defer logging.SafeRollbackWithLogging(tx, logger, "StoreGtfsData")

	qtx := c.Queries.WithTx(tx)

	// Clear the old data inside the same transaction so the import is atomic
	if hasExisting {
		hashPrefix := existingMetadata.FileHash
		if len(hashPrefix) > 8 {
			hashPrefix = hashPrefix[:8]
		}
		logging.LogOperation(logger, "gtfs_data_changed_reimporting",
			slog.String("old_hash", hashPrefix),
			slog.String("new_hash", data.Hash[:8]))
		if err := c.clearAllGTFSDataWithQueries(ctx, qtx); err != nil {
			return false, fmt.Errorf("error clearing existing GTFS data: %w", err)
		}
	}

	logging.LogOperation(logger, "inserting_agencies_and_routes",
		slog.Int("agencies", len(data.Static.Agencies)),
		slog.Int("routes", len(data.Static.Routes)))

	for _, a := range data.Static.Agencies {
		params := CreateAgencyParams{
			ID:       a.Id,
			Name:     a.Name,
			Url:      a.Url,
			Timezone: a.Timezone,
			Lang:     nulls.String(a.Language),
			Phone:    nulls.String(a.Phone),
			FareUrl:  nulls.String(a.FareUrl),
			Email:    nulls.String(a.Email),
		}

		_, err := qtx.CreateAgency(ctx, params)
		if err != nil {
			return false, fmt.Errorf("unable to create agency: %w", err)
		}
	}

	singleAgencyID := ""
	if len(data.Static.Agencies) == 1 {
		singleAgencyID = data.Static.Agencies[0].Id
	}

	// routes.color and routes.text_color are CHECK (color IS NULL OR
	// length(color) = 6), and SQLite counts that length in characters. A value
	// whose character length is not six - a seven-character "E318370", a
	// three-character "F00", or a multibyte value that passes a byte count -
	// fails the insert and aborts the whole import, stopping Maglev from
	// starting. A color is cosmetic, so an unusable value is stored as NULL
	// instead, and reported once the transaction commits. storableRouteColor
	// removes the whitespace and the leading '#' a feed may write around the
	// digits before it checks them.
	var droppedColors droppedRouteColors
	for _, r := range data.Static.Routes {
		color, colorOK := storableRouteColor(r.Color)
		if !colorOK {
			droppedColors.add(r.Id, "route_color", r.Color)
		}
		textColor, textColorOK := storableRouteColor(r.TextColor)
		if !textColorOK {
			droppedColors.add(r.Id, "route_text_color", r.TextColor)
		}

		route := CreateRouteParams{
			ID:                r.Id,
			AgencyID:          pickFirstAvailable(r.Agency.Id, singleAgencyID),
			ShortName:         nulls.String(r.ShortName),
			LongName:          nulls.String(r.LongName),
			Desc:              nulls.String(r.Description),
			Type:              int64(r.Type),
			Url:               nulls.String(r.Url),
			Color:             color,
			TextColor:         textColor,
			ContinuousPickup:  toNullInt64(int64(r.ContinuousPickup)),
			ContinuousDropOff: toNullInt64(int64(r.ContinuousDropOff)),
		}

		_, err := qtx.CreateRoute(ctx, route)

		if err != nil {
			return false, fmt.Errorf("unable to create route: %w", err)
		}
	}

	var allFareAttributeParams []CreateFareAttributeParams
	for _, f := range data.Static.FareAttributes {
		var agencyID sql.NullString
		if f.Agency != nil {
			agencyID = nulls.NonEmptyString(f.Agency.Id)
		}
		allFareAttributeParams = append(allFareAttributeParams, CreateFareAttributeParams{
			FareID:           f.Id,
			AgencyID:         agencyID,
			PriceUnits:       f.Price.Units,
			PriceScale:       int64(f.Price.Scale),
			CurrencyType:     f.Price.Currency,
			PaymentMethod:    int64(f.PaymentMethod),
			Transfers:        int32PtrToNullInt64(f.Transfers),
			TransferDuration: int32PtrToNullInt64(f.TransferDuration),
		})
	}
	if len(allFareAttributeParams) > 0 {
		if err := c.bulkInsertFareAttributes(ctx, slices.Values(allFareAttributeParams), tx); err != nil {
			return false, fmt.Errorf("unable to create fare attributes: %w", err)
		}
	}

	var allFareRuleParams []CreateFareRuleParams
	for _, r := range data.Static.FareRules {
		if r.Fare == nil {
			continue
		}
		var routeID sql.NullString
		if r.Route != nil {
			routeID = nulls.NonEmptyString(r.Route.Id)
		}
		allFareRuleParams = append(allFareRuleParams, CreateFareRuleParams{
			FareID:        r.Fare.Id,
			RouteID:       routeID,
			OriginID:      nulls.NonEmptyString(r.OriginZoneId),
			DestinationID: nulls.NonEmptyString(r.DestinationZoneId),
			ContainsID:    nulls.NonEmptyString(r.ContainsZoneId),
		})
	}
	if len(allFareRuleParams) > 0 {
		if err := c.bulkInsertFareRules(ctx, slices.Values(allFareRuleParams), tx); err != nil {
			return false, fmt.Errorf("unable to create fare rules: %w", err)
		}
	}

	var allStopParams []CreateStopParams
	for _, s := range data.Static.Stops {
		// Skip stops without coordinates to prevent nil pointer dereference and avoid
		// storing invalid (0,0) placeholder coordinates that would contaminate spatial
		// indexing and API responses. Per GTFS spec, lat/lon are optional for generic
		// nodes (type=3) and boarding areas (type=4), which are used for modeling
		// pathways within stations.
		//
		// See: https://github.com/OneBusAway/maglev/pull/209
		//
		// Future: If pathways or station accessibility features are needed, consider
		// making lat/lon nullable in the schema and updating handlers accordingly.
		if !stopHasCoordinates(&s) {
			continue
		}
		parentStation := ""
		boarding := s.WheelchairBoarding
		if s.Parent != nil {
			parentStation = s.Parent.Id
			if boarding == gtfs.WheelchairBoarding_NotSpecified &&
				s.Parent.Type == gtfs.StopType_Station &&
				(s.Type == gtfs.StopType_Stop || s.Type == gtfs.StopType_EntranceOrExit) {
				boarding = s.Parent.WheelchairBoarding
			}
		}
		params := CreateStopParams{
			ID: s.Id,
			// [nulls.NonEmptyString] turns empty codes to sql.NullString with Valid: false
			// so [nulls.StringOrDefault] correctly falls back to the raw stop entity ID
			// when building stop responses.
			Code:               nulls.NonEmptyString(s.Code),
			Name:               nulls.String(s.Name),
			Desc:               nulls.String(s.Description),
			Lat:                *s.Latitude,
			Lon:                *s.Longitude,
			ZoneID:             nulls.String(s.ZoneId),
			Url:                nulls.String(s.Url),
			LocationType:       toNullInt64(int64(s.Type)),
			Timezone:           nulls.String(s.Timezone),
			WheelchairBoarding: toNullInt64(int64(boarding)),
			PlatformCode:       nulls.String(s.PlatformCode),
			Direction:          nulls.NonEmptyString(compass.FromStopDirection(s.Direction)), // stops.txt direction, translated; NULL lets the precomputer use shapes
			ParentStation:      nulls.NonEmptyString(parentStation),
			TtsStopName:        nulls.NonEmptyString(s.TtsName),
		}

		allStopParams = append(allStopParams, params)
	}
	if err := c.bulkInsertStops(ctx, slices.Values(allStopParams), tx); err != nil {
		return false, fmt.Errorf("unable to create stops: %w", err)
	}

	var allTranslationParams []CreateTranslationParams
	for _, t := range data.Static.Translations {
		params := CreateTranslationParams{
			TableName:   t.TableName,
			FieldName:   t.FieldName,
			Language:    t.Language,
			Translation: t.Translation,
			RecordID:    nulls.NonEmptyString(t.RecordId),
			RecordSubID: nulls.NonEmptyString(t.RecordSubId),
			FieldValue:  nulls.NonEmptyString(t.FieldValue),
		}

		allTranslationParams = append(allTranslationParams, params)
	}
	if err := c.bulkInsertTranslations(ctx, slices.Values(allTranslationParams), tx); err != nil {
		return false, fmt.Errorf("unable to create translations: %w", err)
	}

	logging.LogOperation(logger, "agencies_and_routes_inserted",
		slog.Int("agencies", len(data.Static.Agencies)),
		slog.Int("routes", len(data.Static.Routes)))
	logging.LogOperation(logger, "inserting_calendar",
		slog.Int("count", len(data.Static.Services)))

	// calendar is CHECK (start_date <= end_date). A feed with a row the other
	// way round used to abort the whole import, taking every valid service with
	// it. Java gives that service no regular days and keeps serving the rest of
	// the feed, so the row is normalized instead: every weekday flag is cleared
	// and the dates collapse to the original end_date. Trips and calendar_dates
	// rows reference the service by id, so the row itself has to stay.
	var invertedServices invertedCalendarRows
	for _, s := range data.Static.Services {
		startDate := s.StartDate.Format("20060102")
		endDate := s.EndDate.Format("20060102")
		params := CreateCalendarParams{
			ID:        s.Id,
			Monday:    boolToInt(s.Monday),
			Tuesday:   boolToInt(s.Tuesday),
			Wednesday: boolToInt(s.Wednesday),
			Thursday:  boolToInt(s.Thursday),
			Friday:    boolToInt(s.Friday),
			Saturday:  boolToInt(s.Saturday),
			Sunday:    boolToInt(s.Sunday),
			StartDate: startDate,
			EndDate:   endDate,
		}

		if startDate > endDate {
			// A service with no weekday flags is how a calendar_dates-only
			// service is already stored, so no new kind of row appears, and the
			// add-exceptions in calendar_dates still apply to it.
			params.Monday = 0
			params.Tuesday = 0
			params.Wednesday = 0
			params.Thursday = 0
			params.Friday = 0
			params.Saturday = 0
			params.Sunday = 0
			params.StartDate = endDate
			invertedServices.add(s.Id, startDate, endDate)
		}

		_, err := qtx.CreateCalendar(ctx, params)
		if err != nil {
			return false, fmt.Errorf("unable to create calendar: %w", err)
		}
	}

	logging.LogOperation(logger, "calendar_inserted",
		slog.Int("count", len(data.Static.Services)))

	var allTripParams []CreateTripParams
	for _, t := range data.Static.Trips {
		// Handle optional shape - shapes.txt is optional in GTFS spec
		var shapeID string
		if t.Shape != nil {
			shapeID = t.Shape.ID
		}

		params := CreateTripParams{
			ID:                   t.ID,
			RouteID:              t.Route.Id,
			ServiceID:            t.Service.Id,
			TripHeadsign:         nulls.String(t.Headsign),
			TripShortName:        nulls.String(t.ShortName),
			DirectionID:          gtfsDirectionIDToDB(t.DirectionId),
			BlockID:              nulls.NonEmptyString(t.BlockID),
			ShapeID:              nulls.NonEmptyString(shapeID),
			WheelchairAccessible: toNullInt64(int64(t.WheelchairAccessible)),
			BikesAllowed:         toNullInt64(int64(t.BikesAllowed)),
		}
		allTripParams = append(allTripParams, params)
	}
	if err := c.bulkInsertTrips(ctx, slices.Values(allTripParams), tx); err != nil {
		return false, fmt.Errorf("unable to create trips: %w", err)
	}

	feedRows := data.rows()
	if err := c.bulkInsertStopTimes(ctx, feedRows.stopTimes(), tx); err != nil {
		return false, fmt.Errorf("unable to create stop times: %w", err)
	}
	if err := feedRows.err; err != nil {
		return false, fmt.Errorf("unable to read stop times: %w", err)
	}

	// Collect frequency entries from all trips. The frequencies table rejects a
	// row whose headway is not positive, whose exact_times is not 0 or 1, or whose
	// start is not before its end, and the insert is INSERT OR IGNORE, so such a
	// row would otherwise disappear without a trace.
	var allFrequencyParams []CreateFrequencyParams
	skippedFrequencies := 0
	for _, t := range data.Static.Trips {
		for _, f := range t.Frequencies {
			params := CreateFrequencyParams{
				TripID:      t.ID,
				StartTime:   int64(f.StartTime),
				EndTime:     int64(f.EndTime),
				HeadwaySecs: int64(f.Headway.Seconds()),
				ExactTimes:  int64(f.ExactTimes),
			}
			if reason := unstorableFrequencyReason(params); reason != "" {
				skippedFrequencies++
				if skippedFrequencies <= maxLoggedSkippedFrequencies {
					logger.Warn("skipping a frequency row the frequencies table cannot store",
						slog.String("trip_id", params.TripID),
						slog.Int64("start_time", params.StartTime),
						slog.Int64("end_time", params.EndTime),
						slog.Int64("headway_secs", params.HeadwaySecs),
						slog.Int64("exact_times", params.ExactTimes),
						slog.String("reason", reason))
				}
				continue
			}
			allFrequencyParams = append(allFrequencyParams, params)
		}
	}
	if skippedFrequencies > 0 {
		logging.LogOperation(logger, "frequencies_skipped",
			slog.Int("count", skippedFrequencies))
		// LogOperation writes at debug level, so the count is also reported at
		// warning level where a default configuration keeps it.
		logger.Warn("skipped frequency rows the frequencies table cannot store",
			slog.Int("count", skippedFrequencies))
	}
	if len(allFrequencyParams) > 0 {
		if err := c.bulkInsertFrequencies(ctx, slices.Values(allFrequencyParams), tx); err != nil {
			return false, fmt.Errorf("unable to create frequencies: %w", err)
		}
	}

	if err := c.bulkInsertShapes(ctx, feedRows.shapes(), tx); err != nil {
		return false, fmt.Errorf("unable to create shapes: %w", err)
	}
	if err := feedRows.err; err != nil {
		return false, fmt.Errorf("unable to read shapes: %w", err)
	}

	if err := storeFeedInfo(ctx, qtx, data); err != nil {
		return false, err
	}

	logging.LogOperation(logger, "updating_import_metadata",
		slog.String("hash", data.Hash[:8]),
		slog.String("source", appconf.RedactURL(data.Source)))

	_, err = qtx.UpsertImportMetadata(ctx, UpsertImportMetadataParams{
		FileHash:   data.Hash,
		ImportTime: time.Now().UnixNano(),
		FileSource: data.Source,
	})
	if err != nil {
		logging.LogError(logger, "Error updating import metadata", err)
		return false, fmt.Errorf("error updating import metadata: %w", err)
	}

	logging.LogOperation(logger, "import_metadata_updated_successfully")

	var allCalendarDateParams []CreateCalendarDateParams

	for _, service := range data.Static.Services {
		// Process added dates (exception type 1)
		for _, date := range service.AddedDates {
			params := CreateCalendarDateParams{
				ServiceID:     service.Id,
				Date:          date.Format("20060102"),
				ExceptionType: 1,
			}
			allCalendarDateParams = append(allCalendarDateParams, params)
		}

		// Process removed dates (exception type 2)
		for _, date := range service.RemovedDates {
			params := CreateCalendarDateParams{
				ServiceID:     service.Id,
				Date:          date.Format("20060102"),
				ExceptionType: 2,
			}
			allCalendarDateParams = append(allCalendarDateParams, params)
		}
	}

	if len(allCalendarDateParams) > 0 {
		if err := c.bulkInsertCalendarDates(ctx, slices.Values(allCalendarDateParams), tx); err != nil {
			logging.LogError(logger, "Unable to create calendar dates", err)
			return false, fmt.Errorf("unable to create calendar dates: %w", err)
		}
	}

	logging.LogOperation(logger, "building_block_trip_index")
	allTripEnds := feedRows.tripEnds
	if err := c.buildBlockTripIndex(ctx, allTripEnds, tx); err != nil {
		logging.LogError(logger, "Unable to build block trip index", err)
		return false, fmt.Errorf("unable to build block trip index: %w", err)
	}
	logging.LogOperation(logger, "block_trip_index_built")

	logging.LogOperation(logger, "calculating_trip_time_bounds")
	if err := qtx.BulkUpdateTripTimeBounds(ctx); err != nil {
		return false, fmt.Errorf("failed to bulk update trip time bounds: %w", err)
	}

	logging.LogOperation(logger, "building_stop_indexes")
	if err := buildStopIndexes(ctx, qtx); err != nil {
		logging.LogError(logger, "Unable to build stop indexes", err)
		return false, err
	}
	logging.LogOperation(logger, "stop_indexes_built")

	logging.LogOperation(logger, "building_block_layover_index")
	if err := c.buildBlockLayoverIndex(ctx, allTripEnds, tx); err != nil {
		logging.LogError(logger, "Unable to build block layover index", err)
		return false, fmt.Errorf("unable to build block layover index: %w", err)
	}
	logging.LogOperation(logger, "block_layover_index_built")

	// Persist feed_expires_at inside the same transaction so it's atomic with
	// the calendar data it was derived from.
	if err := updateFeedExpiresAtFromCalendar(ctx, qtx); err != nil {
		return false, fmt.Errorf("failed to update feed_expires_at: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("error committing import transaction: %w", err)
	}

	invertedServices.log(logger)
	// Only report the dropped colors once the import is committed, so the log
	// never claims a filter that a later rollback undid.
	droppedColors.log(logger)

	logging.LogOperation(logger, "optimizing_database")
	if err := c.OptimizeDatabase(ctx); err != nil {
		logging.LogError(logger, "Unable to optimize database", err)
	} else {
		logging.LogOperation(logger, "database_optimized")
	}

	counts, err := c.TableCounts()
	if err != nil {
		logging.LogError(logger, "Error getting table counts", err)
		return false, fmt.Errorf("failed to get table counts: %w", err)
	}
	for k, v := range counts {
		logging.LogOperation(logger, "table_count", slog.String("table", k), slog.Int("count", v), slog.Bool("static_matches", v == staticCounts[k]))
	}

	return true, nil
}

func stopTimeParams(tripID string, st gtfs.ScheduledStopTime) CreateStopTimeParams {
	return CreateStopTimeParams{
		TripID:            tripID,
		ArrivalTime:       int64(st.ArrivalTime),
		DepartureTime:     int64(st.DepartureTime),
		StopID:            st.Stop.Id,
		StopSequence:      int64(st.StopSequence),
		StopHeadsign:      nulls.String(st.Headsign),
		PickupType:        toNullInt64(int64(st.PickupType)),
		DropOffType:       toNullInt64(int64(st.DropOffType)),
		ShapeDistTraveled: nulls.Float64FromPtr(st.ShapeDistanceTraveled),
		Timepoint:         toNullInt64(boolToInt(st.ExactTimes)),
	}
}

// shapePointParams numbers a shape's points by their position in the shape.
func shapePointParams(shapeID string, idx int, pt gtfs.ShapePoint) CreateShapeParams {
	return CreateShapeParams{
		ShapeID:           shapeID,
		Lat:               pt.Latitude,
		Lon:               pt.Longitude,
		ShapePtSequence:   int64(idx),
		ShapeDistTraveled: nulls.Float64FromPtr(pt.Distance),
	}
}

// buildStopIndexes rebuilds the stop indexes derived from stop_times: stop_routes, then
// stop_agencies, which is built from it.
func buildStopIndexes(ctx context.Context, qtx *Queries) error {
	if err := buildStopRouteIndex(ctx, qtx); err != nil {
		return err
	}
	return buildStopAgencyIndex(ctx, qtx)
}

// buildStopAgencyIndex repopulates stop_agencies from the routes currently serving each
// stop, read from stop_routes, which must already be built. The table is rebuilt rather
// than updated in place because an import replaces the whole feed, and a stop can change
// agency or lose its routes between feed versions.
func buildStopAgencyIndex(ctx context.Context, qtx *Queries) error {
	if err := qtx.ClearStopAgencies(ctx); err != nil {
		return fmt.Errorf("failed to clear stop agencies: %w", err)
	}
	if err := qtx.BuildStopAgencies(ctx); err != nil {
		return fmt.Errorf("failed to build stop agencies: %w", err)
	}
	return nil
}

// buildStopRouteIndex repopulates stop_routes from the trips currently serving each stop,
// rebuilt rather than updated in place for the same reason as buildStopAgencyIndex.
func buildStopRouteIndex(ctx context.Context, qtx *Queries) error {
	if err := qtx.ClearStopRoutes(ctx); err != nil {
		return fmt.Errorf("failed to clear stop routes: %w", err)
	}
	if err := qtx.BuildStopRoutes(ctx); err != nil {
		return fmt.Errorf("failed to build stop routes: %w", err)
	}
	return nil
}

// CoalesceYYYYMMDD normalizes a sqlc interface{} SQLite TEXT date column
// (string, []byte, or NULL) to a YYYYMMDD string. Empty means no value.
func CoalesceYYYYMMDD(v interface{}) (string, error) {
	switch d := v.(type) {
	case nil:
		return "", nil
	case string:
		return d, nil
	case []byte:
		return string(d), nil
	default:
		return "", fmt.Errorf("unexpected type for YYYYMMDD column: %T", v)
	}
}

// updateFeedExpiresAtFromCalendar persists the expiry timestamp for the feed.
// It uses the latest service date from the calendar and extends it by the
// feed's latest departure time (feed-wide across all trips), so a Friday owl
// trip ending at 27:00 pushes expiry past midnight even when the calendar's
// last service date has no trips past 23:00. Call within a transaction so
// expiry is atomic with the calendar and agency data it was derived from.
func updateFeedExpiresAtFromCalendar(ctx context.Context, qtx *Queries) error {
	val, err := qtx.GetFeedEndDate(ctx)
	if err != nil {
		return fmt.Errorf("failed to get feed end date: %w", err)
	}

	dateStr, err := CoalesceYYYYMMDD(val)
	if err != nil {
		return fmt.Errorf("GetFeedEndDate: %w", err)
	}

	var expires sql.NullInt64
	if dateStr != "" {
		parsedTime, err := time.Parse("20060102", dateStr)
		if err != nil {
			return fmt.Errorf("failed to parse feed end date %q: %w", dateStr, err)
		}
		agencies, err := qtx.ListAgencies(ctx)
		if err != nil {
			return fmt.Errorf("failed to get agency timezones: %w", err)
		}
		latestDepartureNs, err := qtx.GetLatestTripDeparture(ctx)
		if err != nil {
			return fmt.Errorf("failed to get feed latest departure time: %w", err)
		}
		expiresAt, err := latestAgencyExpiry(parsedTime, agencies, latestDepartureNs)
		if err != nil {
			return err
		}
		expires = sql.NullInt64{Int64: expiresAt.Unix(), Valid: true}
	}

	if err := qtx.UpdateFeedExpiresAt(ctx, expires); err != nil {
		return fmt.Errorf("failed to persist feed_expires_at: %w", err)
	}
	return nil
}

func latestAgencyExpiry(serviceDate time.Time, agencies []Agency, latestStopNs int64) (time.Time, error) {
	if len(agencies) == 0 {
		return time.Time{}, fmt.Errorf("cannot calculate feed expiry without an agency timezone")
	}
	// Use the latest stop time duration from the feed, with end-of-day as a floor
	// so feeds without stop times (or with stop times before 23:59:59) still expire
	// at the same time as before this change.
	const endOfDayNs = int64(23*time.Hour + 59*time.Minute + 59*time.Second)
	if latestStopNs < endOfDayNs {
		latestStopNs = endOfDayNs
	}
	var latest time.Time
	seen := make(map[string]bool)
	for _, agency := range agencies {
		timezone := strings.TrimSpace(agency.Timezone)
		if seen[timezone] {
			continue
		}
		if timezone == "" {
			return time.Time{}, fmt.Errorf("agency %q has empty timezone", agency.ID)
		}
		location, err := time.LoadLocation(timezone)
		if err != nil {
			return time.Time{}, fmt.Errorf("agency %q has invalid timezone %q: %w", agency.ID, timezone, err)
		}
		seen[timezone] = true
		// Compute midnight as "noon minus 12h" per the GTFS elapsed-time
		// convention, which avoids the DST-gap and fold ambiguity that
		// affects building a wall-clock time directly.
		expiresAt := time.Date(serviceDate.Year(), serviceDate.Month(), serviceDate.Day(), 12, 0, 0, 0, location).
			Add(-12 * time.Hour).
			Add(time.Duration(latestStopNs))
		if latest.IsZero() || expiresAt.After(latest) {
			latest = expiresAt
		}
	}
	return latest, nil
}

// storeFeedInfo stores the feed's feed_info.txt row under its configured feed
// ID. A feed without feed_info.txt stores nothing.
func storeFeedInfo(ctx context.Context, q *Queries, data *GtfsData) error {
	info := data.Static.FeedInfo
	if info == nil {
		return nil
	}
	err := q.CreateFeedInfo(ctx, CreateFeedInfoParams{
		FeedID:        data.FeedID,
		PublisherName: info.PublisherName,
		PublisherUrl:  info.PublisherUrl,
		Lang:          info.Language,
		DefaultLang:   nulls.NonEmptyString(info.DefaultLanguage),
		StartDate:     feedInfoDate(info.StartDate),
		EndDate:       feedInfoDate(info.EndDate),
		Version:       nulls.NonEmptyString(info.Version),
		ContactEmail:  nulls.NonEmptyString(info.ContactEmail),
		ContactUrl:    nulls.NonEmptyString(info.ContactUrl),
	})
	if err != nil {
		return fmt.Errorf("unable to create feed info: %w", err)
	}
	return nil
}

// feedInfoDate formats an optional feed_info date as YYYYMMDD.
func feedInfoDate(date *time.Time) sql.NullString {
	if date == nil {
		return sql.NullString{}
	}
	return nulls.String(date.Format("20060102"))
}

// clearAllGTFSDataWithQueries clears all GTFS data using the given Queries (e.g. transaction-scoped).
// Delete order respects foreign key constraints.
func (c *Client) clearAllGTFSDataWithQueries(ctx context.Context, q *Queries) error {
	steps := []struct {
		name  string
		clear func(context.Context) error
	}{
		{"fare_rules", q.ClearFareRules},
		{"fare_attributes", q.ClearFareAttributes},
		{"feed_info", q.ClearFeedInfo},
		{"stop_agencies", q.ClearStopAgencies},
		{"stop_routes", q.ClearStopRoutes},
		{"block_layover", q.ClearBlockLayovers},
		{"block_trip_entry", q.ClearBlockTripEntries},
		{"block_trip_index", q.ClearBlockTripIndices},
		{"frequencies", q.ClearFrequencies},
		{"stop_times", q.ClearStopTimes},
		{"shapes", q.ClearShapes},
		{"trips", q.ClearTrips},
		{"calendar dates", q.ClearCalendarDates},
		{"calendar", q.ClearCalendar},
		{"stops", q.ClearStops},
		{"routes", q.ClearRoutes},
		{"agencies", q.ClearAgencies},
		{"translations", q.ClearTranslations},
	}
	for _, step := range steps {
		if err := step.clear(ctx); err != nil {
			return fmt.Errorf("error clearing %s: %w", step.name, err)
		}
	}
	return nil
}

// clearAllGTFSData clears all GTFS data from the database in the correct order to respect foreign key constraints.
// It runs in its own transaction. Use clearAllGTFSDataWithQueries when you need to clear within an existing transaction.
func (c *Client) clearAllGTFSData(ctx context.Context) error {
	tx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer logging.SafeRollbackWithLogging(tx, slog.Default().With(slog.String("component", "gtfs_importer")), "clearAllGTFSData")
	if err := c.clearAllGTFSDataWithQueries(ctx, c.Queries.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit()
}

// invertedCalendarRows collects the calendar rows an import normalized because
// end_date came before start_date, with a bounded set of examples so the
// warning stays readable on a feed with hundreds of them.
type invertedCalendarRows struct {
	total    int
	examples []string
}

const invertedCalendarExamples = 5

func (r *invertedCalendarRows) add(serviceID, startDate, endDate string) {
	r.total++
	if len(r.examples) < invertedCalendarExamples {
		r.examples = append(r.examples, fmt.Sprintf("%s start_date=%s end_date=%s",
			shortenForLog(serviceID), startDate, endDate))
	}
}

// log reports the normalized rows once the import has committed, so a
// rolled-back import does not warn about rows it never stored.
func (r *invertedCalendarRows) log(logger *slog.Logger) {
	if r == nil || r.total == 0 {
		return
	}
	logger.Warn("stored calendar rows with end_date before start_date as services with no regular days",
		slog.Int("services", r.total),
		slog.String("examples", strings.Join(r.examples, "; ")),
		slog.Int("examples_shown", len(r.examples)))
}

// shortenForLog bounds one field of a warning example, cutting on runes so a
// long service id cannot make the line unreadable and no value is split into
// invalid UTF-8.
func shortenForLog(value string) string {
	const maxRunes = 32
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "..."
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func toNullInt64(i int64) sql.NullInt64 {
	if i != 0 {
		return sql.NullInt64{
			Int64: i,
			Valid: true,
		}
	}
	return sql.NullInt64{}
}

func int32PtrToNullInt64(i *int32) sql.NullInt64 {
	if i == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{
		Int64: int64(*i),
		Valid: true,
	}
}

// gtfsDirectionIDToDB converts a go-gtfs DirectionID enum back to the raw
// GTFS CSV value (0 or 1) for database storage. The go-gtfs enum numbers
// DirectionID_True=1 and DirectionID_False=2, which does not match the GTFS
// spec (direction_id is 0 or 1). Storing the raw CSV value keeps downstream
// code (ordering, Java-parity grouping, serialization) consistent with the
// GTFS spec and with onebusaway-application-modules.
func gtfsDirectionIDToDB(d gtfs.DirectionID) sql.NullInt64 {
	switch d {
	case gtfs.DirectionID_True:
		return sql.NullInt64{Int64: 1, Valid: true}
	case gtfs.DirectionID_False:
		return sql.NullInt64{Int64: 0, Valid: true}
	default:
		return sql.NullInt64{}
	}
}

func pickFirstAvailable(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// storableRouteColor returns the value to store in routes.color or
// routes.text_color, and false when it is unusable. GTFS defines both as six
// hexadecimal digits with no leading '#', and the check is that strict on
// purpose: it is what keeps a multibyte value from passing a byte count into a
// column that counts characters. It is stricter than the schema's length-only
// CHECK, so a six-character value that is not hex, which the database used to
// accept, is now stored as NULL.
//
// The surrounding whitespace and one leading '#' are removed before the check:
// go-gtfs hands the cell through as written, and Java serves the trimmed value,
// so "#E31837" and " E31837 " both store as E31837. A cell that is empty once
// trimmed is NULL as before and is not reported as dropped. A cell that still
// holds something after the trim is reported, so a lone "#" is dropped with a
// warning rather than passing for an absent value.
func storableRouteColor(value string) (stored sql.NullString, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return sql.NullString{}, true
	}
	value = strings.TrimPrefix(value, "#")
	if !isSixHexDigits(value) {
		return sql.NullString{}, false
	}
	return sql.NullString{String: value, Valid: true}, true
}

func isSixHexDigits(value string) bool {
	if len(value) != 6 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// droppedRouteColors collects the route colors an import could not store, with a
// bounded set of examples so the warning stays readable on a feed with hundreds
// of bad rows.
type droppedRouteColors struct {
	total    int
	examples []string
}

const droppedRouteColorExamples = 5

func (d *droppedRouteColors) add(routeID, field, value string) {
	d.total++
	if len(d.examples) < droppedRouteColorExamples {
		d.examples = append(d.examples, fmt.Sprintf("%s %s=%q",
			truncateForLog(routeID), field, truncateForLog(value)))
	}
}

// truncateForLog bounds one example field, so a feed with a very long route ID
// or color cannot make the warning unreadable. It cuts on runes, so it never
// splits a multibyte value into invalid UTF-8.
func truncateForLog(value string) string {
	const maxRunes = 24
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "..."
}

func (d *droppedRouteColors) log(logger *slog.Logger) {
	if d == nil || d.total == 0 {
		return
	}
	logger.Warn("stored NULL for route colors that are not six hex digits",
		slog.Int("values", d.total),
		slog.String("examples", strings.Join(d.examples, "; ")),
		slog.Int("examples_shown", len(d.examples)))
}

// stopInsert inserts stops rows for insertInBatches.
var stopInsert = batchInsert[CreateStopParams]{
	table: "stops",
	columns: []string{"id", "code", "name", "\"desc\"", "lat", "lon", "zone_id", "url",
		"location_type", "timezone", "wheelchair_boarding", "platform_code", "direction", "parent_station", "tts_stop_name"},
	appendArgs: func(args []any, s CreateStopParams) []any {
		return append(args, s.ID, s.Code, s.Name, s.Desc, s.Lat, s.Lon, s.ZoneID, s.Url,
			s.LocationType, s.Timezone, s.WheelchairBoarding, s.PlatformCode, s.Direction, s.ParentStation, s.TtsStopName)
	},
	progressInterval: 10_000,
	insertPrefix:     "INSERT OR REPLACE INTO",
}

// bulkInsertStops inserts stops in the order they arrive, holding one batch at
// a time. If tx is non-nil it uses that transaction and does not commit; if
// nil it starts its own and commits.
func (c *Client) bulkInsertStops(ctx context.Context, stops iter.Seq[CreateStopParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, stopInsert, stops)
}

// translationInsert inserts translations rows for insertInBatches.
var translationInsert = batchInsert[CreateTranslationParams]{
	table: "translations",
	columns: []string{"table_name", "field_name", "language", "translation",
		"record_id", "record_sub_id", "field_value"},
	appendArgs: func(args []any, t CreateTranslationParams) []any {
		return append(args, t.TableName, t.FieldName, t.Language, t.Translation,
			t.RecordID, t.RecordSubID, t.FieldValue)
	},
	progressInterval: 10_000,
}

// bulkInsertTranslations inserts translations in the order they arrive, holding one batch at
// a time. If tx is non-nil it uses that transaction and does not commit; if
// nil it starts its own and commits.
func (c *Client) bulkInsertTranslations(ctx context.Context, translations iter.Seq[CreateTranslationParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, translationInsert, translations)
}

// tripInsert inserts trips rows for insertInBatches.
var tripInsert = batchInsert[CreateTripParams]{
	table: "trips",
	columns: []string{"id", "route_id", "service_id", "trip_headsign", "trip_short_name",
		"direction_id", "block_id", "shape_id", "wheelchair_accessible", "bikes_allowed",
		"min_arrival_time", "max_departure_time"},
	appendArgs: func(args []any, t CreateTripParams) []any {
		return append(args, t.ID, t.RouteID, t.ServiceID, t.TripHeadsign, t.TripShortName,
			t.DirectionID, t.BlockID, t.ShapeID, t.WheelchairAccessible, t.BikesAllowed,
			t.MinArrivalTime, t.MaxDepartureTime)
	},
	progressInterval: 25_000,
	insertPrefix:     "INSERT OR REPLACE INTO",
}

// bulkInsertTrips inserts trips in the order they arrive, holding one batch at
// a time. If tx is non-nil it uses that transaction and does not commit; if
// nil it starts its own and commits.
func (c *Client) bulkInsertTrips(ctx context.Context, trips iter.Seq[CreateTripParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, tripInsert, trips)
}

// stopTimeInsert inserts stop_times rows for insertInBatches.
var stopTimeInsert = batchInsert[CreateStopTimeParams]{
	table: "stop_times",
	columns: []string{"trip_id", "arrival_time", "departure_time", "stop_id", "stop_sequence",
		"stop_headsign", "pickup_type", "drop_off_type", "shape_dist_traveled", "timepoint"},
	appendArgs: func(args []any, st CreateStopTimeParams) []any {
		return append(args, st.TripID, st.ArrivalTime, st.DepartureTime, st.StopID, st.StopSequence,
			st.StopHeadsign, st.PickupType, st.DropOffType, st.ShapeDistTraveled, st.Timepoint)
	},
	progressInterval: 100_000,
}

// bulkInsertStopTimes inserts stop times in the order they arrive, holding one
// batch at a time. If tx is non-nil it uses that transaction and does not
// commit; if nil it starts its own and commits.
func (c *Client) bulkInsertStopTimes(ctx context.Context, stopTimes iter.Seq[CreateStopTimeParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, stopTimeInsert, stopTimes)
}

// shapeInsert inserts shapes rows for insertInBatches.
var shapeInsert = batchInsert[CreateShapeParams]{
	table:   "shapes",
	columns: []string{"shape_id", "lat", "lon", "shape_pt_sequence", "shape_dist_traveled"},
	appendArgs: func(args []any, s CreateShapeParams) []any {
		return append(args, s.ShapeID, s.Lat, s.Lon, s.ShapePtSequence, s.ShapeDistTraveled)
	},
	progressInterval: 50_000,
}

// bulkInsertShapes inserts shape points in the order they arrive, holding one
// batch at a time. If tx is non-nil it uses that transaction and does not
// commit; if nil it starts its own and commits.
func (c *Client) bulkInsertShapes(ctx context.Context, shapes iter.Seq[CreateShapeParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, shapeInsert, shapes)
}

// frequencyInsert inserts frequencies rows for insertInBatches.
var frequencyInsert = batchInsert[CreateFrequencyParams]{
	table:   "frequencies",
	columns: []string{"trip_id", "start_time", "end_time", "headway_secs", "exact_times"},
	appendArgs: func(args []any, f CreateFrequencyParams) []any {
		return append(args, f.TripID, f.StartTime, f.EndTime, f.HeadwaySecs, f.ExactTimes)
	},
	progressInterval: 5_000,
	insertPrefix:     "INSERT OR IGNORE INTO",
}

// maxLoggedSkippedFrequencies bounds the per-row warnings for frequency rows the
// frequencies table cannot store; the summary log always carries the full count.
const maxLoggedSkippedFrequencies = 10

// unstorableFrequencyReason reports why the frequencies table would reject a row,
// so the import can say which rows it is dropping instead of letting INSERT OR
// IGNORE discard them silently. It mirrors the CHECK constraints in schema.sql.
func unstorableFrequencyReason(p CreateFrequencyParams) string {
	switch {
	case p.HeadwaySecs <= 0:
		return "headway_secs must be positive"
	case p.ExactTimes != 0 && p.ExactTimes != 1:
		return "exact_times must be 0 or 1"
	case p.StartTime >= p.EndTime:
		return "start_time must be before end_time"
	}
	return ""
}

// bulkInsertFrequencies inserts frequencies in the order they arrive, holding
// one batch at a time. If tx is non-nil it uses that transaction and does not
// commit; if nil it starts its own and commits.
func (c *Client) bulkInsertFrequencies(ctx context.Context, frequencies iter.Seq[CreateFrequencyParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, frequencyInsert, frequencies)
}

// fareAttributeInsert inserts fare_attributes rows for insertInBatches.
var fareAttributeInsert = batchInsert[CreateFareAttributeParams]{
	table: "fare_attributes",
	columns: []string{"fare_id", "agency_id", "price_units", "price_scale",
		"currency_type", "payment_method", "transfers", "transfer_duration"},
	appendArgs: func(args []any, f CreateFareAttributeParams) []any {
		return append(args, f.FareID, f.AgencyID, f.PriceUnits, f.PriceScale,
			f.CurrencyType, f.PaymentMethod, f.Transfers, f.TransferDuration)
	},
	progressInterval: 1_000,
	insertPrefix:     "INSERT OR REPLACE INTO",
}

// bulkInsertFareAttributes inserts fare attributes in the order they arrive,
// holding one batch at a time. If tx is non-nil it uses that transaction and
// does not commit; if nil it starts its own and commits.
func (c *Client) bulkInsertFareAttributes(ctx context.Context, fares iter.Seq[CreateFareAttributeParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, fareAttributeInsert, fares)
}

// fareRuleInsert inserts fare_rules rows for insertInBatches.
var fareRuleInsert = batchInsert[CreateFareRuleParams]{
	table:   "fare_rules",
	columns: []string{"fare_id", "route_id", "origin_id", "destination_id", "contains_id"},
	appendArgs: func(args []any, r CreateFareRuleParams) []any {
		return append(args, r.FareID, r.RouteID, r.OriginID, r.DestinationID, r.ContainsID)
	},
	progressInterval: 10_000,
	insertPrefix:     "INSERT INTO",
}

// bulkInsertFareRules inserts fare rules in the order they arrive, holding
// one batch at a time. If tx is non-nil it uses that transaction and does not
// commit; if nil it starts its own and commits.
func (c *Client) bulkInsertFareRules(ctx context.Context, rules iter.Seq[CreateFareRuleParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, fareRuleInsert, rules)
}

// calendarDateInsert inserts calendar_dates rows for insertInBatches.
var calendarDateInsert = batchInsert[CreateCalendarDateParams]{
	table:   "calendar_dates",
	columns: []string{"service_id", "date", "exception_type"},
	appendArgs: func(args []any, cd CreateCalendarDateParams) []any {
		return append(args, cd.ServiceID, cd.Date, cd.ExceptionType)
	},
	progressInterval: 10_000,
	insertPrefix:     "INSERT OR REPLACE INTO",
}

// bulkInsertCalendarDates inserts calendar dates in the order they arrive,
// holding one batch at a time. If tx is non-nil it uses that transaction and
// does not commit; if nil it starts its own and commits.
func (c *Client) bulkInsertCalendarDates(ctx context.Context, calendarDates iter.Seq[CreateCalendarDateParams], tx *sql.Tx) error {
	return bulkInsertRows(ctx, c, tx, calendarDateInsert, calendarDates)
}

// OptimizeDatabase runs PRAGMA analysis_limit and ANALYZE after an import
// so SQLite computes query planner statistics (stored in sqlite_stat1).
func (c *Client) OptimizeDatabase(ctx context.Context) error {
	conn, err := c.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire connection for optimization: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "PRAGMA analysis_limit = 1000"); err != nil {
		return fmt.Errorf("failed to set analysis_limit: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ANALYZE"); err != nil {
		return fmt.Errorf("failed to run analyze: %w", err)
	}
	return nil
}

// enableWALMode enables Write-Ahead Logging, which allows
// concurrent readers and a single writer. journal_mode=WAL is stored in the
// database file, so one PRAGMA applies it to every connection. That is why it
// stays a PRAGMA, while the connection-scoped settings ride the DSN.
func enableWALMode(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		logger := slog.Default().With(slog.String("component", "sqlite_performance"))
		logging.LogError(logger, "failed to enable SQLite WAL mode", err)
		return fmt.Errorf("failed to enable WAL mode: %w", err)
	}
	return nil
}

// configureConnectionPool sets up appropriate connection pool settings for SQLite.
//
// IMPORTANT LIMITATIONS:
//
//   - :memory: databases: MaxOpenConns=1 to ensure data consistency. This SERIALIZES
//     all database access, which can become a bottleneck under high concurrency. Each
//     connection to a :memory: database creates a separate database instance, so we
//     must limit to 1 connection to maintain data integrity.
//
//   - File databases: up to maxOpenConnections connections to allow concurrent
//     access. SQLite with WAL mode supports concurrent readers and a single writer.
//
// For production deployments with high concurrency requirements, consider using a
// file-based database instead of :memory: to take advantage of concurrent connections.
func configureConnectionPool(db *sql.DB, config Config) {
	// For :memory: databases, use only 1 connection since each connection
	// gets its own separate in-memory database
	if config.DBPath == ":memory:" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(maxOpenConnections)

		// Set maximum number of idle connections to 5
		db.SetMaxIdleConns(5)

		// Set maximum lifetime of connections to 5 minutes
		db.SetConnMaxLifetime(5 * time.Minute)
	}
}

// tripEnds is what the block indexes need from a trip: who it is, and its
// first and last stop times.
type tripEnds struct {
	tripID, routeID, serviceID, blockID string
	firstStopID                         string
	firstArrival, firstDeparture        time.Duration
	lastStopID                          string
	lastDeparture                       time.Duration
}

func newTripEnds(trip *gtfs.ScheduledTrip, first, last gtfs.ScheduledStopTime) tripEnds {
	return tripEnds{
		tripID:         trip.ID,
		routeID:        trip.Route.Id,
		serviceID:      trip.Service.Id,
		blockID:        trip.BlockID,
		firstStopID:    first.Stop.Id,
		firstArrival:   first.ArrivalTime,
		firstDeparture: first.DepartureTime,
		lastStopID:     last.Stop.Id,
		lastDeparture:  last.DepartureTime,
	}
}

// blockTripIndexKey represents the grouping key for BlockTripIndex
type blockTripIndexKey struct {
	serviceIDs      string // comma-separated sorted service IDs
	stopSequenceKey string // pipe-separated ordered stop IDs
}

// buildBlockTripIndex creates BlockTripIndex entries by grouping trips with identical
// service IDs and stop sequences. If tx is non-nil it uses that transaction and does not commit; if nil it starts its own and commits.
func (c *Client) buildBlockTripIndex(ctx context.Context, trips []tripEnds, tx *sql.Tx) error {
	logger := slog.Default().With(slog.String("component", "block_trip_index_builder"))

	// A trip's first stop is the layover location where it starts. When a
	// trip ID repeats, the last trip with it wins.
	tripMap := make(map[string]tripEnds)
	for _, trip := range trips {
		tripMap[trip.tripID] = trip
	}

	// Group trips by (serviceID, layoverStopID)
	indexGroups := make(map[blockTripIndexKey][]tripEnds)

	for _, info := range tripMap {
		key := blockTripIndexKey{
			serviceIDs:      info.serviceID,
			stopSequenceKey: info.firstStopID,
		}
		indexGroups[key] = append(indexGroups[key], info)
	}

	logging.LogOperation(logger, "grouped_trips_into_indices",
		slog.Int("total_trips", len(tripMap)),
		slog.Int("unique_indices", len(indexGroups)))

	q := c.Queries
	createdAt := time.Now().Unix()

	if err := c.withTransaction(ctx, tx, "build_block_trip_index", func(tx *sql.Tx) error {
		qtx := q.WithTx(tx)

		for key, trips := range indexGroups {
			// Create unique index key (service ID + layover stop)
			indexKey := fmt.Sprintf("%s|%s", key.serviceIDs, key.stopSequenceKey)

			indexID, err := qtx.CreateBlockTripIndex(ctx, CreateBlockTripIndexParams{
				IndexKey:        indexKey,
				ServiceIds:      key.serviceIDs,
				StopSequenceKey: key.stopSequenceKey,
				CreatedAt:       createdAt,
			})
			if err != nil {
				return fmt.Errorf("failed to create block trip index: %w", err)
			}

			// Sort trips within the group by block_id and then trip_id for deterministic ordering
			slices.SortFunc(trips, func(a, b tripEnds) int {
				if c := cmp.Compare(a.blockID, b.blockID); c != 0 {
					return c
				}
				return cmp.Compare(a.tripID, b.tripID)
			})

			// Insert block_trip_entry records for each trip in this index
			for sequence, trip := range trips {
				err = qtx.CreateBlockTripEntry(ctx, CreateBlockTripEntryParams{
					BlockTripIndexID:  indexID,
					TripID:            trip.tripID,
					BlockID:           nulls.NonEmptyString(trip.blockID),
					ServiceID:         trip.serviceID,
					BlockTripSequence: int64(sequence),
				})
				if err != nil {
					return fmt.Errorf("failed to create block trip entry: %w", err)
				}
			}
		}

		return nil
	}); err != nil {
		return err
	}

	totalEntries := 0
	for _, trips := range indexGroups {
		totalEntries += len(trips)
	}

	logging.LogOperation(logger, "block_trip_index_creation_complete",
		slog.Int("indices_created", len(indexGroups)),
		slog.Int("entries_created", totalEntries))

	return nil
}

// buildBlockLayoverIndex populates the block_layover table: one row per layover
// (the gap between two consecutive trips in the same block that share a terminal
// stop). Layover bounds are stored as nanoseconds since service-day midnight so
// handlers can match against the same units used by stop_times.
func (c *Client) buildBlockLayoverIndex(ctx context.Context, trips []tripEnds, tx *sql.Tx) error {
	logger := slog.Default().With(slog.String("component", "block_layover_builder"))

	type blockKey struct {
		blockID   string
		serviceID string
	}
	blockTrips := make(map[blockKey][]tripEnds)

	for _, trip := range trips {
		if trip.blockID == "" {
			continue
		}
		key := blockKey{blockID: trip.blockID, serviceID: trip.serviceID}
		blockTrips[key] = append(blockTrips[key], trip)
	}

	q := c.Queries
	layoverCount := 0

	if err := c.withTransaction(ctx, tx, "build_block_layover_index", func(tx *sql.Tx) error {
		qtx := q.WithTx(tx)

		for key, trips := range blockTrips {
			if len(trips) < 2 {
				continue
			}

			// Trips are ordered by the arrival time at their first stop, the
			// same start time as trips.min_arrival_time in the block queries.
			// Trips that start at the same time are ordered by ID, so the
			// layovers don't depend on the order of the rows in the feed.
			slices.SortFunc(trips, func(a, b tripEnds) int {
				return cmp.Or(
					cmp.Compare(a.firstArrival, b.firstArrival),
					cmp.Compare(a.tripID, b.tripID),
				)
			})

			for i := 0; i < len(trips)-1; i++ {
				currentTrip := trips[i]
				nextTrip := trips[i+1]

				if currentTrip.lastStopID != nextTrip.firstStopID {
					continue
				}

				// Java's BlockTripLayoverTimeComparator defines the layover
				// window as [prev-trip last-stop DEPARTURE, next-trip first-stop
				// ARRIVAL] — i.e. the interval during which the vehicle is idle
				// at the terminal. Using arrival/departure would widen the
				// window across in-service dwell times at both ends.
				layoverStart := int64(currentTrip.lastDeparture)
				layoverEnd := int64(nextTrip.firstArrival)
				// Skips schedule anomalies where trips overlap at the shared
				// stop (next arrives before prev departs). Also protects the
				// CHECK (layover_start <= layover_end) constraint from
				// aborting the whole import transaction on one bad pair.
				if layoverStart > layoverEnd {
					continue
				}

				err := qtx.CreateBlockLayover(ctx, CreateBlockLayoverParams{
					BlockID:       key.blockID,
					ServiceID:     key.serviceID,
					RouteID:       nextTrip.routeID,
					LayoverStopID: currentTrip.lastStopID,
					LayoverStart:  layoverStart,
					LayoverEnd:    layoverEnd,
					NextTripID:    nextTrip.tripID,
				})
				if err != nil {
					return fmt.Errorf("failed to create block layover: %w", err)
				}
				layoverCount++
			}
		}

		return nil
	}); err != nil {
		return err
	}

	logging.LogOperation(logger, "block_layover_index_creation_complete",
		slog.Int("layovers_created", layoverCount))

	return nil
}

// ValidateAndFilterGTFSData performs structural validation on the parsed GTFS data before import.
// It ensures that required files are present and filters out structurally invalid trips.
// Note: Orphaned entities (routes/stops/services with no remaining trips) are retained.
func ValidateAndFilterGTFSData(data *gtfs.Static, logger *slog.Logger) error {
	return validateAndFilterGTFSData(data, logger, func(tripIndex int) string {
		return inMemoryStopTimesProblem(data.Trips[tripIndex].StopTimes)
	})
}

// minStopTimesPerTrip is the fewest stop times Java's TripEntriesFactory
// keeps a trip with.
const minStopTimesPerTrip = 2

// tooFewStopTimesProblem describes a trip with fewer stop times than
// minStopTimesPerTrip.
const tooFewStopTimesProblem = "trip has fewer than two stop times"

// tooFewStopTimesAtStopsProblem describes a Flex trip whose stop times at
// stops (excluding location/location-group rows) are fewer than
// minStopTimesPerTrip.
const tooFewStopTimesAtStopsProblem = "trip has fewer than two stop times at stops"

// coordinatesStorable reports whether lat and lon fall within the database
// CHECK bounds (-90..90 and -180..180). NaN compares false against every
// bound and Inf falls outside both ranges.
func coordinatesStorable(lat, lon float64) bool {
	return lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

// stopHasCoordinates reports whether s is non-nil and has storable Latitude
// and Longitude values. StoreGtfsData skips stops without valid coordinates,
// so references to them cannot satisfy database foreign keys.
func stopHasCoordinates(s *gtfs.Stop) bool {
	return s != nil && s.Latitude != nil && s.Longitude != nil &&
		coordinatesStorable(*s.Latitude, *s.Longitude)
}

// inMemoryStopTimesProblem checks the stop times of a trip held in memory,
// which may have been built by hand. A streamed feed's GTFS-Flex stop times
// without a stop and stop times referencing stops without coordinates are
// dropped by stopTimesAtStops instead.
func inMemoryStopTimesProblem(stopTimes []gtfs.ScheduledStopTime) string {
	if len(stopTimes) < minStopTimesPerTrip {
		return tooFewStopTimesProblem
	}
	for _, stopTime := range stopTimes {
		if stopTime.Stop == nil || stopTime.Stop.Id == "" {
			return "stop time for trip references missing stop"
		}
		if !stopHasCoordinates(stopTime.Stop) {
			return "stop time for trip references stop without coordinates"
		}
	}
	return ""
}

// streamedStopTimesProblem checks the stop times of a trip in a streamed
// feed, whose stop times are not in memory.
func streamedStopTimesProblem(stream *gtfs.StaticStream) func(tripIndex int) string {
	return func(tripIndex int) string {
		if stream.StopTimeCount(tripIndex) < minStopTimesPerTrip {
			return tooFewStopTimesProblem
		}
		return ""
	}
}

// validateAndFilterGTFSData is ValidateAndFilterGTFSData for a feed whose stop
// times may not be in memory: stopTimesProblem describes what is wrong with
// the stop times of the trip at an index in data.Trips, or returns "" when
// the trip can be imported.
func validateAndFilterGTFSData(data *gtfs.Static, logger *slog.Logger, stopTimesProblem func(tripIndex int) string) error {
	if data == nil {
		return fmt.Errorf("parsed GTFS data is nil")
	}

	if logger == nil {
		logger = slog.Default()
	}

	// Check for required baseline entities (Hard Failures)
	if len(data.Agencies) == 0 {
		return fmt.Errorf("validation failed: no agencies found in feed (missing or empty agency.txt)")
	}
	if len(data.Routes) == 0 {
		return fmt.Errorf("validation failed: no routes found in feed (missing or empty routes.txt)")
	}
	if len(data.Stops) == 0 {
		return fmt.Errorf("validation failed: no stops found in feed (missing or empty stops.txt)")
	}
	if len(data.Trips) == 0 {
		return fmt.Errorf("validation failed: no trips found in feed (missing or empty trips.txt)")
	}

	// Check for service information (Calendar or CalendarDates)
	hasService := false
	for _, service := range data.Services {
		// Check for calendar.txt regular service
		if service.Monday || service.Tuesday || service.Wednesday || service.Thursday || service.Friday || service.Saturday || service.Sunday {
			hasService = true
			break
		}
		// Check for calendar_dates.txt exception service
		if len(service.AddedDates) > 0 || len(service.RemovedDates) > 0 {
			hasService = true
			break
		}
	}
	if !hasService {
		return fmt.Errorf("validation failed: no service calendars or calendar_dates found")
	}

	// Validate parent_station references: clear any that point to a non-existent
	// or unstored (coordinate-less) stop.
	stopIDs := make(map[string]struct{}, len(data.Stops))
	for i := range data.Stops {
		if stopHasCoordinates(&data.Stops[i]) {
			stopIDs[data.Stops[i].Id] = struct{}{}
		}
	}
	orphanedParentRefs := 0
	for i := range data.Stops {
		parent := data.Stops[i].Parent
		if parent == nil || parent.Id == "" {
			continue
		}
		if _, ok := stopIDs[parent.Id]; !ok {
			logger.Warn("stop references missing parent_station, clearing reference",
				slog.String("stop_id", data.Stops[i].Id),
				slog.String("parent_station", parent.Id),
			)
			if orphanedParentRefs == 0 {
				// A streamed feed still reads from the parsed stops, so
				// change a copy.
				data.Stops = slices.Clone(data.Stops)
			}
			data.Stops[i].Parent = nil
			orphanedParentRefs++
		}
	}
	if orphanedParentRefs > 0 {
		logger.Warn("cleared orphaned parent_station references",
			slog.Int("count", orphanedParentRefs),
		)
	}

	// Foreign Key / Relationship Checks (Warnings & Filtering)
	var validTrips []gtfs.ScheduledTrip
	for i, trip := range data.Trips {
		// Ensure the trip points to a valid route
		if trip.Route == nil || trip.Route.Id == "" {
			logger.Warn("trip references missing or invalid route, skipping trip", slog.String("trip_id", trip.ID))
			continue
		}

		// Ensure the trip points to a valid service
		if trip.Service == nil || trip.Service.Id == "" {
			logger.Warn("trip references missing or invalid service, skipping trip", slog.String("trip_id", trip.ID))
			continue
		}

		if problem := stopTimesProblem(i); problem != "" {
			logger.Warn(problem+", skipping trip", slog.String("trip_id", trip.ID))
			continue
		}

		// Keep the trip if it passes all checks
		validTrips = append(validTrips, trip)
	}

	// go-gtfs drops a trip whose service id has no calendar row while it parses, so
	// this counts only a feed assembled in memory. It is logged rather than refused,
	// because a feed that parses today has to keep importing.
	knownServiceIDs := make(map[string]struct{}, len(data.Services))
	for _, service := range data.Services {
		knownServiceIDs[service.Id] = struct{}{}
	}
	unknownServiceTrips := 0
	for _, trip := range validTrips {
		if trip.Service == nil {
			continue
		}
		if _, ok := knownServiceIDs[trip.Service.Id]; !ok {
			unknownServiceTrips++
		}
	}
	if unknownServiceTrips > 0 {
		logger.Warn("trips reference service ids with no calendar or calendar_dates row",
			slog.Int("trips", unknownServiceTrips),
		)
	}

	filteredCount := len(data.Trips) - len(validTrips)
	if filteredCount > 0 {
		filteredPct := float64(filteredCount) / float64(len(data.Trips)) * 100
		logger.Warn("GTFS validation filtered invalid trips",
			slog.Int("original_count", len(data.Trips)),
			slog.Int("valid_count", len(validTrips)),
			slog.Int("filtered_count", filteredCount),
			slog.Float64("filtered_percent", filteredPct),
		)
	}

	data.Trips = validTrips

	// Ensure we didn't filter out every single trip in the feed
	if len(data.Trips) == 0 {
		return fmt.Errorf("validation failed: every trip was filtered out (bad route, service or stop references, or fewer than two stop times)")
	}

	return nil
}

// EffectiveBlockID returns the trip's block ID, or its trip ID when the trip has no block.
func EffectiveBlockID(trip Trip) sql.NullString {
	if !trip.BlockID.Valid || trip.BlockID.String == "" {
		return nulls.String(trip.ID)
	}
	return trip.BlockID
}

// classifyCalendarRows splits the feed's calendar rows into the services that plan at
// least one operating date and the ones that do not, and counts the rows that plan none
// by the reason: an end date before the start date, or no enabled weekday inside the
// range. It also returns every service id the feed defines, so a trip that references a
// service with no calendar row can be told apart from one that references a service that
// plans nothing.
func classifyCalendarRows(services []gtfs.Service) (planned, known map[string]struct{}, invertedRows, weekdaylessRows int) {
	planned = make(map[string]struct{}, len(services))
	known = make(map[string]struct{}, len(services))
	for _, service := range services {
		known[service.Id] = struct{}{}
		// A type-1 exception adds service on its date, whatever the calendar row says.
		if len(service.AddedDates) > 0 {
			planned[service.Id] = struct{}{}
			continue
		}
		// A type-2 exception removes service and adds none, so on its own it is not
		// service: a feed whose only calendar_dates entry is a removal still needs
		// usable regular service, or it would replace a working schedule with none.
		if !hasWeekdayFlag(service) {
			weekdaylessRows++
			continue
		}
		// A row whose end date precedes its start date plans no regular service day,
		// the same way Java's CalendarServiceDataFactoryImpl gives it none, so it does
		// not count as service.
		if service.EndDate.Before(service.StartDate) {
			invertedRows++
			continue
		}
		// An enabled weekday is not enough on its own: the range has to reach one of
		// them. A Monday-only row whose start and end are the same Sunday plans no
		// date at all, so it does not count as service either.
		if !hasEnabledWeekdayInRange(service) {
			weekdaylessRows++
			continue
		}
		planned[service.Id] = struct{}{}
	}
	return planned, known, invertedRows, weekdaylessRows
}

// ErrRefreshRefused marks a refresh the store refused because it would replace a stored
// schedule with one where nothing ever runs. Only refuseRefreshWithoutPlannedService raises
// it, and that check runs only when a feed is already stored, so a first import never
// carries it. A caller that already holds a stored feed can keep serving it instead of
// failing: a bad feed must not take the API down.
var ErrRefreshRefused = errors.New("refused refresh: the replacement would leave no operating service")

// refuseRefreshWithoutPlannedService refuses a refresh that would replace a stored
// schedule with one where nothing ever runs. It runs only when a feed is already
// stored: on a first import there is no schedule to protect and refusing would leave
// the server with no data at all, so the feed loads the way it always has.
func refuseRefreshWithoutPlannedService(data *gtfs.Static, logger *slog.Logger) error {
	plannedServiceIDs, knownServiceIDs, invertedRows, weekdaylessRows := classifyCalendarRows(data.Services)
	if len(plannedServiceIDs) == 0 {
		if unplannedRows := invertedRows + weekdaylessRows; unplannedRows > 0 {
			return fmt.Errorf("%w: no service calendars or calendar_dates found; %d calendar row(s) plan no service: %d with an end date before their start date and %d with no enabled weekday inside their date range", ErrRefreshRefused, unplannedRows, invertedRows, weekdaylessRows)
		}
		return fmt.Errorf("validation failed: no service calendars or calendar_dates found")
	}

	// A service can plan dates without any trip using it, so a feed can pass the check
	// above and still store a schedule where no trip ever runs: the refresh replaces
	// the stored feed, and nothing recovers the schedule it replaced. Refuse it when
	// every kept trip that references a service the feed defines points at one that
	// plans nothing. A trip referencing a service with no calendar row at all is a
	// different defect and is only logged, so such a feed still imports as before.
	knownServiceTrips, plannedServiceTrips := 0, 0
	usedKnownServiceIDs := make(map[string]struct{}, len(data.Trips))
	for _, trip := range data.Trips {
		if trip.Service == nil {
			continue
		}
		if _, ok := knownServiceIDs[trip.Service.Id]; !ok {
			continue
		}
		knownServiceTrips++
		usedKnownServiceIDs[trip.Service.Id] = struct{}{}
		if _, ok := plannedServiceIDs[trip.Service.Id]; ok {
			plannedServiceTrips++
		}
	}
	if knownServiceTrips > 0 && plannedServiceTrips == 0 {
		return fmt.Errorf("%w: no trip references a service that plans an operating date; %d calendar row(s) plan no service and the %d service(s) the trips use plan none", ErrRefreshRefused, invertedRows+weekdaylessRows, len(usedKnownServiceIDs))
	}
	return nil
}

// hasWeekdayFlag reports whether a calendar row enables any weekday at all. A row
// with none is how a calendar_dates-only service is stored, and on its own it
// plans no regular day.
func hasWeekdayFlag(service gtfs.Service) bool {
	return service.Monday || service.Tuesday || service.Wednesday || service.Thursday ||
		service.Friday || service.Saturday || service.Sunday
}

// hasEnabledWeekdayInRange reports whether at least one enabled weekday falls on a
// date inside the row's inclusive [start, end] range. A row can enable a weekday
// that its own range never reaches, and then it plans no operating date.
func hasEnabledWeekdayInRange(service gtfs.Service) bool {
	enabled := [7]bool{
		time.Sunday:    service.Sunday,
		time.Monday:    service.Monday,
		time.Tuesday:   service.Tuesday,
		time.Wednesday: service.Wednesday,
		time.Thursday:  service.Thursday,
		time.Friday:    service.Friday,
		time.Saturday:  service.Saturday,
	}
	for weekday, on := range enabled {
		if !on {
			continue
		}
		daysAhead := (weekday - int(service.StartDate.Weekday()) + 7) % 7
		if !service.StartDate.AddDate(0, 0, daysAhead).After(service.EndDate) {
			return true
		}
	}
	return false
}
