package utils

import (
	"testing"
	"time"
)

func TestEffectiveStopTimeSeconds(t *testing.T) {
	tests := []struct {
		name           string
		arrivalNanos   int64
		departureNanos int64
		want           int64
	}{
		{
			name:           "midnight arrival with later departure",
			arrivalNanos:   0,
			departureNanos: int64(5 * time.Minute),
			want:           0,
		},
		{
			name:           "non-midnight arrival",
			arrivalNanos:   int64(5 * time.Minute),
			departureNanos: int64(10 * time.Minute),
			want:           300,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EffectiveStopTimeSeconds(tc.arrivalNanos, tc.departureNanos)
			if got != tc.want {
				t.Fatalf("EffectiveStopTimeSeconds() = %d, want %d", got, tc.want)
			}
		})
	}
}
