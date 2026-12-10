---
name: maglev-new-endpoint
description: Steps for adding a OneBusAway REST endpoint to Maglev, or for changing an existing in-scope endpoint to match Java. Use when you write or largely rewrite a handler in internal/restapi.
---

# Add or rewrite a Maglev endpoint

## 1. Check the scope and the spec

- The endpoint must be listed on the
  [Maglev 1.0 Endpoint Scope](https://github.com/OneBusAway/maglev/wiki/Maglev-1.0-Endpoint-Scope)
  page. If it is not, stop and tell the user.
- Read the endpoint's [maglev.wiki](https://github.com/OneBusAway/maglev/wiki)
  page, including Implementation Decisions. The page defines the parameters,
  defaults, fields and status codes. If there is no page, follow the Java
  implementation, not `testdata/openapi.yml`, and say so in the PR
  description.
- If the Java server also serves the endpoint, get a response from the Java
  production server for a typical request. The PR description must include
  it, and it shows the exact field names and structure.

## 2. Start from the most similar handler

Find the in-scope handler that is most like the new one: the same kind of ID,
and the same kind of response (a list or a single entry). Use the same
structure for ID extraction, parameter parsing, references and error handling.
Before you write a helper, check the table in
`.claude/rules/code-reuse.md`.

## 3. Queries

- Add queries to `gtfsdb/query.sql` and run `make models`. Use batch queries
  (`...ByIDs`, `...ForStops`) instead of one query per row.
- Check that the RABA test data has data for your test cases. Write the test
  first and look at the result. Do not assume the data exists.

## 4. Models

Put response structs in `internal/models/`, each with a constructor, like the
existing models. JSON tags must use the same field names as the Java response.
Initialize slices so that an empty list is encoded as `[]`, not `null`.

## 5. Handler and route

- Write the handler as a method on `*RestAPI` in
  `internal/restapi/<name>_handler.go`.
- When a stop or route exists but has no data for the request, return empty
  lists, not an error.
- Register the route in `routes.go` with `rateLimitAndValidateAPIKey` and a
  `CacheControlMiddleware` duration that matches how often the data changes.
  For an endpoint that requires a protected API key, use
  `rateLimitAndValidateProtectedAPIKey` instead. When you rewrite an existing
  endpoint, keep the wrapper it already uses.

## 6. Tests

Write table-driven tests in `<name>_handler_test.go` with `createTestApi` and
`callAPIHandler`. Test a successful request and every new branch. For an
endpoint that takes an ID, also test an invalid ID and an unknown ID (404).
Use `createTestApiWithClock` when the result depends on the time.

## 7. Before you open the PR

- Run the checks in "Before Committing" in `CONTRIBUTING.md`.
- If the endpoint is part of the SDK, compare it with `testdata/openapi.yml`.
  If the wiki and openapi.yml differ, follow the wiki and open an issue on
  OneBusAway/sdk-config.
- Run the `oba-api-review` skill on the branch.
- Fill in the PR template, including the comparison with the Java response.
