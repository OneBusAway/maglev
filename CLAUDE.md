# CLAUDE.md

Maglev is a Go server for the OneBusAway REST API. It loads static GTFS data
into SQLite, polls GTFS-RT feeds and keeps their data in memory, and serves
OneBusAway-compatible JSON and GTFS-RT protobuf.

<!-- Maintainers: keep this file short. Claude loads it in every session. Add
only information that Claude cannot get by reading the code. Put guidance for
one part of the code in .claude/rules/, which loads only for matching paths, or
in a skill. Claude does not see HTML comments like this one. -->

## Before you change anything

- Read `CONTRIBUTING.md` before your first code change or commit in a session.
  It contains the rules for issues, PR size, commits, pre-commit checks and
  review. Reviewers check all of them.
- The [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) defines endpoint
  behavior, not `testdata/openapi.yml`. Work only on the endpoints listed on
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope),
  even if Maglev still serves others, such as `block` (#1176). See "API
  Behavior and Scope" in `CONTRIBUTING.md`.
- `README.markdown` covers setup, Docker, debugging, profiling and all config
  options. `loadtest/README.md` covers load testing.

## Commands

Every `go` command needs build tags, because the SQLite driver needs FTS5 to
run migrations. Without tags, `go test` fails with `no such module: fts5`. The
cause is the missing tags, not missing fixtures.

| | CGO (faster; same as CI; needs a C compiler) | Pure Go (no C compiler) |
| --- | --- | --- |
| Tags | `-tags "sqlite_fts5 sqlite_math_functions"` with `CGO_ENABLED=1` | `-tags purego` with `CGO_ENABLED=0` |
| All tests | `make test` | `make test-pure` |
| One test | `CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions" ./internal/restapi -run TestName` | `CGO_ENABLED=0 go test -tags purego ./internal/restapi -run TestName` |
| Build | `make build` (writes `bin/maglev`) | `make build-pure` |

- Use CGO when you can. If it fails because there is no C compiler, run the
  tests in pure Go and report which mode ran. A pure-Go pass does not test
  CGO-only behavior.
- Add `-count=1` to rerun tests without cached results.
- `go vet` must pass with both sets of tags:
  `go vet -tags "sqlite_fts5 sqlite_math_functions" ./...` and
  `go vet -tags purego ./...`. Run `gofmt -w` on changed files.
- Run `make models` to regenerate the sqlc code after you edit
  `gtfsdb/query.sql` or `gtfsdb/schema.sql`.
- `make check-openapi` compares `testdata/openapi.yml` with the upstream copy
  in OneBusAway/sdk-config. CI runs the same check on every push. If it fails,
  run `make update-openapi` and commit the result. Never edit that file by hand.
- `make run` starts the server on port 4000 with `config.json` (copy it from
  `config.example.json`). The health check is `http://localhost:4000/healthz`.

## Code structure

- `cmd/api` creates the config, the GTFS manager and the HTTP server, and
  connects them. Routes are registered in `internal/restapi/routes.go`. Each
  handler is a method on `*RestAPI`, which embeds `*app.Application`.
- Static GTFS data is stored only in SQLite (`gtfsdb/`). Code reads it when
  needed through the sqlc queries at `api.GtfsManager.GtfsDB.Queries`. It is
  not cached in memory.
- Real-time data is kept in memory in `internal/gtfs`, as a read-only snapshot
  that is rebuilt after each feed update. Code that reads it does not take a
  lock.
- Some `GtfsManager` methods look like in-memory lookups but query the
  database: `FindAgency`, `RoutesForAgencyID` and `VehiclesForAgencyID`.
  `GetVehicleForTrip` also queries the database when no vehicle reports the
  trip and it looks up the trip's block instead. `FindAgency` returns
  `(nil, nil)` when the agency does not exist.

## Conventions

- **IDs**: API IDs join the agency ID and the entity ID as
  `{agencyID}_{codeID}`. The database stores GTFS IDs without the agency
  prefix. In handlers, read IDs from the path with
  `api.extractAndValidateAgencyCodeID` (`internal/restapi/id_helpers.go`).
  In other code, use `utils.ExtractAgencyIDAndCodeID` and
  `utils.FormCombinedID`.
- **Times**: in `stop_times`, arrival and departure times are `int64`
  nanoseconds (a `time.Duration`) from the start of the service day. They can
  be more than 24 hours, for example `25:30:00`. The API returns epoch
  milliseconds. Add the stored time to `servicedate.OffsetBase`, which is noon
  minus 12 hours in the agency's time zone. Do not add it to midnight: on
  days when daylight saving time starts or ends, the two give different
  results. See `internal/servicedate`.
- **Nullable columns**: read `sql.Null*` fields with the functions in
  `internal/nulls` (`StringOrEmpty`, `StringOrDefault`, and others). Do not
  read `.String` directly.
- **Static feeds**: the config accepts a list of static feeds, but Maglev
  imports only the first one for now.
- **Test fixtures**: `testdata/raba.zip` (static) and `testdata/raba-*.pb`
  (real-time) both come from one agency, RABA. Real-time tests need static
  and real-time data from the same agency. Otherwise the code that processes
  vehicles never runs.

## Other guidance

- The rules for writing code are in `.claude/rules/`. Each file loads when
  you read or edit a matching file: any Go file, `internal/`, `gtfsdb/`,
  `internal/gtfs/`, `internal/restapi/`, the config code, or tests.
- To add an endpoint, use the `maglev-new-endpoint` skill. To review an API
  change, use the `oba-api-review` skill.
