package restapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

type stopTimesErrorEntry struct {
	ArrivalsAndDepartures []models.ArrivalAndDeparture `json:"arrivalsAndDepartures"`
}

// TestArrivalsStopTimesQueryFailureIsNotAnEmpty200 guards the day-0 fail-loud
// contract: a failed stop_times window query must not be reported as a 200 with
// no arrivals, which a rider would read as "no service".
func TestArrivalsStopTimesQueryFailureIsNotAnEmpty200(t *testing.T) {
	endpoints := []struct {
		name       string
		queryMatch string
		endpoint   string
	}{
		{
			name:       "arrivals-and-departures-for-stop",
			queryMatch: "-- name: GetStopTimesForStopInWindow :many",
			endpoint: arrivalsAndDeparturesURL(utils.FormCombinedID(loopAgencyID, loopStopHubID),
				url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}),
		},
		{
			name:       "arrivals-and-departures-for-location",
			queryMatch: "-- name: GetStopTimesForStopsInWindow :many",
			endpoint: arrivalsForLocationURL(loopFixtureCenter,
				url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}),
		},
	}

	failures := []struct {
		name string
		err  error
		code int
		text string
	}{
		{name: "database-error", err: errors.New("database is locked (SQLITE_BUSY)"), code: http.StatusInternalServerError, text: "internal server error"},
		{name: "deadline", err: context.DeadlineExceeded, code: http.StatusGatewayTimeout, text: "gateway timeout"},
	}

	for _, endpoint := range endpoints {
		for _, failure := range failures {
			t.Run(endpoint.name+"/"+failure.name, func(t *testing.T) {
				api := createTestApiWithLoopTripData(t)
				healthyQueries := api.GtfsManager.GtfsDB.Queries
				t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = healthyQueries })

				resp, healthy := callAPIHandler[EntryResponse[stopTimesErrorEntry]](t, api, endpoint.endpoint)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.NotEmpty(t, healthy.Data.Entry.ArrivalsAndDepartures,
					"the fixture must have arrivals for the failure to hide")

				failingDB := &stopSearchFailureDB{
					DBTX:       api.GtfsManager.GtfsDB.DB,
					queryMatch: endpoint.queryMatch,
					failWith:   failure.err,
				}
				api.GtfsManager.GtfsDB.Queries = gtfsdb.New(failingDB)

				resp, failed := callAPIHandler[EntryResponse[stopTimesErrorEntry]](t, api, endpoint.endpoint)
				require.Positive(t, failingDB.failures, "the intended stop_times query must fail")
				assert.Equal(t, failure.code, resp.StatusCode)
				assert.Equal(t, failure.code, failed.Code)
				assert.Equal(t, failure.text, failed.Text)
				assert.Empty(t, failed.Data.Entry.ArrivalsAndDepartures,
					"a failed stop_times query must not publish an empty arrivals list as success")
			})
		}
	}
}
