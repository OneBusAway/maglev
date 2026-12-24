package restapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
)

// tripListTrips all run on the scenario's service date only. The two block legs
// are on different routes, so querying multiDayRouteID while the second leg
// runs reports the first one.
const tripListTrips = "route_id,service_id,trip_id,block_id,shape_id\n" +
	multiDayRouteID + "," + multiDayServiceID + ",one-day,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",overnight,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",multi-day,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",leg-1,multi-day-block,line\n" +
	"other-route," + multiDayServiceID + ",leg-2,multi-day-block,line\n"

const tripListStopTimes = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
	"one-day,08:00:00,08:00:00,west,1\none-day,09:00:00,09:00:00,east,2\n" +
	"overnight,23:00:00,23:00:00,west,1\novernight,25:00:00,25:00:00,east,2\n" +
	"multi-day,10:00:00,10:00:00,west,1\nmulti-day,58:00:00,58:00:00,east,2\n" +
	"leg-1,10:00:00,10:00:00,west,1\nleg-1,30:00:00,30:00:00,east,2\n" +
	"leg-2,31:00:00,31:00:00,east,1\nleg-2,58:00:00,58:00:00,west,2\n"

func createTestApiWithTripListData(t *testing.T, scenario multiDayScenario) *RestAPI {
	t.Helper()
	date := strings.ReplaceAll(scenario.serviceDate, "-", "")
	files := multiDayFixtureFiles(scenario.timezone)
	files["routes.txt"] += "other-route," + multiDayAgencyID + ",OR,Other Route,2\n"
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		multiDayServiceID + ",1,1,1,1,1,1,1," + date + "," + date + "\n"
	files["trips.txt"] = tripListTrips
	files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\nwest,West,10.0,76.00\neast,East,10.0,76.04\n"
	files["stop_times.txt"] = tripListStopTimes
	files["shapes.txt"] = "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nline,10.0,76.00,1\nline,10.0,76.04,2\n"
	return createTestApiWithGTFSFixture(t, clock.NewMockClock(scenario.serviceDayStart(t)),
		"trip-list-fixture.zip", files)
}

func TestTripListHandlers_MultiDayTrip(t *testing.T) {
	tests := []struct {
		name         string
		offset       time.Duration
		wantRoute    []string
		wantLocation []string
	}{
		{"one-day trip", 8*time.Hour + 30*time.Minute, []string{"one-day"}, []string{"one-day"}},
		{"just past midnight", 24*time.Hour + 30*time.Minute,
			[]string{"overnight", "multi-day", "leg-1"}, []string{"overnight", "multi-day", "leg-1"}},
		{"third service day", 55 * time.Hour,
			[]string{"multi-day", "leg-1"}, []string{"multi-day", "leg-2"}},
		{"after the last stop", 59 * time.Hour, nil, nil},
	}

	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			api := createTestApiWithTripListData(t, scenario)
			serviceDayStart := scenario.serviceDayStart(t)

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					at := serviceDayStart.Add(tt.offset).UnixMilli()
					for endpoint, want := range map[string][]string{
						fmt.Sprintf("trips-for-route/%s_%s.json?", multiDayAgencyID, multiDayRouteID): tt.wantRoute,
						"trips-for-location.json?lat=10.0&lon=76.02&latSpan=0.1&lonSpan=0.1&":         tt.wantLocation,
					} {
						resp, model := callAPIHandler[dstTripListResponse](t, api,
							fmt.Sprintf("/api/where/%skey=TEST&includeStatus=true&time=%d", endpoint, at))
						require.Equal(t, http.StatusOK, resp.StatusCode)

						var got []string
						for _, entry := range model.Data.List {
							got = append(got, strings.TrimPrefix(entry.TripId, multiDayAgencyID+"_"))
							assert.Equal(t, serviceDayStart.UnixMilli(), entry.ServiceDate, entry.TripId)
							require.NotNil(t, entry.Status, entry.TripId)
							assert.Equal(t, serviceDayStart.UnixMilli(), entry.Status.ServiceDate, entry.TripId)
						}
						assert.ElementsMatch(t, want, got, endpoint)
					}
				})
			}
		})
	}
}
