---
paths:
  - "internal/gtfs/**"
---

# GTFS manager (`internal/gtfs/`)

- Lock order: lock `staticMutex` before `realTimeMutex`, never the other way
  round. The `Manager` doc comment describes this. After you lock a mutex,
  `defer` the unlock on the next line.
- Real-time data is stored per feed, in the `feed*` maps. Their key is the
  feed ID, and `realTimeMutex` protects them. When a feed refreshes, only that
  feed's entries change. Then `rebuildMergedRealtimeLocked` builds a new
  `mergedRealtime` snapshot from all feeds and stores it in `merged`. Writers
  hold `realTimeMutex` until the rebuild ends.
- Readers call `manager.mergedRealtime()` without a lock. Never change the
  snapshot or any value it points to. Build a new value instead, as the mock
  helpers do.
- If readers need new data, such as a new lookup map or a new per-agency
  export, add it to `mergedRealtime` during the rebuild. Do not add a lock to
  the read path.
- Static data stays in SQLite. The manager keeps only two kinds of static data
  in memory: `regionBounds` (protected by `staticMutex`) and the cache in
  `AdvancedDirectionCalculator`. Both are rebuilt on each static reload.
- Static reloads and GTFS-RT polling do not run for a request, so they
  correctly use `context.Background()`. Handlers must not.
