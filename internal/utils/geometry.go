package utils

import (
	"math"

	"maglev.onebusaway.org/internal/geometry"
)

const (
	// RadiusOfEarthInMeters is RADIUS_OF_EARTH_IN_KM * 1000
	RadiusOfEarthInMeters = geometry.RadiusOfEarthInMeters
)

// CoordinateBounds represents a bounding box with min/max latitude and longitude
type CoordinateBounds = geometry.CoordinateBounds

// BoundsContain reports whether (lat, lon) falls within bounds, inclusive.
func BoundsContain(bounds CoordinateBounds, lat, lon float64) bool {
	return lat >= bounds.MinLat && lat <= bounds.MaxLat &&
		lon >= bounds.MinLon && lon <= bounds.MaxLon
}

// Distance calculates the distance between two points on the Earth.
func Distance(lat1, lon1, lat2, lon2 float64) float64 {
	return geometry.Distance(lat1, lon1, lat2, lon2)
}

func CalculateBounds(lat, lon, distance float64) CoordinateBounds {
	latRadians := lat * math.Pi / 180
	lonRadians := lon * math.Pi / 180

	latRadius := RadiusOfEarthInMeters

	// Use math.Abs to prevent a negative cosine (possible for out-of-range latitudes)
	// which would invert the longitude bounds
	cosLat := math.Abs(math.Cos(latRadians))

	// Prevent division by zero (Infinity) exactly at the poles
	if cosLat < 1e-10 {
		cosLat = 1e-10
	}

	lonRadius := cosLat * RadiusOfEarthInMeters

	latOffset := distance / latRadius
	lonOffset := distance / lonRadius

	minLat := (latRadians - latOffset) * 180 / math.Pi
	maxLat := (latRadians + latOffset) * 180 / math.Pi
	minLon := (lonRadians - lonOffset) * 180 / math.Pi
	maxLon := (lonRadians + lonOffset) * 180 / math.Pi

	return CoordinateBounds{
		MinLat: minLat,
		MaxLat: maxLat,
		MinLon: minLon,
		MaxLon: maxLon,
	}
}

// CalculateBoundsFromSpan calculates a bounding box from lat/lon offsets.
func CalculateBoundsFromSpan(lat, lon, latOffset, lonOffset float64) CoordinateBounds {
	return geometry.CalculateBoundsFromSpan(lat, lon, latOffset, lonOffset)
}

// IsOutOfBounds returns true only if the inner bounds have no overlap
// with the outer bounds.
func IsOutOfBounds(inner, outer CoordinateBounds) bool {
	return geometry.IsOutOfBounds(inner, outer)
}
