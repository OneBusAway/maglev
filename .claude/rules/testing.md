---
paths:
  - "**/*_test.go"
  - "testdata/**"
---

# Tests

- Test handlers with `createTestApi(t)` (or `createTestApiWithClock` when the
  result depends on the time), and call them with `callAPIHandler` or
  `serveApiAndRetrieveEndpoint`. These are in `internal/restapi/http_test.go`.
  Do not start your own HTTP server to call a handler.
- Static and real-time test data must come from the same agency. Otherwise
  the code that matches vehicles to trips never runs.
- Choose test entities with the `mustGet*` functions in `http_test.go`. Do
  not hard-code IDs that may have no data.
- Use table-driven tests (`tests := []struct{...}` with `t.Run`) for several
  cases of the same function or handler.
- Set the time with `clock.NewMockClock`. Do not depend on the system clock.
