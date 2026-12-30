package restapi

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/restapi/testdata"
)

func BenchmarkVehiclePositionsConditionalPoll(b *testing.B) {
	api := createTestApi(b)
	b.Cleanup(api.GtfsManager.MockResetRealTimeData)
	vehicles := make([]gtfs.Vehicle, 1000)
	for i := range vehicles {
		vehicles[i] = positionedVehicle(strconv.Itoa(i), 47.6)
	}
	api.GtfsManager.MockSetAgencyVehicles("_benchmark", testdata.Raba.ID, vehicles)

	req := httptest.NewRequest(http.MethodGet, vehiclePositionsURL(testdata.Raba.ID), nil)
	req.SetPathValue("id", testdata.Raba.ID+".pb")
	first := httptest.NewRecorder()
	api.vehiclePositionsForAgencyHandler(first, req)
	require.Equal(b, http.StatusOK, first.Code)
	require.NotEmpty(b, first.Header().Get("ETag"))
	req.Header.Set("If-None-Match", first.Header().Get("ETag"))

	b.ReportAllocs()
	for b.Loop() {
		response := httptest.NewRecorder()
		api.vehiclePositionsForAgencyHandler(response, req)
		if response.Code != http.StatusNotModified {
			b.Fatalf("conditional poll returned %d, want 304", response.Code)
		}
	}
}
