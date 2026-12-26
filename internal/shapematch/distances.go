package shapematch

// PROTOTYPE: copied from internal/restapi (shape_distance_helpers.go, trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// wrapLongitude normalizes a longitude or longitude offset to [-180, 180].
func wrapLongitude(degrees float64) float64 {
	if degrees < -180 || degrees > 180 {
		return math.Remainder(degrees, 360)
	}
	return degrees
}

// cumulativeDistances returns each point's distance along the shape in metres.
func cumulativeDistances(shapePoints []gtfs.ShapePoint) []float64 {
	if len(shapePoints) <= 1 {
		return []float64{0}
	}

	distances := make([]float64, len(shapePoints))

	for i := 1; i < len(shapePoints); i++ {
		segmentDistance := utils.Distance(
			shapePoints[i-1].Latitude, shapePoints[i-1].Longitude,
			shapePoints[i].Latitude, shapePoints[i].Longitude,
		)
		distances[i] = distances[i-1] + segmentDistance
	}

	return distances
}

// projection is the closest place to a position on one segment.
type projection struct {
	place  models.Location
	offset float64 // metres from the position to place
	ratio  float64 // how far along the segment place is, from 0 to 1
}

func projectOntoSegment(position models.Location, from, to gtfs.ShapePoint) projection {
	px, py := position.Lat, position.Lon
	x1, y1 := from.Latitude, from.Longitude
	dx := to.Latitude - x1
	dy := to.Longitude - y1

	var ratio float64
	if dx != 0 || dy != 0 {
		ratio = min(1, max(0, ((px-x1)*dx+(py-y1)*dy)/(dx*dx+dy*dy)))
	}
	place := models.Location{Lat: x1 + ratio*dx, Lon: y1 + ratio*dy}
	return projection{place: place, offset: utils.Distance(px, py, place.Lat, place.Lon), ratio: ratio}
}
