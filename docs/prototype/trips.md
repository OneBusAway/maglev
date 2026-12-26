# `tripstatus.Trips`

**Answers:** which trip does this request mean, and on which day?

Code: [`internal/tripstatus/tripstatus.go`](../../internal/tripstatus/tripstatus.go)
· [Back to overview](README.md)

`Trips` is the way into the `tripstatus` package. You ask it for a trip, and it
gives you a [`Trip`](trip.md) that you can ask questions.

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

## Public methods

### `NewTrips(manager, clock)`

Creates a `Trips` for one request, and connects the private objects
that answer each part of the question.

### `Find(ctx, request)`

Finds one trip. In order, it:

1. Looks up the agency and its time zone, and reads the client's times in that zone.
2. Loads the trip and its route.
3. Checks that the route belongs to the agency asked for.
4. Checks that the trip runs on the service day given, or works out the day if none was.
5. If a vehicle was named, checks that it is running this trip.

| Error | Meaning |
| --- | --- |
| `ErrAgencyNotFound` | There is no such agency |
| `ErrTripNotFound` | The agency has no such trip |
| `ErrNotInService` | The trip exists, but doesn't run on the day given |
| `ErrVehicleNotOnTrip` | The trip exists, but the named vehicle isn't running it |
| Anything else | A lookup failed |

The first four all count as `ErrNotFound`. A caller that doesn't care why there is
nothing to return checks for that one with `errors.Is`.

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
