package gtfs

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/utils"
)

// sanitizeVehiclePosition removes unusable GPS data without changing the
// vehicle's trip assignment or timestamp. Non-finite optional telemetry is
// cleared on a copy so valid coordinates are kept without mutating the input
// or any snapshot referencing it.
func sanitizeVehiclePosition(position *gtfs.Position) *gtfs.Position {
	if position == nil || position.Latitude == nil || position.Longitude == nil {
		return nil
	}
	if utils.ValidateLatitude(float64(*position.Latitude)) != nil ||
		utils.ValidateLongitude(float64(*position.Longitude)) != nil {
		return nil
	}

	clearBearing := position.Bearing != nil && isNonFinite(float64(*position.Bearing))
	clearSpeed := position.Speed != nil && isNonFinite(float64(*position.Speed))
	clearOdometer := position.Odometer != nil && isNonFinite(*position.Odometer)
	if !clearBearing && !clearSpeed && !clearOdometer {
		return position
	}

	sanitized := *position
	if clearBearing {
		sanitized.Bearing = nil
	}
	if clearSpeed {
		sanitized.Speed = nil
	}
	if clearOdometer {
		sanitized.Odometer = nil
	}
	return &sanitized
}

func isNonFinite(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}
