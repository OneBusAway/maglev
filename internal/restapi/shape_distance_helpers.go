package restapi

import (
	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
)

// wrapLongitude normalizes a longitude or longitude offset to [-180, 180].
func wrapLongitude(degrees float64) float64 {
	return geometry.WrapLongitude(degrees)
}

// shapeRowsToPoints prepares a trip's geometry for projection. Cumulative
// distances are computed from these points after removing repeated vertices.
func shapeRowsToPoints(rows []gtfsdb.GetShapePointsByTripIDRow) []gtfs.ShapePoint {
	points := make([]gtfs.ShapePoint, 0, len(rows))
	for _, row := range rows {
		points = geometry.AppendDistinctShapePoint(points, row.Lat, row.Lon)
	}
	return points
}

// shapeRowsToPointsAndDistances is shapeRowsToPoints with the cumulative
// distance the import stored for each point.
func shapeRowsToPointsAndDistances(rows []gtfsdb.GetShapePointsByTripIDRow) ([]gtfs.ShapePoint, []float64) {
	points := make([]gtfs.ShapePoint, 0, len(rows))
	distances := make([]float64, 0, len(rows))
	for _, row := range rows {
		points = geometry.AppendDistinctShapePoint(points, row.Lat, row.Lon)
		if len(points) > len(distances) {
			distances = append(distances, row.CumulativeDistanceM)
		}
	}
	return points, distances
}
