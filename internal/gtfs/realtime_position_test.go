package gtfs

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestUpdateFeedRealtime_InvalidPositions verifies sanitation at the ingestion boundary.
func TestUpdateFeedRealtime_InvalidPositions(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		lat, lon, bearing         float32
		wantPosition, wantBearing bool
	}{
		{"valid", 37, -122, 90, true, true}, {"zero coordinates", 0, 0, 0, true, true},
		{"coordinate boundaries", 90, -180, 360, true, true},
		{"NaN latitude", float32(math.NaN()), -122, 90, false, false},
		{"NaN longitude", 37, float32(math.NaN()), 90, false, false},
		{"infinite latitude", float32(math.Inf(1)), -122, 90, false, false},
		{"infinite longitude", 37, float32(math.Inf(-1)), 90, false, false},
		{"latitude range", 91, -122, 90, false, false}, {"longitude range", 37, 181, 90, false, false},
		{"NaN bearing", 37, -122, float32(math.NaN()), true, false},
		{"infinite bearing", 37, -122, float32(math.Inf(1)), true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManagerWithRoutes(map[string]*gtfs.Route{"route": {Id: "route", Agency: &gtfs.Agency{Id: "A"}}})
			defer manager.GtfsDB.Close()
			now := time.Now().UTC().Truncate(time.Second)
			payload := encodeVehicleFeed(now, []*gtfsrt.VehiclePosition{{
				Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String("bus")}, Trip: &gtfsrt.TripDescriptor{TripId: proto.String("trip"), RouteId: proto.String("route")}, Timestamp: proto.Uint64(uint64(now.Unix())),
				Position: &gtfsrt.Position{Latitude: &tt.lat, Longitude: &tt.lon, Bearing: &tt.bearing},
			}})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(payload) }))
			defer server.Close()
			require.True(t, manager.updateFeedRealtime(context.Background(), RTFeedConfig{ID: "positions", VehiclePositionsURL: server.URL}))
			vehicles := manager.GetRealTimeVehicles()
			require.Len(t, vehicles, 1)
			assert.Equal(t, "bus", vehicles[0].ID.ID)
			assert.Equal(t, "trip", vehicles[0].Trip.ID.ID)
			assert.Equal(t, now, *vehicles[0].Timestamp)
			position := vehicles[0].Position
			if !tt.wantPosition {
				assert.Nil(t, position)
				assert.Empty(t, manager.VehiclePositionsForAgency("A").Vehicles)
				return
			}
			require.NotNil(t, position)
			assert.Equal(t, tt.lat, *position.Latitude)
			assert.Equal(t, tt.lon, *position.Longitude)
			if tt.wantBearing {
				require.NotNil(t, position.Bearing)
				assert.Equal(t, tt.bearing, *position.Bearing)
			} else {
				assert.Nil(t, position.Bearing)
			}
			assert.Len(t, manager.VehiclePositionsForAgency("A").Vehicles, 1)
		})
	}
}

// TestSanitizeVehiclePosition_MissingCoordinates rejects incomplete locations.
func TestSanitizeVehiclePosition_MissingCoordinates(t *testing.T) {
	for _, position := range []*gtfs.Position{nil, {}, {Latitude: proto.Float32(0)}, {Longitude: proto.Float32(0)}} {
		assert.Nil(t, sanitizeVehiclePosition(position))
	}
	original := &gtfs.Position{
		Latitude:  proto.Float32(0),
		Longitude: proto.Float32(0),
		Bearing:   proto.Float32(float32(math.NaN())),
		Speed:     proto.Float32(float32(math.Inf(1))),
		Odometer:  proto.Float64(math.NaN()),
	}
	sanitized := sanitizeVehiclePosition(original)
	require.NotNil(t, sanitized)
	assert.Nil(t, sanitized.Bearing)
	assert.Nil(t, sanitized.Speed)
	assert.Nil(t, sanitized.Odometer)
	assert.True(t, math.IsNaN(float64(*original.Bearing)), "the input must not be mutated")
	assert.True(t, math.IsInf(float64(*original.Speed), 1), "the input must not be mutated")
	assert.True(t, math.IsNaN(*original.Odometer), "the input must not be mutated")
}

// TestUpdateFeedRealtime_NonFiniteSpeedAndOdometer covers the ingestion-to-snapshot
// boundary so non-finite telemetry cannot pass through to the agency export.
func TestUpdateFeedRealtime_NonFiniteSpeedAndOdometer(t *testing.T) {
	tests := []struct {
		name         string
		speed        float32
		odometer     float64
		wantSpeed    bool
		wantOdometer bool
	}{
		{name: "valid", speed: 12.5, odometer: 1000.25, wantSpeed: true, wantOdometer: true},
		{name: "NaN speed", speed: float32(math.NaN()), odometer: 1000.25, wantSpeed: false, wantOdometer: true},
		{name: "+Inf speed", speed: float32(math.Inf(1)), odometer: 1000.25, wantSpeed: false, wantOdometer: true},
		{name: "-Inf speed", speed: float32(math.Inf(-1)), odometer: 1000.25, wantSpeed: false, wantOdometer: true},
		{name: "NaN odometer", speed: 12.5, odometer: math.NaN(), wantSpeed: true, wantOdometer: false},
		{name: "+Inf odometer", speed: 12.5, odometer: math.Inf(1), wantSpeed: true, wantOdometer: false},
		{name: "-Inf odometer", speed: 12.5, odometer: math.Inf(-1), wantSpeed: true, wantOdometer: false},
		{name: "all non-finite", speed: float32(math.NaN()), odometer: math.Inf(1), wantSpeed: false, wantOdometer: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := newTestManagerWithRoutes(map[string]*gtfs.Route{
				"route": {Id: "route", Agency: &gtfs.Agency{Id: "A"}},
			})
			t.Cleanup(func() { _ = manager.GtfsDB.Close() })

			now := time.Now().UTC().Truncate(time.Second)
			payload := encodeVehicleFeed(now, []*gtfsrt.VehiclePosition{{
				Vehicle:   &gtfsrt.VehicleDescriptor{Id: proto.String("bus")},
				Trip:      &gtfsrt.TripDescriptor{TripId: proto.String("trip"), RouteId: proto.String("route")},
				Timestamp: proto.Uint64(uint64(now.Unix())),
				Position: &gtfsrt.Position{
					Latitude:  proto.Float32(37),
					Longitude: proto.Float32(-122),
					Speed:     &tt.speed,
					Odometer:  &tt.odometer,
				},
			}})

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(payload)
			}))
			t.Cleanup(server.Close)

			feed := RTFeedConfig{ID: "positions", VehiclePositionsURL: server.URL}
			require.True(t, manager.updateFeedRealtime(context.Background(), feed))

			exported := manager.VehiclePositionsForAgency("A").Vehicles
			require.Len(t, exported, 1)
			position := exported[0].Position
			require.NotNil(t, position)

			assert.Equal(t, float32(37), *position.Latitude)
			assert.Equal(t, float32(-122), *position.Longitude)
			assertOptionalFloat(t, "Speed", position.Speed, tt.speed, tt.wantSpeed)
			assertOptionalFloat(t, "Odometer", position.Odometer, tt.odometer, tt.wantOdometer)
		})
	}
}

func assertOptionalFloat[T ~float32 | ~float64](t *testing.T, field string, got *T, want T, wantPresent bool) {
	t.Helper()
	if !wantPresent {
		assert.Nilf(t, got, "VehiclePositionsForAgency() %s should be cleared to nil", field)
		return
	}
	require.NotNilf(t, got, "VehiclePositionsForAgency() %s = nil, want %v", field, want)
	assert.Equalf(t, want, *got, "VehiclePositionsForAgency() %s mismatch", field)
}

// TestUpdateFeedRealtime_PositionRecovery keeps old snapshots unchanged across bad and repaired reports.
func TestUpdateFeedRealtime_PositionRecovery(t *testing.T) {
	manager := newTestManagerWithRoutes(map[string]*gtfs.Route{"route": {Id: "route", Agency: &gtfs.Agency{Id: "A"}}})
	defer manager.GtfsDB.Close()
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	var requests atomic.Int32
	latitudes := []float32{37, float32(math.NaN()), 38}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(requests.Add(1)) - 1
		if index >= len(latitudes) {
			http.Error(w, "unexpected request", 500)
			return
		}
		timestamp := start.Add(time.Duration(index) * time.Second)
		_, _ = w.Write(encodeVehicleFeed(timestamp, []*gtfsrt.VehiclePosition{{
			Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String("bus")}, Trip: &gtfsrt.TripDescriptor{TripId: proto.String("trip"), RouteId: proto.String("route")}, Timestamp: proto.Uint64(uint64(timestamp.Unix())),
			Position: &gtfsrt.Position{Latitude: &latitudes[index], Longitude: proto.Float32(-122)},
		}}))
	}))
	defer server.Close()
	feed := RTFeedConfig{ID: "positions", VehiclePositionsURL: server.URL}
	var first []gtfs.Vehicle
	for index := range latitudes {
		require.True(t, manager.updateFeedRealtime(context.Background(), feed))
		vehicles := manager.GetRealTimeVehicles()
		require.Len(t, vehicles, 1)
		assert.Equal(t, start.Add(time.Duration(index)*time.Second), *vehicles[0].Timestamp)
		if index == 1 {
			assert.Nil(t, vehicles[0].Position)
			assert.Empty(t, manager.VehiclePositionsForAgency("A").Vehicles)
		} else {
			require.NotNil(t, vehicles[0].Position)
			assert.Equal(t, latitudes[index], *vehicles[0].Position.Latitude)
			assert.Len(t, manager.VehiclePositionsForAgency("A").Vehicles, 1)
		}
		if index == 0 {
			first = vehicles
		}
	}
	require.NotNil(t, first[0].Position)
	assert.Equal(t, float32(37), *first[0].Position.Latitude, "later reports must not mutate the first snapshot")
}
