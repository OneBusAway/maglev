// Package reference builds the stop, route and agency records that go in the
// references section of a response.
package reference

import (
	"maglev.onebusaway.org/internal/gtfs"
)

// Builder builds references that need the database. It holds no request state, so
// it is safe for concurrent use.
type Builder struct {
	manager    *gtfs.Manager
	directions *gtfs.AdvancedDirectionCalculator
}

// NewBuilder returns a Builder that reads from manager and works out stop
// directions with directions.
func NewBuilder(manager *gtfs.Manager, directions *gtfs.AdvancedDirectionCalculator) *Builder {
	return &Builder{manager: manager, directions: directions}
}
