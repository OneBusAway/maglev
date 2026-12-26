# `tripstatus.Trip`

**Answers:** what does the timetable say about this trip?

Code: [`internal/tripstatus/trip.go`](../../internal/tripstatus/trip.go)
· [Back to overview](README.md)

A `Trip` is one trip in the timetable, on one service day, seen at one moment. It knows nothing about
buses. Where the bus is and how late it is belong to a [`Run`](run.md).

| | `Trip` | `Run` |
| --- | --- | --- |
| It is | A line in the timetable, on one day | One bus working through its block that day |
| It knows | Stops, times, frequency and alerts | Position, delay, and which trip the bus is on now |
| It uses | The static feed, and the list of alerts | Live data, and the timetable of the whole block |

## What it answers

The alerts and frequencies are remembered once read, because the status uses them too.

| Name | The question it answers |
| --- | --- |
| `ID`, `PublishedID` | What is it called, in the timetable and in the API? |
| `ServiceStart` | When does its service day start? Noon minus 12 hours, which is midnight except on days when the clocks change |
| `Schedule` | When does it reach each stop, and which trips come before and after it in the block? |
| `Frequency` | If it runs "every 10 minutes", which time window applies? Nil for an ordinary trip |
| `Alerts` | Which alerts are about the trip, its route or its agency? See [`situation.Alerts`](situation-alerts.md) |
| `ScheduledNow` | Does the timetable have it running at the moment asked about? |

Handlers don't use a `Trip`. They call
[`Trips.Describe`](trips.md#describectx-request), which does. Other transit packages,
such as the planned `arrivals`, can get one from [`Trips.Find`](trips.md#findctx-request).
