# `tripdetails.Assembler`

**Answers:** what does the API say about this trip?

Code: [`internal/tripdetails/tripdetails.go`](../../internal/tripdetails/tripdetails.go)
· [Back to overview](README.md)

The `Assembler` pairs a trip's description with the references it needs. It asks one
question of each object, and does none of the work itself:

1. [`Trips`](trips.md): which trip is this?
2. [`Trip`](trip.md): describe yourself.
3. [`reference.Builder`](references.md#builder): what are the details of everything
   that the description mentions?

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
| `Parts` | Which optional parts of the description the client wants. See [`Describe`](trip.md#describectx-parts) |
| `References` | Whether the client wants references |

## Public methods

### `NewAssembler(manager, references, clock)`

Creates an `Assembler`. It needs the transit data, a
[`reference.Builder`](references.md#builder), and a clock. Tests can pass a fake clock.

### `ForTrip(ctx, query)`

Returns the finished entry for one trip, and the references for what it mentions.

- If `tripstatus` reports `ErrNotFound`, so does this. The handler then needs to know
  only this package. Any other error means something went wrong.
- If the client didn't want references, it returns an empty set of them, not nil.
- If loading a reference fails, the whole request fails.
