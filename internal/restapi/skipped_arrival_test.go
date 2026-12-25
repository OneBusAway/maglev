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
	const serviceDay = "20261216"
	serviceDate := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	single := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/Metro_b.json?key=TEST&tripId=Metro_t&serviceDate=%d", serviceDate.UnixMilli())
	for _, tc := range []struct {
		name        string
		date        string
		sequence    *uint32
		stopID      *string
		wantSkipped bool
	}{
		{"matching sequence", serviceDay, proto.Uint32(20), nil, true},
		{"different service date", "20261215", proto.Uint32(20), nil, false},
		{"matching stop ID without sequence", serviceDay, nil, proto.String("b"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := proto.Marshal(&gtfsrt.FeedMessage{
				Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(now.Unix()))},
				Entity: []*gtfsrt.FeedEntity{{Id: proto.String("trip-update"), TripUpdate: &gtfsrt.TripUpdate{
					Trip:      &gtfsrt.TripDescriptor{TripId: proto.String("t"), StartDate: proto.String(tc.date)},
					Timestamp: proto.Uint64(uint64(now.Unix())),
					StopTimeUpdate: []*gtfsrt.TripUpdate_StopTimeUpdate{
						{StopSequence: tc.sequence, StopId: tc.stopID, ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED.Enum()},
						{StopSequence: proto.Uint32(30), Arrival: &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(0)}},
					},
				}}},
			})
			require.NoError(t, err)
			parsed, err := gtfs.ParseRealtime(wire, &gtfs.ParseRealtimeOptions{})
			require.NoError(t, err)
			require.Len(t, parsed.Trips, 1)
			api.GtfsManager.SetRealTimeTripsForTest(parsed.Trips)

			_, nextStop := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL("Metro_c"))
			require.Len(t, nextStop.Data.Entry.ArrivalsAndDepartures, 1, "the following stop remains served")

			listResponse, list := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, middle)
			require.Equal(t, http.StatusOK, listResponse.StatusCode)
			singleResponse, _ := callAPIHandler[ArrivalAndDepartureResponse](t, api, single)
			if tc.wantSkipped {
				assert.Empty(t, list.Data.Entry.ArrivalsAndDepartures)
				assert.Equal(t, http.StatusNotFound, singleResponse.StatusCode)
				return
			}
			require.Len(t, list.Data.Entry.ArrivalsAndDepartures, 1)
			assert.Equal(t, "Metro_t", list.Data.Entry.ArrivalsAndDepartures[0].TripID)
			assert.Equal(t, http.StatusOK, singleResponse.StatusCode)
		})
	}

	api.Clock = clock.NewMockClock(now.Add(6 * time.Minute))
	_, expired := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, middle)
	require.Len(t, expired.Data.Entry.ArrivalsAndDepartures, 1, "an expired update must stop hiding the visit")
	assert.False(t, expired.Data.Entry.ArrivalsAndDepartures[0].Predicted)
}

func TestGetPredictedTimes_DelayPropagatesAcrossSkippedStop(t *testing.T) {
	serviceDate := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(8*time.Hour + 9*time.Minute)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "skipped-delay.zip", skippedStopFixtureFiles())
	delay := 2 * time.Minute
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID: gtfs.TripID{ID: "t", HasStartDate: true, StartDate: serviceDate},
		StopTimeUpdates: []gtfs.StopTimeUpdate{
			{StopSequence: proto.Uint32(10), Departure: &gtfs.StopTimeEvent{Delay: &delay}},
			{StopSequence: proto.Uint32(20), ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED},
		},
	}})

	scheduled := serviceDate.Add(8*time.Hour + 20*time.Minute)
	arrival, departure, predicted, skipped := api.getPredictedTimes(
		t.Context(), "t", serviceDate, "c", 30, scheduled, scheduled)
	assert.True(t, predicted)
	assert.False(t, skipped)
	assert.Equal(t, scheduled.Add(delay), arrival)
	assert.Equal(t, scheduled.Add(delay), departure)
}
