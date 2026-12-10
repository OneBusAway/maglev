---
paths:
  - "internal/restapi/**"
  - "internal/models/**"
---

# REST API handlers (`internal/restapi/`)

- Register routes in `routes.go`, wrapped in `rateLimitAndValidateAPIKey` and,
  for data endpoints, a `CacheControlMiddleware` duration. Handlers that serve only static data may
  also use `etagStatic`. The server-wide middleware stack is in `cmd/api/app.go`;
  read both before adding middleware, because order matters.
- Build responses with `models.NewEntryResponse` or `models.NewListResponse`.
  Collect references in maps keyed by ID to deduplicate them, use the builders
  in `reference_utils.go`, and honor `includeReferences` via
  `ShouldIncludeReferences`.
- Send DB errors through `api.dbErrorResponse`, which returns 404 only for
  `sql.ErrNoRows` and 500 for anything else. Send validation failures through
  `api.validationErrorResponse`.
- Pass `r.Context()` to every DB and manager call.
- Field names, defaults and status codes come from the endpoint's maglev.wiki
  page (Java's behavior plus its Implementation Decisions), not from
  `testdata/openapi.yml`.
- Before writing a parser, validator, reference builder or status/distance
  calculation, check the reuse map under "Code Reuse" in `CONTRIBUTING.md`.
