---
paths:
  - "**/*_test.go"
  - "testdata/**"
---

# Tests

- Handler tests: build the API with `createTestApi(t)` (RABA data), or
  `createTestApiWithClock(t, clock)` when the result depends on time. Call it
  with `callAPIHandler[T](t, api, endpoint)` for a typed response, or
  `serveApiAndRetrieveEndpoint(t, api, endpoint)` for a `models.ResponseModel`.
  All of these are in `internal/restapi/http_test.go`. Don't hand-roll
  `httptest.NewServer` for handler tests.
- Real-time handler tests: `createTestApiWithRealTimeData(t, clock)`
  (`vehicles_for_agency_handler_test.go`) serves the RABA `.pb` fixtures from a
  test server. Static and real-time fixtures must come from the same agency, or
  real-time code paths never run. The `unitrans-*.pb` files exist to test
  mismatched data.
- Use `mustGetStop`, `mustGetTrip` and similar helpers in `http_test.go` to pick
  fixture entities, rather than hard-coding IDs that may lack data.
- Prefer table-driven tests (`tests := []struct{...}` with `t.Run`).
- Pin time with the `clock` package; don't depend on the wall clock.
- `testdata/README.md` describes the fixtures. `testdata/openapi.yml` is synced
  from upstream; never edit it.
