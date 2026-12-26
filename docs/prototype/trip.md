# `tripstatus.Trip`

**Answers:** what do we know about this trip?

Code: [`internal/tripstatus/trip.go`](../../internal/tripstatus/trip.go)
· [Back to overview](README.md)

A `Trip` is one trip, on one service day, seen at one moment. You get one from
[`Trips.Find`](trips.md#findctx-request).

## Public methods

### `Describe(ctx, parts)`

Returns everything the API says about the trip, as two things:

- **The entry:** the trip's ID, service date, alerts and frequency always, and its
  schedule and status if wanted.
- **What the entry names:** a [`reference.Names`](reference-collector.md#referencenames)
  listing its stops, trips, agency and alerts. It covers only the parts that are in the
  entry, so the references can't disagree with it.

`parts` says what is wanted: `Status`, `Schedule`, and `Trip`, which adds the trip
itself to the names.

Two rules decide what is left out:

- **No status unless the trip is running.** If nothing is tracking the trip, it has a
  status only when the timetable has it running now.
- **A schedule that can't be built is left out,** with a warning in the log. A status
  that can't be built is an error.

## What it works out

These are private. `Describe` uses them, and each answer is remembered, because one
part can need another's.

| Name | The question it answers |
| --- | --- |
| `status` | Where is the bus, how early or late is it, and what are its closest and next stops? If the client named a vehicle, it uses that one |
| `scheduledNow` | Does the timetable have the trip running at this moment? It ignores live data |
| `schedule` | When does it reach each stop, and which trips come before and after it in the block? |
| `frequency` | If it runs "every 10 minutes", which time window applies? Nil for an ordinary trip |
| `alerts` | Which alerts are about the trip, its route or its agency? See [`situation.Alerts`](situation-alerts.md) |
| `serviceStart` | When does its service day start? Noon minus 12 hours, which is midnight except on days when the clocks change |

`Names` holds plain IDs, because a published ID, `{agency}_{id}`, can't be split
reliably: an agency's own ID can contain an underscore.
