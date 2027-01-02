# Test data

RABA (Redding Area Bus Authority) GTFS in `raba.zip` is used by the default test suite. It is committed to the repo.

## Performance testing (large dataset)

Some benchmarks use a larger GTFS feed to measure behavior under load. That data is not committed.

- **Why**: Performance tests need a big agency (many stops, routes, trips) to be meaningful.
- **How to get it**: From the repo root, run:
  ```bash
  ./scripts/download-perf-data.sh
  ```
- **Where it goes**: `testdata/perf/trimet.zip` (TriMet). The `testdata/perf/` directory is gitignored.
- **Run benchmarks**: Include the `perftest` build tag alongside the SQLite build tags so the large-dataset benchmarks compile and run:
  ```bash
  # CGO (default)
  CGO_ENABLED=1 go test -tags "sqlite_fts5 sqlite_math_functions perftest" -bench=. ./internal/restapi/ -benchmem
  # Pure Go (no C compiler)
  CGO_ENABLED=0 go test -tags "purego perftest" -bench=. ./internal/restapi/ -benchmem
  ```
  Without the `perftest` tag, those benchmarks are not built and the rest of the tests are unchanged.
