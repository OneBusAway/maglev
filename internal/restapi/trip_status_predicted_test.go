package restapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

// TestTripStatusPredictedNeedsTripUpdate checks tripStatus.predicted on every
// endpoint that returns a trip status outside the arrivals endpoints. Java
// predicts only from a vehicle record, and it builds records from trip updates
// alone, so a fresh position with no trip update is not predicted (#1915).
// A trip update naming the vehicle makes a record even when it carries no delay.
func TestTripStatusPredictedNeedsTripUpdate(t *testing.T) {
	now := time.Date(2025, 6, 12, 10, 10, 0, 0, time.UTC)
	delay := 2 * time.Minute
	tests := []struct {
		name          string
		addUpdate     bool
		updateDelay   *time.Duration
		wantPredicted bool
	}{
		{name: "position only", wantPredicted: false},
		{name: "position with a delayed trip update", addUpdate: true, updateDelay: &delay, wantPredicted: true},
		{name: "position with a trip update that has no delay", addUpdate: true, wantPredicted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
				"trip-status-predicted.zip", singleTripTripsForLocationFiles())
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			lat, lon := float32(37.78), float32(-122.41)
			api.GtfsManager.MockAddVehicleWithOptions("v1", "tfl-trip", "tfl-route", internalgtfs.MockVehicleOptions{
				Timestamp: &now, Position: &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})
			if tt.addUpdate {
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID: gtfs.TripID{ID: "tfl-trip"}, Timestamp: &now, Delay: tt.updateDelay,
					Vehicle: &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "v1"}},
				})
			}

			const tripID = "tfl-agency_tfl-trip"
			endpoints := []struct {
				name   string
				url    string
				status func(data map[string]any) map[string]any
			}{
				{"trip-details", "/api/where/trip-details/" + tripID + ".json?key=TEST&includeStatus=true", entryField("status")},
				{"trip-for-vehicle", "/api/where/trip-for-vehicle/tfl-agency_v1.json?key=TEST&includeStatus=true", entryField("status")},
				{"vehicles-for-agency", "/api/where/vehicles-for-agency/tfl-agency.json?key=TEST", listEntryField(tripID, "tripStatus")},
				{"trips-for-route", "/api/where/trips-for-route/tfl-agency_tfl-route.json?key=TEST&includeStatus=true", listEntryField(tripID, "status")},
				{"trips-for-location", "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05&includeStatus=true", listEntryField(tripID, "status")},
			}
			for _, endpoint := range endpoints {
				resp, model := callAPIHandler[map[string]any](t, api, endpoint.url)
				require.Equal(t, http.StatusOK, resp.StatusCode, endpoint.name)
				data, ok := model["data"].(map[string]any)
				require.True(t, ok, "%s: response has no data", endpoint.name)
				status := endpoint.status(data)
				require.NotNil(t, status, "%s: no trip status for the vehicle", endpoint.name)
				assert.Equal(t, tt.wantPredicted, status["predicted"], "%s: predicted", endpoint.name)
				assert.Equal(t, !tt.wantPredicted, status["scheduled"], "%s: scheduled", endpoint.name)
			}
		})
	}
}

// entryField returns data.entry[field] as an object, or nil.
func entryField(field string) func(map[string]any) map[string]any {
	return func(data map[string]any) map[string]any {
		entry, _ := data["entry"].(map[string]any)
		value, _ := entry[field].(map[string]any)
		return value
	}
}

// listEntryField returns field of the data.list entry for tripID, or nil.
func listEntryField(tripID, field string) func(map[string]any) map[string]any {
	return func(data map[string]any) map[string]any {
		list, _ := data["list"].([]any)
		for _, item := range list {
			entry, _ := item.(map[string]any)
			if entry["tripId"] == tripID {
				value, _ := entry[field].(map[string]any)
				return value
			}
		}
		return nil
	}
}

// TestBuildTripStatus_CanceledPositionOnlyVehicleIsNotPredicted covers a vehicle
// position whose own trip descriptor is CANCELED, with no trip update. Java has
// no record for it, so its status is not predicted (#1915).
func TestBuildTripStatus_CanceledPositionOnlyVehicleIsNotPredicted(t *testing.T) {
	now := time.Date(2025, 6, 12, 10, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
		"trip-status-canceled-position.zip", singleTripTripsForLocationFiles())
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	lat, lon := float32(37.78), float32(-122.41)
	api.GtfsManager.MockAddVehicleWithOptions("v1", "tfl-trip", "tfl-route", internalgtfs.MockVehicleOptions{
		Timestamp: &now, Position: &gtfs.Position{Latitude: &lat, Longitude: &lon},
		ScheduleRelationship: gtfsrt.TripDescriptor_CANCELED,
	})
	vehicle, err := api.GtfsManager.GetVehicleForTrip(context.Background(), "tfl-trip")
	require.NoError(t, err)
	require.NotNil(t, vehicle)

	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	status, _, err := api.BuildTripStatus(context.Background(), "tfl-agency", "tfl-trip", vehicle, serviceDate, now, nil)

	require.NoError(t, err)
	require.NotNil(t, status)
	assert.False(t, status.Predicted)
	assert.True(t, status.Scheduled)
}
