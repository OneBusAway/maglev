package models

import (
	"database/sql"

	"github.com/OneBusAway/go-gtfs"
)

// WheelchairBoarding returns a GTFS wheelchair boarding value as the API writes it.
func WheelchairBoarding(boarding gtfs.WheelchairBoarding) string {
	switch boarding {
	case gtfs.WheelchairBoarding_Possible:
		return Accessible
	case gtfs.WheelchairBoarding_NotPossible:
		return NotAccessible
	default:
		return UnknownValue
	}
}

// WheelchairAccessible does the same for a trip's nullable wheelchair_accessible
// value. It returns "" when that is unknown or unset, so omitempty omits it.
func WheelchairAccessible(accessible sql.NullInt64) string {
	if !accessible.Valid || accessible.Int64 == 0 {
		return ""
	}
	return WheelchairBoarding(gtfs.WheelchairBoarding(accessible.Int64))
}
