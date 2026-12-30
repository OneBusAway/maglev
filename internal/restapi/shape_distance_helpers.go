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

// shapeDerivedRowsToPointsAndDistances converts shape rows joined with
// shape_derived_distances into shape points and cumulative distances, skipping
// repeated points as shapeRowsToPoints does. If any row lacks a persisted
// cumulative distance (e.g. a synthetic test DB that skipped import
// derivation), it computes the cumulative distances from the points.
func shapeDerivedRowsToPointsAndDistances(
	rows []gtfsdb.GetShapePointsByTripIDRow,
) ([]gtfs.ShapePoint, []float64) {
	points := make([]gtfs.ShapePoint, 0, len(rows))
	distances := make([]float64, 0, len(rows))
	allValid := len(rows) > 0
	for _, row := range rows {
		allValid = allValid && row.CumulativeDistanceM.Valid
		points = geometry.AppendDistinctShapePoint(points, row.Lat, row.Lon)
		if len(points) > len(distances) {
			distances = append(distances, row.CumulativeDistanceM.Float64)
		}
	}
	if !allValid {
		return points, preCalculateCumulativeDistances(points)
	}
	return points, distances
}
