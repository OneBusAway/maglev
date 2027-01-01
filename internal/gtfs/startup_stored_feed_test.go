package gtfs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/models"
)

// importThenFail imports raba.zip from a test origin into a database file and
// shuts down. The origin answers every later request with fail.
func importThenFail(t *testing.T, fail http.HandlerFunc) Config {
	t.Helper()
	var failing atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			fail(w, r)
			return
		}
		http.ServeFile(w, r, models.GetFixturePath(t, "raba.zip"))
	}))
	t.Cleanup(origin.Close)

	config := Config{
		GtfsURL:        origin.URL + "/gtfs.zip",
		GTFSDataPath:   filepath.Join(t.TempDir(), "gtfs.db"),
		Env:            appconf.Development,
		StartupRetries: []time.Duration{time.Millisecond},
	}
	manager, err := InitGTFSManager(t.Context(), config)
	require.NoError(t, err)
	require.NoError(t, manager.Shutdown(context.Background()))
	failing.Store(true)
	return config
}

func serviceUnavailable(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "maintenance", http.StatusServiceUnavailable)
}

func TestInitGTFSManager_StartsFromStoredFeed(t *testing.T) {
	failures := map[string]http.HandlerFunc{
		"origin returns 503": serviceUnavailable,
		"origin returns an HTML page with 200": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>maintenance</html>"))
		},
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			config := importThenFail(t, fail)

			manager, err := InitGTFSManager(t.Context(), config)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, manager.Shutdown(context.Background())) })

			assert.True(t, manager.IsReady())
			stops, err := manager.GtfsDB.Queries.CountStops(t.Context())
			require.NoError(t, err)
			assert.Positive(t, stops)

			// The values kept in memory must be published too.
			assert.Equal(t, "25", manager.FirstStaticAgencyID())
			assert.Contains(t, manager.currentRegionBounds(), "25")
			_, known := manager.LatestTripDeparture()
			assert.True(t, known)
		})
	}
}

func TestInitGTFSManager_RejectsUnusableStoredFeed(t *testing.T) {
	t.Run("stored from another URL", func(t *testing.T) {
		config := importThenFail(t, serviceUnavailable)
		config.GtfsURL += "?agency=other"

		_, err := InitGTFSManager(t.Context(), config)
		require.ErrorContains(t, err, "failed to load GTFS data after 2 attempts")
	})

	t.Run("hash cleared by a schema migration", func(t *testing.T) {
		config := importThenFail(t, serviceUnavailable)
		client, err := gtfsdb.NewClient(newGTFSDBConfig(config.GTFSDataPath, config))
		require.NoError(t, err)
		_, err = client.DB.ExecContext(t.Context(), "UPDATE import_metadata SET file_hash = ''")
		require.NoError(t, err)
		require.NoError(t, client.Close())

		_, err = InitGTFSManager(t.Context(), config)
		require.ErrorContains(t, err, "failed to load GTFS data after 2 attempts")
	})
}
