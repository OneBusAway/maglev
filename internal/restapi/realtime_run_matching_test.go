package restapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/servicedate"
)

// runDay is a Thursday the frequency fixture serves, 2025-06-12.
var runDay = servicedate.New(2025, 6, 12)

const runVehicleID = "V1"

// feedUpdate is one trip's realtime data in a test feed: a TripUpdate with a
// delay at one stop, or a cancellation, and with a vehicleID that vehicle's
// position on the trip. With no stop and no cancellation only the position is
// sent. A nil startDate leaves the descriptors undated.
type feedUpdate struct {
	tripID       string
	stopID       string
	stopSequence uint32
	delay        time.Duration
	startDate    *servicedate.Date
	canceled     bool
	vehicleID    string
	anonymous    bool // the TripUpdate itself names no vehicle
}

// testFeed is the realtime data of one feed, all produced at producedAt. A
// nil producedAt leaves out every timestamp.
type testFeed struct {
	producedAt *time.Time
	updates    []feedUpdate
}

// addTrip adds a trip on serviceID to the frequency fixture's files, each
// trip on its own block unless blockID names one. stops alternates a stop
// time and a stop ID.
func addTrip(files map[string]string, serviceID, tripID, blockID string, stops ...string) {
	if blockID == "" {
		blockID = tripID + "-block"
	}
	files["trips.txt"] += freqRouteID + "," + serviceID + "," + tripID + ",Run Matching,0," + blockID + "\n"
	for i := 0; i+1 < len(stops); i += 2 {
		files["stop_times.txt"] += fmt.Sprintf("%s,%s,%s,%s,%d\n", tripID, stops[i], stops[i], stops[i+1], i/2+1)
	}
}

// marshal returns feed's TripUpdates and VehiclePositions as two GTFS-RT
// messages, as separate URLs serve them. A message with no entities is nil.
func (feed testFeed) marshal(t *testing.T) (tripUpdates, vehiclePositions []byte) {
	t.Helper()
	var stamp *uint64
	if feed.producedAt != nil {
		stamp = proto.Uint64(uint64(feed.producedAt.Unix()))
	}
	var updateEntities, positionEntities []*gtfsrt.FeedEntity
	for i, update := range feed.updates {
		descriptor := func() *gtfsrt.TripDescriptor {
			d := &gtfsrt.TripDescriptor{TripId: proto.String(update.tripID), RouteId: proto.String(freqRouteID)}
			if update.startDate != nil {
				d.StartDate = proto.String(update.startDate.String())
			}
			return d
		}
		if update.hasTripUpdate() {
			updateEntities = append(updateEntities, &gtfsrt.FeedEntity{Id: proto.String(fmt.Sprintf("tu-%d", i)), TripUpdate: update.tripUpdate(descriptor(), stamp)})
		}
		if update.vehicleID != "" {
			positionEntities = append(positionEntities, &gtfsrt.FeedEntity{Id: proto.String(fmt.Sprintf("vp-%d", i)), Vehicle: &gtfsrt.VehiclePosition{
				Trip: descriptor(), Vehicle: &gtfsrt.VehicleDescriptor{Id: proto.String(update.vehicleID)}, Timestamp: stamp,
				Position: &gtfsrt.Position{Latitude: proto.Float32(37.7849), Longitude: proto.Float32(-122.4094)},
			}})
		}
	}
	message := func(entities []*gtfsrt.FeedEntity) []byte {
		if len(entities) == 0 {
			return nil
		}
		data, err := proto.Marshal(&gtfsrt.FeedMessage{
			Header: &gtfsrt.FeedHeader{GtfsRealtimeVersion: proto.String("2.0"), Incrementality: gtfsrt.FeedHeader_FULL_DATASET.Enum(), Timestamp: stamp},
			Entity: entities,
		})
		require.NoError(t, err)
		return data
	}
	return message(updateEntities), message(positionEntities)
}

func (update feedUpdate) hasTripUpdate() bool {
	return update.stopID != "" || update.canceled
}

func (update feedUpdate) tripUpdate(descriptor *gtfsrt.TripDescriptor, stamp *uint64) *gtfsrt.TripUpdate {
	tripUpdate := &gtfsrt.TripUpdate{Trip: descriptor, Timestamp: stamp}
	if update.vehicleID != "" && !update.anonymous {
		tripUpdate.Vehicle = &gtfsrt.VehicleDescriptor{Id: proto.String(update.vehicleID)}
	}
	if update.canceled {
		descriptor.ScheduleRelationship = gtfsrt.TripDescriptor_CANCELED.Enum()
		return tripUpdate
	}
	delay := &gtfsrt.TripUpdate_StopTimeEvent{Delay: proto.Int32(int32(update.delay.Seconds()))}
	tripUpdate.StopTimeUpdate = []*gtfsrt.TripUpdate_StopTimeUpdate{{
		StopSequence: proto.Uint32(update.stopSequence), StopId: proto.String(update.stopID), Arrival: delay, Departure: delay,
	}}
	return tripUpdate
}

// newRealtimeTestAPI imports files and ingests feed through the real realtime
// fetch path. Only the HTTP source and the API clock, at now, are fake.
func newRealtimeTestAPI(t *testing.T, files map[string]string, now time.Time, feed testFeed) *RestAPI {
	t.Helper()
	tripUpdates, vehiclePositions := feed.marshal(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		if r.URL.Path == "/trip-updates" {
			_, _ = w.Write(tripUpdates)
			return
		}
		_, _ = w.Write(vehiclePositions)
	}))
	t.Cleanup(server.Close)

	feedConfig := gtfs.RTFeedConfig{ID: "run-matching-feed", AgencyIDs: []string{freqAgencyID}, RefreshInterval: 3600, Enabled: true}
	if tripUpdates != nil {
		feedConfig.TripUpdatesURL = server.URL + "/trip-updates"
	}
	if vehiclePositions != nil {
		feedConfig.VehiclePositionsURL = server.URL + "/vehicle-positions"
	}
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "run-matching.zip", files, feedConfig)
	for _, update := range feed.updates {
		if !update.hasTripUpdate() {
			continue
		}
		ingested, err := api.GtfsManager.GetTripUpdateByID(update.tripID)
		require.NoError(t, err, "guard: the update for %s was ingested", update.tripID)
		require.Equal(t, update.startDate != nil, ingested.ID.HasStartDate, "guard: start_date as sent")
	}
	return api
}

type runArrival struct {
	TripID                 string `json:"tripId"`
	ServiceDate            int64  `json:"serviceDate"`
	Predicted              bool   `json:"predicted"`
	ScheduledArrivalTime   int64  `json:"scheduledArrivalTime"`
	PredictedArrivalTime   int64  `json:"predictedArrivalTime"`
	PredictedDepartureTime int64  `json:"predictedDepartureTime"`
	VehicleID              string `json:"vehicleId"`
	TripStatus             struct {
		Status string `json:"status"`
	} `json:"tripStatus"`
}

type runEntryResponse[T any] struct {
	Data struct {
		Entry T `json:"entry"`
	} `json:"data"`
}

// singularArrival requests tripID's run on serviceDate at stopID, with
// extraQuery appended.
func singularArrival(t *testing.T, api *RestAPI, tripID, stopID string, serviceDate servicedate.Date, loc *time.Location, extraQuery string) (int, runArrival) {
	t.Helper()
	url := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s_%s.json?key=TEST&tripId=%s_%s&serviceDate=%d%s",
		freqAgencyID, stopID, freqAgencyID, tripID, serviceDate.Midnight(loc).UnixMilli(), extraQuery)
	resp, body := callAPIHandler[runEntryResponse[runArrival]](t, api, url)
	if resp.StatusCode == http.StatusOK {
		require.Equal(t, serviceDate.Midnight(loc).UnixMilli(), body.Data.Entry.ServiceDate, "guard: the requested run was returned")
	}
	return resp.StatusCode, body.Data.Entry
}

// pluralArrivals returns tripID's rows in stopID's arrivals for query, keyed
// by service date.
func pluralArrivals(t *testing.T, api *RestAPI, tripID, stopID, query string) map[int64]runArrival {
	t.Helper()
	url := fmt.Sprintf("/api/where/arrivals-and-departures-for-stop/%s_%s.json?key=TEST&%s", freqAgencyID, stopID, query)
	resp, body := callAPIHandler[runEntryResponse[struct {
		ArrivalsAndDepartures []runArrival `json:"arrivalsAndDepartures"`
	}]](t, api, url)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	rows := map[int64]runArrival{}
	for _, arrival := range body.Data.Entry.ArrivalsAndDepartures {
		if arrival.TripID == freqAgencyID+"_"+tripID {
			rows[arrival.ServiceDate] = arrival
		}
	}
	return rows
}

func assertPredictedBy(t *testing.T, arrival runArrival, delay time.Duration) {
	t.Helper()
	assert.True(t, arrival.Predicted, "predicted")
	assert.Equal(t, arrival.ScheduledArrivalTime+delay.Milliseconds(), arrival.PredictedArrivalTime, "predictedArrivalTime")
}

func assertScheduled(t *testing.T, arrival runArrival) {
	t.Helper()
	assert.False(t, arrival.Predicted, "predicted")
	assert.Zero(t, arrival.PredictedArrivalTime, "predictedArrivalTime")
	assert.Zero(t, arrival.PredictedDepartureTime, "predictedDepartureTime")
	assert.Empty(t, arrival.VehicleID, "vehicleId")
	assert.NotEqual(t, "CANCELED", arrival.TripStatus.Status, "tripStatus.status")
}

// assertUpdateMatchesRun checks that the ingested update for tripID matches
// the trip's run on want and not the runs a day either side.
func assertUpdateMatchesRun(t *testing.T, api *RestAPI, tripID string, want servicedate.Date, loc *time.Location) {
	t.Helper()
	ingested, err := api.GtfsManager.GetTripUpdateByID(tripID)
	require.NoError(t, err)
	for offset := -1; offset <= 1; offset++ {
		day := want.AddDays(offset)
		matches := api.realtimeOnServiceDate(context.Background(), *ingested, ingested.Timestamp, day.Midnight(loc))
		assert.Equal(t, offset == 0, matches, "%s's update matches its run on %s", tripID, day)
	}
}

// assertPredictedRun checks that the update matches the trip's run on want
// alone, and that the run's arrival at the update's stop carries its delay.
func assertPredictedRun(t *testing.T, api *RestAPI, update feedUpdate, want servicedate.Date, loc *time.Location) {
	t.Helper()
	assertUpdateMatchesRun(t, api, update.tripID, want, loc)
	status, arrival := singularArrival(t, api, update.tripID, update.stopID, want, loc, "")
	require.Equal(t, http.StatusOK, status)
	assertPredictedBy(t, arrival, update.delay)
}

func at(date servicedate.Date, loc *time.Location, sinceStart time.Duration) *time.Time {
	instant := date.Start(loc).Add(sinceStart)
	return &instant
}

func TestUndatedUpdate_LateBusAfterMidnightKeepsItsRunAndRow(t *testing.T) {
	files := frequencyFixtureFiles()
	addTrip(files, freqServiceID, "late-night", "", "23:30:00", freqStopAID, "24:14:00", freqStopBID)
	producedAt := at(runDay.AddDays(1), time.UTC, 46*time.Minute)
	update := feedUpdate{tripID: "late-night", stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute}
	api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

	assertPredictedRun(t, api, update, runDay, time.UTC)
	rows := pluralArrivals(t, api, "late-night", freqStopBID, fmt.Sprintf("time=%d", producedAt.UnixMilli()))
	row, listed := rows[runDay.Midnight(time.UTC).UnixMilli()]
	require.True(t, listed, "the late run is listed")
	assertPredictedBy(t, row, 35*time.Minute)
}

func TestUndatedUpdate_EveningBeforeKeepsTomorrowsRun(t *testing.T) {
	files := frequencyFixtureFiles()
	addTrip(files, freqServiceID, "after-midnight", "", "00:05:00", freqStopAID, "00:40:00", freqStopBID)
	producedAt := at(runDay, time.UTC, 22*time.Hour+30*time.Minute)
	update := feedUpdate{tripID: "after-midnight", stopID: freqStopAID, stopSequence: 1, delay: 2 * time.Minute}
	api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

	assertPredictedRun(t, api, update, runDay.AddDays(1), time.UTC)
}

func TestUndatedUpdate_BlockAcrossMidnightKeepsOneServiceDate(t *testing.T) {
	files := frequencyFixtureFiles()
	addTrip(files, freqServiceID, "block-first", "midnight-block", "22:00:00", freqStopAID, "23:30:00", freqStopBID)
	addTrip(files, freqServiceID, "block-second", "midnight-block", "23:45:00", freqStopAID, "24:40:00", freqStopBID)
	producedAt := at(runDay.AddDays(1), time.UTC, 10*time.Minute)
	updates := []feedUpdate{
		{tripID: "block-first", stopID: freqStopBID, stopSequence: 2, delay: 3 * time.Minute},
		{tripID: "block-second", stopID: freqStopBID, stopSequence: 2, delay: 5 * time.Minute},
	}
	api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: updates})

	for _, update := range updates {
		assertPredictedRun(t, api, update, runDay, time.UTC)
	}
}

// TestUndatedVehicle_TripEndpointsNearMidnight checks that trip-details with
// vehicleId and trip-for-vehicle resolve an undated vehicle to the run its
// data is matched to, so they keep its status across midnight.
func TestUndatedVehicle_TripEndpointsNearMidnight(t *testing.T) {
	tests := []struct {
		name         string
		stops        []string
		producedAt   *time.Time
		requestDelay time.Duration // from producedAt to the request
		update       feedUpdate
		want         servicedate.Date
	}{
		{
			name:       "a bus 35 min late after a 24:14 end",
			stops:      []string{"23:30:00", freqStopAID, "24:14:00", freqStopBID},
			producedAt: at(runDay.AddDays(1), time.UTC, 46*time.Minute),
			update:     feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute},
			want:       runDay,
		},
		{
			name:       "a 00:05 trip updated at 22:30 the evening before",
			stops:      []string{"00:05:00", freqStopAID, "00:40:00", freqStopBID},
			producedAt: at(runDay, time.UTC, 22*time.Hour+30*time.Minute),
			update:     feedUpdate{stopID: freqStopAID, stopSequence: 1, delay: 2 * time.Minute},
			want:       runDay.AddDays(1),
		},
		{
			// At 00:15 the nearest run changes from runDay's to the next day's.
			name:         "a position sent just before the nearest run changes and requested just after",
			stops:        []string{"12:00:00", freqStopAID, "12:30:00", freqStopBID},
			producedAt:   at(runDay.AddDays(1), time.UTC, 14*time.Minute),
			requestDelay: 2 * time.Minute,
			update:       feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 2 * time.Minute},
			want:         runDay,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := frequencyFixtureFiles()
			update := tt.update
			update.tripID, update.vehicleID = "midnight-trip", runVehicleID
			addTrip(files, freqServiceID, update.tripID, "", tt.stops...)
			api := newRealtimeTestAPI(t, files, tt.producedAt.Add(tt.requestDelay), testFeed{producedAt: tt.producedAt, updates: []feedUpdate{update}})
			vehicleID := freqAgencyID + "_" + runVehicleID

			endpoints := []struct{ name, url string }{
				{"trip-details", "/api/where/trip-details/" + freqAgencyID + "_" + update.tripID + ".json?key=TEST&vehicleId=" + vehicleID},
				{"trip-for-vehicle", "/api/where/trip-for-vehicle/" + vehicleID + ".json?key=TEST&includeStatus=true"},
			}
			for _, endpoint := range endpoints {
				t.Run(endpoint.name, func(t *testing.T) {
					resp, body := callAPIHandler[runEntryResponse[struct {
						ServiceDate int64 `json:"serviceDate"`
						Status      *struct {
							Predicted         bool   `json:"predicted"`
							ScheduleDeviation int    `json:"scheduleDeviation"`
							VehicleID         string `json:"vehicleId"`
						} `json:"status"`
					}]](t, api, endpoint.url)
					require.Equal(t, http.StatusOK, resp.StatusCode)
					entry := body.Data.Entry
					assert.Equal(t, tt.want.Midnight(time.UTC).UnixMilli(), entry.ServiceDate, "serviceDate")
					require.NotNil(t, entry.Status, "status")
					assert.True(t, entry.Status.Predicted, "predicted")
					assert.Equal(t, int(update.delay.Seconds()), entry.Status.ScheduleDeviation, "scheduleDeviation")
					assert.Equal(t, vehicleID, entry.Status.VehicleID, "vehicleId")
				})
			}
		})
	}
}

// TestRealtimeReachesOnlyItsRun checks that realtime data for one run of a
// trip leaves the same trip_id's runs on other service dates scheduled.
func TestRealtimeReachesOnlyItsRun(t *testing.T) {
	now := runDay.Start(time.UTC).Add(7*time.Hour + 50*time.Minute) // 25 min before freq-normal-trip reaches stop B
	tests := []struct {
		name      string
		startDate *servicedate.Date
		anonymous bool
		canceled  bool
	}{
		{name: "with start_date", startDate: &runDay},
		{name: "without start_date"},
		{name: "without start_date, anonymous update", anonymous: true},
		{name: "canceled, with start_date", startDate: &runDay, canceled: true},
		{name: "canceled, without start_date", canceled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			update := feedUpdate{
				tripID: freqNormalTripD, stopID: freqStopBID, stopSequence: 2, delay: 5 * time.Minute,
				startDate: tt.startDate, canceled: tt.canceled, vehicleID: runVehicleID, anonymous: tt.anonymous,
			}
			api := newRealtimeTestAPI(t, frequencyFixtureFiles(), now, testFeed{producedAt: &now, updates: []feedUpdate{update}})
			singular := func(date servicedate.Date, extraQuery string) (int, runArrival) {
				return singularArrival(t, api, freqNormalTripD, freqStopBID, date, time.UTC, extraQuery)
			}

			status, arrival := singular(runDay, "")
			if tt.canceled {
				assert.Equal(t, http.StatusNotFound, status, "control: the canceled run is hidden")
			} else {
				require.Equal(t, http.StatusOK, status)
				assertPredictedBy(t, arrival, update.delay)
				assert.Equal(t, freqAgencyID+"_"+runVehicleID, arrival.VehicleID)
			}
			for _, other := range []servicedate.Date{runDay.AddDays(-1), runDay.AddDays(1)} {
				status, arrival := singular(other, "")
				require.Equal(t, http.StatusOK, status, "the run on %s is listed", other)
				assertScheduled(t, arrival)
			}
			if tt.canceled {
				return
			}
			status, arrival = singular(runDay.AddDays(1), "&vehicleId="+freqAgencyID+"_"+runVehicleID)
			require.Equal(t, http.StatusOK, status, "the vehicle is not on the next day's run")
			assert.Empty(t, arrival.VehicleID)
			assertScheduled(t, arrival)
			rows := pluralArrivals(t, api, freqNormalTripD, freqStopBID, fmt.Sprintf("time=%d&minutesBefore=1440&minutesAfter=30", now.UnixMilli()))
			require.Len(t, rows, 2, "guard: both days' runs are listed")
			assert.True(t, rows[runDay.Midnight(time.UTC).UnixMilli()].Predicted, "the run on %s", runDay)
			assertScheduled(t, rows[runDay.AddDays(-1).Midnight(time.UTC).UnixMilli()])
		})
	}

	// A trip update without a timestamp is dated by its fetch at ingestion,
	// so only a vehicle position reaches the rule without one.
	t.Run("a position with no timestamp is dated by the API clock", func(t *testing.T) {
		position := feedUpdate{tripID: freqNormalTripD, vehicleID: runVehicleID}
		api := newRealtimeTestAPI(t, frequencyFixtureFiles(), now, testFeed{updates: []feedUpdate{position}})
		vehicleQuery := "&vehicleId=" + freqAgencyID + "_" + runVehicleID
		status, _ := singularArrival(t, api, freqNormalTripD, freqStopBID, runDay, time.UTC, vehicleQuery)
		assert.Equal(t, http.StatusOK, status, "the vehicle is on today's run")
		status, arrival := singularArrival(t, api, freqNormalTripD, freqStopBID, runDay.AddDays(1), time.UTC, vehicleQuery)
		require.Equal(t, http.StatusOK, status, "the vehicle is not on tomorrow's run")
		assert.Empty(t, arrival.VehicleID)
		assertScheduled(t, arrival)
	})
}

// TestUndatedUpdate_NearestRun checks the run undated realtime data describes
// when its trip's runs are on either side of when it was produced.
func TestUndatedUpdate_NearestRun(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	sunday, monday := servicedate.New(2025, 6, 15), servicedate.New(2025, 6, 16)
	fallBackEve := servicedate.New(2025, 11, 1)

	tests := []struct {
		name         string
		weekdaysOnly bool
		loc          *time.Location // the agency's time zone; nil is UTC
		stops        []string
		frequency    string // a frequencies.txt window for the trip
		producedAt   func(loc *time.Location) *time.Time
		update       feedUpdate
		want         servicedate.Date
	}{
		{
			name:         "a day without service is skipped",
			weekdaysOnly: true,
			stops:        []string{"23:30:00", freqStopAID, "24:14:00", freqStopBID},
			producedAt:   func(loc *time.Location) *time.Time { return at(sunday, loc, 23*time.Hour+50*time.Minute) },
			update:       feedUpdate{stopID: freqStopAID, stopSequence: 1, delay: 2 * time.Minute},
			want:         monday,
		},
		{
			name:       "fall-back night: a bus 35 min late past 02:00 keeps Saturday's run",
			loc:        losAngeles,
			stops:      []string{"23:30:00", freqStopAID, "26:20:00", freqStopBID},
			producedAt: func(loc *time.Location) *time.Time { return at(fallBackEve, loc, 26*time.Hour+52*time.Minute) },
			update:     feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute},
			want:       fallBackEve,
		},
		{
			name:       "a frequency trip is near its last window, not its template stop times",
			stops:      []string{"06:00:00", freqStopAID, "06:10:00", freqStopBID},
			frequency:  "06:00:00,23:00:00,600,0",
			producedAt: func(loc *time.Location) *time.Time { return at(runDay, loc, 23*time.Hour+30*time.Minute) },
			update:     feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 15 * time.Minute},
			want:       runDay,
		},
		{
			name:       "a frequency trip's template stop times alone don't put it in service",
			stops:      []string{"00:00:00", freqStopAID, "00:10:00", freqStopBID},
			frequency:  "08:00:00,23:00:00,600,0",
			producedAt: func(loc *time.Location) *time.Time { return at(runDay.AddDays(1), loc, 5*time.Minute) },
			update:     feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 15 * time.Minute},
			want:       runDay,
		},
		{
			name:       "a run in service, 20 min late, is kept over the nearer next run",
			stops:      []string{"00:30:00", freqStopAID, "23:55:00", freqStopBID},
			producedAt: func(loc *time.Location) *time.Time { return at(runDay.AddDays(1), loc, 15*time.Minute) },
			update:     feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 20 * time.Minute},
			want:       runDay,
		},
		{
			name:       "an update midway between two runs goes to the later one",
			stops:      []string{"06:00:00", freqStopAID, "18:00:00", freqStopBID},
			producedAt: func(loc *time.Location) *time.Time { return at(runDay, loc, 0) },
			update:     feedUpdate{stopID: freqStopAID, stopSequence: 1, delay: time.Minute},
			want:       runDay,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, serviceID := time.UTC, freqServiceID
			files := frequencyFixtureFiles()
			if tt.loc != nil {
				loc = tt.loc
				files["agency.txt"] = strings.Replace(files["agency.txt"], ",UTC\n", ","+loc.String()+"\n", 1)
			}
			if tt.weekdaysOnly {
				serviceID = "weekday-service"
				files["calendar.txt"] += serviceID + ",1,1,1,1,1,0,0,20240101,20991231\n"
			}
			update := tt.update
			update.tripID = "nearest-run"
			addTrip(files, serviceID, update.tripID, "", tt.stops...)
			if tt.frequency != "" {
				files["frequencies.txt"] += update.tripID + "," + tt.frequency + "\n"
			}
			producedAt := tt.producedAt(loc)
			api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

			if tt.frequency != "" {
				// A frequency trip's arrival times come from its windows, not
				// its template stop times plus the delay.
				assertUpdateMatchesRun(t, api, update.tripID, tt.want, loc)
				return
			}
			assertPredictedRun(t, api, update, tt.want, loc)
		})
	}
}

// TestUndatedUpdate_LeavesTheNearbyRunScheduled covers a trip whose runs on two
// service dates are both within an hour of the update, which names no vehicle.
// The vehicle built for the update must serve only the run it describes.
func TestUndatedUpdate_LeavesTheNearbyRunScheduled(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			files := frequencyFixtureFiles()
			addTrip(files, freqServiceID, "long-trip", "", "04:30:00", freqStopAID, "27:10:00", freqStopBID)
			// 35 min after runDay's run ends and 45 min before the next one starts.
			nextDay := runDay.AddDays(1)
			producedAt := at(nextDay, time.UTC, 3*time.Hour+45*time.Minute)
			update := feedUpdate{tripID: "long-trip", stopID: freqStopBID, stopSequence: 2, delay: 40 * time.Minute, canceled: canceled}
			api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})
			query := fmt.Sprintf("time=%d&minutesBefore=60&minutesAfter=60", producedAt.UnixMilli())

			status, arrival := singularArrival(t, api, "long-trip", freqStopBID, runDay, time.UTC, "")
			row, listed := pluralArrivals(t, api, "long-trip", freqStopBID, query)[runDay.Midnight(time.UTC).UnixMilli()]
			if canceled {
				assert.Equal(t, http.StatusNotFound, status, "the canceled run is hidden")
				assert.False(t, listed, "the canceled run is not listed")
			} else {
				require.Equal(t, http.StatusOK, status)
				assertPredictedBy(t, arrival, update.delay)
				assertPredictedBy(t, row, update.delay)
			}

			status, arrival = singularArrival(t, api, "long-trip", freqStopAID, nextDay, time.UTC, "")
			require.Equal(t, http.StatusOK, status, "the next run is found")
			assertScheduled(t, arrival)
			row, listed = pluralArrivals(t, api, "long-trip", freqStopAID, query)[nextDay.Midnight(time.UTC).UnixMilli()]
			require.True(t, listed, "the next run is listed")
			assertScheduled(t, row)
		})
	}
}

// TestUndatedUpdate_MatchesByProductionTime has the request arrive just past
// midnight, when the API clock alone would pick the next day's run.
func TestUndatedUpdate_MatchesByProductionTime(t *testing.T) {
	files := frequencyFixtureFiles()
	addTrip(files, freqServiceID, "day-trip", "", "06:00:00", freqStopAID, "18:00:00", freqStopBID)
	producedAt := at(runDay, time.UTC, 24*time.Hour-time.Second)
	update := feedUpdate{tripID: "day-trip", stopID: freqStopBID, stopSequence: 2, delay: 5 * time.Minute}
	api := newRealtimeTestAPI(t, files, producedAt.Add(2*time.Second), testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

	assertUpdateMatchesRun(t, api, update.tripID, runDay, time.UTC)
}

// TestRealtimeReachesItsRun_WhenMidnightIsSkipped uses a date whose local
// midnight doesn't exist: Santiago's clocks went from 00:00 to 01:00.
func TestRealtimeReachesItsRun_WhenMidnightIsSkipped(t *testing.T) {
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	skipped := servicedate.New(2025, 9, 7)
	for _, startDate := range []*servicedate.Date{nil, &skipped} {
		t.Run(fmt.Sprintf("start_date=%t", startDate != nil), func(t *testing.T) {
			files := frequencyFixtureFiles()
			files["agency.txt"] = strings.Replace(files["agency.txt"], ",UTC\n", ","+santiago.String()+"\n", 1)
			addTrip(files, freqServiceID, "morning", "", "08:00:00", freqStopAID, "08:30:00", freqStopBID)
			producedAt := at(skipped, santiago, 8*time.Hour)
			update := feedUpdate{tripID: "morning", stopID: freqStopBID, stopSequence: 2, delay: 5 * time.Minute, startDate: startDate}
			api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

			assertUpdateMatchesRun(t, api, update.tripID, skipped, santiago)
			rows := pluralArrivals(t, api, update.tripID, freqStopBID, fmt.Sprintf("time=%d&minutesAfter=60", producedAt.UnixMilli()))
			require.Len(t, rows, 1, "guard: the run is listed")
			for _, row := range rows {
				assertPredictedBy(t, row, update.delay)
			}
		})
	}
}
