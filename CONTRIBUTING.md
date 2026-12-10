# Contributing to Maglev

This guide applies to everyone who changes Maglev, including people who use
coding agents. Follow it while you write code, not only before you open a PR.
Reviewers check every rule in it. For setup and commands, see
`README.markdown`.

## Before You Start

Every PR must link to an issue that a maintainer has triaged. A maintainer has
triaged an issue if they labeled it, commented to confirm the problem, or
assigned it to you. If no such issue exists, open one. Then wait for a
maintainer to confirm the problem and the approach before you write code. A PR
without a triaged issue is converted back to Draft. Small fixes, such as typos
or broken links, do not need an issue.

## Pull Requests

### Template

A bot checks each PR description against `.github/pull_request_template.md`.
If something is missing, the bot adds a comment that lists it, and the "PR
template" check fails until you fix it. When the check passes, the PR gets the
`follows-template` label. For a typo or broken-link fix, a maintainer adds the
`skip-template-check` label.

### Size and Scope

- Keep PRs as small as possible, ideally under 200 changed lines.
- Split a large PR, or a PR for more than one issue, into one PR per issue.
  Reviewers will ask you to split it, so it takes less time to split it before
  you open it. Fixes that depend on each other so closely that they cannot be
  reviewed separately can stay in one PR.
- You can include related fixes and cleanup, in separate commits.

### Commits

Each commit contains one logical change. Its message says what changed and
why.

- Subject line: at most 50 characters, starts with a capital letter, uses the
  imperative mood ("Add", not "Added"), and has no period at the end.
- Leave a blank line after the subject. Then write a body, wrapped at 72
  characters, that explains what changed and why.
- A message must make sense without the PR. Do not write "apply review
  comments" or "address PR feedback". Write the reason for the change.
- Do not credit a coding agent in commits. For example, do not add a
  `Co-Authored-By` line for Claude or a similar tool. The person who submits
  the code is its author and is responsible for it.

### Before Committing

Run the checks that apply to your change, and fix any failures:

| If you changed | Run |
| --- | --- |
| Behavior, dependencies, SQL, tests or test data | `make test` (CGO) or `make test-pure` (no C compiler) |
| Go code | `go vet` with `-tags "sqlite_fts5 sqlite_math_functions"` and again with `-tags purego`, on `./...`. Run `gofmt` on the changed files |
| `gtfsdb/query.sql` or `gtfsdb/schema.sql` | `make models`, then the tests |
| Only documentation, comments, GitHub metadata or CI | Unit tests are not needed. Run the checks that apply, such as workflow validation. If you change a build or test workflow, check that the workflow still runs |

Decide by what the change affects, not by the file type. If you skip unrelated
tests, you must still run the build, lint and code-generation checks that your
change affects. Read your diff before you commit. In the PR, list the checks
you ran, the checks you skipped and why, and the checks you could not run.

### Review Feedback

- Make requested changes in new commits. Do not rebase or force-push after
  review has started, because the reviewer then has to review the whole PR
  again.
- Finish the PRs that are in review before you start new ones.

## API Behavior and Scope

- **Scope.** Only the endpoints listed on the
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope)
  page are in scope. Do not implement or fix any other endpoint, even if
  Maglev still serves it. For example, `block` is out of scope, and #1176
  tracks its removal.
- **Spec.** Each endpoint's page on the
  [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) defines its
  parameters, defaults, response fields and status codes. The page describes
  how the Java OneBusAway server behaves. Maglev behaves the same way, except
  where the page's Implementation Decisions section records a deliberate
  difference. If an in-scope endpoint has no wiki page yet, follow the Java
  implementation and say so in the PR description.
- **OpenAPI.** `testdata/openapi.yml` is a copy of the file in
  [OneBusAway/sdk-config](https://github.com/OneBusAway/sdk-config/blob/main/stainless/openapi.yml).
  CI fails when the copy is out of date; run `make update-openapi` to update
  it. The file is used to generate the client SDKs, and it has known errors.
  For example, it gives trips-for-route's `includeStatus` and
  `includeSchedule` a default of `false`, but Java and the wiki use `true`.
  When openapi.yml and the wiki differ, follow the wiki and open an issue on
  sdk-config. An endpoint that is not in the SDK, such as
  `/api/where/metrics.json`, does not need an openapi.yml entry, but the PR
  description must say why.
- **Differences between handlers.** If your handler behaves differently from
  other handlers, say so in the PR description. Examples are a different
  response envelope or a different meaning for a common parameter. Such
  differences often come from gaps in the spec. The reviewer decides how to
  resolve them and updates the wiki. Your PR does not have to wait for that.
- **Comparison with Java.** If your PR changes the response of an endpoint
  that the Java server also serves, add to the PR description the Java
  production server's response to the same request. Put it next to Maglev's
  response before and after your change. If Maglev differs from Java on
  purpose because Java is wrong, explain why. The legacy API documentation is
  at https://developer.onebusaway.org/api/where/methods.

## Writing Code

### Readability

Code that is easy to read and review is as important as code that is correct.

- **Put each separate task in a function with a clear name.** A reader should
  understand a handler from the sequence of functions it calls. Keep each
  function at one level of detail: a function either coordinates other
  functions or does one low-level task, not both.
- **Choose names that say what a value is for.** Short names such as `d`,
  `tmp` or `val2` are acceptable only for values with a small scope, such as
  loop indexes, receivers, `err` and `ctx`.
- **Write comments that explain why, not what.** Add a comment for a
  constraint, workaround or invariant that the code does not make clear.
  Every exported function, type and package still needs a doc comment that
  starts with its name.
- **Return early** instead of nesting `if`/`else` blocks.
- **Split long boolean expressions** across lines, or assign them to a named
  variable, such as `isEligibleForRealtime := ...`.
- **Declare each variable close to where you use it.**
- **Use named constants** instead of unexplained numbers and strings.
- **Avoid several arguments of the same type in a row**, especially booleans,
  as in `buildStopResponse(stop, true, false)`. Use a struct with named
  fields, or, for a single call, assign the values to named variables just
  before the call.
- **Keep cognitive complexity low.** Check the SonarCloud analysis on your PR.
  Use one shared type for each concept instead of several types that describe
  the same thing.

### Code Reuse

Before you write new code, check whether the code already exists. Reviewers
comment on this more often than on anything else. Shared helpers are grouped
by category:

| Category | Location |
| --- | --- |
| Parameter parsing (`Parse*` functions return a value and field errors, for example `ParseFloatParam`, `ParseTimeParameter`, `ParseServiceDate`) | `internal/utils/api.go` |
| Validation (`Validate*` functions return only an error, for example `ValidateLatitude`, `ValidateServiceDate`) | `internal/utils/validation.go` |
| Reading IDs and latitude, longitude and radius from the request | `internal/restapi/id_helpers.go`, `location_params.go` |
| Agency, route and situation references; `ShouldIncludeReferences` | `internal/restapi/reference_utils.go` |
| Sorting and string comparison (for example `NaturalCompare`) | `internal/utils/sort.go`, `string_utils.go` |
| Distance, bearing, bounds and polylines | `internal/utils/geometry.go`, `direction.go`, `polyline.go` |
| Service dates and stop-time offsets | `internal/servicedate` |
| Trip and vehicle status, schedule deviation, distance along a shape or block | `internal/restapi/trips_helper.go`, `vehicles_helper.go`, `scheduled_block_helper.go`, `shape_distance_helpers.go`, `trip_updates_helper.go` |
| Success and error responses (`sendNotFound`, `validationErrorResponse`, `serverErrorResponse`, `dbErrorResponse`) | `internal/restapi/responses.go`, `errors.go` |
| Nullable SQL fields (`StringOrEmpty`, `StringOrDefault`, `Int64OrDefault`, and others) | `internal/nulls` |
| Generic collection functions (`MapValues`) and reference filters (`FilterAgencies`, `FilterRoutes`) | `internal/utils/maps.go`, `filters.go` |

- A function that parses and returns a value belongs in `api.go`. A function
  that only checks a value belongs in `validation.go`.
- Read `sql.Null*` fields with the functions in `internal/nulls`. Do not read
  `.String` or `.Int64` directly.
- If you write code that other handlers can use, put it in the file for its
  category. If no file fits, create a new shared file. Do not leave shared
  code in a handler file.
- Do not use a helper that does not fit the case. A helper used for the wrong
  purpose makes the code harder to review.

This table will become out of date as the code changes. Always check the file
for the category before you write new code.

### Testing

- Every new branch or condition needs a test. Remove code that nothing uses.
  Follow the existing test conventions instead of adding tests only to raise
  coverage. For example, if no existing handler tests that a database failure
  returns 500, a new handler does not need that test either.
- Write handler tests with `createTestApi(t)` and `callAPIHandler` or
  `serveApiAndRetrieveEndpoint` (`internal/restapi/http_test.go`). Do not
  create your own `httptest.NewServer`.
- Use table-driven tests (`tests := []struct{...}{}` with `t.Run`) for several
  cases of the same handler.
- A bug fix needs a test that fails on `main` and passes with the fix.

### Conventions

- **Database lookup errors.** Pass them to `api.dbErrorResponse`. It returns
  404 only for `sql.ErrNoRows` and 500 for every other error. If every error
  returned 404, a database failure would look like a missing entity. Check
  `errors.Is(err, sql.ErrNoRows)` yourself only when "not found" should
  produce something other than a 404, such as an empty list.
- **Context.** In handlers, pass the request's `r.Context()` to database and
  service calls, so the work stops when the client disconnects. Use
  `context.Background()` only for work that does not run for a request, such
  as static reloads and GTFS-RT polling.
- **Locks.** In `internal/gtfs`, `defer` the unlock right after you lock a
  mutex. Do not unlock by hand on each return path. Lock `staticMutex` before
  `realTimeMutex`, never the other way round.
- **Database.** Add or change queries in `gtfsdb/query.sql` and run
  `make models`. Do not edit the files that sqlc generates (`db.go`,
  `models.go` and `query.sql.go`). `fts_queries.go` (FTS5) and
  `stops_rtree.go` (R-tree) are written by hand because sqlc does not support
  their syntax. Do not add more hand-written query files. When you change
  `gtfsdb/schema.sql`, increase `schemaVersion` in `gtfsdb/helpers.go` and add
  the new hash to `knownHashes` in `gtfsdb/helpers_test.go`.
- **Copied files.** Do not edit `testdata/openapi.yml` by hand. Run
  `make update-openapi`.
