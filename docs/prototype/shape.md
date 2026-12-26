# `shapematch.Shape`

**Answers:** what is where along the line that a trip follows?

Code: [`internal/shapematch/shape.go`](../../internal/shapematch/shape.go)
· [Back to overview](README.md)

A trip's **shape** is the line it follows on the map, stored as a list of points. A
`Shape` holds those points and how far along the line each one is. You ask it
questions, and never have to walk the points yourself.

A `Shape` never changes, so trips that follow the same line share one.

Some trips have no shape, or only one point, which isn't a line. You don't have to
check first: every method has an answer for that case, even on a nil `Shape`.

All distances are in metres. A **heading** is a direction in degrees, where 0 is
east and 90 is north.

## Creating one

### `New(points)`

Creates a `Shape` and measures how far along each point is.

## Public methods

| Method | The question it answers | If the shape isn't a line |
| --- | --- | --- |
| `IsLine()` | Are there at least two points? | false |
| `Length()` | How long is it? | 0 |
| `PositionAt(distance)` | What place is this far along, and which way does the line head there? | No place, and a heading of -1 |
| `Nearest(position)` | What is the closest place on the line, and how far along is it? | Reports false |
| `HeadingNear(position)` | Which way does the line head at its closest point to here? | -1 |
| `StopDistances(stopIDs, stopByID)` | How far along is each stop? | 0 for every stop |
| `GapTo(next)` | How far is it in a straight line from the end of this shape to the start of the next? | Works with one point; 0 if either has none |

`Nearest` also reports false if the position is more than 200 metres from the line,
because the bus is probably off its route. `HeadingNear` has no such limit.

`StopDistances` keeps stops in the order that the trip visits them. That matters
when a route passes the same place twice, as a loop does.

## Functions for trips with no shape

### `StraightStopDistances(stopIDs, stopByID)`

How far along is each stop, if the bus drove in straight lines from stop to stop?
It also returns the total.

### `Between(from, to, ratio)`

What place is this fraction of the way from one place to another, and what is the
heading?
