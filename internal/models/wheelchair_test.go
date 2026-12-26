package models

import (
	"database/sql"
	"testing"

	"github.com/OneBusAway/go-gtfs"
	"github.com/stretchr/testify/assert"
)

func TestWheelchairBoarding(t *testing.T) {
	tests := []struct {
		name     string
		input    gtfs.WheelchairBoarding
		expected string
	}{
		{
			name:     "Possible",
			input:    gtfs.WheelchairBoarding_Possible,
			expected: Accessible,
		},
		{
			name:     "Not possible",
			input:    gtfs.WheelchairBoarding_NotPossible,
			expected: NotAccessible,
		},
		{
			name:     "Not specified (default)",
			input:    gtfs.WheelchairBoarding_NotSpecified,
			expected: UnknownValue,
		},
		{
			name:     "Invalid value (defaults to unknown)",
			input:    gtfs.WheelchairBoarding(99),
			expected: UnknownValue,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := WheelchairBoarding(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestWheelchairAccessible(t *testing.T) {
	tests := []struct {
		name     string
		input    sql.NullInt64
		expected string
	}{
		{name: "Null", input: sql.NullInt64{}, expected: ""},
		{name: "Zero", input: sql.NullInt64{Int64: 0, Valid: true}, expected: ""},
		{name: "Accessible", input: sql.NullInt64{Int64: 1, Valid: true}, expected: Accessible},
		{name: "Not accessible", input: sql.NullInt64{Int64: 2, Valid: true}, expected: NotAccessible},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, WheelchairAccessible(tt.input))
		})
	}
}
