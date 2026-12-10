---
paths:
  - "internal/gtfs/**"
---

# GTFS manager (`internal/gtfs/`)

- Lock `staticMutex` before `realTimeMutex`, never the other way round. After
  you lock a mutex, `defer` the unlock on the next line. Do not unlock by hand
  on each return path.
- Real-time data is stored per feed, in the `feed*` maps on `Manager`. Their
  key is the feed ID, and `realTimeMutex` protects them. When a feed
  refreshes, only that feed's entries change. Then
  `rebuildMergedRealtimeLocked` builds a new `mergedRealtime` snapshot from
  all feeds and stores it in `merged`. Writers hold `realTimeMutex` until the
  rebuild ends.
- Readers call `manager.mergedRealtime()` without a lock. Never change the
  snapshot or any value it points to. Build a new value instead.
- If readers need new real-time data, such as a lookup map or a per-agency
  export, add it to `mergedRealtime` during the rebuild. Do not add a lock to
  the read path.
- On each static reload, `static.go` replaces `regionBounds` and calls
  `DirectionCalculator.ClearCache()`. If you add other static data in memory,
  reset it in the same place.
- Static reloads and GTFS-RT pollers run with the worker context that
  `Manager` creates at startup and cancels at shutdown. Pass that context on.
  Do not use `context.Background()`.
