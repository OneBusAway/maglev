package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTokenize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty",
			in:   "",
			want: nil,
		},
		{
			name: "stop_words_and_short_tokens",
			in:   "The bug is in GTFS trip references on stop 1",
			want: []string{"gtfs", "trip", "references", "stop"},
		},
		{
			name: "punctuation_and_case",
			in:   "Trip-Reference: broken!! Arrival/Departure mismatch",
			want: []string{"trip", "reference", "broken", "arrival", "departure", "mismatch"},
		},
		{
			name: "dedupe",
			in:   "trip trip TRIP",
			want: []string{"trip"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tokenize(tt.in)
			if tt.want == nil {
				assert.Empty(t, got)
				return
			}
			assert.Len(t, got, len(tt.want))
			for _, tok := range tt.want {
				_, ok := got[tok]
				assert.Truef(t, ok, "missing token %q in %#v", tok, got)
			}
		})
	}
}

func TestJaccard(t *testing.T) {
	a := map[string]struct{}{"trip": {}, "reference": {}, "broken": {}}
	b := map[string]struct{}{"trip": {}, "reference": {}, "missing": {}}
	assert.InDelta(t, 0.5, jaccard(a, b), 1e-9)
	assert.Equal(t, 0.0, jaccard(a, map[string]struct{}{}))
	assert.Equal(t, 0.0, jaccard(map[string]struct{}{}, b))
	assert.Equal(t, 1.0, jaccard(a, a))
}
