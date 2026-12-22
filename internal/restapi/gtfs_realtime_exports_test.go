package restapi

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"maglev.onebusaway.org/internal/restapi/testdata"
)

// gtfsRealtimeExportPaths are the GTFS-RT export endpoints, which share
// their request checks and response writing.
var gtfsRealtimeExportPaths = []string{
	"/api/gtfs_realtime/vehicle-positions-for-agency/",
	"/api/gtfs_realtime/alerts-for-agency/",
	"/api/gtfs_realtime/trip-updates-for-agency/",
}

// newGtfsRealtimeExportsTestAPI returns an API whose RABA agency has 30
// vehicles, 30 alerts and 30 trip updates, enough for each feed to be
// gzipped.
func newGtfsRealtimeExportsTestAPI(t *testing.T) *RestAPI {
	t.Helper()
	var vehicles []gtfs.Vehicle
	var alerts []gtfs.Alert
	var trips []gtfs.Trip
	for i := range 30 {
		vehicles = append(vehicles, positionedVehicle(fmt.Sprintf("V%02d", i), 47+float32(i)/100))
		alerts = append(alerts, rabaAlert(fmt.Sprintf("A%02d", i), "Stop closed for construction on Main Street"))
		trips = append(trips, predictedTrip(fmt.Sprintf("T%02d", i), "S1"))
	}
	api := newAlertsTestAPI(t, alerts...)
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, vehicles)
	api.GtfsManager.MockSetAgencyTripUpdates("_test", testdata.Raba.ID, trips)
	return api
}

func exportURL(path, agencyIDAndSuffix string) string {
	return path + agencyIDAndSuffix + "?key=" + vehiclePositionsKey
}

func TestGtfsRealtimeExports_NotProtobuf(t *testing.T) {
	api := newGtfsRealtimeExportsTestAPI(t)
	for _, path := range gtfsRealtimeExportPaths {
		for _, suffix := range []string{".pbtext", ".json", ""} {
			t.Run(path+suffix, func(t *testing.T) {
				resp, _ := getRaw(t, api, exportURL(path, testdata.Raba.ID+suffix), nil)
				assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			})
		}
	}
}

func TestGtfsRealtimeExports_QueryParameters(t *testing.T) {
	api := newGtfsRealtimeExportsTestAPI(t)
	tests := []struct {
		name       string
		query      string
		wantStatus int
	}{
		{"epoch milliseconds time", "&time=1792287624289", http.StatusOK},
		{"legacy time format", "&time=2026-10-18_10-00-00", http.StatusOK},
		{"unparseable time", "&time=abc", http.StatusBadRequest},
		{"removeAgencyIds=true matches default", "&removeAgencyIds=true", http.StatusOK},
		{"invalid removeAgencyIds", "&removeAgencyIds=maybe", http.StatusBadRequest},
		{"invalid routeFilterId", "&routeFilterId=%09", http.StatusBadRequest},
	}
	for _, path := range gtfsRealtimeExportPaths {
		_, plain := getRaw(t, api, exportURL(path, testdata.Raba.ID+".pb"), nil)
		for _, tt := range tests {
			t.Run(path+" "+tt.name, func(t *testing.T) {
				resp, body := getRaw(t, api, exportURL(path, testdata.Raba.ID+".pb")+tt.query, nil)
				require.Equal(t, tt.wantStatus, resp.StatusCode)
				if tt.wantStatus == http.StatusOK {
					assert.Equal(t, plain, body, "the parameter must not change the feed")
				}
			})
		}
	}
}

func TestGtfsRealtimeExports_RequireKey(t *testing.T) {
	api := newGtfsRealtimeExportsTestAPI(t)
	for _, path := range gtfsRealtimeExportPaths {
		t.Run(path, func(t *testing.T) {
			resp, _ := getRaw(t, api, path+testdata.Raba.ID+".pb", nil)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}
}

func TestGtfsRealtimeExports_InvalidAgencyID(t *testing.T) {
	api := newGtfsRealtimeExportsTestAPI(t)
	for _, path := range gtfsRealtimeExportPaths {
		for _, agencyID := range []string{"", "%09"} {
			t.Run(path+agencyID, func(t *testing.T) {
				resp, _ := getRaw(t, api, exportURL(path, agencyID+".pb"), nil)
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
	}
}

func TestGtfsRealtimeExports_GzipKeepsTheETag(t *testing.T) {
	api := newGtfsRealtimeExportsTestAPI(t)
	for _, path := range gtfsRealtimeExportPaths {
		t.Run(path, func(t *testing.T) {
			url := exportURL(path, testdata.Raba.ID+".pb")
			gzipped := http.Header{"Accept-Encoding": {"gzip"}}

			// Setting Accept-Encoding by hand turns off the client's transparent
			// decompression, so Content-Encoding stays visible.
			compressed, _ := getRaw(t, api, url, gzipped)
			identity, _ := getRaw(t, api, url, http.Header{"Accept-Encoding": {"identity"}})
			require.Equal(t, "gzip", compressed.Header.Get("Content-Encoding"))
			assert.Equal(t, identity.Header.Get("ETag"), compressed.Header.Get("ETag"))

			gzipped.Set("If-None-Match", compressed.Header.Get("ETag"))
			notModified, _ := getRaw(t, api, url, gzipped)
			assert.Equal(t, http.StatusNotModified, notModified.StatusCode)
		})
	}
}

func newRouteFilterExportsTestAPI(t *testing.T) *RestAPI {
	t.Helper()
	v1 := positionedVehicle("V1", 47.1)
	v1.Trip = &gtfs.Trip{ID: gtfs.TripID{ID: "T1", RouteID: "R1"}}
	v1.StopID = proto.String("S1")
	v2 := positionedVehicle("V2", 47.2)
	v2.Trip = &gtfs.Trip{ID: gtfs.TripID{ID: "T2", RouteID: "R2"}}

	t1 := predictedTrip("T1", "S1")
	t1.ID.RouteID = "R1"
	t1.Vehicle = &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: "V1"}}
	t2 := predictedTrip("T2", "S2")
	t2.ID.RouteID = "R2"

	a1 := rabaAlert("A1", "Detour on R1")
	a1.InformedEntities = []gtfs.AlertInformedEntity{{AgencyID: proto.String(testdata.Raba.ID), RouteID: proto.String("R1"), StopID: proto.String("S1")}}
	a2 := rabaAlert("A2", "Detour on R2")
	a2.InformedEntities = []gtfs.AlertInformedEntity{{AgencyID: proto.String(testdata.Raba.ID), RouteID: proto.String("R2")}}

	api := newAlertsTestAPI(t, a1, a2)
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, []gtfs.Vehicle{v1, v2})
	api.GtfsManager.MockSetAgencyTripUpdates("_test", testdata.Raba.ID, []gtfs.Trip{t1, t2})
	return api
}

func TestGtfsRealtimeExports_RouteFilterId(t *testing.T) {
	api := newRouteFilterExportsTestAPI(t)
	tests := []struct {
		name      string
		query     string
		wantCount int
	}{
		{"route ID matches", "&routeFilterId=R1", 1},
		{"agency-prefixed route ID does not match, as in Java", "&routeFilterId=" + testdata.Raba.ID + "_R1", 0},
		{"unknown route ID returns empty feed", "&routeFilterId=R999", 0},
	}

	for _, path := range gtfsRealtimeExportPaths {
		for _, tt := range tests {
			t.Run(path+" "+tt.name, func(t *testing.T) {
				resp, body := getRaw(t, api, exportURL(path, testdata.Raba.ID+".pb")+tt.query, nil)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				feed := decodeFeed(t, body)
				assert.Len(t, feed.GetEntity(), tt.wantCount)
			})
		}
	}
}

// Many feeds leave route_id out of trip descriptors. Java takes the route
// from the static trip, so a filter still finds those trips.
func TestGtfsRealtimeExports_RouteFilterIdUsesStaticTripRoute(t *testing.T) {
	const tripID, routeID = "dcd9e9b6-e261-4020-87f7-b65bf6b34e87", "151"
	vehicle := positionedVehicle("V1", 47.1)
	vehicle.Trip = &gtfs.Trip{ID: gtfs.TripID{ID: tripID}}
	api := newAlertsTestAPI(t)
	api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, []gtfs.Vehicle{vehicle})
	api.GtfsManager.MockSetAgencyTripUpdates("_test", testdata.Raba.ID, []gtfs.Trip{predictedTrip(tripID, "S1")})

	for _, path := range []string{
		"/api/gtfs_realtime/vehicle-positions-for-agency/",
		"/api/gtfs_realtime/trip-updates-for-agency/",
	} {
		t.Run(path, func(t *testing.T) {
			resp, body := getRaw(t, api, exportURL(path, testdata.Raba.ID+".pb")+"&routeFilterId="+routeID, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Len(t, decodeFeed(t, body).GetEntity(), 1)
		})
	}
}

func TestGtfsRealtimeExports_RemoveAgencyIds(t *testing.T) {
	api := newRouteFilterExportsTestAPI(t)
	prefix := testdata.Raba.ID + "_"

	t.Run("vehicle positions removeAgencyIds=false prefixes IDs", func(t *testing.T) {
		resp, body := getRaw(t, api, exportURL("/api/gtfs_realtime/vehicle-positions-for-agency/", testdata.Raba.ID+".pb")+"&routeFilterId=R1&removeAgencyIds=false", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		feed := decodeFeed(t, body)
		require.Len(t, feed.GetEntity(), 1)
		v := feed.GetEntity()[0].GetVehicle()
		assert.Equal(t, prefix+"V1", v.GetVehicle().GetId())
		assert.Equal(t, prefix+"S1", v.GetStopId())
		assert.Equal(t, prefix+"T1", v.GetTrip().GetTripId())
		assert.Equal(t, prefix+"R1", v.GetTrip().GetRouteId())
	})

	t.Run("trip updates removeAgencyIds=false prefixes IDs", func(t *testing.T) {
		resp, body := getRaw(t, api, exportURL("/api/gtfs_realtime/trip-updates-for-agency/", testdata.Raba.ID+".pb")+"&routeFilterId=R1&removeAgencyIds=false", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		feed := decodeFeed(t, body)
		require.Len(t, feed.GetEntity(), 1)
		tu := feed.GetEntity()[0].GetTripUpdate()
		assert.Equal(t, prefix+"T1", tu.GetTrip().GetTripId())
		assert.Equal(t, prefix+"R1", tu.GetTrip().GetRouteId())
		assert.Equal(t, prefix+"V1", tu.GetVehicle().GetId())
		require.NotEmpty(t, tu.GetStopTimeUpdate())
		assert.Equal(t, prefix+"S1", tu.GetStopTimeUpdate()[0].GetStopId())
	})

	t.Run("alerts ignore removeAgencyIds, as in Java", func(t *testing.T) {
		resp, body := getRaw(t, api, exportURL("/api/gtfs_realtime/alerts-for-agency/", testdata.Raba.ID+".pb")+"&routeFilterId=R1&removeAgencyIds=false", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		feed := decodeFeed(t, body)
		require.Len(t, feed.GetEntity(), 1)
		ie := feed.GetEntity()[0].GetAlert().GetInformedEntity()
		require.Len(t, ie, 1)
		assert.Equal(t, "R1", ie[0].GetRouteId())
		assert.Equal(t, "S1", ie[0].GetStopId())
	})
}
