package restapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
)

// namedQueryFailureDB fails the sqlc query called name and runs every other one.
type namedQueryFailureDB struct {
	gtfsdb.DBTX
	name     string
	failures int
}

func (db *namedQueryFailureDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "-- name: "+db.name+" ") {
		db.failures++
		return nil, errors.New("injected " + db.name + " failure")
	}
	return db.DBTX.QueryContext(ctx, query, args...)
}

// failQuery makes the sqlc query called name fail until the test ends.
func failQuery(t *testing.T, api *RestAPI, name string) *namedQueryFailureDB {
	t.Helper()
	original := api.GtfsManager.GtfsDB.Queries
	db := &namedQueryFailureDB{DBTX: api.GtfsManager.GtfsDB.DB, name: name}
	api.GtfsManager.GtfsDB.Queries = gtfsdb.New(db)
	t.Cleanup(func() { api.GtfsManager.GtfsDB.Queries = original })
	return db
}

func TestLoadBlockTripData_LogsFailedLookup(t *testing.T) {
	tests := []struct {
		query   string
		wantLog string
	}{
		{"GetBlockStopTimesWithDistanceForTripIDs", "loadBlockTripData: stop time lookup failed"},
		{"GetTripGeometryForTripIDs", "loadBlockTripData: trip geometry lookup failed"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			api := createTestApi(t)
			defer api.Shutdown()
			refs := blockTripRefsFor(t, api, findTripWithBlockAndShape(t, api))
			db := failQuery(t, api, tt.query)

			var logs bytes.Buffer
			originalLogger := slog.Default()
			slog.SetDefault(logging.NewStructuredLogger(&logs, slog.LevelDebug))
			t.Cleanup(func() { slog.SetDefault(originalLogger) })

			assert.Empty(t, api.loadBlockTripData(t.Context(), refs))
			require.Equal(t, 1, db.failures)
			assert.Contains(t, logs.String(), tt.wantLog)
			assert.Contains(t, logs.String(), "injected "+tt.query+" failure")
		})
	}
}
