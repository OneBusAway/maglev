package gtfs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/models"
)

func TestStaticRefreshRevalidatesUnchangedRemoteFeed(t *testing.T) {
	content, err := os.ReadFile(models.GetFixturePath(t, "raba.zip"))
	require.NoError(t, err)
	const tag = "\"raba-bundle\""
	const nextTag = "\"new-validator\""
	type representation struct {
		tag string
		zip []byte
	}
	var current atomic.Pointer[representation]
	current.Store(&representation{tag: tag, zip: content})
	type request struct {
		validator string
		bytesSent int
	}
	requests := make(chan request, 4)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		validator := r.Header.Get("If-None-Match")
		response := current.Load()
		w.Header().Set("ETag", response.tag)
		if validator == response.tag {
			w.WriteHeader(http.StatusNotModified)
			requests <- request{validator: validator}
			return
		}
		n, _ := w.Write(response.zip)
		requests <- request{validator: validator, bytesSent: n}
	}))
	t.Cleanup(origin.Close)

	manager, err := InitGTFSManager(t.Context(), Config{
		GtfsURL: origin.URL + "/gtfs.zip", GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"), Env: appconf.Development,
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, manager.Shutdown(context.Background())) })
	require.Equal(t, request{bytesSent: len(content)}, <-requests)
	changed, err := manager.ReloadStatic(t.Context())
	require.NoError(t, err)
	require.False(t, changed)
	assert.Equal(t, request{validator: tag}, <-requests, "unchanged reload should get a 304 and transfer no ZIP bytes")

	badZIP := []byte("invalid ZIP response")
	current.Store(&representation{tag: nextTag, zip: badZIP})
	changed, err = manager.ReloadStatic(t.Context())
	require.Error(t, err)
	assert.False(t, changed)
	assert.Equal(t, request{validator: tag, bytesSent: len(badZIP)}, <-requests)

	current.Store(&representation{tag: nextTag, zip: content})
	changed, err = manager.ReloadStatic(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, request{validator: tag, bytesSent: len(content)}, <-requests,
		"a failed import must leave the previous validator in use")

	changed, err = manager.ReloadStatic(t.Context())
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, request{validator: nextTag}, <-requests,
		"a successful check of an unchanged ZIP can replace its validator")

	// A database changed by another importer cannot use the cached 304.
	_, err = manager.GtfsDB.DB.ExecContext(t.Context(), "UPDATE import_metadata SET file_hash = ?", "different-bundle")
	require.NoError(t, err)
	changed, err = manager.ReloadStatic(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, request{validator: nextTag}, <-requests)
	assert.Equal(t, request{bytesSent: len(content)}, <-requests)
}

func TestStaticFeedValidatorDoesNotFollowRedirect(t *testing.T) {
	const tag = "\"previous-feed\""
	validators := make(chan string, 2)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		validators <- r.Header.Get("If-None-Match")
		if r.URL.Path == "/gtfs.zip" {
			http.Redirect(w, r, "/replacement.zip", http.StatusFound)
			return
		}
		w.Header().Set("ETag", "\"replacement\"")
		_, _ = w.Write([]byte("replacement bundle"))
	}))
	t.Cleanup(origin.Close)

	feed, err := downloadFeedFileWithETag(t.Context(), Config{
		GtfsURL:      origin.URL + "/gtfs.zip",
		GTFSDataPath: filepath.Join(t.TempDir(), "gtfs.db"),
	}, tag)
	require.NoError(t, err)
	t.Cleanup(feed.close)
	require.Len(t, validators, 2)
	assert.Equal(t, tag, <-validators)
	assert.Empty(t, <-validators)
	assert.False(t, feed.notModified)
	assert.Empty(t, feed.originETag, "a redirect target's validator must not be stored for the configured URL")
}
