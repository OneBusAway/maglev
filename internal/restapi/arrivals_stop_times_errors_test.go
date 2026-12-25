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
// contract and the spillover-day fallback: a failed day-0 stop_times query must
// not be reported as a 200 with no arrivals, while a failed spillover-day query
// is skipped for database errors and still fails loud on a deadline.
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

	scenarios := []struct {
		name         string
		err          error
		maxFailures  int
		code         int
		text         string
		wantArrivals bool
	}{
		{
			name: "day-0-database-error",
			err:  errors.New("database is locked (SQLITE_BUSY)"),
			code: http.StatusInternalServerError,
			text: "internal server error",
		},
		{
			name: "day-0-deadline",
			err:  context.DeadlineExceeded,
			code: http.StatusGatewayTimeout,
			text: "gateway timeout",
		},
		{
			name:         "spillover-database-error",
			err:          errors.New("database is locked (SQLITE_BUSY)"),
			maxFailures:  1,
			code:         http.StatusOK,
			wantArrivals: true,
		},
		{
			name:        "spillover-deadline",
			err:         context.DeadlineExceeded,
			maxFailures: 1,
			code:        http.StatusGatewayTimeout,
			text:        "gateway timeout",
		},
	}

	for _, endpoint := range endpoints {
		for _, scenario := range scenarios {
			t.Run(endpoint.name+"/"+scenario.name, func(t *testing.T) {
				api := createTestApiWithLoopTripData(t)
				healthyQueries := api.GtfsManager.GtfsDB.Queries
				t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = healthyQueries })

				resp, healthy := callAPIHandler[EntryResponse[stopTimesErrorEntry]](t, api, endpoint.endpoint)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.NotEmpty(t, healthy.Data.Entry.ArrivalsAndDepartures,
					"the fixture must have arrivals for the failure to hide")

				failingDB := &stopSearchFailureDB{
					DBTX:        api.GtfsManager.GtfsDB.DB,
					queryMatch:  endpoint.queryMatch,
					failWith:    scenario.err,
					maxFailures: scenario.maxFailures,
				}
				api.GtfsManager.GtfsDB.Queries = gtfsdb.New(failingDB)

				resp, failed := callAPIHandler[EntryResponse[stopTimesErrorEntry]](t, api, endpoint.endpoint)
				if scenario.maxFailures > 0 {
					assert.Equal(t, scenario.maxFailures, failingDB.failures,
						"only the first (day -1) spillover-day query must fail")
				} else {
					require.Positive(t, failingDB.failures, "the intended stop_times query must fail")
				}
				assert.Equal(t, scenario.code, resp.StatusCode)
				assert.Equal(t, scenario.code, failed.Code)
				if scenario.wantArrivals {
					require.NotEmpty(t, failed.Data.Entry.ArrivalsAndDepartures,
						"the spillover-day failure must leave day-0 arrivals intact")
					assert.Equal(t, healthy.Data.Entry.ArrivalsAndDepartures, failed.Data.Entry.ArrivalsAndDepartures)
					return
				}
				assert.Equal(t, scenario.text, failed.Text)
				assert.Empty(t, failed.Data.Entry.ArrivalsAndDepartures,
					"a failed stop_times query must not publish an empty arrivals list as success")
			})
		}
	}
}
