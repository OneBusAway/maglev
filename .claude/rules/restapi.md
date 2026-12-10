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
