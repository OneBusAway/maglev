package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadTestSummariesKeepReportedPercentiles checks that each k6 script keeps
// every percentile its report reads. k6 leaves p(99) out of the summary unless
// summaryTrendStats lists it, and the reports then drop it without an error.
func TestLoadTestSummariesKeepReportedPercentiles(t *testing.T) {
	tests := []struct {
		script string
		report string
	}{
		{"loadtest/k6/smoke.js", ".github/workflows/loadtest-smoke.yml"},
		{"loadtest/k6/hotswap_scenario.js", "loadtest/k6/hotswap_scenario.js"},
	}
	for _, tt := range tests {
		t.Run(tt.script, func(t *testing.T) {
			read := allMatches(t, tt.report, `\['(p\(\d+\))'\]`)
			require.NotEmpty(t, read)

			// Without summaryTrendStats, k6 keeps only these percentiles.
			kept := []string{"p(90)", "p(95)"}
			if stats := allMatches(t, tt.script, `(?m)^\s*summaryTrendStats: \[(.*)\],`); len(stats) > 0 {
				kept = nil
				for _, match := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(stats[0], -1) {
					kept = append(kept, match[1])
				}
			}
			assert.Subset(t, kept, read)
		})
	}
}

// allMatches returns the first capture group of every match of pattern in a
// file at the repo root.
func allMatches(t *testing.T, name, pattern string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "..", name))
	require.NoError(t, err)
	var matches []string
	for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(content), -1) {
		matches = append(matches, match[1])
	}
	return matches
}
