# CLAUDE.md

Maglev is a Go server for the OneBusAway REST API. It loads static GTFS into
SQLite, polls GTFS-RT feeds into memory, and serves OneBusAway-compatible JSON
and GTFS-RT protobuf.

<!-- Maintainers: keep this file short. It loads into every session, so add only
what Claude can't learn by reading the code, and put area-specific guidance in
.claude/rules/ (loaded only for matching paths) or a skill. HTML comments like
this one are stripped before Claude sees the file. -->

## Before you change anything

- Read `CONTRIBUTING.md` before your first code change or commit in a session.
  It sets the rules for issues, PR size, commits, pre-commit checks, readability,
  testing, code reuse and conventions, and reviewers enforce all of them.
- Endpoint behavior comes from the [maglev.wiki](https://github.com/OneBusAway/maglev/wiki),
  not `testdata/openapi.yml`. Work only on endpoints listed on
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope),
  even if Maglev still serves others (such as `block`, #1176). See
  "API Behavior and Scope" in `CONTRIBUTING.md`.
- For setup, Docker, debugging, profiling and every config option, see
  `README.markdown`. For load testing, see `loadtest/README.md`.

## Commands

Every `go` command needs build tags, because the SQLite driver needs FTS5 to
migrate. Untagged `go test` fails with `no such module: fts5`; that is a tag
problem, not missing fixtures.

| | CGO (fast; matches CI; needs a C compiler) | Pure Go (no C compiler) |
| --- | --- | --- |
| Tags | `-tags "sqlite_fts5 sqlite_math_functions"` with `CGO_ENABLED=1` | `-tags purego` with `CGO_ENABLED=0` |
| All tests | `make test` | `make test-pure` |
| One test | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" ./internal/restapi -run TestName` | `CGO_ENABLED=0 go test -tags purego ./internal/restapi -run TestName` |
| Build | `make build` (to `bin/maglev`) | `make build-pure` |

- Prefer CGO. If it fails for lack of a C compiler, rerun in pure Go and say
  which mode ran: a pure-Go pass doesn't cover CGO-only behavior.
- Add `-count=1` when rerunning to skip cached results.
- `go vet` must pass under both tag sets: `go vet -tags "sqlite_fts5 sqlite_math_functions" ./...`
  and `go vet -tags purego ./...`. Format with `gofmt -w` on changed files.
- `make models` regenerates sqlc code after editing `gtfsdb/query.sql` or
  `gtfsdb/schema.sql`.
- `make check-openapi` checks `testdata/openapi.yml` against upstream
  (OneBusAway/sdk-config), as CI does on every push. If it fails, run
  `make update-openapi` and commit the result. Never edit that file by hand.
- `make run` serves on port 4000 using `config.json` (copy
  `config.example.json`). Health check: `http://localhost:4000/healthz`.

## How the code fits together

- `cmd/api` wires config, the GTFS manager and the HTTP stack. Routes are
  registered in `internal/restapi/routes.go`, and each handler is a method on
  `*RestAPI`, which embeds `*app.Application`.
- Static GTFS lives only in SQLite (`gtfsdb/`) and is read on demand through
  sqlc queries at `api.GtfsManager.GtfsDB.Queries`. It is not cached in memory.
- Real-time data lives in memory in `internal/gtfs`, as an immutable snapshot
  rebuilt after each feed update. Readers take no lock.
- Some `GtfsManager` methods look like in-memory lookups but query the database:
  `FindAgency` (returns `(nil, nil)` when the agency doesn't exist),
  `RoutesForAgencyID`, `VehiclesForAgencyID`, and `GetVehicleForTrip` when it
  falls back to the trip's block.

## Facts that aren't obvious from the code

- **IDs**: API IDs combine agency and entity as `{agencyID}_{codeID}`, but the
  database stores bare GTFS IDs. In handlers, read path IDs with
  `api.extractAndValidateAgencyCodeID` (`internal/restapi/id_helpers.go`).
  Elsewhere use `utils.ExtractAgencyIDAndCodeID` and `utils.FormCombinedID`.
- **Times**: `stop_times` arrival and departure times are `int64` nanoseconds
  (a `time.Duration`) from the start of the service day, and can exceed 24h
  (`25:30:00`). The API returns epoch milliseconds. Add the offset to
  `servicedate.OffsetBase` (noon minus 12h in the agency's time zone), not to
  midnight: the two differ on DST days. See `internal/servicedate`.
- **Nullable columns**: read `sql.Null*` fields through `internal/nulls`
  (`StringOrEmpty`, `StringOrDefault`, ...), never through `.String` directly.
- **Static feeds**: the config accepts a list of static feeds, but only the
  first one is imported for now.
- **Test fixtures**: `testdata/raba.zip` (static) and `testdata/raba-*.pb`
  (real-time) come from the same agency, RABA. Real-time tests need matching
  static and real-time data, or the vehicle-processing code never runs.

## Where to look

- `.claude/rules/` loads area-specific guidance when you touch `gtfsdb/`,
  `internal/gtfs/`, `internal/restapi/`, config code or tests.
- To add an endpoint, use the `maglev-new-endpoint` skill. To review an API
  change, use `oba-api-review`.
