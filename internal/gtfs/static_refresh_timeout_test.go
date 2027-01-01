package gtfs

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/models"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type slowImportHandler struct {
	slog.Handler
	importTime time.Duration
}

func (h slowImportHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return slowImportHandler{h.Handler.WithAttrs(attrs), h.importTime}
}

func (h slowImportHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "starting_database_import" {
		time.Sleep(h.importTime)
	}
	return h.Handler.Handle(ctx, r)
}

func TestScheduledStaticRefreshOfSlowImport(t *testing.T) {
	first, err := os.ReadFile(models.GetFixturePath(t, "raba.zip"))
	require.NoError(t, err)
	second, err := os.ReadFile(models.GetFixturePath(t, "gtfs.zip"))
	require.NoError(t, err)

	const importTime = 6 * time.Minute
	for _, tc := range []struct {
		name          string
		timeout       time.Duration
		shutdownAfter time.Duration
		wantErr       string
	}{
		{"finishes with no timeout by default", 0, 10 * time.Minute, ""},
		{"is cancelled by a configured timeout", 2 * time.Minute, 10 * time.Minute, "context deadline exceeded"},
		{"is cancelled by shutdown", 0, time.Minute, "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureStructuredLogOutput(t)
				slog.SetDefault(slog.New(slowImportHandler{slog.Default().Handler(), importTime}))

				var downloads atomic.Int32
				transport := staticHTTPClient.Transport
				t.Cleanup(func() { staticHTTPClient.Transport = transport })
				staticHTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body := first
					if downloads.Add(1) > 1 {
						body = second
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
				})

				ctx := context.Background()
				config := Config{
					GtfsURL:               "http://feed.test/gtfs.zip",
					GTFSDataPath:          filepath.Join(t.TempDir(), "gtfs.db"),
					StaticRefreshInterval: time.Hour,
					StaticRefreshTimeout:  tc.timeout,
				}
				manager, err := InitGTFSManager(ctx, config)
				require.NoError(t, err)
				before, err := manager.GtfsDB.Queries.GetImportMetadata(ctx)
				require.NoError(t, err)

				time.Sleep(config.StaticRefreshInterval + tc.shutdownAfter)
				require.NoError(t, manager.Shutdown(ctx))
				require.EqualValues(t, 2, downloads.Load())

				db, err := openGtfsDB(config)
				require.NoError(t, err)
				defer func() { assert.NoError(t, db.Close()) }()
				after, err := db.Queries.GetImportMetadata(ctx)
				require.NoError(t, err)

				if tc.wantErr == "" {
					assert.NotEqual(t, before.FileHash, after.FileHash, "the refresh should store the new feed")
					return
				}
				assert.Contains(t, logs.String(), tc.wantErr)
				assert.Equal(t, before.FileHash, after.FileHash, "a cancelled refresh should keep the old feed")
			})
		})
	}
}
