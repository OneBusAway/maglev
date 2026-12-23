package situation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
)

// feedAlerts wraps alerts with a feed agency, mirroring what
// rebuildMergedRealtimeLocked does from the configured agency-ids.
func feedAlerts(feedAgencyID string, alerts []gtfs.Alert) []internalgtfs.FeedAlert {
	out := make([]internalgtfs.FeedAlert, 0, len(alerts))
	for _, alert := range alerts {
		out = append(out, internalgtfs.FeedAlert{Alert: alert, FeedAgencyID: feedAgencyID})
	}
	return out
}

func TestBuildReferences_Parity(t *testing.T) {
	agency := "40"
	route := "2LINE"
	stop := "20770"
	trip := "TRIP1"

	prefixedRoute := "40_2LINE"
	prefixedStop := "40_20770"
	tripWithRoute := "TRIP_WITH_ROUTE"
	otherRoute := "OTHER_ROUTE"

	alerts := []gtfs.Alert{
		{
			ID:     "alert-full",
			Cause:  gtfs.AlertCause(3),  // TECHNICAL_PROBLEM
			Effect: gtfs.AlertEffect(4), // DETOUR -> condition "", empty conditionDetails
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
					StopID:   &stop,
					TripID:   &gtfs.TripID{ID: trip},
				},
			},
		},
		{
			ID: "alert-already-prefixed",
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &prefixedRoute,
					StopID:   &prefixedStop,
					TripID:   &gtfs.TripID{ID: "40_TRIP1"},
				},
			},
		},
		{
			ID:     "alert-unknown-effect",
			Effect: gtfs.UnknownEffect, // 8 -> proto default / absent effect
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
					TripID: &gtfs.TripID{
						ID:      tripWithRoute,
						RouteID: otherRoute, // should NOT overwrite routeID because trip_id is present
					},
				},
			},
		},
		{
			ID:     "alert-no-effect",
			Effect: gtfs.NoEffect, // 10 -> NO_EFFECT: Java GtfsRealtimeAlertLibrary emits consequence for any effect present
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					RouteID:  &route,
				},
			},
		},
		{
			ID:     "alert-trip-route-only",
			Effect: gtfs.AlertEffect(4),
			InformedEntities: []gtfs.AlertInformedEntity{
				{
					AgencyID: &agency,
					TripID: &gtfs.TripID{
						ID:      "", // empty trip_id, so trip.route_id should be used
						RouteID: otherRoute,
					},
				},
			},
		},
	}

	situations := buildFromAlerts(context.Background(), nil, feedAlerts("", alerts))
	require.Len(t, situations, 5)

	// First alert: IDs are prefixed with agency
	require.Len(t, situations[0].AllAffects, 1)
	affect1 := situations[0].AllAffects[0]
	assert.Equal(t, "40", affect1.AgencyID)
	assert.Equal(t, "40_2LINE", affect1.RouteID)
	assert.Equal(t, "40_20770", affect1.StopID)
	assert.Equal(t, "40_TRIP1", affect1.TripID)

	require.Len(t, situations[0].Consequences, 1)
	assert.Equal(t, "", situations[0].Consequences[0].Condition)
	consequenceJSON, err := json.Marshal(situations[0].Consequences[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"condition":"","conditionDetails":{"diversionPath":{"length":0,"levels":"","points":""},"diversionStopIds":[]}}`, string(consequenceJSON))
	assert.Equal(t, "TECHNICAL_PROBLEM", situations[0].Reason)
	assert.Equal(t, "noImpact", situations[0].Severity)

	// Second alert: Already prefixed IDs should not be double-prefixed
	require.Len(t, situations[1].AllAffects, 1)
	affect2 := situations[1].AllAffects[0]
	assert.Equal(t, "40_2LINE", affect2.RouteID)
	assert.Equal(t, "40_20770", affect2.StopID)
	assert.Equal(t, "40_TRIP1", affect2.TripID)
	assert.Empty(t, situations[1].Consequences)

	// Third alert: UNKNOWN_EFFECT produces empty consequences, and trip.route_id does not overwrite routeID
	require.Len(t, situations[2].AllAffects, 1)
	affect3 := situations[2].AllAffects[0]
	assert.Equal(t, "40_2LINE", affect3.RouteID)
	assert.Equal(t, "40_TRIP_WITH_ROUTE", affect3.TripID)
	assert.Empty(t, situations[2].Consequences)

	// Fourth alert: NO_EFFECT emits consequence with empty condition and conditionDetails matching Java
	require.Len(t, situations[3].Consequences, 1)
	assert.Equal(t, "", situations[3].Consequences[0].Condition)
	noEffectJSON, err := json.Marshal(situations[3].Consequences[0].ConditionDetails)
	require.NoError(t, err)
	assert.JSONEq(t, `{"diversionPath":{"length":0,"levels":"","points":""},"diversionStopIds":[]}`, string(noEffectJSON))

	// Fifth alert: trip.route_id is used when trip_id is empty
	require.Len(t, situations[4].AllAffects, 1)
	affect5 := situations[4].AllAffects[0]
	assert.Equal(t, "40_OTHER_ROUTE", affect5.RouteID)
	assert.Empty(t, affect5.TripID)
}

func TestExtractRawEntityIDs(t *testing.T) {
	route := "R1"
	stop := "S1"

	// 1. Both route and trip.route_id present: entity.RouteID wins
	entity1 := gtfs.AlertInformedEntity{
		RouteID: &route,
		StopID:  &stop,
		TripID:  &gtfs.TripID{ID: "T1", RouteID: "TRIP_R"},
	}
	r, s, tr := extractRawEntityIDs(entity1)
	assert.Equal(t, "R1", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "T1", tr)

	// 2. Empty trip_id, route_id not set: falls back to trip.route_id
	entity2 := gtfs.AlertInformedEntity{
		StopID: &stop,
		TripID: &gtfs.TripID{ID: "", RouteID: "TRIP_R"},
	}
	r, s, tr = extractRawEntityIDs(entity2)
	assert.Equal(t, "TRIP_R", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "", tr)

	// 3. Non-empty trip_id, route_id not set: does not fall back to trip.route_id
	entity3 := gtfs.AlertInformedEntity{
		StopID: &stop,
		TripID: &gtfs.TripID{ID: "T1", RouteID: "TRIP_R"},
	}
	r, s, tr = extractRawEntityIDs(entity3)
	assert.Equal(t, "", r)
	assert.Equal(t, "S1", s)
	assert.Equal(t, "T1", tr)
}

func TestMapAlertCauseToReason(t *testing.T) {
	tests := []struct {
		name  string
		cause gtfs.AlertCause
		want  string
	}{
		{name: "UNKNOWN_CAUSE", cause: 1, want: "UNKNOWN_CAUSE"},
		{name: "OTHER_CAUSE", cause: 2, want: "OTHER_CAUSE"},
		{name: "TECHNICAL_PROBLEM", cause: 3, want: "TECHNICAL_PROBLEM"},
		{name: "STRIKE", cause: 4, want: "STRIKE"},
		{name: "DEMONSTRATION", cause: 5, want: "DEMONSTRATION"},
		{name: "ACCIDENT", cause: 6, want: "ACCIDENT"},
		{name: "HOLIDAY", cause: 7, want: "HOLIDAY"},
		{name: "WEATHER", cause: 8, want: "WEATHER"},
		{name: "MAINTENANCE", cause: 9, want: "MAINTENANCE"},
		{name: "CONSTRUCTION", cause: 10, want: "CONSTRUCTION"},
		{name: "POLICE_ACTIVITY", cause: 11, want: "POLICE_ACTIVITY"},
		{name: "MEDICAL_EMERGENCY", cause: 12, want: "MEDICAL_EMERGENCY"},
		{name: "zero falls back to UNKNOWN_CAUSE", cause: 0, want: "UNKNOWN_CAUSE"},
		{name: "out-of-range falls back to UNKNOWN_CAUSE", cause: 999, want: "UNKNOWN_CAUSE"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mapAlertCauseToReason(tc.cause))
		})
	}
}

// TestQualifyEntityIDFeedAgencyFallback pins qualifyEntityID's resolution
// order: database agency first, an already-qualified ID left untouched, then
// the feed's first agency for unknown IDs, and the raw ID when no agency is
// available at all.
func TestQualifyEntityIDFeedAgencyFallback(t *testing.T) {
	rawToAgency := map[string]string{"known-route": "25"}
	knownAgencies := map[string]struct{}{}

	tests := []struct {
		name         string
		id           string
		feedAgencyID string
		want         string
	}{
		{"unknown entity uses the feed's first agency", "unknown-route", "40", "40_unknown-route"},
		{"database agency wins over the feed's", "known-route", "40", "25_known-route"},
		{"already qualified ID resolves through the database", "25_known-route", "40", "25_known-route"},
		{"an unknown ID already carrying the feed's prefix stays as is", "40_unknown-route", "40", "40_unknown-route"},
		{"no agency at all keeps the raw ID", "unknown-route", "", "unknown-route"},
		{"empty ID stays empty", "", "40", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, qualifyEntityID(tt.id, tt.feedAgencyID, rawToAgency, knownAgencies))
		})
	}
}

func TestBuildReferencesCoverage(t *testing.T) {

	alerts := []gtfs.Alert{
		{
			ID: "alert1",
			// We intentionally omit Cause, Effect, and Headers to keep the test simple.
			// Go will use their zero-values, which will safely trigger the default
			// fallback cases in the mapping functions and ensure 100% path coverage.
		},
	}

	refs := buildFromAlerts(context.Background(), nil, feedAlerts("", alerts))

	assert.Len(t, refs, 1)
	assert.Equal(t, "alert1", refs[0].ID)
	assert.Equal(t, "UNKNOWN_CAUSE", refs[0].Reason) // 0-value defaults to UNKNOWN_CAUSE
}

func TestLogQueryError(t *testing.T) {
	tests := []struct {
		name      string
		msg       string
		err       error
		expectLog bool
		warnLevel string
	}{
		{
			name:      "Database error",
			msg:       "database error message",
			err:       errors.New("database error"),
			expectLog: true,
			warnLevel: "ERROR",
		},
		{
			name:      "Context deadline exceeded error",
			msg:       "context deadline exceeded message",
			err:       context.DeadlineExceeded,
			expectLog: true,
			warnLevel: "WARN",
		},
		{
			name:      "Wrapped context deadline exceeded error",
			msg:       "context deadline exceeded message",
			err:       fmt.Errorf("error: %w", context.DeadlineExceeded),
			expectLog: true,
			warnLevel: "WARN",
		},
		{
			name:      "Context cancellation error",
			msg:       "context cancelled message",
			err:       context.Canceled,
			expectLog: false,
		},
		{
			name:      "Wrapped context cancellation error",
			msg:       "context cancelled message",
			err:       fmt.Errorf("error: %w", context.Canceled),
			expectLog: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := logging.NewStructuredLogger(&buf, slog.LevelDebug)

			logQueryError(logger, tc.msg, tc.err)

			output := buf.String()
			if !tc.expectLog {
				assert.Empty(t, output)
				return
			}

			assert.Contains(t, output, tc.msg)
			assert.Contains(t, output, tc.warnLevel)
			assert.Contains(t, output, tc.err.Error())
		})
	}
}
