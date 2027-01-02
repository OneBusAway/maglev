package gtfs

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/appconf"
	logging "maglev.onebusaway.org/internal/logging"
)

func TestGetAlertsForTrip(t *testing.T) {
	tripID := gtfs.TripID{ID: "trip123"}
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID: "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{
						{
							TripID: &tripID,
						},
					},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsForTrip(context.Background(), "trip123")

	assert.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestGetAlertsForStop(t *testing.T) {
	stopID := "stop123"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID: "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{
						{
							StopID: &stopID,
						},
					},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsForStop("stop123", "")

	assert.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestUpdateFeedRealtime_DropsDeletedAlerts(t *testing.T) {
	stopID := "stop123"
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("2.0"),
			Timestamp:           proto.Uint64(uint64(time.Now().Unix())),
		},
		Entity: []*gtfsrt.FeedEntity{
			{
				Id:    proto.String("active-alert"),
				Alert: &gtfsrt.Alert{InformedEntity: []*gtfsrt.EntitySelector{{StopId: proto.String(stopID)}}},
			},
			{
				Id:        proto.String("deleted-alert"),
				IsDeleted: proto.Bool(true),
				Alert:     &gtfsrt.Alert{InformedEntity: []*gtfsrt.EntitySelector{{StopId: proto.String(stopID)}}},
			},
		},
	}
	payload, err := proto.Marshal(feed)
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	manager := newTestManager()
	manager.updateFeedRealtime(context.Background(), RTFeedConfig{
		ID:               "alerts-feed",
		ServiceAlertsURL: server.URL,
		RefreshInterval:  30,
		Enabled:          true,
	})

	alerts := manager.GetAlertsForStop(stopID, "")
	require.Len(t, alerts, 1, "an alert whose entity is_deleted must not be served")
	assert.Equal(t, "active-alert", alerts[0].ID)
}

func TestRebuildRealTimeTripLookup(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedTrips: map[string][]gtfs.Trip{
			"feed-0": {
				{
					ID: gtfs.TripID{ID: "trip1"},
				},
				{
					ID: gtfs.TripID{ID: "trip2"},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	assert.NotNil(t, manager.mergedRealtime().tripLookup)
	assert.Len(t, manager.mergedRealtime().tripLookup, 2)
	assert.Equal(t, 0, manager.mergedRealtime().tripLookup["trip1"])
	assert.Equal(t, 1, manager.mergedRealtime().tripLookup["trip2"])
}

func TestRebuildRealTimeVehicleLookupByTrip(t *testing.T) {
	trip1 := &gtfs.Trip{
		ID: gtfs.TripID{ID: "trip1"},
	}
	trip2 := &gtfs.Trip{
		ID: gtfs.TripID{ID: "trip2"},
	}

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					Trip: trip1,
				},
				{
					Trip: trip2,
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	assert.NotNil(t, manager.mergedRealtime().vehicleLookupByTrip)
	assert.Len(t, manager.mergedRealtime().vehicleLookupByTrip, 2)
	assert.Equal(t, 0, manager.mergedRealtime().vehicleLookupByTrip["trip1"])
	assert.Equal(t, 1, manager.mergedRealtime().vehicleLookupByTrip["trip2"])
}

func TestRebuildRealTimeVehicleLookupByVehicle(t *testing.T) {
	vehicleID1 := &gtfs.VehicleID{ID: "vehicle1"}
	vehicleID2 := &gtfs.VehicleID{ID: "vehicle2"}

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: vehicleID1,
				},
				{
					ID: vehicleID2,
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	assert.NotNil(t, manager.mergedRealtime().vehicleLookupByVehicle)
	assert.Len(t, manager.mergedRealtime().vehicleLookupByVehicle, 2)
	assert.Equal(t, 0, manager.mergedRealtime().vehicleLookupByVehicle[agencyVehicleKey{vehicleID: "vehicle1"}])
	assert.Equal(t, 1, manager.mergedRealtime().vehicleLookupByVehicle[agencyVehicleKey{vehicleID: "vehicle2"}])
}

func TestRebuildRealTimeVehicleLookupByVehicle_WithInvalidIDs(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "vehicle1"},
				},
				{
					ID: nil,
				},
				{
					ID: &gtfs.VehicleID{ID: ""},
				},
				{
					ID: &gtfs.VehicleID{ID: "vehicle3"},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	assert.NotNil(t, manager.mergedRealtime().vehicleLookupByVehicle)
	assert.Len(t, manager.mergedRealtime().vehicleLookupByVehicle, 2)
	assert.Equal(t, 0, manager.mergedRealtime().vehicleLookupByVehicle[agencyVehicleKey{vehicleID: "vehicle1"}])
	assert.Equal(t, 3, manager.mergedRealtime().vehicleLookupByVehicle[agencyVehicleKey{vehicleID: "vehicle3"}])
}

func TestLoadRealtimeData_RedactsQueryFromHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	secretURL := server.URL + "/feed.pb?token=REALTIME_ERROR_SECRET"
	_, err := loadRealtimeData(context.Background(), secretURL, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "REALTIME_ERROR_SECRET")
	assert.Contains(t, err.Error(), appconf.RedactedValue)
}

func TestLoadRealtimeData_RedactsQueryFromTransportError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	secretURL := server.URL + "/feed.pb?token=REALTIME_TRANSPORT_SECRET"
	server.Close() // Force the HTTP client to return a *url.Error.

	_, err := loadRealtimeData(context.Background(), secretURL, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "REALTIME_TRANSPORT_SECRET")
	assert.Contains(t, err.Error(), appconf.RedactedValue)

	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
	assert.NotContains(t, urlErr.URL, "REALTIME_TRANSPORT_SECRET")
	assert.Contains(t, urlErr.URL, appconf.RedactedValue)
}

func TestLoadRealtimeData_RedactsMalformedRedirectLocation(t *testing.T) {
	const sourceSecret = "REALTIME_REDIRECT_SOURCE_SECRET"
	const redirectSecret = "REALTIME_REDIRECT_LOCATION_SECRET"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/bad%zz?token="+redirectSecret)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	sourceURL := server.URL + "/feed.pb?token=" + sourceSecret
	_, err := loadRealtimeData(context.Background(), sourceURL, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), sourceSecret)
	assert.NotContains(t, err.Error(), redirectSecret)
	assert.Contains(t, err.Error(), "failed to parse Location header")

	var gotURL *url.Error
	require.ErrorAs(t, err, &gotURL)
	require.Error(t, gotURL.Err)
	assert.NotContains(t, gotURL.URL, sourceSecret)
	assert.NotContains(t, gotURL.Error(), sourceSecret)
	assert.NotContains(t, gotURL.Error(), redirectSecret)
	assert.NotContains(t, gotURL.Err.Error(), redirectSecret)
}

func TestLoadRealtimeData_RedactsRedirectLoopLocation(t *testing.T) {
	const sourceSecret = "REALTIME_REDIRECT_LOOP_SOURCE_SECRET"
	const redirectSecret = "REALTIME_REDIRECT_LOOP_LOCATION_SECRET"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/loop?token="+redirectSecret)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	sourceURL := server.URL + "/start?token=" + sourceSecret
	_, err := loadRealtimeData(context.Background(), sourceURL, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), sourceSecret)
	assert.NotContains(t, err.Error(), redirectSecret)

	var gotURL *url.Error
	require.ErrorAs(t, err, &gotURL)
	require.Error(t, gotURL.Err)
	assert.NotContains(t, gotURL.URL, sourceSecret)
	assert.NotContains(t, gotURL.URL, redirectSecret)
	assert.NotContains(t, gotURL.Error(), redirectSecret)
	assert.NotContains(t, gotURL.Err.Error(), redirectSecret)
}

func TestLoadRealtimeDataDoesNotForwardConfiguredHeadersAcrossOrigins(t *testing.T) {
	const secret = "realtime-feed-secret"
	sourceHeader := make(chan string, 1)
	targetHeader := make(chan string, 1)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHeader <- r.Header.Get("X-Feed-Token")
		_, _ = w.Write(encodeTripFeed(time.Now(), "trip", "route"))
	}))
	defer target.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceHeader <- r.Header.Get("X-Feed-Token")
		http.Redirect(w, r, target.URL+"/feed.pb", http.StatusFound)
	}))
	defer source.Close()

	data, err := loadRealtimeData(context.Background(), source.URL+"/feed.pb", map[string]string{
		"X-Feed-Token": secret,
	})
	require.NoError(t, err)
	require.NotNil(t, data)

	assert.Equal(t, secret, <-sourceHeader)
	assert.Empty(t, <-targetHeader, "GTFS-Realtime credentials must not cross origins")
}

func TestLoadRealtimeData_Non200StatusCode(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{"InternalServerError", http.StatusInternalServerError},
		{"NotFound", http.StatusNotFound},
		{"Forbidden", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
			}))
			defer server.Close()

			result, err := loadRealtimeData(context.Background(), server.URL, nil)
			assert.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), fmt.Sprintf("%d", tt.statusCode))
		})
	}
}

func TestEnabledFeeds(t *testing.T) {
	tests := []struct {
		name    string
		feeds   []RTFeedConfig
		wantIDs []string
	}{
		{
			name:    "empty config returns no feeds",
			feeds:   nil,
			wantIDs: nil,
		},
		{
			name: "disabled feed is excluded",
			feeds: []RTFeedConfig{
				{ID: "disabled", VehiclePositionsURL: "http://example.com/vp", Enabled: false},
			},
			wantIDs: nil,
		},
		{
			name: "enabled feed with no URLs is excluded",
			feeds: []RTFeedConfig{
				{ID: "no-urls", Enabled: true},
			},
			wantIDs: nil,
		},
		{
			name: "enabled feed with trip-updates URL is included",
			feeds: []RTFeedConfig{
				{ID: "trip-feed", TripUpdatesURL: "http://example.com/tu", Enabled: true},
			},
			wantIDs: []string{"trip-feed"},
		},
		{
			name: "enabled feed with vehicle-positions URL is included",
			feeds: []RTFeedConfig{
				{ID: "vp-feed", VehiclePositionsURL: "http://example.com/vp", Enabled: true},
			},
			wantIDs: []string{"vp-feed"},
		},
		{
			name: "enabled feed with service-alerts URL is included",
			feeds: []RTFeedConfig{
				{ID: "alert-feed", ServiceAlertsURL: "http://example.com/sa", Enabled: true},
			},
			wantIDs: []string{"alert-feed"},
		},
		{
			name: "mixed enabled and disabled feeds",
			feeds: []RTFeedConfig{
				{ID: "active", VehiclePositionsURL: "http://example.com/vp", Enabled: true},
				{ID: "inactive", VehiclePositionsURL: "http://example.com/vp", Enabled: false},
				{ID: "no-url", Enabled: true},
			},
			wantIDs: []string{"active"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{RTFeeds: tt.feeds}
			got := cfg.enabledFeeds()

			if tt.wantIDs == nil {
				assert.Empty(t, got)
				return
			}

			gotIDs := make([]string, len(got))
			for i, f := range got {
				gotIDs[i] = f.ID
			}
			assert.Equal(t, tt.wantIDs, gotIDs)
		})
	}
}

func TestConfigFeedAgencyFilters(t *testing.T) {
	cfg := Config{RTFeeds: []RTFeedConfig{
		{ID: "filtered", AgencyIDs: []string{"A", "B"}, TripUpdatesURL: "http://example.com/tu", Enabled: true},
		{ID: "unfiltered", TripUpdatesURL: "http://example.com/tu", Enabled: true},
		{ID: "disabled", AgencyIDs: []string{"A"}, TripUpdatesURL: "http://example.com/tu", Enabled: false},
		{ID: "no-urls", AgencyIDs: []string{"A"}, Enabled: true},
	}}

	assert.Equal(t, map[string]map[string]bool{
		"filtered": {"A": true, "B": true},
	}, cfg.feedAgencyFilters(), "only enabled feeds with agency-ids get a filter")
}

func TestClearFeedData(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedTrips: map[string][]gtfs.Trip{
			"test_feed": {{ID: gtfs.TripID{ID: "trip1"}}},
		},
		feedVehicles: map[string][]gtfs.Vehicle{
			"test_feed": {{ID: &gtfs.VehicleID{ID: "veh1"}}},
		},
		feedAlerts: map[string][]gtfs.Alert{
			"test_feed": {{ID: "alert1"}},
		},
		feedUnattributedTrips: map[string][]gtfs.Trip{
			"test_feed": {{ID: gtfs.TripID{ID: "ghost"}}},
		},
		feedLastUpdate: map[string]time.Time{
			"test_feed": time.Now(),
		},
	}

	// Warm up realTime lookup array cache
	manager.rebuildMergedRealtimeLocked()
	assert.Len(t, manager.GetRealTimeTrips(), 1, "Should have 1 trip initially")
	assert.Contains(t, manager.feedLastUpdate, "test_feed", "feedLastUpdate should exist initially")

	// Trigger the clearing mechanism
	manager.clearFeedData("test_feed")

	assert.Empty(t, manager.feedTrips["test_feed"], "feedTrips should be empty after clearing")
	assert.Empty(t, manager.feedVehicles["test_feed"], "feedVehicles should be empty after clearing")
	assert.Empty(t, manager.feedAlerts["test_feed"], "feedAlerts should be empty after clearing")
	assert.NotContains(t, manager.feedUnattributedTrips, "test_feed", "feedUnattributedTrips should be removed after clearing")
	assert.NotContains(t, manager.feedLastUpdate, "test_feed", "feedLastUpdate should be removed after clearing")
	assert.Len(t, manager.GetRealTimeTrips(), 0, "Global trip lookup should be empty")
	assert.Len(t, manager.GetRealTimeVehicles(), 0, "Global vehicle lookup should be empty")
}

func TestClearFeedData_StalePayloadStaysRejected(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	payload := encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-fresh")},
		Timestamp: proto.Uint64(uint64(freshAt.Unix())),
	}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{
		ID:                  "cleared-feed",
		VehiclePositionsURL: server.URL,
	}

	require.True(t, manager.updateFeedRealtime(ctx, feed))
	require.NotEmpty(t, manager.GetRealTimeVehicles())

	manager.realTimeMutex.RLock()
	stamp := manager.feedVehicleTimestamp[feed.ID]
	manager.realTimeMutex.RUnlock()
	require.NotZero(t, stamp)

	manager.clearFeedData(feed.ID)
	assert.Empty(t, manager.GetRealTimeVehicles())

	manager.realTimeMutex.RLock()
	kept := manager.feedVehicleTimestamp[feed.ID]
	manager.realTimeMutex.RUnlock()
	assert.Equal(t, stamp, kept, "clearing a feed should keep the vehicle freshness watermark")

	assert.False(t, manager.updateFeedRealtime(ctx, feed), "the same payload must stay stale after the feed is cleared")
	assert.Empty(t, manager.GetRealTimeVehicles(), "a rejected stale payload must not republish vehicles")
}

func TestDecideFeedTimestamp(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	prevAt := now.Add(-time.Minute)
	prev := uint64(prevAt.UnixNano())
	futureWatermark := uint64(now.Add(time.Hour).UnixNano())

	tests := []struct {
		name          string
		prev          uint64
		createdAt     time.Time
		wantApply     bool
		wantWatermark uint64
		wantReason    feedTimestampReason
	}{
		{
			name:          "missing header applies without moving the watermark",
			prev:          prev,
			wantApply:     true,
			wantWatermark: prev,
			wantReason:    feedAccept,
		},
		{
			name:          "explicit epoch header applies without moving the watermark",
			prev:          prev,
			createdAt:     time.Unix(0, 0).UTC(),
			wantApply:     true,
			wantWatermark: prev,
			wantReason:    feedAccept,
		},
		{
			name:          "newer header applies",
			prev:          prev,
			createdAt:     now,
			wantApply:     true,
			wantWatermark: uint64(now.UnixNano()),
			wantReason:    feedAccept,
		},
		{
			name:          "equal header is stale",
			prev:          prev,
			createdAt:     prevAt,
			wantApply:     false,
			wantWatermark: prev,
			wantReason:    feedSkipStale,
		},
		{
			name:          "older header is stale",
			prev:          prev,
			createdAt:     now.Add(-2 * time.Minute),
			wantApply:     false,
			wantWatermark: prev,
			wantReason:    feedSkipStale,
		},
		{
			name:          "header at the future skew bound applies",
			createdAt:     now.Add(maxFeedFutureSkew),
			wantApply:     true,
			wantWatermark: uint64(now.Add(maxFeedFutureSkew).UnixNano()),
			wantReason:    feedAccept,
		},
		{
			name:          "header beyond the future skew applies without moving the watermark",
			prev:          prev,
			createdAt:     now.Add(maxFeedFutureSkew + time.Second),
			wantApply:     true,
			wantWatermark: prev,
			wantReason:    feedSkipFuture,
		},
		{
			name:          "first future header applies and leaves a zero watermark",
			createdAt:     now.Add(time.Hour),
			wantApply:     true,
			wantWatermark: 0,
			wantReason:    feedSkipFuture,
		},
		{
			name:          "millisecond header applies without becoming the watermark",
			createdAt:     time.Unix(now.UnixMilli(), 0),
			wantApply:     true,
			wantWatermark: 0,
			wantReason:    feedSkipFuture,
		},
		{
			name:          "header behind an existing watermark is stale",
			prev:          futureWatermark,
			createdAt:     now,
			wantApply:     false,
			wantWatermark: futureWatermark,
			wantReason:    feedSkipStale,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decideFeedTimestamp(tt.prev, tt.createdAt, now)
			assert.Equal(t, tt.wantApply, got.apply)
			assert.Equal(t, tt.wantWatermark, got.watermark)
			assert.Equal(t, tt.wantReason, got.reason)
		})
	}
}

func TestUpdateFeedRealtime_FutureHeaderThenClearAcceptsCorrectedHeader(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{
		ID:                  "clock-correction",
		VehiclePositionsURL: server.URL,
	}

	now := time.Now().UTC().Truncate(time.Second)
	futureAt := now.Add(time.Hour)
	mu.Lock()
	payload = encodeVehicleFeed(futureAt, []*gtfsrt.VehiclePosition{{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-future")},
		Timestamp: proto.Uint64(uint64(futureAt.Unix())),
	}})
	mu.Unlock()

	var buf bytes.Buffer
	futureCtx := logging.WithLogger(ctx, logging.NewStructuredLogger(&buf, slog.LevelDebug))
	assert.True(t, manager.updateFeedRealtime(futureCtx, feed), "a future vehicle header still publishes its vehicles")
	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	require.NotNil(t, vehicles[0].ID)
	assert.Equal(t, "veh-future", vehicles[0].ID.ID)
	manager.realTimeMutex.RLock()
	assert.Zero(t, manager.feedVehicleTimestamp[feed.ID], "a future header must not become the watermark")
	manager.realTimeMutex.RUnlock()
	assert.Contains(t, buf.String(), "ignoring_future_vehicle_feed_timestamp")
	assert.NotContains(t, buf.String(), "realtime feed update failed")

	manager.clearFeedData(feed.ID)

	correctedAt := now
	mu.Lock()
	payload = encodeVehicleFeed(correctedAt, []*gtfsrt.VehiclePosition{{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-corrected")},
		Timestamp: proto.Uint64(uint64(correctedAt.Unix())),
	}})
	mu.Unlock()

	require.True(t, manager.updateFeedRealtime(ctx, feed), "a corrected header must apply after a future header")
	vehicles = manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	require.NotNil(t, vehicles[0].ID)
	assert.Equal(t, "veh-corrected", vehicles[0].ID.ID)
	manager.realTimeMutex.RLock()
	correctedStamp := manager.feedVehicleTimestamp[feed.ID]
	manager.realTimeMutex.RUnlock()
	assert.Equal(t, correctedAt.Unix(), time.Unix(0, int64(correctedStamp)).Unix())

	manager.clearFeedData(feed.ID)
	assert.Empty(t, manager.GetRealTimeVehicles())
	assert.False(t, manager.updateFeedRealtime(ctx, feed), "the same corrected payload must stay stale after clearing")
	assert.Empty(t, manager.GetRealTimeVehicles(), "a rejected stale payload must not republish vehicles")
	manager.realTimeMutex.RLock()
	assert.Equal(t, correctedStamp, manager.feedVehicleTimestamp[feed.ID])
	manager.realTimeMutex.RUnlock()
}

func TestUpdateFeedRealtime_RouteAgencyLookupErrorPreservesFeed(t *testing.T) {
	manager := newTestManager()
	manager.feedAgencyFilter["lookup-fail"] = map[string]bool{"agency-A": true}
	manager.feedVehicles["lookup-fail"] = []gtfs.Vehicle{{
		ID: &gtfs.VehicleID{ID: "kept"},
	}}
	manager.rebuildMergedRealtimeLocked()

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	payload := encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{{
		Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String("incoming")},
		Trip: &gtfsrt.TripDescriptor{
			TripId:  proto.String("T1"),
			RouteId: proto.String("R1"),
		},
	}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	applied := manager.updateFeedRealtime(context.Background(), RTFeedConfig{
		ID:                  "lookup-fail",
		VehiclePositionsURL: server.URL,
	})

	assert.False(t, applied, "a failed route-agency lookup should not count as a successful poll")
	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	require.NotNil(t, vehicles[0].ID)
	assert.Equal(t, "kept", vehicles[0].ID.ID, "previous vehicles should stay when the lookup fails")
}

func TestUpdateFeedRealtime_ReturnsFalseOnFailure(t *testing.T) {
	// Setup a server that always returns 500 error simulating an outage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	manager := newTestManager()

	cfg := RTFeedConfig{
		ID:                  "fail-feed",
		TripUpdatesURL:      server.URL,
		VehiclePositionsURL: server.URL,
		ServiceAlertsURL:    server.URL,
	}

	hasNewData := manager.updateFeedRealtime(context.Background(), cfg)

	assert.False(t, hasNewData, "Should return false when all fetches fail")
}

// TestStaleFeedRejected verifies that feeds with stale FeedHeader timestamps
// are rejected and vehicles from the newer feed are preserved. This tests
// the feed-level freshness guard that prevents out-of-order feed updates.
func TestStaleFeedRejected(t *testing.T) {
	// Read the test data before creating the server to ensure proper error handling
	data, err := os.ReadFile(filepath.Join("../../testdata", "raba-vehicle-positions.pb"))
	require.NoError(t, err, "failed to read RABA vehicle positions test data")

	// Create a test server that serves the same RABA vehicle data
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(data)
	}))
	defer server.Close()

	manager := newTestManager()
	ctx := context.Background()

	feed := RTFeedConfig{
		ID:                  "freshness-test",
		VehiclePositionsURL: server.URL,
		RefreshInterval:     30,
		Enabled:             true,
	}

	// First poll: load vehicles with a FeedHeader timestamp
	manager.updateFeedRealtime(ctx, feed)
	firstPoll := manager.GetRealTimeVehicles()
	require.NotEmpty(t, firstPoll, "first poll should load vehicles")
	firstCount := len(firstPoll)

	// Verify the feed has a FeedHeader timestamp — this test
	// exercises the freshness guard, which only applies to feeds
	// with a non-zero CreatedAt.
	manager.realTimeMutex.RLock()
	require.NotZero(t, manager.feedVehicleTimestamp[feed.ID],
		"RABA feed must have FeedHeader timestamp for this test to be meaningful")
	manager.realTimeMutex.RUnlock()

	// Simulate a stale feed by manually setting the stored timestamp to a very
	// large value (future timestamp), so the next update will be rejected.
	manager.realTimeMutex.Lock()
	manager.feedVehicleTimestamp[feed.ID] = uint64(time.Now().Add(1 * time.Hour).UnixNano())
	manager.realTimeMutex.Unlock()

	// Second poll: attempt to update with same feed URL (same data, same timestamp)
	// This should be rejected because the stored timestamp is in the future
	manager.updateFeedRealtime(ctx, feed)

	// Verify vehicles from first poll are preserved (not overwritten)
	secondPoll := manager.GetRealTimeVehicles()
	assert.Len(t, secondPoll, firstCount, "stale feed should be rejected, preserving first poll vehicles")

	// Extract vehicle IDs from both polls
	firstIDs := make(map[string]bool)
	for _, v := range firstPoll {
		if v.ID != nil {
			firstIDs[v.ID.ID] = true
		}
	}

	// Verify all vehicles from second poll came from first poll
	for _, v := range secondPoll {
		if v.ID != nil {
			assert.True(t, firstIDs[v.ID.ID], "vehicle should come from first poll, not stale feed")
		}
	}
}

// TestUpdateFeedRealtime_StaleVehicleFeedReportsNoNewData verifies that a
// vehicle feed fetched successfully with an unchanged header timestamp does
// not report new data. That return value is what resets the poller circuit breaker.
func TestUpdateFeedRealtime_StaleVehicleFeedReportsNoNewData(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{
		ID:                  "stale-health",
		VehiclePositionsURL: server.URL,
	}

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	freshVehicle := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-fresh")},
		Timestamp: proto.Uint64(uint64(freshAt.Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{freshVehicle})
	mu.Unlock()

	assert.True(t, manager.updateFeedRealtime(ctx, feed), "a fresh vehicle feed should count as new data")
	require.Len(t, manager.GetRealTimeVehicles(), 1)

	var buf bytes.Buffer
	staleCtx := logging.WithLogger(ctx, logging.NewStructuredLogger(&buf, slog.LevelDebug))
	assert.False(t, manager.updateFeedRealtime(staleCtx, feed), "an unchanged vehicle feed timestamp should not count as new data")
	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	require.NotNil(t, vehicles[0].ID)
	assert.Equal(t, "veh-fresh", vehicles[0].ID.ID)
	logOutput := buf.String()
	assert.Contains(t, logOutput, "skipping_stale_vehicle_realtime_feed")
	assert.NotContains(t, logOutput, "realtime feed update failed")

	newerAt := freshAt.Add(time.Minute)
	newerVehicle := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-newer")},
		Timestamp: proto.Uint64(uint64(newerAt.Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(newerAt, []*gtfsrt.VehiclePosition{newerVehicle})
	mu.Unlock()

	assert.True(t, manager.updateFeedRealtime(ctx, feed), "a newer vehicle feed timestamp should count as new data")
	foundNewer := false
	for _, vehicle := range manager.GetRealTimeVehicles() {
		if vehicle.ID != nil && vehicle.ID.ID == "veh-newer" {
			foundNewer = true
		}
	}
	assert.True(t, foundNewer, "a newer vehicle feed timestamp should be applied")
}

// TestUpdateFeedRealtime_StaleVehiclesWithSuccessfulTripsStillSucceed verifies
// that a stale vehicle feed does not hide a trip update that was actually stored.
func TestUpdateFeedRealtime_StaleVehiclesWithSuccessfulTripsStillSucceed(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	var mu sync.Mutex
	var tripPayload []byte
	vehiclePayload := encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-fresh")},
		Timestamp: proto.Uint64(uint64(freshAt.Unix())),
	}})
	vehicleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(vehiclePayload)
	}))
	defer vehicleServer.Close()

	tripServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(tripPayload)
	}))
	defer tripServer.Close()

	feed := RTFeedConfig{
		ID:                  "mixed-stale-vehicles",
		TripUpdatesURL:      tripServer.URL,
		VehiclePositionsURL: vehicleServer.URL,
	}

	mu.Lock()
	tripPayload = encodeTripFeed(freshAt.Add(time.Minute), "trip-kept", "route-1")
	mu.Unlock()

	assert.True(t, manager.updateFeedRealtime(ctx, feed), "the first poll should store both sub-feeds")

	staleOnly := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-should-not-apply")},
		Timestamp: proto.Uint64(uint64(freshAt.Add(time.Minute).Unix())),
	}
	mu.Lock()
	vehiclePayload = encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{staleOnly})
	tripPayload = encodeTripFeed(freshAt.Add(2*time.Minute), "trip-kept", "route-1")
	mu.Unlock()

	assert.True(t, manager.updateFeedRealtime(ctx, feed), "successful trip updates should still count when vehicles are stale")

	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	require.NotNil(t, vehicles[0].ID)
	assert.Equal(t, "veh-fresh", vehicles[0].ID.ID, "stale vehicle payload should not replace stored vehicles")

	trips := manager.GetRealTimeTrips()
	require.Len(t, trips, 1)
	assert.Equal(t, "trip-kept", trips[0].ID.ID)
}

// TestUpdateFeedRealtime_StaleVehiclesWithFailedTripsStillFail verifies that a
// stale vehicle skip does not hide a trip-update fetch that actually failed.
func TestUpdateFeedRealtime_StaleVehiclesWithFailedTripsStillFail(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	freshAt := time.Unix(1_700_000_000, 0).UTC()
	vehicleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(encodeVehicleFeed(freshAt, []*gtfsrt.VehiclePosition{{
			Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh-fresh")},
			Timestamp: proto.Uint64(uint64(freshAt.Unix())),
		}}))
	}))
	defer vehicleServer.Close()

	tripServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer tripServer.Close()

	feed := RTFeedConfig{
		ID:                  "stale-vehicles-failed-trips",
		TripUpdatesURL:      tripServer.URL,
		VehiclePositionsURL: vehicleServer.URL,
	}

	assert.True(t, manager.updateFeedRealtime(ctx, feed), "the first vehicle poll should count before the feed is stale")

	var buf bytes.Buffer
	staleCtx := logging.WithLogger(ctx, logging.NewStructuredLogger(&buf, slog.LevelDebug))
	assert.False(t, manager.updateFeedRealtime(staleCtx, feed), "a failed trip update should still fail the poll when vehicles are stale")
	assert.Contains(t, buf.String(), "realtime feed update failed")
}

// TestVehicleMerge_StaleIgnored ensures that when a feed update contains a
// vehicle entity whose timestamp is older than the one already stored in the
// manager, the older update is ignored and the existing (newer) record is
// preserved. The feed itself is kept "fresh" so the update is applied at the
// feed level.
func TestVehicleMerge_StaleIgnored(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	// capture logs for verification
	var buf bytes.Buffer
	logger := logging.NewStructuredLogger(&buf, slog.LevelDebug)
	ctx = logging.WithLogger(ctx, logger)

	// create a server whose response can be modified between polls
	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{ID: "test-feed", VehiclePositionsURL: server.URL, RefreshInterval: 30, Enabled: true}

	// first poll: introduce a vehicle with a recent timestamp
	t1 := time.Now()
	vehicle := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh1")},
		Timestamp: proto.Uint64(uint64(t1.Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(t1, []*gtfsrt.VehiclePosition{vehicle})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)
	first := manager.GetRealTimeVehicles()
	require.Len(t, first, 1)
	existing := first[0]
	require.NotNil(t, existing.Timestamp)
	existingTime := *existing.Timestamp

	// second poll: same feed header newer, but vehicle timestamp older
	t2 := t1.Add(time.Second)
	stale := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("veh1")},
		Timestamp: proto.Uint64(uint64(t1.Add(-time.Minute).Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(t2, []*gtfsrt.VehiclePosition{stale})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)

	second := manager.GetRealTimeVehicles()
	require.Len(t, second, 1)
	if second[0].Timestamp == nil {
		t.Fatalf("expected existing timestamp to be preserved, got nil")
	}
	assert.Equal(t, existingTime, *second[0].Timestamp, "stale incoming update should be ignored")

	// log should mention a stale vehicle entity being skipped
	logOutput := buf.String()
	assert.Contains(t, logOutput, "skipping_stale_vehicle_entity")
}

// TestVehicleMerge_StaleRejected_RetainedNotLive verifies that repeated older
// vehicle entities under advancing feed headers do not refresh last-seen, keep
// the previous payload as retained (not live), and leave earlier snapshots intact.
func TestVehicleMerge_StaleRejected_RetainedNotLive(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	t0 := now.Add(-time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t0, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.1, &t0),
	}))

	lastSeenT0 := manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}]
	require.False(t, lastSeenT0.IsZero())
	previousAll := manager.GetRealTimeVehicles()
	previousLive := manager.GetLiveRealTimeVehicles()

	for i, headerOffset := range []time.Duration{10 * time.Second, 20 * time.Second} {
		staleTS := t0.Add(-time.Duration(i+1) * time.Minute)
		manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t0.Add(headerOffset), []*gtfsrt.VehiclePosition{
			positionOnTrip("V1", "trip-x", 47.0-float32(i)*0.1, &staleTS),
		}))

		assert.Equal(t, lastSeenT0, manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}],
			"stale-rejected entity must not refresh last-seen")
		assert.Empty(t, manager.GetLiveRealTimeVehicles(),
			"stale-rejected vehicle must be retained, not live")

		all := manager.GetRealTimeVehicles()
		require.Len(t, all, 1, "retained vehicle must not be duplicated")
		assert.Equal(t, "V1", all[0].ID.ID)
		assert.InDelta(t, 47.1, *all[0].Position.Latitude, 0.001)
		require.NotNil(t, all[0].Timestamp)
		assert.Equal(t, t0.Unix(), all[0].Timestamp.Unix())
	}

	require.Len(t, previousAll, 1)
	assert.InDelta(t, 47.1, *previousAll[0].Position.Latitude, 0.001)
	require.Len(t, previousLive, 1)
	assert.Equal(t, "V1", previousLive[0].ID.ID)
}

// TestVehicleMerge_StaleRejected_ExpiresAtOriginalDeadline verifies that
// repeated older entities do not prevent a vehicle from expiring after its
// original retention deadline.
func TestVehicleMerge_StaleRejected_ExpiresAtOriginalDeadline(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	t0 := now.Add(-2 * time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t0, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.1, &t0),
		positionOnTrip("V2", "trip-y", 47.2, &t0),
	}))

	t1 := t0.Add(time.Minute)
	staleTS1 := t0.Add(-time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t1, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.0, &staleTS1),
		positionOnTrip("V2", "trip-y", 47.3, &t1),
	}))
	require.Len(t, manager.GetRealTimeVehicles(), 2)

	// Simulate V1's original last-seen time passing staleVehicleTimeout.
	manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}] = time.Now().Add(-staleVehicleTimeout - time.Minute)

	t2 := t1.Add(time.Minute)
	staleTS2 := t0.Add(-2 * time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t2, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 46.9, &staleTS2),
		positionOnTrip("V2", "trip-y", 47.4, &t2),
	}))

	all := manager.GetRealTimeVehicles()
	require.Len(t, all, 1, "expired stale-rejected vehicle must be removed")
	assert.Equal(t, "V2", all[0].ID.ID)
	_, stillTracked := manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}]
	assert.False(t, stillTracked, "expired vehicle should be deleted from last-seen map")
}

// TestVehicleMerge_StaleRejected_AcceptedVehicleWinsTrip verifies that when an
// older entity for V1 is rejected and an accepted live vehicle V2 takes trip-x,
// V2 owns the trip without duplication and earlier snapshots remain unchanged.
func TestVehicleMerge_StaleRejected_AcceptedVehicleWinsTrip(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	t0 := now.Add(-2 * time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t0, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.1, &t0),
	}))

	previousAll := manager.GetRealTimeVehicles()
	previousLive := manager.GetLiveRealTimeVehicles()

	for i, headerOffset := range []time.Duration{time.Minute, 2 * time.Minute} {
		tCurr := t0.Add(headerOffset)
		staleTS := t0.Add(-time.Duration(i+1) * time.Minute)
		manager.updateFeedRealtime(ctx, serveVehicleFeed(t, tCurr, []*gtfsrt.VehiclePosition{
			positionOnTrip("V1", "trip-x", 47.0-float32(i)*0.1, &staleTS),
			positionOnTrip("V2", "trip-x", 47.4+float32(i)*0.1, &tCurr),
		}))

		owner := mustGetVehicleForTrip(t, manager, ctx, "trip-x")
		require.NotNil(t, owner)
		assert.Equal(t, "V2", owner.ID.ID)

		routeVehicles := manager.mergedRealtime().vehiclesByRoute["route-x"]
		require.Len(t, routeVehicles, 1, "only the accepted live vehicle should be listed on the route")
		assert.Equal(t, "V2", routeVehicles[0].ID.ID)

		live := manager.GetLiveRealTimeVehicles()
		require.Len(t, live, 1)
		assert.Equal(t, "V2", live[0].ID.ID)

		all := manager.GetRealTimeVehicles()
		require.Len(t, all, 2, "V1 should be retained once without duplication")
		for _, v := range all {
			if v.ID.ID == "V1" {
				assert.Nil(t, v.Trip, "retained V1 must release trip-x to accepted V2")
			}
		}
	}

	require.Len(t, previousAll, 1)
	require.NotNil(t, previousAll[0].Trip)
	assert.Equal(t, "trip-x", previousAll[0].Trip.ID.ID)
	require.Len(t, previousLive, 1)
	require.NotNil(t, previousLive[0].Trip)
	assert.Equal(t, "trip-x", previousLive[0].Trip.ID.ID)
}

// TestVehicleMerge_StaleRejected_FreshUpdateReactivates verifies that a fresh
// accepted update for a vehicle previously retained due to stale rejection
// refreshes last-seen and makes the vehicle live again.
func TestVehicleMerge_StaleRejected_FreshUpdateReactivates(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	t0 := now.Add(-2 * time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t0, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.1, &t0),
	}))
	lastSeenT0 := manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}]

	t1 := t0.Add(time.Minute)
	staleTS := t0.Add(-time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t1, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.0, &staleTS),
	}))
	require.Empty(t, manager.GetLiveRealTimeVehicles(), "V1 should be retained, not live")

	backdated := lastSeenT0.Add(-time.Minute)
	manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}] = backdated

	t2 := t1.Add(time.Minute)
	manager.updateFeedRealtime(ctx, serveVehicleFeed(t, t2, []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.6, &t2),
	}))

	live := manager.GetLiveRealTimeVehicles()
	require.Len(t, live, 1)
	assert.Equal(t, "V1", live[0].ID.ID)
	assert.InDelta(t, 47.6, *live[0].Position.Latitude, 0.001)
	require.NotNil(t, live[0].Timestamp)
	assert.Equal(t, t2.Unix(), live[0].Timestamp.Unix())

	require.Len(t, manager.GetRealTimeVehicles(), 1)
	lastSeenT2 := manager.feedVehicleLastSeen["test-feed"][vehicleKey{id: "V1"}]
	assert.True(t, lastSeenT2.After(backdated),
		"fresh accepted update must refresh last-seen")
}

// TestVehicleMerge_MixedFreshAndStale sends a feed that contains both a newer
// and an older vehicle update relative to the manager's existing state. The
// fresh entity should update while the stale one should be preserved.
func TestVehicleMerge_MixedFreshAndStale(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{ID: "mixed-feed", VehiclePositionsURL: server.URL, RefreshInterval: 30, Enabled: true}

	// initial state: only vehicle A at time tA
	tA := time.Now()
	vehA := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("A")},
		Timestamp: proto.Uint64(uint64(tA.Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(tA, []*gtfsrt.VehiclePosition{vehA})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)

	// second update: A arrives stale, B arrives fresh
	tBheader := tA.Add(time.Second)
	staleA := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("A")},
		Timestamp: proto.Uint64(uint64(tA.Add(-time.Minute).Unix())),
	}
	freshB := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("B")},
		Timestamp: proto.Uint64(uint64(tA.Add(time.Minute).Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(tBheader, []*gtfsrt.VehiclePosition{staleA, freshB})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)

	vehicles := manager.GetRealTimeVehicles()
	assert.Len(t, vehicles, 2)
	var foundA, foundB bool
	for _, v := range vehicles {
		if v.ID != nil && v.ID.ID == "A" {
			foundA = true
			assert.Equal(t, tA.Unix(), v.Timestamp.Unix(), "A should retain original timestamp")
		}
		if v.ID != nil && v.ID.ID == "B" {
			foundB = true
			assert.Equal(t, tA.Add(time.Minute).Unix(), v.Timestamp.Unix(), "B should be updated with fresh timestamp")
		}
	}
	assert.True(t, foundA && foundB, "both vehicles should be present")
}

// TestVehicleMerge_MissingTimestamp ensures that an incoming update with a
// nil timestamp does not crash and is treated as non-stale. In other words,
// the updated record (with nil timestamp) replaces the previous one.
func TestVehicleMerge_MissingTimestamp(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{ID: "nil-ts-feed", VehiclePositionsURL: server.URL, RefreshInterval: 30, Enabled: true}

	// initial poll with a timestamped vehicle
	t0 := time.Now()
	veh := &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("nilveh")},
		Timestamp: proto.Uint64(uint64(t0.Unix())),
	}
	mu.Lock()
	payload = encodeVehicleFeed(t0, []*gtfsrt.VehiclePosition{veh})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)

	// second poll: same vehicle but timestamp field omitted
	t1 := t0.Add(time.Second)
	nilVeh := &gtfsrt.VehiclePosition{
		Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String("nilveh")},
		// Timestamp left nil
	}
	mu.Lock()
	payload = encodeVehicleFeed(t1, []*gtfsrt.VehiclePosition{nilVeh})
	mu.Unlock()
	manager.updateFeedRealtime(ctx, feed)

	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1)
	assert.Nil(t, vehicles[0].Timestamp, "incoming nil timestamp should replace existing")
}

func TestVehicleMerge_EpochZeroHeaderTimestamp(t *testing.T) {
	manager := newTestManager()
	ctx := context.Background()

	var mu sync.Mutex
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	feed := RTFeedConfig{
		ID:                  "epoch-zero-feed",
		AgencyIDs:           []string{"40"},
		VehiclePositionsURL: server.URL,
		RefreshInterval:     30,
		Enabled:             true,
	}
	veh := &gtfsrt.VehiclePosition{
		Vehicle:  &gtfsrt.VehicleDescriptor{Id: proto.String("epochveh")},
		Position: &gtfsrt.Position{Latitude: proto.Float32(47.6), Longitude: proto.Float32(-122.3)},
	}
	mu.Lock()
	payload = encodeVehicleFeed(time.Unix(0, 0), []*gtfsrt.VehiclePosition{veh})
	mu.Unlock()

	before := time.Now()
	manager.updateFeedRealtime(ctx, feed)

	vehicles := manager.GetRealTimeVehicles()
	require.Len(t, vehicles, 1, "a feed whose header timestamp is 0 must still be applied")

	positions := manager.VehiclePositionsForAgency("40")
	require.Len(t, positions.Vehicles, 1, "the vehicle must be exported for its agency")
	assert.False(t, positions.Timestamp.Before(before),
		"export timestamp must fall back to the fetch time, not the epoch")
}

func TestNewVehicleKey(t *testing.T) {
	tests := []struct {
		name string
		id   gtfs.VehicleID
		want vehicleKey
	}{
		{"id only", gtfs.VehicleID{ID: "veh1"}, vehicleKey{id: "veh1"}},
		{"id takes precedence over label", gtfs.VehicleID{ID: "veh1", Label: "101"}, vehicleKey{id: "veh1"}},
		{"label only", gtfs.VehicleID{Label: "101"}, vehicleKey{label: "101"}},
		{"label takes precedence over license plate", gtfs.VehicleID{Label: "101", LicensePlate: "ABC123"}, vehicleKey{label: "101"}},
		{"license plate only", gtfs.VehicleID{LicensePlate: "ABC123"}, vehicleKey{licensePlate: "ABC123"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, newVehicleKey(&tc.id))
		})
	}
}

func TestNewVehicleKey_IDNeverMatchesLabel(t *testing.T) {
	realID := newVehicleKey(&gtfs.VehicleID{ID: "label:101"})
	labelOnly := newVehicleKey(&gtfs.VehicleID{Label: "101"})
	sameTextLabel := newVehicleKey(&gtfs.VehicleID{Label: "label:101"})

	assert.NotEqual(t, realID, labelOnly)
	assert.NotEqual(t, realID, sameTextLabel)
}

// labelOnlyPosition builds a VehiclePosition whose descriptor has a label but no id.
func labelOnlyPosition(label string, latitude float32, timestamp time.Time) *gtfsrt.VehiclePosition {
	return &gtfsrt.VehiclePosition{
		Vehicle:   &gtfsrt.VehicleDescriptor{Label: proto.String(label)},
		Position:  &gtfsrt.Position{Latitude: proto.Float32(latitude), Longitude: proto.Float32(-122.3)},
		Timestamp: proto.Uint64(uint64(timestamp.Unix())),
	}
}

// labelOnlyVehicle builds the parsed form of labelOnlyPosition.
func labelOnlyVehicle(label string, latitude float32, timestamp time.Time) gtfs.Vehicle {
	longitude := float32(-122.3)
	return gtfs.Vehicle{
		ID:        &gtfs.VehicleID{Label: label},
		Position:  &gtfs.Position{Latitude: &latitude, Longitude: &longitude},
		Timestamp: &timestamp,
	}
}

// vehiclesByLabel indexes the current realtime vehicles by label, failing on duplicates.
func vehiclesByLabel(t *testing.T, manager *Manager) map[string]gtfs.Vehicle {
	t.Helper()
	byLabel := make(map[string]gtfs.Vehicle)
	for _, v := range manager.GetRealTimeVehicles() {
		require.NotContains(t, byLabel, v.ID.Label, "vehicle %q appears more than once", v.ID.Label)
		byLabel[v.ID.Label] = v
	}
	return byLabel
}

// serveVehicleFeed serves the given positions as a vehicle positions feed.
func serveVehicleFeed(t *testing.T, createdAt time.Time, positions []*gtfsrt.VehiclePosition) RTFeedConfig {
	t.Helper()
	payload := encodeVehicleFeed(createdAt, positions)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(server.Close)
	return RTFeedConfig{ID: "test-feed", VehiclePositionsURL: server.URL, RefreshInterval: 30, Enabled: true}
}

// TestVehicleMerge_LabelOnlyVehicles checks that vehicles identified only by a
// label are merged independently. Bus 101 is seeded last, so if both buses
// shared one key, bus 102's update would be compared with bus 101's newer
// timestamp, dropped as stale, and replaced by a copy of bus 101.
func TestVehicleMerge_LabelOnlyVehicles(t *testing.T) {
	manager := newTestManager()
	now := time.Now().Truncate(time.Second)
	manager.feedVehicles["test-feed"] = []gtfs.Vehicle{
		labelOnlyVehicle("102", 47.2, now.Add(-90*time.Second)),
		labelOnlyVehicle("101", 47.1, now.Add(-25*time.Second)),
	}

	bus102Timestamp := now.Add(-60 * time.Second)
	feed := serveVehicleFeed(t, now, []*gtfsrt.VehiclePosition{
		labelOnlyPosition("101", 47.3, now.Add(-5*time.Second)),
		labelOnlyPosition("102", 47.4, bus102Timestamp),
	})
	manager.updateFeedRealtime(context.Background(), feed)

	byLabel := vehiclesByLabel(t, manager)
	require.Len(t, byLabel, 2)
	assert.InDelta(t, 47.3, *byLabel["101"].Position.Latitude, 0.001)
	assert.InDelta(t, 47.4, *byLabel["102"].Position.Latitude, 0.001)
	assert.Equal(t, bus102Timestamp.Unix(), byLabel["102"].Timestamp.Unix())
}

// TestVehicleMerge_LabelOnlyVehicleRetained checks that a label-only vehicle
// missing from one update is retained even while another label-only vehicle
// is still reported.
func TestVehicleMerge_LabelOnlyVehicleRetained(t *testing.T) {
	manager := newTestManager()
	now := time.Now().Truncate(time.Second)

	firstFeed := serveVehicleFeed(t, now.Add(-30*time.Second), []*gtfsrt.VehiclePosition{
		labelOnlyPosition("101", 47.1, now.Add(-35*time.Second)),
		labelOnlyPosition("102", 47.2, now.Add(-40*time.Second)),
	})
	manager.updateFeedRealtime(context.Background(), firstFeed)

	secondFeed := serveVehicleFeed(t, now, []*gtfsrt.VehiclePosition{
		labelOnlyPosition("101", 47.3, now.Add(-5*time.Second)),
	})
	manager.updateFeedRealtime(context.Background(), secondFeed)

	byLabel := vehiclesByLabel(t, manager)
	require.Len(t, byLabel, 2, "bus 102 should be retained within the stale-vehicle window")
	assert.InDelta(t, 47.3, *byLabel["101"].Position.Latitude, 0.001)
	assert.InDelta(t, 47.2, *byLabel["102"].Position.Latitude, 0.001)
}

// positionOnTrip builds a VehiclePosition for a vehicle serving the given trip
// on route-x. A nil timestamp leaves the optional GTFS-RT timestamp unset.
func positionOnTrip(vehicleID, tripID string, latitude float32, timestamp *time.Time) *gtfsrt.VehiclePosition {
	position := &gtfsrt.VehiclePosition{
		Vehicle:  &gtfsrt.VehicleDescriptor{Id: proto.String(vehicleID)},
		Trip:     &gtfsrt.TripDescriptor{TripId: proto.String(tripID), RouteId: proto.String("route-x")},
		Position: &gtfsrt.Position{Latitude: proto.Float32(latitude), Longitude: proto.Float32(-122.3)},
	}
	if timestamp != nil {
		position.Timestamp = proto.Uint64(uint64(timestamp.Unix()))
	}
	return position
}

// TestVehicleMerge_RetainedVehicleReleasesTakenTrip checks that when a vehicle
// drops out of the feed and another vehicle takes over its trip, the trip
// resolves to the live vehicle in every index, whatever the timestamps say,
// while the old vehicle is still retained.
func TestVehicleMerge_RetainedVehicleReleasesTakenTrip(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	older := now.Add(-time.Minute)
	slightlyOlder := now.Add(-10 * time.Second)

	tests := []struct {
		name              string
		retainedTimestamp *time.Time
		liveTimestamp     *time.Time
	}{
		{"live report is newer", &older, &now},
		{"no per-vehicle timestamps", nil, nil},
		{"retained report is newer than the live one", &now, &slightlyOlder},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestManager()
			manager.updateFeedRealtime(context.Background(), serveVehicleFeed(t, now.Add(-time.Minute), []*gtfsrt.VehiclePosition{
				positionOnTrip("V1", "trip-x", 47.1, tc.retainedTimestamp),
			}))

			// The second update covers V1 being released; the third covers it
			// staying released while still retained.
			for i, feedTime := range []time.Time{now.Add(-30 * time.Second), now} {
				manager.updateFeedRealtime(context.Background(), serveVehicleFeed(t, feedTime, []*gtfsrt.VehiclePosition{
					positionOnTrip("V2", "trip-x", 47.4+float32(i)/10, tc.liveTimestamp),
				}))

				vehicle := mustGetVehicleForTrip(t, manager, context.Background(), "trip-x")
				require.NotNil(t, vehicle)
				assert.Equal(t, "V2", vehicle.ID.ID)

				routeVehicles := manager.mergedRealtime().vehiclesByRoute["route-x"]
				require.Len(t, routeVehicles, 1, "only the live vehicle should be listed on the route")
				assert.Equal(t, "V2", routeVehicles[0].ID.ID)

				vehicles := manager.GetRealTimeVehicles()
				require.Len(t, vehicles, 2, "V1 should still be retained within the stale-vehicle window")
				for _, v := range vehicles {
					if v.ID.ID == "V1" {
						assert.Nil(t, v.Trip, "retained V1 should no longer claim trip-x")
					}
				}
			}
		})
	}
}

// TestVehicleMerge_RetainedVehicleKeepsUntakenTrip checks that a retained
// vehicle keeps its trip while no other vehicle serves it.
func TestVehicleMerge_RetainedVehicleKeepsUntakenTrip(t *testing.T) {
	manager := newTestManager()
	now := time.Now().Truncate(time.Second)

	manager.updateFeedRealtime(context.Background(), serveVehicleFeed(t, now.Add(-30*time.Second), []*gtfsrt.VehiclePosition{
		positionOnTrip("V1", "trip-x", 47.1, nil),
	}))
	previousLive := manager.GetLiveRealTimeVehicles()
	manager.updateFeedRealtime(context.Background(), serveVehicleFeed(t, now, []*gtfsrt.VehiclePosition{
		positionOnTrip("V2", "trip-y", 47.4, nil),
	}))

	vehicle := mustGetVehicleForTrip(t, manager, context.Background(), "trip-x")
	require.NotNil(t, vehicle)
	assert.Equal(t, "V1", vehicle.ID.ID)
	require.Len(t, manager.GetRealTimeVehicles(), 2, "retention must remain unchanged")
	live := manager.GetLiveRealTimeVehicles()
	require.Len(t, live, 1)
	assert.Equal(t, "V2", live[0].ID.ID)
	require.Len(t, previousLive, 1)
	assert.Equal(t, "V1", previousLive[0].ID.ID, "publishing a feed must not mutate an earlier snapshot")
}

// TestVehicleMerge_RetainedVehicleReleasesTripTakenInAnotherFeed checks that a
// retained vehicle loses its trip to a live vehicle from a different feed,
// whichever feed sorts first.
func TestVehicleMerge_RetainedVehicleReleasesTripTakenInAnotherFeed(t *testing.T) {
	tests := []struct {
		name          string
		retainedFeed  string
		liveFeed      string
		liveTripID    string
		takerDropsOut bool
		wantTripOwner string
	}{
		{"retained feed sorts first", "feed-a", "feed-b", "trip-x", false, "V2"},
		{"retained feed sorts last", "feed-b", "feed-a", "trip-x", false, "V2"},
		{"live vehicle serves another trip", "feed-a", "feed-b", "trip-y", false, "V1"},
		{"taker drops out, retained feed sorts first", "feed-a", "feed-b", "trip-x", true, "V2"},
		{"taker drops out, retained feed sorts last", "feed-b", "feed-a", "trip-x", true, "V2"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestManager()
			now := time.Now().Truncate(time.Second)
			updateFeed := func(feedID string, feedTime time.Time, positions ...*gtfsrt.VehiclePosition) {
				feed := serveVehicleFeed(t, feedTime, positions)
				feed.ID = feedID
				manager.updateFeedRealtime(context.Background(), feed)
			}

			updateFeed(tc.retainedFeed, now.Add(-time.Minute), positionOnTrip("V1", "trip-x", 47.1, nil))
			updateFeed(tc.retainedFeed, now.Add(-30*time.Second))
			updateFeed(tc.liveFeed, now, positionOnTrip("V2", tc.liveTripID, 47.4, nil))
			if tc.takerDropsOut {
				// Both vehicles are now retained; V1 must not get the trip back.
				updateFeed(tc.liveFeed, now.Add(30*time.Second))
			}

			vehicle := mustGetVehicleForTrip(t, manager, context.Background(), "trip-x")
			require.NotNil(t, vehicle)
			assert.Equal(t, tc.wantTripOwner, vehicle.ID.ID)

			var routeVehicleIDs []string
			for _, v := range manager.mergedRealtime().vehiclesByRoute["route-x"] {
				if v.Trip.ID.ID == "trip-x" {
					routeVehicleIDs = append(routeVehicleIDs, v.ID.ID)
				}
			}
			assert.Equal(t, []string{tc.wantTripOwner}, routeVehicleIDs, "only the trip's owner should be listed on it")
			assert.Len(t, manager.GetRealTimeVehicles(), 2, "V1 should still be retained within the stale-vehicle window")
		})
	}
}

// TestIsVehicleStale verifies the isVehicleStale function correctly compares
// vehicle timestamps to determine staleness.
func TestIsVehicleStale(t *testing.T) {
	tests := []struct {
		name     string
		existing gtfs.Vehicle
		incoming gtfs.Vehicle
		want     bool
	}{
		{
			name: "both timestamps present, incoming older",
			existing: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			incoming: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(900, 0)),
			},
			want: true, // incoming is older, so it's stale
		},
		{
			name: "both timestamps present, incoming newer",
			existing: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(900, 0)),
			},
			incoming: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			want: false, // incoming is newer, not stale
		},
		{
			name: "both timestamps present, equal",
			existing: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			incoming: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			want: false, // equal timestamps are not considered stale
		},
		{
			name: "existing timestamp nil",
			existing: gtfs.Vehicle{
				Timestamp: nil,
			},
			incoming: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			want: false, // cannot compare when existing is nil
		},
		{
			name: "incoming timestamp nil",
			existing: gtfs.Vehicle{
				Timestamp: ptr(time.Unix(1000, 0)),
			},
			incoming: gtfs.Vehicle{
				Timestamp: nil,
			},
			want: false, // cannot compare when incoming is nil
		},
		{
			name: "both timestamps nil",
			existing: gtfs.Vehicle{
				Timestamp: nil,
			},
			incoming: gtfs.Vehicle{
				Timestamp: nil,
			},
			want: false, // cannot compare when both are nil
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isVehicleStale(tt.existing, tt.incoming)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestGetAlertsByIDs_RouteScoping verifies that route-level alert matching
// only fires for entities that have routeId with no stopId restriction.
// Entities with {routeId + stopId} are stop-specific and must NOT bleed into route level alerts.
func TestGetAlertsByIDs_RouteScoping(t *testing.T) {
	routeID := "route123"
	otherRoute := "other"
	stopID := "stop456"
	agencyID := "agency40"

	tests := []struct {
		name        string
		entities    []gtfs.AlertInformedEntity
		expectMatch bool
	}{
		{
			name:        "route-only entity matches",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &routeID}},
			expectMatch: true,
		},
		{
			name:        "route+agency entity (no stop) matches",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &routeID, AgencyID: &agencyID}},
			expectMatch: true,
		},
		{
			name:        "route+stop entity does not match route query",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &routeID, StopID: &stopID}},
			expectMatch: false,
		},
		{
			name:        "route+agency+stop entity does not match route query",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &routeID, AgencyID: &agencyID, StopID: &stopID}},
			expectMatch: false,
		},
		{
			name: "mixed entities: route+stop and route-only — matches via route-only",
			entities: []gtfs.AlertInformedEntity{
				{RouteID: &routeID, StopID: &stopID},
				{RouteID: &routeID},
			},
			expectMatch: true,
		},
		{
			name:        "route+trip entity does not match route query",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &routeID, TripID: &gtfs.TripID{ID: "t1"}}},
			expectMatch: false,
		},
		{
			name:        "different route does not match",
			entities:    []gtfs.AlertInformedEntity{{RouteID: &otherRoute}},
			expectMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &Manager{
				realTimeMutex: sync.RWMutex{},
				feedAlerts: map[string][]gtfs.Alert{
					"feed-0": {{ID: "alert1", InformedEntities: tt.entities}},
				},
			}
			manager.rebuildMergedRealtimeLocked()
			alerts := manager.GetAlertsByIDs("", routeID, "")
			if tt.expectMatch {
				assert.Len(t, alerts, 1)
			} else {
				assert.Empty(t, alerts)
			}
		})
	}
}

// TestAlertIndex_RouteTripEntityIndexedUnderByTrip verifies the positive path of the
// {routeID+tripID} scoping rule: such an entity is excluded from byRoute (covered by
// TestGetAlertsByIDs_RouteScoping) but must still appear in byTrip so trip-scoped
// lookups find it.
func TestAlertIndex_RouteTripEntityIndexedUnderByTrip(t *testing.T) {
	routeID := "route123"
	tripID := gtfs.TripID{ID: "trip456"}

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID, TripID: &tripID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	tripAlerts := manager.GetAlertsByIDs(tripID.ID, "", "")
	assert.Len(t, tripAlerts, 1, "{routeID+tripID} entity should be indexed under byTrip")
	assert.Equal(t, "alert1", tripAlerts[0].ID)

	routeAlerts := manager.GetAlertsByIDs("", routeID, "")
	assert.Empty(t, routeAlerts, "{routeID+tripID} entity must NOT appear in byRoute")
}

// TestGetAlertsByIDs_AgencyScoping verifies that agency-wide matching only fires
// for entities that have agencyId with no route, trip or stop restriction.
func TestGetAlertsByIDs_AgencyScoping(t *testing.T) {
	agencyID := "agency40"
	routeID := "route123"
	tripID := gtfs.TripID{ID: "trip456"}

	tests := []struct {
		name        string
		entities    []gtfs.AlertInformedEntity
		expectMatch bool
	}{
		{
			name:        "agency-only entity matches",
			entities:    []gtfs.AlertInformedEntity{{AgencyID: &agencyID}},
			expectMatch: true,
		},
		{
			name:        "agency+route entity does not match agency-only query",
			entities:    []gtfs.AlertInformedEntity{{AgencyID: &agencyID, RouteID: &routeID}},
			expectMatch: false,
		},
		{
			name:        "agency+trip entity does not match agency-only query",
			entities:    []gtfs.AlertInformedEntity{{AgencyID: &agencyID, TripID: &tripID}},
			expectMatch: false,
		},
		{
			// {agencyID+stopID} is stop-specific: it is filed in byStop only, so an
			// agency-only lookup must not match it (as in Java's AffectsAgencyKeyFactory).
			name:        "agency+stop entity does not match agency-only query",
			entities:    []gtfs.AlertInformedEntity{{AgencyID: &agencyID, StopID: func() *string { s := "stop99"; return &s }()}},
			expectMatch: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &Manager{
				realTimeMutex: sync.RWMutex{},
				feedAlerts: map[string][]gtfs.Alert{
					"feed-0": {{ID: "alert1", InformedEntities: tt.entities}},
				},
			}
			manager.rebuildMergedRealtimeLocked()
			alerts := manager.GetAlertsByIDs("", "", agencyID)
			if tt.expectMatch {
				assert.Len(t, alerts, 1)
			} else {
				assert.Empty(t, alerts)
			}
		})
	}
}

func TestAlertIndex_ByTripID(t *testing.T) {
	tripID := gtfs.TripID{ID: "trip1"}
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{TripID: &tripID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsByIDs("trip1", "", "")

	require.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_ByRouteID(t *testing.T) {
	routeID := "route1"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsByIDs("", "route1", "")

	require.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_ByAgencyID(t *testing.T) {
	agencyID := "agency1"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agencyID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsByIDs("", "", "agency1")

	require.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_ByStopID(t *testing.T) {
	stopID := "stop1"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsForStop("stop1", "")

	require.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_Deduplication(t *testing.T) {
	tripID := gtfs.TripID{ID: "trip1"}
	routeID := "route1"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID: "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{
						{TripID: &tripID},
						{RouteID: &routeID},
					},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	// Querying by both trip and route should return the alert exactly once.
	alerts := manager.GetAlertsByIDs("trip1", "route1", "")

	require.Len(t, alerts, 1)
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_EmptyAlerts(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts:    map[string][]gtfs.Alert{},
	}
	manager.rebuildMergedRealtimeLocked()

	assert.Empty(t, manager.GetAlertsByIDs("trip1", "route1", "agency1"))
	assert.Empty(t, manager.GetAlertsForStop("stop1", ""))
}

func TestAlertIndex_NoDuplicatesFromRepeatedEntityKeys(t *testing.T) {
	stopID := "stop1"
	routeID := "route1"
	tripID := gtfs.TripID{ID: "trip1"}
	agencyID := "agency1"

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID: "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{
						{StopID: &stopID},
						{StopID: &stopID},
						{RouteID: &routeID},
						{RouteID: &routeID},
						{TripID: &tripID},
						{TripID: &tripID},
						{AgencyID: &agencyID},
						{AgencyID: &agencyID},
					},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	assert.Len(t, manager.GetAlertsForStop("stop1", ""), 1)
	assert.Len(t, manager.GetAlertsByIDs("trip1", "route1", "agency1"), 1)
}

func TestAlertIndex_EmptyIDAlertExcluded(t *testing.T) {
	stopID := "stop1"
	tripID := gtfs.TripID{ID: "trip1"}

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "",
					InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}, {TripID: &tripID}},
				},
				{
					ID:               "alert-valid",
					InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	stopAlerts := manager.GetAlertsForStop("stop1", "")
	require.Len(t, stopAlerts, 1)
	assert.Equal(t, "alert-valid", stopAlerts[0].ID)

	tripAlerts := manager.GetAlertsByIDs("trip1", "", "")
	assert.Empty(t, tripAlerts)
}

// TestAlertIndex_AgencyStopEntityIndexedByStopOnly verifies the agency+stop
// scoping rule: an entity with both agencyID and stopID is filed in byStop (so
// stop-scoped lookups find it) but not in byAgency, so it doesn't reach every
// trip of the agency.
func TestAlertIndex_AgencyStopEntityIndexedByStopOnly(t *testing.T) {
	agencyID := "agency40"
	stopID := "stop99"

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agencyID, StopID: &stopID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	stopAlerts := manager.GetAlertsForStop(stopID, "")
	assert.Len(t, stopAlerts, 1, "agency+stop entity should appear in byStop")
	assert.Equal(t, "alert1", stopAlerts[0].ID)

	agencyAlerts := manager.GetAlertsByIDs("unrelated-trip", "unrelated-route", agencyID)
	assert.Empty(t, agencyAlerts, "agency+stop entity should not reach other trips of the agency")
}

func TestGetAlertsForStop_IncludesStopAgencyAlerts(t *testing.T) {
	agencyID := "agency40"
	otherAgencyID := "agency41"
	stopID := "stop99"

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{ID: "stop-alert", InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}}},
				{ID: "agency-alert", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agencyID}}},
				{ID: "other-agency-alert", InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &otherAgencyID}}},
				{ID: "stop-and-agency-alert", InformedEntities: []gtfs.AlertInformedEntity{
					{StopID: &stopID},
					{AgencyID: &agencyID},
				}},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	tests := []struct {
		name     string
		stopID   string
		agencyID string
		wantIDs  []string
	}{
		{"stop and its agency", stopID, agencyID, []string{"stop-alert", "stop-and-agency-alert", "agency-alert"}},
		{"stop without an agency", stopID, "", []string{"stop-alert", "stop-and-agency-alert"}},
		{"stop with no alerts of its own", "quiet-stop", agencyID, []string{"agency-alert", "stop-and-agency-alert"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotIDs []string
			for _, alert := range manager.GetAlertsForStop(tt.stopID, tt.agencyID) {
				gotIDs = append(gotIDs, alert.ID)
			}
			assert.Equal(t, tt.wantIDs, gotIDs)
		})
	}
}

// TestAlertIndex_RouteStopEntityIndexedByRouteStop verifies that a {routeID+stopID}
// entity is filed only under byRouteStop — not byRoute (route-wide) and not byStop
// (pure-stop / agency+stop). Arrivals resolve it via GetAlertsForRouteStop.
func TestAlertIndex_RouteStopEntityIndexedByRouteStop(t *testing.T) {
	routeID := "route40"
	stopID := "stop99"

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID, StopID: &stopID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	routeStopAlerts := manager.GetAlertsForRouteStop(routeID, stopID)
	assert.Len(t, routeStopAlerts, 1, "route+stop entity should appear in byRouteStop")
	assert.Equal(t, "alert1", routeStopAlerts[0].ID)

	assert.Empty(t, manager.GetAlertsForStop(stopID, ""), "route+stop entity must NOT appear in byStop")
	assert.Empty(t, manager.GetAlertsByIDs("", routeID, ""), "route+stop entity must NOT appear in byRoute")
	assert.Empty(t, manager.GetAlertsForRouteStop(routeID, "other-stop"))
	assert.Empty(t, manager.GetAlertsForRouteStop("", stopID))
}

// TestAlertIndex_TripStopEntityIndexedByTripStop verifies that a {tripID+stopID}
// entity is filed only under byTripStop — not byTrip (trip-wide) and not byStop.
func TestAlertIndex_TripStopEntityIndexedByTripStop(t *testing.T) {
	tripID := gtfs.TripID{ID: "trip99"}
	stopID := "stop99"

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID:               "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{TripID: &tripID, StopID: &stopID}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	tripStopAlerts := manager.GetAlertsForTripStop(tripID.ID, stopID)
	assert.Len(t, tripStopAlerts, 1, "trip+stop entity should appear in byTripStop")
	assert.Equal(t, "alert1", tripStopAlerts[0].ID)

	assert.Empty(t, manager.GetAlertsByIDs(tripID.ID, "", ""), "trip+stop entity must NOT appear in byTrip")
	assert.Empty(t, manager.GetAlertsForStop(stopID, ""), "trip+stop entity must NOT appear in byStop")
	assert.Empty(t, manager.GetAlertsForTripStop(tripID.ID, "other-stop"))
	assert.Empty(t, manager.GetAlertsForTripStop("", stopID))
}

// TestAlertIndex_EmptyTripIDWithStopStaysInByStop verifies that a Trip descriptor
// go-gtfs keeps with an empty trip_id (route, direction, and start time/date)
// is not filed under byTripStop. Arrivals look up a raw trip_id, so the stop
// match main already served has to stay in byStop.
func TestAlertIndex_EmptyTripIDWithStopStaysInByStop(t *testing.T) {
	stopID := "stop99"
	routeID := "route40"
	trip := gtfs.TripID{
		ID:           "",
		RouteID:      "route1",
		DirectionID:  gtfs.DirectionID_True,
		HasStartTime: true,
		HasStartDate: true,
	}

	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{
					ID: "alert1",
					InformedEntities: []gtfs.AlertInformedEntity{{
						TripID:  &trip,
						RouteID: &routeID,
						StopID:  &stopID,
					}},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	stopAlerts := manager.GetAlertsForStop(stopID, "")
	assert.Len(t, stopAlerts, 1, "empty trip_id with a stop stays stop-scoped")
	assert.Equal(t, "alert1", stopAlerts[0].ID)
	assert.Empty(t, manager.GetAlertsForTripStop("", stopID))
	assert.Empty(t, manager.GetAlertsForTripStop("route1", stopID))
	assert.Empty(t, manager.GetAlertsForRouteStop(routeID, stopID), "unresolved trip descriptor is not a route+stop selector")
	assert.Empty(t, manager.GetAlertsByIDs("", routeID, ""))
}

// TestAlertIndex_AllEmptyArgsReturnsNil verifies that GetAlertsByIDs returns nil
// (not an allocated empty slice) when all three arguments are empty strings.
func TestAlertIndex_AllEmptyArgsReturnsNil(t *testing.T) {
	stopID := "stop1"
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{ID: "alert1", InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}}},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	result := manager.GetAlertsByIDs("", "", "")
	assert.Nil(t, result, "GetAlertsByIDs with all empty args should return nil")
}

func TestMockAddAlert_IndexIsImmediatelySynced(t *testing.T) {
	stopID := "stop-mock"
	routeID := "route-mock"
	tripID := gtfs.TripID{ID: "trip-mock"}
	agencyID := "agency-mock"

	manager := &Manager{realTimeMutex: sync.RWMutex{}}
	manager.MockAddAlert("feed-0", gtfs.Alert{
		ID: "alert-synced",
		InformedEntities: []gtfs.AlertInformedEntity{
			{StopID: &stopID},
			{RouteID: &routeID},
			{TripID: &tripID},
			{AgencyID: &agencyID},
		},
	})

	t.Run("byStop bucket is populated", func(t *testing.T) {
		alerts := manager.GetAlertsForStop(stopID, "")
		require.Len(t, alerts, 1)
		assert.Equal(t, "alert-synced", alerts[0].ID)
	})

	t.Run("byTrip bucket is populated", func(t *testing.T) {
		alerts := manager.GetAlertsByIDs(tripID.ID, "", "")
		require.Len(t, alerts, 1)
		assert.Equal(t, "alert-synced", alerts[0].ID)
	})

	t.Run("byRoute bucket is populated", func(t *testing.T) {
		alerts := manager.GetAlertsByIDs("", routeID, "")
		require.Len(t, alerts, 1)
		assert.Equal(t, "alert-synced", alerts[0].ID)
	})

	t.Run("byAgency bucket is populated", func(t *testing.T) {
		alerts := manager.GetAlertsByIDs("", "", agencyID)
		require.Len(t, alerts, 1)
		assert.Equal(t, "alert-synced", alerts[0].ID)
	})
}

func TestAlertIndex_NilInformedEntitiesExcludedFromAllBuckets(t *testing.T) {
	// Two different code paths both produce empty buckets:
	//   - nil InformedEntities: hits the `continue` guard in rebuildMergedRealtimeLocked
	//   - non-nil but empty slice: falls through to an inner loop that never executes
	// Both are tested here to guard against regressions in either branch.
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {
				{ID: "alert-nil-entities", InformedEntities: nil},
				{ID: "alert-empty-entities", InformedEntities: []gtfs.AlertInformedEntity{}},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	assert.Empty(t, manager.GetAlertsForStop("any-stop", ""))
	assert.Empty(t, manager.GetAlertsByIDs("any-trip", "any-route", "any-agency"))
}

func TestAlertIndex_CrossFeedDeduplication(t *testing.T) {
	stopID := "stop1"
	// With no agency metadata, the same raw alert ID has the same situation ID
	// in both feeds, so GetAlertsForStop returns one entry.
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {{ID: "alert1", InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}}}},
			"feed-1": {{ID: "alert1", InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}}}},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	stopAlerts := manager.GetAlertsForStop(stopID, "")
	assert.Len(t, stopAlerts, 1, "GetAlertsForStop deduplicates by alert ID across feeds")
	assert.Equal(t, "alert1", stopAlerts[0].ID)
}

func TestAlertIndex_CrossFeedDeduplicationByIDs(t *testing.T) {
	routeID := "route1"
	tripID := gtfs.TripID{ID: "trip1"}
	// With no agency metadata, the same raw alert ID has the same situation ID
	// in both feeds and is reachable through different buckets.
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedAlerts: map[string][]gtfs.Alert{
			"feed-0": {{ID: "alert1", InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID}}}},
			"feed-1": {{ID: "alert1", InformedEntities: []gtfs.AlertInformedEntity{{TripID: &tripID}}}},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	alerts := manager.GetAlertsByIDs(tripID.ID, routeID, "")
	assert.Len(t, alerts, 1, "GetAlertsByIDs deduplicates identical situation IDs across feeds")
	assert.Equal(t, "alert1", alerts[0].ID)
}

func TestAlertIndex_DeduplicatesByCombinedSituationID(t *testing.T) {
	const alertID = "shared-alert"

	routeID := "shared-route"
	stopID := "shared-stop"
	tripID := gtfs.TripID{ID: "shared-trip"}

	tests := []struct {
		name                string
		firstFeedAgencyID   string
		secondFeedAgencyID  string
		firstStaticAgencyID string
		want                int
	}{
		{
			name:                "different feed agencies retain both alerts",
			firstFeedAgencyID:   "agency-a",
			secondFeedAgencyID:  "agency-b",
			firstStaticAgencyID: "static-agency",
			want:                2,
		},
		{
			name:                "same feed agency deduplicates the alert",
			firstFeedAgencyID:   "agency-a",
			secondFeedAgencyID:  "agency-a",
			firstStaticAgencyID: "static-agency",
			want:                1,
		},
		{
			name:                "feeds without agency IDs use the first static agency",
			firstStaticAgencyID: "static-agency",
			want:                1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			feeds := []RTFeedConfig{{ID: "feed-0"}, {ID: "feed-1"}}
			if tt.firstFeedAgencyID != "" {
				feeds[0].AgencyIDs = []string{tt.firstFeedAgencyID}
			}
			if tt.secondFeedAgencyID != "" {
				feeds[1].AgencyIDs = []string{tt.secondFeedAgencyID}
			}

			informedEntities := []gtfs.AlertInformedEntity{
				{StopID: &stopID},
				{RouteID: &routeID},
				{TripID: &tripID},
				{RouteID: &routeID, StopID: &stopID},
				{TripID: &tripID, StopID: &stopID},
			}

			manager := &Manager{
				realTimeMutex: sync.RWMutex{},
				config:        Config{RTFeeds: feeds},
				firstAgencyID: tt.firstStaticAgencyID,
				feedAlerts: map[string][]gtfs.Alert{
					"feed-0": {{
						ID:               alertID,
						InformedEntities: informedEntities,
					}},
					"feed-1": {{
						ID:               alertID,
						InformedEntities: informedEntities,
					}},
				},
			}
			manager.rebuildMergedRealtimeLocked()

			assert.Len(t, manager.GetAlertsByIDs(tripID.ID, routeID, ""), tt.want,
				"GetAlertsByIDs should deduplicate by combined situation ID")
			assert.Len(t, manager.GetAlertsForStop(stopID, ""), tt.want,
				"GetAlertsForStop should deduplicate by combined situation ID")
			assert.Len(t, manager.GetAlertsForRouteStop(routeID, stopID), tt.want,
				"GetAlertsForRouteStop should deduplicate by combined situation ID")
			assert.Len(t, manager.GetAlertsForTripStop(tripID.ID, stopID), tt.want,
				"GetAlertsForTripStop should deduplicate by combined situation ID")
		})
	}
}

// encodeVehicleFeed constructs a GTFS-RT protobuf payload containing
// the provided vehicle positions. The header's timestamp is set to the given
// createdAt time (in seconds). This helper is used by multiple tests to simulate
// feeds with controllable timestamps.
func encodeVehicleFeed(createdAt time.Time, positions []*gtfsrt.VehiclePosition) []byte {
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("2.0"),
			Timestamp:           proto.Uint64(uint64(createdAt.Unix())),
		},
	}
	for i, vp := range positions {
		feed.Entity = append(feed.Entity, &gtfsrt.FeedEntity{
			Id:      proto.String(fmt.Sprintf("e%d", i)),
			Vehicle: vp,
		})
	}
	b, err := proto.Marshal(feed)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal realtime feed: %s", err))
	}
	return b
}

func encodeTripFeed(createdAt time.Time, tripID, routeID string) []byte {
	feed := &gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{
			GtfsRealtimeVersion: proto.String("2.0"),
			Timestamp:           proto.Uint64(uint64(createdAt.Unix())),
		},
		Entity: []*gtfsrt.FeedEntity{{
			Id: proto.String("trip-entity"),
			TripUpdate: &gtfsrt.TripUpdate{
				Trip: &gtfsrt.TripDescriptor{
					TripId:  proto.String(tripID),
					RouteId: proto.String(routeID),
				},
			},
		}},
	}
	b, err := proto.Marshal(feed)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal trip feed: %s", err))
	}
	return b
}

// ptr is a helper function to create a pointer to a time.Time value.
func ptr(t time.Time) *time.Time {
	return &t
}

func TestCalculateBackoff(t *testing.T) {
	baseInterval := 30 * time.Second
	maxInterval := 5 * time.Minute

	tests := []struct {
		name              string
		consecutiveErrors int
		expectedBase      time.Duration
	}{
		{"1 error (2x)", 1, 60 * time.Second},
		{"2 errors (4x)", 2, 120 * time.Second},
		{"3 errors (8x)", 3, 240 * time.Second},
		{"4 errors (16x, capped at max)", 4, 300 * time.Second}, // 480s capped to 300s
		{"10 errors (capped at max)", 10, 300 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Run a few times to account for jitter and ensure it stays in bounds
			for i := 0; i < 50; i++ {
				result := calculateBackoff(baseInterval, tt.consecutiveErrors, maxInterval)

				// Calculate acceptable jitter bounds (+/- 10%)
				minExpected := time.Duration(float64(tt.expectedBase) * 0.9)
				maxExpected := time.Duration(float64(tt.expectedBase) * 1.1)

				// Use GreaterOrEqual and LessOrEqual to satisfy testifylint
				assert.GreaterOrEqual(t, result, minExpected, "Result %v below minimum bounds %v", result, minExpected)
				assert.LessOrEqual(t, result, maxExpected, "Result %v above maximum bounds %v", result, maxExpected)
			}
		})
	}
}

func TestUpdateFeedRealtime_SubFeedSuccess_OrLogic(t *testing.T) {
	// A server that returns 200 OK AND a valid GTFS-RT protobuf payload
	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		// Send a minimal valid GTFS-RT feed (just the header, no entities)
		payload := encodeVehicleFeed(time.Now(), nil)
		_, _ = w.Write(payload)
	}))
	defer goodServer.Close()

	// A server that returns 500 Error
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badServer.Close()

	manager := newTestManager()

	// 1. Test partial success (OR logic): Trip updates succeed, Vehicle positions fail
	cfg := RTFeedConfig{
		ID:                  "partial-fail-feed",
		TripUpdatesURL:      goodServer.URL, // Succeeds
		VehiclePositionsURL: badServer.URL,  // Fails
	}

	hasNewData := manager.updateFeedRealtime(context.Background(), cfg)
	assert.True(t, hasNewData, "OR check should return true if ANY configured sub-feed succeeds")

	// 2. Test full failure: Both fail
	cfgFail := RTFeedConfig{
		ID:                  "fail-feed",
		TripUpdatesURL:      badServer.URL,
		VehiclePositionsURL: badServer.URL,
	}

	hasNewDataFail := manager.updateFeedRealtime(context.Background(), cfgFail)
	assert.False(t, hasNewDataFail, "OR check should return false when ALL sub-feeds fail")

	// 3. Test full success: Both succeed
	cfgSuccess := RTFeedConfig{
		ID:                  "success-feed",
		TripUpdatesURL:      goodServer.URL,
		VehiclePositionsURL: goodServer.URL,
	}

	hasNewDataSuccess := manager.updateFeedRealtime(context.Background(), cfgSuccess)
	assert.True(t, hasNewDataSuccess, "OR check should return true when ALL sub-feeds succeed")
}

func TestGetDuplicatedVehiclesForRoute_MatchesWithRouteID(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v1"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip1",
							RouteID:              "route-A",
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-A")
	require.Len(t, result, 1, "expected exactly one duplicated vehicle")
	assert.Equal(t, "v1", result[0].ID.ID)
}

func TestGetDuplicatedVehiclesForRoute_FallbackViaTripUpdate(t *testing.T) {
	// Vehicle has no route_id in its trip descriptor; the TripUpdate carries it.
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v2"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip2",
							RouteID:              "", // omitted in VehiclePosition
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
		feedTrips: map[string][]gtfs.Trip{
			"feed-0": {
				{
					ID: gtfs.TripID{
						ID:      "trip2",
						RouteID: "route-B",
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-B")
	require.Len(t, result, 1, "expected exactly one duplicated vehicle matched via trip update fallback")
	assert.Equal(t, "v2", result[0].ID.ID)
}

func TestGetDuplicatedVehiclesForRoute_ExcludesNonDuplicated(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v3"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip3",
							RouteID:              "route-C",
							ScheduleRelationship: gtfsrt.TripDescriptor_SCHEDULED,
						},
					},
				},
				{
					ID: &gtfs.VehicleID{ID: "v4"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip4",
							RouteID:              "route-C",
							ScheduleRelationship: gtfsrt.TripDescriptor_CANCELED,
						},
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-C")
	assert.Empty(t, result, "SCHEDULED and CANCELED vehicles must be excluded")
}

func TestGetDuplicatedVehiclesForRoute_RebuildClearsStaleIndex(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v6"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip6",
							RouteID:              "route-E",
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()
	require.Len(t, manager.GetDuplicatedVehiclesForRoute("route-E"), 1)

	manager.feedVehicles["feed-0"] = nil
	manager.rebuildMergedRealtimeLocked()

	assert.Empty(t, manager.GetDuplicatedVehiclesForRoute("route-E"))
}

func TestGetDuplicatedVehiclesForRoute_MissingRouteIDWithoutTripUpdate(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v7"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip7",
							RouteID:              "", // empty route_id
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-F")
	assert.Empty(t, result, "Vehicle without route_id and no matching trip_id should not be included")
}

func TestGetDuplicatedVehiclesForRoute_MultipleVehiclesSameRoute(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v8"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip8",
							RouteID:              "route-G",
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
				{
					ID: &gtfs.VehicleID{ID: "v9"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip9",
							RouteID:              "route-G",
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
	}

	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-G")
	require.Len(t, result, 2, "all DUPLICATED vehicles for the same route should be retained")
	ids := []string{result[0].ID.ID, result[1].ID.ID}
	assert.ElementsMatch(t, []string{"v8", "v9"}, ids)
}

func TestGetDuplicatedVehiclesForRoute_NoMatchReturnsEmpty(t *testing.T) {
	manager := &Manager{
		realTimeMutex: sync.RWMutex{},
		feedVehicles: map[string][]gtfs.Vehicle{
			"feed-0": {
				{
					ID: &gtfs.VehicleID{ID: "v10"},
					Trip: &gtfs.Trip{
						ID: gtfs.TripID{
							ID:                   "trip10",
							RouteID:              "route-H",
							ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
						},
					},
				},
			},
		},
	}
	manager.rebuildMergedRealtimeLocked()

	result := manager.GetDuplicatedVehiclesForRoute("route-unknown")

	assert.Empty(t, result, "route miss should return empty result")
}

func TestNextTripUpdatesSeen(t *testing.T) {
	timestamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	firstFeed := timestamp.Add(10 * time.Second)
	laterFeed := timestamp.Add(40 * time.Second)
	previous := map[string]tripUpdateSeen{"trip": {timestamp: timestamp, at: firstFeed}}
	newerTimestamp := timestamp.Add(30 * time.Second)

	tests := []struct {
		name      string
		previous  map[string]tripUpdateSeen
		trip      gtfs.Trip
		wantAt    time.Time
		wantEntry bool
	}{
		{name: "new trip is seen at the feed's time", trip: gtfs.Trip{ID: gtfs.TripID{ID: "trip"}, Timestamp: &timestamp}, wantAt: laterFeed, wantEntry: true},
		{name: "repeated timestamp keeps the first time", previous: previous, trip: gtfs.Trip{ID: gtfs.TripID{ID: "trip"}, Timestamp: &timestamp}, wantAt: firstFeed, wantEntry: true},
		{name: "advanced timestamp is seen again", previous: previous, trip: gtfs.Trip{ID: gtfs.TripID{ID: "trip"}, Timestamp: &newerTimestamp}, wantAt: laterFeed, wantEntry: true},
		{name: "no timestamp has no entry", previous: previous, trip: gtfs.Trip{ID: gtfs.TripID{ID: "trip"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := nextTripUpdatesSeen(tt.previous, []gtfs.Trip{tt.trip}, laterFeed)

			entry, ok := seen["trip"]
			assert.Equal(t, tt.wantEntry, ok)
			assert.Equal(t, tt.wantAt, entry.at)
		})
	}
}

// Polls a feed through the real ingestion path: the first-seen time holds while
// an update's timestamp repeats and moves when the timestamp advances.
func TestTripUpdateFirstSeen_FollowsFeedPolls(t *testing.T) {
	const tripID = "trip"
	updateTimestamp := uint64(1_767_268_800)
	feedTime := updateTimestamp + 10

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feed := &gtfsrt.FeedMessage{
			Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(feedTime)},
			Entity: []*gtfsrt.FeedEntity{{
				Id: proto.String("entity"),
				TripUpdate: &gtfsrt.TripUpdate{
					Trip:      &gtfsrt.TripDescriptor{TripId: proto.String(tripID)},
					Timestamp: proto.Uint64(updateTimestamp),
				},
			}},
		}
		data, err := proto.Marshal(feed)
		assert.NoError(t, err)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	manager := newTestManager()
	poll := func() time.Time {
		t.Helper()
		manager.updateFeedRealtime(context.Background(), RTFeedConfig{ID: "feed", TripUpdatesURL: server.URL, Enabled: true})
		seenAt, ok := manager.TripUpdateFirstSeen(tripID)
		require.True(t, ok)
		return seenAt
	}

	firstSeen := poll()
	assert.Equal(t, time.Unix(int64(feedTime), 0).Unix(), firstSeen.Unix())

	feedTime += 30
	assert.Equal(t, firstSeen.Unix(), poll().Unix(), "a repeated timestamp keeps the first time")

	feedTime += 30
	updateTimestamp += 60
	assert.Equal(t, int64(feedTime), poll().Unix(), "an advanced timestamp is seen again")
}

func TestUpdateFeedRealtime_NormalizesTripUpdateTimestamps(t *testing.T) {
	headerTime := time.Now().Add(-time.Minute).Truncate(time.Second)
	updateTime := headerTime.Add(-30 * time.Second)

	tests := []struct {
		name      string
		timestamp *uint64
		want      time.Time
	}{
		{name: "seconds are kept", timestamp: proto.Uint64(uint64(updateTime.Unix())), want: updateTime},
		{name: "milliseconds are converted", timestamp: proto.Uint64(uint64(updateTime.UnixMilli())), want: updateTime},
		{name: "a missing timestamp takes the header time", want: headerTime},
		{name: "a zero timestamp takes the header time", timestamp: proto.Uint64(0), want: headerTime},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const tripID = "trip"
			manager := newTestManager()
			serveTripUpdate(t, manager, tripID, tt.timestamp, proto.Uint64(uint64(headerTime.Unix())))

			updates := manager.GetTripUpdatesForTrip(tripID)
			require.Len(t, updates, 1)
			require.NotNil(t, updates[0].Timestamp)
			assert.Equal(t, tt.want.Unix(), updates[0].Timestamp.Unix())
		})
	}

	t.Run("no header falls back to the fetch time", func(t *testing.T) {
		const tripID = "trip"
		manager := newTestManager()
		before := time.Now().Truncate(time.Second)
		serveTripUpdate(t, manager, tripID, nil, nil)

		updates := manager.GetTripUpdatesForTrip(tripID)
		require.Len(t, updates, 1)
		require.NotNil(t, updates[0].Timestamp)
		assert.GreaterOrEqual(t, updates[0].Timestamp.Unix(), before.Unix())
	})
}

func TestUpdateFeedRealtime_NormalizesVehicleTimestamps(t *testing.T) {
	reportTime := time.Now().Add(-time.Minute).Truncate(time.Second)

	tests := []struct {
		name      string
		timestamp uint64
	}{
		{name: "seconds are kept", timestamp: uint64(reportTime.Unix())},
		{name: "milliseconds are converted", timestamp: uint64(reportTime.UnixMilli())},
		{name: "zero takes the header time", timestamp: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManager()
			position := labelOnlyPosition("101", 47.1, reportTime)
			position.Timestamp = proto.Uint64(tt.timestamp)
			manager.updateFeedRealtime(context.Background(), serveVehicleFeed(t, reportTime, []*gtfsrt.VehiclePosition{position}))

			vehicles := manager.GetRealTimeVehicles()
			require.Len(t, vehicles, 1)
			require.NotNil(t, vehicles[0].Timestamp)
			assert.Equal(t, reportTime.Unix(), vehicles[0].Timestamp.Unix())
		})
	}
}

func TestUpdateFeedRealtime_FirstSeenUsesNormalizedFeedTime(t *testing.T) {
	headerTime := time.Now().Add(-time.Minute).Truncate(time.Second)
	updateTime := proto.Uint64(uint64(headerTime.Add(-30 * time.Second).Unix()))

	t.Run("a millisecond header is converted", func(t *testing.T) {
		const tripID = "trip"
		manager := newTestManager()
		serveTripUpdate(t, manager, tripID, updateTime, proto.Uint64(uint64(headerTime.UnixMilli())))

		seenAt, ok := manager.TripUpdateFirstSeen(tripID)
		require.True(t, ok)
		assert.Equal(t, headerTime.Unix(), seenAt.Unix())
	})

	t.Run("a zero header takes the fetch time", func(t *testing.T) {
		const tripID = "trip"
		manager := newTestManager()
		before := time.Now().Truncate(time.Second)
		serveTripUpdate(t, manager, tripID, updateTime, proto.Uint64(0))

		seenAt, ok := manager.TripUpdateFirstSeen(tripID)
		require.True(t, ok)
		assert.GreaterOrEqual(t, seenAt.Unix(), before.Unix())
	})
}

func TestUpdateFeedRealtime_KeepsOnlyTripUpdateEntities(t *testing.T) {
	const (
		tripUpdateTrip  = "trip-update"
		vehicleOnlyTrip = "vehicle-only"
		alertOnlyTrip   = "alert-only"
	)
	vehiclePosition := func(tripID, vehicleID string) *gtfsrt.VehiclePosition {
		return &gtfsrt.VehiclePosition{
			Trip:    &gtfsrt.TripDescriptor{TripId: proto.String(tripID)},
			Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String(vehicleID)},
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feed := &gtfsrt.FeedMessage{
			Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(time.Now().Unix()))},
			Entity: []*gtfsrt.FeedEntity{
				{Id: proto.String("update"), TripUpdate: &gtfsrt.TripUpdate{Trip: &gtfsrt.TripDescriptor{TripId: proto.String(tripUpdateTrip)}}},
				{Id: proto.String("update-vehicle"), Vehicle: vehiclePosition(tripUpdateTrip, "bus-1")},
				{Id: proto.String("vehicle"), Vehicle: vehiclePosition(vehicleOnlyTrip, "bus-2")},
				{Id: proto.String("alert"), Alert: &gtfsrt.Alert{InformedEntity: []*gtfsrt.EntitySelector{
					{Trip: &gtfsrt.TripDescriptor{TripId: proto.String(alertOnlyTrip)}},
				}}},
			},
		}
		data, err := proto.Marshal(feed)
		assert.NoError(t, err)
		_, _ = w.Write(data)
	}))
	defer server.Close()

	manager := newTestManager()
	manager.updateFeedRealtime(context.Background(), RTFeedConfig{ID: "feed", TripUpdatesURL: server.URL, Enabled: true})

	assert.Len(t, manager.GetTripUpdatesForTrip(tripUpdateTrip), 1, "a trip update also named by a vehicle stays")
	assert.Empty(t, manager.GetTripUpdatesForTrip(vehicleOnlyTrip))
	assert.Empty(t, manager.GetTripUpdatesForTrip(alertOnlyTrip))
	_, seen := manager.TripUpdateFirstSeen(vehicleOnlyTrip)
	assert.False(t, seen)
}

func serveTripUpdate(t *testing.T, manager *Manager, tripID string, timestamp, headerTime *uint64) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feed := &gtfsrt.FeedMessage{
			Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: headerTime},
			Entity: []*gtfsrt.FeedEntity{{
				Id: proto.String("entity"),
				TripUpdate: &gtfsrt.TripUpdate{
					Trip:      &gtfsrt.TripDescriptor{TripId: proto.String(tripID)},
					Timestamp: timestamp,
				},
			}},
		}
		data, err := proto.Marshal(feed)
		assert.NoError(t, err)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	manager.updateFeedRealtime(context.Background(), RTFeedConfig{ID: "feed", TripUpdatesURL: server.URL, Enabled: true})
}

func TestPollFeedLogRedactsConfiguredURLs(t *testing.T) {
	logOutput := captureStructuredLogOutput(t)

	feedCfg := RTFeedConfig{
		ID:                  "test-feed",
		RefreshInterval:     60,
		TripUpdatesURL:      "https://example.com/trips?token=TRIP_SECRET",
		VehiclePositionsURL: "https://example.com/vehicles?token=VEHICLE_SECRET",
		ServiceAlertsURL:    "https://example.com/alerts?token=ALERT_SECRET",
	}

	manager := &Manager{
		shutdownChan: make(chan struct{}),
	}

	manager.wg.Add(1)
	go manager.pollFeed(context.Background(), feedCfg)

	// The poller logs its configured URLs before waiting on this channel.
	close(manager.shutdownChan)
	manager.wg.Wait()

	output := logOutput.String()

	require.Contains(t, output, `"msg":"started_realtime_feed_poller"`)

	require.Contains(t, output, `"tripUpdatesURL":"https://example.com/trips?`+appconf.RedactedValue+`"`)
	require.Contains(t, output, `"vehiclePositionsURL":"https://example.com/vehicles?`+appconf.RedactedValue+`"`)
	require.Contains(t, output, `"serviceAlertsURL":"https://example.com/alerts?`+appconf.RedactedValue+`"`)

	assert.NotContains(t, output, "TRIP_SECRET")
	assert.NotContains(t, output, "VEHICLE_SECRET")
	assert.NotContains(t, output, "ALERT_SECRET")
}

func TestUpdateFeedRealtime_AttributionFailurePreservesOtherSubFeed(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	newManager := func(t *testing.T, trips []gtfs.TripID, vehicle *gtfsrt.VehiclePosition) *Manager {
		t.Helper()
		manager := newAttributionTestManager(t)
		manager.feedAgencyFilter["feed"] = map[string]bool{"agency-A": true}
		_, err := manager.GtfsDB.DB.Exec("ALTER TABLE trips RENAME TO broken")
		require.NoError(t, err)

		feed := serveTripFeed(t, RTFeedConfig{ID: "feed"}, now, trips...)
		feed.VehiclePositionsURL = serveVehicleFeed(t, now, []*gtfsrt.VehiclePosition{vehicle}).VehiclePositionsURL
		feed.AgencyIDs = []string{"agency-A"}

		require.True(t, manager.updateFeedRealtime(context.Background(), feed))
		return manager
	}

	t.Run("vehicle attribution failure keeps the trip", func(t *testing.T) {
		manager := newManager(t, []gtfs.TripID{{ID: "T9", RouteID: "R1"}}, positionOnRoute("V1", "T1", "", now))
		assert.Empty(t, manager.GetRealTimeVehicles())
		trips := manager.GetRealTimeTrips()
		require.Len(t, trips, 1)
		assert.Equal(t, "T9", trips[0].ID.ID)
	})

	t.Run("trip attribution failure keeps the vehicle", func(t *testing.T) {
		manager := newManager(t, []gtfs.TripID{{ID: "T1"}}, positionOnRoute("V2", "T9", "R1", now))
		assert.Empty(t, manager.GetRealTimeTrips())
		vehicles := manager.GetRealTimeVehicles()
		require.Len(t, vehicles, 1)
		assert.Equal(t, "V2", vehicles[0].ID.ID)
	})
}
