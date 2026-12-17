// Package compass converts angles and stops.txt direction values to the
// eight compass directions OneBusAway uses for stops (N, NE, E, ... NW).
// It has no dependencies, so the GTFS import and the direction calculator
// can share it.
package compass

import (
	"math"
	"strconv"
	"strings"
)

// FromStopDirection translates a stops.txt direction value, such as "North",
// "nw" or a bearing in degrees like "270", to a compass direction. It returns
// "" for a value that doesn't translate, such as "Inbound" or "Inf".
func FromStopDirection(direction string) string {
	direction = strings.TrimSpace(strings.ToLower(direction))

	// Try text-based directions and compass abbreviations
	switch direction {
	case "north", "n":
		return "N"
	case "northeast", "ne":
		return "NE"
	case "east", "e":
		return "E"
	case "southeast", "se":
		return "SE"
	case "south", "s":
		return "S"
	case "southwest", "sw":
		return "SW"
	case "west", "w":
		return "W"
	case "northwest", "nw":
		return "NW"
	}

	// Try numeric directions (degrees)
	if degrees, err := strconv.ParseFloat(direction, 64); err == nil {
		// stops.txt values arrive as written. ParseFloat accepts "Inf" and
		// "NaN", and huge bearings never shrink under the ±2π steps below.
		if math.IsNaN(degrees) || math.IsInf(degrees, 0) {
			return ""
		}
		degrees = math.Mod(degrees, 360)

		// GTFS uses geographic bearings: 0°=North, 90°=East, 180°=South, 270°=West
		// Convert to mathematical angle: 0=East, π/2=North, π=West, -π/2=South
		// Formula: math_angle = (90 - bearing) * π/180
		orientation := (90.0 - degrees) * math.Pi / 180.0

		// Normalize to [-π, π]
		for orientation > math.Pi {
			orientation -= 2 * math.Pi
		}
		for orientation < -math.Pi {
			orientation += 2 * math.Pi
		}

		return FromAngle(orientation)
	}

	return ""
}

// FromAngle converts a radian angle to compass direction
// Uses the Java coordinate system: 0=East, π/2=North, π=West, -π/2=South
func FromAngle(theta float64) string {
	// Normalize angle to [-π, π)
	for theta >= math.Pi {
		theta -= 2 * math.Pi
	}
	for theta < -math.Pi {
		theta += 2 * math.Pi
	}

	t := math.Pi / 4 // 45 degrees in radians
	r := int(math.Floor((theta + t/2) / t))

	switch r {
	case 0:
		return "E" // 0° ± 22.5°
	case 1:
		return "NE" // 45° ± 22.5°
	case 2:
		return "N" // 90° ± 22.5°
	case 3:
		return "NW" // 135° ± 22.5°
	case 4, -4:
		return "W" // ±180° ± 22.5°
	case -1:
		return "SE" // -45° ± 22.5°
	case -2:
		return "S" // -90° ± 22.5°
	case -3:
		return "SW" // -135° ± 22.5°
	default:
		return "" // Unknown
	}
}
