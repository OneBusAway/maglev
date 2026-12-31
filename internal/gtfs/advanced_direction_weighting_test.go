package gtfs

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/nulls"
)

// directionVisit describes trips that serve the test stop on one shape.
type directionVisit struct {
	shapeID    string
	dLat, dLon float64 // heading of the shape
	trips      int
}

// newDirectionWeightingCalc builds an in-memory database with one stop at (0, 0)
// served by the given visits.
func newDirectionWeightingCalc(t *testing.T, visits []directionVisit) *AdvancedDirectionCalculator {
	t.Helper()
	ctx := context.Background()

	client, err := gtfsdb.NewClient(gtfsdb.Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	q := client.Queries

	_, err = q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{ID: "A", Name: "A", Url: "http://example.com", Timezone: "UTC"})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: "R", AgencyID: "A", Type: 3})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{ID: "S", Monday: 1, StartDate: "20260101", EndDate: "20271231"})
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{ID: "stop"})
	require.NoError(t, err)

	for _, v := range visits {
		for seq, sign := range []float64{-1, 1} {
			_, err = q.CreateShape(ctx, gtfsdb.CreateShapeParams{
				ShapeID:         v.shapeID,
				Lat:             sign * v.dLat,
				Lon:             sign * v.dLon,
				ShapePtSequence: int64(seq),
			})
			require.NoError(t, err)
		}
		for i := range v.trips {
			tripID := fmt.Sprintf("%s-%d", v.shapeID, i)
			_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
				ID: tripID, RouteID: "R", ServiceID: "S", ShapeID: nulls.String(v.shapeID),
			})
			require.NoError(t, err)
			_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
				TripID: tripID, StopID: "stop", StopSequence: 1, ShapeDistTraveled: sql.NullFloat64{},
			})
			require.NoError(t, err)
		}
	}

	return NewAdvancedDirectionCalculator(q)
}

func TestComputeFromShapes_TripCountDoesNotWeightOrientations(t *testing.T) {
	tests := []struct {
		name   string
		visits []directionVisit
		want   string
	}{
		{
			name: "busy shape does not outvote two quiet shapes",
			visits: []directionVisit{
				{shapeID: "east", dLon: 0.001, trips: 10},
				{shapeID: "north1", dLat: 0.001, trips: 1},
				{shapeID: "north2", dLat: 0.001, trips: 1},
			},
			want: "N",
		},
		{
			name: "opposite shapes cancel whatever their trip counts",
			visits: []directionVisit{
				{shapeID: "east", dLon: 0.001, trips: 10},
				{shapeID: "west", dLon: -0.001, trips: 1},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calc := newDirectionWeightingCalc(t, tt.visits)
			got, err := calc.computeFromShapes(context.Background(), "stop")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
