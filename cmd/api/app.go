package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/bundleinputs"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/metrics"
	"maglev.onebusaway.org/internal/restapi"
	"maglev.onebusaway.org/internal/webui"
)

// gtfsShutdownTimeout bounds how long we wait for GTFS background workers
// during shutdown before closing the database anyway.
const (
	gtfsShutdownTimeout   = 30 * time.Second
	serverShutdownTimeout = 30 * time.Second
)

func gtfsConfigFromData(gtfsCfgData appconf.GtfsConfigData) gtfs.Config {
	gtfsCfg := gtfs.Config{
		StaticFeeds:     gtfsCfgData.StaticFeeds,
		BundleInputsURL: gtfsCfgData.BundleInputsURL,
		GTFSDataPath:    gtfsCfgData.GTFSDataPath,
		Env:             gtfsCfgData.Env,

		StaticRefreshInterval: gtfsCfgData.StaticRefreshInterval,
	}
	// The importer still loads only the first static feed.
	if len(gtfsCfgData.StaticFeeds) > 0 {
		first := gtfsCfgData.StaticFeeds[0]
		gtfsCfg.GtfsURL = first.URL
		gtfsCfg.StaticAuthHeaderKey = first.AuthHeaderName
		gtfsCfg.StaticAuthHeaderValue = first.AuthHeaderValue
		gtfsCfg.StaticHeaders = first.Headers
		gtfsCfg.EnableGTFSTidy = first.EnableGTFSTidy
	}

	for _, feedData := range gtfsCfgData.RTFeeds {
		gtfsCfg.RTFeeds = append(gtfsCfg.RTFeeds, gtfs.RTFeedConfig{
			ID:                  feedData.ID,
			AgencyIDs:           feedData.AgencyIDs,
			TripUpdatesURL:      feedData.TripUpdatesURL,
			VehiclePositionsURL: feedData.VehiclePositionsURL,
			ServiceAlertsURL:    feedData.ServiceAlertsURL,
			Headers:             feedData.Headers,
			RefreshInterval:     feedData.RefreshInterval,
			Enabled:             feedData.Enabled,
		})
	}

	return gtfsCfg
}

// resolveBundleInputs fills the static feed list from the bundle-inputs
// manifest when gtfs-bundle-inputs-url is set. The manifest is read once,
// at startup: the periodic static reload keeps the feeds resolved here and
// does not read the manifest again until multi-feed import lands.
func resolveBundleInputs(ctx context.Context, gtfsCfgData *appconf.GtfsConfigData) error {
	if gtfsCfgData.BundleInputsURL == "" {
		return nil
	}
	manifest, err := bundleinputs.Fetch(ctx, gtfsCfgData.BundleInputsURL)
	if err != nil {
		return fmt.Errorf("failed to load gtfs-bundle-inputs-url: %w", err)
	}
	gtfsCfgData.UseStaticFeeds(manifest.StaticFeeds())
	slog.Info("loaded static feeds from bundle inputs manifest",
		"component", "config_loader",
		"source", appconf.RedactURL(gtfsCfgData.BundleInputsURL),
		"feed_count", len(manifest.Feeds),
		"has_stop_consolidation_url", manifest.StopConsolidationURL != "")
	return nil
}

// ParseAPIKeys splits a comma-separated string of API keys and trims whitespace from each key.
// Returns an empty slice if the input is empty.
func ParseAPIKeys(apiKeysFlag string) []string {
	if apiKeysFlag == "" {
		return []string{}
	}

	keys := strings.Split(apiKeysFlag, ",")
	for i := range keys {
		keys[i] = strings.TrimSpace(keys[i])
	}
	return keys
}

// cliProtectedAPIKeys resolves the protected API keys for a flag-based start:
// the -protected-api-keys flag wins, then GTFS_PROTECTED_API_KEYS, then the
// default for the environment.
func cliProtectedAPIKeys(protectedAPIKeysFlag string, env string) []string {
	if flagKeys := ParseAPIKeys(protectedAPIKeysFlag); len(flagKeys) > 0 {
		return flagKeys
	}
	if envKeys := appconf.ProtectedAPIKeysFromEnv(); len(envKeys) > 0 {
		return envKeys
	}
	return appconf.DefaultProtectedAPIKeys(env)
}

// flagVisited reports whether any of the named flags was set on the command
// line. Used so defaults (for example -api-keys=test) are not treated as
// explicit when distinguishing flag vs env precedence.
func flagVisited(names ...string) bool {
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}
	visited := false
	flag.Visit(func(f *flag.Flag) {
		if _, ok := wanted[f.Name]; ok {
			visited = true
		}
	})
	return visited
}

// applyCLIAdmissionDefaults gives an enabled CLI request the same queue
// default as a JSON config unless it explicitly sets the queue size.
func applyCLIAdmissionDefaults(cfg *appconf.Config) {
	if cfg.MaxInFlight > 0 && !flagVisited("max-queued-requests") {
		cfg.MaxQueuedRequests = cfg.MaxInFlight * 2
	}
}

// apiKeysFlagExplicit reports whether -api-keys was set on the command line.
// The flag defaults to "test", so callers must use flag.Visit (not a non-empty
// value check) to distinguish an explicit set from the default.
func apiKeysFlagExplicit() bool {
	return flagVisited("api-keys")
}

func parseLogLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func newLogHandler(format string, level slog.Level) slog.Handler {
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(format, "json") {
		return slog.NewJSONHandler(os.Stdout, opts)
	}
	return slog.NewTextHandler(os.Stdout, opts)
}

// BuildApplication creates and initializes the Application with all dependencies.
// This includes initializing the GTFS manager, and creating the direction calculator.
// Returns an error if GTFS manager initialization fails.
func BuildApplication(ctx context.Context, cfg appconf.Config, gtfsCfg gtfs.Config, logger *slog.Logger) (*app.Application, error) {
	appMetrics := metrics.NewWithLogger(logger)
	gtfsCfg.Metrics = appMetrics

	// Select clock implementation based on environment
	appClock := createClock(cfg.Env)
	gtfsCfg.Clock = appClock

	gtfsManager, err := gtfs.InitGTFSManager(ctx, gtfsCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize GTFS manager: %w", err)
	}

	var directionCalculator *gtfs.AdvancedDirectionCalculator
	if gtfsManager != nil {
		directionCalculator = gtfs.NewAdvancedDirectionCalculator(gtfsManager.GtfsDB.Queries)
		// Register the calculator on the manager so ForceUpdate can evict the
		// direction cache after every DB update.
		gtfsManager.DirectionCalculator = directionCalculator
	}

	coreApp := &app.Application{
		Config:              cfg,
		GtfsConfig:          gtfsCfg,
		GtfsManager:         gtfsManager,
		DirectionCalculator: directionCalculator,
		Clock:               appClock,
		Metrics:             appMetrics,
	}

	// Start DB stats collector using a provider so metrics follow DB hot-swap.
	if gtfsManager != nil {
		appMetrics.StartDBStatsCollector(func() metrics.DBStatsProvider {
			if gtfsManager.GtfsDB == nil {
				return nil
			}
			return gtfsManager.GtfsDB
		}, 15*time.Second)
	}

	return coreApp, nil
}

// createClock returns the appropriate Clock implementation based on environment.
// - Production/Development: RealClock (uses actual system time)
// - Test: EnvironmentClock (reads from FAKETIME env var or file, fallback to system time)
func createClock(env appconf.Environment) clock.Clock {
	switch env {
	case appconf.Test:
		return clock.NewEnvironmentClock("FAKETIME", "/etc/faketimerc", time.Local)
	default:
		return clock.RealClock{}
	}
}

// wrapServerMiddleware applies the server-wide middleware around h.
// Order, outermost first: request ID, request logging, metrics, panic
// recovery, body size limit.
//
// Recovery sits inside the request ID, request logging and metrics layers,
// so a recovered panic is logged with its request_id, written to the access
// log and counted in the metrics like any other 500. Those three layers run
// no handler code, and net/http still recovers a panic in them.
func wrapServerMiddleware(h http.Handler, m *metrics.Metrics, logger *slog.Logger, c clock.Clock) http.Handler {
	h = restapi.SizeLimitMiddleware(1 << 20)(h) // 1 MB limit
	h = restapi.NewRecoveryMiddleware(logger, c)(h)
	h = restapi.MetricsHandler(m)(h)
	h = restapi.NewRequestLoggingMiddleware(logger)(h)
	return restapi.RequestIDMiddleware(h)
}

// CreateServer creates and configures the HTTP server with routes and middleware.
// Sets up both REST API routes and WebUI routes, applies security headers, and adds request logging.
func CreateServer(coreApp *app.Application, cfg appconf.Config, logger *slog.Logger) (*http.Server, *restapi.RestAPI) {
	api := restapi.NewRestAPI(coreApp)

	webUI := &webui.WebUI{
		Application: coreApp,
	}

	mux := http.NewServeMux()

	api.SetRoutes(mux)
	webUI.SetWebUIRoutes(mux)

	// Add metrics endpoint (no auth required) - uses custom registry with structured error logging
	mux.Handle("GET /metrics", promhttp.HandlerFor(coreApp.Metrics.Registry, promhttp.HandlerOpts{
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}))

	// Apply API-specific middleware closest to the routes. Both middlewares
	// guard on the "/api/" path prefix internally, so wrapping the whole mux
	// leaves web UI and other endpoints untouched.
	// Order (innermost to outermost): expiry -> version.
	var apiHandler http.Handler = mux
	apiHandler = restapi.GtfsExpiryMiddleware(api.GtfsManager, api.Clock)(apiHandler)
	apiHandler = api.VersionValidationMiddleware(apiHandler)

	// Apply compression around apiHandler (the mux plus API-specific middleware)
	compressedMux := restapi.CompressionMiddleware(apiHandler)

	// Add freshness middleware
	freshnessHandler := api.FreshnessMiddleware(compressedMux)

	// Admission control wraps the API handlers but sits inside security
	// headers, the global logging/metrics middleware, and recovery, so shed
	// requests are still observed and carry normal response headers without
	// reaching routing or database work.
	admission := restapi.NewAdmissionControl(cfg.MaxInFlight, cfg.MaxQueuedRequests, cfg.QueueTimeout, coreApp.Clock)
	secureHandler := api.WithSecurityHeaders(restapi.WithAdmissionControl(admission, freshnessHandler))

	srv := &http.Server{
		Addr:           net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler:        wrapServerMiddleware(secureHandler, coreApp.Metrics, logger, coreApp.Clock),
		IdleTimeout:    time.Minute,
		ReadTimeout:    5 * time.Second,
		WriteTimeout:   10 * time.Second,
		MaxHeaderBytes: 1 << 20, // 1 MB (explicit; matches Go's default)
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	return srv, api
}

// Run manages the server lifecycle with graceful shutdown.
// Starts the server in a goroutine, waits for shutdown signals (SIGINT, SIGTERM) or context cancellation,
// and performs graceful shutdown with a 30-second timeout.
// Returns an error if the server fails to start or shutdown fails.
func Run(ctx context.Context, srv *http.Server, coreApp *app.Application, api *restapi.RestAPI, logger *slog.Logger) error {
	cfg := coreApp.Config
	tlsEnabled := cfg.TLSCertPath != "" && cfg.TLSKeyPath != ""
	logger.Info("starting server", "addr", srv.Addr, "tls", tlsEnabled)

	// Set up signal handling for graceful shutdown, merging with provided context
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Channel to capture server errors
	serverErrors := make(chan error, 1)

	// Start server in a goroutine
	go func() {
		var err error
		if tlsEnabled {
			err = srv.ListenAndServeTLS(cfg.TLSCertPath, cfg.TLSKeyPath)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			serverErrors <- err
		}
	}()

	// Wait for either shutdown signal/context cancellation or server error
	select {
	case err := <-serverErrors:
		// The application may already own background workers when
		// ListenAndServe returns an error. Drain active handlers before closing
		// application dependencies.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverShutdownTimeout)
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			logger.Error("server shutdown after serve failure did not complete", "error", shutdownErr)
		} else {
			shutdownApplicationResources(coreApp, api, logger)
		}
		cancel()
		return fmt.Errorf("server failed to start: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down server...")
	}

	// Create shutdown context with timeout
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown server
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server forced to shutdown", "error", err)
		return fmt.Errorf("server forced to shutdown: %w", err)
	}

	shutdownApplicationResources(coreApp, api, logger)

	logger.Info("server exited")
	return nil
}

// shutdownApplicationResources stops application-owned background workers in
// dependency order. Callers must stop HTTP serving before invoking this helper
// so active handlers cannot access dependencies after they are closed.
func shutdownApplicationResources(coreApp *app.Application, api *restapi.RestAPI, logger *slog.Logger) {
	// Stop API-owned resources before shutting down their dependencies.
	if api != nil {
		api.Shutdown()
	}

	// Stop the DB stats collector before the GTFS manager closes the database
	// that supplies its connection-pool statistics.
	if coreApp.Metrics != nil {
		coreApp.Metrics.Shutdown()
	}

	// Stop GTFS polling and static-update workers, then close the database.
	if coreApp.GtfsManager != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), gtfsShutdownTimeout)
		defer cancel()
		if err := coreApp.GtfsManager.Shutdown(shutdownCtx); err != nil {
			logger.Error("GTFS manager shutdown did not complete cleanly", "error", err)
		}
	}
}

// dumpConfigJSON converts current configuration to JSON and prints it to stdout
func dumpConfigJSON(cfg appconf.Config, gtfsCfg gtfs.Config) {
	// Convert environment enum to string
	envStr := "development"
	switch cfg.Env {
	case appconf.Development:
		envStr = "development"
	case appconf.Test:
		envStr = "test"
	case appconf.Production:
		envStr = "production"
	}

	// Build JSON config structure
	jsonConfig := map[string]any{
		"role":               cfg.Role,
		"host":               cfg.Host,
		"port":               cfg.Port,
		"env":                envStr,
		"api-keys":           fmt.Sprintf("%s (%d keys)", appconf.RedactedValue, len(cfg.ApiKeys)),
		"exempt-api-keys":    fmt.Sprintf("%s (%d keys)", appconf.RedactedValue, len(cfg.ExemptApiKeys)),
		"protected-api-keys": fmt.Sprintf("%s (%d keys)", appconf.RedactedValue, len(cfg.ProtectedApiKeys)),
		"rate-limit":         cfg.RateLimit,
		"max-in-flight":      cfg.MaxInFlight,
		"data-path":          gtfsCfg.GTFSDataPath,
	}
	if cfg.MaxInFlight > 0 {
		jsonConfig["max-queued-requests"] = cfg.MaxQueuedRequests
		jsonConfig["queue-timeout"] = cfg.QueueTimeout.String()
	}

	refreshInterval := gtfsCfg.StaticRefreshInterval
	if refreshInterval == 0 {
		refreshInterval = appconf.DefaultStaticRefreshInterval
	}
	jsonConfig["gtfs-static-refresh-interval"] = refreshInterval.String()

	// In manifest mode the manifest is the source of truth, and the config
	// rejects it next to gtfs-static-feeds. The startup log lists the feeds
	// it resolved to.
	if gtfsCfg.BundleInputsURL != "" {
		jsonConfig["gtfs-bundle-inputs-url"] = appconf.RedactURL(gtfsCfg.BundleInputsURL)
	} else {
		jsonConfig["gtfs-static-feeds"] = dumpStaticFeeds(gtfsCfg.StaticFeeds)
	}

	var feeds []map[string]any
	for _, feedCfg := range gtfsCfg.RTFeeds {
		feed := map[string]any{
			"id":                    feedCfg.ID,
			"trip-updates-url":      appconf.RedactURL(feedCfg.TripUpdatesURL),
			"vehicle-positions-url": appconf.RedactURL(feedCfg.VehiclePositionsURL),
			"service-alerts-url":    appconf.RedactURL(feedCfg.ServiceAlertsURL),
			"refresh-interval":      feedCfg.RefreshInterval,
			"enabled":               feedCfg.Enabled,
		}
		if len(feedCfg.AgencyIDs) > 0 {
			feed["agency-ids"] = feedCfg.AgencyIDs
		}
		if len(feedCfg.Headers) > 0 {
			feed["headers"] = appconf.RedactHeaderValues(feedCfg.Headers)
		}
		feeds = append(feeds, feed)
	}
	jsonConfig["gtfs-rt-feeds"] = feeds

	// Marshal to JSON with indentation
	output, err := json.MarshalIndent(jsonConfig, "", "  ")
	if err != nil {
		logger := slog.Default().With(slog.String("component", "app"))
		logging.LogError(logger, "Error marshaling config to JSON", err)
		os.Exit(1)
	}

	fmt.Println(string(output))
}

// dumpStaticFeeds returns the static feeds with their secrets redacted.
// The redacted values still allow the dump to be parsed by
// appconf.LoadFromFile, but the redacted URLs and auth values cannot be used
// to fetch the configured feeds.
func dumpStaticFeeds(feeds []appconf.GtfsStaticFeed) []appconf.GtfsStaticFeed {
	dumped := make([]appconf.GtfsStaticFeed, 0, len(feeds))
	for _, feed := range feeds {
		dumped = append(dumped, feed.Redacted())
	}
	return dumped
}
