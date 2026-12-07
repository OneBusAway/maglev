package restapi

import (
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

// multiDayServiceDate is the service date every assertion follows. The trip
// runs daily, so other service dates' trips reach the same stops on other days;
// each query window is narrow enough to hold only this service date's visit.
var multiDayServiceDate = time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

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

func createTestApiWithMultiDayTripData(t *testing.T) *RestAPI {
	t.Helper()
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(multiDayServiceDate), "multi-day-trip-fixture.zip", multiDayFixtureFiles())
}

func multiDayFixtureFiles() map[string]string {
	stops := "stop_id,stop_name,stop_lat,stop_lon\n"
	stopTimes := "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n"
	for i, visit := range multiDayVisits {
		lat := strconv.FormatFloat(10+float64(i)*5, 'f', 1, 64)
		stops += visit.stopID + ",Stop " + visit.stopID + "," + lat + ",76.0\n"
		stopTimes += multiDayTripID + "," + visit.stopTime + "," + visit.stopTime + "," + visit.stopID + "," + strconv.Itoa(i+1) + "\n"
	}
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			multiDayAgencyID + ",Multi-day Rail,http://example.com,UTC\n",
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
func multiDayWindow(visit multiDayVisit) url.Values {
	at := multiDayServiceDate.Add(visit.offset)
	return url.Values{
		"time":          {strconv.FormatInt(at.UnixMilli(), 10)},
		"minutesBefore": {"5"},
		"minutesAfter":  {"5"},
	}
}

// requireServiceDateVisit asserts that arrivals hold exactly the fixture
// service date's visit to the stop, at its scheduled time.
func requireServiceDateVisit(t *testing.T, arrivals []models.ArrivalAndDeparture, visit multiDayVisit) {
	t.Helper()
	require.Len(t, arrivals, 1, "the %s stop time of the %s service should be on the board",
		visit.stopTime, multiDayServiceDate.Format(time.DateOnly))

	arrival := arrivals[0]
	assert.Equal(t, utils.FormCombinedID(multiDayAgencyID, multiDayTripID), arrival.TripID)
	assert.Equal(t, utils.FormCombinedID(multiDayAgencyID, visit.stopID), arrival.StopID)
	assert.Equal(t, multiDayServiceDate.UnixMilli(), arrival.ServiceDate.UnixMilli())
	assert.Equal(t, multiDayServiceDate.Add(visit.offset).UnixMilli(), arrival.ScheduledArrivalTime.UnixMilli())
}

func TestArrivalsAndDeparturesForStopHandler_MultiDayTrip(t *testing.T) {
	api := createTestApiWithMultiDayTripData(t)

	for _, visit := range multiDayVisits {
		t.Run(visit.stopTime, func(t *testing.T) {
			stopID := utils.FormCombinedID(multiDayAgencyID, visit.stopID)
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
				arrivalsAndDeparturesURL(stopID, multiDayWindow(visit)))
			require.Equal(t, http.StatusOK, resp.StatusCode)

			requireServiceDateVisit(t, model.Data.Entry.ArrivalsAndDepartures, visit)
		})
	}
}

func TestArrivalsAndDeparturesForLocationHandler_MultiDayTrip(t *testing.T) {
	api := createTestApiWithMultiDayTripData(t)

	for i, visit := range multiDayVisits {
		t.Run(visit.stopTime, func(t *testing.T) {
			center := url.Values{
				"lat":    {strconv.FormatFloat(10+float64(i)*5, 'f', 1, 64)},
				"lon":    {"76.0"},
				"radius": {"1000"},
			}
			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
				arrivalsForLocationURL(center, multiDayWindow(visit)))
			require.Equal(t, http.StatusOK, resp.StatusCode)

			requireServiceDateVisit(t, model.Data.Entry.ArrivalsAndDepartures, visit)
		})
	}
}
