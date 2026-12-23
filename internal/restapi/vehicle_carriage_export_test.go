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
	makeFeed := func(id string, reportedAt time.Time, carriages []*gtfsrt.VehiclePosition_CarriageDetails) internalgtfs.RTFeedConfig {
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
	older := makeFeed("older", now.Add(-time.Minute), []*gtfsrt.VehiclePosition_CarriageDetails{
		{Id: proto.String("older-car"), CarriageSequence: proto.Uint32(1)},
	})
	newer := makeFeed("newer", now, want)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "carriages.zip", frequencyFixtureFiles(), older, newer)
	body, err := encodeGtfsRealtimeFeed(newVehiclePositionsFeed(api.GtfsManager.VehiclePositionsForAgency(freqAgencyID)))
	require.NoError(t, err)
	feed := decodeFeed(t, body)
	require.Len(t, feed.GetEntity(), 1)
	got := feed.GetEntity()[0].GetVehicle().GetMultiCarriageDetails()
	require.Len(t, got, len(want))
	for i := range want {
		assert.True(t, proto.Equal(want[i], got[i]))
	}
}
