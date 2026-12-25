package utils

import "time"

// RequestTime is a time as a client wrote it. A client may send a local date
// and time with no zone. The zone is the agency's, so In resolves the time once
// the agency is known. The zero value means the client sent nothing.
type RequestTime struct {
	value time.Time
	set   bool
	local bool // value's date and clock are local to a zone not yet known
}

// ParseRequestTime reads Unix milliseconds, or a local time in layout. It
// reports false if value is neither. An empty value is valid, and not set.
func ParseRequestTime(value, layout string) (RequestTime, bool) {
	if value == "" {
		return RequestTime{}, true
	}
	if millis, ok := ParseEpochMillis(value); ok {
		return RequestTime{value: time.UnixMilli(millis), set: true}, true
	}
	parsed, err := time.Parse(layout, value)
	if err != nil {
		return RequestTime{}, false
	}
	return RequestTime{value: parsed, set: true, local: true}, true
}

// IsSet reports whether the client sent a time.
func (t RequestTime) IsSet() bool { return t.set }

// In returns the time in loc, or now if the client sent none.
func (t RequestTime) In(loc *time.Location, now time.Time) time.Time {
	switch {
	case !t.set:
		return now.In(loc)
	case t.local:
		v := t.value
		return time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), loc)
	default:
		return t.value.In(loc)
	}
}
