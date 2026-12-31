package restapi

import (
	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
)

const metresPerDegree = geometry.MetresPerDegree

// projectStopsInSequence delegates to geometry.ProjectStopsInSequence,
// converting gtfsdb.Stop coordinates into geometry.StopCoord.
func projectStopsInSequence(
	stopIDs []string,
	stopByID map[string]gtfsdb.Stop,
	shapePoints []gtfs.ShapePoint,
	cumulativeDistances []float64,
) []float64 {
	return geometry.ProjectStopsInSequence(stopIDs, stopCoordsFromDB(stopIDs, stopByID), shapePoints, cumulativeDistances)
}

// stopCoordsFromDB returns the coordinates of the stops in stopIDs. It copies
// only those because callers can pass a map covering many trips. A stop missing
// from stopByID is missing from the result.
func stopCoordsFromDB(stopIDs []string, stopByID map[string]gtfsdb.Stop) map[string]geometry.StopCoord {
	coords := make(map[string]geometry.StopCoord, len(stopIDs))
	for _, id := range stopIDs {
		if stop, ok := stopByID[id]; ok {
			coords[id] = geometry.StopCoord{Lat: stop.Lat, Lon: stop.Lon}
		}
	}
	return coords
}
