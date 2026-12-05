package restapi

import (
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

// TestSituationAffectedEntities_DirectionIDIsEmpty pins that allAffects never
// serves go-gtfs's enum names ("UNSPECIFIED", "TRUE", "FALSE") as a directionId.
// Java does not set the field from GTFS-RT, so it serves an empty string.
func TestSituationAffectedEntities_DirectionIDIsEmpty(t *testing.T) {
	routeID := "100"

	tests := []struct {
		name      string
		direction gtfs.DirectionID
	}{
		{"selector without a direction", gtfs.DirectionID_Unspecified},
		{"selector with direction_id 0", gtfs.DirectionID_False},
		{"selector with direction_id 1", gtfs.DirectionID_True},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			alert := internalgtfs.FeedAlert{Alert: gtfs.Alert{
				ID:               "a1",
				InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID, DirectionID: tt.direction}},
			}}

			entities := situationAffectedEntities(alert, situationAgencyLookup{firstStaticAgencyID: "1"})

			require.Len(t, entities, 1)
			assert.Empty(t, entities[0].DirectionID)
			assert.Equal(t, "1_100", entities[0].RouteID)
		})
	}
}
