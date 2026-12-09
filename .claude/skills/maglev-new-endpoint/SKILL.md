---
name: maglev-new-endpoint
description: Steps for adding a OneBusAway REST endpoint to Maglev, or bringing an existing in-scope endpoint to parity with Java. Use when implementing or substantially reworking a handler under internal/restapi.
---

# Add or rework a Maglev endpoint

## 1. Confirm scope and the spec

- The endpoint must be listed on the
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope)
  page. If it isn't, stop and tell the user.
- Read its [maglev.wiki](https://github.com/OneBusAway/maglev/wiki) page,
  including Implementation Decisions. It defines parameters, defaults, fields
  and status codes. If there is no page, follow the Java implementation (not
  `testdata/openapi.yml`) and note that in the PR description.
- Get a real Java production response for a representative request. The PR
  needs it for the response comparison, and it settles field names and nesting.

## 2. Start from the closest existing handler

Find the in-scope handler most like the new one (same ID shape, same kind of
list or entry response) and follow its structure: ID extraction, parameter
parsing, reference building, error handling. Check the reuse map under "Code
Reuse" in `CONTRIBUTING.md` before writing any helper.

## 3. Queries

- Add queries to `gtfsdb/query.sql` and run `make models`. Batch lookups
  (`...ByIDs`, `...ForStops`) instead of querying once per row.
- Check that the RABA fixture has data for what you're about to test. Write the
  test first and look at what comes back, rather than assuming.

## 4. Models

Put response structs in `internal/models/` with a constructor, following
existing ones. JSON tags must match the Java response's field names exactly.
Initialize slices so empty lists encode as `[]`, not `null`.

## 5. Handler and route

- Write the handler as a method on `*RestAPI` in
  `internal/restapi/<name>_handler.go`.
- Return empty arrays, not errors, when a stop or route exists but has no
  data for the request.
- Register it in `routes.go` with `rateLimitAndValidateAPIKey` and a
  `CacheControlMiddleware` duration that suits how fast the data changes.

## 6. Tests

Write table-driven tests in `<name>_handler_test.go` with `createTestApi` and
`callAPIHandler`. Cover success, an invalid ID, an unknown ID (404), and every
new branch. Use `createTestApiWithClock` when the result depends on the time.

## 7. Before opening the PR

- Run the checks in "Before Committing" in `CONTRIBUTING.md`.
- If the endpoint is in the SDK, compare it with `testdata/openapi.yml`. Where
  the wiki and openapi.yml disagree, follow the wiki and open an issue on
  OneBusAway/sdk-config.
- Run the `oba-api-review` skill on the branch.
- Fill in the PR template, including the Java response comparison.
