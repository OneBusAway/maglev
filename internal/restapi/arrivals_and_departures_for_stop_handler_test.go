package restapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

func TestSortArrivalsByBestTime(t *testing.T) {
	base := time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC)
	late := models.ArrivalAndDeparture{
		TripID:               "agency_late",
		ScheduledArrivalTime: models.NewModelTime(base),
		PredictedArrivalTime: models.NewModelTime(base.Add(30 * time.Minute)),
		Predicted:            true,
		StopSequence:         1,
	}
	onTime := models.ArrivalAndDeparture{
		TripID:               "agency_ontime",
		ScheduledArrivalTime: models.NewModelTime(base.Add(10 * time.Minute)),
		Predicted:            false,
		StopSequence:         1,
	}
	sameTimeEarlierTrip := models.ArrivalAndDeparture{
		TripID:               "agency_a",
		ScheduledArrivalTime: models.NewModelTime(base.Add(40 * time.Minute)),
		Predicted:            false,
		StopSequence:         4,
	}
	sameTimeLaterTrip := models.ArrivalAndDeparture{
		TripID:               "agency_b",
		ScheduledArrivalTime: models.NewModelTime(base.Add(40 * time.Minute)),
		Predicted:            false,
		StopSequence:         1,
	}
	// Same best time and trip, inserted with the later stop first.
	sameTripLaterStop := models.ArrivalAndDeparture{
		TripID:               "agency_same",
		ScheduledArrivalTime: models.NewModelTime(base.Add(40 * time.Minute)),
		Predicted:            false,
		StopSequence:         2,
	}
	sameTripEarlierStop := models.ArrivalAndDeparture{
		TripID:               "agency_same",
		ScheduledArrivalTime: models.NewModelTime(base.Add(40 * time.Minute)),
		Predicted:            false,
		StopSequence:         1,
	}

	arrivals := []models.ArrivalAndDeparture{
		sameTimeLaterTrip, late, sameTimeEarlierTrip, sameTripLaterStop, sameTripEarlierStop, onTime,
	}
	sortArrivalsByBestTime(arrivals)

	got := make([]string, len(arrivals))
	gotStopSequences := make([]int, len(arrivals))
	for i, a := range arrivals {
		got[i] = a.TripID
		gotStopSequences[i] = a.StopSequence
	}
	assert.Equal(t, []string{
		"agency_ontime",
		"agency_late",
		"agency_a",
		"agency_b",
		"agency_same",
		"agency_same",
	}, got)
	assert.Equal(t, []int{1, 1, 4, 1, 1, 2}, gotStopSequences)
}

// A trip-level delay on the 10:17 trip must move it after the 10:47 trip.
// Without the sort this stays first, which is the stop_times order.
func TestArrivalsAndDeparturesForStop_LateTripSortsAfterOnTime(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	delay := 45 * time.Minute
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:    gtfs.TripID{ID: "d8caf694-87e1-4f9f-b51e-4a32287e3a50"},
		Delay: &delay,
	}})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}))

	require.GreaterOrEqual(t, len(model.Data.Entry.ArrivalsAndDepartures), 3)
	got := []string{
		model.Data.Entry.ArrivalsAndDepartures[0].TripID,
		model.Data.Entry.ArrivalsAndDepartures[1].TripID,
		model.Data.Entry.ArrivalsAndDepartures[2].TripID,
	}
	assert.Equal(t, []string{
		"25_6a3ef1d9-13d7-488b-8528-633ce9bbeb6d",
		"25_d8caf694-87e1-4f9f-b51e-4a32287e3a50",
		"25_1c782b7e-3ed5-4f1d-b68d-c1f1cd9c4ab5",
	}, got)
}

func assertArrivalsSortedByBestTime(t *testing.T, arrivals []models.ArrivalAndDeparture) {
	t.Helper()
	for i := 1; i < len(arrivals); i++ {
		prev, curr := arrivals[i-1], arrivals[i]
		prevBest, currBest := bestArrivalMillis(prev), bestArrivalMillis(curr)
		if prevBest == currBest {
			assert.LessOrEqual(t, prev.TripID, curr.TripID, "arrival[%d] trip ID", i)
			if prev.TripID == curr.TripID {
				assert.LessOrEqual(t, prev.StopSequence, curr.StopSequence, "arrival[%d] stop sequence", i)
			}
			continue
		}
		assert.Less(t, prevBest, currBest, "arrival[%d] best time", i)
	}
}

func arrivalsAndDeparturesURL(stopID string, params ...url.Values) string {
	q := url.Values{"key": {"TEST"}}
	for _, p := range params {
		maps.Copy(q, p)
	}
	return "/api/where/arrivals-and-departures-for-stop/" + stopID + ".json?" + q.Encode()
}

// arrivalsTestStopID is a combined stop ID for a RABA stop with scheduled service
// active during arrivalsTestClock. Stop 4062 ("Churn Creek Rd at Hillmonte Dr") is on
// route 25_154 with weekday-only service (calendar c_1658_b_18260_d_31).
var arrivalsTestStopID = testdata.Stop4062.ID

// arrivalsTestClock is a Friday 11:00 America/Los_Angeles inside the RABA calendar window.
// Stop4062's 11:17 scheduled arrival lands within the default 5-min-before / 35-min-after window.
var arrivalsTestClock = func() time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return time.Date(2025, 6, 13, 11, 0, 0, 0, loc)
}()

func TestArrivalsAndDeparturesForStopHandlerRequiresValidApiKey(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		"/api/where/arrivals-and-departures-for-stop/"+arrivalsTestStopID+".json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestArrivalsAndDeparturesForStopHandlerEndToEnd(t *testing.T) {
	// MockClock pinned inside the RABA service window so Stop4062's 11:17 arrival is in scope.
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	// Use a wider window to ensure scheduled arrivals are present even if the closest
	// stop_time falls just outside the default 5-min-before / 35-min-after.
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)
	assert.Equal(t, models.APIVersion, model.Version)
	assert.NotZero(t, model.CurrentTime)

	entry := model.Data.Entry
	assert.Equal(t, arrivalsTestStopID, entry.StopID)
	assert.NotNil(t, entry.NearbyStopIDs)
	assert.NotNil(t, entry.SituationIDs)

	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
	require.Greater(t, len(entry.ArrivalsAndDepartures), 1, "Stop4062 should have more than one arrival in the wide window")
	assertArrivalsSortedByBestTime(t, entry.ArrivalsAndDepartures)

	// TripHeadsign is intentionally not asserted here: RABA's route 25_154 trips have
	// empty trip_headsign in the static feed, and the spec does not require a non-empty value.
	for i, a := range entry.ArrivalsAndDepartures {
		assert.Equal(t, arrivalsTestStopID, a.StopID, "arrival[%d].StopID", i)
		assert.NotEmpty(t, a.RouteID, "arrival[%d].RouteID", i)
		assert.NotEmpty(t, a.TripID, "arrival[%d].TripID", i)
	}

	require.NotEmpty(t, model.Data.References.Routes)
	require.NotEmpty(t, model.Data.References.Trips)
	require.NotEmpty(t, model.Data.References.Stops)
}

// TestArrivalsAndDeparturesForStopHandlerExcludesReferences verifies that
// includeReferences=false returns the entry data with empty reference arrays,
// matching the wiki's intended behavior for the list endpoint.
func TestArrivalsAndDeparturesForStopHandlerExcludesReferences(t *testing.T) {
	api := createTestApi(t)
	api.Clock = clock.NewMockClock(arrivalsTestClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, stopCode, err := utils.ExtractAgencyIDAndCodeID(arrivalsTestStopID)
	require.NoError(t, err)
	const alertID = "plural-arrivals-reference-contract-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{StopID: &stopCode}},
		Header:           []gtfs.AlertText{{Text: "Reference contract alert", Language: "en"}},
	})

	_, withReferences := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore":     {"60"},
			"minutesAfter":      {"240"},
			"includeReferences": {"true"},
		}))

	resp, withoutReferences := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore":     {"60"},
			"minutesAfter":      {"240"},
			"includeReferences": {"false"},
		}))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, withoutReferences.Data.Entry.ArrivalsAndDepartures,
		"the entry must still be populated when references are suppressed")

	wantSituationID := internalgtfs.SituationID(alertID, api.GtfsManager.FirstStaticAgencyID())
	require.Contains(t, withReferences.Data.Entry.SituationIDs, wantSituationID,
		"the stop alert must give the entry a situation ID to compare")
	require.NotEmpty(t, withReferences.Data.References.Situations,
		"the comparison request must have references enabled")
	assert.Equal(t, withReferences.Data.Entry, withoutReferences.Data.Entry,
		"suppressing references must not change the entry")
	assert.NotNil(t, withoutReferences.Data.Entry.NearbyStopIDs)

	references := withoutReferences.Data.References
	assert.NotNil(t, references.Agencies)
	assert.Empty(t, references.Agencies)
	assert.NotNil(t, references.Routes)
	assert.Empty(t, references.Routes)
	assert.NotNil(t, references.Trips)
	assert.Empty(t, references.Trips)
	assert.NotNil(t, references.Stops)
	assert.Empty(t, references.Stops)
	assert.NotNil(t, references.Situations)
	assert.Empty(t, references.Situations)
	assert.NotNil(t, references.StopTimes)
	assert.Empty(t, references.StopTimes)
}

func TestArrivalsAndDeparturesForStopHandlerRejectsInvalidIncludeReferences(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"includeReferences": {"notabool"}}))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotEmpty(t, model.Data.FieldErrors["includeReferences"])
}

// TestArrivalsAndDeparturesForStopHandler_StopCodeFallback tests that arrivals_and_departures_for_stop_handler
// falls back to the raw stop entity id for code when the stop code is not supplied in the feed.
func TestArrivalsAndDeparturesForStopHandler_TimeZeroReturnsEmpty(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"time": {"0"}}))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	assert.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"time=0 queries epoch 0 (1970) and must return no arrivals")
}

func TestArrivalsAndDeparturesForStopHandler_StopCodeFallback(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	ctx := context.Background()
	_, bareStopId, err := utils.ExtractAgencyIDAndCodeID(arrivalsTestStopID)
	require.NoError(t, err)
	// simulate a stop, whose stop_code is not defined in the feed and
	// is thus stored as null in the DB.
	_, err = api.GtfsManager.GtfsDB.DB.ExecContext(ctx,
		"UPDATE stops SET code = NULL WHERE id = ?", bareStopId)
	require.NoError(t, err)

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID,
			url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures,
		"Stop4062 should have an arrival in the test window")

	var stopReference *models.Stop
	for i := range model.Data.References.Stops {
		if model.Data.References.Stops[i].ID == arrivalsTestStopID {
			stopReference = &model.Data.References.Stops[i]
			break
		}
	}
	require.NotNil(t, stopReference, "expected the queried stop in references.stops")
	assert.Equal(t, bareStopId, stopReference.Code,
		"stop code should fall back to the raw stop ID when stop_code is not defined in the feed")
}

// TestArrivalsAndDeparturesForStopHandler_RouteStopAlertOnMatchingArrival verifies
// that a {routeID+stopID} alert appears on arrivals for that route at that stop
// and resolves in references. TripStatus keeps the vehicle-journey set, so the
// composite is not copied onto it.
func TestArrivalsAndDeparturesForStopHandler_RouteStopAlertOnMatchingArrival(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}})
	_, initial := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.NotEmpty(t, initial.Data.Entry.ArrivalsAndDepartures,
		"fixture stop should have an arrival in the test window")

	target := initial.Data.Entry.ArrivalsAndDepartures[0]
	agencyID, routeID, err := utils.ExtractAgencyIDAndCodeID(target.RouteID)
	require.NoError(t, err)
	_, stopCode, err := utils.ExtractAgencyIDAndCodeID(arrivalsTestStopID)
	require.NoError(t, err)

	const alertID = "plural-arrivals-route-stop-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{
			RouteID: &routeID,
			StopID:  &stopCode,
		}},
		Header: []gtfs.AlertText{{Text: "Route+stop alert", Language: "en"}},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	var affectedArrival *models.ArrivalAndDeparture
	for i := range model.Data.Entry.ArrivalsAndDepartures {
		arrival := &model.Data.Entry.ArrivalsAndDepartures[i]
		if arrival.RouteID == target.RouteID {
			affectedArrival = arrival
			break
		}
	}
	require.NotNil(t, affectedArrival, "expected an arrival on the alerted route")
	require.NotNil(t, affectedArrival.TripStatus)
	assert.Contains(t, affectedArrival.SituationIDs, wantSituationID,
		"matching arrival must include the route+stop alert")
	assert.NotContains(t, affectedArrival.TripStatus.SituationIDs, wantSituationID,
		"route+stop stays off TripStatus; that set is the vehicle journey")
	assert.NotContains(t, model.Data.Entry.SituationIDs, wantSituationID,
		"route+stop stays off entry.situationIds; that list is stop + serving-route only")

	for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
		if arrival.RouteID == target.RouteID {
			continue
		}
		assert.NotContains(t, arrival.SituationIDs, wantSituationID,
			"arrivals on other routes at this stop must not get the route+stop alert")
	}

	var referenced bool
	for _, situation := range model.Data.References.Situations {
		if situation.ID == wantSituationID {
			referenced = true
			break
		}
	}
	assert.True(t, referenced,
		"arrival situationId %q must resolve in references.situations", wantSituationID)
}

// TestArrivalsAndDeparturesForStopHandler_TripStopAlertOnMatchingArrival verifies
// that a {tripID+stopID} alert appears on the matching arrival and not on other
// trips at the same stop. Index unit tests cover exclusion from byTrip/byStop.
func TestArrivalsAndDeparturesForStopHandler_TripStopAlertOnMatchingArrival(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}})
	_, initial := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.NotEmpty(t, initial.Data.Entry.ArrivalsAndDepartures,
		"fixture stop should have an arrival in the test window")

	target := initial.Data.Entry.ArrivalsAndDepartures[0]
	agencyID, tripID, err := utils.ExtractAgencyIDAndCodeID(target.TripID)
	require.NoError(t, err)
	_, stopCode, err := utils.ExtractAgencyIDAndCodeID(arrivalsTestStopID)
	require.NoError(t, err)

	const alertID = "plural-arrivals-trip-stop-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID: alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{
			TripID: &gtfs.TripID{ID: tripID},
			StopID: &stopCode,
		}},
		Header: []gtfs.AlertText{{Text: "Trip+stop alert", Language: "en"}},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	var affectedArrival *models.ArrivalAndDeparture
	for i := range model.Data.Entry.ArrivalsAndDepartures {
		arrival := &model.Data.Entry.ArrivalsAndDepartures[i]
		if arrival.TripID == target.TripID {
			affectedArrival = arrival
			break
		}
	}
	require.NotNil(t, affectedArrival, "expected the alerted trip arrival")
	require.NotNil(t, affectedArrival.TripStatus)
	assert.Contains(t, affectedArrival.SituationIDs, wantSituationID)
	assert.NotContains(t, affectedArrival.TripStatus.SituationIDs, wantSituationID,
		"trip+stop stays off TripStatus; that set is the vehicle journey")
	assert.NotContains(t, model.Data.Entry.SituationIDs, wantSituationID,
		"trip+stop stays off entry.situationIds; that list is stop + serving-route only")

	for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
		if arrival.TripID == target.TripID {
			continue
		}
		assert.NotContains(t, arrival.SituationIDs, wantSituationID,
			"other trips at this stop must not get the trip+stop alert")
	}

	var referenced bool
	for _, situation := range model.Data.References.Situations {
		if situation.ID == wantSituationID {
			referenced = true
			break
		}
	}
	assert.True(t, referenced,
		"arrival situationId %q must resolve in references.situations", wantSituationID)
}

// TestArrivalsAndDeparturesForStopHandler_RouteAlertReferences verifies that a
// route-level alert appears on the affected arrival and that its situation ID
// resolves in references.situations.
func TestArrivalsAndDeparturesForStopHandler_RouteAlertReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}})
	_, initial := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.NotEmpty(t, initial.Data.Entry.ArrivalsAndDepartures,
		"fixture stop should have an arrival in the test window")

	target := initial.Data.Entry.ArrivalsAndDepartures[0]
	agencyID, routeID, err := utils.ExtractAgencyIDAndCodeID(target.RouteID)
	require.NoError(t, err)

	const alertID = "plural-arrivals-route-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID}},
		Header:           []gtfs.AlertText{{Text: "Plural arrivals route alert", Language: "en"}},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	var affectedArrival *models.ArrivalAndDeparture
	for i := range model.Data.Entry.ArrivalsAndDepartures {
		arrival := &model.Data.Entry.ArrivalsAndDepartures[i]
		if arrival.RouteID == target.RouteID {
			affectedArrival = arrival
			break
		}
	}
	require.NotNil(t, affectedArrival, "expected an arrival on the alerted route")
	require.NotNil(t, affectedArrival.TripStatus)
	assert.Equal(t, affectedArrival.TripStatus.SituationIDs, affectedArrival.SituationIDs,
		"arrival situationIds must be the ones BuildTripStatus resolved, not a second lookup")
	assert.Contains(t, affectedArrival.SituationIDs, wantSituationID,
		"an arrival must include its route-level alert")

	var referenced bool
	for _, situation := range model.Data.References.Situations {
		if situation.ID == wantSituationID {
			referenced = true
			break
		}
	}
	assert.True(t, referenced,
		"arrival situationId %q must resolve in references.situations", wantSituationID)
}

// TestArrivalsAndDeparturesForStopHandler_TripAlertReferences verifies that a
// plain trip-scoped alert appears on the matching arrival and its TripStatus,
// resolves in references.situations, and stays off entry.situationIds (which
// holds only stop and serving-route alerts).
func TestArrivalsAndDeparturesForStopHandler_TripAlertReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}})
	_, initial := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.NotEmpty(t, initial.Data.Entry.ArrivalsAndDepartures,
		"fixture stop should have an arrival in the test window")

	target := initial.Data.Entry.ArrivalsAndDepartures[0]
	agencyID, tripID, err := utils.ExtractAgencyIDAndCodeID(target.TripID)
	require.NoError(t, err)

	const alertID = "plural-arrivals-trip-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{TripID: &gtfs.TripID{ID: tripID}}},
		Header:           []gtfs.AlertText{{Text: "Plural arrivals trip alert", Language: "en"}},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	var matchedCount int
	for i := range model.Data.Entry.ArrivalsAndDepartures {
		arrival := &model.Data.Entry.ArrivalsAndDepartures[i]
		if arrival.TripID == target.TripID {
			matchedCount++
			require.NotNil(t, arrival.TripStatus)
			assert.Contains(t, arrival.SituationIDs, wantSituationID,
				"matching arrival must include the trip-level alert")
			assert.Contains(t, arrival.TripStatus.SituationIDs, wantSituationID,
				"trip-level alert must remain on TripStatus")
		} else {
			assert.NotContains(t, arrival.SituationIDs, wantSituationID,
				"other trips at this stop must not get the trip-level alert")
		}
	}
	require.Positive(t, matchedCount, "expected an arrival on the alerted trip")
	assert.NotContains(t, model.Data.Entry.SituationIDs, wantSituationID,
		"trip-level alert stays off entry.situationIds; that list is stop + serving-route only")

	var referenced bool
	for _, situation := range model.Data.References.Situations {
		if situation.ID == wantSituationID {
			referenced = true
			break
		}
	}
	assert.True(t, referenced,
		"arrival situationId %q must resolve in references.situations", wantSituationID)
}

func TestArrivalsAndDeparturesForStopHandler_AgencyAlertWithoutArrivals(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	agencyID := testdata.Raba.ID
	const alertID = "agency-wide-alert"
	api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
		ID:               alertID,
		InformedEntities: []gtfs.AlertInformedEntity{{AgencyID: &agencyID}},
		Header:           []gtfs.AlertText{{Text: "Agency-wide alert", Language: "en"}},
	})

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"0"}, "minutesAfter": {"0"}})
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"the empty window must leave no arrival to carry the alert")

	wantSituationID := utils.FormCombinedID(agencyID, alertID)
	assert.Contains(t, model.Data.Entry.SituationIDs, wantSituationID,
		"a stop must show its agency's agency-wide alerts")
	var referencedIDs []string
	for _, situation := range model.Data.References.Situations {
		referencedIDs = append(referencedIDs, situation.ID)
	}
	assert.Contains(t, referencedIDs, wantSituationID)
}

func TestArrivalsAndDeparturesForStopHandler_RouteAlertWithoutArrivals(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// Route 154 is the only route serving stop 4062; route 15 doesn't serve it.
	const servingRouteID = "154"
	const otherRouteID = "15"
	routeIDs := map[string]string{
		"serving-route-alert": servingRouteID,
		"other-route-alert":   otherRouteID,
	}
	for alertID, routeID := range routeIDs {
		api.GtfsManager.MockAddAlert("feed-0", gtfs.Alert{
			ID:               alertID,
			InformedEntities: []gtfs.AlertInformedEntity{{RouteID: &routeID}},
			Header:           []gtfs.AlertText{{Text: "Route alert", Language: "en"}},
		})
	}

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"0"}, "minutesAfter": {"0"}})
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"the empty window must leave no arrival to carry the alert")

	agencyID := testdata.Raba.ID
	servingSituationID := utils.FormCombinedID(agencyID, "serving-route-alert")
	assert.Contains(t, model.Data.Entry.SituationIDs, servingSituationID,
		"a stop must show alerts for the routes that serve it")
	assert.NotContains(t, model.Data.Entry.SituationIDs, utils.FormCombinedID(agencyID, "other-route-alert"),
		"a stop must not show alerts for routes that don't serve it")
	var referencedIDs []string
	for _, situation := range model.Data.References.Situations {
		referencedIDs = append(referencedIDs, situation.ID)
	}
	assert.Contains(t, referencedIDs, servingSituationID)
}

func TestArrivalsAndDeparturesForStopHandlerTimeParams(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	specificTimeMs := arrivalsTestClock.UnixMilli()

	tests := []struct {
		name   string
		params url.Values
	}{
		{"minutesAfter and minutesBefore", url.Values{"minutesAfter": {"60"}, "minutesBefore": {"10"}}},
		{"absolute time param", url.Values{"time": {fmt.Sprintf("%d", specificTimeMs)}}},
		{"datetime format param", url.Values{"time": {"2025-06-13_08-00-00"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, tt.params))

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, http.StatusOK, model.Code)
			assert.Equal(t, arrivalsTestStopID, model.Data.Entry.StopID)
			assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
		})
	}
}

// time accepts yyyy-MM-dd_HH-mm-ss in the agency timezone, like Java. The
// arrivals must cluster around the requested hour, proving the value was read
// as a datetime rather than ignored in favor of the clock.
func TestArrivalsAndDeparturesForStopAcceptsDateTimeFormat(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore": {"60"},
			"minutesAfter":  {"240"},
			"time":          {"2025-06-13_08-00-00"},
		}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.FieldErrors)

	arrivals := model.Data.Entry.ArrivalsAndDepartures
	require.NotEmpty(t, arrivals, "Friday 08:00 must have scheduled service on the fixture")

	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	windowStart := time.Date(2025, 6, 13, 7, 0, 0, 0, loc).UnixMilli()
	windowEnd := time.Date(2025, 6, 13, 12, 0, 0, 0, loc).UnixMilli()
	for _, a := range arrivals {
		scheduled := a.ScheduledArrivalTime.UnixMilli()
		assert.GreaterOrEqual(t, scheduled, windowStart, "arrival scheduled before the requested window")
		assert.LessOrEqual(t, scheduled, windowEnd, "arrival scheduled after the requested window")
	}
}

// TestArrivalsAndDeparturesWithFrequency verifies the batch-fetched frequency
// data lands on each ArrivalAndDeparture row in the plural handler:
// frequency-based trips (both exact_times variants) carry their window, and
// non-frequency trips keep the field null.
func TestArrivalsAndDeparturesWithFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	combinedStopID := utils.FormCombinedID(freqAgencyID, freqStopAID)
	// The fixture serves stop A with freq-trip (06:00) and freq-exact-trip
	// (06:00) from their 06:00-09:00 windows, and freq-normal-trip at 08:00.
	// Querying at 06:02 (default frequency window 06:00-06:32) surfaces only the two
	// frequency-based arrivals; querying at 08:05 with a zero frequency window
	// isolates the normal scheduled arrival.
	windowRequests := []struct {
		name        string
		timeMs      int64
		extraParams url.Values
		wantTripIDs []string
		wantFreq    bool
	}{
		{
			name:        "frequency-based arrivals carry their window",
			timeMs:      time.Date(2025, 6, 12, 6, 2, 0, 0, time.UTC).UnixMilli(),
			wantTripIDs: []string{freqTripID, freqExactTripID},
			wantFreq:    true,
		},
		{
			name:   "non-frequency arrival keeps frequency null",
			timeMs: time.Date(2025, 6, 12, 8, 5, 0, 0, time.UTC).UnixMilli(),
			extraParams: url.Values{
				"frequencyMinutesBefore": {"0"},
				"frequencyMinutesAfter":  {"0"},
			},
			wantTripIDs: []string{freqNormalTripD},
			wantFreq:    false,
		},
	}

	for _, tc := range windowRequests {
		t.Run(tc.name, func(t *testing.T) {
			params := url.Values{
				"time": {fmt.Sprintf("%d", tc.timeMs)},
			}
			for k, v := range tc.extraParams {
				params[k] = v
			}
			endpoint := arrivalsAndDeparturesURL(combinedStopID, params)
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, http.StatusOK, model.Code)

			arrivals := model.Data.Entry.ArrivalsAndDepartures
			require.Len(t, arrivals, len(tc.wantTripIDs), "window should surface exactly the expected arrivals")

			for _, a := range arrivals {
				_, aTripID, err := utils.ExtractAgencyIDAndCodeID(a.TripID)
				require.NoError(t, err)
				assert.Contains(t, tc.wantTripIDs, aTripID)

				if !tc.wantFreq {
					assert.Nil(t, a.Frequency, "non-frequency trip %q must not carry frequency data", aTripID)
					continue
				}

				require.NotNil(t, a.Frequency, "frequency-based trip %q must carry frequency data", aTripID)
				// Fixture windows span 06:00-09:00 UTC on the 2025-06-12
				// service date. Compare instants (millis): ModelTime round-trips
				// through JSON in time.Local.
				assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC).UnixMilli(), a.Frequency.StartTime.UnixMilli())
				assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), a.Frequency.EndTime.UnixMilli())

				switch aTripID {
				case freqTripID:
					assert.Equal(t, 0, a.Frequency.ExactTimes)
					assert.Equal(t, 600*time.Second, a.Frequency.Headway.Duration)
				case freqExactTripID:
					assert.Equal(t, 1, a.Frequency.ExactTimes)
					assert.Equal(t, 1800*time.Second, a.Frequency.Headway.Duration)
				}
			}
		})
	}
}

func TestArrivalsAndDeparturesForStopHandlerWithInvalidStopID(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	invalidStopID := utils.FormCombinedID(testdata.Raba.ID, "invalid_stop")

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(invalidStopID))

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
	assert.Equal(t, "resource not found", model.Text)
}

func TestArrivalsAndDeparturesForStopHandlerInvalidIDs(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	tests := []struct {
		name           string
		stopID         string
		expectedStatus int
	}{
		{"Malformed format (looks valid but unknown)", "invalid_format", http.StatusNotFound},
		{"No agency separator", "1110", http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(tt.stopID))

			assert.Equal(t, tt.expectedStatus, resp.StatusCode)
			assert.Equal(t, tt.expectedStatus, model.Code)
		})
	}
}

func TestArrivalsAndDeparturesForStopHandlerNoActiveServices(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.RealClock{})
	defer cleanup()

	// Well past every RABA calendar end date, so no service can be active.
	futureTime := time.Date(2050, 1, 1, 12, 0, 0, 0, time.UTC)
	timeMs := futureTime.UnixMilli()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"time": {fmt.Sprintf("%d", timeMs)}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, arrivalsTestStopID, model.Data.Entry.StopID)
	assert.Empty(t, model.Data.Entry.ArrivalsAndDepartures)
	assert.NotNil(t, model.Data.Entry.NearbyStopIDs)
	assert.NotNil(t, model.Data.Entry.SituationIDs)
	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
	// Routes serving the stop are referenced whether or not any service runs (Java does the same).
	assert.NotEmpty(t, model.Data.References.Routes)
	assert.Empty(t, model.Data.References.Trips)
}

// TestArrivalsAndDeparturesForStopHandlerNoServiceAtStop covers a stop whose
// only route doesn't run on the query day while another route does. Java
// returns a bare `null` body here; maglev deliberately returns the normal
// envelope with the stop, its route and an empty arrivals list (#2102).
func TestArrivalsAndDeparturesForStopHandlerNoServiceAtStop(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"NS,No Service Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"weekday-route,NS,WK,Weekday Route,3\n" +
			"daily-route,NS,DY,Daily Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"weekdays,1,1,1,1,1,0,0,20240101,20991231\n" +
			"daily,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"weekday-stop,Weekday Stop,37.7749,-122.4194\n" +
			"daily-stop,Daily Stop,37.7849,-122.4094\n" +
			"shared-stop,Shared Stop,37.7949,-122.3994\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
			"weekday-route,weekdays,weekday-trip,Weekday,0,weekday-block\n" +
			"daily-route,daily,daily-trip,Daily,0,daily-block\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"weekday-trip,12:00:00,12:00:00,weekday-stop,1\n" +
			"weekday-trip,12:10:00,12:10:00,shared-stop,2\n" +
			"daily-trip,12:00:00,12:00:00,daily-stop,1\n" +
			"daily-trip,12:10:00,12:10:00,shared-stop,2\n",
	}
	sunday := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	monday := sunday.AddDate(0, 0, 1)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(sunday), "no-service-at-stop.zip", files)
	defer api.Shutdown()

	tests := []struct {
		name      string
		stopCode  string
		routeCode string
		queryTime time.Time
		wantTrips []string
	}{
		{"only route doesn't run that day", "weekday-stop", "weekday-route", sunday, []string{}},
		{"same stop on a service day", "weekday-stop", "weekday-route", monday, []string{"weekday-trip"}},
		{"another stop's route runs that day", "daily-stop", "daily-route", sunday, []string{"daily-trip"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopID := utils.FormCombinedID("NS", tt.stopCode)
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
				arrivalsAndDeparturesURL(stopID, url.Values{"time": {fmt.Sprint(tt.queryTime.UnixMilli())}}))

			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, http.StatusOK, model.Code)
			assert.Equal(t, stopID, model.Data.Entry.StopID)
			assertFrequencyWindowTrips(t, model.Data.Entry.ArrivalsAndDepartures, tt.wantTrips)

			// Clients draw the stop header from these even when nothing runs.
			routeIDs := make([]string, 0, len(model.Data.References.Routes))
			for _, route := range model.Data.References.Routes {
				routeIDs = append(routeIDs, route.ID)
			}
			assert.Contains(t, routeIDs, utils.FormCombinedID("NS", tt.routeCode))
			assert.NotNil(t, model.Data.Entry.NearbyStopIDs)
			assert.NotNil(t, model.Data.Entry.SituationIDs)
		})
	}
}

func TestParseArrivalsAndDeparturesParams_AllParameters(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	req := httptest.NewRequest("GET", "/test?minutesAfter=60&minutesBefore=15&time=1609459200000", nil)

	params, errs := api.parseArrivalsAndDeparturesParams(req)

	assert.Empty(t, errs)
	assert.Equal(t, 60*time.Minute, params.After)
	assert.Equal(t, 15*time.Minute, params.Before)
	assert.False(t, params.Time.IsZero())
	assert.True(t, params.IncludeReferences)
}

func TestParseArrivalsAndDeparturesParams_DefaultValues(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	req := httptest.NewRequest("GET", "/test", nil)

	params, errs := api.parseArrivalsAndDeparturesParams(req)

	assert.Empty(t, errs)
	assert.Equal(t, 35*time.Minute, params.After) // Default for plural handler
	assert.Equal(t, 5*time.Minute, params.Before)
	assert.WithinDuration(t, api.Clock.Now(), params.Time, 1*time.Second)
	assert.True(t, params.IncludeReferences)
}

func TestParseArrivalsAndDeparturesParams_InvalidValues(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	req := httptest.NewRequest("GET", "/test?minutesAfter=invalid&minutesBefore=invalid&frequencyMinutesBefore=invalid&frequencyMinutesAfter=invalid&time=invalid", nil)

	_, errs := api.parseArrivalsAndDeparturesParams(req)

	require.NotNil(t, errs)
	assert.Equal(t, `Invalid field value for field "minutesAfter".`, errs["minutesAfter"][0])
	assert.Equal(t, `Invalid field value for field "minutesBefore".`, errs["minutesBefore"][0])
	assert.Equal(t, `Invalid field value for field "frequencyMinutesBefore".`, errs["frequencyMinutesBefore"][0])
	assert.Equal(t, `Invalid field value for field "frequencyMinutesAfter".`, errs["frequencyMinutesAfter"][0])
	assert.Equal(t, `Invalid field value for field "time".`, errs["time"][0])
}

func TestArrivalsAndDeparturesForStopHandlerWithInvalidParams(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	api.rateLimiter = NewRateLimitMiddleware(100, time.Second, nil, api.Clock)

	tests := []struct {
		name   string
		params url.Values
	}{
		{"invalid time", url.Values{"time": {"invalid"}}},
		{"date-only time rejects matching Java", url.Values{"time": {"2026-10-30"}}},
		{"negative time", url.Values{"time": {"-1000"}}},
		{"invalid minutesAfter", url.Values{"minutesAfter": {"invalid"}}},
		{"invalid frequencyMinutesBefore", url.Values{"frequencyMinutesBefore": {"invalid"}}},
		{"invalid frequencyMinutesAfter", url.Values{"frequencyMinutesAfter": {"invalid"}}},
		{"negative frequencyMinutesBefore", url.Values{"frequencyMinutesBefore": {"-1"}}},
		{"negative frequencyMinutesAfter", url.Values{"frequencyMinutesAfter": {"-1"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, tt.params))
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			if tt.params.Has("time") {
				assert.Contains(t, model.Data.FieldErrors, "time")
				assert.Equal(t, `Invalid field value for field "time".`, model.Data.FieldErrors["time"][0])
			}
		})
	}
}

func TestArrivalsAndDeparturesForStopHandler_MultiAgency_Regression(t *testing.T) {
	// Use a MockClock within the service window so the plural handler finds the trip.
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, loc))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyA  = "AgencyA"
		stopID   = "MultiAgencyStop"
		agencyB  = "AgencyB"
		routeBID = "RouteB"
		tripBID  = "TripB"
	)
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyA, Name: "Transit Agency A", Url: "http://agency-a.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("Shared Transit Center"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyB, Name: "Transit Agency B", Url: "http://agency-b.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeBID, AgencyID: agencyB,
		ShortName: nulls.String("B-Line"),
		LongName:  nulls.String("Agency B Express"),
		Type:      3,
	})
	require.NoError(t, err)
	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: "service1", Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20000101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripBID, RouteID: routeBID, ServiceID: "service1",
		TripHeadsign: nulls.String("Downtown"),
	})
	require.NoError(t, err)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripBID, StopID: stopID, StopSequence: 1,
		ArrivalTime:   int64(8 * time.Hour),
		DepartureTime: int64(8*time.Hour + 5*time.Minute),
	})
	require.NoError(t, err)

	combinedStopID := utils.FormCombinedID(agencyA, stopID)
	expectedRouteID := utils.FormCombinedID(agencyB, routeBID)

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected arrivals for multi-agency stop")
	first := model.Data.Entry.ArrivalsAndDepartures[0]
	assert.Equal(t, expectedRouteID, first.RouteID,
		"routeId should use the route's agency (AgencyB), not the stop's agency (AgencyA)")

	agencyIDs := make(map[string]bool)
	for _, ag := range model.Data.References.Agencies {
		agencyIDs[ag.ID] = true
	}
	assert.True(t, agencyIDs[agencyA], "references.agencies should contain Agency A")
	assert.True(t, agencyIDs[agencyB], "references.agencies should contain Agency B")

	require.NotEmpty(t, model.Data.References.Routes)
	foundRoute := false
	for _, r := range model.Data.References.Routes {
		if r.ID == expectedRouteID {
			foundRoute = true
			assert.Equal(t, agencyB, r.AgencyID, "route's agencyId should be AgencyB")
			break
		}
	}
	assert.True(t, foundRoute, "references.routes should contain the correctly prefixed route")
}

func TestArrivalsAndDeparturesForStopHandler_MultiAgencyStatusStopReferences(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, loc))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyA   = "AgencyStatusA"
		stopID    = "MultiAgencyStatusStop"
		agencyB   = "AgencyStatusB"
		nextStopB = "StopStatusBNext"
		routeBID  = "RouteStatusB"
		tripBID   = "TripStatusB"
		serviceID = "serviceStatus1"
	)
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyA, Name: "Transit Agency A", Url: "http://agency-a.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("Shared Transit Center"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)
	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: nextStopB, Name: nulls.String("Agency B Next Stop"),
		Lat: 47.6162, Lon: -122.3321,
	})
	require.NoError(t, err)
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyB, Name: "Transit Agency B", Url: "http://agency-b.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeBID, AgencyID: agencyB,
		ShortName: nulls.String("B-Line"),
		LongName:  nulls.String("Agency B Express"),
		Type:      3,
	})
	require.NoError(t, err)
	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20000101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripBID, RouteID: routeBID, ServiceID: serviceID,
		TripHeadsign: nulls.String("Downtown"),
	})
	require.NoError(t, err)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripBID, StopID: stopID, StopSequence: 1,
		ArrivalTime:   int64(8 * time.Hour),
		DepartureTime: int64(8*time.Hour + 1*time.Minute),
	})
	require.NoError(t, err)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripBID, StopID: nextStopB, StopSequence: 2,
		ArrivalTime:   int64(8*time.Hour + 15*time.Minute),
		DepartureTime: int64(8*time.Hour + 15*time.Minute),
	})
	require.NoError(t, err)

	combinedStopID := utils.FormCombinedID(agencyA, stopID)
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures)

	stopsByID := make(map[string]models.Stop, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		stopsByID[s.ID] = s
	}

	expectedQueriedStopID := utils.FormCombinedID(agencyA, stopID)
	assert.Contains(t, stopsByID, expectedQueriedStopID, "queried stop reference must retain AgencyA")

	expectedNextStopID := utils.FormCombinedID(agencyB, nextStopB)
	assert.Contains(t, stopsByID, expectedNextStopID, "status next stop reference must retain AgencyB")
}

func TestArrivalsAndDeparturesReturnsResultsNearMidnight(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 6, 13, 11, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stops := mustGetStops(t, api)
	if len(stops) == 0 {
		t.Skip("No stops available for testing")
	}

	foundResults := false
	for _, stop := range stops {
		stopID := utils.FormCombinedID(agency.ID, stop.ID)
		endpoint := arrivalsAndDeparturesURL(stopID, url.Values{"minutesBefore": {"15"}, "minutesAfter": {"240"}})
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
		if resp.StatusCode == http.StatusOK && len(model.Data.Entry.ArrivalsAndDepartures) > 0 {
			foundResults = true
			break
		}
	}

	assert.True(t, foundResults, "Should find at least one stop with early morning arrivals near midnight boundary")
}

// setupDelayPropTestData inserts a minimal set of DB records for testing the delay
// propagation logic. The MockClock must be at 2010-01-01 08:02:00 UTC so that
// the default 5-min-before / 35-min-after window covers the 08:00:00 arrival.
// stopSeq is the stop_sequence value written to the DB for the stop being queried.
func setupDelayPropTestData(t *testing.T, api *RestAPI, stopSeq int64) (stopCode, combinedStopID, tripID string, scheduledArrivalMs int64) {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	agencyID := "dp-agency"
	stopCode = "dp-stop"
	routeID := "dp-route"
	tripID = "dp-trip-" + t.Name()
	serviceID := "dp-svc"

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Delay Prop Agency", Url: "http://example.com", Timezone: "UTC",
	})
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopCode, Name: nulls.String("Delay Test Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID,
		ShortName: nulls.String("DT"),
		LongName:  nulls.String("Delay Test Route"),
		Type:      3,
	})
	require.NoError(t, err)
	// 2010-01-01 is a Friday; cover all days to keep setup simple.
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20100101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
		BlockID: nulls.String(delayPropBlockID(t)),
	})
	require.NoError(t, err)

	arrivalOffset := 8 * time.Hour
	departureOffset := 8*time.Hour + 5*time.Minute
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopCode, StopSequence: stopSeq,
		ArrivalTime:   int64(arrivalOffset),
		DepartureTime: int64(departureOffset),
	})
	require.NoError(t, err)

	combinedStopID = utils.FormCombinedID(agencyID, stopCode)
	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	scheduledArrivalMs = serviceMidnight.Add(arrivalOffset).UnixMilli()
	return
}

// delayPropBlockID is the block setupDelayPropTestData puts its trip in. The
// test database is shared, so each test gets its own block: otherwise one
// test's trips change the block, and the slack, another test sees.
func delayPropBlockID(t *testing.T) string {
	return "dp-block-" + t.Name()
}

// addDownstreamStop adds a second stop at GTFS sequence 5 to the trip created
// by setupDelayPropTestData and returns its ID.
func addDownstreamStop(t *testing.T, api *RestAPI, tripID string) string {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	downstreamStopID := "dp-stop-2"
	_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: downstreamStopID, Name: nulls.String("Downstream Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: downstreamStopID, StopSequence: 5,
		ArrivalTime:   int64(9 * time.Hour),
		DepartureTime: int64(9*time.Hour + 5*time.Minute),
	})
	require.NoError(t, err)
	return downstreamStopID
}

// addDownstreamSTU adds a downstream stop and a TripUpdate targeting only that
// stop. Its update names the stop by stop_id alone, which is what makes Java
// build a deviation sample from it: see sampleEntryForSTU.
func addDownstreamSTU(t *testing.T, api *RestAPI, tripID string, delay time.Duration) {
	t.Helper()
	downstreamStopID := addDownstreamStop(t, api, tripID)
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopID: &downstreamStopID, Arrival: &gtfs.StopTimeEvent{Delay: &delay}},
	})
}

// TestPluralArrivals_ExactStopMatch verifies that a StopTimeUpdate matching the
// queried stop (by stop ID) is applied directly and marks the arrival as predicted.
func TestPluralArrivals_ExactStopMatch(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopCode, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 2)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")
	seq := uint32(2)
	arrivalTime := time.Date(2010, 1, 1, 8, 1, 0, 0, time.UTC)   // 08:01:00 = 08:00 + 60s
	departureTime := time.Date(2010, 1, 1, 8, 6, 0, 0, time.UTC) // 08:06:00 = 08:05 + 60s
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{
			StopID: &stopCode, StopSequence: &seq,
			Arrival:   &gtfs.StopTimeEvent{Time: &arrivalTime},
			Departure: &gtfs.StopTimeEvent{Time: &departureTime},
		},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		scheduledDepartureMs := scheduledArrivalMs + 300000 // departure is 5 min after arrival
		assert.True(t, a.Predicted, "exact stop match should be predicted")
		assert.Equal(t, scheduledArrivalMs+60000, a.PredictedArrivalTime.UnixMilli(),
			"predicted arrival should be scheduled + 60s")
		assert.Equal(t, scheduledDepartureMs+60000, a.PredictedDepartureTime.UnixMilli(),
			"predicted departure should be scheduled + 60s")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// TestPluralArrivals_PriorStopPropagation verifies that when no StopTimeUpdate
// matches the queried stop, the delay is propagated from the closest prior stop.
func TestPluralArrivals_PriorStopPropagation(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// Stop being queried is sequence 3; prior update is at sequence 2.
	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 3)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")
	priorSeq := uint32(2)
	priorTime := time.Date(2010, 1, 1, 8, 3, 0, 0, time.UTC)
	delay := 90 * time.Second
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopSequence: &priorSeq, Arrival: &gtfs.StopTimeEvent{Time: &priorTime, Delay: &delay}},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	scheduledDepartureMs := scheduledArrivalMs + 300000
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)

	var arrival models.ArrivalAndDeparture
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID == expectedTripID {
			arrival = a
			break
		}
	}
	require.Equal(t, expectedTripID, arrival.TripID, "expected to find arrival for trip %s", expectedTripID)

	assert.True(t, arrival.Predicted, "should be predicted via prior stop propagation")
	assert.Equal(t, scheduledArrivalMs+90000, arrival.PredictedArrivalTime.UnixMilli(),
		"predicted arrival should be scheduled + propagated 90s delay")
	assert.Equal(t, scheduledDepartureMs+90000, arrival.PredictedDepartureTime.UnixMilli(),
		"a single prior update keeps the full delay on the departure")
}

// TestPluralArrivals_TripLevelDelayFallback verifies that when a TripUpdate has a
// trip-level Delay but no StopTimeUpdates, that delay is applied to the arrival.
func TestPluralArrivals_TripLevelDelayFallback(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 1)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")
	tripDelay := 120 * time.Second
	dummySeq := uint32(5)
	dummyTime := time.Date(2010, 1, 1, 8, 3, 0, 0, time.UTC)
	api.GtfsManager.MockAddTripUpdate(tripID, &tripDelay, []gtfs.StopTimeUpdate{
		{StopSequence: &dummySeq, Arrival: &gtfs.StopTimeEvent{Time: &dummyTime}},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	scheduledDepartureMs := scheduledArrivalMs + 300000
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		assert.True(t, a.Predicted, "trip-level delay should mark arrival as predicted")
		assert.Equal(t, scheduledArrivalMs+120000, a.PredictedArrivalTime.UnixMilli(),
			"predicted arrival should be scheduled + trip-level 120s delay")
		assert.Equal(t, scheduledDepartureMs+120000, a.PredictedDepartureTime.UnixMilli(),
			"a trip delay next to a stop update keeps the full delay on the departure")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// TestPluralArrivals_TripLevelDelayWithoutVehicle verifies that when a TripUpdate has a
// trip-level Delay but no vehicle position exists, the prediction still applies.
// Prediction is no longer gated on vehicle != nil.
func TestPluralArrivals_TripLevelDelayWithoutVehicle(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 1)
	tripDelay := 120 * time.Second
	dummySeq := uint32(5)
	dummyTime := time.Date(2010, 1, 1, 8, 3, 0, 0, time.UTC)
	api.GtfsManager.MockAddTripUpdate(tripID, &tripDelay, []gtfs.StopTimeUpdate{
		{StopSequence: &dummySeq, Arrival: &gtfs.StopTimeEvent{Time: &dummyTime}},
	}) // NO vehicle added

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	scheduledDepartureMs := scheduledArrivalMs + 300000
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		assert.True(t, a.Predicted, "trip-level delay without vehicle should still be predicted")
		assert.Equal(t, scheduledArrivalMs+120000, a.PredictedArrivalTime.UnixMilli())
		assert.Equal(t, scheduledDepartureMs+120000, a.PredictedDepartureTime.UnixMilli(),
			"a trip delay next to a stop update keeps the full delay on the departure")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// TestPluralArrivals_TripUpdateWithoutVehicle verifies that a stop-level
// StopTimeUpdate produces predictions even when no vehicle position exists.
// (Sibling: TripLevelDelayWithoutVehicle covers the trip-level case.)
func TestPluralArrivals_TripUpdateWithoutVehicle(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 1)

	// Stop-level delay update WITHOUT a vehicle — the absence of MockAddVehicle is the test.
	seq := uint32(1)
	arrivalTime := time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC)   // 08:02:00 = 08:00 + 120s
	departureTime := time.Date(2010, 1, 1, 8, 7, 0, 0, time.UTC) // 08:07:00 = 08:05 + 120s
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{
			StopSequence: &seq,
			Arrival:      &gtfs.StopTimeEvent{Time: &arrivalTime},
			Departure:    &gtfs.StopTimeEvent{Time: &departureTime},
		},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	scheduledDepartureMs := scheduledArrivalMs + 300000
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		assert.True(t, a.Predicted, "stop-level delay without vehicle should still be predicted")
		assert.Equal(t, scheduledArrivalMs+120000, a.PredictedArrivalTime.UnixMilli(),
			"predicted arrival should be scheduled + 120s delay")
		assert.Equal(t, scheduledDepartureMs+120000, a.PredictedDepartureTime.UnixMilli(),
			"predicted departure should be scheduled + 120s delay")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// TestPluralArrivals_BlockNotActiveDoesNotShiftEffectiveTime is the
// handler-level regression for the blockNotActive discard signal. When the
// trip-level delay exceeds 1h, the GetScheduleDeviationForBlock helper
// returns (0, false) to mirror Java's "discard the whole VehicleLocationRecord"
// behaviour. The handler MUST NOT then surface that delay through the
// snapshot's effectiveTime shift — the response should look as if no RT
// deviation data exists at all.
//
// We assert on the user-visible signals:
//   - tripStatus.scheduleDeviation == 0 (no shift was recorded)
//   - distanceFromStop/numberOfStopsAway come from an UNSHIFTED snapshot
//     (same as a baseline run with no TripUpdate at all)
//
// A future refactor that "helpfully" applies the discarded deviation would
// fail the first assertion; a refactor that fell through to STU-based
// shifting would fail the second.
func TestPluralArrivals_BlockNotActiveDoesNotShiftEffectiveTime(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))

	// === Baseline: same fixture, NO TripUpdate. Captures the unshifted snapshot. ===
	baselineAPI := createTestApiWithClock(t, mockClock)
	defer baselineAPI.Shutdown()
	_, combinedStopIDBaseline, baselineTripID, _ := setupDelayPropTestData(t, baselineAPI, 1)
	baselineAPI.GtfsManager.MockAddVehicle("v1", baselineTripID, "dp-route")
	_, baselineModel := callAPIHandler[ArrivalsAndDeparturesResponse](t, baselineAPI,
		arrivalsAndDeparturesURL(combinedStopIDBaseline))

	expectedTripIDBaseline := utils.FormCombinedID("dp-agency", baselineTripID)
	var baseline *models.ArrivalAndDeparture
	for i := range baselineModel.Data.Entry.ArrivalsAndDepartures {
		if baselineModel.Data.Entry.ArrivalsAndDepartures[i].TripID == expectedTripIDBaseline {
			baseline = &baselineModel.Data.Entry.ArrivalsAndDepartures[i]
			break
		}
	}
	require.NotNil(t, baseline, "baseline arrival missing for trip %s", expectedTripIDBaseline)

	// === Subject: identical fixture + bogus 2h trip-level delay (above blockNotActive's 1h cap). ===
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")
	bogusDelay := 2 * time.Hour // > Java's 60-minute blockNotActive guard
	api.GtfsManager.MockAddTripUpdate(tripID, &bogusDelay, nil)

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var subject *models.ArrivalAndDeparture
	for i := range model.Data.Entry.ArrivalsAndDepartures {
		if model.Data.Entry.ArrivalsAndDepartures[i].TripID == expectedTripID {
			subject = &model.Data.Entry.ArrivalsAndDepartures[i]
			break
		}
	}
	require.NotNil(t, subject, "subject arrival missing for trip %s", expectedTripID)
	require.NotNil(t, subject.TripStatus, "tripStatus must still be emitted even when RT is discarded")

	assert.False(t, subject.Predicted, "a deviation beyond one hour drops the record, so the arrival is not predicted")
	assert.False(t, subject.TripStatus.Predicted)
	assert.True(t, subject.PredictedArrivalTime.IsZero())
	assert.True(t, subject.PredictedDepartureTime.IsZero())

	// Java's blockNotActive: deviation surfaces as 0.
	assert.Equal(t, 0, subject.TripStatus.ScheduleDeviation,
		"|delay| > 1h must be discarded; tripStatus.scheduleDeviation should be 0, not %d", subject.TripStatus.ScheduleDeviation)

	// Snapshot was NOT shifted by 2h: distance and stops-away match the no-RT baseline.
	assert.InDelta(t, baseline.DistanceFromStop, subject.DistanceFromStop, 0.001,
		"distanceFromStop must come from an unshifted snapshot (baseline=%.2f, got=%.2f)",
		baseline.DistanceFromStop, subject.DistanceFromStop)
	assert.Equal(t, baseline.NumberOfStopsAway, subject.NumberOfStopsAway,
		"numberOfStopsAway must come from an unshifted snapshot (baseline=%d, got=%d)",
		baseline.NumberOfStopsAway, subject.NumberOfStopsAway)
}

// TestPluralArrivals_NoMatchingOrPriorStop verifies that a TripUpdate whose
// only StopTimeUpdate is for a later stop marks the arrival as predicted but
// leaves its predicted times unset. Java's getBestScheduleDeviation refuses to
// propagate a deviation upstream (TransitInterpolationLibrary.java:104-107),
// so it never calls setPredictedTimesFromScheduleDeviation for this stop.
func TestPluralArrivals_NoMatchingOrPriorStop(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addDownstreamSTU(t, api, tripID, 174*time.Second)

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.True(t, a.TripStatus.Predicted)
	assert.Equal(t, 174, a.TripStatus.ScheduleDeviation)
	assert.True(t, a.Predicted, "arrival.predicted should agree with tripStatus.predicted")
	assert.True(t, a.PredictedArrivalTime.IsZero(), "deviation must not propagate upstream")
	assert.True(t, a.PredictedDepartureTime.IsZero(), "deviation must not propagate upstream")
}

// A feed numbering stops from 1 builds Java no deviation samples, so an upstream
// stop gets the block's deviation rather than no predicted times.
func TestPluralArrivals_OneBasedDownstreamSTUAppliesBlockDeviation(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	downstreamStopID := addDownstreamStop(t, api, tripID)
	delay := 174 * time.Second
	gtfsStopSequence := uint32(5)
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopID: &downstreamStopID, StopSequence: &gtfsStopSequence, Arrival: &gtfs.StopTimeEvent{Delay: &delay}},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.True(t, a.Predicted)
	assert.Equal(t, a.ScheduledArrivalTime.Add(delay).UnixMilli(), a.PredictedArrivalTime.UnixMilli())
}

// Java stops using a vehicle record five minutes after its timestamp, so a
// trip update the feed keeps repeating unchanged no longer predicts anything.
func TestPluralArrivals_ExpiredTripUpdateIsNotPredicted(t *testing.T) {
	now := time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopCode, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	expiredAt := now.Add(-6 * time.Minute)
	delay := 174 * time.Second
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID:              gtfs.TripID{ID: tripID},
		Timestamp:       &expiredAt,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{StopID: &stopCode, Arrival: &gtfs.StopTimeEvent{Delay: &delay}}},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.False(t, a.Predicted)
	assert.True(t, a.PredictedArrivalTime.IsZero())
	require.NotNil(t, a.TripStatus)
	assert.False(t, a.TripStatus.Predicted)
	assert.Equal(t, 0, a.TripStatus.ScheduleDeviation)
}

func TestPluralArrivals_NoRealTimeDataUsesZeroPredictionTimes(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	type rawResponse struct {
		Data struct {
			Entry struct {
				ArrivalsAndDepartures []map[string]json.RawMessage `json:"arrivalsAndDepartures"`
			} `json:"entry"`
		} `json:"data"`
	}
	_, model := callAPIHandler[rawResponse](t, api,
		arrivalsAndDeparturesURL(combinedStopID))

	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	for _, entry := range model.Data.Entry.ArrivalsAndDepartures {
		var entryTripID string
		require.NoError(t, json.Unmarshal(entry["tripId"], &entryTripID))
		if entryTripID != expectedTripID {
			continue
		}
		assert.JSONEq(t, "false", string(entry["predicted"]))
		assert.JSONEq(t, "0", string(entry["predictedArrivalTime"]))
		assert.JSONEq(t, "0", string(entry["predictedDepartureTime"]))
		lastUpdateTime, present := entry["lastUpdateTime"]
		require.True(t, present, "lastUpdateTime must be present when no real-time data is available")
		assert.JSONEq(t, "0", string(lastUpdateTime))
		return
	}
	t.Fatalf("expected to find arrival for trip %s", expectedTripID)
}

func TestPluralArrivals_VehiclePositionAlonePredicts(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	vehicleTimestamp := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{
		Timestamp: &vehicleTimestamp,
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.True(t, a.Predicted, "a position-only record predicts at its scheduled time")
	assert.Equal(t, a.ScheduledArrivalTime.UnixMilli(), a.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, a.ScheduledDepartureTime.UnixMilli(), a.PredictedDepartureTime.UnixMilli())
}

func TestPluralArrivals_MixedFeedKeepsTripUpdateRecords(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, positionOnlyTripID, _ := setupDelayPropTestData(t, api, 1)
	updateTripID := addSecondBlockTrip(t, api)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", positionOnlyTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})
	api.GtfsManager.MockAddVehicleWithOptions("v2", updateTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})
	delay := 3 * time.Minute
	api.GtfsManager.MockAddTripUpdate(updateTripID, &delay, nil)

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	positionOnly := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", positionOnlyTripID))
	require.NotNil(t, positionOnly.TripStatus)
	assert.True(t, positionOnly.Predicted, "the position-only block still predicts")
	assert.Equal(t, positionOnly.ScheduledArrivalTime.UnixMilli(), positionOnly.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, positionOnly.ScheduledDepartureTime.UnixMilli(), positionOnly.PredictedDepartureTime.UnixMilli())

	withUpdate := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", updateTripID))
	require.NotNil(t, withUpdate.TripStatus)
	assert.True(t, withUpdate.Predicted)
	assert.Equal(t, withUpdate.ScheduledArrivalTime.Add(delay).UnixMilli(), withUpdate.PredictedArrivalTime.UnixMilli(),
		"a block with a TripUpdate keeps its own deviation")
}

// A block id reused by two buses on overlapping trips must not let one bus
// predict the other's arrival.
func TestArrivalAndDepartureForStop_PositionOnlyVehicleFromAnotherShiftIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	setupDelayPropTestData(t, api, 1)
	blockID := "dp-block-shift-" + t.Name()
	queriedTripID := addShiftBlockTrip(t, api, "queried", blockID, 8*time.Hour, 8*time.Hour+5*time.Minute)
	otherTripID := addShiftBlockTrip(t, api, "other", blockID, 7*time.Hour, 9*time.Hour)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", otherTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		utils.FormCombinedID("dp-agency", "dp-stop"),
		utils.FormCombinedID("dp-agency", queriedTripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	assert.False(t, entry.Predicted)
	assert.True(t, entry.PredictedArrivalTime.IsZero())
	assert.True(t, entry.PredictedDepartureTime.IsZero())
}

// A frequency trip projects its times from the template, so a position-only
// record must not publish the template time over the projection.
func TestPluralArrivals_FrequencyTripKeepsProjectedTimes(t *testing.T) {
	tests := []struct {
		name        string
		tripID      string
		wantArrival string
	}{
		{name: "headway window", tripID: freqTripID, wantArrival: "08:05"},
		{name: "exact-times window", tripID: freqExactTripID, wantArrival: "08:00"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithFrequencyData(t)
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			now := frequencyFixtureClock
			api.GtfsManager.MockAddVehicleWithOptions("v1", tt.tripID, freqRouteID, internalgtfs.MockVehicleOptions{Timestamp: &now})

			endpoint := arrivalsAndDeparturesURL(utils.FormCombinedID(freqAgencyID, freqStopAID), url.Values{
				"time":         {fmt.Sprintf("%d", frequencyFixtureClock.UnixMilli())},
				"minutesAfter": {"30"},
			})
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID(freqAgencyID, tt.tripID))
			assert.False(t, a.Predicted)
			assert.True(t, a.PredictedArrivalTime.IsZero())
			assert.Equal(t, tt.wantArrival, a.ScheduledArrivalTime.UTC().Format("15:04"))
		})
	}
}

// A trip that runs in two frequency windows lists a row for each, both at
// their projected scheduled time.
func TestPluralArrivals_FrequencyTripTwoWindowsKeepsBothRows(t *testing.T) {
	api := createTestApiWithTwoWindowFrequencyData(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	now := frequencyFixtureClock
	api.GtfsManager.MockAddVehicleWithOptions("v1", freqTwoWindowTripID, freqRouteID, internalgtfs.MockVehicleOptions{Timestamp: &now})

	endpoint := arrivalsAndDeparturesURL(utils.FormCombinedID(freqAgencyID, freqStopAID), url.Values{
		"time":                   {fmt.Sprintf("%d", frequencyFixtureClock.UnixMilli())},
		"minutesBefore":          {"130"},
		"minutesAfter":           {"190"},
		"frequencyMinutesBefore": {"130"},
		"frequencyMinutesAfter":  {"190"},
	})
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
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

// The vehicle may be running an earlier trip of the same shift; the gate is
// about the shift, not the trip.
func TestPluralArrivals_PositionOnlyVehicleOnABlockMatePredicts(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	earlierTripID := addEarlierBlockTrip(t, api)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", earlierTripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.True(t, a.Predicted)
	assert.Equal(t, a.ScheduledArrivalTime.UnixMilli(), a.PredictedArrivalTime.UnixMilli())
}

func TestPluralArrivals_StaleVehiclePositionDoesNotPredict(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	// Past the 15-minute stale threshold.
	stale := mockClock.Now().Add(-30 * time.Minute)
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &stale})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.False(t, a.Predicted)
	assert.True(t, a.PredictedArrivalTime.IsZero())
	assert.True(t, a.PredictedDepartureTime.IsZero())
}

// The canceled update is on the earlier trip of the block, so the vehicle itself
// stays scheduled.
func TestPluralArrivals_CanceledBlockUpdateIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addCanceledEarlierTripUpdate(t, api)
	now := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{Timestamp: &now})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	require.NotNil(t, a.TripStatus)
	assert.False(t, a.Predicted, "a canceled block update is not a position-only record")
	assert.True(t, a.PredictedArrivalTime.IsZero())
	assert.True(t, a.PredictedDepartureTime.IsZero())
}

// TestPluralArrivals_ScheduleDeviationFallback covers the fallback that runs
// when getPredictedTimes finds no per-stop prediction for the queried trip.
func TestPluralArrivals_ScheduleDeviationFallback(t *testing.T) {
	tests := []struct {
		name                string
		setup               func(t *testing.T, api *RestAPI, now time.Time, tripID string)
		wantPredicted       bool
		wantArrivalOffset   time.Duration
		wantDepartureOffset time.Duration
	}{
		{
			name: "deviation beyond blockNotActive window is not predicted",
			setup: func(t *testing.T, api *RestAPI, now time.Time, tripID string) {
				api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{
					Timestamp: &now,
				})
				addDownstreamSTU(t, api, tripID, 2*time.Hour)
			},
			wantPredicted: false,
		},
		{
			// The stop is scheduled 08:00 arrive / 08:05 depart and the block
			// runs 174s late. Java's calculateDepartureDeviation lets the bus
			// absorb the delay in the stop's 5-minute dwell, so only the
			// arrival is shifted.
			name: "block trip-level delay absorbs dwell before departure",
			setup: func(t *testing.T, api *RestAPI, now time.Time, tripID string) {
				earlierTripID := addEarlierBlockTrip(t, api)
				delay := 174 * time.Second
				api.GtfsManager.MockAddTripUpdate(earlierTripID, &delay, nil)
			},
			wantPredicted:       true,
			wantArrivalOffset:   174 * time.Second,
			wantDepartureOffset: 0,
		},
		{
			// The only StopTimeUpdate is on an earlier trip in the block, so
			// the queried stop is downstream of every deviation sample and
			// Java's getBestScheduleDeviation carries the last one forward.
			name: "earlier block trip's stop update propagates downstream",
			setup: func(t *testing.T, api *RestAPI, now time.Time, tripID string) {
				addEarlierBlockTripSTU(t, api, 174*time.Second)
			},
			wantPredicted:       true,
			wantArrivalOffset:   174 * time.Second,
			wantDepartureOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
			api := createTestApiWithClock(t, mockClock)
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
			tt.setup(t, api, mockClock.Now(), tripID)

			_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

			a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
			assert.Equal(t, tt.wantPredicted, a.Predicted)
			if !tt.wantPredicted {
				assert.True(t, a.PredictedArrivalTime.IsZero())
				assert.True(t, a.PredictedDepartureTime.IsZero())
				return
			}
			assert.Equal(t, a.ScheduledArrivalTime.Add(tt.wantArrivalOffset).UnixMilli(), a.PredictedArrivalTime.UnixMilli())
			assert.Equal(t, a.ScheduledDepartureTime.Add(tt.wantDepartureOffset).UnixMilli(), a.PredictedDepartureTime.UnixMilli())
		})
	}
}

// TestPluralArrivals_LayoverAbsorbsEarlierTripDelay verifies that a delay on
// an earlier block trip is absorbed by the layover before the queried trip,
// matching Java's calculateArrivalDeviation measuring slack across the
// block rather than within the queried trip.
func TestPluralArrivals_LayoverAbsorbsEarlierTripDelay(t *testing.T) {
	// The earlier trip's 07:00 stop is still ahead of the late bus, and the
	// queried stop is an hour later.
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 7, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addEarlierBlockTripSTU(t, api, 174*time.Second)

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(combinedStopID, url.Values{"minutesAfter": {"90"}}))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.True(t, a.Predicted)
	assert.Equal(t, a.ScheduledArrivalTime.UnixMilli(), a.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, a.ScheduledDepartureTime.UnixMilli(), a.PredictedDepartureTime.UnixMilli())
}

// TestPluralArrivals_UpstreamDwellAbsorbedOnArrival verifies that dwell at an
// earlier stop on the block comes off the arrival as well as the departure.
func TestPluralArrivals_UpstreamDwellAbsorbedOnArrival(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 7, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 2)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	earlyStopID := "dp-early-" + t.Name()
	_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: earlyStopID, Name: nulls.String("Early Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: earlyStopID, StopSequence: 1,
		ArrivalTime:   int64(7 * time.Hour),
		DepartureTime: int64(7*time.Hour + 10*time.Minute),
	})
	require.NoError(t, err)

	delay := 12 * time.Minute
	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	_, _, ok := api.deviationsAfterAccumulatedSlack(ctx, tripID, 99, delay, mockClock.Now(), serviceMidnight)
	assert.False(t, ok, "a stop sequence missing from the snapshot leaves slack to this stop's dwell")
	_, _, ok = api.deviationsAfterAccumulatedSlack(ctx, "missing-trip", 1, delay, mockClock.Now(), serviceMidnight)
	assert.False(t, ok, "a trip with no block snapshot leaves slack to this stop's dwell")
	_, _, ok = api.deviationsAfterAccumulatedSlack(ctx, tripID, 2, delay, mockClock.Now(), time.Time{})
	assert.False(t, ok)
	_, _, ok = api.deviationsAfterAccumulatedSlack(ctx, tripID, 2, delay, time.Time{}, serviceMidnight)
	assert.False(t, ok)
	_, _, ok = api.deviationsAfterAccumulatedSlack(ctx, tripID, 2, -time.Minute, mockClock.Now(), serviceMidnight)
	assert.False(t, ok)

	tooLate := 2 * time.Hour
	api.GtfsManager.MockAddTripUpdate(tripID, &tooLate, nil)
	_, _, ok = api.deviationsAfterAccumulatedSlack(ctx, tripID, 2, delay, mockClock.Now(), serviceMidnight)
	assert.False(t, ok, "a trip delay past one hour discards the block record, so this stop's dwell is used")
	api.GtfsManager.MockResetRealTimeData()

	api.GtfsManager.MockAddTripUpdate(tripID, &delay, nil)

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(combinedStopID, url.Values{"minutesAfter": {"90"}}))

	a := findArrivalForTrip(t, model.Data.Entry.ArrivalsAndDepartures, utils.FormCombinedID("dp-agency", tripID))
	assert.True(t, a.Predicted)
	assert.Equal(t, scheduledArrivalMs+int64((2*time.Minute).Milliseconds()), a.PredictedArrivalTime.UnixMilli(),
		"ten minutes of earlier dwell leaves two minutes of the twelve-minute delay on the arrival")
	assert.Equal(t, scheduledArrivalMs+int64((5*time.Minute).Milliseconds()), a.PredictedDepartureTime.UnixMilli(),
		"earlier dwell plus this stop's dwell covers the whole delay")
}

// TestBlockDeviationChoosesTheNextStop covers a block whose per-stop delay
// and block-level delay differ. Stop-time updates are +2 minutes at seq 2
// and +12 minutes at seq 3, and the clock is 07:06, so the block deviation
// is +2 and the next stop is seq 2. Seq 4's 10-minute dwell then leaves the
// seq 5 arrival two minutes late. Using the +12 minute stop delay for the
// next stop instead predicts the arrival on time.
func TestBlockDeviationChoosesTheNextStop(t *testing.T) {
	when := time.Date(2010, 1, 1, 7, 6, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, _, _ = setupDelayPropTestData(t, api, 1)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	tripID := "bn-trip-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String("bn-block-" + t.Name()),
	})
	require.NoError(t, err)

	type visit struct {
		seq int64
		arr time.Duration
		dep time.Duration
	}
	visits := []visit{
		{1, 6*time.Hour + 55*time.Minute, 7 * time.Hour},
		{2, 7*time.Hour + 5*time.Minute, 7*time.Hour + 5*time.Minute},
		{3, 7*time.Hour + 30*time.Minute, 7*time.Hour + 30*time.Minute},
		{4, 7*time.Hour + 40*time.Minute, 7*time.Hour + 50*time.Minute},
		{5, 8 * time.Hour, 8*time.Hour + 5*time.Minute},
	}
	var targetStop string
	for _, v := range visits {
		stopID := fmt.Sprintf("bn-%d-%s", v.seq, t.Name())
		if v.seq == 5 {
			targetStop = stopID
		}
		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: stopID, Name: nulls.String(stopID), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: stopID, StopSequence: v.seq,
			ArrivalTime: int64(v.arr), DepartureTime: int64(v.dep),
		})
		require.NoError(t, err)
	}

	two := 2 * time.Minute
	twelve := 12 * time.Minute
	seq2 := uint32(2)
	seq3 := uint32(3)
	stop2 := fmt.Sprintf("bn-2-%s", t.Name())
	stop3 := fmt.Sprintf("bn-3-%s", t.Name())
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopID: &stop2, StopSequence: &seq2, Arrival: &gtfs.StopTimeEvent{Delay: &two}},
		{StopID: &stop3, StopSequence: &seq3, Arrival: &gtfs.StopTimeEvent{Delay: &twelve}},
	})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	combinedStopID := utils.FormCombinedID("dp-agency", targetStop)
	combinedTripID := utils.FormCombinedID("dp-agency", tripID)
	singularURL := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=4&time=%d",
		combinedStopID, combinedTripID, serviceMidnight.UnixMilli(), when.UnixMilli(),
	)
	resp, singular := callAPIHandler[ArrivalAndDepartureResponse](t, api, singularURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	wantArrival := serviceMidnight.Add(8*time.Hour + 2*time.Minute).UnixMilli()
	wantDeparture := serviceMidnight.Add(8*time.Hour + 5*time.Minute).UnixMilli()
	assert.Equal(t, wantArrival, singular.Data.Entry.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, wantDeparture, singular.Data.Entry.PredictedDepartureTime.UnixMilli())

	// minutesAfter=56 ends at 08:02, so the slack-adjusted arrival is inside
	// the window and the raw +12 minute arrival (08:12) is not.
	pluralURL := arrivalsAndDeparturesURL(combinedStopID, url.Values{
		"time": {fmt.Sprintf("%d", when.UnixMilli())}, "minutesAfter": {"56"}, "minutesBefore": {"0"},
	})
	resp, plural := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, pluralURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	arrival := findArrivalForTrip(t, plural.Data.Entry.ArrivalsAndDepartures, combinedTripID)
	assert.Equal(t, wantArrival, arrival.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, wantDeparture, arrival.PredictedDepartureTime.UnixMilli())
}

// TestSlackAdjustedArrivalEntersTheWindow is the plural case where the
// scheduled times are outside the requested window and only the
// slack-adjusted arrival falls inside it. The raw delay stays outside, so
// dropping serviceDate from the window check's prediction clock removes the row.
func TestSlackAdjustedArrivalEntersTheWindow(t *testing.T) {
	when := time.Date(2010, 1, 1, 8, 1, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, _, _ = setupDelayPropTestData(t, api, 1)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	tripID := "win-trip-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String("win-block-" + t.Name()),
	})
	require.NoError(t, err)

	type visit struct {
		seq int64
		arr time.Duration
		dep time.Duration
	}
	visits := []visit{
		{1, 7 * time.Hour, 7 * time.Hour},
		{2, 7*time.Hour + 40*time.Minute, 7*time.Hour + 50*time.Minute},
		{3, 7*time.Hour + 50*time.Minute, 7*time.Hour + 52*time.Minute},
	}
	var targetStop string
	for _, v := range visits {
		stopID := fmt.Sprintf("win-%d-%s", v.seq, t.Name())
		if v.seq == 3 {
			targetStop = stopID
		}
		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: stopID, Name: nulls.String(stopID), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: stopID, StopSequence: v.seq,
			ArrivalTime: int64(v.arr), DepartureTime: int64(v.dep),
		})
		require.NoError(t, err)
	}
	delay := 31 * time.Minute
	api.GtfsManager.MockAddTripUpdate(tripID, &delay, nil)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	schedArr := serviceMidnight.Add(7*time.Hour + 50*time.Minute)
	schedDep := serviceMidnight.Add(7*time.Hour + 52*time.Minute)
	slackArr, _, slackOK, _ := api.getPredictedTimes(ctx, tripID, targetStop, 3, scheduledTimes{arrival: schedArr, departure: schedDep}, predictionClock{queryTime: when, serviceDate: serviceMidnight})
	rawArr, _, rawOK, _ := api.getPredictedTimes(ctx, tripID, targetStop, 3, scheduledTimes{arrival: schedArr, departure: schedDep}, predictionClock{queryTime: when, serviceDate: serviceMidnight, dwellOnly: true})
	require.True(t, slackOK)
	require.True(t, rawOK)
	windowEnd := when.Add(12 * time.Minute)
	require.True(t, !slackArr.Before(when) && !slackArr.After(windowEnd), "slack arrival %s", slackArr)
	require.True(t, rawArr.After(windowEnd), "raw arrival %s", rawArr)

	combinedStopID := utils.FormCombinedID("dp-agency", targetStop)
	combinedTripID := utils.FormCombinedID("dp-agency", tripID)
	pluralURL := arrivalsAndDeparturesURL(combinedStopID, url.Values{
		"time":          {fmt.Sprintf("%d", when.UnixMilli())},
		"minutesBefore": {"0"},
		"minutesAfter":  {"12"},
	})
	resp, plural := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, pluralURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	arrival := findArrivalForTrip(t, plural.Data.Entry.ArrivalsAndDepartures, combinedTripID)
	assert.Equal(t, slackArr.UnixMilli(), arrival.PredictedArrivalTime.UnixMilli())
}

// TestStopTimeInArrivalWindow_DropsALateRowWithoutASnapshot covers a candidate
// whose scheduled time and dwell-only prediction are both after the window.
// Slack cannot pull that arrival back in, so the check must not build a block
// snapshot.
func TestStopTimeInArrivalWindow_DropsALateRowWithoutASnapshot(t *testing.T) {
	when := time.Date(2010, 1, 1, 8, 1, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, _, _ = setupDelayPropTestData(t, api, 1)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	tripID := "late-trip-" + t.Name()
	stopID := "late-stop-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String("late-block-" + t.Name()),
	})
	require.NoError(t, err)
	_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String(stopID), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)
	arrivalOffset := int64(8*time.Hour + 20*time.Minute)
	departureOffset := int64(8*time.Hour + 22*time.Minute)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime: arrivalOffset, DepartureTime: departureOffset,
	})
	require.NoError(t, err)
	delay := 20 * time.Minute
	api.GtfsManager.MockAddTripUpdate(tripID, &delay, nil)

	serviceDate := servicedate.New(2010, time.January, 1)
	ast := activeStopTime{
		GetStopTimesForStopInWindowRow: gtfsdb.GetStopTimesForStopInWindowRow{
			TripID: tripID, StopID: stopID, StopSequence: 1,
			ArrivalTime: arrivalOffset, DepartureTime: departureOffset,
		},
		ServiceDate: serviceDate,
		Location:    time.UTC,
	}
	counter := swapInQueryCounter(t, api)
	kept := api.stopTimeInArrivalWindow(ctx, ast, time.UTC, when, 0, 12*time.Minute)
	droppedQueries := counter.count.Load()
	assert.False(t, kept)

	scheduledArrival := serviceDate.Midnight(time.UTC).Add(time.Duration(arrivalOffset))
	scheduledDeparture := serviceDate.Midnight(time.UTC).Add(time.Duration(departureOffset))
	before := counter.count.Load()
	_, _, predicted, _ := api.getPredictedTimes(ctx, tripID, stopID, 1, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{
		queryTime: when, serviceDate: serviceDate.Midnight(time.UTC),
	})
	require.True(t, predicted)
	assert.Less(t, droppedQueries, counter.count.Load()-before)
}

// A predicted Time is measured on the dwell-only pass. A zero service date
// would turn an early time into a huge delay and drop the row.
func TestStopTimeInArrivalWindow_KeepsAnEarlyPredictedTime(t *testing.T) {
	when := time.Date(2010, 1, 1, 8, 10, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, _, _ = setupDelayPropTestData(t, api, 1)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	tripID := "early-trip-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String("early-block-" + t.Name()),
	})
	require.NoError(t, err)

	addStop := func(id string, seq int64, arrival, departure time.Duration) {
		t.Helper()
		_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: id, Name: nulls.String(id), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: id, StopSequence: seq,
			ArrivalTime: int64(arrival), DepartureTime: int64(departure),
		})
		require.NoError(t, err)
	}
	far := "early-far-" + t.Name()
	near := "early-near-" + t.Name()
	target := "early-stop-" + t.Name()
	addStop(far, 1, 6*time.Hour, 6*time.Hour+time.Minute)
	addStop(near, 2, 6*time.Hour, 6*time.Hour+time.Minute)
	addStop(target, 3, 8*time.Hour+20*time.Minute, 8*time.Hour+22*time.Minute)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	early := serviceMidnight.Add(6*time.Hour + time.Minute - 5*time.Minute)
	farSeq, nearSeq := uint32(1), uint32(2)
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopID: &far, StopSequence: &farSeq, Departure: &gtfs.StopTimeEvent{Time: &early}},
		{StopID: &near, StopSequence: &nearSeq, Departure: &gtfs.StopTimeEvent{Time: &early}},
	})

	scheduledArrival := serviceMidnight.Add(8*time.Hour + 20*time.Minute)
	scheduledDeparture := serviceMidnight.Add(8*time.Hour + 22*time.Minute)
	dwellArrival, _, dwellOK, _ := api.getPredictedTimes(ctx, tripID, target, 3, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{
		queryTime: when, serviceDate: serviceMidnight, dwellOnly: true,
	})
	require.True(t, dwellOK)
	assert.Equal(t, scheduledArrival.Add(-5*time.Minute), dwellArrival)

	saturated, _, saturatedOK, _ := api.getPredictedTimes(ctx, tripID, target, 3, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{
		queryTime: when, dwellOnly: true,
	})
	require.True(t, saturatedOK)
	assert.False(t, saturated.Equal(dwellArrival))

	ast := activeStopTime{
		GetStopTimesForStopInWindowRow: gtfsdb.GetStopTimesForStopInWindowRow{
			TripID: tripID, StopID: target, StopSequence: 3,
			ArrivalTime: int64(8*time.Hour + 20*time.Minute), DepartureTime: int64(8*time.Hour + 22*time.Minute),
		},
		ServiceDate: servicedate.New(2010, time.January, 1),
		Location:    time.UTC,
	}
	assert.True(t, api.stopTimeInArrivalWindow(ctx, ast, time.UTC, when, 0, 6*time.Minute))
}

// addEarlierBlockTrip adds a trip that runs earlier in the same block as the
// trip created by setupDelayPropTestData, and returns its ID.
func addEarlierBlockTrip(t *testing.T, api *RestAPI) string {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	earlierTripID := "dp-trip-earlier-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: earlierTripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String(delayPropBlockID(t)),
	})
	require.NoError(t, err)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: earlierTripID, StopID: "dp-stop", StopSequence: 1,
		ArrivalTime:   int64(7 * time.Hour),
		DepartureTime: int64(7 * time.Hour),
	})
	require.NoError(t, err)
	return earlierTripID
}

// addEarlierBlockTripSTU adds an earlier trip in the same block via
// addEarlierBlockTrip and injects a TripUpdate whose only StopTimeUpdate
// targets that trip's stop with the given delay.
func addEarlierBlockTripSTU(t *testing.T, api *RestAPI, delay time.Duration) {
	t.Helper()
	earlierTripID := addEarlierBlockTrip(t, api)
	stopID := "dp-stop"
	seq := uint32(1)
	api.GtfsManager.MockAddTripUpdate(earlierTripID, nil, []gtfs.StopTimeUpdate{
		{
			StopID: &stopID, StopSequence: &seq,
			Arrival: &gtfs.StopTimeEvent{Delay: &delay},
		},
	})
}

// addSecondBlockTrip adds a trip in its own block, at the same stop and times.
func addSecondBlockTrip(t *testing.T, api *RestAPI) string {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	tripID := "dp-trip-second-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID: nulls.String("dp-block-second-" + t.Name()),
	})
	require.NoError(t, err)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: "dp-stop", StopSequence: 1,
		ArrivalTime:   int64(8 * time.Hour),
		DepartureTime: int64(8*time.Hour + 5*time.Minute),
	})
	require.NoError(t, err)
	return tripID
}

// addShiftBlockTrip adds a trip with time bounds in the given block, which
// keepShiftContainingTrip needs to detect overlapping shifts.
func addShiftBlockTrip(t *testing.T, api *RestAPI, name, blockID string, first, last time.Duration) string {
	t.Helper()
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	tripID := "dp-trip-" + name + "-" + t.Name()
	_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
		BlockID:          nulls.String(blockID),
		MinArrivalTime:   nulls.Int64(int64(first)),
		MaxDepartureTime: nulls.Int64(int64(last)),
	})
	require.NoError(t, err)
	_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: "dp-stop", StopSequence: 1,
		ArrivalTime: int64(first), DepartureTime: int64(last),
	})
	require.NoError(t, err)
	return tripID
}

// addCanceledEarlierTripUpdate adds an earlier trip to the block and a CANCELED update.
func addCanceledEarlierTripUpdate(t *testing.T, api *RestAPI) string {
	t.Helper()
	earlierTripID := addEarlierBlockTrip(t, api)
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID: gtfs.TripID{
			ID:                   earlierTripID,
			RouteID:              "dp-route",
			ScheduleRelationship: gtfsrt.TripDescriptor_CANCELED,
		},
	})
	return earlierTripID
}

// A delay past one hour is discarded, so a predicted time inside the window
// must not keep a row whose scheduled time is outside it. The window follows
// the row's record, so a long block delay drops a shorter stop update, and a
// stop update past one hour stays when the record itself is inside the hour.
// A shorter delay, and a DUPLICATED trip, still use the predicted time.
func TestPluralArrivals_DiscardedLongDelayLeavesTheWindow(t *testing.T) {
	when := time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC)
	tests := []struct {
		name       string
		arrival    time.Duration
		delay      time.Duration
		stopDelay  time.Duration
		useStop    bool
		duplicated bool
		wantRow    bool
	}{
		{name: "sixty one minutes is outside once the prediction is dropped", arrival: 7*time.Hour + 28*time.Minute, delay: 61 * time.Minute, wantRow: false},
		{name: "thirty minutes stays on the predicted time", arrival: 7*time.Hour + 40*time.Minute, delay: 30 * time.Minute, wantRow: true},
		{name: "a duplicated trip keeps the long delay", arrival: 7*time.Hour + 28*time.Minute, delay: 61 * time.Minute, duplicated: true, wantRow: true},
		{name: "a late record drops a stop fifty minutes late", arrival: 7*time.Hour + 28*time.Minute, delay: 65 * time.Minute, stopDelay: 50 * time.Minute, useStop: true, wantRow: false},
		{name: "a stop past one hour stays when the record does", arrival: 7*time.Hour + 28*time.Minute, delay: 50 * time.Minute, stopDelay: 61 * time.Minute, useStop: true, wantRow: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApiWithClock(t, clock.NewMockClock(when))
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			_, combinedStopID, _, _ := setupDelayPropTestData(t, api, 1)
			ctx := context.Background()
			q := api.GtfsManager.GtfsDB.Queries
			tripID := "window-trip-" + t.Name()
			_, err := q.CreateTrip(ctx, gtfsdb.CreateTripParams{
				ID: tripID, RouteID: "dp-route", ServiceID: "dp-svc",
				BlockID: nulls.String("window-block-" + t.Name()),
			})
			require.NoError(t, err)
			_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
				TripID: tripID, StopID: "dp-stop", StopSequence: 2,
				ArrivalTime: int64(tc.arrival), DepartureTime: int64(tc.arrival),
			})
			require.NoError(t, err)

			delay := tc.delay
			var updates []gtfs.StopTimeUpdate
			if tc.useStop {
				stopID := "dp-stop"
				seq := uint32(2)
				stopDelay := tc.stopDelay
				updates = []gtfs.StopTimeUpdate{{
					StopID: &stopID, StopSequence: &seq,
					Arrival: &gtfs.StopTimeEvent{Delay: &stopDelay},
				}}
			}
			if tc.duplicated {
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID:        gtfs.TripID{ID: tripID, ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED},
					Delay:     &delay,
					Timestamp: &when,
				})
			} else {
				api.GtfsManager.MockAddTripUpdate(tripID, &delay, updates)
			}

			endpoint := arrivalsAndDeparturesURL(combinedStopID, url.Values{
				"time":          {fmt.Sprintf("%d", when.UnixMilli())},
				"minutesBefore": {"5"},
				"minutesAfter":  {"30"},
			})
			_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
			combinedTripID := utils.FormCombinedID("dp-agency", tripID)
			var found bool
			for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
				if arrival.TripID == combinedTripID {
					found = true
					break
				}
			}
			assert.Equal(t, tc.wantRow, found)
		})
	}
}

// findArrivalForTrip returns the arrival for tripID, failing the test when
// the response has none.
func findArrivalForTrip(t *testing.T, arrivals []models.ArrivalAndDeparture, tripID string) models.ArrivalAndDeparture {
	t.Helper()
	for _, a := range arrivals {
		if a.TripID == tripID {
			return a
		}
	}
	t.Fatalf("expected to find arrival for trip %s", tripID)
	return models.ArrivalAndDeparture{}
}

// TestPluralArrivals_AbsoluteTimeStopEvent verifies that when a StopTimeUpdate provides
// absolute Time values for an exact stop match, the predicted times are set directly.
func TestPluralArrivals_AbsoluteTimeStopEvent(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopCode, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 2)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")
	seq := uint32(2)
	absoluteArrival := time.Date(2010, 1, 1, 8, 1, 30, 0, time.UTC)  // 30s early
	absoluteDeparture := time.Date(2010, 1, 1, 8, 6, 0, 0, time.UTC) // 1 min after scheduled departure
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{
			StopID: &stopCode, StopSequence: &seq,
			Arrival:   &gtfs.StopTimeEvent{Time: &absoluteArrival},
			Departure: &gtfs.StopTimeEvent{Time: &absoluteDeparture},
		},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")
	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		assert.True(t, a.Predicted, "absolute-time stop match should be predicted")
		assert.Equal(t, absoluteArrival.UnixMilli(), a.PredictedArrivalTime.UnixMilli(),
			"predictedArrivalTime should equal the absolute arrival timestamp")
		assert.Equal(t, absoluteDeparture.UnixMilli(), a.PredictedDepartureTime.UnixMilli(),
			"predictedDepartureTime should equal the absolute departure timestamp")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// TestPluralArrivals_TimeOnlyPriorWithoutScheduleKeepsEarlierDelay verifies that
// a closer update with only a predicted Time does not clear an earlier delay
// when that stop has no static visit to measure the Time against.
func TestPluralArrivals_TimeOnlyPriorWithoutScheduleKeepsEarlierDelay(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// Stop being queried is sequence 3.
	_, combinedStopID, tripID, scheduledArrivalMs := setupDelayPropTestData(t, api, 3)
	api.GtfsManager.MockAddVehicle("v1", tripID, "dp-route")

	// Sequence 1: has a 90s delay.
	// Sequence 2 (closer): has only an absolute Time, and no static visit.
	// The closer update cannot be measured, so the 90s delay stays.
	seq1 := uint32(1)
	seq1Time := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	delay90s := 90 * time.Second
	seq2 := uint32(2)
	absoluteTime := time.Date(2010, 1, 1, 7, 59, 0, 0, time.UTC)
	dummySeq := uint32(4)
	dummyTime := time.Date(2010, 1, 1, 8, 3, 0, 0, time.UTC)
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopSequence: &seq1, Arrival: &gtfs.StopTimeEvent{Time: &seq1Time, Delay: &delay90s}},
		{StopSequence: &seq2, Arrival: &gtfs.StopTimeEvent{Time: &absoluteTime}},
		{StopSequence: &dummySeq, Departure: &gtfs.StopTimeEvent{Time: &dummyTime}},
	})

	_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(combinedStopID))

	require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures, "expected at least one arrival")

	expectedTripID := utils.FormCombinedID("dp-agency", tripID)
	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		if a.TripID != expectedTripID {
			continue
		}
		found = true
		assert.True(t, a.Predicted, "should be predicted via prior stop propagation")
		assert.Equal(t, scheduledArrivalMs+int64((90*time.Second).Milliseconds()), a.PredictedArrivalTime.UnixMilli(),
			"a time-only update with no static visit keeps the earlier 90s delay")
		break
	}
	assert.True(t, found, "expected to find arrival for trip %s", expectedTripID)
}

// findRABAStopWithNeighbour returns a RABA stop that has at least one other
// stop within getNearbyStopIDs's 100m radius. Skips the test if none exist
// in the test fixture (RABA stops can be sparser than that).
func findRABAStopWithNeighbour(t *testing.T, api *RestAPI, ctx context.Context) gtfsdb.Stop {
	t.Helper()
	// Pull a generous pool of RABA-area stops, then pick one whose 100m
	// neighbourhood actually contains another stop.
	candidates, err := api.GtfsManager.GetStopsInBounds(ctx,
		&internalgtfs.LocationParams{Lat: 40.589123, Lon: -122.390830, Radius: 5000}, 200)
	require.NoError(t, err)
	require.NotEmpty(t, candidates, "precondition: RABA should have stops near Redding")
	for _, c := range candidates {
		nearby, _, _, err := getNearbyStopIDs(api, ctx, c.Lat, c.Lon, c.ID, "fallback")
		require.NoError(t, err)
		if len(nearby) > 0 {
			return c
		}
	}
	t.Skip("no RABA stop has another stop within 100m — test fixture too sparse")
	return gtfsdb.Stop{}
}

func TestGetNearbyStopIDs_UsesResolvedAgency(t *testing.T) {
	// Use MockClock within RABA service window (calendar ends 2025-12-31).
	mockClock := clock.NewMockClock(time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	ctx := context.Background()

	currentStop := findRABAStopWithNeighbour(t, api, ctx)
	result, bareIDs, stopAgencies, err := getNearbyStopIDs(api, ctx, currentStop.Lat, currentStop.Lon, currentStop.ID, "WrongFallbackAgency")
	require.NoError(t, err)

	require.NotEmpty(t, result, "expected ≥1 nearby stop within 100m")
	require.Equal(t, len(result), len(bareIDs))
	for i, combinedID := range result {
		agencyID, codeID, err := utils.ExtractAgencyIDAndCodeID(combinedID)
		require.NoError(t, err, "combined ID should be parseable: %s", combinedID)
		assert.NotEqual(t, "WrongFallbackAgency", agencyID)
		assert.Equal(t, agencyID, stopAgencies[codeID])
		assert.Equal(t, codeID, bareIDs[i])
	}
}

func TestGetNearbyStopIDs_ExcludesCurrentStop(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	ctx := context.Background()

	currentStop := findRABAStopWithNeighbour(t, api, ctx)
	result, bareIDs, _, err := getNearbyStopIDs(api, ctx, currentStop.Lat, currentStop.Lon, currentStop.ID, "25")
	require.NoError(t, err)

	for _, codeID := range bareIDs {
		assert.NotEqual(t, currentStop.ID, codeID, "current stop should be excluded from nearby results")
	}
	for _, combinedID := range result {
		_, codeID, _ := utils.ExtractAgencyIDAndCodeID(combinedID)
		assert.NotEqual(t, currentStop.ID, codeID, "current stop should be excluded from nearby results")
	}
}

// A failed spatial query must surface as an error, not as an isolated stop.
func TestGetNearbyStopIDs_ReturnsQueryError(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	stop := testdata.Stop4062
	result, bareIDs, agencies, err := getNearbyStopIDs(api, ctx, stop.Lat, stop.Lon, "4062", "25")

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
	assert.Nil(t, bareIDs)
	assert.Nil(t, agencies)
}

func TestAddNearbyStopRefs_UnderscoreAgency(t *testing.T) {
	acc := newArrivalsAccumulator()
	// Stop IDs might contain underscores, or belong to agencies with underscores.
	// Since bare stop IDs are passed directly without parsing, they are accurately preserved.
	addNearbyStopRefs(acc, []string{"stop_1", "stop2"})
	assert.True(t, acc.stopIDs["stop_1"])
	assert.True(t, acc.stopIDs["stop2"])
}

// TestGetNearbyStopIDs_UnderscoreAgencyKeepsBareIDs covers the seam the unit
// test above cannot: getNearbyStopIDs has to hand the real bare stop IDs to
// addNearbyStopRefs. Rebuilding them by splitting the combined IDs turns
// AGENCY_ONE_s2 into ONE_s2, which resolves to no stop row, so the nearby stop
// silently drops out of references.
//
// It stops short of a request because the endpoint cannot address an
// underscore-agency stop at all: extractAndValidateAgencyCodeID splits the
// path ID at the first underscore, so AGENCY_ONE_s1 is read as agency AGENCY
// and code ONE_s1 and returns 404 before this code runs. That entry-point
// limitation is the subject of #1854, #2042 and #2032.
func TestGetNearbyStopIDs_UnderscoreAgencyKeepsBareIDs(t *testing.T) {
	const agencyID = "AGENCY_ONE"
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			agencyID + ",Agency One,http://agency1.com,America/Los_Angeles\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"ROUTE_100," + agencyID + ",100,Route 100,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20240101,20991231\n",
		// s2 sits about 33 m from s1, inside the 100 m nearby radius.
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s1,Stop 1,37.7749,-122.4194\n" +
			"s2,Stop 2,37.7752,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"ROUTE_100,svc1,t1,Headsign,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,s1,1\n" +
			"t1,08:10:00,08:10:00,s2,2\n",
	}

	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	mockClock := clock.NewMockClock(time.Date(2024, 6, 12, 8, 0, 0, 0, loc))
	api := createTestApiWithGTFSFixture(t, mockClock, "underscore-agency-nearby-stops.zip", files)
	ctx := context.Background()

	combined, bareIDs, agencies, err := getNearbyStopIDs(api, ctx, 37.7749, -122.4194, "s1", agencyID)
	require.NoError(t, err)
	require.Equal(t, []string{utils.FormCombinedID(agencyID, "s2")}, combined)
	require.Equal(t, []string{"s2"}, bareIDs, "the bare IDs must be the real stop IDs, not re-split combined IDs")
	assert.Equal(t, agencyID, agencies["s2"])

	acc := newArrivalsAccumulator()
	addNearbyStopRefs(acc, bareIDs)
	require.True(t, acc.stopIDs["s2"], "the bare stop ID must reach the accumulator intact")

	stops, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{"s2"})
	require.NoError(t, err)
	require.Len(t, stops, 1, "the accumulated ID must resolve to a stop row")

	// What splitting the combined ID produced, and why the reference vanished.
	_, resplit, err := utils.ExtractAgencyIDAndCodeID(combined[0])
	require.NoError(t, err)
	require.Equal(t, "ONE_s2", resplit)
	missing, err := api.GtfsManager.GtfsDB.Queries.GetStopsByIDs(ctx, []string{resplit})
	require.NoError(t, err)
	assert.Empty(t, missing, "re-splitting the combined ID yields an ID that resolves to no stop")
}

func TestArrivalsAndDeparturesForStop_VehicleWithNilID(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	// Use a date distinct from other tests that share the active-service-IDs cache
	// (e.g. TestPluralArrivals_TripUpdateWithoutVehicle uses 2010-01-01).
	// A unique date guarantees a cache miss so "nilid_service" is visible on first query.
	mockClock := clock.NewMockClock(time.Date(2009, 6, 15, 8, 2, 0, 0, loc))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID = "NilIDAgency"
		stopID   = "NilIDStop"
		routeID  = "NilIDRoute"
		tripID   = "NilIDTrip"
	)
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Nil ID Test Agency", Url: "http://nilid-agency.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("Nil ID Test Stop"),
		Lat: 40.5865, Lon: -122.3917,
	})
	require.NoError(t, err)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{ID: routeID, AgencyID: agencyID, Type: 3})
	require.NoError(t, err)
	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: "nilid_service", Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20000101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{ID: tripID, RouteID: routeID, ServiceID: "nilid_service"})
	require.NoError(t, err)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime:   int64(8*time.Hour + 5*time.Minute),
		DepartureTime: int64(8*time.Hour + 10*time.Minute),
	})
	require.NoError(t, err)

	api.GtfsManager.MockAddVehicleWithOptions("", tripID, routeID, internalgtfs.MockVehicleOptions{NoID: true})

	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(combinedStopID, url.Values{"minutesBefore": {"60"}, "minutesAfter": {"60"}}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)

	var found bool
	for _, a := range model.Data.Entry.ArrivalsAndDepartures {
		_, arrTripID, _ := utils.ExtractAgencyIDAndCodeID(a.TripID)
		if arrTripID != tripID {
			continue
		}
		assert.Empty(t, a.VehicleID, "vehicleId should be empty for vehicle with nil ID")
		found = true
		break
	}
	assert.True(t, found, "should find arrival for test trip %s", tripID)
}

func TestArrivalsAndDeparturesForStopHandler_MultiAgencyTimezone_Regression(t *testing.T) {
	locLA, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	queryTimeUTC := time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(queryTimeUTC)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyUTC  = "TzA"
		agencyLA   = "TzB"
		sharedStop = "SharedTzStop"
		routeUTC   = "RouteUTC"
		routeLA    = "RouteLA"
		tripUTC    = "TripUTC"
		tripLA     = "TripLA"
		calID      = "service_tz"
	)

	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyUTC, Name: "UTC Agency", Url: "http://utc-agency.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyLA, Name: "LA Agency", Url: "http://la-agency.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: sharedStop, Name: nulls.String("Shared Timezone Stop"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: calID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	// Route & Trip for UTC Agency: arrives at 15:10 UTC (offset: 15h10m)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeUTC, AgencyID: agencyUTC,
		ShortName: nulls.String("UTC-Line"),
		LongName:  nulls.String("UTC Express"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripUTC, RouteID: routeUTC, ServiceID: calID,
		TripHeadsign: nulls.String("Northbound"),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripUTC, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(15*time.Hour + 10*time.Minute),
		DepartureTime: int64(15*time.Hour + 12*time.Minute),
	})
	require.NoError(t, err)

	// Route & Trip for LA Agency: arrives at 15:10 UTC, which is 07:10 PST (offset: 7h10m from LA midnight)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeLA, AgencyID: agencyLA,
		ShortName: nulls.String("LA-Line"),
		LongName:  nulls.String("LA Express"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripLA, RouteID: routeLA, ServiceID: calID,
		TripHeadsign: nulls.String("Southbound"),
	})
	require.NoError(t, err)

	// On 2026-01-15, 15:10 UTC is 07:10 PST in America/Los_Angeles
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripLA, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(7*time.Hour + 10*time.Minute),
		DepartureTime: int64(7*time.Hour + 12*time.Minute),
	})
	require.NoError(t, err)

	queryURLWithPrefix := func(agencyPrefix string) string {
		combinedID := utils.FormCombinedID(agencyPrefix, sharedStop)
		return arrivalsAndDeparturesURL(combinedID, url.Values{
			"minutesBefore": {"5"},
			"minutesAfter":  {"30"},
		})
	}

	expectedArrivalUTC := time.Date(2026, 1, 15, 15, 10, 0, 0, time.UTC)
	expectedMidnightLA := time.Date(2026, 1, 15, 0, 0, 0, 0, locLA)

	rebuildStopIndexes(t, api)

	// Query via UTC Agency prefix
	{
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, queryURLWithPrefix(agencyUTC))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, http.StatusOK, model.Code)

		tripIDs := make(map[string]models.ArrivalAndDeparture)
		order := make([]string, 0, len(model.Data.Entry.ArrivalsAndDepartures))
		for _, ad := range model.Data.Entry.ArrivalsAndDepartures {
			tripIDs[ad.TripID] = ad
			order = append(order, ad.TripID)
		}
		require.Contains(t, tripIDs, utils.FormCombinedID(agencyUTC, tripUTC), "UTC query should include trip-utc")
		require.Contains(t, tripIDs, utils.FormCombinedID(agencyLA, tripLA), "UTC query should include trip-la from another timezone")
		assert.True(t, tripIDs[utils.FormCombinedID(agencyLA, tripLA)].ScheduledArrivalTime.Equal(expectedArrivalUTC))
		assert.True(t, tripIDs[utils.FormCombinedID(agencyUTC, tripUTC)].ScheduledArrivalTime.Equal(expectedArrivalUTC))
		assert.True(t, tripIDs[utils.FormCombinedID(agencyLA, tripLA)].ServiceDate.In(locLA).Equal(expectedMidnightLA),
			"LA trip service date must be midnight in its own timezone")

		// Same query again: row order must be identical (map iteration order
		// must not leak into the response).
		resp2, model2 := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, queryURLWithPrefix(agencyUTC))
		require.Equal(t, http.StatusOK, resp2.StatusCode)
		order2 := make([]string, 0, len(model2.Data.Entry.ArrivalsAndDepartures))
		for _, ad := range model2.Data.Entry.ArrivalsAndDepartures {
			order2 = append(order2, ad.TripID)
		}
		assert.Equal(t, order, order2, "arrival order must be deterministic across requests")
	}

	// Query via LA Agency prefix
	{
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, queryURLWithPrefix(agencyLA))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, http.StatusOK, model.Code)

		tripIDs := make(map[string]models.ArrivalAndDeparture)
		for _, ad := range model.Data.Entry.ArrivalsAndDepartures {
			tripIDs[ad.TripID] = ad
		}
		require.Contains(t, tripIDs, utils.FormCombinedID(agencyUTC, tripUTC), "LA query should include trip-utc from another timezone")
		require.Contains(t, tripIDs, utils.FormCombinedID(agencyLA, tripLA), "LA query should include trip-la")
		assert.True(t, tripIDs[utils.FormCombinedID(agencyLA, tripLA)].ScheduledArrivalTime.Equal(expectedArrivalUTC))
		assert.True(t, tripIDs[utils.FormCombinedID(agencyUTC, tripUTC)].ScheduledArrivalTime.Equal(expectedArrivalUTC))
		assert.True(t, tripIDs[utils.FormCombinedID(agencyLA, tripLA)].ServiceDate.In(locLA).Equal(expectedMidnightLA),
			"LA trip service date must be midnight in its own timezone")
	}
}
func TestArrivalsAndDeparturesForStopHandler_MultiAgencyTimezone_LookupError(t *testing.T) {
	queryTimeUTC := time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(queryTimeUTC)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyPrimary = "AgencyPrimaryErr"
		agencyInvalid = "AgencyInvalidTz"
		sharedStop    = "StopSharedError"
		routePrimary  = "RoutePrimaryErr"
		routeInvalid  = "RouteInvalidErr"
		tripInvalid   = "TripInvalidErr"
		calID         = "service_cal_err"
	)

	defer func() {
		conn, err := api.GtfsManager.GtfsDB.DB.Conn(context.Background())
		if err == nil {
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = OFF")
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_routes WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_agencies WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_times WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM trips WHERE id = ?", tripInvalid)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM routes WHERE id IN (?, ?)", routePrimary, routeInvalid)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stops WHERE id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM calendars WHERE id = ?", calID)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM agencies WHERE id IN (?, ?)", agencyPrimary, agencyInvalid)
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
			conn.Close()
		}
	}()

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyPrimary, Name: "Primary Agency", Url: "http://primary.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyInvalid, Name: "Invalid Agency", Url: "http://invalid.com", Timezone: "Not/A_Valid_Timezone",
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: sharedStop, Name: nulls.String("Shared Stop"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: calID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routePrimary, AgencyID: agencyPrimary,
		ShortName: nulls.String("Route-1"),
		LongName:  nulls.String("Route One"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeInvalid, AgencyID: agencyInvalid,
		ShortName: nulls.String("Route-2"),
		LongName:  nulls.String("Route Two"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripInvalid, RouteID: routeInvalid, ServiceID: calID,
		TripHeadsign: nulls.String("Loop"),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripInvalid, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(15*time.Hour + 10*time.Minute),
		DepartureTime: int64(15*time.Hour + 12*time.Minute),
	})
	require.NoError(t, err)

	rebuildStopIndexes(t, api)

	endpoint := arrivalsAndDeparturesURL(utils.FormCombinedID(agencyPrimary, sharedStop), nil)
	resp, model := callAPIHandler[models.ResponseModel](t, api, endpoint)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, http.StatusInternalServerError, model.Code)
}

func TestArrivalsAndDeparturesForStopHandler_MultiAgencyTimezone_MissingAgencySkipped(t *testing.T) {
	queryTimeUTC := time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(queryTimeUTC)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyPrimary = "AgencyPrimaryOK"
		agencyMissing = "AgencyMissingRow"
		sharedStop    = "StopSharedMissingAgency"
		routePrimary  = "RoutePrimaryOK"
		routeMissing  = "RouteMissingAgency"
		tripPrimary   = "TripPrimaryOK"
		tripMissing   = "TripMissingAgency"
		calID         = "service_cal_ok"
	)

	defer func() {
		conn, err := api.GtfsManager.GtfsDB.DB.Conn(context.Background())
		if err == nil {
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = OFF")
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_routes WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_agencies WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stop_times WHERE stop_id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM trips WHERE id IN (?, ?)", tripPrimary, tripMissing)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM routes WHERE id IN (?, ?)", routePrimary, routeMissing)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM stops WHERE id = ?", sharedStop)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM calendars WHERE id = ?", calID)
			_, _ = conn.ExecContext(context.Background(), "DELETE FROM agencies WHERE id IN (?, ?)", agencyPrimary, agencyMissing)
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
			conn.Close()
		}
	}()

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyPrimary, Name: "Primary Agency", Url: "http://primary-ok.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyMissing, Name: "Transient Agency", Url: "http://missing.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: sharedStop, Name: nulls.String("Shared Stop Missing Agency"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: calID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routePrimary, AgencyID: agencyPrimary,
		ShortName: nulls.String("Route-OK"),
		LongName:  nulls.String("Route OK"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeMissing, AgencyID: agencyMissing,
		ShortName: nulls.String("Route-Missing"),
		LongName:  nulls.String("Route Missing"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripPrimary, RouteID: routePrimary, ServiceID: calID,
		TripHeadsign: nulls.String("Inbound"),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripPrimary, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(15*time.Hour + 5*time.Minute),
		DepartureTime: int64(15*time.Hour + 6*time.Minute),
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripMissing, RouteID: routeMissing, ServiceID: calID,
		TripHeadsign: nulls.String("MissingAgencyTrip"),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripMissing, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(15*time.Hour + 8*time.Minute),
		DepartureTime: int64(15*time.Hour + 9*time.Minute),
	})
	require.NoError(t, err)

	// Now delete the agency row with foreign keys disabled on a dedicated connection,
	// leaving the route referencing a genuinely missing agency row (sql.ErrNoRows).
	conn, err := api.GtfsManager.GtfsDB.DB.Conn(ctx)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "DELETE FROM agencies WHERE id = ?", agencyMissing)
	require.NoError(t, err)
	conn.Close()

	rebuildStopIndexes(t, api)

	endpoint := arrivalsAndDeparturesURL(utils.FormCombinedID(agencyPrimary, sharedStop), url.Values{
		"minutesBefore": {"5"},
		"minutesAfter":  {"30"},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	require.Len(t, model.Data.Entry.ArrivalsAndDepartures, 1)
	assert.Equal(t, utils.FormCombinedID(agencyPrimary, tripPrimary), model.Data.Entry.ArrivalsAndDepartures[0].TripID)
}

// An isolated stop has no other stop within 100m. Java emits "nearbyStopIds": []
// for it; null makes OBAKit reject the whole response. The arrivals precondition
// keeps the request on the handler's matched path.
func TestArrivalsAndDeparturesForStopHandler_IsolatedStopEmitsEmptyNearbyStopIDs(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()

	const isolatedStop = "9045" // Cedars Rd at Branstetter Ln (FS)
	resp, model := callAPIHandler[map[string]any](t, api, arrivalsAndDeparturesURL(utils.FormCombinedID("25", isolatedStop)))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	entry := model["data"].(map[string]any)["entry"].(map[string]any)
	require.NotEmpty(t, entry["arrivalsAndDepartures"], "precondition: stop 9045 has an arrival at arrivalsTestClock")
	assert.Equal(t, []any{}, entry["nearbyStopIds"])
}

// Java looks up nearby stops whether or not the window has arrivals, so a stop
// keeps its neighbours when nothing is scheduled. RABA runs no service at 03:00.
func TestArrivalsAndDeparturesForStopHandler_NoArrivalsStillListsNearbyStops(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	defer api.Shutdown()

	const stopWithNeighbour = "1000" // Masonic Transfer Center
	overnight := time.Date(2025, 6, 13, 3, 0, 0, 0, arrivalsTestClock.Location())
	params := url.Values{"time": {fmt.Sprint(overnight.UnixMilli())}}
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(utils.FormCombinedID("25", stopWithNeighbour), params))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures, "precondition: no service at 03:00")
	require.NotEmpty(t, model.Data.Entry.NearbyStopIDs)

	referencedStops := make(map[string]bool)
	for _, stop := range model.Data.References.Stops {
		referencedStops[stop.ID] = true
	}
	for _, nearbyID := range model.Data.Entry.NearbyStopIDs {
		assert.True(t, referencedStops[nearbyID], "nearby stop %s must resolve in references.stops at 03:00", nearbyID)
	}
}

// TestArrivalsAndDeparturesForStopHandler_EmptyWindowKeepsStopAndRouteReferences
// checks that a window with no arrivals still references the requested stop and
// the routes serving it, as Java does.
func TestArrivalsAndDeparturesForStopHandler_EmptyWindowKeepsStopAndRouteReferences(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	requestURL := arrivalsAndDeparturesURL(arrivalsTestStopID,
		url.Values{"minutesBefore": {"0"}, "minutesAfter": {"0"}})
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, requestURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, model.Data.Entry.ArrivalsAndDepartures,
		"the empty window must leave no arrival")

	stopIDs := referencedStopCombinedIDs(model.Data.References.Stops)
	assert.Contains(t, stopIDs, arrivalsTestStopID,
		"the requested stop must be a reference even with no arrivals")
	var routeIDs []string
	for _, route := range model.Data.References.Routes {
		routeIDs = append(routeIDs, route.ID)
	}
	assert.Contains(t, routeIDs, "25_154",
		"the route serving the requested stop must be a reference even with no arrivals")
	require.NotEmpty(t, model.Data.Entry.NearbyStopIDs)
	for _, nearbyID := range model.Data.Entry.NearbyStopIDs {
		assert.Contains(t, stopIDs, nearbyID,
			"nearby stop %s must be a reference even with no arrivals", nearbyID)
	}
}

// TestArrivalsAndDeparturesForStopHandler_NearbyStopsAreReferenced verifies that
// every stop in nearbyStopIds is present in references.stops, with its routes
// in references.routes and agencies in references.agencies, matching Java BeanFactoryV2.
func TestArrivalsAndDeparturesForStopHandler_NearbyStopsAreReferenced(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotEmpty(t, model.Data.Entry.NearbyStopIDs, "expected nearby stops for test stop")

	referencedStops := make(map[string]models.Stop)
	for _, stop := range model.Data.References.Stops {
		referencedStops[stop.ID] = stop
	}

	referencedRoutes := make(map[string]bool)
	for _, route := range model.Data.References.Routes {
		referencedRoutes[route.ID] = true
	}

	referencedAgencies := make(map[string]bool)
	for _, agency := range model.Data.References.Agencies {
		referencedAgencies[agency.ID] = true
	}

	var nearbyRoutesFound int
	for _, nearbyID := range model.Data.Entry.NearbyStopIDs {
		stop, ok := referencedStops[nearbyID]
		assert.True(t, ok, "nearby stop %s must resolve in references.stops", nearbyID)
		if !ok {
			continue
		}
		assert.NotEmpty(t, stop.RouteIDs, "nearby stop %s must have route IDs", nearbyID)
		for _, routeID := range stop.RouteIDs {
			nearbyRoutesFound++
			assert.True(t, referencedRoutes[routeID], "route %s for nearby stop %s must resolve in references.routes", routeID, nearbyID)
		}
		agencyID, _, _ := utils.ExtractAgencyIDAndCodeID(nearbyID)
		assert.True(t, referencedAgencies[agencyID], "agency %s for nearby stop %s must resolve in references.agencies", agencyID, nearbyID)
	}
	assert.Greater(t, nearbyRoutesFound, 0, "expected at least one route referenced via nearby stops")

	// Fast Track at Churn Creek Rd (25_1506) is served only by Route 15, which
	// does not serve the requested stop, so its route reference can only come
	// from the nearby-stop path.
	const nearbyStopServedByRoute15 = "25_1506"
	require.Contains(t, model.Data.Entry.NearbyStopIDs, nearbyStopServedByRoute15)
	nearbyStop, ok := referencedStops[nearbyStopServedByRoute15]
	require.True(t, ok, "stop %s must resolve in references.stops", nearbyStopServedByRoute15)
	assert.Contains(t, nearbyStop.RouteIDs, testdata.Route15.ID,
		"stop %s must list its serving route", nearbyStopServedByRoute15)
	assert.True(t, referencedRoutes[testdata.Route15.ID],
		"route %s must resolve in references.routes", testdata.Route15.ID)
}

// TestPluralArrivalsUseStopHeadsign verifies both plural arrivals endpoints
// report the stop_time's stop_headsign when set, and fall back to the trip
// headsign when that stop_time leaves it blank.
func TestPluralArrivalsUseStopHeadsign(t *testing.T) {
	// freq-normal-trip's trips.txt headsign is "Normal Trip"; give it a
	// stop_headsign at stop B only.
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence,stop_headsign\n" +
		freqNormalTripD + ",08:00:00,08:00:00," + freqStopAID + ",1,\n" +
		freqNormalTripD + ",08:15:00,08:15:00," + freqStopBID + ",2,Central Station\n"
	delete(files, "frequencies.txt")
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "plural-stop-headsign.zip", files)
	defer api.Shutdown()

	queryTime := fmt.Sprintf("%d", frequencyFixtureClock.UnixMilli())
	tests := []struct {
		name         string
		stopCode     string
		lat          string
		lon          string
		wantHeadsign string
	}{
		{
			name:         "blank stop_headsign falls back to trip headsign",
			stopCode:     freqStopAID,
			lat:          "37.7749",
			lon:          "-122.4194",
			wantHeadsign: "Normal Trip",
		},
		{
			name:         "stop_headsign overrides trip headsign",
			stopCode:     freqStopBID,
			lat:          "37.7849",
			lon:          "-122.4094",
			wantHeadsign: "Central Station",
		},
	}

	for _, tt := range tests {
		t.Run("for-stop/"+tt.name, func(t *testing.T) {
			endpoint := arrivalsAndDeparturesURL(utils.FormCombinedID(freqAgencyID, tt.stopCode), url.Values{
				"time":         {queryTime},
				"minutesAfter": {"30"},
			})
			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			arrivals := model.Data.Entry.ArrivalsAndDepartures
			require.Len(t, arrivals, 1)
			assert.Equal(t, tt.wantHeadsign, arrivals[0].TripHeadsign)
		})

		t.Run("for-location/"+tt.name, func(t *testing.T) {
			endpoint := "/api/where/arrivals-and-departures-for-location.json?" + url.Values{
				"key":          {"TEST"},
				"lat":          {tt.lat},
				"lon":          {tt.lon},
				"radius":       {"50"},
				"time":         {queryTime},
				"minutesAfter": {"30"},
			}.Encode()
			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			arrivals := model.Data.Entry.ArrivalsAndDepartures
			require.Len(t, arrivals, 1)
			assert.Equal(t, tt.wantHeadsign, arrivals[0].TripHeadsign)
		})
	}
}

func TestArrivalsAndDeparturesOccupancyStatusFromVehicle(t *testing.T) {
	setupStopWithVehicleOccupancy := func(t *testing.T, occ *gtfsrt.VehiclePosition_OccupancyStatus) (*RestAPI, string, string, string) {
		t.Helper()
		api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
		t.Cleanup(api.Shutdown)
		t.Cleanup(api.GtfsManager.MockResetRealTimeData)

		endpoint := arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore": {"5"},
			"minutesAfter":  {"60"},
		})
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, model.Data.Entry.ArrivalsAndDepartures)

		target := model.Data.Entry.ArrivalsAndDepartures[0]
		_, rawTripID, err := utils.ExtractAgencyIDAndCodeID(target.TripID)
		require.NoError(t, err)
		_, rawRouteID, err := utils.ExtractAgencyIDAndCodeID(target.RouteID)
		require.NoError(t, err)

		api.GtfsManager.MockAddVehicleWithOptions("v_plural_occ", rawTripID, rawRouteID, internalgtfs.MockVehicleOptions{
			OccupancyStatus: occ,
		})

		return api, target.TripID, fmt.Sprintf("%f", testdata.Stop4062.Lat), fmt.Sprintf("%f", testdata.Stop4062.Lon)
	}

	t.Run("reported occupancy is populated on plural arrival entries", func(t *testing.T) {
		occ := gtfsrt.VehiclePosition_STANDING_ROOM_ONLY
		api, targetTripID, lat, lon := setupStopWithVehicleOccupancy(t, &occ)

		stopResp, stopModel := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore": {"5"},
			"minutesAfter":  {"60"},
		}))
		require.Equal(t, http.StatusOK, stopResp.StatusCode)

		var foundStop *models.ArrivalAndDeparture
		for i := range stopModel.Data.Entry.ArrivalsAndDepartures {
			if stopModel.Data.Entry.ArrivalsAndDepartures[i].TripID == targetTripID {
				foundStop = &stopModel.Data.Entry.ArrivalsAndDepartures[i]
				break
			}
		}
		require.NotNil(t, foundStop)
		require.NotNil(t, foundStop.TripStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", foundStop.TripStatus.OccupancyStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", foundStop.OccupancyStatus)

		locEndpoint := "/api/where/arrivals-and-departures-for-location.json?" + url.Values{
			"key":           {"TEST"},
			"lat":           {lat},
			"lon":           {lon},
			"radius":        {"50"},
			"minutesBefore": {"5"},
			"minutesAfter":  {"60"},
		}.Encode()
		locResp, locModel := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, locEndpoint)
		require.Equal(t, http.StatusOK, locResp.StatusCode)

		var foundLoc *models.ArrivalAndDeparture
		for i := range locModel.Data.Entry.ArrivalsAndDepartures {
			if locModel.Data.Entry.ArrivalsAndDepartures[i].TripID == targetTripID {
				foundLoc = &locModel.Data.Entry.ArrivalsAndDepartures[i]
				break
			}
		}
		require.NotNil(t, foundLoc)
		require.NotNil(t, foundLoc.TripStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", foundLoc.TripStatus.OccupancyStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", foundLoc.OccupancyStatus)
	})

	t.Run("omitted occupancy leaves plural arrival occupancyStatus empty", func(t *testing.T) {
		api, targetTripID, _, _ := setupStopWithVehicleOccupancy(t, nil)

		stopResp, stopModel := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
			"minutesBefore": {"5"},
			"minutesAfter":  {"60"},
		}))
		require.Equal(t, http.StatusOK, stopResp.StatusCode)

		var foundStop *models.ArrivalAndDeparture
		for i := range stopModel.Data.Entry.ArrivalsAndDepartures {
			if stopModel.Data.Entry.ArrivalsAndDepartures[i].TripID == targetTripID {
				foundStop = &stopModel.Data.Entry.ArrivalsAndDepartures[i]
				break
			}
		}
		require.NotNil(t, foundStop)
		require.NotNil(t, foundStop.TripStatus)
		assert.Equal(t, "", foundStop.TripStatus.OccupancyStatus)
		assert.Equal(t, "", foundStop.OccupancyStatus)
	})
}

func TestArrivalsAndDeparturesForStopHandler_MultiDayWindow(t *testing.T) {
	api, cleanup := createTestApiWithRealTimeData(t, clock.NewMockClock(arrivalsTestClock))
	defer cleanup()

	endpoint := arrivalsAndDeparturesURL(arrivalsTestStopID, url.Values{
		"minutesBefore": {"60"},
		"minutesAfter":  {"2000"},
	})
	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, endpoint)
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
