---
paths:
  - "**/*_test.go"
  - "testdata/**"
---

# Tests

- In `internal/restapi`, test handlers with `createTestApi(t)`, and call them
  with `callAPIHandler` or `serveApiAndRetrieveEndpoint`. These helpers are in
  `internal/restapi/http_test.go` and are not exported, so tests in other
  packages cannot use them. Do not start your own HTTP server to call a
  handler.
- Static and real-time test data must come from the same agency. Otherwise
  the code that matches vehicles to trips never runs.
- Use table-driven tests (`tests := []struct{...}` with `t.Run`) for several
  cases of the same function or handler.
