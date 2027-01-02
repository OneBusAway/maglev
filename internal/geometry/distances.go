package geometry

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
)

// StopCoord holds a stop's WGS-84 coordinates for geometry calculations.
type StopCoord struct {
	Lat float64
	Lon float64
}

// WrapLongitude normalizes a longitude or longitude offset to [-180, 180].
func WrapLongitude(degrees float64) float64 {
	if degrees < -180 || degrees > 180 {
		return math.Remainder(degrees, 360)
	}
	return degrees
}

// PreCalculateCumulativeDistances pre-calculates cumulative distances in metres
// along shape points. Returns a slice where result[i] is the cumulative
// distance from point 0 to point i.
func PreCalculateCumulativeDistances(shapePoints []gtfs.ShapePoint) []float64 {
	if len(shapePoints) <= 1 {
		return []float64{0}
	}

	cumulativeDistances := make([]float64, len(shapePoints))
	cumulativeDistances[0] = 0

	for i := 1; i < len(shapePoints); i++ {
		segmentDistance := Distance(
			shapePoints[i-1].Latitude, shapePoints[i-1].Longitude,
			shapePoints[i].Latitude, shapePoints[i].Longitude,
		)
		cumulativeDistances[i] = cumulativeDistances[i-1] + segmentDistance
	}

	return cumulativeDistances
}

// HaversineStopDistances is the fallback used when a trip has no usable shape
// polyline (missing shape_id, unresolvable shape, or fewer than two points).
// It accumulates great-circle distance between consecutive stops using their
// static lat/lon and returns per-stop cumulative distances plus total length.
func HaversineStopDistances(stopIDs []string, stopByID map[string]StopCoord) ([]float64, float64) {
	distances := make([]float64, len(stopIDs))
	if len(stopIDs) == 0 {
		return distances, 0
	}
	var cumulative float64
	prev, prevOK := stopByID[stopIDs[0]]
	distances[0] = 0
	for i := 1; i < len(stopIDs); i++ {
		curr, currOK := stopByID[stopIDs[i]]
		if prevOK && currOK {
			cumulative += Distance(prev.Lat, prev.Lon, curr.Lat, curr.Lon)
		}
		distances[i] = cumulative
		prev, prevOK = curr, currOK
	}
	return distances, cumulative
}

// AppendDistinctShapePoint appends a point to points unless it repeats the last
// one. A repeated point adds a zero-length segment, which has no direction.
func AppendDistinctShapePoint(points []gtfs.ShapePoint, lat, lon float64) []gtfs.ShapePoint {
	if n := len(points); n > 0 && points[n-1].Latitude == lat && points[n-1].Longitude == lon {
		return points
	}
	return append(points, gtfs.ShapePoint{Latitude: lat, Longitude: lon})
}
