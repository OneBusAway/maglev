// Package shapematch answers questions about a shape, the line a trip follows on
// the map: how far along it is a stop or a bus, and what is at a given distance?
//
// PROTOTYPE. This file is the package's public side. The other files match stops
// to a shape. They are copied from internal/restapi.
package shapematch

import (
	"math"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// offShapeMetres is how far a position can be from a shape and still be on it.
const offShapeMetres = 200

// Shape is the line a trip follows, with the distance along it of each of its
// points. It never changes, so trips can share one. A nil Shape has no points.
type Shape struct {
	points     []gtfs.ShapePoint
	cumulative []float64 // metres from the first point, one for each point
}

// New returns the Shape through points, which it keeps.
func New(points []gtfs.ShapePoint) *Shape {
	return &Shape{points: points, cumulative: cumulativeDistances(points)}
}

// IsLine reports whether the shape has the two points that make a line. The
// methods that need a line say what they return without one.
func (s *Shape) IsLine() bool { return s != nil && len(s.points) >= 2 }

// Length is the shape's length in metres, or 0 if it isn't a line.
func (s *Shape) Length() float64 {
	if !s.IsLine() {
		return 0
	}
	return s.cumulative[len(s.cumulative)-1]
}

// GapTo is the straight-line distance in metres from the end of this shape to
// the start of next, or 0 if either has no points.
func (s *Shape) GapTo(next *Shape) float64 {
	if s == nil || next == nil || len(s.points) == 0 || len(next.points) == 0 {
		return 0
	}
	end, start := s.points[len(s.points)-1], next.points[0]
	return utils.Distance(end.Latitude, end.Longitude, start.Latitude, start.Longitude)
}

// PositionAt returns the place at a distance along the shape, and the heading
// there. A distance past either end gives that end. Without a line, the place is
// nil and the heading is -1.
func (s *Shape) PositionAt(distance float64) (*models.Location, float64) {
	if !s.IsLine() {
		return nil, -1
	}
	last := len(s.points) - 1
	if distance <= 0 {
		return locationOf(s.points[0]), heading(s.points[0], s.points[1])
	}
	if distance >= s.cumulative[last] {
		return locationOf(s.points[last]), heading(s.points[last-1], s.points[last])
	}
	for i := range last {
		start, end := s.cumulative[i], s.cumulative[i+1]
		if distance < start || distance > end {
			continue
		}
		from, to := s.points[i], s.points[i+1]
		if start == end {
			return locationOf(from), heading(from, to)
		}
		ratio := (distance - start) / (end - start)
		return &models.Location{
			Lat: from.Latitude + ratio*(to.Latitude-from.Latitude),
			Lon: wrapLongitude(from.Longitude + ratio*wrapLongitude(to.Longitude-from.Longitude)),
		}, heading(from, to)
	}
	return nil, -1
}

// Nearest returns the place on the shape closest to position, and its distance
// along the shape. It reports false if position is more than 200 m from the
// shape, or the shape isn't a line.
func (s *Shape) Nearest(position models.Location) (place models.Location, distance float64, ok bool) {
	segment, nearest := s.nearestSegment(position)
	if segment < 0 || nearest.offset > offShapeMetres {
		return models.Location{}, 0, false
	}
	length := s.cumulative[segment+1] - s.cumulative[segment]
	return nearest.place, s.cumulative[segment] + nearest.ratio*length, true
}

// HeadingNear returns the heading of the part of the shape closest to position,
// however far away it is, or -1 if the shape isn't a line.
func (s *Shape) HeadingNear(position models.Location) float64 {
	segment, _ := s.nearestSegment(position)
	if segment < 0 {
		return -1
	}
	return heading(s.points[segment], s.points[segment+1])
}

// nearestSegment returns the index of the segment closest to position, or -1.
func (s *Shape) nearestSegment(position models.Location) (int, projection) {
	segment, nearest := -1, projection{offset: math.Inf(1)}
	if !s.IsLine() {
		return segment, nearest
	}
	for i := range len(s.points) - 1 {
		if p := projectOntoSegment(position, s.points[i], s.points[i+1]); p.offset < nearest.offset {
			segment, nearest = i, p
		}
	}
	return segment, nearest
}

// StopDistances returns each stop's distance along the shape in metres. A stop
// that isn't in stopByID is at 0, as every stop is if the shape isn't a line.
//
// The feed's own shape_dist_traveled is deliberately ignored. Java's
// StopTimeEntriesFactory.ensureStopTimesHaveShapeDistanceTraveledSet does the
// same, since feeds often publish wrong values.
func (s *Shape) StopDistances(stopIDs []string, stopByID map[string]gtfsdb.Stop) []float64 {
	if !s.IsLine() {
		return make([]float64, len(stopIDs))
	}
	return matchStops(stopIDs, stopByID, s.points, s.cumulative)
}

// StraightStopDistances is for a trip with no shape. It returns each stop's
// distance along straight lines from stop to stop, and the total, in metres.
//
// Java's StopTimeEntriesFactory does the same. Without it, a trip with no shape
// would have no length, and every later trip in its block would start too early.
// A stop that isn't in stopByID adds no distance.
func StraightStopDistances(stopIDs []string, stopByID map[string]gtfsdb.Stop) ([]float64, float64) {
	distances := make([]float64, len(stopIDs))
	if len(stopIDs) == 0 {
		return distances, 0
	}
	var total float64
	previous, previousKnown := stopByID[stopIDs[0]]
	for i := 1; i < len(stopIDs); i++ {
		stop, known := stopByID[stopIDs[i]]
		if previousKnown && known {
			total += utils.Distance(previous.Lat, previous.Lon, stop.Lat, stop.Lon)
		}
		distances[i] = total
		previous, previousKnown = stop, known
	}
	return distances, total
}

// Between returns the place a fraction of the way along the straight line from
// one place to another, and the heading. It takes the short way round when the
// line crosses the date line.
func Between(from, to models.Location, ratio float64) (models.Location, float64) {
	to.Lon = from.Lon + wrapLongitude(to.Lon-from.Lon)
	place := models.Location{
		Lat: from.Lat + ratio*(to.Lat-from.Lat),
		Lon: wrapLongitude(from.Lon + ratio*(to.Lon-from.Lon)),
	}
	return place, heading(
		gtfs.ShapePoint{Latitude: from.Lat, Longitude: from.Lon},
		gtfs.ShapePoint{Latitude: to.Lat, Longitude: to.Lon},
	)
}

func locationOf(point gtfs.ShapePoint) *models.Location {
	return &models.Location{Lat: point.Latitude, Lon: point.Longitude}
}

// heading returns the direction from one point to another in degrees, where 0 is
// east and 90 is north. Like Java's SphericalGeometryLibrary.getOrientation, it
// doesn't correct longitude for latitude. It takes the short way round when the
// line crosses the date line.
func heading(from, to gtfs.ShapePoint) float64 {
	dLat := to.Latitude - from.Latitude
	dLon := wrapLongitude(to.Longitude - from.Longitude)
	degrees := math.Atan2(dLat, dLon) * 180 / math.Pi
	if degrees < 0 {
		degrees += 360
	}
	return degrees
}
