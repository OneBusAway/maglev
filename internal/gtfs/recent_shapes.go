package gtfs

import (
	"container/list"
	"slices"
	"sync"

	"maglev.onebusaway.org/gtfsdb"
)

// recentShapes keeps the points of the most recently used shapes, up to a
// total number of points. Precomputing directions reads the same shape for
// every stop on it, so a small cache saves most of the reads without holding
// a whole feed's shapes in memory. The budget counts points rather than
// shapes, because shape sizes vary by orders of magnitude between feeds.
type recentShapes struct {
	mu          sync.Mutex
	maxPoints   int
	totalPoints int
	order       *list.List // front is most recently used
	entries     map[string]*list.Element
	stats       shapeCacheStats
}

// shapeCacheStats counts how a cache's lookups were served. A lookup that is
// neither a hit nor a read shared another lookup's read, or its read failed.
type shapeCacheStats struct {
	lookups int // calls to get
	hits    int // lookups that found their shape cached
	reads   int // shapes stored by add, one for each successful read
}

// cachedShape holds a shape's points after consecutive repeated positions have
// been removed once at load/cache time, plus the sequence numbers that started
// a run of repeated points in the raw shape.
type cachedShape struct {
	points       []gtfsdb.GetShapePointsWithDistanceRow
	repeatedSeqs map[int64]struct{}
}

// repeats reports whether point was the first of a run of repeated points in
// the raw shape. It matches by sequence, not by place, so a later visit to the
// same place does not count.
func (s cachedShape) repeats(point gtfsdb.GetShapePointsWithDistanceRow) bool {
	_, ok := s.repeatedSeqs[point.ShapePtSequence]
	return ok
}

// dedupShapePointsWithDistance drops each point that is at the same place as
// the point before it, keeping the first one, as Java's ShapePointHelper does.
// Otherwise a stop on a repeated point can get the zero-length segment, and
// atan2(0, 0) = 0 reads as East. If the kept point has no shape_dist_traveled,
// it takes the first one a dropped copy has, so the shape can still be matched
// by distance. The returned slice is always a fresh, tightly sized copy so the
// input is never changed and spare query capacity is freed.
func dedupShapePointsWithDistance(points []gtfsdb.GetShapePointsWithDistanceRow) cachedShape {
	if len(points) == 0 {
		return cachedShape{}
	}
	kept := make([]gtfsdb.GetShapePointsWithDistanceRow, 0, len(points))
	kept = append(kept, points[0])
	var repeated map[int64]struct{}
	for _, point := range points[1:] {
		last := &kept[len(kept)-1]
		if !samePlace(point, *last) {
			kept = append(kept, point)
			continue
		}
		if repeated == nil {
			repeated = make(map[int64]struct{})
		}
		repeated[last.ShapePtSequence] = struct{}{}
		if !last.ShapeDistTraveled.Valid {
			last.ShapeDistTraveled = point.ShapeDistTraveled
		}
	}
	if len(kept) < cap(kept) {
		kept = slices.Clone(kept)
	}
	return cachedShape{
		points:       kept,
		repeatedSeqs: repeated,
	}
}

type recentShape struct {
	shapeID string
	shape   cachedShape
}

func newRecentShapes(maxPoints int) *recentShapes {
	return &recentShapes{maxPoints: maxPoints, order: list.New(), entries: map[string]*list.Element{}}
}

// get returns a shape's cached points if present, and counts the lookup.
func (c *recentShapes) get(shapeID string) (cachedShape, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats.lookups++
	shape, ok := c.findLocked(shapeID)
	if ok {
		c.stats.hits++
	}
	return shape, ok
}

// peek is get without counting, for checking again inside a lookup that get
// has already counted.
func (c *recentShapes) peek(shapeID string) (cachedShape, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.findLocked(shapeID)
}

func (c *recentShapes) findLocked(shapeID string) (cachedShape, bool) {
	element, ok := c.entries[shapeID]
	if !ok {
		return cachedShape{}, false
	}
	c.order.MoveToFront(element)
	return element.Value.(recentShape).shape, true
}

// add stores a shape's deduplicated points and evicts the least recently used
// shapes until the total fits the budget. Adding a shape that is already cached
// replaces its points. A shape larger than the whole budget is kept on its own.
func (c *recentShapes) add(shapeID string, points []gtfsdb.GetShapePointsWithDistanceRow) cachedShape {
	shape := dedupShapePointsWithDistance(points)
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[shapeID]; ok {
		c.totalPoints -= len(element.Value.(recentShape).shape.points)
		element.Value = recentShape{shapeID: shapeID, shape: shape}
		c.order.MoveToFront(element)
	} else {
		c.entries[shapeID] = c.order.PushFront(recentShape{shapeID: shapeID, shape: shape})
	}
	c.totalPoints += len(shape.points)
	c.stats.reads++
	for c.totalPoints > c.maxPoints && c.order.Len() > 1 {
		oldest := c.order.Remove(c.order.Back()).(recentShape)
		delete(c.entries, oldest.shapeID)
		c.totalPoints -= len(oldest.shape.points)
	}
	return shape
}

// lookupStats returns the lookup counts so far.
func (c *recentShapes) lookupStats() shapeCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}
