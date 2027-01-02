package gtfs

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/buildinfo"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/metrics"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/logging"
)

// RegionBounds represents the geographic boundaries of the GTFS region
type RegionBounds struct {
	Lat     float64
	Lon     float64
	LatSpan float64
	LonSpan float64
}

// Manager manages the GTFS data and provides methods to access it.
//
// Lock ordering policy (to prevent deadlocks):
//
//	staticMutex → realTimeMutex
//
// When both locks are needed, staticMutex MUST be acquired first.
// Never acquire staticMutex while holding realTimeMutex.
type Manager struct {
	GtfsDB        *gtfsdb.Client
	realTimeMutex sync.RWMutex
	// merged holds the published view of all realtime feeds. Writers rebuild it
	// under realTimeMutex, which still guards the per-feed maps below; readers
	// load it without any lock. See mergedRealtime in realtime.go.
	merged            atomic.Pointer[mergedRealtime]
	staticUpdateMutex sync.Mutex // Protects against concurrent ReloadStatic calls
	config            Config
	shutdownChan      chan struct{}
	shutdownCancel    context.CancelFunc
	wg                sync.WaitGroup
	shutdownOnce      sync.Once
	shutdownErr       error
	isReady           atomic.Bool // Tracks whether initial data loading is complete

	staticMutex  sync.RWMutex
	regionBounds map[string]*RegionBounds
	// firstAgencyID is the lowest agency ID in the static feed; see FirstStaticAgencyID.
	// It is "" until static data loads. Until then, an alert with no agency on a
	// feed without agency-ids gets an unprefixed situation ID, and the prefix
	// appears once the first reload completes.
	firstAgencyID string
	// latestTripDeparture is the latest departure of any trip in the static
	// feed; see LatestTripDeparture.
	latestTripDeparture tripDepartureBound

	feedTrips    map[string][]gtfs.Trip
	feedVehicles map[string][]gtfs.Vehicle
	feedAlerts   map[string][]gtfs.Alert
	// Creation time of each alert's current content, keyed by feed and alert ID.
	feedAlertCreatedAt map[string]map[string]time.Time
	// Per-feed trips the agency filter dropped because their route couldn't
	// be resolved to any agency. Kept out of the merged view, but the metrics
	// endpoint reports them as that feed's unmatched records.
	feedUnattributedTrips map[string][]gtfs.Trip
	// Per-feed agency each trip update was attributed to at ingestion, keyed
	// by trip ID: its route's agency, else its static trip's, else the
	// feed's first agency-ids entry. Trips without an agency have no entry.
	feedTripAgency map[string]map[string]string // feedID -> tripID -> agencyID
	// Per-feed time its trip data was produced: the trip-updates feed's
	// header timestamp, else its fetch time.
	feedTripDataTime map[string]time.Time
	// Per-feed, per-trip moment the trip update's current timestamp first arrived.
	feedTripUpdateSeen map[string]map[string]tripUpdateSeen
	// Per-feed agency filter: feedID -> set of allowed agency IDs.
	// Populated once during InitGTFSManager before goroutines start; read-only thereafter.
	// No lock is required for reads.
	feedAgencyFilter map[string]map[string]bool
	// Per-feed, per-vehicle last-seen timestamps for stale vehicle expiry
	feedVehicleLastSeen map[string]map[vehicleKey]time.Time // feedID -> vehicleKey -> lastSeen
	// Per-feed agency each vehicle was attributed to at ingestion. Vehicles
	// without an agency have no entry.
	feedVehicleAgency map[string]map[vehicleKey]string // feedID -> vehicleKey -> agencyID
	// Per-feed time its vehicle data was produced: the vehicle feed's header
	// timestamp, else its fetch time.
	feedVehicleDataTime map[string]time.Time
	// Per-feed vehicles kept after dropping out of the feed's latest update
	feedRetainedVehicles map[string]map[vehicleKey]struct{} // feedID -> retained vehicle keys

	// Per-feed last successfully applied vehicle feed timestamp
	feedVehicleTimestamp map[string]uint64 // feedID -> timestamp
	// Per-feed last successfully applied trip updates feed timestamp
	feedTripTimestamp map[string]uint64 // feedID -> timestamp
	// Exported metrics client dependency
	Metrics *metrics.Metrics

	// May be nil when running without direction computation (e.g. in tests).
	DirectionCalculator *AdvancedDirectionCalculator

	// Tracks the last successful update time per feed
	feedLastUpdate map[string]time.Time

	// Tracks the last successful trip-updates fetch per feed, so a failing
	// trip-updates sub-feed ages out on its own clock even while sibling
	// sub-feeds keep resetting the feed-wide staleness timer.
	feedTripLastSuccess map[string]time.Time

	// Tracks the last stored vehicle-positions payload per feed, so vehicles
	// age out on their own clock while sibling sub-feeds keep succeeding.
	feedVehicleLastSuccess map[string]time.Time

	// Locks the translationsCache when it's being updated
	translationsMutex sync.Mutex

	translationsCache atomic.Pointer[TranslationCache]
}

// clearFeedData removes stale data for a specific feed when the staleness threshold is crossed
func (manager *Manager) clearFeedData(feedID string) {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	manager.feedTrips[feedID] = nil
	delete(manager.feedUnattributedTrips, feedID)
	delete(manager.feedTripAgency, feedID)
	delete(manager.feedTripDataTime, feedID)
	delete(manager.feedTripUpdateSeen, feedID)
	manager.feedVehicles[feedID] = nil
	manager.feedAlerts[feedID] = nil
	delete(manager.feedAlertCreatedAt, feedID)

	// Keep the last applied vehicle timestamp. Dropping it lets the next poll
	// of the same frozen payload look new and reset the circuit breaker.
	delete(manager.feedVehicleLastSeen, feedID)
	delete(manager.feedVehicleAgency, feedID)
	delete(manager.feedVehicleDataTime, feedID)
	delete(manager.feedRetainedVehicles, feedID)

	delete(manager.feedLastUpdate, feedID)

	manager.rebuildMergedRealtimeLocked()
}

// clearStaleTripUpdates clears a feed's stored trip updates when its
// trip-updates sub-feed has kept failing for longer than staleFeedThreshold
// while a sibling sub-feed keeps succeeding. A partial success resets the
// feed-wide staleness timer, so without this the last good trip updates would
// be served (and, since #1737, republished) forever. Returns true when trip
// data was cleared.
func (manager *Manager) clearStaleTripUpdates(feedID string) bool {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	last, ok := manager.feedTripLastSuccess[feedID]
	if !ok || time.Since(last) <= staleFeedThreshold || (len(manager.feedTrips[feedID]) == 0 && len(manager.feedUnattributedTrips[feedID]) == 0) {
		return false
	}

	manager.feedTrips[feedID] = nil
	delete(manager.feedUnattributedTrips, feedID)
	delete(manager.feedTripAgency, feedID)
	delete(manager.feedTripDataTime, feedID)
	delete(manager.feedTripUpdateSeen, feedID)
	manager.rebuildMergedRealtimeLocked()
	return true
}

// clearStaleVehicles clears a feed's stored vehicles when no vehicle-positions
// payload has been stored for longer than staleFeedThreshold while a sibling
// sub-feed keeps succeeding. A partial success resets the feed-wide staleness
// timer, so without this the last vehicle snapshot would be served as live
// forever. Returns true when vehicle data was cleared.
func (manager *Manager) clearStaleVehicles(feedID string) bool {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	last, ok := manager.feedVehicleLastSuccess[feedID]
	if !ok || time.Since(last) <= staleFeedThreshold || len(manager.feedVehicles[feedID]) == 0 {
		return false
	}

	// Same vehicle state as clearFeedData. The last applied vehicle timestamp
	// is kept for the same reason.
	manager.feedVehicles[feedID] = nil
	delete(manager.feedVehicleLastSeen, feedID)
	delete(manager.feedVehicleAgency, feedID)
	delete(manager.feedVehicleDataTime, feedID)
	delete(manager.feedRetainedVehicles, feedID)
	manager.rebuildMergedRealtimeLocked()
	return true
}

// IsReady returns true if the GTFS data is fully initialized and indexed.
func (manager *Manager) IsReady() bool {
	return manager.isReady.Load()
}

// MarkReady sets the manager status to ready.
func (manager *Manager) MarkReady() {
	manager.isReady.Store(true)
}

// InitGTFSManager initializes the Manager with the GTFS data from the given source
// The source can be either a URL or a local file path
func InitGTFSManager(ctx context.Context, config Config) (*Manager, error) {
	logger := slog.Default().With(slog.String("component", "gtfs_manager"))
	if config.StaticRefreshInterval < 0 {
		return nil, fmt.Errorf("gtfs-static-refresh-interval must be positive")
	}
	if config.StaticRefreshInterval == 0 {
		config.StaticRefreshInterval = appconf.DefaultStaticRefreshInterval
	}

	// Use configurable backoffs or default to production values
	backoffs := config.StartupRetries
	if len(backoffs) == 0 {
		backoffs = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
	}
	maxAttempts := len(backoffs) + 1

	// Skip retries for local files - they will fail identically every time
	if config.isLocalFile() {
		maxAttempts = 1
	}

	gtfsDB, err := openGtfsDB(config)
	if err != nil {
		return nil, fmt.Errorf("failed to open GTFS database: %w", err)
	}

	if config.Clock == nil {
		config.Clock = clock.RealClock{}
	}

	manager := &Manager{
		GtfsDB:               gtfsDB,
		config:               config,
		shutdownChan:         make(chan struct{}),
		feedTrips:            make(map[string][]gtfs.Trip),
		feedVehicles:         make(map[string][]gtfs.Vehicle),
		feedAlerts:           make(map[string][]gtfs.Alert),
		feedAlertCreatedAt:   make(map[string]map[string]time.Time),
		feedLastUpdate:       make(map[string]time.Time),
		feedAgencyFilter:     config.feedAgencyFilters(),
		feedVehicleLastSeen:  make(map[string]map[vehicleKey]time.Time),
		feedVehicleAgency:    make(map[string]map[vehicleKey]string),
		feedVehicleDataTime:  make(map[string]time.Time),
		feedRetainedVehicles: make(map[string]map[vehicleKey]struct{}),
		feedVehicleTimestamp: make(map[string]uint64),
		feedTripTimestamp:    make(map[string]uint64),
		feedTripAgency:       make(map[string]map[string]string),
		feedTripDataTime:     make(map[string]time.Time),
		Metrics:              config.Metrics,
	}
	manager.translationsCache.Store(newTranslationCache())

	var servingStoredSchedule bool
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, reloadErr := manager.ReloadStatic(ctx)
		if reloadErr == nil {
			if attempt > 1 {
				logger.Info("GTFS data loaded after retry", slog.Int("attempts", attempt))
			}
			break
		}
		// A refused replacement is refused for its content, so retrying it only delays
		// startup. When the database already holds a schedule, serve that one: a bad
		// feed must not take the API down.
		if errors.Is(reloadErr, gtfsdb.ErrRefreshRefused) && manager.hasStoredFeed(ctx, logger) {
			logging.LogError(logger, "refused the configured GTFS feed", reloadErr,
				slog.String("source", appconf.RedactURL(config.GtfsURL)),
			)
			servingStoredSchedule = true
			break
		}
		if attempt < maxAttempts {
			delay := backoffs[attempt-1]
			logging.LogError(logger, "Failed to load GTFS data, retrying", reloadErr,
				slog.Int("attempt", attempt),
				slog.Int("max_attempts", maxAttempts),
				slog.Float64("retry_delay_ms", float64(delay)/float64(time.Millisecond)),
			)
			select {
			case <-ctx.Done():
				_ = gtfsDB.Close()
				return nil, ctx.Err()
			case <-time.After(delay):
			}
			continue
		}

		if manager.startFromStoredFeed(ctx, logger, reloadErr) {
			break
		}

		err = gtfsDB.Close()
		if err != nil {
			logging.LogError(logger, "closing DB failed", err)
		}
		return nil, fmt.Errorf("failed to load GTFS data after %d attempts: %w", maxAttempts, reloadErr)
	}

	if servingStoredSchedule {
		if publishErr := manager.publishStoredSchedule(ctx, logger); publishErr != nil {
			logging.LogError(logger, "cannot serve the stored schedule", publishErr,
				slog.String("db_path", config.GTFSDataPath),
			)
			if closeErr := gtfsDB.Close(); closeErr != nil {
				logging.LogError(logger, "closing DB failed", closeErr)
			}
			return nil, fmt.Errorf("serving the stored schedule after refusing the configured feed: %w", publishErr)
		}
		logger.Warn("serving the stored schedule from the database",
			slog.String("db_path", config.GTFSDataPath),
			slog.String("source", appconf.RedactURL(config.GtfsURL)),
		)
		manager.logFeedExpiry(ctx, logger)
	}

	manager.PrintStatistics(ctx)

	// Startup validation and logging for agency filtering
	validAgencies, err := manager.GtfsDB.Queries.ListAgencyIds(ctx)
	if err != nil {
		_ = gtfsDB.Close()
		return nil, err
	}

	enabledFeeds := config.enabledFeeds()
	for _, feedCfg := range enabledFeeds {
		if len(feedCfg.AgencyIDs) > 0 {
			logger.Info("realtime feed agency filtering active",
				slog.String("feed", feedCfg.ID),
				slog.Any("agency_ids", feedCfg.AgencyIDs),
			)

			for _, configuredAgencyID := range feedCfg.AgencyIDs {
				found := slices.Index(validAgencies, configuredAgencyID) != -1
				if !found {
					logger.Warn("configured agency-id not found in static GTFS data",
						slog.String("feed", feedCfg.ID),
						slog.String("invalid_agency_id", configuredAgencyID),
						slog.Any("valid_agency_ids", validAgencies),
					)
				}
			}
		}
	}
	// STARTUP SEQUENCING:
	// If realtime is enabled, perform the first fetch synchronously for each feed
	// to "warm" the cache before marking the manager as ready.
	for _, feedCfg := range enabledFeeds {
		initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		success := manager.updateFeedRealtime(initCtx, feedCfg)
		if !success {
			logger.Warn("initial realtime fetch failed; feed starting in degraded state",
				slog.String("feed", feedCfg.ID))
		}
		cancel()
	}

	// Everything is now warm and ready for traffic
	manager.MarkReady()

	workerCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	manager.shutdownCancel = cancel

	if !config.isLocalFile() {
		manager.wg.Add(1)
		go manager.updateStaticGTFS(workerCtx)
	}

	// Start one poller goroutine per enabled feed
	for _, feedCfg := range enabledFeeds {
		manager.wg.Add(1)
		go manager.pollFeed(workerCtx, feedCfg)
	}

	return manager, nil
}

// SetGtfsURL updates the GTFS URL in the configuration.
// It uses a mutex to ensure thread safety.
func (manager *Manager) SetGtfsURL(url string) {
	manager.staticUpdateMutex.Lock()
	defer manager.staticUpdateMutex.Unlock()
	manager.config.GtfsURL = url
}

// Shutdown stops the background workers and closes the database once they
// have exited. It waits only until ctx is done, because a real-time feed
// fetch that never returns would otherwise block the caller forever. On
// timeout it returns the context error and leaves the database open for the
// workers still running; it closes when they finish.
func (manager *Manager) Shutdown(ctx context.Context) error {
	manager.shutdownOnce.Do(func() {
		close(manager.shutdownChan)
		if manager.shutdownCancel != nil {
			manager.shutdownCancel()
		}
		logger := slog.Default().With(slog.String("component", "gtfs_manager"))

		closed := make(chan error, 1)
		go func() {
			manager.wg.Wait()
			if manager.GtfsDB == nil {
				closed <- nil
				return
			}
			closeErr := manager.GtfsDB.Close()
			if closeErr != nil {
				logging.LogError(logger, "failed to close GTFS database", closeErr)
			}
			closed <- closeErr
		}()

		select {
		case manager.shutdownErr = <-closed:
		case <-ctx.Done():
			manager.shutdownErr = fmt.Errorf("waiting for background workers: %w", ctx.Err())
			logging.LogError(logger, "shutdown timed out, the database closes once the workers exit", manager.shutdownErr)
		}
	})
	return manager.shutdownErr
}

type TranslationIDKey struct {
	TableName string
	RecordID  string
	SubID     string
	Language  string
}

type TranslationValKey struct {
	TableName  string
	FieldValue string
	Language   string
}

// TranslationCache holds separate caches for translations with
// RecordID/SubID and FieldValue since they are mutually exclusive
// to make searching easier. And Languages holds all the
// available languages in the current cache.
type TranslationCache struct {
	IDCache    map[TranslationIDKey]map[string]string
	ValueCache map[TranslationValKey]map[string]string
	Languages  map[string]struct{}
}

func newTranslationCache() *TranslationCache {
	return &TranslationCache{
		IDCache:    make(map[TranslationIDKey]map[string]string),
		ValueCache: make(map[TranslationValKey]map[string]string),
		Languages:  make(map[string]struct{}),
	}
}

// GetTranslations returns a TranslationCache that should never
// be mutated. It's a read only cache
func (manager *Manager) GetTranslations() *TranslationCache {
	return manager.translationsCache.Load()
}

func (manager *Manager) clearTranslations() {
	manager.translationsMutex.Lock()
	defer manager.translationsMutex.Unlock()
	manager.translationsCache.Store(newTranslationCache())
}

func (manager *Manager) setTranslations(translations []gtfsdb.Translation, agencyLangs []string) {
	manager.translationsMutex.Lock()
	defer manager.translationsMutex.Unlock()

	newCache := newTranslationCache()

	for _, agencyLang := range agencyLangs {
		newCache.Languages[utils.NormalizeLang(agencyLang)] = struct{}{}
	}

	for _, trans := range translations {
		if trans.Translation == "" {
			continue
		}
		normalizedLang := utils.NormalizeLang(trans.Language)
		if trans.FieldValue.Valid {
			key := TranslationValKey{
				TableName:  trans.TableName,
				FieldValue: nulls.StringOrEmpty(trans.FieldValue),
				Language:   normalizedLang,
			}
			if newCache.ValueCache[key] == nil {
				newCache.ValueCache[key] = make(map[string]string)
			}
			newCache.ValueCache[key][trans.FieldName] = trans.Translation
		} else if trans.RecordID.Valid {
			key := TranslationIDKey{
				TableName: trans.TableName,
				RecordID:  nulls.StringOrEmpty(trans.RecordID),
				SubID:     nulls.StringOrEmpty(trans.RecordSubID),
				Language:  normalizedLang,
			}
			if newCache.IDCache[key] == nil {
				newCache.IDCache[key] = make(map[string]string)
			}
			newCache.IDCache[key][trans.FieldName] = trans.Translation
		}
		newCache.Languages[normalizedLang] = struct{}{}
	}
	manager.translationsCache.Store(newCache)
}

// GetAgencies returns all agencies from the database.
func (manager *Manager) GetAgencies(ctx context.Context) ([]gtfsdb.Agency, error) {
	return manager.GtfsDB.Queries.ListAgencies(ctx)
}

// GetTrips returns up to limit trips from the database.
func (manager *Manager) GetTrips(ctx context.Context, limit int64) ([]gtfsdb.Trip, error) {
	return manager.GtfsDB.Queries.ListTripsWithLimit(ctx, limit)
}

func (manager *Manager) GetStops(ctx context.Context) ([]gtfsdb.Stop, error) {
	return manager.GtfsDB.Queries.ListStops(ctx)
}

// IMPORTANT: Caller must hold manager.RLock() before calling this method.
func (manager *Manager) FindAgency(ctx context.Context, id string) (*gtfsdb.Agency, error) {
	agency, err := manager.GtfsDB.Queries.GetAgency(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return &agency, nil
}

func (manager *Manager) GetRoutes(ctx context.Context) ([]gtfsdb.Route, error) {
	return manager.GtfsDB.Queries.ListRoutes(ctx)
}

// RoutesForAgencyID retrieves all routes associated with the specified agency ID from the GTFS data.
func (manager *Manager) RoutesForAgencyID(ctx context.Context, agencyID string) ([]gtfsdb.GetRoutesForAgencyRow, error) {
	return manager.GtfsDB.Queries.GetRoutesForAgency(ctx, agencyID)
}

// GetStopsForLocation retrieves stops near a given location using the spatial index.
// It supports filtering by route types and querying for specific stop codes.
// IMPORTANT: Caller must hold manager.RLock() before calling this method.
//
// GetStopsForLocation is used by the stops-for-location endpoint.
// BOUNDS mode (no routeTypes): shuffles stops then truncates before route-type filtering.
// ORDERED_BY_CLOSEST mode (routeTypes present): sorts by distance and filters by route type.
// The caller caps results after dropping stops without service on the queried date;
// limitExceeded is therefore only meaningful for BOUNDS mode.
func (manager *Manager) GetStopsForLocation(
	ctx context.Context,
	loc *LocationParams,
	stopCodeQuery string,
	maxCount int,
	routeTypes []int,
) ([]gtfsdb.Stop, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	if stopCodeQuery != "" {
		return manager.stopsMatchingCode(ctx, loc, stopCodeQuery, maxCount)
	}

	bounds := BoundsFromParams(loc)

	stops, err := manager.GetActiveStopsWithinBounds(ctx, bounds)
	if err != nil {
		return nil, false, fmt.Errorf("query stops within bounds: %w", err)
	}

	var limitExceeded bool
	if len(routeTypes) == 0 {
		// BOUNDS mode: shuffle then truncate before route filtering.
		limitExceeded = len(stops) > maxCount
		if limitExceeded {
			rand.Shuffle(len(stops), func(i, j int) { stops[i], stops[j] = stops[j], stops[i] })
			stops = stops[:maxCount]
		}
	} else {
		// ORDERED_BY_CLOSEST mode: sort by distance and filter by route type.
		// The caller caps after filtering inactive stops, so limitExceeded remains false.
		slices.SortFunc(stops, func(a, b gtfsdb.Stop) int {
			aDist := utils.Distance(loc.Lat, loc.Lon, a.Lat, a.Lon)
			bDist := utils.Distance(loc.Lat, loc.Lon, b.Lat, b.Lon)
			return cmp.Compare(aDist, bDist)
		})

		stopIDs := make([]string, 0, len(stops))
		for _, stop := range stops {
			stopIDs = append(stopIDs, stop.ID)
		}

		routesForStops, err := manager.GtfsDB.Queries.GetRoutesForStops(ctx, stopIDs)
		if err != nil {
			return nil, false, fmt.Errorf("query route types for stops: %w", err)
		}
		stopRouteTypes := make(map[string][]int)
		for _, r := range routesForStops {
			stopRouteTypes[r.StopID] = append(stopRouteTypes[r.StopID], int(r.Type))
		}
		filteredStops := make([]gtfsdb.Stop, 0, len(stops))
		for _, stop := range stops {
			for _, rt := range stopRouteTypes[stop.ID] {
				if slices.Contains(routeTypes, rt) {
					filteredStops = append(filteredStops, stop)
					break
				}
			}
		}
		stops = filteredStops

		// Capped downstream, after stops with no service that date are dropped.
	}

	return stops, limitExceeded, nil
}

// stopsMatchingCode resolves a stop-code query. Candidates are drawn from the whole
// feed rather than the search bounds so that the closest match can still be returned
// when none of them fall inside those bounds.
func (manager *Manager) stopsMatchingCode(
	ctx context.Context,
	loc *LocationParams,
	stopCode string,
	maxCount int,
) ([]gtfsdb.Stop, bool, error) {
	candidates, err := manager.GtfsDB.Queries.GetStopsByCode(ctx, nulls.String(stopCode))
	if err != nil {
		return nil, false, fmt.Errorf("query stops by code: %w", err)
	}
	if len(candidates) == 0 {
		return nil, false, nil
	}

	bounds := BoundsFromParams(CodeQueryLocation(loc))
	within := make([]gtfsdb.Stop, 0, len(candidates))
	for _, stop := range candidates {
		if utils.BoundsContain(bounds, stop.Lat, stop.Lon) {
			within = append(within, stop)
		}
	}

	if len(within) == 0 {
		return []gtfsdb.Stop{closestStop(candidates, loc)}, false, nil
	}

	if len(within) > maxCount {
		slices.SortFunc(within, func(a, b gtfsdb.Stop) int {
			return cmp.Compare(
				utils.Distance(loc.Lat, loc.Lon, a.Lat, a.Lon),
				utils.Distance(loc.Lat, loc.Lon, b.Lat, b.Lon),
			)
		})
		return within[:maxCount], true, nil
	}
	return within, false, nil
}

// CodeQueryLocation applies the wider default radius used by stop-code queries,
// leaving an explicit radius or span untouched.
func CodeQueryLocation(loc *LocationParams) *LocationParams {
	hasExplicitArea := loc.Radius > 0 || (loc.LatSpan > 0 && loc.LonSpan > 0)
	if hasExplicitArea {
		return loc
	}

	widened := *loc
	widened.Radius = models.QuerySearchRadiusInMeters
	return &widened
}

func closestStop(stops []gtfsdb.Stop, loc *LocationParams) gtfsdb.Stop {
	closest := stops[0]
	shortest := utils.Distance(loc.Lat, loc.Lon, closest.Lat, closest.Lon)
	for _, stop := range stops[1:] {
		if distance := utils.Distance(loc.Lat, loc.Lon, stop.Lat, stop.Lon); distance < shortest {
			closest, shortest = stop, distance
		}
	}
	return closest
}

// GetStopsInBounds returns stops within the given bounds up to maxCount, without shuffling
// or route-type filtering. Used internally by the arrivals and trips-for-location handlers.
func (manager *Manager) GetStopsInBounds(
	ctx context.Context,
	loc *LocationParams,
	maxCount int,
	clamp ...bool,
) ([]gtfsdb.Stop, error) {
	bounds := BoundsFromParams(loc, clamp...)
	stops, err := manager.GetActiveStopsWithinBounds(ctx, bounds)
	if err != nil {
		return nil, fmt.Errorf("could not query stops within bounds: %w", err)
	}
	if maxCount > 0 && len(stops) > maxCount {
		stops = stops[:maxCount]
	}
	return stops, nil
}

// GetStopIDsWithinBounds returns stop IDs within bounds, optimized for callers that only need IDs.
func (manager *Manager) GetStopIDsWithinBounds(
	ctx context.Context,
	loc *LocationParams,
	maxCount int,
) ([]string, error) {
	bounds := BoundsFromParams(loc)
	ids, err := manager.GtfsDB.Queries.GetStopIDsWithinBounds(ctx, gtfsdb.GetStopIDsWithinBoundsParams{
		MinLat: bounds.MinLat,
		MaxLat: bounds.MaxLat,
		MinLon: bounds.MinLon,
		MaxLon: bounds.MaxLon,
	})
	if err != nil {
		return nil, fmt.Errorf("could not query stop IDs within bounds: %w", err)
	}
	if maxCount > 0 && len(ids) > maxCount {
		ids = ids[:maxCount]
	}
	return ids, nil
}

// GetActiveStopsWithinBounds retrieves all active stops within the given geographic bounds
// from the database's stops_rtree spatial index.
func (manager *Manager) GetActiveStopsWithinBounds(ctx context.Context, bounds utils.CoordinateBounds) ([]gtfsdb.Stop, error) {
	if bounds.MinLat > bounds.MaxLat {
		return nil, fmt.Errorf("query min lat %f exceeds max lat %f", bounds.MinLat, bounds.MaxLat)
	}
	if bounds.MinLon > bounds.MaxLon {
		return nil, fmt.Errorf("query min lon %f exceeds max lon %f", bounds.MinLon, bounds.MaxLon)
	}
	return manager.GtfsDB.Queries.GetActiveStopsWithinBounds(ctx, gtfsdb.GetActiveStopsWithinBoundsParams{
		MinLat: bounds.MinLat,
		MaxLat: bounds.MaxLat,
		MinLon: bounds.MinLon,
		MaxLon: bounds.MaxLon,
	})
}

// GetRoutesForLocation retrieves routes serving stops near a given location using the spatial index.
// When query is non-empty, it is matched against a text index of route short and long names
// (at most maxCount+1 candidates by relevance), and only candidates with a stop in bounds are kept.
func (manager *Manager) GetRoutesForLocation(
	ctx context.Context,
	loc *LocationParams,
	query string,
	maxCount int,
) ([]gtfsdb.Route, bool, error) {
	var candidateRouteIDs []string
	if query != "" {
		// Spec: at most maxCount+1 text-index candidates are considered, then filtered by location.
		candidates, err := manager.SearchRoutes(ctx, query, maxCount+1)
		if err != nil {
			return nil, false, err
		}
		// An empty candidate set must short-circuit here: an empty RouteIDs slice means
		// "no filter" in queryRoutesInBounds, which would wrongly return every in-bounds route.
		if len(candidates) == 0 {
			return []gtfsdb.Route{}, false, nil
		}
		candidateRouteIDs = make([]string, len(candidates))
		for i, candidate := range candidates {
			candidateRouteIDs[i] = candidate.ID
		}
	}

	bounds := BoundsFromParams(loc)
	routes, limitExceeded, err := manager.queryRoutesInBounds(ctx, bounds, loc.Lat, loc.Lon, maxCount, candidateRouteIDs)
	if err != nil {
		return nil, false, fmt.Errorf("could not query routes within bounds: %w", err)
	}

	return routes, limitExceeded, nil
}

// maxRoutesFetchedForShuffle bounds how many in-bounds route matches are pulled
// into memory before shuffling. BoundsFromParams is called without clamping for
// this query, so a caller-supplied radius/span can be arbitrarily large; this
// ceiling is a defensive backstop against that, not a functional limit — real
// GTFS feeds have nowhere near this many routes, so it never affects the
// uniform-random selection required by the spec.
const maxRoutesFetchedForShuffle = 5000

// queryRoutesInBounds retrieves all routes serving stops within the given geographic bounds
// from the database's stops_rtree spatial index. When routeIDs is non-empty, results are
// further restricted to those route IDs. When the match count exceeds maxCount, the full set
// is randomly shuffled before truncation (per spec), so the SQL's ORDER BY min_distance does
// not determine which routes survive truncation.
// Despite the query's name, this doesn't actually check "Active" stops beyond
// checking that the stop has at least one stop_time. The corresponding GetStopsForLocation
// checks active service dates as well.
func (manager *Manager) queryRoutesInBounds(ctx context.Context, bounds utils.CoordinateBounds,
	lat, lon float64,
	maxCount int,
	routeIDs []string,
) ([]gtfsdb.Route, bool, error) {
	if bounds.MinLat > bounds.MaxLat {
		return nil, false, fmt.Errorf("query min lat %f exceeds max lat %f", bounds.MinLat, bounds.MaxLat)
	}
	if bounds.MinLon > bounds.MaxLon {
		return nil, false, fmt.Errorf("query min lon %f exceeds max lon %f", bounds.MinLon, bounds.MaxLon)
	}
	routes, err := manager.GtfsDB.Queries.GetActiveRoutesWithinBounds(ctx, gtfsdb.GetActiveRoutesWithinBoundsParams{
		MinLat:   bounds.MinLat,
		MaxLat:   bounds.MaxLat,
		MinLon:   bounds.MinLon,
		MaxLon:   bounds.MaxLon,
		Lat:      lat,
		Lon:      lon,
		MaxCount: maxRoutesFetchedForShuffle,
		RouteIDs: routeIDs,
	})
	if err != nil {
		return nil, false, err
	}

	if len(routes) > maxCount {
		rand.Shuffle(len(routes), func(i, j int) { routes[i], routes[j] = routes[j], routes[i] })
		return routes[:maxCount], true, nil
	}

	return routes, false, nil
}

// VehiclesForAgencyID returns all real-time vehicles serving routes that belong
// to the given agency. It manages its own locking internally; callers must NOT
// hold any Manager locks.
func (manager *Manager) VehiclesForAgencyID(ctx context.Context, agencyID string) ([]gtfs.Vehicle, error) {
	routes, err := manager.RoutesForAgencyID(ctx, agencyID)
	if err != nil {
		return nil, err
	}

	routeIDs := make(map[string]bool, len(routes))
	for _, route := range routes {
		routeIDs[route.ID] = true
	}

	// Read vehicles for those routes from the current realtime snapshot.
	merged := manager.mergedRealtime()

	var vehicles []gtfs.Vehicle
	for routeID := range routeIDs {
		vehicles = append(vehicles, merged.vehiclesByRoute[routeID]...)
	}

	return vehicles, nil
}

// GetDuplicatedVehiclesForRoute returns real-time vehicles serving DUPLICATED trips
// (GTFS-RT schedule_relationship=DUPLICATED) for the given route ID.
// DUPLICATED trips are extra runs of a scheduled trip, each assigned to a different
// vehicle. They only exist in real-time data and have no static DB entry.
func (manager *Manager) GetDuplicatedVehiclesForRoute(routeID string) []gtfs.Vehicle {
	src := manager.mergedRealtime().duplicatedVehicleByRoute[routeID]

	out := make([]gtfs.Vehicle, len(src))
	copy(out, src)
	return out
}

// GetVehicleForTrip retrieves a vehicle for a specific trip ID or finds the first vehicle that is part of the block
// for that trip. Note we depend on getting the vehicle that may not match the trip ID exactly,
// but is part of the same block.
//
// It returns (nil, nil) when no vehicle serves the trip or its block, including
// for an unknown trip, and an error only when the block lookup itself fails.
func (manager *Manager) GetVehicleForTrip(ctx context.Context, tripID string) (*gtfs.Vehicle, error) {
	merged := manager.mergedRealtime()
	if index, exists := merged.vehicleLookupByTrip[tripID]; exists {
		vehicle := merged.vehicles[index]
		return &vehicle, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	requestedTrip, err := manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get trip %q for vehicle lookup: %w", tripID, err)
	}

	effectiveBlockID := gtfsdb.EffectiveBlockID(requestedTrip)

	blockTrips, err := manager.GtfsDB.Queries.Memo(ctx).GetTripsByBlockID(ctx, effectiveBlockID)
	if err != nil {
		return nil, fmt.Errorf("get trips for block %q for vehicle lookup: %w", effectiveBlockID.String, err)
	}

	blockTripIDs := make(map[string]bool, len(blockTrips))
	for _, trip := range blockTrips {
		blockTripIDs[trip.ID] = true
	}

	// Iterate over all vehicles to find any vehicle serving a trip in this block.
	// We use iteration rather than vehicleLookupByTrip because we need to
	// match against any trip in the block, not a specific trip ID.
	for _, v := range manager.mergedRealtime().vehicles {
		if v.Trip != nil && v.Trip.ID.ID != "" && blockTripIDs[v.Trip.ID.ID] {
			vehicle := v
			return &vehicle, nil
		}
	}
	return nil, nil
}

// GetVehicleByID returns the vehicle matching the exact agency and vehicle ID.
// It does not fall back to unattributed vehicles or another agency.
// The returned struct is a shallow copy. Its Trip, ID and Timestamp pointers
// still reference the shared snapshot, so callers must not mutate them.
func (manager *Manager) GetVehicleByID(agencyID, vehicleID string) (*gtfs.Vehicle, error) {
	merged := manager.mergedRealtime()
	key := agencyVehicleKey{agencyID: agencyID, vehicleID: vehicleID}
	if idx, ok := merged.vehicleLookupByVehicle[key]; ok {
		vehicle := merged.vehicles[idx]
		return &vehicle, nil
	}
	if agencyID != "" {
		return nil, fmt.Errorf("vehicle with ID %s not found for agency %s", vehicleID, agencyID)
	}
	return nil, fmt.Errorf("vehicle with ID %s not found", vehicleID)
}

func (manager *Manager) GetTripUpdatesForTrip(tripID string) []gtfs.Trip {
	merged := manager.mergedRealtime()

	var updates []gtfs.Trip
	if index, exists := merged.tripLookup[tripID]; exists {
		updates = append(updates, merged.trips[index])
	}
	return updates
}

func (manager *Manager) GetVehicleLastUpdateTime(vehicle *gtfs.Vehicle) time.Time {
	if vehicle == nil || vehicle.Timestamp == nil {
		return time.Time{}
	}
	return *vehicle.Timestamp
}

func (manager *Manager) GetTripUpdateByID(tripID string) (*gtfs.Trip, error) {
	merged := manager.mergedRealtime()
	if index, exists := merged.tripLookup[tripID]; exists {
		trip := merged.trips[index]
		return &trip, nil
	}
	return nil, fmt.Errorf("trip with ID %s not found", tripID)
}

func (manager *Manager) GetAllTripUpdates() []gtfs.Trip {
	return manager.mergedRealtime().trips
}

// IMPORTANT: Caller must hold manager.RLock() before calling this method.
func (manager *Manager) PrintStatistics(ctx context.Context) {
	if manager.GtfsDB == nil || manager.GtfsDB.Queries == nil {
		return
	}

	logger := slog.Default().With(slog.String("component", "gtfs_manager"))

	countOrZero := func(n int64, err error) int64 {
		if err != nil {
			return 0
		}
		return n
	}

	logging.LogOperation(logger, "gtfs_statistics",
		slog.String("source", appconf.RedactURL(manager.config.GtfsURL)),
		slog.Time("last_updated", manager.GetStaticLastUpdated(ctx)),
		slog.Int64("stops", countOrZero(manager.GtfsDB.Queries.CountStops(ctx))),
		slog.Int64("routes", countOrZero(manager.GtfsDB.Queries.CountRoutes(ctx))),
		slog.Int64("trips", countOrZero(manager.GtfsDB.Queries.CountTrips(ctx))),
		slog.Int64("agencies", countOrZero(manager.GtfsDB.Queries.CountAgencies(ctx))))
}

// IMPORTANT: Caller must hold manager.RLock() before calling this method.
func (manager *Manager) IsServiceActiveOnDate(ctx context.Context, serviceID string, date time.Time) (int64, error) {
	serviceDate := date.Format("20060102")

	exceptions, err := manager.GtfsDB.Queries.GetCalendarDateExceptionsForServiceID(ctx, serviceID)
	if err != nil {
		return 0, fmt.Errorf("error fetching exceptions: %w", err)
	}
	for _, e := range exceptions {
		if e.Date == serviceDate {
			if e.ExceptionType == 1 {
				return 1, nil
			}
			return 0, nil
		}
	}

	calendar, err := manager.GtfsDB.Queries.GetCalendarByServiceID(ctx, serviceID)
	if err != nil {
		return 0, fmt.Errorf("error fetching calendar for service %s: %w", serviceID, err)
	}

	if serviceDate < calendar.StartDate || serviceDate > calendar.EndDate {
		return 0, nil
	}

	switch date.Weekday() {
	case time.Sunday:
		return calendar.Sunday, nil
	case time.Monday:
		return calendar.Monday, nil
	case time.Tuesday:
		return calendar.Tuesday, nil
	case time.Wednesday:
		return calendar.Wednesday, nil
	case time.Thursday:
		return calendar.Thursday, nil
	case time.Friday:
		return calendar.Friday, nil
	case time.Saturday:
		return calendar.Saturday, nil
	default:
		return 0, nil
	}
}

// GetSystemETag builds the system ETag from the feed hash in the database and
// the build commit, so an upgrade that changes a response also changes its ETag.
// A build with no known commit uses only the feed hash.
// It returns a weak entity tag as required by RFC 9110 section 8.8.3,
// because compression middleware serves the same validator for identity
// and compressed representations.
func (manager *Manager) GetSystemETag(ctx context.Context) string {
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	if err != nil || metadata.FileHash == "" {
		return ""
	}

	if commit := buildinfo.CommitHash; commit != "" && commit != "unknown" {
		return `W/"` + metadata.FileHash + "-" + commit + `"`
	}
	return `W/"` + metadata.FileHash + `"`
}

// FeedExpiresAt reads the feed expiry time from the database.
func (manager *Manager) FeedExpiresAt(ctx context.Context) time.Time {
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	if err != nil || !metadata.FeedExpiresAt.Valid {
		return time.Time{}
	}
	return time.Unix(metadata.FeedExpiresAt.Int64, 0).UTC()
}

// SetFeedExpiresAtForTest sets the feed expiry time in the database for testing purposes.
func (manager *Manager) SetFeedExpiresAtForTest(ctx context.Context, t time.Time) {
	var v sql.NullInt64
	if !t.IsZero() {
		v = sql.NullInt64{Int64: t.Unix(), Valid: true}
	}
	_ = manager.GtfsDB.Queries.UpdateFeedExpiresAt(ctx, v)
}

// SetRealTimeTripsForTest manually sets realtime trips for testing purposes.
// It stores the trips under the synthetic feed ID "_test" so that a subsequent
// call to rebuildMergedRealtimeLocked (e.g. from a real feed update) does not
// silently discard the injected data.
func (manager *Manager) SetRealTimeTripsForTest(trips []gtfs.Trip) {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	manager.feedTrips["_test"] = trips
	manager.rebuildMergedRealtimeLocked()
}

// SetRealTimeVehiclesForTest injects real-time vehicles under the synthetic
// feed ID "_test" so real feed updates do not discard them. Optional retained IDs
// simulate vehicles kept after dropping out of that feed's latest update.
func (manager *Manager) SetRealTimeVehiclesForTest(vehicles []gtfs.Vehicle, retainedIDs ...string) {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	manager.feedVehicles["_test"] = vehicles
	retained := make(map[vehicleKey]struct{}, len(retainedIDs))
	for _, id := range retainedIDs {
		retained[vehicleKey{id: id}] = struct{}{}
	}
	manager.feedRetainedVehicles["_test"] = retained
	manager.rebuildMergedRealtimeLocked()
}

// GetStaticLastUpdated reads the timestamp when static GTFS data was last loaded from the database.
func (manager *Manager) GetStaticLastUpdated(ctx context.Context) time.Time {
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	if errors.Is(err, sql.ErrNoRows) || err != nil || metadata.ImportTime == 0 {
		return time.Time{}
	}
	return time.Unix(0, metadata.ImportTime).UTC()
}

// TripUpdateFirstSeen returns the feed time at which a trip's update first arrived
// with its current timestamp, and false when no feed has delivered one. It takes
// no lock, so request paths can call it per row.
func (manager *Manager) TripUpdateFirstSeen(tripID string) (time.Time, bool) {
	seenAt, ok := manager.mergedRealtime().tripUpdateSeenAt[tripID]
	return seenAt, ok
}

func (manager *Manager) recordFeedUpdateLocked(feedID string, updatedAt time.Time) {
	if manager.feedLastUpdate == nil {
		manager.feedLastUpdate = make(map[string]time.Time)
	}
	manager.feedLastUpdate[feedID] = updatedAt
}

// GetFeedUpdateTimes returns a copy of the last update times for all realtime feeds.
func (manager *Manager) GetFeedUpdateTimes() map[string]time.Time {
	manager.realTimeMutex.RLock()
	defer manager.realTimeMutex.RUnlock()

	// Return a copy to prevent concurrent map read/write outside the lock
	result := make(map[string]time.Time, len(manager.feedLastUpdate))
	for k, v := range manager.feedLastUpdate {
		result[k] = v
	}
	return result
}

// SetFeedUpdateTimeForTest safely records the time a feed was successfully updated.
func (manager *Manager) SetFeedUpdateTimeForTest(feedID string, t time.Time) {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	manager.recordFeedUpdateLocked(feedID, t)
}

// SetStaticLastUpdatedForTest writes the static data timestamp to the database for testing purposes.
func (manager *Manager) SetStaticLastUpdatedForTest(ctx context.Context, t time.Time) {
	_ = manager.GtfsDB.Queries.UpdateImportTime(ctx, t.UnixNano())
}

// AddAlertForTest is a helper method used ONLY for testing to inject mock alerts safely.
func (m *Manager) AddAlertForTest(alert gtfs.Alert) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()
	// Initialize the map if it doesn't exist
	if m.feedAlerts == nil {
		m.feedAlerts = make(map[string][]gtfs.Alert)
	}
	m.feedAlerts["_test"] = append(m.feedAlerts["_test"], alert)
	m.rebuildMergedRealtimeLocked()
}
