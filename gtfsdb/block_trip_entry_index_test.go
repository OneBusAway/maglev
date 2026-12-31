package gtfsdb

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetBlockTripIndexIDsForBlocks finds block_trip_entry rows by block_id. Without an
// index there, SQLite scans every block entry.
func TestBlockTripEntryBlockIDLookupUsesIndex(t *testing.T) {
	client := newTestClientWithRABA(t)
	ctx := t.Context()

	var blockID sql.NullString
	var serviceID string
	require.NoError(t, client.DB.QueryRowContext(ctx, `
		SELECT block_id, service_id FROM block_trip_entry
		WHERE block_id IS NOT NULL LIMIT 1`).Scan(&blockID, &serviceID))

	recorder := &queryRecorder{DBTX: client.DB}
	_, err := New(recorder).GetBlockTripIndexIDsForBlocks(ctx, GetBlockTripIndexIDsForBlocksParams{
		BlockIds:   []sql.NullString{blockID},
		ServiceIds: []string{serviceID},
	})
	require.NoError(t, err)

	plan := strings.Join(explainRecordedQuery(t, client, recorder), "\n")
	assert.Regexp(t, `SEARCH \w+ USING (COVERING )?INDEX idx_block_trip_entry_block_id \(block_id=\?`, plan)
}
