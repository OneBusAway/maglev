package restapi

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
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
	// The last exact_times departure is 08:30, because end_time is exclusive.
	headwayTrip := []string{freqTripID}
	tests := []struct {
		name      string
		timeOfDay string
		params    url.Values
		want      []string
	}{
		{"default before boundary", "09:02:00", nil, headwayTrip},
		{"default before includes last exact departure", "08:32:00", nil, frequencyTrips},
		{"default before excludes last exact departure", "08:33:00", nil, headwayTrip},
		{"default before excludes regular-window match", "09:03:00", nil, nil},
		{"default after boundary", "05:30:00", nil, frequencyTrips},
		{"default after excludes regular-window match", "05:29:00", nil, nil},
		{"wider before does not widen regular window", "10:00:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesBefore": {"60"}, "frequencyMinutesAfter": {"0"},
		}, headwayTrip},
		{"wider before retrieves both frequency and normal trips", "09:05:00", url.Values{
			"minutesBefore": {"65"}, "minutesAfter": {"0"}, "frequencyMinutesBefore": {"10"}, "frequencyMinutesAfter": {"0"},
		}, []string{freqTripID, freqNormalTripD}},
		{"wider after does not widen regular window", "05:00:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"180"},
		}, frequencyTrips},
		{"narrower before excludes frequency trips", "09:05:00", url.Values{
			"minutesBefore": {"10"}, "frequencyMinutesBefore": {"4"},
		}, nil},
		{"custom before boundary", "09:05:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesBefore": {"5"},
		}, headwayTrip},
		{"custom after boundary", "05:45:00", url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"15"},
		}, frequencyTrips},
		{"narrower after preserves regular trips", "05:55:00", url.Values{
			"minutesAfter": {"180"}, "frequencyMinutesAfter": {"4"},
		}, []string{freqNormalTripD}},
		{"zero frequency window includes exact instant", "09:00:00", url.Values{
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
		}, headwayTrip},
		{"zero frequency window excludes nearby instant", "09:00:01", url.Values{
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
				arrivals := frequencyWindowArrivals(t, api, endpoint, params)
				assertFrequencyWindowTrips(t, arrivals, []string{freqTripID})
				require.Len(t, arrivals, 1)
				if event == "arrival" {
					assert.Equal(t, arrivals[0].PredictedArrivalTime.UnixMilli(), arrivals[0].ScheduledArrivalTime.UnixMilli())
				} else {
					assert.Equal(t, arrivals[0].PredictedDepartureTime.UnixMilli(), arrivals[0].ScheduledDepartureTime.UnixMilli())
				}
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
				"minutesBefore": {"0"}, "minutesAfter": {"0"}, "frequencyMinutesAfter": {"15"},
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
	// At end_time (09:00:00), projected departure clamps to 09:00:00 while projected
	// arrival is 08:59:00 due to the 1m dwell, matching [09:00, 09:00] via departure alone.
	queryTime := time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-departure.zip", files)
	defer api.Shutdown()
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{
				"minutesBefore": {"0"}, "minutesAfter": {"0"},
				"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"0"},
			})
			assertFrequencyWindowTrips(t, arrivals, []string{freqTripID})
			require.Len(t, arrivals, 1)
			assert.Equal(t, time.Date(2025, 6, 12, 8, 59, 0, 0, time.UTC).UnixMilli(), arrivals[0].ScheduledArrivalTime.UnixMilli())
			assert.Equal(t, time.Date(2025, 6, 12, 9, 0, 0, 0, time.UTC).UnixMilli(), arrivals[0].ScheduledDepartureTime.UnixMilli())
		})
	}
}

// TestArrivalExactTimesFrequencyDwell pins exact_times=1 arrival and departure
// times with non-zero stop dwell.
func TestArrivalExactTimesFrequencyDwell(t *testing.T) {
	files := frequencyFixtureFiles()
	files["stop_times.txt"] = strings.ReplaceAll(files["stop_times.txt"], "06:00:00,06:00:00,"+freqStopAID, "06:00:00,06:02:00,"+freqStopAID)
	// Query at 06:30 for exact-times trip with 30m headway and 2m dwell.
	// start_time is the departure from the first stop, so the slot is 06:28
	// arrival, 06:30 departure.
	queryTime := time.Date(2025, 6, 12, 6, 30, 0, 0, time.UTC)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-exact-dwell.zip", files)
	defer api.Shutdown()
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{
				"time":                   {fmt.Sprint(queryTime.UnixMilli())},
				"minutesBefore":          {"0"},
				"minutesAfter":           {"0"},
				"frequencyMinutesBefore": {"0"},
				"frequencyMinutesAfter":  {"0"},
			})
			for _, arrival := range arrivals {
				_, id, err := utils.ExtractAgencyIDAndCodeID(arrival.TripID)
				require.NoError(t, err)
				if id == freqExactTripID {
					assert.Equal(t, time.Date(2025, 6, 12, 6, 28, 0, 0, time.UTC).UnixMilli(), arrival.ScheduledArrivalTime.UnixMilli())
					assert.Equal(t, time.Date(2025, 6, 12, 6, 30, 0, 0, time.UTC).UnixMilli(), arrival.ScheduledDepartureTime.UnixMilli())
				}
			}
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
		wantFreqHour int
		params       url.Values
		want         []string
	}{
		{"wider frequency after", 5, 0, 6, url.Values{
			"minutesBefore": {"0"}, "minutesAfter": {"0"},
			"frequencyMinutesBefore": {"0"}, "frequencyMinutesAfter": {"60"},
		}, frequencyTrips},
		{"wider frequency before and regular match", 10, 0, 9, url.Values{
			"minutesBefore": {"120"}, "minutesAfter": {"0"},
			"frequencyMinutesBefore": {"60"}, "frequencyMinutesAfter": {"0"},
		}, []string{freqTripID, "paris-trip", freqNormalTripD, "paris-normal-trip"}},
		{"narrow frequency window preserves regular trips", 6, 1, 0, url.Values{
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
					wantHour := tt.wantFreqHour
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

// TestArrivalFrequencyMidInterval verifies that frequency-based trips remain
// surfaced throughout their active frequencies.txt interval after template
// stop_times pass, projecting scheduled times as clamp(queryTime+headway/2,
// startTime, endTime) across both stop and location endpoints.
func TestArrivalFrequencyMidInterval(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	stopBURL := func(params url.Values) string {
		return arrivalsAndDeparturesURL(utils.FormCombinedID(freqAgencyID, freqStopBID), params)
	}

	tests := []struct {
		name      string
		timeOfDay string
		endpoint  string
		wantTimes map[string]string
	}{
		{
			name:      "early mid-interval stop",
			timeOfDay: "06:40:00",
			endpoint:  "stop",
			wantTimes: map[string]string{
				freqTripID:      "06:45:00",
				freqExactTripID: "07:00:00",
			},
		},
		{
			name:      "early mid-interval location",
			timeOfDay: "06:40:00",
			endpoint:  "location",
			wantTimes: map[string]string{
				freqTripID:      "06:45:00",
				freqExactTripID: "07:00:00",
			},
		},
		{
			name:      "mid-interval with normal trip stop",
			timeOfDay: "07:30:00",
			endpoint:  "stop",
			wantTimes: map[string]string{
				freqTripID:      "07:35:00",
				freqExactTripID: "07:30:00",
				freqNormalTripD: "08:00:00",
			},
		},
		{
			name:      "mid-interval with normal trip location",
			timeOfDay: "07:30:00",
			endpoint:  "location",
			wantTimes: map[string]string{
				freqTripID:      "07:35:00",
				freqExactTripID: "07:30:00",
				freqNormalTripD: "08:00:00",
			},
		},
		{
			name:      "late interval clamps to end_time stop",
			timeOfDay: "08:50:00",
			endpoint:  "stop",
			wantTimes: map[string]string{
				freqTripID: "08:55:00",
			},
		},
		{
			name:      "late interval clamps to end_time location",
			timeOfDay: "08:50:00",
			endpoint:  "location",
			wantTimes: map[string]string{
				freqTripID: "08:55:00",
			},
		},
		{
			name:      "pre-start clamps to start_time",
			timeOfDay: "05:35:00",
			endpoint:  "stop",
			wantTimes: map[string]string{
				freqTripID:      "06:00:00",
				freqExactTripID: "06:00:00",
			},
		},
		{
			name:      "after interval excludes frequency trips",
			timeOfDay: "09:05:00",
			endpoint:  "stop",
			wantTimes: map[string]string{},
		},
		{
			name:      "downstream stop B stays active mid-interval",
			timeOfDay: "07:30:00",
			endpoint:  "stopB",
			wantTimes: map[string]string{
				freqTripID:      "07:35:00",
				freqExactTripID: "07:45:00",
			},
		},
		{
			name:      "downstream stop B active just after raw end_time",
			timeOfDay: "09:05:00",
			endpoint:  "stopB",
			wantTimes: map[string]string{
				freqTripID: "09:10:00",
			},
		},
		{
			name:      "downstream stop B excluded after shifted end_time",
			timeOfDay: "09:20:00",
			endpoint:  "stopB",
			wantTimes: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queryTime, err := time.Parse("2006-01-02 15:04:05", "2025-06-12 "+tt.timeOfDay)
			require.NoError(t, err)
			params := url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}}

			var arrivals []models.ArrivalAndDeparture
			if tt.endpoint == "stopB" {
				resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, stopBURL(params))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				arrivals = model.Data.Entry.ArrivalsAndDepartures
			} else {
				arrivals = frequencyWindowArrivals(t, api, tt.endpoint, params)
			}

			gotTimes := make(map[string]string, len(arrivals))
			for _, arrival := range arrivals {
				_, id, err := utils.ExtractAgencyIDAndCodeID(arrival.TripID)
				require.NoError(t, err)
				gotTimes[id] = time.UnixMilli(arrival.ScheduledArrivalTime.UnixMilli()).UTC().Format("15:04:05")
				if id != freqNormalTripD {
					require.NotNil(t, arrival.Frequency)
					assert.Equal(t, arrival.ScheduledArrivalTime.UnixMilli(), arrival.ScheduledDepartureTime.UnixMilli())
				} else {
					assert.Nil(t, arrival.Frequency)
				}
			}
			assert.Equal(t, tt.wantTimes, gotTimes)
		})
	}
}

// TestArrivalFrequencyMultipleWindowsAndDwell verifies selecting the active
// frequency window among multiple windows on a single trip and preserving stop
// dwell time between projected arrival and departure.
func TestArrivalFrequencyMultipleWindowsAndDwell(t *testing.T) {
	files := frequencyFixtureFiles()
	files["trips.txt"] = "route_id,service_id,trip_id,trip_headsign,direction_id,block_id\n" +
		freqRouteID + "," + freqServiceID + "," + freqTripID + ",Downtown via Freq,0,freq-block-1\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		freqTripID + ",06:00:00,06:02:00," + freqStopAID + ",1\n" +
		freqTripID + ",06:10:00,06:10:00," + freqStopBID + ",2\n"
	files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" +
		freqTripID + ",06:00:00,09:00:00,600,0\n" +
		freqTripID + ",16:00:00,19:00:00,1200,0\n"

	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "frequency-multi-window.zip", files)
	defer api.Shutdown()

	tests := []struct {
		name        string
		timeOfDay   string
		wantCount   int
		wantArr     string
		wantDep     string
		wantHeadway int64
	}{
		{
			name:        "morning window selected with dwell preserved",
			timeOfDay:   "07:30:00",
			wantCount:   1,
			wantArr:     "07:33:00",
			wantDep:     "07:35:00",
			wantHeadway: 600,
		},
		{
			name:      "midday gap returns no arrivals",
			timeOfDay: "12:00:00",
			wantCount: 0,
		},
		{
			name:        "evening window selected with dwell preserved",
			timeOfDay:   "17:30:00",
			wantCount:   1,
			wantArr:     "17:38:00",
			wantDep:     "17:40:00",
			wantHeadway: 1200,
		},
	}

	for _, endpoint := range []string{"stop", "location"} {
		for _, tt := range tests {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				queryTime, err := time.Parse("2006-01-02 15:04:05", "2025-06-12 "+tt.timeOfDay)
				require.NoError(t, err)
				arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{
					"time": {fmt.Sprint(queryTime.UnixMilli())},
				})
				require.Len(t, arrivals, tt.wantCount)
				if tt.wantCount == 0 {
					return
				}
				a := arrivals[0]
				require.NotNil(t, a.Frequency)
				assert.Equal(t, time.Duration(tt.wantHeadway)*time.Second, a.Frequency.Headway.Duration)
				assert.Equal(t, tt.wantArr, time.UnixMilli(a.ScheduledArrivalTime.UnixMilli()).UTC().Format("15:04:05"))
				assert.Equal(t, tt.wantDep, time.UnixMilli(a.ScheduledDepartureTime.UnixMilli()).UTC().Format("15:04:05"))
			})
		}
	}
}

// TestArrivalFrequencySingleArrivalEndpoint verifies that the single-arrival
// endpoint (/arrival-and-departure-for-stop) projects the same scheduled times
// as the plural endpoint for frequency trips.
func TestArrivalFrequencySingleArrivalEndpoint(t *testing.T) {
	api := createTestApiWithFrequencyData(t)
	defer api.Shutdown()

	queryTime, err := time.Parse("2006-01-02 15:04:05", "2025-06-12 07:30:00")
	require.NoError(t, err)

	stopID := utils.FormCombinedID(freqAgencyID, freqStopAID)
	tripID := utils.FormCombinedID(freqAgencyID, freqTripID)
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)

	endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
		stopID, tripID, serviceDate.UnixMilli(), queryTime.UnixMilli())
	resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	entry := model.Data.Entry
	require.NotNil(t, entry.Frequency)
	assert.Equal(t, "07:35:00", time.UnixMilli(entry.ScheduledArrivalTime.UnixMilli()).UTC().Format("15:04:05"))
	assert.Equal(t, "07:35:00", time.UnixMilli(entry.ScheduledDepartureTime.UnixMilli()).UTC().Format("15:04:05"))
}

// TestArrivalFrequencySkippedVisit verifies that a mid-interval frequency visit
// marked SKIPPED by a fresh GTFS-RT update is omitted from both stop and
// location arrival lists and returns 404 on the single-arrival endpoint.
func TestArrivalFrequencySkippedVisit(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	queryTime := serviceDate.Add(6*time.Hour + 45*time.Minute)
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-skipped.zip", frequencyFixtureFiles())
	defer api.Shutdown()

	params := url.Values{"time": {fmt.Sprintf("%d", queryTime.UnixMilli())}}
	assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, "stop", params), []string{freqTripID, freqExactTripID})

	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:        gtfs.TripID{ID: freqTripID, HasStartDate: true, StartDate: serviceDate},
		Timestamp: &queryTime,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{
			StopSequence:         proto.Uint32(1),
			ScheduleRelationship: gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED,
		}},
	}})

	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			assertFrequencyWindowTrips(t, frequencyWindowArrivals(t, api, endpoint, params), []string{freqExactTripID})
		})
	}

	single := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
		utils.FormCombinedID(freqAgencyID, freqStopAID),
		utils.FormCombinedID(freqAgencyID, freqTripID),
		serviceDate.UnixMilli(),
		queryTime.UnixMilli(),
	)
	singleResp, _ := callAPIHandler[ArrivalAndDepartureResponse](t, api, single)
	assert.Equal(t, http.StatusNotFound, singleResp.StatusCode)
}

// TestArrivalFrequencyDiscardedPrediction verifies that a frequency trip whose
// update is more than an hour late falls back to its projected schedule, as
// Java does when blockNotActive drops the record. A prediction that is kept
// replaces the scheduled time (setPredictedArrivalTimeForInstance).
func TestArrivalFrequencyDiscardedPrediction(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	queryTime := serviceDate.Add(6*time.Hour + 45*time.Minute)
	projected := queryTime.Add(5 * time.Minute)
	tests := []struct {
		name          string
		delay         time.Duration
		wantScheduled time.Time
		wantPredicted bool
	}{
		{"kept prediction replaces the schedule", 55 * time.Minute, serviceDate.Add(6*time.Hour + 55*time.Minute), true},
		{"discarded prediction inside the window", 70 * time.Minute, projected, false},
		{"discarded prediction outside the window", 3 * time.Hour, projected, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-discarded.zip", frequencyFixtureFiles())
			defer api.Shutdown()
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
				ID:        gtfs.TripID{ID: freqTripID, HasStartDate: true, StartDate: serviceDate},
				Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "freq-vehicle"}},
				Timestamp: &queryTime,
				Delay:     &tt.delay,
			}})

			check := func(t *testing.T, arrival models.ArrivalAndDeparture) {
				t.Helper()
				assert.Equal(t, tt.wantPredicted, arrival.Predicted)
				assert.Equal(t, tt.wantScheduled, arrival.ScheduledArrivalTime.UTC())
				assert.Equal(t, tt.wantScheduled, arrival.ScheduledDepartureTime.UTC())
				if tt.wantPredicted {
					assert.Equal(t, tt.wantScheduled, arrival.PredictedArrivalTime.UTC())
				} else {
					assert.True(t, arrival.PredictedArrivalTime.IsZero())
				}
			}
			params := url.Values{"time": {fmt.Sprintf("%d", queryTime.UnixMilli())}}
			for _, endpoint := range []string{"stop", "location"} {
				t.Run(endpoint, func(t *testing.T) {
					arrivals := frequencyWindowArrivals(t, api, endpoint, params)
					i := slices.IndexFunc(arrivals, func(a models.ArrivalAndDeparture) bool {
						return a.TripID == utils.FormCombinedID(freqAgencyID, freqTripID)
					})
					require.GreaterOrEqual(t, i, 0, "the frequency trip must stay listed")
					check(t, arrivals[i])
				})
			}
			t.Run("single", func(t *testing.T) {
				resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, fmt.Sprintf(
					"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
					utils.FormCombinedID(freqAgencyID, freqStopAID), utils.FormCombinedID(freqAgencyID, freqTripID),
					serviceDate.UnixMilli(), queryTime.UnixMilli()))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				check(t, model.Data.Entry)
			})
		})
	}
}

// frequencyRowTimes returns "scheduled time/frequency start" for each arrival of tripID.
func frequencyRowTimes(arrivals []models.ArrivalAndDeparture, tripID string) []string {
	got := []string{}
	for _, a := range arrivals {
		if a.TripID == utils.FormCombinedID(freqAgencyID, tripID) {
			got = append(got, a.ScheduledArrivalTime.UTC().Format("15:04")+"/"+time.UnixMilli(a.Frequency.StartTime.UnixMilli()).UTC().Format("15:04"))
		}
	}
	return got
}

// assertStatusFrequencies checks that a trip status reports its arrival's interval.
func assertStatusFrequencies(t *testing.T, arrivals []models.ArrivalAndDeparture) {
	t.Helper()
	for _, a := range arrivals {
		if a.TripStatus.Frequency != nil {
			assert.Equal(t, a.Frequency, a.TripStatus.Frequency)
		}
	}
}

// TestArrivalFrequencyIntervals verifies that each frequency interval of a trip
// is checked on its own, with its window shifted by the stop's offset, and that
// an exact_times interval has no departure at or after its end_time.
func TestArrivalFrequencyIntervals(t *testing.T) {
	const adjacent = freqTripID + ",06:00:00,09:00:00,600,0\n" + freqTripID + ",09:00:00,12:00:00,1200,0\n"
	const split = freqTripID + ",06:00:00,07:00:00,600,0\n" + freqTripID + ",08:00:00,09:00:00,600,0\n"
	const hourLater = freqTripID + ",06:00:00,06:00:00," + freqStopBID + ",1\n" + freqTripID + ",07:00:00,07:00:00," + freqStopAID + ",2\n"
	tests := []struct {
		name, frequencies, stopTimes, tripID string
		at                                   time.Duration
		want                                 []string
		wantSingle                           string
	}{
		{"both intervals near the change", adjacent, "", freqTripID, 8*time.Hour + 55*time.Minute, []string{"09:00/06:00", "09:05/09:00"}, "09:00/06:00"},
		{"one interval away from the change", adjacent, "", freqTripID, 7 * time.Hour, []string{"07:05/06:00"}, "07:05/06:00"},
		{"exact departure before end_time", freqExactTripID + ",06:00:00,08:55:00,1800,1\n", "", freqExactTripID, 8*time.Hour + 20*time.Minute, []string{"08:30/06:00"}, "08:30/06:00"},
		{"no exact departure at end_time off the grid", freqExactTripID + ",06:00:00,08:55:00,1800,1\n", "", freqExactTripID, 8*time.Hour + 50*time.Minute, []string{}, "08:30/06:00"},
		{"no exact departure at end_time on the grid", freqExactTripID + ",06:00:00,09:00:00,1800,1\n", "", freqExactTripID, 8*time.Hour + 50*time.Minute, []string{}, "08:30/06:00"},
		{"exact interval change departs once", freqExactTripID + ",06:00:00,09:00:00,1800,1\n" + freqExactTripID + ",09:00:00,12:00:00,1200,1\n", "", freqExactTripID, 8*time.Hour + 50*time.Minute, []string{"09:00/09:00"}, "09:00/09:00"},
		{"trip still running after its interval", split, hourLater, freqTripID, 7*time.Hour + 50*time.Minute, []string{"07:55/06:00"}, "07:55/06:00"},
		{"earlier interval still current at a downstream stop", adjacent, hourLater, freqTripID, 9*time.Hour + 30*time.Minute, []string{"09:35/06:00", "10:00/09:00"}, "09:35/06:00"},
		{"later interval at a downstream stop", split, hourLater, freqTripID, 9*time.Hour + 30*time.Minute, []string{"09:35/08:00"}, "09:35/08:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := frequencyFixtureFiles()
			files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" + tt.frequencies
			if tt.stopTimes != "" {
				files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" + tt.stopTimes
			}
			serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
			queryTime := serviceDate.Add(tt.at)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-intervals.zip", files)
			defer api.Shutdown()
			params := url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}}
			for _, endpoint := range []string{"stop", "location"} {
				t.Run(endpoint, func(t *testing.T) {
					arrivals := frequencyWindowArrivals(t, api, endpoint, params)
					assert.Equal(t, tt.want, frequencyRowTimes(arrivals, tt.tripID))
					assertStatusFrequencies(t, arrivals)
				})
			}
			t.Run("single", func(t *testing.T) {
				resp, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, fmt.Sprintf(
					"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
					utils.FormCombinedID(freqAgencyID, freqStopAID), utils.FormCombinedID(freqAgencyID, tt.tripID),
					serviceDate.UnixMilli(), queryTime.UnixMilli()))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				arrivals := []models.ArrivalAndDeparture{model.Data.Entry}
				assert.Equal(t, []string{tt.wantSingle}, frequencyRowTimes(arrivals, tt.tripID))
				assertStatusFrequencies(t, arrivals)
			})
		})
	}
}

// TestArrivalFrequencyIntervalsPredictedOnce verifies that a prediction, which
// describes one run of the trip, is not repeated for each interval in the window.
func TestArrivalFrequencyIntervalsPredictedOnce(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	queryTime := serviceDate.Add(8*time.Hour + 55*time.Minute)
	files := frequencyFixtureFiles()
	files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" +
		freqTripID + ",06:00:00,09:00:00,600,0\n" + freqTripID + ",09:00:00,12:00:00,1200,0\n"
	// The template departs at 08:40, so a 20 minute delay is inside the window.
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		freqTripID + ",08:40:00,08:40:00," + freqStopAID + ",1\n" + freqTripID + ",08:50:00,08:50:00," + freqStopBID + ",2\n"
	delay := 20 * time.Minute
	update := gtfs.Trip{
		ID:                gtfs.TripID{ID: freqTripID, HasStartDate: true, StartDate: serviceDate},
		Vehicle:           &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "freq-vehicle"}},
		Timestamp:         &queryTime,
		IsEntityInMessage: true,
	}
	tripDelay, stopDelay := update, update
	tripDelay.Delay = &delay
	// Only the later stop has a time, so stop A is predicted from the trip status.
	stopDelay.StopTimeUpdates = []gtfs.StopTimeUpdate{{StopSequence: proto.Uint32(2), Arrival: &gtfs.StopTimeEvent{Delay: &delay}}}
	for name, trip := range map[string]gtfs.Trip{"trip delay": tripDelay, "delay from the trip status": stopDelay} {
		t.Run(name, func(t *testing.T) {
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-predicted-once.zip", files)
			defer api.Shutdown()
			api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{trip})
			for _, endpoint := range []string{"stop", "location"} {
				t.Run(endpoint, func(t *testing.T) {
					arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}})
					require.Equal(t, []string{"09:00/06:00"}, frequencyRowTimes(arrivals, freqTripID))
					assert.True(t, arrivals[0].Predicted)
				})
			}
		})
	}
}

// TestArrivalFrequencyFirstStopWait has a trip that arrives at its first stop
// at 06:00 and leaves at 06:05. GTFS start_time is the departure from the first
// stop, so later stops count from 06:05, as in schedule-for-stop.
func TestArrivalFrequencyFirstStopWait(t *testing.T) {
	stopTimes := func(tripID, firstArrival string) string {
		return tripID + "," + firstArrival + ",06:05:00," + freqStopAID + ",1\n" + tripID + ",06:15:00,06:17:00," + freqStopBID + ",2\n"
	}
	tests := []struct {
		name, stopID, tripID, firstArrival, frequency string
		at                                            time.Duration
		wantArrival, wantDeparture                    string
	}{
		{"exact at a later stop", freqStopBID, freqExactTripID, "06:00:00", "06:00:00,09:00:00,1800,1", 6*time.Hour + 35*time.Minute, "06:40", "06:42"},
		{"exact at the first stop", freqStopAID, freqExactTripID, "06:00:00", "06:00:00,09:00:00,1800,1", 6*time.Hour + 27*time.Minute, "06:25", "06:30"},
		{"headway before its first run at a later stop", freqStopBID, freqTripID, "06:00:00", "06:00:00,09:00:00,600,0", 5*time.Hour + 50*time.Minute, "06:10", "06:12"},
		{"headway after its last run at a later stop", freqStopBID, freqTripID, "06:00:00", "06:00:00,09:00:00,600,0", 9*time.Hour + 11*time.Minute, "09:10", "09:12"},
		{"a long wait at the first stop", freqStopBID, freqTripID, "05:35:00", "12:00:00,15:00:00,600,0", 11*time.Hour + 40*time.Minute, "12:10", "12:12"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := frequencyFixtureFiles()
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" + stopTimes(tt.tripID, tt.firstArrival)
			files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" + tt.tripID + "," + tt.frequency + "\n"
			serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
			queryTime := serviceDate.Add(tt.at)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-first-stop-wait.zip", files)
			defer api.Shutdown()

			stopID, tripID := utils.FormCombinedID(freqAgencyID, tt.stopID), utils.FormCombinedID(freqAgencyID, tt.tripID)
			check := func(t *testing.T, arrivals []models.ArrivalAndDeparture) {
				t.Helper()
				arrivals = slices.DeleteFunc(arrivals, func(a models.ArrivalAndDeparture) bool {
					return a.TripID != tripID || a.StopID != stopID
				})
				require.Len(t, arrivals, 1)
				assert.Equal(t, tt.wantArrival, arrivals[0].ScheduledArrivalTime.UTC().Format("15:04"))
				assert.Equal(t, tt.wantDeparture, arrivals[0].ScheduledDepartureTime.UTC().Format("15:04"))
			}
			t.Run("stop", func(t *testing.T) {
				_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, fmt.Sprintf(
					"/api/where/arrivals-and-departures-for-stop/%s.json?key=TEST&time=%d", stopID, queryTime.UnixMilli()))
				check(t, model.Data.Entry.ArrivalsAndDepartures)
			})
			t.Run("location", func(t *testing.T) {
				_, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, fmt.Sprintf(
					"/api/where/arrivals-and-departures-for-location.json?key=TEST&lat=37.78&lon=-122.4144&radius=2000&time=%d", queryTime.UnixMilli()))
				check(t, model.Data.Entry.ArrivalsAndDepartures)
			})
			t.Run("single", func(t *testing.T) {
				_, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, fmt.Sprintf(
					"/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=%s&serviceDate=%d&time=%d",
					stopID, tripID, serviceDate.UnixMilli(), queryTime.UnixMilli()))
				check(t, []models.ArrivalAndDeparture{model.Data.Entry})
			})
			if strings.HasSuffix(tt.frequency, ",1") {
				t.Run("schedule", func(t *testing.T) {
					_, model := callAPIHandler[struct {
						Data struct {
							Entry struct {
								StopRouteSchedules []struct {
									StopRouteDirectionSchedules []struct {
										ScheduleStopTimes []models.ScheduleStopTime
									}
								}
							}
						}
					}](t, api, "/api/where/schedule-for-stop/"+stopID+".json?key=TEST&date=2025-06-12")
					var got []string
					for _, st := range model.Data.Entry.StopRouteSchedules[0].StopRouteDirectionSchedules[0].ScheduleStopTimes {
						got = append(got, time.UnixMilli(st.ArrivalTime).UTC().Format("15:04")+"/"+time.UnixMilli(st.DepartureTime).UTC().Format("15:04"))
					}
					assert.Contains(t, got, tt.wantArrival+"/"+tt.wantDeparture)
				})
			}
		})
	}
}

// TestArrivalFrequencyPredictedOutsideIntervals has a prediction for a run that
// no interval covers. The row reports the nearest interval at the stop, which is
// 2h40m into the trip: 08:00 reaches it at 10:40, and 01:00 by 04:10.
func TestArrivalFrequencyPredictedOutsideIntervals(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	queryTime := serviceDate.Add(8*time.Hour + 40*time.Minute)
	files := frequencyFixtureFiles()
	files["frequencies.txt"] = "trip_id,start_time,end_time,headway_secs,exact_times\n" +
		freqTripID + ",01:00:00,01:30:00,600,0\n" + freqTripID + ",08:00:00,08:30:00,600,0\n"
	files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
		freqTripID + ",06:00:00,06:00:00," + freqStopBID + ",1\n" + freqTripID + ",08:40:00,08:40:00," + freqStopAID + ",2\n"
	delay := 2 * time.Minute
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime), "frequency-outside-intervals.zip", files)
	defer api.Shutdown()
	api.GtfsManager.SetRealTimeTripsForTest([]gtfs.Trip{{
		ID:                gtfs.TripID{ID: freqTripID, HasStartDate: true, StartDate: serviceDate},
		Vehicle:           &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "freq-vehicle"}},
		Timestamp:         &queryTime,
		Delay:             &delay,
		IsEntityInMessage: true,
	}})
	for _, endpoint := range []string{"stop", "location"} {
		t.Run(endpoint, func(t *testing.T) {
			arrivals := frequencyWindowArrivals(t, api, endpoint, url.Values{"time": {fmt.Sprint(queryTime.UnixMilli())}})
			assert.Equal(t, []string{"08:42/08:00"}, frequencyRowTimes(arrivals, freqTripID))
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

// TestArrivalWindowBlockDelayLaterTrip covers blocks where another trip also has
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
	yesterday := func(trip gtfs.Trip) gtfs.Trip {
		trip.ID.HasStartDate, trip.ID.StartDate = true, query.AddDate(0, 0, -1)
		return trip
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
		{"later trip updated for yesterday", []gtfs.Trip{update("prior", "bus1", &late), yesterday(update("next", "bus1", &onTime))}, "12:17"},
		{"own trip updated for yesterday", []gtfs.Trip{update("prior", "bus1", &late), yesterday(update("A", "bus1", &onTime))}, "12:17"},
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
