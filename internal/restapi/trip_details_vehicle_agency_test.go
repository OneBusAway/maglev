package restapi

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"maglev.onebusaway.org/internal/restapi/testdata"
	"maglev.onebusaway.org/internal/utils"
)

// A vehicleId whose prefix matches the trip's agency is still 404 when the
// vehicle was attributed to a different agency at ingestion.
func TestTripDetailsHandler_VehicleAttributedAgency(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const vehicleID = "ATTRIBUTED_VEHICLE"
	trip := mustGetTrip(t, api)
	vehicles := []gtfs.Vehicle{{
		ID:   &gtfs.VehicleID{ID: vehicleID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: trip.ID, RouteID: trip.RouteID}},
	}}

	tests := []struct {
		name         string
		attributedTo string
		wantStatus   int
	}{
		{"attributed to the requested agency", testdata.Raba.ID, http.StatusOK},
		{"attributed to another agency", "OTHER", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api.GtfsManager.MockSetAgencyVehicles("_test", tt.attributedTo, vehicles)
			reqURL := "/api/where/trip-details/" + utils.FormCombinedID(testdata.Raba.ID, trip.ID) + ".json?" +
				url.Values{
					"key":       {"TEST"},
					"vehicleId": {utils.FormCombinedID(testdata.Raba.ID, vehicleID)},
				}.Encode()
			resp, _ := callAPIHandler[TripDetailsResponse](t, api, reqURL)
			assert.Equal(t, tt.wantStatus, resp.StatusCode)
		})
	}
}

// An unattributed vehicle can't be checked, so it is still found.
func TestTripDetailsHandler_UnattributedVehicle(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockSetAgencyVehicles("_test", "", []gtfs.Vehicle{vehicleOnTrip("SHARED", trip.ID, trip.RouteID)})

	resp, _ := callAPIHandler[TripDetailsResponse](t, api, tripDetailsVehicleURL(trip.ID, "SHARED"))
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// Another agency's vehicle on this trip is not accepted just because the
// requested agency has a different vehicle with the same ID.
func TestTripDetailsHandler_SharedVehicleIDAcrossAgencies(t *testing.T) {
	api := createTestApi(t)
	t.Cleanup(api.Shutdown)
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// MockResetRealTimeData only clears the "_test" feed.
	t.Cleanup(func() {
		api.GtfsManager.MockSetAgencyVehicles("_own", "", nil)
		api.GtfsManager.MockSetAgencyVehicles("_other", "", nil)
	})

	trip := mustGetTrip(t, api)
	api.GtfsManager.MockSetAgencyVehicles("_own", testdata.Raba.ID, []gtfs.Vehicle{vehicleOnTrip("SHARED", "another-trip", "")})
	api.GtfsManager.MockSetAgencyVehicles("_other", "OTHER", []gtfs.Vehicle{vehicleOnTrip("SHARED", trip.ID, trip.RouteID)})

	resp, _ := callAPIHandler[TripDetailsResponse](t, api, tripDetailsVehicleURL(trip.ID, "SHARED"))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func vehicleOnTrip(vehicleID, tripID, routeID string) gtfs.Vehicle {
	return gtfs.Vehicle{
		ID:   &gtfs.VehicleID{ID: vehicleID},
		Trip: &gtfs.Trip{ID: gtfs.TripID{ID: tripID, RouteID: routeID}},
	}
}

func tripDetailsVehicleURL(tripID, vehicleID string) string {
	return "/api/where/trip-details/" + utils.FormCombinedID(testdata.Raba.ID, tripID) + ".json?" +
		url.Values{
			"key":       {"TEST"},
			"vehicleId": {utils.FormCombinedID(testdata.Raba.ID, vehicleID)},
		}.Encode()
}
