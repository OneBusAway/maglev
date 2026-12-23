// Package gtfstest loads GTFS data for tests in any package. Every manager it
// returns has its own in-memory database, so packages can run their tests at the
// same time without sharing a file.
package gtfstest

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
)

// NewRabaManager loads the RABA feed from the testdata directory.
func NewRabaManager(t testing.TB) *gtfs.Manager {
	t.Helper()
	return newManager(t, models.GetFixturePath(t, "raba.zip"))
}

// NewManagerFromFiles loads a feed made from files, which maps GTFS file names to
// their contents.
func NewManagerFromFiles(t testing.TB, files map[string]string) *gtfs.Manager {
	t.Helper()
	return newManager(t, WriteFeed(t, "feed.zip", files))
}

// WriteFeed writes files into a GTFS zip in a temporary directory and returns its
// path.
func WriteFeed(t testing.TB, zipName string, files map[string]string) string {
	t.Helper()

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	zipPath := filepath.Join(t.TempDir(), zipName)
	require.NoError(t, os.WriteFile(zipPath, buf.Bytes(), 0600))
	return zipPath
}

func newManager(t testing.TB, feedPath string) *gtfs.Manager {
	t.Helper()
	manager, err := gtfs.InitGTFSManager(context.Background(), gtfs.Config{
		GtfsURL:      feedPath,
		GTFSDataPath: ":memory:",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	return manager
}

// RebuildStopIndexes refreshes the stop_routes and stop_agencies tables after a
// test inserts routes, trips or stop times directly.
func RebuildStopIndexes(t testing.TB, manager *gtfs.Manager) {
	t.Helper()
	ctx := context.Background()
	queries := manager.GtfsDB.Queries
	require.NoError(t, queries.ClearStopRoutes(ctx))
	require.NoError(t, queries.BuildStopRoutes(ctx))
	require.NoError(t, queries.ClearStopAgencies(ctx))
	require.NoError(t, queries.BuildStopAgencies(ctx))
}
