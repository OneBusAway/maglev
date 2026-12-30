package gtfs

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/utils"
)

// sanitizeVehiclePosition removes unusable GPS data without changing the
// vehicle's trip assignment or timestamp. It never mutates its input.
func sanitizeVehiclePosition(position *gtfs.Position) *gtfs.Position {
	if position == nil || position.Latitude == nil || position.Longitude == nil {
		return nil
	}
	if utils.ValidateLatitude(float64(*position.Latitude)) != nil ||
		utils.ValidateLongitude(float64(*position.Longitude)) != nil {
		return nil
	}
	if position.Bearing != nil && (math.IsNaN(float64(*position.Bearing)) || math.IsInf(float64(*position.Bearing), 0)) {
		sanitized := *position
		sanitized.Bearing = nil
		return &sanitized
	}
	return position
}
