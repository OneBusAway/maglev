// Package scripts tests the repository's shell scripts.
package scripts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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

			// bash may be missing, or be WSL's, which can't reach this server.
			if err := exec.Command("bash", "-c", "curl -sSf "+server.URL+"/ready").Run(); err != nil {
				t.Skipf("bash and curl can't reach the test server: %v", err)
			}

			// The scripts find the repo root from their own path, so a copy in
			// a temporary directory never touches the real spec.
			root := t.TempDir()
			source, err := os.ReadFile(tt.script)
			require.NoError(t, err)
			require.Contains(t, string(source), upstreamURL)
			script := strings.ReplaceAll(string(source), upstreamURL, server.URL+"/openapi.yml")
			require.NoError(t, os.Mkdir(filepath.Join(root, "scripts"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", tt.script), []byte(script), 0o755))
			localPath := filepath.Join(root, "testdata", "openapi.yml")
			require.NoError(t, os.Mkdir(filepath.Dir(localPath), 0o755))
			require.NoError(t, os.WriteFile(localPath, []byte(specHeader+tt.localSpec), 0o644))

			cmd := exec.Command("bash", "scripts/"+tt.script)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)

			assert.EqualValues(t, 2, requests.Load())
			local, err := os.ReadFile(localPath)
			require.NoError(t, err)
			assert.True(t, strings.HasSuffix(string(local), "\n"+spec), "local spec: %s", local)
		})
	}
}
