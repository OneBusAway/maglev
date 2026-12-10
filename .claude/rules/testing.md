---
paths:
  - "**/*_test.go"
  - "testdata/**"
---

# Tests

- In `internal/restapi`, test handlers with `createTestApi(t)` (or
  `createTestApiWithClock` when the result depends on the time), and call them
  with `callAPIHandler` or `serveApiAndRetrieveEndpoint`. These helpers are in
  `internal/restapi/http_test.go` and are not exported, so tests in other
  packages cannot use them. Do not start your own HTTP server to call a
  handler.
- Static and real-time test data must come from the same agency. Otherwise
  the code that matches vehicles to trips never runs.
- In handler tests, choose stops, trips and other entities from the test data
  with the `mustGet*` functions in `http_test.go`. Do not hard-code IDs that
  may have no data. A test of a missing entity can use an ID that is not in
  the data.
- Use table-driven tests (`tests := []struct{...}` with `t.Run`) for several
  cases of the same function or handler.
- Set the time with `clock.NewMockClock`. Do not depend on the system clock.
