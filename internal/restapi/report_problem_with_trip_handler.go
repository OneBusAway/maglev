package restapi

import (
	"database/sql"
	"errors"
	"net/http"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// reportProblemWithTripHandler accepts a user-submitted problem report for a specific trip
// and persists it to the database.
func (api *RestAPI) reportProblemWithTripHandler(w http.ResponseWriter, r *http.Request) {
	reqLogger := logging.ForComponent(r.Context(), "problem_reporting")
	agencyID, tripID, ok := api.extractAgencyCodeID(w, r, "tripId")
	if !ok {
		return
	}
	// The raw GTFS trip ID (e.g., "t_123")
	compositeID := utils.FormCombinedID(agencyID, tripID) // The API ID (e.g., "1_t_123")

	// Safety check: Ensure DB is initialized
	if api.GtfsManager == nil || api.GtfsManager.GtfsDB == nil || api.GtfsManager.GtfsDB.Queries == nil {
		reqLogger.Error("report problem with trip failed: GTFS DB not initialized")
		api.serverErrorResponse(w, r, errors.New("GTFS DB not initialized"))
		return
	}

	query := r.URL.Query()

	serviceDate := utils.TruncateReportField(query.Get("serviceDate"))
	vehicleID := utils.TruncateReportField(query.Get("vehicleId"))
	stopID := utils.TruncateReportField(query.Get("stopId"))
	code := utils.TruncateReportField(query.Get("code"))
	userComment := utils.TruncateComment(query.Get("userComment"))
	userVehicleNumber := utils.TruncateReportField(query.Get("userVehicleNumber"))
	var fieldErrors map[string][]string
	userLat, fieldErrors := utils.ParseFloatParam(query, "userLat", fieldErrors)
	userLon, fieldErrors := utils.ParseFloatParam(query, "userLon", fieldErrors)
	userLocationAccuracy, fieldErrors := utils.ParseFloatParam(query, "userLocationAccuracy", fieldErrors)
	userOnVehicle, fieldErrors := utils.ParseBoolParam(query, "userOnVehicle", false, fieldErrors)
	fieldErrors = validateUserLocationParams(query, userLat, userLon, userLocationAccuracy, fieldErrors)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	// Log the problem report for observability
	reqLogger.Info("problem_report_received_for_trip",
		"trip_id", tripID,
		"composite_id", compositeID,
		"code", code,
		"service_date", serviceDate,
		"vehicle_id", vehicleID,
		"stop_id", stopID)

	onVehicleValue := int64(0)
	if userOnVehicle {
		onVehicleValue = 1
	}

	// Store the problem report in the database
	now := api.Clock.Now().UnixMilli()
	params := gtfsdb.CreateProblemReportTripParams{
		TripID:               tripID,
		ServiceDate:          nulls.NonEmptyString(serviceDate),
		VehicleID:            nulls.NonEmptyString(vehicleID),
		StopID:               nulls.NonEmptyString(stopID),
		Code:                 nulls.NonEmptyString(code),
		UserComment:          nulls.NonEmptyString(userComment),
		UserLat:              nullableReportFloat(userLat, query.Get("userLat")),
		UserLon:              nullableReportFloat(userLon, query.Get("userLon")),
		UserLocationAccuracy: nullableReportFloat(userLocationAccuracy, query.Get("userLocationAccuracy")),
		UserOnVehicle:        sql.NullInt64{Int64: onVehicleValue, Valid: query.Get("userOnVehicle") != ""},
		UserVehicleNumber:    nulls.NonEmptyString(userVehicleNumber),
		CreatedAt:            now,
		SubmittedAt:          now,
	}

	err := api.GtfsManager.GtfsDB.Queries.CreateProblemReportTrip(r.Context(), params)
	if err != nil {
		reqLogger.Error("failed to store problem report", "error", err,
			"trip_id", tripID)
		api.serverErrorResponse(w, r, err)
		return
	}

	api.sendResponse(w, r, models.NewOKResponse(struct{}{}, api.Clock))
}
