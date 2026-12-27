# The trip-details prototype

These pages describe the code on the `prototype-trip-details` branch: what
changed, how it fits together, and what each method does.

They describe what is built, apart from two fixes: see [Still to
fix](#still-to-fix). The
[target design](https://github.com/chughes87/maglev/tree/architecture-docs/docs/target)
covers the endpoints that come after this one.

## The change in short

`trip-details` is the endpoint that answers "tell me about this trip". Its
handler used to do everything: read the request, look up the trip, choose the
service day, find the bus, work out how late it is, collect references and write
the response.

Now the handler only says which functions to use:

```go
func (api *RestAPI) tripDetailsHandler(w http.ResponseWriter, r *http.Request) {
	respondWithReferences(api, w, r, api.parseTripDetails, api.trips().Describe, api.entryResponse)
}
```

`respondWithReferences` is the pattern that these endpoints share: read the request, ask
one question, build the references, send the response. `api.trips()` makes a new `Trips`
for the request. The rest moved into packages that know nothing about HTTP. Clients
should see no difference: see [How it was checked](#how-it-was-checked).

## The parts

An arrow means "uses".

```mermaid
flowchart TB
    handler["tripDetailsHandler"]
    respond["respondWithReferences"]
    trips["tripstatus.Trips"]
    trip["tripstatus.Trip"]
    run["tripstatus.Run"]
    refs["reference.Builder"]
    mentions["reference.Mentions"]
    alerts["situation.Alerts"]
    shapes["shapematch.Shape"]
    data["gtfs.Manager and gtfsdb"]

    handler --> respond
    respond --> trips
    respond --> refs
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
    participant H as respondWithReferences
    participant P as parseTripDetails
    participant S as Trips
    participant R as reference.Builder

    H->>P: request
    P-->>H: question
    H->>S: Describe(question)
    S-->>H: entry and mentions
    H->>R: Build(mentions)
    R-->>H: references
    H->>H: send the response
```

1. `parseTripDetails` checks the parameters. A bad one is a 400, and nothing else runs.
2. `Trips` describes the trip. It looks up the agency's time zone, reads the client's
   times in it, works out the service day, and finds the trip and its run. The answer is
   a finished entry, with a list of everything that the entry mentions. If there is no
   answer, the response is a 404 or a 500.
3. If the client wants references, they are built from the mentions.
4. `entryResponse` puts the entry and references in the response, and it is sent.

**Why references are built last, and not by the trip.** They belong to the whole
response. A list of trips has one `references` section, and its trips share stops and
routes, so each trip only says what it mentions.

**`respondWithReferences` has no options.** An endpoint that doesn't fit calls the steps
itself: `buildReferences`, then `sendResponse`.

## Rules

These hold for all the new code. The copied code still breaks 3 and 4 in places: see
[Still to fix](#still-to-fix).

1. **Handlers use `Describe`. Transit packages can also use `Find`, `Trip` and `Run`.**
   Arrivals needs a quick prediction for every bus, and a full status only for a few.
2. **Only `timetable` reads the static feed inside `tripstatus`.** Loading many trips at
   once then has one place to go.
3. **A lookup that can fail returns an error.** "There is no bus" and "the database
   failed" must not look the same, or a failure becomes a 404.
4. **A service day is always a `servicedate.Date`.** A midnight timestamp is wrong on
   days when the clocks skip midnight.
5. **An entry and its mentions are made together,** and travel together.
6. **`Describe` turns on the read memo.** The memo remembers database rows for one
   request, so that finding a trip and working out its status don't read them twice.
   The handler doesn't need to know about it. If the caller turned one on already,
   `Describe` uses that one.

## Where to find things

New code, written by hand. This is the part to read:

| File | What's in it |
| --- | --- |
| [`restapi/trip_details_handler.go`](../../internal/restapi/trip_details_handler.go) | `tripDetailsHandler` and `parseTripDetails` |
| [`restapi/errors.go`](../../internal/restapi/errors.go) | `lookupErrorResponse`: "not found" becomes a 404, and anything else goes to the existing server-error response |
| [`restapi/respond.go`](../../internal/restapi/respond.go) | `respondWithReferences`, and the steps it is made from: `buildReferences` and `entryResponse` |
| [`restapi/rest_api.go`](../../internal/restapi/rest_api.go) | `trips`: makes a `Trips` for one request |
| [`tripstatus/tripstatus.go`](../../internal/tripstatus/tripstatus.go) | `Trips` and `Trips.Find` |
| [`tripstatus/describe.go`](../../internal/tripstatus/describe.go) | `Trips.Describe` and `Description` |
| [`tripstatus/trip.go`](../../internal/tripstatus/trip.go) | `Trip` |
| [`tripstatus/run.go`](../../internal/tripstatus/run.go) | `Run` |
| [`tripstatus/static_feed.go`](../../internal/tripstatus/static_feed.go) | The reads of the static feed that the other types make through `timetable` |
| [`reference/described.go`](../../internal/reference/described.go) | `reference.Described`: an answer and what it mentions, kept together |
| [`reference/mentions.go`](../../internal/reference/mentions.go), [`build.go`](../../internal/reference/build.go) | `reference.Mentions` and `reference.Builder.Build` |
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
    trips --> timetable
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
    updates --> timetable
    blocks --> timetable
    deviations --> timetable
    days --> timetable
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

## Still to fix

Both of these bugs are also in the original code. Fixing them changes responses in
rare cases, so each needs a commit of its own and a test that fails without it:

1. **Some failed lookups look like "nothing found".** The vehicle and block lookups
   don't return errors, so a database failure can become a 404 or a missing status. It
   should be a 500.
2. **Some service days are still midnight timestamps.** On days when the clocks skip
   midnight, some times in the response are a day out. The copied code should use
   `servicedate.Date` throughout.

## How it was checked

- **Old against new, first version:** 3,457 `trip-details` requests over four test
  feeds. Every status code matched. 3,410 responses were identical, and the other
  47 differed only in the order of `references.stops`.
- **Before and after the boundary changes:** 3,609 requests to six endpoints, with
  service alerts added to the feeds. Every response was identical.
- **Before and after splitting up `Trips`:** 1,600 `trip-details` requests, half with
  live vehicles and trip updates added. Every response and query count was identical.
- **Before and after building the current design:** the same 1,600 requests, after each
  step. Every response was identical, none made more queries, and 214 made fewer.
- **Before and after `respondWithReferences`:** 1,828 requests, including bad parameters,
  unknown trips and `includeReferences=false`. Every response, status code and query
  count was identical.
- **`restapi` tests:** six fail because of open questions about
  [how references are built](references.md#still-to-decide). Two more,
  `TestTripDetailsQueryBudget/long_block` and
  `TestTripsForLocationHandler_ScheduledTripsHonorTimeParameter`, fail only when
  run together with certain other tests. They did so before the boundary changes
  too, and the cause isn't known.
- **New tests:** `Shape`, and the underscore and service-day rules of `trip-details`.
  `Trip` and `Run` have none of their own.
  The request tests in `restapi` cover them for now. Unit tests come once the
  structure settles.
- **Race detector:** clean on the tests of `tripstatus`, `reference`, `situation` and
  `shapematch`. It wasn't run on the `restapi` tests.

It isn't ready to merge.

## Compared with the target

The target design matches what is built here. Its design review lists
[what the prototype changed](https://github.com/chughes87/maglev/blob/architecture-docs/docs/target/design-review.md#what-the-prototype-changed)
and [what a closer look changed](https://github.com/chughes87/maglev/blob/architecture-docs/docs/target/design-review.md#what-a-closer-look-changed).

Needed by later endpoints, and not part of this one:

- `listResponse`, which is `entryResponse` for a list.
- On `Trips`: `DescribeVehicle`, `DescribeRoute` and `DescribeLocation`.
- On `Run`: `AtStop`, `Canceled` and `VehicleID`, which arrivals need.
- Sharing one `Run` between the trips of a block, so a list works each bus out once.
- Loading many trips at once, which the list endpoints need. This is the riskiest
  part of the design and nothing here tests it.
