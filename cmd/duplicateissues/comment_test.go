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
		{Issue: Issue{Number: 42, Title: "Trip references broken"}, Score: 0.876},
		{Issue: Issue{Number: 7, Title: "  leading\nand trailing  "}, Score: 0.5},
	})
	require.True(t, strings.HasPrefix(out, reportMarker+"\n"))
	assert.Contains(t, out, "### Possible duplicate issues")
	assert.Contains(t, out, "does **not** close or label")
	assert.Contains(t, out, "- #42 Trip references broken (88% similar)")
	assert.Contains(t, out, "- #7 leading and trailing (50% similar)")
	assert.Contains(t, out, "ignore this comment")
}

func TestSanitizeTitle(t *testing.T) {
	assert.Equal(t, "(no title)", sanitizeTitle(" \n\t "))
	assert.Equal(t, "one two", sanitizeTitle("one\rtwo"))
	assert.Equal(t, `\[shape cache miss\]\(https://example\.invalid\)`,
		sanitizeTitle("[shape cache miss](https://example.invalid)"))
}

func TestEscapeMarkdown(t *testing.T) {
	assert.Equal(t, `plain title`, escapeMarkdown("plain title"))
	assert.Equal(t, `\*bold\* \_under\_`, escapeMarkdown("*bold* _under_"))
}
