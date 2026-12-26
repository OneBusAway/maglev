package gtfs

import (
	"context"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/nulls"
)

func (m *Manager) MockAddAgency(id, name string) {
	ctx := context.Background()
	// If the agency already exists preserve it so
	// real fields like Timezone are not clobbered.
	if _, err := m.GtfsDB.Queries.GetAgency(ctx, id); err == nil {
		return
	}
	_, _ = m.GtfsDB.Queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID:       id,
		Name:     name,
		Url:      "",
		Timezone: "",
	})
}

func (m *Manager) MockAddRoute(id, agencyID, name string) {
	ctx := context.Background()
	if _, err := m.GtfsDB.Queries.GetRoute(ctx, id); err == nil {
		return
	}
	_, _ = m.GtfsDB.Queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID:        id,
		AgencyID:  agencyID,
		ShortName: nulls.String(name),
	})
}

// mockVehicleLookupKey attributes mock vehicles to a known route's agency,
// matching ingestion rather than relying on an unattributed lookup fallback.
func (m *Manager) mockVehicleLookupKey(vehicleID, routeID string) agencyVehicleKey {
	key := agencyVehicleKey{vehicleID: vehicleID}
	if m.GtfsDB != nil {
		if route, err := m.GtfsDB.Queries.GetRoute(context.Background(), routeID); err == nil {
			key.agencyID = route.AgencyID
		}
	}
	return key
}

func (m *Manager) MockAddVehicle(vehicleID, tripID, routeID string) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	merged := m.mergedRealtime().clone()
	for _, v := range merged.vehicles {
		if v.ID != nil && v.ID.ID == vehicleID {
			return
		}
	}
	now := time.Now()
	v := gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: vehicleID},
		Timestamp: &now,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{
				ID:      tripID,
				RouteID: routeID,
			},
		},
	}
	merged.vehicles = append(merged.vehicles, v)
	merged.liveVehicles = append(merged.liveVehicles, v)

	idx := len(merged.vehicles) - 1
	merged.vehicleLookupByVehicle[m.mockVehicleLookupKey(vehicleID, routeID)] = idx
	if tripID != "" {
		merged.vehicleLookupByTrip[tripID] = idx
	}
	if routeID != "" {
		merged.vehiclesByRoute[routeID] = append(merged.vehiclesByRoute[routeID], v)
	}

	m.merged.Store(merged)
}

type MockVehicleOptions struct {
	Position             *gtfs.Position
	CurrentStopSequence  *uint32
	StopID               *string
	CurrentStatus        *gtfs.CurrentStatus
	OccupancyStatus      *gtfs.OccupancyStatus
	ScheduleRelationship gtfs.TripScheduleRelationship // ScheduleRelationship sets the vehicle's trip descriptor schedule relationship (e.g. CANCELED); defaults to SCHEDULED.
	NoTrip               bool                          // NoTrip creates a vehicle with Trip == nil, simulating a GTFS-RT vehicle with no current trip assignment, which VehiclesForAgencyID filters out.
	NoID                 bool                          // NoID creates a vehicle with ID == nil, simulating a GTFS-RT vehicle that omits the vehicle descriptor.
	NoTimestamp          bool                          // NoTimestamp creates a vehicle with Timestamp == nil, simulating a GTFS-RT vehicle with no update time.
	Timestamp            *time.Time                    // Timestamp overrides the vehicle's last-update time; defaults to time.Now() when nil.
}

func (m *Manager) MockAddVehicleWithOptions(vehicleID, tripID, routeID string, opts MockVehicleOptions) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	for _, v := range m.mergedRealtime().vehicles {
		if v.ID != nil && v.ID.ID == vehicleID {
			return
		}
	}
	now := time.Now()
	if opts.Timestamp != nil {
		now = *opts.Timestamp
	}

	var trip *gtfs.Trip
	if !opts.NoTrip {
		trip = &gtfs.Trip{
			ID: gtfs.TripID{
				ID:                   tripID,
				RouteID:              routeID,
				ScheduleRelationship: opts.ScheduleRelationship,
			},
		}
	}

	var vehicleIDPtr *gtfs.VehicleID
	if !opts.NoID {
		vehicleIDPtr = &gtfs.VehicleID{ID: vehicleID}
	}

	var timestamp *time.Time
	if !opts.NoTimestamp {
		timestamp = &now
	}

	v := gtfs.Vehicle{
		ID:                  vehicleIDPtr,
		Timestamp:           timestamp,
		Trip:                trip,
		Position:            opts.Position,
		CurrentStopSequence: opts.CurrentStopSequence,
		StopID:              opts.StopID,
		CurrentStatus:       opts.CurrentStatus,
		OccupancyStatus:     opts.OccupancyStatus,
	}
	merged := m.mergedRealtime().clone()
	merged.vehicles = append(merged.vehicles, v)
	merged.liveVehicles = append(merged.liveVehicles, v)

	idx := len(merged.vehicles) - 1
	if vehicleID != "" && !opts.NoID {
		merged.vehicleLookupByVehicle[m.mockVehicleLookupKey(vehicleID, routeID)] = idx
	}
	if tripID != "" && !opts.NoTrip {
		merged.vehicleLookupByTrip[tripID] = idx
	}
	if !opts.NoTrip && routeID != "" {
		merged.vehiclesByRoute[routeID] = append(merged.vehiclesByRoute[routeID], v)
	}

	m.merged.Store(merged)
}

func (m *Manager) MockAddTrip(tripID, agencyID, routeID string) {
	ctx := context.Background()
	_, _ = m.GtfsDB.Queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        tripID,
		RouteID:   routeID,
		ServiceID: "",
	})
}

// MockAddDuplicatedVehicle adds a real-time vehicle carrying a DUPLICATED trip
// descriptor for the given route, filing it into both the merged vehicle list
// and the per-route duplicated-vehicle index (mirroring
// rebuildMergedRealtimeLocked) so GetDuplicatedVehiclesForRoute picks it up.
func (m *Manager) MockAddDuplicatedVehicle(vehicleID, tripID, routeID string, opts MockVehicleOptions) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	merged := m.mergedRealtime().clone()
	for _, v := range merged.vehicles {
		if v.ID != nil && v.ID.ID == vehicleID {
			return
		}
	}
	now := time.Now()
	if opts.Timestamp != nil {
		now = *opts.Timestamp
	}

	v := gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: vehicleID},
		Timestamp: &now,
		Trip: &gtfs.Trip{
			ID: gtfs.TripID{
				ID:                   tripID,
				RouteID:              routeID,
				ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
			},
		},
	}
	merged.vehicles = append(merged.vehicles, v)
	merged.liveVehicles = append(merged.liveVehicles, v)
	idx := len(merged.vehicles) - 1
	if vehicleID != "" {
		merged.vehicleLookupByVehicle[m.mockVehicleLookupKey(vehicleID, routeID)] = idx
	}
	if tripID != "" {
		merged.vehicleLookupByTrip[tripID] = idx
	}
	if routeID != "" {
		merged.duplicatedVehicleByRoute[routeID] = append(merged.duplicatedVehicleByRoute[routeID], v)
		merged.vehiclesByRoute[routeID] = append(merged.vehiclesByRoute[routeID], v)
	}
	m.merged.Store(merged)
}

func (m *Manager) MockAddTripUpdate(tripID string, delay *time.Duration, stopTimeUpdates []gtfs.StopTimeUpdate) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	trip := gtfs.Trip{
		ID:                gtfs.TripID{ID: tripID},
		Delay:             delay,
		StopTimeUpdates:   stopTimeUpdates,
		IsEntityInMessage: true,
	}
	merged := m.mergedRealtime().clone()
	merged.trips = append(merged.trips, trip)
	merged.tripLookup[tripID] = len(merged.trips) - 1
	m.merged.Store(merged)
}

// MockAddFullTripUpdate adds a trip update carrying fields MockAddTripUpdate
// cannot set, such as its timestamp and vehicle descriptor. Like ingestion, it
// keeps the trip only as a trip update entity.
func (m *Manager) MockAddFullTripUpdate(trip gtfs.Trip) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	trip.IsEntityInMessage = true

	merged := m.mergedRealtime().clone()
	merged.trips = append(merged.trips, trip)
	merged.tripLookup[trip.ID.ID] = len(merged.trips) - 1
	m.merged.Store(merged)
}

// MockSetTripUpdateFirstSeen sets when a trip update's timestamp first arrived.
func (m *Manager) MockSetTripUpdateFirstSeen(tripID string, seenAt time.Time) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	merged := m.mergedRealtime().clone()
	if merged.tripUpdateSeenAt == nil {
		merged.tripUpdateSeenAt = map[string]time.Time{}
	}
	merged.tripUpdateSeenAt[tripID] = seenAt
	m.merged.Store(merged)
}

func (m *Manager) MockAddAlert(feedID string, alert gtfs.Alert) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	if m.feedAlerts == nil {
		m.feedAlerts = make(map[string][]gtfs.Alert)
	}
	m.feedAlerts[feedID] = append(m.feedAlerts[feedID], alert)
	m.rebuildMergedRealtimeLocked()
}

// MockSetFeedAgencyIDs configures a feed's agency-ids for tests, the value
// InitGTFSManager reads from config.json. Alerts added afterwards carry the
// first ID as their FeedAgencyID.
func (m *Manager) MockSetFeedAgencyIDs(feedID string, agencyIDs ...string) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	for i := range m.config.RTFeeds {
		if m.config.RTFeeds[i].ID == feedID {
			m.config.RTFeeds[i].AgencyIDs = agencyIDs
			m.rebuildMergedRealtimeLocked()
			return
		}
	}
	m.config.RTFeeds = append(m.config.RTFeeds, RTFeedConfig{ID: feedID, AgencyIDs: agencyIDs})
	m.rebuildMergedRealtimeLocked()
}

// MockSetAgencyVehicles replaces a feed's vehicles with the given ones, all
// attributed to agencyID and seen now, and rebuilds the snapshot so they
// reach VehiclePositionsForAgency.
func (m *Manager) MockSetAgencyVehicles(feedID, agencyID string, vehicles []gtfs.Vehicle) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	now := time.Now()
	agencies := make(map[vehicleKey]string, len(vehicles))
	lastSeen := make(map[vehicleKey]time.Time, len(vehicles))
	for _, vehicle := range vehicles {
		agencies[newVehicleKey(vehicle.ID)] = agencyID
		lastSeen[newVehicleKey(vehicle.ID)] = now
	}
	m.feedVehicles[feedID] = vehicles
	m.feedVehicleAgency[feedID] = agencies
	m.feedVehicleLastSeen[feedID] = lastSeen
	m.feedVehicleDataTime[feedID] = now
	m.rebuildMergedRealtimeLocked()
}

// MockSetAgencyTripUpdates replaces a feed's trip updates with the given
// ones, all attributed to agencyID and dated now, and rebuilds the snapshot
// so they reach TripUpdatesForAgency.
func (m *Manager) MockSetAgencyTripUpdates(feedID, agencyID string, trips []gtfs.Trip) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	agencies := make(map[string]string, len(trips))
	for i := range trips {
		trips[i].IsEntityInMessage = true
		agencies[trips[i].ID.ID] = agencyID
	}
	m.storeFeedTrips(feedID, tripAttribution{kept: trips, agencies: agencies}, time.Now())
	m.rebuildMergedRealtimeLocked()
}

// MockSetFeedTimestamps seeds receipt and source times for a test-only feed ID.
// The returned cleanup removes those entries from the shared test manager.
func (m *Manager) MockSetFeedTimestamps(feedID string, receiptTime time.Time, sourceTimes FeedSourceTimestamps) func() {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	m.recordFeedUpdateLocked(feedID, receiptTime)
	if m.feedSourceTimestamps == nil {
		m.feedSourceTimestamps = make(map[string]FeedSourceTimestamps)
	}
	m.feedSourceTimestamps[feedID] = sourceTimes

	return func() {
		m.realTimeMutex.Lock()
		defer m.realTimeMutex.Unlock()

		delete(m.feedLastUpdate, feedID)
		delete(m.feedSourceTimestamps, feedID)
	}
}

// MockResetRealTimeData clears all mock real-time vehicles, trip updates, and alerts.
func (m *Manager) MockResetRealTimeData() {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	delete(m.feedTrips, "_test")
	delete(m.feedTripAgency, "_test")
	delete(m.feedTripDataTime, "_test")
	delete(m.feedVehicles, "_test")
	delete(m.feedVehicleAgency, "_test")
	delete(m.feedVehicleLastSeen, "_test")
	delete(m.feedVehicleDataTime, "_test")
	m.feedAlerts = make(map[string][]gtfs.Alert)
	m.feedAlertCreatedAt = make(map[string]map[string]time.Time)
	m.feedLastUpdate = make(map[string]time.Time)
	m.feedSourceTimestamps = nil
	// rebuild republishes an empty snapshot from the (empty) feed maps, which
	// also clears anything the Mock* helpers injected directly.
	m.rebuildMergedRealtimeLocked()
}

// MockAddDuplicatedVehicleDirect adds a vehicle directly to the duplicatedVehicleByRoute map for testing.
func (m *Manager) MockAddDuplicatedVehicleDirect(routeID string, vehicle gtfs.Vehicle) {
	m.realTimeMutex.Lock()
	defer m.realTimeMutex.Unlock()

	merged := m.mergedRealtime().clone()
	merged.duplicatedVehicleByRoute[routeID] = append(merged.duplicatedVehicleByRoute[routeID], vehicle)
	m.merged.Store(merged)
}
