package restapi

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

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

func TestArrivalsAndDeparturesForLocationTripStatusStopKeepsAllRoutes(t *testing.T) {
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(nearbyIntervalClock), "status-stop.zip", nearbyIntervalMondayFiles("25:00:00"))
	const terminal = nearbyIntervalAgencyID + "_s-far"
	both := []string{nearbyIntervalAgencyID + "_bus", nearbyIntervalAgencyID + "_tram"}
	query := url.Values{
		"lat": {"37.7749"}, "lon": {"-122.4194"}, "radius": {"5"},
		"time":          {strconv.FormatInt(nearbyIntervalClock.Add(-2*time.Hour+4*time.Minute).UnixMilli(), 10)},
		"minutesBefore": {"5"}, "minutesAfter": {"5"},
	}

	resp, model := callAPIHandler[ArrivalsAndDeparturesForLocationResponse](t, api, arrivalsForLocationURL(query))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.Entry.ArrivalsAndDepartures, 1)
	status := model.Data.Entry.ArrivalsAndDepartures[0].TripStatus
	require.NotNil(t, status)
	require.Equal(t, terminal, status.NextStop)
	require.NotContains(t, model.Data.Entry.StopIDs, terminal)
	require.False(t, slices.ContainsFunc(model.Data.Entry.NearbyStopIDs, func(stop models.StopWithDistance) bool {
		return stop.StopID == terminal
	}))

	// Every route reaches the terminal at 26:00, outside Monday's interval,
	// but a stop named only by trip status keeps every route.
	assertLocationStopRoutes(t, model.Data.References, terminal, both, both)
}
