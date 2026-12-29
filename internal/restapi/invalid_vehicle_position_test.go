package restapi

import (
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
)

// TestVehiclesForAgency_InvalidRealtimePosition preserves healthy vehicles and trip metadata.
func TestVehiclesForAgency_InvalidRealtimePosition(t *testing.T) {
	for _, tt := range []struct {
		name              string
		lat, lon, bearing float32
		wantLocation      bool
	}{
		{"valid", 37, -122, 90, true}, {"NaN latitude", float32(math.NaN()), -122, 90, false},
		{"infinite longitude", 37, float32(math.Inf(1)), 90, false}, {"NaN bearing", 37, -122, float32(math.NaN()), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			feed := &gtfsrt.FeedMessage{Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(now.Unix()))}}
			for i, id := range []string{"healthy", "suspect"} {
				position := &gtfsrt.Position{Latitude: proto.Float32(37), Longitude: proto.Float32(-122)}
				tripID := "tfr-trip-1"
				if i == 1 {
					tripID = "tfr-trip-2"
					position = &gtfsrt.Position{Latitude: &tt.lat, Longitude: &tt.lon, Bearing: &tt.bearing}
				}
				feed.Entity = append(feed.Entity, &gtfsrt.FeedEntity{Id: proto.String(id), Vehicle: &gtfsrt.VehiclePosition{
					Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String(id)}, Trip: &gtfsrt.TripDescriptor{TripId: proto.String(tripID), RouteId: proto.String(tripsForRouteRouteID)},
					Timestamp: proto.Uint64(uint64(now.Unix())), Position: position,
				}})
			}
			payload, err := proto.Marshal(feed)
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(payload) }))
			defer server.Close()
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "positions.zip", blockSequenceFiles(), gtfs.RTFeedConfig{
				ID: "positions", VehiclePositionsURL: server.URL, Enabled: true, RefreshInterval: 3600,
			})
			resp, body := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(tripsForRouteAgencyID))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, 200, body.Code)
			require.Len(t, body.Data.List, 2)
			var ids []string
			for _, vehicle := range body.Data.List {
				ids = append(ids, vehicle.VehicleID)
				if vehicle.VehicleID == tripsForRouteAgencyID+"_healthy" {
					require.NotNil(t, vehicle.Location)
					assert.Equal(t, 37.0, vehicle.Location.Lat)
				}
				if vehicle.VehicleID == tripsForRouteAgencyID+"_suspect" {
					assert.Equal(t, tripsForRouteAgencyID+"_tfr-trip-2", vehicle.TripID)
					assert.Equal(t, tt.wantLocation, vehicle.Location != nil)
					require.NotNil(t, vehicle.TripStatus)
				}
			}
			assert.ElementsMatch(t, []string{tripsForRouteAgencyID + "_healthy", tripsForRouteAgencyID + "_suspect"}, ids)
			resp, trip := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/"+tripsForRouteAgencyID+"_tfr-trip-2.json?key=TEST&vehicleId="+tripsForRouteAgencyID+"_suspect")
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, 200, trip.Code)
			require.NotNil(t, trip.Data.Entry.Status)
			assert.Equal(t, tt.wantLocation, trip.Data.Entry.Status.LastKnownLocation != nil)
		})
	}
}
