package restapi

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

// arrivalsForLocationCenter is Stop4062's position. A 2.5 km radius around it
// covers a cluster of RABA stops with scheduled service at arrivalsTestClock.
var arrivalsForLocationCenter = url.Values{
	"lat":    {"40.539367"},
	"lon":    {"-122.34952"},
	"radius": {"2500"},
}

func arrivalsForLocationURL(params ...url.Values) string {
	q := url.Values{"key": {"TEST"}, "minutesBefore": {"60"}, "minutesAfter": {"240"}}
	for _, p := range params {
		maps.Copy(q, p)
	}
	return "/api/where/arrivals-and-departures-for-location.json?" + q.Encode()
}

// callArrivalsForLocation issues a request centred on arrivalsForLocationCenter
// with the given overrides applied on top.
func callArrivalsForLocation(t testing.TB, api *RestAPI, overrides ...url.Values) (*http.Response, ArrivalsAndDeparturesForLocationResponse) {
	t.Helper()
	params := append([]url.Values{arrivalsForLocationCenter}, overrides...)
	return callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, arrivalsForLocationURL(params...))
}

func TestArrivalsAndDeparturesForLocationRequiresValidAPIKey(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=invalid&lat=40.5&lon=-122.3")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
}

func TestArrivalsAndDeparturesForLocationValidation(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	tests := []struct {
		name       string
		query      url.Values
		wantFields []string
	}{
		{"missing lat and lon", url.Values{}, []string{"lat", "lon"}},
		{"missing lon", url.Values{"lat": {"40.539367"}}, []string{"lon"}},
		{"missing lat", url.Values{"lon": {"-122.34952"}}, []string{"lat"}},
		{"invalid latitude", url.Values{"lat": {"99"}, "lon": {"-122.34952"}}, []string{"lat"}},
		{"invalid longitude", url.Values{"lat": {"40.539367"}, "lon": {"-999"}}, []string{"lon"}},
		{"non-numeric time", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "time": {"soon"}}, []string{"time"}},
		{"negative time", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "time": {"-1"}}, []string{"time"}},
		{"signed time", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "time": {"+1749837600000"}}, []string{"time"}},
		{"date-only time", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "time": {"2025-06-13"}}, []string{"time"}},
		{"zero maxCount", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "maxCount": {"0"}}, []string{"maxCount"}},
		{"negative minutesBefore", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "minutesBefore": {"-5"}}, []string{"minutesBefore"}},
		{"invalid frequencyMinutesBefore", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "frequencyMinutesBefore": {"invalid"}}, []string{"frequencyMinutesBefore"}},
		{"invalid frequencyMinutesAfter", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "frequencyMinutesAfter": {"invalid"}}, []string{"frequencyMinutesAfter"}},
		{"negative frequencyMinutesBefore", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "frequencyMinutesBefore": {"-1"}}, []string{"frequencyMinutesBefore"}},
		{"negative frequencyMinutesAfter", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "frequencyMinutesAfter": {"-1"}}, []string{"frequencyMinutesAfter"}},
		{"non-numeric routeType", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "routeType": {"bus"}}, []string{"routeType"}},
		{"overflow routeType positive", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "routeType": {"99999999999"}}, []string{"routeType"}},
		{"overflow routeType int32 max plus one", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "routeType": {"2147483648"}}, []string{"routeType"}},
		{"overflow routeType int32 min minus one", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "routeType": {"-2147483649"}}, []string{"routeType"}},
		{"non-boolean emptyReturnsNotFound", url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}, "emptyReturnsNotFound": {"maybe"}}, []string{"emptyReturnsNotFound"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := url.Values{"key": {"TEST"}}
			maps.Copy(q, tt.query)
			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
				"/api/where/arrivals-and-departures-for-location.json?"+q.Encode())

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			for _, field := range tt.wantFields {
				assert.Contains(t, model.Data.FieldErrors, field)
				// The invalid (unparseable) frequency-window values share
				// parseMinutesValue, which now matches Java's field-error
				// wording; negative values keep the non-negative message.
				if tt.query.Get(field) == "invalid" &&
					(field == "frequencyMinutesBefore" || field == "frequencyMinutesAfter") {
					assert.Equal(t, `Invalid field value for field "`+field+`".`, model.Data.FieldErrors[field][0])
				}
			}
		})
	}
}

// time accepts yyyy-MM-dd_HH-mm-ss in the agency timezone, like Java. The
// arrivals must cluster around the requested hour, proving the value was read
// as a datetime rather than ignored in favor of the clock.
func TestArrivalsAndDeparturesForLocationAcceptsDateTimeFormat(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		arrivalsForLocationURL(url.Values{
			"lat":    {"40.539367"},
			"lon":    {"-122.34952"},
			"radius": {"2500"},
			"time":   {"2025-06-13_08-00-00"},
		}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.FieldErrors)

	arrivals := model.Data.Entry.ArrivalsAndDepartures
	require.NotEmpty(t, arrivals, "Friday 08:00 must have scheduled service on the fixture")

	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	// The shared URL helper requests minutesBefore=60 and minutesAfter=240.
	windowStart := time.Date(2025, 6, 13, 7, 0, 0, 0, loc).UnixMilli()
	windowEnd := time.Date(2025, 6, 13, 12, 0, 0, 0, loc).UnixMilli()
	for _, a := range arrivals {
		scheduled := a.ScheduledArrivalTime.UnixMilli()
		assert.GreaterOrEqual(t, scheduled, windowStart, "arrival scheduled before the requested window")
		assert.LessOrEqual(t, scheduled, windowEnd, "arrival scheduled after the requested window")
	}
}

// Java treats time=0 as "not supplied" (SystemTime.currentTimeMillis). With a
// mock clock pinned to a fixture service day, omitted time and time=0 must
// return the same non-empty results — not the empty set for 1970-01-01.
func TestArrivalsAndDeparturesForLocationTimeZeroMatchesOmitted(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	respOmit, omit := callArrivalsForLocation(t, api)
	respZero, zero := callArrivalsForLocation(t, api, url.Values{"time": {"0"}})

	require.Equal(t, http.StatusOK, respOmit.StatusCode)
	require.Equal(t, http.StatusOK, respZero.StatusCode)
	assert.Empty(t, omit.Data.FieldErrors)
	assert.Empty(t, zero.Data.FieldErrors)

	omitEntry := omit.Data.Entry
	zeroEntry := zero.Data.Entry
	require.NotEmpty(t, omitEntry.ArrivalsAndDepartures, "fixture date must have arrivals when time is omitted")
	require.NotEmpty(t, zeroEntry.ArrivalsAndDepartures, "time=0 must use now, not 1970-01-01")

	assert.Equal(t, omitEntry.StopIDs, zeroEntry.StopIDs)
	assert.Equal(t, omitEntry.NearbyStopIDs, zeroEntry.NearbyStopIDs)
	require.Equal(t, len(omitEntry.ArrivalsAndDepartures), len(zeroEntry.ArrivalsAndDepartures))
	for i := range omitEntry.ArrivalsAndDepartures {
		a, b := omitEntry.ArrivalsAndDepartures[i], zeroEntry.ArrivalsAndDepartures[i]
		assert.Equal(t, a.TripID, b.TripID, "arrival[%d].TripID", i)
		assert.Equal(t, a.StopID, b.StopID, "arrival[%d].StopID", i)
		assert.Equal(t, a.ServiceDate, b.ServiceDate, "arrival[%d].ServiceDate", i)
		assert.Equal(t, a.ScheduledArrivalTime, b.ScheduledArrivalTime, "arrival[%d].ScheduledArrivalTime", i)
	}
}

func TestArrivalsAndDeparturesForLocationEndToEnd(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callArrivalsForLocation(t, api)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.Equal(t, models.APIVersion, model.Version)

	entry := model.Data.Entry
	require.NotEmpty(t, entry.StopIDs, "the 2.5km RABA cluster should contain stops")
	require.NotEmpty(t, entry.ArrivalsAndDepartures, "fixture should produce arrivals in the test window")

	// stopIds must be deduplicated. The Java server emits every matched stop
	// twice; we deliberately do not reproduce that.
	seen := make(map[string]bool, len(entry.StopIDs))
	for _, id := range entry.StopIDs {
		assert.False(t, seen[id], "stopIds must not repeat %s", id)
		seen[id] = true
	}

	// Every stop the entry names must resolve in references.
	referencedStops := make(map[string]bool, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		referencedStops[s.ID] = true
	}
	for _, id := range entry.StopIDs {
		assert.True(t, referencedStops[id], "stopIds entry %s must resolve in references.stops", id)
	}
	for _, n := range entry.NearbyStopIDs {
		assert.True(t, referencedStops[n.StopID], "nearby stop %s must resolve in references.stops", n.StopID)
	}

	for i, a := range entry.ArrivalsAndDepartures {
		assert.NotEmpty(t, a.StopID, "arrival[%d].StopID", i)
		assert.NotEmpty(t, a.RouteID, "arrival[%d].RouteID", i)
		assert.NotEmpty(t, a.TripID, "arrival[%d].TripID", i)
		assert.True(t, seen[a.StopID], "arrival[%d] is at %s, which must appear in stopIds", i, a.StopID)
	}

	require.NotEmpty(t, model.Data.References.Agencies)
	require.NotEmpty(t, model.Data.References.Routes)
	require.NotEmpty(t, model.Data.References.Trips)
}

func TestArrivalsAndDeparturesForLocationIncludesStopAlertsWithoutArrivals(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agencyID, stopID, err := utils.ExtractAgencyIDAndCodeID(testdata.Stop4062.ID)
	require.NoError(t, err)

	const alertID = "location-no-arrivals-stop-alert"
	api.GtfsManager.AddAlertForTest(gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopID}},
		Header:           []gtfs.AlertText{{Text: "Stop alert without arrivals", Language: "en"}},
	})

	quietTime := time.Date(2025, 6, 13, 3, 0, 0, 0, arrivalsTestClock.Location())
	resp, model := callArrivalsForLocation(t, api, url.Values{
		"time":          {strconv.FormatInt(quietTime.UnixMilli(), 10)},
		"minutesBefore": {"0"},
		"minutesAfter":  {"0"},
	})

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"the quiet-time query must have no arrivals")

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	assert.Contains(t, model.Data.Entry.SituationIDs, wantSituationID)
	referenced := slices.ContainsFunc(model.Data.References.Situations, func(situation models.Situation) bool {
		return situation.ID == wantSituationID
	})
	assert.True(t, referenced, "the stop alert must resolve in references.situations")
}

func TestArrivalsAndDeparturesForLocationIncludesAgencyAlertsWithoutArrivals(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agencyID := testdata.Raba.ID
	const alertID = "location-no-arrivals-agency-alert"
	api.GtfsManager.AddAlertForTest(gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agencyID}},
		Header:           []gtfs.AlertText{{Text: "Agency alert without arrivals", Language: "en"}},
	})

	quietTime := time.Date(2025, 6, 13, 3, 0, 0, 0, arrivalsTestClock.Location())
	resp, model := callArrivalsForLocation(t, api, url.Values{
		"time":          {strconv.FormatInt(quietTime.UnixMilli(), 10)},
		"minutesBefore": {"0"},
		"minutesAfter":  {"0"},
	})

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"the quiet-time query must have no arrivals")

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	assert.Contains(t, model.Data.Entry.SituationIDs, wantSituationID)
	referenced := slices.ContainsFunc(model.Data.References.Situations, func(situation models.Situation) bool {
		return situation.ID == wantSituationID
	})
	assert.True(t, referenced, "the agency alert must resolve in references.situations")
}

// stopIds come nearest first so maxCount truncation drops the farthest
// stops; arrivals group by stop in the same order with best-arrival-time
// order inside each stop.
func TestArrivalsAndDeparturesForLocationOrdersNearestStopFirst(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, model := callArrivalsForLocation(t, api)
	entry := model.Data.Entry
	require.Greater(t, len(entry.StopIDs), 1, "need at least two stops to check ordering")
	require.Greater(t, len(entry.ArrivalsAndDepartures), 1, "need at least two arrivals to check ordering")

	coords := make(map[string]models.Stop, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		coords[s.ID] = s
	}
	distance := func(id string) float64 {
		s, ok := coords[id]
		require.True(t, ok, "stop %s must resolve in references.stops", id)
		return utils.Distance(40.539367, -122.34952, s.Lat, s.Lon)
	}

	for i := 1; i < len(entry.StopIDs); i++ {
		assert.LessOrEqual(t, distance(entry.StopIDs[i-1]), distance(entry.StopIDs[i]),
			"stopIds must be ordered nearest first")
	}

	effective := func(a models.ArrivalAndDeparture) int64 {
		if a.PredictedArrivalTime.UnixMilli() > 0 {
			return a.PredictedArrivalTime.UnixMilli()
		}
		return a.ScheduledArrivalTime.UnixMilli()
	}
	arrivals := entry.ArrivalsAndDepartures
	for i := 1; i < len(arrivals); i++ {
		prev, curr := arrivals[i-1], arrivals[i]
		if prev.StopID == curr.StopID {
			assert.LessOrEqual(t, effective(prev), effective(curr),
				"arrivals at one stop must be ordered by best arrival time")
		} else {
			assert.LessOrEqual(t, distance(prev.StopID), distance(curr.StopID),
				"arrivals must be grouped nearest stop first")
		}
	}
}

func TestArrivalsAndDeparturesForLocationKeepsStopGroupsContiguous(t *testing.T) {
	const stopA = nearbyIntervalAgencyID + "_a"
	const stopB = nearbyIntervalAgencyID + "_b"
	const earlyTrip = nearbyIntervalAgencyID + "_t2"
	const lateTrip = nearbyIntervalAgencyID + "_t1"

	tests := []struct {
		name        string
		aLat        string
		wantStopIDs []string
	}{
		{name: "equal distance uses stop ID", aLat: "37", wantStopIDs: []string{stopA, stopB}},
		{name: "closer stop comes first", aLat: "37.0001", wantStopIDs: []string{stopB, stopA}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := nearbyIntervalFiles()
			files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\na,A," + tt.aLat + ",-122\nb,B,37,-122\n"
			files["trips.txt"] = "route_id,service_id,trip_id\nbus,svc,t1\nbus,svc,t2\n"
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"t1,12:03:00,12:03:00,a,1\nt1,12:04:00,12:04:00,b,2\n" +
				"t2,12:01:00,12:01:00,a,1\nt2,12:02:00,12:02:00,b,2\n"
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "platforms.zip", files)
			query := url.Values{"lat": {"37"}, "lon": {"-122"}, "radius": {"50"}}

			resp, model := callArrivalsForLocation(t, api, query)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			entry := model.Data.Entry
			assert.Equal(t, tt.wantStopIDs, entry.StopIDs)
			assert.False(t, entry.LimitExceeded)

			arrivals := entry.ArrivalsAndDepartures
			require.Len(t, arrivals, 4)
			var arrivalStopIDs, arrivalTripIDs []string
			for _, arrival := range arrivals {
				arrivalStopIDs = append(arrivalStopIDs, arrival.StopID)
				arrivalTripIDs = append(arrivalTripIDs, arrival.TripID)
			}
			first, second := tt.wantStopIDs[0], tt.wantStopIDs[1]
			assert.Equal(t, []string{first, first, second, second}, arrivalStopIDs)
			assert.Equal(t, []string{earlyTrip, lateTrip, earlyTrip, lateTrip}, arrivalTripIDs)

			query.Set("maxCount", "2")
			resp, capped := callArrivalsForLocation(t, api, query)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.True(t, capped.Data.Entry.LimitExceeded)
			assert.Equal(t, arrivals[:2], capped.Data.Entry.ArrivalsAndDepartures)
		})
	}
}

func TestArrivalsAndDeparturesForLocationNearbyStopsSortedByDistance(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, model := callArrivalsForLocation(t, api)
	nearby := model.Data.Entry.NearbyStopIDs
	require.NotEmpty(t, nearby, "the RABA cluster should have stops within 100m of each other")

	require.True(t, sort.SliceIsSorted(nearby, func(i, j int) bool {
		return nearby[i].DistanceFromQuery < nearby[j].DistanceFromQuery
	}), "nearbyStopIds must be ordered nearest first")

	for _, n := range nearby {
		assert.NotEmpty(t, n.StopID)
		// Zero is legitimate: the stop sitting exactly on the query centre is
		// nearby to its neighbours and so appears in the union.
		assert.GreaterOrEqual(t, n.DistanceFromQuery, 0.0)
	}
}

func TestArrivalsAndDeparturesForLocationMaxCount(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, full := callArrivalsForLocation(t, api)
	require.Greater(t, len(full.Data.Entry.StopIDs), 1, "need several stops to observe truncation")

	_, limited := callArrivalsForLocation(t, api, url.Values{"maxCount": {"1"}})

	entry := limited.Data.Entry
	assert.True(t, entry.LimitExceeded, "truncating any list must set limitExceeded")
	assert.LessOrEqual(t, len(entry.StopIDs), 1)
	assert.LessOrEqual(t, len(entry.ArrivalsAndDepartures), 1)
	assert.LessOrEqual(t, len(entry.NearbyStopIDs), 1)

	// References must cover only the retained entry results, not the stops and
	// arrivals maxCount trimmed away. "Retained" spans every ID the kept
	// arrivals name, not just the three lists: maxCount trims stopIDs and
	// arrivals independently, so a kept arrival's own stop can be absent from
	// stopIDs, and its trip status names stops and an active trip that no list
	// carries.
	retainedTrips := make(map[string]bool, len(entry.ArrivalsAndDepartures))
	retainedRoutes := make(map[string]bool, len(entry.ArrivalsAndDepartures))
	for _, a := range entry.ArrivalsAndDepartures {
		retainedTrips[a.TripID] = true
		retainedRoutes[a.RouteID] = true
		if a.TripStatus != nil && a.TripStatus.ActiveTripID != "" {
			retainedTrips[a.TripStatus.ActiveTripID] = true
		}
	}
	referencedTrips := make(map[string]bool, len(limited.Data.References.Trips))
	for _, tr := range limited.Data.References.Trips {
		assert.True(t, retainedTrips[tr.ID], "references.trips %s is not in the retained arrivals", tr.ID)
		referencedTrips[tr.ID] = true
	}
	for tripID := range retainedTrips {
		assert.True(t, referencedTrips[tripID], "retained arrival trip %s must resolve in references.trips", tripID)
	}
	referencedRoutes := make(map[string]bool, len(limited.Data.References.Routes))
	for _, r := range limited.Data.References.Routes {
		referencedRoutes[r.ID] = true
	}
	for routeID := range retainedRoutes {
		assert.True(t, referencedRoutes[routeID], "retained arrival route %s must resolve in references.routes", routeID)
	}
	retainedStops := make(map[string]bool, len(entry.StopIDs)+len(entry.NearbyStopIDs))
	for _, id := range entry.StopIDs {
		retainedStops[id] = true
	}
	for _, n := range entry.NearbyStopIDs {
		retainedStops[n.StopID] = true
	}
	for _, a := range entry.ArrivalsAndDepartures {
		for _, id := range arrivalStopIDs(a) {
			retainedStops[id] = true
		}
	}
	referencedStops := make(map[string]bool, len(limited.Data.References.Stops))
	for _, s := range limited.Data.References.Stops {
		assert.True(t, retainedStops[s.ID], "references.stops %s is not in the retained entry", s.ID)
		referencedStops[s.ID] = true
	}
	for stopID := range retainedStops {
		assert.True(t, referencedStops[stopID], "retained stop %s must resolve in references.stops", stopID)
	}

	// Trip status is built after the trim. The one arrival that survives must
	// still match the same row from the untrimmed response.
	require.NotEmpty(t, entry.ArrivalsAndDepartures)
	require.NotEmpty(t, full.Data.Entry.ArrivalsAndDepartures)
	kept := entry.ArrivalsAndDepartures[0]
	first := full.Data.Entry.ArrivalsAndDepartures[0]
	assert.Equal(t, first.TripID, kept.TripID)
	assert.Equal(t, first.StopID, kept.StopID)
	assert.Equal(t, first.ScheduledArrivalTime, kept.ScheduledArrivalTime)
	require.NotNil(t, kept.TripStatus, "trip status is built for arrivals that survive maxCount")
	assert.Equal(t, first.TripStatus, kept.TripStatus)
	assert.Equal(t, first.DistanceFromStop, kept.DistanceFromStop)
	assert.Equal(t, first.NumberOfStopsAway, kept.NumberOfStopsAway)
	assert.Equal(t, first.BlockTripSequence, kept.BlockTripSequence)
	assert.Equal(t, first.SituationIDs, kept.SituationIDs)
}

// Java puts only stop alerts and route alerts on the entry's situationIds. An
// arrival's own alerts ride on that arrival and in the references, and an
// arrival maxCount drops contributes nothing at all.
func TestArrivalsAndDeparturesForLocationKeepsTripAlertsOffTheEntry(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, full := callArrivalsForLocation(t, api)
	require.NotEmpty(t, full.Data.Entry.StopIDs)
	require.GreaterOrEqual(t, len(full.Data.Entry.ArrivalsAndDepartures), 2)
	keptStop := full.Data.Entry.StopIDs[0]
	keptTrip := full.Data.Entry.ArrivalsAndDepartures[0].TripID

	var dropped models.ArrivalAndDeparture
	found := false
	for _, arrival := range full.Data.Entry.ArrivalsAndDepartures[1:] {
		if arrival.StopID == keptStop && arrival.TripID != keptTrip {
			dropped = arrival
			found = true
			break
		}
	}
	require.True(t, found, "nearest stop needs a second arrival so maxCount can drop it")

	keptAgencyID, keptTripID, err := utils.ExtractAgencyIDAndCodeID(keptTrip)
	require.NoError(t, err)
	droppedAgencyID, droppedTripID, err := utils.ExtractAgencyIDAndCodeID(dropped.TripID)
	require.NoError(t, err)

	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               "kept-trip-alert",
		InformedEntities: []gtfs.AlertInformedEntity{{TripID: &gtfs.TripID{ID: keptTripID}}},
		Header:           []gtfs.AlertText{{Text: "Kept trip alert", Language: "en"}},
	})
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               "trimmed-trip-alert",
		InformedEntities: []gtfs.AlertInformedEntity{{TripID: &gtfs.TripID{ID: droppedTripID}}},
		Header:           []gtfs.AlertText{{Text: "Trimmed trip alert", Language: "en"}},
	})
	keptSituationID := utils.FormCombinedID(keptAgencyID, "kept-trip-alert")
	trimmedSituationID := utils.FormCombinedID(droppedAgencyID, "trimmed-trip-alert")

	_, limited := callArrivalsForLocation(t, api, url.Values{"maxCount": {"1"}})
	require.Len(t, limited.Data.Entry.ArrivalsAndDepartures, 1)
	assert.Equal(t, full.Data.Entry.ArrivalsAndDepartures[0].TripID, limited.Data.Entry.ArrivalsAndDepartures[0].TripID)

	// The retained arrival's own alert rides on the arrival and in the
	// references, never on the entry.
	assert.Contains(t, limited.Data.Entry.ArrivalsAndDepartures[0].SituationIDs, keptSituationID)
	assert.NotContains(t, limited.Data.Entry.SituationIDs, keptSituationID)
	assert.Contains(t, situationIDsFromReferences(limited.Data.References.Situations), keptSituationID)

	// The trimmed arrival is not in the response, so nothing it referenced is.
	assert.NotContains(t, limited.Data.Entry.SituationIDs, trimmedSituationID)
	assert.NotContains(t, situationIDsFromReferences(limited.Data.References.Situations), trimmedSituationID)
}

// situationIDsFromReferences returns the IDs of the situation references.
func situationIDsFromReferences(situations []models.Situation) []string {
	ids := make([]string, 0, len(situations))
	for _, s := range situations {
		ids = append(ids, s.ID)
	}
	return ids
}

// arrivalStopIDs returns every stop ID one arrival names: its own stop plus the
// stops its trip status points at.
func arrivalStopIDs(a models.ArrivalAndDeparture) []string {
	ids := []string{a.StopID}
	if a.TripStatus != nil {
		ids = append(ids, a.TripStatus.NextStop, a.TripStatus.ClosestStop)
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			kept = append(kept, id)
		}
	}
	return kept
}

// TestArrivalsAndDeparturesForLocationReferencesResolveArrivalIDs pins the
// invariant recordTripStatusReferences exists for: every ID an arrival emits
// resolves in the references block. The maxCount test covers the truncated
// case; this one covers an untruncated response, where the trip status stops
// and active trip are the IDs no entry list carries.
func TestArrivalsAndDeparturesForLocationReferencesResolveArrivalIDs(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, model := callArrivalsForLocation(t, api, url.Values{
		"minutesBefore": {"5"},
		"minutesAfter":  {"35"},
		"maxCount":      {strconv.Itoa(models.MaxCountForArrivalsForLocation)},
	})

	entry := model.Data.Entry
	require.NotEmpty(t, entry.ArrivalsAndDepartures)
	require.False(t, entry.LimitExceeded, "this case must not truncate any list")

	referencedStops := make(map[string]bool, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		referencedStops[s.ID] = true
	}
	referencedTrips := make(map[string]bool, len(model.Data.References.Trips))
	for _, tr := range model.Data.References.Trips {
		referencedTrips[tr.ID] = true
	}

	sawTripStatusStop := false
	sawReassignedTrip := false
	for i, a := range entry.ArrivalsAndDepartures {
		for _, id := range arrivalStopIDs(a) {
			assert.True(t, referencedStops[id],
				"arrival[%d] names stop %s, which must resolve in references.stops", i, id)
		}
		assert.True(t, referencedTrips[a.TripID],
			"arrival[%d].tripId %s must resolve in references.trips", i, a.TripID)
		if a.TripStatus == nil {
			continue
		}
		if a.TripStatus.NextStop != "" || a.TripStatus.ClosestStop != "" {
			sawTripStatusStop = true
		}
		if a.TripStatus.ActiveTripID == "" {
			continue
		}
		if a.TripStatus.ActiveTripID != a.TripID {
			sawReassignedTrip = true
		}
		assert.True(t, referencedTrips[a.TripStatus.ActiveTripID],
			"arrival[%d].tripStatus.activeTripId %s must resolve in references.trips", i, a.TripStatus.ActiveTripID)
	}
	require.True(t, sawTripStatusStop,
		"fixture must produce a trip status naming a stop, or this test proves nothing")
	require.True(t, sawReassignedTrip,
		"fixture must produce an activeTripId differing from the arrival's trip")
}

// maxCount above the endpoint ceiling clamps rather than erroring, matching the
// 1000 maximum the OpenAPI spec documents for this endpoint (the shared
// utils.ParseMaxCount ceiling of 250 is too low here).
func TestArrivalsAndDeparturesForLocationMaxCountClampsAboveCeiling(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callArrivalsForLocation(t, api, url.Values{"maxCount": {"5000"}})

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.FieldErrors)
	assert.False(t, model.Data.Entry.LimitExceeded)
}

// routeType filters the arrivals but deliberately not the stop search, matching
// both the Java implementation and the deployed API.
func TestArrivalsAndDeparturesForLocationRouteTypeFiltersArrivalsNotStops(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, unfiltered := callArrivalsForLocation(t, api)
	require.NotEmpty(t, unfiltered.Data.Entry.ArrivalsAndDepartures)

	// 99 is not a GTFS route type, so nothing survives the arrivals filter.
	_, filtered := callArrivalsForLocation(t, api, url.Values{"routeType": {"99"}})

	assert.Empty(t, filtered.Data.Entry.ArrivalsAndDepartures,
		"an unmatched routeType must filter out every arrival")
	assert.Equal(t, unfiltered.Data.Entry.StopIDs, filtered.Data.Entry.StopIDs,
		"routeType must not change which stops are searched")
	assert.Empty(t, filtered.Data.Entry.NearbyStopIDs,
		"nearby stops serving no route of the requested type are pruned")

	// RABA is a bus agency, so routeType=3 keeps the arrivals.
	_, buses := callArrivalsForLocation(t, api, url.Values{"routeType": {"3"}})
	assert.NotEmpty(t, buses.Data.Entry.ArrivalsAndDepartures)

	// Repeated routeType=0&routeType=3 must include bus arrivals too.
	_, repeated := callArrivalsForLocation(t, api, url.Values{"routeType": {"0", "3"}})
	assert.NotEmpty(t, repeated.Data.Entry.ArrivalsAndDepartures)

	// An invalid second routeType must fail validation.
	badResp, badModel := callArrivalsForLocation(t, api, url.Values{"routeType": {"3", "garbage"}})
	assert.Equal(t, http.StatusBadRequest, badResp.StatusCode)
	assert.NotEmpty(t, badModel.Data.FieldErrors["routeType"])
}

func TestArrivalsAndDeparturesForLocationEmptyArea(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	// Mid-Pacific: valid coordinates, no stops.
	emptyArea := url.Values{"lat": {"0"}, "lon": {"-140"}, "radius": {"1000"}}

	t.Run("returns an empty entry by default", func(t *testing.T) {
		resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
			arrivalsForLocationURL(emptyArea))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		entry := model.Data.Entry
		assert.Empty(t, entry.StopIDs)
		assert.Empty(t, entry.ArrivalsAndDepartures)
		assert.Empty(t, entry.NearbyStopIDs)
		assert.False(t, entry.LimitExceeded)
	})

	t.Run("returns 404 when emptyReturnsNotFound is set", func(t *testing.T) {
		q := url.Values{"emptyReturnsNotFound": {"true"}}
		maps.Copy(q, emptyArea)
		resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
			arrivalsForLocationURL(q))

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, http.StatusNotFound, model.Code)
	})

	t.Run("bad time in an empty area still fails validation", func(t *testing.T) {
		q := url.Values{"time": {"garbage"}}
		maps.Copy(q, emptyArea)
		resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
			arrivalsForLocationURL(q))

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Contains(t, model.Data.FieldErrors, "time")
	})
}

// Only lat and lon are given, so the search falls back to the shared 600m
// default radius rather than the zero-area box the Java server builds.
func TestArrivalsAndDeparturesForLocationDefaultsToSearchRadius(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		arrivalsForLocationURL(url.Values{"lat": {"40.539367"}, "lon": {"-122.34952"}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.Entry.StopIDs, "lat/lon alone must still search a default radius")
}

func TestArrivalsAndDeparturesForLocationLatSpanLonSpan(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		arrivalsForLocationURL(url.Values{
			"lat":     {"40.539367"},
			"lon":     {"-122.34952"},
			"latSpan": {"0.05"},
			"lonSpan": {"0.05"},
		}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotEmpty(t, model.Data.Entry.StopIDs)
}

func TestArrivalsAndDeparturesForLocationExcludesReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, model := callArrivalsForLocation(t, api, url.Values{"includeReferences": {"false"}})

	assert.NotEmpty(t, model.Data.Entry.StopIDs, "the entry is still populated")
	assert.Empty(t, model.Data.References.Stops)
	assert.Empty(t, model.Data.References.Routes)
	assert.Empty(t, model.Data.References.Trips)
	assert.Empty(t, model.Data.References.Agencies)
}

// The stop-level agency must be used to namespace IDs, not a single global one.
func TestArrivalsAndDeparturesForLocationCombinedIDs(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, model := callArrivalsForLocation(t, api)

	require.NotEmpty(t, model.Data.Entry.StopIDs)
	for _, id := range model.Data.Entry.StopIDs {
		agencyID, _, err := utils.ExtractAgencyIDAndCodeID(id)
		require.NoError(t, err, "stopIds must be combined {agency}_{code} IDs")
		assert.Equal(t, testdata.Raba.ID, agencyID)
	}
}

// radius takes precedence over latSpan/lonSpan: adding spans to a radius
// request must not change the searched stops or their arrivals.
func TestArrivalsAndDeparturesForLocationRadiusTakesPrecedenceOverSpans(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	_, radiusOnly := callArrivalsForLocation(t, api, url.Values{"radius": {"2500"}})
	_, radiusPlusSpans := callArrivalsForLocation(t, api, url.Values{
		"radius":  {"2500"},
		"latSpan": {"0.05"},
		"lonSpan": {"0.05"},
	})

	require.NotEmpty(t, radiusOnly.Data.Entry.StopIDs)
	assert.Equal(t, radiusOnly.Data.Entry.StopIDs, radiusPlusSpans.Data.Entry.StopIDs,
		"radius must take precedence over latSpan/lonSpan")
	assert.Len(t, radiusPlusSpans.Data.Entry.ArrivalsAndDepartures,
		len(radiusOnly.Data.Entry.ArrivalsAndDepartures),
		"arrivals must be identical regardless of span parameters")
}

// The RABA fixture has 375 stops, so no integration request can produce the
// 1000+ candidates needed to exercise the endpoint ceiling. Cover the clamp at
// the unit level instead: every list is capped and limitExceeded is set.
func TestTruncateLocationListsCapsAtEndpointCeiling(t *testing.T) {
	const candidates = models.MaxCountForArrivalsForLocation + 5

	arrivals := make([]models.ArrivalAndDeparture, candidates)
	stops := make([]gtfsdb.Stop, candidates)
	stopIDs := make([]string, candidates)
	nearby := make([]models.StopWithDistance, candidates)
	for i := range candidates {
		stopIDs[i] = "25_" + strconv.Itoa(i)
		stops[i] = gtfsdb.Stop{ID: strconv.Itoa(i)}
		nearby[i] = models.StopWithDistance{StopID: "25_" + strconv.Itoa(i)}
	}

	lists := truncateLocationLists(locationLists{
		stops:    stops,
		stopIDs:  stopIDs,
		arrivals: arrivals,
		nearby:   nearbyLocationStops{stops: nearby},
	}, models.MaxCountForArrivalsForLocation)

	assert.Len(t, lists.stops, models.MaxCountForArrivalsForLocation)
	assert.Len(t, lists.stopIDs, models.MaxCountForArrivalsForLocation)
	assert.Len(t, lists.arrivals, models.MaxCountForArrivalsForLocation)
	assert.Len(t, lists.nearby.stops, models.MaxCountForArrivalsForLocation)
	assert.True(t, lists.limitExceeded, "truncating any list must set limitExceeded")
}

func TestParseArrivalsForLocationMaxCountClampsToCeiling(t *testing.T) {
	var collected map[string][]string
	addError := func(field, msg string) {
		if collected == nil {
			collected = make(map[string][]string)
		}
		collected[field] = append(collected[field], msg)
	}

	assert.Equal(t, models.MaxCountForArrivalsForLocation,
		parseArrivalsForLocationMaxCount(url.Values{"maxCount": {"5000"}}, addError))
	assert.Empty(t, collected, "clamping above the ceiling must not error")
}

// A neighbour near the corner of the 100 m square box is inside the box on
// both axes but over 100 m away in a straight line. Java still counts it as
// nearby; a straight-line circle check would wrongly drop it.
func TestNearbyCandidateIDsIncludesBoxCornerNeighbor(t *testing.T) {
	center := gtfsdb.Stop{ID: "center", Lat: 40.0, Lon: -122.0}
	corner := gtfsdb.Stop{ID: "corner",
		Lat: 40.0 + 90.0/111320.0,
		// cos(40°) ≈ 0.766 corrects the longitude scale.
		Lon: -122.0 + 90.0/(111320.0*0.766),
	}
	far := gtfsdb.Stop{ID: "far",
		Lat: 40.0 + 150.0/111320.0,
		Lon: -122.0 + 150.0/(111320.0*0.766),
	}
	otherCenter := gtfsdb.Stop{ID: "other-center",
		Lat: 40.0 + 300.0/111320.0,
		Lon: -122.0 + 300.0/(111320.0*0.766),
	}

	require.Greater(t, utils.Distance(center.Lat, center.Lon, corner.Lat, corner.Lon), 100.0,
		"corner neighbour must be outside a 100 m circle for the test to mean anything")

	boxes, candidateBounds, err := nearbyStopBoxes(t.Context(), []gtfsdb.Stop{center, otherCenter})
	require.NoError(t, err)
	require.True(t, utils.BoundsContain(candidateBounds, far.Lat, far.Lon),
		"the candidate query can collect stops between the individual boxes")
	nearIDs, err := nearbyCandidateIDs(t.Context(), []gtfsdb.Stop{corner, far, center}, boxes)
	require.NoError(t, err)
	assert.True(t, nearIDs["corner"], "box-corner neighbour must be nearby")
	assert.False(t, nearIDs["far"], "stop outside the box must not be nearby")
	assert.False(t, nearIDs["center"], "a stop must never be nearby to itself")
}

// minutes=153722868 would overflow time.Duration(minutes)*time.Minute into a
// negative duration; the cap must apply before the conversion.
func TestParseMinutesValueCapsBeforeDurationOverflow(t *testing.T) {
	var collected map[string][]string
	addError := func(field, msg string) {
		if collected == nil {
			collected = make(map[string][]string)
		}
		collected[field] = append(collected[field], msg)
	}

	assert.Equal(t, 35791*time.Minute,
		parseMinutesValue(url.Values{"minutesAfter": {"153722868"}}, "minutesAfter", 35*time.Minute, addError))
	assert.Empty(t, collected)

	assert.Equal(t, 5*time.Minute,
		parseMinutesValue(url.Values{"minutesBefore": {"-5"}}, "minutesBefore", 5*time.Minute, addError))
	assert.Contains(t, collected, "minutesBefore")
}

// A route that serves a searched stop still contributes its alert when the
// window contains none of that route's arrivals, and a stop alert is recorded
// even when the window matches no stop_time.
func TestArrivalsAndDeparturesForLocationKeepsAlertsWithoutArrivals(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, wide := callArrivalsForLocation(t, api)
	require.NotEmpty(t, wide.Data.Entry.ArrivalsAndDepartures)
	require.Contains(t, wide.Data.Entry.StopIDs, arrivalsTestStopID)

	agencyID, stopCode, err := utils.ExtractAgencyIDAndCodeID(arrivalsTestStopID)
	require.NoError(t, err)

	var routeCode string
	for _, arrival := range wide.Data.Entry.ArrivalsAndDepartures {
		if arrival.StopID != arrivalsTestStopID {
			continue
		}
		_, routeCode, err = utils.ExtractAgencyIDAndCodeID(arrival.RouteID)
		require.NoError(t, err)
		break
	}
	require.NotEmpty(t, routeCode)

	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: "loc-route-alert",
		InformedEntities: []gtfs.AlertInformedEntity{{
			AgencyID: &agencyID,
			RouteID:  &routeCode,
		}},
		Header: []gtfs.AlertText{{Text: "route without an arrival", Language: "en"}},
	})
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: "loc-stop-alert",
		InformedEntities: []gtfs.AlertInformedEntity{{
			AgencyID: &agencyID,
			StopID:   &stopCode,
		}},
		Header: []gtfs.AlertText{{Text: "stop with no stop time", Language: "en"}},
	})

	// Ten years on, the same stops are still in the box and none of them have
	// an arrival. The alerts cannot have come from an arrival row.
	far := strconv.FormatInt(arrivalsTestClock.AddDate(10, 0, 0).UnixMilli(), 10)
	resp, narrow := callArrivalsForLocation(t, api, url.Values{"time": {far}})

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, narrow.Data.Entry.ArrivalsAndDepartures)
	require.Contains(t, narrow.Data.Entry.StopIDs, arrivalsTestStopID)

	wantRoute := utils.FormCombinedID(agencyID, "loc-route-alert")
	wantStop := utils.FormCombinedID(agencyID, "loc-stop-alert")
	assert.Contains(t, narrow.Data.Entry.SituationIDs, wantRoute)
	assert.Contains(t, narrow.Data.Entry.SituationIDs, wantStop)

	var sawRoute, sawStop bool
	for _, situation := range narrow.Data.References.Situations {
		switch situation.ID {
		case wantRoute:
			sawRoute = true
			require.NotNil(t, situation.Summary)
			assert.Equal(t, "route without an arrival", situation.Summary.Value)
		case wantStop:
			sawStop = true
			require.NotNil(t, situation.Summary)
			assert.Equal(t, "stop with no stop time", situation.Summary.Value)
		}
	}
	assert.True(t, sawRoute, "references must include the route alert")
	assert.True(t, sawStop, "references must include the stop alert")
}

// With no stops there is nothing to look up, so the helper returns before
// querying. A cancelled context would make any query fail.
func TestAddRouteAlertsForStopsSkipsEmptyInput(t *testing.T) {
	api := createTestApi(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, api.addRouteAlertsForStops(ctx, nil, newSituationCollector()))
}

func TestAddRouteAlertsForStopsQueryError(t *testing.T) {
	api := createTestApi(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := api.addRouteAlertsForStops(ctx, []string{testdata.Stop4062.Code}, newSituationCollector())
	require.Error(t, err)
}

// Nearby stops served only by routes with no service on the query date are
// dropped, matching Java (e.g. a seasonal shuttle outside its season).
func TestBuildNearbyResultsDropsStopsInactiveOnDate(t *testing.T) {
	stops := []gtfsdb.Stop{
		{ID: "active", Lat: 40.0, Lon: -122.0},
		{ID: "inactive", Lat: 40.0, Lon: -122.0},
	}
	combined := map[string]string{"active": "25_active", "inactive": "25_inactive"}
	loc := &internalgtfs.LocationParams{Lat: 40.0, Lon: -122.0}

	routes := stopRouteSets{"active": {"25_route": true}, "inactive": nil}
	results := buildNearbyResults(stops, routes, combined, loc)

	require.Len(t, results, 1, "stops with no active routes must be dropped")
	assert.Equal(t, "25_active", results[0].StopID)
}

// An agency id that contains an underscore must stay intact. Splitting the
// combined agency_code route id would treat the first segment as the agency
// and look up alerts under the wrong route.
func TestAddRouteAlertsForStopsKeepsAgencyUnderscore(t *testing.T) {
	api := createTestApi(t)
	db := api.GtfsManager.GtfsDB.DB

	const (
		agencyID = "a_b"
		routeID  = "r_under"
		tripID   = "t_under"
		service  = "svc_under"
		alertID  = "under-alert"
	)
	_, stopID, err := utils.ExtractAgencyIDAndCodeID(testdata.Stop4062.ID)
	require.NoError(t, err)
	// The package shares one GTFS database. These rows have to come back out
	// before the next test reads stop 4062 or the agency list.
	t.Cleanup(func() {
		api.GtfsManager.MockResetRealTimeData()
		_, _ = db.Exec(`DELETE FROM stop_routes WHERE route_id = ?`, routeID)
		_, _ = db.Exec(`DELETE FROM stop_agencies WHERE agency_id = ?`, agencyID)
		// createTestApi shares one manager across tests, so clear the agency-ids this test set.
		api.GtfsManager.MockSetFeedAgencyIDs("feed-0")
		_, _ = db.Exec(`DELETE FROM stop_times WHERE trip_id = ?`, tripID)
		_, _ = db.Exec(`DELETE FROM trips WHERE id = ?`, tripID)
		_, _ = db.Exec(`DELETE FROM routes WHERE id = ?`, routeID)
		_, _ = db.Exec(`DELETE FROM calendar WHERE id = ?`, service)
		_, _ = db.Exec(`DELETE FROM agencies WHERE id = ?`, agencyID)
	})
	_, err = db.Exec(`INSERT INTO agencies (id, name, url, timezone) VALUES (?, 'Underscore Agency', 'http://example.com', 'America/Los_Angeles')`, agencyID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO routes (id, agency_id, short_name, type) VALUES (?, ?, 'Under', 3)`, routeID, agencyID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO calendar (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		VALUES (?, 1, 1, 1, 1, 1, 1, 1, '20200101', '20991231')`, service)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO trips (id, route_id, service_id) VALUES (?, ?, ?)`, tripID, routeID, service)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence) VALUES (?, 0, 0, ?, 1)`, tripID, stopID)
	require.NoError(t, err)
	rebuildStopIndexes(t, api)

	bareRoute := routeID
	// The feed names the underscore agency, so the alert's prefix must keep it whole.
	api.GtfsManager.MockSetFeedAgencyIDs("feed-0", agencyID)
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{
			RouteID: &bareRoute,
		}},
		Header: []gtfs.AlertText{{Text: "underscore agency", Language: "en"}},
	})

	situations := newSituationCollector()
	require.NoError(t, api.addRouteAlertsForStops(context.Background(), []string{testdata.Stop4062.Code}, situations))

	ids := situationIDsFromRefs(situations.refs)
	assert.Contains(t, ids, utils.FormCombinedID(agencyID, alertID))
	assert.NotContains(t, ids, utils.FormCombinedID("a", alertID))
}

func TestArrivalsAndDeparturesForLocation_VehiclePositionAlonePredicts(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
	vehicleTimestamp := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{
		Timestamp: &vehicleTimestamp,
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=47&lon=-122&radius=500")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.True(t, a.Predicted, "a position-only record predicts at its scheduled time")
	assert.Equal(t, a.ScheduledArrivalTime.UnixMilli(), a.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, a.ScheduledDepartureTime.UnixMilli(), a.PredictedDepartureTime.UnixMilli())
}

// A trip that runs in two frequency windows lists a row for each, both at
// their projected scheduled time.
func TestArrivalsAndDeparturesForLocation_FrequencyTripTwoWindowsKeepsBothRows(t *testing.T) {
	api := createTestApiWithTwoWindowFrequencyData(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	now := frequencyFixtureClock
	api.GtfsManager.MockAddVehicleWithOptions("v1", freqTwoWindowTripID, freqRouteID, internalgtfs.MockVehicleOptions{Timestamp: &now})

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=37.7749&lon=-122.4194&radius=50"+
			"&time="+strconv.FormatInt(frequencyFixtureClock.UnixMilli(), 10)+
			"&minutesBefore=130&minutesAfter=190&frequencyMinutesBefore=130&frequencyMinutesAfter=190")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	tripID := utils.FormCombinedID(freqAgencyID, freqTwoWindowTripID)
	var arrivals []string
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != tripID {
			continue
		}
		assert.False(t, a.Predicted)
		assert.True(t, a.PredictedArrivalTime.IsZero())
		arrivals = append(arrivals, a.ScheduledArrivalTime.UTC().Format("15:04"))
	}
	assert.Equal(t, []string{"08:05", "10:00"}, arrivals)
}

func TestArrivalsAndDeparturesForLocation_MixedFeedKeepsTripUpdateRecords(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, positionOnlyTripID, _ := setupDelayPropTestData(t, api, 1)
	updateTripID := addSecondBlockTrip(t, api)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", positionOnlyTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})
	api.GtfsManager.MockAddVehicleWithOptions("v2", updateTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})
	delay := 3 * time.Minute
	api.GtfsManager.MockAddTripUpdate(updateTripID, &delay, nil)

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=47&lon=-122&radius=500")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	positionOnly := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", positionOnlyTripID))
	require.NotNil(t, positionOnly.TripStatus)
	assert.True(t, positionOnly.Predicted)
	assert.Equal(t, positionOnly.ScheduledArrivalTime.UnixMilli(), positionOnly.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, positionOnly.ScheduledDepartureTime.UnixMilli(), positionOnly.PredictedDepartureTime.UnixMilli())

	withUpdate := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", updateTripID))
	require.NotNil(t, withUpdate.TripStatus)
	assert.True(t, withUpdate.Predicted)
	assert.Equal(t, withUpdate.ScheduledArrivalTime.Add(delay).UnixMilli(), withUpdate.PredictedArrivalTime.UnixMilli(),
		"a block with a TripUpdate keeps its own deviation")
}

func TestArrivalsAndDeparturesForLocation_CanceledBlockUpdateIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
	addCanceledEarlierTripUpdate(t, api)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=47&lon=-122&radius=500")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.False(t, a.Predicted, "a canceled block update is not a position-only record")
	assert.True(t, a.PredictedArrivalTime.IsZero())
	assert.True(t, a.PredictedDepartureTime.IsZero())
}

func TestArrivalsAndDeparturesForLocation_DiscardedLongDelayIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})
	addDownstreamSTU(t, api, tripID, 2*time.Hour)

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=47&lon=-122&radius=500")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.False(t, a.Predicted, "a discarded record is not predicted")
	assert.True(t, a.PredictedArrivalTime.IsZero())
	assert.True(t, a.PredictedDepartureTime.IsZero())
}

func TestRetainRoute_AgencyWithUnderscore(t *testing.T) {
	acc := newArrivalsAccumulator()
	refAcc := newArrivalsAccumulator()

	route := gtfsdb.Route{
		ID:       "ROUTE_100",
		AgencyID: "AGENCY_ONE",
	}
	acc.routes[route.ID] = &route

	retainRoute(refAcc, "AGENCY_ONE_ROUTE_100", buildCombinedRouteIndex(acc, nil))

	assert.Same(t, &route, refAcc.routes["ROUTE_100"])
}

func TestRetainRoute_RejectsOtherAgency(t *testing.T) {
	acc := newArrivalsAccumulator()
	acc.routes["ROUTE_100"] = &gtfsdb.Route{ID: "ROUTE_100", AgencyID: "OTHER"}

	routeIndex := buildCombinedRouteIndex(acc, nil)
	for _, combinedID := range []string{"AGENCY_ONE_ROUTE_100", "AGENCY_ROUTE_100"} {
		t.Run(combinedID, func(t *testing.T) {
			refAcc := newArrivalsAccumulator()
			retainRoute(refAcc, combinedID, routeIndex)
			assert.Empty(t, refAcc.routes)
		})
	}
}

func TestRetainRoute_EmptyCombinedID(t *testing.T) {
	acc := newArrivalsAccumulator()
	refAcc := newArrivalsAccumulator()
	acc.routes["ROUTE_100"] = &gtfsdb.Route{ID: "ROUTE_100"}

	retainRoute(refAcc, "", buildCombinedRouteIndex(acc, nil))

	assert.Empty(t, refAcc.routes)
}

func TestArrivalsAndDeparturesForLocationHandler_MultiDayWindow(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()

	resp, model := callArrivalsForLocation(t, api, url.Values{
		"minutesBefore": {"60"},
		"minutesAfter":  {"2000"},
	})
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	beyondDay := 0
	for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
		if arrival.ScheduledArrivalTime.Time.Sub(arrivalsTestClock) > 1440*time.Minute {
			beyondDay++
		}
	}
	assert.Positive(t, beyondDay, "multi-day window should return arrivals beyond 1440 minutes out")
}

// A route alert for a stop whose agency id contains an underscore must still
// appear in situationIds. Splitting the combined stop id at the first "_"
// (agency a_b, stop 123 → a_b_123 → "b_123") would miss the stop entirely.
func TestArrivalsAndDeparturesForLocationRouteAlertUnderscoreAgency(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	db := api.GtfsManager.GtfsDB.DB

	const (
		agencyID = "a_b"
		stopID   = "123"
		routeID  = "r_stop_under"
		tripID   = "t_stop_under"
		service  = "svc_stop_under"
		alertID  = "stop-under-alert"
	)
	t.Cleanup(func() {
		api.GtfsManager.MockResetRealTimeData()
		_, _ = db.Exec(`DELETE FROM stop_routes WHERE stop_id = ?`, stopID)
		_, _ = db.Exec(`DELETE FROM stop_agencies WHERE stop_id = ?`, stopID)
		_, _ = db.Exec(`DELETE FROM stop_times WHERE trip_id = ?`, tripID)
		_, _ = db.Exec(`DELETE FROM trips WHERE id = ?`, tripID)
		_, _ = db.Exec(`DELETE FROM routes WHERE id = ?`, routeID)
		_, _ = db.Exec(`DELETE FROM calendar WHERE id = ?`, service)
		_, _ = db.Exec(`DELETE FROM stops WHERE id = ?`, stopID)
		_, _ = db.Exec(`DELETE FROM agencies WHERE id = ?`, agencyID)
	})

	_, err := db.Exec(`INSERT INTO agencies (id, name, url, timezone) VALUES (?, 'Underscore Agency', 'http://example.com', 'America/Los_Angeles')`, agencyID)
	require.NoError(t, err)
	// Same coordinates as the query centre so the stop is retained under maxCount.
	_, err = db.Exec(`INSERT INTO stops (id, code, name, lat, lon, location_type, wheelchair_boarding) VALUES (?, ?, 'Underscore Stop', 40.539367, -122.34952, 0, 0)`, stopID, stopID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO routes (id, agency_id, short_name, type) VALUES (?, ?, 'Under', 3)`, routeID, agencyID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO calendar (id, monday, tuesday, wednesday, thursday, friday, saturday, sunday, start_date, end_date)
		VALUES (?, 1, 1, 1, 1, 1, 1, 1, '20200101', '20991231')`, service)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO trips (id, route_id, service_id) VALUES (?, ?, ?)`, tripID, routeID, service)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO stop_times (trip_id, arrival_time, departure_time, stop_id, stop_sequence) VALUES (?, 0, 0, ?, 1)`, tripID, stopID)
	require.NoError(t, err)
	rebuildStopIndexes(t, api)

	bareRoute := routeID
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{
			RouteID: &bareRoute,
		}},
		Header: []gtfs.AlertText{{Text: "underscore agency stop", Language: "en"}},
	})

	// Far-future window: no arrivals, so the route alert can only come from
	// addRouteAlertsForRetainedStops on the retained stop list.
	far := strconv.FormatInt(arrivalsTestClock.AddDate(10, 0, 0).UnixMilli(), 10)
	resp, model := callArrivalsForLocation(t, api, url.Values{"time": {far}})

	require.Equal(t, http.StatusOK, resp.StatusCode)
	combinedStop := utils.FormCombinedID(agencyID, stopID)
	require.Contains(t, model.Data.Entry.StopIDs, combinedStop)
	assert.Empty(t, model.Data.Entry.ArrivalsAndDepartures)
	// The alert names no agency, so it takes the first static agency's prefix
	// rather than the underscore agency that owns the stop.
	assert.Contains(t, model.Data.Entry.SituationIDs, utils.FormCombinedID(api.GtfsManager.FirstStaticAgencyID(), alertID))
}

func TestStopReferenceAgencies_CanonicalStopWinsCombinedIDCollision(t *testing.T) {
	acc := newArrivalsAccumulator()
	acc.stopIDs["TWO_s3b"] = true
	acc.stopIDs["s3b"] = true
	recordStatusStop(acc, "AGENCY_TWO_s3b", "AGENCY_TWO")
	recordStatusStop(acc, "AGENCY_THREE_s3b", "AGENCY_THREE")

	agencies := stopReferenceAgencies(arrivalsReferencesInput{
		stopAgencies: map[string]string{"TWO_s3b": "AGENCY", "s3b": "AGENCY_ONE"},
	}, acc)
	assert.Equal(t, []string{"AGENCY"}, agencies["TWO_s3b"])
	assert.ElementsMatch(t, []string{"AGENCY_ONE", "AGENCY_THREE"}, agencies["s3b"])
}

func TestRetainedAccumulator_UsesOnlyKeptTripStatus(t *testing.T) {
	acc := newArrivalsAccumulator()
	recordStatusStop(acc, "AGENCY_ONE_stop", "AGENCY_ONE")
	recordStatusStop(acc, "AGENCY_TWO_stop", "AGENCY_TWO")
	trip := &gtfsdb.Trip{ID: "active_trip", RouteID: "active_route"}
	route := &gtfsdb.Route{ID: "active_route", AgencyID: "AGENCY_ONE"}
	acc.trips[trip.ID] = trip
	acc.routes[route.ID] = route

	arrivals := []models.ArrivalAndDeparture{{TripStatus: &models.TripStatus{
		NextStop:     "AGENCY_ONE_stop",
		ActiveTripID: "AGENCY_ONE_active_trip",
	}}}
	retained := retainedAccumulator(arrivals, nil, nil, acc, newSituationCollector(), &stopAgencyIndex{})

	assert.Equal(t, map[string][]string{"stop": {"AGENCY_ONE"}}, stopReferenceAgencies(arrivalsReferencesInput{}, retained))
	assert.Same(t, trip, retained.trips[trip.ID])
	assert.Same(t, route, retained.routes[route.ID])
}

func TestArrivalsAndDeparturesForLocation_UnderscoreAgencyReferences(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"AGENCY_ONE,Agency One,http://agency1.org,America/Los_Angeles\n" +
			"AGENCY_TWO,Agency Two,http://agency2.org,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ROUTE_100,AGENCY_ONE,100,Route 100,3\n" +
			"ROUTE_200,AGENCY_TWO,200,Route 200,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
			"s1a,Stop 1A,37.6000,-122.4000,0,\n" +
			"s1b,Stop 1B,37.6100,-122.4000,0,\n" +
			"s2,Stop 2,37.7749,-122.4194,0,\n" +
			"s2b,Stop 2B,37.7849,-122.4194,0,\n" +
			"s3,Stop 3,37.7750,-122.4195,0,\n" +
			"s3b,Stop 3B,37.7850,-122.4195,0,parent_s3b\n" +
			"s4,Stop 4,37.7748,-122.4194,0,\n" +
			"parent_s3b,Station 3B,37.8050,-122.4195,1,\n" +
			"boarding_s3b,Boarding area 3B,37.8050,-122.4195,4,s3b\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			"ROUTE_100,svc1,t1,Headsign 1,0,b1\n" +
			"ROUTE_100,svc1,t2,Headsign 2,0,b1\n" +
			"ROUTE_200,svc1,t3,Headsign 3,0,b2\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,07:50:00,07:50:00,s1a,1\n" +
			"t1,08:05:00,08:05:00,s1b,2\n" +
			"t2,08:10:00,08:10:00,s2,1\n" +
			"t2,08:20:00,08:20:00,s2b,2\n" +
			"t2,08:25:00,08:25:00,s3b,3\n" +
			"t3,08:12:00,08:12:00,s3,1\n" +
			"t3,08:14:00,08:14:00,s4,2\n" +
			"t3,08:22:00,08:22:00,s3b,3\n",
	}

	testTime0800 := time.Date(2024, 6, 15, 8, 0, 0, 0, time.FixedZone("PDT", -7*3600))
	mockClock := clock.NewMockClock(testTime0800)
	api := createTestApiWithGTFSFixture(t, mockClock, "underscore-agency-location.zip", files)
	defer api.Shutdown()

	parents, _, err := api.missingParentStopsWithAgencies(context.Background(), []models.Stop{{
		ID:     "AGENCY_ONE_boarding_s3b",
		Parent: "AGENCY_ONE_s3b",
	}}, map[string]string{"AGENCY_ONE_boarding_s3b": "AGENCY_ONE"})
	require.NoError(t, err)
	require.Len(t, parents, 2)
	assert.Equal(t, "AGENCY_ONE_s3b", parents[0].ID)
	assert.Equal(t, "AGENCY_ONE_parent_s3b", parents[0].Parent)
	assert.Equal(t, "AGENCY_ONE_parent_s3b", parents[1].ID)
	assert.Empty(t, parents[1].Parent)

	bareRoute := "ROUTE_100"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: "ALERT_1",
		InformedEntities: []gtfs.AlertInformedEntity{{
			RouteID: &bareRoute,
		}},
		Header: []gtfs.AlertText{{Text: "Alert on Route 100", Language: "en"}},
	})

	locationURL := func(tm time.Time, radius string) string {
		return "/api/where/arrivals-and-departures-for-location.json?" + url.Values{
			"key":           {"TEST"},
			"lat":           {"37.7749"},
			"lon":           {"-122.4194"},
			"radius":        {radius},
			"minutesBefore": {"15"},
			"minutesAfter":  {"15"},
			"time":          {strconv.FormatInt(tm.UnixMilli(), 10)},
		}.Encode()
	}

	// 1. Query at 08:00 when active block trip t1 is running before t2:
	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, locationURL(testTime0800, "1000"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	require.NotEmpty(t, entry.ArrivalsAndDepartures)

	arrivalsByTrip := make(map[string]models.ArrivalAndDeparture, len(entry.ArrivalsAndDepartures))
	for _, a := range entry.ArrivalsAndDepartures {
		arrivalsByTrip[a.TripID] = a
	}

	arrival1, ok1 := arrivalsByTrip["AGENCY_ONE_t2"]
	require.True(t, ok1, "arrivals must contain AGENCY_ONE_t2")
	assert.Equal(t, "AGENCY_ONE_s2", arrival1.StopID)
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", arrival1.RouteID)
	require.NotNil(t, arrival1.TripStatus)
	assert.Equal(t, "AGENCY_ONE_t1", arrival1.TripStatus.ActiveTripID)

	arrival2, ok2 := arrivalsByTrip["AGENCY_TWO_t3"]
	require.True(t, ok2, "arrivals must contain AGENCY_TWO_t3")
	assert.Equal(t, "AGENCY_TWO_s3", arrival2.StopID)
	assert.Equal(t, "AGENCY_TWO_ROUTE_200", arrival2.RouteID)

	// Verify references.trips retains trips from both agencies, including the active block trip
	require.NotEmpty(t, model.Data.References.Trips)
	tripsByID := make(map[string]models.Trip, len(model.Data.References.Trips))
	for _, tr := range model.Data.References.Trips {
		tripsByID[tr.ID] = tr
	}
	trip2Ref, ok := tripsByID["AGENCY_ONE_t2"]
	require.True(t, ok, "references.trips must retain arrival trip AGENCY_ONE_t2")
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", trip2Ref.RouteID)

	trip1Ref, ok := tripsByID["AGENCY_ONE_t1"]
	require.True(t, ok, "references.trips must retain active block trip AGENCY_ONE_t1")
	assert.Equal(t, "AGENCY_ONE_ROUTE_100", trip1Ref.RouteID)

	trip3Ref, ok := tripsByID["AGENCY_TWO_t3"]
	require.True(t, ok, "references.trips must retain arrival trip AGENCY_TWO_t3")
	assert.Equal(t, "AGENCY_TWO_ROUTE_200", trip3Ref.RouteID)

	// Verify references.stops retains distinct stops using the producing agency
	require.NotEmpty(t, model.Data.References.Stops)
	stopsByID := make(map[string]models.Stop, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		stopsByID[s.ID] = s
	}
	stop2Ref, ok := stopsByID["AGENCY_ONE_s2"]
	require.True(t, ok, "references.stops must retain AGENCY_ONE_s2")
	assert.Equal(t, "Stop 2", stop2Ref.Name)

	require.NotEmpty(t, arrival1.TripStatus.NextStop)
	assert.Contains(t, stopsByID, arrival1.TripStatus.NextStop, "references.stops must retain status NextStop")
	require.NotEmpty(t, arrival1.TripStatus.ClosestStop)
	assert.Contains(t, stopsByID, arrival1.TripStatus.ClosestStop, "references.stops must retain status ClosestStop")

	stop3Ref, ok := stopsByID["AGENCY_TWO_s3"]
	require.True(t, ok, "references.stops must retain AGENCY_TWO_s3")
	assert.Equal(t, "Stop 3", stop3Ref.Name)

	// Verify references.routes retains routes for both agencies with underscores
	require.NotEmpty(t, model.Data.References.Routes)
	routesByID := make(map[string]models.Route, len(model.Data.References.Routes))
	for _, r := range model.Data.References.Routes {
		routesByID[r.ID] = r
	}
	route1Ref, ok := routesByID["AGENCY_ONE_ROUTE_100"]
	require.True(t, ok, "references.routes must retain AGENCY_ONE_ROUTE_100")
	assert.Equal(t, "AGENCY_ONE", route1Ref.AgencyID)

	route2Ref, ok := routesByID["AGENCY_TWO_ROUTE_200"]
	require.True(t, ok, "references.routes must retain AGENCY_TWO_ROUTE_200")
	assert.Equal(t, "AGENCY_TWO", route2Ref.AgencyID)

	// Verify situations retained
	require.NotEmpty(t, entry.SituationIDs)
	assert.Equal(t, "AGENCY_ONE_ALERT_1", entry.SituationIDs[0])

	// At 08:14, t2 is closer to s2 (08:10) than to its next stop s2b (08:20), outside the search radius.
	// Bounding box has 2 AGENCY_TWO stops (s3, s4) vs 1 AGENCY_ONE stop (s2), making AGENCY_TWO
	// the fallback agency. The status reference must still use AGENCY_ONE for s2b.
	testTime0814 := time.Date(2024, 6, 15, 8, 14, 0, 0, time.FixedZone("PDT", -7*3600))
	mockClock.Set(testTime0814)
	resp2, model2 := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, locationURL(testTime0814, "1000"))
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	arrivals2ByTrip := make(map[string]models.ArrivalAndDeparture, len(model2.Data.Entry.ArrivalsAndDepartures))
	for _, a := range model2.Data.Entry.ArrivalsAndDepartures {
		arrivals2ByTrip[a.TripID] = a
	}
	arrivalT2At0814, okT2 := arrivals2ByTrip["AGENCY_ONE_t2"]
	require.True(t, okT2, "arrivals at 08:14 must contain AGENCY_ONE_t2")
	require.NotNil(t, arrivalT2At0814.TripStatus)
	assert.Equal(t, "AGENCY_ONE_s2b", arrivalT2At0814.TripStatus.NextStop)
	assert.Equal(t, "AGENCY_ONE_s2", arrivalT2At0814.TripStatus.ClosestStop)

	stops2ByID := make(map[string]models.Stop, len(model2.Data.References.Stops))
	for _, s := range model2.Data.References.Stops {
		stops2ByID[s.ID] = s
	}
	stop2bRef, ok2b := stops2ByID["AGENCY_ONE_s2b"]
	require.True(t, ok2b, "references.stops must retain next stop AGENCY_ONE_s2b")
	assert.Equal(t, "Stop 2B", stop2bRef.Name)
	assert.NotContains(t, stops2ByID, "AGENCY_TWO_s2b", "must not fall back to dominant box agency AGENCY_TWO")

	// At 08:21 both trips name the shared stop s3b under their own route agency.
	// The search also lists s3b under its canonical stop agency, AGENCY_ONE.
	testTime0821 := testTime0800.Add(21 * time.Minute)
	mockClock.Set(testTime0821)
	sharedResp, shared := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, locationURL(testTime0821, "1200"))
	require.Equal(t, http.StatusOK, sharedResp.StatusCode)
	assert.Contains(t, shared.Data.Entry.StopIDs, "AGENCY_ONE_s3b")
	assert.NotContains(t, shared.Data.Entry.StopIDs, "AGENCY_TWO_s3b")
	statusNextStops := make(map[string]string)
	for _, arrival := range shared.Data.Entry.ArrivalsAndDepartures {
		require.NotNil(t, arrival.TripStatus)
		statusNextStops[arrival.TripID] = arrival.TripStatus.NextStop
	}
	assert.Equal(t, "AGENCY_ONE_s3b", statusNextStops["AGENCY_ONE_t2"])
	assert.Equal(t, "AGENCY_TWO_s3b", statusNextStops["AGENCY_TWO_t3"])
	sharedStopRefs := make(map[string]int)
	sharedParents := make(map[string]string)
	for _, stop := range shared.Data.References.Stops {
		sharedStopRefs[stop.ID]++
		sharedParents[stop.ID] = stop.Parent
	}
	assert.Equal(t, 1, sharedStopRefs["AGENCY_ONE_s3b"])
	assert.Equal(t, 1, sharedStopRefs["AGENCY_TWO_s3b"])
	assert.Equal(t, "AGENCY_ONE_parent_s3b", sharedParents["AGENCY_ONE_s3b"])
	assert.Equal(t, "AGENCY_TWO_parent_s3b", sharedParents["AGENCY_TWO_s3b"])
	assert.Equal(t, 1, sharedStopRefs["AGENCY_ONE_parent_s3b"])
	assert.Equal(t, 1, sharedStopRefs["AGENCY_TWO_parent_s3b"])

	// Verify references.agencies retains both agencies with underscores
	require.NotEmpty(t, model.Data.References.Agencies)
	agenciesByID := make(map[string]models.AgencyReference, len(model.Data.References.Agencies))
	for _, a := range model.Data.References.Agencies {
		agenciesByID[a.ID] = a
	}
	agency1Ref, ok := agenciesByID["AGENCY_ONE"]
	require.True(t, ok, "references.agencies must retain AGENCY_ONE")
	assert.Equal(t, "Agency One", agency1Ref.Name)

	agency2Ref, ok := agenciesByID["AGENCY_TWO"]
	require.True(t, ok, "references.agencies must retain AGENCY_TWO")
	assert.Equal(t, "Agency Two", agency2Ref.Name)

	// Verify route alerts for retained stops resolve when the agency has an underscore
	assert.Contains(t, entry.SituationIDs, utils.FormCombinedID("AGENCY_ONE", "ALERT_1"))
}
