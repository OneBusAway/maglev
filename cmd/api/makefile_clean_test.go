package main

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMakeCleanRemovesBuiltBinaries checks that make clean removes every
// binary that a Makefile target writes into bin/.
func TestMakeCleanRemovesBuiltBinaries(t *testing.T) {
	recipe := firstMatch(t, "Makefile", `(?m)^clean:\r?\n((?:\t.*\n)+)`)

	outputs := regexp.MustCompile(`-o (bin/[\w-]+)`).FindAllStringSubmatch(
		firstMatch(t, "Makefile", `(?s)(.*)`), -1)
	require.NotEmpty(t, outputs)

	for _, output := range outputs {
		assert.Regexp(t, `(?m)^\trm -f .*`+output[1]+`(\s|$)`, recipe)
	}
}
