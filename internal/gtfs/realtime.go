package gtfs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/utils"
)

// routeStopKey identifies a route+stop informed-entity pair.
type routeStopKey struct {
	routeID string
	stopID  string
}

// tripStopKey identifies a trip+stop informed-entity pair.
type tripStopKey struct {
	tripID string
	stopID string
}

// alertIndex holds pre-built maps for O(1) alert lookups, keyed by trip, route,
// agency, stop, and the combined route+stop / trip+stop selectors. It is rebuilt
// on every call to rebuildMergedRealtimeLocked under the existing write lock.
type alertIndex struct {
	byTrip      map[string][]FeedAlert
	byRoute     map[string][]FeedAlert
	byAgency    map[string][]FeedAlert
	byStop      map[string][]FeedAlert
	byRouteStop map[routeStopKey][]FeedAlert
	byTripStop  map[tripStopKey][]FeedAlert
	// all keeps every indexed alert, including two feeds that publish the same
	// raw alert id. The by* maps collapse those by id on lookup.
	all []FeedAlert
}

// agencyVehicleKey identifies a vehicle within a specific transit agency.
type agencyVehicleKey struct {
	agencyID  string
	vehicleID string
}

// mergedRealtime is the merged view of every realtime feed, published as a
// single immutable value.
//
// INVARIANT: nothing reachable from a mergedRealtime is mutated after it is
// stored. rebuildMergedRealtimeLocked always builds a fresh one, and the mock
// helpers copy before they write. That is what lets readers load it without
// holding realTimeMutex.
type mergedRealtime struct {
	trips                    []gtfs.Trip
	vehicles                 []gtfs.Vehicle
	liveVehicles             []gtfs.Vehicle
	tripLookup               map[string]int
	tripUpdateSeenAt         map[string]time.Time
	vehicleLookupByTrip      map[string]int
	vehicleLookupByVehicle   map[agencyVehicleKey]int
	duplicatedVehicleByRoute map[string][]gtfs.Vehicle
	vehiclesByRoute          map[string][]gtfs.Vehicle
	vehiclePositionsByAgency map[string]AgencyVehiclePositions
	alerts                   alertIndex
	alertFeedsByAgency       map[string]agencyAlertFeed
	tripUpdatesByAgency      map[string]AgencyTripUpdates
	// alertsSince is the first snapshot's build time, the header time of an
	// agency that has had no alerts since then.
	alertsSince time.Time
	builtAt     time.Time
}

// emptyMergedRealtime is returned before the first publish so a zero-value
// Manager, which several tests construct, reads as empty rather than panicking.
var emptyMergedRealtime = &mergedRealtime{
	tripLookup:               map[string]int{},
	tripUpdateSeenAt:         map[string]time.Time{},
	vehicleLookupByTrip:      map[string]int{},
	vehicleLookupByVehicle:   map[agencyVehicleKey]int{},
	duplicatedVehicleByRoute: map[string][]gtfs.Vehicle{},
	vehiclesByRoute:          map[string][]gtfs.Vehicle{},
	vehiclePositionsByAgency: map[string]AgencyVehiclePositions{},
	alerts: alertIndex{
		byTrip:      map[string][]FeedAlert{},
		byRoute:     map[string][]FeedAlert{},
		byAgency:    map[string][]FeedAlert{},
		byStop:      map[string][]FeedAlert{},
		byRouteStop: map[routeStopKey][]FeedAlert{},
		byTripStop:  map[tripStopKey][]FeedAlert{},
	},
	alertFeedsByAgency:  map[string]agencyAlertFeed{},
	tripUpdatesByAgency: map[string]AgencyTripUpdates{},
}

// mergedRealtime loads the current snapshot. Lock-free: callers must not hold
// realTimeMutex for this and must not mutate what they get back.
func (manager *Manager) mergedRealtime() *mergedRealtime {
	if m := manager.merged.Load(); m != nil {
		return m
	}
	return emptyMergedRealtime
}

// clone returns a shallow copy whose maps and slices can be mutated without
// touching the published snapshot. Used only by the Mock* helpers, which build
// the merged view directly instead of going through the feed maps.
func (m *mergedRealtime) clone() *mergedRealtime {
	out := &mergedRealtime{
		trips:                    slices.Clone(m.trips),
		vehicles:                 slices.Clone(m.vehicles),
		liveVehicles:             slices.Clone(m.liveVehicles),
		tripLookup:               maps.Clone(m.tripLookup),
		tripUpdateSeenAt:         maps.Clone(m.tripUpdateSeenAt),
		vehicleLookupByTrip:      maps.Clone(m.vehicleLookupByTrip),
		vehicleLookupByVehicle:   maps.Clone(m.vehicleLookupByVehicle),
		duplicatedVehicleByRoute: maps.Clone(m.duplicatedVehicleByRoute),
		vehiclesByRoute:          maps.Clone(m.vehiclesByRoute),
		vehiclePositionsByAgency: maps.Clone(m.vehiclePositionsByAgency),
		alerts: alertIndex{
			byTrip:      maps.Clone(m.alerts.byTrip),
			byRoute:     maps.Clone(m.alerts.byRoute),
			byAgency:    maps.Clone(m.alerts.byAgency),
			byStop:      maps.Clone(m.alerts.byStop),
			byRouteStop: maps.Clone(m.alerts.byRouteStop),
			byTripStop:  maps.Clone(m.alerts.byTripStop),
			all:         slices.Clone(m.alerts.all),
		},
		alertFeedsByAgency:  maps.Clone(m.alertFeedsByAgency),
		tripUpdatesByAgency: maps.Clone(m.tripUpdatesByAgency),
		alertsSince:         m.alertsSince,
		builtAt:             m.builtAt,
	}
	if out.tripLookup == nil {
		out.tripLookup = map[string]int{}
	}
	if out.vehicleLookupByTrip == nil {
		out.vehicleLookupByTrip = map[string]int{}
	}
	if out.vehicleLookupByVehicle == nil {
		out.vehicleLookupByVehicle = map[agencyVehicleKey]int{}
	}
	if out.duplicatedVehicleByRoute == nil {
		out.duplicatedVehicleByRoute = map[string][]gtfs.Vehicle{}
	}
	if out.vehiclesByRoute == nil {
		out.vehiclesByRoute = map[string][]gtfs.Vehicle{}
	}
	if out.vehiclePositionsByAgency == nil {
		out.vehiclePositionsByAgency = map[string]AgencyVehiclePositions{}
	}
	if out.alertFeedsByAgency == nil {
		out.alertFeedsByAgency = map[string]agencyAlertFeed{}
	}
	if out.tripUpdatesByAgency == nil {
		out.tripUpdatesByAgency = map[string]AgencyTripUpdates{}
	}
	return out
}

// staleVehicleTimeout is the duration after which a vehicle is considered stale
const staleVehicleTimeout = 15 * time.Minute

// staleFeedThreshold is the duration after which feed data is cleared if fetches keep failing
const staleFeedThreshold = 5 * time.Minute

// maxVehicleFeedFutureSkew is how far a vehicle-feed header may sit ahead of
// local time and still be stored as the freshness watermark. A larger jump is
// still applied, so a millisecond header or a clock written as local epoch
// seconds keeps publishing vehicles, but it is not recorded. clearFeedData
// keeps the watermark, so a future value would reject a corrected clock until
// wall time passed it.
const maxVehicleFeedFutureSkew = 15 * time.Minute

// realtimeHTTPClient is a dedicated HTTP client for GTFS-RT feed fetching,
// configured with explicit timeouts and transport limits to avoid the pitfalls
// of http.DefaultClient (no timeout, shared global state).
// The transport is cloned from http.DefaultTransport to preserve important
// defaults (ProxyFromEnvironment, DialContext, HTTP/2, keepalives).
var realtimeHTTPClient = newRealtimeHTTPClient()

func newRealtimeHTTPClient() *http.Client {
	transport := cloneDefaultTransport()
	transport.MaxIdleConns = 50
	transport.MaxIdleConnsPerHost = 10
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ExpectContinueTimeout = 1 * time.Second

	return &http.Client{
		// Timeout acts as an absolute safety net per request. The caller in
		// pollFeed also sets a 15s context timeout; the stricter of the two
		// wins. Keep this <= the context timeout so the client enforces the
		// bound even if a caller forgets a context.
		Timeout:   10 * time.Second,
		Transport: transport,
	}
}

// isVehicleStale returns true if the incoming vehicle update is older
// than the existing vehicle based on GTFS-RT timestamps.
func isVehicleStale(existing, incoming gtfs.Vehicle) bool {
	if existing.Timestamp == nil || incoming.Timestamp == nil {
		// If either timestamp is missing, we cannot safely compare
		return false
	}
	return incoming.Timestamp.Before(*existing.Timestamp)
}

type vehicleFeedTimestampReason int

const (
	vehicleFeedAccept vehicleFeedTimestampReason = iota
	vehicleFeedSkipStale
	vehicleFeedSkipFuture
)

type vehicleFeedTimestampDecision struct {
	apply     bool
	watermark uint64
	reason    vehicleFeedTimestampReason
}

// decideVehicleFeedTimestamp decides whether a vehicle payload is new and which
// watermark to store. Headers beyond maxVehicleFeedFutureSkew are applied and
// left out of the watermark, so a fast producer clock still publishes vehicles
// without blocking a later correction. Unchanged and older plausible headers
// stay rejected, including after clearFeedData keeps the watermark.
func decideVehicleFeedTimestamp(prev uint64, createdAt, now time.Time) vehicleFeedTimestampDecision {
	if isMissingHeaderTime(createdAt) {
		return vehicleFeedTimestampDecision{apply: true, watermark: prev, reason: vehicleFeedAccept}
	}

	if createdAt.After(now.Add(maxVehicleFeedFutureSkew)) {
		return vehicleFeedTimestampDecision{apply: true, watermark: prev, reason: vehicleFeedSkipFuture}
	}

	incoming := uint64(createdAt.UnixNano())
	if prev == 0 || incoming > prev {
		return vehicleFeedTimestampDecision{apply: true, watermark: incoming, reason: vehicleFeedAccept}
	}

	return vehicleFeedTimestampDecision{apply: false, watermark: prev, reason: vehicleFeedSkipStale}
}

// tripIDsServedBy returns the IDs of the trips the given vehicles serve.
func tripIDsServedBy(vehicles []gtfs.Vehicle) map[string]struct{} {
	tripIDs := make(map[string]struct{}, len(vehicles))
	for _, v := range vehicles {
		if v.Trip != nil && v.Trip.ID.ID != "" {
			tripIDs[v.Trip.ID.ID] = struct{}{}
		}
	}
	return tripIDs
}

// releaseTakenTrip returns a retained vehicle without its trip when a vehicle
// in the current update now serves that trip. A retained vehicle is no longer
// reported, so it must not compete with the live vehicle for the trip.
func releaseTakenTrip(retained gtfs.Vehicle, liveTripIDs map[string]struct{}) gtfs.Vehicle {
	if retained.Trip == nil {
		return retained
	}
	if _, taken := liveTripIDs[retained.Trip.ID.ID]; taken {
		retained.Trip = nil
	}
	return retained
}

// releaseTripsTakenAcrossFeeds drops the trip of each retained vehicle whose
// trip a live vehicle in any feed now serves. Each feed already releases trips
// taken within its own update, but a live vehicle in another feed can also take
// a trip; otherwise feed order would decide which vehicle the trip resolves to.
// The released copy is stored in the retained vehicle's feed, so the old vehicle
// doesn't get the trip back if the new one drops out too.
func (manager *Manager) releaseTripsTakenAcrossFeeds(feedIDs []string) {
	liveTripIDs := tripIDsServedBy(manager.liveVehicles(feedIDs))
	for _, feedID := range feedIDs {
		vehicles := manager.feedVehicles[feedID]
		for i, vehicle := range vehicles {
			if manager.isRetainedVehicle(feedID, vehicle) {
				vehicles[i] = releaseTakenTrip(vehicle, liveTripIDs)
			}
		}
	}
}

// liveVehicles returns the vehicles in the feeds' latest updates, leaving out
// retained ones.
func (manager *Manager) liveVehicles(feedIDs []string) []gtfs.Vehicle {
	var live []gtfs.Vehicle
	for _, feedID := range feedIDs {
		for _, vehicle := range manager.feedVehicles[feedID] {
			if !manager.isRetainedVehicle(feedID, vehicle) {
				live = append(live, vehicle)
			}
		}
	}
	return live
}

// isRetainedVehicle reports whether the vehicle was kept after dropping out of
// the feed's latest update.
func (manager *Manager) isRetainedVehicle(feedID string, vehicle gtfs.Vehicle) bool {
	if vehicle.ID == nil {
		return false
	}
	_, retained := manager.feedRetainedVehicles[feedID][newVehicleKey(vehicle.ID)]
	return retained
}

// vehicleKey identifies a vehicle across feed updates. Exactly one field is
// set, recording which descriptor field the identity came from, so a real ID
// never equals a label or license plate with the same text.
type vehicleKey struct {
	id           string
	label        string
	licensePlate string
}

// newVehicleKey returns the key for a vehicle descriptor. GTFS-RT allows a
// descriptor with only a label or license plate, which go-gtfs parses with an
// empty ID, so those fields are the fallback.
func newVehicleKey(id *gtfs.VehicleID) vehicleKey {
	if id.ID != "" {
		return vehicleKey{id: id.ID}
	}
	if id.Label != "" {
		return vehicleKey{label: id.Label}
	}
	return vehicleKey{licensePlate: id.LicensePlate}
}

// cleanupExpiredVehicles removes vehicles from both the lastSeenMap and feedVehicles
// that have exceeded the staleVehicleTimeout threshold since they were last seen.
// This ensures a consistent retention window across feed updates.
func (manager *Manager) cleanupExpiredVehicles(feedID string) {
	if manager.feedVehicleLastSeen[feedID] == nil {
		return
	}

	now := time.Now()
	lastSeenMap := manager.feedVehicleLastSeen[feedID]

	// First, delete expired entries from lastSeenMap
	for vid, lastSeen := range lastSeenMap {
		if now.Sub(lastSeen) > staleVehicleTimeout {
			delete(lastSeenMap, vid)
			delete(manager.feedVehicleAgency[feedID], vid)
		}
	}

	// Then, rebuild feedVehicles to only include vehicles that are still in lastSeenMap
	// (i.e., within the retention window)
	currentVehicles := manager.feedVehicles[feedID]
	validVehicles := make([]gtfs.Vehicle, 0, len(currentVehicles))
	for _, v := range currentVehicles {
		if v.ID == nil {
			continue
		}
		// Keep the vehicle if it's still in the retention window
		if _, ok := lastSeenMap[newVehicleKey(v.ID)]; ok {
			validVehicles = append(validVehicles, v)
		}
	}
	manager.feedVehicles[feedID] = validVehicles
}

// GetRealTimeTrips returns the current snapshot's trips. The result is shared
// with every other reader and must not be modified; copy anything you intend to
// change.
func (manager *Manager) GetRealTimeTrips() []gtfs.Trip {
	return manager.mergedRealtime().trips
}

// GetLiveRealTimeVehicles returns only vehicles in their feed's latest update,
// excluding retained vehicles. The result shares GetRealTimeVehicles' read-only
// contract and is published in the same immutable snapshot.
func (manager *Manager) GetLiveRealTimeVehicles() []gtfs.Vehicle {
	return manager.mergedRealtime().liveVehicles
}

// GetRealTimeVehicles returns the current snapshot's vehicles under the same
// read-only contract as GetRealTimeTrips.
func (manager *Manager) GetRealTimeVehicles() []gtfs.Vehicle {
	return manager.mergedRealtime().vehicles
}

// Alerts returns every indexed alert in feed-id order. Two feeds that reuse
// one raw alert id both appear. Callers must not mutate the slice or its alerts.
func (manager *Manager) Alerts() []FeedAlert {
	return manager.mergedRealtime().alerts.all
}

// GetAlertsByIDs returns indexed alerts matching the given trip, route or
// agency ID, in feed-id order. Each returned value carries the publishing
// feed's first configured agency and the creation time of its current content.
func (manager *Manager) GetAlertsByIDs(tripID, routeID, agencyID string) []FeedAlert {
	idx := manager.mergedRealtime().alerts

	seen := make(map[string]struct{})
	var alerts []FeedAlert
	// Invariant: alertIdx only contains alerts with non-empty IDs (rebuildMergedRealtimeLocked
	// skips any alert where alert.ID == ""), so seen[a.ID] is sufficient for deduplication.
	addUnique := func(candidates []FeedAlert) {
		for _, a := range candidates {
			if _, ok := seen[a.ID]; !ok {
				seen[a.ID] = struct{}{}
				alerts = append(alerts, a)
			}
		}
	}

	if tripID != "" {
		addUnique(idx.byTrip[tripID])
	}
	if routeID != "" {
		addUnique(idx.byRoute[routeID])
	}
	if agencyID != "" {
		addUnique(idx.byAgency[agencyID])
	}
	return alerts
}

// GetAlertsForTrip returns alerts matching the trip, its route, or agency.
// It acquires the realTimeMutex internally via GetAlertsByIDs.
func (manager *Manager) GetAlertsForTrip(ctx context.Context, tripID string) []FeedAlert {
	var routeID string
	var agencyID string

	if manager.GtfsDB != nil {
		trip, err := manager.GtfsDB.Queries.GetTrip(ctx, tripID)
		if err == nil {
			routeID = trip.RouteID
			route, err := manager.GtfsDB.Queries.GetRoute(ctx, routeID)
			if err == nil {
				agencyID = route.AgencyID
			} else if !errors.Is(err, sql.ErrNoRows) {
				slog.WarnContext(ctx, "Failed to fetch route for alerts; degrading to trip+route matching only",
					slog.String("trip_id", tripID),
					slog.String("route_id", routeID),
					slog.Any("error", err),
				)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			slog.WarnContext(ctx, "Failed to fetch trip for alerts",
				slog.String("trip_id", tripID),
				slog.Any("error", err),
			)
		}
	}

	return manager.GetAlertsByIDs(tripID, routeID, agencyID)
}

// GetAlertsForStop returns the alerts that apply at a stop: the stop's own
// alerts followed by the agency-wide alerts of agencyID, the stop's agency.
// Java's getServiceAlertsForStopId merges the same two sets, so an agency-wide
// alert reaches a stop even when no arrival there carries it.
// Deduplication by alert ID is done internally so callers never receive
// duplicate entries even when the same alert ID appears in multiple feeds.
func (manager *Manager) GetAlertsForStop(stopID, agencyID string) []FeedAlert {
	idx := manager.mergedRealtime().alerts
	src := idx.byStop[stopID]
	if agencyID != "" {
		src = slices.Concat(src, idx.byAgency[agencyID])
	}
	return dedupeFeedAlerts(src)
}

// GetAlertsForRouteStop returns alerts whose informed entity names both the
// given route and stop (and no trip). Empty arguments or no matches return nil.
func (manager *Manager) GetAlertsForRouteStop(routeID, stopID string) []FeedAlert {
	if routeID == "" || stopID == "" {
		return nil
	}
	return dedupeFeedAlerts(manager.mergedRealtime().alerts.byRouteStop[routeStopKey{routeID: routeID, stopID: stopID}])
}

// GetAlertsForTripStop returns alerts whose informed entity names both the
// given trip and stop. Empty arguments or no matches return nil.
func (manager *Manager) GetAlertsForTripStop(tripID, stopID string) []FeedAlert {
	if tripID == "" || stopID == "" {
		return nil
	}
	return dedupeFeedAlerts(manager.mergedRealtime().alerts.byTripStop[tripStopKey{tripID: tripID, stopID: stopID}])
}

// dedupeFeedAlerts returns src with each alert ID kept once, in first-seen
// order. An empty input yields nil so callers can treat "no alerts" uniformly.
func dedupeFeedAlerts(src []FeedAlert) []FeedAlert {
	if len(src) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(src))
	out := make([]FeedAlert, 0, len(src))
	for _, a := range src {
		if _, ok := seen[a.ID]; !ok {
			seen[a.ID] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

// Fetches GTFS-RT data from a URL with per-feed headers.
func loadRealtimeData(ctx context.Context, source string, headers map[string]string) (*gtfs.Realtime, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", source, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid GTFS-RT source URL: %w", appconf.RedactURLError(err, source))
	}

	for key, value := range headers {
		req.Header.Add(key, value)
	}

	resp, err := realtimeHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf(
			"failed to execute GTFS-RT request: %w",
			appconf.RedactURLError(err, source),
		)
	}

	defer logging.SafeCloseWithLogging(resp.Body,
		slog.Default().With(slog.String("component", "gtfs_realtime_downloader")),
		"http_response_body")

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gtfs-rt fetch failed: %s returned %s", appconf.RedactURL(source), resp.Status)
	}

	const maxBodySize = 25 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if int64(len(body)) > maxBodySize {
		return nil, fmt.Errorf("GTFS-RT response exceeds size limit of %d bytes", maxBodySize)
	}

	return gtfs.ParseRealtime(body, &gtfs.ParseRealtimeOptions{})
}

// feedUpdateResult keeps polling health independent from whether data was applied.
// PollSucceeded is true when every configured sub-feed was fetched and processed;
// DataUpdated is true when at least one sub-feed was accepted and applied.
type feedUpdateResult struct {
	DataUpdated     bool
	PollSucceeded   bool
	SubFeedFetches  map[string]bool
	DataUpdateTimes map[string]time.Time
}

// advanceFeedSourceTimestamp advances a metrics-only source watermark when a
// usable GTFS-RT header is newer than the last observed source header. The
// watermark is intentionally independent of data ingestion and expiry state.
func advanceFeedSourceTimestamp(sourceTimes *map[string]time.Time, feedID string, sourceTime time.Time) bool {
	if isMissingHeaderTime(sourceTime) {
		return false
	}
	if *sourceTimes == nil {
		*sourceTimes = make(map[string]time.Time)
	}
	previous := (*sourceTimes)[feedID]
	if !previous.IsZero() && !sourceTime.After(previous) {
		return false
	}
	(*sourceTimes)[feedID] = sourceTime
	return true
}

// updateFeedRealtime preserves the bool result used by existing callers that
// only need to know whether any data was applied.
func (manager *Manager) updateFeedRealtime(ctx context.Context, feedCfg RTFeedConfig) bool {
	return manager.updateFeedRealtimeWithStatus(ctx, feedCfg).DataUpdated
}

// updateFeedRealtimeWithStatus fetches and processes realtime data for a single
// feed, returning data application and polling health independently.
func (manager *Manager) updateFeedRealtimeWithStatus(ctx context.Context, feedCfg RTFeedConfig) feedUpdateResult {
	logger := logging.ForComponent(ctx, "gtfs_realtime")
	feedID := feedCfg.ID

	var wg sync.WaitGroup
	var tripData, vehicleData, alertData *gtfs.Realtime
	var tripErr, vehicleErr, alertErr error
	var alertReceivedAt time.Time

	// Fetch trip updates, vehicle positions, and alerts in parallel
	if feedCfg.TripUpdatesURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tripData, tripErr = loadRealtimeData(ctx, feedCfg.TripUpdatesURL, feedCfg.Headers)
			if tripErr != nil {
				logging.LogError(logger, "Error loading GTFS-RT trip updates data", tripErr,
					slog.String("feed", feedID),
					slog.String("url", appconf.RedactURL(feedCfg.TripUpdatesURL)))
			}
		}()
	}

	if feedCfg.VehiclePositionsURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vehicleData, vehicleErr = loadRealtimeData(ctx, feedCfg.VehiclePositionsURL, feedCfg.Headers)
			if vehicleErr != nil {
				logging.LogError(logger, "Error loading GTFS-RT vehicle positions data", vehicleErr,
					slog.String("feed", feedID),
					slog.String("url", appconf.RedactURL(feedCfg.VehiclePositionsURL)))
			}
		}()
	}

	if feedCfg.ServiceAlertsURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			alertData, alertErr = loadRealtimeData(ctx, feedCfg.ServiceAlertsURL, feedCfg.Headers)
			if alertErr == nil {
				alertReceivedAt = time.Now()
			}
			if alertErr != nil {
				logging.LogError(logger, "Error loading GTFS-RT service alerts data", alertErr,
					slog.String("feed", feedID),
					slog.String("url", appconf.RedactURL(feedCfg.ServiceAlertsURL)))
			}
		}()
	}

	wg.Wait()

	// Record fetch/parse health per configured endpoint. These values are
	// independent of whether a parsed payload is new enough to be applied.
	subFeedFetches := make(map[string]bool, 3)
	if feedCfg.TripUpdatesURL != "" {
		subFeedFetches["trip_updates"] = tripData != nil && tripErr == nil
	}
	if feedCfg.VehiclePositionsURL != "" {
		subFeedFetches["vehicle_positions"] = vehicleData != nil && vehicleErr == nil
	}
	if feedCfg.ServiceAlertsURL != "" {
		subFeedFetches["service_alerts"] = alertData != nil && alertErr == nil
	}
	allFetchesSucceeded := len(subFeedFetches) > 0
	for _, succeeded := range subFeedFetches {
		if !succeeded {
			allFetchesSucceeded = false
			break
		}
	}
	result := feedUpdateResult{
		PollSucceeded:   allFetchesSucceeded,
		SubFeedFetches:  subFeedFetches,
		DataUpdateTimes: make(map[string]time.Time, 3),
	}

	// Check for context cancellation
	if ctx.Err() != nil {
		return result
	}

	var tripFeedTime time.Time
	if tripData != nil && tripErr == nil {
		dropTripsWithoutTripUpdate(tripData)
		tripFeedTime = normalizeTripUpdateTimestamps(tripData, time.Now())
	}

	// Apply agency-based filtering if configured for this feed.
	// This runs before acquiring realTimeMutex to keep the critical section short.
	agencyFilter := manager.feedAgencyFilter[feedID]
	var trips tripAttribution
	if tripData != nil && tripErr == nil {
		var ok bool
		trips, ok = manager.attributeFeedTrips(ctx, logger, feedCfg, tripData.Trips)
		if !ok {
			return result
		}
	}
	if len(agencyFilter) > 0 && alertData != nil && alertErr == nil {
		routeIDs := make(map[string]struct{})
		collectAlertRouteIDs(routeIDs, alertData.Alerts)
		routeAgencyMap, err := manager.buildRouteAgencyMap(ctx, routeIDs)
		if err != nil {
			logging.LogError(logger, "Error resolving route agencies for realtime filter", err,
				slog.String("feed", feedID))
			return result
		}
		alertData.Alerts = filterAlertsByAgency(alertData.Alerts, agencyFilter, routeAgencyMap)
	}

	var vehicleAgencies map[vehicleKey]string
	if vehicleData != nil && vehicleErr == nil {
		for i := range vehicleData.Vehicles {
			vehicleData.Vehicles[i].Position = sanitizeVehiclePosition(vehicleData.Vehicles[i].Position)
		}
		normalizeVehicleTimestamps(vehicleData.Vehicles, time.Now())
		var ok bool
		vehicleData.Vehicles, vehicleAgencies, ok = manager.attributeFeedVehicles(ctx, logger, feedCfg, vehicleData.Vehicles)
		if !ok {
			return result
		}
	}

	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()

	if tripData != nil && tripErr == nil {
		if !isMissingHeaderTime(tripData.CreatedAt) &&
			advanceFeedSourceTimestamp(&manager.feedTripSourceTime, feedID, tripFeedTime) {
			result.DataUpdateTimes["trip_updates"] = tripFeedTime
		}
		manager.storeFeedTrips(feedID, trips, tripData.CreatedAt)
		manager.recordTripUpdatesSeenLocked(feedID, trips.kept, tripFeedTime)
	}

	// False until a vehicle payload is actually stored. A stale header does
	// not refresh data freshness, but the successful HTTP response must not be
	// counted as a polling failure. A header past maxVehicleFeedFutureSkew is
	// stored without moving the watermark.
	applyVehicleUpdate := false
	if vehicleData != nil && vehicleErr == nil {
		// Guard against zero CreatedAt from feeds without FeedHeader timestamp.
		// When CreatedAt is zero time.Time{}, UnixNano() returns a negative value that
		// wraps to ~11.6×10¹⁸ when cast to uint64, which would permanently block updates.
		decision := decideVehicleFeedTimestamp(manager.feedVehicleTimestamp[feedID], vehicleData.CreatedAt, time.Now())
		applyVehicleUpdate = decision.apply
		if decision.apply && decision.reason == vehicleFeedAccept && !isMissingHeaderTime(vehicleData.CreatedAt) {
			result.DataUpdateTimes["vehicle_positions"] = timestampInSeconds(vehicleData.CreatedAt, time.Now())
		}
		switch decision.reason {
		case vehicleFeedSkipFuture:
			logging.LogOperation(
				logger,
				"ignoring_future_vehicle_feed_timestamp",
				slog.String("feed", feedID),
				slog.Time("feed_timestamp", vehicleData.CreatedAt),
			)
		case vehicleFeedSkipStale:
			logging.LogOperation(
				logger,
				"skipping_stale_vehicle_realtime_feed",
				slog.String("feed", feedID),
				slog.Uint64("feed_timestamp", uint64(vehicleData.CreatedAt.UnixNano())),
				slog.Uint64("last_applied_timestamp", manager.feedVehicleTimestamp[feedID]),
			)
		default:
			if decision.apply && !isMissingHeaderTime(vehicleData.CreatedAt) {
				manager.feedVehicleTimestamp[feedID] = decision.watermark
			}
		}

		if applyVehicleUpdate {
			prevVehicles := manager.feedVehicles[feedID]
			prevByID := make(map[vehicleKey]gtfs.Vehicle, len(prevVehicles))
			for _, pv := range prevVehicles {
				if pv.ID != nil {
					prevByID[newVehicleKey(pv.ID)] = pv
				}
			}

			prevAgencies := manager.feedVehicleAgency[feedID]
			agencies := make(map[vehicleKey]string, len(vehicleData.Vehicles))
			// vehicleAgencies is nil only when the attribution lookup failed.
			// Each vehicle then keeps its last known agency until a lookup succeeds.
			incomingAgencies := vehicleAgencies
			if incomingAgencies == nil {
				incomingAgencies = prevAgencies
			}

			validVehicles := make([]gtfs.Vehicle, 0, len(vehicleData.Vehicles))
			for _, v := range vehicleData.Vehicles {
				if v.ID == nil {
					continue
				}

				if prev, exists := prevByID[newVehicleKey(v.ID)]; exists {
					if isVehicleStale(prev, v) {
						// Log and keep the newer existing vehicle, dropping the stale update
						logging.LogOperation(logger, "skipping_stale_vehicle_entity",
							slog.String("feed", feedID),
							slog.String("vehicle_id", v.ID.ID),
							slog.String("vehicle_label", v.ID.Label),
							slog.Time("existing_timestamp", *prev.Timestamp),
							slog.Time("incoming_timestamp", *v.Timestamp),
						)
						validVehicles = append(validVehicles, prev)
						copyVehicleAgency(agencies, prevAgencies, newVehicleKey(v.ID))
						continue
					}
				}

				validVehicles = append(validVehicles, v)
				copyVehicleAgency(agencies, incomingAgencies, newVehicleKey(v.ID))
			}

			now := time.Now()
			if manager.feedVehicleLastSeen[feedID] == nil {
				manager.feedVehicleLastSeen[feedID] = make(map[vehicleKey]time.Time)
			}
			lastSeenMap := manager.feedVehicleLastSeen[feedID]

			currentVehicleIDs := make(map[vehicleKey]struct{}, len(validVehicles))
			for _, v := range validVehicles {
				key := newVehicleKey(v.ID)
				lastSeenMap[key] = now
				currentVehicleIDs[key] = struct{}{}
			}

			// Delete stale vehicles
			for vid, lastSeen := range lastSeenMap {
				if _, current := currentVehicleIDs[vid]; !current {
					if now.Sub(lastSeen) > staleVehicleTimeout {
						delete(lastSeenMap, vid)
					}
				}
			}

			// Retain recently-disappeared vehicles whose last-seen time hasn't expired
			prevVehicles = manager.feedVehicles[feedID]
			liveTripIDs := tripIDsServedBy(validVehicles)
			retainedKeys := make(map[vehicleKey]struct{})
			for _, pv := range prevVehicles {
				if pv.ID == nil {
					continue
				}
				key := newVehicleKey(pv.ID)
				if _, current := currentVehicleIDs[key]; !current {
					if lastSeen, ok := lastSeenMap[key]; ok && now.Sub(lastSeen) <= staleVehicleTimeout {
						validVehicles = append(validVehicles, releaseTakenTrip(pv, liveTripIDs))
						copyVehicleAgency(agencies, prevAgencies, key)
						retainedKeys[key] = struct{}{}
					}
				}
			}

			manager.feedVehicles[feedID] = validVehicles
			if manager.feedVehicleAgency == nil {
				manager.feedVehicleAgency = make(map[string]map[vehicleKey]string)
			}
			manager.feedVehicleAgency[feedID] = agencies
			manager.recordVehicleDataTime(feedID, vehicleData.CreatedAt)
			if manager.feedRetainedVehicles == nil {
				manager.feedRetainedVehicles = make(map[string]map[vehicleKey]struct{})
			}
			manager.feedRetainedVehicles[feedID] = retainedKeys
		} else {
			// Even when skipping the vehicle update due to staleness, still clean up
			// expired vehicles based on the last-seen timeout windows
			manager.cleanupExpiredVehicles(feedID)
		}
	}

	if alertData != nil && alertErr == nil {
		if !isMissingHeaderTime(alertData.CreatedAt) {
			alertSourceTime := timestampInSeconds(alertData.CreatedAt, alertReceivedAt)
			if advanceFeedSourceTimestamp(&manager.feedAlertSourceTime, feedID, alertSourceTime) {
				result.DataUpdateTimes["service_alerts"] = alertSourceTime
			}
		}
		manager.storeFeedAlerts(feedID, alertData.Alerts, alertReceivedAt)
	}

	tripsUpdated := tripData != nil && tripErr == nil
	vehiclesUpdated := applyVehicleUpdate
	alertsUpdated := alertData != nil && alertErr == nil

	// OR logic: A feed is partially successful if ANY configured sub-feed succeeds.
	hasNewData := false
	hasURLs := false

	if feedCfg.TripUpdatesURL != "" {
		hasURLs = true
		if tripsUpdated {
			hasNewData = true
		}
	}
	if feedCfg.VehiclePositionsURL != "" {
		hasURLs = true
		if vehiclesUpdated {
			hasNewData = true
		}
	}
	if feedCfg.ServiceAlertsURL != "" {
		hasURLs = true
		if alertsUpdated {
			hasNewData = true
		}
	}

	pollSucceeded := hasURLs &&
		(feedCfg.TripUpdatesURL == "" || tripsUpdated) &&
		(feedCfg.VehiclePositionsURL == "" || (vehicleData != nil && vehicleErr == nil)) &&
		(feedCfg.ServiceAlertsURL == "" || alertsUpdated)

	if !hasURLs {
		hasNewData = false
	}
	result.DataUpdated = hasNewData
	result.PollSucceeded = pollSucceeded

	// A stale vehicle skip already logged skipping_stale_vehicle_realtime_feed.
	// Do not also report that as a failed update when nothing else failed.
	skippedStaleVehiclesOnly := feedCfg.VehiclePositionsURL != "" &&
		vehicleData != nil && vehicleErr == nil && !vehiclesUpdated &&
		(feedCfg.TripUpdatesURL == "" || tripErr == nil) &&
		(feedCfg.ServiceAlertsURL == "" || alertErr == nil)

	// Logging based on partial vs total success
	if hasNewData {
		allSubFeedsUpdated := true
		if feedCfg.TripUpdatesURL != "" && !tripsUpdated {
			allSubFeedsUpdated = false
		}
		if feedCfg.VehiclePositionsURL != "" && !vehiclesUpdated {
			allSubFeedsUpdated = false
		}
		if feedCfg.ServiceAlertsURL != "" && !alertsUpdated {
			allSubFeedsUpdated = false
		}

		if allSubFeedsUpdated {
			logger.Debug("updated realtime feed successfully",
				slog.String("feed", feedID),
				slog.Int("trips", len(manager.feedTrips[feedID])),
				slog.Int("vehicles", len(manager.feedVehicles[feedID])),
				slog.Int("alerts", len(manager.feedAlerts[feedID])),
			)
		} else {
			// Fresh trips beside a stale vehicle header land here with
			// vehicle_positions_success false. That skip is not a fetch error.
			logger.Warn("realtime feed partially updated",
				slog.String("feed", feedID),
				slog.Bool("poll_succeeded", pollSucceeded),
				slog.Bool("trip_updates_configured", feedCfg.TripUpdatesURL != ""),
				slog.Bool("trip_updates_success", tripsUpdated),
				slog.Bool("vehicle_positions_configured", feedCfg.VehiclePositionsURL != ""),
				slog.Bool("vehicle_positions_success", vehiclesUpdated),
				slog.Bool("service_alerts_configured", feedCfg.ServiceAlertsURL != ""),
				slog.Bool("service_alerts_success", alertsUpdated),
			)
		}
	} else if !skippedStaleVehiclesOnly {
		logger.Error("realtime feed update failed",
			slog.String("feed", feedID),
			slog.Bool("poll_succeeded", pollSucceeded),
			slog.Bool("trip_updates_configured", feedCfg.TripUpdatesURL != ""),
			slog.Bool("trip_updates_error", tripErr != nil),
			slog.Bool("vehicle_positions_configured", feedCfg.VehiclePositionsURL != ""),
			slog.Bool("vehicle_positions_error", vehicleErr != nil),
			slog.Bool("service_alerts_configured", feedCfg.ServiceAlertsURL != ""),
			slog.Bool("service_alerts_error", alertErr != nil),
		)
	}

	manager.rebuildMergedRealtimeLocked()

	// Update timestamp within the same lock
	if hasNewData {
		manager.recordFeedUpdateLocked(feedID, time.Now())
	}

	// Stamp trip-updates success on its own clock, within the same lock. This
	// is the timestamp clearStaleTripUpdates ages when the sub-feed fails.
	if tripsUpdated {
		if manager.feedTripLastSuccess == nil {
			manager.feedTripLastSuccess = make(map[string]time.Time)
		}
		manager.feedTripLastSuccess[feedID] = time.Now()
	}

	// Stamp vehicle-positions success only when a payload was stored. A failed
	// fetch or a stale header leaves the stamp alone, so clearStaleVehicles
	// ages the vehicles out.
	if vehiclesUpdated {
		if manager.feedVehicleLastSuccess == nil {
			manager.feedVehicleLastSuccess = make(map[string]time.Time)
		}
		manager.feedVehicleLastSuccess[feedID] = time.Now()
	}

	return result
}

// dropTripsWithoutTripUpdate removes the trips go-gtfs makes up for vehicle and
// alert entities. Java builds records only from TripUpdate entities
// (GtfsRealtimeTripLibrary.java:315-347), and an empty trip here would read as
// a live update with no times.
func dropTripsWithoutTripUpdate(tripData *gtfs.Realtime) {
	tripData.Trips = slices.DeleteFunc(tripData.Trips, func(trip gtfs.Trip) bool {
		return !trip.IsEntityInMessage
	})
}

// maxPlausibleTimestampAge separates seconds from milliseconds: a value this far
// from now as seconds must be in another scale, as Java's ensureMillis assumes.
const maxPlausibleTimestampAge = 100 * 365 * 24 * time.Hour

// normalizeTripUpdateTimestamps gives each trip update the time of the record
// Java builds from it. Some feeds send milliseconds, and an update with no
// timestamp, or a zero one, takes the feed's header time
// (GtfsRealtimeTripLibrary.java:381-389, :532, :1106), so it can still expire when
// the feed freezes. With no header it takes the fetch time. It returns that feed
// time.
func normalizeTripUpdateTimestamps(tripData *gtfs.Realtime, fetchedAt time.Time) time.Time {
	feedTime := fetchedAt
	if tripData.CreatedAt.Unix() > 0 {
		feedTime = timestampInSeconds(tripData.CreatedAt, fetchedAt)
	}
	for i := range tripData.Trips {
		timestamp := tripData.Trips[i].Timestamp
		normalized := feedTime
		if timestamp != nil && timestamp.Unix() != 0 {
			normalized = timestampInSeconds(*timestamp, fetchedAt)
		}
		tripData.Trips[i].Timestamp = &normalized
	}
	return feedTime
}

// normalizeVehicleTimestamps corrects vehicle timestamps that a feed sent in
// milliseconds, as Java's ensureMillis does for vehicle positions too. Each
// vehicle gets a new pointer because the parsed feed may share the old one.
func normalizeVehicleTimestamps(vehicles []gtfs.Vehicle, fetchedAt time.Time) {
	for i := range vehicles {
		timestamp := vehicles[i].Timestamp
		if timestamp == nil {
			continue
		}
		normalized := timestampInSeconds(*timestamp, fetchedAt)
		vehicles[i].Timestamp = &normalized
	}
}

// timestampInSeconds corrects a time parsed from a millisecond value as seconds.
func timestampInSeconds(timestamp, now time.Time) time.Time {
	age := now.Sub(timestamp)
	if age > -maxPlausibleTimestampAge && age < maxPlausibleTimestampAge {
		return timestamp
	}
	return time.UnixMilli(timestamp.Unix()).In(timestamp.Location())
}

// tripUpdateSeen is when a trip update's timestamp first arrived.
type tripUpdateSeen struct {
	timestamp time.Time
	at        time.Time
}

func (manager *Manager) recordTripUpdatesSeenLocked(feedID string, trips []gtfs.Trip, feedTime time.Time) {
	if manager.feedTripUpdateSeen == nil {
		manager.feedTripUpdateSeen = make(map[string]map[string]tripUpdateSeen)
	}
	manager.feedTripUpdateSeen[feedID] = nextTripUpdatesSeen(manager.feedTripUpdateSeen[feedID], trips, feedTime)
}

// nextTripUpdatesSeen carries a trip's first-seen time forward until its update's
// timestamp changes. Java reprocesses a vehicle's record only when that timestamp
// advances, using the feed's time then (GtfsRealtimeSource.java:645, :742).
func nextTripUpdatesSeen(previous map[string]tripUpdateSeen, trips []gtfs.Trip, feedTime time.Time) map[string]tripUpdateSeen {
	seen := make(map[string]tripUpdateSeen, len(trips))
	for _, trip := range trips {
		if trip.ID.ID == "" || trip.Timestamp == nil {
			continue
		}
		if prior, ok := previous[trip.ID.ID]; ok && prior.timestamp.Equal(*trip.Timestamp) {
			seen[trip.ID.ID] = prior
			continue
		}
		seen[trip.ID.ID] = tripUpdateSeen{timestamp: *trip.Timestamp, at: feedTime}
	}
	return seen
}

func collectTripRouteIDs(routeIDSet map[string]struct{}, trips []gtfs.Trip) {
	for _, trip := range trips {
		if trip.ID.RouteID != "" {
			routeIDSet[trip.ID.RouteID] = struct{}{}
		}
	}
}

func collectVehicleRouteIDs(routeIDSet map[string]struct{}, vehicles []gtfs.Vehicle) {
	for _, v := range vehicles {
		if v.Trip != nil && v.Trip.ID.RouteID != "" {
			routeIDSet[v.Trip.ID.RouteID] = struct{}{}
		}
	}
}

func collectAlertRouteIDs(routeIDSet map[string]struct{}, alerts []gtfs.Alert) {
	for _, alert := range alerts {
		for _, entity := range alert.InformedEntities {
			if entity.RouteID != nil && *entity.RouteID != "" {
				routeIDSet[*entity.RouteID] = struct{}{}
			}
			if entity.TripID != nil && entity.TripID.RouteID != "" {
				routeIDSet[entity.TripID.RouteID] = struct{}{}
			}
		}
	}
}

// buildRouteAgencyMap resolves route ID to agency ID with batched GetRoutesByIDs
// queries. Routes missing from static data are omitted, matching a per-row miss.
// A statement failure is returned so the caller can leave the previous feed in
// place instead of storing an empty one.
func (manager *Manager) buildRouteAgencyMap(ctx context.Context, routeIDSet map[string]struct{}) (map[string]string, error) {
	if len(routeIDSet) == 0 {
		return map[string]string{}, nil
	}
	if manager.GtfsDB == nil {
		return nil, errors.New("gtfs database is not initialized")
	}

	routeIDs := make([]string, 0, len(routeIDSet))
	for id := range routeIDSet {
		routeIDs = append(routeIDs, id)
	}
	slices.Sort(routeIDs)

	routes, err := utils.QueryInBatches(ctx, routeIDs, manager.GtfsDB.Queries.GetRoutesByIDs)
	if err != nil {
		return nil, err
	}

	routeAgencyMap := make(map[string]string, len(routes))
	for _, route := range routes {
		routeAgencyMap[route.ID] = route.AgencyID
	}
	return routeAgencyMap, nil
}

// tripAgencyIDs resolves each trip's agency, keyed by trip ID, through its
// route. GTFS-RT route_id is optional, so a trip whose route ID is missing or
// unknown falls back to the route of the static trip with the same trip ID,
// which is returned too. Trips unknown by both IDs are left out.
func (manager *Manager) tripAgencyIDs(ctx context.Context, trips []gtfs.Trip, routeAgencyMap map[string]string) (map[string]string, map[string]staticTripRoute, error) {
	agencyByTripID := make(map[string]string, len(trips))
	var unresolvedTripIDs []string
	for _, trip := range trips {
		if agencyID, ok := routeAgencyMap[trip.ID.RouteID]; ok {
			agencyByTripID[trip.ID.ID] = agencyID
		} else {
			unresolvedTripIDs = append(unresolvedTripIDs, trip.ID.ID)
		}
	}

	routesByTripID, err := manager.staticTripRoutes(ctx, unresolvedTripIDs)
	if err != nil {
		return nil, nil, err
	}
	for tripID, route := range routesByTripID {
		agencyByTripID[tripID] = route.agencyID
	}
	return agencyByTripID, routesByTripID, nil
}

// tripAttribution is a feed update's trips with the agency of each.
type tripAttribution struct {
	// kept are the trips the feed's agency filter allows, or every trip of a
	// feed without agency-ids.
	kept []gtfs.Trip
	// unattributed are the trips of a feed with agency-ids that resolve to no
	// agency. The JSON API leaves them out; the export files them under the
	// feed's first agency.
	unattributed []gtfs.Trip
	// agencies maps trip ID to agency. Trips without one have no entry. It is
	// nil only when the attribution lookup failed.
	agencies map[string]string
}

// attributeTrips gives each trip of a feed update one agency: the agency of
// its route, else of its static trip's route, else, in a feed with
// agency-ids, the feed's first agency. A missing or unknown route_id is
// replaced by the static trip's route, as for vehicles (#1716). In a feed
// with agency-ids, trips of other agencies are dropped.
func (manager *Manager) attributeTrips(ctx context.Context, trips []gtfs.Trip, feedCfg RTFeedConfig) (tripAttribution, error) {
	routeIDs := make(map[string]struct{})
	collectTripRouteIDs(routeIDs, trips)
	routeAgencies, err := manager.buildRouteAgencyMap(ctx, routeIDs)
	if err != nil {
		return tripAttribution{}, err
	}
	agencyByTripID, routesByTripID, err := manager.tripAgencyIDs(ctx, trips, routeAgencies)
	if err != nil {
		return tripAttribution{}, err
	}
	trips = withStaticTripRoutes(trips, routesByTripID)

	allowed := manager.feedAgencyFilter[feedCfg.ID]
	if len(allowed) == 0 {
		return tripAttribution{kept: trips, agencies: agencyByTripID}, nil
	}
	kept, unattributed := filterTripsByAgency(trips, allowed, agencyByTripID)
	agencies := make(map[string]string, len(kept)+len(unattributed))
	for _, trip := range kept {
		agencies[trip.ID.ID] = agencyByTripID[trip.ID.ID]
	}
	for _, trip := range unattributed {
		agencies[trip.ID.ID] = feedCfg.AgencyIDs[0]
	}
	return tripAttribution{kept: kept, unattributed: unattributed, agencies: agencies}, nil
}

// withStaticTripRoutes returns the trips with each missing or unknown
// route_id replaced by the static trip's route, the same rule vehicles get
// in withRouteAgency (#1716). A trip whose route_id is known keeps it, and a
// trip absent from static data keeps its ingested route_id. The slice is
// copied first, because the parsed feed owns it.
func withStaticTripRoutes(trips []gtfs.Trip, routesByTripID map[string]staticTripRoute) []gtfs.Trip {
	filled := slices.Clone(trips)
	for i := range filled {
		route, ok := routesByTripID[filled[i].ID.ID]
		if ok && filled[i].ID.RouteID != route.routeID {
			filled[i].ID.RouteID = route.routeID
		}
	}
	return filled
}

// attributeFeedTrips runs attributeTrips for a feed update. When the lookup
// fails, a feed with agency-ids skips the update, as its agency filter does;
// a feed without them keeps its trips with no agencies. ok is false when the
// update must be skipped.
func (manager *Manager) attributeFeedTrips(ctx context.Context, logger *slog.Logger, feedCfg RTFeedConfig, trips []gtfs.Trip) (attribution tripAttribution, ok bool) {
	attribution, err := manager.attributeTrips(ctx, trips, feedCfg)
	if err == nil {
		return attribution, true
	}
	logging.LogError(logger, "Error resolving trip agencies", err,
		slog.String("feed", feedCfg.ID))
	keepUnattributed := len(manager.feedAgencyFilter[feedCfg.ID]) == 0
	return tripAttribution{kept: trips}, keepUnattributed
}

// storeFeedTrips replaces a feed's trips and their attribution, dated at the
// feed's header time, else now, the fetch time. Caller must hold
// realTimeMutex.
func (manager *Manager) storeFeedTrips(feedID string, trips tripAttribution, headerTime time.Time) {
	if manager.feedUnattributedTrips == nil {
		manager.feedUnattributedTrips = make(map[string][]gtfs.Trip)
	}
	if manager.feedTripAgency == nil {
		manager.feedTripAgency = make(map[string]map[string]string)
	}
	if manager.feedTripDataTime == nil {
		manager.feedTripDataTime = make(map[string]time.Time)
	}
	if isMissingHeaderTime(headerTime) {
		headerTime = time.Now()
	}
	agencies := trips.agencies
	if agencies == nil {
		// Each trip keeps its last known agency until a lookup succeeds, as
		// vehicles do.
		agencies = lastKnownTripAgencies(manager.feedTripAgency[feedID], trips.kept)
	}
	manager.feedTrips[feedID] = trips.kept
	manager.feedUnattributedTrips[feedID] = trips.unattributed
	manager.feedTripAgency[feedID] = agencies
	manager.feedTripDataTime[feedID] = headerTime
}

// lastKnownTripAgencies returns the previous agencies of the trips still in
// the feed.
func lastKnownTripAgencies(previous map[string]string, trips []gtfs.Trip) map[string]string {
	agencies := make(map[string]string, len(trips))
	for _, trip := range trips {
		if agencyID, ok := previous[trip.ID.ID]; ok {
			agencies[trip.ID.ID] = agencyID
		}
	}
	return agencies
}

// staticTripRoute is the route a static trip runs on, with that route's agency.
type staticTripRoute struct {
	routeID  string
	agencyID string
}

// staticTripRoutes looks up the route and agency of each static trip, keyed
// by trip ID. Trips missing from static data are left out.
func (manager *Manager) staticTripRoutes(ctx context.Context, tripIDs []string) (map[string]staticTripRoute, error) {
	routesByTripID := make(map[string]staticTripRoute, len(tripIDs))
	if len(tripIDs) == 0 {
		return routesByTripID, nil
	}
	if manager.GtfsDB == nil {
		return nil, errors.New("gtfs database is not initialized")
	}

	staticTrips, err := utils.QueryInBatches(ctx, tripIDs, manager.GtfsDB.Queries.GetTripsByIDs)
	if err != nil {
		return nil, err
	}
	staticRouteIDs := make(map[string]struct{}, len(staticTrips))
	for _, staticTrip := range staticTrips {
		staticRouteIDs[staticTrip.RouteID] = struct{}{}
	}
	staticRouteAgencies, err := manager.buildRouteAgencyMap(ctx, staticRouteIDs)
	if err != nil {
		return nil, err
	}
	for _, staticTrip := range staticTrips {
		if agencyID, ok := staticRouteAgencies[staticTrip.RouteID]; ok {
			routesByTripID[staticTrip.ID] = staticTripRoute{routeID: staticTrip.RouteID, agencyID: agencyID}
		}
	}
	return routesByTripID, nil
}

// attributeVehicles gives each vehicle of a feed update one agency: the
// agency of its trip's route, else the feed's first configured agency.
// Vehicles that resolve to neither are kept without one. A missing route_id
// is filled from the static trip. Vehicles without an ID are dropped, because
// retention can't key them. In a feed with agency-ids, vehicles on another
// agency's route are dropped too.
func (manager *Manager) attributeVehicles(ctx context.Context, vehicles []gtfs.Vehicle, feedCfg RTFeedConfig) ([]gtfs.Vehicle, map[vehicleKey]string, error) {
	routeIDs := make(map[string]struct{})
	collectVehicleRouteIDs(routeIDs, vehicles)
	routeAgencies, err := manager.buildRouteAgencyMap(ctx, routeIDs)
	if err != nil {
		return nil, nil, err
	}
	routesByTripID, err := manager.staticTripRoutes(ctx, unresolvedVehicleTripIDs(vehicles, routeAgencies))
	if err != nil {
		return nil, nil, err
	}

	fallbackAgencyID := ""
	if len(feedCfg.AgencyIDs) > 0 {
		fallbackAgencyID = feedCfg.AgencyIDs[0]
	}
	allowed := manager.feedAgencyFilter[feedCfg.ID]

	kept := make([]gtfs.Vehicle, 0, len(vehicles))
	agencies := make(map[vehicleKey]string, len(vehicles))
	for _, vehicle := range vehicles {
		if vehicle.ID == nil {
			continue
		}
		vehicle, agencyID := withRouteAgency(vehicle, routeAgencies, routesByTripID)
		if len(allowed) > 0 && belongsToOtherAgency(agencyID, allowed) {
			continue
		}
		if agencyID == "" {
			agencyID = fallbackAgencyID
		}
		kept = append(kept, vehicle)
		if agencyID != "" {
			agencies[newVehicleKey(vehicle.ID)] = agencyID
		}
	}
	return kept, agencies, nil
}

// attributeFeedVehicles runs attributeVehicles for a feed update. When the
// lookup fails, a feed with agency-ids skips the update, as its agency filter
// does; a feed without them keeps its vehicles with nil agencies, so they
// keep their previous attribution. ok is false when the update must be
// skipped.
func (manager *Manager) attributeFeedVehicles(ctx context.Context, logger *slog.Logger, feedCfg RTFeedConfig, vehicles []gtfs.Vehicle) (kept []gtfs.Vehicle, agencies map[vehicleKey]string, ok bool) {
	kept, agencies, err := manager.attributeVehicles(ctx, vehicles, feedCfg)
	if err == nil {
		return kept, agencies, true
	}
	logging.LogError(logger, "Error resolving vehicle agencies", err,
		slog.String("feed", feedCfg.ID))
	keepUnattributed := len(manager.feedAgencyFilter[feedCfg.ID]) == 0
	return vehicles, nil, keepUnattributed
}

// recordVehicleDataTime stores when a feed's vehicle data was produced: its
// header timestamp, else now, the fetch time.
func (manager *Manager) recordVehicleDataTime(feedID string, headerTime time.Time) {
	if manager.feedVehicleDataTime == nil {
		manager.feedVehicleDataTime = make(map[string]time.Time)
	}
	if isMissingHeaderTime(headerTime) {
		headerTime = time.Now()
	}
	manager.feedVehicleDataTime[feedID] = headerTime
}

// isMissingHeaderTime reports whether a feed header carried no usable
// timestamp. go-gtfs maps an explicit timestamp of 0 to the Unix epoch rather
// than the zero time.Time, so both count as missing.
func isMissingHeaderTime(headerTime time.Time) bool {
	return headerTime.IsZero() || headerTime.Unix() == 0
}

// copyVehicleAgency carries a vehicle's agency, if it has one, from src to dst.
func copyVehicleAgency(dst, src map[vehicleKey]string, key vehicleKey) {
	if agencyID, ok := src[key]; ok {
		dst[key] = agencyID
	}
}

// belongsToOtherAgency reports whether a vehicle in a feed with agency-ids
// runs for an agency outside allowed. A vehicle whose route resolves to no
// agency doesn't, so it falls back to the feed's first agency.
func belongsToOtherAgency(agencyID string, allowed map[string]bool) bool {
	return agencyID != "" && !allowed[agencyID]
}

// unresolvedVehicleTripIDs lists the trip IDs of vehicles whose route_id is
// missing or unknown, for the static trip lookup.
func unresolvedVehicleTripIDs(vehicles []gtfs.Vehicle, routeAgencies map[string]string) []string {
	var tripIDs []string
	for _, vehicle := range vehicles {
		if vehicle.Trip == nil || vehicle.Trip.ID.ID == "" {
			continue
		}
		if _, ok := routeAgencies[vehicle.Trip.ID.RouteID]; !ok {
			tripIDs = append(tripIDs, vehicle.Trip.ID.ID)
		}
	}
	return tripIDs
}

// withRouteAgency returns the agency of the vehicle's trip route, or "" when
// it has none, and the vehicle with a missing or unknown route_id replaced by
// the static trip's route. The trip is copied first, because the parsed feed
// may share it.
func withRouteAgency(vehicle gtfs.Vehicle, routeAgencies map[string]string, routesByTripID map[string]staticTripRoute) (gtfs.Vehicle, string) {
	if vehicle.Trip == nil {
		return vehicle, ""
	}
	if agencyID, ok := routeAgencies[vehicle.Trip.ID.RouteID]; ok {
		return vehicle, agencyID
	}
	staticRoute, ok := routesByTripID[vehicle.Trip.ID.ID]
	if !ok {
		return vehicle, ""
	}
	trip := *vehicle.Trip
	trip.ID.RouteID = staticRoute.routeID
	vehicle.Trip = &trip
	return vehicle, staticRoute.agencyID
}

// filterTripsByAgency returns the trips that belong to one of the allowed
// agencies, plus, separately, the trips that can't be resolved to any agency
// (absent from agencyByTripID; see tripAgencyIDs). Trips of other agencies
// are dropped from both.
func filterTripsByAgency(trips []gtfs.Trip, allowed map[string]bool, agencyByTripID map[string]string) (filtered, unattributed []gtfs.Trip) {
	filtered = make([]gtfs.Trip, 0, len(trips))
	for _, trip := range trips {
		agencyID, resolved := agencyByTripID[trip.ID.ID]
		if !resolved {
			unattributed = append(unattributed, trip)
			continue
		}
		if allowed[agencyID] {
			filtered = append(filtered, trip)
		}
	}
	return filtered, unattributed
}

// filterAlertsByAgency returns only alerts referencing an allowed agency.
func filterAlertsByAgency(alerts []gtfs.Alert, allowed map[string]bool, routeAgencyMap map[string]string) []gtfs.Alert {
	filtered := make([]gtfs.Alert, 0, len(alerts))
	for _, alert := range alerts {
		if alertMatchesAgency(alert, allowed, routeAgencyMap) {
			filtered = append(filtered, alert)
		}
	}
	return filtered
}

func alertMatchesAgency(alert gtfs.Alert, allowed map[string]bool, routeAgencyMap map[string]string) bool {
	// Stop-only InformedEntities are not resolved to agencies, so an alert
	// that names only stop IDs is dropped while agency filtering is active.
	for _, entity := range alert.InformedEntities {
		if informedEntityMatchesAgency(entity, allowed, routeAgencyMap) {
			return true
		}
	}
	return false
}

func informedEntityMatchesAgency(entity gtfs.AlertInformedEntity, allowed map[string]bool, routeAgencyMap map[string]string) bool {
	if entity.AgencyID != nil && allowed[*entity.AgencyID] {
		return true
	}
	if entity.RouteID != nil && routeBelongsToAllowedAgency(*entity.RouteID, allowed, routeAgencyMap) {
		return true
	}
	if entity.TripID != nil && routeBelongsToAllowedAgency(entity.TripID.RouteID, allowed, routeAgencyMap) {
		return true
	}
	return false
}

func routeBelongsToAllowedAgency(routeID string, allowed map[string]bool, routeAgencyMap map[string]string) bool {
	if routeID == "" {
		return false
	}
	agencyID, ok := routeAgencyMap[routeID]
	return ok && allowed[agencyID]
}

type vehicleIndices struct {
	allVehicles              []gtfs.Vehicle
	vehicleLookupByTrip      map[string]int
	vehicleLookupByVehicle   map[agencyVehicleKey]int
	duplicatedVehicleByRoute map[string][]gtfs.Vehicle
	vehiclesByRoute          map[string][]gtfs.Vehicle
}

func (manager *Manager) buildVehicleIndices(vehicleFeedIDs []string, totalVehicles int, tripLookup map[string]int, allTrips []gtfs.Trip) vehicleIndices {
	indices := vehicleIndices{
		allVehicles:              make([]gtfs.Vehicle, 0, totalVehicles),
		vehicleLookupByTrip:      make(map[string]int, totalVehicles),
		vehicleLookupByVehicle:   make(map[agencyVehicleKey]int, totalVehicles),
		duplicatedVehicleByRoute: make(map[string][]gtfs.Vehicle),
		vehiclesByRoute:          make(map[string][]gtfs.Vehicle),
	}

	for _, feedID := range vehicleFeedIDs {
		agencyMap := manager.feedVehicleAgency[feedID]
		for _, vehicle := range manager.feedVehicles[feedID] {
			indices.indexVehicle(vehicle, agencyMap, tripLookup, allTrips)
		}
	}
	return indices
}

func (indices *vehicleIndices) indexVehicle(vehicle gtfs.Vehicle, agencyMap map[vehicleKey]string, tripLookup map[string]int, allTrips []gtfs.Trip) {
	indices.allVehicles = append(indices.allVehicles, vehicle)
	i := len(indices.allVehicles) - 1

	if vehicle.Trip != nil {
		if tripID := vehicle.Trip.ID.ID; tripID != "" {
			indices.vehicleLookupByTrip[tripID] = i
		}
		if routeID := vehicle.Trip.ID.RouteID; routeID != "" {
			indices.vehiclesByRoute[routeID] = append(indices.vehiclesByRoute[routeID], vehicle)
		}
	}

	if vehicle.ID != nil && vehicle.ID.ID != "" {
		agencyID := agencyMap[newVehicleKey(vehicle.ID)]
		indices.vehicleLookupByVehicle[agencyVehicleKey{agencyID: agencyID, vehicleID: vehicle.ID.ID}] = i
	}

	indices.indexDuplicatedVehicle(vehicle, tripLookup, allTrips)
}

func (indices *vehicleIndices) indexDuplicatedVehicle(vehicle gtfs.Vehicle, tripLookup map[string]int, allTrips []gtfs.Trip) {
	if vehicle.Trip == nil || vehicle.Trip.ID.ScheduleRelationship != gtfsrt.TripDescriptor_DUPLICATED {
		return
	}
	routeID := vehicle.Trip.ID.RouteID
	// Some feeds omit route_id in VehiclePosition trip descriptors.
	// Fall back to the corresponding TripUpdate to resolve the route.
	if routeID == "" && vehicle.Trip.ID.ID != "" {
		if index, exists := tripLookup[vehicle.Trip.ID.ID]; exists {
			routeID = allTrips[index].ID.RouteID
		}
	}
	if routeID != "" {
		indices.duplicatedVehicleByRoute[routeID] = append(indices.duplicatedVehicleByRoute[routeID], vehicle)
	}
}

// alertEntitySeen dedups one alert across its informed entities. The maps are
// per alert, so the caller creates them and passes the same pointer for every
// entity of that alert.
type alertEntitySeen struct {
	trip      map[string]bool
	route     map[string]bool
	agency    map[string]bool
	stop      map[string]bool
	routeStop map[routeStopKey]bool
	tripStop  map[tripStopKey]bool
}

// appendAlertOnce records feedAlert under key in bucket the first time that
// key appears for the current alert. Later entities that reuse the key are
// skipped so the same alert is not appended twice.
func appendAlertOnce[K comparable](bucket map[K][]FeedAlert, seen map[K]bool, key K, feedAlert FeedAlert) {
	if seen[key] {
		return
	}
	seen[key] = true
	bucket[key] = append(bucket[key], feedAlert)
}

// indexTripAlertEntity files trip-scoped selectors. Trip+stop is stop-specific
// for that trip (Java's AffectsTripKeyFactory skips it). A trip with no stop
// stays trip-wide, including an empty trip_id under byTrip[""].
func indexTripAlertEntity(idx *alertIndex, feedAlert FeedAlert, entity gtfs.AlertInformedEntity, seen *alertEntitySeen) {
	hasTripID := entity.TripID != nil && entity.TripID.ID != ""
	if hasTripID && entity.StopID != nil {
		appendAlertOnce(idx.byTripStop, seen.tripStop, tripStopKey{tripID: entity.TripID.ID, stopID: *entity.StopID}, feedAlert)
		return
	}
	if entity.TripID != nil && entity.StopID == nil {
		appendAlertOnce(idx.byTrip, seen.trip, entity.TripID.ID, feedAlert)
	}
}

// isAgencyWideAlert reports an agency-only entity. {agencyId+stopId} is
// stop-specific and filed in byStop, matching AffectsAgencyKeyFactory.
func isAgencyWideAlert(entity gtfs.AlertInformedEntity) bool {
	return entity.AgencyID != nil &&
		entity.RouteID == nil &&
		entity.TripID == nil &&
		entity.StopID == nil
}

// isStopOnlyAlert reports a pure stop or agency+stop selector. A Trip
// descriptor with an empty trip_id still names the stop, so it stays in byStop
// instead of an unreadable byTripStop key.
func isStopOnlyAlert(entity gtfs.AlertInformedEntity) bool {
	if entity.StopID == nil {
		return false
	}
	unresolvedTrip := entity.TripID != nil && entity.TripID.ID == ""
	return unresolvedTrip || (entity.RouteID == nil && entity.TripID == nil)
}

// indexAlertEntity files one informed entity into the alert index. A trip_id is
// the only trip key arrivals look up. go-gtfs also keeps a Trip descriptor with
// an empty ID when route, direction, and start time/date identify a trip;
// Maglev does not resolve those, so they stay in byStop instead of byTripStop.
func indexAlertEntity(idx *alertIndex, feedAlert FeedAlert, entity gtfs.AlertInformedEntity, seen *alertEntitySeen) {
	indexTripAlertEntity(idx, feedAlert, entity, seen)
	// Route-wide only when there is no stop or trip restriction. Route+stop
	// (no trip) goes to byRouteStop; Java's AffectsRouteKeyFactory skips it.
	if entity.RouteID != nil && entity.StopID == nil && entity.TripID == nil {
		appendAlertOnce(idx.byRoute, seen.route, *entity.RouteID, feedAlert)
	}
	if entity.RouteID != nil && entity.StopID != nil && entity.TripID == nil {
		appendAlertOnce(idx.byRouteStop, seen.routeStop, routeStopKey{routeID: *entity.RouteID, stopID: *entity.StopID}, feedAlert)
	}
	if isAgencyWideAlert(entity) {
		appendAlertOnce(idx.byAgency, seen.agency, *entity.AgencyID, feedAlert)
	}
	if isStopOnlyAlert(entity) {
		appendAlertOnce(idx.byStop, seen.stop, *entity.StopID, feedAlert)
	}
}

func (manager *Manager) rebuildMergedRealtimeLocked() {
	builtAt := time.Now()
	previous := manager.mergedRealtime()
	alertsSince := previous.alertsSince
	if alertsSince.IsZero() {
		alertsSince = builtAt
	}
	feedIDs := make([]string, 0, len(manager.feedTrips))
	totalTrips := 0
	for id, trips := range manager.feedTrips {
		feedIDs = append(feedIDs, id)
		totalTrips += len(trips)
	}
	slices.Sort(feedIDs)

	allTrips := make([]gtfs.Trip, 0, totalTrips)
	for _, id := range feedIDs {
		allTrips = append(allTrips, manager.feedTrips[id]...)
	}

	vehicleFeedIDs := make([]string, 0, len(manager.feedVehicles))
	totalVehicles := 0
	for id, vehicles := range manager.feedVehicles {
		vehicleFeedIDs = append(vehicleFeedIDs, id)
		totalVehicles += len(vehicles)
	}
	slices.Sort(vehicleFeedIDs)

	// Writes the released copies back to feedVehicles, so a trip stays released
	// after the vehicle that took it drops out.
	manager.releaseTripsTakenAcrossFeeds(vehicleFeedIDs)

	alertFeedIDs := make([]string, 0, len(manager.feedAlerts))
	for id := range manager.feedAlerts {
		alertFeedIDs = append(alertFeedIDs, id)
	}
	slices.Sort(alertFeedIDs)

	tripLookup := make(map[string]int, len(allTrips))
	for i, trip := range allTrips {
		if trip.ID.ID != "" {
			tripLookup[trip.ID.ID] = i
		}
	}

	tripUpdateSeenAt := make(map[string]time.Time, len(allTrips))
	for _, id := range feedIDs {
		for tripID, seen := range manager.feedTripUpdateSeen[id] {
			tripUpdateSeenAt[tripID] = seen.at
		}
	}

	vehicleIndex := manager.buildVehicleIndices(vehicleFeedIDs, totalVehicles, tripLookup, allTrips)

	idx := alertIndex{
		byTrip:      make(map[string][]FeedAlert),
		byRoute:     make(map[string][]FeedAlert),
		byAgency:    make(map[string][]FeedAlert),
		byStop:      make(map[string][]FeedAlert),
		byRouteStop: make(map[routeStopKey][]FeedAlert),
		byTripStop:  make(map[tripStopKey][]FeedAlert),
	}
	for _, id := range alertFeedIDs {
		for _, alert := range manager.feedAlerts[id] {
			if alert.InformedEntities == nil || alert.ID == "" {
				continue
			}
			feedAlert := FeedAlert{
				Alert:        alert,
				FeedAgencyID: manager.config.firstAgencyForFeed(id),
				CreatedAt:    manager.feedAlertCreatedAt[id][alert.ID],
			}
			idx.all = append(idx.all, feedAlert)
			// Per-alert per-bucket dedup: prevents the same alert from being appended
			// to the same bucket more than once when it has multiple InformedEntities
			// referencing the same key (e.g. two entities both pointing to stop "S1").
			// Capacity is set to the entity count so the map never needs to grow.
			n := len(alert.InformedEntities)
			seen := &alertEntitySeen{
				trip:      make(map[string]bool, n),
				route:     make(map[string]bool, n),
				agency:    make(map[string]bool, n),
				stop:      make(map[string]bool, n),
				routeStop: make(map[routeStopKey]bool, n),
				tripStop:  make(map[tripStopKey]bool, n),
			}
			for _, entity := range alert.InformedEntities {
				indexAlertEntity(&idx, feedAlert, entity, seen)
			}
		}
	}

	manager.merged.Store(&mergedRealtime{
		trips:                    allTrips,
		vehicles:                 vehicleIndex.allVehicles,
		liveVehicles:             manager.liveVehicles(vehicleFeedIDs),
		tripLookup:               tripLookup,
		tripUpdateSeenAt:         tripUpdateSeenAt,
		vehicleLookupByTrip:      vehicleIndex.vehicleLookupByTrip,
		vehicleLookupByVehicle:   vehicleIndex.vehicleLookupByVehicle,
		duplicatedVehicleByRoute: vehicleIndex.duplicatedVehicleByRoute,
		vehiclesByRoute:          vehicleIndex.vehiclesByRoute,
		vehiclePositionsByAgency: manager.buildVehiclePositionsByAgency(vehicleFeedIDs, builtAt),
		alerts:                   idx,
		alertFeedsByAgency:       manager.buildAlertFeedsByAgency(alertFeedIDs, previous, builtAt),
		tripUpdatesByAgency:      manager.buildTripUpdatesByAgency(feedIDs, builtAt),
		alertsSince:              alertsSince,
		builtAt:                  builtAt,
	})
}

// calculateBackoff computes the next polling interval using exponential backoff with jitter
func calculateBackoff(baseInterval time.Duration, consecutiveErrors int, maxInterval time.Duration) time.Duration {
	// Cap the consecutive errors at 5 to prevent the multiplier from exceeding 32x
	// We use an if-statement here because a package-level float64 min() shadows the Go built-in min()
	exponent := consecutiveErrors
	if exponent > 5 {
		exponent = 5
	}

	// Exponential scale: 2, 4, 8, 16, 32
	backoffMultiplier := 1 << exponent
	nextInterval := time.Duration(float64(baseInterval) * float64(backoffMultiplier))
	if nextInterval > maxInterval {
		nextInterval = maxInterval
	}

	// +/- 10% Jitter prevents thundering herd behavior across failing feeds
	jitter := time.Duration((rand.Float64() - 0.5) * 0.2 * float64(nextInterval))
	return nextInterval + jitter
}

// recordFeedPollMetrics records polling liveness and failed attempts separately
// from the timestamp of the last accepted data update.
func (manager *Manager) recordFeedPollMetrics(feedID string, duration time.Duration, completedAt time.Time, result feedUpdateResult) {
	if manager.Metrics == nil {
		return
	}

	manager.Metrics.FeedFetchDuration.WithLabelValues(feedID).Observe(duration.Seconds())
	manager.Metrics.FeedLastPollTime.WithLabelValues(feedID).Set(float64(completedAt.Unix()))
	if result.DataUpdated {
		manager.Metrics.FeedLastSuccessfulFetchTime.WithLabelValues(feedID).Set(float64(completedAt.Unix()))
	}
	if !result.PollSucceeded {
		manager.Metrics.FeedPollErrorsTotal.WithLabelValues(feedID).Inc()
	}
	for subFeed, succeeded := range result.SubFeedFetches {
		if succeeded {
			manager.Metrics.FeedSubFeedLastSuccessfulFetchTime.WithLabelValues(feedID, subFeed).Set(float64(completedAt.Unix()))
		} else {
			manager.Metrics.FeedSubFeedPollErrorsTotal.WithLabelValues(feedID, subFeed).Inc()
		}
	}
	for subFeed, sourceTime := range result.DataUpdateTimes {
		manager.Metrics.FeedLastDataUpdateTime.WithLabelValues(feedID, subFeed).Set(float64(sourceTime.Unix()))
	}
	// Ensure the consecutive-error series exists from the first poll.
	_ = manager.Metrics.FeedConsecutiveErrors.WithLabelValues(feedID)
}

type feedPollState struct {
	baseInterval        time.Duration
	maxInterval         time.Duration
	consecutiveErrors   int
	lastSuccessfulFetch time.Time
	feedCleared         bool // Track if data has already been cleared for this failure cycle
}

// pollFeed runs the polling loop for a single feed. Each feed gets its own
// goroutine with exponential backoff on errors, reporting to prometheus metrics.
func (manager *Manager) pollFeed(workerCtx context.Context, feedCfg RTFeedConfig) {
	defer manager.wg.Done()

	if feedCfg.RefreshInterval <= 0 {
		feedCfg.RefreshInterval = 30
	}

	logger := slog.Default().With(slog.String("component", "gtfs_realtime_updater"))
	baseInterval := time.Duration(feedCfg.RefreshInterval) * time.Second
	state := &feedPollState{
		baseInterval: baseInterval,
		maxInterval:  5 * time.Minute,
		// Preserve the existing startup grace period before stale-data clearing.
		lastSuccessfulFetch: time.Now(),
	}

	logging.LogOperation(logger, "started_realtime_feed_poller",
		slog.String("feed", feedCfg.ID),
		slog.Float64("interval_ms", float64(baseInterval)/float64(time.Millisecond)),
		slog.String("tripUpdatesURL", appconf.RedactURL(feedCfg.TripUpdatesURL)),
		slog.String("vehiclePositionsURL", appconf.RedactURL(feedCfg.VehiclePositionsURL)),
		slog.String("serviceAlertsURL", appconf.RedactURL(feedCfg.ServiceAlertsURL)),
	)

	// Use a Timer instead of Ticker to dynamically control intervals (backoff/jitter)
	timer := time.NewTimer(baseInterval) // Wait one interval before first poll (prevent double fetch)
	defer timer.Stop()

	for {
		select {
		case <-manager.shutdownChan:
			logging.LogOperation(logger, "shutting_down_realtime_feed_poller",
				slog.String("feed", feedCfg.ID))
			return
		case <-timer.C:
			timer.Reset(manager.pollFeedTick(workerCtx, feedCfg, logger, state))
		}
	}
}

func (manager *Manager) pollFeedTick(workerCtx context.Context, feedCfg RTFeedConfig, logger *slog.Logger, state *feedPollState) time.Duration {
	start := time.Now()

	ctx, cancel := context.WithTimeout(workerCtx, 15*time.Second)
	defer cancel()
	ctx = logging.WithLogger(ctx, logger)

	logging.LogOperation(logger, "updating_gtfs_realtime_data",
		slog.String("feed", feedCfg.ID))

	result := manager.updateFeedRealtimeWithStatus(ctx, feedCfg)
	duration := time.Since(start)
	completedAt := time.Now()

	if result.DataUpdated && manager.clearStaleTripUpdates(feedCfg.ID) {
		logger.Warn("trip updates stale beyond threshold while sibling sub-feeds succeed, clearing trip data",
			slog.String("feed", feedCfg.ID))
	}
	if manager.clearStaleVehicles(feedCfg.ID) {
		logger.Warn("vehicle positions stale beyond threshold, clearing vehicle data",
			slog.String("feed", feedCfg.ID))
	}

	manager.recordFeedPollMetrics(feedCfg.ID, duration, completedAt, result)

	if result.DataUpdated {
		return manager.recordPollSuccess(feedCfg.ID, state)
	}
	return manager.recordPollFailure(feedCfg.ID, logger, state)
}

func (manager *Manager) recordPollSuccess(feedID string, state *feedPollState) time.Duration {
	state.consecutiveErrors = 0
	state.lastSuccessfulFetch = time.Now()
	state.feedCleared = false

	if manager.Metrics != nil {
		manager.Metrics.FeedLastSuccessfulFetchTime.WithLabelValues(feedID).Set(float64(state.lastSuccessfulFetch.Unix()))
		manager.Metrics.FeedConsecutiveErrors.WithLabelValues(feedID).Set(0)
	}

	return state.baseInterval
}

func (manager *Manager) recordPollFailure(feedID string, logger *slog.Logger, state *feedPollState) time.Duration {
	state.consecutiveErrors++

	if manager.Metrics != nil {
		manager.Metrics.FeedConsecutiveErrors.WithLabelValues(feedID).Set(float64(state.consecutiveErrors))
	}

	// Preserve the existing stale-data cleanup policy for sustained polling failures.
	staleness := time.Since(state.lastSuccessfulFetch)
	if staleness > staleFeedThreshold && !state.feedCleared {
		logger.Warn("feed data is stale due to consecutive polling failures, clearing",
			slog.String("feed", feedID),
			slog.Float64("staleness_ms", float64(staleness)/float64(time.Millisecond)))
		manager.clearFeedData(feedID)
		state.feedCleared = true
	}

	nextInterval := calculateBackoff(state.baseInterval, state.consecutiveErrors, state.maxInterval)
	logger.Warn("feed polling failed, applying backoff",
		slog.String("feed", feedID),
		slog.Int("consecutive_errors", state.consecutiveErrors),
		slog.Float64("next_interval_ms", float64(nextInterval)/float64(time.Millisecond)))
	return nextInterval
}

// GetAlertsForRoute returns alerts matching the given route ID.
func (manager *Manager) GetAlertsForRoute(routeID string) []FeedAlert {
	return manager.GetAlertsByIDs("", routeID, "")
}
