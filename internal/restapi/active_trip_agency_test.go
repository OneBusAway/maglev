package restapi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/models"
)

// TestActiveTripAgencyID guards the helper for #1987: the active trip's own
// agency comes from its static route, with a fallback for unknown trips.
func TestActiveTripAgencyID(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "two-agency-block.zip"))

	assert.Equal(t, "X", api.activeTripAgencyID(context.Background(), "tA", "FALLBACK"))
	assert.Equal(t, "Y", api.activeTripAgencyID(context.Background(), "tB", "FALLBACK"))
	assert.Equal(t, "FALLBACK", api.activeTripAgencyID(context.Background(), "nope", "FALLBACK"))
}

// TestActiveTripIDStaysInTripsOwnAgencyBlock verifies that two agencies sharing
// a block_id have separate blocks, as in Java: agency X's running trip is not
// the active trip of agency Y's block. activeTripId must also resolve in
// references.trips (#1987), because iOS force-unwraps it in
// TripStatus.loadReferences.
func TestActiveTripIDStaysInTripsOwnAgencyBlock(t *testing.T) {
	api := createTestApiWithFeed(t, models.GetFixturePath(t, "two-agency-block.zip"))

	// Monday 2026-01-05 08:25 UTC: tA (agency X, block B1) started at 08:20,
	// while the queried trip tB (agency Y, also block B1) starts at 08:40.
	serviceDate := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC).UnixMilli()
	current := time.Date(2026, 1, 5, 8, 25, 0, 0, time.UTC).UnixMilli()
	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/Y_s3.json?key=TEST&tripId=Y_tB&serviceDate=%d&time=%d", serviceDate, current)

	_, resp := callAPIHandler[struct {
		Code int `json:"code"`
		Data struct {
			Entry struct {
				TripStatus *struct {
					ActiveTripID string `json:"activeTripId"`
				} `json:"tripStatus"`
			} `json:"entry"`
			References struct {
				Trips []struct {
					ID string `json:"id"`
				} `json:"trips"`
			} `json:"references"`
		} `json:"data"`
	}](t, api, endpoint)

	require.Equal(t, 200, resp.Code)
	require.NotNil(t, resp.Data.Entry.TripStatus, "the block snapshot must produce a trip status")
	assert.Equal(t, "Y_tB", resp.Data.Entry.TripStatus.ActiveTripID, "agency X's trip is not in agency Y's block")

	ids := make([]string, 0, len(resp.Data.References.Trips))
	for _, trip := range resp.Data.References.Trips {
		ids = append(ids, trip.ID)
	}
	assert.Contains(t, ids, "Y_tB", "references.trips must hold the active trip")
	assert.NotContains(t, ids, "X_tA")
}
