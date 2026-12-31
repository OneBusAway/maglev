package restapi

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/restapi/testdata"
)

// The import stores each stop's direction, so the API serves stops.direction
// as stored. A stop the import found no direction for stays unknown, even
// when its shapes could give one: here stop 4062's shapes give SE.
func TestStopDirection_ServesStoredUnknownWithoutRecomputing(t *testing.T) {
	api := createTestApiWithFeed(t, filepath.Join("../../testdata", "raba.zip"))
	_, err := api.GtfsManager.GtfsDB.DB.ExecContext(context.Background(),
		`UPDATE stops SET direction = NULL WHERE id = '4062'`)
	require.NoError(t, err)

	t.Run("stop", func(t *testing.T) {
		resp, model := callAPIHandler[StopEntryResponse](t, api, stopURL(testdata.Stop4062.ID))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, testdata.Stop4062.ID, model.Data.Entry.ID)
		assert.Equal(t, "", model.Data.Entry.Direction)
	})

	t.Run("stops-for-route", func(t *testing.T) {
		_, model := callAPIHandler[StopsForRouteResponse](t, api, "/api/where/stops-for-route/25_154.json?key=TEST")
		stop := findStopReference(t, model.Data.References.Stops, testdata.Stop4062.ID)
		assert.Equal(t, "", stop.Direction)
	})

	t.Run("search stops", func(t *testing.T) {
		_, model := callAPIHandler[StopsResponse](t, api, "/api/where/search/stop.json?key=TEST&input=Hillmonte")
		stop := findStopReference(t, model.Data.List, testdata.Stop4062.ID)
		assert.Equal(t, "", stop.Direction)
	})

	t.Run("arrivals-and-departures-for-stop", func(t *testing.T) {
		_, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, "/api/where/arrivals-and-departures-for-stop/"+testdata.Stop4062.ID+".json?key=TEST")
		stop := findStopReference(t, model.Data.References.Stops, testdata.Stop4062.ID)
		assert.Equal(t, "", stop.Direction)
	})

	t.Run("arrival-and-departure-for-stop", func(t *testing.T) {
		serviceDate := time.Date(2025, 6, 12, 12, 0, 0, 0, time.UTC)
		endpoint := fmt.Sprintf("/api/where/arrival-and-departure-for-stop/%s.json?key=TEST&tripId=25_0f36bccf-c435-4b31-b001-da345d06a57d&serviceDate=%d",
			testdata.Stop4062.ID, serviceDate.UnixMilli())
		_, model := callAPIHandler[ArrivalAndDepartureResponse](t, api, endpoint)
		stop := findStopReference(t, model.Data.References.Stops, testdata.Stop4062.ID)
		assert.Equal(t, "", stop.Direction)
	})

	t.Run("trip-details", func(t *testing.T) {
		var tripID string
		require.NoError(t, api.GtfsManager.GtfsDB.DB.QueryRowContext(context.Background(),
			`SELECT trip_id FROM stop_times WHERE stop_id = '4062' LIMIT 1`).Scan(&tripID))
		_, model := callAPIHandler[TripDetailsResponse](t, api, "/api/where/trip-details/25_"+tripID+".json?key=TEST")
		stop := findStopReference(t, model.Data.References.Stops, testdata.Stop4062.ID)
		assert.Equal(t, "", stop.Direction)
	})
}

func findStopReference(t *testing.T, stops []models.Stop, stopID string) models.Stop {
	t.Helper()
	for _, stop := range stops {
		if stop.ID == stopID {
			return stop
		}
	}
	require.Failf(t, "stop not in references", "stop %s", stopID)
	return models.Stop{}
}
