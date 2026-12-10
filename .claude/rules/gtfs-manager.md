---
paths:
  - "internal/gtfs/**"
---

# GTFS manager (`internal/gtfs/`)

- Lock `staticMutex` before `realTimeMutex`, never the other way round.
- Readers get real-time data from a snapshot, without a lock. Never change
  the snapshot or any value it points to. Build a new value instead.
