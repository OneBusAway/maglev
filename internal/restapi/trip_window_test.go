package restapi

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/utils"
)

func TestTripWindow_TripDetailsAndTripForVehicle(t *testing.T) {
	serviceDate := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(8 * time.Hour)
	tests := []struct {
		name        string
		positionAge time.Duration
		updateAge   *time.Duration
		noPosition  bool
		wantTrip    bool
	}{
		{name: "at five minutes", positionAge: 5 * time.Minute, wantTrip: true},
		{name: "past five minutes", positionAge: 5*time.Minute + time.Second},
		{name: "fresh trip update with an old position", positionAge: 16 * time.Minute, updateAge: ptrDuration(time.Minute), wantTrip: true},
		{name: "fresh trip update without a position", positionAge: 16 * time.Minute, updateAge: ptrDuration(time.Minute), noPosition: true, wantTrip: true},
		{name: "both old", positionAge: 10 * time.Minute, updateAge: ptrDuration(6 * time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithClock(t, clock.NewMockClock(now))
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
			addDownstreamStop(t, api, tripID)

			timestamp := now.Add(-tt.positionAge)
			opts := internalgtfs.MockVehicleOptions{Timestamp: &timestamp}
			if !tt.noPosition {
				lat, lon := float32(47), float32(-122)
				opts.Position = &gtfs.Position{Latitude: &lat, Longitude: &lon}
			}
			api.GtfsManager.MockAddVehicleWithOptions("bus", tripID, "dp-route", opts)
			if tt.updateAge != nil {
				updated := now.Add(-*tt.updateAge)
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID:        gtfs.TripID{ID: tripID},
					Timestamp: &updated,
					Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "bus"}},
				})
			}

			resp, _ := callAPIHandler[struct{}](t, api, "/api/where/trip-for-vehicle/dp-agency_bus.json?key=TEST")
			wantCode := http.StatusNotFound
			if tt.wantTrip {
				wantCode = http.StatusOK
			}
			assert.Equal(t, wantCode, resp.StatusCode)

			status, _, err := api.BuildTripStatus(t.Context(), "dp-agency", tripID, nil, serviceDate, now, nil)
			require.NoError(t, err)
			wantVehicleID := ""
			if tt.wantTrip {
				wantVehicleID = "dp-agency_bus"
			}
			assert.Equal(t, wantVehicleID, status.VehicleID)

			resp, _ = callAPIHandler[struct{}](t, api, fmt.Sprintf(
				"/api/where/trip-details/%s.json?key=TEST&vehicleId=dp-agency_bus", url.PathEscape(utils.FormCombinedID("dp-agency", tripID))))
			assert.Equal(t, wantCode, resp.StatusCode)
		})
	}
}
