package gtfs

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/metrics"
)

func TestPollFeedTick_UnchangedFeed(t *testing.T) {
	builtAt := time.Unix(1_700_000_000, 0)
	trips := serveTripFeed(t, RTFeedConfig{ID: "feed"}, builtAt, gtfs.TripID{ID: "trip-1"})
	vehicles := serveVehicleFeed(t, builtAt, nil)
	both := trips
	both.VehiclePositionsURL = vehicles.VehiclePositionsURL

	setup := func() (*Manager, *feedPollState) {
		manager := newTestManager()
		manager.Metrics = metrics.New()
		return manager, &feedPollState{
			baseInterval:        30 * time.Second,
			maxInterval:         5 * time.Minute,
			lastSuccessfulFetch: time.Now(),
		}
	}

	for name, feed := range map[string]RTFeedConfig{"trips": trips, "vehicles": vehicles, "both": both} {
		t.Run(name+" keep the base interval", func(t *testing.T) {
			manager, state := setup()
			manager.pollFeedTick(context.Background(), feed, slog.Default(), state)
			lastSuccess := state.lastSuccessfulFetch

			assert.Equal(t, state.baseInterval, manager.pollFeedTick(context.Background(), feed, slog.Default(), state))
			assert.Zero(t, testutil.ToFloat64(manager.Metrics.FeedConsecutiveErrors.WithLabelValues(feed.ID)))
			assert.Equal(t, lastSuccess, state.lastSuccessfulFetch)
		})
	}

	t.Run("frozen trip updates are cleared after the threshold", func(t *testing.T) {
		manager, state := setup()
		manager.pollFeedTick(context.Background(), trips, slog.Default(), state)

		state.lastSuccessfulFetch = time.Now().Add(-staleFeedThreshold + time.Minute)
		manager.pollFeedTick(context.Background(), trips, slog.Default(), state)
		require.Len(t, manager.GetRealTimeTrips(), 1)

		state.lastSuccessfulFetch = time.Now().Add(-staleFeedThreshold - time.Second)
		assert.Equal(t, state.baseInterval, manager.pollFeedTick(context.Background(), trips, slog.Default(), state))
		assert.Empty(t, manager.GetRealTimeTrips())
	})

	t.Run("failed trip updates beside unchanged vehicles are a failure", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		defer server.Close()
		broken := both
		broken.TripUpdatesURL = server.URL

		manager, state := setup()
		manager.pollFeedTick(context.Background(), both, slog.Default(), state)

		assert.Greater(t, manager.pollFeedTick(context.Background(), broken, slog.Default(), state), state.baseInterval)
		assert.Equal(t, 1, state.consecutiveErrors)

		assert.Equal(t, state.baseInterval, manager.pollFeedTick(context.Background(), both, slog.Default(), state))
		assert.Zero(t, state.consecutiveErrors)
	})
}
