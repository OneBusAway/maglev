package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/metrics"
	"maglev.onebusaway.org/internal/restapi"
)

func TestParseAPIKeys(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "Single key",
			input:    "test-key",
			expected: []string{"test-key"},
		},
		{
			name:     "Multiple keys",
			input:    "key1,key2,key3",
			expected: []string{"key1", "key2", "key3"},
		},
		{
			name:     "Keys with spaces",
			input:    " key1 , key2 , key3 ",
			expected: []string{"key1", "key2", "key3"},
		},
		{
			name:     "Empty string",
			input:    "",
			expected: []string{},
		},
		{
			name:     "Keys with mixed whitespace",
			input:    "key1,  key2  ,   key3",
			expected: []string{"key1", "key2", "key3"},
		},
		{
			name:     "Single key with whitespace",
			input:    "  test-key  ",
			expected: []string{"test-key"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseAPIKeys(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildApplicationWithMemoryDB(t *testing.T) {
	ctx := context.Background()

	// Get path to test data
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")

	// Check if test data exists, skip if not available
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Port:    4000,
		Env:     appconf.Test,
		ApiKeys: []string{"test"},

		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, slog.New(slog.DiscardHandler))

	require.NoError(t, err, "BuildApplication should not return an error")
	assert.NotNil(t, coreApp, "Application should not be nil")
	assert.Equal(t, cfg, coreApp.Config, "Config should match input")

	// BuildApplication injects the metrics client into the config.
	// We sync the injected Metrics over to our local copy so the assertion passes.
	gtfsCfg.Metrics = coreApp.GtfsConfig.Metrics
	gtfsCfg.Clock = coreApp.GtfsConfig.Clock
	assert.Equal(t, gtfsCfg, coreApp.GtfsConfig, "GtfsConfig should match input")
}

func TestBuildApplicationWithTestData(t *testing.T) {
	ctx := context.Background()

	// Get path to test data
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")

	// Check if test data exists
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Port:    4000,
		Env:     appconf.Test,
		ApiKeys: []string{"test"},

		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, slog.New(slog.DiscardHandler))

	require.NoError(t, err, "BuildApplication should not return an error with test data")
	assert.NotNil(t, coreApp, "Application should not be nil")
	assert.NotNil(t, coreApp.GtfsManager, "GTFS manager should be initialized")
	assert.NotNil(t, coreApp.DirectionCalculator, "Direction calculator should be initialized")
}

func TestCreateServer(t *testing.T) {

	// Get path to test data
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")

	// Check if test data exists, skip if not available
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	tests := []struct {
		name     string
		host     string
		port     int
		wantAddr string
	}{
		{
			name:     "empty host uses wildcard",
			host:     "",
			port:     8080,
			wantAddr: ":8080",
		},
		{
			name:     "configured host is used",
			host:     "127.0.0.1",
			port:     8080,
			wantAddr: "127.0.0.1:8080",
		},
		{
			name:     "IPv6 host is bracketed",
			host:     "::1",
			port:     8080,
			wantAddr: "[::1]:8080",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := appconf.Config{
				Port:      tt.port,
				Host:      tt.host,
				Env:       appconf.Test,
				ApiKeys:   []string{"test"},
				RateLimit: 100,
			}
			gtfsCfg := gtfs.Config{
				GTFSDataPath: ":memory:",
				GtfsURL:      testDataPath,
			}
			logger := slog.New(slog.DiscardHandler)
			coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, logger)
			require.NoError(t, err, "BuildApplication should not fail")

			srv, api := CreateServer(coreApp, cfg, logger)
			defer api.Shutdown()

			assert.NotNil(t, srv, "Server should not be nil")
			assert.Equal(t, tt.wantAddr, srv.Addr, "Server address should match port and address")
			assert.NotNil(t, srv.Handler, "Server handler should be set")
			assert.Equal(t, time.Minute, srv.IdleTimeout, "IdleTimeout should be 1 minute")
			assert.Equal(t, 5*time.Second, srv.ReadTimeout, "ReadTimeout should be 5 seconds")
			assert.Equal(t, 10*time.Second, srv.WriteTimeout, "WriteTimeout should be 10 seconds")
		})
	}
}

func TestCreateServerHandlerResponds(t *testing.T) {
	ctx := context.Background()

	// Get path to test data
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")

	// Check if test data exists, skip if not available
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Port:    8080,
		Env:     appconf.Test,
		ApiKeys: []string{"test"},

		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, logger)
	require.NoError(t, err, "BuildApplication should not fail")

	srv, api := CreateServer(coreApp, cfg, logger)
	defer api.Shutdown()

	// Test that the handler responds to requests. note: i am intentionally not testing
	// the healthz endpoint here since I want to make sure that the main API handler is
	// configured and responding. We test healthz separately.
	req := httptest.NewRequest(http.MethodGet, "/api/where/current-time.json?key=test", nil)
	w := httptest.NewRecorder()

	srv.Handler.ServeHTTP(w, req)

	// The current-time endpoint should respond (even if GTFS data isn't loaded)
	assert.NotEqual(t, http.StatusNotFound, w.Code, "Handler should be configured and respond to requests")
}

func TestHealthzDataExpiredMatchesHeader(t *testing.T) {
	ctx := context.Background()

	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	fakeTimeStr := "2099-06-15T12:00:00Z"
	t.Setenv("FAKETIME", fakeTimeStr)
	fixedTime, err := time.Parse(time.RFC3339, fakeTimeStr)
	require.NoError(t, err)

	cfg := appconf.Config{
		Env:       appconf.Test,
		ApiKeys:   []string{"test"},
		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, logger)
	require.NoError(t, err, "BuildApplication should not fail")
	assert.Equal(t, coreApp.Clock, coreApp.GtfsConfig.Clock)

	expiredTime := fixedTime.Add(-24 * time.Hour)
	coreApp.GtfsManager.SetFeedExpiresAtForTest(ctx, expiredTime)

	srv, api := CreateServer(coreApp, cfg, logger)
	defer api.Shutdown()

	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(healthRec, healthReq)
	require.Equal(t, http.StatusOK, healthRec.Code)

	var healthResp restapi.HealthResponse

	err = json.Unmarshal(healthRec.Body.Bytes(), &healthResp)
	require.NoError(t, err, "should unmarshal /healthz response")

	apiReq := httptest.NewRequest(http.MethodGet, "/api/where/agencies-with-coverage.json?key=test", nil)
	apiRec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(apiRec, apiReq)

	headerExpiredVal := apiRec.Header().Get("X-Data-Expired")
	headerExpired := headerExpiredVal == "true"

	require.Equal(t, http.StatusOK, apiRec.Code)
	assert.Equal(t, healthResp.DataExpired, headerExpired, "/healthz data_expired must match X-Data-Expired header")
	assert.True(t, healthResp.DataExpired, "feed should be marked as expired")
}

// The web UI's "/" route and the API's /api/ fallback share one mux in
// CreateServer. Only "/" serves the landing page, unknown /api/ paths get
// the JSON 404 after the key check, and real endpoints still win.
func TestCreateServerRoutesUnknownPaths(t *testing.T) {
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Env:       appconf.Test,
		ApiKeys:   []string{"test"},
		RateLimit: 100,
	}
	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(context.Background(), cfg, gtfsCfg, logger)
	require.NoError(t, err, "BuildApplication should not fail")

	srv, api := CreateServer(coreApp, cfg, logger)
	defer api.Shutdown()

	tests := []struct {
		name            string
		path            string
		wantStatus      int
		wantContentType string
	}{
		{name: "landing page", path: "/", wantStatus: http.StatusOK, wantContentType: "text/html"},
		{name: "unknown top-level path", path: "/foo/bar", wantStatus: http.StatusNotFound, wantContentType: "text/plain"},
		{name: "unknown API path", path: "/api/where/nonexistent.json?key=test", wantStatus: http.StatusNotFound, wantContentType: "application/json"},
		{name: "unknown API path without key", path: "/api/where/nonexistent.json", wantStatus: http.StatusUnauthorized, wantContentType: "application/json"},
		{name: "registered API endpoint", path: "/api/where/current-time.json?key=test", wantStatus: http.StatusOK, wantContentType: "application/json"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Contains(t, w.Header().Get("Content-Type"), tt.wantContentType)
		})
	}
}

func TestRunServerStartsAndStopsCleanly(t *testing.T) {
	ctx := context.Background()

	// This is a lightweight integration test to verify the Run function can start and stop
	// We use a test HTTP server to avoid binding to real ports

	// Get path to test data
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")

	// Check if test data exists, skip if not available
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Port:    0, // Use port 0 to get a random available port
		Env:     appconf.Test,
		ApiKeys: []string{"test"},

		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, logger)
	require.NoError(t, err, "BuildApplication should not fail")

	// Create a test server that we can control
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	// Test that we can create an HTTP server with proper configuration
	srv, api := CreateServer(coreApp, cfg, logger)
	defer api.Shutdown()
	assert.NotNil(t, srv, "Server should be created")

	// Test the shutdown mechanism
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	err = srv.Shutdown(shutdownCtx)
	assert.NoError(t, err, "Server shutdown should succeed")
}

func TestParseAPIKeysEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "Only commas",
			input:    ",,,",
			expected: []string{"", "", "", ""},
		},
		{
			name:     "Commas with spaces",
			input:    " , , , ",
			expected: []string{"", "", "", ""},
		},
		{
			name:     "Single comma",
			input:    ",",
			expected: []string{"", ""},
		},
		{
			name:     "Trailing comma",
			input:    "key1,",
			expected: []string{"key1", ""},
		},
		{
			name:     "Leading comma",
			input:    ",key1",
			expected: []string{"", "key1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseAPIKeys(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCLIProtectedAPIKeys(t *testing.T) {
	tests := []struct {
		name      string
		flagValue string
		envVar    string
		env       string
		want      []string
	}{
		{"flag is used", "flag-1,flag-2", "", "production", []string{"flag-1", "flag-2"}},
		{"flag wins over env var", "flag-key", "env-key", "production", []string{"flag-key"}},
		{"env var is used without flag", "", "env-1, env-2", "production", []string{"env-1", "env-2"}},
		{"env var wins over development default", "", "env-key", "development", []string{"env-key"}},
		{"development falls back to default", "", "", "development", []string{"protected-test-key"}},
		{"production has no default", "", "", "production", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GTFS_PROTECTED_API_KEYS", tt.envVar)
			assert.Equal(t, tt.want, cliProtectedAPIKeys(tt.flagValue, tt.env))
		})
	}
}

func TestRunWithPortZeroAndImmediateShutdown(t *testing.T) {
	ctx := context.Background()

	// This test verifies Run() can start and shutdown gracefully
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	cfg := appconf.Config{
		Port:    0, // Use random port to avoid conflicts
		Env:     appconf.Test,
		ApiKeys: []string{"test"},

		RateLimit: 100,
	}

	gtfsCfg := gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, logger)
	require.NoError(t, err)

	srv, api := CreateServer(coreApp, cfg, logger)
	defer api.Shutdown()

	// Run the server in a goroutine
	done := make(chan error, 1)
	go func() {
		// We need to trigger shutdown immediately after starting
		go func() {
			time.Sleep(50 * time.Millisecond)
			// Trigger shutdown
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			_ = srv.Shutdown(shutdownCtx)
		}()

		// This will block until server shuts down
		err := srv.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			done <- err
		} else {
			done <- nil
		}
	}()

	// Wait for server to complete
	select {
	case err := <-done:
		assert.NoError(t, err, "Server should shutdown cleanly")
	case <-time.After(10 * time.Second):
		t.Fatal("Test timeout - server did not shutdown")
	}
}

func TestBuildApplicationErrorHandling(t *testing.T) {
	ctx := context.Background()

	t.Run("handles invalid GTFS path", func(t *testing.T) {
		cfg := appconf.Config{
			Port:    4000,
			Env:     appconf.Test,
			ApiKeys: []string{"test"},

			RateLimit: 100,
		}

		gtfsCfg := gtfs.Config{
			GTFSDataPath: ":memory:",
			GtfsURL:      "/nonexistent/path/to/gtfs.zip",
		}

		_, err := BuildApplication(ctx, cfg, gtfsCfg, slog.New(slog.DiscardHandler))
		assert.Error(t, err, "Should return error for invalid GTFS path")
		assert.Contains(t, err.Error(), "failed to initialize GTFS manager")
	})
}

func TestConfigFileLoading(t *testing.T) {
	t.Run("loads valid config file", func(t *testing.T) {
		jsonConfig, err := appconf.LoadFromFile("../../testdata/config_valid.json")
		require.NoError(t, err)
		require.NotNil(t, jsonConfig)

		// Convert to configs
		appCfg := jsonConfig.ToAppConfig()
		gtfsCfgData, err := jsonConfig.ToGtfsConfigData()
		require.NoError(t, err)

		// Verify app config
		assert.Equal(t, 3000, appCfg.Port)
		assert.Equal(t, appconf.Development, appCfg.Env)
		assert.Equal(t, []string{"test"}, appCfg.ApiKeys)
		assert.Equal(t, 100, appCfg.RateLimit)

		// Verify GTFS config
		assert.Equal(t, appconf.Development, gtfsCfgData.Env)
	})

	t.Run("loads full config file with GTFS-RT feed", func(t *testing.T) {
		jsonConfig, err := appconf.LoadFromFile("../../testdata/config_full.json")
		require.NoError(t, err)
		require.NotNil(t, jsonConfig)

		// Convert to configs
		appCfg := jsonConfig.ToAppConfig()
		gtfsCfgData, err := jsonConfig.ToGtfsConfigData()
		require.NoError(t, err)

		// Verify app config
		assert.Equal(t, 8080, appCfg.Port)
		assert.Equal(t, appconf.Production, appCfg.Env)
		assert.Equal(t, []string{"key1", "key2", "key3"}, appCfg.ApiKeys)
		assert.Equal(t, 50, appCfg.RateLimit)

		// Verify GTFS config - feeds are now in RTFeeds
		require.NotEmpty(t, gtfsCfgData.RTFeeds)
		feed0 := gtfsCfgData.RTFeeds[0]
		assert.Equal(t, "https://api.example.com/trip-updates.pb", feed0.TripUpdatesURL)
		assert.Equal(t, "https://api.example.com/vehicle-positions.pb", feed0.VehiclePositionsURL)
		assert.Equal(t, "https://api.example.com/service-alerts.pb", feed0.ServiceAlertsURL)
		assert.Equal(t, "Bearer token123", feed0.Headers["Authorization"])
	})

	t.Run("fails on invalid config file", func(t *testing.T) {
		jsonConfig, err := appconf.LoadFromFile("../../testdata/config_invalid.json")
		assert.Error(t, err)
		assert.Nil(t, jsonConfig)
		assert.Contains(t, err.Error(), "invalid configuration")
	})

	t.Run("fails on malformed JSON", func(t *testing.T) {
		jsonConfig, err := appconf.LoadFromFile("../../testdata/config_malformed.json")
		assert.Error(t, err)
		assert.Nil(t, jsonConfig)
		assert.Contains(t, err.Error(), "failed to parse JSON config")
	})

	t.Run("fails on nonexistent file", func(t *testing.T) {
		jsonConfig, err := appconf.LoadFromFile("../../testdata/nonexistent.json")
		assert.Error(t, err)
		assert.Nil(t, jsonConfig)
		assert.Contains(t, err.Error(), "failed to stat config file")
	})
}

func TestBuildApplicationWithConfigFile(t *testing.T) {
	ctx := context.Background()

	t.Run("builds app from valid config file", func(t *testing.T) {
		// Skip if test data not available
		testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")
		if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
			t.Skip("Test data not available, skipping test")
		}

		// Convert to absolute path to avoid path traversal validation issues
		absTestDataPath, err := filepath.Abs(testDataPath)
		require.NoError(t, err)
		absTestDataPath = filepath.ToSlash(absTestDataPath)

		// Create a test config file that uses the test data
		testConfigPath := filepath.Join("..", "..", "testdata", "config_test_build.json")
		testConfigContent := `{
  "port": 5000,
  "env": "test",
  "api-keys": ["test-key"],
  "rate-limit": 50,
  "gtfs-static-feeds": [{"id": "raba", "url": "` + absTestDataPath + `", "enable-gtfs-tidy": false}],
  "data-path": ":memory:"
}`
		err = os.WriteFile(testConfigPath, []byte(testConfigContent), 0644)
		require.NoError(t, err)
		defer func() {
			_ = os.Remove(testConfigPath)
		}()

		// Load config from file
		jsonConfig, err := appconf.LoadFromFile(testConfigPath)
		require.NoError(t, err)

		// Convert to app and GTFS configs
		cfg := jsonConfig.ToAppConfig()
		gtfsCfgData, err := jsonConfig.ToGtfsConfigData()
		require.NoError(t, err)
		require.Len(t, gtfsCfgData.StaticFeeds, 1)
		require.Equal(t, absTestDataPath, gtfsCfgData.StaticFeeds[0].URL)
		gtfsCfg := gtfsConfigFromData(gtfsCfgData)

		// Build application
		coreApp, err := BuildApplication(ctx, cfg, gtfsCfg, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		assert.NotNil(t, coreApp)
		assert.NotNil(t, coreApp.GtfsManager)
		assert.Equal(t, 5000, coreApp.Config.Port)
		assert.Equal(t, appconf.Test, coreApp.Config.Env)
		assert.Equal(t, []string{"test-key"}, coreApp.Config.ApiKeys)
		assert.Equal(t, 50, coreApp.Config.RateLimit)
	})
}

func TestRun_ServerStartFailureCleansUpApplication(t *testing.T) {
	testDataPath := filepath.Join("..", "..", "testdata", "raba.zip")
	if _, err := os.Stat(testDataPath); os.IsNotExist(err) {
		t.Skip("Test data not available, skipping test")
	}

	logger := slog.New(slog.DiscardHandler)
	coreApp, err := BuildApplication(context.Background(), appconf.Config{
		Env:       appconf.Test,
		ApiKeys:   []string{"test"},
		RateLimit: 100,
	}, gtfs.Config{
		GTFSDataPath: ":memory:",
		GtfsURL:      testDataPath,
	}, logger)
	require.NoError(t, err)
	require.NotNil(t, coreApp.GtfsManager)
	require.NotNil(t, coreApp.GtfsManager.GtfsDB)

	// Keep a fallback cleanup for test failures. The production path under
	// test should already have stopped both resources before these callbacks run.
	t.Cleanup(func() {
		if coreApp.Metrics != nil {
			coreApp.Metrics.Shutdown()
		}
		if coreApp.GtfsManager != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), gtfsShutdownTimeout)
			defer cancel()
			_ = coreApp.GtfsManager.Shutdown(shutdownCtx)
		}
	})

	// Keep the port occupied so ListenAndServe fails before it can accept
	// requests. Run must still release the resources created by BuildApplication.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	srv := &http.Server{Addr: listener.Addr().String()}
	err = Run(context.Background(), srv, coreApp, nil, logger)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "server failed to start")
	require.Error(t, coreApp.GtfsManager.GtfsDB.Ping(context.Background()),
		"the GTFS database should be closed after the server fails to start")
}

// TestRun_ShutdownTimeoutCleansUpApplication checks that Run releases its
// connections and application resources when a request outlives the shutdown
// timeout, both after a shutdown signal and after the server fails to start.
func TestRun_ShutdownTimeoutCleansUpApplication(t *testing.T) {
	tests := []struct {
		name string
		// startFails keeps the port occupied, so that ListenAndServe fails
		// while srv still has an active request on another listener.
		startFails   bool
		blockRequest bool
		checkErr     func(t *testing.T, err error)
	}{
		{
			name: "request finishes before the timeout",
			checkErr: func(t *testing.T, err error) {
				require.NoError(t, err)
			},
		},
		{
			name:         "request outlives the timeout after a shutdown signal",
			blockRequest: true,
			checkErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.ErrorContains(t, err, "server forced to shutdown")
			},
		},
		{
			name:         "request outlives the timeout after a start failure",
			startFails:   true,
			blockRequest: true,
			checkErr: func(t *testing.T, err error) {
				var opErr *net.OpError
				require.ErrorAs(t, err, &opErr, "Run should return the start error")
				assert.Equal(t, "listen", opErr.Op)
				assert.ErrorContains(t, err, "server failed to start")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.blockRequest {
				originalTimeout := serverShutdownTimeout
				serverShutdownTimeout = 100 * time.Millisecond
				t.Cleanup(func() { serverShutdownTimeout = originalTimeout })
			}

			logger := slog.New(slog.DiscardHandler)
			coreApp, err := BuildApplication(context.Background(), appconf.Config{
				Env:       appconf.Test,
				ApiKeys:   []string{"test"},
				RateLimit: 100,
			}, gtfs.Config{
				GTFSDataPath: ":memory:",
				GtfsURL:      filepath.Join("..", "..", "testdata", "raba.zip"),
			}, logger)
			require.NoError(t, err)

			entered := make(chan struct{})
			release := make(chan struct{})
			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(entered)
					if tt.blockRequest {
						<-release
					}
					w.WriteHeader(http.StatusOK)
				}),
			}

			// Fallback cleanup, so that a failure does not leak into other tests.
			t.Cleanup(func() {
				close(release)
				_ = srv.Close()
				coreApp.Metrics.Shutdown()
				ctx, cancel := context.WithTimeout(context.Background(), gtfsShutdownTimeout)
				defer cancel()
				_ = coreApp.GtfsManager.Shutdown(ctx)
			})

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv.Addr = listener.Addr().String()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runErr := make(chan error, 1)
			startRun := func() {
				go func() { runErr <- Run(ctx, srv, coreApp, nil, logger) }()
			}

			if tt.startFails {
				go func() { _ = srv.Serve(listener) }()
			} else {
				require.NoError(t, listener.Close())
				startRun()
			}

			var conn net.Conn
			require.Eventually(t, func() bool {
				conn, err = net.Dial("tcp", srv.Addr)
				return err == nil
			}, 5*time.Second, 10*time.Millisecond)
			defer conn.Close()
			_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
			require.NoError(t, err)

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the request did not reach the handler")
			}

			if tt.startFails {
				startRun()
			} else {
				cancel()
			}

			select {
			case err := <-runErr:
				tt.checkErr(t, err)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "Run did not return")
			}

			// Reading to the end succeeds only if the server closed the
			// connection. Otherwise the read deadline expires.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, err = io.Copy(io.Discard, conn)
			var netErr net.Error
			assert.False(t, errors.As(err, &netErr) && netErr.Timeout(),
				"the client connection should be closed")

			assert.ErrorContains(t, coreApp.GtfsManager.GtfsDB.Ping(context.Background()),
				"database is closed")
		})
	}
}

func TestRun_GracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	coreApp := &app.Application{}

	srv := &http.Server{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	}

	errCh := make(chan error, 1)

	go func() {
		errCh <- Run(ctx, srv, coreApp, nil, slog.New(slog.DiscardHandler))
	}()

	// Small delay so ListenAndServe starts
	time.Sleep(120 * time.Millisecond)

	// Trigger graceful shutdown
	cancel()

	select {
	case err := <-errCh:
		require.NoError(t, err, "Run returned error on graceful shutdown")
	case <-time.After(3 * time.Second):
		assert.Fail(t, "server did not shut down in time")
	}
}

func TestDumpConfigJSON_WithExampleFile(t *testing.T) {
	t.Setenv("GTFS_PROTECTED_API_KEYS", "")

	// Load configuration from JSON file
	jsonConfig, err := appconf.LoadFromFile("../../config.example.json")

	require.NoError(t, err, "failed to load config.example.json")

	// Convert to app config
	cfg := jsonConfig.ToAppConfig()

	// Convert to GTFS config
	gtfsCfgData, err := jsonConfig.ToGtfsConfigData()
	require.NoError(t, err)
	gtfsCfg := gtfsConfigFromData(gtfsCfgData)

	if len(gtfsCfg.RTFeeds) > 0 {
		if gtfsCfg.RTFeeds[0].Headers == nil {
			gtfsCfg.RTFeeds[0].Headers = make(map[string]string)
		}
		gtfsCfg.RTFeeds[0].Headers["X-API-Key"] = "my-secret-api-key"
	}

	output := string(captureDumpConfig(t, cfg, gtfsCfg))

	// Parse and validate json
	var parsed map[string]any

	err = json.Unmarshal([]byte(output), &parsed)
	require.NoError(t, err, "Output is not a valid JSON")

	assert.Equal(t, float64(cfg.Port), parsed["port"])
	assert.NotContains(t, parsed, "gtfs-static-feed")
	staticFeeds, ok := parsed["gtfs-static-feeds"].([]any)
	require.True(t, ok, "gtfs-static-feeds should be an array")
	require.Len(t, staticFeeds, 1)
	staticFeed, ok := staticFeeds[0].(map[string]any)
	require.True(t, ok, "gtfs-static-feeds[0] should be a map")
	assert.Equal(t, gtfsCfg.GtfsURL, staticFeed["url"])

	feeds, ok := parsed["gtfs-rt-feeds"].([]any)
	require.True(t, ok, "gtfs-rt-feeds should be an array of maps")
	assert.Equal(t, len(gtfsCfg.RTFeeds), len(feeds))

	rtFeed, ok := feeds[0].(map[string]any)
	require.True(t, ok, "feeds[0] should be a map")

	// Check that headers are redacted (:
	headersMap, ok := rtFeed["headers"].(map[string]any)
	require.True(t, ok, "headers should be a map")
	assert.NotEqual(t, "my-secret-api-key", headersMap["X-API-Key"])
	assert.Equal(t, appconf.RedactedValue, headersMap["X-API-Key"])

	// Check that API keys are redacted
	apiKeysStr, ok := parsed["api-keys"].(string)
	require.True(t, ok, "api-keys should be a string")
	assert.Contains(t, apiKeysStr, "REDACTED", "API keys should be redacted")

	exemptApiKeysStr, ok := parsed["exempt-api-keys"].(string)
	require.True(t, ok, "exempt-api-keys should be a string")
	assert.Contains(t, exemptApiKeysStr, "REDACTED", "Exempt API keys should be redacted")

	protectedApiKeysStr, ok := parsed["protected-api-keys"].(string)
	require.True(t, ok, "protected-api-keys should be a string")
	assert.Equal(t, appconf.RedactedValue+" (1 keys)", protectedApiKeysStr)
	assert.NotContains(t, output, "your-secure-test-key-here")

	assert.NotEqual(t, "", rtFeed["trip-updates-url"])
	assert.Equal(t, gtfsCfg.GTFSDataPath, parsed["data-path"])
}

func TestDumpConfigJSON_WithNoProtectedAPIKeys(t *testing.T) {
	output := captureDumpConfig(t, appconf.Config{}, gtfs.Config{})

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(output, &parsed))
	assert.Equal(t, appconf.RedactedValue+" (0 keys)", parsed["protected-api-keys"])
}

func TestDumpConfigJSON_RedactsStaticAndRealtimeFeedURLs(t *testing.T) {
	gtfsCfg := gtfs.Config{
		StaticFeeds: []appconf.GtfsStaticFeed{{
			ID:  "metro",
			URL: "https://user:static-password@example.com/metro.zip?api_key=STATIC_SECRET",
		}},
		RTFeeds: []gtfs.RTFeedConfig{{
			ID:                  "metro-realtime",
			TripUpdatesURL:      "https://example.com/trip-updates.pb?token=TRIP_UPDATES_SECRET",
			VehiclePositionsURL: "https://example.com/vehicle-positions.pb?token=VEHICLE_POSITIONS_SECRET",
			ServiceAlertsURL:    "https://example.com/service-alerts.pb?token=SERVICE_ALERTS_SECRET",
		}},
	}

	output := captureDumpConfig(t, appconf.Config{}, gtfsCfg)

	for _, secret := range []string{
		"static-password",
		"STATIC_SECRET",
		"TRIP_UPDATES_SECRET",
		"VEHICLE_POSITIONS_SECRET",
		"SERVICE_ALERTS_SECRET",
	} {
		assert.NotContains(t, string(output), secret)
	}

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(output, &parsed))

	staticFeeds, ok := parsed["gtfs-static-feeds"].([]any)
	require.True(t, ok)
	require.Len(t, staticFeeds, 1)
	staticFeed, ok := staticFeeds[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "https://xxxxx@example.com/metro.zip?"+appconf.RedactedValue, staticFeed["url"])

	realtimeFeeds, ok := parsed["gtfs-rt-feeds"].([]any)
	require.True(t, ok)
	require.Len(t, realtimeFeeds, 1)
	realtimeFeed, ok := realtimeFeeds[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "https://example.com/trip-updates.pb?"+appconf.RedactedValue, realtimeFeed["trip-updates-url"])
	assert.Equal(t, "https://example.com/vehicle-positions.pb?"+appconf.RedactedValue, realtimeFeed["vehicle-positions-url"])
	assert.Equal(t, "https://example.com/service-alerts.pb?"+appconf.RedactedValue, realtimeFeed["service-alerts-url"])
}

func TestDumpConfigJSON_StaticFeedsRoundTrip(t *testing.T) {
	t.Setenv("GTFS_STATIC_AUTH_NAME", "")
	t.Setenv("GTFS_STATIC_AUTH_VALUE", "")
	loaded := loadGtfsConfigData(t, `{"gtfs-static-feeds": [
		{
			"id": "metro",
			"url": "https://example.com/metro.zip",
			"default-agency-id": "1",
			"agency-id-mappings": {"KCM": "1"},
			"auth-header-name": "X-Key",
			"auth-header-value": "secret",
			"headers": {"Authorization": "Bearer token"},
			"enable-gtfs-tidy": true
		},
		{"url": "https://example.com/st.zip", "default-agency-id": "40"}
	]}`)

	output := captureDumpConfig(t, appconf.Config{}, gtfsConfigFromData(loaded))

	var parsed map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(output, &parsed))
	assert.NotContains(t, parsed, "gtfs-static-feed")
	assert.NotContains(t, string(output), "secret")
	assert.NotContains(t, string(output), "Bearer token")
	reloaded := loadGtfsConfigData(t, `{"gtfs-static-feeds": `+string(parsed["gtfs-static-feeds"])+`}`)

	want := []appconf.GtfsStaticFeed{
		{
			ID:               "metro",
			URL:              "https://example.com/metro.zip",
			DefaultAgencyID:  "1",
			AgencyIDMappings: map[string]string{"KCM": "1"},
			AuthHeaderName:   "X-Key",
			AuthHeaderValue:  appconf.RedactedValue,
			Headers:          map[string]string{"Authorization": appconf.RedactedValue},
			EnableGTFSTidy:   true,
		},
		{
			ID:              "feed-1",
			URL:             "https://example.com/st.zip",
			DefaultAgencyID: "40",
		},
	}
	assert.Equal(t, want, reloaded.StaticFeeds)
}

// loadGtfsConfigData writes configJSON to a file and returns what
// appconf.LoadFromFile and ToGtfsConfigData produce from it.
func loadGtfsConfigData(t *testing.T, configJSON string) appconf.GtfsConfigData {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(configJSON), 0o600))

	jsonConfig, err := appconf.LoadFromFile(path)
	require.NoError(t, err)
	gtfsCfgData, err := jsonConfig.ToGtfsConfigData()
	require.NoError(t, err)
	return gtfsCfgData
}

// captureDumpConfig returns what dumpConfigJSON prints for cfg and gtfsCfg.
func captureDumpConfig(t *testing.T, cfg appconf.Config, gtfsCfg gtfs.Config) []byte {
	t.Helper()
	oldStdout := os.Stdout
	defer func() { os.Stdout = oldStdout }()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	os.Stdout = w

	dumpConfigJSON(cfg, gtfsCfg)

	require.NoError(t, w.Close())
	var output bytes.Buffer
	_, err = io.Copy(&output, r)
	require.NoError(t, err)
	return output.Bytes()
}

func TestGtfsConfigFromData_DerivesFlattenedFieldsFromFirstFeed(t *testing.T) {
	headers := map[string]string{"Authorization": "Bearer token", "X-Custom": "val"}
	staticFeeds := []appconf.GtfsStaticFeed{
		{ID: "a", URL: "https://example.com/a.zip", AuthHeaderName: "X-Key", AuthHeaderValue: "secret", Headers: headers, EnableGTFSTidy: true},
		{ID: "b", URL: "https://example.com/b.zip"},
	}

	gtfsCfg := gtfsConfigFromData(appconf.GtfsConfigData{StaticFeeds: staticFeeds})

	assert.Equal(t, staticFeeds, gtfsCfg.StaticFeeds)
	assert.Equal(t, "https://example.com/a.zip", gtfsCfg.GtfsURL)
	assert.Equal(t, "X-Key", gtfsCfg.StaticAuthHeaderKey)
	assert.Equal(t, "secret", gtfsCfg.StaticAuthHeaderValue)
	assert.Equal(t, headers, gtfsCfg.StaticHeaders)
	assert.True(t, gtfsCfg.EnableGTFSTidy)
}

func TestGtfsConfigFromData_NoStaticFeeds(t *testing.T) {
	gtfsCfg := gtfsConfigFromData(appconf.GtfsConfigData{})

	assert.Empty(t, gtfsCfg.StaticFeeds)
	assert.Empty(t, gtfsCfg.GtfsURL)
	assert.Empty(t, gtfsCfg.StaticAuthHeaderKey)
}

func TestResolveBundleInputs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/bundle-inputs.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version": 1, "feeds": [
			{"id": "metro", "defaultAgencyId": "1", "url": "https://example.com/metro.zip"},
			{"id": "st", "defaultAgencyId": "40", "url": "https://example.com/st.zip"}
		], "stopConsolidationUrl": "https://example.com/consolidation.txt"}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	t.Run("manifest feeds replace the static feed list", func(t *testing.T) {
		var logOutput bytes.Buffer
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logOutput, nil)))
		defer slog.SetDefault(previousLogger)
		gtfsCfgData := appconf.GtfsConfigData{BundleInputsURL: server.URL + "/bundle-inputs.json"}

		require.NoError(t, resolveBundleInputs(context.Background(), &gtfsCfgData))

		want := []appconf.GtfsStaticFeed{
			{ID: "metro", URL: "https://example.com/metro.zip", DefaultAgencyID: "1"},
			{ID: "st", URL: "https://example.com/st.zip", DefaultAgencyID: "40"},
		}
		assert.Equal(t, want, gtfsCfgData.StaticFeeds)
		assert.Equal(t, gtfsCfgData.BundleInputsURL, gtfsConfigFromData(gtfsCfgData).BundleInputsURL)
		assert.Contains(t, logOutput.String(), "only the first static feed is loaded")
		assert.Contains(t, logOutput.String(), "ignored_feeds=[st]")
		assert.Contains(t, logOutput.String(), "feed_count=2")
		assert.Contains(t, logOutput.String(), "has_stop_consolidation_url=true")
	})

	t.Run("fetch failure names the manifest", func(t *testing.T) {
		source := server.URL + "/missing.json"
		gtfsCfgData := appconf.GtfsConfigData{BundleInputsURL: source}

		err := resolveBundleInputs(context.Background(), &gtfsCfgData)

		require.ErrorContains(t, err, source)
		assert.Empty(t, gtfsCfgData.StaticFeeds)
	})

	t.Run("a signed manifest URL is redacted in the log and the error", func(t *testing.T) {
		var logOutput bytes.Buffer
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logOutput, nil)))
		defer slog.SetDefault(previousLogger)

		loaded := appconf.GtfsConfigData{BundleInputsURL: server.URL + "/bundle-inputs.json?sig=s3cr3t"}
		require.NoError(t, resolveBundleInputs(context.Background(), &loaded))
		missing := appconf.GtfsConfigData{BundleInputsURL: server.URL + "/missing.json?sig=s3cr3t"}
		err := resolveBundleInputs(context.Background(), &missing)

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "s3cr3t")
		assert.Contains(t, logOutput.String(), "source="+server.URL+"/bundle-inputs.json?"+appconf.RedactedValue)
		assert.NotContains(t, logOutput.String(), "s3cr3t")
	})

	t.Run("no manifest leaves the static feeds alone", func(t *testing.T) {
		feeds := []appconf.GtfsStaticFeed{{ID: "feed-0", URL: "https://example.com/a.zip"}}
		gtfsCfgData := appconf.GtfsConfigData{StaticFeeds: feeds}

		require.NoError(t, resolveBundleInputs(context.Background(), &gtfsCfgData))

		assert.Equal(t, feeds, gtfsCfgData.StaticFeeds)
	})
}

func TestDumpConfigJSON_BundleInputsURLRoundTrip(t *testing.T) {
	t.Setenv("GTFS_PROTECTED_API_KEYS", "")
	t.Setenv("GTFS_STATIC_AUTH_NAME", "")
	t.Setenv("GTFS_STATIC_AUTH_VALUE", "")
	const manifestURL = "https://example.com/bundle-inputs.json"
	gtfsCfg := gtfs.Config{
		BundleInputsURL: manifestURL,
		StaticFeeds:     []appconf.GtfsStaticFeed{{ID: "metro", URL: "https://example.com/metro.zip", DefaultAgencyID: "1"}},
		GTFSDataPath:    "./gtfs.db",
	}
	cfg := appconf.Config{Port: 4000, RateLimit: 100}

	output := captureDumpConfig(t, cfg, gtfsCfg)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(output, &parsed))
	assert.Equal(t, manifestURL, parsed["gtfs-bundle-inputs-url"])
	assert.NotContains(t, parsed, "gtfs-static-feeds", "the manifest is the source of truth")

	// The API key fields are dumped as redaction summaries, not lists, so
	// drop them; every other key must load again unchanged.
	for _, redactedKey := range []string{"api-keys", "exempt-api-keys", "protected-api-keys"} {
		delete(parsed, redactedKey)
	}
	reloadable, err := json.Marshal(parsed)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "dumped.json")
	require.NoError(t, os.WriteFile(path, reloadable, 0o600))
	reloaded, err := appconf.LoadFromFile(path)
	require.NoError(t, err, "a manifest-mode dump loads again as-is")
	assert.Equal(t, manifestURL, reloaded.BundleInputsURL)
	assert.Nil(t, reloaded.GtfsStaticFeeds)
}

func TestDumpConfigJSON_RedactsSignedBundleInputsURL(t *testing.T) {
	gtfsCfg := gtfs.Config{BundleInputsURL: "https://example.com/bundle-inputs.json?X-Amz-Signature=s3cr3t"}

	output := captureDumpConfig(t, appconf.Config{}, gtfsCfg)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(output, &parsed))
	assert.Equal(t, "https://example.com/bundle-inputs.json?"+appconf.RedactedValue, parsed["gtfs-bundle-inputs-url"])
	assert.NotContains(t, string(output), "s3cr3t")
}

func TestDumpConfigJSON_OmitsEmptyBundleInputsURL(t *testing.T) {
	output := captureDumpConfig(t, appconf.Config{}, gtfs.Config{})

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(output, &parsed))
	assert.NotContains(t, parsed, "gtfs-bundle-inputs-url")
}

// A recovered panic must be as observable as any other 500: its log entry
// carries the request_id the client received, it gets an access-log line,
// and it is counted in the request metrics.
func TestWrapServerMiddlewareRecordsRecoveredPanic(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	// main sets the default logger too, and recovery falls back to it.
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	m := metrics.New()
	t.Cleanup(m.Shutdown)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("boom") })

	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	req.Header.Set("X-Request-ID", "panic-request-1")
	rec := httptest.NewRecorder()
	wrapServerMiddleware(mux, m, logger, clock.RealClock{}).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, "panic-request-1", rec.Header().Get("X-Request-ID"))

	var panicLog, accessLog map[string]any
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal(line, &entry))
		switch entry["msg"] {
		case "handler panic recovered":
			panicLog = entry
		case "http_request":
			accessLog = entry
		}
	}
	require.NotNil(t, panicLog, "the panic must be logged")
	assert.Equal(t, "panic-request-1", panicLog["request_id"])
	require.NotNil(t, accessLog, "the panicking request must have an access-log line")
	assert.Equal(t, "panic-request-1", accessLog["request_id"])
	assert.EqualValues(t, http.StatusInternalServerError, accessLog["status"])

	assert.Equal(t, 1.0, testutil.ToFloat64(m.HTTPRequestsTotal.WithLabelValues(http.MethodGet, "GET /panic", "500")),
		"the panicking request must be counted as a 500")
}
