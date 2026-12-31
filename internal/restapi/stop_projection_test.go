package restapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/geometry"
)

func TestStopCoordsFromDB_CopiesOnlyRequestedStops(t *testing.T) {
	stopByID := map[string]gtfsdb.Stop{
		"A":     {ID: "A", Lat: 40.1, Lon: -122.1},
		"B":     {ID: "B", Lat: 40.2, Lon: -122.2},
		"other": {ID: "other", Lat: 40.3, Lon: -122.3},
	}

	coords := stopCoordsFromDB([]string{"A", "missing", "B", "A"}, stopByID)

	assert.Equal(t, map[string]geometry.StopCoord{
		"A": {Lat: 40.1, Lon: -122.1},
		"B": {Lat: 40.2, Lon: -122.2},
	}, coords)
}
