package restapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

func TestExportVehiclePositionPreservesCarriages(t *testing.T) {
	want := []*gtfsrt.VehiclePosition_CarriageDetails{
		{Id: proto.String("car-1"), CarriageSequence: proto.Uint32(1), OccupancyStatus: gtfsrt.VehiclePosition_FULL.Enum(), OccupancyPercentage: proto.Int32(95)},
		{Id: proto.String("car-2"), CarriageSequence: proto.Uint32(2), OccupancyStatus: gtfsrt.VehiclePosition_MANY_SEATS_AVAILABLE.Enum(), OccupancyPercentage: proto.Int32(24)},
	}
	now := time.Now()
	makeFeed := func(t *testing.T, id string, reportedAt time.Time, carriages []*gtfsrt.VehiclePosition_CarriageDetails) internalgtfs.RTFeedConfig {
		t.Helper()
		raw, err := proto.Marshal(&gtfsrt.FeedMessage{
			Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
			Entity: []*gtfsrt.FeedEntity{{Id: proto.String("vehicle-1"), Vehicle: &gtfsrt.VehiclePosition{
				Trip:                 &gtfsrt.TripDescriptor{TripId: proto.String(freqNormalTripD), RouteId: proto.String(freqRouteID)},
				Timestamp:            proto.Uint64(uint64(reportedAt.Unix())),
				Vehicle:              &gtfsrt.VehicleDescriptor{Id: proto.String("vehicle-1")},
				Position:             &gtfsrt.Position{Latitude: proto.Float32(40.57), Longitude: proto.Float32(-122.39)},
				MultiCarriageDetails: carriages,
			}}},
		})
		require.NoError(t, err)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(raw)
		}))
		t.Cleanup(upstream.Close)
		return internalgtfs.RTFeedConfig{
			ID: id, Enabled: true, AgencyIDs: []string{freqAgencyID}, VehiclePositionsURL: upstream.URL,
		}
	}
	for _, tc := range []struct {
		name      string
		carriages []*gtfsrt.VehiclePosition_CarriageDetails
	}{
		{"newer report includes carriages", want},
		{"newer report omits carriages", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older := makeFeed(t, "older", now.Add(-time.Minute), []*gtfsrt.VehiclePosition_CarriageDetails{
				{Id: proto.String("older-car"), CarriageSequence: proto.Uint32(1)},
			})
			newer := makeFeed(t, "newer", now, tc.carriages)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "carriages.zip", frequencyFixtureFiles(), older, newer)
			path := "/api/gtfs_realtime/vehicle-positions-for-agency/" + freqAgencyID + ".pb?key=TEST"
			resp, body := callAPIHandler[[]byte](t, api, path)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			feed := decodeFeed(t, body)
			require.Len(t, feed.GetEntity(), 1)
			report := feed.GetEntity()[0].GetVehicle()
			assert.Equal(t, uint64(now.Unix()), report.GetTimestamp())
			assert.True(t, proto.Equal(
				&gtfsrt.VehiclePosition{MultiCarriageDetails: tc.carriages},
				&gtfsrt.VehiclePosition{MultiCarriageDetails: report.GetMultiCarriageDetails()},
			))
		})
	}
}
