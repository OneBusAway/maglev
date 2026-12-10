---
paths:
  - "internal/gtfs/**"
---

# GTFS manager (`internal/gtfs/`)

- Lock ordering: `staticMutex` before `realTimeMutex`, never the reverse (see
  the `Manager` doc comment). Take a lock and `defer` its unlock right away.
- Real-time data is kept per feed (`feed*` maps keyed by feed ID, guarded by
  `realTimeMutex`). A feed refresh overwrites only that feed's entries, then
  `rebuildMergedRealtimeLocked` builds a new `mergedRealtime` snapshot from all
  feeds and stores it in `merged`. Writers hold `realTimeMutex` across the
  rebuild.
- Readers call `manager.mergedRealtime()` with no lock. Never mutate the
  snapshot or anything reachable from it: build a fresh value instead, as the
  mock helpers do.
- Anything a reader needs, such as a new lookup map or a per-agency export,
  goes into `mergedRealtime` at rebuild time, not behind a lock at read time.
- Static data stays in SQLite. The only static state held in memory is
  `regionBounds` (under `staticMutex`) and the `AdvancedDirectionCalculator`
  cache, both rebuilt on each static reload.
- Background work (static reload, GTFS-RT polling) has no request behind it, so
  `context.Background()` is correct here, unlike in handlers.
