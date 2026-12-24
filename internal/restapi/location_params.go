package restapi

import (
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

// validateUserLocationParams validates that userLat, userLon, and userLocationAccuracy
// are within valid ranges when present.
func validateUserLocationParams(query url.Values, userLat, userLon, userLocationAccuracy float64, fieldErrors map[string][]string) map[string][]string {
	fieldErrors = validateOptionalFloatField(query, "userLat", userLat, utils.ValidateLatitude, fieldErrors)
	fieldErrors = validateOptionalFloatField(query, "userLon", userLon, utils.ValidateLongitude, fieldErrors)
	fieldErrors = validateOptionalFloatField(query, "userLocationAccuracy", userLocationAccuracy, utils.ValidateLocationAccuracy, fieldErrors)
	return fieldErrors
}
