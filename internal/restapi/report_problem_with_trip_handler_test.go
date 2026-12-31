package restapi

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/app"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

func reportProblemWithTripURL(tripID string, params ...url.Values) string {
	q := url.Values{"key": {"TEST"}}
	for _, p := range params {
		maps.Copy(q, p)
	}
	return "/api/where/report-problem-with-trip/" + tripID + ".json?" + q.Encode()
}

func TestReportProblemWithTripRequiresValidApiKey(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[EmptyResponse](t, api,
		"/api/where/report-problem-with-trip/12345.json?key=invalid")

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, http.StatusUnauthorized, model.Code)
	assert.Equal(t, "permission denied", model.Text)
}

func TestReportProblemWithTripEndToEnd(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_12345", url.Values{
		"serviceDate":          {"1291536000000"},
		"vehicleId":            {"1_3521"},
		"stopId":               {"1_75403"},
		"code":                 {"vehicle_never_came"},
		"userComment":          {"Test"},
		"userOnVehicle":        {"true"},
		"userVehicleNumber":    {"1234"},
		"userLat":              {"47.6097"},
		"userLon":              {"-122.3331"},
		"userLocationAccuracy": {"10"},
	}))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.StatusOK, model.Code)
	assert.Equal(t, "OK", model.Text)

	nullResp, nullModel := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("", url.Values{
		"code": {"vehicle_never_came"},
	}))

	assert.Equal(t, http.StatusBadRequest, nullResp.StatusCode, "Should return 400 when ID is missing")
	assert.Equal(t, http.StatusBadRequest, nullModel.Code)
	assert.Equal(t, "id cannot be empty", nullModel.Text)
}

func TestReportProblemWithTripMinimalParams(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_12345"))

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)
}

func TestReportProblemWithTripSanitization(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_12345", url.Values{
		"code":    {"vehicle_never_came"},
		"userLat": {"invalid"},
		"userLon": {"not_a_number"},
	}))

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, http.StatusBadRequest, model.Code)

	longComment := strings.Repeat("a", 1000)
	respLong, modelLong := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_12345", url.Values{
		"code":        {"vehicle_never_came"},
		"userComment": {longComment},
	}))

	assert.Equal(t, http.StatusOK, respLong.StatusCode, "Should handle massive user comments gracefully")
	assert.Equal(t, http.StatusOK, modelLong.Code)
}

// TestReportProblemWithTripCoordinateRangeValidation verifies that out-of-range userLat
// and userLon parameters return HTTP 400 with validation errors instead of database 500s.
func TestReportProblemWithTripCoordinateRangeValidation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	api.rateLimiter = NewRateLimitMiddleware(10000, time.Second, nil, api.Clock)

	tests := []struct {
		name           string
		params         url.Values
		expectedErrors map[string]string
	}{
		{name: "userLat too high", params: url.Values{"userLat": {"100"}, "userLon": {"-122.3331"}}, expectedErrors: map[string]string{"userLat": "latitude must be between -90 and 90"}},
		{name: "userLat too low", params: url.Values{"userLat": {"-95"}, "userLon": {"-122.3331"}}, expectedErrors: map[string]string{"userLat": "latitude must be between -90 and 90"}},
		{name: "userLon too high", params: url.Values{"userLat": {"47.6097"}, "userLon": {"200"}}, expectedErrors: map[string]string{"userLon": "longitude must be between -180 and 180"}},
		{name: "userLon too low", params: url.Values{"userLat": {"47.6097"}, "userLon": {"-200"}}, expectedErrors: map[string]string{"userLon": "longitude must be between -180 and 180"}},
		{name: "both coordinates out of range", params: url.Values{"userLat": {"95"}, "userLon": {"190"}}, expectedErrors: map[string]string{
			"userLat": "latitude must be between -90 and 90",
			"userLon": "longitude must be between -180 and 180",
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, model := callAPIHandler[strictValidationResponse](t, api, reportProblemWithTripURL("1_12345", tt.params))
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, http.StatusBadRequest, model.Code)
			for field, msg := range tt.expectedErrors {
				assert.Contains(t, model.Data.FieldErrors[field], msg)
			}
		})
	}

	for _, bt := range []struct {
		name, lat, lon string
	}{
		{name: "max valid coordinates", lat: "90", lon: "180"},
		{name: "min valid coordinates", lat: "-90", lon: "-180"},
	} {
		t.Run(bt.name, func(t *testing.T) {
			resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_boundary_trip", url.Values{
				"userLat": {bt.lat},
				"userLon": {bt.lon},
			}))
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, http.StatusOK, model.Code)
		})
	}
}

func TestReportProblemWithTripDatabaseFailure(t *testing.T) {
	api := apiWithClosedDB(t)

	resp, model := callAPIHandler[models.ResponseModel](t, api, reportProblemWithTripURL("1_12345"))
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.Equal(t, http.StatusInternalServerError, model.Code)
	assert.Equal(t, "internal server error", model.Text)
	assert.Equal(t, models.APIVersion, model.Version)
}

func TestReportProblemWithTripNullStorage(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_12345", url.Values{
		"vehicleId": {"1_3521"},
		"stopId":    {"1_75403"},
	}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	reports, err := api.GtfsManager.GtfsDB.Queries.GetProblemReportsByTrip(t.Context(), "12345")
	require.NoError(t, err)
	require.NotEmpty(t, reports)

	latest := reports[0]
	assert.True(t, latest.VehicleID.Valid)
	assert.Equal(t, "1_3521", latest.VehicleID.String)
	assert.True(t, latest.StopID.Valid)
	assert.Equal(t, "1_75403", latest.StopID.String)
	assert.False(t, latest.Code.Valid, "omitted code should be stored as SQL NULL")
	assert.False(t, latest.UserComment.Valid, "omitted userComment should be stored as SQL NULL")
	assert.False(t, latest.UserVehicleNumber.Valid, "omitted userVehicleNumber should be stored as SQL NULL")
}

func TestReportProblemWithTripTruncatesLongFields(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	tooLong := strings.Repeat("x", utils.MaxReportFieldLength+1)
	resp, model := callAPIHandler[EmptyResponse](t, api, reportProblemWithTripURL("1_long-fields-trip", url.Values{
		"vehicleId":         {tooLong},
		"stopId":            {tooLong},
		"code":              {tooLong},
		"userVehicleNumber": {tooLong},
	}))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, http.StatusOK, model.Code)

	reports, err := api.GtfsManager.GtfsDB.Queries.GetProblemReportsByTrip(t.Context(), "long-fields-trip")
	require.NoError(t, err)
	require.Len(t, reports, 1)

	truncated := tooLong[:utils.MaxReportFieldLength]
	stored := reports[0]
	assert.Equal(t, truncated, stored.VehicleID.String, "vehicleId")
	assert.Equal(t, truncated, stored.StopID.String, "stopId")
	assert.Equal(t, truncated, stored.Code.String, "code")
	assert.Equal(t, truncated, stored.UserVehicleNumber.String, "userVehicleNumber")
}

func TestReportProblemWithTripValidatesServiceDateBeforeDatabaseAccess(t *testing.T) {
	// No GTFS DB is initialized: invalid input must return HTTP 400 before accessing the database.
	api := &RestAPI{Application: &app.Application{Clock: clock.RealClock{}}}
	req := httptest.NewRequest(http.MethodGet, "/api/where/report-problem-with-trip.json?tripId=1_12345&serviceDate=invalid", nil)
	recorder := httptest.NewRecorder()

	api.reportProblemWithTripHandler(recorder, req)

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	var model strictValidationResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &model))
	assert.Equal(t, http.StatusBadRequest, model.Code)
	assert.Contains(t, model.Data.FieldErrors["serviceDate"], `Invalid field value for field "serviceDate".`)
}

func TestReportProblemWithTripServiceDateValidation(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	api.rateLimiter = NewRateLimitMiddleware(10000, time.Second, nil, api.Clock)

	tests := []struct {
		name            string
		serviceDate     string
		setParam        bool
		expectedStatus  int
		expectError     bool
		expectedMessage string
	}{
		{
			name:            "malformed non-numeric string",
			serviceDate:     "abc",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:            "floating point string",
			serviceDate:     "12.34",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:            "overflow max int64 by 1",
			serviceDate:     "9223372036854775808",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:            "underflow min int64 by 1",
			serviceDate:     "-9223372036854775809",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:            "whitespace padded number rejected",
			serviceDate:     " 60 ",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:            "whitespace only string rejected",
			serviceDate:     "   ",
			setParam:        true,
			expectedStatus:  http.StatusBadRequest,
			expectError:     true,
			expectedMessage: `Invalid field value for field "serviceDate".`,
		},
		{
			name:           "valid epoch timestamp",
			serviceDate:    "1291536000000",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "valid max int64 boundary",
			serviceDate:    "9223372036854775807",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "valid min int64 boundary",
			serviceDate:    "-9223372036854775808",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "valid zero",
			serviceDate:    "0",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "valid negative number",
			serviceDate:    "-1",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "empty string accepted as omitted",
			serviceDate:    "",
			setParam:       true,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
		{
			name:           "parameter omitted entirely",
			setParam:       false,
			expectedStatus: http.StatusOK,
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := url.Values{}
			if tt.setParam {
				params.Set("serviceDate", tt.serviceDate)
			}
			endpoint := reportProblemWithTripURL("1_12345", params)

			if tt.expectError {
				resp, model := callAPIHandler[strictValidationResponse](t, api, endpoint)
				require.Equal(t, tt.expectedStatus, resp.StatusCode)
				require.Equal(t, tt.expectedStatus, model.Code)
				require.Contains(t, model.Data.FieldErrors, "serviceDate")
				assert.Contains(t, model.Data.FieldErrors["serviceDate"], tt.expectedMessage)
			} else {
				resp, model := callAPIHandler[EmptyResponse](t, api, endpoint)
				require.Equal(t, tt.expectedStatus, resp.StatusCode)
				require.Equal(t, tt.expectedStatus, model.Code)
			}
		})
	}
}
