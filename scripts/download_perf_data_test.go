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

// TestDownloadPerfDataKeepsOnlyCompleteDownloads checks that a failed download
// leaves no trimet.zip behind, because the script skips the download when that
// file exists.
func TestDownloadPerfDataKeepsOnlyCompleteDownloads(t *testing.T) {
	const feedURL = "https://developer.trimet.org/schedule/gtfs.zip"
	const feed = "complete feed"

	tests := []struct {
		name string
		fail http.HandlerFunc
	}{
		{name: "server error", fail: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
		}},
		{name: "dropped connection", fail: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("partial"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ready" {
					return
				}
				if requests.Add(1) == 1 {
					tt.fail(w, r)
					return
				}
				_, _ = w.Write([]byte(feed))
			}))
			t.Cleanup(server.Close)

			// bash may be missing, or be WSL's, which can't reach this server.
			if err := exec.Command("bash", "-c", "curl -sSf "+server.URL+"/ready").Run(); err != nil {
				t.Skipf("bash and curl can't reach the test server: %v", err)
			}

			// The script finds the repo root from its own path, so a copy in a
			// temporary directory never touches the real testdata/perf.
			root := t.TempDir()
			source, err := os.ReadFile("download-perf-data.sh")
			require.NoError(t, err)
			require.Contains(t, string(source), feedURL)
			// The test server uses plain HTTP.
			script := strings.NewReplacer(
				feedURL, server.URL+"/gtfs.zip",
				"--proto '=https'", "--proto '=http'",
			).Replace(string(source))
			require.NoError(t, os.Mkdir(filepath.Join(root, "scripts"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", "download.sh"), []byte(script), 0o755))
			run := func() (string, error) {
				cmd := exec.Command("bash", "scripts/download.sh")
				cmd.Dir = root
				output, err := cmd.CombinedOutput()
				return string(output), err
			}

			output, err := run()
			assert.Error(t, err, "a failed download must fail the script: %s", output)
			left, err := filepath.Glob(filepath.Join(root, "testdata", "perf", "*"))
			require.NoError(t, err)
			assert.Empty(t, left, "a failed download must leave no file")

			output, err = run()
			require.NoError(t, err, "%s", output)
			saved, err := os.ReadFile(filepath.Join(root, "testdata", "perf", "trimet.zip"))
			require.NoError(t, err)
			assert.Equal(t, feed, string(saved))
		})
	}
}
