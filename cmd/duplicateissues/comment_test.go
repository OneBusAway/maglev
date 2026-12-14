package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderComment(t *testing.T) {
	assert.Empty(t, RenderComment(nil))
	assert.Empty(t, RenderComment([]Match{}))

	out := RenderComment([]Match{
		{Issue: Issue{Number: 42, Title: "Trip references broken", State: "open"}, Score: 0.876},
		{Issue: Issue{Number: 7, Title: "  leading\nand trailing  ", State: "CLOSED"}, Score: 0.5},
		{Issue: Issue{Number: 9, Title: "Trip references broken @github", State: "open"}, Score: 0.4},
	})
	require.True(t, strings.HasPrefix(out, reportMarker+"\n"))
	assert.Contains(t, out, "### Possible duplicate issues")
	assert.Contains(t, out, "does **not** close or label")
	assert.Contains(t, out, "- #42 `Trip references broken` (open, 88% similar)")
	assert.Contains(t, out, "- #7 `leading and trailing` (closed, 50% similar)")
	assert.Contains(t, out, "- #9 `Trip references broken @github` (open, 40% similar)")
	assert.NotContains(t, out, `\@`)
	assert.Contains(t, out, "ignore this comment")
}

func TestSanitizeTitle(t *testing.T) {
	assert.Equal(t, "`(no title)`", sanitizeTitle(" \n\t "))
	assert.Equal(t, "`one two`", sanitizeTitle("one\rtwo"))
	assert.Equal(t, "`[shape cache miss](https://example.invalid)`",
		sanitizeTitle("[shape cache miss](https://example.invalid)"))
	assert.Equal(t, "`@user saw <!-- note`", sanitizeTitle("@user saw <!-- note"))
	assert.Equal(t, "`Trip references broken @github`",
		sanitizeTitle("Trip references broken @github"))
	assert.Equal(t, "`title with ticks removed`",
		sanitizeTitle("title with `ticks` removed"))
	assert.Equal(t, "`(no title)`", sanitizeTitle("```"))
}

func TestFormatState(t *testing.T) {
	assert.Equal(t, "open", formatState("OPEN"))
	assert.Equal(t, "closed", formatState(" closed "))
	assert.Equal(t, "unknown", formatState(""))
	assert.Equal(t, "unknown", formatState("archived"))
}
