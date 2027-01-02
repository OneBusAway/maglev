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
		{"matching visit without service date", "", proto.Uint32(20), nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trip := &gtfsrt.TripDescriptor{TripId: proto.String("t")}
			if tc.date != "" {
				trip.StartDate = proto.String(tc.date)
			}
			wire, err := proto.Marshal(&gtfsrt.FeedMessage{
				Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Timestamp: proto.Uint64(uint64(now.Unix()))},
				Entity: []*gtfsrt.FeedEntity{{Id: proto.String("trip-update"), TripUpdate: &gtfsrt.TripUpdate{
					Trip:      trip,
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

	previous := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/Metro_b.json?key=TEST&tripId=Metro_t&serviceDate=%d", serviceDate.AddDate(0, 0, -1).UnixMilli())
	previousResponse, _ := callAPIHandler[ArrivalAndDepartureResponse](t, api, previous)
	assert.Equal(t, http.StatusOK, previousResponse.StatusCode, "undated update cannot hide yesterday's visit")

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
	update := gtfs.Trip{
		ID:        gtfs.TripID{ID: "t", HasStartDate: true, StartDate: serviceDate},
		Timestamp: &now,
		StopTimeUpdates: []gtfs.StopTimeUpdate{
			{StopSequence: proto.Uint32(10), Departure: &gtfs.StopTimeEvent{Delay: &delay}},
			{StopSequence: proto.Uint32(20), ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED},
		},
	}
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{update})

	scheduled := serviceDate.Add(8*time.Hour + 20*time.Minute)
	arrival, departure, predicted, skipped := api.getPredictedTimes(
		t.Context(), "t", "c", 30, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{queryTime: now, serviceDate: serviceDate})
	assert.True(t, predicted)
	assert.False(t, skipped)
	assert.Equal(t, scheduled.Add(delay), arrival)
	assert.Equal(t, scheduled.Add(delay), departure)

	update.ID.StartDate = serviceDate.AddDate(0, 0, -1)
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{update})
	arrival, departure, predicted, skipped = api.getPredictedTimes(
		t.Context(), "t", "c", 30, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{queryTime: now, serviceDate: serviceDate})
	assert.False(t, predicted, "a fresh update for a different service date cannot delay this visit")
	assert.False(t, skipped)
	assert.True(t, arrival.IsZero())
	assert.True(t, departure.IsZero())
}

func TestGetPredictedTimes_InvalidSkippedSequenceKeepsLoopVisits(t *testing.T) {
	serviceDate := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(8 * time.Hour)
	fixture := skippedStopFixtureFiles()
	fixture["stop_times.txt"] += "t,08:30:00,08:30:00,b,40\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "skipped-loop.zip", fixture)
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:        gtfs.TripID{ID: "t", HasStartDate: true, StartDate: serviceDate},
		Timestamp: &now,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{
			StopSequence:         proto.Uint32(999),
			StopID:               proto.String("b"),
			ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED,
		}},
	}})

	for _, sequence := range []int64{20, 40} {
		scheduled := now.Add(time.Duration(sequence-10) * time.Minute)
		_, _, predicted, skipped := api.getPredictedTimes(
			t.Context(), "t", "b", sequence, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{queryTime: now, serviceDate: serviceDate})
		assert.False(t, predicted)
		assert.False(t, skipped, "invalid stop sequence cannot hide visit %d", sequence)
	}
}

func TestGetPredictedTimes_UndatedSkipOnOvernightTrip(t *testing.T) {
	serviceDate := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(24*time.Hour + 9*time.Minute)
	fixture := skippedStopFixtureFiles()
	fixture["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"t,23:55:00,23:55:00,a,10\nt,24:10:00,24:10:00,b,20\nt,24:20:00,24:20:00,c,30\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "skipped-night.zip", fixture)
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:        gtfs.TripID{ID: "t"},
		Timestamp: &now,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{
			StopSequence:         proto.Uint32(20),
			ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED,
		}},
	}})

	scheduled := now.Add(time.Minute)
	_, _, _, skipped := api.getPredictedTimes(t.Context(), "t", "b", 20, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{queryTime: now, serviceDate: serviceDate})
	assert.True(t, skipped, "after midnight the skip still applies to the trip that started yesterday")
	nextScheduled := scheduled.AddDate(0, 0, 1)
	_, _, _, skipped = api.getPredictedTimes(t.Context(), "t", "b", 20,
		scheduledTimes{arrival: nextScheduled, departure: nextScheduled}, predictionClock{queryTime: now, serviceDate: serviceDate.AddDate(0, 0, 1)})
	assert.False(t, skipped)
}

func TestGetPredictedTimes_UndatedSkipFollowsRealtimeServiceDate(t *testing.T) {
	dec15 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	dec16 := dec15.AddDate(0, 0, 1)

	tests := []struct {
		name        string
		stopTimes   string
		frequencies string
		updateTime  time.Time
		schedOffset time.Duration
		wantDec15   bool
		wantDec16   bool
	}{
		{
			name: "late past scheduled end",
			stopTimes: "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t,23:30:00,23:30:00,a,10\nt,23:45:00,23:45:00,b,20\nt,23:55:00,23:55:00,c,30\n",
			updateTime:  dec16.Add(30 * time.Minute),
			schedOffset: 23*time.Hour + 45*time.Minute,
			wantDec15:   true,
			wantDec16:   false,
		},
		{
			name: "early before scheduled start",
			stopTimes: "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t,00:15:00,00:15:00,a,10\nt,00:30:00,00:30:00,b,20\nt,00:45:00,00:45:00,c,30\n",
			updateTime:  dec15.Add(23*time.Hour + 55*time.Minute),
			schedOffset: 30 * time.Minute,
			wantDec15:   false,
			wantDec16:   true,
		},
		{
			name: "frequency template outside window",
			stopTimes: "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t,00:00:00,00:00:00,a,10\nt,00:15:00,00:15:00,b,20\nt,00:30:00,00:30:00,c,30\n",
			frequencies: "trip_id,start_time,end_time,headway_secs\nt,06:00:00,26:00:00,600\n",
			updateTime:  dec16.Add(1 * time.Hour),
			schedOffset: 25 * time.Hour,
			wantDec15:   true,
			wantDec16:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := skippedStopFixtureFiles()
			fixture["stop_times.txt"] = tc.stopTimes
			if tc.frequencies != "" {
				fixture["frequencies.txt"] = tc.frequencies
			}
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tc.updateTime), "skipped-adj.zip", fixture)
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:        gtfs.TripID{ID: "t"},
				Timestamp: &tc.updateTime,
				StopTimeUpdates: []gtfs.StopTimeUpdate{{
					StopSequence:         proto.Uint32(20),
					ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED,
				}},
			}})

			for _, day := range []struct {
				label string
				date  time.Time
				want  bool
			}{
				{label: "Dec 15", date: dec15, want: tc.wantDec15},
				{label: "Dec 16", date: dec16, want: tc.wantDec16},
			} {
				scheduled := day.date.Add(tc.schedOffset)
				_, _, predicted, gotSkipped := api.getPredictedTimes(
					t.Context(),
					"t",
					"b",
					20,
					scheduledTimes{arrival: scheduled, departure: scheduled},
					predictionClock{queryTime: tc.updateTime, serviceDate: day.date},
				)
				assert.False(t, predicted, "getPredictedTimes(%s, update=%s) predicted = true, want false", day.label, tc.updateTime.Format(time.RFC3339))
				assert.Equal(t, day.want, gotSkipped, "getPredictedTimes(%s, update=%s) skipped = %t, want %t", day.label, tc.updateTime.Format(time.RFC3339), gotSkipped, day.want)
			}
		})
	}
}
