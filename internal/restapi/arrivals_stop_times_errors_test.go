package restapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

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
		name           string
		queryMatch     string
		endpoint       string
		windowStartArg int
	}{
		{
			name:           "arrivals-and-departures-for-stop",
			queryMatch:     "-- name: GetStopTimesForStopInWindow :many",
			windowStartArg: 1,
			endpoint: arrivalsAndDeparturesURL(utils.FormCombinedID(loopAgencyID, loopStopHubID),
				url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}),
		},
		{
			name:           "arrivals-and-departures-for-location",
			queryMatch:     "-- name: GetStopTimesForStopsInWindow :many",
			windowStartArg: 0,
			endpoint: arrivalsForLocationURL(loopFixtureCenter,
				url.Values{"minutesBefore": {"60"}, "minutesAfter": {"240"}}),
		},
	}

	windowStart, _ := arrivalCandidateWindow(loopFixtureClock, 60*time.Minute, 240*time.Minute)

	scenarios := []struct {
		name         string
		err          error
		skipMatches  int
		maxFailures  int
		failedDay    int
		code         int
		text         string
		wantArrivals bool
	}{
		{
			name:        "day-0-database-error",
			err:         errors.New("database is locked (SQLITE_BUSY)"),
			skipMatches: 1,
			maxFailures: 1,
			failedDay:   0,
			code:        http.StatusInternalServerError,
			text:        "internal server error",
		},
		{
			name:        "day-0-deadline",
			err:         context.DeadlineExceeded,
			skipMatches: 1,
			maxFailures: 1,
			failedDay:   0,
			code:        http.StatusGatewayTimeout,
			text:        "gateway timeout",
		},
		{
			name:         "spillover-database-error",
			err:          errors.New("database is locked (SQLITE_BUSY)"),
			maxFailures:  1,
			failedDay:    -1,
			code:         http.StatusOK,
			wantArrivals: true,
		},
		{
			name:        "spillover-deadline",
			err:         context.DeadlineExceeded,
			maxFailures: 1,
			failedDay:   -1,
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
					skipMatches: scenario.skipMatches,
					maxFailures: scenario.maxFailures,
				}
				api.GtfsManager.GtfsDB.Queries = gtfsdb.New(failingDB)

				resp, failed := callAPIHandler[EntryResponse[stopTimesErrorEntry]](t, api, endpoint.endpoint)
				require.Equal(t, 1, failingDB.failures, "exactly the intended stop_times query must fail")
				require.Greater(t, len(failingDB.failedArgs), endpoint.windowStartArg,
					"the failed query must carry its window bounds")
				serviceStart := loopFixtureServiceDate.AddDate(0, 0, scenario.failedDay)
				assert.Equal(t, windowStart.Sub(serviceStart).Nanoseconds(),
					failingDB.failedArgs[endpoint.windowStartArg],
					"the injected failure must hit the %d service day", scenario.failedDay)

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
