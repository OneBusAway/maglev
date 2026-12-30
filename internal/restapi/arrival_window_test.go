package restapi

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// Exercise both the single-stop and batched location pipelines with the same
// mixed scheduled/headway/exact-times feed. The radius contains only stop A.
func frequencyWindowArrivals(t *testing.T, api *RestAPI, endpoint string, params url.Values) []models.ArrivalAndDeparture {
	t.Helper()
	if endpoint == "stop" {
		resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
			arrivalsAndDeparturesURL(utils.FormCombinedID(freqAgencyID, freqStopAID), params))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		if len(model.Data.Entry.ArrivalsAndDepartures) == 0 {
			assert.Empty(t, model.Data.Entry.NearbyStopIDs)
			assert.Empty(t, model.Data.Entry.SituationIDs)
			assert.Empty(t, model.Data.References.Trips)
			// With no arrivals, the requested stop and its routes are still referenced (as Java does).
			assert.Contains(t, referencedStopCombinedIDs(model.Data.References.Stops), utils.FormCombinedID(freqAgencyID, freqStopAID))
			assert.NotEmpty(t, model.Data.References.Routes)
		}
		return model.Data.Entry.ArrivalsAndDepartures
	}
	q := url.Values{"key": {"TEST"}, "lat": {"37.7749"}, "lon": {"-122.4194"}, "radius": {"100"}}
	maps.Copy(q, params)
	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json?"+q.Encode())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return model.Data.Entry.ArrivalsAndDepartures
}

func assertFrequencyWindowTrips(t *testing.T, arrivals []models.ArrivalAndDeparture, want []string) {
	t.Helper()
	got := make([]string, 0, len(arrivals))
	for _, arrival := range arrivals {
		_, tripID, err := utils.ExtractAgencyIDAndCodeID(arrival.TripID)
		require.NoError(t, err)
		got = append(got, tripID)
	}
	assert.ElementsMatch(t, want, got)
}

func TestArrivalFrequencyWindows(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	frequencyTrips := []string{freqTripID, freqExactTripID}
	tests := []struct {
		name      string
		timeOfDay string
		params    url.Values
		want      []string
	}{
		{"default before boundary", "06:02:00", nil, frequencyTrips},
		{"default before excludes regular-window match", "06:03:00", nil, nil},
		{"default after boundary", "05:30:00", nil, frequencyTrips},
		{"default after excludes regular-window match", "05:29:00", nil, nil},
		{"wider before retrieves frequency trips", "08:00:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesBefore": {"120"}, "frequencyMinutesAfter": {"0"},
		}, []string{freqTripID, freqExactTripID, freqNormalTripD}},
		{"wider after does not widen regular window", "05:00:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"180"},
		}, frequencyTrips},
		{"narrower before excludes frequency trips", "06:05:00", url.Values{
			"minutesBefore": {"180"}, "frequencyMinutesBefore": {"4"},
		}, nil},
		{"custom before boundary", "06:05:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesBefore": {"5"},
		}, frequencyTrips},
		{"custom after boundary", "05:55:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"5"},
		}, frequencyTrips},
		{"narrower after preserves regular trips", "05:55:00", url.Values{
			"minutesAfter": {"180"}, "frequencyMinutesAfter": {"4"},
		}, []string{freqNormalTripD}},
		{"zero frequency window includes exact instant", "06:00:00", url.Values{
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
		}, frequencyTrips},
		{"zero frequency window excludes nearby instant", "06:00:01", url.Values{
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
		}, nil},
		{"default frequency window independent of zero regular window", "05:30:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"},
		}, frequencyTrips},
	}
	for _, endpoint := range []string{"stop", "location"} {
		for _, tt := range tests {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				queryTime, err := time.Parse("2006-01-02 15:04:05", "2025-06-12 "+tt.timeOfDay)
				require.NoError(t, err)
				params := url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}}
				maps.Copy(params, tt.params)
				assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, endpoint, params), tt.want)
			})
		}
	}
}

func TestArrivalFrequencyWindowPredictions(t *testing.T) {
	for _, endpoint := range []string{"stop", "location"} {
		for _, event := range []string{"arrival", "departure"} {
			t.Run(endpoint+"/"+event, func(t *testing.T) {
				api := createTestApiWithFrequencyData(t)
				defer api.Shutdown()
				delay := 5 * time.Minute
				update := gtfs.StopTimeUpdate{StopID: new(freqStopAID), StopSequence: new(uint32(1))}
				if event == "arrival" {
					update.Arrival = &gtfs.StopTimeEvent{Delay: &delay}
				} else {
					update.Departure = &gtfs.StopTimeEvent{Delay: &delay}
				}
				api.GtfsManager.MockAddTripUpdate(freqTripID, nil, []gtfs.StopTimeUpdate{update})
				params := url.Values{
					"time":                   {fmt.Sprint(time.Date(2025, 6, 12, 6, 5, 0, 0, time.UTC).UnixMilli())},
					"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
				}
				assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, endpoint, params), []string{freqTripID})
			})
		}
	}
}

// TestArrivalFrequencyWindowRunningLateCandidate verifies that the padded
// candidate search also reaches a late frequency-based trip: its 06:00 stop
// time lies outside a zero-width window at 06:12, but its prediction does not.
func TestArrivalFrequencyWindowRunningLateCandidate(t *testing.T) {
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			api := createTestApiWithFrequencyData(t)
			defer api.Shutdown()
			delay := 12 * time.Minute
			api.GtfsManager.MockAddTripUpdate(freqTripID, nil, []gtfs.StopTimeUpdate{{
				StopID:       new(freqStopAID),
				StopSequence: new(uint32(1)),
				Arrival:      &gtfs.StopTimeEvent{Delay: &delay},
			}})
			params := url.Values{
				"time":          {fmt.Sprint(time.Date(2025, 6, 12, 6, 12, 0, 0, time.UTC).UnixMilli())},
				"minutesBefore": {"0"}, "minutesAfter": {"0"},
				"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
			}
			assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, endpoint, params), []string{freqTripID})
		})
	}
}

func TestArrivalFrequencyWindowAcrossMidnight(t *testing.T) {
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:00:00", "24:01:00")
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:10:00", "24:11:00")
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:15:00", "24:16:00")
	files["frequencies.txt"] = strings.ReplaceAll(files["frequencies.txt"], "06:00:00,09:00:00", "23:00:00,25:00:00")
	queryTime := time.Date(2025, 6, 13, 0, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-midnight.zip", files)
	defer api.Shutdown()
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{
				"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"1"},
			})
			assertFrequencyWindowTrips(t, arrivals, []string{freqTripID, freqExactTripID})
			for _, arrival := range arrivals {
				assert.Equal(t, time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC).UnixMilli(), arrival.ServiceDate.UnixMilli())
			}
		})
	}
}

func TestArrivalFrequencyWindowScheduledDeparture(t *testing.T) {
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:00:00,06:00:00", "06:00:00,06:01:00")
	queryTime := time.Date(2025, 6, 12, 6, 1, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-departure.zip", files)
	defer api.Shutdown()
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, endpoint, url.Values{
				"minutesBefore": {"0"}, "minutesAfter": {"0"},
				"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
			}), []string{freqTripID, freqExactTripID})
		})
	}
}

func TestParseArrivalFrequencyWindows(t *testing.T) {
	api := &RestAPI{Application: &app.Application{Clock: clock.NewMockClock(frequencyFixtureClock)}}
	tests := []struct {
		name          string
		params        url.Values
		before, after time.Duration
		wantErrors    []string
	}{
		{"defaults", nil, 2 * time.Minute, 30 * time.Minute, nil},
		{"empty uses defaults", url.Values{"frequencyMinutesBefore": {""}, "frequencyMinutesAfter": {""}}, 2 * time.Minute, 30 * time.Minute, nil},
		{"custom", url.Values{"frequencyMinutesBefore": {"10"}, "frequencyMinutesAfter": {"45"}}, 10 * time.Minute, 45 * time.Minute, nil},
		{"zero", url.Values{"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"}}, 0, 0, nil},
		{"capped", url.Values{"frequencyMinutesBefore": {"999999999"}, "frequencyMinutesAfter": {"999999999"}}, time.Duration(maxArrivalWindowMinutes) * time.Minute, time.Duration(maxArrivalWindowMinutes) * time.Minute, nil},
		{"invalid", url.Values{"frequencyMinutesBefore": {"abc"}, "frequencyMinutesAfter": {"1.5"}}, 2 * time.Minute, 30 * time.Minute, []string{"frequencyMinutesBefore", "frequencyMinutesAfter"}},
		{"negative", url.Values{"frequencyMinutesBefore": {"-1"}, "frequencyMinutesAfter": {"-2"}}, 2 * time.Minute, 30 * time.Minute, []string{"frequencyMinutesBefore", "frequencyMinutesAfter"}},
		{"integer overflow", url.Values{"frequencyMinutesBefore": {"999999999999999999999"}}, 2 * time.Minute, 30 * time.Minute, []string{"frequencyMinutesBefore"}},
	}
	for _, endpoint := range []string{"stop", "location"} {
		for _, tt := range tests {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				q := url.Values{"lat": {"37.7749"}, "lon": {"-122.4194"}}
				maps.Copy(q, tt.params)
				req := httptest.NewRequest(http.MethodGet, "/test?"+q.Encode(), nil)
				var before, after time.Duration
				var errors map[string][]string
				if endpoint == "stop" {
					params, errs := api.parseArrivalsAndDeparturesParams(req)
					before, after, errors = params.FrequencyBefore, params.FrequencyAfter, errs
				} else {
					params, errs := api.parseArrivalsForLocationParams(req)
					before, after, errors = params.FrequencyBefore, params.FrequencyAfter, errs
				}
				assert.Equal(t, tt.before, before)
				assert.Equal(t, tt.after, after)
				assert.Len(t, errors, len(tt.wantErrors))
				for _, field := range tt.wantErrors {
					assert.Contains(t, errors, field)
				}
			})
		}
	}
}

// Each agency has the same absolute arrivals, expressed in its own timezone.
// Querying either agency prefix must preserve both regular and frequency trips.
func TestArrivalFrequencyWindowsSharedStopTimezones(t *testing.T) {
	const secondAgency = "paris-agency"
	files := frequencyFixtureFiles()
	files["agency.txt"] += secondAgency + ",Paris Agency,http://example.com,Europe/Paris\n"
	for _, name := range []string{"routes.txt", "trips.txt", "stop_times.txt", "frequencies.txt"} {
		_, rows, ok := strings.Cut(files[name], "\n")
		require.True(t, ok)
		rows = strings.NewReplacer(
			freqAgencyID, secondAgency,
			freqRouteID, "paris-route",
			freqTripID, "paris-trip",
			freqExactTripID, "paris-exact-trip",
			freqNormalTripD, "paris-normal-trip",
			"freq-block-", "paris-block-",
		).Replace(rows)
		if name == "stop_times.txt" || name == "frequencies.txt" {
			// Paris is UTC+2 on this service date.
			rows = strings.NewReplacer("06:", "08:", "08:", "10:", "09:", "11:").Replace(rows)
		}
		files[name] += rows
	}
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "frequency-shared-timezones.zip", files)
	defer api.Shutdown()

	frequencyTrips := []string{freqTripID, freqExactTripID, "paris-trip", "paris-exact-trip"}
	regularTrips := []string{freqNormalTripD, "paris-normal-trip"}
	tests := []struct {
		name         string
		hour, second int
		params       url.Values
		want         []string
	}{
		{"wider frequency after", 5, 0, url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"},
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"60"},
		}, frequencyTrips},
		{"wider frequency before and regular match", 8, 0, url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"},
			"frequencyMinutesBefore": {"120"}, "frequencyMinutesAfter": {"0"},
		}, append(append([]string{}, frequencyTrips...), regularTrips...)},
		{"narrow frequency window preserves regular trips", 6, 1, url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"120"},
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
		}, regularTrips},
	}
	for _, agency := range []string{freqAgencyID, secondAgency} {
		for _, tt := range tests {
			t.Run(agency+"/"+tt.name, func(t *testing.T) {
				queryTime := time.Date(2025, 6, 12, tt.hour, 0, tt.second, 0, time.UTC)
				params := url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}}
				maps.Copy(params, tt.params)
				resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
					arrivalsAndDeparturesURL(utils.FormCombinedID(agency, freqStopAID), params))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				assertFrequencyWindowTrips(t, model.Data.Entry.ArrivalsAndDepartures, tt.want)
				for _, arrival := range model.Data.Entry.ArrivalsAndDepartures {
					wantHour := 6
					if arrival.Frequency == nil {
						wantHour = 8
					}
					assert.Equal(t, time.Date(2025, 6, 12, wantHour, 0, 0, 0, time.UTC).UnixMilli(), arrival.ScheduledArrivalTime.UnixMilli())
				}
			})
		}
	}
}

func TestArrivalFrequencyWindowReachesServiceDayTwo(t *testing.T) {
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:00:00", "24:00:00")
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:10:00", "24:10:00")
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:15:00", "24:15:00")
	files["frequencies.txt"] = strings.ReplaceAll(files["frequencies.txt"], "06:00:00,09:00:00", "23:00:00,26:00:00")
	queryTime := time.Date(2025, 6, 12, 23, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-day-two.zip", files)
	defer api.Shutdown()

	// The block runs 23:00-26:00 every day. A 2960 minute window from 23:00 on
	// Jun 12 ends 49h20m later, inside the Jun 14 block.
	params := url.Values{
		"minutesBefore":          {"0"},
		"minutesAfter":           {"0"},
		"frequencyMinutesBefore": {"0"},
		"frequencyMinutesAfter":  {"2960"},
	}
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, params)
			serviceDays := make(map[string]int)
			for _, arrival := range arrivals {
				serviceDays[arrival.ServiceDate.UTC().Format("2006-01-02")]++
			}
			assert.Positive(t, serviceDays["2025-06-12"], "day-0 frequency arrivals expected")
			assert.Positive(t, serviceDays["2025-06-13"], "day-one frequency arrivals expected")
			assert.Positive(t, serviceDays["2025-06-14"], "day-two frequency arrivals expected but never scanned")
			beyondTwoDays := 0
			for _, arrival := range arrivals {
				if arrival.ScheduledArrivalTime.Time.Sub(queryTime) >= 48*time.Hour {
					beyondTwoDays++
				}
			}
			assert.Positive(t, beyondTwoDays, "expected an arrival at least 48h out")
		})
	}
}

func TestArrivalWindowLookbackSpansMidnight(t *testing.T) {
	files := frequencyFixtureFiles()
	const lookbackTripID = "lookback-trip"
	files["trips.txt"] += freqRouteID + "," + freqServiceID + "," + lookbackTripID + ",Lookback Trip,0,lookback-block\n"
	// Import drops trips with fewer than two stop times, so the trip calls at
	// stop B after midnight; the 100 m radius never returns stop B arrivals.
	files["stop_times.txt"] += lookbackTripID + ",24:30:00,24:30:00," + freqStopAID + ",1\n"
	files["stop_times.txt"] += lookbackTripID + ",25:10:00,25:10:00," + freqStopBID + ",2\n"

	queryTime := time.Date(2025, 6, 13, 0, 10, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "lookback-midnight.zip", files)
	defer api.Shutdown()

	// minutesBefore=2865 reaches back to Jun 11 00:25, just before the 24:30
	// departure of the Jun 10 service day.
	params := url.Values{"minutesBefore": {"2865"}, "minutesAfter": {"0"}}
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, params)
			// 24:30 on the Jun 10 and Jun 11 service days, and 08:00 on Jun 11 and
			// Jun 12.
			assertFrequencyWindowTrips(t, arrivals, []string{
				lookbackTripID, lookbackTripID, freqNormalTripD, freqNormalTripD,
			})
		})
	}
}

// TestArrivalWindow_StopTimeSpanningQueryWindow verifies that a scheduled stop time
// spanning the entire query window is excluded by the endpoint filter (matching Java parity),
// but when its predicted arrival falls within the window, the wider SQL candidate query
// ensures the trip is retained.
func TestArrivalWindow_StopTimeSpanningQueryWindow(t *testing.T) {
	files := frequencyFixtureFiles()
	const spanningTripID = "spanning-trip"
	files["trips.txt"] += freqRouteID + "," + freqServiceID + "," + spanningTripID + ",Spanning Trip,0,span-block\n"
	files["stop_times.txt"] += spanningTripID + ",10:00:00,10:50:00," + freqStopAID + ",1\n"
	files["stop_times.txt"] += spanningTripID + ",11:00:00,11:00:00," + freqStopBID + ",2\n"

	queryTime := time.Date(2025, 6, 12, 10, 15, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "spanning-window.zip", files)
	defer api.Shutdown()

	params := url.Values{
		"time":          {fmt.Sprint(queryTime.UnixMilli())},
		"minutesBefore": {"5"},
		"minutesAfter":  {"5"},
	}

	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint+"/scheduled_spanning_excluded", func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, params)
			assertFrequencyWindowTrips(t, arrivals, []string{})
		})
	}

	delay := 12 * time.Minute
	stopID := freqStopAID
	seq := uint32(1)
	api.GtfsManager.MockAddTripUpdate(spanningTripID, nil, []gtfs.StopTimeUpdate{
		{StopID: &stopID, StopSequence: &seq, Arrival: &gtfs.StopTimeEvent{Delay: &delay}},
	})
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint+"/predicted_in_window_included", func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, params)
			assertFrequencyWindowTrips(t, arrivals, []string{spanningTripID})
		})
	}
}

// TestArrivalWindow_RunningLateAndEarlyCandidates verifies that, like Java,
// the candidate search is padded by runningLate before and runningEarly after
// the requested window, so a bus whose scheduled time falls outside the window
// is still returned when its predicted time falls inside it.
func TestArrivalWindow_RunningLateAndEarlyCandidates(t *testing.T) {
	// Query at 10:15 with a ±5 minute window: 10:10–10:20. Padded by
	// runningLate (30m) and runningEarly (10m), the search is 09:40–10:30.
	tests := []struct {
		name         string
		tripID       string
		scheduledAtA string
		delay        *time.Duration
		wantIncluded bool
	}{
		{"late_bus_predicted_in_window", "late-trip", "10:00:00", ptrDuration(12 * time.Minute), true},
		{"early_bus_predicted_in_window", "early-trip", "10:25:00", ptrDuration(-7 * time.Minute), true},
		{"late_bus_without_prediction", "unpredicted-trip", "10:00:00", nil, false},
		{"beyond_running_late_buffer", "very-late-trip", "09:35:00", ptrDuration(40 * time.Minute), false},
		{"beyond_running_early_buffer", "very-early-trip", "10:31:00", ptrDuration(-12 * time.Minute), false},
	}

	files := frequencyFixtureFiles()
	for _, tc := range tests {
		files["trips.txt"] += freqRouteID + "," + freqServiceID + "," + tc.tripID + ",Buffered Trip,0," + tc.tripID + "-block\n"
		files["stop_times.txt"] += tc.tripID + "," + tc.scheduledAtA + "," + tc.scheduledAtA + "," + freqStopAID + ",1\n"
		files["stop_times.txt"] += tc.tripID + ",11:00:00,11:00:00," + freqStopBID + ",2\n"
	}

	queryTime := time.Date(2025, 6, 12, 10, 15, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "running-window.zip", files)
	defer api.Shutdown()

	stopID := freqStopAID
	firstStop := uint32(1)
	for _, tc := range tests {
		if tc.delay == nil {
			continue
		}
		api.GtfsManager.MockAddTripUpdate(tc.tripID, nil, []gtfs.StopTimeUpdate{
			{StopID: &stopID, StopSequence: &firstStop, Arrival: &gtfs.StopTimeEvent{Delay: tc.delay}},
		})
	}
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// The frequency window is pinned too: its 30-minute default would
	// otherwise widen the search past the early bus on its own.
	params := url.Values{
		"time":                   {fmt.Sprint(queryTime.UnixMilli())},
		"minutesBefore":          {"5"},
		"minutesAfter":           {"5"},
		"frequencyMinutesBefore": {"5"},
		"frequencyMinutesAfter":  {"5"},
	}
	for _, endpoint := range []string{"stop", "location"} {
		arrivals := frequencyWindowArrivals(t, api, endpoint, params)
		for _, tc := range tests {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				assert.Equal(t, tc.wantIncluded, arrivalsIncludeTrip(t, arrivals, tc.tripID))
			})
		}
	}
}

func TestArrivalWindow_RunningEarlyCrossesMidnight(t *testing.T) {
	// A 00:02 trip running 9 minutes early is predicted at 23:53, inside the
	// 23:45-23:55 window, but belongs to the next service day.
	files := frequencyFixtureFiles()
	files["trips.txt"] += freqRouteID + "," + freqServiceID + ",early-midnight-trip,Buffered Trip,0,early-midnight-block\n"
	files["stop_times.txt"] += "early-midnight-trip,00:02:00,00:02:00," + freqStopAID + ",1\n"
	files["stop_times.txt"] += "early-midnight-trip,11:00:00,11:00:00," + freqStopBID + ",2\n"

	queryTime := time.Date(2025, 6, 12, 23, 50, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "early-midnight-window.zip", files)
	defer api.Shutdown()

	stopID := freqStopAID
	firstStop := uint32(1)
	api.GtfsManager.MockAddTripUpdate("early-midnight-trip", nil, []gtfs.StopTimeUpdate{
		{StopID: &stopID, StopSequence: &firstStop, Arrival: &gtfs.StopTimeEvent{Delay: ptrDuration(-9 * time.Minute)}},
	})
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	params := url.Values{
		"time":                   {fmt.Sprint(queryTime.UnixMilli())},
		"minutesBefore":          {"5"},
		"minutesAfter":           {"5"},
		"frequencyMinutesBefore": {"5"},
		"frequencyMinutesAfter":  {"5"},
	}
	for _, endpoint := range []string{"stop", "location"} {
		arrivals := frequencyWindowArrivals(t, api, endpoint, params)
		assert.True(t, arrivalsIncludeTrip(t, arrivals, "early-midnight-trip"),
			"arrival predicted at 23:53 (scheduled 00:02 on the next service day, 9 min early) should be returned")
	}
}

func arrivalsIncludeTrip(t *testing.T, arrivals []models.ArrivalAndDeparture, tripID string) bool {
	t.Helper()
	for _, arrival := range arrivals {
		_, id, err := utils.ExtractAgencyIDAndCodeID(arrival.TripID)
		require.NoError(t, err)
		if id == tripID {
			return true
		}
	}
	return false
}

// referencedStopCombinedIDs returns the combined IDs of the stops in a references block.
func referencedStopCombinedIDs(stops []models.Stop) []string {
	ids := make([]string, 0, len(stops))
	for _, stop := range stops {
		ids = append(ids, stop.ID)
	}
	return ids
}

func TestArrivalWindowScheduledArrivalBeyond24Hours(t *testing.T) {
	files := frequencyFixtureFiles()
	queryTime := time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "beyond-24h.zip", files)
	defer api.Shutdown()

	params := url.Values{
		"time":          {fmt.Sprint(queryTime.UnixMilli())},
		"minutesBefore": {"0"},
		"minutesAfter":  {"3000"},
	}
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, params)
			beyond := 0
			for _, arrival := range arrivals {
				if arrival.ScheduledArrivalTime.Time.Sub(queryTime) > 24*time.Hour {
					beyond++
				}
			}
			assert.Positive(t, beyond, "expected a scheduled arrival more than 24h after the query")
		})
	}
}

func TestArrivalWindowBlockDelay(t *testing.T) {
	lateQuery := nearbyIntervalClock.Add(10 * time.Minute)
	earlyQuery := nearbyIntervalClock.Add(-36 * time.Minute)
	for _, tc := range []struct {
		name       string
		query      time.Time
		updateTrip string
		delay      time.Duration
		want       string
	}{
		{"late inherited", lateQuery, "prior", 15 * time.Minute, "12:17"},
		{"early inherited", earlyQuery, "prior", -6 * time.Minute, "11:56"},
		{"late direct", lateQuery, "A", 15 * time.Minute, "12:17"},
		{"early direct", earlyQuery, "A", -6 * time.Minute, "11:56"},
		{"before window without update", lateQuery, "", 0, ""},
		{"after window without update", earlyQuery, "", 0, ""},
		{"inherited outside window", lateQuery, "prior", time.Minute, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(tc.query), "block-window.zip", blockWindowFiles("12:00:00"))
			if tc.updateTrip != "" {
				api.GtfsManager.MockAddTripUpdate(tc.updateTrip, &tc.delay, nil)
			}
			assertBlockWindowArrival(t, api, tc.query, "", tc.want)
		})
	}
}

// TestArrivalWindowBlockDelaySlack covers a layover that shortens the inherited
// delay: 12:02 plus 25 minutes is past the window's 12:20 end, but the bus makes
// up ten of them between the trips.
func TestArrivalWindowBlockDelaySlack(t *testing.T) {
	query := nearbyIntervalClock.Add(10 * time.Minute)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(query), "block-window-slack.zip", blockWindowFiles("11:50:00"))
	delay := 25 * time.Minute
	api.GtfsManager.MockAddTripUpdate("prior", &delay, nil)
	assertBlockWindowArrival(t, api, query, "&minutesBefore=0&minutesAfter=10", "12:17")
}

// TestArrivalWindowBlockDelayLaterTrip covers blocks where a later trip also has
// an update, whose deviation is the block's but not the one that applies here.
func TestArrivalWindowBlockDelayLaterTrip(t *testing.T) {
	query := nearbyIntervalClock.Add(10 * time.Minute)
	late, nearlyOnTime, onTime := 15*time.Minute, time.Minute, time.Duration(0)
	update := func(tripID, vehicleID string, delay *time.Duration, updates ...gtfs.StopTimeUpdate) gtfs.Trip {
		trip := gtfs.Trip{ID: gtfs.TripID{ID: tripID}, Delay: delay, StopTimeUpdates: updates, IsEntityInMessage: true}
		if vehicleID != "" {
			trip.Vehicle = &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: vehicleID}}
		}
		return trip
	}
	stopDelay := func(stopID string, delay *time.Duration) gtfs.StopTimeUpdate {
		return gtfs.StopTimeUpdate{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Delay: delay}}
	}
	for _, tc := range []struct {
		name    string
		updates []gtfs.Trip
		want    string
	}{
		{"another vehicle on time", []gtfs.Trip{update("prior", "bus1", &late), update("next", "bus2", &onTime)}, "12:17"},
		{"another vehicle late", []gtfs.Trip{update("prior", "bus1", &nearlyOnTime), update("next", "bus2", &late)}, ""},
		{"stop updates of one vehicle", []gtfs.Trip{
			update("prior", "", nil, stopDelay("x", &late)),
			update("next", "", nil, stopDelay("y", &onTime)),
		}, "12:17"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := blockWindowFiles("12:00:00")
			files["trips.txt"] += "bus,svc,next,one\n"
			files["stop_times.txt"] = strings.Replace(files["stop_times.txt"], "A,12:20:00,12:20:00,y,3\n", "A,12:05:00,12:05:00,y,3\n", 1) +
				"next,12:10:00,12:10:00,y,1\nnext,12:30:00,12:30:00,x,2\n"
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(query), "block-window-later.zip", files)
			for _, trip := range tc.updates {
				api.GtfsManager.MockAddFullTripUpdate(trip)
			}
			assertBlockWindowArrival(t, api, query, "", tc.want)
		})
	}
}

// blockWindowFiles is a two-trip block: "prior" ends at stop x at priorEnd, and
// "A" leaves x at 12:00 and serves the queried stop s at 12:02.
func blockWindowFiles(priorEnd string) map[string]string {
	files := nearbyIntervalFiles()
	files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\ns,Platform,37,-122\nx,Transfer,37.01,-122\ny,Terminal,37.02,-122\n"
	files["trips.txt"] = "route_id,service_id,trip_id,block_id\nbus,svc,prior,one\nbus,svc,A,one\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		"prior,11:20:00,11:20:00,y,1\nprior," + priorEnd + "," + priorEnd + ",x,2\n" +
		"A,12:00:00,12:00:00,x,1\nA,12:02:00,12:02:00,s,2\nA,12:20:00,12:20:00,y,3\n"
	return files
}

// assertBlockWindowArrival checks that both arrivals endpoints return only trip
// A, predicted at want (15:04), or nothing when want is empty.
func assertBlockWindowArrival(t *testing.T, api *RestAPI, queryTime time.Time, params, want string) {
	t.Helper()
	query := fmt.Sprintf("?key=TEST&time=%d%s", queryTime.UnixMilli(), params)
	stopResp, stop := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		"/api/where/arrivals-and-departures-for-stop/ni-agency_s.json"+query)
	require.Equal(t, http.StatusOK, stopResp.StatusCode)
	locResp, loc := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api,
		"/api/where/arrivals-and-departures-for-location.json"+query+"&lat=37&lon=-122&radius=20")
	require.Equal(t, http.StatusOK, locResp.StatusCode)

	for endpoint, arrivals := range map[string][]models.ArrivalAndDeparture{
		"stop":     stop.Data.Entry.ArrivalsAndDepartures,
		"location": loc.Data.Entry.ArrivalsAndDepartures,
	} {
		if want == "" {
			assert.Empty(t, arrivals, endpoint)
			continue
		}
		if assert.Len(t, arrivals, 1, endpoint) {
			assert.Equal(t, "ni-agency_A", arrivals[0].TripID, endpoint)
			assert.True(t, arrivals[0].Predicted, endpoint)
			assert.Equal(t, want, arrivals[0].PredictedArrivalTime.UTC().Format("15:04"), endpoint)
		}
	}
}
