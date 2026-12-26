# The trip-details prototype

These pages describe the code on the `prototype-trip-details` branch: what
changed, how it fits together, and what each method does.

They describe what is **built**. The
[target design](https://github.com/chughes87/maglev/tree/architecture-docs/docs/target)
describes what the finished work would look like. [Compared with the
target](#compared-with-the-target) lists what isn't built yet.

## The change in short

`trip-details` is the endpoint that answers "tell me about this trip". Its
handler used to do everything: read the request, look up the trip, choose the
service day, find the bus, work out how late it is, collect references and write
the response.

Now the handler only deals with HTTP. It reads the request, asks one question,
and sends the answer:

```go
request, ok := api.parseTripDetails(w, r)
// ...
entry, mentions, err := tripstatus.NewTrips(api.GtfsManager, api.Clock).Describe(r.Context(), request)
// ...
api.sendEntry(w, r, entry, mentions)
```

The rest moved into packages that know nothing about HTTP. Clients should see no
difference: see [How it was checked](#how-it-was-checked).

## The parts

An arrow means "uses".

```mermaid
flowchart TB
    handler["tripDetailsHandler"]
    send["sendEntry"]
    trips["tripstatus.Trips"]
    trip["tripstatus.Trip"]
    run["tripstatus.Run"]
    refs["reference.Builder"]
    mentions["reference.Mentions"]
    alerts["situation.Alerts"]
    shapes["shapematch.Shape"]
    data["gtfs.Manager and gtfsdb"]

    handler --> trips
    handler --> send
    send --> refs
    trips --> trip
    trips --> run
    trips --> mentions
    run --> trip
    refs --> mentions
    trip --> alerts
    refs --> alerts
    trip --> shapes
    run --> shapes
    trip --> data
    run --> data
    refs --> data
    alerts --> data
```

| Type | Its job | Lives for |
| --- | --- | --- |
| [`tripstatus.Trips`](trips.md) | Answers the handler: finds the trip asked about, and returns its description | One request |
| [`tripstatus.Trip`](trip.md) | What the timetable says about one trip on one day: its stops, times, frequency and alerts | One request |
| [`tripstatus.Run`](run.md) | One bus working through its block: where it is, how late, and which trip it is on now | One request |
| [`reference.Mentions`](references.md#mentions) | Records what a response mentions | One request |
| [`reference.Builder`](references.md#builder) | Loads the details of everything mentioned | The whole server |
| [`situation.Alerts`](situation-alerts.md) | A list of service alerts, each with the ID it is published under | One request |
| [`shapematch.Shape`](shape.md) | The line a trip follows on the map: what is where along it | One request |
| [`utils.RequestTime`](request-time.md) | A time from the client whose time zone isn't known yet | One request |

Go has no classes. The nearest thing is a struct with methods, which is what each
of these is. A name that starts with a capital letter can be used from other
packages; a lowercase name is private to its package.

## What happens in one request

```mermaid
sequenceDiagram
    participant H as Handler
    participant S as Trips
    participant E as sendEntry
    participant R as reference.Builder

    H->>S: Describe(request)
    S-->>H: entry and mentions
    H->>E: entry and mentions
    E->>R: Build(mentions)
    R-->>E: references
    E-->>H: response sent
```

1. The handler checks the parameters. A bad one is a 400, and nothing else runs.
2. It asks `Trips` to describe the trip. `Trips` looks up the agency's time zone, reads
   the client's times in it, works out the service day, and finds the trip and its
   bus. The answer is a finished entry, with a list of everything that the entry mentions.
3. An error becomes a 404 or a 500.
4. Otherwise the handler passes the answer to `sendEntry`. If the client wants
   references, that builds them from the mentions. Then it sends the response.

**Why references are built last, and not by the trip.** They belong to the whole
response. A list of trips has one `references` section, and its trips share stops and
routes, so each trip only says what it mentions. `sendEntry` isn't specific to trips:
any endpoint that returns an entry and its mentions can use it.

## Where to find things

New code, written by hand. This is the part to read:

| File | What's in it |
| --- | --- |
| [`restapi/trip_details_handler.go`](../../internal/restapi/trip_details_handler.go) | `tripDetailsHandler` and `parseTripDetails` |
| [`restapi/errors.go`](../../internal/restapi/errors.go) | `lookupErrorResponse`: "not found" becomes a 404, and anything else goes to the existing server-error response |
| [`restapi/`](../../internal/restapi) | `sendEntry`: builds the references and sends the response |
| [`tripstatus/tripstatus.go`](../../internal/tripstatus/tripstatus.go) | `Trips` |
| [`tripstatus/trip.go`](../../internal/tripstatus/trip.go) | `Trip` |
| `tripstatus/run.go` | `Run` |
| [`reference/`](../../internal/reference) | `reference.Mentions` and `reference.Builder.Build` |
| [`situation/alerts.go`](../../internal/situation/alerts.go) | `situation.Alerts` |
| [`shapematch/shape.go`](../../internal/shapematch/shape.go) | `Shape` |
| [`utils/request_time.go`](../../internal/utils/request_time.go) | `RequestTime` |

Copied code, about 4,800 lines. Most of its logic is unchanged from `restapi`, and
each file says `PROTOTYPE: copied from` at the top. You can skip it on a first read:

| File | What it works out |
| --- | --- |
| `tripstatus/service_days.go` | `serviceDays`: which service day a trip is running on |
| `tripstatus/timetable.go`, `schedule.go` | `timetable`: a trip's stops, shape and frequencies, and the trips before and after it |
| `tripstatus/block.go` | `blocks`: where the timetable puts the bus in its block (the run of trips one bus does in a row) |
| `tripstatus/trip_updates.go` | `tripUpdates`: which live updates belong to which bus, and whether they are too old to use |
| `tripstatus/deviation.go` | `deviations`: how early or late the bus is |
| `tripstatus/vehicle.go` | `vehicles`: which bus is running the trip |
| `tripstatus/status.go`, `status_stops.go`, `vehicle_status.go` | `statusBuilder`: the status itself, built from the others |
| `shapematch/{stops,stop_groups,distances}.go` | How far along the shape each stop is |

Three things in the copied code did change. The geometry moved to
[`Shape`](shape.md). The functions were methods of one large type, and now
belong to the private types named in the table. And the status and schedule now
keep the plain ID of each stop and trip they name, so nothing has to split a
published ID to get it back.

The private types use each other in one direction only. `NewTrips` creates and
connects them:

```mermaid
flowchart TB
    trips["Trips"] --> days["serviceDays"]
    trips --> vehicles
    trips --> trip["Trip"]
    trips --> run["Run"]
    trip --> days
    trip --> timetable
    run --> vehicles
    run --> statuses["statusBuilder"]
    vehicles --> updates["tripUpdates"]
    vehicles --> deviations
    vehicles --> blocks
    vehicles --> timetable
    statuses --> updates
    statuses --> deviations
    statuses --> blocks
    statuses --> timetable
    updates --> blocks
    blocks --> timetable
```

## What didn't change

- **The originals are still in `restapi`.** Other endpoints use them, so the
  logic exists twice for now. A fix to one copy has to be made in the other. The
  originals can go once every endpoint has moved.
- **Only `trip-details` uses `Trips`, `Trip` and `Run`.** `reference.Mentions`
  came from the branch below this one, `prototype-reference-set`. Six other
  endpoints use it, straight from their handlers.

- **Agency IDs with an underscore still don't work in requests.** The handler
  splits the ID in the URL at its first underscore, so such a request is a 404. The
  packages behind it handle those IDs correctly.

## How it was checked

- **Old against new, first version:** 3,457 `trip-details` requests over four test
  feeds. Every status code matched. 3,410 responses were identical, and the other
  47 differed only in the order of `references.stops`.
- **Before and after the boundary changes:** 3,609 requests to six endpoints, with
  service alerts added to the feeds. Every response was identical.
- **Before and after splitting up `Trips`:** 1,600 `trip-details` requests, half with
  live vehicles and trip updates added. Every response and query count was identical.
  The same requests were identical again after `Finder` became `Assembler`.
- **`restapi` tests:** six fail because of open questions about
  [how references are built](references.md#still-to-decide). Two more,
  `TestTripDetailsQueryBudget/long_block` and
  `TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter`, fail only when
  run together with certain other tests. They did so before the boundary changes
  too, and the cause isn't known.
- **New tests:** `Shape`, and the underscore and service-day rules of `trip-details`.
  `Trips` and `Trip` have none of their own.
  The request tests in `restapi` cover them for now. Unit tests come once the
  structure settles.
- **Race detector:** clean on the tests of `tripdetails`, `reference`, `situation` and
  `shapematch`. It wasn't run on the `restapi` tests.

It isn't ready to merge.

## Compared with the target

The target design matches what is built here. Its design review lists
[what the prototype changed](https://github.com/chughes87/maglev/blob/architecture-docs/docs/target/design-review.md#what-the-prototype-changed).

Not built yet:

- `sendList`, which is `sendEntry` for a list. It merges the mentions of every entry.
- On `Trips`: `OnRoute`, `InBounds`, `LocateVehicle`.
- On `Run`: `AtStop` and `Canceled`, which arrivals need.
- Loading many trips at once, which the list endpoints need. This is the riskiest
  part of the design and nothing here tests it.
