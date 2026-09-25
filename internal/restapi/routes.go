package restapi

import (
	"net/http"

	"maglev.onebusaway.org/internal/models"
)

type handlerFunc func(w http.ResponseWriter, r *http.Request)

// rateLimitAndValidateAPIKey combines rate limiting and API key validation
func rateLimitAndValidateAPIKey(api *RestAPI, finalHandler handlerFunc) http.Handler {
	finalHandlerHttp := http.HandlerFunc(finalHandler)

	// Apply rate limiting directly to the final handler - use the shared rate limiter instance
	var rateLimitedHandler http.Handler
	if api.rateLimiter != nil {
		rateLimitedHandler = api.rateLimiter.Handler()(finalHandlerHttp)
	} else {
		// Fallback for tests that don't use NewRestAPI constructor
		rateLimitedHandler = finalHandlerHttp
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// First validate API key
		if api.RequestHasInvalidAPIKey(r) {
			api.invalidAPIKeyResponse(w, r)
			return
		}
		// Then apply rate limiting
		rateLimitedHandler.ServeHTTP(w, r)
	})
}

// etagStatic applies ETag middleware at the innermost handler level.
// By using an unnamed function type, Go allows this to be passed seamlessly into
// rateLimitAndValidateAPIKey (which expects handlerFunc).
func etagStatic(api *RestAPI, handler func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	getETagFunc := func(r *http.Request) string {
		if api.GtfsManager != nil {
			return api.GtfsManager.GetSystemETag(r.Context())
		}
		return ""
	}

	wrapped := ETagMiddleware(getETagFunc)(http.HandlerFunc(handler))

	return func(w http.ResponseWriter, r *http.Request) {
		// Call ServeHTTP cleanly on our pre-built handler
		wrapped.ServeHTTP(w, r)
	}
}

// rateLimitAndValidateProtectedAPIKey requires a protected API key without middleware ID validation
func rateLimitAndValidateProtectedAPIKey(api *RestAPI, finalHandler handlerFunc) http.Handler {
	finalHandlerHttp := http.HandlerFunc(finalHandler)

	// Apply rate limiting directly to the final handler
	var rateLimitedHandler http.Handler
	if api.rateLimiter != nil {
		rateLimitedHandler = api.rateLimiter.Handler()(finalHandlerHttp)
	} else {
		rateLimitedHandler = finalHandlerHttp
	}

	// Auth check outermost, matching rateLimitAndValidateAPIKey pattern
	return api.validateProtectedAPIKey(rateLimitedHandler)
}

// SetRoutes registers all API endpoints with the provided mux
func (api *RestAPI) SetRoutes(mux *http.ServeMux) {
	// Health check endpoint - no authentication required
	mux.HandleFunc("GET /healthz", api.healthHandler)

	// --- Metadata Endpoint (Special v2 exception) ---
	mux.Handle("GET /api/v2/metadata.json", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.metadataHandler)))

	// --- Routes without ID validation ---
	// Static endpoints: long cache + static ETag
	mux.Handle("GET /api/where/agencies-with-coverage.json", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.agenciesWithCoverageHandler))))
	mux.Handle("GET /api/where/search/stop.json", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.searchStopsHandler))))
	mux.Handle("GET /api/where/search/route.json", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.routeSearchHandler))))
	mux.Handle("GET /api/where/routes-for-location.json", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.routesForLocationHandler))))

	// Date-sensitive endpoints: short cache, no static ETag (default response depends on current agency-local service date)
	mux.Handle("GET /api/where/stops-for-location.json", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.stopsForLocationHandler)))

	// Non-static endpoints (no ETag)
	mux.Handle("GET /api/where/current-time.json", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.currentTimeHandler)))
	mux.Handle("GET /api/where/trips-for-location.json", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.tripsForLocationHandler)))
	mux.Handle("GET /api/where/arrivals-and-departures-for-location.json", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.arrivalsAndDeparturesForLocationHandler)))
	mux.Handle("GET /api/where/config.json", rateLimitAndValidateAPIKey(api, api.configHandler))
	mux.Handle("GET /api/where/metrics.json", rateLimitAndValidateAPIKey(api, api.metricsHandler))

	// --- Routes with simple ID validation (agency IDs) ---
	mux.Handle("GET /api/where/agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.agencyHandler))))
	mux.Handle("GET /api/where/routes-for-agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.routesForAgencyHandler))))
	mux.Handle("GET /api/where/stop-ids-for-agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.stopIDsForAgencyHandler))))
	mux.Handle("GET /api/where/stops-for-agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.stopsForAgencyHandler))))
	mux.Handle("GET /api/where/route-ids-for-agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.routeIDsForAgencyHandler))))

	// Real-time simple ID endpoints (no ETag)
	mux.Handle("GET /api/where/vehicles-for-agency/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.vehiclesForAgencyHandler)))

	// GTFS-RT exports. The handler sends an ETag computed from the feed bytes.
	mux.Handle("GET /api/gtfs_realtime/vehicle-positions-for-agency/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.vehiclePositionsForAgencyHandler)))
	mux.Handle("GET /api/gtfs_realtime/alerts-for-agency/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.alertsForAgencyHandler)))
	mux.Handle("GET /api/gtfs_realtime/trip-updates-for-agency/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.tripUpdatesForAgencyHandler)))

	// --- Routes with combined ID validation (agency_id_code format) ---
	mux.Handle("GET /api/where/trip/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.tripHandler))))
	mux.Handle("GET /api/where/stop/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.stopHandler))))
	mux.Handle("GET /api/where/shape/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.shapesHandler))))
	mux.Handle("GET /api/where/stops-for-route/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.stopsForRouteHandler))))
	mux.Handle("GET /api/where/schedule-for-stop/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagSchedule(api, api.scheduleForStopHandler))))
	mux.Handle("GET /api/where/schedule-for-route/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagSchedule(api, api.scheduleForRouteHandler))))
	mux.Handle("GET /api/where/block/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.blockHandler))))
	mux.Handle("GET /api/where/route/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.routeHandler))))

	// Real-time or transactional combined ID endpoints (no ETag)
	mux.Handle("GET /api/where/report-problem-with-trip/{id}", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateAPIKey(api, api.reportProblemWithTripHandler)))
	mux.Handle("GET /api/where/report-problem-with-stop/{id}", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateAPIKey(api, api.reportProblemWithStopHandler)))
	// Android calls these with no path id (ObaWebService). The handler reads tripId/stopId from the query.
	mux.Handle("GET /api/where/report-problem-with-trip.json", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateAPIKey(api, api.reportProblemWithTripHandler)))
	mux.Handle("GET /api/where/report-problem-with-stop.json", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateAPIKey(api, api.reportProblemWithStopHandler)))
	mux.Handle("GET /api/where/problem-reports-for-trip/{id}", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateProtectedAPIKey(api, api.problemReportsForTripHandler)))
	mux.Handle("GET /api/where/problem-reports-for-stop/{id}", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateProtectedAPIKey(api, api.problemReportsForStopHandler)))
	mux.Handle("GET /api/where/trip-details/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.tripDetailsHandler)))
	mux.Handle("GET /api/where/trip-for-vehicle/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.tripForVehicleHandler)))
	mux.Handle("GET /api/where/arrival-and-departure-for-stop/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.arrivalAndDepartureForStopHandler)))
	mux.Handle("GET /api/where/trips-for-route/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.tripsForRouteHandler)))
	mux.Handle("GET /api/where/situation/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.situationHandler)))
	mux.Handle("GET /api/where/arrivals-and-departures-for-stop/{id}", CacheControlMiddleware(models.CacheDurationShort, rateLimitAndValidateAPIKey(api, api.arrivalsAndDeparturesForStopHandler)))

	// --- /api/ondemand: static-data surfaces on the long-cache, static-ETag tier ---
	mux.Handle("GET /api/ondemand/service/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.onDemandServiceHandler))))
	mux.Handle("GET /api/ondemand/services-for-agency/{id}", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.onDemandServicesForAgencyHandler))))
	mux.Handle("GET /api/ondemand/services-for-location.json", CacheControlMiddleware(models.CacheDurationLong, rateLimitAndValidateAPIKey(api, etagStatic(api, api.onDemandServicesForLocationHandler))))

	// Unknown API paths get the JSON 404 envelope. Every registered pattern is
	// more specific, so this only catches paths no endpoint serves. The key
	// check runs first, so a caller without a valid key gets the same 401 as
	// on every other /api/ path, and the 404 is never cached.
	mux.Handle("GET /api/", CacheControlMiddleware(models.CacheDurationNone, rateLimitAndValidateAPIKey(api, api.sendNotFound)))
}
