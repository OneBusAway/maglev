---
paths:
  - "internal/restapi/**"
  - "internal/models/**"
---

# REST API handlers (`internal/restapi/`)

- Register each route in `routes.go` with `rateLimitAndValidateAPIKey`. Give
  data endpoints a `CacheControlMiddleware` duration.
- Middleware order matters. Before you add middleware, read the per-route
  wrappers in `routes.go` and the server-wide chain in `cmd/api/app.go`.
- `etagStatic` adds an ETag that changes only when the static data reloads.
  Do not use it for a response that contains real-time data, such as
  vehicles, predictions or situations.
- Build responses with `models.NewEntryResponse` or `models.NewListResponse`.
  Add each reference once, and include references only when
  `ShouldIncludeReferences` returns true.
- Send database errors to `api.dbErrorResponse`, which returns 404 for
  `sql.ErrNoRows` and 500 for every other error. Do not turn every error into
  a 404: that hides database failures. Check `errors.Is(err, sql.ErrNoRows)`
  yourself only when "not found" should produce something other than a 404,
  such as an empty list.
- In handlers, pass `r.Context()` to every database call and manager call, so
  the work stops when the client disconnects. `context.Background()` is
  acceptable only for work with no request behind it, such as static reloads
  and GTFS-RT polling.
