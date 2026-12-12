package geo

import "math"

// collinearEpsilon is the cross-product magnitude below which three points are
// treated as collinear, absorbing float error in the on-edge tests.
const collinearEpsilon = 1e-12

// PointInPolygon reports whether (lat, lon) is inside the geometry: inside the
// exterior ring of some polygon and outside every hole of that polygon. A point
// exactly on an exterior ring counts as inside, so zone edges are never a dead
// band; a point exactly on a hole ring counts as outside, since the hole's edge
// belongs to the hole.
func PointInPolygon(lat, lon float64, polygons [][][][2]float64) bool {
	for _, polygon := range polygons {
		if len(polygon) == 0 || !pointInRing(lat, lon, polygon[0]) {
			continue
		}
		inHole := false
		for _, hole := range polygon[1:] {
			if pointInRing(lat, lon, hole) {
				inHole = true
				break
			}
		}
		if !inHole {
			return true
		}
	}
	return false
}

// pointInRing is the even-odd ray-casting test with an explicit on-edge check.
func pointInRing(lat, lon float64, ring [][2]float64) bool {
	inside := false
	for i := range ring {
		start, end := ring[i], nextRingVertex(ring, i)
		if pointOnSegment(lon, lat, start, end) {
			return true
		}
		crossesLatitude := (start[1] > lat) != (end[1] > lat)
		if !crossesLatitude {
			continue
		}
		crossingLon := start[0] + (lat-start[1])*(end[0]-start[0])/(end[1]-start[1])
		if lon < crossingLon {
			inside = !inside
		}
	}
	return inside
}

// nextRingVertex returns the vertex after ring[i], wrapping to the first, so
// every edge test also covers the closing edge of a ring the feed left unclosed.
// On a closed ring the wrapped edge is a harmless zero-length segment.
func nextRingVertex(ring [][2]float64, i int) [2]float64 {
	return ring[(i+1)%len(ring)]
}

// pointOnSegment reports whether (x, y) lies on the closed segment [a, b].
func pointOnSegment(x, y float64, a, b [2]float64) bool {
	cross := (b[0]-a[0])*(y-a[1]) - (b[1]-a[1])*(x-a[0])
	if math.Abs(cross) > collinearEpsilon {
		return false
	}
	return x >= math.Min(a[0], b[0]) && x <= math.Max(a[0], b[0]) &&
		y >= math.Min(a[1], b[1]) && y <= math.Max(a[1], b[1])
}

// NearestPointOnBoundary returns the haversine distance from (lat, lon) to the
// closest point on any ring of the geometry, and that point as [lon, lat]. It is
// purely geometric: callers decide what an interior point means.
func NearestPointOnBoundary(lat, lon float64, polygons [][][][2]float64) (distanceMeters, nearestLon, nearestLat float64) {
	distanceMeters = math.Inf(1)
	scaleX := metersPerDegreeLatitude * math.Cos(lat*math.Pi/180)
	scaleY := metersPerDegreeLatitude

	for _, polygon := range polygons {
		for _, ring := range polygon {
			for i := range ring {
				candidateLon, candidateLat := closestPointOnSegment(lon, lat, ring[i], nextRingVertex(ring, i), scaleX, scaleY)
				if d := Distance(lat, lon, candidateLat, candidateLon); d < distanceMeters {
					distanceMeters, nearestLon, nearestLat = d, candidateLon, candidateLat
				}
			}
		}
	}
	return distanceMeters, nearestLon, nearestLat
}

// closestPointOnSegment projects (lon, lat) onto the segment [a, b] in a local
// planar frame and returns the projection in degrees.
func closestPointOnSegment(lon, lat float64, a, b [2]float64, scaleX, scaleY float64) (float64, float64) {
	px, py := (lon-a[0])*scaleX, (lat-a[1])*scaleY
	dx, dy := (b[0]-a[0])*scaleX, (b[1]-a[1])*scaleY
	t := clampedProjection(px, py, dx, dy)
	return a[0] + t*(b[0]-a[0]), a[1] + t*(b[1]-a[1])
}

// clampedProjection is the parameter t in [0, 1] of the point on a segment
// nearest a point, where (px, py) is the point and (dx, dy) the segment end,
// both relative to the segment start in a planar frame. A zero-length
// segment projects to t = 0.
func clampedProjection(px, py, dx, dy float64) float64 {
	lengthSquared := dx*dx + dy*dy
	if lengthSquared > 0 {
		return math.Max(0, math.Min(1, (px*dx+py*dy)/lengthSquared))
	}
	return 0
}

// PolygonIntersectsBounds reports whether the geometry overlaps the bounding
// box: any exterior vertex inside the box, any box corner inside the geometry,
// or any ring edge crossing a box edge.
func PolygonIntersectsBounds(polygons [][][][2]float64, bounds CoordinateBounds) bool {
	corners := boundsCorners(bounds)
	return anyExteriorVertexInBounds(polygons, bounds) ||
		anyCornerInPolygon(corners, polygons) ||
		anyRingEdgeCrossesBox(polygons, corners)
}

// boundsCorners lists the box's corners as [lon, lat] in ring order.
func boundsCorners(bounds CoordinateBounds) [4][2]float64 {
	return [4][2]float64{
		{bounds.MinLon, bounds.MinLat}, {bounds.MaxLon, bounds.MinLat},
		{bounds.MaxLon, bounds.MaxLat}, {bounds.MinLon, bounds.MaxLat},
	}
}

func anyExteriorVertexInBounds(polygons [][][][2]float64, bounds CoordinateBounds) bool {
	for _, polygon := range polygons {
		if len(polygon) == 0 {
			continue
		}
		for _, vertex := range polygon[0] {
			if BoundsContain(bounds, vertex[1], vertex[0]) {
				return true
			}
		}
	}
	return false
}

func anyCornerInPolygon(corners [4][2]float64, polygons [][][][2]float64) bool {
	for _, corner := range corners {
		if PointInPolygon(corner[1], corner[0], polygons) {
			return true
		}
	}
	return false
}

func anyRingEdgeCrossesBox(polygons [][][][2]float64, corners [4][2]float64) bool {
	for _, polygon := range polygons {
		for _, ring := range polygon {
			for i := range ring {
				if edgeCrossesBox(ring[i], nextRingVertex(ring, i), corners) {
					return true
				}
			}
		}
	}
	return false
}

func edgeCrossesBox(from, to [2]float64, corners [4][2]float64) bool {
	for j := range corners {
		if segmentsIntersect(from, to, corners[j], corners[(j+1)%len(corners)]) {
			return true
		}
	}
	return false
}

// segmentsIntersect reports whether segments [p1, p2] and [q1, q2] cross,
// including touching endpoints.
func segmentsIntersect(p1, p2, q1, q2 [2]float64) bool {
	o1 := orientation(p1, p2, q1)
	o2 := orientation(p1, p2, q2)
	o3 := orientation(q1, q2, p1)
	o4 := orientation(q1, q2, p2)
	if o1 != o2 && o3 != o4 {
		return true
	}
	return (o1 == 0 && pointOnSegment(q1[0], q1[1], p1, p2)) ||
		(o2 == 0 && pointOnSegment(q2[0], q2[1], p1, p2)) ||
		(o3 == 0 && pointOnSegment(p1[0], p1[1], q1, q2)) ||
		(o4 == 0 && pointOnSegment(p2[0], p2[1], q1, q2))
}

// orientation is 0 for collinear, 1 for clockwise, 2 for counter-clockwise.
func orientation(a, b, c [2]float64) int {
	cross := (b[1]-a[1])*(c[0]-b[0]) - (b[0]-a[0])*(c[1]-b[1])
	switch {
	case math.Abs(cross) < collinearEpsilon:
		return 0
	case cross > 0:
		return 1
	default:
		return 2
	}
}
