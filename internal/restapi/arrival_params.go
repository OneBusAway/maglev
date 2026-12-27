package restapi

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"time"
)

// maxArrivalWindowMinutes caps minute-valued arrival-window parameters. Java
// computes minutes*60000 in a 32-bit int, which overflows above this value.
const maxArrivalWindowMinutes = math.MaxInt32 / 60000

const (
	defaultFrequencyBefore = 2 * time.Minute
	defaultFrequencyAfter  = 30 * time.Minute
)

// parseMinutesValue reads a minute-valued window parameter, bounding it at
// maxArrivalWindowMinutes. The bound is applied before the time.Duration
// conversion so huge values cannot overflow into a negative duration.
func parseMinutesValue(queryParams url.Values, key string, fallback time.Duration, addError func(string, string)) time.Duration {
	values, ok := queryParams[key]
	if !ok || len(values) == 0 || values[0] == "" {
		return fallback
	}

	minutes, err := strconv.ParseInt(values[0], 10, 32)
	if err != nil {
		addError(key, fmt.Sprintf("Invalid field value for field %q.", key))
		return fallback
	}
	if minutes < 0 {
		addError(key, "must be a non-negative integer")
		return fallback
	}
	if minutes > maxArrivalWindowMinutes {
		return maxArrivalWindowMinutes * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}
