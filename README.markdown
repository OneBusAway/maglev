<img src="marketing/maglev-header.png" alt="OneBusAway Maglev" width="600">

# OBA Maglev

A complete rewrite of the OneBusAway (OBA) REST API server in Golang.

## Getting Started

### Option 1: Native Go Installation

1. Install Go 1.24.2 or later.
2. Copy `config.example.json` to `config.json` and fill in the required values.
3. Run `make run` to build and start the server.
4. Open your browser and navigate to `http://localhost:4000/healthz` to verify the server works.

### Option 2: Docker (Recommended)

Docker provides a consistent development environment across all platforms.

**Quick Start:**

```bash
# Create docker config from template
cp config.docker.example.json config.docker.json
# Edit config.docker.json with your settings

# Build and run with Docker Compose (recommended)
# Uses config.docker.json which stores data in /app/data/ for persistence
docker-compose up

# Or build and run manually
docker build -t maglev .
docker run -p 4000:4000 -v $(pwd)/config.docker.json:/app/config.json:ro -v maglev-data:/app/data maglev

```

**Verify it works:**

```bash
curl http://localhost:4000/healthz

```

**Development with live reload:**

```bash
docker-compose -f docker-compose.dev.yml up

```

See the [Docker](#docker) section below for more details.

## Configuration

Maglev supports two ways to configure the server: command-line flags or a JSON configuration file.

### Command-line Flags (Default)

Run the server with command-line flags:

```bash
./bin/maglev -port 8080 -env production -api-keys "key1,key2" -rate-limit 50

```

| Flag | Type | Default | Description |
| ---- | ---- | ------- | ----------- |
| `-f` | string | `""` | Path to JSON config file (mutually exclusive with other flags except `-dump-config`) |
| `-dump-config` | bool | `false` | Dump current configuration as JSON (with secrets redacted) and exit |
| `-role` | string | `"all"` | Server role (`all`, `ingester`, `server`; currently runs in monolithic mode) |
| `-port` | int | `4000` | API server port |
| `-host` | string | `""` | Address to bind the server to (all interfaces when empty) |
| `-env` | string | `"development"` | Environment (`development`, `test`, `production`) |
| `-api-keys` | string | `"test"` | Comma-separated API keys |
| `-exempt-api-keys` | string | `"org.onebusaway.iphone"` | Comma-separated API keys exempt from rate limiting |
| `-protected-api-keys` | string | `""` | Comma-separated protected API keys (defaults to `GTFS_PROTECTED_API_KEYS`, or `"protected-test-key"` in `development`/`test`; required in `production`) |
| `-rate-limit` | int | `100` | Requests per second across the entire service (global shared bucket; exempt keys bypass it) |
| `-max-in-flight` | int | `0` | Maximum API requests executing concurrently; `0` disables admission control |
| `-max-queued-requests` | int | `0` | Maximum API requests waiting for an in-flight slot before returning 503 (defaults to twice `-max-in-flight` when admission control is enabled) |
| `-queue-timeout` | string | `"50ms"` | Maximum wait for a queued API request before returning 503 with `Retry-After` |
| `-gtfs-url` | string | (Sound Transit) | URL or local path for a static GTFS zip file (`https://www.soundtransit.org/GTFS-rail/40_gtfs.zip`) |
| `-gtfs-static-auth-header-name` | string | `""` | Optional HTTP header name for static GTFS feed auth |
| `-gtfs-static-auth-header-value` | string | `""` | Optional HTTP header value for static GTFS feed auth |
| `-trip-updates-url` | string | (Sound Transit) | URL for a GTFS-RT trip updates feed |
| `-vehicle-positions-url` | string | (Sound Transit) | URL for a GTFS-RT vehicle positions feed |
| `-service-alerts-url` | string | `""` | URL for a GTFS-RT service alerts feed |
| `-realtime-auth-header-name` | string | `""` | Optional HTTP header name for GTFS-RT auth |
| `-realtime-auth-header-value` | string | `""` | Optional HTTP header value for GTFS-RT auth |
| `-data-path` | string | `"./gtfs.db"` | Path to the SQLite database containing GTFS data |
| `-tls-cert-path` | string | `""` | Path to TLS certificate file (enables HTTPS when set with `-tls-key-path`) |
| `-tls-key-path` | string | `""` | Path to TLS private key file (enables HTTPS when set with `-tls-cert-path`) |

### JSON Configuration File

Alternatively, use a JSON configuration file with the `-f` flag:

```bash
./bin/maglev -f config.json

```

An example configuration file is provided as `config.example.json`. You can copy and modify it:

```bash
cp config.example.json config.json
# Edit config.json with your settings
./bin/maglev -f config.json

```

Example `config.json`:

```json
{
  "port": 8080,
  "env": "production",
  "api-keys": ["key1", "key2", "key3"],
  "rate-limit": 50,
  "log-level": "info",
  "log-format": "json",
  "gtfs-static-feed": {
    "url": "https://example.com/gtfs.zip",
    "auth-header-name": "Authorization",
    "auth-header-value": "Bearer token456",
    "enable-gtfs-tidy": true
  },
  "gtfs-rt-feeds": [
    {
      "id": "agency-a",
      "agency-ids": ["40"],
      "trip-updates-url": "https://api.example.com/agency-a/trip-updates.pb",
      "vehicle-positions-url": "https://api.example.com/agency-a/vehicle-positions.pb",
      "service-alerts-url": "https://api.example.com/agency-a/service-alerts.pb",
      "headers": { "Authorization": "Bearer token123" },
      "refresh-interval": 30,
      "enabled": true
    },
    {
      "id": "agency-b",
      "agency-ids": ["1"],
      "trip-updates-url": "https://api.example.com/agency-b/trip-updates.pb",
      "vehicle-positions-url": "https://api.example.com/agency-b/vehicle-positions.pb",
      "refresh-interval": 60
    }
  ],
  "data-path": "/data/gtfs.db"
}
```

To load the static feeds that obacloud publishes, replace the static feed key with the manifest URL:

```json
{
  "env": "production",
  "gtfs-bundle-inputs-url": "https://example.com/bundles/bundle-inputs.json",
  "data-path": "/data/gtfs.db"
}
```

Maglev reads the manifest once, at startup, and retries a failed fetch with backoff before it gives up. Each static reload downloads the feed URLs the manifest listed at startup, so restart Maglev to pick up a changed manifest. A query string in the manifest URL, such as a signature, is redacted in logs and in `-dump-config` output.

**Note:** The `-f` flag is mutually exclusive with other configuration flags, except `-dump-config`. Combining `-f` with any other flag logs an error and exits with status 1.

**Dump Current Configuration:**

```bash
./bin/maglev -dump-config > my-config.json
# or with other flags
./bin/maglev -port 8080 -env production -dump-config > config.json
```

**JSON Schema & IDE Integration:**

A JSON schema file is provided at `config.schema.json` for IDE autocomplete and validation. To enable IDE validation, add `$schema` to your config file:

```json
{
  "$schema": "./config.schema.json",
  "port": 4000,
  "env": "development",
  ...
}

```

### Configuration Options

| Option             | Type    | Default         | Description                                 |
| ------------------ | ------- | --------------- | ------------------------------------------- |
| `role`               | string  | `"all"`         | Server role (`all`, `ingester`, `server`; currently runs in monolithic mode) |
| `port`               | integer | 4000            | API server port                             |
| `host`               | string  | `""`            | Address to bind the server to (all interfaces when empty) |
| `env`                | string  | "development"   | Environment (development, test, production) |
| `api-keys`           | array   | ["test"]        | API keys for authentication                 |
| `protected-api-keys` | array   | `["protected-test-key"]` (`development`/`test`); none (`production`) | Secret API keys for sensitive endpoints (required explicitly in `production` unless `GTFS_PROTECTED_API_KEYS` is set) |
| `exempt-api-keys`    | array   | `["org.onebusaway.iphone"]` | API keys exempt from rate limiting          |
| `log-level`          | string  | "info"          | Log level (debug, info, warn, error)        |
| `log-format`         | string  | "text"          | Log format (text, json)                     |
| `rate-limit`         | integer | 100             | Requests per second across the whole service (shared bucket; exempt keys bypass it) |
| `max-in-flight`      | integer | 0               | Maximum API requests executing concurrently. Requests beyond this wait in a bounded queue and then shed with HTTP 503 and `Retry-After`. `0` disables admission control. |
| `max-queued-requests`| integer | 2x `max-in-flight` | Maximum API requests waiting for an in-flight slot when admission control is enabled. Requests beyond this limit shed immediately with HTTP 503. Defaults to twice `max-in-flight` in a config file. |
| `queue-timeout`      | duration string | `50ms` | Maximum time a queued API request waits for an in-flight slot before returning HTTP 503 with `Retry-After`. |
| `gtfs-static-feeds`  | array   | (Sound Transit) | Static GTFS feeds, in load order (only the first is imported for now) |
| `gtfs-static-feed`   | object  | (Sound Transit) | Legacy single static feed; read as a one-element `gtfs-static-feeds`. Cannot be combined with it |
| `gtfs-static-refresh-interval` | duration string | `24h` | Time between remote static feed refreshes. Use a duration of at least one minute, such as `6h` in JSON or pass `-gtfs-static-refresh-interval 6h` on the command line. Local feeds load at startup. |
| `gtfs-bundle-inputs-url` | string | (none)      | URL or path of an obacloud `bundle-inputs.json` manifest that lists the static feeds, read at startup. Replaces both static feed keys (only the first manifest feed is imported for now) |
| `gtfs-rt-feeds`      | array   | (Sound Transit) | GTFS-RT feed configurations (see below)     |
| `data-path`          | string  | "./gtfs.db"     | Path to SQLite database (cannot contain `..`) |
| `tls-cert-path`      | string  | `""`            | Path to TLS certificate file (enables HTTPS when set together with `tls-key-path`) |
| `tls-key-path`       | string  | `""`            | Path to TLS private key file (enables HTTPS when set together with `tls-cert-path`) |

#### Static GTFS Feed Options

Each entry in `gtfs-static-feeds` (and `gtfs-static-feed`) supports:

| Field                | Type    | Default                          | Description |
| -------------------- | ------- | -------------------------------- | ----------- |
| `id`                 | string  | auto (`"feed-0"`, `"feed-1"`, …) | Unique name for this feed in logs and metrics |
| `url`                | string  | (required; Sound Transit on `gtfs-static-feed` if omitted) | `http`/`https` URL or local file path for a static GTFS zip file |
| `default-agency-id`  | string  | `""`                             | Agency ID for entities naming no agency; must be unique across feeds and omit `_` (validated; not applied until multi-feed import lands) |
| `agency-id-mappings` | object  | `{}`                             | Map of `old` to `new` agency IDs for `agency.txt` and `routes.txt`; targets must be non-empty and omit `_` (validated; not applied until multi-feed import lands) |
| `auth-header-name`   | string  | `""`                             | Optional HTTP header name for static GTFS feed auth (must be paired with `auth-header-value`) |
| `auth-header-value`  | string  | `""`                             | Optional HTTP header value for static GTFS feed auth (must be paired with `auth-header-name`) |
| `headers`            | object  | `{}`                             | Optional HTTP headers sent with the static GTFS feed download. A header here overrides the same name in `auth-header-name` |
| `enable-gtfs-tidy`   | boolean | `false`                          | Enable GTFS tidying with `gtfstidy` (requires `gtfstidy` to be installed) |

#### GTFS-RT Feed Options

Each entry in the `gtfs-rt-feeds` array supports:

| Field                   | Type    | Default                          | Description                                                                                                                                                                                                                                |
| ----------------------- | ------- | -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `id`                    | string  | auto (`"feed-0"`, `"feed-1"`, …) | Unique identifier for the feed, used in logs and internal data partitioning                                                                                                                                                                |
| `agency-ids`            | array   | `[]`                             | When set, only realtime trips and alerts belonging to the listed agency IDs are included. A vehicle's route is its `route_id` if the static GTFS knows it, else the route of its static trip. Vehicles whose route belongs to another agency are filtered out; vehicles with no trip, or whose route resolves to no agency, are kept under the first listed agency. Agencies are resolved via route→agency mapping from the static GTFS data. |
| `trip-updates-url`      | string  | `""`                             | URL for GTFS-RT trip updates protobuf                                                                                                                                                                                                      |
| `vehicle-positions-url` | string  | `""`                             | URL for GTFS-RT vehicle positions protobuf                                                                                                                                                                                                 |
| `service-alerts-url`    | string  | `""`                             | URL for GTFS-RT service alerts protobuf                                                                                                                                                                                                    |
| `realtime-auth-header-name`  | string  | `""`                             | Optional header name for GTFS-RT auth (legacy)                                                                                                                                                                                             |
| `realtime-auth-header-value` | string  | `""`                             | Optional header value for GTFS-RT auth (legacy)                                                                                                                                                                                            |
| `headers`                    | object  | `{}`                             | HTTP headers sent with every request to this feed                                                                                                                                                                                          |
| `refresh-interval`           | integer | `30`                             | Polling interval in seconds                                                                                                                                                                                                                |
| `enabled`                    | boolean | `true`                           | Set to `false` to disable polling without removing the entry                                                                                                                                                                               |

A feed must have at least one URL (`trip-updates-url`, `vehicle-positions-url`, or `service-alerts-url`) to be activated. Each feed runs its own independent polling goroutine. Data from all enabled feeds is merged into a single unified view for the API.

## Basic Commands

All basic commands are managed by our Makefile:

* `make run` - Build and run the app with a fake API key: `test`.
* `make build` - Build the app.
* `make clean` - Delete all build and coverage artifacts.
* `make coverage` - Test and generate HTML coverage artifacts.
* `make test` - Run tests.
* `make load-test` - Run smoketest and stresstest (k6).
* `make models` - Generate Go code from SQL queries using sqlc.
* `make watch` - Build and run the app with Air for live reloading.
* `make update-openapi` - Fetch the latest upstream OpenAPI spec and overwrite `testdata/openapi.yml`.
* `make check-openapi` - Check whether `testdata/openapi.yml` is in sync with upstream (exits 1 if out of date).

CI checks that `testdata/openapi.yml` is in sync with [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml) on every push and PR. If the upstream spec has changed, CI will fail with a message to run `make update-openapi` and commit the result. If you find issues in the upstream spec, open an issue at [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/issues).

### FTS5 (SQLite) builds and tests

The server uses `github.com/mattn/go-sqlite3` and SQLite FTS5 for route search. Build and test with the FTS5 tag enabled:

```bash
CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" ./...
# or
CGO_ENABLED=1 go build -tags "sqlite_fts5 sqlite_math_functions" ./...

```

Ensure you have a working C toolchain when CGO is enabled.

## SQLite Drivers (Fast Mode vs. Compatible Mode)

Maglev uses SQLite and supports two different drivers via Go build tags to balance production performance with developer experience:

1. **Fast Mode (Default)**: Uses `github.com/mattn/go-sqlite3` (CGo). This is the default for production because of its high performance and support for advanced SQLite features like FTS5 (Full-Text Search). It requires a C compiler (GCC/Clang) installed on your system.
   - Run tests: `make test`
   - Build: `make build`

2. **Compatible Mode**: Uses `modernc.org/sqlite` (Pure Go). This mode is intended for local development and CI on platforms where CGo is difficult to configure (like Windows). It does not require a C compiler.
   - Run tests: `make test-pure`
   - Build: `make build-pure`

## Stop direction calculation and upgrades

Maglev uses supplied `shape_dist_traveled` values for stop directions only when
both the shape-point sequence and the trip's stop-time sequence are usable.
Supplied stop-time distances must be finite, non-negative, and strictly increasing
in `stop_sequence` order, with at least two values. A valid first-stop zero is
preserved. Missing values use geographic matching for that occurrence; constant,
repeated, decreasing, or otherwise unusable stop distances make the entire trip
use the existing geographic fallback.

This validation checks ordering, not agreement with geometry. Increasing distances
on an incorrect scale can still pass. Maglev's fallback selects the nearest shape
point and an adjacent segment; it does not implement Java's projection of stops
onto shapes to calculate distances from geometry.

Directions stored in `stops.direction` survive an upgrade when the feed is
unchanged. Recalculating them requires a fresh GTFS import into an empty database;
back up the existing database first. Restarting or clearing the in-memory cache
alone does not update stored directions.

## Directory Structure

* `bin`: Compiled application binaries.
* `cmd/api`: Application-specific code (server, HTTP handling, auth).
* `internal`: Ancillary packages (database, validation, etc.). Code here is reusable and imported by `cmd/api`.
* `migrations`: SQL migration files.
* `remote`: Production server configuration and setup scripts.
* `go.mod`: Project dependencies and module path.
* `Makefile`: Automation for building, testing, and migrations.

## Debugging

```bash
# Install Delve
go install github.com/go-delve/delve/cmd/dlv@latest

# Build the app
make build

# Start the debugger
dlv --listen=:2345 --headless=true --api-version=2 --accept-multiclient exec ./bin/maglev
```

This allows debugging in the GoLand IDE.

### Profiling (pprof)

Maglev includes built-in Go `pprof` endpoints for debugging memory leaks and CPU bottlenecks. For security reasons, these are completely disabled by default and are never exposed on the public API port.

To enable the profiling server, set the following environment variable:

```bash
MAGLEV_ENABLE_PPROF=1
```

When enabled, the debug server will start strictly on the local loopback interface at `127.0.0.1:6060`.

**Accessing in Production:**  
To securely access the profiles on a remote production server, do not open the port to the internet. Instead, use an SSH tunnel:

```bash
ssh -L 6060:localhost:6060 your-user@production-server
```

You can then view the profiles locally in your browser at `http://localhost:6060/debug/pprof/`.

## SQL

We use sqlc with SQLite to generate a data access layer. Use `make models` to regenerate files.

### Important files

* `gtfsdb/db.go`: Autogenerated by sqlc.
* `gtfsdb/models.go`: Autogenerated by sqlc.
* `gtfsdb/query.sql`: All SQL queries.
* `gtfsdb/query.sql.go`: SQL turned into Go code.
* `gtfsdb/schema.sql`: Database schema.
* `gtfsdb/sqlc.yml`: sqlc configuration.

## Docker

Docker support provides a consistent environment and simplified deployment.

### Prerequisites

* Docker 20.10 or later.
* Docker Compose v2.0 or later.

### Building the Image

```bash
# Build the production image
docker build -t maglev .
# Or use make
make docker-build

```

### Running with Docker

**Note:** Ensure you have created `config.docker.json` from the template.

**Using Docker directly:**

```bash
# Run the container (mount your config file)
docker run -p 4000:4000 -v $(pwd)/config.docker.json:/app/config.json:ro maglev

# Or use make
make docker-run

```

**Using Docker Compose (recommended for production):**

```bash
# Start the service
docker-compose up -d

# View logs
docker-compose logs -f

# Stop the service
docker-compose down

```

### Development with Docker

For development with live reload:

```bash
# Start development environment with Air live reload
docker-compose -f docker-compose.dev.yml up

# Or use make
make docker-compose-dev

```

### Docker Make Targets

| Command                    | Description                   |
| -------------------------- | ----------------------------- |
| `make docker-build`        | Build the Docker image        |
| `make docker-run`          | Build and run the container   |
| `make docker-stop`         | Stop and remove the container |
| `make docker-compose-up`   | Start with Docker Compose     |
| `make docker-compose-down` | Stop Docker Compose services  |
| `make docker-compose-dev`  | Start development environment |
| `make docker-clean`        | Remove all Docker artifacts   |

### Data Persistence

The SQLite database is persisted using Docker volumes:

* **Production**: `maglev-data` volume mounted at `/app/data`.
* **Development**: `maglev-dev-data` volume.

The GTFS database is stored in `/app/data/gtfs.db` within the container. The image sets `TMPDIR=/app/data` so temporary files (used by Go, such as `gtfs-tidy` and in-memory feed downloads, as well as SQLite temporary spill files during large static GTFS imports) stay on the writable volume. When deploying containers with a read-only root filesystem (such as `--read-only` in Docker or `readOnlyRootFilesystem: true` in Kubernetes), or if you mount the database volume elsewhere, ensure `TMPDIR` (or `SQLITE_TMPDIR` for SQLite alone) points to an existing writable directory.

#### Copy database to host for inspection

```bash
# Note: 'maglev' is the default container name when using docker-compose
docker cp maglev:/app/data/gtfs.db ./gtfs-backup.db

```

Once copied, you can inspect it with any SQLite client:

```bash
sqlite3 gtfs-backup.db "SELECT name FROM sqlite_master WHERE type='table';"

```

#### Check database file exists and size

```bash
docker-compose exec maglev ls -lh /app/data/

```

#### Interactive SQLite session inside container

```bash
docker-compose exec maglev sqlite3 /app/data/gtfs.db

```

**SQLite CLI commands:**

```text
.tables
.schema stops
.quit

```

**SQL queries:**

```sql
-- Count records in a table
SELECT COUNT(*) FROM stops;

-- View sample data
SELECT * FROM stops LIMIT 5;

```

#### Additional troubleshooting commands

Verify database integrity:

```bash
docker-compose exec maglev sqlite3 /app/data/gtfs.db "PRAGMA integrity_check;"

```

Check database size:

```bash
docker-compose exec maglev du -h /app/data/gtfs.db

```

View recent database modifications:

```bash
docker-compose exec maglev stat /app/data/gtfs.db

```

### Health Checks

The container includes a health check that verifies the API is responding:

```bash
# Check container health status
docker inspect --format='{{.State.Health.Status}}' maglev

```

`/healthz` needs no API key, so the health check keeps working whatever you set
`api-keys` to. It reports `starting` until the initial GTFS import has finished
and the first real-time fetch has been attempted, then `ok`.

### Environment Variables

| Variable                   | Description                                                          | Default |
| -------------------------- | -------------------------------------------------------------------- | ------- |
| `TZ`                       | Timezone for the container                                           | `UTC`   |
| `GTFS_API_KEYS`            | Comma-separated API keys; replaces `api-keys` from the config file. On a flag-based start, replaces the default `-api-keys` value unless `-api-keys` was set explicitly | — |
| `GTFS_PROTECTED_API_KEYS`  | Comma-separated keys for protected endpoints; replaces `protected-api-keys` from the config file. In a flag-based start the `-protected-api-keys` flag takes precedence | — |
| `GTFS_STATIC_AUTH_NAME`    | Auth header name for the static GTFS feed (also applies on a flag-based start; with `-f`, only when exactly one static feed is configured) | — |
| `GTFS_STATIC_AUTH_VALUE`   | Auth header value for the static GTFS feed (also applies on a flag-based start; with `-f`, only when exactly one static feed is configured) | — |
| `GTFS_REALTIME_AUTH_NAME`  | Auth header name for the first GTFS-RT feed only (also applies on a flag-based start) | — |
| `GTFS_REALTIME_AUTH_VALUE` | Auth header value for the first GTFS-RT feed only (also applies on a flag-based start) | — |
| `TMPDIR`                   | Temporary directory used by Go and SQLite during static GTFS imports | `/app/data` in the Docker image |
| `MAGLEV_LOG_LEVEL`         | Log level; overrides the config file                                 | —       |
| `MAGLEV_LOG_FORMAT`        | Log format; overrides the config file                                | —       |
| `MAGLEV_ENABLE_PPROF`      | `1` starts the pprof server on `127.0.0.1:6060` (see Profiling)      | off     |
| `MAGLEV_PROFILE_MUTEX`     | `1` enables mutex and block profiling (slows the server)             | off     |

`TZ` and `TMPDIR` apply in both modes. Maglev applies `GTFS_API_KEYS`, `GTFS_PROTECTED_API_KEYS`, the four feed-auth variables, and the two profiling variables for both `-f` and flag-based starts. `MAGLEV_LOG_LEVEL` and `MAGLEV_LOG_FORMAT` are read only with a config file (`-f`). On a flag-based start, an explicit `-api-keys` or feed-auth header flag beats the matching environment variable; on `-f`, those env vars replace the matching file values when set.

### Troubleshooting

**Container fails to start:**

```bash
# Check logs
docker-compose logs maglev

# Verify config file exists
ls -la config.docker.json

```

**Health check failing:**

```bash
# Test the endpoint manually
curl http://localhost:4000/healthz

```

**Permission issues:**

* The container runs as a non-root user (maglev:1000).
* Ensure mounted volumes are accessible.

## Deploying Behind a CDN

A CDN or caching proxy in front of Maglev may serve a cached response without contacting Maglev. On a cache hit, neither API-key validation nor rate limiting runs for that request.

**Configure your CDN to include the `key` query parameter in its cache key for every `/api/` path.** Otherwise, a response cached for a valid key could be returned to a request with an invalid key. This matters especially for protected endpoints such as `problem-reports-for-*`, where a cached response could otherwise expose reports to a non-protected key.

Including `key` in the cache key creates separate cache entries for different API keys, which can reduce your cache hit rate. Consider this tradeoff when configuring your CDN.

Routes wrapped in `CacheControlMiddleware` with a positive duration send `Cache-Control: public, max-age=N` on successful responses and `304 Not Modified`. Routes that use `CacheDurationNone` send `no-cache, no-store, must-revalidate` instead. See `internal/restapi/routes.go` for the current routes and durations.

`config.json` and `metrics.json` do not send a `Cache-Control` header, so the CDN may apply its configured default TTL to them. Error responses from routes wrapped in `CacheControlMiddleware`, including the 401 for an invalid key and the 429 from the rate limiter, send `Cache-Control: no-cache, no-store, must-revalidate`; errors from earlier middleware may not include this header.

The `report-problem-with-*` endpoints are GETs that write. They send `Cache-Control: no-cache, no-store, must-revalidate`, but a CDN that ignores origin cache headers on GET could swallow repeated reports. Do not override origin cache headers on `/api/where/report-problem-*`.
