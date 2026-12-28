package gtfs

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"sync/atomic"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/utils"
)

// staticReadCache holds read-only query results derived from the imported
// static GTFS tables. A reload replaces the whole cache, so in-flight readers
// keep a consistent view and no per-entry invalidation is needed.
type staticReadCache struct {
	metadata     atomic.Pointer[importMetadataEntry]
	metadataLock chan struct{}
	agencies     atomic.Pointer[[]gtfsdb.Agency]
	activeDates  sync.Map // service date -> []string
	agencyByID   sync.Map // agency ID -> cachedResult[gtfsdb.Agency]
	stopByID     sync.Map // stop ID -> cachedResult[gtfsdb.Stop]
	routeByID    sync.Map // route ID -> cachedResult[gtfsdb.Route]
	tripByID     sync.Map // trip ID -> cachedResult[gtfsdb.Trip]

	stopsByID   sync.Map
	routesByID  sync.Map
	tripsByID   sync.Map
	agenciesFor sync.Map
	routesFor   sync.Map
	routeIDsFor sync.Map
	activeOn    sync.Map
	activeIn    sync.Map

	stopTimesByTrip  sync.Map
	stopTimesByTrips sync.Map
	shapeByTrip      sync.Map
	shapeByShape     sync.Map
	frequencies      sync.Map
	tripsByBlock     sync.Map
	blockStopTimes   sync.Map
	routesForStop    sync.Map
}

type importMetadataEntry struct {
	value gtfsdb.ImportMetadatum
}

type cachedResult[T any] struct {
	value T
	found bool
}

type activeRouteKey struct {
	date   string
	stopID string
}

type activeRouteIntervalKey struct {
	date        string
	stopID      string
	intervalEnd int64
}

type blockKey struct {
	valid bool
	value string
}

func newStaticReadCache() *staticReadCache {
	return &staticReadCache{metadataLock: make(chan struct{}, 1)}
}

func (manager *Manager) readCache() *staticReadCache {
	if cache := manager.staticReadCache.Load(); cache != nil {
		return cache
	}
	cache := newStaticReadCache()
	if manager.staticReadCache.CompareAndSwap(nil, cache) {
		return cache
	}
	return manager.staticReadCache.Load()
}

// invalidateStaticReadCaches replaces the current generation. Keep it called
// after every write to static tables or import metadata, including the
// test-only metadata setters and reloads that skip the import.
func (manager *Manager) invalidateStaticReadCaches() {
	manager.staticReadCache.Store(newStaticReadCache())
}

// InvalidateStaticReadCacheForTest replaces the static read cache generation.
// Tests that write static tables directly call it after their fixture setup,
// since only a reload invalidates the cache in production.
func (manager *Manager) InvalidateStaticReadCacheForTest() {
	manager.invalidateStaticReadCaches()
}

func (manager *Manager) importMetadata(ctx context.Context) (gtfsdb.ImportMetadatum, error) {
	if err := ctx.Err(); err != nil {
		return gtfsdb.ImportMetadatum{}, err
	}
	cache := manager.readCache()
	if entry := cache.metadata.Load(); entry != nil {
		return entry.value, nil
	}

	select {
	case cache.metadataLock <- struct{}{}:
		defer func() { <-cache.metadataLock }()
	case <-ctx.Done():
		return gtfsdb.ImportMetadatum{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return gtfsdb.ImportMetadatum{}, err
	}
	if entry := cache.metadata.Load(); entry != nil {
		return entry.value, nil
	}
	metadata, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
	if err != nil {
		return metadata, err
	}
	cache.metadata.Store(&importMetadataEntry{value: metadata})
	return metadata, nil
}

func (manager *Manager) GetActiveServiceIDsForDate(ctx context.Context, date string) ([]string, error) {
	return manager.getActiveServiceIDsForDate(ctx, manager.readCache(), date)
}

func (manager *Manager) getActiveServiceIDsForDate(ctx context.Context, cache *staticReadCache, date string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ids, ok := gtfsdb.LookupMemoActiveServiceIDsForGeneration(ctx, date, cache); ok {
		return ids, nil
	}
	if value, ok := cache.activeDates.Load(date); ok {
		ids := slices.Clip(value.([]string))
		gtfsdb.RememberActiveServiceIDsForGeneration(ctx, date, ids, cache)
		return slices.Clip(ids), nil
	}
	ids, err := manager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, date)
	if err != nil {
		return nil, err
	}
	ids = slices.Clip(ids)
	// An empty result is not cached: dates come from query parameters, and
	// caching them would let arbitrary dates grow the cache without bound.
	if len(ids) > 0 {
		cache.activeDates.Store(date, ids)
	}
	gtfsdb.RememberActiveServiceIDsForGeneration(ctx, date, ids, cache)
	return slices.Clip(ids), nil
}

func (manager *Manager) GetAgency(ctx context.Context, id string) (gtfsdb.Agency, error) {
	return cachedSingleton(ctx, &manager.readCache().agencyByID, id, manager.GtfsDB.Queries.GetAgency)
}

func (manager *Manager) GetStop(ctx context.Context, id string) (gtfsdb.Stop, error) {
	return cachedSingleton(ctx, &manager.readCache().stopByID, id, manager.GtfsDB.Queries.GetStop)
}

func (manager *Manager) GetRoute(ctx context.Context, id string) (gtfsdb.Route, error) {
	if err := ctx.Err(); err != nil {
		return gtfsdb.Route{}, err
	}
	if route, ok := gtfsdb.LookupMemoRoute(ctx, id); ok {
		return route, nil
	}
	route, err := cachedSingleton(ctx, &manager.readCache().routeByID, id, manager.GtfsDB.Queries.GetRoute)
	if err == nil {
		gtfsdb.RememberRoute(ctx, route)
	}
	return route, err
}

func (manager *Manager) GetTrip(ctx context.Context, id string) (gtfsdb.Trip, error) {
	if err := ctx.Err(); err != nil {
		return gtfsdb.Trip{}, err
	}
	if trip, ok := gtfsdb.LookupMemoTrip(ctx, id); ok {
		return trip, nil
	}
	trip, err := cachedSingleton(ctx, &manager.readCache().tripByID, id, manager.GtfsDB.Queries.GetTrip)
	if err == nil {
		gtfsdb.RememberTrip(ctx, trip)
	}
	return trip, err
}

func cachedSingleton[T any](
	ctx context.Context,
	cache *sync.Map,
	id string,
	query func(context.Context, string) (T, error),
) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	if value, ok := cache.Load(id); ok {
		return value.(T), nil
	}
	value, err := query(ctx, id)
	if err == nil {
		cache.Store(id, value)
	}
	return value, err
}

func uniqueSorted(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func missingCacheIDs(ids []string, cached func(string) bool) []string {
	missing := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if !cached(id) {
			missing = append(missing, id)
		}
	}
	return missing
}

func queryMissing[T any](
	ctx context.Context,
	cache *sync.Map,
	ids []string,
	query func(context.Context, []string) ([]T, error),
) ([]T, []string, error) {
	missing := missingCacheIDs(ids, func(id string) bool {
		_, ok := cache.Load(id)
		return ok
	})
	if len(missing) == 0 {
		return nil, nil, nil
	}
	rows, err := utils.QueryInBatches(ctx, missing, query)
	if err != nil {
		return nil, nil, err
	}
	return rows, missing, nil
}

func fillIDCache[T any](
	ctx context.Context,
	cache *sync.Map,
	ids []string,
	query func(context.Context, []string) ([]T, error),
	key func(T) string,
) error {
	rows, _, err := queryMissing(ctx, cache, ids, query)
	if err != nil {
		return err
	}
	for _, row := range rows {
		cache.Store(key(row), cachedResult[T]{value: row, found: true})
	}
	return nil
}

func fillGroupedCache[T any](
	ctx context.Context,
	cache *sync.Map,
	ids []string,
	query func(context.Context, []string) ([]T, error),
	key func(T) string,
) error {
	rows, missing, err := queryMissing(ctx, cache, ids, query)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	groups := make(map[string][]T, len(missing))
	for _, row := range rows {
		id := key(row)
		groups[id] = append(groups[id], row)
	}
	for _, id := range missing {
		if group := groups[id]; len(group) > 0 {
			cache.Store(id, group)
		}
	}
	return nil
}

func collectGrouped[T any](cache *sync.Map, ids []string) []T {
	ids = uniqueSorted(ids)
	out := make([]T, 0)
	for _, id := range ids {
		if value, ok := cache.Load(id); ok {
			out = append(out, value.([]T)...)
		}
	}
	return out
}

func (manager *Manager) GetStopsByIDs(ctx context.Context, ids []string) ([]gtfsdb.Stop, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.Stop{}, nil
	}
	cache := manager.readCache()
	if err := fillIDCache(ctx, &cache.stopsByID, ids, manager.GtfsDB.Queries.GetStopsByIDs, func(row gtfsdb.Stop) string { return row.ID }); err != nil {
		return nil, err
	}
	ids = uniqueSorted(ids)
	stops := make([]gtfsdb.Stop, 0, len(ids))
	for _, id := range ids {
		if value, ok := cache.stopsByID.Load(id); ok {
			entry := value.(cachedResult[gtfsdb.Stop])
			if entry.found {
				stops = append(stops, entry.value)
			}
		}
	}
	return stops, nil
}

func (manager *Manager) GetRoutesByIDs(ctx context.Context, ids []string) ([]gtfsdb.Route, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.Route{}, nil
	}
	cache := manager.readCache()
	if err := fillIDCache(ctx, &cache.routesByID, ids, manager.GtfsDB.Queries.GetRoutesByIDs, func(row gtfsdb.Route) string { return row.ID }); err != nil {
		return nil, err
	}
	ids = uniqueSorted(ids)
	routes := make([]gtfsdb.Route, 0, len(ids))
	for _, id := range ids {
		if value, ok := cache.routesByID.Load(id); ok {
			entry := value.(cachedResult[gtfsdb.Route])
			if entry.found {
				routes = append(routes, entry.value)
			}
		}
	}
	return routes, nil
}

func (manager *Manager) GetTripsByIDs(ctx context.Context, ids []string) ([]gtfsdb.Trip, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.Trip{}, nil
	}
	cache := manager.readCache()
	if err := fillIDCache(ctx, &cache.tripsByID, ids, manager.GtfsDB.Queries.GetTripsByIDs, func(row gtfsdb.Trip) string { return row.ID }); err != nil {
		return nil, err
	}
	ids = uniqueSorted(ids)
	trips := make([]gtfsdb.Trip, 0, len(ids))
	for _, id := range ids {
		if value, ok := cache.tripsByID.Load(id); ok {
			entry := value.(cachedResult[gtfsdb.Trip])
			if entry.found {
				trips = append(trips, entry.value)
			}
		}
	}
	return trips, nil
}

func (manager *Manager) GetAgenciesForStops(ctx context.Context, ids []string) ([]gtfsdb.GetAgenciesForStopsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetAgenciesForStopsRow{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.agenciesFor, ids, manager.GtfsDB.Queries.GetAgenciesForStops, func(row gtfsdb.GetAgenciesForStopsRow) string { return row.StopID }); err != nil {
		return nil, err
	}
	return collectGrouped[gtfsdb.GetAgenciesForStopsRow](&cache.agenciesFor, ids), nil
}

func (manager *Manager) GetRoutesForStops(ctx context.Context, ids []string) ([]gtfsdb.GetRoutesForStopsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetRoutesForStopsRow{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.routesFor, ids, manager.GtfsDB.Queries.GetRoutesForStops, func(row gtfsdb.GetRoutesForStopsRow) string { return row.StopID }); err != nil {
		return nil, err
	}
	rows := collectGrouped[gtfsdb.GetRoutesForStopsRow](&cache.routesFor, ids)
	// Match the query's ORDER BY agency_id, route id, stop id, since callers
	// receive the flat list and some tests assert its order.
	slices.SortStableFunc(rows, func(a, b gtfsdb.GetRoutesForStopsRow) int {
		if c := cmpString(a.AgencyID, b.AgencyID); c != 0 {
			return c
		}
		if c := cmpString(a.ID, b.ID); c != 0 {
			return c
		}
		return cmpString(a.StopID, b.StopID)
	})
	return rows, nil
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func (manager *Manager) GetRouteIDsForStops(ctx context.Context, ids []string) ([]gtfsdb.GetRouteIDsForStopsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetRouteIDsForStopsRow{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.routeIDsFor, ids, manager.GtfsDB.Queries.GetRouteIDsForStops, func(row gtfsdb.GetRouteIDsForStopsRow) string { return row.StopID }); err != nil {
		return nil, err
	}
	return collectGrouped[gtfsdb.GetRouteIDsForStopsRow](&cache.routeIDsFor, ids), nil
}

func storeActiveRouteGroups[K comparable, T any](
	cache *sync.Map,
	missing []string,
	rows []T,
	key func(string) K,
	stopID func(T) string,
) {
	groups := make(map[string][]T, len(missing))
	for _, row := range rows {
		stop := stopID(row)
		groups[stop] = append(groups[stop], row)
	}
	for _, id := range missing {
		if group := groups[id]; len(group) > 0 {
			cache.Store(key(id), group)
		}
	}
}

func collectActiveRouteGroups[K comparable, T any](
	cache *sync.Map,
	ids []string,
	key func(string) K,
) []T {
	out := make([]T, 0)
	for _, id := range uniqueSorted(ids) {
		if value, ok := cache.Load(key(id)); ok {
			out = append(out, value.([]T)...)
		}
	}
	return out
}

func cloneSlice[T any](s []T) []T {
	if s == nil {
		return nil
	}
	out := make([]T, len(s))
	copy(out, s)
	return out
}

func (manager *Manager) GetActiveRouteIDsForStopsOnDate(ctx context.Context, date string, ids []string) ([]gtfsdb.GetActiveRouteIDsForStopsOnDateRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetActiveRouteIDsForStopsOnDateRow{}, nil
	}
	cache := manager.readCache()
	activeServiceIDs, err := manager.getActiveServiceIDsForDate(ctx, cache, date)
	if err != nil {
		return nil, err
	}
	if len(activeServiceIDs) == 0 {
		return []gtfsdb.GetActiveRouteIDsForStopsOnDateRow{}, nil
	}
	keyFor := func(id string) activeRouteKey {
		return activeRouteKey{date: date, stopID: id}
	}
	missing := missingCacheIDs(ids, func(id string) bool {
		_, ok := cache.activeOn.Load(keyFor(id))
		return ok
	})
	if len(missing) > 0 {
		rows, err := utils.QueryInBatchesReserving(ctx, missing, len(activeServiceIDs), func(ctx context.Context, batch []string) ([]gtfsdb.GetActiveRouteIDsForStopsOnDateRow, error) {
			return manager.GtfsDB.Queries.GetActiveRouteIDsForStopsOnDate(ctx, gtfsdb.GetActiveRouteIDsForStopsOnDateParams{
				StopIds:    batch,
				ServiceIds: activeServiceIDs,
			})
		})
		if err != nil {
			return nil, err
		}
		storeActiveRouteGroups(&cache.activeOn, missing, rows, keyFor, func(row gtfsdb.GetActiveRouteIDsForStopsOnDateRow) string {
			return row.StopID
		})
	}
	return collectActiveRouteGroups[activeRouteKey, gtfsdb.GetActiveRouteIDsForStopsOnDateRow](&cache.activeOn, ids, keyFor), nil
}

func (manager *Manager) GetActiveRouteIDsForStopsInInterval(ctx context.Context, date string, intervalEnd int64, ids []string) ([]gtfsdb.GetActiveRouteIDsForStopsInIntervalRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetActiveRouteIDsForStopsInIntervalRow{}, nil
	}
	cache := manager.readCache()
	activeServiceIDs, err := manager.getActiveServiceIDsForDate(ctx, cache, date)
	if err != nil {
		return nil, err
	}
	if len(activeServiceIDs) == 0 {
		return []gtfsdb.GetActiveRouteIDsForStopsInIntervalRow{}, nil
	}
	keyFor := func(id string) activeRouteIntervalKey {
		return activeRouteIntervalKey{date: date, stopID: id, intervalEnd: intervalEnd}
	}
	missing := missingCacheIDs(ids, func(id string) bool {
		_, ok := cache.activeIn.Load(keyFor(id))
		return ok
	})
	if len(missing) > 0 {
		rows, err := utils.QueryInBatchesReserving(ctx, missing, len(activeServiceIDs)+1, func(ctx context.Context, batch []string) ([]gtfsdb.GetActiveRouteIDsForStopsInIntervalRow, error) {
			return manager.GtfsDB.Queries.GetActiveRouteIDsForStopsInInterval(ctx, gtfsdb.GetActiveRouteIDsForStopsInIntervalParams{
				StopIds:     batch,
				ServiceIds:  activeServiceIDs,
				IntervalEnd: intervalEnd,
			})
		})
		if err != nil {
			return nil, err
		}
		storeActiveRouteGroups(&cache.activeIn, missing, rows, keyFor, func(row gtfsdb.GetActiveRouteIDsForStopsInIntervalRow) string {
			return row.StopID
		})
	}
	return collectActiveRouteGroups[activeRouteIntervalKey, gtfsdb.GetActiveRouteIDsForStopsInIntervalRow](&cache.activeIn, ids, keyFor), nil
}

func (manager *Manager) GetStopTimesForTrip(ctx context.Context, tripID string) ([]gtfsdb.StopTime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rows, ok := gtfsdb.LookupMemoStopTimesForTrip(ctx, tripID); ok {
		return rows, nil
	}
	cache := manager.readCache()
	if value, ok := cache.stopTimesByTrip.Load(tripID); ok {
		rows := slices.Clip(value.([]gtfsdb.StopTime))
		gtfsdb.RememberStopTimesForTrip(ctx, tripID, rows)
		return slices.Clip(rows), nil
	}
	rows, err := manager.GtfsDB.Queries.GetStopTimesForTrip(ctx, tripID)
	if err != nil {
		return nil, err
	}
	rows = slices.Clip(rows)
	cache.stopTimesByTrip.Store(tripID, rows)
	gtfsdb.RememberStopTimesForTrip(ctx, tripID, rows)
	return slices.Clip(rows), nil
}

func (manager *Manager) GetStopTimesForTripIDs(ctx context.Context, ids []string) ([]gtfsdb.StopTime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.StopTime{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.stopTimesByTrips, ids, manager.GtfsDB.Queries.GetStopTimesForTripIDs, func(row gtfsdb.StopTime) string { return row.TripID }); err != nil {
		return nil, err
	}
	return collectGrouped[gtfsdb.StopTime](&cache.stopTimesByTrips, ids), nil
}

func (manager *Manager) GetShapePointsByTripID(ctx context.Context, id string) ([]gtfsdb.GetShapePointsByTripIDRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rows, ok := gtfsdb.LookupMemoShapePointsByTripID(ctx, id); ok {
		return rows, nil
	}
	cache := manager.readCache()
	if value, ok := cache.shapeByTrip.Load(id); ok {
		rows := slices.Clip(value.([]gtfsdb.GetShapePointsByTripIDRow))
		gtfsdb.RememberShapePointsByTripID(ctx, id, rows)
		return slices.Clip(rows), nil
	}
	rows, err := manager.GtfsDB.Queries.GetShapePointsByTripID(ctx, id)
	if err != nil {
		return nil, err
	}
	rows = slices.Clip(rows)
	cache.shapeByTrip.Store(id, rows)
	gtfsdb.RememberShapePointsByTripID(ctx, id, rows)
	return slices.Clip(rows), nil
}

func (manager *Manager) GetShapePointsByIDs(ctx context.Context, ids []string) ([]gtfsdb.GetShapePointsByIDsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetShapePointsByIDsRow{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.shapeByShape, ids, manager.GtfsDB.Queries.GetShapePointsByIDs, func(row gtfsdb.GetShapePointsByIDsRow) string { return row.ShapeID }); err != nil {
		return nil, err
	}
	return collectGrouped[gtfsdb.GetShapePointsByIDsRow](&cache.shapeByShape, ids), nil
}

func (manager *Manager) GetFrequenciesForTrip(ctx context.Context, id string) ([]gtfsdb.Frequency, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rows, ok := gtfsdb.LookupMemoFrequenciesForTrip(ctx, id); ok {
		return rows, nil
	}
	cache := manager.readCache()
	if value, ok := cache.frequencies.Load(id); ok {
		rows := slices.Clip(value.([]gtfsdb.Frequency))
		gtfsdb.RememberFrequenciesForTrip(ctx, id, rows)
		return slices.Clip(rows), nil
	}
	rows, err := manager.GtfsDB.Queries.GetFrequenciesForTrip(ctx, id)
	if err != nil {
		return nil, err
	}
	rows = slices.Clip(rows)
	cache.frequencies.Store(id, rows)
	gtfsdb.RememberFrequenciesForTrip(ctx, id, rows)
	return slices.Clip(rows), nil
}

func (manager *Manager) GetTripsByBlockID(ctx context.Context, blockID sql.NullString) ([]gtfsdb.GetTripsByBlockIDRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rows, ok := gtfsdb.LookupMemoTripsByBlockID(ctx, blockID); ok {
		return rows, nil
	}
	key := blockKey{valid: blockID.Valid, value: blockID.String}
	cache := manager.readCache()
	if value, ok := cache.tripsByBlock.Load(key); ok {
		rows := slices.Clip(value.([]gtfsdb.GetTripsByBlockIDRow))
		gtfsdb.RememberTripsByBlockID(ctx, blockID, rows)
		return slices.Clip(rows), nil
	}
	rows, err := manager.GtfsDB.Queries.GetTripsByBlockID(ctx, blockID)
	if err != nil {
		return nil, err
	}
	rows = slices.Clip(rows)
	// Unknown vehicle/block IDs reach this lookup. Do not store an empty result
	// for them, or arbitrary IDs would grow the cache without bound.
	if len(rows) > 0 {
		cache.tripsByBlock.Store(key, rows)
	}
	gtfsdb.RememberTripsByBlockID(ctx, blockID, rows)
	return slices.Clip(rows), nil
}

func (manager *Manager) GetBlockStopTimesForTripIDs(ctx context.Context, ids []string) ([]gtfsdb.GetBlockStopTimesForTripIDsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []gtfsdb.GetBlockStopTimesForTripIDsRow{}, nil
	}
	cache := manager.readCache()
	if err := fillGroupedCache(ctx, &cache.blockStopTimes, ids, manager.GtfsDB.Queries.GetBlockStopTimesForTripIDs, func(row gtfsdb.GetBlockStopTimesForTripIDsRow) string { return row.TripID }); err != nil {
		return nil, err
	}
	return collectGrouped[gtfsdb.GetBlockStopTimesForTripIDsRow](&cache.blockStopTimes, ids), nil
}

func (manager *Manager) GetRoutesForStop(ctx context.Context, stopID string) ([]gtfsdb.GetRoutesForStopRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache := manager.readCache()
	if value, ok := cache.routesForStop.Load(stopID); ok {
		return cloneSlice(value.([]gtfsdb.GetRoutesForStopRow)), nil
	}
	rows, err := manager.GtfsDB.Queries.GetRoutesForStop(ctx, stopID)
	if err != nil {
		return nil, err
	}
	rows = slices.Clip(rows)
	cache.routesForStop.Store(stopID, rows)
	return cloneSlice(rows), nil
}
