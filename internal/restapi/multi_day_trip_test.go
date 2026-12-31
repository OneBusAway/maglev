package restapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// Multi-day fixture identifiers. Long-distance rail runs trips for several
// days, so GTFS writes their later stop times past 48:00:00. No RABA trip runs
// past midnight by more than a few hours, so this fixture supplies one.
const (
	multiDayAgencyID  = "multi-day-agency"
	multiDayRouteID   = "multi-day-route"
	multiDayServiceID = "multi-day-service"
	multiDayTripID    = "multi-day-trip"
)

// multiDayVisit is one stop_time of the multi-day trip and its offset from the
// start of the service date.
type multiDayVisit struct {
	stopID   string
	offset   time.Duration
	stopTime string
}

// multiDayVisits covers each case the arrivals window has to reach: the
// service date itself, the next day (already found through yesterday's
// service), and two and three days later.
var multiDayVisits = []multiDayVisit{
	{stopID: "md-origin", offset: 10 * time.Hour, stopTime: "10:00:00"},
	{stopID: "md-day-two", offset: 30 * time.Hour, stopTime: "30:00:00"},
	{stopID: "md-day-three", offset: 58 * time.Hour, stopTime: "58:00:00"},
	{stopID: "md-day-four", offset: 82 * time.Hour, stopTime: "82:00:00"},
}

// multiDayScenario is the agency timezone the fixture runs in and the service
// date every assertion follows. The trip runs daily, so other service dates'
// trips reach the same stops on other days; each query window is narrow
// enough to hold only this service date's visit.
type multiDayScenario struct {
	name        string
	timezone    string
	serviceDate string // YYYY-MM-DD in the agency timezone
}

// multiDayScenarios covers UTC, a timezone with a half-hour offset, and a
// service date whose later stop times cross the 2025-03-09 spring-forward
// transition in America/Los_Angeles.
var multiDayScenarios = []multiDayScenario{
	{name: "UTC", timezone: "UTC", serviceDate: "2025-06-12"},
	{name: "half-hour offset", timezone: "Asia/Kolkata", serviceDate: "2025-06-12"},
	{name: "across DST start", timezone: "America/Los_Angeles", serviceDate: "2025-03-08"},
}

// serviceDayStart is the instant GTFS stop-time offsets are measured from:
// noon of the service date minus twelve hours, which differs from local
// midnight on DST transition days.
func (s multiDayScenario) serviceDayStart(t *testing.T) time.Time {
	t.Helper()
	location, err := time.LoadLocation(s.timezone)
	require.NoError(t, err)
	date, err := time.ParseInLocation(time.DateOnly, s.serviceDate, location)
	require.NoError(t, err)
	noon := time.Date(date.Year(), date.Month(), date.Day(), 12, 0, 0, 0, location)
	return noon.Add(-12 * time.Hour)
}

func createTestApiWithMultiDayTripData(t *testing.T, scenario multiDayScenario) *RestAPI {
	t.Helper()
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(scenario.serviceDayStart(t)),
		"multi-day-trip-fixture.zip", multiDayFixtureFiles(scenario.timezone))
}

// multiDayStopLat spaces the fixture's stops far apart, so a location query
// around one stop never reaches another.
func multiDayStopLat(index int) string {
	return strconv.FormatFloat(10+float64(index)*5, 'f', 1, 64)
}

func multiDayFixtureFiles(timezone string) map[string]string {
	stops := "stop_id,stop_name,stop_lat,stop_lon\n"
	stopTimes := "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n"
	for i, visit := range multiDayVisits {
		stops += visit.stopID + ",Stop " + visit.stopID + "," + multiDayStopLat(i) + ",76.0\n"
		stopTimes += multiDayTripID + "," + visit.stopTime + "," + visit.stopTime + "," + visit.stopID + "," + strconv.Itoa(i+1) + "\n"
	}
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			multiDayAgencyID + ",Multi-day Rail,http://example.com," + timezone + "\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			multiDayRouteID + "," + multiDayAgencyID + ",MD,Multi-day Route,2\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			multiDayServiceID + ",1,1,1,1,1,1,1,20240101,20991231\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign\n" +
			multiDayRouteID + "," + multiDayServiceID + "," + multiDayTripID + ",Day Four\n",
		"stops.txt":      stops,
		"stop_times.txt": stopTimes,
	}
}

// multiDayWindow is a ten-minute window centred on the visit, as query params.
func multiDayWindow(serviceDayStart time.Time, visit multiDayVisit) url.Values {
	at := serviceDayStart.Add(visit.offset)
	return url.Values{
		"time":          {strconv.FormatInt(at.UnixMilli(), 10)},
		"minutesBefore": {"5"},
		"minutesAfter":  {"5"},
	}
}

// requireServiceDateVisit asserts that arrivals hold exactly the scenario
// service date's visit to the stop, at its scheduled time.
func requireServiceDateVisit(t *testing.T, arrivals []models.ArrivalAndDeparture, scenario multiDayScenario, serviceDayStart time.Time, visit multiDayVisit) {
	t.Helper()
	require.Len(t, arrivals, 1, "the %s stop time of the %s service should be on the board",
		visit.stopTime, scenario.serviceDate)

	arrival := arrivals[0]
	assert.Equal(t, utils.FormCombinedID(multiDayAgencyID, multiDayTripID), arrival.TripID)
	assert.Equal(t, utils.FormCombinedID(multiDayAgencyID, visit.stopID), arrival.StopID)
	assert.Equal(t, serviceDayStart.UnixMilli(), arrival.ServiceDate.UnixMilli())
	assert.Equal(t, serviceDayStart.Add(visit.offset).UnixMilli(), arrival.ScheduledArrivalTime.UnixMilli())
}

func TestArrivalsAndDeparturesForStopHandler_MultiDayTrip(t *testing.T) {
	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			api := createTestApiWithMultiDayTripData(t, scenario)
			serviceDayStart := scenario.serviceDayStart(t)

			for _, visit := range multiDayVisits {
				t.Run(visit.stopTime, func(t *testing.T) {
					stopID := utils.FormCombinedID(multiDayAgencyID, visit.stopID)
					resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
						arrivalsAndDeparturesURL(stopID, multiDayWindow(serviceDayStart, visit)))
					require.Equal(t, http.StatusOK, resp.StatusCode)

					requireServiceDateVisit(t, model.Data.Entry.ArrivalsAndDepartures, scenario, serviceDayStart, visit)
				})
			}
		})
	}
}

// TestLatestDepartureForStopsPastSQLiteLimit sends more stop IDs than one
// statement can bind. latestDepartureForStops logs a failed query and returns
// zero, so only a real fixture stop in a later batch, reporting its 82:00:00
// departure, shows the batches ran and their maxima were combined.
func TestLatestDepartureForStopsPastSQLiteLimit(t *testing.T) {
	api := createTestApiWithMultiDayTripData(t, multiDayScenarios[0])

	const pastSQLiteLimit = 32767
	stopIDs := make([]string, pastSQLiteLimit)
	for i := range stopIDs {
		stopIDs[i] = fmt.Sprintf("synthetic_stop_%05d", i)
	}
	lastVisit := multiDayVisits[len(multiDayVisits)-1]
	stopIDs[pastSQLiteLimit-1] = lastVisit.stopID

	latest := api.latestDepartureForStops(context.Background(), stopIDs)
	assert.Equal(t, lastVisit.offset, latest)
}

// TestArrivalsAndDeparturesForStopHandler_MultiDayTripImportedByAnotherProcess
// starts one server on a feed whose trips end by the next day. A second server
// on the same database file then imports a feed whose trip runs for four days.
// The first server must return the later days' arrivals without reloading, though
// it has already answered from the shorter feed and could have cached its bound.
func TestArrivalsAndDeparturesForStopHandler_MultiDayTripImportedByAnotherProcess(t *testing.T) {
	scenario := multiDayScenarios[0]
	serviceDayStart := scenario.serviceDayStart(t)
	mockClock := clock.NewMockClock(serviceDayStart)
	dbPath := filepath.Join(t.TempDir(), "shared.db")

	shortFeed := multiDayFixtureFiles(scenario.timezone)
	shortFeed["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		multiDayTripID + ",10:00:00,10:00:00,md-origin,1\n" +
		multiDayTripID + ",30:00:00,30:00:00,md-day-two,2\n"
	api := createTestApiWithGTFSFixtureAt(t, mockClock, dbPath, "short-feed.zip", shortFeed)

	requireVisit := func(t *testing.T, visit multiDayVisit) {
		t.Helper()
		stopID := utils.FormCombinedID(multiDayAgencyID, visit.stopID)
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
			arrivalsAndDeparturesURL(stopID, multiDayWindow(serviceDayStart, visit)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		requireServiceDateVisit(t, model.Data.Entry.ArrivalsAndDepartures, scenario, serviceDayStart, visit)
	}
	dayTwoVisit := multiDayVisits[1]
	require.Equal(t, "30:00:00", dayTwoVisit.stopTime)
	requireVisit(t, dayTwoVisit)

	createTestApiWithGTFSFixtureAt(t, mockClock, dbPath, "multi-day-feed.zip", multiDayFixtureFiles(scenario.timezone))

	for _, visit := range multiDayVisits {
		t.Run(visit.stopTime, func(t *testing.T) {
			requireVisit(t, visit)
		})
	}
}

// namedQueryDB counts the single-row queries run under each sqlc name.
type namedQueryDB struct {
	gtfsdb.DBTX
	runs map[string]int
}

func (db *namedQueryDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if fields := strings.Fields(query); len(fields) > 2 && fields[1] == "name:" {
		db.runs[fields[2]]++
	}
	return db.DBTX.QueryRowContext(ctx, query, args...)
}

func swapInNamedQueryDB(t *testing.T, api *RestAPI) *namedQueryDB {
	t.Helper()
	db := api.GtfsManager.GtfsDB
	original := db.Queries
	t.Cleanup(func() { db.Queries = original })
	counter := &namedQueryDB{DBTX: db.DB, runs: make(map[string]int)}
	db.Queries = gtfsdb.New(counter)
	return counter
}

// TestArrivalsAndDeparturesForStopHandler_ReadsLatestTripDepartureOnce asks for
// a stop served by agencies in two time zones, whose windows are read apart.
func TestArrivalsAndDeparturesForStopHandler_ReadsLatestTripDepartureOnce(t *testing.T) {
	scenario := multiDayScenarios[0]
	serviceDayStart := scenario.serviceDayStart(t)
	lastVisit := multiDayVisits[len(multiDayVisits)-1]

	files := multiDayFixtureFiles(scenario.timezone)
	files["agency.txt"] += "kolkata-agency,Kolkata Bus,http://example.com,Asia/Kolkata\n"
	files["routes.txt"] += "kolkata-route,kolkata-agency,K,Kolkata Route,3\n"
	files["trips.txt"] += "kolkata-route," + multiDayServiceID + ",kolkata-trip,Kolkata\n"
	// 15:30 in Kolkata is 10:00 UTC, when the multi-day trip stops here.
	files["stop_times.txt"] += "kolkata-trip,15:30:00,15:30:00," + lastVisit.stopID + ",1\n" +
		"kolkata-trip,16:00:00,16:00:00,md-origin,2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(serviceDayStart), "two-time-zones.zip", files)
	counter := swapInNamedQueryDB(t, api)

	stopID := utils.FormCombinedID(multiDayAgencyID, lastVisit.stopID)
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(stopID, multiDayWindow(serviceDayStart, lastVisit)))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	assert.Len(t, model.Data.Entry.ArrivalsAndDepartures, 2)
	assert.Equal(t, 1, counter.runs["GetLatestTripDeparture"])
	assert.Equal(t, 2, counter.runs["GetLatestDepartureForStops"], "each time zone has its own window")
}

// TestArrivalsAndDeparturesForLocationHandler_ReadsLatestTripDepartureOnce
// searches an area served by two agencies. The feed's latest departure is one
// value for both, but how far back to look depends on each agency's own stops.
func TestArrivalsAndDeparturesForLocationHandler_ReadsLatestTripDepartureOnce(t *testing.T) {
	scenario := multiDayScenarios[0]
	serviceDayStart := scenario.serviceDayStart(t)
	lastIndex := len(multiDayVisits) - 1
	lastVisit := multiDayVisits[lastIndex]

	files := multiDayFixtureFiles(scenario.timezone)
	files["agency.txt"] += "daily-agency,Daily Bus,http://example.com," + scenario.timezone + "\n"
	files["routes.txt"] += "daily-route,daily-agency,D,Daily Route,3\n"
	files["trips.txt"] += "daily-route," + multiDayServiceID + ",daily-trip,Daily\n"
	files["stops.txt"] += "daily-stop,Daily Stop," + multiDayStopLat(lastIndex) + ",76.0005\n"
	files["stop_times.txt"] += "daily-trip,10:00:00,10:00:00,daily-stop,1\n" +
		"daily-trip,10:30:00,10:30:00,md-origin,2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(serviceDayStart), "two-agencies.zip", files)

	counter := swapInNamedQueryDB(t, api)

	center := url.Values{"lat": {multiDayStopLat(lastIndex)}, "lon": {"76.0"}, "radius": {"1000"}}
	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		arrivalsForLocationURL(center, multiDayWindow(serviceDayStart, lastVisit)))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var tripIDs []string
	for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
		tripIDs = append(tripIDs, arrival.TripID)
	}
	assert.ElementsMatch(t, []string{multiDayAgencyID + "_" + multiDayTripID, "daily-agency_daily-trip"}, tripIDs)
	assert.Equal(t, 1, counter.runs["GetLatestTripDeparture"])
	assert.Equal(t, 2, counter.runs["GetLatestDepartureForStops"], "each agency reads its own stops")
}

// TestFirstServiceDayOffset checks how far back arrivals look, and that a feed
// whose trips all end by the next day costs one query, not the per-stop one too.
func TestFirstServiceDayOffset(t *testing.T) {
	scenario := multiDayScenarios[0]
	serviceDayStart := scenario.serviceDayStart(t)
	lastVisit := multiDayVisits[len(multiDayVisits)-1]
	windowStart := serviceDayStart.Add(lastVisit.offset)
	firstOffset := func(api *RestAPI, stopID string) int {
		return api.firstServiceDayOffset(context.Background(), api.latestTripDeparture(context.Background()), servicedate.Of(windowStart), time.UTC, windowStart, []string{stopID})
	}

	t.Run("feed ends by the next day", func(t *testing.T) {
		api := createTestApi(t)
		counter := swapInQueryCounter(t, api)

		assert.Equal(t, yesterdayOffset, firstOffset(api, "any-stop"))
		assert.EqualValues(t, 1, counter.count.Load())
	})

	t.Run("feed runs for several days", func(t *testing.T) {
		api := createTestApiWithMultiDayTripData(t, scenario)

		assert.Equal(t, -3, firstOffset(api, lastVisit.stopID))
		assert.Equal(t, yesterdayOffset, firstOffset(api, "md-origin"))
	})

	t.Run("failed feed query falls back to the stops", func(t *testing.T) {
		api := createTestApiWithMultiDayTripData(t, scenario)
		_, err := api.GtfsManager.GtfsDB.DB.Exec(`ALTER TABLE trips RENAME COLUMN max_departure_time TO renamed_max_departure_time`)
		require.NoError(t, err)
		require.False(t, api.latestTripDeparture(context.Background()).known)

		assert.Equal(t, -3, firstOffset(api, lastVisit.stopID))
	})
}

func TestArrivalsAndDeparturesForLocationHandler_MultiDayTrip(t *testing.T) {
	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			api := createTestApiWithMultiDayTripData(t, scenario)
			serviceDayStart := scenario.serviceDayStart(t)

			for i, visit := range multiDayVisits {
				t.Run(visit.stopTime, func(t *testing.T) {
					center := url.Values{"lat": {multiDayStopLat(i)}, "lon": {"76.0"}, "radius": {"1000"}}
					resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
						arrivalsForLocationURL(center, multiDayWindow(serviceDayStart, visit)))
					require.Equal(t, http.StatusOK, resp.StatusCode)

					requireServiceDateVisit(t, model.Data.Entry.ArrivalsAndDepartures, scenario, serviceDayStart, visit)
				})
			}
		})
	}
}

// createTestApiWithMultiDayTripOnWeekdays runs the multi-day trip only on the
// calendar.txt weekday flags given (Monday first).
func createTestApiWithMultiDayTripOnWeekdays(t *testing.T, scenario multiDayScenario, weekdays string) *RestAPI {
	t.Helper()
	files := multiDayFixtureFiles(scenario.timezone)
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		multiDayServiceID + "," + weekdays + ",20240101,20991231\n"
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(scenario.serviceDayStart(t)),
		"multi-day-trip-weekdays-fixture.zip", files)
}

// TestTripDetailsHandler_MultiDayTripResolvesRunningInstance covers a request
// without serviceDate or vehicleId for a trip that runs from 10:00:00 to
// 82:00:00. The response describes the newest instance running at the query
// time, however many days ago it started, and keeps the query day when none is.
func TestTripDetailsHandler_MultiDayTripResolvesRunningInstance(t *testing.T) {
	const (
		daily        = "1,1,1,1,1,1,1"
		thursdayOnly = "0,0,0,1,0,0,0"
		saturdayOnly = "0,0,0,0,0,1,0"
	)
	utc, acrossDST := multiDayScenarios[0], multiDayScenarios[2]
	tests := []struct {
		name            string
		scenario        multiDayScenario
		weekdays        string
		offset          time.Duration // query time, from the scenario's service day start
		wantServiceDate string
		wantStatus      bool
	}{
		{name: "weekly, on its service date", scenario: utc, weekdays: thursdayOnly, offset: 20 * time.Hour, wantServiceDate: "2025-06-12", wantStatus: true},
		{name: "weekly, one day later", scenario: utc, weekdays: thursdayOnly, offset: 45 * time.Hour, wantServiceDate: "2025-06-12", wantStatus: true},
		{name: "weekly, two days later", scenario: utc, weekdays: thursdayOnly, offset: 57 * time.Hour, wantServiceDate: "2025-06-12", wantStatus: true},
		{name: "weekly, three days later", scenario: utc, weekdays: thursdayOnly, offset: 81 * time.Hour, wantServiceDate: "2025-06-12", wantStatus: true},
		{name: "weekly, after its last stop", scenario: utc, weekdays: thursdayOnly, offset: 83 * time.Hour, wantServiceDate: "2025-06-15", wantStatus: false},
		{name: "daily, before the query day's instance starts", scenario: utc, weekdays: daily, offset: 57 * time.Hour, wantServiceDate: "2025-06-13", wantStatus: true},
		{name: "daily, once the query day's instance runs", scenario: utc, weekdays: daily, offset: 59 * time.Hour, wantServiceDate: "2025-06-14", wantStatus: true},
		// The clocks skip an hour on March 9, so counting 24-hour days back from
		// the query day would put this time past the trip's last stop.
		{name: "weekly across DST start, near its last stop", scenario: acrossDST, weekdays: saturdayOnly, offset: 81*time.Hour + 45*time.Minute, wantServiceDate: "2025-03-08", wantStatus: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithMultiDayTripOnWeekdays(t, tt.scenario, tt.weekdays)
			queryTime := tt.scenario.serviceDayStart(t).Add(tt.offset)
			wantServiceDate, err := time.ParseInLocation(time.DateOnly, tt.wantServiceDate, queryTime.Location())
			require.NoError(t, err)

			tripID := utils.FormCombinedID(multiDayAgencyID, multiDayTripID)
			resp, model := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/"+tripID+".json?key=TEST&time="+
				strconv.FormatInt(queryTime.UnixMilli(), 10))
			require.Equal(t, http.StatusOK, resp.StatusCode)

			entry := model.Data.Entry
			assert.Equal(t, wantServiceDate.UnixMilli(), entry.ServiceDate.UnixMilli())
			assert.Equal(t, tt.wantStatus, entry.Status != nil, "status present")
		})
	}
}

// TestPositionVehicleServiceDate_MultiDayTrip checks a vehicle that reports no
// start_date, two days into a weekly trip, on the endpoints that look the date
// up from a vehicle.
func TestPositionVehicleServiceDate_MultiDayTrip(t *testing.T) {
	scenario := multiDayScenarios[0]
	serviceDayStart := scenario.serviceDayStart(t)
	queryTime := serviceDayStart.Add(57 * time.Hour)
	api := createTestApiWithMultiDayTripOnWeekdays(t, scenario, "0,0,0,1,0,0,0")
	api.Clock = clock.NewMockClock(queryTime)
	api.GtfsManager.MockSetAgencyVehicles("multi-day-feed", multiDayAgencyID, []gtfs.Vehicle{{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Trip:      &gtfs.Trip{ID: gtfs.TripID{ID: multiDayTripID, RouteID: multiDayRouteID}},
		Timestamp: &queryTime,
	}})

	vehicleID := utils.FormCombinedID(multiDayAgencyID, "v1")
	tripID := utils.FormCombinedID(multiDayAgencyID, multiDayTripID)
	for endpoint, url := range map[string]string{
		"trip-for-vehicle": "/api/where/trip-for-vehicle/" + vehicleID + ".json?key=TEST",
		"trip-details":     "/api/where/trip-details/" + tripID + ".json?key=TEST&vehicleId=" + vehicleID,
	} {
		t.Run(endpoint, func(t *testing.T) {
			resp, model := callAPIHandler[TripDetailsResponse](t, api, url)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, serviceDayStart.UnixMilli(), model.Data.Entry.ServiceDate.UnixMilli())
			require.NotNil(t, model.Data.Entry.Status)
			assert.Equal(t, vehicleID, model.Data.Entry.Status.VehicleID)
		})
	}

	t.Run("vehicles-for-agency", func(t *testing.T) {
		resp, model := callAPIHandler[VehiclesForAgencyResponse](t, api, vehiclesForAgencyURL(multiDayAgencyID))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		entry := findVehicleStatusByID(model.Data.List, "v1")
		require.NotNil(t, entry)
		require.NotNil(t, entry.TripStatus)
		assert.Equal(t, serviceDayStart.UnixMilli(), entry.TripStatus.ServiceDate.UnixMilli())
		assert.Equal(t, utils.FormCombinedID(multiDayAgencyID, "md-day-three"), entry.TripStatus.NextStop)
	})
}
