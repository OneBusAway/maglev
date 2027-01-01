package gtfs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/logging"
)

// openGtfsDB opens (or creates) the single SQLite database used by the manager.
// No import work happens here — ReloadStatic imports into the returned client.
func openGtfsDB(config Config) (*gtfsdb.Client, error) {
	dbConfig := newGTFSDBConfig(config.GTFSDataPath, config)
	client, err := gtfsdb.NewClient(dbConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create GTFS database client: %w", err)
	}
	return client, nil
}

// precomputeStopDirections stores each stop's direction for the feed now in
// the database. A failure is logged, not returned: the API computes missing
// directions on demand.
func precomputeStopDirections(ctx context.Context, client *gtfsdb.Client) {
	precomputer := NewDirectionPrecomputer(client.Queries, client.DB)
	if err := precomputer.PrecomputeAllDirections(ctx); err != nil {
		logger := slog.Default().With(slog.String("component", "gtfs_db_builder"))
		logging.LogError(logger, "Failed to precompute stop directions - API will fallback to on-demand calculation", err)
	}
}

func newGTFSDBConfig(dbPath string, config Config) gtfsdb.Config {
	dbConfig := gtfsdb.NewConfig(dbPath, config.Env)
	if config.Metrics != nil {
		dbConfig.QueryMetricsRecorder = config.Metrics
	}
	return dbConfig
}

func validateStaticAgencyTimezones(staticData *gtfs.Static) error {
	for i, agency := range staticData.Agencies {
		tz := strings.TrimSpace(agency.Timezone)
		// Go treats LoadLocation("") as UTC, so we consider this an error for GTFS validation purposes
		if tz == "" {
			return fmt.Errorf("agency %q has empty timezone", agency.Id)
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("agency %q has invalid timezone %q: %w", agency.Id, tz, err)
		}
		// Write the trimmed value back so downstream LoadLocation calls use the clean string
		staticData.Agencies[i].Timezone = tz
	}
	return nil
}

// UpdateGTFSPeriodically updates the GTFS data on a regular schedule
func (manager *Manager) updateStaticGTFS(workerCtx context.Context) { // nolint
	defer manager.wg.Done()

	// Create a logger for this goroutine
	logger := slog.Default().With(slog.String("component", "gtfs_static_updater"))

	ticker := time.NewTicker(manager.config.StaticRefreshInterval)
	defer ticker.Stop()

	for { // nolint
		select {
		case <-ticker.C:
			func() {
				ctx := workerCtx
				if timeout := manager.config.StaticRefreshTimeout; timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(workerCtx, timeout)
					defer cancel()
				}

				_, err := manager.ReloadStatic(ctx)
				if err != nil {
					logging.LogError(logger, "Error updating GTFS data", err)
				}
			}()
		case <-manager.shutdownChan:
			logging.LogOperation(logger, "shutting_down_static_gtfs_updates")
			return
		}
	}
}

// readFirstAgencyID returns the lowest agency ID in the loaded static feed. An
// empty agency table gives "" with no error; a failed query gives an error, so the
// caller can tell the two apart.
func (manager *Manager) readFirstAgencyID(ctx context.Context) (string, error) {
	agencyIDs, err := manager.GtfsDB.Queries.ListAgencyIds(ctx)
	if err != nil {
		return "", err
	}
	if len(agencyIDs) == 0 {
		return "", nil
	}
	return agencyIDs[0], nil
}

// publishStoredSchedule publishes the schedule already stored in the database when startup
// cannot use the configured feed. Every input is required: a schedule published without its
// region bounds silently loses coverage and out-of-bounds detection, one published without
// its first agency drops the agency prefix from alert IDs, and one published with an unknown
// departure bound sends every arrivals request to a per-stop lookup, and a later refused
// reload cannot repair any of them. So a read that fails stops startup instead of publishing.
func (manager *Manager) publishStoredSchedule(ctx context.Context, logger *slog.Logger) error {
	regionBounds, err := computeRegionBounds(ctx, manager.GtfsDB)
	if err != nil {
		return fmt.Errorf("reading the stored region bounds: %w", err)
	}
	if len(regionBounds) == 0 {
		return errors.New("the stored schedule has no region bounds")
	}
	firstAgencyID, err := manager.readFirstAgencyID(ctx)
	if err != nil {
		return fmt.Errorf("reading the stored first agency ID: %w", err)
	}
	if firstAgencyID == "" {
		return errors.New("the stored schedule has no agency")
	}
	latestTripDeparture, err := manager.readLatestTripDepartureRequired(ctx)
	if err != nil {
		return fmt.Errorf("reading the stored latest trip departure: %w", err)
	}
	manager.publishStaticSnapshot(false, regionBounds, firstAgencyID, latestTripDeparture,
		manager.readNoFrequencyTrips(ctx, logger))
	return nil
}

// storedFeed returns the metadata of the feed a previous run imported. It reports
// false when the database holds no usable import of the configured feed.
func (manager *Manager) storedFeed(ctx context.Context, logger *slog.Logger) (gtfsdb.ImportMetadatum, bool) {
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			logging.LogError(logger, "failed to check for a stored GTFS feed", err)
		}
		return gtfsdb.ImportMetadatum{}, false
	}
	// A schema migration clears the hash to force a reimport, and another
	// source may be another agency's feed.
	if metadata.FileHash == "" || metadata.FileSource != manager.config.GtfsURL {
		return gtfsdb.ImportMetadatum{}, false
	}
	return metadata, true
}

// hasStoredFeed reports whether startup can serve the stored feed when the
// configured one is refused.
func (manager *Manager) hasStoredFeed(ctx context.Context, logger *slog.Logger) bool {
	_, ok := manager.storedFeed(ctx, logger)
	return ok
}

// publishStaticSnapshot swaps in the region bounds, first agency, latest trip
// departure and frequency flag of a reload.
// The static lock covers only the swap and the cache replacement, so readers are
// not held up by the logging that follows the reload.
func (manager *Manager) publishStaticSnapshot(changed bool, regionBounds map[string]*RegionBounds, firstAgencyID string, latestTripDeparture tripDepartureBound, noFrequencyTrips bool) {
	manager.staticMutex.Lock()
	defer manager.staticMutex.Unlock()

	manager.regionBounds = regionBounds
	manager.firstAgencyID = firstAgencyID
	manager.latestTripDeparture = latestTripDeparture
	manager.noFrequencyTrips = noFrequencyTrips

	// Replace direction and trip-distance caches together for the new feed.
	// In-flight calculations retain the retired cache generation.
	if changed && manager.DirectionCalculator != nil {
		manager.DirectionCalculator.ClearCache()
	}
}

// FirstStaticAgencyID returns the first agency ID of the loaded static feed. It is
// the situation ID prefix for an alert that names no agency on a feed with no
// agency-ids, matching the fallback Java's createId uses. It is "" until static data
// has loaded.
func (manager *Manager) FirstStaticAgencyID() string {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return manager.firstAgencyID
}

// tripDepartureBound is the latest departure of any trip in the static feed.
// The zero value is unknown: before the first load, or after a reload whose
// lookup failed, since the stored feed may then differ from the last one read.
type tripDepartureBound struct {
	latest time.Duration
	known  bool
}

// LatestTripDeparture returns the latest departure, as an offset from the
// start of its service day, of any trip in the loaded static feed. Arrivals
// use it to skip the per-stop lookback query on feeds whose trips all end
// within a day of their service date. ok is false while the value is unknown.
func (manager *Manager) LatestTripDeparture() (latest time.Duration, ok bool) {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return manager.latestTripDeparture.latest, manager.latestTripDeparture.known
}

// readLatestTripDeparture reads the latest trip departure of the stored feed.
// A failed query gives an unknown bound rather than the previous feed's value,
// which could be shorter than a trip in the feed now stored. A reload publishes
// with that unknown bound and arrivals read each stop's departure instead.
func (manager *Manager) readLatestTripDeparture(ctx context.Context, logger *slog.Logger) tripDepartureBound {
	latest, err := manager.GtfsDB.Queries.GetLatestTripDeparture(ctx)
	if err != nil {
		logging.LogError(logger, "failed to read latest trip departure; arrivals will read each stop's instead", err)
		return tripDepartureBound{}
	}
	return tripDepartureBound{latest: time.Duration(latest), known: true}
}

// HasFrequencyTrips reports whether the loaded static feed can have
// frequency-based trips, so requests can skip the frequency queries on the many
// feeds that have none. It is true while that is unknown.
func (manager *Manager) HasFrequencyTrips() bool {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return !manager.noFrequencyTrips
}

// readNoFrequencyTrips reports whether the stored feed is known to have no
// frequency-based trips. A failed query gives false, which only costs queries.
func (manager *Manager) readNoFrequencyTrips(ctx context.Context, logger *slog.Logger) bool {
	hasFrequencies, err := manager.GtfsDB.Queries.HasFrequencies(ctx)
	if err != nil {
		logging.LogError(logger, "failed to check for frequency-based trips; requests will query for them", err)
		return false
	}
	return !hasFrequencies
}

// readLatestTripDepartureRequired reads the latest trip departure for the startup
// publish of a stored schedule. Startup publishes once and has no later reload to
// correct the bound, so a failed read is reported instead of published as unknown.
func (manager *Manager) readLatestTripDepartureRequired(ctx context.Context) (tripDepartureBound, error) {
	latest, err := manager.GtfsDB.Queries.GetLatestTripDeparture(ctx)
	if err != nil {
		return tripDepartureBound{}, err
	}
	return tripDepartureBound{latest: time.Duration(latest), known: true}, nil
}

// currentRegionBounds returns the previously published region bounds map so a
// reload can preserve it when recomputation fails.
func (manager *Manager) currentRegionBounds() map[string]*RegionBounds {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return manager.regionBounds
}

// ReloadStatic is the single code path for importing GTFS static data into
// manager.GtfsDB. It is called from both startup (InitGTFSManager) and the
// periodic refresh. Returns (changed, err). Caller is responsible
// for serializing concurrent invocations via staticUpdateMutex when appropriate.
func (manager *Manager) ReloadStatic(ctx context.Context) (bool, error) {
	manager.staticUpdateMutex.Lock()
	defer manager.staticUpdateMutex.Unlock()
	logger := slog.Default().With(slog.String("component", "gtfs_updater"))

	changed, err := manager.storeConfiguredFeed(ctx, logger)
	if err != nil {
		return false, err
	}

	if changed {
		// The parsed feed became garbage when storeConfiguredFeed returned.
		// Collecting it now, and returning its pages to the OS, keeps it out
		// of the precompute's memory and out of the process's footprint.
		debug.FreeOSMemory()
		precomputeStopDirections(ctx, manager.GtfsDB)
	} else {
		logging.LogOperation(logger, "gtfs_static_data_unchanged",
			slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
	}

	manager.publishStoredFeed(ctx, logger, changed)

	if eTag := manager.GetSystemETag(ctx); eTag != "" {
		logging.LogOperation(logger, "system_etag_updated_successfully", slog.String("etag", eTag))
	}

	logging.LogOperation(logger, "gtfs_static_data_reloaded",
		slog.String("source", appconf.RedactURL(manager.config.GtfsURL)),
		slog.String("db_path", manager.config.GTFSDataPath),
		slog.Bool("changed", changed))

	manager.PrintStatistics(ctx)
	manager.logFeedExpiry(ctx, logger)

	return changed, nil
}

// publishStoredFeed reads the values Manager keeps in memory from the feed now
// in the database, and publishes them.
func (manager *Manager) publishStoredFeed(ctx context.Context, logger *slog.Logger, changed bool) {
	newRegionBounds, boundsErr := computeRegionBounds(ctx, manager.GtfsDB)
	if boundsErr != nil {
		logging.LogError(logger, "failed to compute region bounds; keeping the previous value", boundsErr)
		newRegionBounds = manager.currentRegionBounds()
	}
	newFirstAgencyID, agencyErr := manager.readFirstAgencyID(ctx)
	if agencyErr != nil {
		logging.LogError(logger, "failed to read first static agency ID; keeping the previous value", agencyErr)
		newFirstAgencyID = manager.FirstStaticAgencyID()
	}
	manager.publishStaticSnapshot(changed, newRegionBounds, newFirstAgencyID,
		manager.readLatestTripDeparture(ctx, logger), manager.readNoFrequencyTrips(ctx, logger))
}

// startFromStoredFeed publishes the feed a previous run imported, after every
// startup attempt to load the configured one failed with loadErr. It reports
// false when the database holds no usable import of the configured feed.
func (manager *Manager) startFromStoredFeed(ctx context.Context, logger *slog.Logger, loadErr error) bool {
	// Local feeds have no periodic refresh to recover with, so a bad file
	// still fails startup.
	if manager.config.isLocalFile() {
		return false
	}
	metadata, ok := manager.storedFeed(ctx, logger)
	if !ok {
		return false
	}

	logger.Warn("Failed to load GTFS data, starting from the feed stored by a previous run",
		slog.Any("error", loadErr),
		slog.String("source", appconf.RedactURL(manager.config.GtfsURL)),
		slog.Time("imported_at", time.Unix(0, metadata.ImportTime).UTC()))
	manager.publishStoredFeed(ctx, logger, false)
	manager.logFeedExpiry(ctx, logger)
	return true
}

// storeConfiguredFeed fetches the configured feed and, unless the database
// already holds it, parses and stores it. The parsed feed is reachable only
// from here, so it can be freed as soon as this returns. It reports whether
// the database changed.
func (manager *Manager) storeConfiguredFeed(ctx context.Context, logger *slog.Logger) (bool, error) {
	feed, err := fetchFeedFile(ctx, manager.config)
	if err != nil {
		logging.LogError(logger, "Error loading GTFS data", err,
			slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
		return false, err
	}
	defer feed.close()

	skipped, err := manager.GtfsDB.SkipIfImported(ctx, feed.identity(manager.config))
	if err != nil {
		logging.LogError(logger, "Error checking whether GTFS data is already imported", err,
			slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
		return false, err
	}
	if skipped {
		return false, nil
	}

	newData, err := feed.parse(ctx, manager.config)
	if err != nil {
		logging.LogError(logger, "Error loading GTFS data", err,
			slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
		return false, err
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}

	changed, err := manager.GtfsDB.StoreGtfsData(ctx, newData)
	if err != nil {
		logging.LogError(logger, "Error importing GTFS data", err,
			slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
		return false, err
	}
	return changed, nil
}

// logFeedExpiry reads the feed_expires_at value persisted by StoreGtfsData
// and updates the metrics gauge. It logs one warning per expiry band
// (no calendar, expired, ≤1, ≤3, ≤7 days) or an info line otherwise.
//
// The DB write itself happens atomically inside the import transaction;
// this function is read-only.
func (manager *Manager) logFeedExpiry(ctx context.Context, logger *slog.Logger) {
	if manager.Metrics != nil && manager.Metrics.FeedExpiresAt != nil {
		manager.Metrics.FeedExpiresAt.Set(-1)
	}

	expiresAt := manager.FeedExpiresAt(ctx)
	if expiresAt.IsZero() {
		logger.Warn("GTFS feed has no active calendar dates")
		return
	}

	if manager.Metrics != nil && manager.Metrics.FeedExpiresAt != nil {
		manager.Metrics.FeedExpiresAt.Set(float64(expiresAt.Unix()))
	}

	daysUntil := expiresAt.Sub(manager.config.Clock.Now()).Hours() / 24
	switch {
	case daysUntil < 0:
		logger.Warn("GTFS feed has expired", slog.Time("expires_at", expiresAt), slog.Float64("days_overdue", -daysUntil))
	case daysUntil <= 1:
		logger.Warn("GTFS feed expires in 1 day or less", slog.Time("expires_at", expiresAt))
	case daysUntil <= 3:
		logger.Warn("GTFS feed expires in 3 days or less", slog.Time("expires_at", expiresAt))
	case daysUntil <= 7:
		logger.Warn("GTFS feed expires in 7 days or less", slog.Time("expires_at", expiresAt))
	default:
		logger.Info("GTFS feed valid", slog.Time("expires_at", expiresAt), slog.Float64("days_until_expiry", daysUntil))
	}
}
