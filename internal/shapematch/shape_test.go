package shapematch

import (
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
)

// eastThenNorth is a line along the equator for one degree, then north for one.
func eastThenNorth() *Shape {
	return New([]gtfs.ShapePoint{{Latitude: 0, Longitude: 0}, {Latitude: 0, Longitude: 1}, {Latitude: 1, Longitude: 1}})
}

func TestShapePositionAt(t *testing.T) {
	shape := eastThenNorth()
	tests := []struct {
		name          string
		distance      float64
		lat, lon, deg float64
	}{
		{"before the start", -5, 0, 0, 0},
		{"on the first segment", shape.Length() / 4, 0, 0.5, 0},
		{"on the second segment", shape.Length() * 3 / 4, 0.5, 1, 90},
		{"past the end", shape.Length() + 5, 1, 1, 90},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			place, heading := shape.PositionAt(tt.distance)
			require.NotNil(t, place)
			assert.InDelta(t, tt.lat, place.Lat, 1e-6)
			assert.InDelta(t, tt.lon, place.Lon, 1e-6)
			assert.InDelta(t, tt.deg, heading, 1e-6)
		})
	}
}

func TestShapeNearest(t *testing.T) {
	shape := eastThenNorth()

	place, distance, ok := shape.Nearest(models.Location{Lat: 0.001, Lon: 0.5}) // about 110 m away
	require.True(t, ok)
	assert.InDelta(t, 0, place.Lat, 1e-9)
	assert.InDelta(t, 0.5, place.Lon, 1e-9)
	assert.InDelta(t, shape.Length()/4, distance, 1)

	far := models.Location{Lat: 0.01, Lon: 0.5} // about 1.1 km away
	_, _, ok = shape.Nearest(far)
	assert.False(t, ok)
	assert.InDelta(t, 0, shape.HeadingNear(far), 1e-6, "the heading has no distance limit")
}

func TestShapeThatIsNotALine(t *testing.T) {
	stops := map[string]gtfsdb.Stop{"a": {ID: "a", Lat: 1, Lon: 1}}
	for name, shape := range map[string]*Shape{
		"nil":       nil,
		"no points": New(nil),
		"one point": New([]gtfs.ShapePoint{{Latitude: 1, Longitude: 1}}),
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, shape.IsLine())
			assert.Zero(t, shape.Length())
			assert.Equal(t, []float64{0}, shape.StopDistances([]string{"a"}, stops))
			assert.InDelta(t, -1, shape.HeadingNear(models.Location{}), 0)
			_, _, ok := shape.Nearest(models.Location{Lat: 1, Lon: 1})
			assert.False(t, ok)
			place, heading := shape.PositionAt(0)
			assert.Nil(t, place)
			assert.InDelta(t, -1, heading, 0)
		})
	}
}

func TestBetweenCrossesTheDateLineTheShortWay(t *testing.T) {
	place, heading := Between(models.Location{Lon: 179}, models.Location{Lon: -179}, 0.75)
	assert.InDelta(t, -179.5, place.Lon, 1e-9)
	assert.InDelta(t, 0, heading, 1e-9)
}
