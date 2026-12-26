# `utils.RequestTime`

**Answers:** what time did the client mean?

Code: [`internal/utils/request_time.go`](../../internal/utils/request_time.go)
· [Back to overview](README.md)

A client can send a time in two ways:

- **Unix milliseconds**, which mean the same moment everywhere.
- **A local date or time**, such as `2026-12-26`, which means nothing until you know
  the time zone. The zone is the agency's, and that takes a database lookup.

The handler has to reject bad input before any lookup. So it reads the time into a
`RequestTime`, which holds what the client wrote, and
[`Trips.Find`](trips.md#findctx-request) turns it into a real time once it knows the
zone.

Before this, the handler read its parameters twice: once to check them, and again
after it had looked up the zone.

## Methods

### `ParseRequestTime(value, layout)`

Reads what the client sent. `layout` is the format to expect for a local time. The
second result is false if the text is in neither form. Empty text is fine, and
means the client sent nothing.

### `IsSet()`

Did the client send a time?

### `In(location, now)`

The real time, in the given zone. If the client sent nothing, it returns `now`.
