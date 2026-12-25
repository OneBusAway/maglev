package restapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

func TestVehiclesForAgencyOmitsStaleTripFields(t *testing.T) {
	now := ageFilterClock
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	const vehicleID = "test-vehicle"
	cases := []struct {
		name          string
		positionAge   time.Duration
		tripUpdateAge time.Duration
		updateVehicle string
		updateDate    string
		wantTrip      bool
	}{
		{"fresh position", time.Minute, 0, "", "", true},
		{"at five minutes", 5 * time.Minute, 0, "", "", true},
		{"past five minutes", 5*time.Minute + time.Second, 0, "", "", false},
		{"fresh trip update with a stale position", 16 * time.Minute, time.Minute, vehicleID, "", true},
		{"fresh trip update without a position", 0, time.Minute, vehicleID, "", true},
		{"stale trip update without a position", 0, 6 * time.Minute, vehicleID, "", false},
		{"fresh position with a stale trip update", time.Minute, 6 * time.Minute, vehicleID, "", true},
		{"fresh update for a different vehicle", 6 * time.Minute, time.Minute, "other-vehicle", "", false},
		{"stale update from a previous service day cannot expire an undated vehicle", 0, 24 * time.Hour, vehicleID, "2025-06-07", true},
		{"fresh update from a previous service day cannot extend a trip", 6 * time.Minute, time.Minute, vehicleID, "2025-06-07", false},
		{"fresh update from the same service day keeps the trip", 6 * time.Minute, time.Minute, vehicleID, "2025-06-08", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			opts := internalgtfs.MockVehicleOptions{NoTimestamp: tc.positionAge == 0}
			if tc.positionAge > 0 {
				ts := now.Add(-tc.positionAge)
				lat, lon := float32(40.5), float32(-122.4)
				opts.Timestamp = &ts
				opts.Position = &gtfs.Position{Latitude: &lat, Longitude: &lon}
			}
			api.GtfsManager.MockAddVehicleWithOptions(vehicleID, trip.ID, trip.RouteID, opts)
			if tc.updateVehicle != "" {
				ts := now.Add(-tc.tripUpdateAge)
				descriptor := gtfs.TripID{ID: trip.ID, RouteID: trip.RouteID}
				if tc.updateDate != "" {
					date, err := time.Parse(time.DateOnly, tc.updateDate)
					require.NoError(t, err)
					descriptor.StartDate = date
					descriptor.HasStartDate = true
				}
				api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
					ID:        descriptor,
					Timestamp: &ts,
					Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: tc.updateVehicle}},
				})
			}

			resp, model := callAPIHandler[ListResponse[map[string]json.RawMessage]](t, api, vehiclesForAgencyURL(testdata.Raba.ID, url.Values{"key": {"org.onebusaway.iphone"}}))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			entry := rawEntryByVehicleID(t, model.Data.List, vehicleID)
			require.NotNil(t, entry)
			assert.JSONEq(t, `"in_progress"`, string(entry["phase"]))
			assert.JSONEq(t, `"SCHEDULED"`, string(entry["status"]))
			if tc.positionAge == 0 {
				assert.JSONEq(t, `null`, string(entry["location"]))
			}
			if !tc.wantTrip {
				assert.NotContains(t, entry, "tripId")
				assert.NotContains(t, entry, "tripStatus")
				assert.Empty(t, model.Data.References.Trips)
				return
			}

			var tripID string
			require.NoError(t, json.Unmarshal(entry["tripId"], &tripID))
			assert.Equal(t, utils.FormCombinedID(testdata.Raba.ID, trip.ID), tripID)
			assert.Contains(t, entry, "tripStatus")
			assert.NotEqual(t, json.RawMessage("null"), entry["tripStatus"])
		})
	}
}

func TestVehiclesForAgencyTripFreshnessOnSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	now := time.Date(2026, time.September, 6, 8, 10, 0, 0, loc)
	files := basicTripsForRouteFiles()
	files["agency.txt"] = "agency_id,agency_name,agency_url,agency_timezone\n" +
		tripsForRouteAgencyID + ",Test Agency,http://example.com,America/Santiago\n"
	files["trips.txt"] = "route_id,service_id,trip_id\n" +
		tripsForRouteRouteID + ",tfr-svc," + tripsForRouteTripID + "\n"
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		"tfr-svc,1,1,1,1,1,1,1,20240101,20991231\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "skipped-midnight.zip", files)
	const vehicleID = "test-vehicle"
	for _, tc := range []struct {
		name       string
		updateDate string
		wantTrip   bool
	}{
		{"matching service date", "2026-09-06", true},
		{"previous service date", "2026-09-05", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			positionTime, updateTime := now.Add(-6*time.Minute), now.Add(-time.Minute)
			lat, lon := float32(-33.4), float32(-70.6)
			api.GtfsManager.MockAddVehicleWithOptions(vehicleID, tripsForRouteTripID, tripsForRouteRouteID, internalgtfs.MockVehicleOptions{
				Timestamp: &positionTime,
				Position:  &gtfs.Position{Latitude: &lat, Longitude: &lon},
			})
			date, err := time.Parse(time.DateOnly, tc.updateDate)
			require.NoError(t, err)
			api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
				ID:        gtfs.TripID{ID: tripsForRouteTripID, RouteID: tripsForRouteRouteID, StartDate: date, HasStartDate: true},
				Timestamp: &updateTime,
				Vehicle:   &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: vehicleID}},
			})
			resp, model := callAPIHandler[ListResponse[map[string]json.RawMessage]](t, api, vehiclesForAgencyURL(tripsForRouteAgencyID))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			entry := rawEntryByVehicleID(t, model.Data.List, vehicleID)
			require.NotNil(t, entry)
			_, hasTrip := entry["tripId"]
			_, hasStatus := entry["tripStatus"]
			assert.Equal(t, tc.wantTrip, hasTrip)
			assert.Equal(t, tc.wantTrip, hasStatus)
		})
	}
}
