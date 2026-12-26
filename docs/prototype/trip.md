# `tripstatus.Trip`

**Answers:** what do we know about this trip?

Code: [`internal/tripstatus/trip.go`](../../internal/tripstatus/trip.go)
· [Back to overview](README.md)

A `Trip` is one trip, on one service day, seen at one moment. Only `tripstatus` uses
it: [`Trips.Describe`](trips.md#describectx-request) finds one and asks it for each
part of the entry.

It is a type of its own because arrivals will need part of its work without the rest.
Every arrival needs a quick prediction, but only the ones that are kept need a full
status.

## What it works out

Each answer is worked out when first needed and then remembered, because one part can
need another's.

| Name | The question it answers |
| --- | --- |
| `status` | Where is the bus, how early or late is it, and what are its closest and next stops? If the client named a vehicle, it uses that one |
| `scheduledNow` | Does the timetable have the trip running at this moment? It ignores live data |
| `schedule` | When does it reach each stop, and which trips come before and after it in the block? |
| `frequency` | If it runs "every 10 minutes", which time window applies? Nil for an ordinary trip |
| `alerts` | Which alerts are about the trip, its route or its agency? See [`situation.Alerts`](situation-alerts.md) |
| `serviceStart` | When does its service day start? Noon minus 12 hours, which is midnight except on days when the clocks change |
