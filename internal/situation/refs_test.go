package situation

import (
	"context"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/gtfstest"
	"maglev.onebusaway.org/internal/models"
)

func TestSituationReferenceCreationTimePairing(t *testing.T) {
	manager := gtfstest.NewRabaManager(t)
	first := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	alertForAgency := func(agency string, at time.Time) internalgtfs.FeedAlert {
		return internalgtfs.FeedAlert{Alert: gtfs.Alert{ID: "dup", InformedEntities: []gtfs.AlertInformedEntity{
			{AgencyID: &agency},
		}}, CreatedAt: at}
	}
	for _, tc := range []struct {
		name   string
		alerts []internalgtfs.FeedAlert
		ids    []string
		times  []time.Time
	}{
		{name: "empty"},
		{
			name:   "missing ingestion metadata",
			alerts: []internalgtfs.FeedAlert{alertForAgency("25", time.Time{})},
			ids:    []string{"25_dup"},
			times:  []time.Time{{}},
		},
		{
			name: "filtered empty ID and repeated raw ID",
			alerts: []internalgtfs.FeedAlert{
				{CreatedAt: second.Add(time.Hour)},
				alertForAgency("25", first),
				alertForAgency("40", second),
			},
			ids:   []string{"25_dup", "40_dup"},
			times: []time.Time{first, second},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := RefsFromAlerts(tc.alerts, "25")
			got := BuildReferences(context.Background(), manager, refs)
			require.NotNil(t, got)
			require.Len(t, got, len(tc.ids))
			for i := range got {
				require.Equal(t, tc.ids[i], got[i].ID)
				require.Equal(t, models.NewModelTime(tc.times[i]), got[i].CreationTime)
			}
		})
	}
}

// TestSituationRefsFromAlertsAgencyScope covers an alert reachable through both
// a route and a stop that belong to different agencies. Both paths must produce
// the same ID, or references.situations carries the alert twice and an entry's
// situationIds resolve to only one of the two.
func TestSituationRefsFromAlertsAgencyScope(t *testing.T) {
	informedAgencyID := "1"
	stopID := "10190"

	tests := []struct {
		name             string
		alert            gtfs.Alert
		callerAgencyIDs  []string
		wantSituationIDs []string
		wantCollected    []string
	}{
		{
			name: "The alert's own agency wins over whichever lookup found it",
			alert: gtfs.Alert{
				ID:               "86736",
				InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &informedAgencyID}, {StopID: &stopID}},
			},
			callerAgencyIDs:  []string{"1", "40"},
			wantSituationIDs: []string{"1_86736", "1_86736"},
			wantCollected:    []string{"1_86736"},
		},
		{
			// Known limitation rather than desired behaviour: with no agency to
			// read off the alert, the two paths have nothing in common to agree
			// on. Every alert in the feeds maglev serves names one.
			name: "An alert naming no agency falls back to the caller's",
			alert: gtfs.Alert{
				ID:               "86736",
				InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}},
			},
			callerAgencyIDs:  []string{"1", "40"},
			wantSituationIDs: []string{"1_86736", "40_86736"},
			wantCollected:    []string{"1_86736", "40_86736"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// One collector across both paths, as a handler reaching the same
			// alert through a route and through a stop would have.
			collected := NewCollector()

			for i, callerAgencyID := range tt.callerAgencyIDs {
				refs := RefsFromAlerts(feedAlerts("", []gtfs.Alert{tt.alert}), callerAgencyID)
				require.Len(t, refs, 1)
				assert.Equal(t, tt.wantSituationIDs[i], refs[0].ID,
					"alert reached with caller agency %q", callerAgencyID)
				collected.AddRefs(refs)
			}

			collectedIDs := make([]string, 0, len(collected.Refs()))
			for _, ref := range collected.Refs() {
				collectedIDs = append(collectedIDs, ref.ID)
			}
			assert.Equal(t, tt.wantCollected, collectedIDs,
				"references.situations must carry the alert once per distinct ID")
		})
	}
}
