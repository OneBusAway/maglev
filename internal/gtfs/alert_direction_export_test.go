package gtfs

import (
	"testing"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestAlertFeedForAgencyPreservesDirection(t *testing.T) {
	wanted := &gtfsrt.EntitySelector{
		AgencyId:    proto.String("1"),
		RouteId:     proto.String("100"),
		DirectionId: proto.Uint32(0),
	}
	raw, err := proto.Marshal(&gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0")},
		Entity: []*gtfsrt.FeedEntity{{Id: proto.String("directional-closure"), Alert: &gtfsrt.Alert{
			InformedEntity: []*gtfsrt.EntitySelector{wanted, {AgencyId: proto.String("1"), RouteId: proto.String("200")}},
		}}},
	})
	require.NoError(t, err)
	parsed, err := gtfs.ParseRealtime(raw, &gtfs.ParseRealtimeOptions{})
	require.NoError(t, err)
	require.Len(t, parsed.Alerts, 1)
	require.Equal(t, gtfs.DirectionID_False, parsed.Alerts[0].InformedEntities[0].DirectionID)

	manager := newAlertFeedTestManager(RTFeedConfig{ID: "directional-alerts"})
	setFeedAlerts(manager, "directional-alerts", parsed.Alerts...)
	exported := decodeAlertFeed(t, manager, "1")
	require.Len(t, exported.GetEntity(), 1)
	selectors := exported.GetEntity()[0].GetAlert().GetInformedEntity()
	require.Len(t, selectors, 2)
	require.NotNil(t, selectors[0].DirectionId, "an explicit direction 0 must not become a route-wide alert")
	require.Equal(t, wanted.GetDirectionId(), selectors[0].GetDirectionId())
	require.Nil(t, selectors[1].DirectionId)
}
