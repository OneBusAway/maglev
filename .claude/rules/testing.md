---
paths:
  - "**/*_test.go"
  - "testdata/**"
---

# Tests

- Handler tests: create the API with `createTestApi(t)`, which loads the RABA
  data. Use `createTestApiWithClock(t, clock)` when the result depends on the
  time. Call the endpoint with `callAPIHandler[T](t, api, endpoint)` to get a
  typed response, or with `serveApiAndRetrieveEndpoint(t, api, endpoint)` to
  get a `models.ResponseModel`. All of these are in
  `internal/restapi/http_test.go`. Do not start your own HTTP server to call
  a handler. A test server that serves GTFS-RT feed files is fine.
- Real-time handler tests: `createTestApiWithRealTimeData(t, clock)` in
  `vehicles_for_agency_handler_test.go` serves the RABA `.pb` files from a
  test server. Static and real-time test data must come from the same agency.
  Otherwise the real-time code does not run.
- The `unitrans-*.pb` files give multi-feed tests a second feed whose vehicle
  IDs differ from RABA's.
- To choose a stop, trip or other entity from the test data, use the
  `mustGet*` functions in `http_test.go`. Do not hard-code IDs that may have
  no data.
- Use table-driven tests (`tests := []struct{...}` with `t.Run`) for several
  cases of the same function or handler.
- Set the time with `clock.NewMockClock`. Do not depend on the system clock.
