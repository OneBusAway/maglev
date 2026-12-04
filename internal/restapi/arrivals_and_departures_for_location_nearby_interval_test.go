package restapi

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

const (
	nearbyIntervalAgencyID = "ni-agency"
	nearbyIntervalBusType  = "3"
	nearbyIntervalTramType = "0"
)

// nearbyIntervalClock is a Monday noon in the agency's timezone (UTC), inside
// the fixture calendar, so the default service interval is Monday 00:00-24:00.
var nearbyIntervalClock = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

// nearbyIntervalFiles builds a feed with one found stop and several nearby
// candidates, each visited at a different time. Every candidate sits within
// 100 m of the found stop and the service runs every day, so the service date
// never excludes a stop and only the stop time can.
func nearbyIntervalFiles() map[string]string {
	return map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			nearbyIntervalAgencyID + ",Interval Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"bus," + nearbyIntervalAgencyID + ",B,Bus," + nearbyIntervalBusType + "\n" +
			"tram," + nearbyIntervalAgencyID + ",T,Tram," + nearbyIntervalTramType + "\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20240101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"s-found,Found,37.7749,-122.4194\n" +
			"s-2300,Visited 23:00,37.7752,-122.4194\n" +
			"s-2400,Visited 24:00,37.7753,-122.4194\n" +
			"s-2500,Visited 25:00 only,37.7754,-122.4194\n" +
			"s-mixed,Visited 25:00 and 10:00,37.7755,-122.4194\n" +
			"s-split,Bus 25:00 and tram 10:00,37.7756,-122.4194\n" +
			"s-far,Terminal,37.8749,-122.4194\n",
		"trips.txt": "route_id,service_id,trip_id\n" +
			"bus,svc,t-found\n" +
			"bus,svc,t-2300\n" +
			"bus,svc,t-2400\n" +
			"bus,svc,t-2500\n" +
			"bus,svc,t-mixed-late\n" +
			"bus,svc,t-mixed-day\n" +
			"bus,svc,t-split-bus\n" +
			"tram,svc,t-split-tram\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			nearbyIntervalVisit("t-found", "s-found", "10:00:00") +
			nearbyIntervalVisit("t-2300", "s-2300", "23:00:00") +
			nearbyIntervalVisit("t-2400", "s-2400", "24:00:00") +
			nearbyIntervalVisit("t-2500", "s-2500", "25:00:00") +
			nearbyIntervalVisit("t-mixed-late", "s-mixed", "25:00:00") +
			nearbyIntervalVisit("t-mixed-day", "s-mixed", "10:00:00") +
			nearbyIntervalVisit("t-split-bus", "s-split", "25:00:00") +
			nearbyIntervalVisit("t-split-tram", "s-split", "10:00:00"),
	}
}

// nearbyIntervalVisit returns the two stop_times rows of a trip that visits
// stopID at the given time and ends at the far terminal.
func nearbyIntervalVisit(tripID, stopID, visitTime string) string {
	return tripID + "," + visitTime + "," + visitTime + "," + stopID + ",1\n" +
		tripID + ",26:00:00,26:00:00,s-far,2\n"
}

func nearbyIntervalStopIDs(stopIDs ...string) []string {
	combined := make([]string, 0, len(stopIDs))
	for _, id := range stopIDs {
		combined = append(combined, nearbyIntervalAgencyID+"_"+id)
	}
	slices.Sort(combined)
	return combined
}

func TestArrivalsAndDeparturesForLocationNearbyStopsRequireVisitInServiceInterval(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "nearby-interval.zip", nearbyIntervalFiles())

	tests := []struct {
		name       string
		routeType  string
		wantNearby []string
	}{
		{
			name:       "without routeType a visit past 24:00 does not qualify",
			wantNearby: nearbyIntervalStopIDs("s-2300", "s-2400", "s-mixed", "s-split"),
		},
		{
			name:       "routeType must match the route whose visit is in the interval",
			routeType:  nearbyIntervalBusType,
			wantNearby: nearbyIntervalStopIDs("s-2300", "s-2400", "s-mixed"),
		},
		{
			name:       "routeType matching the in-interval route keeps the stop",
			routeType:  nearbyIntervalTramType,
			wantNearby: nearbyIntervalStopIDs("s-split"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := url.Values{
				"lat":    {"37.7749"},
				"lon":    {"-122.4194"},
				"radius": {"30"},
			}
			if tt.routeType != "" {
				overrides.Set("routeType", tt.routeType)
			}
			params := []url.Values{overrides}

			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, arrivalsForLocationURL(params...))

			require.Equal(t, http.StatusOK, resp.StatusCode)
			var gotNearby []string
			for _, nearby := range model.Data.Entry.NearbyStopIDs {
				gotNearby = append(gotNearby, nearby.StopID)
			}
			slices.Sort(gotNearby)
			assert.Equal(t, tt.wantNearby, gotNearby)
		})
	}
}

func TestArrivalsAndDeparturesForLocationStopReferenceRouteIDs(t *testing.T) {
	const split = nearbyIntervalAgencyID + "_s-split"
	const late = nearbyIntervalAgencyID + "_s-2500"
	bus := []string{nearbyIntervalAgencyID + "_bus"}
	tram := []string{nearbyIntervalAgencyID + "_tram"}
	both := []string{nearbyIntervalAgencyID + "_bus", nearbyIntervalAgencyID + "_tram"}

	tests := []struct {
		name, busTime, latitude, routeType string
		primary, nearby                    bool
		stopID                             string
		wantRoutes, wantStatic             []string
	}{
		{"late bus/all nearby routes", "25:00:00", "37.7749", "", false, true, split, tram, both},
		{"late bus/nearby tram", "25:00:00", "37.7749", nearbyIntervalTramType, false, true, split, tram, both},
		{"late bus/nearby bus excluded", "25:00:00", "37.7749", nearbyIntervalBusType, false, false, split, nil, nil},
		{"daytime bus/nearby tram", "11:00:00", "37.7749", nearbyIntervalTramType, false, true, split, tram, both},
		{"daytime bus/nearby bus", "11:00:00", "37.7749", nearbyIntervalBusType, false, true, split, bus, both},
		{"daytime bus/all nearby routes", "11:00:00", "37.7749", "", false, true, split, both, both},
		{"late bus/primary interval", "25:00:00", "37.7756", "", true, false, split, tram, both},
		{"daytime bus/primary tram request", "11:00:00", "37.7756", nearbyIntervalTramType, true, false, split, both, both},
		{"late bus/primary without active routes", "25:00:00", "37.7754", "", true, false, late, []string{}, bus},
	}
	apis := map[string]*RestAPI{
		"25:00:00": createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "night-bus.zip", nearbyIntervalMondayFiles("25:00:00")),
		"11:00:00": createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "day-bus.zip", nearbyIntervalMondayFiles("11:00:00")),
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := url.Values{
				"lat": {tt.latitude}, "lon": {"-122.4194"}, "radius": {"5"},
				"minutesBefore": {"5"}, "minutesAfter": {"5"},
			}
			if tt.routeType != "" {
				query.Set("routeType", tt.routeType)
			}
			resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, apis[tt.busTime], arrivalsForLocationURL(query))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.False(t, model.Data.Entry.LimitExceeded)
			require.Empty(t, model.Data.Entry.ArrivalsAndDepartures)

			assert.Equal(t, tt.primary, slices.Contains(model.Data.Entry.StopIDs, tt.stopID))
			assert.Equal(t, tt.nearby, slices.ContainsFunc(model.Data.Entry.NearbyStopIDs, func(stop models.StopWithDistance) bool {
				return stop.StopID == tt.stopID
			}))
			assertLocationStopRoutes(t, model.Data.References, tt.stopID, tt.wantRoutes, tt.wantStatic)
		})
	}
}

func TestArrivalsAndDeparturesForLocationStopReferenceRoutesWhenListsOverlap(t *testing.T) {
	files := nearbyIntervalMondayFiles("11:00:00")
	// The narrow search contains s-split and s-mixed. The closer s-across
	// lies outside it, but qualifies for the nearby tram list.
	files["stops.txt"] += "s-across,Across,37.77556,-122.41936\n"
	files["trips.txt"] += "tram,svc,t-across\n"
	files["stop_times.txt"] += nearbyIntervalVisit("t-across", "s-across", "13:00:00")
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "overlap.zip", files)
	const split = nearbyIntervalAgencyID + "_s-split"
	const across = nearbyIntervalAgencyID + "_s-across"
	tram := []string{nearbyIntervalAgencyID + "_tram"}
	both := []string{nearbyIntervalAgencyID + "_bus", nearbyIntervalAgencyID + "_tram"}
	query := url.Values{
		"lat": {"37.77556"}, "lon": {"-122.4194"}, "latSpan": {"0.0002"}, "lonSpan": {"0.00002"},
		"minutesBefore": {"5"}, "minutesAfter": {"5"}, "routeType": {nearbyIntervalTramType},
	}

	resp, full := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, arrivalsForLocationURL(query))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, full.Data.Entry.StopIDs, split)
	require.Len(t, full.Data.Entry.NearbyStopIDs, 2)
	assert.Equal(t, across, full.Data.Entry.NearbyStopIDs[0].StopID)
	assert.Equal(t, split, full.Data.Entry.NearbyStopIDs[1].StopID)
	assertLocationStopRoutes(t, full.Data.References, split, tram, both)

	query.Set("maxCount", "1")
	resp, limited := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, arrivalsForLocationURL(query))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, limited.Data.Entry.LimitExceeded)
	require.Equal(t, []string{split}, limited.Data.Entry.StopIDs)
	require.Len(t, limited.Data.Entry.NearbyStopIDs, 1)
	assert.Equal(t, across, limited.Data.Entry.NearbyStopIDs[0].StopID)
	assertLocationStopRoutes(t, limited.Data.References, split, both, both)
}

func nearbyIntervalMondayFiles(busTime string) map[string]string {
	files := nearbyIntervalFiles()
	files["calendar.txt"] = strings.Replace(files["calendar.txt"], "svc,1,1,1,1,1,1,1,", "svc,1,0,0,0,0,0,0,", 1)
	files["stop_times.txt"] = strings.Replace(files["stop_times.txt"],
		nearbyIntervalVisit("t-split-bus", "s-split", "25:00:00"),
		nearbyIntervalVisit("t-split-bus", "s-split", busTime), 1)
	return files
}

func assertLocationStopRoutes(t *testing.T, refs models.ReferencesModel, stopID string, wantRoutes, wantStatic []string) {
	t.Helper()
	var stops []models.Stop
	for _, stop := range refs.Stops {
		if stop.ID == stopID {
			stops = append(stops, stop)
		}
	}
	if wantStatic == nil {
		require.Empty(t, stops)
		return
	}
	require.Len(t, stops, 1)
	assert.Equal(t, wantRoutes, stops[0].RouteIDs)
	assert.Equal(t, wantStatic, stops[0].StaticRouteIDs)
	for _, routeID := range wantStatic {
		assert.True(t, slices.ContainsFunc(refs.Routes, func(route models.Route) bool {
			return route.ID == routeID
		}), "missing route reference %s", routeID)
	}
}
