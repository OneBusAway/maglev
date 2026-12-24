package utils

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid simple ID",
			id:      "agency_123",
			wantErr: false,
		},
		{
			name:    "valid complex ID",
			id:      "raba_1234567890",
			wantErr: false,
		},
		{
			name:    "valid ID with spaces",
			id:      "25_Route 15 Southbound",
			wantErr: false,
		},
		{
			name:    "ID with tab",
			id:      "25_Route\t15",
			wantErr: true,
			errMsg:  "id contains invalid characters",
		},
		{
			name:    "ID with newline",
			id:      "25_Route\n15",
			wantErr: true,
			errMsg:  "id contains invalid characters",
		},
		{
			name:    "empty ID",
			id:      "",
			wantErr: true,
			errMsg:  "id cannot be empty",
		},
		{
			name:    "ID too long",
			id:      strings.Repeat("a", 101),
			wantErr: true,
			errMsg:  "id too long (max 100 bytes)",
		},
		{
			name:    "valid ID with angle brackets",
			id:      "agency_123<script>",
			wantErr: false,
		},
		{
			name:    "valid ID with SQL-looking punctuation",
			id:      "agency_'; DROP TABLE stops; --",
			wantErr: false,
		},
		{
			name:    "valid ID with hyphens",
			id:      "agency-123_stop-456",
			wantErr: false,
		},
		{
			name:    "valid ID with dots",
			id:      "agency.123_stop.456",
			wantErr: false,
		},
		{
			name:    "valid ID with colon",
			id:      "agency_shp_654:456",
			wantErr: false,
		},
		{
			name:    "valid ID with parentheses",
			id:      "ALH_0700 - Copy (10)",
			wantErr: false,
		},
		{
			name:    "valid ID with punctuation",
			id:      "Meridian~2FA&M",
			wantErr: false,
		},
		{
			name:    "valid ID with UTF-8 characters",
			id:      "acme_東京駅",
			wantErr: false,
		},
		{
			name:    "UTF-8 ID exceeding byte limit",
			id:      strings.Repeat("界", 34), // 102 bytes
			wantErr: true,
			errMsg:  "id too long (max 100 bytes)",
		},
		{
			name:    "invalid UTF-8 ID",
			id:      string([]byte{'a', '_', 0xff}),
			wantErr: true,
			errMsg:  "id contains invalid UTF-8",
		},
		{
			name:    "ID with null byte",
			id:      "agency_123\x00",
			wantErr: true,
			errMsg:  "id contains invalid characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateID(tt.id)
			if tt.wantErr {
				assert.Error(t, err, "ValidateID should return error for invalid ID")
				assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
			} else {
				assert.NoError(t, err, "ValidateID should not return error for valid ID")
			}
		})
	}
}

func TestValidateQuery(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid simple query",
			query:   "downtown",
			wantErr: false,
		},
		{
			name:    "valid query with spaces",
			query:   "main street station",
			wantErr: false,
		},
		{
			name:    "empty query is valid",
			query:   "",
			wantErr: false,
		},
		{
			name:    "query too long",
			query:   strings.Repeat("a", 201),
			wantErr: true,
			errMsg:  "query too long (max 200 characters)",
		},
		{
			name:    "query with special characters",
			query:   "St. Mary's Hospital & Clinic",
			wantErr: false,
		},
		{
			name:    "query with script tags",
			query:   "<script>alert('xss')</script>",
			wantErr: true,
			errMsg:  "query contains invalid characters",
		},
		{
			name:    "query with SQL injection",
			query:   "'; DROP TABLE stops; --",
			wantErr: true,
			errMsg:  "query contains invalid characters",
		},
		{
			name:    "valid query with numbers",
			query:   "Route 123",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateQuery(tt.query)
			if tt.wantErr {
				assert.Error(t, err, "ValidateQuery should return error for invalid query")
				assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
			} else {
				assert.NoError(t, err, "ValidateQuery should not return error for valid query")
			}
		})
	}
}

func TestValidateLatitude(t *testing.T) {
	tests := []struct {
		name    string
		lat     float64
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid latitude",
			lat:     38.9072,
			wantErr: false,
		},
		{
			name:    "valid latitude at equator",
			lat:     0.0,
			wantErr: false,
		},
		{
			name:    "valid latitude at north pole",
			lat:     90.0,
			wantErr: false,
		},
		{
			name:    "valid latitude at south pole",
			lat:     -90.0,
			wantErr: false,
		},
		{
			name:    "latitude too high",
			lat:     90.1,
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
		{
			name:    "latitude too low",
			lat:     -90.1,
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
		{
			name:    "latitude way too high",
			lat:     180.0,
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
		{
			name:    "NaN latitude",
			lat:     math.NaN(),
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
		{
			name:    "positive infinity latitude",
			lat:     math.Inf(1),
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
		{
			name:    "negative infinity latitude",
			lat:     math.Inf(-1),
			wantErr: true,
			errMsg:  "latitude must be between -90 and 90",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLatitude(tt.lat)
			if tt.wantErr {
				if assert.Error(t, err, "ValidateLatitude should return error for invalid latitude") {
					assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
				}
			} else {
				assert.NoError(t, err, "ValidateLatitude should not return error for valid latitude")
			}
		})
	}
}

func TestValidateLongitude(t *testing.T) {
	tests := []struct {
		name    string
		lon     float64
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid longitude",
			lon:     -77.0369,
			wantErr: false,
		},
		{
			name:    "valid longitude at prime meridian",
			lon:     0.0,
			wantErr: false,
		},
		{
			name:    "valid longitude at international date line east",
			lon:     180.0,
			wantErr: false,
		},
		{
			name:    "valid longitude at international date line west",
			lon:     -180.0,
			wantErr: false,
		},
		{
			name:    "longitude too high",
			lon:     180.1,
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
		{
			name:    "longitude too low",
			lon:     -180.1,
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
		{
			name:    "longitude way too high",
			lon:     360.0,
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
		{
			name:    "NaN longitude",
			lon:     math.NaN(),
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
		{
			name:    "positive infinity longitude",
			lon:     math.Inf(1),
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
		{
			name:    "negative infinity longitude",
			lon:     math.Inf(-1),
			wantErr: true,
			errMsg:  "longitude must be between -180 and 180",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLongitude(tt.lon)
			if tt.wantErr {
				if assert.Error(t, err, "ValidateLongitude should return error for invalid longitude") {
					assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
				}
			} else {
				assert.NoError(t, err, "ValidateLongitude should not return error for valid longitude")
			}
		})
	}
}

func TestValidateRadius(t *testing.T) {
	tests := []struct {
		name    string
		radius  float64
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid small radius",
			radius:  100.0,
			wantErr: false,
		},
		{
			name:    "valid large radius",
			radius:  5000.0,
			wantErr: false,
		},
		{
			name:    "valid max radius",
			radius:  10000.0,
			wantErr: false,
		},
		{
			name:    "zero radius is valid",
			radius:  0.0,
			wantErr: false,
		},
		{
			name:    "negative radius",
			radius:  -100.0,
			wantErr: true,
			errMsg:  "radius must be non-negative",
		},
		{
			name:    "large radius allowed (clamped downstream)",
			radius:  25000.0,
			wantErr: false,
		},
		{
			name:    "NaN radius",
			radius:  math.NaN(),
			wantErr: true,
			errMsg:  "radius must be non-negative",
		},
		{
			name:    "positive infinity radius",
			radius:  math.Inf(1),
			wantErr: true,
			errMsg:  "radius must be non-negative",
		},
		{
			name:    "negative infinity radius",
			radius:  math.Inf(-1),
			wantErr: true,
			errMsg:  "radius must be non-negative",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRadius(tt.radius)
			if tt.wantErr {
				if assert.Error(t, err, "ValidateRadius should return error for invalid radius") {
					assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
				}
			} else {
				assert.NoError(t, err, "ValidateRadius should not return error for valid radius")
			}
		})
	}
}

func TestValidateSpan(t *testing.T) {
	tests := []struct {
		name    string
		span    float64
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid small span",
			span:    0.01,
			wantErr: false,
		},
		{
			name:    "valid large span",
			span:    1.0,
			wantErr: false,
		},
		{
			name:    "zero span is valid",
			span:    0.0,
			wantErr: false,
		},
		{
			name:    "negative span",
			span:    -0.01,
			wantErr: true,
			errMsg:  "span must be non-negative",
		},
		{
			name:    "large span allowed (clamped downstream)",
			span:    10.0,
			wantErr: false,
		},
		{
			name:    "NaN span",
			span:    math.NaN(),
			wantErr: true,
			errMsg:  "span must be non-negative",
		},
		{
			name:    "positive infinity span",
			span:    math.Inf(1),
			wantErr: true,
			errMsg:  "span must be non-negative",
		},
		{
			name:    "negative infinity span",
			span:    math.Inf(-1),
			wantErr: true,
			errMsg:  "span must be non-negative",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSpan(tt.span)
			if tt.wantErr {
				if assert.Error(t, err, "ValidateSpan should return error for invalid span") {
					assert.Contains(t, err.Error(), tt.errMsg, "Error message should contain expected text")
				}
			} else {
				assert.NoError(t, err, "ValidateSpan should not return error for valid span")
			}
		})
	}
}

func TestSanitizeInput(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "normal input unchanged",
			input:    "normal input",
			expected: "normal input",
		},
		{
			name:     "script tags removed",
			input:    "<script>alert('xss')</script>normal",
			expected: "alert('xss')normal",
		},
		{
			name:     "html tags removed",
			input:    "<div>content</div>",
			expected: "content",
		},
		{
			name:     "multiple tags removed",
			input:    "<p><strong>bold</strong> text</p>",
			expected: "bold text",
		},
		{
			name:     "empty input",
			input:    "",
			expected: "",
		},
		{
			name:     "only tags",
			input:    "<script></script><div></div>",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SanitizeInput(tt.input)
			assert.Equal(t, tt.expected, result, "SanitizeInput should return expected result")
		})
	}
}

func TestValidateGtfsRealtimeTime(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"absent", "", false},
		{"epoch milliseconds", "1792287624289", false},
		{"legacy format", "2026-10-18_10-00-00", false},
		{"not a time", "abc", true},
		{"date only", "2026-10-18", true},
		{"negative", "-5", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateGtfsRealtimeTime(tt.value)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateLocationAccuracy(t *testing.T) {
	tests := []struct {
		name     string
		accuracy float64
		wantErr  bool
	}{
		{"zero accuracy", 0, false},
		{"positive accuracy", 12.5, false},
		{"negative integer", -10, true},
		{"negative fraction", -0.1, true},
		{"NaN", math.NaN(), true},
		{"positive infinity", math.Inf(1), true},
		{"negative infinity", math.Inf(-1), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLocationAccuracy(tt.accuracy)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
