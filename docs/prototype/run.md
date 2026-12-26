# `tripstatus.Run`

**Answers:** where is this bus, and how late is it?

Code: `internal/tripstatus/run.go` · [Back to overview](README.md)

A **block** is the list of trips that one bus does in a row. A `Run` is one bus working
through its block, on one service day, seen at one moment. A trip with no block is a
run of one trip.

## Why it isn't part of `Trip`

The trip that a client asks about may not be the trip its bus is on. At 8:40 the bus
for the 9:00 trip may still be finishing the 8:15:

```mermaid
flowchart LR
    entry["Entry for the 9:00 trip"] -->|"schedule, frequency, alerts"| trip["Trip: 9:00"]
    entry -->|"status"| run["Run: the bus"]
    run -->|"on now"| active["Trip: 8:15"]
```

The two trips can even be on different routes, with different agencies, service days
and time zones. One object can't hold both sets of facts, so each `Trip` keeps its own,
and the `Run` says which trip the bus is on.

## What it answers

Each answer is worked out when first needed, and then remembered. They all use the same
bus and the same delay, so they agree with each other.

| Name | The question it answers |
| --- | --- |
| `ActiveTrip` | Which [`Trip`](trip.md) is the bus on now? |
| `Vehicle` | Which bus is it? If the client named one, it is that one. There may be none |
| `Tracked` | Is there live data for it? |
| `Deviation` | How early or late is it? |
| `Status` | All of the above as the API writes it, with the position and the closest and next stops |

With no live data, a `Run` still has a status, worked out from the timetable.

## Cases it covers

- **Several trips, one bus.** Trips in the same block share one `Run`, so the work is
  done once and they can't disagree about where the bus is.
- **A route the bus has left.** `trips-for-route` lists the route's own trip. Its status
  comes from the `Run`, which may now be on another route.
- **An extra run.** The live feed can add a run that copies a trip in the timetable.
  Both use the same `Trip`, but each has its own `Run`. The extra one also carries the
  ID that the feed gave it.
