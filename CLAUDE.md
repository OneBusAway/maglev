# CLAUDE.md

Maglev is a Go server for the OneBusAway REST API. It loads static GTFS data
into SQLite, polls GTFS-RT feeds and keeps their data in memory, and serves
OneBusAway-compatible JSON and GTFS-RT protobuf.

<!-- Maintainers: keep this file short. Claude loads it in every session. Add
only information that Claude cannot get by reading the code. Add a rule as one
bullet under Rules. If the rules for one part of the code grow large, move
them to .claude/rules/, which loads only for matching paths. Claude does not
see HTML comments like this one. -->

## Before you change anything

- Read `CONTRIBUTING.md` before your first code change or commit in a session.
  It contains the rules for issues, PR size, commits, pre-commit checks and
  review. Reviewers check all of them.
- The [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) defines endpoint
  behavior, not `testdata/openapi.yml`. Work only on the endpoints listed on
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope),
  even if Maglev still serves others, such as `block`. See "API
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
- `go vet` must pass with both sets of tags:
  `CGO_ENABLED=1 go vet -tags "sqlite_fts5 sqlite_math_functions" ./...` and
  `CGO_ENABLED=0 go vet -tags purego ./...`.
- `make check-openapi` compares `testdata/openapi.yml` with the upstream copy
  in OneBusAway/sdk-config. CI runs the same check on pull requests. If it
  fails, run `make update-openapi` and commit the result. Never edit that file
  by hand.
- `make run` starts the server on port 4000 with `config.json` (copy it from
  `config.example.json`). The health check is `http://localhost:4000/healthz`.

## Code structure

- `cmd/api` creates the config, the GTFS manager and the HTTP server, and
  connects them. Routes are registered in `internal/restapi/routes.go`. Each
  handler is a method on `*RestAPI`, which embeds `*app.Application`.
- Static GTFS data is stored in SQLite (`gtfsdb/`) and read through sqlc
  queries.
- Real-time data is kept in memory in `internal/gtfs`, as a snapshot that is
  rebuilt after each feed update.

## Rules

- **IDs**: API IDs join the agency ID and the entity ID as
  `{agencyID}_{codeID}`. The database stores GTFS IDs without the agency
  prefix.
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
- **Code reuse**: before you write a parser, a validator, a reference
  builder, or a status or distance calculation, search for an existing
  helper. Reviewers comment on this more often than on anything else. Put
  parsing functions in `internal/utils/api.go`, validation functions in
  `internal/utils/validation.go`, and code that other packages or handlers
  can use in a shared file for its category, not in a handler file.
- **Bug fixes**: a bug fix needs a test that fails without the fix and passes
  with it.
- **sqlc**: do not edit `gtfsdb/db.go`, `models.go` or `query.sql.go` by hand.
  sqlc generates them from `gtfsdb/query.sql`, so change queries there and
  run `make models`. Hand-written SQL is fine in any file that is not
  generated.
- **Schema changes**: when you change `gtfsdb/schema.sql`, increase
  `schemaVersion` in `gtfsdb/helpers.go`, and add the hash of the new
  `schema.sql` for the new version to `knownHashes` in
  `gtfsdb/helpers_test.go`. Do not change the entries for earlier versions.
- **Locks**: in `internal/gtfs`, lock `staticMutex` before `realTimeMutex`,
  never the other way round.
- **Real-time snapshot**: readers get real-time data from a snapshot, without
  a lock. Never change the snapshot or any value it points to. Build a new
  value instead.
- **Database errors in handlers**: send them to `api.dbErrorResponse`, which
  returns 404 for `sql.ErrNoRows` and 500 for every other error. Do not turn
  every error into a 404: that hides database failures. Check
  `errors.Is(err, sql.ErrNoRows)` yourself only when "not found" should
  produce something other than a 404, such as an empty list.
- **Handler tests**: in `internal/restapi`, test handlers with
  `createTestApi(t)`, and call them with `callAPIHandler` or
  `serveApiAndRetrieveEndpoint` from `internal/restapi/http_test.go`. Do not
  start your own HTTP server to call a handler.
- **Test data**: static and real-time test data must come from the same
  agency. Otherwise the code that matches vehicles to trips never runs.

## Skills

- To review an API change, use the `oba-api-review` skill.
