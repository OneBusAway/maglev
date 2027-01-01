package utils

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/servicedate"
)

func CalculateServiceDate(currentTime time.Time) time.Time {
	year, month, day := currentTime.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, currentTime.Location())
}

// CalculateSecondsSinceServiceDate returns the number of wall-clock seconds elapsed
// since the start of the service date (midnight in the agency's timezone).
//
// Wall-clock seconds are used intentionally: GTFS stop_time values are stored as
// plain seconds-since-midnight offsets with no DST awareness. Using real elapsed
// seconds (time.Sub) would diverge from GTFS by 3600 s during the DST fallback
// ambiguous hour (e.g. when 1:30 AM occurs twice), causing wrong closest-stop
// selections and schedule offsets. Wall-clock math keeps the two in sync.
//
// The day difference is computed using UTC-normalised calendar dates to avoid any
// DST interference in the date arithmetic itself, which correctly handles overnight
// and post-midnight trips (GTFS allows stop times > 24:00:00).
func CalculateSecondsSinceServiceDate(currentTime time.Time, serviceDate time.Time) int64 {
	loc := serviceDate.Location()
	t := currentTime.In(loc)
	h, m, s := t.Clock()
	wallSeconds := int64(h*3600 + m*60 + s)

	// Resolve the service calendar date via servicedate.FromInstant because
	// serviceDate may be a service-day Start (noon-12h, which lands on 23:00 of
	// the previous day on spring-forward) or a skipped midnight.
	// Normalise both calendar dates to UTC midnight so that the subtraction is
	// purely a date difference with no DST offset interference.
	sdate := servicedate.FromInstant(serviceDate, loc)
	tyear, tmonth, tday := t.Date()
	sd := time.Date(sdate.Year, sdate.Month, sdate.Day, 0, 0, 0, 0, time.UTC)
	td := time.Date(tyear, tmonth, tday, 0, 0, 0, 0, time.UTC)
	dayDiff := int64(td.Sub(sd).Hours() / 24)

	return wallSeconds + dayDiff*86400
}

// Converts a GTFS stop-time value (stored as nanoseconds in db since midnight)
// to seconds since midnight.
func NanosToSeconds(nanos int64) int64 {
	return int64(time.Duration(nanos) / time.Second)
}

// EffectiveStopTimeSeconds returns the effective stop time in seconds since midnight,
// using arrivalTimeNanos with a fallback to departureTimeNanos when arrival is zero.
// Both inputs are nanoseconds since midnight (the GTFS database storage format).
func EffectiveStopTimeSeconds(arrivalTimeNanos, departureTimeNanos int64) int64 {
	if arrivalTimeNanos > 0 {
		return int64(time.Duration(arrivalTimeNanos) / time.Second)
	}
	return int64(time.Duration(departureTimeNanos) / time.Second)
}

// ExtractCodeID extracts the `code_id` from a string in the format `{agency_id}_{code_id}`.
func ExtractCodeID(combinedID string) (string, error) {
	parts := strings.SplitN(combinedID, "_", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid format: %s", combinedID)
	}
	return parts[1], nil
}

// ExtractAgencyID extracts the `agency_id` from a string in the format `{agency_id}_{code_id}`.
func ExtractAgencyID(combinedID string) (string, error) {
	parts := strings.SplitN(combinedID, "_", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid format: %s", combinedID)
	}
	return parts[0], nil
}

// ExtractAgencyIDAndCodeID Extract AgencyIDAndCodeID extracts both `agency_id` and `code_id` from a string in the format `{agency_id}_{code_id}`.
func ExtractAgencyIDAndCodeID(combinedID string) (string, string, error) {
	parts := strings.SplitN(combinedID, "_", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid format: %s", combinedID)
	}
	return parts[0], parts[1], nil
}

// FormCombinedID forms a combined ID in the format `{agency_id}_{code_id}` using the given `agencyID` and `codeID`.
func FormCombinedID(agencyID, codeID string) string {
	if codeID == "" || agencyID == "" {
		return ""
	}
	return fmt.Sprintf("%s_%s", agencyID, codeID)
}

// FormBlockID forms a trip's combined block ID; a trip with no block_id is its own block, as in Java.
func FormBlockID(agencyID, blockID, tripID string) string {
	if blockID == "" {
		blockID = tripID
	}
	return FormCombinedID(agencyID, blockID)
}

// MapWheelchairBoarding converts GTFS wheelchair boarding values to our API format
func MapWheelchairBoarding(wheelchairBoarding gtfs.WheelchairBoarding) string {
	switch wheelchairBoarding {
	case gtfs.WheelchairBoarding_Possible:
		return models.Accessible
	case gtfs.WheelchairBoarding_NotPossible:
		return models.NotAccessible
	default:
		return models.UnknownValue
	}
}

// MapBikesAllowed converts GTFS bikes allowed values to our API format
func MapBikesAllowed(bikesAllowed gtfs.BikesAllowed) string {
	switch bikesAllowed {
	case gtfs.BikesAllowed_Allowed:
		return models.Allowed
	case gtfs.BikesAllowed_NotAllowed:
		return models.NotAllowed
	default:
		return models.UnknownValue
	}
}

// MapTripWheelchairAccessible converts a nullable DB wheelchair_accessible value
// to its API string, returning "" when unknown/unset so omitempty omits it.
func MapTripWheelchairAccessible(wheelchairAccessible sql.NullInt64) string {
	if !wheelchairAccessible.Valid || wheelchairAccessible.Int64 == 0 {
		return ""
	}
	return MapWheelchairBoarding(gtfs.WheelchairBoarding(wheelchairAccessible.Int64))
}

// MapTripBikesAllowed converts a nullable DB bikes_allowed value
// to its API string, returning "" when unknown/unset so omitempty omits it.
func MapTripBikesAllowed(bikesAllowed sql.NullInt64) string {
	if !bikesAllowed.Valid || bikesAllowed.Int64 == 0 {
		return ""
	}
	return MapBikesAllowed(gtfs.BikesAllowed(bikesAllowed.Int64))
}

// ParseFloatParam retrieves a float64 value from the provided URL query parameters.
// If the key is not present or the value is invalid, it returns 0 and updates the fieldErrors map.
// - params: URL query parameters.
// - key: The key to look for in the query parameters.
// - fieldErrors: A map to collect validation errors for fields.
// Returns:
// - The parsed float64 value (or 0 if invalid).
// - The updated fieldErrors map containing any validation errors.
func ParseFloatParam(params url.Values, key string, fieldErrors map[string][]string) (float64, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	val := params.Get(key)
	if val == "" {
		return 0, fieldErrors
	}

	f, err := strconv.ParseFloat(val, 64)
	if err != nil || !isFinite(f) {
		fieldErrors[key] = append(fieldErrors[key], fmt.Sprintf("Invalid field value for field %q.", key))
		return 0, fieldErrors
	}
	return f, fieldErrors
}

func ParseRequiredFloatParam(params url.Values, key string, fieldErrors map[string][]string) (float64, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	val := params.Get(key)
	if val == "" {
		fieldErrors[key] = append(fieldErrors[key], fmt.Sprintf("Missing required field %q.", key))
		return 0, fieldErrors
	}

	f, err := strconv.ParseFloat(val, 64)
	if err != nil || !isFinite(f) {
		fieldErrors[key] = append(fieldErrors[key], fmt.Sprintf("Invalid field value for field %q.", key))
		return 0, fieldErrors
	}
	return f, fieldErrors

}

// isFinite reports whether f is neither NaN nor infinite. strconv.ParseFloat
// accepts "NaN" and "Inf", and NaN slips past range checks such as
// lat < -90 || lat > 90 because every comparison with NaN is false.
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// parseIntParam parses an optional signed integer of bitSize (e.g. 32 or 64) from URL query parameters.
// If the key is omitted or empty, it returns nil and preserves fieldErrors.
// If the key cannot be parsed as a signed integer of the specified bitSize, it records an invalid field error.
func parseIntParam(params url.Values, key string, bitSize int, fieldErrors map[string][]string) (*int64, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	val := params.Get(key)
	if val == "" {
		return nil, fieldErrors
	}

	parsed, err := strconv.ParseInt(val, 10, bitSize)
	if err != nil {
		fieldErrors[key] = append(fieldErrors[key], fmt.Sprintf("Invalid field value for field %q.", key))
		return nil, fieldErrors
	}

	return &parsed, fieldErrors
}

// ParseInt64Param retrieves an optional signed 64-bit integer from the provided URL query parameters.
// If the key is not present or empty, it returns nil and the unmodified fieldErrors map.
// If the key is present but cannot be parsed as a signed 64-bit integer, it returns nil and updates
// the fieldErrors map with a validation error matching Java Struts type conversion.
// - params: URL query parameters.
// - key: The key to look for in the query parameters.
// - fieldErrors: A map to collect validation errors for fields.
// Returns:
// - A pointer to the parsed int64 value (or nil if omitted/invalid).
// - The updated fieldErrors map containing any validation errors.
func ParseInt64Param(params url.Values, key string, fieldErrors map[string][]string) (*int64, map[string][]string) {
	return parseIntParam(params, key, 64, fieldErrors)
}

// ParseTimeParameter parses an epoch millisecond timestamp or legacy date-time
// string (yyyy-MM-dd_HH-mm-ss) in the provided location. If timeParam is empty,
// it uses the current time from the provided clock.
func ParseTimeParameter(timeParam string, currentLocation *time.Location, c clock.Clock) (string, time.Time, map[string][]string, bool) {
	if timeParam == "" {
		// No time parameter, use the provided clock's current time
		now := c.Now().In(currentLocation)
		return now.Format("20060102"), now, nil, true
	}

	var parsedTime time.Time
	validFormat := false

	// Check if it's epoch timestamp
	if epochTime, ok := ParseEpochMillis(timeParam); ok {
		// Convert epoch to time preserving milliseconds
		parsedTime = time.UnixMilli(epochTime).In(currentLocation)
		validFormat = true
	} else if strings.Contains(timeParam, "-") {
		// Try yyyy-MM-dd_HH-mm-ss (e.g. "2024-03-15_12-00-00") matching Java DateTimeConverter
		parsed, err := time.ParseInLocation("2006-01-02_15-04-05", timeParam, currentLocation)
		if err == nil {
			parsedTime = parsed
			validFormat = true
		}
	}

	if !validFormat {
		// Invalid format
		fieldErrors := map[string][]string{
			"time": {"Invalid field value for field \"time\"."},
		}
		return "", time.Time{}, fieldErrors, false
	}

	// Valid date, use it
	return parsedTime.Format("20060102"), parsedTime, nil, true
}

// ParseTimeParameterOrNow is ParseTimeParameter for endpoints where Java treats
// time=0 as "not supplied" (`if (_time != 0)`), so an epoch of 0 resolves to the
// clock's current time instead of 1970-01-01.
func ParseTimeParameterOrNow(timeParam string, currentLocation *time.Location, c clock.Clock) (string, time.Time, map[string][]string, bool) {
	if isZeroEpoch(timeParam) {
		timeParam = ""
	}
	return ParseTimeParameter(timeParam, currentLocation, c)
}

// LocationDateTimeLayout is the only datetime format the arrivals time
// parameter accepts besides epoch millis.
const LocationDateTimeLayout = "2006-01-02_15-04-05"

// ParseArrivalTimeParam validates that a time query parameter is either
// absent, empty, an ASCII non-negative integer representing epoch milliseconds,
// or a local datetime formatted as yyyy-MM-dd_HH-mm-ss. Bare dates, negative
// numbers, and unparseable values add an error to fieldErrors matching Java.
func ParseArrivalTimeParam(timeParam string, fieldErrors map[string][]string) (string, map[string][]string) {
	if timeParam == "" {
		return "", fieldErrors
	}
	if _, ok := ParseEpochMillis(timeParam); ok {
		return timeParam, fieldErrors
	}
	if _, err := time.ParseInLocation(LocationDateTimeLayout, timeParam, time.UTC); err == nil {
		return timeParam, fieldErrors
	}
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}
	fieldErrors["time"] = append(fieldErrors["time"], `Invalid field value for field "time".`)
	return "", fieldErrors
}

// ResolveArrivalTime turns a validated time parameter into the query instant.
// Epoch millis are absolute; datetime values are read in the agency's timezone.
// An empty value falls back to now in the given location.
func ResolveArrivalTime(timeParam string, loc *time.Location, now time.Time) time.Time {
	if timeParam == "" {
		return now.In(loc)
	}
	if ms, ok := ParseEpochMillis(timeParam); ok {
		return time.UnixMilli(ms).In(loc)
	}
	parsed, _ := time.ParseInLocation(LocationDateTimeLayout, timeParam, loc)
	return parsed
}

// isZeroEpoch reports whether value is an epoch timestamp equal to 0.
func isZeroEpoch(value string) bool {
	epochMillis, ok := ParseEpochMillis(value)
	return ok && epochMillis == 0
}

// maxCountOverflow selects how values above models.MaxAllowedCount are handled.
type maxCountOverflow int

const (
	rejectAboveMax maxCountOverflow = iota
	clampAboveMax
)

// ParseMaxCount parses the maxCount query parameter with validation.
// It accepts a default value and enforces models.MaxAllowedCount as the ceiling.
// Returns an error in fieldErrors if the value is <= 0 or above the ceiling.
func ParseMaxCount(queryParams url.Values, defaultCount int, fieldErrors map[string][]string) (int, map[string][]string) {
	return parseMaxCount(queryParams, defaultCount, models.MaxAllowedCount, rejectAboveMax, fieldErrors)
}

// ParseMaxCountClamped silently clamps values above models.MaxAllowedCount
// instead of rejecting them. Values <= 0 are still field errors.
func ParseMaxCountClamped(queryParams url.Values, defaultCount int, fieldErrors map[string][]string) (int, map[string][]string) {
	return parseMaxCount(queryParams, defaultCount, models.MaxAllowedCount, clampAboveMax, fieldErrors)
}

// ParseMaxCountClampedTo is ParseMaxCountClamped for endpoints whose ceiling
// differs from models.MaxAllowedCount.
func ParseMaxCountClampedTo(queryParams url.Values, defaultCount, ceiling int, fieldErrors map[string][]string) (int, map[string][]string) {
	return parseMaxCount(queryParams, defaultCount, ceiling, clampAboveMax, fieldErrors)
}

func parseMaxCount(queryParams url.Values, defaultCount, ceiling int, overflow maxCountOverflow, fieldErrors map[string][]string) (int, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	maxCount := defaultCount
	if maxCountStr := queryParams.Get("maxCount"); maxCountStr != "" {
		parsedMaxCount, err := strconv.ParseInt(maxCountStr, 10, 32)
		if err == nil {
			maxCount = int(parsedMaxCount)
			if maxCount <= 0 {
				fieldErrors["maxCount"] = []string{"must be greater than zero"}
				maxCount = defaultCount
			} else if maxCount > ceiling {
				if overflow == clampAboveMax {
					maxCount = ceiling
				} else {
					fieldErrors["maxCount"] = []string{fmt.Sprintf("must not exceed %d", ceiling)}
					maxCount = defaultCount
				}
			}
		} else {
			fieldErrors["maxCount"] = []string{"Invalid field value for field \"maxCount\"."}
		}
	}
	return maxCount, fieldErrors
}

// ParsePaginationParams parses offset and limit from request parameters.
// maxCount is the primary parameter for limit, falling back to limit.
// If neither is present, limit is -1 (return all).
// Default offset is 0.
func ParsePaginationParams(r *http.Request) (offset int, limit int) {
	queryParams := r.URL.Query()

	offset = 0
	if val := queryParams.Get("offset"); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	limit = -1 // Default to no limit

	// Check maxCount first (OBA convention)
	if val := queryParams.Get("maxCount"); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
			limit = parsed
		}
	} else if val := queryParams.Get("limit"); val != "" {
		// Fallback to limit
		if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	// Cap limit at 1000 if it's set
	if limit > 1000 {
		limit = 1000
	}

	return offset, limit
}

// PaginateSlice slices a slice based on offset and limit.
// Returns the sliced items and a boolean indicating if the limit was exceeded (more items exist).
func PaginateSlice[T any](items []T, offset, limit int) ([]T, bool) {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []T{}, false
	}

	// If limit is -1, return everything from offset
	if limit == -1 {
		return items[offset:], false
	}
	if limit < 0 {
		limit = 0
	}

	end := offset + limit
	limitExceeded := false
	if end < len(items) {
		limitExceeded = true
	} else {
		end = len(items)
	}

	return items[offset:end], limitExceeded
}

// MaxCommentLength defines the maximum allowed characters for a user comment
const MaxCommentLength = 500

// MaxReportFieldLength defines the maximum allowed characters for a problem
// report's ID, code, date and vehicle number fields.
const MaxReportFieldLength = 255

// TruncateComment safely truncates a comment to MaxCommentLength runes.
func TruncateComment(s string) string {
	return truncateRunes(s, MaxCommentLength)
}

// TruncateReportField safely truncates a problem report field to
// MaxReportFieldLength runes.
func TruncateReportField(s string) string {
	return truncateRunes(s, MaxReportFieldLength)
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return s
}

const (
	minUnixMillis = int64(0)
	maxUnixMillis = int64(32503680000000) // year 3000
)

// ParseEpochMillis parses a non-empty string of ASCII digits as Unix milliseconds.
// It returns false for signs, non-digit characters, or values that overflow int64.
func ParseEpochMillis(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	for _, char := range value {
		if !isASCIIDigit(char) {
			return 0, false
		}
	}
	epochMillis, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return epochMillis, true
}

// ParseServiceDate parses date strings in YYYY-MM-DD format or as a Unix millisecond integer.
// It returns a servicedate.Date representing the calendar date in the provided location,
// avoiding local midnight construction on DST transition days.
func ParseServiceDate(date string, loc *time.Location) (servicedate.Date, error) {
	if date == "" {
		return servicedate.Date{}, errors.New("date cannot be empty")
	}

	// Parsing as an integer (Unix milliseconds)
	if v, err := strconv.ParseInt(date, 10, 64); err == nil {
		if strings.HasPrefix(date, "+") || strings.HasPrefix(date, "-") || v < minUnixMillis || v > maxUnixMillis {
			return servicedate.Date{}, errors.New("unix millisecond timestamp out of reasonable bounds")
		}
		return servicedate.Of(time.UnixMilli(v).In(loc)), nil
	}

	// Parsing in YYYY-MM-DD format
	if parsedDate, err := time.Parse("2006-01-02", date); err == nil {
		return servicedate.Of(parsedDate), nil
	}

	return servicedate.Date{}, errors.New("invalid date format, use YYYY-MM-DD or a Unix millisecond integer")
}

// ParseRequiredStringParam retrieves a required string parameter.
// Returns the value and a populated error map if missing.
func ParseRequiredStringParam(params url.Values, key string, fieldErrors map[string][]string) (string, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	val := params.Get(key)
	if val == "" {
		fieldErrors[key] = append(fieldErrors[key], fmt.Sprintf("Missing required field %q.", key))
	}
	return val, fieldErrors
}

// ParseBoolParam retrieves a boolean value from the provided URL query parameters,
// accepting only case-insensitive true/false. An absent value uses fallback;
// a present empty value is false, matching Java. Other values append a field error.
func ParseBoolParam(params url.Values, key string, fallback bool, fieldErrors map[string][]string) (bool, map[string][]string) {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}

	if !params.Has(key) {
		return fallback, fieldErrors
	}

	val := params.Get(key)
	switch {
	case strings.EqualFold(val, "true"):
		return true, fieldErrors
	case val == "" || strings.EqualFold(val, "false"):
		return false, fieldErrors
	default:
		fieldErrors[key] = append(fieldErrors[key], "must be a boolean value (true/false)")
		return fallback, fieldErrors
	}
}

// ClampRadius restricts a radius value to MaxSearchRadiusInMeters
func ClampRadius(radius float64) float64 {
	if radius > models.MaxSearchRadiusInMeters {
		return models.MaxSearchRadiusInMeters
	}
	return radius
}

// MaxRouteTypeTokens bounds how many routeType values one request may supply.
const MaxRouteTypeTokens = 100

// splitRouteTypeTokens splits raw "routeType" query values on commas and reports
// whether the total token count exceeds MaxRouteTypeTokens.
func splitRouteTypeTokens(values []string) ([]string, bool) {
	var tokens []string
	tokenCount := 0
	for _, raw := range values {
		if raw == "" {
			continue
		}
		for _, token := range strings.Split(raw, ",") {
			tokenCount++
			if tokenCount > MaxRouteTypeTokens {
				return nil, true
			}
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				tokens = append(tokens, trimmed)
			}
		}
	}
	return tokens, false
}

func setRouteTypeError(fieldErrors map[string][]string, msg string) map[string][]string {
	if fieldErrors == nil {
		fieldErrors = make(map[string][]string)
	}
	fieldErrors["routeType"] = []string{msg}
	return fieldErrors
}

// ParseRouteTypesParam parses all "routeType" query parameters, accepting both
// repeated parameters (e.g. routeType=0&routeType=3) and comma-separated lists
// (e.g. routeType=0,3). Returns nil if no routeType values are present.
func ParseRouteTypesParam(params url.Values, fieldErrors map[string][]string) ([]int, map[string][]string) {
	tokens, tooMany := splitRouteTypeTokens(params["routeType"])
	if tooMany {
		msg := fmt.Sprintf("too many route types (maximum %d allowed)", MaxRouteTypeTokens)
		return nil, setRouteTypeError(fieldErrors, msg)
	}
	if len(tokens) == 0 {
		return nil, fieldErrors
	}

	routeTypes := make([]int, 0, len(tokens))
	for _, token := range tokens {
		rt, err := strconv.ParseInt(token, 10, 32)
		if err != nil {
			return nil, setRouteTypeError(fieldErrors, `Invalid field value for field "routeType".`)
		}
		routeTypes = append(routeTypes, int(rt))
	}
	return routeTypes, fieldErrors
}
