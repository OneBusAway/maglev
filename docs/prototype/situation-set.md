# `situation.Set`

**Answers:** which service alerts apply, and what do they say?

Code: [`internal/situation/set.go`](../../internal/situation/set.go)
· [Back to overview](README.md)

The API calls a service alert a "situation". Each one shows up in a response twice:
its ID in the entry's `situationIds`, and its full text in `references.situations`.
If those two disagree, the client has an ID that leads nowhere.

`situation.Set` prevents that, because both lists come from the same set. It keeps
alerts in the order they were added, with no repeats.

## Public methods

### `NewSet(manager)`

Creates an empty set.

### `ForTrip(manager, tripID, routeID, agencyID)`

Creates a set holding the alerts for a trip, its route and its agency. This is
where the rule for which alerts belong to a trip lives. Alerts that are only about
one of its stops aren't included. [`Trip.Situations`](trip.md#situationsctx) calls
it.

### `Add(alerts)`

Adds alerts from the live feed. It returns the IDs of the alerts you passed,
including any that the set already had, because the entry you're building still
needs to list them. An alert with no ID is ignored.

### `Merge(other)`

Adds everything from another set, and returns that set's IDs. This is for an entry
whose alerts come from two places, such as an arrival, which has its trip's alerts
and its stop's. Nothing calls it yet.

### `IDs()`

Every alert's ID, for `situationIds`. If there are none, it is an empty list, not
nil.

### `Refs()`

Every alert paired with its ID, in the same order as `IDs()`. Pass these to
[`reference.Set`](reference-set.md), which publishes the full records.

`IDs` and `Refs` work on a nil set too, and treat it as empty.

## Private helper

| Name | What it does |
| --- | --- |
| `add(refs)` | Does the work for `Add` and `Merge`: skips alerts already in the set, and returns the IDs |

## Older code beside it

The package also has `Collector` and a few functions such as `RefsFromAlerts`,
from the `extract-situation` branch. `Collector` does nearly the same job, and
other endpoints still use it. In the finished design, `Set` replaces it.
