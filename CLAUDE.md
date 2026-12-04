# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Getting Started

**Prerequisites** (choose one):
- **Native**: Go 1.24.2 or later
- **Docker**: Docker 20.10+ and Docker Compose v2.0+

**Setup**:
- Native: Copy `config.example.json` to `config.json` and configure required values
- Docker: Copy `config.docker.example.json` to `config.docker.json` and change `api-keys` to secure values

**Verify installation**: `http://localhost:4000/healthz`

## Development Commands

All commands are managed through the Makefile:

- `make run` - Build and run the server with config from `config.json`
- `make build` - Build the application binary to `bin/maglev`
- `make test` - Run all tests
- `make load-test` - Run smoketest and stresstest (k6)
- `make lint` - Run `go vet`
- `make coverage` - Generate test coverage report with HTML output
- `make coverage-report` - Output per-package test coverage as JSON for CI parsing (requires jq)
- `make models` - Regenerate sqlc models from SQL queries
- `make watch` - Run with Air for live reloading during development
- `make fmt` - Format all Go code with `gofmt -w .`
- `make clean` - Clean build artifacts
- `make build-pure` - Build without CGO (pure Go SQLite driver)
- `make test-pure` - Run tests without CGO
- `make update-openapi` - Fetch latest upstream OpenAPI spec and overwrite `testdata/openapi.yml`
- `make check-openapi` - Verify `testdata/openapi.yml` matches upstream (exits 1 if out of date)

**Build tags**: When running `go` commands directly (not via Makefile), you must pass `-tags "sqlite_fts5 sqlite_math_functions"` for CGO builds or `-tags "purego"` for pure Go builds.

**OpenAPI spec**: CI checks that `testdata/openapi.yml` is in sync with [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml) on every push and PR. If upstream has changed, CI fails — run `make update-openapi` locally and commit the updated file.

## Load Testing and Profiling

See `loadtest/README.md`. Start with pprof enabled: `MAGLEV_ENABLE_PPROF=1 make run`, then run `k6 run loadtest/k6/scenarios.js`. Capture CPU profiles with `go tool pprof http://localhost:6060/debug/pprof/profile?seconds=30`.

## Docker Commands

Docker provides a consistent development environment across all platforms:

- `make docker-build` - Build the Docker image
- `make docker-run` - Build and run the container with mounted config
- `make docker-stop` - Stop and remove the running container
- `make docker-compose-up` - Start production services with Docker Compose
- `make docker-compose-down` - Stop Docker Compose services
- `make docker-compose-dev` - Start development environment with live reload
- `make docker-clean` - Remove Docker images (preserves data volumes)
- `make docker-clean-all` - Remove all Docker images and volumes (destructive)

**Quick Start with Docker:**
```bash
cp config.docker.example.json config.docker.json
docker-compose up
```

**Development with live reload:**
```bash
docker-compose -f docker-compose.dev.yml up
```

**Docker Files:**
- `Dockerfile` - Multi-stage production build (Go 1.24 + Alpine)
- `Dockerfile.dev` - Development image with Air live reload
- `docker-compose.yml` - Production configuration with volumes and health check
- `docker-compose.dev.yml` - Development setup with source mounting
- `.dockerignore` - Files excluded from Docker context
- `.air.docker.toml` - Air live reload configuration for Docker development

## Debugging

Use Delve for debugging:

```bash
# Install Delve
go install github.com/go-delve/delve/cmd/dlv@latest

# Build the app
make build

# Start the debugger
dlv --listen=:2345 --headless=true --api-version=2 --accept-multiclient exec ./bin/maglev
```

Then connect from GoLand IDE or other Delve-compatible debugger.

## Contributing

@CONTRIBUTING.md

Follow these guidelines in full before making or even proposing any code changes in this repo — its guidelines on size, scope, commit hygiene, testing, code reuse, and complexity should shape the code as it's written, not just get checked afterward.

## Architecture Overview

This is a Go 1.24.2+ application that provides a REST API for OneBusAway transit data. The architecture follows a layered design:

### File Structure

```
maglev/
├── cmd/api/              # Application entry point
├── internal/
│   ├── app/              # Application container (dependency injection)
│   ├── appconf/          # Configuration management
│   ├── gtfs/             # GTFS data management (static + real-time)
│   ├── logging/          # Structured logging and error handling
│   ├── models/           # Business models and API response structures
│   ├── restapi/          # HTTP handlers and middleware
│   ├── utils/            # Helper functions (geometry, ID parsing, validation)
│   └── webui/            # Web interface handlers
├── gtfsdb/               # SQLite database layer (sqlc models & handwritten helpers)
└── testdata/             # Test fixtures (RABA GTFS data, protobuf files)
```

### Core Components

- **Application Layer** (`internal/app/`): Central dependency injection container holding config, logger, and GTFS manager
- **REST API Layer** (`internal/restapi/`): HTTP handlers for the OneBusAway API endpoints
- **Web UI Layer** (`internal/webui/`): HTTP handlers for the web interface and landing page
- **GTFS Manager** (`internal/gtfs/`): Manages both static GTFS data and real-time feeds (trip updates, vehicle positions)
- **Database Layer** (`gtfsdb/`): SQLite database with sqlc-generated queries and models, plus handwritten helpers
- **Models** (`internal/models/`): Business logic and data structures for agencies, routes, stops, trips, vehicles
- **Utilities** (`internal/utils/`, `internal/appconf/`, `internal/logging/`): Helper functions, configuration management, and logging

### Data Flow

1. GTFS static data is loaded from URLs or local files into SQLite via the GTFS manager
2. Real-time data (GTFS-RT) is periodically fetched and merged with static data
3. REST API handlers query the GTFS manager and database to serve OneBusAway-compatible responses
4. All database access uses sqlc-generated type-safe queries from `gtfsdb/query.sql`

### Key Patterns

- Dependency injection through the `Application` struct
- All HTTP handlers embed `*app.Application` for access to shared dependencies
- Database operations use sqlc for compile-time query validation
- Real-time data is managed with read-write mutexes for concurrent access
- Configuration is handled through JSON config file or command-line flags

## Implemented API Endpoints

All endpoints are registered in `internal/restapi/routes.go`:

| Endpoint | Handler | Description |
|----------|---------|-------------|
| `/healthz` | `health_handler.go` | Server health and feed freshness |
| `/api/v2/metadata.json` | `metadata_handler.go` | GTFS data freshness and loaded bundle |
| `/api/where/current-time.json` | `current_time_handler.go` | Server time |
| `/api/where/config.json` | `config_handler.go` | Build and Git metadata |
| `/api/where/metrics.json` | `metrics_handler.go` | Feed metrics and diagnostics |
| `/api/where/agencies-with-coverage.json` | `agencies_with_coverage_handler.go` | All agencies with coverage areas |
| `/api/where/agency/{id}` | `agency_handler.go` | Single agency details |
| `/api/where/routes-for-agency/{id}` | `routes_for_agency_handler.go` | Routes for an agency |
| `/api/where/route-ids-for-agency/{id}` | `route_ids_for_agency_handler.go` | Route IDs only |
| `/api/where/route/{id}` | `route_handler.go` | Single route details |
| `/api/where/routes-for-location.json` | `routes_for_location_handler.go` | Routes near coordinates |
| `/api/where/search/route.json` | `route_search_handler.go` | Search routes by name |
| `/api/where/stops-for-agency/{id}` | `stops_for_agency_handler.go` | Stops for an agency |
| `/api/where/stop-ids-for-agency/{id}` | `stop_ids_for_agency_handler.go` | Stop IDs only |
| `/api/where/stop/{id}` | `stop_handler.go` | Single stop details |
| `/api/where/stops-for-location.json` | `stops_for_location_handler.go` | Stops near coordinates |
| `/api/where/stops-for-route/{id}` | `stops_for_route_handler.go` | Stops on a route |
| `/api/where/search/stop.json` | `search_stops_handler.go` | Search stops by name |
| `/api/where/trip/{id}` | `trip_handler.go` | Single trip details |
| `/api/where/trip-details/{id}` | `trip_details_handler.go` | Extended trip info with status |
| `/api/where/trips-for-route/{id}` | `trips_for_route_handler.go` | Trips on a route |
| `/api/where/trips-for-location.json` | `trips_for_location_handler.go` | Active trips near coordinates |
| `/api/where/trip-for-vehicle/{id}` | `trip_for_vehicle_handler.go` | Trip for a vehicle |
| `/api/where/vehicles-for-agency/{id}` | `vehicles_for_agency_handler.go` | Real-time vehicles |
| `/api/where/block/{id}` | `block_handler.go` | Block configuration |
| `/api/where/shape/{id}` | `shapes_handler.go` | Polyline shape data |
| `/api/where/schedule-for-stop/{id}` | `schedule_for_stop_handler.go` | Stop schedule |
| `/api/where/schedule-for-route/{id}` | `schedule_for_route_handler.go` | Route schedule |
| `/api/where/arrival-and-departure-for-stop/{id}` | `arrival_and_departure_for_stop_handler.go` | Single arrival and departure for a stop |
| `/api/where/arrivals-and-departures-for-stop/{id}` | `arrivals_and_departures_for_stop_handler.go` | Arrivals and departures for a stop |
| `/api/where/arrivals-and-departures-for-location.json` | `arrivals_and_departures_for_location_handler.go` | Arrivals and departures near coordinates |
| `/api/where/situation/{id}` | `situation_handler.go` | Service alert details |
| `/api/where/report-problem-with-trip/{id}` | `report_problem_with_trip_handler.go` | Report trip issue |
| `/api/where/report-problem-with-trip.json` | `report_problem_with_trip_handler.go` | Report trip issue (query-param variant) |
| `/api/where/report-problem-with-stop/{id}` | `report_problem_with_stop_handler.go` | Report stop issue |
| `/api/where/report-problem-with-stop.json` | `report_problem_with_stop_handler.go` | Report stop issue (query-param variant) |
| `/api/where/problem-reports-for-trip/{id}` | `problem_reports_for_trip_handler.go` | Problem reports for a trip (protected key) |
| `/api/where/problem-reports-for-stop/{id}` | `problem_reports_for_stop_handler.go` | Problem reports for a stop (protected key) |
| `/api/gtfs_realtime/vehicle-positions-for-agency/{id}.pb` | `vehicle_positions_for_agency_handler.go` | GTFS-RT vehicle positions for an agency |
| `/api/gtfs_realtime/alerts-for-agency/{id}.pb` | `alerts_for_agency_handler.go` | GTFS-RT service alerts for an agency |
| `/api/gtfs_realtime/trip-updates-for-agency/{id}.pb` | `trip_updates_for_agency_handler.go` | GTFS-RT trip updates for an agency |
| `/api/ondemand/service/{id}` | `ondemand_service_handler.go` | Single on-demand (GTFS-Flex) service with rules and references |
| `/api/ondemand/services-for-agency/{id}` | `ondemand_services_for_agency_handler.go` | An agency's on-demand services |
| `/api/ondemand/services-for-location.json` | `ondemand_services_for_location_handler.go` | On-demand services covering a point/radius or viewport |

## Middleware Components

Located in `internal/restapi/`:

| Middleware | File | Description |
|------------|------|-------------|
| **Compression** | `compression_middleware.go` | Gzip compression using `klauspost/compress/gzhttp`. Default: 1KB min size, level 6 |
| **Rate Limiting** | `rate_limit_middleware.go` | One shared `golang.org/x/time/rate` limiter for the whole service. Keys listed in `exempt-api-keys` bypass it |
| **Request Logging** | `request_logging_middleware.go` | HTTP request/response logging |
| **Security** | `security_middleware.go` | Security headers and protections |

Middleware is applied at two levels, each listed innermost to outermost:

- **Per route** (`internal/restapi/routes.go`): `handler → rate limiting → API key validation → Cache-Control`. Some handlers are also wrapped in an ETag middleware (`etagStatic`) inside rate limiting.
- **Around the whole mux** (`cmd/api/app.go`): `GTFS expiry → version validation → compression → freshness → security headers → metrics → request logging → request ID → size limit → panic recovery`.

## Helper Modules

### ID Utilities (`internal/utils/api.go`)

OneBusAway uses combined IDs in the format `{agency_id}_{code_id}`:

```go
// Extract parts from combined ID
agencyID, codeID, err := utils.ExtractAgencyIDAndCodeID("25_1234")
// agencyID = "25", codeID = "1234"

// Extract just one part
agencyID, _ := utils.ExtractAgencyID("25_1234")
codeID, _ := utils.ExtractCodeID("25_1234")

// Form combined ID
combinedID := utils.FormCombinedID("25", "1234") // "25_1234"

// Extract ID from HTTP request path (removes .json extension)
id := utils.ExtractIDFromParams(r) // "25_1234.json" → "25_1234"
```

### Geometry (`internal/utils/geometry.go`)

```go
// Calculate distance in meters between two coordinates
distance := utils.Haversine(lat1, lon1, lat2, lon2)
```

### Parameter Parsing (`internal/utils/api.go`)

```go
// Parse float parameters with validation
lat, fieldErrors := utils.ParseFloatParam(r.URL.Query(), "lat", nil)

// Parse time parameter (epoch ms or yyyy-MM-dd_HH-mm-ss)
dateStr, parsedTime, fieldErrors, ok := utils.ParseTimeParameter(timeParam, location, clock)
```

### Vehicle Status (`internal/restapi/vehicles_helper.go`)

```go
// Convert GTFS-RT schedule relationship to OneBusAway status and phase
status, phase := GetVehicleStatusAndPhase(vehicle)
// Returns: ("SCHEDULED", "in_progress"), ("CANCELED", ""), ("ADDED", "in_progress"), ("DUPLICATED", "in_progress")
// For nil vehicle: ("default", "scheduled")
```

## Database Management

The project uses SQLite with sqlc for type-safe database access:

- Schema: `gtfsdb/schema.sql`
- Queries: `gtfsdb/query.sql`
- Generated code: `gtfsdb/db.go`, `gtfsdb/models.go`, and `gtfsdb/query.sql.go`
- Configuration: `gtfsdb/sqlc.yml`

After modifying SQL queries or schema, run `make models` to regenerate the Go code.

### Key Database Queries

**Single Entity Lookups:**
- `GetAgency`, `GetRoute`, `GetStop`, `GetTrip` - Fetch by ID

**Agency-scoped Queries:**
- `GetRouteIDsForAgency`, `GetStopIDsForAgency` - IDs for an agency
- `GetStopForAgency` - Stop verified to belong to agency

**Location-based:**
- `GetStopsWithinBounds` - Spatial query for stops in bounding box

**Route/Trip Relations:**
- `GetStopIDsForRoute`, `GetStopIDsForTrip` - Stop IDs on route/trip
- `GetRoutesForStop`, `GetRouteIDsForStops` - Routes serving a stop
- `GetAllTripsForRoute`, `GetTripsForRouteInActiveServiceIDs` - Trips on route
- `GetStopsForRoute` - All stops on a route

**Schedule Data:**
- `GetScheduleForStop`, `GetScheduleForStopOnDate` - Stop schedules
- `GetStopTimesForTrip`, `GetStopTimesForStopInWindow` - Stop times
- `GetArrivalsAndDeparturesForStop` - Arrivals/departures

**Block Operations:**
- `GetTripsByBlockID`, `GetBlockDetails` - Block trip sequences
- `GetTripsByBlockIDOrdered` - Trips ordered by departure time

**Shape Data:**
- `GetShapeByID`, `GetShapePointsForTrip` - Route polylines
- `GetShapesGroupedByTripHeadSign` - Shapes by direction

**Service Calendar:**
- `GetActiveServiceIDsForDate` - Active services for a date
- `GetCalendarByServiceID`, `GetCalendarDateExceptionsForServiceID` - Service patterns

**Batch Queries (N+1 prevention):**
- `GetRoutesForStops`, `GetAgenciesForStops` - Batch lookups
- `GetStopsByIDs`, `GetRoutesByIDs`, `GetTripsByIDs` - Batch by IDs

**GTFS-Flex:**
- Tables `booking_rules`, `locations`, `location_groups`, `location_group_stops`, `flex_stop_times` hold the feed's flex data; windowed stop_times records go to `flex_stop_times`, never `stop_times`
- `ondemand_services`, `ondemand_rules`, `ondemand_stop_services` are compiled at import by `gtfsdb.CompileOnDemand` (`gtfsdb/flex_compile.go`)
- `trips.min_arrival_time IS NULL` identifies a flex-only trip (no timed stop_times). Any trips query whose ordering or results depend on timed stop_times must add `AND min_arrival_time IS NOT NULL`; SQLite sorts NULLs first, so a flex-only trip would otherwise lead block-ordered and first-by-id results
- `BuildStopAgencies` unions `ondemand_stop_services` so rule-referenced stops no fixed route serves still resolve to an agency; a stop with stop_times keeps only its fixed routes' agencies
- `NewClient` bumps `PRAGMA user_version` to `flexImportVersion` and clears `import_metadata.file_source` once so pre-flex databases reimport; `file_hash` is the system ETag and is left alone

## In-Memory Data Structures

What the GTFS Manager (`internal/gtfs/gtfs_manager.go`) does and does not keep
in memory:

**Static Data** is not held in memory. It lives in SQLite and is read on demand:
`GetAgencies(ctx)`, `GetTrips(ctx, limit)` and `GetStops(ctx)` are thin wrappers
over the `ListAgencies`, `ListTripsWithLimit` and `ListStops` queries.

The manager keeps two kinds of static state in memory:

- `regionBounds` (`map[agencyID]*RegionBounds`, guarded by `staticMutex`),
  recomputed after each reload and read through `GetRegionBounds()`.
- The per-reload cache of its `DirectionCalculator` (`AdvancedDirectionCalculator`):
  stop directions and trip stop-distance checks (`directionCache`). See
  Direction Calculator below.

**Real-Time Data** (protected by `realTimeMutex`):

*Per-feed source of truth* (keyed by feed ID):
- `feedTrips` - `map[string][]gtfs.Trip` — trips per feed
- `feedVehicles` - `map[string][]gtfs.Vehicle` — vehicles per feed
- `feedAlerts` - `map[string][]gtfs.Alert` — alerts per feed
- `feedVehicleLastSeen` - `map[string]map[vehicleKey]time.Time` — per-feed, per-vehicle last-seen timestamps for stale vehicle expiry (15 min window)
- `feedVehicleAgency` - `map[string]map[vehicleKey]string`: the one agency each vehicle was attributed to at ingestion (its route's agency, else the feed's first `agency-ids` entry)
- `feedVehicleDataTime` - `map[string]time.Time`: when each feed's vehicle data was produced (header timestamp, else fetch time)
- `feedTripAgency` - `map[string]map[string]string`: the one agency each trip update was attributed to at ingestion, by trip ID (its route's agency, else its static trip's, else the feed's first `agency-ids` entry)
- `feedTripDataTime` - `map[string]time.Time`: when each feed's trip data was produced (header timestamp, else fetch time)
- `feedTripUpdateSeen` - `map[string]map[string]tripUpdateSeen`: per-feed, per-trip feed time at which each trip update's timestamp was first seen

*Derived merged view*, published by `rebuildMergedRealtimeLocked` after each feed
update as one immutable `mergedRealtime` snapshot held in `merged
atomic.Pointer[mergedRealtime]`. Read it with `manager.mergedRealtime()`, which
needs **no lock**. Never mutate what it returns:
- `trips` - Concatenation of all `feedTrips` values
- `vehicles` - Concatenation of all `feedVehicles` values
- `tripLookup` - Map of trip ID → index for O(1) lookup
- `vehicleLookupByTrip` - Map of trip ID → vehicle index
- `vehicleLookupByVehicle` - Map of vehicle ID → vehicle index
- `duplicatedVehicleByRoute` - Map of route ID → DUPLICATED-trip vehicles
- `vehiclePositionsByAgency` - Map of agency ID → `AgencyVehiclePositions` (fresh, one per vehicle ID, sorted, plus the feed data time) for the GTFS-RT export, read with `VehiclePositionsForAgency`
- `alerts` - `alertIndex` of alerts by trip, route, agency and stop
- `alertFeedsByAgency` - Map of agency ID → serialized GTFS-RT alerts feed and the build time its alerts last changed, for the GTFS-RT export, read with `AlertFeedForAgency`; `alertsSince` dates the header-only feed of an agency with no alerts
- `tripUpdatesByAgency` - Map of agency ID → `AgencyTripUpdates` (one per entity ID, sorted, plus the newest feed data time) for the GTFS-RT export, read with `TripUpdatesForAgency`; its bytes are encoded on the first request per snapshot
- `tripUpdateSeenAt` - Map of trip ID → first-seen time, read with `TripUpdateFirstSeen`

When a single feed refreshes, only its per-feed sub-map is overwritten; other feeds' data is untouched. A fresh snapshot is then built from all sub-maps and swapped in.

`realTimeMutex` still guards the per-feed maps above, and writers hold it across the rebuild. It no longer protects the merged view, so no read path acquires it.

**Direction Calculator** (shape-based direction inference):
- `DirectionCalculator` - Precomputed stop directions from shape geometry

**Flex Index** (`internal/gtfs/flex_index.go`), rebuilt in `ReloadStatic` and read via `manager.FlexIndex()`, which takes `staticMutex.RLock` only to fetch the pointer; the returned snapshot is immutable and read without locks, so fetch it once per request or batch:
- `Areas` - bare location id → parsed zone polygons and bbox (containment and distance always run on the full geometry)
- `StopServiceIDs` / `RouteServiceIDs` - bare stop/route id → combined on-demand service ids (the `onDemandServiceIds` pointers)
- `ServiceBounds`, `ServiceAreaIDs`, `ServiceStops`, `BareServiceIDs` - per combined service id, for `services-for-location` candidate filtering and matching

`ReloadStatic` reads the system ETag (`import_metadata.file_hash`) once and publishes it in the same `staticMutex` swap as the index; `GetSystemETag()` returns that in-memory value, never the database's. A response therefore never carries the new feed's ETag over the old index.

`sendResponse` fills `onDemandServiceIds` on every `models.Route` and `models.Stop` a response carries (`attachOnDemandPointersToResponse` in `internal/restapi/ondemand_pointers.go`), so handlers never set the pointer themselves.

## Data Access Patterns

### GTFS Manager vs Database Access

**In-Memory Data** — served from the `mergedRealtime` snapshot, which readers
load without taking a lock:
- `GetVehicleByID(vehicleID)` - Vehicle by ID
- `GetTripUpdateByID(tripID)` - Real-time trip update
- `GetVehicleForTrip(ctx, tripID)` - Vehicle for a trip; when no vehicle reports
  that trip it falls back to the trip's block, which does query the DB
- `VehiclesForAgencyID(ctx, agencyID)` - Resolves the agency's routes from the
  DB, then reads those routes' vehicles from the snapshot

**Manager methods that query the database** — these look like in-memory
lookups but each wraps a sqlc query:
- `FindAgency(ctx, id)` - `GetAgency`; returns `(nil, nil)` when the row is absent
- `RoutesForAgencyID(ctx, agencyID)` - `GetRoutesForAgency`
- Access via: `api.GtfsManager.FindAgency(ctx, id)`, etc.

**Database Queries** (via sqlc):
- `GetRoute(ctx, id)` - Single route by ID
- `GetAgency(ctx, id)` - Single agency by ID
- Access via: `api.GtfsManager.GtfsDB.Queries.GetRoute()`, etc.

### Working with sqlc Models

Database models use `sql.NullString` for optional fields. Use helpers in the
nulls package for working with nullable SQL types.

```go
shortName := nulls.StringOrEmpty(route.ShortName)
```

Common nullable fields: `ShortName`, `LongName`, `Desc`, `Url`, `Color`, `TextColor`

## Testing

Follow **Before Committing** in `CONTRIBUTING.md`: run checks relevant to the change, not unrelated unit tests before every commit.

When Go tests are needed, choose one of the two supported SQLite modes. Prefer **CGO (fast mode)** when a working C compiler (GCC/Clang) is available; this matches CI's main test job. If no C compiler is available or CGO cannot be configured, use **pure Go (compatible mode)** instead. Do not use untagged `go test`: the default SQLite driver requires FTS5 for database migrations.

| Task | CGO / fast mode (C compiler required) | Pure Go / compatible mode (no C compiler required) |
| --- | --- | --- |
| All tests | `make test` | `make test-pure` |
| All tests, direct command | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" ./...` | `CGO_ENABLED=0 go test -tags purego ./...` |
| One test or matching tests | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" ./path/to/package -run TestName` | `CGO_ENABLED=0 go test -tags purego ./path/to/package -run TestName` |
| Verbose tests | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" -v ./...` | `CGO_ENABLED=0 go test -tags purego -v ./...` |
| Coverage file | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" -coverprofile=coverage.out ./...` | `CGO_ENABLED=0 go test -tags purego -coverprofile=coverage.out ./...` |

- Add `-count=1` to direct commands when rerunning validation to bypass cached test results.
- `make coverage` generates and opens an HTML coverage report in CGO mode. For either mode's coverage file above, use `go tool cover -html=coverage.out` to view it.
- For agents: if a run fails because a C compiler is missing, retry with the pure-Go equivalent and report which mode actually ran. A pure-Go pass does not establish CGO-specific coverage.
- If setup fails with `no such module: fts5`, check the build tags before diagnosing missing GTFS fixtures. Retry with the appropriate tagged command above; do not dismiss assertion failures as environment problems.

Test files follow Go conventions with `_test.go` suffix and are co-located with the code they test.

### Test Data Files

Located in `testdata/`:
- `raba.zip` - RABA transit static GTFS data
- `raba.db` - Pre-built SQLite database
- `raba-vehicle-positions.pb` - RABA real-time vehicle positions
- `raba-trip-updates.pb` - RABA real-time trip updates
- `unitrans-*.pb` - Unitrans real-time data (for mismatched data testing)
- `alexandria-flex.zip`, `manistee-flex.zip`, `charlevoix-flex.zip` - Real GTFS-Flex feeds (single zone; zone-to-zone plus a timed route; location group)
- `flex-booking-vectors.json` - Booking-deadline vectors shared with the iOS and Android clients
- `openapi-ondemand.yml` - Locally maintained OpenAPI document for `/api/ondemand` (`openapi.yml` stays upstream-synced)
- `config_*.json` - Configuration test fixtures

### Testing Patterns

**Basic Test Setup:**
```go
func createTestApi(t *testing.T) *RestAPI {
    // Creates API with RABA test data from testdata/raba.zip
}

func serveApiAndRetrieveEndpoint(t *testing.T, api *RestAPI, endpoint string) map[string]interface{} {
    // Makes HTTP request and returns parsed JSON response
}
```

**Real-Time Test Setup:**
```go
func createTestApiWithRealTimeData(t *testing.T) (*RestAPI, func()) {
    mux := http.NewServeMux()
    mux.HandleFunc("/vehicle-positions", func(w http.ResponseWriter, r *http.Request) {
        data, _ := os.ReadFile(filepath.Join("../../testdata", "raba-vehicle-positions.pb"))
        w.Header().Set("Content-Type", "application/x-protobuf")
        w.Write(data)
    })
    server := httptest.NewServer(mux)
    // ... configure with server URLs
    return api, server.Close
}
```

### Test Data Matching Requirements

**Critical**: GTFS static data and GTFS-RT data must be from the same transit agency to achieve meaningful test coverage. Mismatched data results in:
- Real-time vehicles that don't match any agency routes
- Vehicle processing loops that never execute with actual data
- Poor test coverage of core functionality

## OneBusAway API Patterns

### Response Structure

All endpoints return standardized responses:

```go
// Single entry response
response := models.NewEntryResponse(entry, references)

// List response
response := models.NewListResponse(dataList, references)
```

### Building References

Use maps to deduplicate, then convert to slices:

```go
// Build reference maps to avoid duplicates
agencyRefs := make(map[string]models.AgencyReference)
routeRefs := make(map[string]models.Route)

// Convert to slices for final response
agencyRefList := make([]models.AgencyReference, 0, len(agencyRefs))
for _, ref := range agencyRefs {
    agencyRefList = append(agencyRefList, ref)
}
```

### GTFS-RT Status Mapping

Map GTFS-RT CurrentStatus enum to OneBusAway strings:
- `0` (INCOMING_AT) → `"INCOMING_AT"` / `"approaching"`
- `1` (STOPPED_AT) → `"STOPPED_AT"` / `"stopped"`
- `2` (IN_TRANSIT_TO) → `"IN_TRANSIT_TO"` / `"in_progress"`
- Default → `"SCHEDULED"` / `"scheduled"`

### API Route Registration

Check `internal/restapi/routes.go` first - many endpoints are already registered but may need implementation updates. Route patterns follow: `/api/where/{endpoint}/{id}` with API key validation.

## GTFS Time Handling

### Time Storage and Conversion

GTFS stop_times data follows this conversion chain:

1. **GTFS File Format**: Times are stored as "HH:MM:SS" strings (e.g., "08:30:00")
2. **GTFS Library**: Parsed into `time.Duration` values (nanoseconds internally)
3. **Database Storage**: Stored as `int64` nanoseconds since midnight in SQLite
4. **API Response**: Converted to Unix epoch timestamps in milliseconds

### Converting GTFS Times to API Timestamps

To convert database time values to API timestamps:

```go
// Database stores time.Duration as int64 nanoseconds since midnight
// Convert to Unix timestamp in milliseconds for a specific date
startOfDay := time.Unix(date/1000, 0).Truncate(24 * time.Hour)
arrivalDuration := time.Duration(row.ArrivalTime)
arrivalTimeMs := startOfDay.Add(arrivalDuration).UnixMilli()
```

**Key Points**:
- Database `arrival_time` and `departure_time` are nanoseconds since midnight
- API responses need Unix epoch timestamps in milliseconds
- Always use the target date to calculate the proper epoch time
- GTFS times can exceed 24 hours (e.g., "25:30:00" for 1:30 AM next day)

## New Endpoint Implementation Workflow

### 1. Research and Planning
- Read the endpoint's page on the [maglev.wiki](https://github.com/OneBusAway/maglev/wiki), including its Implementation Decisions
- Examine production API responses to understand exact JSON structure
- Check existing similar endpoints for patterns and data access methods

### 2. Database Queries
- Add new sqlc queries to `gtfsdb/query.sql` if needed
- Run `make models` to regenerate Go code after query changes
- Test queries directly in SQLite to verify data availability

### 3. Models and Data Structures
- Create model structs in `internal/models/` matching API response format
- Include constructor functions following existing patterns (e.g., `NewScheduleStopTime`)
- Ensure JSON tags match production API field names exactly

### 4. Handler Implementation
- Follow existing handler patterns in `internal/restapi/`
- Use `utils.ExtractIDFromParams()` and `utils.ExtractAgencyIDAndCodeID()` for ID parsing
- Build reference maps to deduplicate agencies, routes, etc.
- Convert reference maps to slices for final response
- Use `models.NewEntryResponse()` or `models.NewListResponse()` for response structure

### 5. Route Registration
- Add route to `internal/restapi/routes.go` with `rateLimitAndValidateAPIKey` wrapper
- Follow pattern: `/api/where/{endpoint}/{id}` for single resource endpoints

### 6. Testing Strategy
- Use `createTestApi(t)` for test setup with RABA test data
- Use `serveApiAndRetrieveEndpoint(t, api, endpoint)` for integration testing
- Test both success and error cases (invalid IDs, missing data)
- Ensure tests pass with existing test data rather than requiring specific agency data

### 7. Data Validation
- Check that test stops/routes have actual schedule data before testing
- Use SQLite queries to verify data availability: `SELECT COUNT(*) FROM stop_times WHERE stop_id = '...'`
- Handle cases where stops exist but have no schedule data (return empty arrays, not errors)

## Configuration

Maglev supports JSON configuration files with IDE validation via `config.schema.json`:

```json
{
  "$schema": "./config.schema.json",
  "port": 4000,
  "env": "development",
  "api-keys": ["test"],
  "rate-limit": 100,
  "gtfs-static-feeds": [
    {
      "id": "sound-transit",
      "url": "...",
      "default-agency-id": "40",
      "auth-header-name": "Authorization",
      "auth-header-value": "Bearer ..."
    }
  ],
  "gtfs-rt-feeds": [
    {
      "id": "my-feed",
      "agency-ids": ["40"],
      "vehicle-positions-url": "...",
      "trip-updates-url": "...",
      "service-alerts-url": "...",
      "headers": { "Authorization": "Bearer ..." },
      "refresh-interval": 30,
      "enabled": true
    }
  ]
}
```

### Static Feeds
- `gtfs-static-feeds` is a list of static feeds. The older `gtfs-static-feed` object still works and is read as a one-element list. Setting both keys, or an empty list, is an error.
- Each feed takes `id`, `url`, `default-agency-id`, `agency-id-mappings`, `auth-header-name`/`auth-header-value`, `headers` and `enable-gtfs-tidy`.
- `id` — defaults to `"feed-0"`, `"feed-1"`, …; must be unique
- `default-agency-id` — must be unique across feeds; it and `agency-id-mappings` targets must not contain `_`
- `url` is required on every feed. The Sound Transit default URL is filled in when neither key is set, or when the `gtfs-static-feed` object has no `url`; never for a list entry
- In code, `JSONConfig.normalizeStaticFeeds` moves the singular key into `GtfsStaticFeeds` (and fills in ids), so read `GtfsStaticFeeds` only; the `GtfsStaticFeed` pointer is set only by JSON decoding
- `GTFS_STATIC_AUTH_NAME`/`GTFS_STATIC_AUTH_VALUE` apply only when exactly one static feed is configured; with more feeds they are a startup error, so a secret is never dropped silently
- `gtfs-bundle-inputs-url` (manifest mode) points at an obacloud `bundle-inputs.json` (version 1, URL or local path) instead of listing feeds. It cannot be combined with either static feed key, and no default feed is added. `cmd/api` `resolveBundleInputs` fetches it at startup with `internal/bundleinputs` and fills `GtfsConfigData.StaticFeeds` with each feed's `id`, `url` and `defaultAgencyId`; a fetch or parse failure stops startup. The periodic static reload does not read the manifest again yet. Manifest feeds take no auth headers, so `GTFS_STATIC_AUTH_*` is a startup error in this mode
- For now the importer loads only the first feed. `default-agency-id` and `agency-id-mappings` are validated but not yet applied, and `headers` is accepted but not sent (use `auth-header-name`/`auth-header-value`); `ToGtfsConfigData` logs a warning when `agency-id-mappings` or `headers` is set

### GTFS-RT Feed Defaults
- `id` — auto-generated as `"feed-0"`, `"feed-1"`, … when omitted
- `refresh-interval` — defaults to `30` seconds
- `enabled` — defaults to `true`
- A feed is activated only if it has at least one URL (trip-updates, vehicle-positions, or service-alerts)

## REST API Documentation

**The [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) spec is the source of truth for endpoint behavior**: request parameters, defaults, response fields and status codes. Each endpoint page describes the Java OneBusAway server's behavior, which Maglev matches unless the page's Implementation Decisions section records a deliberate difference.

If an endpoint has no wiki page yet (for example `block` or the report-problem endpoints), follow the Java implementation, not openapi.yml, and flag it in the PR description.

The OpenAPI spec (`testdata/openapi.yml`, synced from [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml)) comes second. It generates the client SDKs and has known errors. For example, it gives trips-for-route's `includeStatus` and `includeSchedule` a default of `false`, where Java and the wiki use `true`.

When the wiki and openapi.yml disagree, follow the wiki and raise the discrepancy on OneBusAway/sdk-config. Don't change Maglev's behavior to match openapi.yml. An endpoint outside the SDK (such as `/api/where/metrics.json`) needs no openapi.yml entry, but the PR description must say why.

`/api/ondemand` is not in the upstream spec: it is governed by `testdata/openapi-ondemand.yml` and the wiki GTFS-Flex page until it is proposed upstream.

The legacy API documentation is at https://developer.onebusaway.org/api/where/methods.
