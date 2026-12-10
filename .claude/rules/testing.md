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
  `internal/restapi/http_test.go`. Do not create your own
  `httptest.NewServer` for handler tests.
- Real-time handler tests: `createTestApiWithRealTimeData(t, clock)` in
  `vehicles_for_agency_handler_test.go` serves the RABA `.pb` files from a test
  server. Static and real-time test data must come from the same agency.
  Otherwise the real-time code does not run. The `unitrans-*.pb` files are for
  tests of mismatched data.
- To choose a stop, trip or other entity from the test data, use
  `mustGetStop`, `mustGetTrip` and the other `mustGet*` functions in
  `http_test.go`. Do not hard-code IDs that may have no data.
- Use table-driven tests (`tests := []struct{...}` with `t.Run`) when you can.
- Set a fixed time with the `clock` package. Do not depend on the system
  clock.
- `testdata/README.md` describes the test data. `testdata/openapi.yml` is a
  copy of the upstream file. Do not edit it.
