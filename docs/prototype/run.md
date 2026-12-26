# `tripstatus.Run`

**Answers:** where is this bus, and how late is it?

Code: `internal/tripstatus/run.go` · [Back to overview](README.md)

A **block** is the list of trips that one bus does in a row. A `Run` is one bus working
through its block, on one service day, seen at one moment. A trip with no block is a
run of one trip. If a feed gives several buses the same block ID, each bus's share of
the block is a separate `Run`.

## Why it isn't part of `Trip`

The trip that a client asks about may not be the trip its bus is on. At 8:40 the bus
for the 9:00 trip may still be finishing the 8:15:

```mermaid
flowchart LR
    entry["Entry for the 9:00 trip"] -->|"schedule, frequency, alerts"| trip["Trip: 9:00"]
    entry -->|"status"| run["Run: the bus"]
    run -->|"on now"| active["Trip: 8:15"]
```

The two trips can even be on different routes, with different agencies. One object
can't hold both sets of facts, so each `Trip` keeps its own, and the `Run` says which
trip the bus is on.

## Methods

### `StatusFor(ctx, trip)`

Returns the status to publish in the entry for `trip`, and the stops and trip that the
status mentions. With no live data, it is worked out from the timetable.

It needs the [`Trip`](trip.md) because a status isn't only about the bus. These parts
come from the trip that the entry is for:

- the alerts
- the place in the block, unless the bus is known to be on another trip
- the agency prefix on the stops and the vehicle

Everything else is about the bus: its position, its delay, the trip it is on, that
trip's frequency, and its closest and next stops.

### `Tracked(ctx)`

Is there live data for the bus?

## Finding the bus

If the client named a vehicle, `Trips.Find` has already checked it, and the `Run` uses
it. Otherwise the `Run` looks for the bus the first time it needs one, so a request
that doesn't want a status never pays for the search. There may be no bus.

What the `Run` works out about the bus is remembered, so its answers agree.
