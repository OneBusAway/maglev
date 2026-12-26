# The trip-details prototype

These pages describe the code on the `prototype-trip-details` branch: what
changed, how it fits together, and what each method does.

They describe what is **built**. The
[target design](https://github.com/chughes87/maglev/tree/architecture-docs/docs/target)
describes what the finished work would look like. [Differences from the
target](#differences-from-the-target) lists where the two disagree.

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
    finder["tripdetails.Finder"]
    trips["tripstatus.Trips"]
    trip["tripstatus.Trip"]
    refs["reference.Set"]
    alerts["situation.Set"]
    shapes["shapematch.Shape"]
    data["gtfs.Manager and gtfsdb"]

    handler --> finder
    finder --> trips
    finder --> trip
    finder --> refs
    trips --> trip
    trip --> refs
    trip --> alerts
    refs --> alerts
    trip --> shapes
    trip --> data
    refs --> data
    alerts --> data
```

| Type | Its job | Lives for |
| --- | --- | --- |
| [`tripdetails.Finder`](finder.md) | Puts together the whole answer about a trip | The whole server |
| [`tripstatus.Trips`](trips.md) | Finds a trip, and decides which service day it is on | One request |
| [`tripstatus.Trip`](trip.md) | Answers questions about one trip: where is it, how late, what's its timetable | One request |
| [`reference.Set`](reference-set.md) | Collects what the response names, then loads it | One request |
| [`situation.Set`](situation-set.md) | Collects service alerts, and keeps their IDs and records in step | One request |
| [`shapematch.Shape`](shape.md) | The line a trip follows on the map: what is where along it | One request |
| [`utils.RequestTime`](request-time.md) | A time from the client whose time zone isn't known yet | One request |

Go has no classes. The nearest thing is a struct with methods, which is what each
of these is. A name that starts with a capital letter can be used from other
packages; a lowercase name is private to its package.

## What happens in one request

```mermaid
sequenceDiagram
    participant H as Handler
    participant F as Finder
    participant S as Trips
    participant T as Trip
    participant R as reference.Set

    H->>F: ForTrip(query)
    F->>S: Find(request)
    S-->>F: Trip
    F->>T: Situations
    F->>R: AddSituations
    F->>T: Schedule
    F->>T: AddScheduleTo(refs)
    T->>R: AddStop, AddTrip
    F->>T: Status
    F->>T: AddStatusTo(refs)
    T->>R: AddStop, AddTrip
    F->>R: Build
    R-->>F: references
    F-->>H: entry and references
```

1. The handler checks the parameters. A bad one is a 400, and nothing else runs.
2. The `Finder` looks up the agency's time zone, then asks `Trips` for the trip.
3. It asks the `Trip` for each part the client wanted. After each part, the
   `Trip` tells the reference set which stops and trips that part named.
4. The reference set loads all of those together, with the alerts.
5. The handler sends the result, or turns the error into a 404 or a 500.

## Where to find things

New code, written by hand. This is the part to read:

| File | What's in it |
| --- | --- |
| [`restapi/trip_details_handler.go`](../../internal/restapi/trip_details_handler.go) | `tripDetailsHandler` and `parseTripDetails` |
| [`restapi/errors.go`](../../internal/restapi/errors.go) | `lookupErrorResponse`: "not found" becomes a 404, and anything else goes to the existing server-error response |
| [`tripdetails/tripdetails.go`](../../internal/tripdetails/tripdetails.go) | `Finder` |
| [`tripstatus/tripstatus.go`](../../internal/tripstatus/tripstatus.go) | `Trips` |
| [`tripstatus/trip.go`](../../internal/tripstatus/trip.go) | `Trip` |
| [`reference/set.go`](../../internal/reference/set.go) | `reference.Set` |
| [`situation/set.go`](../../internal/situation/set.go) | `situation.Set` |
| [`shapematch/shape.go`](../../internal/shapematch/shape.go) | `Shape` |
| [`utils/request_time.go`](../../internal/utils/request_time.go) | `RequestTime` |

Copied code, about 4,800 lines. Most of its logic is unchanged from `restapi`, and
each file says `PROTOTYPE: copied from` at the top. You can skip it on a first read:

| File | What it works out |
| --- | --- |
| `tripstatus/vehicle.go` | Which bus is running the trip, and whether its data is too old to use |
| `tripstatus/deviation.go` | How early or late the bus is |
| `tripstatus/block.go` | Where the timetable puts the bus in its block (the run of trips one bus does in a row) |
| `tripstatus/status.go` | The status itself, built from the three above |
| `tripstatus/status_stops.go` | The closest stop and the next stop |
| `tripstatus/schedule.go` | The timetable, and the trips before and after this one |
| `tripstatus/service_days.go` | Which service day a trip is running on |
| `shapematch/{stops,stop_groups,distances}.go` | How far along the shape each stop is |

Two things in the copied code did change. The geometry moved to
[`Shape`](shape.md). And the status and schedule now keep the plain ID of each stop
and trip they name, so nothing has to split a published ID to get it back.

## What didn't change

- **The originals are still in `restapi`.** Other endpoints use them, so the
  logic exists twice for now. A fix to one copy has to be made in the other. The
  originals can go once every endpoint has moved.
- **Only `trip-details` uses `Finder`, `Trips` and `Trip`.** `reference.Set`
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
- **`restapi` tests:** six fail because of open questions about
  [`reference.Set`](reference-set.md#still-to-decide). Two more,
  `TestTripDetailsQueryBudget/long_block` and
  `TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter`, fail only when
  run together with certain other tests. They did so before the boundary changes
  too, and the cause isn't known.
- **New tests:** `Shape`, and the underscore and service-day rules in `Finder`.
  `Trips` and `Trip` have none of their own.
- **Not done:** the race detector wasn't run.

It isn't ready to merge.

## Differences from the target

Building it showed five places where the target design is wrong:

| The target says | The prototype needed |
| --- | --- |
| `Find` has one "nothing here" error | Three: no such trip, not running that day, and the vehicle isn't on this trip |
| Nothing about checking the calendar | `Find` checks it, for the rule that a wrong service date is a 404 |
| `Situations` can return an error | It can't fail, so it returns none |
| Callers attach alerts to the references themselves | `reference.Set` does it, so that no caller can forget |
| `VehicleID()` takes no context | It will need one, because it has to look things up (not built yet) |

Not built yet:

- On `Finder`: `ForVehicle`, `ForRoute`, `ForLocation`.
- On `Trips` and `Trip`: `OnRoute`, `InBounds`, `LocateVehicle`, `AtStop`,
  `Canceled`, `VehicleID`.
- Loading many trips at once, which the list endpoints need. This is the riskiest
  part of the design and nothing here tests it.
