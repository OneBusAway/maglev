---
paths:
  - "internal/restapi/**"
  - "internal/models/**"
---

# REST API handlers (`internal/restapi/`)

- Register routes in `routes.go`. Wrap each one in `rateLimitAndValidateAPIKey`.
  Data endpoints also get a `CacheControlMiddleware` duration. Handlers that
  serve only static data can also use `etagStatic`. The middleware for the
  whole server is in `cmd/api/app.go`. Read both files before you add
  middleware, because the order of middleware matters.
- Build responses with `models.NewEntryResponse` or `models.NewListResponse`.
  Collect references in maps keyed by ID so that each appears once. Use the
  functions in `reference_utils.go`, and check `includeReferences` with
  `ShouldIncludeReferences`.
- Send database errors to `api.dbErrorResponse`. It returns 404 only for
  `sql.ErrNoRows` and 500 for every other error. Send validation errors to
  `api.validationErrorResponse`.
- Pass `r.Context()` to every database call and manager call.
- Take field names, defaults and status codes from the endpoint's maglev.wiki
  page, which describes Java's behavior and any Implementation Decisions. Do
  not take them from `testdata/openapi.yml`.
- Before you write a parser, a validator, a reference builder, or a status or
  distance calculation, check the table under "Code Reuse" in
  `CONTRIBUTING.md`.
