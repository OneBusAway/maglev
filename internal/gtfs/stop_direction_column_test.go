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
// The shape alone gives S1-S4 E, E, NE and N (see
// TestPrecomputeDirections_StopDistancePlaceholders).
func TestPrecomputeDirections_StopsTxtDirectionColumn(t *testing.T) {
	feed := replaceZipFile(t, buildDirectionFeed(t, []string{"0", "500", "1000", "1500"}, increasingDirectionShape), "stops.txt",
		"stop_id,stop_name,stop_lat,stop_lon,direction\n"+
			"S1,One,40.000,-122.000,North\n"+
			"S2,Two,40.000,-121.990,\n"+
			"S3,Three,40.010,-121.980,270\n"+
			"S4,Four,40.020,-121.980,south\n")
	client := directionTestClient(t, feed)
	ctx := context.Background()

	// The import stores the column as written; an empty value stays NULL.
	stored, err := client.Queries.GetStop(ctx, "S1")
	require.NoError(t, err)
	assert.Equal(t, sql.NullString{String: "North", Valid: true}, stored.Direction)
	stored, err = client.Queries.GetStop(ctx, "S2")
	require.NoError(t, err)
	assert.False(t, stored.Direction.Valid)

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
}
