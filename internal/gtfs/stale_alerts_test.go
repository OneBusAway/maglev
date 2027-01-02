package gtfs

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestClearStaleAlerts guards #1982: service alerts must age out on their own
// sub-feed clock, because a partial success from a sibling sub-feed keeps
// resetting the feed-wide staleness timer, so clearFeedData never runs. Alerts
// are kept for staleAlertsThreshold (24h), so a short outage changes nothing.
func TestClearStaleAlerts(t *testing.T) {
	stale := time.Now().Add(-staleAlertsThreshold - time.Hour)

	tests := []struct {
		name          string
		lastSuccess   map[string]time.Time
		alerts        map[string][]gtfs.Alert
		expectCleared bool
	}{
		{
			name:          "alerts older than threshold are cleared",
			lastSuccess:   map[string]time.Time{"feed": stale},
			alerts:        map[string][]gtfs.Alert{"feed": {{ID: "a1", InformedEntities: []gtfs.AlertInformedEntity{{}}}}},
			expectCleared: true,
		},
		{
			name:          "alerts failing for an hour are kept, a short outage changes nothing",
			lastSuccess:   map[string]time.Time{"feed": time.Now().Add(-time.Hour)},
			alerts:        map[string][]gtfs.Alert{"feed": {{ID: "a1", InformedEntities: []gtfs.AlertInformedEntity{{}}}}},
			expectCleared: false,
		},
		{
			name:          "alerts newer than threshold are kept",
			lastSuccess:   map[string]time.Time{"feed": time.Now()},
			alerts:        map[string][]gtfs.Alert{"feed": {{ID: "a1", InformedEntities: []gtfs.AlertInformedEntity{{}}}}},
			expectCleared: false,
		},
		{
			name:          "feed that never succeeded an alerts fetch has nothing to clear",
			alerts:        map[string][]gtfs.Alert{},
			expectCleared: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := &Manager{
				feedAlerts:           test.alerts,
				feedAlertLastSuccess: test.lastSuccess,
			}
			manager.rebuildMergedRealtimeLocked()

			cleared := manager.clearStaleAlerts("feed")

			assert.Equal(t, test.expectCleared, cleared)
			if test.expectCleared {
				assert.Empty(t, manager.feedAlerts["feed"])
				assert.Empty(t, manager.Alerts())
			} else {
				assert.Equal(t, test.alerts["feed"], manager.feedAlerts["feed"])
				if len(test.alerts["feed"]) > 0 {
					got := manager.Alerts()
					require.Len(t, got, 1)
					assert.Equal(t, "a1", got[0].ID)
				} else {
					assert.Empty(t, manager.Alerts())
				}
			}
		})
	}
}

// TestStaleAlertsClearedWhileVehiclesKeepSucceeding reproduces the #1982
// poller tick at update level: the service-alerts URL fails while the
// vehicle-positions URL succeeds, so the update reports partial success —
// exactly the case that resets the feed-wide timer on main. The per-tick
// clearStaleAlerts call (same order as pollFeed) must drop the aged alerts
// and keep the fresh vehicles.
func TestStaleAlertsClearedWhileVehiclesKeepSucceeding(t *testing.T) {
	manager := newTestManager()

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	vehiclePayload := encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-1")},
		Timestamp: proto.Uint64(uint64(freshAt.Unix())),
	}})
	vehicleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(vehiclePayload)
	}))
	defer vehicleServer.Close()

	alertServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service alerts unavailable", http.StatusInternalServerError)
	}))
	defer alertServer.Close()

	feed := RTFeedConfig{
		ID:                  "partial-feed",
		ServiceAlertsURL:    alertServer.URL,
		VehiclePositionsURL: vehicleServer.URL,
	}

	// Seed as if alerts last succeeded long ago, then the service-alerts URL
	// started failing.
	manager.realTimeMutex.Lock()
	manager.feedAlerts[feed.ID] = []gtfs.Alert{{ID: "stale-alert", InformedEntities: []gtfs.AlertInformedEntity{{}}}}
	manager.feedAlertLastSuccess = map[string]time.Time{feed.ID: time.Now().Add(-staleAlertsThreshold - time.Hour)}
	manager.rebuildMergedRealtimeLocked()
	manager.realTimeMutex.Unlock()

	require.Len(t, manager.Alerts(), 1, "seeded alert must be present in merged snapshot")

	// pollFeed order: update, then age out stale sub-feed data.
	hasNewData := manager.updateFeedRealtime(context.Background(), feed)
	require.True(t, hasNewData, "vehicle success must still count as partial success")
	require.True(t, manager.clearStaleAlerts(feed.ID), "stale alerts must age out on their own clock")

	assert.Empty(t, manager.feedAlerts[feed.ID], "stale alerts must not survive a failing service-alerts URL")
	assert.Empty(t, manager.Alerts(), "stale alerts must be cleared from merged snapshot")
	assert.NotEmpty(t, manager.GetRealTimeVehicles(), "fresh vehicles must survive")
}

// TestPollFeedTick_AlertsSurviveFeedOutageUntilOwnExpiry verifies that when
// every configured URL in a feed fails (including an alerts-only feed),
// feed-wide cleanup after staleFeedThreshold (5m) preserves unexpired alerts
// and their creation metadata, and continued failures still expire alerts once
// their own staleAlertsThreshold (24h) passes.
func TestPollFeedTick_AlertsSurviveFeedOutageUntilOwnExpiry(t *testing.T) {
	tests := []struct {
		name     string
		withAll  bool
		feedID   string
		agencyID string
	}{
		{
			name:     "alerts-only feed",
			withAll:  false,
			feedID:   "alerts-only-feed",
			agencyID: "agency-a",
		},
		{
			name:     "feed with every configured URL failing",
			withAll:  true,
			feedID:   "all-failing-feed",
			agencyID: "agency-a",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "upstream unavailable", http.StatusInternalServerError)
			}))
			defer failingServer.Close()

			manager := newTestManager()
			feed := RTFeedConfig{
				ID:               tc.feedID,
				ServiceAlertsURL: failingServer.URL,
				Enabled:          true,
			}
			if tc.withAll {
				feed.TripUpdatesURL = failingServer.URL
				feed.VehiclePositionsURL = failingServer.URL
			}

			alertCreatedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
			alertSuccessAt := time.Now().Add(-time.Hour)
			agency := tc.agencyID
			alert := gtfs.Alert{
				ID:               "outage-alert",
				InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agency}},
			}

			manager.realTimeMutex.Lock()
			manager.storeFeedAlerts(feed.ID, []gtfs.Alert{alert}, alertCreatedAt)
			manager.feedAlertLastSuccess[feed.ID] = alertSuccessAt
			if manager.feedLastUpdate == nil {
				manager.feedLastUpdate = make(map[string]time.Time)
			}
			manager.feedLastUpdate[feed.ID] = time.Now().Add(-staleFeedThreshold - time.Minute)
			if tc.withAll {
				manager.feedTrips[feed.ID] = []gtfs.Trip{{ID: gtfs.TripID{ID: "trip-1"}}}
				manager.feedVehicles[feed.ID] = []gtfs.Vehicle{{ID: &gtfs.VehicleID{ID: "veh-1"}}}
			}
			manager.rebuildMergedRealtimeLocked()
			manager.realTimeMutex.Unlock()

			initialAlerts := manager.Alerts()
			require.Len(t, initialAlerts, 1, "seeded alert must be visible in merged snapshot")
			require.Equal(t, alertCreatedAt, initialAlerts[0].CreatedAt)

			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			state := &feedPollState{
				baseInterval:        30 * time.Second,
				maxInterval:         5 * time.Minute,
				lastSuccessfulFetch: time.Now().Add(-staleFeedThreshold - time.Minute),
			}

			// First failing tick: feed-wide threshold (5m) has elapsed, but alerts
			// are only 1h old and must survive with their creation metadata intact.
			manager.pollFeedTick(context.Background(), feed, logger, state)

			assert.True(t, state.feedCleared, "feed-wide cleanup must have run after staleFeedThreshold")
			manager.realTimeMutex.RLock()
			assert.Empty(t, manager.feedTrips[feed.ID], "feed-wide cleanup must clear trips")
			assert.Empty(t, manager.feedVehicles[feed.ID], "feed-wide cleanup must clear vehicles")
			assert.NotContains(t, manager.feedLastUpdate, feed.ID, "feed-wide cleanup must clear feedLastUpdate")
			assert.Len(t, manager.feedAlerts[feed.ID], 1, "unexpired alert must remain in storage after feed-wide cleanup")
			assert.Equal(t, alertCreatedAt, manager.feedAlertCreatedAt[feed.ID][alert.ID], "alert creation metadata must be preserved")
			assert.WithinDuration(t, alertSuccessAt, manager.feedAlertLastSuccess[feed.ID], time.Millisecond, "failed fetch must not refresh alerts-success clock")
			manager.realTimeMutex.RUnlock()

			afterShortOutage := manager.Alerts()
			require.Len(t, afterShortOutage, 1, "unexpired alert must remain in merged snapshot")
			assert.Equal(t, alert.ID, afterShortOutage[0].ID)
			assert.Equal(t, alertCreatedAt, afterShortOutage[0].CreatedAt)

			// Backdate only the alerts-success time beyond 24h while keeping state.feedCleared true.
			manager.realTimeMutex.Lock()
			manager.feedAlertLastSuccess[feed.ID] = time.Now().Add(-staleAlertsThreshold - time.Hour)
			manager.realTimeMutex.Unlock()
			require.True(t, state.feedCleared)

			// Second failing tick: alerts must expire on their own 24h clock even
			// though state.feedCleared is already true and the tick failed.
			manager.pollFeedTick(context.Background(), feed, logger, state)

			manager.realTimeMutex.RLock()
			assert.Empty(t, manager.feedAlerts[feed.ID], "expired alert must be removed from storage")
			assert.NotContains(t, manager.feedAlertCreatedAt, feed.ID, "expired alert creation metadata must be removed")
			manager.realTimeMutex.RUnlock()
			assert.Empty(t, manager.Alerts(), "expired alert must be removed from merged snapshot")
		})
	}
}
