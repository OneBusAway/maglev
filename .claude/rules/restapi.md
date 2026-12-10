---
paths:
  - "internal/restapi/**"
  - "internal/models/**"
---

# REST API handlers (`internal/restapi/`)

- Register routes in `routes.go`. Wrap each one in
  `rateLimitAndValidateAPIKey`. Data endpoints also get a
  `CacheControlMiddleware` duration. The middleware for the whole server is in
  `cmd/api/app.go`. Read both files before you add middleware, because the
  order of middleware matters.
- `etagStatic` adds an ETag that changes only when the static data reloads.
  Use it only for responses that do not contain real-time data, such as
  vehicles, predictions or situations.
- Build responses with `models.NewEntryResponse` or `models.NewListResponse`.
  Collect references in maps keyed by ID so that each appears once, and check
  `includeReferences` with `ShouldIncludeReferences`.
- Send database errors to `api.dbErrorResponse`. It returns 404 for
  `sql.ErrNoRows` and 500 for every other error. Check
  `errors.Is(err, sql.ErrNoRows)` yourself only when "not found" should
  produce something other than a 404, such as an empty list. Send validation
  errors to `api.validationErrorResponse`.
- Pass `r.Context()` to every database call and manager call, so the work
  stops when the client disconnects.
- A handler that reads the same rows many times in one request can wrap its
  context with `gtfsdb.WithReadMemo` and read through `Queries.Memo(ctx)`.
  `arrivals_and_departures_for_stop_handler.go` is an example.
