package geometry

import (
	"math"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/require"
)

func TestBoundedProjectionMatchesFullScan(t *testing.T) {
	for _, origin := range []struct{ lat, lon float64 }{{0, 0}, {70, 20}, {84.9, -120}, {85.1, 10}, {5, 179.999}} {
		shape := make([]gtfs.ShapePoint, 320)
		for i := range shape {
			angle := float64(i) * 0.054
			shape[i] = gtfs.ShapePoint{
				Latitude:  origin.lat + 0.006*math.Sin(2*angle),
				Longitude: WrapLongitude(origin.lon + 0.009*math.Sin(angle)),
			}
			if i > 0 && i%5 == 0 {
				shape[i] = shape[i-1]
			}
		}
		matcher := stopProjectionMatcher{
			shape:      shape,
			cumulative: PreCalculateCumulativeDistances(shape),
			boxes:      projectionBounds(shape, 12),
		}
		hits := 0
		for i, p := range shape {
			for _, offset := range []float64{0, .00005, .00042, .002} {
				stop := StopCoord{Lat: p.Latitude + offset, Lon: WrapLongitude(p.Longitude - offset)}
				geom := stopProjectionGeometry{lat: stop.Lat, lon: stop.Lon, lonMetres: metresPerDegree * math.Cos(stop.Lat*math.Pi/180)}
				want := matcher.scanStopProjection(geom, 0, len(shape))
				for _, radius := range []float64{50, 500} {
					got, ok := matcher.closestInBounds(geom, radius)
					if !ok {
						if math.Abs(stop.Lat) <= 85 {
							require.Greater(t, want.cost, radius)
						}
						continue
					}
					hits++
					require.InDelta(t, want.position, got.position, 1e-7, "point %d", i)
					require.InDelta(t, want.cost, got.cost, 1e-7)
				}
			}
		}
		if origin.lat <= 85 {
			require.Positive(t, hits)
		}
	}
}

func TestClosestProjectionAfter(t *testing.T) {
	// A straight eastward shape on the equator with a repeated vertex, so
	// positions along each segment are linear in longitude.
	shape := []gtfs.ShapePoint{
		{Latitude: 0, Longitude: 0},
		{Latitude: 0, Longitude: 0.001},
		{Latitude: 0, Longitude: 0.001},
		{Latitude: 0, Longitude: 0.002},
		{Latitude: 0, Longitude: 0.003},
	}
	cumulative := PreCalculateCumulativeDistances(shape)
	matcher := stopProjectionMatcher{shape: shape, cumulative: cumulative}
	end := cumulative[len(cumulative)-1]
	stopAt := func(lon float64) stopProjectionGeometry {
		return stopProjectionGeometry{lat: 0, lon: lon, lonMetres: metresPerDegree}
	}

	tests := []struct {
		name        string
		stopLon     float64
		minPosition float64
		want        float64
	}{
		{"closest point is ahead", 0.0005, 0, cumulative[1] / 2},
		{"inside a segment past its closest point", 0.0005, 0.75 * cumulative[1], 0.75 * cumulative[1]},
		{"at a vertex followed by a repeated point", 0.0005, cumulative[1], cumulative[1]},
		{"closest point on a later segment", 0.0025, cumulative[1], (cumulative[3] + cumulative[4]) / 2},
		{"at the shape end", 0.0005, end, end},
		{"past the shape end", 0.0005, end + 10, end + 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matcher.closestProjectionAfter(stopAt(tt.stopLon), tt.minPosition)
			require.InDelta(t, tt.want, got, 1e-6)
			require.GreaterOrEqual(t, got, tt.minPosition)
		})
	}
}
