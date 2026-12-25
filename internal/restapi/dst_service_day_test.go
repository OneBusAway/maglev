package restapi

import (
	"fmt"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// dstFiles is one Los Angeles agency with an 08:00 trip that runs only on Sundays.
func dstFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"dst-agency,DST Agency,http://example.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"dst-route,dst-agency,DR,DST Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"dst-svc,0,0,0,0,0,0,1,20260101,20261231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"dst-stop1,Stop One,37.7749,-122.4194\n" +
			"dst-stop2,Stop Two,37.7849,-122.4094\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"dst-route,dst-svc,dst-trip,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"dst-trip,08:00:00,08:00:00,dst-stop1,1\n" +
			"dst-trip,08:30:00,08:30:00,dst-stop2,2\n",
		"frequencies.txt": "trip_id,start_time,end_time,headway_secs,exact_times\n" +
			"dst-trip,08:00:00,09:00:00,600,0\n",
	}
}

type dstFrequency struct {
	StartTime int64 `json:"startTime"`
}

type dstArrival struct {
	ServiceDate          int64         `json:"serviceDate"`
	ScheduledArrivalTime int64         `json:"scheduledArrivalTime"`
	Frequency            *dstFrequency `json:"frequency"`
	TripStatus           *struct {
		ServiceDate int64         `json:"serviceDate"`
		Frequency   *dstFrequency `json:"frequency"`
	} `json:"tripStatus"`
}

func assertDSTArrival(t *testing.T, a dstArrival, start time.Time) {
	t.Helper()
	wantArrival := start.Add(8 * time.Hour).UnixMilli()
	assert.Equal(t, wantArrival, a.ScheduledArrivalTime)
	assert.Equal(t, start.UnixMilli(), a.ServiceDate)
	assert.Equal(t, (8 * time.Hour).Milliseconds(), a.ScheduledArrivalTime-a.ServiceDate)
	require.NotNil(t, a.Frequency)
	assert.Equal(t, wantArrival, a.Frequency.StartTime, "the 08:00 frequency window starts at 08:00 local")
	require.NotNil(t, a.TripStatus)
	assert.Equal(t, start.UnixMilli(), a.TripStatus.ServiceDate)
	require.NotNil(t, a.TripStatus.Frequency)
	assert.Equal(t, wantArrival, a.TripStatus.Frequency.StartTime)
}

type dstArrivalsResponse struct {
	Data struct {
		Entry struct {
			ArrivalsAndDepartures []dstArrival `json:"arrivalsAndDepartures"`
		} `json:"entry"`
	} `json:"data"`
}

type dstArrivalResponse struct {
	Data struct {
		Entry dstArrival `json:"entry"`
	} `json:"data"`
}

func TestArrivalsEndpoints_ServeStopTimesOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	stopID := utils.FormCombinedID("dst-agency", "dst-stop1")
	tripID := utils.FormCombinedID("dst-agency", "dst-trip")

	for _, tc := range []struct {
		name string
		date servicedate.Date
	}{
		{name: "ordinary Sunday", date: servicedate.New(2026, time.November, 8)},
		{name: "fall back", date: servicedate.New(2026, time.November, 1)},
		{name: "spring forward", date: servicedate.New(2026, time.March, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := tc.date.Start(losAngeles)
			now := start.Add(7*time.Hour + 50*time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
				fmt.Sprintf("dst-%s.zip", tc.date), dstFiles())

			_, plural := callAPIHandler[dstArrivalsResponse](t, api, fmt.Sprintf(
				"/api/where/arrivals-and-departures-for-stop/%s.json?key=TEST&minutesBefore=5&minutesAfter=30", stopID))
			arrivals := plural.Data.Entry.ArrivalsAndDepartures
			require.Len(t, arrivals, 1, "the 08:00 Sunday trip is in the 07:45 to 08:20 window")
			assertDSTArrival(t, arrivals[0], start)

			for _, serviceDate := range []int64{arrivals[0].ServiceDate, tc.date.Midnight(losAngeles).UnixMilli()} {
				resp, single := callAPIHandler[dstArrivalResponse](t, api, fmt.Sprintf(
					"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, serviceDate))
				require.Equal(t, 200, resp.StatusCode)
				assertDSTArrival(t, single.Data.Entry, start)
			}
		})
	}
}

type dstTripDetails struct {
	ServiceDate int64         `json:"serviceDate"`
	Frequency   *dstFrequency `json:"frequency"`
	Status      *struct {
		ServiceDate int64         `json:"serviceDate"`
		Frequency   *dstFrequency `json:"frequency"`
	} `json:"status"`
	Schedule *struct {
		Frequency *dstFrequency `json:"frequency"`
	} `json:"schedule"`
}

type dstTripDetailsResponse struct {
	Data struct {
		Entry dstTripDetails `json:"entry"`
	} `json:"data"`
}

func assertDSTTripDetails(t *testing.T, entry dstTripDetails, start time.Time) {
	t.Helper()
	wantFrequencyStart := start.Add(8 * time.Hour).UnixMilli()
	assert.Equal(t, start.UnixMilli(), entry.ServiceDate)
	require.NotNil(t, entry.Frequency)
	assert.Equal(t, wantFrequencyStart, entry.Frequency.StartTime, "the 08:00 frequency window starts at 08:00 local")
	require.NotNil(t, entry.Status)
	assert.Equal(t, start.UnixMilli(), entry.Status.ServiceDate)
	require.NotNil(t, entry.Status.Frequency)
	assert.Equal(t, wantFrequencyStart, entry.Status.Frequency.StartTime)
	require.NotNil(t, entry.Schedule)
	require.NotNil(t, entry.Schedule.Frequency)
	assert.Equal(t, wantFrequencyStart, entry.Schedule.Frequency.StartTime)
}

type dstScheduleStopResponse struct {
	Data struct {
		Entry struct {
			Date               int64 `json:"date"`
			StopRouteSchedules []struct {
				StopRouteDirectionSchedules []struct {
					ScheduleFrequencies []struct {
						StartTime   int64 `json:"startTime"`
						ServiceDate int64 `json:"serviceDate"`
					} `json:"scheduleFrequencies"`
				} `json:"stopRouteDirectionSchedules"`
			} `json:"stopRouteSchedules"`
		} `json:"entry"`
	} `json:"data"`
}

type dstScheduleRouteResponse struct {
	Data struct {
		Entry struct {
			ScheduleDate      int64 `json:"scheduleDate"`
			StopTripGroupings []struct {
				TripsWithStopTimes []struct {
					StopTimes []struct {
						ArrivalTime int64 `json:"arrivalTime"`
					} `json:"stopTimes"`
				} `json:"tripsWithStopTimes"`
			} `json:"stopTripGroupings"`
		} `json:"entry"`
	} `json:"data"`
}

type dstTripListResponse struct {
	Data struct {
		List []struct {
			TripId      string        `json:"tripId"`
			ServiceDate int64         `json:"serviceDate"`
			Frequency   *dstFrequency `json:"frequency"`
			Status      *struct {
				ServiceDate int64 `json:"serviceDate"`
			} `json:"status"`
		} `json:"list"`
	} `json:"data"`
}

func TestTripDetails_AcceptsTheArrivalsServiceDateOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	stopID := utils.FormCombinedID("dst-agency", "dst-stop1")
	tripID := utils.FormCombinedID("dst-agency", "dst-trip")

	for _, date := range []servicedate.Date{
		servicedate.New(2026, time.November, 8),
		servicedate.New(2026, time.November, 1),
		servicedate.New(2026, time.March, 8),
	} {
		t.Run(date.String(), func(t *testing.T) {
			now := date.Start(losAngeles).Add(7*time.Hour + 50*time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
				fmt.Sprintf("dst-details-%s.zip", date), dstFiles())

			_, plural := callAPIHandler[dstArrivalsResponse](t, api, fmt.Sprintf(
				"/api/where/arrivals-and-departures-for-stop/%s.json?key=TEST&minutesBefore=5&minutesAfter=30", stopID))
			require.Len(t, plural.Data.Entry.ArrivalsAndDepartures, 1)

			midnight := date.Midnight(losAngeles)
			for _, serviceDate := range []string{
				fmt.Sprint(plural.Data.Entry.ArrivalsAndDepartures[0].ServiceDate),
				fmt.Sprint(midnight.UnixMilli()),
				midnight.Format("2006-01-02"),
			} {
				resp, details := callAPIHandler[dstTripDetailsResponse](t, api, fmt.Sprintf(
					"/api/where/trip-details/%s.json?key=TEST&serviceDate=%s", tripID, serviceDate))
				require.Equal(t, 200, resp.StatusCode, serviceDate)
				assert.Equal(t, date, servicedate.FromInstant(time.UnixMilli(details.Data.Entry.ServiceDate), losAngeles), serviceDate)
			}
		})
	}
}

func TestArrivalAndDepartureForStop_PicksTheClosestLoopVisitOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	files := dstFiles()
	delete(files, "frequencies.txt")
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"dst-trip,08:00:00,08:00:00,dst-stop1,1\n" +
		"dst-trip,08:30:00,08:30:00,dst-stop2,2\n" +
		"dst-trip,09:00:00,09:00:00,dst-stop1,3\n"

	stopID := utils.FormCombinedID("dst-agency", "dst-stop1")
	tripID := utils.FormCombinedID("dst-agency", "dst-trip")

	for _, tc := range []struct {
		name  string
		date  servicedate.Date
		at    time.Duration
		visit time.Duration
	}{
		{name: "fall back", date: servicedate.New(2026, time.November, 1), at: 8*time.Hour + 20*time.Minute, visit: 8 * time.Hour},
		{name: "spring forward", date: servicedate.New(2026, time.March, 8), at: 8*time.Hour + 40*time.Minute, visit: 9 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := tc.date.Start(losAngeles)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(start.Add(tc.at)),
				fmt.Sprintf("dst-loop-%s.zip", tc.date), files)

			resp, single := callAPIHandler[dstArrivalResponse](t, api, fmt.Sprintf(
				"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, start.UnixMilli()))
			require.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, start.Add(tc.visit).UnixMilli(), single.Data.Entry.ScheduledArrivalTime)
		})
	}
}

func TestServiceDayFromQueryDate(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	spring := servicedate.New(2026, time.March, 8)

	assert.Equal(t, spring, serviceDayFromQueryDate("", losAngeles, spring.Start(losAngeles).Add(8*time.Hour)))
	assert.Equal(t, spring, serviceDayFromQueryDate("2026-03-08", losAngeles, time.Time{}))
	// Start falls on the previous evening. The service date is still March 8.
	assert.Equal(t, spring, serviceDayFromQueryDate(fmt.Sprint(spring.Start(losAngeles).UnixMilli()), losAngeles, time.Time{}))

	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	assert.Equal(t, servicedate.New(2026, time.September, 6), serviceDayFromQueryDate("2026-09-06", santiago, time.Time{}))

	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)
	assert.Equal(t, servicedate.New(2026, time.March, 8), serviceDayFromQueryDate("2026-03-08", havana, time.Time{}))
}

func TestScheduleEndpoints_AddStopTimesToServiceDayStartOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	stopID := utils.FormCombinedID("dst-agency", "dst-stop1")
	routeID := utils.FormCombinedID("dst-agency", "dst-route")

	for _, date := range []servicedate.Date{
		servicedate.New(2026, time.November, 8),
		servicedate.New(2026, time.November, 1),
		servicedate.New(2026, time.March, 8),
	} {
		t.Run(date.String(), func(t *testing.T) {
			start := date.Start(losAngeles)
			calendar := fmt.Sprintf("%04d-%02d-%02d", date.Year, int(date.Month), date.Day)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(start.Add(8*time.Hour)),
				fmt.Sprintf("dst-schedule-%s.zip", date), dstFiles())

			for _, dateParam := range []string{calendar, fmt.Sprint(start.UnixMilli())} {
				resp, schedule := callAPIHandler[dstScheduleStopResponse](t, api, fmt.Sprintf(
					"/api/where/schedule-for-stop/%s.json?key=TEST&date=%s", stopID, dateParam))
				require.Equal(t, 200, resp.StatusCode, dateParam)
				freqs := schedule.Data.Entry.StopRouteSchedules[0].StopRouteDirectionSchedules[0].ScheduleFrequencies
				require.NotEmpty(t, freqs, dateParam)
				assert.Equal(t, start.Add(8*time.Hour).UnixMilli(), freqs[0].StartTime, dateParam)
				assert.Equal(t, start.UnixMilli(), freqs[0].ServiceDate, dateParam)
				if dateParam == calendar {
					assert.Equal(t, date.Midnight(losAngeles).UnixMilli(), schedule.Data.Entry.Date, dateParam)
				} else {
					assert.Equal(t, start.UnixMilli(), schedule.Data.Entry.Date, dateParam)
				}
			}

			resp, routeSchedule := callAPIHandler[dstScheduleRouteResponse](t, api, fmt.Sprintf(
				"/api/where/schedule-for-route/%s.json?key=TEST&date=%s", routeID, calendar))
			require.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, start.UnixMilli(), routeSchedule.Data.Entry.ScheduleDate)
			require.NotEmpty(t, routeSchedule.Data.Entry.StopTripGroupings)
			stopTimes := routeSchedule.Data.Entry.StopTripGroupings[0].TripsWithStopTimes[0].StopTimes
			require.NotEmpty(t, stopTimes)
			assert.Equal(t, int64(8*time.Hour/time.Second), stopTimes[0].ArrivalTime)
			assert.Equal(t, start.Add(8*time.Hour).UnixMilli(), routeSchedule.Data.Entry.ScheduleDate+stopTimes[0].ArrivalTime*1000)
		})
	}
}

func TestTripsForRouteAndLocation_ReportServiceDayStartOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	routeID := utils.FormCombinedID("dst-agency", "dst-route")
	lat := float32(37.7749)
	lon := float32(-122.4194)

	for _, date := range []servicedate.Date{
		servicedate.New(2026, time.November, 8),
		servicedate.New(2026, time.November, 1),
		servicedate.New(2026, time.March, 8),
	} {
		t.Run(date.String(), func(t *testing.T) {
			start := date.Start(losAngeles)
			now := start.Add(8*time.Hour + 10*time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
				fmt.Sprintf("dst-trips-%s.zip", date), dstFiles())
			api.GtfsManager.MockAddVehicleWithOptions("dst-veh", "dst-trip", "dst-route", internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})

			resp, routeTrips := callAPIHandler[dstTripListResponse](t, api, fmt.Sprintf(
				"/api/where/trips-for-route/%s.json?key=TEST", routeID))
			require.Equal(t, 200, resp.StatusCode)
			require.NotEmpty(t, routeTrips.Data.List)
			assert.Equal(t, start.UnixMilli(), routeTrips.Data.List[0].ServiceDate)
			require.NotNil(t, routeTrips.Data.List[0].Status)
			assert.Equal(t, start.UnixMilli(), routeTrips.Data.List[0].Status.ServiceDate)
			require.NotNil(t, routeTrips.Data.List[0].Frequency)
			assert.Equal(t, start.Add(8*time.Hour).UnixMilli(), routeTrips.Data.List[0].Frequency.StartTime)

			resp, located := callAPIHandler[dstTripListResponse](t, api, fmt.Sprintf(
				"/api/where/trips-for-location.json?key=TEST&lat=%f&lon=%f&latSpan=0.05&lonSpan=0.05&includeSchedule=true&includeStatus=true", lat, lon))
			require.Equal(t, 200, resp.StatusCode)
			require.NotEmpty(t, located.Data.List)
			assert.Equal(t, start.UnixMilli(), located.Data.List[0].ServiceDate)
			require.NotNil(t, located.Data.List[0].Status)
			assert.Equal(t, start.UnixMilli(), located.Data.List[0].Status.ServiceDate)
			require.NotNil(t, located.Data.List[0].Frequency)
			assert.Equal(t, start.Add(8*time.Hour).UnixMilli(), located.Data.List[0].Frequency.StartTime)
		})
	}
}

func TestTripForVehicle_AcceptsTheArrivalsServiceDateOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	vehicleID := utils.FormCombinedID("dst-agency", "dst-veh")

	for _, date := range []servicedate.Date{
		servicedate.New(2026, time.November, 8),
		servicedate.New(2026, time.November, 1),
		servicedate.New(2026, time.March, 8),
	} {
		t.Run(date.String(), func(t *testing.T) {
			start := date.Start(losAngeles)
			now := start.Add(8*time.Hour + 10*time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now),
				fmt.Sprintf("dst-vehicle-%s.zip", date), dstFiles())
			api.GtfsManager.MockAddVehicleWithOptions("dst-veh", "dst-trip", "dst-route", internalgtfs.MockVehicleOptions{
				Timestamp: &now,
			})

			midnight := date.Midnight(losAngeles)
			for _, serviceDate := range []string{
				fmt.Sprint(start.UnixMilli()),
				fmt.Sprint(midnight.UnixMilli()),
				midnight.Format("2006-01-02"),
			} {
				resp, details := callAPIHandler[dstTripDetailsResponse](t, api, fmt.Sprintf(
					"/api/where/trip-for-vehicle/%s.json?key=TEST&serviceDate=%s&includeSchedule=true", vehicleID, serviceDate))
				require.Equal(t, 200, resp.StatusCode, serviceDate)
				assert.Equal(t, date, servicedate.FromInstant(time.UnixMilli(details.Data.Entry.ServiceDate), losAngeles), serviceDate)
				require.NotNil(t, details.Data.Entry.Frequency)
				assert.Equal(t, start.Add(8*time.Hour).UnixMilli(), details.Data.Entry.Frequency.StartTime, serviceDate)
			}
		})
	}
}

func TestTripsForRoute_IncludesTripMeasuredFromServiceStartOnSpringForward(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	date := servicedate.New(2026, time.March, 8)
	now := time.Date(2026, time.March, 8, 1, 40, 0, 0, losAngeles)
	require.Equal(t, 2*time.Hour+40*time.Minute, now.Sub(date.Start(losAngeles)))

	files := dstFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
		"dst-route,dst-svc,dst-early,Headsign,0\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"dst-early,02:30:00,02:30:00,dst-stop1,1\n" +
		"dst-early,02:50:00,02:50:00,dst-stop2,2\n"
	delete(files, "frequencies.txt")

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "dst-early-spring.zip", files)
	routeID := utils.FormCombinedID("dst-agency", "dst-route")
	resp, routeTrips := callAPIHandler[dstTripListResponse](t, api, fmt.Sprintf(
		"/api/where/trips-for-route/%s.json?key=TEST", routeID))
	require.Equal(t, 200, resp.StatusCode)
	require.Len(t, routeTrips.Data.List, 1)
	assert.Equal(t, utils.FormCombinedID("dst-agency", "dst-early"), routeTrips.Data.List[0].TripId)
	assert.Equal(t, date.Start(losAngeles).UnixMilli(), routeTrips.Data.List[0].ServiceDate)
	require.NotNil(t, routeTrips.Data.List[0].Status)
	assert.Equal(t, date.Start(losAngeles).UnixMilli(), routeTrips.Data.List[0].Status.ServiceDate)
}

func TestTripEndpoints_ReportServiceDayStartOnDSTServiceDays(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	tripID := utils.FormCombinedID("dst-agency", "dst-trip")
	vehicleID := utils.FormCombinedID("dst-agency", "dst-vehicle")

	for _, tc := range []struct {
		name string
		date servicedate.Date
	}{
		{name: "ordinary Sunday", date: servicedate.New(2026, time.November, 8)},
		{name: "fall back", date: servicedate.New(2026, time.November, 1)},
		{name: "spring forward", date: servicedate.New(2026, time.March, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := tc.date.Start(losAngeles)
			now := start.Add(8*time.Hour + 10*time.Minute)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), fmt.Sprintf("dst-trip-%s.zip", tc.date), dstFiles())
			lat, lon := float32(37.78), float32(-122.41)
			api.GtfsManager.MockAddVehicleWithOptions("dst-vehicle", "dst-trip", "dst-route", internalgtfs.MockVehicleOptions{
				Timestamp: &now,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})

			for _, serviceDate := range []int64{start.UnixMilli(), tc.date.Midnight(losAngeles).UnixMilli()} {
				resp, details := callAPIHandler[dstTripDetailsResponse](t, api, fmt.Sprintf(
					"/api/where/trip-details/%s.json?key=TEST&serviceDate=%d&vehicleId=%s", tripID, serviceDate, vehicleID))
				require.Equal(t, 200, resp.StatusCode)
				assertDSTTripDetails(t, details.Data.Entry, start)
			}

			resp, forVehicle := callAPIHandler[dstTripDetailsResponse](t, api, fmt.Sprintf(
				"/api/where/trip-for-vehicle/%s.json?key=TEST&includeSchedule=true", vehicleID))
			require.Equal(t, 200, resp.StatusCode)
			assertDSTTripDetails(t, forVehicle.Data.Entry, start)
		})
	}
}

// TestTripEndpoints_ScheduleFrequencyAcrossSkippedMidnight covers a service day
// whose local midnight does not exist. Reading the date back from that midnight
// gives the day before, so the schedule must not derive its own service start.
func TestTripEndpoints_ScheduleFrequencyAcrossSkippedMidnight(t *testing.T) {
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	date := servicedate.New(2025, time.September, 7)
	require.NotEqual(t, date, servicedate.Of(date.Midnight(santiago)), "midnight must be skipped")
	start := date.Start(santiago)
	now := start.Add(8 * time.Hour)

	files := frequencyFixtureFiles()
	files["agency.txt"] = "agency_id,agency_name,agency_url,agency_timezone\n" +
		freqAgencyID + ",Frequency Agency,http://example.com,America/Santiago\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "frequency-skipped-midnight.zip", files)
	api.GtfsManager.MockAddVehicleWithOptions("freq-bus", freqTripID, freqRouteID, internalgtfs.MockVehicleOptions{Timestamp: &now})

	for _, path := range []string{
		"trip-details/" + utils.FormCombinedID(freqAgencyID, freqTripID),
		"trip-for-vehicle/" + utils.FormCombinedID(freqAgencyID, "freq-bus"),
	} {
		t.Run(path, func(t *testing.T) {
			resp, details := callAPIHandler[TripDetailsResponse](t, api, fmt.Sprintf(
				"/api/where/%s.json?key=TEST&includeSchedule=true&serviceDate=%s", path, "2025-09-07"))
			require.Equal(t, 200, resp.StatusCode)

			entry := details.Data.Entry
			require.NotNil(t, entry.Schedule)
			require.NotNil(t, entry.Schedule.Frequency)
			assert.Equal(t, start.Add(6*time.Hour).UnixMilli(), entry.Schedule.Frequency.StartTime.UnixMilli())
			assert.Equal(t, entry.Frequency, entry.Schedule.Frequency)
		})
	}
}

// stopsForRouteDSTFiles returns a minimal GTFS feed with an agency in the given
// timezone. The route has two trips: a Sunday-only trip serving "today1" and
// "today2", and a Saturday-only trip serving "yesterday1" and "yesterday2".
// When a Sunday date is requested on stops-for-route, only the Sunday stops
// should be returned — even if that Sunday's local midnight does not exist
// (i.e. the timezone springs clocks forward at midnight).
func stopsForRouteDSTFiles(timezone string) map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A,Test Agency,http://example.com," + timezone + "\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R,A,R,Test Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"sunday-svc,0,0,0,0,0,0,1,20260101,20261231\n" +
			"saturday-svc,0,0,0,0,0,1,0,20260101,20261231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"today1,Today Stop 1,-33.4489,-70.6693\n" +
			"today2,Today Stop 2,-33.4500,-70.6700\n" +
			"yesterday1,Yesterday Stop 1,-33.4510,-70.6710\n" +
			"yesterday2,Yesterday Stop 2,-33.4520,-70.6720\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"R,sunday-svc,today-trip,Today,0\n" +
			"R,saturday-svc,yesterday-trip,Yesterday,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"today-trip,10:00:00,10:00:00,today1,1\n" +
			"today-trip,10:30:00,10:30:00,today2,2\n" +
			"yesterday-trip,10:00:00,10:00:00,yesterday1,1\n" +
			"yesterday-trip,10:30:00,10:30:00,yesterday2,2\n",
	}
}

// stopsForRouteSkipMidnightResponse is a minimal struct for decoding the
// stops-for-route response in the DST regression test.
type stopsForRouteSkipMidnightResponse struct {
	Data struct {
		Entry struct {
			StopIds []string `json:"stopIds"`
		} `json:"entry"`
	} `json:"data"`
}

// TestStopsForRoutePreservesDateAcrossSkippedMidnight verifies that when the
// requested date is a DST spring-forward day whose local midnight does not
// exist, stops-for-route returns only the stops active on that calendar date
// and does not include stops from the previous day.
func TestStopsForRoutePreservesDateAcrossSkippedMidnight(t *testing.T) {
	for _, tc := range []struct {
		name         string
		timezone     string
		calendarDate string
		unixMillis   string
		wantStops    []string
		unwantStops  []string
	}{
		{
			name:         "America/Santiago Sunday 2026-09-06",
			timezone:     "America/Santiago",
			calendarDate: "2026-09-06",
			unixMillis:   "1788706800000", // noon on 2026-09-06 in Santiago
			wantStops:    []string{"A_today1", "A_today2"},
			unwantStops:  []string{"A_yesterday1", "A_yesterday2"},
		},
		{
			name:         "America/Havana Sunday 2026-03-08",
			timezone:     "America/Havana",
			calendarDate: "2026-03-08",
			unixMillis:   "1772985600000", // noon on 2026-03-08 in Havana
			wantStops:    []string{"A_today1", "A_today2"},
			unwantStops:  []string{"A_yesterday1", "A_yesterday2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := stopsForRouteDSTFiles(tc.timezone)
			api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "sfr-dst-"+tc.calendarDate+".zip", files)
			for _, timeParam := range []string{tc.calendarDate, tc.unixMillis} {
				t.Run(timeParam, func(t *testing.T) {
					resp, body := callAPIHandler[stopsForRouteSkipMidnightResponse](t, api,
						"/api/where/stops-for-route/A_R.json?key=TEST&time="+timeParam+"&includePolylines=false")
					require.Equal(t, 200, resp.StatusCode)

					stopIDs := body.Data.Entry.StopIds
					for _, want := range tc.wantStops {
						assert.Contains(t, stopIDs, want, "time=%s: expected stop %s", timeParam, want)
					}
					for _, unwant := range tc.unwantStops {
						assert.NotContains(t, stopIDs, unwant, "time=%s: Saturday stop %s must not appear on Sunday", timeParam, unwant)
					}
				})
			}
		})
	}

	// 1788663600000 is 2026-09-05 23:00:00 -04 in America/Santiago (Saturday night,
	// one hour before the skipped midnight). Verify it returns Saturday's stops,
	// not Sunday's.
	t.Run("America/Santiago Saturday 23:00 before skipped midnight", func(t *testing.T) {
		files := stopsForRouteDSTFiles("America/Santiago")
		api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "sfr-dst-santiago-sat-2300.zip", files)

		resp, body := callAPIHandler[stopsForRouteSkipMidnightResponse](t, api,
			"/api/where/stops-for-route/A_R.json?key=TEST&time=1788663600000&includePolylines=false")
		require.Equal(t, 200, resp.StatusCode)

		stopIDs := body.Data.Entry.StopIds
		assert.Contains(t, stopIDs, "A_yesterday1")
		assert.Contains(t, stopIDs, "A_yesterday2")
		assert.NotContains(t, stopIDs, "A_today1")
		assert.NotContains(t, stopIDs, "A_today2")
	})
}

type arrivalsBlockSeqResponse struct {
	Data struct {
		Entry struct {
			ArrivalsAndDepartures []struct {
				TripID            string `json:"tripId"`
				BlockTripSequence int    `json:"blockTripSequence"`
				TripStatus        struct {
					BlockTripSequence int `json:"blockTripSequence"`
				} `json:"tripStatus"`
			} `json:"arrivalsAndDepartures"`
		} `json:"entry"`
	} `json:"data"`
}

// TestArrivalsBlockTripSequenceAcrossSkippedMidnight verifies that on a DST
// spring-forward day whose local midnight does not exist, arrivals-and-departures-for-stop
// still resolves blockTripSequence for later trips in a Sunday-only block.
func TestArrivalsBlockTripSequenceAcrossSkippedMidnight(t *testing.T) {
	tests := []struct {
		name     string
		timezone string
		date     servicedate.Date
	}{
		{
			name:     "control America/Santiago ordinary Sunday 2026-09-13",
			timezone: "America/Santiago",
			date:     servicedate.New(2026, time.September, 13),
		},
		{
			name:     "control America/Los_Angeles DST Sunday 2026-03-08",
			timezone: "America/Los_Angeles",
			date:     servicedate.New(2026, time.March, 8),
		},
		{
			name:     "America/Santiago skipped midnight Sunday 2026-09-06",
			timezone: "America/Santiago",
			date:     servicedate.New(2026, time.September, 6),
		},
		{
			name:     "America/Havana skipped midnight Sunday 2026-03-08",
			timezone: "America/Havana",
			date:     servicedate.New(2026, time.March, 8),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.timezone)
			require.NoError(t, err)

			files := map[string]string{
				"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
					fmt.Sprintf("A,Agency,http://example.com,%s\n", tc.timezone),
				"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
					"s1,Stop 1,47.60,-122.33\n" +
					"s2,Stop 2,47.61,-122.33\n" +
					"s3,Stop 3,47.62,-122.33\n" +
					"s4,Stop 4,47.63,-122.33\n",
				"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
					"R,A,R1,Route 1,3\n",
				"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
					"sun,0,0,0,0,0,0,1,20260101,20261231\n",
				"trips.txt": "route_id,service_id,trip_id,block_id\n" +
					"R,sun,block-trip-1,B\n" +
					"R,sun,block-trip-2,B\n",
				"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
					"block-trip-1,09:00:00,09:00:00,s1,1\n" +
					"block-trip-1,09:30:00,09:30:00,s2,2\n" +
					"block-trip-2,10:00:00,10:00:00,s3,1\n" +
					"block-trip-2,10:30:00,10:30:00,s4,2\n",
			}

			queryTime := time.Date(tc.date.Year, tc.date.Month, tc.date.Day, 9, 50, 0, 0, loc)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "dst-block-seq-"+tc.date.String()+".zip", files)

			resp, body := callAPIHandler[arrivalsBlockSeqResponse](t, api,
				fmt.Sprintf("/api/where/arrivals-and-departures-for-stop/A_s3.json?key=TEST&time=%d", queryTime.UnixMilli()))
			require.Equal(t, 200, resp.StatusCode)
			require.Len(t, body.Data.Entry.ArrivalsAndDepartures, 1)

			arrival := body.Data.Entry.ArrivalsAndDepartures[0]
			assert.Equal(t, "A_block-trip-2", arrival.TripID)
			assert.Equal(t, 1, arrival.BlockTripSequence, "arrival.blockTripSequence")
			assert.Equal(t, 1, arrival.TripStatus.BlockTripSequence, "tripStatus.blockTripSequence")
		})
	}
}

// TestVehiclesBlockTripSequenceAtSkippedMidnightStartInstant verifies that
// vehicles-for-agency still resolves blockTripSequence when `time` is exactly
// the next service day's Start (23:00 of the previous calendar day on zones
// that skip local midnight). Passing that raw instant into blockTripSequence
// would look up the next day's services via FromInstant; the handler must use
// the calendar service date instead.
func TestVehiclesBlockTripSequenceAtSkippedMidnightStartInstant(t *testing.T) {
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)

	sunday := servicedate.New(2026, time.September, 6)
	startInstant := sunday.Start(santiago) // 2026-09-05 23:00 -04
	require.Equal(t, time.Saturday, startInstant.Weekday())
	require.Equal(t, sunday, servicedate.FromInstant(startInstant, santiago))

	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"A,Agency,http://example.com,America/Santiago\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,47.60,-122.33\n" +
			"s2,Stop 2,47.61,-122.33\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"R,A,R1,Route 1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"sat,0,0,0,0,0,1,0,20260101,20261231\n",
		"trips.txt": "route_id,service_id,trip_id,block_id\n" +
			"R,sat,sat-trip-1,B\n" +
			"R,sat,sat-trip-2,B\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"sat-trip-1,09:00:00,09:00:00,s1,1\n" +
			"sat-trip-1,09:30:00,09:30:00,s2,2\n" +
			"sat-trip-2,22:00:00,22:00:00,s1,1\n" +
			"sat-trip-2,22:30:00,22:30:00,s2,2\n",
	}

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(startInstant),
		"dst-vehicle-block-seq-start.zip", files)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const vehicleID = "v-sat-block"
	api.GtfsManager.MockAddVehicleWithOptions(vehicleID, "sat-trip-2", "R", internalgtfs.MockVehicleOptions{Timestamp: &startInstant})

	params := url.Values{"time": {strconv.FormatInt(startInstant.UnixMilli(), 10)}}
	_, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL("A", params))
	entry := findVehicleStatusByID(model.Data.List, vehicleID)
	require.NotNil(t, entry)
	require.NotNil(t, entry.TripStatus)
	assert.Equal(t, 1, entry.TripStatus.BlockTripSequence,
		"Saturday trip at Sunday's Start instant must keep Saturday's block index, not -1")
}

// TestTripDetailsAndArrivalPreservesDateAcrossSkippedMidnight verifies that
// trip-details and arrival-and-departure-for-stop resolve a Sunday-only trip on
// a DST spring-forward day whose local midnight does not exist, instead of
// returning 404 due to formatting Midnight(loc) as the previous calendar day.
func TestTripDetailsAndArrivalPreservesDateAcrossSkippedMidnight(t *testing.T) {
	for _, tc := range []struct {
		name         string
		timezone     string
		calendarDate string
		noonMillis   string
	}{
		{
			name:         "America/Santiago Sunday 2026-09-06",
			timezone:     "America/Santiago",
			calendarDate: "2026-09-06",
			noonMillis:   "1788706800000", // noon on 2026-09-06 in Santiago
		},
		{
			name:         "America/Havana Sunday 2026-03-08",
			timezone:     "America/Havana",
			calendarDate: "2026-03-08",
			noonMillis:   "1772985600000", // noon on 2026-03-08 in Havana
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := stopsForRouteDSTFiles(tc.timezone)
			api := createTestApiWithGTFSFixture(t, clock.RealClock{}, "td-arr-dst-"+tc.calendarDate+".zip", files)

			for _, sd := range []string{tc.calendarDate, tc.noonMillis} {
				resp, _ := callAPIHandler[map[string]any](t, api,
					"/api/where/trip-details/A_today-trip.json?key=TEST&serviceDate="+sd)
				assert.Equal(t, 200, resp.StatusCode, "trip-details serviceDate=%s", sd)

				respYest, _ := callAPIHandler[map[string]any](t, api,
					"/api/where/trip-details/A_yesterday-trip.json?key=TEST&serviceDate="+sd)
				assert.Equal(t, 404, respYest.StatusCode, "yesterday-trip must 404 on Sunday serviceDate=%s", sd)
			}

			resp, _ := callAPIHandler[map[string]any](t, api,
				fmt.Sprintf("/api/where/arrival-and-departure-for-stop/A_today1.json?key=TEST&tripId=A_today-trip&serviceDate=%s&time=%s",
					tc.noonMillis, tc.noonMillis))
			assert.Equal(t, 200, resp.StatusCode, "arrival-and-departure-for-stop")
		})
	}
}
