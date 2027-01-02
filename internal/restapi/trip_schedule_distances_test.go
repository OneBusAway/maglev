package restapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// The stored distances are replaced with values no projection would give, so a
// schedule that calculates its own distances fails.
func TestTripListSchedules_ReadStoredStopDistances(t *testing.T) {
	api := createTestApiWithFeedAndClock(t, "../../testdata/raba.zip", clock.NewMockClock(parityTime))
	_, err := api.GtfsManager.GtfsDB.DB.ExecContext(t.Context(),
		"UPDATE trip_stop_distances SET distance_along_trip_m = 7 * stop_sequence + 1")
	require.NoError(t, err)

	timeMs := parityTime.UnixMilli()
	endpoints := map[string]string{
		"trips-for-route":    fmt.Sprintf("/api/where/trips-for-route/25_151.json?key=TEST&time=%d&includeSchedule=true", timeMs),
		"trips-for-location": fmt.Sprintf("/api/where/trips-for-location.json?key=TEST&lat=40.680372&lon=-122.363588&latSpan=0.3&lonSpan=0.3&time=%d&includeSchedule=true", timeMs),
	}
	for name, endpoint := range endpoints {
		t.Run(name, func(t *testing.T) {
			resp, body := callAPIHandler[struct {
				Data struct {
					List []struct {
						TripID   string                `json:"tripId"`
						Schedule *models.TripsSchedule `json:"schedule"`
					} `json:"list"`
				} `json:"data"`
			}](t, api, endpoint)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotEmpty(t, body.Data.List)

			for _, entry := range body.Data.List {
				tripID, err := utils.ExtractCodeID(entry.TripID)
				require.NoError(t, err)
				rows, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesWithDistanceForTrip(t.Context(), tripID)
				require.NoError(t, err)
				require.NotEmpty(t, rows)
				require.NotNil(t, entry.Schedule)
				require.Len(t, entry.Schedule.StopTimes, len(rows))
				for i, row := range rows {
					assert.Equal(t, utils.FormCombinedID("25", row.StopID), entry.Schedule.StopTimes[i].StopID)
					assert.InDelta(t, float64(7*row.StopSequence+1), entry.Schedule.StopTimes[i].DistanceAlongTrip, 1e-6)
				}
			}
		})
	}
}

func TestScheduledPositionAtTime_UsesStoredDistances(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	shape := []gtfs.ShapePoint{{Latitude: 40, Longitude: -122}, {Latitude: 40.02, Longitude: -122}}
	length := preCalculateCumulativeDistances(shape)[1]
	eight, nine := int64(8*time.Hour), int64(9*time.Hour)
	// The second stop is stored at the middle of the shape.
	stopTimes := []gtfsdb.GetBlockStopTimesWithDistanceForTripIDsRow{
		{StopID: "A", ArrivalTime: eight, DepartureTime: eight},
		{StopID: "B", ArrivalTime: nine, DepartureTime: nine, DistanceAlongTripM: length / 2},
	}
	halfPast := serviceDate.Add(8*time.Hour + 30*time.Minute)

	position := scheduledPositionAtTime(stopTimes, shape, halfPast, serviceDate)
	require.NotNil(t, position)
	assert.InDelta(t, 40.005, position.Lat, 1e-6)
	assert.InDelta(t, -122, position.Lon, 1e-6)

	assert.Nil(t, scheduledPositionAtTime(nil, shape, halfPast, serviceDate), "no stop times")
	assert.Nil(t, scheduledPositionAtTime(stopTimes, shape[:1], halfPast, serviceDate), "no usable shape")
}
