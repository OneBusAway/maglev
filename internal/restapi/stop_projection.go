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
	return geometry.ProjectStopsInSequence(stopIDs, stopCoordsFromDB(stopByID), shapePoints, cumulativeDistances)
}

func stopCoordsFromDB(stopByID map[string]gtfsdb.Stop) map[string]geometry.StopCoord {
	if len(stopByID) == 0 {
		return nil
	}
	coords := make(map[string]geometry.StopCoord, len(stopByID))
	for id, s := range stopByID {
		coords[id] = geometry.StopCoord{Lat: s.Lat, Lon: s.Lon}
	}
	return coords
}
