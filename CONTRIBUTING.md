# Contributing to Maglev

This guide is for everyone who changes Maglev, people and coding agents alike.
Follow it while you write the code, not just as a final check: reviewers enforce
all of it. For setup and commands, see `README.markdown`.

## Before You Start

Every PR must link an issue that a maintainer has triaged: labeled it,
commented to confirm the problem, or assigned it to you. If there is no such
issue, open one and wait for a maintainer to confirm the problem and the
approach before writing code. A PR without one is converted back to Draft. The
only exceptions are small fixes such as typos or broken links.

## Pull Requests

### Template

A bot checks each PR description against `.github/pull_request_template.md`
and comments with anything missing. The "PR template" check stays red until
it's fixed, and a passing PR gets the `follows-template` label. For the typo
and broken-link exception, a maintainer adds the `skip-template-check` label.

### Size and Scope

- Keep PRs as short as possible, ideally under 200 changed lines.
- Split a large or multi-issue PR into one PR per issue. Reviewers will ask
  for this anyway, so it's cheaper to split up front. Tightly coupled fixes
  that can't be reviewed separately are the exception.
- Related fixes and cleanup are fine to include, in their own commits.

### Commits

Each commit is one logical change, with a message that explains what changed
and why.

- Subject: at most 50 characters, capitalized, imperative mood, no trailing
  period.
- A blank line, then a body wrapped at 72 characters that explains what and
  why.
- Each message must stand on its own. Don't write "apply review comments" or
  "address PR feedback": the context should survive if the PR were deleted.
- Don't attribute commits to a coding agent (no `Co-Authored-By` lines for
  Claude or similar tools). The human contributor is the author and is
  responsible for the code.

### Before Committing

Run the checks that match your change, and fix what fails:

| If you changed | Run |
| --- | --- |
| Behavior, dependencies, SQL, tests or fixtures | `make test` (CGO) or `make test-pure` (no C compiler) |
| Go code | `go vet` under both `-tags "sqlite_fts5 sqlite_math_functions"` and `-tags purego` against `./...`, and `gofmt` on changed files |
| `gtfsdb/query.sql` or `gtfsdb/schema.sql` | `make models`, then the tests |
| Only docs, comments, GitHub metadata or CI | No unit tests, but still the relevant checks, such as workflow validation. A build or test workflow change may need its execution path checked |

Judge by impact, not file extension: skipping unrelated tests doesn't waive the
build, lint or generation checks your change affects. Review your diff, and
report which checks you ran, skipped (and why) or couldn't run.

### Review Feedback

- Address requested changes in new commits. Don't rebase or force-push once
  review has started: the whole PR then has to be reviewed again.
- Finish PRs that are in review before starting new ones.

## API Behavior and Scope

- **Scope.** Only endpoints on the
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope)
  page are in scope. Don't implement or fix any other endpoint, even one
  Maglev still serves (such as `block`, tracked for removal in #1176).
- **Spec.** The endpoint's [maglev.wiki](https://github.com/OneBusAway/maglev/wiki)
  page is the source of truth for parameters, defaults, response fields and
  status codes. It describes the Java OneBusAway server's behavior, which
  Maglev matches unless the page's Implementation Decisions section records a
  deliberate difference. If an in-scope endpoint has no page yet, follow the
  Java implementation and say so in the PR description.
- **OpenAPI.** `testdata/openapi.yml` is synced from
  [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml),
  and CI fails when it drifts (`make update-openapi` fixes that). It generates
  the client SDKs and has known errors: for example, it gives trips-for-route's
  `includeStatus` and `includeSchedule` a default of `false`, where Java and
  the wiki use `true`. When it disagrees with the wiki, follow the wiki and
  raise the discrepancy on sdk-config. An endpoint outside the SDK (such as
  `/api/where/metrics.json`) needs no openapi.yml entry, but the PR description
  must say why.
- **Discrepancies.** If your handler behaves differently from other handlers
  (an unusual response envelope, a different take on a common parameter), flag
  it in the PR description. These are often spec ambiguities. Resolving them
  and updating the wiki is the reviewer's job; don't block your PR on it.
- **Java comparison.** If your PR changes the response of an endpoint that the
  Java server also serves, put the Java production response for the same
  request in the PR description, next to Maglev's response before and after
  your change. If Maglev diverges on purpose because Java is wrong, say why.
  The legacy API docs are at https://developer.onebusaway.org/api/where/methods.

## Writing Code

### Readability

Treat readable, easy-to-review code as seriously as correctness.

- **Extract sub-tasks into well-named functions**, so a handler reads as a
  sequence of steps. Keep each function at one level of abstraction:
  orchestration in one place, low-level detail in its own functions.
- **Name for the reader.** Short names (`d`, `tmp`, `val2`) are fine only for
  narrow scopes such as loop indices, receivers, `err` and `ctx`.
- **Comment the why, not the what.** Add a comment for a non-obvious
  constraint, workaround or invariant. Every exported function, type and
  package still needs a doc comment that starts with its name.
- **Prefer guard clauses and early returns** over nested `if`/`else`.
- **Break long boolean expressions** across lines, or name them
  (`isEligibleForRealtime := ...`).
- **Declare variables close to where they're used.**
- **Name magic numbers and strings** as constants.
- **Avoid runs of same-typed positional arguments**, booleans above all
  (`buildStopResponse(stop, true, false)`). Use an options struct with named
  fields, or for a one-off, named locals just above the call.
- **Keep cognitive complexity low.** Check the SonarCloud analysis on your PR,
  not just by eye. Use shared value objects instead of keeping several
  representations of the same concept.

### Code Reuse

Before writing new logic, check whether it already exists. This is the most
common review comment. Shared helpers are grouped by category:

| Category | Where |
| --- | --- |
| Parameter parsing (`Parse*`, returning a value and field errors, e.g. `ParseFloatParam`, `ParseTimeParameter`, `ParseServiceDate`) | `internal/utils/api.go` |
| Validation (`Validate*`, returning only an error, e.g. `ValidateLatitude`, `ValidateServiceDate`) | `internal/utils/validation.go` |
| IDs and lat/lon/radius taken from the request | `internal/restapi/id_helpers.go`, `location_params.go` |
| Agency, route and situation references; `ShouldIncludeReferences` | `internal/restapi/reference_utils.go` |
| Sorting and string comparison (e.g. `NaturalCompare`) | `internal/utils/sort.go`, `string_utils.go` |
| Distance, bearing, bounds, polylines | `internal/utils/geometry.go`, `direction.go`, `polyline.go` |
| Service dates and stop-time offsets | `internal/servicedate` |
| Trip and vehicle status, schedule deviation, distance along shape or block | `internal/restapi/trips_helper.go`, `vehicles_helper.go`, `scheduled_block_helper.go`, `shape_distance_helpers.go`, `trip_updates_helper.go` |
| Success and error responses (`sendNotFound`, `validationErrorResponse`, `serverErrorResponse`, `dbErrorResponse`) | `internal/restapi/responses.go`, `errors.go` |
| Nullable SQL fields (`StringOrEmpty`, `StringOrDefault`, `Int64OrDefault`, ...) | `internal/nulls` |
| Generic collections (`MapValues`) and reference filters (`FilterAgencies`, `FilterRoutes`) | `internal/utils/maps.go`, `filters.go` |

- Parsing returns a value, so it belongs in `api.go`. Validation only checks,
  so it belongs in `validation.go`.
- Read `sql.Null*` fields through `internal/nulls`, never through `.String` or
  `.Int64` directly.
- If you write something reusable, put it in the file for its category, or
  start a new shared file if none fits. Don't leave it in a handler file.
- Don't force-fit a helper that doesn't really match: a bad abstraction costs
  more review time than it saves.

This table will drift. What matters is the habit of checking the category's
file before writing new logic.

### Testing

- Every new branch or condition needs a test, and leftover dead code gets
  flagged. Match the codebase's existing conventions rather than maximizing
  coverage: if no handler tests a plain 500 on DB failure, a new one needn't
  either.
- Write handler tests with `createTestApi(t)` and `callAPIHandler` or
  `serveApiAndRetrieveEndpoint` (`internal/restapi/http_test.go`), not a
  hand-rolled `httptest.NewServer`.
- Prefer table-driven tests (`tests := []struct{...}{}` with `t.Run`) for
  several cases of the same handler.
- A bug fix needs a test that fails on `main` and passes with the fix.

### Conventions

- **Errors from DB lookups.** Pass them to `api.dbErrorResponse`: it returns
  404 only for `sql.ErrNoRows` and 500 for anything else. Turning every error
  into a 404 hides real outages. Check `errors.Is(err, sql.ErrNoRows)` yourself
  only when "not found" means something other than 404, such as an empty list.
- **Context.** Pass the request's `r.Context()` to DB and service calls in
  handlers, so the work stops when the client disconnects.
  `context.Background()` is right only for work with no request behind it, such
  as static reloads and GTFS-RT polling.
- **Locks.** In `internal/gtfs`, take a mutex and `defer` its unlock right
  away, rather than unlocking by hand on each return path. Acquire
  `staticMutex` before `realTimeMutex`, never the reverse.
- **Database.** Add or change queries in `gtfsdb/query.sql` and run
  `make models`. Never hand-edit the sqlc-generated `db.go`, `models.go` and
  `query.sql.go`. `fts_queries.go` (FTS5) and `stops_rtree.go` (R-tree) are
  hand-written because sqlc can't express them; they aren't a precedent for
  more. When you change `gtfsdb/schema.sql`, bump `schemaVersion` in
  `gtfsdb/helpers.go` and append its new hash to `knownHashes` in
  `gtfsdb/helpers_test.go`.
- **Generated or synced files.** Never hand-edit `testdata/openapi.yml`; run
  `make update-openapi`.
