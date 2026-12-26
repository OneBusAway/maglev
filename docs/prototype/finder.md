# `tripdetails.Finder`

**Answers:** what does the API say about this trip?

Code: [`internal/tripdetails/tripdetails.go`](../../internal/tripdetails/tripdetails.go)
· [Back to overview](README.md)

The `Finder` puts the answer together. It doesn't work out where a bus is; it asks
a [`Trip`](trip.md) for that. It decides which parts to include, what counts as
"not found", and which references go with the answer.

There is one `Finder` for the whole server, created in `NewRestAPI`. It remembers
nothing between calls, so many requests can use it at once.

## What you give it

`TripQuery` describes the question:

| Field | Meaning |
| --- | --- |
| `AgencyID`, `TripID` | Which trip. The trip ID has no agency prefix |
| `VehicleID` | Optional. If given, this vehicle must be running the trip. Unlike `TripID`, it keeps its agency prefix |
| `ServiceDate` | Optional. Which day's run of the trip |
| `Time` | Optional. The moment to describe; otherwise now |
| `Include` | Which optional parts the client wants: `Status`, `Schedule`, `Trip`, `References` |

`Include.Trip` controls whether the trip's own record is added to the references.

## Public methods

### `NewFinder(manager, directions, clock)`

Creates a `Finder`. It needs the transit data, the calculator that says which way
a stop faces, and a clock. Tests can pass a fake clock.

### `ForTrip(ctx, query)`

Returns the finished entry for one trip, and the references for what it names.

- If there is no such trip, or it isn't running as asked, the error is
  `ErrNotFound`. Any other error means something went wrong.
- If the client didn't want references, it returns an empty set of them, not nil.
- If loading a reference fails, the whole request fails.

## Private methods

### `find(ctx, query)`

Finds the trip. It turns the client's times into real times, now that the
agency's time zone is known, then calls [`Trips.Find`](trips.md#findctx-request).

It returns `ErrNotFound` when:

- the trip doesn't exist, or belongs to another agency
- the client named a vehicle that isn't on the trip
- the client named a service date the trip doesn't run on

`Trips.Find` applies all three rules. This method only turns its errors into
`ErrNotFound`.

### `location(ctx, agencyID)`

Looks up the agency's time zone. An unknown agency is `ErrNotFound`.

### `tripEntry(ctx, trip, include, refs)`

Fills in the entry: the ID, service date, alerts and frequency always, and the
schedule and status if wanted. As it adds the schedule and the status, it has the
trip record what they name in `refs`.

The two parts treat failure differently. A schedule that can't be built is left
out, with a warning in the log. A status that can't be built fails the request.
The endpoint already worked this way, so the prototype keeps it.

### `publishedStatus(ctx, trip)`

Decides whether there is a status worth sending. If a bus is being tracked, yes.
If not, the status is sent only when the timetable says the trip should be running
now. Otherwise it returns nil and the response has no status.
