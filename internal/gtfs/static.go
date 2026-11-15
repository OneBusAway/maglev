package gtfs

import (
	"context"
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

	// Update every 24 hours
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for { // nolint
		select {
		case <-ticker.C:
			func() {
				ctx, cancel := context.WithTimeout(workerCtx, 5*time.Minute)
				defer cancel()

				_, err := manager.ReloadStatic(ctx)
				if err != nil {
					logging.LogError(logger, "Error updating GTFS data", err,
						slog.String("source", appconf.RedactURL(manager.config.GtfsURL)))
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

// staticSnapshot is the in-memory state a reload derives from the database.
type staticSnapshot struct {
	regionBounds  map[string]*RegionBounds
	firstAgencyID string
	flexIndex     *FlexIndex
	systemETag    string
}

// publishStaticSnapshot swaps in the snapshot of a reload. The static lock
// covers only the swap and the cache replacement, so readers are not held up
// by the logging that follows the reload. The ETag and the on-demand index
// change in the same swap, so an ETag always names the index it was served
// with.
func (manager *Manager) publishStaticSnapshot(changed bool, snapshot staticSnapshot) {
	manager.staticMutex.Lock()
	defer manager.staticMutex.Unlock()

	manager.regionBounds = snapshot.regionBounds
	manager.firstAgencyID = snapshot.firstAgencyID
	manager.flexIndex = snapshot.flexIndex
	manager.systemETag = snapshot.systemETag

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

// currentRegionBounds returns the previously published region bounds map so a
// reload can preserve it when recomputation fails.
func (manager *Manager) currentRegionBounds() map[string]*RegionBounds {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return manager.regionBounds
}

// nextFlexIndex never fails the reload: the database has already been
// swapped, so the rest of the in-memory state must still follow it. Unchanged
// data keeps the index already built from it, so a periodic refresh does not
// re-read the on-demand tables and re-parse every zone. A failed build
// publishes no index (FlexIndex serves an empty one), so on-demand lookups go
// dark and the next reload tries again even when the data is unchanged.
func (manager *Manager) nextFlexIndex(ctx context.Context, dataChanged bool, logger *slog.Logger) *FlexIndex {
	if current := manager.builtFlexIndex(); current != nil && !dataChanged {
		return current
	}
	flexIndex, err := buildFlexIndex(ctx, manager.GtfsDB, logger)
	if err != nil {
		logging.LogError(logger, "Error building on-demand index; serving none", err)
		return nil
	}
	return flexIndex
}

// builtFlexIndex returns the published index, or nil when none has been built.
func (manager *Manager) builtFlexIndex() *FlexIndex {
	manager.staticMutex.RLock()
	defer manager.staticMutex.RUnlock()
	return manager.flexIndex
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

	snapshot := staticSnapshot{
		regionBounds:  newRegionBounds,
		firstAgencyID: newFirstAgencyID,
		flexIndex:     manager.nextFlexIndex(ctx, changed, logger),
		systemETag:    readSystemETag(ctx, manager.GtfsDB),
	}
	if snapshot.flexIndex == nil {
		// A failed build serves empty /ondemand payloads. Leave them untagged,
		// so a client that revalidates after the next good build gets the full
		// body instead of a 304 for the same feed hash.
		snapshot.systemETag = ""
	}
	manager.publishStaticSnapshot(changed, snapshot)

	if eTag := snapshot.systemETag; eTag != "" {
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
		logging.LogError(logger, "Error importing GTFS data", err)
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
