package compass

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFromStopDirection(t *testing.T) {
	for input, want := range map[string]string{
		"North":     "N",
		"northeast": "NE",
		" east ":    "E",
		"SE":        "SE",
		"south":     "S",
		"sw":        "SW",
		"West":      "W",
		"nW":        "NW",
		"0":         "N",
		"90":        "E",
		"270":       "W",
		"-90":       "W",
		"720":       "N",
		"1e18":      "W", // 1e18 mod 360 = 280
		"Inf":       "",
		"-infinity": "",
		"NaN":       "",
		"Inbound":   "",
		"":          "",
	} {
		assert.Equal(t, want, FromStopDirection(input), "%q", input)
	}
}

func TestFromAngle(t *testing.T) {
	for _, tt := range []struct {
		theta float64
		want  string
	}{
		{0, "E"},
		{math.Pi / 4, "NE"},
		{math.Pi / 2, "N"},
		{3 * math.Pi / 4, "NW"},
		{math.Pi, "W"},
		{-math.Pi, "W"},
		{-math.Pi / 4, "SE"},
		{-math.Pi / 2, "S"},
		{-3 * math.Pi / 4, "SW"},
		{2*math.Pi + math.Pi/2, "N"},
	} {
		assert.Equal(t, tt.want, FromAngle(tt.theta), "theta %v", tt.theta)
	}
}
