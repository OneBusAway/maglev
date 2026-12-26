# `tripstatus.Trip`

**Answers:** where is this bus, how late is it, and what is its timetable?

Code: [`internal/tripstatus/trip.go`](../../internal/tripstatus/trip.go)
· [Back to overview](README.md)

A `Trip` is one trip, on one service day, seen at one moment. You get one from
[`Trips.Find`](trips.md#findctx-request).

Ask its questions in any order. The status, schedule, alerts and frequency rows
are each worked out when first needed and then remembered, so asking twice costs
nothing extra. Because the same value is handed out each time, don't modify what
you get back.

## Which trip is this?

### `ID()`

The trip's ID in the timetable, with no agency prefix.

### `PublishedID()`

The trip's ID as the API writes it, with the agency in front: `{agency}_{trip}`.

### `ServiceStart()`

The time that the trip's service day starts. That is noon minus 12 hours, which is
midnight except on days when the clocks change.

## Is it running?

### `InService(ctx)`

Does the calendar say this trip runs on its service day? It looks only at the day,
not the time.

### `ScheduledNow(ctx)`

Does the timetable say this trip should be running at this moment? It checks both
the time and the calendar. It ignores live data, so it doesn't tell you whether a
bus is really out there.

## What can you tell me about it?

### `Status(ctx)`

Where the bus is, how early or late it is, and its closest and next stops.

If the client named a vehicle, it uses that one. Otherwise it finds the vehicle
running the trip. With no live data, you still get a status, worked out from the
timetable, whose `IsUntracked()` is true. The caller decides whether to publish it.

### `Schedule(ctx)`

The timetable: each stop with its times and its distance along the route, the time
zone, the frequency if there is one, and the trips before and after this one in
the block.

### `Frequency(ctx)`

Some trips run "every 10 minutes" instead of at fixed times. For those, this is the
time window that covers the moment asked about, or the first window if none does.
For an ordinary trip it is nil.

### `Situations(ctx)`

The service alerts for the trip, its route and its agency, as a
[`situation.Set`](situation-set.md). Alerts that are only about one of its stops
aren't included. This can't fail, because alerts are already in memory.

## What does it name?

A response has to describe every stop and trip it mentions. These methods add them
to a [`reference.Set`](reference-set.md).

### `AddStatusTo(ctx, refs)`

Adds the closest stop, the next stop, and the trip the bus is on now. That trip can
be a different one in the same block. Call this only if you publish the status, or
the response will describe things it never mentions.

### `AddScheduleTo(ctx, refs)`

Adds every stop in the timetable, and the previous and next trips.

## Private helpers

| Name | What it does |
| --- | --- |
| `midnight()` | The service day as local midnight, which most of the copied code expects |
| `frequencyRows(ctx)` | Loads the trip's frequency windows once |
| `addStops(refs, ids...)` | Removes the agency prefix from stop IDs and adds the stops |
| `addTrips(refs, ids...)` | The same for trips |
| `answer[T]` | Remembers the result of a question, including an error. `T` stands for the type of the result |

**Known weakness:** `addTrips` splits an ID at its first underscore, which goes
wrong if the agency's own ID contains an underscore. The fix is for the copied code
to return IDs without prefixes, so that there is nothing to split.
