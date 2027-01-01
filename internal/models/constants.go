package models

// Common constants used across the application
const (
	// UnknownValue is the fallback value when data is unavailable or calculation fails
	UnknownValue = "UNKNOWN"
	// Accessible indicates wheelchair boarding is possible (GTFS wheelchair_boarding = 1)
	Accessible = "ACCESSIBLE"
	// NotAccessible indicates wheelchair boarding is not possible (GTFS wheelchair_boarding = 2)
	NotAccessible = "NOT_ACCESSIBLE"
	// Allowed indicates bikes are allowed (GTFS bikes_allowed = 1)
	Allowed = "ALLOWED"
	// NotAllowed indicates bikes are not allowed (GTFS bikes_allowed = 2)
	NotAllowed = "NOT_ALLOWED"
)

const (
	DefaultSearchRadiusInMeters = 600
	QuerySearchRadiusInMeters   = 10000
	MaxSearchRadiusInMeters     = 20000
)

// Cache durations (in seconds) for different API data types.
const (
	CacheDurationLong  = 300
	CacheDurationShort = 30
	CacheDurationNone  = 0
)

const (
	DefaultMaxCountForStops = 100
	MaxAllowedCount         = 250
	// DefaultMaxCountForRoutesForLocation is the routes-for-location default when the
	// caller omits maxCount; MaxCountForRoutesForLocation is the ceiling it is clamped to.
	DefaultMaxCountForRoutesForLocation = 10
	// MaxCountForRoutesForLocation is the routes-for-location ceiling; the endpoint
	// silently clamps larger requests instead of rejecting them.
	MaxCountForRoutesForLocation = 50
	// DefaultMaxCountForArrivalsForLocation and MaxCountForArrivalsForLocation are
	// the arrivals-and-departures-for-location default and ceiling. They are
	// higher than MaxAllowedCount because that endpoint caps three lists
	// (stops, arrivals, nearby stops) against a single value.
	DefaultMaxCountForArrivalsForLocation = 250
	MaxCountForArrivalsForLocation        = 1000
)

// APIVersion is the standard version returned in all response envelopes
const APIVersion = 2
