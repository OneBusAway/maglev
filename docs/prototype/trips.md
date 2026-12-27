# `tripstatus.Trips`

**Answers:** what does the API say about the trip this request means?

Code: [`tripstatus.go`](../../internal/tripstatus/tripstatus.go) and
[`describe.go`](../../internal/tripstatus/describe.go) in `internal/tripstatus`
· [Back to overview](README.md)

`Trips` is the way into the `tripstatus` package. You ask it about a trip, and it
gives you everything the API says about it. It gets the answer from two objects that
handlers don't use: the [`Trip`](trip.md), for what the timetable says, and the
[`Run`](run.md), for what its bus is doing.

Make one `Trips` per request, and don't share it. It remembers the work done
on each block, so that work happens once per request.

## What you give it

`Request` says which trip, and the moment to see it at. Times are as the client wrote
them, in a [`RequestTime`](request-time.md):

| Field | Meaning |
| --- | --- |
| `AgencyID`, `TripID` | Which trip. The trip ID has no agency prefix |
| `Time` | Optional. The moment to see the trip at; otherwise now |
| `ServiceDate` | Optional. The service day, which the trip must run on. If left out, `Find` works it out |
| `VehicleID` | Optional. The vehicle the client asked for, with its agency prefix |
| `Parts` | Which optional parts the client wants: `Status`, `Schedule`, and `Trip`, which adds the trip itself to the mentions |

## Public methods

### `NewTrips(manager, clock)`

Creates a `Trips` for one request, and connects the private objects
that answer each part of the question.

### `Describe(ctx, request)`

This is the method for handlers. It finds the trip and its run, and returns a
`Description` (a [`reference.Described`](references.md#described)). It holds two things
that are only correct together:

- **`Body`:** the entry. It always has the trip's ID, service date, alerts and
  frequency, and it has the schedule and status if wanted.
- **`Mentions`:** a [`reference.Mentions`](references.md#mentions) holding
  its stops, trips, agency and alerts. It covers only the parts that are in the entry,
  so the references can't disagree with it.

Two rules decide what is left out:

- **No status unless the trip is running.** If nothing is tracking its bus, there is a
  status only when the timetable has the `Trip` running now.
- **A schedule that can't be built is left out,** with a warning in the log. A status
  that can't be built is an error.

```mermaid
flowchart LR
    describe["Describe"] --> trip["Trip"]
    describe --> run["Run"]
    trip -->|"schedule, frequency, alerts"| entry["Entry and mentions"]
    run -->|"status"| entry
```

If there is no trip to describe, the error says why:

| Error | Meaning |
| --- | --- |
| `ErrAgencyNotFound` | There is no such agency |
| `ErrTripNotFound` | The agency has no such trip |
| `ErrNotInService` | The trip exists, but doesn't run on the day given |
| `ErrVehicleNotOnTrip` | The trip exists, but the named vehicle isn't running it |
| Anything else | A lookup failed |

The first four all count as `ErrNotFound`. A caller that doesn't care why there is
nothing to return checks for that one with `errors.Is`.

### `Find(ctx, request)`

This is the method for other transit packages, which need only part of the answer. It
returns the `Trip`, and the `Run` of the bus that serves it. The errors are the same as
for `Describe`, which calls it. In order, it:

1. Looks up the agency and its time zone, and reads the client's times in that zone.
2. Loads the trip and its route.
3. Checks that the route belongs to the agency asked for.
4. Checks that the trip runs on the service day given, or works out the day if none was.
5. If a vehicle was named, checks that it is running this trip.

## Private methods

### `agency(ctx, id)`

Looks up an agency, and returns its ID and time zone as one value, so an agency can't
be paired with another's time zone.

### `runningDay(ctx, trip, vehicleNamed)`

Works out which service day the trip is running on. This isn't always today. A
trip that leaves at 11:50 pm and arrives at 12:30 am belongs to the day it left,
so at 12:10 am the answer is yesterday.

Usually the timetable and calendar decide. If the client named a vehicle, live trip
updates decide instead: today if they show a vehicle on today's run, or else
yesterday if they show one there, or else today.

The rest of the work belongs to private types, such as `blocks` and `vehicles`. The
[overview](README.md#where-to-find-things) says what each one answers.
