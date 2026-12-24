package utils

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// gtfsRealtimeLegacyTimeLayout is the yyyy-MM-dd_HH-mm-ss form that the
// Java server's GTFS-RT exports accept for their time parameter.
const gtfsRealtimeLegacyTimeLayout = "2006-01-02_15-04-05"

// Compiled regular expressions for validation
var (
	// Detect potentially dangerous characters - more focused on injection patterns
	dangerousPattern = regexp.MustCompile(`[<>]|--|\/\*|\*\/|;.*--`)

	// Detect HTML/script tags
	htmlTagPattern = regexp.MustCompile(`<[^>]*>`)
)

// ValidateID validates that an ID is a valid UTF-8 string without control characters
// and is within the existing length limit. GTFS IDs are otherwise opaque values.
func ValidateID(id string) error {
	if id == "" {
		return errors.New("id cannot be empty")
	}

	if len(id) > 100 {
		return errors.New("id too long (max 100 bytes)")
	}

	if !utf8.ValidString(id) {
		return errors.New("id contains invalid UTF-8")
	}

	for _, r := range id {
		if unicode.IsControl(r) {
			return errors.New("id contains invalid characters")
		}
	}

	return nil
}

// ValidateQuery validates search query strings
func ValidateQuery(query string) error {
	// Empty queries are allowed
	if query == "" {
		return nil
	}

	if len(query) > 200 {
		return errors.New("query too long (max 200 characters)")
	}

	// Check for dangerous characters that could indicate injection attempts
	if dangerousPattern.MatchString(query) {
		return errors.New("query contains invalid characters")
	}

	return nil
}

// ValidateLatitude validates latitude values
func ValidateLatitude(lat float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90.0 || lat > 90.0 {
		return errors.New("latitude must be between -90 and 90")
	}
	return nil
}

// ValidateLongitude validates longitude values
func ValidateLongitude(lon float64) error {
	if math.IsNaN(lon) || math.IsInf(lon, 0) || lon < -180.0 || lon > 180.0 {
		return errors.New("longitude must be between -180 and 180")
	}
	return nil
}

// ValidateRadius validates radius values for location searches
func ValidateRadius(radius float64) error {
	if math.IsNaN(radius) || math.IsInf(radius, 0) || radius < 0 {
		return errors.New("radius must be non-negative")
	}

	// Upper bound validation removed; values will be clamped downstream
	return nil
}

// ValidateSpan validates latitude/longitude span values
func ValidateSpan(span float64) error {
	if math.IsNaN(span) || math.IsInf(span, 0) || span < 0 {
		return errors.New("span must be non-negative")
	}

	// Upper bound validation removed; values will be clamped downstream
	return nil
}

// ValidateLocationAccuracy validates user location accuracy values in meters.
func ValidateLocationAccuracy(accuracy float64) error {
	if math.IsNaN(accuracy) || math.IsInf(accuracy, 0) || accuracy < 0 {
		return errors.New("userLocationAccuracy must be non-negative")
	}
	return nil
}

// ValidateServiceDate reports whether a service date parameter is parseable, in either
// of the forms ParseServiceDate accepts. Handlers use it to reject a malformed date before
// looking up the agency whose timezone ParseServiceDate then resolves the date against.
func ValidateServiceDate(date string) error {
	_, err := ParseServiceDate(date, time.UTC)
	return err
}

// SanitizeInput removes HTML tags and other potentially dangerous content
func SanitizeInput(input string) string {
	// Remove HTML tags
	sanitized := htmlTagPattern.ReplaceAllString(input, "")

	// Trim whitespace
	sanitized = strings.TrimSpace(sanitized)

	return sanitized
}

// ValidateLocationParams validates a complete set of location parameters
func ValidateLocationParams(lat, lon, radius, latSpan, lonSpan float64) map[string][]string {
	fieldErrors := make(map[string][]string)

	if err := ValidateLatitude(lat); err != nil {
		fieldErrors["lat"] = append(fieldErrors["lat"], err.Error())
	}

	if err := ValidateLongitude(lon); err != nil {
		fieldErrors["lon"] = append(fieldErrors["lon"], err.Error())
	}

	if radius != 0 {
		if err := ValidateRadius(radius); err != nil {
			fieldErrors["radius"] = append(fieldErrors["radius"], err.Error())
		}
	}

	if latSpan != 0 {
		if err := ValidateSpan(latSpan); err != nil {
			fieldErrors["latSpan"] = append(fieldErrors["latSpan"], err.Error())
		}
	}

	if lonSpan != 0 {
		if err := ValidateSpan(lonSpan); err != nil {
			fieldErrors["lonSpan"] = append(fieldErrors["lonSpan"], err.Error())
		}
	}

	return fieldErrors
}

// ValidateAndSanitizeQuery validates and sanitizes a search query
func ValidateAndSanitizeQuery(query string) (string, error) {
	if err := ValidateQuery(query); err != nil {
		return "", err
	}

	return SanitizeInput(query), nil
}

// ValidateGtfsRealtimeTime checks the time parameter of the GTFS-RT
// exports: epoch milliseconds or yyyy-MM-dd_HH-mm-ss. An absent value is
// valid. Maglev accepts it for compatibility and otherwise ignores it.
func ValidateGtfsRealtimeTime(value string) error {
	if value == "" {
		return nil
	}
	if millis, err := strconv.ParseInt(value, 10, 64); err == nil && millis >= 0 {
		return nil
	}
	if _, err := time.Parse(gtfsRealtimeLegacyTimeLayout, value); err == nil {
		return nil
	}
	return errors.New("time must be epoch milliseconds or yyyy-MM-dd_HH-mm-ss")
}
