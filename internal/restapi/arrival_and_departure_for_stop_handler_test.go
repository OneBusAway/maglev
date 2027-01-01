package restapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

// predictionServiceDate is the service date passed to getPredictedTimes for
// trips the test database has no block for, so only the trip's own update makes
// up its record.
var predictionServiceDate = time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)

func TestArrivalAndDepartureForStopHandlerRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, "/api/where/arrival-and-departure-for-stop/invalid.json?key=invalid")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestArrivalAndDepartureForStopHandlerEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := utils.FormCombinedID("25", "4062")
	tripID := utils.FormCombinedID("25", "0f36bccf-c435-4b31-b001-da345d06a57d")
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(context.Background(), "0f36bccf-c435-4b31-b001-da345d06a57d")
	require.NoError(t, err)
	wantPosition := -1
	for i, st := range stopTimes {
		if st.StopID == "4062" {
			wantPosition = i
			break
		}
	}
	require.NotEqual(t, -1, wantPosition, "stop 4062 must appear on trip 0f36bccf-c435-4b31-b001-da345d06a57d")

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, serviceDate.UnixMilli())
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "OK", model.Text)

	entry := model.Data.Entry
	assert.Equal(t, stopID, entry.StopID)
	assert.Equal(t, tripID, entry.TripID)
	// serviceDate in response is midnight of the service date in the agency's timezone,
	// not the raw input epoch. The RABA agency uses America/Los_Angeles.
	agencyLoc, _ := time.LoadLocation("America/Los_Angeles")
	sdTime := serviceDate.In(agencyLoc)
	expectedMidnight := time.Date(sdTime.Year(), sdTime.Month(), sdTime.Day(), 0, 0, 0, 0, agencyLoc)
	assert.Equal(t, expectedMidnight, entry.ServiceDate.In(agencyLoc))
	assert.False(t, entry.ScheduledArrivalTime.IsZero())
	assert.False(t, entry.ScheduledDepartureTime.IsZero())
	assert.True(t, entry.ArrivalEnabled)
	assert.True(t, entry.DepartureEnabled)
	assert.Equal(t, wantPosition, entry.StopSequence)
	assert.NotZero(t, entry.TotalStopsInTrip)

	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
	assert.Contains(t, model.Data.References.Routes, testdata.Route4)
	assert.Contains(t, model.Data.References.Stops, testdata.Stop4062)
	assert.NotEmpty(t, model.Data.References.Trips)
}

func TestArrivalAndDepartureForStop_ServiceCalendar(t *testing.T) {
	files := frequencyFixtureFiles()
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		freqServiceID + ",1,1,1,1,1,0,0,20250101,20251231\n"
	files["calendar_dates.txt"] = "service_id,date,exception_type\n" + freqServiceID + ",20250613,2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "service-calendar.zip", files)
	stopID := utils.FormCombinedID(freqAgencyID, freqStopBID)
	tripID := utils.FormCombinedID(freqAgencyID, freqNormalTripD)

	for _, tc := range []struct {
		name   string
		day    int
		status int
	}{
		{"active Thursday", 12, http.StatusOK},
		{"Friday removed by exception", 13, http.StatusNotFound},
		{"Sunday outside weekly schedule", 15, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			date := time.Date(2025, 6, tc.day, 0, 0, 0, 0, time.UTC)
			queryTime := date.Add(8 * time.Hour)
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
				stopID, tripID, date.UnixMilli(), queryTime.UnixMilli())
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.status, model.Code)
			if tc.status == http.StatusOK {
				assert.Equal(t, queryTime.Add(15*time.Minute).UnixMilli(), model.Data.Entry.ScheduledArrivalTime.UnixMilli())
			}
		})
	}
}

// TestArrivalAndDepartureWithFrequency verifies the ArrivalAndDeparture entry
// carries frequency data when the requested trip is frequency-based, covering
// both exact_times=0 (headway-based) and exact_times=1 (schedule-based)
// windows, and that non-frequency trips keep the field absent.
func TestArrivalAndDepartureWithFrequency(t *testing.T) {
	api := createTestApiWithFrequencyData(t)

	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		tripID            string
		wantExactTimes    int
		wantHeadway       time.Duration
		wantFrequencyData bool
	}{
		{
			name:              "headway-based trip (exact_times=0)",
			tripID:            freqTripID,
			wantExactTimes:    0,
			wantHeadway:       600 * time.Second,
			wantFrequencyData: true,
		},
		{
			name:              "schedule-based trip (exact_times=1)",
			tripID:            freqExactTripID,
			wantExactTimes:    1,
			wantHeadway:       1800 * time.Second,
			wantFrequencyData: true,
		},
		{
			name:              "non-frequency trip",
			tripID:            freqNormalTripD,
			wantFrequencyData: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopID := utils.FormCombinedID(freqAgencyID, freqStopAID)
			tripID := utils.FormCombinedID(freqAgencyID, tt.tripID)

			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
				stopID, tripID, serviceDate.UnixMilli())
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, http.StatusOK, model.Code)

			entry := model.Data.Entry
			if !tt.wantFrequencyData {
				assert.Nil(t, entry.Frequency, "non-frequency trips must not carry frequency data")
				return
			}

			require.NotNil(t, entry.Frequency, "frequency should be populated for a frequency-based trip")
			assert.Equal(t, tt.wantExactTimes, entry.Frequency.ExactTimes)
			assert.Equal(t, tt.wantHeadway, entry.Frequency.Headway.Duration)
			// UTC agency → serviceMidnight is 2025-06-12; the fixture windows
			// span 06:00–09:00 UTC. Compare instants (millis): ModelTime
			// round-trips through JSON in time.Local.
			assert.Equal(t, time.Date(2025, 6, 12, 6, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.StartTime.UnixMilli())
			assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), entry.Frequency.EndTime.UnixMilli())
		})
	}
}

// TestArrivalAndDepartureUsesStopHeadsign verifies the entry's tripHeadsign
// comes from the matched stop_time's stop_headsign when set, and falls back
// to the trip headsign when that stop_time leaves it blank.
func TestArrivalAndDepartureUsesStopHeadsign(t *testing.T) {
	// freq-normal-trip's trips.txt headsign is "Normal Trip"; give it a
	// stop_headsign at stop B only.
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence,stop_headsign\n" +
		freqNormalTripD + ",08:00:00,08:00:00," + freqStopAID + ",1,\n" +
		freqNormalTripD + ",08:15:00,08:15:00," + freqStopBID + ",2,Central Station\n"
	delete(files, "frequencies.txt")
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "stop-headsign-fixture.zip", files)

	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	tripID := utils.FormCombinedID(freqAgencyID, freqNormalTripD)

	tests := []struct {
		name         string
		stopCode     string
		wantHeadsign string
	}{
		{
			name:         "blank stop_headsign falls back to trip headsign",
			stopCode:     freqStopAID,
			wantHeadsign: "Normal Trip",
		},
		{
			name:         "stop_headsign overrides trip headsign",
			stopCode:     freqStopBID,
			wantHeadsign: "Central Station",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopID := utils.FormCombinedID(freqAgencyID, tt.stopCode)
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
				stopID, tripID, serviceDate.UnixMilli(), frequencyFixtureClock.UnixMilli())
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tt.wantHeadsign, model.Data.Entry.TripHeadsign)
		})
	}
}

func TestArrivalAndDepartureForStopHandlerWithNonexistentStopID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tripID := utils.FormCombinedID("25", "9e7be5e4-3de9-456d-a174-d79bbbe40f80")
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/agency_invalid.json?key=TEST&tripId=%s&serviceDate=%d", tripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
	assert.Equal(t, "resource not found", model.Text)
	assert.Equal(t, EntryData[models.ArrivalAndDeparture]{}, model.Data)
}

func TestArrivalAndDepartureForStopHandlerWithTimeParameter(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := utils.FormCombinedID("25", "5004")
	tripID := utils.FormCombinedID("25", "9e7be5e4-3de9-456d-a174-d79bbbe40f80")
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	specificTime := time.Date(2025, 6, 14, 9, 0, 0, 0, loc)
	serviceDate := utils.CalculateServiceDate(specificTime)
	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
		stopID, tripID, serviceDate.UnixMilli(), specificTime.UnixMilli())
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, stopID, model.Data.Entry.StopID)
	assert.Equal(t, tripID, model.Data.Entry.TripID)
}

func TestArrivalAndDepartureForStopHandlerWithDateTimeFormat(t *testing.T) {
	ctx := t.Context()
	mockNow := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(mockNow)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	queries := api.GtfsManager.GtfsDB.Queries
	const (
		agencyID  = "DateTimeLoopAgency"
		routeID   = "DateTimeLoopRoute"
		tripID    = "DateTimeLoopTrip"
		stopID    = "DateTimeLoopStop"
		serviceID = "DateTimeLoopService"
	)

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "DateTime Loop Transit", Url: "https://example.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("DateTime Loop Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:     serviceID,
		Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
	})
	require.NoError(t, err)

	firstVisit := int64(8 * time.Hour)
	secondVisit := int64(9 * time.Hour)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime: firstVisit, DepartureTime: firstVisit,
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 8,
		ArrivalTime: secondVisit, DepartureTime: secondVisit,
	})
	require.NoError(t, err)

	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	combinedTripID := utils.FormCombinedID(agencyID, tripID)

	serviceMidnight := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	// Query time near the 09:00 visit (08:55), while clock is pinned at midnight.
	queryTime := serviceMidnight.Add(8*time.Hour + 55*time.Minute)
	timeFormatted := queryTime.Format(utils.LocationDateTimeLayout)

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%s",
		combinedStopID, combinedTripID, serviceMidnight.UnixMilli(), timeFormatted)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, combinedStopID, model.Data.Entry.StopID)
	assert.Equal(t, combinedTripID, model.Data.Entry.TripID)
	assert.Equal(t, 1, model.Data.Entry.StopSequence,
		"datetime query near 09:00 should select the second visit (stopSequence index 1) despite clock at midnight")
}

func TestArrivalAndDepartureForStopHandlerRequiresTripId(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)

	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&serviceDate=%d", stopID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, model.Data.FieldErrors, "tripId")
	assert.Len(t, model.Data.FieldErrors["tripId"], 1)
	assert.Equal(t, "missingRequiredField", model.Data.FieldErrors["tripId"][0])
}

func TestArrivalAndDepartureForStopHandlerValidatesTripIDFormat(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)

	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=invalid&serviceDate=%d", stopID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, model.Data.FieldErrors, "tripId")
	assert.NotContains(t, model.Data.FieldErrors, "id")
	assert.Equal(t, "invalid format: invalid", model.Data.FieldErrors["tripId"][0])
}

func TestArrivalAndDepartureForStop_WrongTripIdAgencyPrefix(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	// Use a known RABA stop and trip; substitute a wrong agency prefix on the trip.
	stopID := utils.FormCombinedID("25", "4062")
	wrongTripID := utils.FormCombinedID("99", "0f36bccf-c435-4b31-b001-da345d06a57d")
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
		stopID, wrongTripID, serviceDate)
	resp, _ := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestArrivalAndDepartureForStopHandlerRequiresServiceDate(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)
	trip := mustGetTrip(t, api)

	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	tripID := utils.FormCombinedID(agency.ID, trip.ID)
	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s", stopID, tripID)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, model.Data.FieldErrors, "serviceDate")
	assert.Len(t, model.Data.FieldErrors["serviceDate"], 1)
	assert.Equal(t, "missingRequiredField", model.Data.FieldErrors["serviceDate"][0])
}

func TestArrivalAndDepartureForStopHandlerWithStopSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := utils.FormCombinedID("25", "3028")
	tripID := utils.FormCombinedID("25", "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	// Look up the real stop_times to find the actual 0-based position of
	// this stop on this trip, rather than assuming stopSequence=19 lands
	// on a specific position -- that assumption only held under the old
	// exact-match-on-raw-value behavior.
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(context.Background(), "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	require.NoError(t, err)
	wantPosition := -1
	for i, st := range stopTimes {
		if st.StopID == "3028" {
			wantPosition = i
			break
		}
	}

	require.NotEqual(t, -1, wantPosition, "stop 3028 must appear on trip 03969589-98dc-4fcd-a1c2-ce084b4ca5d2")

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=%d", stopID, tripID, serviceDate.UnixMilli(), wantPosition)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, stopID, model.Data.Entry.StopID)

	entry := model.Data.Entry
	assert.Equal(t, stopID, entry.StopID)
	assert.Equal(t, tripID, entry.TripID)
	// serviceDate in response is midnight of the service date in the agency's timezone,
	// not the raw input epoch. The RABA agency uses America/Los_Angeles.
	agencyLoc, _ := time.LoadLocation("America/Los_Angeles")
	sdTime := serviceDate.In(agencyLoc)
	expectedMidnight := time.Date(sdTime.Year(), sdTime.Month(), sdTime.Day(), 0, 0, 0, 0, agencyLoc)
	assert.Equal(t, expectedMidnight, entry.ServiceDate.In(agencyLoc))
	assert.False(t, entry.ScheduledArrivalTime.IsZero())
	assert.False(t, entry.ScheduledDepartureTime.IsZero())
	assert.True(t, entry.ArrivalEnabled)
	assert.True(t, entry.DepartureEnabled)
	assert.Equal(t, wantPosition, entry.StopSequence) // Zero-based position
	assert.NotZero(t, entry.TotalStopsInTrip)

	assert.ElementsMatch(t, []models.AgencyReference{testdata.Raba}, model.Data.References.Agencies)
	assert.Contains(t, model.Data.References.Routes, testdata.Route3)
	assert.NotEmpty(t, model.Data.References.Trips)
	assert.NotEmpty(t, model.Data.References.Stops)
}

func TestArrivalAndDepartureForStopHandlerWithMinutesParameters(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := utils.FormCombinedID("25", "2014")
	tripID := utils.FormCombinedID("25", "9747e238-4509-4d1e-bbe3-5aa5d1b43641")
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC).UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&minutesBefore=10&minutesAfter=60", stopID, tripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, stopID, model.Data.Entry.StopID)
}

func TestArrivalAndDepartureForStopHandlerValidatesIntegerParamsRange(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	api.rateLimiter = NewRateLimitMiddleware(100, time.Second, nil, api.Clock)

	stopID := utils.FormCombinedID("25", "3028")
	tripID := utils.FormCombinedID("25", "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	serviceDate := time.Now().UnixMilli()

	tests := []struct {
		name       string
		paramQuery string
		field      string
	}{
		{"minutesAfter 64-bit overflow", "minutesAfter=99999999999", "minutesAfter"},
		{"minutesAfter int32 overflow", "minutesAfter=2147483648", "minutesAfter"},
		{"minutesBefore 64-bit overflow", "minutesBefore=99999999999", "minutesBefore"},
		{"minutesBefore int32 overflow", "minutesBefore=2147483648", "minutesBefore"},
		{"stopSequence 64-bit overflow", "stopSequence=99999999999", "stopSequence"},
		{"stopSequence int32 overflow", "stopSequence=2147483648", "stopSequence"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&%s",
				stopID, tripID, serviceDate, tt.paramQuery)
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Contains(t, model.Data.FieldErrors, tt.field)
			assert.Equal(t, fmt.Sprintf("Invalid field value for field %q.", tt.field), model.Data.FieldErrors[tt.field][0])
		})
	}
}

func TestArrivalAndDepartureForStopHandlerWithNonexistentTripID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)

	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	tripID := utils.FormCombinedID(agency.ID, "nonexistent_trip")
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
	assert.Equal(t, "resource not found", model.Text)
}

func TestArrivalAndDepartureForStopHandlerWithMalformedTripID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)

	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	tripID := "malformedid" // No underscore, will fail extraction
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestArrivalAndDepartureForStopHandlerValidatesTripID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	stop := mustGetStop(t, api)
	stopID := utils.FormCombinedID(agency.ID, stop.ID)
	serviceDate := time.Now().UnixMilli()

	tests := []struct {
		name   string
		tripID string
	}{
		{"control character", utils.FormCombinedID(agency.ID, "bad%09trip")},
		{"exceeds max length", utils.FormCombinedID(agency.ID, strings.Repeat("a", 101))},
		{"invalid UTF-8", utils.FormCombinedID(agency.ID, "%FF")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
				stopID, tt.tripID, serviceDate)
			resp, model := callAPIHandler[strictValidationResponse](t, api, endpoint)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, http.StatusBadRequest, model.Code)
			assert.NotEmpty(t, model.Data.FieldErrors["tripId"])
		})
	}
}

func TestArrivalAndDepartureForStopHandlerWithMalformedStopID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	agency := mustGetAgencies(t, api)[0]
	trip := mustGetTrip(t, api)

	stopID := "malformedid" // No underscore, will fail extraction
	tripID := utils.FormCombinedID(agency.ID, trip.ID)
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", stopID, tripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestArrivalAndDepartureForStopHandlerWithValidTripAndStopSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	combinedTripID := utils.FormCombinedID("25", "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	const position = 1
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(t.Context(), "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	require.NoError(t, err)
	require.Greater(t, len(stopTimes), position)
	combinedStopID := utils.FormCombinedID("25", stopTimes[position].StopID)
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=%d", combinedStopID, combinedTripID, serviceDate.UnixMilli(), position)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, position, model.Data.Entry.StopSequence) // Zero-based position
}

func TestArrivalAndDepartureForStopHandlerWithWrongStopSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	combinedTripID := utils.FormCombinedID("25", "03969589-98dc-4fcd-a1c2-ce084b4ca5d2")
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	// A stopID that genuinely does not appear anywhere on this trip must
	// still 404 regardless of what position is requested -- unlike an
	// offset from a real stop's position, which the expand-outward search
	// can legitimately resolve given enough drift.
	combinedStopID := utils.FormCombinedID("25", "definitely-not-on-this-trip")

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=0", combinedStopID, combinedTripID, serviceDate.UnixMilli())
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, http.StatusNotFound, model.Code)
}

func TestGetPredictedTimes_NoRealTimeData(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	scheduledArrival := time.Now()
	scheduledDeparture := scheduledArrival.Add(2 * time.Minute)

	predArrival, predDeparture, predicted, _ := api.getPredictedTimes(context.Background(), "nonexistent_trip", "nonexistent_stop", 1, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{})

	assert.True(t, predArrival.IsZero())
	assert.True(t, predDeparture.IsZero())
	assert.False(t, predicted)
}

func TestArrivalAndDepartureForStop_NoRealTimeDataUsesZeroPredictionTimes(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	entry := model.Data.Entry
	assert.False(t, entry.Predicted)
	assert.True(t, entry.PredictedArrivalTime.IsZero(),
		"schedule-only arrival must not expose its scheduled time as a prediction")
	assert.True(t, entry.PredictedDepartureTime.IsZero(),
		"schedule-only departure must not expose its scheduled time as a prediction")
	assert.True(t, entry.LastUpdateTime.IsZero())
}

func TestArrivalAndDepartureForStop_VehiclePositionAloneIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	vehicleTimestamp := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{
		Timestamp: &vehicleTimestamp,
	})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	require.NotNil(t, entry.TripStatus)
	assert.False(t, entry.Predicted, "a vehicle position alone does not predict the arrival")
	assert.True(t, entry.PredictedArrivalTime.IsZero())
	assert.True(t, entry.PredictedDepartureTime.IsZero())
}

func TestArrivalAndDepartureForStop_BlockNotActiveIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	vehicleTimestamp := mockClock.Now()
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, "dp-route", internalgtfs.MockVehicleOptions{
		Timestamp: &vehicleTimestamp,
	})
	delay := 2 * time.Hour
	api.GtfsManager.MockAddTripUpdate(tripID, &delay, nil)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	entry := model.Data.Entry
	require.NotNil(t, entry.TripStatus)
	assert.False(t, entry.Predicted)
	assert.False(t, entry.TripStatus.Predicted)
	assert.True(t, entry.PredictedArrivalTime.IsZero())
	assert.True(t, entry.PredictedDepartureTime.IsZero())
}

func TestArrivalAndDepartureForStop_StopTimeUpdatePastAnHourIsNotPredicted(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	delay := 90 * time.Minute
	seq := uint32(1)
	stopID := "dp-stop"
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{{
		StopID: &stopID, StopSequence: &seq, Arrival: &gtfs.StopTimeEvent{Delay: &delay},
	}})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID, utils.FormCombinedID("dp-agency", tripID), serviceMidnight.UnixMilli(),
	)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	entry := model.Data.Entry
	require.NotNil(t, entry.TripStatus)
	assert.False(t, entry.Predicted)
	assert.False(t, entry.TripStatus.Predicted)
	assert.True(t, entry.PredictedArrivalTime.IsZero())
	assert.True(t, entry.PredictedDepartureTime.IsZero())
}

func TestBuildTripStatus_DuplicatedTripStaysPredicted(t *testing.T) {
	when := time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, _, tripID, _ := setupDelayPropTestData(t, api, 1)
	delay := 90 * time.Minute
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID:        gtfs.TripID{ID: tripID, ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED},
		Delay:     &delay,
		Timestamp: &when,
		Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "v1"}},
	})
	vehicle := &gtfs.Vehicle{
		ID:        &gtfs.VehicleID{ID: "v1"},
		Timestamp: &when,
		Trip: &gtfs.Trip{ID: gtfs.TripID{
			ID: tripID, ScheduleRelationship: gtfsrt.TripDescriptor_DUPLICATED,
		}},
	}

	status, _, err := api.BuildTripStatus(context.Background(), "dp-agency", tripID, vehicle, time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC), when, nil)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.True(t, status.Predicted, "a DUPLICATED trip past one hour stays predicted")
	assert.Equal(t, 0, status.ScheduleDeviation, "only the predicted flag is kept; the deviation is still dropped")
}

// TestArrivalAndDepartureForStop_DownstreamOnlySTUPredictedWithoutTimes
// verifies that a StopTimeUpdate only for a later stop marks the arrival
// predicted without propagating its deviation upstream, matching Java's
// getBestScheduleDeviation.
func TestArrivalAndDepartureForStop_DownstreamOnlySTUPredictedWithoutTimes(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addDownstreamSTU(t, api, tripID, 174*time.Second)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	require.NotNil(t, entry.TripStatus)
	assert.True(t, entry.TripStatus.Predicted)
	assert.Equal(t, 174, entry.TripStatus.ScheduleDeviation)
	assert.True(t, entry.Predicted, "arrival.predicted should agree with tripStatus.predicted")
	assert.True(t, entry.PredictedArrivalTime.IsZero(), "deviation must not propagate upstream")
	assert.True(t, entry.PredictedDepartureTime.IsZero(), "deviation must not propagate upstream")
}

// TestArrivalAndDepartureForStop_EarlierBlockTripSTUPropagatesDownstream
// verifies that a StopTimeUpdate on an earlier trip in the block predicts a
// later trip's stop, matching Java's getBestScheduleDeviation carrying the
// last deviation sample downstream.
func TestArrivalAndDepartureForStop_EarlierBlockTripSTUPropagatesDownstream(t *testing.T) {
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addEarlierBlockTripSTU(t, api, 174*time.Second)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	assert.True(t, entry.Predicted)
	// The stop's 5-minute dwell absorbs the delay before departure.
	assert.Equal(t, entry.ScheduledArrivalTime.Add(174*time.Second).UnixMilli(), entry.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, entry.ScheduledDepartureTime.UnixMilli(), entry.PredictedDepartureTime.UnixMilli())
}

// TestArrivalAndDepartureForStop_LayoverAbsorbsEarlierTripDelay verifies
// that a delay on an earlier block trip is absorbed by the layover before
// the queried trip, matching Java's calculateArrivalDeviation measuring
// slack across the block rather than within the queried trip.
func TestArrivalAndDepartureForStop_LayoverAbsorbsEarlierTripDelay(t *testing.T) {
	// The earlier trip's 07:00 stop is still ahead of the late bus, and the
	// queried stop is an hour later.
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 7, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	addEarlierBlockTripSTU(t, api, 174*time.Second)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID("dp-agency", tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	entry := model.Data.Entry
	assert.True(t, entry.Predicted)
	assert.Equal(t, entry.ScheduledArrivalTime.UnixMilli(), entry.PredictedArrivalTime.UnixMilli())
	assert.Equal(t, entry.ScheduledDepartureTime.UnixMilli(), entry.PredictedDepartureTime.UnixMilli())
}

func TestGetPredictedTimes_EqualArrivalDeparture(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	scheduledTime := time.Now()

	predArrival, predDeparture, predicted, _ := api.getPredictedTimes(context.Background(), "test_trip", "test_stop", 1, scheduledTimes{arrival: scheduledTime, departure: scheduledTime}, predictionClock{})

	assert.True(t, predArrival.IsZero())
	assert.True(t, predDeparture.IsZero())
	assert.False(t, predicted)
}

func TestParseArrivalAndDepartureParams_AllParameters(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	req := httptest.NewRequest("GET", "/test?minutesAfter=60&minutesBefore=15&time=1609459200000&tripId=trip_123&serviceDate=1609459200000&vehicleId=vehicle_456&stopSequence=3", nil)

	params, errs := parseArrivalAndDepartureParams(req)

	assert.Empty(t, errs)

	assert.Equal(t, 60, params.MinutesAfter)
	assert.Equal(t, 15, params.MinutesBefore)
	assert.NotNil(t, params.Time)
	assert.Equal(t, "trip_123", params.TripID)
	assert.NotNil(t, params.ServiceDate)
	assert.Equal(t, "vehicle_456", params.VehicleID)
	require.NotNil(t, params.StopSequence)
	assert.Equal(t, 3, *params.StopSequence)
}

func TestParseArrivalAndDepartureParams_DefaultValues(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	req := httptest.NewRequest("GET", "/test", nil)

	params, errs := parseArrivalAndDepartureParams(req)

	assert.Empty(t, errs)

	assert.Equal(t, 30, params.MinutesAfter)
	assert.Equal(t, 5, params.MinutesBefore)
	assert.Nil(t, params.Time)
	assert.Equal(t, "", params.TripID)
	assert.Nil(t, params.ServiceDate)
	assert.Equal(t, "", params.VehicleID)
	assert.Nil(t, params.StopSequence)
}

func TestParseArrivalAndDepartureParams_MillisecondPrecision(t *testing.T) {
	req := httptest.NewRequest("GET", "/test?time=1609459200123&serviceDate=1609459200456", nil)
	params, errs := parseArrivalAndDepartureParams(req)
	require.Empty(t, errs)
	require.NotNil(t, params.Time)
	require.NotNil(t, params.ServiceDate)
	assert.Equal(t, int64(1609459200123), params.Time.UnixMilli())
	assert.Equal(t, int64(1609459200456), params.ServiceDate.UnixMilli())
}

func TestParseArrivalAndDepartureParams_InvalidValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/test?minutesAfter=invalid&minutesBefore=invalid&time=invalid&serviceDate=2025-02-30&stopSequence=invalid", nil)

	_, errs := parseArrivalAndDepartureParams(req)

	assert.Contains(t, errs, "minutesAfter")
	assert.Contains(t, errs, "minutesBefore")
	assert.Contains(t, errs, "time")
	assert.Contains(t, errs, "serviceDate")
	assert.Contains(t, errs, "stopSequence")

	assert.Equal(t, `Invalid field value for field "minutesAfter".`, errs["minutesAfter"][0])
	assert.Equal(t, `Invalid field value for field "stopSequence".`, errs["stopSequence"][0])
	assert.Equal(t, `Invalid field value for field "time".`, errs["time"][0])
	assert.Equal(t, errInvalidServiceDate, errs["serviceDate"][0])
}

func TestParseArrivalAndDepartureParams_NegativeValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/test?minutesAfter=-5&minutesBefore=-1", nil)

	_, errs := parseArrivalAndDepartureParams(req)

	assert.Contains(t, errs, "minutesAfter")
	assert.Contains(t, errs, "minutesBefore")
	assert.Equal(t, "must be a non-negative integer", errs["minutesAfter"][0])
	assert.Equal(t, "must be a non-negative integer", errs["minutesBefore"][0])
}

func TestParseArrivalAndDepartureParams_LargeValues(t *testing.T) {
	req := httptest.NewRequest("GET", "/test?minutesAfter=2000&minutesBefore=2000", nil)

	params, errs := parseArrivalAndDepartureParams(req)

	assert.Empty(t, errs)
	assert.Equal(t, 2000, params.MinutesAfter)
	assert.Equal(t, 2000, params.MinutesBefore)

	overflowReq := httptest.NewRequest("GET", "/test?minutesAfter=153722868&minutesBefore=153722868", nil)
	overflowParams, overflowErrs := parseArrivalAndDepartureParams(overflowReq)
	assert.Empty(t, overflowErrs)
	assert.Equal(t, maxArrivalWindowMinutes, overflowParams.MinutesAfter)
	assert.Equal(t, maxArrivalWindowMinutes, overflowParams.MinutesBefore)
}

func TestArrivalAndDepartureForStopHandlerWithMalformedID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	malformedID := "1110"
	endpoint := "/api/where/arrival-and-departure-for-stop/" + malformedID + ".json?key=TEST"

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestArrivalsAndDeparturesForStopHandlerInvalidTime(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	endpoint := "/api/where/arrival-and-departure-for-stop/1_75403.json?key=TEST&time=invalid_time"

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)
}

func TestArrivalAndDepartureForStopHandler_MultiAgency_Regression(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries
	registerStopFixtureCleanup(t, api.GtfsManager.GtfsDB.DB, `'MultiAgencyStop'`,
		`DELETE FROM stop_times WHERE trip_id = 'TripB'`,
		`DELETE FROM trips WHERE id = 'TripB'`,
		`DELETE FROM routes WHERE id = 'RouteB'`,
		`DELETE FROM calendar WHERE id = 'service1'`,
		`DELETE FROM stops WHERE id = 'MultiAgencyStop'`,
		`DELETE FROM agencies WHERE id IN ('AgencyA', 'AgencyB')`,
	)

	// 1. Setup: Agency A owns the stop
	agencyA := "AgencyA"
	stopID := "MultiAgencyStop"
	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID:       agencyA,
		Name:     "Transit Agency A",
		Url:      "http://agency-a.com",
		Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID:   stopID,
		Name: nulls.String("Shared Transit Center"),
		Lat:  47.6062,
		Lon:  -122.3321,
	})
	require.NoError(t, err)

	// 2. Setup: Agency B owns the route
	agencyB := "AgencyB"
	routeB_ID := "RouteB"
	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID:       agencyB,
		Name:     "Transit Agency B",
		Url:      "http://agency-b.com",
		Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID:        routeB_ID,
		AgencyID:  agencyB,
		ShortName: nulls.String("B-Line"),
		LongName:  nulls.String("Agency B Express"),
		Type:      3,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:        "service1",
		Monday:    1,
		Tuesday:   1,
		Wednesday: 1,
		Thursday:  1,
		Friday:    1,
		Saturday:  1,
		Sunday:    1,
		StartDate: "20200101",
		EndDate:   "20301231",
	})
	require.NoError(t, err)

	tripB_ID := "TripB"
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:           tripB_ID,
		RouteID:      routeB_ID,
		ServiceID:    "service1",
		TripHeadsign: nulls.String("Downtown"),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID:        tripB_ID,
		StopID:        stopID,
		StopSequence:  1,
		ArrivalTime:   28800 * 1e9,
		DepartureTime: 29100 * 1e9,
	})
	require.NoError(t, err)

	rebuildStopIndexes(t, api)

	combinedStopID := utils.FormCombinedID(agencyA, stopID)
	combinedTripID := utils.FormCombinedID(agencyB, tripB_ID)
	serviceDate := time.Now().UnixMilli()

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d", combinedStopID, combinedTripID, serviceDate)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)

	expectedRouteID := utils.FormCombinedID(agencyB, routeB_ID)
	assert.Equal(t, expectedRouteID, model.Data.Entry.RouteID,
		"routeId should use the route's agency (AgencyB), not the stop's agency (AgencyA)")

	var agencyIDs []string
	for _, ag := range model.Data.References.Agencies {
		agencyIDs = append(agencyIDs, ag.ID)
	}
	assert.ElementsMatch(t, []string{agencyA, agencyB}, agencyIDs, "references.agencies should contain Agency A and B")

	routeIndex := slices.IndexFunc(model.Data.References.Routes, func(r models.Route) bool {
		return r.ID == expectedRouteID
	})
	assert.NotEqual(t, -1, routeIndex, "references.routes should contain the correctly prefixed route")
	assert.Equal(t, agencyB, model.Data.References.Routes[routeIndex].AgencyID, "route's agencyId should be AgencyB")
}

func TestGetPredictedTimes_DelayPropagationLogic(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	tripID := "test_trip"
	targetStopSequence := int64(5)

	currentTime := time.Now()
	futureTime := currentTime.Add(30 * time.Minute)
	delayDuration := 120 * time.Second

	uint32Ptr := func(v uint32) *uint32 { return &v }

	mockTrip := gtfs.Trip{
		ID: gtfs.TripID{ID: tripID},
		StopTimeUpdates: []gtfs.StopTimeUpdate{
			{
				StopSequence: uint32Ptr(1),
				Departure: &gtfs.StopTimeEvent{
					Time:  &futureTime,
					Delay: &delayDuration,
				},
			},
		},
	}

	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{mockTrip})

	scheduledTime := time.Now()
	predArrival, predDeparture, predicted, _ := api.getPredictedTimes(context.Background(), tripID, "test_stop", targetStopSequence, scheduledTimes{arrival: scheduledTime, departure: scheduledTime}, predictionClock{})

	expectedTime := scheduledTime.Add(delayDuration)
	assert.Equal(t, expectedTime, predArrival, "Arrival time should include 120s delay")
	assert.Equal(t, expectedTime, predDeparture, "Departure time should include 120s delay")
	assert.True(t, predicted, "Should be predicted when delay propagation is available")
}

func TestGetPredictedTimes_TripLevelDelayFallback(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	tripID := "test_trip_level_delay"
	targetStopSequence := int64(5)

	currentTime := time.Now()
	futureTime := currentTime.Add(30 * time.Minute)
	delayDuration := 300 * time.Second
	otherStopID := "other_stop"

	mockTrip := gtfs.Trip{
		ID:    gtfs.TripID{ID: tripID},
		Delay: &delayDuration,
		StopTimeUpdates: []gtfs.StopTimeUpdate{
			{
				StopID:  &otherStopID,
				Arrival: &gtfs.StopTimeEvent{Time: &futureTime},
			},
		},
	}

	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{mockTrip})

	scheduledTime := time.Now()
	predArrival, predDeparture, predicted, _ := api.getPredictedTimes(context.Background(), tripID, "test_stop", targetStopSequence, scheduledTimes{arrival: scheduledTime, departure: scheduledTime}, predictionClock{})

	expectedTime := scheduledTime.Add(delayDuration)
	assert.True(t, predicted, "Should be predicted when trip-level delay is available")
	assert.Equal(t, expectedTime, predArrival, "Arrival time should include 300s trip-level delay")
	assert.Equal(t, expectedTime, predDeparture, "Departure time should include 300s trip-level delay")
}

// TestGetPredictedTimes_DelayVariants tables getPredictedTimes' delay-only-STU
// and trip-level-Delay fallback paths, including cases whose delay magnitude
// exceeds the ±1h window that Java's GtfsRealtimeSource.java:811-821 rejects
// at RT ingest (strict > 3600s). getPredictedTimes itself applies no such cap
// -- whatever delay survives ingest is added to the scheduled time -- so every
// case here must produce scheduled + delay for both arrival and departure.
func TestGetPredictedTimes_DelayVariants(t *testing.T) {
	stopIDStr := "target_stop"
	seq := uint32(3)
	stopSeqInt := int64(seq)

	stuDelay := func(d time.Duration) []gtfs.StopTimeUpdate {
		return []gtfs.StopTimeUpdate{{
			StopID:       &stopIDStr,
			StopSequence: &seq,
			Arrival:      &gtfs.StopTimeEvent{Delay: &d},
			Departure:    &gtfs.StopTimeEvent{Delay: &d},
		}}
	}

	cases := []struct {
		name            string
		tripID          string
		lookupStopID    string
		lookupStopSeq   int64
		delay           time.Duration
		stopTimeUpdates []gtfs.StopTimeUpdate
		tripLevelDelay  *time.Duration
	}{
		{
			name:            "delay-only STU (no absolute time) is accepted",
			tripID:          "delay_only_stus_trip",
			lookupStopID:    stopIDStr,
			lookupStopSeq:   stopSeqInt,
			delay:           120 * time.Second,
			stopTimeUpdates: stuDelay(120 * time.Second),
		},
		{
			name:           "trip-level Delay with no STUs is accepted",
			tripID:         "trip_level_delay_no_stus",
			lookupStopID:   "any_stop",
			lookupStopSeq:  5,
			delay:          240 * time.Second,
			tripLevelDelay: ptrDuration(240 * time.Second),
		},
		{
			// Java applies the deviation unconditionally in
			// setPredictedTimesFromScheduleDeviation; the ±1h filter lives
			// at RT ingestion, not at prediction emission. A rider must see
			// a genuinely-late bus as late.
			name:           "trip-level Delay > +1h still emits (no prediction-time cap)",
			tripID:         "very_late_trip_level",
			lookupStopID:   "any_stop",
			lookupStopSeq:  5,
			delay:          70 * time.Minute,
			tripLevelDelay: ptrDuration(70 * time.Minute),
		},
		{
			name:            "per-STU Delay > +1h still emits (no prediction-time cap)",
			tripID:          "very_late_stu_delay",
			lookupStopID:    stopIDStr,
			lookupStopSeq:   stopSeqInt,
			delay:           90 * time.Minute,
			stopTimeUpdates: stuDelay(90 * time.Minute),
		},
		{
			name:           "exactly +1h delay still emits (strict >)",
			tripID:         "boundary_positive_1h",
			lookupStopID:   "any_stop",
			lookupStopSeq:  5,
			delay:          60 * time.Minute,
			tripLevelDelay: ptrDuration(60 * time.Minute),
		},
		{
			name:           "exactly -1h delay still emits (strict >)",
			tripID:         "boundary_negative_1h",
			lookupStopID:   "any_stop",
			lookupStopSeq:  5,
			delay:          -60 * time.Minute,
			tripLevelDelay: ptrDuration(-60 * time.Minute),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			mockTrip := gtfs.Trip{
				ID:              gtfs.TripID{ID: tc.tripID},
				Delay:           tc.tripLevelDelay,
				StopTimeUpdates: tc.stopTimeUpdates,
			}
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{mockTrip})

			scheduledTime := time.Now()
			predArrival, predDeparture, predicted, _ := api.getPredictedTimes(
				context.Background(),
				tc.tripID, tc.lookupStopID, tc.lookupStopSeq, scheduledTimes{arrival: scheduledTime, departure: scheduledTime}, predictionClock{},
			)

			expected := scheduledTime.Add(tc.delay)
			assert.True(t, predicted, "predicted flag must be true")
			assert.Equal(t, expected, predArrival, "arrival must be scheduled + delay")
			assert.Equal(t, expected, predDeparture, "departure must be scheduled + delay")
		})
	}
}

func ptrDuration(d time.Duration) *time.Duration { return &d }

// Feeds that model dwell report a different Arrival and Departure deviation for
// the same stop. Both sides must reach the response as the feed gave them --
// regardless of the scheduled dwell, and regardless of what earlier stops the
// same TripUpdate carries.
func TestGetPredictedTimes_UnequalArrivalAndDepartureDeviation(t *testing.T) {
	targetStopID := "target_stop"
	priorStopID := "prior_stop"
	targetSeq := uint32(5)
	priorSeq := uint32(1)

	scheduledArrival := time.Date(2025, 3, 14, 12, 0, 0, 0, time.UTC)

	targetUpdate := func(arrivalDelay, departureDelay time.Duration) gtfs.StopTimeUpdate {
		return gtfs.StopTimeUpdate{
			StopID:       &targetStopID,
			StopSequence: &targetSeq,
			Arrival:      &gtfs.StopTimeEvent{Delay: ptrDuration(arrivalDelay)},
			Departure:    &gtfs.StopTimeEvent{Delay: ptrDuration(departureDelay)},
		}
	}

	priorUpdate := func(delay time.Duration) gtfs.StopTimeUpdate {
		return gtfs.StopTimeUpdate{
			StopID:       &priorStopID,
			StopSequence: &priorSeq,
			Departure:    &gtfs.StopTimeEvent{Delay: ptrDuration(delay)},
		}
	}

	cases := []struct {
		name               string
		tripID             string
		scheduledDwell     time.Duration
		stopTimeUpdates    []gtfs.StopTimeUpdate
		expectedArrivalOff time.Duration
		expectedDepartOff  time.Duration
	}{
		{
			name:               "on-time arrival, late departure, no earlier stops",
			tripID:             "dwell_no_prior",
			stopTimeUpdates:    []gtfs.StopTimeUpdate{targetUpdate(0, 5*time.Minute)},
			expectedArrivalOff: 0,
			expectedDepartOff:  5 * time.Minute,
		},
		{
			// The earlier stop's delay is deliberately equal to the target's
			// departure delay: that collision used to suppress the departure side.
			name:               "earlier stop shares the target's departure delay",
			tripID:             "dwell_colliding_prior",
			stopTimeUpdates:    []gtfs.StopTimeUpdate{priorUpdate(5 * time.Minute), targetUpdate(0, 5*time.Minute)},
			expectedArrivalOff: 0,
			expectedDepartOff:  5 * time.Minute,
		},
		{
			name:               "earlier stop delay unrelated to either side",
			tripID:             "dwell_unrelated_prior",
			stopTimeUpdates:    []gtfs.StopTimeUpdate{priorUpdate(90 * time.Second), targetUpdate(time.Minute, 4*time.Minute)},
			expectedArrivalOff: time.Minute,
			expectedDepartOff:  4 * time.Minute,
		},
		{
			name:               "late arrival, partially recovered departure",
			tripID:             "dwell_recovering",
			scheduledDwell:     3 * time.Minute,
			stopTimeUpdates:    []gtfs.StopTimeUpdate{targetUpdate(6*time.Minute, 4*time.Minute)},
			expectedArrivalOff: 6 * time.Minute,
			expectedDepartOff:  4 * time.Minute,
		},
		{
			// The feed contradicts itself here: departure lands before arrival.
			// A departure the feed actually sent passes through. Dwell slack
			// applies only when the departure is synthesized.
			name:               "contradictory feed passes through unchanged",
			tripID:             "dwell_contradictory",
			stopTimeUpdates:    []gtfs.StopTimeUpdate{targetUpdate(6*time.Minute, 30*time.Second)},
			expectedArrivalOff: 6 * time.Minute,
			expectedDepartOff:  30 * time.Second,
		},
		{
			name:               "scheduled dwell keeps each side independent",
			tripID:             "dwell_scheduled_slack",
			scheduledDwell:     2 * time.Minute,
			stopTimeUpdates:    []gtfs.StopTimeUpdate{targetUpdate(0, 5*time.Minute)},
			expectedArrivalOff: 0,
			expectedDepartOff:  5 * time.Minute,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:              gtfs.TripID{ID: tc.tripID},
				StopTimeUpdates: tc.stopTimeUpdates,
			}})

			scheduledDeparture := scheduledArrival.Add(tc.scheduledDwell)
			predArrival, predDeparture, predicted, _ := api.getPredictedTimes(
				context.Background(),
				tc.tripID, targetStopID, int64(targetSeq), scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{},
			)

			assert.True(t, predicted, "predicted flag must be true")
			assert.Equal(t, scheduledArrival.Add(tc.expectedArrivalOff), predArrival,
				"arrival must use the feed's Arrival.Delay")
			assert.Equal(t, scheduledDeparture.Add(tc.expectedDepartOff), predDeparture,
				"departure must use the feed's Departure.Delay")
		})
	}
}

// Dwell absorbs lateness only when Java has no timepoint record for the stop:
// a prior-stop delay across two or more updates, a trip delay with no updates,
// or a trip delay whose stop is after the earliest of two or more updates.
// An arrival-only update, a single update, and a trip delay for a stop before
// the earliest update keep the full delay on the departure. A query time past
// the scheduled departure keeps the full delay, and a query time inside the
// dwell spends only the slack that is left.
func TestGetPredictedTimes_DwellSlack(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	scheduledArrival := time.Date(2025, 3, 14, 12, 0, 0, 0, time.UTC)
	targetStop := "layover_stop"
	targetSeq := uint32(4)
	priorStop := "prior_stop"
	priorSeq := uint32(1)

	cases := []struct {
		name          string
		kind          string
		dwell         time.Duration
		delay         time.Duration
		queryTime     time.Time
		wantArrival   time.Duration
		wantDeparture time.Duration
	}{
		{
			name:          "trip delay fully absorbed by dwell",
			kind:          "trip",
			dwell:         5 * time.Minute,
			delay:         2 * time.Minute,
			wantArrival:   2 * time.Minute,
			wantDeparture: 0,
		},
		{
			name:          "trip delay larger than dwell leaves a remainder",
			kind:          "trip",
			dwell:         5 * time.Minute,
			delay:         8 * time.Minute,
			wantArrival:   8 * time.Minute,
			wantDeparture: 3 * time.Minute,
		},
		{
			name:          "early trip delay is not spent against dwell",
			kind:          "trip",
			dwell:         5 * time.Minute,
			delay:         -2 * time.Minute,
			wantArrival:   -2 * time.Minute,
			wantDeparture: -2 * time.Minute,
		},
		{
			name:          "negative scheduled dwell does not increase the delay",
			kind:          "trip",
			dwell:         -time.Minute,
			delay:         4 * time.Minute,
			wantArrival:   4 * time.Minute,
			wantDeparture: 4 * time.Minute,
		},
		{
			name:          "arrival-only delay keeps the full delay on departure",
			kind:          "arrival",
			dwell:         6 * time.Minute,
			delay:         3 * time.Minute,
			wantArrival:   3 * time.Minute,
			wantDeparture: 3 * time.Minute,
		},
		{
			name:          "arrival-only delay larger than dwell still keeps the full delay",
			kind:          "arrival",
			dwell:         6 * time.Minute,
			delay:         10 * time.Minute,
			wantArrival:   10 * time.Minute,
			wantDeparture: 10 * time.Minute,
		},
		{
			name:          "single prior update keeps the full delay",
			kind:          "prior",
			dwell:         4 * time.Minute,
			delay:         9 * time.Minute,
			wantArrival:   9 * time.Minute,
			wantDeparture: 9 * time.Minute,
		},
		{
			name:          "prior delay across two updates is absorbed by dwell",
			kind:          "prior-two",
			dwell:         4 * time.Minute,
			delay:         9 * time.Minute,
			wantArrival:   9 * time.Minute,
			wantDeparture: 5 * time.Minute,
		},
		{
			name:          "trip delay with a later update keeps the full delay",
			kind:          "trip-with-later-stu",
			dwell:         5 * time.Minute,
			delay:         8 * time.Minute,
			wantArrival:   8 * time.Minute,
			wantDeparture: 8 * time.Minute,
		},
		{
			name:          "trip delay with two later updates keeps the full delay",
			kind:          "trip-with-two-later-stus",
			dwell:         5 * time.Minute,
			delay:         8 * time.Minute,
			wantArrival:   8 * time.Minute,
			wantDeparture: 8 * time.Minute,
		},
		{
			name:          "feed-supplied departure is not rewritten",
			kind:          "departure",
			dwell:         5 * time.Minute,
			delay:         7 * time.Minute,
			wantArrival:   7 * time.Minute,
			wantDeparture: 7 * time.Minute,
		},
		{
			name:          "request after the vehicle has left keeps the full delay",
			kind:          "trip",
			dwell:         5 * time.Minute,
			delay:         4 * time.Minute,
			queryTime:     scheduledArrival.Add(10 * time.Minute),
			wantArrival:   4 * time.Minute,
			wantDeparture: 4 * time.Minute,
		},
		{
			name:          "request during the layover keeps the remaining slack",
			kind:          "trip",
			dwell:         5 * time.Minute,
			delay:         4 * time.Minute,
			queryTime:     scheduledArrival.Add(7 * time.Minute),
			wantArrival:   4 * time.Minute,
			wantDeparture: 2 * time.Minute,
		},
		{
			name:          "trip delay after the earliest updates is absorbed by dwell",
			kind:          "trip-with-earlier-stus",
			dwell:         4 * time.Minute,
			delay:         9 * time.Minute,
			wantArrival:   9 * time.Minute,
			wantDeparture: 5 * time.Minute,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)

			delay := tc.delay
			var updates []gtfs.StopTimeUpdate
			var tripDelay *time.Duration
			switch tc.kind {
			case "trip":
				tripDelay = &delay
			case "arrival":
				updates = []gtfs.StopTimeUpdate{{
					StopID:       &targetStop,
					StopSequence: &targetSeq,
					Arrival:      &gtfs.StopTimeEvent{Delay: &delay},
				}}
			case "departure":
				updates = []gtfs.StopTimeUpdate{{
					StopID:       &targetStop,
					StopSequence: &targetSeq,
					Departure:    &gtfs.StopTimeEvent{Delay: &delay},
				}}
			case "prior":
				updates = []gtfs.StopTimeUpdate{{
					StopID:       &priorStop,
					StopSequence: &priorSeq,
					Departure:    &gtfs.StopTimeEvent{Delay: &delay},
				}}
			case "prior-two":
				earlierStop := "earlier_stop"
				earlierSeq := uint32(1)
				closerSeq := uint32(2)
				earlierDelay := time.Minute
				updates = []gtfs.StopTimeUpdate{
					{
						StopID:       &earlierStop,
						StopSequence: &earlierSeq,
						Departure:    &gtfs.StopTimeEvent{Delay: &earlierDelay},
					},
					{
						StopID:       &priorStop,
						StopSequence: &closerSeq,
						Departure:    &gtfs.StopTimeEvent{Delay: &delay},
					},
				}
			case "trip-with-later-stu":
				tripDelay = &delay
				laterStop := "later_stop"
				laterSeq := uint32(8)
				laterTime := scheduledArrival.Add(time.Hour)
				updates = []gtfs.StopTimeUpdate{{
					StopID:       &laterStop,
					StopSequence: &laterSeq,
					Arrival:      &gtfs.StopTimeEvent{Time: &laterTime},
				}}
			case "trip-with-two-later-stus":
				tripDelay = &delay
				laterStop := "later_stop"
				laterSeq := uint32(8)
				lastStop := "last_stop"
				lastSeq := uint32(9)
				laterTime := scheduledArrival.Add(time.Hour)
				updates = []gtfs.StopTimeUpdate{
					{
						StopID:       &laterStop,
						StopSequence: &laterSeq,
						Arrival:      &gtfs.StopTimeEvent{Time: &laterTime},
					},
					{
						StopID:       &lastStop,
						StopSequence: &lastSeq,
						Arrival:      &gtfs.StopTimeEvent{Time: &laterTime},
					},
				}
			case "trip-with-earlier-stus":
				tripDelay = &delay
				earlierStop := "earlier_stop"
				earlierSeq := uint32(1)
				closerSeq := uint32(2)
				updates = []gtfs.StopTimeUpdate{
					{
						StopID:       &earlierStop,
						StopSequence: &earlierSeq,
						Departure:    &gtfs.StopTimeEvent{Delay: &delay},
					},
					{
						StopID:       &priorStop,
						StopSequence: &closerSeq,
						Departure:    &gtfs.StopTimeEvent{Delay: &delay},
					},
				}
			default:
				t.Fatalf("unknown kind %q", tc.kind)
			}

			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:              gtfs.TripID{ID: "dwell-" + tc.kind},
				Delay:           tripDelay,
				StopTimeUpdates: updates,
			}})

			scheduledDeparture := scheduledArrival.Add(tc.dwell)
			predArrival, predDeparture, predicted, _ := api.getPredictedTimes(
				context.Background(),
				"dwell-"+tc.kind, targetStop, int64(targetSeq), scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{queryTime: tc.queryTime},
			)

			assert.True(t, predicted)
			assert.Equal(t, scheduledArrival.Add(tc.wantArrival), predArrival)
			assert.Equal(t, scheduledDeparture.Add(tc.wantDeparture), predDeparture)
		})
	}
}

// TestDwellSlack_QueryTimeReachesHandlers verifies that the request time
// reaches getPredictedTimes on both arrival endpoints. A +4 minute trip delay
// and a 08:00-08:05 dwell leave the departure at 08:07 for a request at
// 08:07, and at 08:09 once the request is past the dwell. Dropping the query
// time would absorb the whole delay and report 08:05 for both.
func TestDwellSlack_QueryTimeReachesHandlers(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(time.Date(2010, 1, 1, 8, 10, 0, 0, time.UTC)))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	_, combinedStopID, tripID, _ := setupDelayPropTestData(t, api, 1)
	delay := 4 * time.Minute
	api.GtfsManager.MockAddTripUpdate(tripID, &delay, nil)

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	during := time.Date(2010, 1, 1, 8, 7, 0, int(900*time.Millisecond), time.UTC)
	after := time.Date(2010, 1, 1, 8, 10, 0, 0, time.UTC)
	combinedTripID := utils.FormCombinedID("dp-agency", tripID)

	singular := func(at time.Time) models.ArrivalAndDeparture {
		t.Helper()
		endpoint := fmt.Sprintf(
			"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=1&time=%d",
			combinedStopID, combinedTripID, serviceMidnight.UnixMilli(), at.UnixMilli(),
		)
		resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return model.Data.Entry
	}

	duringEntry := singular(during)
	assert.Equal(t, serviceMidnight.Add(8*time.Hour+7*time.Minute).UnixMilli(), duringEntry.PredictedDepartureTime.UnixMilli(),
		"milliseconds inside the dwell must not change the departure")
	afterEntry := singular(after)
	assert.Equal(t, serviceMidnight.Add(8*time.Hour+9*time.Minute).UnixMilli(), afterEntry.PredictedDepartureTime.UnixMilli())

	pluralURL := fmt.Sprintf(
		"/api/where/arrivals-and-departures-for-stop/%s.json?key=TEST&time=%d",
		combinedStopID, after.UnixMilli(),
	)
	resp, plural := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, pluralURL)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	arrival := findArrivalForTrip(t, plural.Data.Entry.ArrivalsAndDepartures, combinedTripID)
	assert.Equal(t, serviceMidnight.Add(8*time.Hour+9*time.Minute).UnixMilli(), arrival.PredictedDepartureTime.UnixMilli())

	duringURL := fmt.Sprintf(
		"/api/where/arrivals-and-departures-for-stop/%s.json?key=TEST&time=%d",
		combinedStopID, during.UnixMilli(),
	)
	duringResp, duringPlural := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, duringURL)
	require.Equal(t, http.StatusOK, duringResp.StatusCode)
	duringArrival := findArrivalForTrip(t, duringPlural.Data.Entry.ArrivalsAndDepartures, combinedTripID)
	assert.Equal(t, serviceMidnight.Add(8*time.Hour+7*time.Minute).UnixMilli(), duringArrival.PredictedDepartureTime.UnixMilli(),
		"the plural handler must use the request time, not the clock")
}

// TestDwellSlack_StopIDOnlyUpdatesUseUniqueSequence verifies that a stop-time
// update with a stop id and no sequence counts toward the earliest update
// when that stop is visited once. A stop visited twice stays unresolved, so
// the trip delay is not absorbed.
func TestDwellSlack_StopIDOnlyUpdatesUseUniqueSequence(t *testing.T) {
	scheduledArrival := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	scheduledDeparture := scheduledArrival.Add(5 * time.Minute)
	delay := 9 * time.Minute

	tests := []struct {
		name              string
		repeated          bool
		withTripDelay     bool
		wantPredicted     bool
		wantDeparture     time.Duration
		wantScheduleReads int64
	}{
		// 14 queries are the vehicle-record lookup. Resolving a stop id adds
		// one GetStopTimesForTrip, and a trip with no delay does not.
		{name: "unique earlier stops absorb", withTripDelay: true, wantPredicted: true, wantDeparture: 4 * time.Minute, wantScheduleReads: 15},
		{name: "a repeated stop stays unresolved", repeated: true, withTripDelay: true, wantPredicted: true, wantDeparture: 9 * time.Minute, wantScheduleReads: 15},
		{name: "no trip delay skips the schedule read", wantScheduleReads: 14},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			_, _, tripID, _ := setupDelayPropTestData(t, api, 4)
			ctx := context.Background()
			q := api.GtfsManager.GtfsDB.Queries
			addStop := func(id string, seq int64) {
				t.Helper()
				_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
					ID: id, Name: nulls.String(id), Lat: 47.0, Lon: -122.0,
				})
				require.NoError(t, err)
				_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
					TripID: tripID, StopID: id, StopSequence: seq,
					ArrivalTime:   int64(6 * time.Hour),
					DepartureTime: int64(6*time.Hour + time.Minute),
				})
				require.NoError(t, err)
			}

			var updates []gtfs.StopTimeUpdate
			if tc.repeated {
				loopStop := "dp-loop"
				addStop(loopStop, 1)
				_, err := q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
					TripID: tripID, StopID: loopStop, StopSequence: 3,
					ArrivalTime:   int64(7 * time.Hour),
					DepartureTime: int64(7*time.Hour + time.Minute),
				})
				require.NoError(t, err)
				updates = []gtfs.StopTimeUpdate{
					{StopID: &loopStop, Departure: &gtfs.StopTimeEvent{Delay: &delay}},
					{StopID: &loopStop, Departure: &gtfs.StopTimeEvent{Delay: &delay}},
				}
			} else {
				earlyA := "dp-early-a"
				earlyB := "dp-early-b"
				addStop(earlyA, 1)
				addStop(earlyB, 2)
				updates = []gtfs.StopTimeUpdate{
					{StopID: &earlyA, Departure: &gtfs.StopTimeEvent{Delay: &delay}},
					{StopID: &earlyB, Departure: &gtfs.StopTimeEvent{Delay: &delay}},
				}
			}
			var tripDelay *time.Duration
			if tc.withTripDelay {
				tripDelay = &delay
			}
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:              runTripID(tripID, time.Time{}),
				Delay:           tripDelay,
				StopTimeUpdates: updates,
			}})

			counter := swapInQueryCounter(t, api)
			_, predDeparture, predicted, _ := api.getPredictedTimes(
				ctx, tripID, "dp-stop", 4, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{},
			)
			assert.Equal(t, tc.wantScheduleReads, counter.count.Load())
			assert.Equal(t, tc.wantPredicted, predicted)
			if tc.wantPredicted {
				assert.Equal(t, scheduledDeparture.Add(tc.wantDeparture), predDeparture)
			}
		})
	}
}

// TestDwellSlack_StopIDOnlyPriorDelayBeatsTripDelay verifies that a prior
// stop named only by stop id supplies its own delay. A 4 minute trip delay
// would be absorbed by the 5 minute dwell. The closer prior stop is 9
// minutes late, so the arrival stays 9 minutes late and the departure 4.
func TestDwellSlack_StopIDOnlyPriorDelayBeatsTripDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	_, _, tripID, _ := setupDelayPropTestData(t, api, 4)
	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries
	addStop := func(id string, seq int64) {
		t.Helper()
		_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: id, Name: nulls.String(id), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: id, StopSequence: seq,
			ArrivalTime:   int64(6 * time.Hour),
			DepartureTime: int64(6*time.Hour + time.Minute),
		})
		require.NoError(t, err)
	}
	far, near := "dp-far", "dp-near"
	addStop(far, 1)
	addStop(near, 2)

	tripDelay := 4 * time.Minute
	farDelay := time.Minute
	nearDelay := 9 * time.Minute
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:    runTripID(tripID, time.Time{}),
		Delay: &tripDelay,
		StopTimeUpdates: []gtfs.StopTimeUpdate{
			{StopID: &far, Departure: &gtfs.StopTimeEvent{Delay: &farDelay}},
			{StopID: &near, Departure: &gtfs.StopTimeEvent{Delay: &nearDelay}},
		},
	}})

	scheduledArrival := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	scheduledDeparture := scheduledArrival.Add(5 * time.Minute)
	query := time.Date(2010, 1, 1, 7, 50, 0, 0, time.UTC)
	arrival, departure, predicted, _ := api.getPredictedTimes(
		ctx, tripID, "dp-stop", 4, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{queryTime: query},
	)
	require.True(t, predicted)
	assert.Equal(t, scheduledArrival.Add(9*time.Minute), arrival)
	assert.Equal(t, scheduledDeparture.Add(4*time.Minute), departure)
}

// TestDwellSlack_StopIDOnlyPriorTimeBeatsTripDelay covers a prior update that
// names its stop but sends a predicted time instead of a delay. The delay is
// that time minus the stop's scheduled time. An update with neither leaves
// the trip delay in place.
func TestDwellSlack_StopIDOnlyPriorTimeBeatsTripDelay(t *testing.T) {
	tests := []struct {
		name          string
		kind          string
		wantArrival   time.Duration
		wantDeparture time.Duration
	}{
		{name: "departure time", kind: "departure-time", wantArrival: 9 * time.Minute, wantDeparture: 4 * time.Minute},
		{name: "arrival time", kind: "arrival-time", wantArrival: 9 * time.Minute, wantDeparture: 4 * time.Minute},
		{name: "no time", kind: "no-time", wantArrival: 4 * time.Minute, wantDeparture: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			_, _, tripID, _ := setupDelayPropTestData(t, api, 4)
			ctx := context.Background()
			q := api.GtfsManager.GtfsDB.Queries
			addStop := func(id string, seq int64) {
				t.Helper()
				_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
					ID: id, Name: nulls.String(id), Lat: 47.0, Lon: -122.0,
				})
				require.NoError(t, err)
				_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
					TripID: tripID, StopID: id, StopSequence: seq,
					ArrivalTime:   int64(6 * time.Hour),
					DepartureTime: int64(6*time.Hour + time.Minute),
				})
				require.NoError(t, err)
			}
			far, near := "dp-far", "dp-near"
			addStop(far, 1)
			addStop(near, 2)

			var updates []gtfs.StopTimeUpdate
			switch tc.kind {
			case "departure-time":
				late := time.Date(2010, 1, 1, 6, 10, 0, 0, time.UTC)
				updates = []gtfs.StopTimeUpdate{
					{StopID: &far, Departure: &gtfs.StopTimeEvent{Time: &late}},
					{StopID: &near, Departure: &gtfs.StopTimeEvent{Time: &late}},
				}
			case "arrival-time":
				late := time.Date(2010, 1, 1, 6, 9, 0, 0, time.UTC)
				updates = []gtfs.StopTimeUpdate{
					{StopID: &far, Arrival: &gtfs.StopTimeEvent{Time: &late}},
					{StopID: &near, Arrival: &gtfs.StopTimeEvent{Time: &late}},
				}
			default:
				updates = []gtfs.StopTimeUpdate{
					{StopID: &far, Departure: &gtfs.StopTimeEvent{}},
					{StopID: &near, Departure: &gtfs.StopTimeEvent{}},
				}
			}
			tripDelay := 4 * time.Minute
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:              runTripID(tripID, predictionServiceDate),
				Delay:           &tripDelay,
				StopTimeUpdates: updates,
			}})

			scheduledArrival := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
			scheduledDeparture := scheduledArrival.Add(5 * time.Minute)
			query := time.Date(2010, 1, 1, 7, 50, 0, 0, time.UTC)
			arrival, departure, predicted, _ := api.getPredictedTimes(
				ctx, tripID, "dp-stop", 4, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture},
				predictionClock{queryTime: query, serviceDate: predictionServiceDate},
			)
			require.True(t, predicted)
			assert.Equal(t, scheduledArrival.Add(tc.wantArrival), arrival)
			assert.Equal(t, scheduledDeparture.Add(tc.wantDeparture), departure)
		})
	}
}

// A predicted Time is measured from the offset base, which is an hour away
// from local midnight on a daylight-saving transition.
func TestDwellSlack_TimeOnlyDelayUsesOffsetBaseOnDST(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		date servicedate.Date
	}{
		{name: "spring forward", date: servicedate.New(2026, time.March, 8)},
		{name: "fall back", date: servicedate.New(2026, time.November, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			_, _, tripID, _ := setupDelayPropTestData(t, api, 4)
			ctx := context.Background()
			q := api.GtfsManager.GtfsDB.Queries
			addStop := func(id string, seq int64) {
				t.Helper()
				_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
					ID: id, Name: nulls.String(id), Lat: 47.0, Lon: -122.0,
				})
				require.NoError(t, err)
				_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
					TripID: tripID, StopID: id, StopSequence: seq,
					ArrivalTime:   int64(6 * time.Hour),
					DepartureTime: int64(6*time.Hour + time.Minute),
				})
				require.NoError(t, err)
			}
			far, near := "dp-far", "dp-near"
			addStop(far, 1)
			addStop(near, 2)

			serviceDate := tc.date.Midnight(losAngeles)
			late := servicedate.OffsetBase(serviceDate).Add(6*time.Hour + time.Minute + 9*time.Minute)
			tripDelay := 4 * time.Minute
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:    runTripID(tripID, serviceDate),
				Delay: &tripDelay,
				StopTimeUpdates: []gtfs.StopTimeUpdate{
					{StopID: &far, Departure: &gtfs.StopTimeEvent{Time: &late}},
					{StopID: &near, Departure: &gtfs.StopTimeEvent{Time: &late}},
				},
			}})

			scheduledArrival := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
			scheduledDeparture := scheduledArrival.Add(5 * time.Minute)
			query := time.Date(2010, 1, 1, 7, 50, 0, 0, time.UTC)
			arrival, departure, predicted, _ := api.getPredictedTimes(
				ctx, tripID, "dp-stop", 4, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture},
				predictionClock{queryTime: query, serviceDate: serviceDate, dwellOnly: true},
			)
			require.True(t, predicted)
			assert.Equal(t, scheduledArrival.Add(9*time.Minute), arrival)
			assert.Equal(t, scheduledDeparture.Add(4*time.Minute), departure)
		})
	}
}

// A target stop that already has an arrival does not read the prior delay,
// so a prior predicted Time must not load the trip's stop times.
func TestDwellSlack_TargetArrivalSkipsPriorScheduleRead(t *testing.T) {
	scheduledArrival := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	scheduledDeparture := scheduledArrival.Add(5 * time.Minute)
	targetDelay := 2 * time.Minute
	counts := map[string]int64{}

	for _, kind := range []string{"delay", "time"} {
		t.Run(kind, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()

			_, _, tripID, _ := setupDelayPropTestData(t, api, 4)
			ctx := context.Background()
			q := api.GtfsManager.GtfsDB.Queries
			prior := "dp-prior"
			_, err := q.CreateStop(ctx, gtfsdb.CreateStopParams{
				ID: prior, Name: nulls.String(prior), Lat: 47.0, Lon: -122.0,
			})
			require.NoError(t, err)
			_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
				TripID: tripID, StopID: prior, StopSequence: 2,
				ArrivalTime:   int64(6 * time.Hour),
				DepartureTime: int64(6*time.Hour + time.Minute),
			})
			require.NoError(t, err)

			seq2, seq4 := uint32(2), uint32(4)
			targetStop := "dp-stop"
			var priorEvent *gtfs.StopTimeEvent
			if kind == "delay" {
				delay := 9 * time.Minute
				priorEvent = &gtfs.StopTimeEvent{Delay: &delay}
			} else {
				late := time.Date(2010, 1, 1, 6, 10, 0, 0, time.UTC)
				priorEvent = &gtfs.StopTimeEvent{Time: &late}
			}
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID: runTripID(tripID, predictionServiceDate),
				StopTimeUpdates: []gtfs.StopTimeUpdate{
					{StopID: &prior, StopSequence: &seq2, Departure: priorEvent},
					{StopID: &targetStop, StopSequence: &seq4, Arrival: &gtfs.StopTimeEvent{Delay: &targetDelay}},
				},
			}})

			counter := swapInQueryCounter(t, api)
			arrival, departure, predicted, _ := api.getPredictedTimes(
				ctx, tripID, targetStop, 4, scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture},
				predictionClock{serviceDate: predictionServiceDate},
			)
			counts[kind] = counter.count.Load()
			require.True(t, predicted)
			assert.Equal(t, scheduledArrival.Add(targetDelay), arrival)
			assert.Equal(t, scheduledDeparture.Add(targetDelay), departure)
		})
	}
	assert.Equal(t, counts["delay"], counts["time"], "a prior predicted time must not add a schedule read")
}

// An absolute Arrival.Time and Departure.Time pair goes down the same path as
// delays, so the two sides must stay independent there too.
func TestGetPredictedTimes_UnequalAbsoluteTimes(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := "absolute_target_stop"
	seq := uint32(4)
	tripID := "absolute_times_trip"

	scheduledArrival := time.Date(2025, 3, 14, 8, 30, 0, 0, time.UTC)
	scheduledDeparture := scheduledArrival

	predictedArrival := scheduledArrival
	predictedDeparture := scheduledDeparture.Add(3 * time.Minute)

	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID: gtfs.TripID{ID: tripID},
		StopTimeUpdates: []gtfs.StopTimeUpdate{{
			StopID:       &stopID,
			StopSequence: &seq,
			Arrival:      &gtfs.StopTimeEvent{Time: &predictedArrival},
			Departure:    &gtfs.StopTimeEvent{Time: &predictedDeparture},
		}},
	}})

	arrival, departure, predicted, _ := api.getPredictedTimes(
		context.Background(),
		tripID, stopID, int64(seq), scheduledTimes{arrival: scheduledArrival, departure: scheduledDeparture}, predictionClock{},
	)

	assert.True(t, predicted, "predicted flag must be true")
	assert.Equal(t, predictedArrival, arrival, "arrival must match the feed's Arrival.Time")
	assert.Equal(t, predictedDeparture, departure, "departure must match the feed's Departure.Time")
}

func TestArrivalAndDepartureForStop_PositiveUTCOffset_ServiceDateRegression(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "BerlinAgency"
		routeID   = "BerlinRoute"
		tripID    = "BerlinTrip"
		stopID    = "BerlinStop"
		serviceID = "BerlinService"
		timezone  = "Europe/Berlin"
	)

	loc, err := time.LoadLocation(timezone)
	require.NoError(t, err)

	_, err = queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Berlin Transit", Url: "https://example.com", Timezone: timezone,
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Lat: 52.52, Lon: 13.405,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:     serviceID,
		Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1,
		Saturday: 0, Sunday: 0,
		StartDate: "20250101", EndDate: "20251231",
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
	})
	require.NoError(t, err)

	arrivalNs := int64(8 * time.Hour)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime: arrivalNs, DepartureTime: arrivalNs,
	})
	require.NoError(t, err)

	midnightJan15CET := time.Date(2025, 1, 15, 0, 0, 0, 0, loc)
	require.Equal(t, 14, midnightJan15CET.UTC().Day(), "precondition: UTC day should be 14")
	require.Equal(t, 15, midnightJan15CET.Day(), "precondition: CET day should be 15")

	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=test&tripId=%s&serviceDate=%d&stopSequence=1",
		combinedStopID,
		utils.FormCombinedID(agencyID, tripID),
		midnightJan15CET.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	expectedArrival := midnightJan15CET.Add(time.Duration(arrivalNs))
	assert.Equal(t, expectedArrival, model.Data.Entry.ScheduledArrivalTime.In(loc),
		"scheduledArrivalTime should use local date (Jan 15), not UTC date (Jan 14); "+
			"difference of 86400000ms indicates the timezone bug")
}

// TestFindStopTimeForTripStop exercises findStopTimeForTripStop and its two
// resolvers directly against a plain []gtfsdb.StopTime, with no HTTP or DB
// fixture needed since the function is pure. The fixture is one trip with a
// loop (stop "A" visited at positions 0 and 4) so exact-match, drift
// tolerance, tie-breaking, clamping, and the not-set (nil/negative)
// stopSequence fallback to closest-by-time can all be pinned down as rows
// in one table rather than six near-identical end-to-end tests.
func TestFindStopTimeForTripStop(t *testing.T) {
	stopTimes := []gtfsdb.StopTime{
		{StopID: "A", StopSequence: 1, ArrivalTime: int64(8 * time.Hour), DepartureTime: int64(8 * time.Hour)},
		{StopID: "B", StopSequence: 2, ArrivalTime: int64(8*time.Hour + 5*time.Minute), DepartureTime: int64(8*time.Hour + 5*time.Minute)},
		{StopID: "C", StopSequence: 3, ArrivalTime: int64(8*time.Hour + 10*time.Minute), DepartureTime: int64(8*time.Hour + 10*time.Minute)},
		{StopID: "D", StopSequence: 4, ArrivalTime: int64(8*time.Hour + 15*time.Minute), DepartureTime: int64(8*time.Hour + 15*time.Minute)},
		{StopID: "A", StopSequence: 5, ArrivalTime: int64(8*time.Hour + 20*time.Minute), DepartureTime: int64(8*time.Hour + 20*time.Minute)},
	}

	intPtr := func(i int) *int { return &i }

	tests := []struct {
		name         string
		stopCode     string
		requestedIdx *int
		queryOffset  int64
		wantIdx      int
		wantFound    bool
	}{
		{"exact hit", "C", intPtr(2), 0, 2, true},
		{"off-by-one resolves via drift tolerance", "C", intPtr(1), 0, 2, true},
		{"off-by-two resolves via drift tolerance", "D", intPtr(1), 0, 3, true},
		{"one past last index clamps to last position", "A", intPtr(len(stopTimes)), 0, 4, true},
		{"equidistant positions prefer lower index", "A", intPtr(2), 0, 0, true},
		{"negative index falls back to closest-by-time, not position 0", "A", intPtr(-1), int64(8*time.Hour + 18*time.Minute), 4, true},
		{"nil index falls back to closest-by-time", "A", nil, int64(8*time.Hour + 12*time.Minute), 4, true},
		{"stop absent from trip", "Z", intPtr(0), 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, gotIdx, gotFound := findStopTimeForTripStop(stopTimes, tt.stopCode, tt.requestedIdx, tt.queryOffset)
			assert.Equal(t, tt.wantFound, gotFound)
			if tt.wantFound {
				assert.Equal(t, tt.wantIdx, gotIdx)
			}
		})
	}
}

// Regression test for a feed whose stop_sequence starts at 1 rather than 0.
// stopSequence in the request is always a 0-based position, independent of
// the feed's own raw numbering.
func TestArrivalAndDepartureForStopHandler_StopSequenceStartsAtOne(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "OneIndexedAgency"
		routeID   = "OneIndexedRoute"
		tripID    = "OneIndexedTrip"
		serviceID = "OneIndexedService"
		stopAID   = "OneIndexedStopA"
		stopBID   = "OneIndexedStopB"
		stopCID   = "OneIndexedStopC"
	)

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "One-Indexed Transit", Url: "https://example.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)

	for _, sid := range []string{stopAID, stopBID, stopCID} {
		_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: sid, Name: nulls.String(sid), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
	}

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:     serviceID,
		Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
	})
	require.NoError(t, err)

	// Raw GTFS stop_sequence starts at 1, not 0.
	stops := []struct {
		stopID string
		seq    int64
		offset time.Duration
	}{
		{stopAID, 1, 8 * time.Hour},
		{stopBID, 2, 8*time.Hour + 5*time.Minute},
		{stopCID, 3, 8*time.Hour + 10*time.Minute},
	}
	for _, s := range stops {
		_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: s.stopID, StopSequence: s.seq,
			ArrivalTime:   int64(s.offset),
			DepartureTime: int64(s.offset),
		})
		require.NoError(t, err)
	}

	combinedTripID := utils.FormCombinedID(agencyID, tripID)
	serviceDateMs := time.Now().UnixMilli()
	baseEndpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%%s.json?key=TEST&tripId=%s&serviceDate=%d",
		combinedTripID, serviceDateMs,
	)

	// 0-based position 0 -> first stop visited (raw stop_sequence 1), NOT
	// "no stop has raw stop_sequence 0", which is what the old exact-match
	// code would have 404'd on.
	endpoint := fmt.Sprintf(baseEndpoint, utils.FormCombinedID(agencyID, stopAID)) + "&stopSequence=0"
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 0, model.Data.Entry.StopSequence)

	// 0-based position 2 -> third stop visited (raw stop_sequence 3).
	endpoint = fmt.Sprintf(baseEndpoint, utils.FormCombinedID(agencyID, stopCID)) + "&stopSequence=2"
	resp, model = callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 2, model.Data.Entry.StopSequence)
}

// Regression test for the no-stopSequence path on a loop trip: per Java's
// getBlockStopTime (no-stopSequence branch) and the OBA wiki, when multiple
// occurrences of the same stop exist on a trip and no stopSequence is given,
// the server must return the occurrence whose arrival/departure is closest
// to the query time. not simply the first occurrence in the stop list.
func TestArrivalAndDepartureForStopHandler_NoStopSequence_PicksClosestToQueryTime(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "NoSeqLoopAgency"
		routeID   = "NoSeqLoopRoute"
		tripID    = "NoSeqLoopTrip"
		stopID    = "NoSeqLoopStop"
		serviceID = "NoSeqLoopService"
	)

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "No-Sequence Loop Transit", Url: "https://example.com", Timezone: "UTC",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("No-Sequence Loop Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:     serviceID,
		Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
	})
	require.NoError(t, err)

	// First visit at 08:00, second visit at 09:00 , one hour apart, so a
	// query time near either one unambiguously identifies which visit
	// should win.
	firstVisit := int64(8 * time.Hour)
	secondVisit := int64(9 * time.Hour)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime: firstVisit, DepartureTime: firstVisit,
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 8,
		ArrivalTime: secondVisit, DepartureTime: secondVisit,
	})
	require.NoError(t, err)

	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	combinedTripID := utils.FormCombinedID(agencyID, tripID)

	// UTC agency, so serviceMidnight lines up cleanly with UTC midnight.
	serviceMidnight := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)

	baseEndpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
		combinedStopID, combinedTripID, serviceMidnight.UnixMilli(),
	)

	// Query time 08:05 which is closer to the first visit (08:00) than the
	// second (9:00). No stopSequence param at all.
	queryTime1 := serviceMidnight.Add(8*time.Hour + 5*time.Minute)
	endpoint1 := baseEndpoint + fmt.Sprintf("&time=%d", queryTime1.UnixMilli())
	resp1, model1 := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint1)
	require.Equal(t, http.StatusOK, resp1.StatusCode)
	require.Equal(t, http.StatusOK, model1.Code)
	assert.Equal(t, 0, model1.Data.Entry.StopSequence,
		"time near 08:00 should select the first visit (zero-based index 0)")

	// Query time 08:55 which closer to the second visit (9:00) than the
	// first (8:00). Same trip/stop, no stopSequence param.
	queryTime2 := serviceMidnight.Add(8*time.Hour + 55*time.Minute)
	endpoint2 := baseEndpoint + fmt.Sprintf("&time=%d", queryTime2.UnixMilli())
	resp2, model2 := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint2)
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	require.Equal(t, http.StatusOK, model2.Code)
	assert.Equal(t, 1, model2.Data.Entry.StopSequence,
		"time near 09:00 should select the second visit (zero-based position 1)")
}

// TestArrivalAndDepartureForStop_TimeZeroUsesNow verifies that time=0 on the
// singular arrival endpoint is "not supplied". A loop stop is visited at
// 08:00 and 09:00; the clock sits at 08:50, so now selects the 09:00 visit.
// time=0 must select that same visit. An explicit non-zero time still
// selects the 08:00 visit. The plural endpoint keeps time=0 as 1970 and
// therefore returns no arrivals.
func TestArrivalAndDepartureForStop_TimeZeroUsesNow(t *testing.T) {
	when := time.Date(2025, 6, 1, 8, 50, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(when))
	defer api.Shutdown()

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "TimeZeroAgency"
		routeID   = "TimeZeroRoute"
		tripID    = "TimeZeroTrip"
		stopID    = "TimeZeroStop"
		serviceID = "TimeZeroService"
	)

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Time Zero Transit", Url: "https://example.com", Timezone: "UTC",
	})
	require.NoError(t, err)
	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)
	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID: stopID, Name: nulls.String("Time Zero Stop"), Lat: 47.0, Lon: -122.0,
	})
	require.NoError(t, err)
	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:     serviceID,
		Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
	})
	require.NoError(t, err)

	firstVisit := int64(8 * time.Hour)
	secondVisit := int64(9 * time.Hour)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 1,
		ArrivalTime: firstVisit, DepartureTime: firstVisit,
	})
	require.NoError(t, err)
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripID, StopID: stopID, StopSequence: 8,
		ArrivalTime: secondVisit, DepartureTime: secondVisit,
	})
	require.NoError(t, err)

	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	combinedTripID := utils.FormCombinedID(agencyID, tripID)
	serviceMidnight := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	base := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
		combinedStopID, combinedTripID, serviceMidnight.UnixMilli(),
	)

	respOmit, omit := callAPIHandler[ArrivalAndDepartureResponse](t, api, base)
	require.Equal(t, http.StatusOK, respOmit.StatusCode)
	respZero, zero := callAPIHandler[ArrivalAndDepartureResponse](t, api, base+"&time=0")
	require.Equal(t, http.StatusOK, respZero.StatusCode)
	assert.Equal(t, omit.Data.Entry.StopSequence, zero.Data.Entry.StopSequence)
	assert.Equal(t, 1, zero.Data.Entry.StopSequence, "time=0 must use now and select the 09:00 visit")
	assert.Equal(t, omit.Data.Entry.ScheduledArrivalTime.UnixMilli(), zero.Data.Entry.ScheduledArrivalTime.UnixMilli())

	nearFirst := serviceMidnight.Add(8*time.Hour + 5*time.Minute)
	respFirst, first := callAPIHandler[ArrivalAndDepartureResponse](t, api, fmt.Sprintf("%s&time=%d", base, nearFirst.UnixMilli()))
	require.Equal(t, http.StatusOK, respFirst.StatusCode)
	assert.Equal(t, 0, first.Data.Entry.StopSequence, "an explicit non-zero time is still honored")

	pluralOmitURL := "/api/where/arrivals-and-departures-for-stop/" + combinedStopID + ".json?key=TEST"
	pluralZeroURL := pluralOmitURL + "&time=0"
	respPluralOmit, pluralOmit := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, pluralOmitURL)
	respPluralZero, pluralZero := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, pluralZeroURL)
	require.Equal(t, http.StatusOK, respPluralOmit.StatusCode)
	require.Equal(t, http.StatusOK, respPluralZero.StatusCode)
	require.NotEmpty(t, pluralOmit.Data.Entry.ArrivalsAndDepartures, "omitted time on the plural endpoint uses now")
	assert.Empty(t, pluralZero.Data.Entry.ArrivalsAndDepartures, "the plural endpoint must keep time=0 as 1970")
}

func TestArrivalAndDepartureForStop_VehicleWithNilID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	tripID := "36957461-b451-4390-af3a-bc42c51fd473"
	stopID := "5007"
	stopSequence := 6
	combinedStopID := utils.FormCombinedID("25", stopID)
	combinedTripID := utils.FormCombinedID("25", tripID)
	serviceDateMs := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC).UnixMilli()

	api.GtfsManager.MockAddVehicleWithOptions("", tripID, "", internalgtfs.MockVehicleOptions{
		NoID: true,
	})

	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=%d",
		combinedStopID,
		combinedTripID,
		serviceDateMs,
		stopSequence,
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 200, model.Code)
	assert.Equal(t, "", model.Data.Entry.VehicleID, "vehicleId should be empty for vehicle with nil ID")
}

// TestArrivalAndDepartureForStop_ScheduleOnlyBlock_SnapshotMetrics guards the
// handler's schedule-only fallback for numberOfStopsAway and distanceFromStop
// (arrival_and_departure_for_stop_handler.go around the snapshot.metricsForStop
// call). When the RT vehicle carries no Position and no CurrentStopSequence,
// the handler must still derive both values through BuildTripStatus's block
// snapshot -- not silently zero them out. A regression that dropped that
// codepath would show up as numberOfStopsAway=0 for the queried stop, which
// this test would catch: the queried stop sits one hop past the snapshot's
// NextStopIndex, so metricsForStop must return numberOfStopsAway=1.
// distanceFromStop stays 0 because the minimal fixture has no shape data,
// but that 0 is snapshot-derived (target.DistanceAlongBlock - snap.DAB) --
// asserting it pins the arithmetic path.
func TestArrivalAndDepartureForStop_ScheduleOnlyBlock_SnapshotMetrics(t *testing.T) {
	// 2010-01-01 is a Friday; the fixture below enables all weekdays, so the
	// service is active. Clock at 08:02:00 lands between stop A (08:00) and
	// stop B (08:05), pinning the snapshot's NextStopIndex on B.
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := context.Background()
	q := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "sob-agency"
		routeID   = "sob-route"
		serviceID = "sob-svc"
		blockID   = "sob-block"
		tripID    = "sob-trip"
		stopAID   = "sob-stop-a"
		stopBID   = "sob-stop-b"
		stopCID   = "sob-stop-c"
	)

	// The Create* queries above use INSERT OR REPLACE, so re-runs of this
	// test don't collide on their own -- but the fixtures still leak into
	// the shared test DB and can be observed by other tests. Delete them
	// in foreign-key-safe reverse order: stop_times -> trips -> calendar
	// -> routes -> agencies -> stops. block_id lives as a column on trips,
	// so removing the trip clears it automatically. sqlc only exposes
	// table-wide Clear* helpers, so per-ID cleanup goes through the raw DB
	// handle on the same client. Errors are surfaced via require.NoError
	// consistent with the setup path above.
	db := api.GtfsManager.GtfsDB.DB
	t.Cleanup(func() {
		_, err := db.ExecContext(ctx, `DELETE FROM stop_times WHERE trip_id = ?`, tripID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM trips WHERE id = ?`, tripID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM calendar WHERE id = ?`, serviceID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM routes WHERE id = ?`, routeID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `DELETE FROM agencies WHERE id = ?`, agencyID)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx,
			`DELETE FROM stops WHERE id IN (?, ?, ?)`, stopAID, stopBID, stopCID)
		require.NoError(t, err)
	})

	_, err := q.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Schedule-Only Block Agency", Url: "http://example.com", Timezone: "UTC",
	})
	require.NoError(t, err)
	for _, sid := range []string{stopAID, stopBID, stopCID} {
		_, err = q.CreateStop(ctx, gtfsdb.CreateStopParams{
			ID: sid, Name: nulls.String(sid), Lat: 47.0, Lon: -122.0,
		})
		require.NoError(t, err)
	}
	_, err = q.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID,
		ShortName: nulls.String("SOB"),
		LongName:  nulls.String("Schedule-Only Block"),
		Type:      3,
	})
	require.NoError(t, err)
	_, err = q.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: serviceID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20100101", EndDate: "20301231",
	})
	require.NoError(t, err)
	_, err = q.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID: tripID, RouteID: routeID, ServiceID: serviceID,
		BlockID: nulls.String(blockID),
	})
	require.NoError(t, err)

	// Three stops, 5 minutes apart, spanning 08:00-08:10.
	type stopTime struct {
		stopID string
		seq    int64
		offset time.Duration
	}
	for _, st := range []stopTime{
		{stopAID, 1, 8 * time.Hour},
		{stopBID, 2, 8*time.Hour + 5*time.Minute},
		{stopCID, 3, 8*time.Hour + 10*time.Minute},
	} {
		_, err = q.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
			TripID: tripID, StopID: st.stopID, StopSequence: st.seq,
			ArrivalTime:   int64(st.offset),
			DepartureTime: int64(st.offset),
		})
		require.NoError(t, err)
	}

	// Vehicle carries neither Position nor CurrentStopSequence -- the handler
	// must fall back to the schedule-derived snapshot for the metrics.
	api.GtfsManager.MockAddVehicleWithOptions("sob-vehicle", tripID, routeID, internalgtfs.MockVehicleOptions{})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=3",
		utils.FormCombinedID(agencyID, stopCID),
		utils.FormCombinedID(agencyID, tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	// The snapshot's NextStopIndex is B (block sequence 1); the queried
	// stop C is at block sequence 2. metricsForStop returns
	// target.BlockSequence - stops[NextStopIndex].BlockSequence = 2 - 1 = 1.
	// A 0 here would mean the metricsForStop / snapshot path never ran.
	assert.Equal(t, 1, model.Data.Entry.NumberOfStopsAway,
		"schedule-only snapshot must place the queried stop one hop past "+
			"the next stop; a 0 would mean the snapshot path did not run")
	// distanceFromStop is snapshot-derived (target.DAB - snap.DAB). With no
	// shape data both DABs are 0, so the difference is 0 -- but that 0 comes
	// from the arithmetic, not from the "no snapshot" default.
	assert.InDelta(t, 0.0, model.Data.Entry.DistanceFromStop, 0.001,
		"schedule-only snapshot with no shape data yields distanceFromStop=0 "+
			"via the arithmetic path, not via the metricsForStop-skipped default")
}

// TestGetPredictedTimes_LoopTripPrefersMatchingSequence regresses the case
// where a loop trip visits the same stop_id at more than one stop_sequence.
// Matching on stop_id alone bound the first update whose stop_id happened to
// match, so a request for the later visit was served the earlier visit's
// prediction.
func TestGetPredictedTimes_LoopTripPrefersMatchingSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopA, stopB := "STOP_A", "STOP_B"
	seq1, seq2, seq3 := uint32(1), uint32(2), uint32(3)
	firstVisit := 60 * time.Second
	onTime := 0 * time.Second
	secondVisit := 600 * time.Second

	updates := []gtfs.StopTimeUpdate{
		{StopSequence: &seq1, StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Delay: &firstVisit}},
		{StopSequence: &seq2, StopID: &stopB, Arrival: &gtfs.StopTimeEvent{Delay: &onTime}},
		{StopSequence: &seq3, StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Delay: &secondVisit}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-loop-predicted", nil, updates)

	scheduled := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)

	arr, dep, predicted, _ := api.getPredictedTimes(context.Background(), "trip-loop-predicted", stopA, 3, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{})
	require.True(t, predicted)
	assert.Equal(t, scheduled.Add(secondVisit), arr, "sequence 3 must use its own update, not sequence 1's")
	assert.Equal(t, scheduled.Add(secondVisit), dep)

	arr, dep, predicted, _ = api.getPredictedTimes(context.Background(), "trip-loop-predicted", stopA, 1, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{})
	require.True(t, predicted)
	assert.Equal(t, scheduled.Add(firstVisit), arr, "sequence 1 keeps its own update")
	assert.Equal(t, scheduled.Add(firstVisit), dep)
}

// TestArrivalAndDepartureForStop_LoopTripPredictionMatchesRequestedSequence
// drives the loop case through the endpoint rather than through getPredictedTimes
// alone. The same stop is served at two sequences with different delays, and a
// request for the later visit must be answered with that visit's prediction.
func TestArrivalAndDepartureForStop_LoopTripPredictionMatchesRequestedSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := t.Context()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyID  = "SeqLoopAgency"
		routeID   = "SeqLoopRoute"
		tripID    = "SeqLoopTrip"
		stopID    = "SeqLoopStop"
		serviceID = "SeqLoopService"
	)

	_, err := queries.CreateAgency(ctx, gtfsdb.CreateAgencyParams{
		ID: agencyID, Name: "Seq Loop Transit", Url: "https://seqloop.example.com", Timezone: "America/Los_Angeles",
	})
	require.NoError(t, err)

	_, err = queries.CreateRoute(ctx, gtfsdb.CreateRouteParams{
		ID: routeID, AgencyID: agencyID, Type: 3,
	})
	require.NoError(t, err)

	_, err = queries.CreateStop(ctx, gtfsdb.CreateStopParams{
		ID:   stopID,
		Name: nulls.String("Seq Loop Stop"),
		Lat:  47.0,
		Lon:  -122.0,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID:        serviceID,
		Monday:    1,
		Tuesday:   1,
		Wednesday: 1,
		Thursday:  1,
		Friday:    1,
		Saturday:  1,
		Sunday:    1,
		StartDate: "20200101",
		EndDate:   "20301231",
	})
	require.NoError(t, err)

	_, err = queries.CreateTrip(ctx, gtfsdb.CreateTripParams{
		ID:        tripID,
		RouteID:   routeID,
		ServiceID: serviceID,
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID:        tripID,
		StopID:        stopID,
		StopSequence:  1,
		ArrivalTime:   int64(8 * time.Hour),
		DepartureTime: int64(8 * time.Hour),
	})
	require.NoError(t, err)

	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID:        tripID,
		StopID:        stopID,
		StopSequence:  3,
		ArrivalTime:   int64(9 * time.Hour),
		DepartureTime: int64(9 * time.Hour),
	})
	require.NoError(t, err)

	rawStopID := stopID
	seq1, seq3 := uint32(1), uint32(3)
	firstVisit, secondVisit := 60*time.Second, 600*time.Second
	api.GtfsManager.MockAddTripUpdate(tripID, nil, []gtfs.StopTimeUpdate{
		{StopSequence: &seq1, StopID: &rawStopID, Arrival: &gtfs.StopTimeEvent{Delay: &firstVisit}},
		{StopSequence: &seq3, StopID: &rawStopID, Arrival: &gtfs.StopTimeEvent{Delay: &secondVisit}},
	})

	baseEndpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
		utils.FormCombinedID(agencyID, stopID),
		utils.FormCombinedID(agencyID, tripID),
		time.Now().UnixMilli(),
	)

	resp, later := callAPIHandler[ArrivalAndDepartureResponse](t, api, baseEndpoint+"&stopSequence=1") // position 1 = raw seq 3 , the later visit
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, later.Code)
	require.True(t, later.Data.Entry.Predicted, "the seeded update must produce a prediction")
	assert.Equal(t,
		later.Data.Entry.ScheduledArrivalTime.UnixMilli()+secondVisit.Milliseconds(),
		later.Data.Entry.PredictedArrivalTime.UnixMilli(),
		"sequence 3 must be answered with its own delay, not sequence 1's")

	_, earlier := callAPIHandler[ArrivalAndDepartureResponse](t, api, baseEndpoint+"&stopSequence=0") // position 0 , raw seq 1 , the first visit
	require.Equal(t, http.StatusOK, earlier.Code)
	assert.Equal(t,
		earlier.Data.Entry.ScheduledArrivalTime.UnixMilli()+firstVisit.Milliseconds(),
		earlier.Data.Entry.PredictedArrivalTime.UnixMilli(),
		"sequence 1 keeps its own delay")
}

// TestGetPredictedTimes_FallsBackToStopIDWithoutSequence pins the other half
// of the rule: an update carrying no stop_sequence at all is still matched on
// stop_id, so feeds that omit sequences keep working.
func TestGetPredictedTimes_FallsBackToStopIDWithoutSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopC := "STOP_C"
	delay := 45 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopC, Arrival: &gtfs.StopTimeEvent{Delay: &delay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-id-only-predicted", nil, updates)

	scheduled := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)

	// The scheduled stop-time has a sequence the feed never mentioned.
	arr, _, predicted, _ := api.getPredictedTimes(context.Background(), "trip-id-only-predicted", stopC, 7, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{})
	require.True(t, predicted)
	assert.Equal(t, scheduled.Add(delay), arr)
}

// TestGetPredictedTimes_SequenceMustAgreeWithStopID covers feeds whose stop_sequence has drifted from the static schedule.
func TestGetPredictedTimes_SequenceMustAgreeWithStopID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tripID, _ := anyTripAndStop(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(context.Background(), tripID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stopTimes), 3)
	first, target, next := stopTimes[0], stopTimes[1], stopTimes[2]
	require.NotEqual(t, target.StopID, first.StopID)
	require.NotEqual(t, target.StopID, next.StopID)

	targetDelay, nextDelay := 120*time.Second, 300*time.Second
	behindBySequence := uint32(first.StopSequence)
	nextBehindBySequence := uint32(target.StopSequence)
	outOfRange := uint32(stopTimes[len(stopTimes)-1].StopSequence + 100)

	tests := []struct {
		name    string
		updates []gtfs.StopTimeUpdate
	}{
		{
			name: "sequences off by one",
			updates: []gtfs.StopTimeUpdate{
				{StopSequence: &behindBySequence, StopID: &target.StopID, Arrival: &gtfs.StopTimeEvent{Delay: &targetDelay}},
				{StopSequence: &nextBehindBySequence, StopID: &next.StopID, Arrival: &gtfs.StopTimeEvent{Delay: &nextDelay}},
			},
		},
		{
			name: "sequence outside the schedule",
			updates: []gtfs.StopTimeUpdate{
				{StopSequence: &outOfRange, StopID: &target.StopID, Arrival: &gtfs.StopTimeEvent{Delay: &targetDelay}},
			},
		},
	}

	scheduled := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{ID: runTripID(tripID, time.Time{}), StopTimeUpdates: tt.updates})

			arr, _, predicted, _ := api.getPredictedTimes(context.Background(), tripID, target.StopID, target.StopSequence, scheduledTimes{arrival: scheduled, departure: scheduled}, predictionClock{})
			require.True(t, predicted)
			assert.Equal(t, scheduled.Add(targetDelay), arr)
		})
	}
}

func TestArrivalAndDepartureForStopHandler_ServiceDateFormats(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	stopID := utils.FormCombinedID(freqAgencyID, freqStopBID)
	tripID := utils.FormCombinedID(freqAgencyID, freqNormalTripD)
	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&time=%d&serviceDate=",
		stopID, tripID, frequencyFixtureClock.UnixMilli())

	for _, value := range []string{"2025-06-12", "1749686400000"} {
		t.Run(value, func(t *testing.T) {
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint+value)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			entry := model.Data.Entry
			assert.Equal(t, tripID, entry.TripID)
			assert.Equal(t, int64(1749686400000), entry.ServiceDate.UnixMilli())
			assert.Equal(t, int64(1749716100000), entry.ScheduledArrivalTime.UnixMilli())
		})
	}
}

// TestArrivalAndDepartureForStopHandler_CrossAgencyTimezone covers the singular
// endpoint for issue #1459: the trip belongs to an agency in another timezone
// than the stop prefix agency. The handler must localize the service date to
// the trip agency's timezone instead of the stop agency's.
func TestArrivalAndDepartureForStopHandler_CrossAgencyTimezone(t *testing.T) {
	locLA, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	queryTimeUTC := time.Date(2026, 1, 15, 15, 0, 0, 0, time.UTC)
	mockClock := clock.NewMockClock(queryTimeUTC)
	api := createTestApiWithClock(t, mockClock)
	defer api.Shutdown()

	ctx := context.Background()
	queries := api.GtfsManager.GtfsDB.Queries

	const (
		agencyUTC  = "SgA"
		agencyLA   = "SgB"
		sharedStop = "SharedSgStop"
		routeLA    = "RouteSgLA"
		tripLA     = "TripSgLA"
		calID      = "service_sg"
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
		ID: sharedStop, Name: nulls.String("Shared Singular Stop"),
		Lat: 47.6062, Lon: -122.3321,
	})
	require.NoError(t, err)

	_, err = queries.CreateCalendar(ctx, gtfsdb.CreateCalendarParams{
		ID: calID, Monday: 1, Tuesday: 1, Wednesday: 1, Thursday: 1, Friday: 1, Saturday: 1, Sunday: 1,
		StartDate: "20200101", EndDate: "20301231",
	})
	require.NoError(t, err)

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

	// 15:10 UTC is 07:10 PST in America/Los_Angeles on 2026-01-15.
	_, err = queries.CreateStopTime(ctx, gtfsdb.CreateStopTimeParams{
		TripID: tripLA, StopID: sharedStop, StopSequence: 1,
		ArrivalTime:   int64(7*time.Hour + 10*time.Minute),
		DepartureTime: int64(7*time.Hour + 12*time.Minute),
	})
	require.NoError(t, err)

	// Query through the UTC agency's stop prefix for the LA agency's trip.
	stopID := utils.FormCombinedID(agencyUTC, sharedStop)
	tripID := utils.FormCombinedID(agencyLA, tripLA)
	for _, value := range []string{fmt.Sprint(queryTimeUTC.UnixMilli()), "2026-01-15"} {
		t.Run(value, func(t *testing.T) {
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%s",
				stopID, tripID, value)
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, http.StatusOK, model.Code)

			entry := model.Data.Entry
			assert.Equal(t, stopID, entry.StopID)
			assert.Equal(t, tripID, entry.TripID)
			expectedArrivalUTC := time.Date(2026, 1, 15, 15, 10, 0, 0, time.UTC)
			assert.True(t, entry.ScheduledArrivalTime.Equal(expectedArrivalUTC),
				"singular endpoint must use the trip agency timezone, got %v", entry.ScheduledArrivalTime)
			expectedMidnightLA := time.Date(2026, 1, 15, 0, 0, 0, 0, locLA)
			assert.True(t, entry.ServiceDate.In(locLA).Equal(expectedMidnightLA),
				"service date must be midnight in the trip agency timezone, got %v", entry.ServiceDate)
		})
	}
}

func TestArrivalAndDepartureForStopHandler_OtherAgencyVehicleId_ReturnsNotFound(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	rawTripID := "0f36bccf-c435-4b31-b001-da345d06a57d"
	stopID := utils.FormCombinedID("25", "4062")
	tripID := utils.FormCombinedID("25", rawTripID)
	vehicleCode := "veh_100"
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	// Install an attributed vehicle for agency "25" running the requested trip.
	api.GtfsManager.MockSetAgencyVehicles("_test", "25", []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: vehicleCode},
		Trip: &gtfs.Trip{ID: runTripID(rawTripID, serviceDate)},
	}})

	// 1. Positive control: same-agency prefix finds the attributed vehicle.
	posEndpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&vehicleId=%s",
		stopID, tripID, serviceDate.UnixMilli(), utils.FormCombinedID("25", vehicleCode))
	posResp, posModel := callAPIHandler[ArrivalAndDepartureResponse](t, api, posEndpoint)

	require.Equal(t, http.StatusOK, posResp.StatusCode)
	require.Equal(t, http.StatusOK, posModel.Code)
	assert.Equal(t, utils.FormCombinedID("25", vehicleCode), posModel.Data.Entry.VehicleID)

	// 2. Negative control: querying the same raw vehicle ID with another agency's prefix
	// must not match agency 25's vehicle. Explicit vehicle mismatches return 404.
	negEndpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&vehicleId=%s",
		stopID, tripID, serviceDate.UnixMilli(), utils.FormCombinedID("99", vehicleCode))
	negResp, negModel := callAPIHandler[ArrivalAndDepartureResponse](t, api, negEndpoint)

	require.Equal(t, http.StatusNotFound, negResp.StatusCode)
	require.Equal(t, http.StatusNotFound, negModel.Code)
}

// A vehicle ID the plural endpoint reports must work when a client sends it
// back, including while that vehicle is still on an earlier trip of the block.
func TestArrivalAndDepartureForStopHandlerVehicleFilterMatchesBlockInstance(t *testing.T) {
	const (
		activeTrip = "tfr-trip-2"
		nextTrip   = "tfr-trip-3"
		busID      = "hunt-bus"
	)
	files := blockSequenceFiles()
	files["trips.txt"] += tripsForRouteRouteID + ",tfr-svc,other-block-trip,Other block,0,other-block\n"
	files["stop_times.txt"] += "other-block-trip,10:10:00,10:10:00," + tripsForRouteStop1ID + ",1\n" +
		"other-block-trip,10:40:00,10:40:00," + tripsForRouteStop2ID + ",2\n"

	now := blockSequenceClock
	serviceDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	stopID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop1ID)
	combinedBusID := utils.FormCombinedID(tripsForRouteAgencyID, busID)

	tests := []struct {
		name     string
		tripID   string
		filter   string
		wantCode int
	}{
		{name: "next trip without filter", tripID: nextTrip, wantCode: http.StatusOK},
		{name: "next trip with reported vehicle", tripID: nextTrip, filter: busID, wantCode: http.StatusOK},
		{name: "current trip with vehicle", tripID: activeTrip, filter: busID, wantCode: http.StatusOK},
		{name: "different block", tripID: "other-block-trip", filter: busID, wantCode: http.StatusNotFound},
		{name: "unknown vehicle", tripID: nextTrip, filter: "unknown", wantCode: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "arrival-vehicle-block.zip", files)
			lat, lon := float32(37.78), float32(-122.415)
			api.GtfsManager.MockSetAgencyVehicles("_test", tripsForRouteAgencyID, []gtfs.Vehicle{{
				ID: &gtfs.VehicleID{ID: busID},
				Trip: &gtfs.Trip{ID: gtfs.TripID{
					ID: activeTrip, RouteID: tripsForRouteRouteID, HasStartDate: true, StartDate: serviceDate,
				}},
				Timestamp:         &now,
				Position:          &gtfs.Position{Latitude: &lat, Longitude: &lon},
				IsEntityInMessage: true,
			}})

			tripID := utils.FormCombinedID(tripsForRouteAgencyID, tt.tripID)
			endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
				stopID, tripID, serviceDate.UnixMilli())
			if tt.filter != "" {
				endpoint += "&vehicleId=" + utils.FormCombinedID(tripsForRouteAgencyID, tt.filter)
			}
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
			require.Equal(t, tt.wantCode, resp.StatusCode)
			require.Equal(t, tt.wantCode, model.Code)
			if tt.wantCode != http.StatusOK {
				return
			}

			entry := model.Data.Entry
			assert.Equal(t, tripID, entry.TripID)
			assert.Equal(t, combinedBusID, entry.VehicleID)
			require.NotNil(t, entry.TripStatus)
			assert.Equal(t, combinedBusID, entry.TripStatus.VehicleID)
			assert.Equal(t, utils.FormCombinedID(tripsForRouteAgencyID, activeTrip), entry.TripStatus.ActiveTripID)
		})
	}
}

func TestArrivalEndpointsReferenceTripShortNames(t *testing.T) {
	files := blockSequenceFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,trip_short_name,direction_id,block_id\n" +
		tripsForRouteRouteID + ",tfr-svc,tfr-trip-1,Headsign 1,1701,0,tfr-seq-block\n" +
		tripsForRouteRouteID + ",tfr-svc,tfr-trip-2,Headsign 2,1702,0,tfr-seq-block\n" +
		tripsForRouteRouteID + ",tfr-svc,tfr-trip-3,Headsign 3,1703,0,tfr-seq-block\n"
	now := blockSequenceClock
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "arrival-trip-short-names.zip", files)

	serviceDate := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	lat, lon := float32(37.78), float32(-122.415)
	api.GtfsManager.MockSetAgencyVehicles("_test", tripsForRouteAgencyID, []gtfs.Vehicle{{
		ID: &gtfs.VehicleID{ID: "bus"},
		Trip: &gtfs.Trip{ID: gtfs.TripID{
			ID: "tfr-trip-2", RouteID: tripsForRouteRouteID, HasStartDate: true, StartDate: serviceDate,
		}},
		Timestamp:         &now,
		Position:          &gtfs.Position{Latitude: &lat, Longitude: &lon},
		IsEntityInMessage: true,
	}})

	stopID := utils.FormCombinedID(tripsForRouteAgencyID, tripsForRouteStop1ID)
	activeTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-2")
	nextTripID := utils.FormCombinedID(tripsForRouteAgencyID, "tfr-trip-3")

	tests := []struct {
		name     string
		endpoint string
	}{
		{
			name: "arrival-and-departure-for-stop",
			endpoint: fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
				stopID, nextTripID, serviceDate.UnixMilli()),
		},
		{
			name:     "arrivals-and-departures-for-stop",
			endpoint: "/api/where/arrivals-and-departures-for-stop/" + stopID + ".json?key=TEST&minutesBefore=60&minutesAfter=60",
		},
		{
			name: "arrivals-and-departures-for-location",
			endpoint: "/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=37.7749&lon=-122.4194&radius=100" +
				"&minutesBefore=60&minutesAfter=60",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[struct {
				Data struct {
					References models.ReferencesModel `json:"references"`
				} `json:"data"`
			}](t, api, tt.endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			shortNames := map[string]string{}
			for _, trip := range model.Data.References.Trips {
				shortNames[trip.ID] = trip.TripShortName
			}
			assert.Equal(t, "1702", shortNames[activeTripID])
			assert.Equal(t, "1703", shortNames[nextTripID])
		})
	}
}

func TestArrivalAndDepartureForStopIncludeReferencesFalse(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopID := utils.FormCombinedID("25", "4062")
	tripID := utils.FormCombinedID("25", "0f36bccf-c435-4b31-b001-da345d06a57d")
	serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&includeReferences=false",
		stopID, tripID, serviceDate.UnixMilli(),
	)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, model.Data.References.Agencies, "references.agencies must be empty when includeReferences=false")
	assert.Empty(t, model.Data.References.Routes, "references.routes must be empty when includeReferences=false")
	assert.Empty(t, model.Data.References.Trips, "references.trips must be empty when includeReferences=false")
	assert.Empty(t, model.Data.References.Stops, "references.stops must be empty when includeReferences=false")
}

// TestArrivalAndDepartureForStopHandler_OccupancyStatusFromVehicle verifies that
// when an active vehicle reports occupancy, arrival-and-departure-for-stop
// populates entry.occupancyStatus matching entry.tripStatus.occupancyStatus (#2270).
func TestArrivalAndDepartureForStopHandler_OccupancyStatusFromVehicle(t *testing.T) {
	t.Run("reported occupancy is populated on arrival entry", func(t *testing.T) {
		api := createTestApi(t)
		defer api.Shutdown()
		t.Cleanup(api.GtfsManager.MockResetRealTimeData)

		tripIDRaw := "0f36bccf-c435-4b31-b001-da345d06a57d"
		trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripIDRaw)
		require.NoError(t, err)

		occ := gtfsrt.VehiclePosition_OccupancyStatus(gtfsrt.VehiclePosition_STANDING_ROOM_ONLY)
		serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)
		api.GtfsManager.MockAddVehicleWithOptions("v_occ_test", trip.ID, trip.RouteID, internalgtfs.MockVehicleOptions{
			OccupancyStatus: &occ,
			Timestamp:       &serviceDate,
		})

		stopID := utils.FormCombinedID("25", "4062")
		tripID := utils.FormCombinedID("25", trip.ID)

		endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
			stopID, tripID, serviceDate.UnixMilli())
		resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotNil(t, model.Data.Entry.TripStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", model.Data.Entry.TripStatus.OccupancyStatus)
		assert.Equal(t, "STANDING_ROOM_ONLY", model.Data.Entry.OccupancyStatus)
	})

	t.Run("omitted occupancy leaves entry occupancyStatus empty", func(t *testing.T) {
		api := createTestApi(t)
		defer api.Shutdown()
		t.Cleanup(api.GtfsManager.MockResetRealTimeData)

		tripIDRaw := "0f36bccf-c435-4b31-b001-da345d06a57d"
		trip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(context.Background(), tripIDRaw)
		require.NoError(t, err)

		api.GtfsManager.MockAddVehicleWithOptions("v_no_occ", trip.ID, trip.RouteID, internalgtfs.MockVehicleOptions{
			OccupancyStatus: nil,
		})

		stopID := utils.FormCombinedID("25", "4062")
		tripID := utils.FormCombinedID("25", trip.ID)
		serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)

		endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d",
			stopID, tripID, serviceDate.UnixMilli())
		resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotNil(t, model.Data.Entry.TripStatus)
		assert.Equal(t, "", model.Data.Entry.TripStatus.OccupancyStatus)
		assert.Equal(t, "", model.Data.Entry.OccupancyStatus)
	})
}

func TestArrivalAndDepartureForStopValidatesAllRequiredFields(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tests := []struct {
		name            string
		tripID          string
		serviceDate     string
		expectedTripErr string
		expectedDateErr string
		expectedErrCnt  int
	}{
		{
			name:            "Empty tripID and serviceDate",
			tripID:          "",
			serviceDate:     "",
			expectedTripErr: "missingRequiredField",
			expectedDateErr: "missingRequiredField",
			expectedErrCnt:  2,
		},
		{
			name:            "Invalid tripID and empty serviceDate",
			tripID:          "invalid",
			serviceDate:     "",
			expectedTripErr: "invalid format: invalid",
			expectedDateErr: "missingRequiredField",
			expectedErrCnt:  2,
		},
		{
			name:            "Valid tripID and invalid serviceDate",
			tripID:          "25_x",
			serviceDate:     "abc",
			expectedTripErr: "",
			expectedDateErr: "must be a valid Unix timestamp in milliseconds or a date in yyyy-MM-dd format",
			expectedErrCnt:  1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoint := fmt.Sprintf(
				"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%s",
				"25_4062", test.tripID, test.serviceDate,
			)
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Len(t, model.Data.FieldErrors, test.expectedErrCnt)

			assert.Contains(t, model.Data.FieldErrors, "serviceDate")
			assert.Equal(t, []string{test.expectedDateErr}, model.Data.FieldErrors["serviceDate"])

			if test.expectedTripErr != "" {
				assert.Contains(t, model.Data.FieldErrors, "tripId")
				assert.Equal(t, []string{test.expectedTripErr}, model.Data.FieldErrors["tripId"])
			}
		})
	}
}

func TestArrivalAndDepartureHandler_MultiAgencyReferences(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"a1,Agency A1,http://a1.example.com,America/Los_Angeles\n" +
			"a2,Agency A2,http://a2.example.com,America/Los_Angeles\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc1,1,1,1,1,1,1,1,20250101,20251231\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"r1,a1,10,A1 Route One,3\n" +
			"r2,a2,20,A2 Route Two,3\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"r1,svc1,trip_a1\n" +
			"r2,svc1,trip_a2\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"stop_1,Shared Stop 1,47.6062,-122.3321\n" +
			"stop_2,Shared Stop 2,47.6100,-122.3321\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"trip_a1,08:05:00,08:05:00,stop_1,1\n" +
			"trip_a1,08:15:00,08:15:00,stop_2,2\n" +
			"trip_a2,08:10:00,08:10:00,stop_1,1\n" +
			"trip_a2,08:20:00,08:20:00,stop_2,2\n",
	}

	testClock := clock.NewMockClock(time.Date(2025, time.June, 15, 8, 0, 0, 0, time.UTC))
	api := createTestApiWithGTFSFixture(t, testClock, "reference-agencies.zip", files)

	serviceDate := time.Date(2025, time.June, 15, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/a1_stop_1.json?key=TEST&tripId=a1_trip_a1&serviceDate=%d",
		serviceDate.UnixMilli(),
	)
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.References.Agencies, 2)

	agencyIDs := make(map[string]bool, len(model.Data.References.Agencies))
	for _, a := range model.Data.References.Agencies {
		agencyIDs[a.ID] = true
	}
	assert.True(t, agencyIDs["a1"], "expected agency a1 in references.Agencies")
	assert.True(t, agencyIDs["a2"], "expected agency a2 in references.Agencies")
}

// TestArrivalAndDepartureForStop_OtherAgencyStatusStops verifies that nextStop
// and closestStop resolve in references.stops when the route belongs to another
// agency than the queried stop. Status stop IDs use the route's agency.
func TestArrivalAndDepartureForStop_OtherAgencyStatusStops(t *testing.T) {
	const (
		stopAgency  = "A" // agency of the queried stop
		routeAgency = "B" // agency of the route and trip
		routeID     = "ROUTE_A"
		serviceID   = "svc1"
		tripID      = "t1"
		stopAID     = "s1"
		stopBID     = "s2"
		stopCID     = "s3"
	)
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			stopAgency + ",Agency A,http://a.example.com,UTC\n" +
			routeAgency + ",Agency One,http://one.example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			routeID + "," + routeAgency + ",A,Route A,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			serviceID + ",1,1,1,1,1,1,1,20100101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			stopAID + ",Stop A,47.0,-122.0\n" +
			stopBID + ",Stop B,47.1,-122.0\n" +
			stopCID + ",Stop C,47.2,-122.0\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			routeID + "," + serviceID + "," + tripID + "\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			tripID + ",08:00:00,08:00:00," + stopAID + ",1\n" +
			tripID + ",08:10:00,08:10:00," + stopBID + ",2\n" +
			tripID + ",08:20:00,08:20:00," + stopCID + ",3\n",
	}

	// At 08:02 the closest stop is stopA and the next stop is stopB.
	mockClock := clock.NewMockClock(time.Date(2010, 1, 1, 8, 2, 0, 0, time.UTC))
	api := createTestApiWithGTFSFixture(t, mockClock, "other-agency-status.zip", files)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	seq := uint32(1)
	api.GtfsManager.MockAddVehicleWithOptions("v1", tripID, routeID, internalgtfs.MockVehicleOptions{
		CurrentStopSequence: &seq,
	})

	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	endpoint := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=3",
		utils.FormCombinedID(stopAgency, stopCID),
		utils.FormCombinedID(routeAgency, tripID),
		serviceMidnight.UnixMilli(),
	)

	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	status := model.Data.Entry.TripStatus
	require.NotNil(t, status, "tripStatus must be present when vehicle is on trip")

	stopsByID := make(map[string]models.Stop, len(model.Data.References.Stops))
	for _, s := range model.Data.References.Stops {
		stopsByID[s.ID] = s
	}
	require.NotEmpty(t, status.NextStop, "tripStatus.nextStop must be set")
	require.NotEmpty(t, status.ClosestStop, "tripStatus.closestStop must be set")
	require.NotEqual(t, status.NextStop, status.ClosestStop, "the fixture must cover two different status stops")
	for _, combinedID := range []string{status.NextStop, status.ClosestStop} {
		_, ok := stopsByID[combinedID]
		assert.Truef(t, ok, "references.stops must contain %q (route agency)", combinedID)
	}

	// When the queried stop is also a status stop, both combined IDs must resolve:
	// entry.stopId is A_s2 and nextStop is B_s2.
	endpoint2 := fmt.Sprintf(
		"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&stopSequence=2",
		utils.FormCombinedID(stopAgency, stopBID),
		utils.FormCombinedID(routeAgency, tripID),
		serviceMidnight.UnixMilli(),
	)
	resp2, model2 := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint2)
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	stopsByID2 := make(map[string]models.Stop, len(model2.Data.References.Stops))
	for _, s := range model2.Data.References.Stops {
		stopsByID2[s.ID] = s
	}
	// The queried stop must resolve under the stop agency.
	_, ok := stopsByID2[utils.FormCombinedID(stopAgency, stopBID)]
	assert.True(t, ok, "references.stops must contain the queried stop %q even when it is also a status stop",
		utils.FormCombinedID(stopAgency, stopBID))
	// The status stop reference under the route agency must also resolve.
	status2 := model2.Data.Entry.TripStatus
	require.NotNil(t, status2, "tripStatus must be present in the response")
	require.Equal(t, utils.FormCombinedID(routeAgency, stopBID), status2.NextStop,
		"tripStatus.nextStop must use the route-agency combined ID")
	_, ok = stopsByID2[status2.NextStop]
	assert.True(t, ok, "references.stops must contain nextStop %q for the route-agency combined ID", status2.NextStop)
}

func TestArrivalAndDepartureForStopBoardingFlags(t *testing.T) {
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"ag,Test Agency,https://example.com,America/Los_Angeles\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"no-dropoff,No Dropoff,47.6000,-122.3300\n" +
			"no-pickup,No Pickup,47.6010,-122.3300\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_type\n" +
			"r1,ag,R1,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20250101,20251231\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"r1,svc,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence,pickup_type,drop_off_type\n" +
			"t1,08:00:00,08:00:00,no-dropoff,1,0,1\n" +
			"t1,08:05:00,08:05:00,no-pickup,2,1,0\n",
	}

	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	serviceMidnight := time.Date(2025, 6, 12, 0, 0, 0, 0, loc)
	mockClock := clock.NewMockClock(time.Date(2025, 6, 12, 8, 0, 0, 0, loc))
	api := createTestApiWithGTFSFixture(t, mockClock, "arrival-stop-boarding.zip", files)
	defer api.Shutdown()

	cases := []struct {
		stopID           string
		arrivalEnabled   bool
		departureEnabled bool
	}{
		{stopID: "ag_no-dropoff", arrivalEnabled: false, departureEnabled: true},
		{stopID: "ag_no-pickup", arrivalEnabled: true, departureEnabled: false},
	}

	for _, tc := range cases {
		t.Run(tc.stopID, func(t *testing.T) {
			endpoint := fmt.Sprintf(
				"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=ag_t1&serviceDate=%d",
				tc.stopID,
				serviceMidnight.UnixMilli(),
			)
			resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.arrivalEnabled, model.Data.Entry.ArrivalEnabled)
			assert.Equal(t, tc.departureEnabled, model.Data.Entry.DepartureEnabled)
		})
	}
}
