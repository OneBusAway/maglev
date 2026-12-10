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
- If you write code that other packages or handlers can use, put it in the
  file for its category. If no file fits, create a new shared file. Do not
  leave shared code in a handler file.
- Do not use a helper that does not fit the case. A helper used for the wrong
  purpose makes the code harder to review.
- This table can be out of date. Search the file for the category before you
  write new code.
