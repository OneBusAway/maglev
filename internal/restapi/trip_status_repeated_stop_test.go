package restapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/utils"
)

const (
	vehicleInTransitTo = gtfs.CurrentStatus(2)
	vehicleStoppedAt   = gtfs.CurrentStatus(1)
)

// statusStops is the part of a trip status that says where the vehicle is
// along its stops.
type statusStops struct {
	closestStop       string
	closestStopOffset int
	nextStop          string
	nextStopOffset    int
}

// loopFeedStatusStops puts a vehicle with a position on vehicleTripID, with no
// trip update, and returns the stops trip-details reports for queriedTripID. An
// empty stopID leaves stop_id out of the vehicle.
func loopFeedStatusStops(
	t *testing.T, files map[string]string, now time.Time, queriedTripID, vehicleTripID, stopID string, sequence uint32, currentStatus gtfs.CurrentStatus,
) statusStops {
	t.Helper()
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "repeated-stop.zip", files)

	lat, lon := float32(37.7759), float32(-122.4194)
	opts := internalgtfs.MockVehicleOptions{
		Position:            &gtfs.Position{Latitude: &lat, Longitude: &lon},
		CurrentStopSequence: &sequence,
		CurrentStatus:       &currentStatus,
		Timestamp:           &now,
	}
	if stopID != "" {
		opts.StopID = &stopID
	}
	api.GtfsManager.MockAddVehicleWithOptions("loop-bus", vehicleTripID, loopRouteID, opts)

	resp, model := callAPIHandler[TripDetailsResponse](t, api,
		"/api/where/trip-details/"+utils.FormCombinedID(loopAgencyID, queriedTripID)+".json?key=TEST&serviceDate=2025-06-12")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	status := model.Data.Entry.Status
	require.NotNil(t, status)
	return statusStops{status.ClosestStop, status.ClosestStopTimeOffset, status.NextStop, status.NextStopTimeOffset}
}

// The hub is sequence 20 (08:10) and sequence 40 (08:30) of the same trip.
func TestTripStatusStopsWhenTripRepeatsStop(t *testing.T) {
	hub := utils.FormCombinedID(loopAgencyID, loopStopHubID)
	far := utils.FormCombinedID(loopAgencyID, loopStopFarID)
	end := utils.FormCombinedID(loopAgencyID, loopStopEndID)

	tests := []struct {
		name          string
		timeOfDay     time.Duration
		sequence      uint32
		currentStatus gtfs.CurrentStatus
		want          statusStops
	}{
		{"stopped at the first visit", 8*time.Hour + 10*time.Minute, 20, vehicleStoppedAt, statusStops{hub, 0, far, 600}},
		{"stopped at the second visit", 8*time.Hour + 30*time.Minute, 40, vehicleStoppedAt, statusStops{hub, 0, end, 600}},
		{"on the way to the second visit", 8*time.Hour + 25*time.Minute, 40, vehicleInTransitTo, statusStops{hub, 300, hub, 300}},
		// Sequence 30 is the far stop, so stop_id decides and its first visit is used.
		{"sequence of another stop", 8*time.Hour + 10*time.Minute, 30, vehicleStoppedAt, statusStops{hub, 0, far, 600}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := loopFeedStatusStops(t, loopFixtureFiles(), loopFixtureServiceDate.Add(tt.timeOfDay),
				loopTripID, loopTripID, loopStopHubID, tt.sequence, tt.currentStatus)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Trips A, B and C are one block. The vehicle is stopped at the last stop of B,
// so its next stop is the first stop of C, also when the request is for A.
func TestTripStatusNextStopFollowsVehicleTrip(t *testing.T) {
	files := loopFixtureFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n"
	for _, tripID := range []string{"A", "B", "C"} {
		files["trips.txt"] += loopRouteID + "," + loopServiceID + "," + tripID + ",Loop,0,loop-block\n"
	}
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"A,08:00:00,08:00:00," + loopStopOriginID + ",1\n" +
		"A,08:10:00,08:10:00," + loopStopHubID + ",2\n" +
		"B,08:15:00,08:15:00," + loopStopHubID + ",1\n" +
		"B,08:25:00,08:25:00," + loopStopEndID + ",2\n" +
		"C,08:30:00,08:30:00," + loopStopFarID + ",1\n" +
		"C,08:40:00,08:40:00," + loopStopOriginID + ",2\n"
	now := loopFixtureServiceDate.Add(8*time.Hour + 25*time.Minute)
	want := statusStops{
		utils.FormCombinedID(loopAgencyID, loopStopEndID), 0,
		utils.FormCombinedID(loopAgencyID, loopStopFarID), 300,
	}

	for _, vehicle := range []struct{ name, stopID string }{
		{"sequence only", ""},
		{"stop_id and sequence", loopStopEndID},
	} {
		for _, queriedTripID := range []string{"A", "B"} {
			t.Run(vehicle.name+", trip "+queriedTripID, func(t *testing.T) {
				got := loopFeedStatusStops(t, files, now, queriedTripID, "B", vehicle.stopID, 2, vehicleStoppedAt)
				assert.Equal(t, want, got)
			})
		}
	}
}
