# `reference.Collector`

**Answers:** what does this response mention, and what are the details of each?

Code: [`internal/reference/collector.go`](../../internal/reference/collector.go)
· [Back to overview](README.md)

A response names stops, routes, trips and agencies by ID. Its `references` section
holds the details of each one, once, so that a client can look them up.

`reference.Collector` builds that section. You tell it what the response names as you go,
and call `Build` at the end. It ignores empty IDs, and adding the same thing twice
has no effect.

Make one per response.

## Public methods

### `NewCollector(manager, directions)`

Creates an empty collector. It needs the transit data, and the calculator that says
which way a stop faces.

### `Add(names)`

Adds everything in a [`reference.Names`](#referencenames).
[`Trip.Describe`](trip.md#describectx-parts) returns one with each entry.

### `AddAgency(ids...)`, `AddRoute(ids...)`, `AddTrip(ids...)`

Note that the response names these. The IDs have no agency prefix. Nothing is
loaded yet.

### `AddStop(agencyID, ids...)`

The same for stops, but it also needs the agency whose prefix the response gave
them. Agencies can share a stop, so the stop alone doesn't tell you which prefix
was used.

### `AddSituations(refs...)`

Adds service alerts, each with the ID that the response gave it. They usually come
from [`situation.Alerts`](situation-alerts.md).

### `Build(ctx)`

Loads everything that was added, and returns the finished section. Call it once,
last.

It also adds what those records name in turn, so you don't have to:

```mermaid
flowchart LR
    trip["Trip"] --> route["Route"]
    stop["Stop"] --> route
    stop --> parent["Parent station"]
    route --> agency["Agency"]
```

If a lookup fails, you get both an error and whatever did load. The caller can then
fail the request, or log the error and send the rest. `trip-details` fails it. A
trip whose route can't be found is left out, with a warning in the log.

The section includes the alerts, so no caller has to attach them.

## `reference.Names`

A list of the stops, trips, agencies and alerts that an entry names. It holds plain
IDs, and the agency that each stop is published under. It does nothing by itself, so a package
such as `tripstatus` can return one without knowing how references are built.

## Private helpers

| Name | What it does |
| --- | --- |
| `buildStops(ctx)` | Loads the stops, then their parent stations, then the parents of those, until there are none left. Notes the routes that serve each one |
| `stopModel`, `routeModel`, `tripModel` | Turn a database row into the form the API sends |
| `ordered` | A list of IDs with no repeats, in the order they were added |

## Still to decide

Six tests fail because of `reference.Collector`. Each raises one of these questions:

- Should arrivals include `tripShortName` in trip references? They now do.
- Should a trip with an unknown route be left out? It now is.
- When a lookup fails in `trips-for-route`, should the request fail? It now returns
  a 200 with whatever loaded.
- Are slightly more database queries acceptable? `trip-for-vehicle` makes 20
  against a limit of 19, and arrivals makes 34 against 31.
