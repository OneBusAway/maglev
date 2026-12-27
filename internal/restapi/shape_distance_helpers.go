package restapi

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
)

// wrapLongitude normalizes a longitude or longitude offset to [-180, 180].
func wrapLongitude(degrees float64) float64 {
	if degrees < -180 || degrees > 180 {
		return math.Remainder(degrees, 360)
	}
	return degrees
}

// shapeRowsToPoints prepares a trip's geometry for projection. Cumulative
// distances are computed from these points after removing repeated vertices.
func shapeRowsToPoints(rows []gtfsdb.GetShapePointsByTripIDRow) []gtfs.ShapePoint {
	points := make([]gtfs.ShapePoint, 0, len(rows))
	for _, row := range rows {
		points = appendDistinctShapePoint(points, row.Lat, row.Lon)
	}
	return points
}

func appendDistinctShapePoint(points []gtfs.ShapePoint, lat, lon float64) []gtfs.ShapePoint {
	if n := len(points); n > 0 && points[n-1].Latitude == lat && points[n-1].Longitude == lon {
		return points
	}
	return append(points, gtfs.ShapePoint{Latitude: lat, Longitude: lon})
}
