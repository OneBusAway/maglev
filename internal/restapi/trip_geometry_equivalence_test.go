package restapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPersistedGeometry_MatchesRuntimeFallbackAcrossEndpoints verifies that
// serving arrivals-and-departures-for-stop, trip-details, and trips-for-route
// from persisted import-time geometry produces identical responses to the
// runtime-computed fallback when derived geometry tables are empty.
func TestPersistedGeometry_MatchesRuntimeFallbackAcrossEndpoints(t *testing.T) {
	apiPersisted := createTestApi(t)
	defer apiPersisted.Shutdown()

	apiFallback := createTestApi(t)
	defer apiFallback.Shutdown()

	// Clear derived geometry tables on apiFallback to force runtime derivation.
	_, err := apiFallback.GtfsManager.GtfsDB.DB.ExecContext(context.Background(), `
		DELETE FROM trip_stop_distances;
		DELETE FROM trip_geometry;
		DELETE FROM shape_derived_distances;
	`)
	require.NoError(t, err)

	endpoints := []struct {
		name string
		path string
	}{
		{
			name: "arrivals-and-departures-for-stop",
			path: "/api/where/arrivals-and-departures-for-stop/25_7000.json?key=TEST&time=1749747600000",
		},
		{
			name: "trip-details",
			path: "/api/where/trip-details/25_00cc471e-fb35-4cdd-8c48-7c465793fe68.json?key=TEST&time=1749747600000",
		},
		{
			name: "trips-for-route",
			path: "/api/where/trips-for-route/25_1.json?key=TEST&includeStatus=true&includeSchedule=true&time=1749747600000",
		},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			respPersisted, bodyPersisted := serveApiAndRetrieveEndpoint(t, apiPersisted, ep.path)
			require.Equal(t, http.StatusOK, respPersisted.StatusCode)

			respFallback, bodyFallback := serveApiAndRetrieveEndpoint(t, apiFallback, ep.path)
			require.Equal(t, http.StatusOK, respFallback.StatusCode)

			// Normalize currentTime (wall-clock response header) before deep equality.
			bodyPersisted.CurrentTime = 0
			bodyFallback.CurrentTime = 0
			persistedData, ok := bodyPersisted.Data.(map[string]any)
			require.True(t, ok)
			fallbackData, ok := bodyFallback.Data.(map[string]any)
			require.True(t, ok)

			assert.Equal(t, fallbackData["entry"], persistedData["entry"], "persisted geometry entry must match runtime fallback for %s", ep.name)
			if fallbackRefs, ok := fallbackData["references"].(map[string]any); ok {
				persistedRefs, ok := persistedData["references"].(map[string]any)
				require.True(t, ok)
				for key, wantSlice := range fallbackRefs {
					assert.ElementsMatch(t, wantSlice, persistedRefs[key], "references.%s for %s", key, ep.name)
				}
			}
		})
	}
}

func BenchmarkPersistedVsFallback_ComputeScheduledBlockSnapshot(b *testing.B) {
	ctx := context.Background()

	run := func(b *testing.B, clearDerived bool) {
		api := createTestApi(b)
		defer api.Shutdown()
		if clearDerived {
			_, err := api.GtfsManager.GtfsDB.DB.ExecContext(ctx, `
				DELETE FROM trip_stop_distances;
				DELETE FROM trip_geometry;
				DELETE FROM shape_derived_distances;
			`)
			require.NoError(b, err)
		}
		tripID := "t_887275_b_18260_tn_2"
		currentTime := rabaServiceDate.Add(11 * 3600 * 1e9)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
			if snap == nil {
				b.Fatal("expected non-nil snapshot")
			}
		}
	}

	b.Run("Persisted", func(b *testing.B) { run(b, false) })
	b.Run("RuntimeFallback", func(b *testing.B) { run(b, true) })
}
