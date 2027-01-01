// Package scripts tests the repository's shell scripts.
package scripts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	upstreamURL = "https://raw.githubusercontent.com/OneBusAway/sdk-config/main/stainless/openapi.yml"
	specHeader  = "# Source: test\n# Fetched: test\n"
	spec        = "openapi: 3.0.0\n"
)

// TestOpenAPIScriptsRetryAfter503 checks that one temporary 503 from GitHub
// does not fail the scripts that download the upstream spec.
func TestOpenAPIScriptsRetryAfter503(t *testing.T) {
	tests := []struct {
		script    string
		localSpec string
	}{
		{script: "check-openapi.sh", localSpec: spec},
		{script: "update-openapi.sh", localSpec: "openapi: outdated\n"},
	}
	for _, tt := range tests {
		t.Run(tt.script, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ready" {
					return
				}
				if requests.Add(1) == 1 {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(spec))
			}))
			t.Cleanup(server.Close)

			root := setUpOpenAPIScript(t, tt.script, tt.localSpec, server.URL)
			cmd := exec.Command("bash", "scripts/"+tt.script)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)

			assert.EqualValues(t, 2, requests.Load())
			local, err := os.ReadFile(filepath.Join(root, "testdata", "openapi.yml"))
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(string(local), "\n"+spec), "local spec: %s", local)
		})
	}
}

// TestOpenAPIScriptsStopOnLongRetryAfter checks that the scripts fail at once
// when the server asks for a longer wait than they allow. Some curl versions
// exit 0 in that case, so the local spec must also stay as it was.
func TestOpenAPIScriptsStopOnLongRetryAfter(t *testing.T) {
	for _, name := range []string{"check-openapi.sh", "update-openapi.sh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ready" {
					return
				}
				w.Header().Set("Retry-After", "120")
				http.Error(w, "busy", http.StatusServiceUnavailable)
			}))
			t.Cleanup(server.Close)
			root := setUpOpenAPIScript(t, name, spec, server.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "scripts/"+name)
			cmd.Dir = root
			// curl can outlive bash and hold the output open.
			cmd.WaitDelay = time.Second
			output, err := cmd.CombinedOutput()
			require.NoError(t, ctx.Err(), "the script was still waiting to retry")
			require.Error(t, err, "%s", output)

			assert.Contains(t, string(output), "could not download")
			local, err := os.ReadFile(filepath.Join(root, "testdata", "openapi.yml"))
			require.NoError(t, err)
			assert.Equal(t, specHeader+spec, string(local))
		})
	}
}

// setUpOpenAPIScript copies a script and a local spec into a temporary repo
// root and points the script at the test server. The scripts find the repo root
// from their own path, so the copy never touches the real spec.
func setUpOpenAPIScript(t *testing.T, name, localSpec, serverURL string) string {
	t.Helper()

	// bash may be missing, or be WSL's, which can't reach this server.
	if err := exec.Command("bash", "-c", "curl -sSf "+serverURL+"/ready").Run(); err != nil {
		t.Skipf("bash and curl can't reach the test server: %v", err)
	}

	root := t.TempDir()
	source, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Contains(t, string(source), upstreamURL)
	// The test server uses plain HTTP.
	script := strings.NewReplacer(
		upstreamURL, serverURL+"/openapi.yml",
		"--proto '=https'", "--proto '=http'",
	).Replace(string(source))
	require.NoError(t, os.Mkdir(filepath.Join(root, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", name), []byte(script), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "testdata"), 0o755))
	localPath := filepath.Join(root, "testdata", "openapi.yml")
	require.NoError(t, os.WriteFile(localPath, []byte(specHeader+localSpec), 0o644))
	return root
}
