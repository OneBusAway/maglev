# `reference.Mentions` and `reference.Builder`

**Answers:** what does this response mention, and what are the details of each?

Code: [`mentions.go`](../../internal/reference/mentions.go) and
[`build.go`](../../internal/reference/build.go) in `internal/reference` · [Back to overview](README.md)

A response mentions stops, routes, trips and agencies by ID. Its `references` section
holds the details of each one, once, so that a client can look them up.

Two types share the work:

| Type | Its job | Lives for |
| --- | --- | --- |
| `Mentions` | Records what a response mentions. It never touches the database | One response |
| `Builder` | Loads the details of those mentions, and builds the section | The whole server |

They are separate so that a package such as `tripstatus` can say what it mentions
without knowing how references are loaded.

## `Mentions`

An empty `Mentions` is ready to use. It ignores empty IDs, and adding the same thing
twice has no effect.

### `AddAgency(ids...)`, `AddRoute(ids...)`, `AddTrip(ids...)`

Note that the response mentions these. The IDs have no agency prefix, because a
published ID, `{agency}_{id}`, can't be split reliably: an agency's own ID can contain
an underscore.

### `AddStop(agencyID, ids...)`

The same for stops, but it also needs the agency whose prefix the response gave
them. Agencies can share a stop, so the stop alone doesn't tell you which prefix
was used.

### `AddSituations(refs...)`

Adds service alerts, each with the ID that the response gave it. They usually come
from [`situation.Alerts`](situation-alerts.md).

### `Merge(other)`

Adds everything in another `Mentions`. A list needs this, because each entry
has mentions of its own but the response has one `references` section.

## `Described`

An answer (`Body`) with its `Mentions`. The mentions cover just what is in the body, so
the two are only correct together. `Described[T]` works for any kind of body: a single
trip now, and a list later.

## `Builder`

There is one for the whole server. It remembers nothing between calls, so many
requests can use it at once.

### `NewBuilder(manager, directions)`

Creates a builder. It needs the transit data, and the calculator that says which way a
stop faces.

### `Build(ctx, mentions)`

Loads everything in `mentions`, and returns the finished section. It doesn't change
`mentions`.

It also adds what those records mention in turn, so you don't have to:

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

### Older methods

`Builder` also has methods that build stops, routes and agencies separately, such as
`BuildRouteReferences`. Endpoints that haven't moved still use them. They go away once
those have.

## Private helpers

| Name | What it does |
| --- | --- |
| `buildStops` | Loads the stops, then their parent stations, then the parents of those, until there are none left. Notes the routes that serve each one |
| `stopModel`, `routeModel`, `tripModel` | Turn a database row into the form the API sends |
| `ordered` | A list of IDs with no repeats, in the order they were added |

## Still to decide

Six tests fail because of how references are now built. Each raises one of these questions:

- Should arrivals include `tripShortName` in trip references? They now do.
- Should a trip with an unknown route be left out? It now is.
- When a lookup fails in `trips-for-route`, should the request fail? It now returns
  a 200 with whatever loaded.
- Are slightly more database queries acceptable? `trip-for-vehicle` makes 20
  against a limit of 19, and arrivals makes 34 against 31.
