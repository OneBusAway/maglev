package restapi

import (
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
)

func TestShapeRowsToPoints(t *testing.T) {
	tests := []struct {
		name     string
		rows     []gtfsdb.GetShapePointsByTripIDRow
		expected []gtfs.ShapePoint
	}{
		{
			name:     "nil slice returns empty non-nil slice",
			rows:     nil,
			expected: []gtfs.ShapePoint{},
		},
		{
			name:     "empty slice returns empty slice",
			rows:     []gtfsdb.GetShapePointsByTripIDRow{},
			expected: []gtfs.ShapePoint{},
		},
		{
			name: "single row maps lat and lon correctly",
			rows: []gtfsdb.GetShapePointsByTripIDRow{
				{
					Lat: 47.6062,
					Lon: -122.3321,
				},
			},
			expected: []gtfs.ShapePoint{
				{
					Latitude:  47.6062,
					Longitude: -122.3321,
				},
			},
		},
		{
			name: "keeps input order",
			rows: []gtfsdb.GetShapePointsByTripIDRow{
				{
					Lat: 47.6000,
					Lon: -122.3300,
				},
				{
					Lat: 47.6050,
					Lon: -122.3350,
				},
				{
					Lat: 47.6100,
					Lon: -122.3400,
				},
			},
			expected: []gtfs.ShapePoint{
				{Latitude: 47.6000, Longitude: -122.3300},
				{Latitude: 47.6050, Longitude: -122.3350},
				{Latitude: 47.6100, Longitude: -122.3400},
			},
		},
		{
			name: "drops consecutive duplicates and keeps loop returns",
			rows: []gtfsdb.GetShapePointsByTripIDRow{
				{Lat: 47.6, Lon: -122.3},
				{Lat: 47.6, Lon: -122.3},
				{Lat: 47.7, Lon: -122.3},
				{Lat: 47.6, Lon: -122.3},
			},
			expected: []gtfs.ShapePoint{
				{Latitude: 47.6, Longitude: -122.3},
				{Latitude: 47.7, Longitude: -122.3},
				{Latitude: 47.6, Longitude: -122.3},
			},
		},
		{
			name: "handles negative and zero coordinates accurately",
			rows: []gtfsdb.GetShapePointsByTripIDRow{
				{
					Lat: 0.0,
					Lon: 0.0,
				},
				{
					Lat: -33.8688,
					Lon: 151.2093,
				},
			},
			expected: []gtfs.ShapePoint{
				{Latitude: 0.0, Longitude: 0.0},
				{Latitude: -33.8688, Longitude: 151.2093},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pts := shapeRowsToPoints(tt.rows)
			assert.Equal(t, tt.expected, pts)
		})
	}
}

func TestShapeRowsToPointsAndDistances_DropsRepeatedPoints(t *testing.T) {
	points, distances := shapeRowsToPointsAndDistances([]gtfsdb.GetShapePointsByTripIDRow{
		{Lat: 47.6, Lon: -122.3, CumulativeDistanceM: 0},
		{Lat: 47.6, Lon: -122.3, CumulativeDistanceM: 0},
		{Lat: 47.7, Lon: -122.3, CumulativeDistanceM: 100},
		{Lat: 47.7, Lon: -122.3, CumulativeDistanceM: 100},
		{Lat: 47.6, Lon: -122.3, CumulativeDistanceM: 200},
	})

	assert.Equal(t, []gtfs.ShapePoint{
		{Latitude: 47.6, Longitude: -122.3},
		{Latitude: 47.7, Longitude: -122.3},
		{Latitude: 47.6, Longitude: -122.3},
	}, points)
	assert.Equal(t, []float64{0, 100, 200}, distances)
}

func BenchmarkInferOrientationFromLoadedShape(b *testing.B) {
	rows := make([]gtfsdb.GetShapePointsByTripIDRow, 400)
	for i := range rows {
		rows[i] = gtfsdb.GetShapePointsByTripIDRow{Lat: 47.6 + float64(i/2)*0.0001, Lon: -122.3}
	}
	shape := shapeRowsToPoints(rows)
	b.ReportAllocs()
	for b.Loop() {
		inferOrientationFromShape(47.605, -122.3, shape)
	}
}

func TestLoadedProjectionShapeSkipsRepeats(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	const shapeID = "projection-repeat-test"
	setupShapeTest(t, api, shapeID, []shapePoint{
		{lat: 47.6, lon: -122.3, sequence: 1},
		{lat: 47.6, lon: -122.3, sequence: 2},
		{lat: 47.7, lon: -122.3, sequence: 3},
		{lat: 47.6, lon: -122.3, sequence: 4},
	})

	loaded, err := api.shapePointsByShapeIDs(t.Context(), []string{shapeID})
	require.NoError(t, err)
	assert.Equal(t, []gtfs.ShapePoint{
		{Latitude: 47.6, Longitude: -122.3},
		{Latitude: 47.7, Longitude: -122.3},
		{Latitude: 47.6, Longitude: -122.3},
	}, loaded[shapeID])
}

func TestLoadedProjectionShapeKeepsOneIdenticalPoint(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	const shapeID = "projection-identical-points"
	setupShapeTest(t, api, shapeID, []shapePoint{
		{lat: 47.6, lon: -122.3, sequence: 1},
		{lat: 47.6, lon: -122.3, sequence: 2},
		{lat: 47.6, lon: -122.3, sequence: 3},
	})

	loaded, err := api.shapePointsByShapeIDs(t.Context(), []string{shapeID})
	require.NoError(t, err)
	assert.Equal(t, []gtfs.ShapePoint{{Latitude: 47.6, Longitude: -122.3}}, loaded[shapeID])
}
