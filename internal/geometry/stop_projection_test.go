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
