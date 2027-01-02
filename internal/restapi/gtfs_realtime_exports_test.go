package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		{"routeFilterId is ignored", "&routeFilterId=x", http.StatusOK},
		{"removeAgencyIds is ignored", "&removeAgencyIds=false", http.StatusOK},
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
				assert.Equal(t, "no-cache, no-store, must-revalidate", resp.Header.Get("Cache-Control"))
				assert.Empty(t, resp.Header.Get("ETag"))
			})
		}
	}
}

func TestGtfsRealtimeExports_EmptyFeedsStayStableAcrossSnapshotRebuild(t *testing.T) {
	api := newAlertsTestAPI(t)
	responses := make(map[string][]byte, len(gtfsRealtimeExportPaths))
	etags := make(map[string]string, len(gtfsRealtimeExportPaths))
	for _, path := range gtfsRealtimeExportPaths {
		url := exportURL(path, "nope.pb")
		first, body := getRaw(t, api, url, nil)
		require.Equal(t, http.StatusOK, first.StatusCode)
		feed := decodeFeed(t, body)
		require.Empty(t, feed.GetEntity())
		require.NotNil(t, feed.GetHeader().Timestamp)
		responses[path] = body
		etags[path] = first.Header.Get("ETag")

		second, secondBody := getRaw(t, api, url, nil)
		assert.Equal(t, body, secondBody)
		assert.Equal(t, etags[path], second.Header.Get("ETag"))
	}

	time.Sleep(1100 * time.Millisecond)
	api.GtfsManager.MockResetRealTimeData()
	for _, path := range gtfsRealtimeExportPaths {
		url := exportURL(path, "nope.pb")
		rebuilt, body := getRaw(t, api, url, nil)
		assert.Equal(t, responses[path], body)
		assert.Equal(t, etags[path], rebuilt.Header.Get("ETag"))
	}
}

func TestGtfsRealtimeExports_EmptyFeedTimestampDoesNotMoveBack(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		setData  func(*RestAPI)
		setEmpty func(*RestAPI)
	}{
		{
			name: "vehicle positions",
			path: gtfsRealtimeExportPaths[0],
			setData: func(api *RestAPI) {
				api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID,
					[]gtfs.Vehicle{positionedVehicle("V1", 47.6)})
			},
			setEmpty: func(api *RestAPI) {
				api.GtfsManager.MockSetAgencyVehicles("_test", testdata.Raba.ID, nil)
			},
		},
		{
			name: "trip updates",
			path: gtfsRealtimeExportPaths[2],
			setData: func(api *RestAPI) {
				api.GtfsManager.MockSetAgencyTripUpdates("_test", testdata.Raba.ID,
					[]gtfs.Trip{predictedTrip("T1", "S1")})
			},
			setEmpty: func(api *RestAPI) {
				api.GtfsManager.MockSetAgencyTripUpdates("_test", testdata.Raba.ID, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newAlertsTestAPI(t)
			url := exportURL(tt.path, testdata.Raba.ID+".pb")

			time.Sleep(1100 * time.Millisecond)
			tt.setData(api)
			dataResponse, dataBody := getRaw(t, api, url, nil)
			require.Equal(t, http.StatusOK, dataResponse.StatusCode)
			dataFeed := decodeFeed(t, dataBody)
			require.Len(t, dataFeed.GetEntity(), 1)
			require.NotNil(t, dataFeed.GetHeader().Timestamp)

			tt.setEmpty(api)
			emptyResponse, emptyBody := getRaw(t, api, url, nil)
			require.Equal(t, http.StatusOK, emptyResponse.StatusCode)
			emptyFeed := decodeFeed(t, emptyBody)
			require.Empty(t, emptyFeed.GetEntity())
			require.NotNil(t, emptyFeed.GetHeader().Timestamp)
			assert.GreaterOrEqual(t, emptyFeed.GetHeader().GetTimestamp(),
				dataFeed.GetHeader().GetTimestamp(), "empty header must not predate the last data header")

			tt.setEmpty(api)
			rebuiltResponse, rebuiltBody := getRaw(t, api, url, nil)
			assert.Equal(t, emptyBody, rebuiltBody)
			assert.Equal(t, emptyResponse.Header.Get("ETag"), rebuiltResponse.Header.Get("ETag"))
			assert.Equal(t, emptyFeed.GetHeader().GetTimestamp(), decodeFeed(t, rebuiltBody).GetHeader().GetTimestamp())
		})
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
			assert.Equal(t, "Accept-Encoding", compressed.Header.Get("Vary"))
			assert.Equal(t, "Accept-Encoding", identity.Header.Get("Vary"))

			unchanged, _ := getRaw(t, api, url, http.Header{"Accept-Encoding": {"identity"}})
			assert.Equal(t, identity.Header.Get("ETag"), unchanged.Header.Get("ETag"))

			gzipped.Set("If-None-Match", compressed.Header.Get("ETag"))
			notModified, body := getRaw(t, api, url, gzipped)
			assert.Equal(t, http.StatusNotModified, notModified.StatusCode)
			assert.Empty(t, body)
			assert.Equal(t, compressed.Header.Get("ETag"), notModified.Header.Get("ETag"))
			assert.Equal(t, "public, max-age=30", notModified.Header.Get("Cache-Control"))
			assert.Equal(t, "Accept-Encoding", notModified.Header.Get("Vary"))
		})
	}
}
