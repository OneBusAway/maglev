package restapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

// Trip t1 (agency A) calls at s1, which agency B's route rB also serves.
func sharedStopFiles() map[string]string {
	return map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\nA,Agency A,http://a.com,UTC\nB,Agency B,http://b.com,UTC\n",
		"routes.txt":     "route_id,agency_id,route_short_name,route_long_name,route_type\nrA,A,1,Route A,3\nrB,B,2,Route B,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\nsvc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\ns1,Stop 1,37.7749,-122.4194\ns2,Stop 2,37.7849,-122.4094\n",
		"trips.txt":      "route_id,service_id,trip_id,trip_headsign,direction_id\nrA,svc,t1,HA,0\nrB,svc,t2,HB,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,s1,1\nt1,08:30:00,08:30:00,s2,2\nt2,09:00:00,09:00:00,s1,1\nt2,09:05:00,09:05:00,s2,2\n",
	}
}

func TestReferencesIncludeEveryRouteAgency(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(time.Date(2025, 6, 11, 8, 10, 0, 0, time.UTC)), "shared.zip", sharedStopFiles())
	for _, path := range []string{"trip-details/A_t1", "stops-for-route/A_rA", "schedule-for-route/A_rA", "arrivals-and-departures-for-stop/A_s1"} {
		resp, model := callAPIHandler[models.ResponseModel](t, api, "/api/where/"+path+".json?key=TEST")
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		refs := model.Data.(map[string]any)["references"].(map[string]any)
		agencies := map[string]bool{}
		for _, a := range refs["agencies"].([]any) {
			agencies[a.(map[string]any)["id"].(string)] = true
		}
		for _, r := range refs["routes"].([]any) {
			m := r.(map[string]any)
			assert.True(t, agencies[m["agencyId"].(string)], "%s: route %s names agency %s, which is not in references", path, m["id"], m["agencyId"])
		}
	}
}
