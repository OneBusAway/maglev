package gtfs

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replaceZipFile returns feed with the named file's content replaced.
func replaceZipFile(t *testing.T, feed []byte, name, content string) []byte {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(feed), int64(len(feed)))
	require.NoError(t, err)
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range r.File {
		out, err := w.Create(f.Name)
		require.NoError(t, err)
		if f.Name == name {
			_, err = out.Write([]byte(content))
			require.NoError(t, err)
			continue
		}
		in, err := f.Open()
		require.NoError(t, err)
		_, err = io.Copy(out, in)
		require.NoError(t, err)
		require.NoError(t, in.Close())
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// A stop's direction from the stops.txt direction column wins over the one
// computed from shapes, as in OneBusAway's GenerateNarrativesTask (#2257).
// Without the column, the shape gives S1-S4 E, E, NE and NE. S5 and S6
// serve no trip, so nothing is computed for them from shapes.
func TestPrecomputeDirections_StopsTxtDirectionColumn(t *testing.T) {
	feed := replaceZipFile(t, buildDirectionFeed(t, []string{"0", "500", "1000", "1500"}, increasingDirectionShape), "stops.txt",
		"stop_id,stop_name,stop_lat,stop_lon,direction\n"+
			"S1,One,40.000,-122.000,North\n"+
			"S2,Two,40.000,-121.990,\n"+
			"S3,Three,40.010,-121.980,270\n"+
			"S4,Four,40.020,-121.980,south\n"+
			"S5,Five,40.030,-121.980,Inbound\n"+
			"S6,Six,40.040,-121.980,Inf\n")
	client := directionTestClient(t, feed)
	ctx := context.Background()

	// The import stores the translated direction. A value that is empty or
	// doesn't translate is stored as NULL, so the raw column is never served.
	for stopID, want := range map[string]sql.NullString{
		"S1": {String: "N", Valid: true},
		"S2": {},
		"S5": {},
		"S6": {},
	} {
		stored, err := client.Queries.GetStop(ctx, stopID)
		require.NoError(t, err)
		assert.Equal(t, want, stored.Direction, stopID)
	}

	precomputer := NewDirectionPrecomputer(client.Queries, client.DB)
	require.NoError(t, precomputer.PrecomputeAllDirections(ctx))

	for stopID, want := range map[string]string{
		"S1": "N", // column, not the shape's E
		"S2": "E", // no column value: from the shape
		"S3": "W", // a bearing in degrees
		"S4": "S", // case-insensitive
	} {
		stop, err := client.Queries.GetStop(ctx, stopID)
		require.NoError(t, err)
		assert.Equal(t, sql.NullString{String: want, Valid: true}, stop.Direction, stopID)
	}

	// No shape direction either, so these stay NULL rather than "Inbound" or "Inf".
	for _, stopID := range []string{"S5", "S6"} {
		stop, err := client.Queries.GetStop(ctx, stopID)
		require.NoError(t, err)
		assert.False(t, stop.Direction.Valid, stopID)
	}
}
