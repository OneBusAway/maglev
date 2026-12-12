package nulls

import (
	"database/sql"
	"strconv"

	"github.com/OneBusAway/go-gtfs"
)

// These helpers are in their own package to avoid internal dependencies, so
// that they can be used across the entire maglev codebase without creating
// dependency cycles.

// StringOrEmpty returns the string value if valid, otherwise returns an empty string
func StringOrEmpty(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func StringOrDefault(ns sql.NullString, defaultValue string) string {
	if ns.Valid {
		return ns.String
	}
	return defaultValue
}

// StringOrNonEmpty returns ns when it is valid and not empty. Otherwise it
// returns fallback. A whitespace-only value is kept.
func StringOrNonEmpty(ns sql.NullString, fallback string) string {
	if ns.Valid && ns.String != "" {
		return ns.String
	}
	return fallback
}

// Int64OrDefault returns the int64 value if valid, otherwise returns the default value
func Int64OrDefault(ni sql.NullInt64, defaultValue int64) int64 {
	if ni.Valid {
		return ni.Int64
	}
	return defaultValue
}

// DirectionIDString returns the GTFS direction_id as a string, or "" when the
// trip has no direction_id.
func DirectionIDString(directionID sql.NullInt64) string {
	if directionID.Valid {
		return strconv.FormatInt(directionID.Int64, 10)
	}
	return ""
}

// WheelchairBoardingOrUnknown returns the wheelchair boarding value if valid, otherwise returns NotSpecified
func WheelchairBoardingOrUnknown(ni sql.NullInt64) gtfs.WheelchairBoarding {
	if ni.Valid {
		return gtfs.WheelchairBoarding(ni.Int64)
	}
	return gtfs.WheelchairBoarding_NotSpecified
}

func String(value string) sql.NullString {
	return sql.NullString{
		String: value,
		Valid:  true,
	}
}

// NonEmptyString creates a sql.NullString from the given string, converting empty values to null.
func NonEmptyString(value string) sql.NullString {
	return sql.NullString{
		String: value,
		Valid:  value != "",
	}
}

// Int64 creates a sql.NullInt64 from the given int64.
func Int64(value int64) sql.NullInt64 {
	return sql.NullInt64{
		Int64: value,
		Valid: true,
	}
}

// Float64Ptr returns a pointer to the float value when the NullFloat64 is valid,
// and nil otherwise. Use it for JSON fields where 0 is a valid stored value that
// must not be omitted: an omitempty *float64 field is only omitted when nil.
func Float64Ptr(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	v := value.Float64
	return &v
}

// Float64FromPtr creates a sql.NullFloat64 from an optional float, treating only a
// nil pointer as null. Use it for a GTFS column where 0 is a meaningful value and
// has to stay distinguishable from the column being absent, such as
// shape_dist_traveled at the first stop of a trip.
func Float64FromPtr(value *float64) sql.NullFloat64 {
	if value == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{
		Float64: *value,
		Valid:   true,
	}
}

// Int64FromPtr creates a sql.NullInt64 from an optional integer-like value
// (an int32 count, or a time.Duration in nanoseconds since midnight), treating
// only a nil pointer as null.
func Int64FromPtr[T ~int32 | ~int64](value *T) sql.NullInt64 {
	if value == nil {
		return sql.NullInt64{}
	}
	return Int64(int64(*value))
}

// StringFromPtr creates a sql.NullString from an optional string, treating only
// a nil pointer as null.
func StringFromPtr(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return String(*value)
}

// Float64OrNil returns a pointer to the float64 value if valid, otherwise nil.
func Float64OrNil(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	value := nf.Float64
	return &value
}

// StringOrNil returns a pointer to the string if valid and non-empty,
// otherwise nil, so an absent or blank column is omitted rather than "".
func StringOrNil(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	value := ns.String
	return &value
}

// IntOrNil returns a pointer to the value as an int if valid, otherwise nil.
func IntOrNil(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	value := int(ni.Int64)
	return &value
}
