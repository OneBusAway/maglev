package restapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
)

func TestStopsForAgencyResolvesParentForUnderscoreAgency(t *testing.T) {
	const agencyID = "north_metro"
	const parentID = "central_station"
	files := frequencyFixtureFiles()
	for _, name := range []string{"agency.txt", "routes.txt"} {
		files[name] = strings.ReplaceAll(files[name], freqAgencyID, agencyID)
	}
	files["stops.txt"] = "stop_id,stop_name,stop_lat,stop_lon,location_type,parent_station\n" +
		freqStopAID + ",Platform A,37.7749,-122.4194,0," + parentID + "\n" +
		freqStopBID + ",Platform B,37.7849,-122.4094,0," + parentID + "\n" +
		parentID + ",Central Station,37.775,-122.42,1,\n"
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(frequencyFixtureClock), "parent-namespace.zip", files)

	resp, model := callAPIHandler[ListResponse[models.Stop]](t, api, "/api/where/stops-for-agency/"+agencyID+".json?key=TEST")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.List, 2)
	for _, stop := range model.Data.List {
		assert.Equal(t, agencyID+"_"+parentID, stop.Parent)
	}
	require.Len(t, model.Data.References.Stops, 1)
	assert.Equal(t, agencyID+"_"+parentID, model.Data.References.Stops[0].ID)
}
