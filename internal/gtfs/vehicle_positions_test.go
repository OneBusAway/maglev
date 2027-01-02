package gtfs

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exportVehicle builds a vehicle with a position and the given report time.
// A zero reportedAt leaves the timestamp unset.
func exportVehicle(vehicleID string, reportedAt time.Time) gtfs.Vehicle {
	latitude, longitude := float32(47.6), float32(-122.3)
	vehicle := gtfs.Vehicle{
		ID:       &gtfs.VehicleID{ID: vehicleID},
		Position: &gtfs.Position{Latitude: &latitude, Longitude: &longitude},
	}
	if !reportedAt.IsZero() {
		vehicle.Timestamp = &reportedAt
	}
	return vehicle
}

// seedAgencyFeed stores vehicles for a feed, all attributed to agencyID and
// last seen at lastSeen, with the feed's data time set to dataTime. The
// caller rebuilds the snapshot.
func seedAgencyFeed(manager *Manager, feedID, agencyID string, dataTime, lastSeen time.Time, vehicles ...gtfs.Vehicle) {
	manager.feedVehicles[feedID] = vehicles
	if manager.feedVehicleAgency == nil {
		manager.feedVehicleAgency = make(map[string]map[vehicleKey]string)
	}
	if manager.feedVehicleDataTime == nil {
		manager.feedVehicleDataTime = make(map[string]time.Time)
	}
	agencies := make(map[vehicleKey]string, len(vehicles))
	seen := make(map[vehicleKey]time.Time, len(vehicles))
	for _, vehicle := range vehicles {
		agencies[newVehicleKey(vehicle.ID)] = agencyID
		seen[newVehicleKey(vehicle.ID)] = lastSeen
	}
	manager.feedVehicleAgency[feedID] = agencies
	manager.feedVehicleLastSeen[feedID] = seen
	manager.feedVehicleDataTime[feedID] = dataTime
}

func rebuild(manager *Manager) {
	manager.realTimeMutex.Lock()
	defer manager.realTimeMutex.Unlock()
	manager.rebuildMergedRealtimeLocked()
}

func exportedIDs(positions AgencyVehiclePositions) []string {
	var ids []string
	for _, vehicle := range positions.Vehicles {
		ids = append(ids, vehicle.ID.ID)
	}
	return ids
}

func TestIsFreshVehicleReport(t *testing.T) {
	builtAt := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		reportedAt time.Time
		want       bool
	}{
		{"599 s old", builtAt.Add(-599 * time.Second), true},
		{"600 s old", builtAt.Add(-600 * time.Second), false},
		{"in the future", builtAt.Add(time.Minute), true},
		{"never reported", time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isFreshVehicleReport(tt.reportedAt, builtAt))
		})
	}
}

func TestVehiclePositionsForAgency_Selection(t *testing.T) {
	now := time.Now()
	labelOnly := exportVehicle("", now)
	labelOnly.ID = &gtfs.VehicleID{Label: "bus-7"}
	noLongitude := exportVehicle("V5", now)
	noLongitude.Position.Longitude = nil

	tests := []struct {
		name     string
		vehicles []gtfs.Vehicle
		lastSeen time.Time
		want     []string
	}{
		{"fresh timestamp", []gtfs.Vehicle{exportVehicle("V1", now.Add(-5*time.Minute))}, now, []string{"V1"}},
		{"stale timestamp", []gtfs.Vehicle{exportVehicle("V1", now.Add(-11*time.Minute))}, now, nil},
		{"no timestamp, seen recently", []gtfs.Vehicle{exportVehicle("V1", time.Time{})}, now.Add(-10 * time.Second), []string{"V1"}},
		{"no timestamp, seen long ago", []gtfs.Vehicle{exportVehicle("V1", time.Time{})}, now.Add(-12 * time.Minute), nil},
		{"no position", []gtfs.Vehicle{noLongitude}, now, nil},
		{"no vehicle ID", []gtfs.Vehicle{labelOnly}, now, nil},
		{"sorted by ID", []gtfs.Vehicle{exportVehicle("V2", now), exportVehicle("V10", now), exportVehicle("V1", now)}, now, []string{"V1", "V10", "V2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager()
			seedAgencyFeed(manager, "feed-a", "agency-A", now, tt.lastSeen, tt.vehicles...)
			rebuild(manager)

			assert.Equal(t, tt.want, exportedIDs(manager.VehiclePositionsForAgency("agency-A")))
		})
	}
}

func TestVehiclePositionsForAgency_DuplicateVehicle(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	older, newer := now.Add(-time.Minute), now

	tests := []struct {
		name        string
		feedOrder   []string
		feedATime   time.Time
		feedBTime   time.Time
		wantFeedLat float32
	}{
		{"newer report wins", []string{"feed-a", "feed-b"}, older, newer, 2},
		{"tie goes to the first configured feed", []string{"feed-b", "feed-a"}, newer, newer, 2},
		{"no timestamps, first configured feed", []string{"feed-a", "feed-b"}, time.Time{}, time.Time{}, 1},
		{"an older report from a later feed loses", []string{"feed-a", "feed-b"}, newer, older, 1},
		{"configured feeds rank before unconfigured ones", []string{"feed-b"}, newer, newer, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager()
			for _, feedID := range tt.feedOrder {
				manager.config.RTFeeds = append(manager.config.RTFeeds, RTFeedConfig{ID: feedID, VehiclePositionsURL: "x", Enabled: true})
			}
			fromA := exportVehicle("V1", tt.feedATime)
			*fromA.Position.Latitude = 1
			fromB := exportVehicle("V1", tt.feedBTime)
			*fromB.Position.Latitude = 2
			seedAgencyFeed(manager, "feed-a", "agency-A", now, now, fromA)
			seedAgencyFeed(manager, "feed-b", "agency-A", now, now, fromB)
			rebuild(manager)

			positions := manager.VehiclePositionsForAgency("agency-A")
			require.Len(t, positions.Vehicles, 1)
			assert.InDelta(t, tt.wantFeedLat, *positions.Vehicles[0].Position.Latitude, 0.001)
		})
	}
}

func TestVehiclePositionsForAgency_Timestamp(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	t.Run("newest contributing feed", func(t *testing.T) {
		manager := newTestManager()
		seedAgencyFeed(manager, "feed-a", "agency-A", now.Add(-time.Minute), now, exportVehicle("V1", now))
		seedAgencyFeed(manager, "feed-b", "agency-A", now.Add(-30*time.Second), now, exportVehicle("V2", now))
		rebuild(manager)

		assert.Equal(t, now.Add(-30*time.Second), manager.VehiclePositionsForAgency("agency-A").Timestamp)
	})

	t.Run("a feed that contributes nothing is ignored", func(t *testing.T) {
		manager := newTestManager()
		seedAgencyFeed(manager, "feed-a", "agency-A", now.Add(-time.Minute), now, exportVehicle("V1", now))
		seedAgencyFeed(manager, "feed-b", "agency-A", now, now, exportVehicle("V2", now.Add(-time.Hour)))
		rebuild(manager)

		assert.Equal(t, now.Add(-time.Minute), manager.VehiclePositionsForAgency("agency-A").Timestamp)
	})

	t.Run("no fresh vehicles use the first snapshot timestamp", func(t *testing.T) {
		manager := newTestManager()
		seedAgencyFeed(manager, "feed-a", "agency-A", now.Add(-time.Hour), now, exportVehicle("V1", now.Add(-time.Hour)))
		rebuild(manager)

		positions := manager.VehiclePositionsForAgency("agency-A")
		assert.Empty(t, positions.Vehicles)
		assert.NotZero(t, positions.Timestamp)
		assert.Equal(t, positions.Timestamp, manager.VehiclePositionsForAgency("nope").Timestamp)
		rebuild(manager)
		assert.Equal(t, positions.Timestamp, manager.VehiclePositionsForAgency("agency-A").Timestamp)
	})

	t.Run("a cloned snapshot keeps the first snapshot fallback", func(t *testing.T) {
		manager := newTestManager()
		rebuild(manager)
		builtAt := manager.VehiclePositionsForAgency("agency-A").Timestamp
		manager.MockAddVehicle("V9", "T9", "R9")

		assert.Equal(t, builtAt, manager.VehiclePositionsForAgency("agency-A").Timestamp)
	})

	t.Run("a feed without a data time uses the first snapshot time", func(t *testing.T) {
		manager := newTestManager()
		seedAgencyFeed(manager, "feed-a", "agency-A", time.Time{}, now, exportVehicle("V1", now))
		rebuild(manager)

		positions := manager.VehiclePositionsForAgency("agency-A")
		require.Len(t, positions.Vehicles, 1)
		assert.Equal(t, manager.mergedRealtime().alertsSince, positions.Timestamp)
		rebuild(manager)
		assert.Equal(t, positions.Timestamp, manager.VehiclePositionsForAgency("agency-A").Timestamp)
	})
}

func TestVehiclePositionsTimestampSurvivesStaleExpiryAndDataReturn(t *testing.T) {
	now := time.Now()
	dataTime := now.Add(10 * time.Minute)
	manager := newTestManager()
	seedAgencyFeed(manager, "feed-a", "agency-A", dataTime, now, exportVehicle("V1", now))
	manager.feedVehicleLastSuccess = map[string]time.Time{
		"feed-a": now,
	}
	rebuild(manager)

	populated := manager.VehiclePositionsForAgency("agency-A")
	require.Len(t, populated.Vehicles, 1)
	assert.Equal(t, dataTime, populated.Timestamp)

	staleReportedAt := now.Add(-vehiclePositionsMaxAge - time.Second)
	manager.feedVehicles["feed-a"][0].Timestamp = &staleReportedAt
	rebuild(manager)
	expired := manager.VehiclePositionsForAgency("agency-A")
	assert.Empty(t, expired.Vehicles)
	assert.GreaterOrEqual(t, expired.Timestamp, populated.Timestamp.Add(time.Second),
		"producer clock is ahead of the manager; empty transition must still advance")

	rebuild(manager)
	assert.Equal(t, expired.Timestamp, manager.VehiclePositionsForAgency("agency-A").Timestamp)

	manager.feedVehicleLastSuccess["feed-a"] = now.Add(-staleFeedThreshold - time.Second)
	require.True(t, manager.clearStaleVehicles("feed-a"))
	empty := manager.VehiclePositionsForAgency("agency-A")
	assert.Empty(t, empty.Vehicles)
	assert.GreaterOrEqual(t, empty.Timestamp, expired.Timestamp)

	rebuild(manager)
	assert.Equal(t, empty.Timestamp, manager.VehiclePositionsForAgency("agency-A").Timestamp)

	seedAgencyFeed(manager, "feed-a", "agency-A", dataTime.Add(-time.Hour), now, exportVehicle("V2", now))
	rebuild(manager)
	returned := manager.VehiclePositionsForAgency("agency-A")
	require.Len(t, returned.Vehicles, 1)
	assert.GreaterOrEqual(t, returned.Timestamp, empty.Timestamp.Add(time.Second))
}

func TestAgencyFeedHeadersSurviveFullFeedClear(t *testing.T) {
	now := time.Now()
	dataTime := now.Add(10 * time.Minute)
	manager := newTestManager()
	seedAgencyFeed(manager, "feed", "A", dataTime, now, exportVehicle("V1", now))
	manager.realTimeMutex.Lock()
	manager.storeFeedTrips("feed", tripAttribution{
		kept:     []gtfs.Trip{tripOnRoute("T1", "R1")},
		agencies: map[string]string{"T1": "A"},
	}, dataTime)
	manager.rebuildMergedRealtimeLocked()
	manager.realTimeMutex.Unlock()

	positions := manager.VehiclePositionsForAgency("A")
	updates := manager.TripUpdatesForAgency("A")
	require.Len(t, positions.Vehicles, 1)
	require.Len(t, updates.TripUpdates, 1)

	manager.clearFeedData("feed")
	emptyPositions := manager.VehiclePositionsForAgency("A")
	emptyUpdates := manager.TripUpdatesForAgency("A")
	assert.Empty(t, emptyPositions.Vehicles)
	assert.Empty(t, emptyUpdates.TripUpdates)
	assert.GreaterOrEqual(t, emptyPositions.Timestamp, positions.Timestamp.Add(time.Second))
	assert.GreaterOrEqual(t, emptyUpdates.Timestamp, updates.Timestamp.Add(time.Second))

	rebuild(manager)
	assert.Equal(t, emptyPositions.Timestamp, manager.VehiclePositionsForAgency("A").Timestamp)
	assert.Equal(t, emptyUpdates.Timestamp, manager.TripUpdatesForAgency("A").Timestamp)
}

func TestVehicleDataTime(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	t.Run("feed header time", func(t *testing.T) {
		manager := newTestManager()
		manager.updateFeedRealtime(t.Context(), serveVehicleFeed(t, now.Add(-time.Minute), nil))

		assert.WithinDuration(t, now.Add(-time.Minute), manager.feedVehicleDataTime["test-feed"], 0)
	})

	t.Run("cleared with the feed", func(t *testing.T) {
		manager := newTestManager()
		manager.updateFeedRealtime(t.Context(), serveVehicleFeed(t, now, nil))
		manager.clearFeedData("test-feed")

		assert.NotContains(t, manager.feedVehicleDataTime, "test-feed")
	})
}

func TestRecordVehicleDataTime_NoHeaderTimeUsesFetchTime(t *testing.T) {
	manager := newTestManager()
	before := time.Now()

	manager.recordVehicleDataTime("feed-a", time.Time{})

	assert.False(t, manager.feedVehicleDataTime["feed-a"].Before(before))
}

func TestRecordVehicleDataTime_KeepsRealHeaderTime(t *testing.T) {
	manager := newTestManager()
	headerTime := time.Date(2025, 6, 8, 21, 10, 0, 0, time.UTC)

	manager.recordVehicleDataTime("feed-a", headerTime)

	assert.True(t, manager.feedVehicleDataTime["feed-a"].Equal(headerTime))
}

func TestGetVehicleByID_ExactAgencyLookup(t *testing.T) {
	vehicleWithTrip := func(id, tripID string) gtfs.Vehicle {
		return gtfs.Vehicle{
			ID:   &gtfs.VehicleID{ID: id},
			Trip: &gtfs.Trip{ID: gtfs.TripID{ID: tripID}},
		}
	}
	manager := newTestManager()
	// feed-a is earlier, feed-b is later (sorted feed IDs: feed-a, feed-b)
	manager.feedVehicles["feed-a"] = []gtfs.Vehicle{
		vehicleWithTrip("shared", "trip-a"),
		vehicleWithTrip("only-a", "trip-only-a"),
		vehicleWithTrip("unattributed-early", "trip-unattr-early"),
		vehicleWithTrip("later-unattributed", "trip-attr-early"),
	}
	manager.feedVehicles["feed-b"] = []gtfs.Vehicle{
		vehicleWithTrip("shared", "trip-b"),
		vehicleWithTrip("only-b", "trip-only-b"),
		vehicleWithTrip("unattributed-late", "trip-unattr-late"),
		vehicleWithTrip("later-unattributed", "trip-unattr-late"),
	}
	manager.feedVehicleAgency = map[string]map[vehicleKey]string{
		"feed-a": {
			newVehicleKey(&gtfs.VehicleID{ID: "shared"}):             "A",
			newVehicleKey(&gtfs.VehicleID{ID: "only-a"}):             "A",
			newVehicleKey(&gtfs.VehicleID{ID: "later-unattributed"}): "A",
		},
		"feed-b": {
			newVehicleKey(&gtfs.VehicleID{ID: "shared"}): "B",
			newVehicleKey(&gtfs.VehicleID{ID: "only-b"}): "B",
		},
	}
	rebuild(manager)

	tests := []struct {
		name       string
		agencyID   string
		vehicleID  string
		wantTripID string
		wantErr    bool
	}{
		{"exact match agency A", "A", "shared", "trip-a", false},
		{"exact match agency B", "B", "shared", "trip-b", false},
		{"wrong agency returns not found", "B", "only-a", "", true},
		{"unattributed vehicle does not match agency A", "A", "unattributed-early", "", true},
		{"unattributed vehicle does not match agency B", "B", "unattributed-late", "", true},
		{"exact match takes precedence over later unattributed report", "A", "later-unattributed", "trip-attr-early", false},
		{"no exact match despite unattributed report", "B", "later-unattributed", "", true},
		{"empty agency matches only an unattributed key", "", "unattributed-early", "trip-unattr-early", false},
		{"empty agency does not match an attributed key", "", "only-a", "", true},
		{"completely missing vehicle", "A", "missing", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			veh, err := manager.GetVehicleByID(tt.agencyID, tt.vehicleID)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.vehicleID)
				if tt.agencyID != "" {
					assert.Contains(t, err.Error(), tt.agencyID)
				}
				assert.Nil(t, veh)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, veh)
			assert.Equal(t, tt.wantTripID, veh.Trip.ID.ID)
		})
	}
}

func TestVehiclePositionsForAgency_EncodesOncePerSnapshot(t *testing.T) {
	now := time.Now()
	manager := newTestManager()
	seedAgencyFeed(manager, "feed", "agency-A", now, now, exportVehicle("V1", now))
	rebuild(manager)

	var encodes atomic.Int32
	encode := func(positions AgencyVehiclePositions) ([]byte, error) {
		encodes.Add(1)
		return []byte(positions.Vehicles[0].ID.ID), nil
	}

	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			body, err := manager.VehiclePositionsForAgency("agency-A").Encoded(encode)
			assert.NoError(t, err)
			assert.Equal(t, []byte("V1"), body)
		})
	}
	readers.Wait()
	require.Equal(t, int32(1), encodes.Load())

	seedAgencyFeed(manager, "feed", "agency-A", now, now, exportVehicle("V2", now))
	rebuild(manager)
	body, err := manager.VehiclePositionsForAgency("agency-A").Encoded(encode)
	require.NoError(t, err)
	assert.Equal(t, []byte("V2"), body)
	assert.Equal(t, int32(2), encodes.Load())
}
