package restapi

import (
	"database/sql"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
)

func TestTransfersForStopHandler(t *testing.T) {
	api := createTestApi(t)

	resp, body := callAPIHandler[map[string]any](t, api, "/api/v2/transfers-for-stop/25_1000.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	data, ok := body["data"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{map[string]any{
		"fromStopId":   "25_1000",
		"toStopId":     "25_1000",
		"transferType": float64(1),
	}}, data["list"], "RABA has a timed transfer at stop 1000")
}

func TestTransfersForStopHandler_StopWithoutTransfersIsAnEmptyList(t *testing.T) {
	api := createTestApi(t)

	resp, body := callAPIHandler[map[string]any](t, api, "/api/v2/transfers-for-stop/25_4062.json?key=TEST")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	data, ok := body["data"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{}, data["list"])
}

func TestTransfersForStopHandler_NotFound(t *testing.T) {
	api := createTestApi(t)
	tests := []struct {
		name string
		id   string
	}{
		{name: "unknown stop", id: "25_nonexistent"},
		{name: "unknown agency", id: "nonexistent_1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, _ := callAPIHandler[map[string]any](t, api, "/api/v2/transfers-for-stop/"+tt.id+".json?key=TEST")
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
}

// The fixture's stop s1 is served only by agency X's route, so, as in
// stop/{id}, it is not found under agency Y.
func TestTransfersForStopHandler_StopNotServedByAgency(t *testing.T) {
	api := createTestApiWithFeed(t, "../../testdata/two-agency-block.zip")

	resp, _ := callAPIHandler[map[string]any](t, api, "/api/v2/transfers-for-stop/Y_s1.json?key=TEST")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, _ = callAPIHandler[map[string]any](t, api, "/api/v2/transfers-for-stop/X_s1.json?key=TEST")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestTransferModel(t *testing.T) {
	zero := int64(0)
	tests := []struct {
		name string
		row  gtfsdb.GetTransfersForStopRow
		want models.Transfer
	}{
		{
			name: "route-level transfer takes each route's agency",
			row: gtfsdb.GetTransfersForStopRow{
				FromStopID: nulls.String("s1"), ToStopID: nulls.String("s2"),
				FromRouteID: nulls.String("r1"), FromRouteAgencyID: nulls.String("other"),
				ToRouteID: nulls.String("r2"), ToRouteAgencyID: nulls.String("25"),
				TransferType: 1,
			},
			want: models.Transfer{
				FromStopID: "25_s1", ToStopID: "25_s2",
				FromRouteID: "other_r1", ToRouteID: "25_r2",
				TransferType: 1,
			},
		},
		{
			name: "linked trips without stops keep a zero minimum time",
			row: gtfsdb.GetTransfersForStopRow{
				FromTripID: nulls.String("t1"), FromTripAgencyID: nulls.String("25"),
				ToTripID: nulls.String("t2"), ToTripAgencyID: nulls.String("25"),
				TransferType: 5, MinTransferTime: nulls.Int64(0),
			},
			want: models.Transfer{FromTripID: "25_t1", ToTripID: "25_t2", TransferType: 5, MinTransferTime: &zero},
		},
		{
			name: "a trip whose route is missing falls back to the requested agency",
			row: gtfsdb.GetTransfersForStopRow{
				FromStopID: nulls.String("s1"), ToStopID: nulls.String("s1"),
				FromTripID: nulls.String("t1"), FromTripAgencyID: sql.NullString{},
				ToTripID: nulls.String("t2"), ToTripAgencyID: sql.NullString{},
				TransferType: 4,
			},
			want: models.Transfer{FromStopID: "25_s1", ToStopID: "25_s1", FromTripID: "25_t1", ToTripID: "25_t2", TransferType: 4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, transferModel(tt.row, "25"))
		})
	}
}
