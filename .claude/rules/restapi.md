---
paths:
  - "internal/restapi/**"
---

# REST API handlers (`internal/restapi/`)

- Send database errors to `api.dbErrorResponse`, which returns 404 for
  `sql.ErrNoRows` and 500 for every other error. Do not turn every error into
  a 404: that hides database failures. Check `errors.Is(err, sql.ErrNoRows)`
  yourself only when "not found" should produce something other than a 404,
  such as an empty list.
- In handlers, pass `r.Context()` to every database call and manager call, so
  the work stops when the client disconnects. `context.Background()` is
  acceptable only for work with no request behind it, such as static reloads
  and GTFS-RT polling.
