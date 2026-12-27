package restapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
)

func TestStopPlatformInheritsStationWheelchairBoarding(t *testing.T) {
	files := frequencyFixtureFiles()
	files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station,wheelchair_boarding\n" +
		freqStopAID + ",Platform A,37.7749,-122.4194,0,station,0\n" +
		freqStopBID + ",Platform B,37.7849,-122.4094,0,station,2\n" +
		"entrance,Main Entrance,37.776,-122.42,2,station,\n" +
		"station,Central Station,37.775,-122.42,1,,1\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "station-accessibility.zip", files)
	t.Cleanup(api.Shutdown)

	for _, tc := range []struct{ stop, want string }{
		{freqStopAID, "ACCESSIBLE"},
		{freqStopBID, "NOT_ACCESSIBLE"},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			stopID := freqAgencyID + "_" + tc.stop
			resp, model := callAPIHandler[struct {
				Data struct{ Entry models.Stop }
			}](t, api, stopURL(stopID))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.want, model.Data.Entry.WheelchairBoarding)

			resp, arrivals := callAPIHandler[ArrivalsAndDeparturesResponse](t, api, arrivalsAndDeparturesURL(stopID))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			stops := arrivals.Data.References.Stops
			index := slices.IndexFunc(stops, func(stop models.Stop) bool { return stop.ID == stopID })
			require.NotEqual(t, -1, index, "requested stop must appear in arrivals references")
			assert.Equal(t, tc.want, stops[index].WheelchairBoarding)
		})
	}

	entrance, err := api.GtfsManager.GtfsDB.Queries.GetStop(t.Context(), "entrance")
	require.NoError(t, err)
	assert.Equal(t, int64(1), nulls.Int64OrDefault(entrance.WheelchairBoarding, 0))
}
