package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/clock"
)

func skippedStopFixtureFiles() map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nMetro,Metro,https://example.com,UTC\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_long_name,route_type\nr,Metro,1,Local,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,1,1,20261201,20261216\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,t\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\na,First,47.60,-122.30\nb,Middle,47.61,-122.30\nc,Last,47.62,-122.30\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt,08:00:00,08:00:00,a,10\nt,08:10:00,08:10:00,b,20\nt,08:20:00,08:20:00,c,30\n",
	}
}

func TestStopArrivalsOmitSkippedVisit(t *testing.T) {
	now := time.Date(2026, 12, 16, 8, 9, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "skipped-stop.zip", skippedStopFixtureFiles())
	middle := arrivalsAndDeparturesURL("Metro_b")
	resp, baseline := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, middle)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, baseline.Data.Entry.ArrivalsAndDepartures, 1)
	require.False(t, baseline.Data.Entry.ArrivalsAndDepartures[0].Predicted)
	wire, err := proto.Marshal(&gtfsrt.FeedMessage{
		Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(now.Unix()))},
		Entity: []*gtfsrt.FeedEntity{{Id: proto.String("trip-update"), TripUpdate: &gtfsrt.TripUpdate{
			Trip:      &gtfsrt.TripDescriptor{TripId: proto.String("t"), StartDate: proto.String("20261216")},
			Timestamp: proto.Uint64(uint64(now.Unix())),
			StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{
				{StopSequence: proto.Uint32(20), ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum()},
				{StopSequence: proto.Uint32(30), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(0)}},
			},
		}}},
	})
	require.NoError(t, err)
	parsed, err := gtfs.ParseRealtime(wire, &gtfs.ParseRealtimeOptions{})
	require.NoError(t, err)
	require.Len(t, parsed.Trips, 1)
	require.Equal(t, gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED, parsed.Trips[0].StopTimeUpdates[0].ScheduleRelationship)
	api.GtfsManager.SetRealTimeTripsForTest(parsed.Trips)

	_, nextStop := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL("Metro_c"))
	require.Len(t, nextStop.Data.Entry.ArrivalsAndDepartures, 1, "the following stop remains served")

	_, withRT := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, middle)
	assert.Empty(t, withRT.Data.Entry.ArrivalsAndDepartures)

	path := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/Metro_b.json?key=TEST&tripId=Metro_t&serviceDate=%d", time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC).UnixMilli())
	singleResponse, _ := callAPIHandler[ArrivalAndDepartureResponse](t, api, path)
	assert.Equal(t, http.StatusNotFound, singleResponse.StatusCode)

	api.Clock = clock.NewMockClock(now.Add(6 * time.Minute))
	_, expired := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, middle)
	require.Len(t, expired.Data.Entry.ArrivalsAndDepartures, 1, "an expired update must stop hiding the visit")
	assert.False(t, expired.Data.Entry.ArrivalsAndDepartures[0].Predicted)
}
