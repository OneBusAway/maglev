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
query, ok := api.parseTripDetails(w, r)
// ...
trip, references, err := api.TripDetails.ForTrip(r.Context(), query)
// ...
api.sendResponse(w, r, models.NewEntryResponse(trip, *references, api.Clock))
```

The rest moved into packages that know nothing about HTTP. Clients should see no
difference: see [How it was checked](#how-it-was-checked).

## The parts

An arrow means "uses".

```mermaid
flowchart TB
    handler["tripDetailsHandler"]
    assembler["tripdetails.Assembler"]
    trips["tripstatus.Trips"]
    trip["tripstatus.Trip"]
    refs["reference.Collector"]
    names["reference.Names"]
    alerts["situation.Alerts"]
    shapes["shapematch.Shape"]
    data["gtfs.Manager and gtfsdb"]

    handler --> assembler
    assembler --> trips
    assembler --> trip
    assembler --> refs
    trips --> trip
    trip --> names
    refs --> names
    trip --> alerts
    refs --> alerts
    trip --> shapes
    trip --> data
    refs --> data
    alerts --> data
```

| Type | Its job | Lives for |
| --- | --- | --- |
| [`tripdetails.Assembler`](assembler.md) | Puts together the whole answer about a trip | The whole server |
| [`tripstatus.Trips`](trips.md) | Finds a trip, and decides which service day it is on | One request |
| [`tripstatus.Trip`](trip.md) | Answers questions about one trip: where is it, how late, what's its timetable | One request |
| [`reference.Collector`](reference-collector.md) | Collects what the response names, then loads it | One request |
| [`reference.Names`](reference-collector.md#referencenames) | Lists the stops and trips that part of a response names | One request |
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
    participant A as Assembler
    participant S as Trips
    participant T as Trip
    participant R as reference.Collector

    H->>A: ForTrip(query)
    A->>S: Find(request)
    S-->>A: Trip
    A->>T: Situations
    A->>R: AddSituations
    A->>T: Schedule
    T-->>A: schedule, and what it names
    A->>R: Add(names)
    A->>T: StatusIfRunning
    T-->>A: status, and what it names
    A->>R: Add(names)
    A->>R: Build
    R-->>A: references
    A-->>H: entry and references
```

1. The handler checks the parameters. A bad one is a 400, and nothing else runs.
2. The `Assembler` asks `Trips` for the trip. `Trips` looks up the agency's time zone,
   reads the client's times in it, and works out the service day.
3. It asks the `Trip` for each part the client wanted. Each part comes with a list of
   the stops and trips it names, which the `Assembler` gives to the reference collector.
4. The reference collector loads all of those together, with the alerts.
5. The handler sends the result, or turns the error into a 404 or a 500.

## Where to find things

New code, written by hand. This is the part to read:

| File | What's in it |
| --- | --- |
| [`restapi/trip_details_handler.go`](../../internal/restapi/trip_details_handler.go) | `tripDetailsHandler` and `parseTripDetails` |
| [`restapi/errors.go`](../../internal/restapi/errors.go) | `lookupErrorResponse`: "not found" becomes a 404, and anything else goes to the existing server-error response |
| [`tripdetails/tripdetails.go`](../../internal/tripdetails/tripdetails.go) | `Assembler` |
| [`tripstatus/tripstatus.go`](../../internal/tripstatus/tripstatus.go) | `Trips` |
| [`tripstatus/trip.go`](../../internal/tripstatus/trip.go) | `Trip` |
| [`reference/collector.go`](../../internal/reference/collector.go) | `reference.Collector` |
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
    trips["Trips and Trip"] --> days["serviceDays"]
    trips --> vehicles
    trips --> statuses["statusBuilder"]
    trips --> timetable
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
- **Only `trip-details` uses `Assembler`, `Trips` and `Trip`.** `reference.Collector`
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
  [`reference.Collector`](reference-collector.md#still-to-decide). Two more,
  `TestTripDetailsQueryBudget/long_block` and
  `TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter`, fail only when
  run together with certain other tests. They did so before the boundary changes
  too, and the cause isn't known.
- **New tests:** `Shape`, and the underscore and service-day rules in `Assembler`.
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

- On `Assembler`: `ForVehicle`, `ForRoute`, `ForLocation`.
- On `Trips` and `Trip`: `OnRoute`, `InBounds`, `LocateVehicle`, `AtStop`,
  `Canceled`, `VehicleID`.
- Loading many trips at once, which the list endpoints need. This is the riskiest
  part of the design and nothing here tests it.
