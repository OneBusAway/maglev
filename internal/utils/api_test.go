package utils

import (
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/servicedate"
)

// TestCalculateSecondsSinceServiceDate verifies that the function returns wall-clock
// seconds (matching GTFS stop_time semantics) rather than real elapsed seconds, so
// that DST transitions do not corrupt closest-stop and schedule-offset calculations.
func TestCalculateSecondsSinceServiceDate(t *testing.T) {
	// America/Los_Angeles observes DST:
	//   Spring forward: 2nd Sunday of March (2025-03-09) — 2:00 AM PST → 3:00 AM PDT
	//   Fall back:      1st Sunday of November (2024-11-03) — 2:00 AM PDT → 1:00 AM PST
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	t.Run("normal day, same-day time", func(t *testing.T) {
		// 2024-06-15 00:00:00 PDT (UTC-7)
		serviceDate := time.Date(2024, 6, 15, 0, 0, 0, 0, la)
		// 2024-06-15 08:30:00 PDT → 8*3600 + 30*60 = 30 600 wall-clock seconds
		currentTime := time.Date(2024, 6, 15, 8, 30, 0, 0, la)
		assert.Equal(t, int64(30600), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("DST fallback — first 1:30 AM (PDT, before clocks fall back)", func(t *testing.T) {
		// Nov 3 2024: clocks go 2:00 AM PDT → 1:00 AM PST.
		// Go's time.Date picks the earlier (summer/PDT) occurrence for ambiguous times.
		serviceDate := time.Date(2024, 11, 3, 0, 0, 0, 0, la)  // midnight PDT
		currentTime := time.Date(2024, 11, 3, 1, 30, 0, 0, la) // first 1:30 AM PDT
		assert.Equal(t, int64(5400), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("DST fallback — second 1:30 AM (PST, after clocks fall back)", func(t *testing.T) {
		// Construct the second 1:30 AM (PST) via an unambiguous anchor.
		// 2:00 AM on Nov 3 only occurs once (as PST, after the fallback), so
		// subtracting 30 minutes gives the second 1:30 AM without ambiguity.
		// Real elapsed from midnight = 9000 s, but wall-clock is still 1:30 AM = 5400 s.
		// GTFS only has one stop entry at 5400 s, so we must return 5400.
		serviceDate := time.Date(2024, 11, 3, 0, 0, 0, 0, la)
		twoAMAfterFallback := time.Date(2024, 11, 3, 2, 0, 0, 0, la) // unambiguous: 2:00 AM PST
		currentTime := twoAMAfterFallback.Add(-30 * time.Minute)     // second 1:30 AM PST
		assert.Equal(t, int64(5400), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("DST spring forward — time after the gap (3:30 AM PDT)", func(t *testing.T) {
		// Mar 9 2025: clocks go 2:00 AM PST → 3:00 AM PDT.
		// 3:30 AM PDT = 3*3600 + 30*60 = 12 600 wall-clock seconds.
		serviceDate := time.Date(2025, 3, 9, 0, 0, 0, 0, la) // midnight PST
		currentTime := time.Date(2025, 3, 9, 3, 30, 0, 0, la)
		assert.Equal(t, int64(12600), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("overnight trip — 1:00 AM next day (25:00:00 in GTFS notation)", func(t *testing.T) {
		// Service date is Jun 15; vehicle still running at 1:00 AM on Jun 16.
		// GTFS would encode this as 25:00:00 = 90 000 s.
		serviceDate := time.Date(2024, 6, 15, 0, 0, 0, 0, la)
		currentTime := time.Date(2024, 6, 16, 1, 0, 0, 0, la)
		assert.Equal(t, int64(90000), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("UTC timezone — no DST, result matches real elapsed seconds", func(t *testing.T) {
		serviceDate := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
		currentTime := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)
		assert.Equal(t, int64(43200), CalculateSecondsSinceServiceDate(currentTime, serviceDate))
	})

	t.Run("DST spring forward with servicedate.Start and Midnight (America/Los_Angeles)", func(t *testing.T) {
		spring := servicedate.New(2025, time.March, 9)
		currentTime := time.Date(2025, time.March, 9, 8, 0, 0, 0, la)

		assert.Equal(t, int64(28800), CalculateSecondsSinceServiceDate(currentTime, spring.Start(la)))
		assert.Equal(t, int64(28800), CalculateSecondsSinceServiceDate(currentTime, spring.Midnight(la)))
	})

	t.Run("DST fall back with servicedate.Start and Midnight (America/Los_Angeles)", func(t *testing.T) {
		fallBack := servicedate.New(2024, time.November, 3)
		currentTime := time.Date(2024, time.November, 3, 8, 0, 0, 0, la)

		assert.Equal(t, int64(28800), CalculateSecondsSinceServiceDate(currentTime, fallBack.Start(la)))
		assert.Equal(t, int64(28800), CalculateSecondsSinceServiceDate(currentTime, fallBack.Midnight(la)))

		first130 := time.Date(2024, time.November, 3, 1, 30, 0, 0, la)
		second130 := time.Date(2024, time.November, 3, 2, 0, 0, 0, la).Add(-30 * time.Minute)
		assert.Equal(t, int64(5400), CalculateSecondsSinceServiceDate(first130, fallBack.Start(la)))
		assert.Equal(t, int64(5400), CalculateSecondsSinceServiceDate(second130, fallBack.Start(la)))
	})

	t.Run("DST midnight spring forward (America/Santiago)", func(t *testing.T) {
		santiago, err := time.LoadLocation("America/Santiago")
		require.NoError(t, err)

		spring := servicedate.New(2026, time.September, 6)
		currentTime := time.Date(2026, time.September, 6, 10, 0, 0, 0, santiago)

		assert.Equal(t, int64(36000), CalculateSecondsSinceServiceDate(currentTime, spring.Midnight(santiago)))
		assert.Equal(t, int64(36000), CalculateSecondsSinceServiceDate(currentTime, spring.Start(santiago)))

		// At 23:00 on the previous evening (which equals spring.Start), a trip running on
		// the previous service date must still measure 23:00 (82800s), not 47:00.
		prevDay := servicedate.New(2026, time.September, 5)
		elevenPM := time.Date(2026, time.September, 5, 23, 0, 0, 0, santiago)
		assert.Equal(t, int64(82800), CalculateSecondsSinceServiceDate(elevenPM, prevDay.Start(santiago)))
	})
}

func TestExtractCodeID(t *testing.T) {
	tests := []struct {
		name        string
		combinedID  string
		expected    string
		expectError bool
	}{
		{
			name:        "Valid combined ID with underscores",
			combinedID:  "agency_123_code_456",
			expected:    "123_code_456",
			expectError: false,
		},
		{
			name:        "Simple valid ID",
			combinedID:  "agency_code",
			expected:    "code",
			expectError: false,
		},
		{
			name:        "Missing underscore",
			combinedID:  "agencycode",
			expected:    "",
			expectError: true,
		},
		{
			name:        "Empty string",
			combinedID:  "",
			expected:    "",
			expectError: true,
		},
		{
			name:        "Only agency ID",
			combinedID:  "agency_",
			expected:    "",
			expectError: false,
		},
		{
			name:        "Code ID with underscores",
			combinedID:  "agency_code_with_underscores",
			expected:    "code_with_underscores",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ExtractCodeID(tt.combinedID)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestExtractAgencyID(t *testing.T) {
	tests := []struct {
		name        string
		combinedID  string
		expected    string
		expectError bool
	}{
		{
			name:        "Valid combined ID with underscores",
			combinedID:  "agency_123_code_456",
			expected:    "agency",
			expectError: false,
		},
		{
			name:        "Simple valid ID",
			combinedID:  "agency_code",
			expected:    "agency",
			expectError: false,
		},
		{
			name:        "Missing underscore",
			combinedID:  "agencycode",
			expected:    "",
			expectError: true,
		},
		{
			name:        "Empty string",
			combinedID:  "",
			expected:    "",
			expectError: true,
		},
		{
			name:        "Empty agency ID",
			combinedID:  "_code",
			expected:    "",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ExtractAgencyID(tt.combinedID)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestExtractAgencyIDAndCodeID(t *testing.T) {
	tests := []struct {
		name           string
		combinedID     string
		expectedAgency string
		expectedCode   string
		expectError    bool
	}{
		{
			name:           "Valid combined ID with underscores",
			combinedID:     "agency_123_code_456",
			expectedAgency: "agency",
			expectedCode:   "123_code_456",
			expectError:    false,
		},
		{
			name:           "Simple valid ID",
			combinedID:     "agency_code",
			expectedAgency: "agency",
			expectedCode:   "code",
			expectError:    false,
		},
		{
			name:           "Missing underscore",
			combinedID:     "agencycode",
			expectedAgency: "",
			expectedCode:   "",
			expectError:    true,
		},
		{
			name:           "Empty string",
			combinedID:     "",
			expectedAgency: "",
			expectedCode:   "",
			expectError:    true,
		},
		{
			name:           "Empty parts",
			combinedID:     "_",
			expectedAgency: "",
			expectedCode:   "",
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agencyID, codeID, err := ExtractAgencyIDAndCodeID(tt.combinedID)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedAgency, agencyID)
				assert.Equal(t, tt.expectedCode, codeID)
			}
		})
	}
}

func TestFormCombinedID(t *testing.T) {
	tests := []struct {
		name     string
		agencyID string
		codeID   string
		expected string
	}{
		{
			name:     "Valid IDs",
			agencyID: "agency",
			codeID:   "code",
			expected: "agency_code",
		},
		{
			name:     "IDs with underscores",
			agencyID: "agency_123",
			codeID:   "code_456",
			expected: "agency_123_code_456",
		},
		{
			name:     "Empty agency ID",
			agencyID: "",
			codeID:   "code",
			expected: "",
		},
		{
			name:     "Empty code ID",
			agencyID: "agency",
			codeID:   "",
			expected: "",
		},
		{
			name:     "Both empty",
			agencyID: "",
			codeID:   "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FormCombinedID(tt.agencyID, tt.codeID)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormBlockID(t *testing.T) {
	tests := []struct {
		name     string
		agencyID string
		blockID  string
		tripID   string
		expected string
	}{
		{"Trip with a block", "agency", "block_1", "trip_1", "agency_block_1"},
		{"Blockless trip uses its trip ID", "agency", "", "trip_1", "agency_trip_1"},
		{"Empty agency ID", "", "block_1", "trip_1", ""},
		{"Blockless trip with empty trip ID", "agency", "", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, FormBlockID(tt.agencyID, tt.blockID, tt.tripID))
		})
	}
}

func TestMapWheelchairBoarding(t *testing.T) {
	tests := []struct {
		name     string
		input    gtfs.WheelchairBoarding
		expected string
	}{
		{
			name:     "Possible",
			input:    gtfs.WheelchairBoarding_Possible,
			expected: models.Accessible,
		},
		{
			name:     "Not possible",
			input:    gtfs.WheelchairBoarding_NotPossible,
			expected: models.NotAccessible,
		},
		{
			name:     "Not specified (default)",
			input:    gtfs.WheelchairBoarding_NotSpecified,
			expected: models.UnknownValue,
		},
		{
			name:     "Invalid value (defaults to unknown)",
			input:    gtfs.WheelchairBoarding(99),
			expected: models.UnknownValue,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := MapWheelchairBoarding(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestMapTripWheelchairAccessible(t *testing.T) {
	tests := []struct {
		name     string
		input    sql.NullInt64
		expected string
	}{
		{name: "Null", input: sql.NullInt64{}, expected: ""},
		{name: "Zero", input: sql.NullInt64{Int64: 0, Valid: true}, expected: ""},
		{name: "Accessible", input: sql.NullInt64{Int64: 1, Valid: true}, expected: models.Accessible},
		{name: "Not accessible", input: sql.NullInt64{Int64: 2, Valid: true}, expected: models.NotAccessible},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, MapTripWheelchairAccessible(tt.input))
		})
	}
}

func TestParseFloatParam(t *testing.T) {
	tests := []struct {
		name          string
		params        url.Values
		key           string
		initialErrors map[string][]string
		expectedValue float64
		expectError   bool
	}{
		{
			name: "Valid float",
			params: url.Values{
				"lat": []string{"40.5"},
			},
			key:           "lat",
			initialErrors: nil,
			expectedValue: 40.5,
			expectError:   false,
		},
		{
			name: "Valid negative float",
			params: url.Values{
				"lon": []string{"-122.3"},
			},
			key:           "lon",
			initialErrors: nil,
			expectedValue: -122.3,
			expectError:   false,
		},
		{
			name: "Invalid float",
			params: url.Values{
				"lat": []string{"not_a_number"},
			},
			key:           "lat",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   true,
		},
		{
			name:          "Missing parameter",
			params:        url.Values{},
			key:           "lat",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   false,
		},
		{
			name: "Empty string value",
			params: url.Values{
				"lat": []string{""},
			},
			key:           "lat",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   false,
		},
		{
			name: "With existing errors",
			params: url.Values{
				"lat": []string{"invalid"},
			},
			key: "lat",
			initialErrors: map[string][]string{
				"other": {"some error"},
			},
			expectedValue: 0,
			expectError:   true,
		},
		{
			name: "Zero value",
			params: url.Values{
				"value": []string{"0"},
			},
			key:           "value",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   false,
		},
		{
			name: "Scientific notation",
			params: url.Values{
				"value": []string{"1.5e2"},
			},
			key:           "value",
			initialErrors: nil,
			expectedValue: 150.0,
			expectError:   false,
		},
		{
			name: "NaN",
			params: url.Values{
				"lat": []string{"NaN"},
			},
			key:           "lat",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   true,
		},
		{
			name: "Infinity",
			params: url.Values{
				"radius": []string{"Inf"},
			},
			key:           "radius",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   true,
		},
		{
			name: "Overflow to infinity",
			params: url.Values{
				"radius": []string{"1e400"},
			},
			key:           "radius",
			initialErrors: nil,
			expectedValue: 0,
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, errors := ParseFloatParam(tt.params, tt.key, tt.initialErrors)
			assert.Equal(t, tt.expectedValue, value)

			if tt.expectError {
				assert.Contains(t, errors, tt.key)
				assert.NotEmpty(t, errors[tt.key])
			} else {
				if _, exists := errors[tt.key]; exists {
					assert.Empty(t, errors[tt.key])
				}
			}

			// Verify initial errors are preserved
			if tt.initialErrors != nil {
				for key, vals := range tt.initialErrors {
					if key != tt.key {
						assert.Equal(t, vals, errors[key])
					}
				}
			}
		})
	}
}

func TestParseInt32Param(t *testing.T) {
	val42 := int32(42)
	val0 := int32(0)
	valNeg10 := int32(-10)
	valMax := int32(math.MaxInt32)
	valMin := int32(math.MinInt32)

	tests := []struct {
		name            string
		params          url.Values
		key             string
		initialErrors   map[string][]string
		expectedValue   *int32
		expectError     bool
		expectedMessage string
	}{
		{
			name: "Valid positive int32",
			params: url.Values{
				"age": []string{"42"},
			},
			key:           "age",
			expectedValue: &val42,
			expectError:   false,
		},
		{
			name: "Valid zero",
			params: url.Values{
				"age": []string{"0"},
			},
			key:           "age",
			expectedValue: &val0,
			expectError:   false,
		},
		{
			name: "Valid negative int32",
			params: url.Values{
				"age": []string{"-10"},
			},
			key:           "age",
			expectedValue: &valNeg10,
			expectError:   false,
		},
		{
			name: "Valid max int32 boundary",
			params: url.Values{
				"age": []string{"2147483647"},
			},
			key:           "age",
			expectedValue: &valMax,
			expectError:   false,
		},
		{
			name: "Valid min int32 boundary",
			params: url.Values{
				"age": []string{"-2147483648"},
			},
			key:           "age",
			expectedValue: &valMin,
			expectError:   false,
		},
		{
			name: "Overflow max int32 by 1",
			params: url.Values{
				"age": []string{"2147483648"},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name: "Underflow min int32 by 1",
			params: url.Values{
				"age": []string{"-2147483649"},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name: "Huge overflow",
			params: url.Values{
				"age": []string{"999999999999999999"},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name: "Non-numeric string",
			params: url.Values{
				"age": []string{"not_a_number"},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name: "Float string rejected",
			params: url.Values{
				"age": []string{"12.34"},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name: "Padded string rejected",
			params: url.Values{
				"age": []string{" 60 "},
			},
			key:             "age",
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
		{
			name:          "Missing parameter returns nil without error",
			params:        url.Values{},
			key:           "age",
			expectedValue: nil,
			expectError:   false,
		},
		{
			name: "Empty string returns nil without error",
			params: url.Values{
				"age": []string{""},
			},
			key:           "age",
			expectedValue: nil,
			expectError:   false,
		},
		{
			name: "Preserves pre-existing errors",
			params: url.Values{
				"age": []string{"abc"},
			},
			key: "age",
			initialErrors: map[string][]string{
				"other": {"some error"},
			},
			expectedValue:   nil,
			expectError:     true,
			expectedMessage: `Invalid field value for field "age".`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, errors := ParseInt32Param(tt.params, tt.key, tt.initialErrors)
			if tt.expectedValue == nil {
				assert.Nil(t, value)
			} else {
				require.NotNil(t, value)
				assert.Equal(t, *tt.expectedValue, *value)
			}

			if tt.expectError {
				require.Contains(t, errors, tt.key)
				assert.Contains(t, errors[tt.key], tt.expectedMessage)
			} else {
				if _, exists := errors[tt.key]; exists {
					assert.Empty(t, errors[tt.key])
				}
			}

			if tt.initialErrors != nil {
				for key, vals := range tt.initialErrors {
					if key != tt.key {
						assert.Equal(t, vals, errors[key])
					}
				}
			}
		})
	}
}

func TestParseIntParam_BitSizes(t *testing.T) {
	// Verify parseIntParam behaves identically across bit sizes (e.g., 32 vs 64).
	params := url.Values{
		"int32_overflow": []string{"2147483648"},
		"int32_valid":    []string{"2147483647"},
		"spaced":         []string{" 123 "},
	}

	// 32-bit: 2147483648 overflows
	val32, errs32 := parseIntParam(params, "int32_overflow", 32, nil)
	assert.Nil(t, val32)
	assert.Contains(t, errs32["int32_overflow"], `Invalid field value for field "int32_overflow".`)

	// 64-bit: 2147483648 is valid
	val64, errs64 := parseIntParam(params, "int32_overflow", 64, nil)
	require.NotNil(t, val64)
	assert.Equal(t, int64(2147483648), *val64)
	assert.Empty(t, errs64)

	// Whitespace: rejected uniformly
	valSpaced, errsSpaced := parseIntParam(params, "spaced", 32, nil)
	assert.Nil(t, valSpaced)
	assert.Contains(t, errsSpaced["spaced"], `Invalid field value for field "spaced".`)
}

func TestParseTimeParameter(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	// Use a fixed time for deterministic testing
	now := time.Date(2025, 6, 12, 12, 0, 0, 0, loc)
	testClock := clock.NewMockClock(now)
	todayFormatted := now.Format("20060102")

	// Calculate yesterday
	yesterday := now.AddDate(0, 0, -1)
	yesterdayFormatted := yesterday.Format("20060102")
	yesterdayDateString := yesterday.Format("2006-01-02")
	yesterdayEpochMs := yesterday.Unix() * 1000

	tests := []struct {
		name               string
		timeParam          string
		expectedDate       string
		expectError        bool
		expectedErrorKey   string
		validateParsedTime func(t *testing.T, parsedTime time.Time)
	}{
		{
			name:         "Empty parameter uses current time",
			timeParam:    "",
			expectedDate: todayFormatted,
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				assert.Equal(t, now.Year(), parsedTime.Year())
				assert.Equal(t, now.Month(), parsedTime.Month())
				assert.Equal(t, now.Day(), parsedTime.Day())
			},
		},
		{
			name:         "Valid epoch timestamp (yesterday)",
			timeParam:    fmt.Sprintf("%d", yesterdayEpochMs),
			expectedDate: yesterdayFormatted,
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				assert.Equal(t, yesterday.Year(), parsedTime.Year())
				assert.Equal(t, yesterday.Month(), parsedTime.Month())
				assert.Equal(t, yesterday.Day(), parsedTime.Day())
			},
		},
		{
			name:             "Reject YYYY-MM-DD format without time (yesterday)",
			timeParam:        yesterdayDateString,
			expectedDate:     "",
			expectError:      true,
			expectedErrorKey: "time",
		},
		{
			name:             "Invalid format",
			timeParam:        "invalid-date",
			expectedDate:     "",
			expectError:      true,
			expectedErrorKey: "time",
		},
		{
			name:         "Future date",
			timeParam:    now.AddDate(0, 0, 1).Format("2006-01-02_15-04-05"),
			expectedDate: now.AddDate(0, 0, 1).Format("20060102"),
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				tomorrow := now.AddDate(0, 0, 1)
				assert.Equal(t, tomorrow.Year(), parsedTime.Year())
				assert.Equal(t, tomorrow.Month(), parsedTime.Month())
				assert.Equal(t, tomorrow.Day(), parsedTime.Day())
				assert.Equal(t, tomorrow.Hour(), parsedTime.Hour())
				assert.Equal(t, tomorrow.Minute(), parsedTime.Minute())
				assert.Equal(t, tomorrow.Second(), parsedTime.Second())
			},
		},
		{
			name:         "Future epoch",
			timeParam:    fmt.Sprintf("%d", now.AddDate(0, 0, 1).Unix()*1000),
			expectedDate: now.AddDate(0, 0, 1).Format("20060102"),
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				tomorrow := now.AddDate(0, 0, 1)
				assert.Equal(t, tomorrow.Year(), parsedTime.Year())
				assert.Equal(t, tomorrow.Month(), parsedTime.Month())
				assert.Equal(t, tomorrow.Day(), parsedTime.Day())
			},
		},
		{
			name:         "Valid yyyy-MM-dd_HH-mm-ss format",
			timeParam:    "2024-03-15_12-00-00",
			expectedDate: "20240315",
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				assert.Equal(t, 2024, parsedTime.Year())
				assert.Equal(t, time.March, parsedTime.Month())
				assert.Equal(t, 15, parsedTime.Day())
				assert.Equal(t, 12, parsedTime.Hour())
				assert.Equal(t, 0, parsedTime.Minute())
				assert.Equal(t, 0, parsedTime.Second())
			},
		},
		{
			name:         "Valid yyyy-MM-dd_HH-mm-ss format with non-zero time",
			timeParam:    "2024-06-20_14-30-45",
			expectedDate: "20240620",
			expectError:  false,
			validateParsedTime: func(t *testing.T, parsedTime time.Time) {
				assert.Equal(t, 2024, parsedTime.Year())
				assert.Equal(t, time.June, parsedTime.Month())
				assert.Equal(t, 20, parsedTime.Day())
				assert.Equal(t, 14, parsedTime.Hour())
				assert.Equal(t, 30, parsedTime.Minute())
				assert.Equal(t, 45, parsedTime.Second())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dateStr, parsedTime, fieldErrors, valid := ParseTimeParameter(tt.timeParam, loc, testClock)

			if tt.expectError {
				assert.False(t, valid)
				assert.NotNil(t, fieldErrors)
				assert.Contains(t, fieldErrors, tt.expectedErrorKey)
			} else {
				assert.True(t, valid)
				assert.Nil(t, fieldErrors)
				assert.Equal(t, tt.expectedDate, dateStr)
				if tt.validateParsedTime != nil {
					tt.validateParsedTime(t, parsedTime)
				}
			}
		})
	}
}

func TestParseTimeParameterOrNow_ZeroEpochMeansNow(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	now := time.Date(2025, 6, 12, 12, 0, 0, 0, loc)
	testClock := clock.NewMockClock(now)

	for _, raw := range []string{"0", "00"} {
		t.Run(raw, func(t *testing.T) {
			dateStr, parsedTime, fieldErrors, valid := ParseTimeParameterOrNow(raw, loc, testClock)

			assert.True(t, valid)
			assert.Nil(t, fieldErrors)
			assert.Equal(t, now.Format("20060102"), dateStr)
			assert.True(t, now.Equal(parsedTime), "expected %v, got %v", now, parsedTime)
		})
	}
}

func TestParseTimeParameterOrNow_OtherValuesUnchanged(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	testClock := clock.NewMockClock(time.Date(2025, 6, 12, 12, 0, 0, 0, loc))

	t.Run("Epoch 1 is still 1970", func(t *testing.T) {
		_, parsedTime, _, valid := ParseTimeParameterOrNow("1", loc, testClock)

		assert.True(t, valid)
		assert.Equal(t, int64(1), parsedTime.UnixMilli())
	})

	t.Run("Garbage is still rejected", func(t *testing.T) {
		_, _, fieldErrors, valid := ParseTimeParameterOrNow("garbage", loc, testClock)

		assert.False(t, valid)
		assert.Contains(t, fieldErrors, "time")
	})
}

func TestParseTimeParameter_EdgeCases(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	now := time.Now().In(loc)

	t.Run("Today at midnight (edge case)", func(t *testing.T) {
		todayMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		todayDateStr := todayMidnight.Format("2006-01-02_15-04-05")

		dateStr, parsedTime, fieldErrors, valid := ParseTimeParameter(todayDateStr, loc, clock.RealClock{})

		assert.True(t, valid)
		assert.Nil(t, fieldErrors)
		assert.Equal(t, todayMidnight.Format("20060102"), dateStr)
		assert.Equal(t, todayMidnight.Year(), parsedTime.Year())
		assert.Equal(t, todayMidnight.Month(), parsedTime.Month())
		assert.Equal(t, todayMidnight.Day(), parsedTime.Day())
	})

	t.Run("Reject YYYY-MM-DD format", func(t *testing.T) {
		todayDateOnly := now.Format("2006-01-02")
		_, _, fieldErrors, valid := ParseTimeParameter(todayDateOnly, loc, clock.RealClock{})

		assert.False(t, valid)
		assert.NotNil(t, fieldErrors)
		assert.Contains(t, fieldErrors, "time")
	})

	t.Run("Malformed YYYY-MM-DD", func(t *testing.T) {
		_, _, fieldErrors, valid := ParseTimeParameter("2024-13-45", loc, clock.RealClock{})

		assert.False(t, valid)
		assert.NotNil(t, fieldErrors)
		assert.Contains(t, fieldErrors, "time")
	})

	t.Run("Non-numeric epoch", func(t *testing.T) {
		_, _, fieldErrors, valid := ParseTimeParameter("not-a-number", loc, clock.RealClock{})

		assert.False(t, valid)
		assert.NotNil(t, fieldErrors)
		assert.Contains(t, fieldErrors, "time")
	})

	t.Run("Negative epoch timestamp rejects", func(t *testing.T) {
		for _, raw := range []string{"-1", "-5", "-1000", "-9223372036854775808"} {
			_, _, fieldErrors, valid := ParseTimeParameter(raw, loc, clock.RealClock{})
			assert.False(t, valid, "negative epoch %s must be invalid", raw)
			assert.NotNil(t, fieldErrors)
			assert.Contains(t, fieldErrors, "time")
		}
	})

	t.Run("Leading plus epoch timestamp rejects", func(t *testing.T) {
		_, _, fieldErrors, valid := ParseTimeParameter("+1000", loc, clock.RealClock{})
		assert.False(t, valid)
		assert.NotNil(t, fieldErrors)
		assert.Contains(t, fieldErrors, "time")
	})

	t.Run("Preserves sub-second millisecond precision", func(t *testing.T) {
		dateStr, parsedTime, fieldErrors, valid := ParseTimeParameter("1710979086123", loc, clock.RealClock{})
		require.True(t, valid)
		require.Nil(t, fieldErrors)
		assert.Equal(t, "20240320", dateStr)
		assert.Equal(t, int64(1710979086123), parsedTime.UnixMilli())
		assert.Equal(t, 123_000_000, parsedTime.Nanosecond())
	})

	t.Run("Far future epoch timestamp is accepted matching Java", func(t *testing.T) {
		_, parsedTime, fieldErrors, valid := ParseTimeParameter("32503680000001", loc, clock.RealClock{})
		require.True(t, valid)
		require.Nil(t, fieldErrors)
		assert.Equal(t, int64(32503680000001), parsedTime.UnixMilli())
	})
}

func TestParseTimeParameter_DateStringUsesProvidedLocation(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)

	dateStr, parsedTime, fieldErrors, valid := ParseTimeParameter("2026-03-12_00-00-00", loc, clock.RealClock{})

	require.True(t, valid)
	require.Nil(t, fieldErrors)
	assert.Equal(t, "20260312", dateStr)

	expected := time.Date(2026, 3, 12, 0, 0, 0, 0, loc)
	assert.True(t, parsedTime.Equal(expected), "parsed time should represent midnight in the provided location")
	assert.Equal(t, loc.String(), parsedTime.Location().String())
}

func TestParseArrivalTimeParam(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		expectValue string
		expectError bool
	}{
		{"empty string", "", "", false},
		{"valid epoch millis", "1749837600000", "1749837600000", false},
		{"epoch zero", "0", "0", false},
		{"valid datetime format", "2025-06-13_08-00-00", "2025-06-13_08-00-00", false},
		{"date only rejects matching Java", "2026-10-30", "", true},
		{"invalid format", "invalid", "", true},
		{"negative number", "-1000", "", true},
		{"signed number", "+1749837600000", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			val, errs := ParseArrivalTimeParam(tt.input, nil)
			if tt.expectError {
				assert.Contains(t, errs, "time")
				assert.Equal(t, `Invalid field value for field "time".`, errs["time"][0])
				assert.Empty(t, val)
			} else {
				assert.Empty(t, errs)
				assert.Equal(t, tt.expectValue, val)
			}
		})
	}
}

func TestResolveArrivalTime(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2025, 6, 13, 10, 0, 0, 0, time.UTC)

	t.Run("empty string falls back to now in location", func(t *testing.T) {
		res := ResolveArrivalTime("", loc, now)
		assert.Equal(t, now.In(loc), res)
	})

	t.Run("epoch 0 resolves to epoch 0 in location", func(t *testing.T) {
		res := ResolveArrivalTime("0", loc, now)
		assert.Equal(t, time.UnixMilli(0).In(loc), res)
	})

	t.Run("epoch millis converts to location", func(t *testing.T) {
		epoch := int64(1749837600000)
		res := ResolveArrivalTime("1749837600000", loc, now)
		assert.Equal(t, time.UnixMilli(epoch).In(loc), res)
	})

	t.Run("datetime format resolves in location", func(t *testing.T) {
		res := ResolveArrivalTime("2025-06-13_08-00-00", loc, now)
		expected := time.Date(2025, 6, 13, 8, 0, 0, 0, loc)
		assert.Equal(t, expected, res)
	})
}

func TestParseMaxCountClamped(t *testing.T) {
	tests := []struct {
		name                 string
		maxCount             string
		expectedMaxCount     int
		expectError          bool
		expectedErrorMessage string
	}{
		{"omitted uses default", "", 100, false, ""},
		{"within cap unchanged", "10", 10, false, ""},
		{"at cap unchanged", "250", 250, false, ""},
		{"above cap clamps", "251", 250, false, ""},
		{"far above cap clamps", "10000", 250, false, ""},
		{"at max int32 clamps", "2147483647", 250, false, ""},
		{"overflow above int32 is error", "2147483648", 100, true, `Invalid field value for field "maxCount".`},
		{"64-bit int overflow is error", "99999999999", 100, true, `Invalid field value for field "maxCount".`},
		{"underflow below min int32 is error", "-2147483649", 100, true, `Invalid field value for field "maxCount".`},
		{"zero is an error", "0", 100, true, "must be greater than zero"},
		{"negative is an error", "-1", 100, true, "must be greater than zero"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := url.Values{}
			if tt.maxCount != "" {
				params.Set("maxCount", tt.maxCount)
			}

			maxCount, fieldErrors := ParseMaxCountClamped(params, 100, nil)

			assert.Equal(t, tt.expectedMaxCount, maxCount)
			if tt.expectError {
				assert.Contains(t, fieldErrors, "maxCount")
				if tt.expectedErrorMessage != "" {
					assert.Contains(t, fieldErrors["maxCount"], tt.expectedErrorMessage)
				}
			} else {
				assert.NotContains(t, fieldErrors, "maxCount")
			}
		})
	}
}

func TestParseMaxCount(t *testing.T) {
	tests := []struct {
		name                 string
		expectError          bool
		expectedErrorKey     string
		expectedErrorMessage string
		countQueryParams     url.Values
		defaultCount         int
		expectedMaxCount     int
	}{
		{
			name:             "Default Value, No MaxCount Provided",
			defaultCount:     100,
			expectedMaxCount: 100,
			expectError:      false,
			countQueryParams: url.Values{},
			expectedErrorKey: "maxCount",
		},
		{
			name: "Boundary Values, MaxCount is 1",
			countQueryParams: url.Values{
				"maxCount": []string{"1"},
			},
			defaultCount:     100,
			expectedMaxCount: 1,
			expectError:      false,
			expectedErrorKey: "maxCount",
		},
		{
			name: "Boundary Values, MaxCount is 250",
			countQueryParams: url.Values{
				"maxCount": []string{"250"},
			},
			defaultCount:     100,
			expectedMaxCount: 250,
			expectError:      false,
			expectedErrorKey: "maxCount",
		},
		{
			name: "Boundary Values, MaxCount is 251",
			countQueryParams: url.Values{
				"maxCount": []string{"251"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: "must not exceed 250",
		},
		{
			name: "MaxCount is 0",
			countQueryParams: url.Values{
				"maxCount": []string{"0"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: "must be greater than zero",
		},
		{
			name: "maxCount is float",
			countQueryParams: url.Values{
				"maxCount": []string{"5.9"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: `Invalid field value for field "maxCount".`,
		},
		{
			name: "maxCount is non numeric",
			countQueryParams: url.Values{
				"maxCount": []string{"Not a number"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: `Invalid field value for field "maxCount".`,
		},
		{
			name: "maxCount is negative",
			countQueryParams: url.Values{
				"maxCount": []string{"-1"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: "must be greater than zero",
		},
		{
			name: "maxCount 64-bit integer overflow",
			countQueryParams: url.Values{
				"maxCount": []string{"99999999999"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: `Invalid field value for field "maxCount".`,
		},
		{
			name: "maxCount int32 overflow 2147483648",
			countQueryParams: url.Values{
				"maxCount": []string{"2147483648"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: `Invalid field value for field "maxCount".`,
		},
		{
			name: "maxCount int32 underflow -2147483649",
			countQueryParams: url.Values{
				"maxCount": []string{"-2147483649"},
			},
			defaultCount:         100,
			expectError:          true,
			expectedErrorKey:     "maxCount",
			expectedErrorMessage: `Invalid field value for field "maxCount".`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resultedMaxCount, fieldErrors := ParseMaxCount(tt.countQueryParams, tt.defaultCount, nil)
			if tt.expectError {
				assert.Contains(t, fieldErrors, tt.expectedErrorKey)
				if tt.expectedErrorMessage != "" {
					assert.Contains(t, fieldErrors[tt.expectedErrorKey], tt.expectedErrorMessage)
				}
			} else {
				assert.NotContains(t, fieldErrors, tt.expectedErrorKey)
				assert.Equal(t, tt.expectedMaxCount, resultedMaxCount)
			}
		})
	}
}

func TestParsePaginationParams(t *testing.T) {
	tests := []struct {
		name           string
		urlParams      string
		expectedOffset int
		expectedLimit  int
		expectedErrors map[string]string
	}{
		{
			name:           "Default values (no limit)",
			urlParams:      "",
			expectedOffset: 0,
			expectedLimit:  -1,
		},
		{
			name:           "Valid offset and limit",
			urlParams:      "?offset=10&limit=50",
			expectedOffset: 10,
			expectedLimit:  50,
		},
		{
			name:           "Valid offset and maxCount (maxCount takes priority)",
			urlParams:      "?offset=10&maxCount=50",
			expectedOffset: 10,
			expectedLimit:  50,
		},
		{
			name:           "Both limit and maxCount (maxCount wins)",
			urlParams:      "?limit=20&maxCount=50",
			expectedOffset: 0,
			expectedLimit:  50,
		},
		{
			name:           "Valid negative offset ignored by bounds check",
			urlParams:      "?offset=-5",
			expectedOffset: 0,
			expectedLimit:  -1,
		},
		{
			name:           "Zero limit ignored by bounds check",
			urlParams:      "?limit=0",
			expectedOffset: 0,
			expectedLimit:  -1,
		},
		{
			name:           "Negative limit ignored by bounds check",
			urlParams:      "?limit=-10",
			expectedOffset: 0,
			expectedLimit:  -1,
		},
		{
			name:           "Limit exceeds max clamped to 1000",
			urlParams:      "?limit=5000",
			expectedOffset: 0,
			expectedLimit:  1000,
		},
		{
			name:           "maxCount exceeds max clamped to 1000",
			urlParams:      "?maxCount=5000",
			expectedOffset: 0,
			expectedLimit:  1000,
		},
		{
			name:           "Non-numeric values report field errors",
			urlParams:      "?offset=abc&limit=xyz",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"offset": `Invalid field value for field "offset".`,
				"limit":  `Invalid field value for field "limit".`,
			},
		},
		{
			name:           "Explicit offset zero and small limit",
			urlParams:      "?offset=0&limit=1",
			expectedOffset: 0,
			expectedLimit:  1,
		},
		{
			name:           "maxCount exceeds signed 32-bit integer range",
			urlParams:      "?maxCount=2147483648",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"maxCount": `Invalid field value for field "maxCount".`,
			},
		},
		{
			name:           "maxCount underflows signed 32-bit integer range",
			urlParams:      "?maxCount=-2147483649",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"maxCount": `Invalid field value for field "maxCount".`,
			},
		},
		{
			name:           "offset exceeds signed 32-bit integer range",
			urlParams:      "?offset=2147483648",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"offset": `Invalid field value for field "offset".`,
			},
		},
		{
			name:           "limit exceeds signed 32-bit integer range",
			urlParams:      "?limit=2147483648",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"limit": `Invalid field value for field "limit".`,
			},
		},
		{
			name:           "maxCount whitespace padded rejected",
			urlParams:      "?maxCount=%2050%20",
			expectedOffset: 0,
			expectedLimit:  -1,
			expectedErrors: map[string]string{
				"maxCount": `Invalid field value for field "maxCount".`,
			},
		},
		{
			name:           "maxCount max signed 32-bit integer boundary accepted",
			urlParams:      "?maxCount=2147483647",
			expectedOffset: 0,
			expectedLimit:  1000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", "/test"+tt.urlParams, nil)
			offset, limit, fieldErrors := ParsePaginationParams(req, nil)

			assert.Equal(t, tt.expectedOffset, offset)
			assert.Equal(t, tt.expectedLimit, limit)

			if len(tt.expectedErrors) > 0 {
				for param, msg := range tt.expectedErrors {
					require.Contains(t, fieldErrors, param)
					assert.Contains(t, fieldErrors[param], msg)
				}
			} else {
				assert.Empty(t, fieldErrors)
			}
		})
	}
}

func TestPaginateSlice(t *testing.T) {
	tests := []struct {
		name          string
		items         []int
		offset        int
		limit         int
		expected      []int
		limitExceeded bool
	}{
		{
			name:          "No limit",
			items:         []int{1, 2, 3},
			offset:        0,
			limit:         -1,
			expected:      []int{1, 2, 3},
			limitExceeded: false,
		},
		{
			name:          "No limit with offset",
			items:         []int{1, 2, 3, 4, 5},
			offset:        2,
			limit:         -1,
			expected:      []int{3, 4, 5},
			limitExceeded: false,
		},
		{
			name:          "Limit fits exactly",
			items:         []int{1, 2, 3},
			offset:        0,
			limit:         3,
			expected:      []int{1, 2, 3},
			limitExceeded: false,
		},
		{
			name:          "Limit exceeds length",
			items:         []int{1, 2, 3},
			offset:        0,
			limit:         5,
			expected:      []int{1, 2, 3},
			limitExceeded: false,
		},
		{
			name:          "Limit causes truncation",
			items:         []int{1, 2, 3, 4, 5},
			offset:        0,
			limit:         3,
			expected:      []int{1, 2, 3},
			limitExceeded: true,
		},
		{
			name:          "Offset and limit within bounds",
			items:         []int{1, 2, 3, 4, 5},
			offset:        1,
			limit:         2,
			expected:      []int{2, 3},
			limitExceeded: true,
		},
		{
			name:          "Offset at end",
			items:         []int{1, 2, 3},
			offset:        3,
			limit:         5,
			expected:      []int{},
			limitExceeded: false,
		},
		{
			name:          "Offset beyond end",
			items:         []int{1, 2, 3},
			offset:        5,
			limit:         5,
			expected:      []int{},
			limitExceeded: false,
		},
		{
			name:          "Empty slice",
			items:         []int{},
			offset:        0,
			limit:         5,
			expected:      []int{},
			limitExceeded: false,
		},
		{
			name:          "Nil slice",
			items:         nil,
			offset:        0,
			limit:         5,
			expected:      []int{},
			limitExceeded: false,
		},
		{
			name:          "Negative offset with no limit",
			items:         []int{1, 2, 3, 4, 5},
			offset:        -1,
			limit:         -1,
			expected:      []int{1, 2, 3, 4, 5},
			limitExceeded: false,
		},
		{
			name:          "Negative offset with limit",
			items:         []int{1, 2, 3, 4, 5},
			offset:        -2,
			limit:         2,
			expected:      []int{1, 2},
			limitExceeded: true,
		},
		{
			name:          "Negative limit less than -1",
			items:         []int{1, 2, 3, 4, 5},
			offset:        0,
			limit:         -2,
			expected:      []int{},
			limitExceeded: true,
		},
		{
			name:          "Negative limit less than -1 with offset",
			items:         []int{1, 2, 3, 4, 5},
			offset:        1,
			limit:         -5,
			expected:      []int{},
			limitExceeded: true,
		},
		{
			name:          "Negative offset on empty slice",
			items:         []int{},
			offset:        -1,
			limit:         5,
			expected:      []int{},
			limitExceeded: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, limitExceeded := PaginateSlice(tt.items, tt.offset, tt.limit)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.limitExceeded, limitExceeded)
		})
	}
}

func TestTruncateComment(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "Short string (under limit)",
			input:    "Hello World",
			expected: "Hello World",
		},
		{
			name:     "Exact limit (500 chars)",
			input:    strings.Repeat("a", 500),
			expected: strings.Repeat("a", 500),
		},
		{
			name:     "Over limit (501 chars)",
			input:    strings.Repeat("a", 501),
			expected: strings.Repeat("a", 500),
		},
		{
			name:     "Multi-byte characters (Arabic)",
			input:    "مرحبا بك في مصر",
			expected: "مرحبا بك في مصر",
		},
		{
			name:     "Multi-byte overflow (Emoji)",
			input:    strings.Repeat("🦁", 501),
			expected: strings.Repeat("🦁", 500),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := TruncateComment(tt.input)
			assert.Equal(t, tt.expected, result)
			assert.True(t, len([]rune(result)) <= MaxCommentLength)
		})
	}
}

func TestTruncateReportField(t *testing.T) {
	assert.Equal(t, "1_3521", TruncateReportField("1_3521"))
	assert.Equal(t, strings.Repeat("a", MaxReportFieldLength), TruncateReportField(strings.Repeat("a", MaxReportFieldLength)))
	assert.Equal(t, strings.Repeat("a", MaxReportFieldLength), TruncateReportField(strings.Repeat("a", MaxReportFieldLength+1)))
	assert.Equal(t, strings.Repeat("🦁", MaxReportFieldLength), TruncateReportField(strings.Repeat("🦁", MaxReportFieldLength+1)))
}

func TestParseRequiredFloatParam(t *testing.T) {
	t.Run("missing key returns error", func(t *testing.T) {
		params := url.Values{}
		val, fieldErrors := ParseRequiredFloatParam(params, "lat", nil)
		assert.Equal(t, float64(0), val)
		assert.Contains(t, fieldErrors["lat"][0], "Missing required field")
	})
	t.Run("present valid value is parsed correctly", func(t *testing.T) {
		params := url.Values{"lat": []string{"40.583321"}}
		val, fieldErrors := ParseRequiredFloatParam(params, "lat", nil)
		assert.Equal(t, 40.583321, val)
		assert.Empty(t, fieldErrors)
	})
	t.Run("present invalid value adds parse error", func(t *testing.T) {
		params := url.Values{"lat": []string{"not-a-float"}}
		val, fieldErrors := ParseRequiredFloatParam(params, "lat", nil)
		assert.Equal(t, float64(0), val)
		assert.Contains(t, fieldErrors["lat"][0], "Invalid field value")
	})
	t.Run("explicit zero is accepted (not treated as missing)", func(t *testing.T) {
		params := url.Values{"lat": []string{"0.0"}}
		val, fieldErrors := ParseRequiredFloatParam(params, "lat", nil)
		assert.Equal(t, float64(0), val)
		assert.Empty(t, fieldErrors)
	})
	t.Run("NaN and infinite values add parse error", func(t *testing.T) {
		for _, value := range []string{"NaN", "Inf", "-Inf"} {
			params := url.Values{"lat": []string{value}}
			val, fieldErrors := ParseRequiredFloatParam(params, "lat", nil)
			assert.Equal(t, float64(0), val, value)
			assert.Contains(t, fieldErrors["lat"][0], "Invalid field value", value)
		}
	})
	t.Run("existing fieldErrors are preserved", func(t *testing.T) {
		params := url.Values{}
		existing := map[string][]string{"other": {"some error"}}
		_, fieldErrors := ParseRequiredFloatParam(params, "lat", existing)
		assert.Contains(t, fieldErrors["lat"][0], "Missing required field")
		assert.Equal(t, []string{"some error"}, fieldErrors["other"])
	})
}

func TestParseEpochMillis(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantEpoch int64
		wantOK    bool
	}{
		{name: "zero", value: "0", wantOK: true},
		{name: "positive", value: "1609459200123", wantEpoch: 1609459200123, wantOK: true},
		{name: "leading zeros", value: "0005", wantEpoch: 5, wantOK: true},
		{name: "maximum int64", value: "9223372036854775807", wantEpoch: 9223372036854775807, wantOK: true},
		{name: "empty", value: ""},
		{name: "negative zero", value: "-0"},
		{name: "leading plus", value: "+5"},
		{name: "negative", value: "-5"},
		{name: "overflow", value: "9223372036854775808"},
		{name: "leading whitespace", value: " 5"},
		{name: "trailing whitespace", value: "5 "},
		{name: "decimal", value: "5.0"},
		{name: "exponent", value: "5e3"},
		{name: "hexadecimal", value: "0x5"},
		{name: "underscore", value: "1_000"},
		{name: "trailing junk", value: "5junk"},
		{name: "Arabic digit", value: "٥"},
		{name: "full-width digit", value: "５"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			epochMillis, ok := ParseEpochMillis(tt.value)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantEpoch, epochMillis)
		})
	}
}

func TestParseServiceDate(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)

	expectedErrMsg := "invalid date format, use YYYY-MM-DD or a Unix millisecond integer"

	tests := []struct {
		name     string
		date     string
		loc      *time.Location
		wantErr  bool
		errMsg   string
		wantDate servicedate.Date
	}{
		{
			name:     "valid date YYYY-MM-DD",
			date:     "2023-12-25",
			loc:      loc,
			wantDate: servicedate.New(2023, time.December, 25),
		},
		{
			name:     "valid unix timestamp noon",
			date:     "1703534400000", // Dec 25, 2023 12:00:00 PM PST
			loc:      loc,
			wantDate: servicedate.New(2023, time.December, 25),
		},
		{
			name:     "America/Santiago spring forward skipped midnight YYYY-MM-DD",
			date:     "2026-09-06",
			loc:      santiago,
			wantDate: servicedate.New(2026, time.September, 6),
		},
		{
			name:     "America/Santiago spring forward Sunday noon unix millis",
			date:     "1788706800000",
			loc:      santiago,
			wantDate: servicedate.New(2026, time.September, 6),
		},
		{
			name:     "America/Santiago Saturday 23:00 before skipped midnight",
			date:     "1788663600000",
			loc:      santiago,
			wantDate: servicedate.New(2026, time.September, 5),
		},
		{
			name:     "America/Havana spring forward skipped midnight YYYY-MM-DD",
			date:     "2026-03-08",
			loc:      havana,
			wantDate: servicedate.New(2026, time.March, 8),
		},
		{
			name:    "empty date",
			date:    "",
			loc:     loc,
			wantErr: true,
			errMsg:  "date cannot be empty",
		},
		{
			name:    "negative timestamp",
			date:    "-1000",
			loc:     loc,
			wantErr: true,
			errMsg:  "unix millisecond timestamp out of reasonable bounds",
		},
		{
			name:    "negative zero timestamp",
			date:    "-0",
			loc:     loc,
			wantErr: true,
			errMsg:  "unix millisecond timestamp out of reasonable bounds",
		},
		{
			name:    "negative zero padded timestamp",
			date:    "-00",
			loc:     loc,
			wantErr: true,
			errMsg:  "unix millisecond timestamp out of reasonable bounds",
		},
		{
			name:    "positive signed timestamp",
			date:    "+5",
			loc:     loc,
			wantErr: true,
			errMsg:  "unix millisecond timestamp out of reasonable bounds",
		},
		{
			name:    "extremely large timestamp",
			date:    "999999999999999999",
			loc:     loc,
			wantErr: true,
			errMsg:  "unix millisecond timestamp out of reasonable bounds",
		},
		{
			name:    "invalid date format",
			date:    "12/25/2023",
			loc:     loc,
			wantErr: true,
			errMsg:  expectedErrMsg,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseServiceDate(tt.date, tt.loc)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantDate, got)
			}
		})
	}
}

func TestClampRadius(t *testing.T) {
	assert.Equal(t, 5000.0, ClampRadius(5000.0))
	assert.Equal(t, float64(models.MaxSearchRadiusInMeters), ClampRadius(models.MaxSearchRadiusInMeters+10000.0))
}

func TestParseBoolParam(t *testing.T) {
	tests := []struct {
		name          string
		params        url.Values
		fallback      bool
		expectedValue bool
		expectError   bool
	}{
		{
			name:          "Explicit true overrides the fallback",
			params:        url.Values{"includeTrip": []string{"true"}},
			fallback:      false,
			expectedValue: true,
		},
		{
			name:          "Explicit false overrides the fallback",
			params:        url.Values{"includeTrip": []string{"false"}},
			fallback:      true,
			expectedValue: false,
		},
		{
			name:          "Missing parameter takes the fallback",
			params:        url.Values{},
			fallback:      true,
			expectedValue: true,
		},
		{
			name:          "Empty value is false despite true fallback",
			params:        url.Values{"includeTrip": []string{""}},
			fallback:      true,
			expectedValue: false,
		},
		{
			name:          "Empty value with false fallback",
			params:        url.Values{"includeTrip": []string{""}},
			fallback:      false,
			expectedValue: false,
		},
		{
			name:          "Missing parameter with false fallback",
			params:        url.Values{},
			fallback:      false,
			expectedValue: false,
		},
		{
			name:          "Non-boolean value errors and keeps the fallback",
			params:        url.Values{"includeTrip": []string{"maybe"}},
			fallback:      true,
			expectedValue: true,
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, fieldErrors := ParseBoolParam(tt.params, "includeTrip", tt.fallback, nil)

			assert.Equal(t, tt.expectedValue, value)
			if tt.expectError {
				assert.Contains(t, fieldErrors, "includeTrip")
			} else {
				assert.Empty(t, fieldErrors)
			}
		})
	}
}

func TestParseBoolParamStrictGrammar(t *testing.T) {
	for _, raw := range []string{"true", "TRUE", "TrUe", "false", "FALSE", "FaLsE"} {
		value, errors := ParseBoolParam(url.Values{"flag": {raw}}, "flag", false, nil)
		assert.Equal(t, strings.EqualFold(raw, "true"), value)
		assert.Empty(t, errors)
	}
	for _, raw := range []string{"1", "0", "t", "f", " true ", "garbage"} {
		value, errors := ParseBoolParam(url.Values{"flag": {raw}}, "flag", true, nil)
		assert.True(t, value)
		assert.NotEmpty(t, errors["flag"])
	}
}

func TestParseRouteTypesParam(t *testing.T) {
	t.Run("repeated parameters", func(t *testing.T) {
		got, errs := ParseRouteTypesParam(url.Values{"routeType": {"0", "3"}}, nil)
		assert.Empty(t, errs)
		assert.Equal(t, []int{0, 3}, got)
	})

	t.Run("mixed repeated and comma-separated", func(t *testing.T) {
		got, errs := ParseRouteTypesParam(url.Values{"routeType": {"0,1", "3"}}, nil)
		assert.Empty(t, errs)
		assert.Equal(t, []int{0, 1, 3}, got)
	})

	t.Run("invalid second parameter", func(t *testing.T) {
		got, errs := ParseRouteTypesParam(url.Values{"routeType": {"3", "garbage"}}, nil)
		assert.Nil(t, got)
		require.Contains(t, errs, "routeType")
		assert.Len(t, errs["routeType"], 1)
	})

	t.Run("token limit across repeated parameters", func(t *testing.T) {
		values := make([]string, MaxRouteTypeTokens+1)
		for i := range values {
			values[i] = "3"
		}
		got, errs := ParseRouteTypesParam(url.Values{"routeType": values}, nil)
		assert.Nil(t, got)
		require.Contains(t, errs, "routeType")
		assert.Contains(t, errs["routeType"][0], "too many route types")
	})
}
