---
paths:
  - "internal/**"
---

# Code reuse

Before you write new code, check whether it already exists. Reviewers comment
on this more often than on anything else. Shared helpers are grouped by
category:

| Category | Location |
| --- | --- |
| Parameter parsing | `internal/utils/api.go` |
| Validation | `internal/utils/validation.go` |
| Reading IDs and latitude, longitude and radius from the request | `internal/restapi/id_helpers.go`, `location_params.go` |
| Agency, route and situation references | `internal/restapi/reference_utils.go` |
| Sorting and string comparison | `internal/utils/sort.go`, `string_utils.go` |
| Distance, bearing, bounds and polylines | `internal/utils/geometry.go`, `direction.go`, `polyline.go` |
| Service dates and stop-time offsets | `internal/servicedate` |
| Trip and vehicle status, schedule deviation, distance along a shape or block | `internal/restapi/trips_helper.go`, `vehicles_helper.go`, `scheduled_block_helper.go`, `shape_distance_helpers.go`, `trip_updates_helper.go` |
| Success and error responses | `internal/restapi/responses.go`, `errors.go` |
| Nullable SQL fields | `internal/nulls` |
| Generic collection functions and reference filters | `internal/utils/maps.go`, `filters.go` |

- A function that parses a value and returns it belongs in `api.go`. A
  function that only checks a value belongs in `validation.go`.
- If you write code that other packages or handlers can use, put it in the
  file for its category. If no file fits, create a new shared file. Do not
  leave shared code in a handler file.
- Do not use a helper that does not fit the case. A helper used for the wrong
  purpose makes the code harder to review.
- This table can be out of date. Search the file for the category before you
  write new code.
