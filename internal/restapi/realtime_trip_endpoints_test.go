package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/servicedate"
)

const endpointsTripID = "night-run"

// tripEndpointEntry is the part of a trip-details entry, or of a
// trips-for-location list entry, that says which run it describes.
type tripEndpointEntry struct {
	TripID      string `json:"tripId"`
	ServiceDate int64  `json:"serviceDate"`
	Status      *struct {
		Predicted         bool   `json:"predicted"`
		ScheduleDeviation int    `json:"scheduleDeviation"`
		VehicleID         string `json:"vehicleId"`
	} `json:"status"`
}

// tripEndpointEntries returns endpointsTripID's entry from trip-details, with
// no serviceDate or vehicleId, and from trips-for-location around the test
// feed's vehicle position, keyed by endpoint; nil when trips-for-location
// doesn't list the trip. extraQuery is appended to both.
func tripEndpointEntries(t *testing.T, api *RestAPI, extraQuery string) map[string]*tripEndpointEntry {
	t.Helper()
	entries := map[string]*tripEndpointEntry{"trips-for-location": nil}

	detailsURL := fmt.Sprintf("/api/where/trip-details/%s_%s.json?key=TEST%s", freqAgencyID, endpointsTripID, extraQuery)
	resp, details := callAPIHandler[runEntryResponse[tripEndpointEntry]](t, api, detailsURL)
	require.Equal(t, http.StatusOK, resp.StatusCode, "trip-details")
	entries["trip-details"] = &details.Data.Entry

	locationURL := "/api/where/trips-for-location.json?key=TEST&lat=37.78&lon=-122.41&latSpan=0.05&lonSpan=0.05&includeStatus=true" + extraQuery
	resp, location := callAPIHandler[struct {
		Data struct {
			List []tripEndpointEntry `json:"list"`
		} `json:"data"`
	}](t, api, locationURL)
	require.Equal(t, http.StatusOK, resp.StatusCode, "trips-for-location")
	for i, entry := range location.Data.List {
		if entry.TripID == freqAgencyID+"_"+endpointsTripID {
			entries["trips-for-location"] = &location.Data.List[i]
		}
	}
	return entries
}

// TestTripEndpointsRealtimeRun_NearMidnight checks that trip-details without
// serviceDate or vehicleId, and trips-for-location, describe the run a trip's
// realtime data belongs to near midnight, so they keep its status.
func TestTripEndpointsRealtimeRun_NearMidnight(t *testing.T) {
	lateNight := []string{"23:30:00", freqStopAID, "24:14:00", freqStopBID}
	afterMidnight := []string{"00:05:00", freqStopAID, "00:40:00", freqStopBID}
	lateAtStopB := feedUpdate{stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute}
	lateAtStopA := feedUpdate{stopID: freqStopAID, stopSequence: 1, delay: 2 * time.Minute}
	tests := []struct {
		name       string
		stops      []string
		producedAt *time.Time
		update     feedUpdate
		want       servicedate.Date
	}{
		{"a 24:14 trip at 00:46, 35 min late", lateNight, at(runDay.AddDays(1), time.UTC, 46*time.Minute), lateAtStopB, runDay},
		{"a 00:05 trip at 23:52 the evening before", afterMidnight, at(runDay, time.UTC, 23*time.Hour+52*time.Minute), lateAtStopA, runDay.AddDays(1)},
		{"a 00:05 trip at 22:30 the evening before", afterMidnight, at(runDay, time.UTC, 22*time.Hour+30*time.Minute), lateAtStopA, runDay.AddDays(1)},
	}
	for _, tt := range tests {
		for _, dated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/start_date=%t", tt.name, dated), func(t *testing.T) {
				files := frequencyFixtureFiles()
				addTrip(files, freqServiceID, endpointsTripID, "", tt.stops...)
				update := tt.update
				update.tripID, update.vehicleID = endpointsTripID, runVehicleID
				if dated {
					update.startDate = &tt.want
				}
				api := newRealtimeTestAPI(t, files, *tt.producedAt, testFeed{producedAt: tt.producedAt, updates: []feedUpdate{update}})

				for endpoint, entry := range tripEndpointEntries(t, api, "") {
					require.NotNil(t, entry, "%s lists the trip", endpoint)
					assert.Equal(t, tt.want.Start(time.UTC).UnixMilli(), entry.ServiceDate, "%s: serviceDate", endpoint)
					require.NotNil(t, entry.Status, "%s: status", endpoint)
					assert.True(t, entry.Status.Predicted, "%s: predicted", endpoint)
					assert.Equal(t, int(update.delay.Seconds()), entry.Status.ScheduleDeviation, "%s: scheduleDeviation", endpoint)
					assert.Equal(t, freqAgencyID+"_"+runVehicleID, entry.Status.VehicleID, "%s: vehicleId", endpoint)
				}
			})
		}
	}
}

// TestTripEndpointsRealtimeRun_OtherRunsUnchanged covers runs whose date realtime
// data must not change: a bus in service now, a trip with no realtime data,
// and a request for a run two days after the data's.
func TestTripEndpointsRealtimeRun_OtherRunsUnchanged(t *testing.T) {
	lateNight := []string{"23:30:00", freqStopAID, "24:14:00", freqStopBID}

	t.Run("a bus in service now keeps its run", func(t *testing.T) {
		files := frequencyFixtureFiles()
		addTrip(files, freqServiceID, endpointsTripID, "", lateNight...)
		producedAt := at(runDay.AddDays(1), time.UTC, 5*time.Minute)
		update := feedUpdate{tripID: endpointsTripID, stopID: freqStopBID, stopSequence: 2, delay: 3 * time.Minute, vehicleID: runVehicleID}
		api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

		for endpoint, entry := range tripEndpointEntries(t, api, "") {
			require.NotNil(t, entry, "%s lists the trip", endpoint)
			assert.Equal(t, runDay.Start(time.UTC).UnixMilli(), entry.ServiceDate, "%s: serviceDate", endpoint)
			require.NotNil(t, entry.Status, "%s: status", endpoint)
			assert.Equal(t, 180, entry.Status.ScheduleDeviation, "%s: scheduleDeviation", endpoint)
		}
	})

	t.Run("a trip with no realtime data keeps the schedule's run", func(t *testing.T) {
		files := frequencyFixtureFiles()
		addTrip(files, freqServiceID, endpointsTripID, "", lateNight...)
		tests := []struct {
			name        string
			requestedAt *time.Time
			want        servicedate.Date
			listed      bool // by trips-for-location, which lists only running trips
		}{
			{name: "while it runs past midnight", requestedAt: at(runDay.AddDays(1), time.UTC, 10*time.Minute), want: runDay, listed: true},
			{name: "32 min after it ends", requestedAt: at(runDay.AddDays(1), time.UTC, 46*time.Minute), want: runDay.AddDays(1)},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				api := createTestApiWithGTFSFixture(t, clock.NewMockClock(*tt.requestedAt), "no-realtime.zip", files)
				entries := tripEndpointEntries(t, api, "")
				assert.Equal(t, tt.want.Start(time.UTC).UnixMilli(), entries["trip-details"].ServiceDate, "trip-details: serviceDate")
				location := entries["trips-for-location"]
				require.Equal(t, tt.listed, location != nil, "trips-for-location lists the trip")
				if tt.listed {
					assert.Equal(t, tt.want.Start(time.UTC).UnixMilli(), location.ServiceDate, "trips-for-location: serviceDate")
				}
			})
		}
	})

	// The data is from runDay's bus, late after midnight.
	producedAt := at(runDay.AddDays(1), time.UTC, 46*time.Minute)
	later := []struct {
		name        string
		requestedAt *time.Time
		want        servicedate.Date
		listed      bool // by trips-for-location, which lists only running trips
	}{
		{name: "two days later, while that day's run is in service", requestedAt: at(runDay.AddDays(2), time.UTC, 23*time.Hour+50*time.Minute), want: runDay.AddDays(2), listed: true},
		{name: "three days later at 00:46, when the nearest run has just ended", requestedAt: at(runDay.AddDays(3), time.UTC, 46*time.Minute), want: runDay.AddDays(3)},
	}
	for _, tt := range later {
		for _, dated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s gets no realtime data from runDay/start_date=%t", tt.name, dated), func(t *testing.T) {
				files := frequencyFixtureFiles()
				addTrip(files, freqServiceID, endpointsTripID, "", lateNight...)
				update := feedUpdate{tripID: endpointsTripID, stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute, vehicleID: runVehicleID}
				if dated {
					update.startDate = &runDay
				}
				api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

				entries := tripEndpointEntries(t, api, fmt.Sprintf("&time=%d", tt.requestedAt.UnixMilli()))
				require.Equal(t, tt.listed, entries["trips-for-location"] != nil, "trips-for-location lists the trip")
				for endpoint, entry := range entries {
					if entry == nil {
						continue
					}
					assert.Equal(t, tt.want.Start(time.UTC).UnixMilli(), entry.ServiceDate, "%s: serviceDate", endpoint)
					if entry.Status != nil {
						assert.False(t, entry.Status.Predicted, "%s: predicted", endpoint)
						assert.Empty(t, entry.Status.VehicleID, "%s: vehicleId", endpoint)
					}
				}
			})
		}
	}
}

// TestTripEndpointsRealtimeRun_EitherSourceDatesTheRun checks that a trip
// update alone, or a vehicle position alone, dates the run: the 24:14 trip at
// 00:46 with the bus 35 min late.
func TestTripEndpointsRealtimeRun_EitherSourceDatesTheRun(t *testing.T) {
	producedAt := at(runDay.AddDays(1), time.UTC, 46*time.Minute)
	sources := map[string]feedUpdate{
		"trip update only": {tripID: endpointsTripID, stopID: freqStopBID, stopSequence: 2, delay: 35 * time.Minute},
		"position only":    {tripID: endpointsTripID, vehicleID: runVehicleID},
	}
	for name, update := range sources {
		t.Run(name, func(t *testing.T) {
			files := frequencyFixtureFiles()
			addTrip(files, freqServiceID, endpointsTripID, "", "23:30:00", freqStopAID, "24:14:00", freqStopBID)
			api := newRealtimeTestAPI(t, files, *producedAt, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

			entries := tripEndpointEntries(t, api, "")
			// Without a position, trips-for-location has nothing to list the
			// ended trip by.
			require.Equal(t, update.vehicleID != "", entries["trips-for-location"] != nil, "trips-for-location lists the trip")
			for endpoint, entry := range entries {
				if entry == nil {
					continue
				}
				assert.Equal(t, runDay.Start(time.UTC).UnixMilli(), entry.ServiceDate, "%s: serviceDate", endpoint)
				require.NotNil(t, entry.Status, "%s: status", endpoint)
				if update.vehicleID != "" {
					assert.Equal(t, freqAgencyID+"_"+runVehicleID, entry.Status.VehicleID, "%s: vehicleId", endpoint)
				} else {
					assert.Equal(t, int(update.delay.Seconds()), entry.Status.ScheduleDeviation, "%s: scheduleDeviation", endpoint)
				}
			}
		})
	}
}

// TestTripEndpointsRealtimeRun_ExpiredDataIgnored checks that realtime data too
// old to use doesn't date the run: the 24:14 trip, with data from 00:10,
// requested hours later while the feed still sends it.
func TestTripEndpointsRealtimeRun_ExpiredDataIgnored(t *testing.T) {
	producedAt := at(runDay.AddDays(1), time.UTC, 10*time.Minute)
	for _, requestedAt := range []time.Duration{3 * time.Hour, 9 * time.Hour} {
		for _, dated := range []bool{false, true} {
			for _, withVehicle := range []bool{false, true} {
				name := fmt.Sprintf("at %s/start_date=%t/vehicle=%t", requestedAt, dated, withVehicle)
				t.Run(name, func(t *testing.T) {
					files := frequencyFixtureFiles()
					addTrip(files, freqServiceID, endpointsTripID, "", "23:30:00", freqStopAID, "24:14:00", freqStopBID)
					update := feedUpdate{tripID: endpointsTripID, stopID: freqStopBID, stopSequence: 2, delay: 3 * time.Minute}
					if withVehicle {
						update.vehicleID = runVehicleID
					}
					if dated {
						update.startDate = &runDay
					}
					now := *at(runDay.AddDays(1), time.UTC, requestedAt)
					api := newRealtimeTestAPI(t, files, now, testFeed{producedAt: producedAt, updates: []feedUpdate{update}})

					details := tripEndpointEntries(t, api, "")["trip-details"]
					assert.Equal(t, runDay.AddDays(1).Start(time.UTC).UnixMilli(), details.ServiceDate, "trip-details: serviceDate")
					if details.Status != nil {
						assert.False(t, details.Status.Predicted, "trip-details: predicted")
						assert.Empty(t, details.Status.VehicleID, "trip-details: vehicleId")
					}
				})
			}
		}
	}
}
