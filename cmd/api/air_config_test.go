package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAirBuildsUseMakefileTags checks that live-reload builds use the same
// build tags as make build. Without sqlite_math_functions the server starts,
// but routes-for-location fails with "no such function: acos".
func TestAirBuildsUseMakefileTags(t *testing.T) {
	makefileTags := firstMatch(t, "Makefile", `(?m)^BUILD_TAGS := (.+?)\r?$`)

	for _, config := range []string{".air.toml", ".air.docker.toml"} {
		t.Run(config, func(t *testing.T) {
			airTags := firstMatch(t, config, `(?m)^\s*cmd = ".*-tags ('[^']+'|\S+)`)
			assert.ElementsMatch(t, strings.Fields(makefileTags), strings.Fields(strings.Trim(airTags, "'")))
		})
	}
}

// firstMatch returns the first capture group of pattern in a file at the repo root.
func firstMatch(t *testing.T, name, pattern string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "..", name))
	require.NoError(t, err)
	match := regexp.MustCompile(pattern).FindStringSubmatch(string(content))
	require.Len(t, match, 2, "no match for %s in %s", pattern, name)
	return match[1]
}
