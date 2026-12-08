package restapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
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
