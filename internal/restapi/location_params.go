package restapi

import (
	"database/sql"
	"net/http"
	"net/url"

	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/utils"
)

func (api *RestAPI) parseLocationParams(r *http.Request, fieldErrors map[string][]string) (*gtfs.LocationParams, map[string][]string) {
	queryParams := r.URL.Query()

	lat, fieldErrors := utils.ParseFloatParam(queryParams, "lat", fieldErrors)
	lon, fieldErrors := utils.ParseFloatParam(queryParams, "lon", fieldErrors)
	radius, fieldErrors := utils.ParseFloatParam(queryParams, "radius", fieldErrors)
	latSpan, fieldErrors := utils.ParseFloatParam(queryParams, "latSpan", fieldErrors)
	lonSpan, fieldErrors := utils.ParseFloatParam(queryParams, "lonSpan", fieldErrors)

	if len(fieldErrors) > 0 {
		return nil, fieldErrors
	}

	locationErrors := utils.ValidateLocationParams(lat, lon, radius, latSpan, lonSpan)
	if len(locationErrors) > 0 {
		if fieldErrors == nil {
			fieldErrors = make(map[string][]string)
		}
		for k, v := range locationErrors {
			fieldErrors[k] = append(fieldErrors[k], v...)
		}
		return nil, fieldErrors
	}

	return &gtfs.LocationParams{
		Lat:     lat,
		Lon:     lon,
		Radius:  radius,
		LatSpan: latSpan,
		LonSpan: lonSpan,
	}, nil
}

func validateOptionalFloatField(query url.Values, field string, val float64, validate func(float64) error, fieldErrors map[string][]string) map[string][]string {
	if query.Get(field) != "" && len(fieldErrors[field]) == 0 {
		if err := validate(val); err != nil {
			if fieldErrors == nil {
				fieldErrors = make(map[string][]string)
			}
			fieldErrors[field] = append(fieldErrors[field], err.Error())
		}
	}
	return fieldErrors
}

type reportLocationParams struct {
	UserLat              sql.NullFloat64
	UserLon              sql.NullFloat64
	UserLocationAccuracy sql.NullFloat64
}

// parseReportLocationParams parses userLat, userLon, and userLocationAccuracy for
// problem reports. Negative userLocationAccuracy (sent by iOS when a location fix
// is invalid) clears all three location fields to NULL while keeping the report.
func parseReportLocationParams(query url.Values, fieldErrors map[string][]string) (reportLocationParams, map[string][]string) {
	userLat, fieldErrors := utils.ParseFloatParam(query, "userLat", fieldErrors)
	userLon, fieldErrors := utils.ParseFloatParam(query, "userLon", fieldErrors)
	userLocationAccuracy, fieldErrors := utils.ParseFloatParam(query, "userLocationAccuracy", fieldErrors)

	if query.Get("userLocationAccuracy") != "" && len(fieldErrors["userLocationAccuracy"]) == 0 && userLocationAccuracy < 0 {
		return reportLocationParams{}, fieldErrors
	}

	fieldErrors = validateOptionalFloatField(query, "userLat", userLat, utils.ValidateLatitude, fieldErrors)
	fieldErrors = validateOptionalFloatField(query, "userLon", userLon, utils.ValidateLongitude, fieldErrors)

	return reportLocationParams{
		UserLat:              nullableReportFloat(userLat, query.Get("userLat")),
		UserLon:              nullableReportFloat(userLon, query.Get("userLon")),
		UserLocationAccuracy: nullableReportFloat(userLocationAccuracy, query.Get("userLocationAccuracy")),
	}, fieldErrors
}
