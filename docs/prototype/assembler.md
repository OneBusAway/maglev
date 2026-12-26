# `tripdetails.Assembler`

**Answers:** what does the API say about this trip?

Code: [`internal/tripdetails/tripdetails.go`](../../internal/tripdetails/tripdetails.go)
· [Back to overview](README.md)

The `Assembler` puts the answer together. It gets a [`Trip`](trip.md) from
[`Trips`](trips.md), asks it for each part the client wanted, and passes what each
part names to a [`reference.Collector`](reference-collector.md).

It knows only about the response: which parts to include, what to do when one can't be
built, and how the entry and references fit together. Finding the trip, reading the
client's times and deciding whether the trip is running all belong to `tripstatus`.

There is one `Assembler` for the whole server, created in `NewRestAPI`. It remembers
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

### `NewAssembler(manager, directions, clock)`

Creates an `Assembler`. It needs the transit data, the calculator that says which way
a stop faces, and a clock. Tests can pass a fake clock.

### `ForTrip(ctx, query)`

Returns the finished entry for one trip, and the references for what it names.

- If `tripstatus` reports `ErrNotFound`, so does this. The handler then needs to know
  only this package. Any other error means something went wrong.
- If the client didn't want references, it returns an empty set of them, not nil.
- If loading a reference fails, the whole request fails.

## Private methods

### `tripEntry(ctx, trip, include, refs)`

Fills in the entry: the ID, service date, alerts and frequency always, and the
schedule and status if wanted. Each of those two comes with a list of what it names,
which goes straight to `refs`.

The two parts treat failure differently. A schedule that can't be built is left
out, with a warning in the log. A status that can't be built fails the request.
Other endpoints treat them differently again, so the choice is made here and not in
`tripstatus`.
