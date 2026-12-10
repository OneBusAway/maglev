---
paths:
  - "internal/gtfs/**"
---

# GTFS manager (`internal/gtfs/`)

- Lock `staticMutex` before `realTimeMutex`, never the other way round.
- After you lock a mutex, `defer` the unlock on the next line. Do not unlock
  by hand on each return path.
- Readers get real-time data from an immutable snapshot, without a lock.
  Never change the snapshot or any value it points to. Build a new value
  instead.
- If readers need new real-time data, such as a lookup map, compute it when
  the snapshot is built. Do not add a lock to the read path.
- Any static data that the manager keeps in memory must be rebuilt or
  cleared on each static reload.
