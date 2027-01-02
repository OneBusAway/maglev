package restapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/servicedate"
)

// tripListTrips all run on the scenario's service date only. The two block legs
// are on different routes, so querying multiDayRouteID while the second leg
// runs reports the first one.
//
// The other trips each run in an area of their own, a degree of latitude
// apart. express serves one stop early on its service date and then runs for
// four more days. bus ends within the hour. The split block's first leg ends
// on the service date and its second leg, on another route, two days later.
const tripListTrips = "route_id,service_id,trip_id,block_id,shape_id\n" +
	multiDayRouteID + "," + multiDayServiceID + ",one-day,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",overnight,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",multi-day,,line\n" +
	multiDayRouteID + "," + multiDayServiceID + ",leg-1,multi-day-block,line\n" +
	"other-route," + multiDayServiceID + ",leg-2,multi-day-block,line\n" +
	"express-route," + multiDayServiceID + ",express,,express-line\n" +
	"bus-route," + multiDayServiceID + ",bus,,bus-line\n" +
	"split-route-1," + multiDayServiceID + ",split-1,split-block,split-line\n" +
	"split-route-2," + multiDayServiceID + ",split-2,split-block,split-line\n"

const tripListStopTimes = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
	"one-day,08:00:00,08:00:00,west,1\none-day,09:00:00,09:00:00,east,2\n" +
	"overnight,23:00:00,23:00:00,west,1\novernight,25:00:00,25:00:00,east,2\n" +
	"multi-day,10:00:00,10:00:00,west,1\nmulti-day,58:00:00,58:00:00,east,2\n" +
	"leg-1,10:00:00,10:00:00,west,1\nleg-1,30:00:00,30:00:00,east,2\n" +
	"leg-2,31:00:00,31:00:00,east,1\nleg-2,58:00:00,58:00:00,west,2\n" +
	"express,10:00:00,10:00:00,express-near,1\nexpress,106:00:00,106:00:00,express-far,2\n" +
	"bus,08:00:00,08:00:00,bus-a,1\nbus,09:00:00,09:00:00,bus-b,2\n" +
	"split-1,10:00:00,10:00:00,split-a,1\nsplit-1,12:00:00,12:00:00,split-b,2\n" +
	"split-2,13:00:00,13:00:00,split-b,1\nsplit-2,58:00:00,58:00:00,split-c,2\n"

const tripListStops = "stop_id,stop_name,stop_lat,stop_lon\n" +
	"west,West,10.0,76.00\neast,East,10.0,76.04\n" +
	"express-near,Express Near,11.0,76.00\nexpress-far,Express Far,11.0,76.20\n" +
	"bus-a,Bus A,12.0,76.00\nbus-b,Bus B,12.0,76.04\n" +
	"split-a,Split A,13.0,76.00\nsplit-b,Split B,13.0,76.04\nsplit-c,Split C,13.0,76.08\n"

const tripListShapes = "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
	"line,10.0,76.00,1\nline,10.0,76.04,2\n" +
	"express-line,11.0,76.00,1\nexpress-line,11.0,76.20,2\n" +
	"bus-line,12.0,76.00,1\nbus-line,12.0,76.04,2\n" +
	"split-line,13.0,76.00,1\nsplit-line,13.0,76.08,2\n"

func createTestApiWithTripListData(t *testing.T, scenario multiDayScenario) *RestAPI {
	t.Helper()
	date := strings.ReplaceAll(scenario.serviceDate, "-", "")
	files := multiDayFixtureFiles(scenario.timezone)
	for _, routeID := range []string{"other-route", "express-route", "bus-route", "split-route-1", "split-route-2"} {
		files["routes.txt"] += routeID + "," + multiDayAgencyID + "," + routeID + ",Route " + routeID + ",2\n"
	}
	files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
		multiDayServiceID + ",1,1,1,1,1,1,1," + date + "," + date + "\n"
	files["trips.txt"] = tripListTrips
	files["stops.txt"] = tripListStops
	files["stop_times.txt"] = tripListStopTimes
	files["shapes.txt"] = tripListShapes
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

// A train is listed for as long as it runs inside the search box, so the day
// it started on is still needed after it has left its last stop there. The box
// holds express-near, which the train left 45 hours earlier, and not
// express-far.
func TestTripsForLocation_MultiDayTripPastItsStopsInBounds(t *testing.T) {
	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			api := createTestApiWithTripListData(t, scenario)
			serviceDayStart := scenario.serviceDayStart(t)

			resp, model := callAPIHandler[dstTripListResponse](t, api, fmt.Sprintf(
				"/api/where/trips-for-location.json?lat=11.0&lon=76.08&latSpan=0.1&lonSpan=0.18&key=TEST&includeStatus=true&time=%d",
				serviceDayStart.Add(55*time.Hour).UnixMilli()))
			require.Equal(t, http.StatusOK, resp.StatusCode)

			require.Len(t, model.Data.List, 1)
			entry := model.Data.List[0]
			assert.Equal(t, multiDayAgencyID+"_express", entry.TripId)
			assert.Equal(t, serviceDayStart.UnixMilli(), entry.ServiceDate)
			require.NotNil(t, entry.Status)
			assert.Equal(t, serviceDayStart.UnixMilli(), entry.Status.ServiceDate)
		})
	}
}

// A block is listed through the route of any of its trips, so a route whose own
// trip ended on the service date still reads that day while a later leg of the
// block runs.
func TestTripsForRoute_MultiDayBlockOnAnotherRoute(t *testing.T) {
	scenario := multiDayScenarios[0]
	api := createTestApiWithTripListData(t, scenario)
	serviceDayStart := scenario.serviceDayStart(t)

	resp, model := callAPIHandler[dstTripListResponse](t, api, fmt.Sprintf(
		"/api/where/trips-for-route/%s_split-route-1.json?key=TEST&includeStatus=true&time=%d",
		multiDayAgencyID, serviceDayStart.Add(55*time.Hour).UnixMilli()))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Len(t, model.Data.List, 1)
	assert.Equal(t, multiDayAgencyID+"_split-1", model.Data.List[0].TripId)
	assert.Equal(t, serviceDayStart.UnixMilli(), model.Data.List[0].ServiceDate)
}

// The lookback reads only the days a trip of the area or route can still be
// running from, so a feed with one multi-day train costs nothing where only
// short trips run.
func TestRunningDayOffset_FollowsTheTripsServed(t *testing.T) {
	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			api := createTestApiWithTripListData(t, scenario)
			ctx := context.Background()
			location, err := time.LoadLocation(scenario.timezone)
			require.NoError(t, err)
			serviceDayStart := scenario.serviceDayStart(t)

			tests := []struct {
				name    string
				offset  time.Duration
				stopIDs []string
				routeID string
				want    int
			}{
				{"short trips only", 55 * time.Hour, []string{"bus-a", "bus-b"}, "bus-route", yesterdayOffset},
				// A 106-hour trip can have started four days before the query day.
				{"a train that has left its stop", 55 * time.Hour, []string{"express-near"}, "express-route", -4},
				{"a block whose later leg is elsewhere", 55 * time.Hour, []string{"split-a"}, "split-route-1", -2},
				{"that block after its last stop", 59 * time.Hour, []string{"split-a"}, "split-route-1", yesterdayOffset},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					now := serviceDayStart.Add(tt.offset)
					queryDay := servicedate.FromInstant(now, location)
					assert.Equal(t, tt.want, api.runningDayOffsetForStops(ctx, queryDay, location, now, tt.stopIDs), "stops")
					assert.Equal(t, tt.want, api.runningDayOffsetForRoute(ctx, queryDay, location, now, tt.routeID), "route")
				})
			}
		})
	}
}

// TestRunningDayOffsetForStopsPastSQLiteLimit sends more stop IDs than one
// statement can bind. A failed query is logged and stops at yesterday, so only
// the block's stop in a later batch, reaching two days back, shows the batches
// ran and their results were combined.
func TestRunningDayOffsetForStopsPastSQLiteLimit(t *testing.T) {
	scenario := multiDayScenarios[0]
	api := createTestApiWithTripListData(t, scenario)

	const pastSQLiteLimit = 32767
	stopIDs := make([]string, pastSQLiteLimit)
	for i := range stopIDs {
		stopIDs[i] = fmt.Sprintf("synthetic_stop_%05d", i)
	}
	stopIDs[pastSQLiteLimit-1] = "split-a"

	now := scenario.serviceDayStart(t).Add(55 * time.Hour)
	offset := api.runningDayOffsetForStops(context.Background(), servicedate.FromInstant(now, time.UTC), time.UTC, now, stopIDs)
	assert.Equal(t, -2, offset)
}

// A failed lookup must not narrow the lookback. It falls back to the feed's
// longest trip, 106 hours here, so no day that a train needs is dropped.
func TestRunningDayOffset_FailedLookupUsesTheFeedBound(t *testing.T) {
	scenario := multiDayScenarios[0]
	api := createTestApiWithTripListData(t, scenario)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	now := scenario.serviceDayStart(t).Add(55 * time.Hour)
	queryDay := servicedate.FromInstant(now, time.UTC)
	assert.Equal(t, -4, api.runningDayOffsetForStops(ctx, queryDay, time.UTC, now, []string{"bus-a"}), "stops")
	assert.Equal(t, -4, api.runningDayOffsetForRoute(ctx, queryDay, time.UTC, now, "bus-route"), "route")
}

// TestTripsForLocation_MultiDayBlockNeighbors verifies that a trip running from
// an earlier service day keeps its previous and next block neighbors when
// includeSchedule=true, even while another service runs on the query day and
// previous day.
func TestTripsForLocation_MultiDayBlockNeighbors(t *testing.T) {
	for _, scenario := range multiDayScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			date := strings.ReplaceAll(scenario.serviceDate, "-", "")
			files := multiDayFixtureFiles(scenario.timezone)
			files["routes.txt"] += "other-route," + multiDayAgencyID + ",other-route,Other Route,2\n"
			files["calendar.txt"] = "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
				multiDayServiceID + ",1,1,1,1,1,1,1," + date + "," + date + "\n" +
				"other-day-svc,1,1,1,1,1,1,1,20250101,20991231\n"
			files["trips.txt"] = "route_id,service_id,trip_id,block_id,shape_id\n" +
				multiDayRouteID + "," + multiDayServiceID + ",leg-1,multi-day-block,line\n" +
				"other-route," + multiDayServiceID + ",leg-2,multi-day-block,line\n" +
				multiDayRouteID + "," + multiDayServiceID + ",leg-3,multi-day-block,line\n" +
				multiDayRouteID + ",other-day-svc,other-day-trip,multi-day-block,line\n"
			files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon\n" +
				"west,West,10.0,76.00\n" +
				"east,East,10.0,76.04\n"
			files["stop_times.txt"] = "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
				"leg-1,10:00:00,10:00:00,west,1\nleg-1,30:00:00,30:00:00,east,2\n" +
				"leg-2,31:00:00,31:00:00,east,1\nleg-2,58:00:00,58:00:00,west,2\n" +
				"leg-3,58:10:00,58:10:00,west,1\nleg-3,60:00:00,60:00:00,east,2\n" +
				"other-day-trip,12:00:00,12:00:00,west,1\nother-day-trip,12:30:00,12:30:00,east,2\n"
			files["shapes.txt"] = "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" +
				"line,10.0,76.00,1\nline,10.0,76.04,2\n"

			serviceDayStart := scenario.serviceDayStart(t)
			queryTime := serviceDayStart.Add(55 * time.Hour)
			api := createTestApiWithGTFSFixture(t, clock.NewMockClock(queryTime),
				"trip-list-multiday-neighbors.zip", files)

			resp, model := callAPIHandler[TripsForLocationResponse](t, api, fmt.Sprintf(
				"/api/where/trips-for-location.json?lat=10.0&lon=76.02&latSpan=0.1&lonSpan=0.1&key=TEST&includeSchedule=true&time=%d",
				queryTime.UnixMilli()))
			require.Equal(t, http.StatusOK, resp.StatusCode)

			gotIndex := -1
			wantTripID := multiDayAgencyID + "_leg-2"
			for i, entry := range model.Data.List {
				if entry.TripId == wantTripID {
					gotIndex = i
					break
				}
			}
			require.NotEqual(t, -1, gotIndex, "expected %s in trips-for-location response", wantTripID)
			entry := model.Data.List[gotIndex]
			assert.Equal(t, serviceDayStart.UnixMilli(), entry.ServiceDate)
			require.NotNil(t, entry.Schedule)
			assert.Equal(t, multiDayAgencyID+"_leg-1", entry.Schedule.PreviousTripId)
			assert.Equal(t, multiDayAgencyID+"_leg-3", entry.Schedule.NextTripId)
		})
	}
}
