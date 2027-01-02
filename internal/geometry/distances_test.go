package geometry

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A trip without a usable shape is measured from stop to stop, so each stop
// gets a distinct distance and the trip has a real length.
func TestHaversineStopDistances(t *testing.T) {
	coords := map[string]StopCoord{
		"A": {Lat: 0, Lon: 0},
		"B": {Lat: 0, Lon: 0.0005}, // ~55.6 m east of A
		"C": {Lat: 0, Lon: 0.001},  // ~55.6 m east of B
	}
	tests := []struct {
		name      string
		stopIDs   []string
		want      []float64
		wantTotal float64
	}{
		{"cumulative", []string{"A", "B", "C"}, []float64{0, 55.6, 111.2}, 111.2},
		{"legs to and from an unknown stop add nothing", []string{"A", "unknown", "C"}, []float64{0, 0, 0}, 0},
		{"no stops", nil, []float64{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, total := HaversineStopDistances(tt.stopIDs, coords)
			assert.InDeltaSlice(t, tt.want, got, 0.1)
			assert.InDelta(t, tt.wantTotal, total, 0.1)
		})
	}
}
