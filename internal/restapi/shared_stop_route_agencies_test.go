package restapi

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

func TestTripEndpointsIncludeSharedStopRouteAgencies(t *testing.T) {
	now := time.Date(2025, 6, 12, 9, 50, 0, 0, time.UTC)
	files := blockSequenceFiles()
	files["agency.txt"] += "other-agency,Other Agency,https://example.org,UTC\n"
	files["routes.txt"] += "other-route,other-agency,OT,Other Route,3\n"
	files["trips.txt"] += "other-route,tfr-svc,other-trip,Other Trip,0,other-block\n"
	files["stop_times.txt"] += "other-trip,09:35:00,09:35:00," + tripsForRouteStop1ID + ",1\n" +
		"other-trip,10:05:00,10:05:00," + tripsForRouteStop2ID + ",2\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "shared-agencies.zip", files)
	lat, lon := float32(37.78), float32(-122.415)
	api.GtfsManager.MockSetAgencyVehicles("shared-stop-positions", tripsForRouteAgencyID, []gtfs.Vehicle{{
		ID:        &gtfs.VehicleID{ID: "shared-stop-bus"},
		Trip:      &gtfs.Trip{ID: gtfs.TripID{ID: "tfr-trip-2", RouteID: tripsForRouteRouteID}},
		Timestamp: &now, Position: &gtfs.Position{Latitude: &lat, Longitude: &lon},
	}})
	for _, endpoint := range []string{
		"/api/where/trip-details/" + tripsForRouteAgencyID + "_tfr-trip-2.json?key=TEST&includeSchedule=true",
		tripForVehicleURL(tripsForRouteAgencyID+"_shared-stop-bus", url.Values{"includeSchedule": {"true"}}),
	} {
		t.Run(endpoint, func(t *testing.T) {
			resp, out := callAPIHandler[TripDetailsResponse](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotNil(t, out.Data.Entry.Schedule)
			refs := out.Data.References
			var otherRoute bool
			for _, route := range refs.Routes {
				if route.ID == "other-agency_other-route" {
					otherRoute = true
				}
			}
			require.True(t, otherRoute, "fixture must include the shared-stop route")
			var otherAgency bool
			for _, agency := range refs.Agencies {
				if agency.ID == "other-agency" {
					otherAgency = true
				}
			}
			assert.True(t, otherAgency, "shared-stop route agency missing from %+v", refs.Agencies)
		})
	}
}
