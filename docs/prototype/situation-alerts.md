# `situation.Alerts`

**Answers:** which service alerts apply?

Code: [`internal/situation/alerts.go`](../../internal/situation/alerts.go)
· [Back to overview](README.md)

The API calls a service alert a "situation". Each one shows up in a response twice:
its ID in the entry's `situationIds`, and its full text in `references.situations`.
If those two disagree, the client has an ID that leads nowhere.

`Alerts` is a list of alerts, each paired with the ID it is published under. Use the
same list for both places, and they can't disagree:

```go
alerts := trip.Situations(ctx)
entry.SituationIDs = alerts.IDs()
refs.AddSituations(alerts...)
```

Here `refs` is the response's [`reference.Collector`](reference-collector.md), which
publishes the full text.

It is a plain Go list (a "slice"), so you can loop over it or take its length. It
holds nothing but the alerts.

## Creating one

### `ForTrip(manager, tripID, routeID, agencyID)`

Returns the alerts for a trip, its route and its agency, with no repeats. This is
where the rule for which alerts belong to a trip lives. Alerts that are only about
one of its stops aren't included. [`Trip.Situations`](trip.md#situationsctx) calls
it.

## Method

### `IDs()`

Every alert's ID, for `situationIds`. If there are none, it is an empty list, not
nil, so the JSON is `[]`.

## Older code beside it

The package also has `Collector` and a few functions such as `RefsFromAlerts`, from
the `extract-situation` branch. Other endpoints still use `Collector`. It goes away
once they have moved, so don't confuse it with `reference.Collector`.
