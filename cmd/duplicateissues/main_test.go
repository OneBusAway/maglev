package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, name, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func writeCandidates(t *testing.T, candidates []Issue) string {
	t.Helper()
	raw, err := json.Marshal(candidates)
	require.NoError(t, err)
	return writeFile(t, "candidates.json", string(raw))
}

func TestRun(t *testing.T) {
	bodyPath := writeFile(t, "body.md", "After reloading GTFS, trip references on blocks are empty.")
	candidatesPath := writeCandidates(t, []Issue{
		{
			Number: 55,
			Title:  "Trip references missing after GTFS reload",
			Body:   "After reloading GTFS, trip references on blocks are empty and arrivals fail.",
			State:  "closed",
		},
		{
			Number: 56,
			Title:  "Unrelated docker networking issue",
			Body:   "Containers cannot reach redis on the compose network.",
			State:  "open",
		},
	})

	tests := []struct {
		name         string
		args         []string
		wantExitCode int
		wantStdout   []string
		rejectStdout []string
		wantStderr   bool
	}{
		{
			name: "match_prints_comment",
			args: []string{
				"-issue-number", "99",
				"-issue-title", "Trip references missing after GTFS reload",
				"-issue-body", bodyPath,
				"-candidates", candidatesPath,
			},
			wantExitCode: 0,
			wantStdout:   []string{reportMarker, "#55", "Possible duplicate issues"},
			rejectStdout: []string{"#56"},
		},
		{
			name: "no_match_empty_stdout",
			args: []string{
				"-issue-number", "99",
				"-issue-title", "Completely different billing portal outage",
				"-issue-body", writeFile(t, "other.md", "Payment provider timeouts in staging."),
				"-candidates", candidatesPath,
				"-threshold", "0.9",
			},
			wantExitCode: 0,
			rejectStdout: []string{reportMarker, "#"},
		},
		{
			name: "missing_required_flags",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
		{
			name: "invalid_threshold",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
				"-issue-body", bodyPath,
				"-candidates", candidatesPath,
				"-threshold", "1.5",
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
		{
			name: "nan_threshold",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
				"-issue-body", bodyPath,
				"-candidates", candidatesPath,
				"-threshold", "NaN",
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
		{
			name: "invalid_max",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
				"-issue-body", bodyPath,
				"-candidates", candidatesPath,
				"-max", "0",
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
		{
			name: "bad_candidates_json",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
				"-issue-body", bodyPath,
				"-candidates", writeFile(t, "bad.json", "{"),
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
		{
			name: "missing_body_file",
			args: []string{
				"-issue-number", "1",
				"-issue-title", "x",
				"-issue-body", filepath.Join(t.TempDir(), "missing.md"),
				"-candidates", candidatesPath,
			},
			wantExitCode: 2,
			wantStderr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr)
			assert.Equal(t, tt.wantExitCode, code)
			for _, want := range tt.wantStdout {
				assert.Contains(t, stdout.String(), want)
			}
			for _, reject := range tt.rejectStdout {
				assert.NotContains(t, stdout.String(), reject)
			}
			if tt.wantStderr {
				assert.NotEmpty(t, stderr.String())
			}
		})
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestRunStdoutWriteError(t *testing.T) {
	bodyPath := writeFile(t, "body.md", "After reloading GTFS, trip references on blocks are empty.")
	candidatesPath := writeCandidates(t, []Issue{{
		Number: 55,
		Title:  "Trip references missing after GTFS reload",
		Body:   "After reloading GTFS, trip references on blocks are empty and arrivals fail.",
	}})
	var stderr bytes.Buffer
	code := run([]string{
		"-issue-number", "99",
		"-issue-title", "Trip references missing after GTFS reload",
		"-issue-body", bodyPath,
		"-candidates", candidatesPath,
	}, errWriter{}, &stderr)
	assert.Equal(t, 2, code)
	assert.NotEmpty(t, stderr.String())
}
