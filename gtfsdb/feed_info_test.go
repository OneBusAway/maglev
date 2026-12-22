package gtfsdb

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/nulls"
)

const fullFeedInfo = "feed_publisher_name,feed_publisher_url,feed_lang,default_lang,feed_start_date,feed_end_date,feed_version,feed_contact_email,feed_contact_url\n" +
	"Metro,https://metro.example,en,fr,20240101,20251231,v7,ops@metro.example,https://metro.example/contact\n"

// feedWithFeedInfo builds a one-trip feed, with feed_info.txt holding
// feedInfo unless it is empty.
func feedWithFeedInfo(t *testing.T, feedInfo string) []byte {
	t.Helper()
	files := map[string]string{
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt": "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"t1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	}
	if feedInfo != "" {
		files["feed_info.txt"] = feedInfo
	}
	return smallFeed(t, files)
}

// storeFeed parses feed under identity and stores it in client.
func storeFeed(t *testing.T, client *Client, feed []byte, identity FeedIdentity) {
	t.Helper()
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), identity)
	require.NoError(t, err)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)
}

func TestStoreGtfsData_FeedInfo(t *testing.T) {
	tests := []struct {
		name     string
		feedInfo string
		want     []FeedInfo
	}{
		{
			name:     "every field is stored under the configured feed ID",
			feedInfo: fullFeedInfo,
			want: []FeedInfo{{
				FeedID:        "metro",
				PublisherName: "Metro",
				PublisherUrl:  "https://metro.example",
				Lang:          "en",
				DefaultLang:   nulls.String("fr"),
				StartDate:     nulls.String("20240101"),
				EndDate:       nulls.String("20251231"),
				Version:       nulls.String("v7"),
				ContactEmail:  nulls.String("ops@metro.example"),
				ContactUrl:    nulls.String("https://metro.example/contact"),
			}},
		},
		{
			name:     "omitted optional fields are stored as NULL",
			feedInfo: "feed_publisher_name,feed_publisher_url,feed_lang\nMetro,https://metro.example,en\n",
			want: []FeedInfo{{
				FeedID:        "metro",
				PublisherName: "Metro",
				PublisherUrl:  "https://metro.example",
				Lang:          "en",
			}},
		},
		{
			name: "a feed without feed_info.txt stores no row",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t)
			identity := FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "metro"}

			storeFeed(t, client, feedWithFeedInfo(t, tt.feedInfo), identity)

			rows, err := client.Queries.ListFeedInfo(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.want, rows)
		})
	}
}

func TestStoreGtfsData_ReimportReplacesFeedInfo(t *testing.T) {
	client := newTestClient(t)
	storeFeed(t, client, feedWithFeedInfo(t, fullFeedInfo),
		FeedIdentity{Hash: "first-feed-hash", Source: "source", FeedID: "metro"})

	storeFeed(t, client, feedWithFeedInfo(t, ""),
		FeedIdentity{Hash: "second-feed-hash", Source: "source", FeedID: "metro"})

	rows, err := client.Queries.ListFeedInfo(t.Context())
	require.NoError(t, err)
	assert.Empty(t, rows, "a reimport must not keep the previous feed's feed_info")
}

func TestStoreGtfsData_FeedInfoMakesTableCountsWork(t *testing.T) {
	client := newTestClient(t)
	storeFeed(t, client, feedWithFeedInfo(t, fullFeedInfo),
		FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "metro"})

	counts, err := client.TableCounts()
	require.NoError(t, err)
	assert.Equal(t, 1, counts["feed_info"])
}

// TestDatabaseMigration_FeedInfoInvalidatesImportSource checks that an
// existing database gaining the feed_info table re-imports its feed on the
// next startup, so the table is filled without waiting for the feed to change.
func TestDatabaseMigration_FeedInfoInvalidatesImportSource(t *testing.T) {
	const source = "https://example.com/gtfs.zip"
	tests := []struct {
		name           string
		hasFeedInfo    bool
		wantFileSource string
	}{
		{name: "new feed_info table forces a re-import", wantFileSource: ""},
		{name: "existing feed_info table keeps the import", hasFeedInfo: true, wantFileSource: source},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "v2.db"))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			_, err = db.ExecContext(ctx, `
				CREATE TABLE import_metadata (
					id INTEGER PRIMARY KEY CHECK (id = 1),
					file_hash TEXT NOT NULL,
					import_time INTEGER NOT NULL,
					file_source TEXT NOT NULL,
					feed_expires_at INTEGER
				) STRICT;
				INSERT INTO import_metadata (id, file_hash, import_time, file_source)
				VALUES (1, 'abc12345', 1000, '`+source+`');
				PRAGMA user_version = 2;
			`)
			require.NoError(t, err)
			if tt.hasFeedInfo {
				_, err = db.ExecContext(ctx, `CREATE TABLE feed_info (feed_id TEXT NOT NULL PRIMARY KEY)`)
				require.NoError(t, err)
			}

			require.NoError(t, performDatabaseMigration(ctx, db))

			var fileHash, fileSource string
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT file_hash, file_source FROM import_metadata WHERE id = 1`,
			).Scan(&fileHash, &fileSource))
			assert.Equal(t, "abc12345", fileHash, "migration should preserve file_hash")
			assert.Equal(t, tt.wantFileSource, fileSource)

			var feedInfoTables int
			require.NoError(t, db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'feed_info'`,
			).Scan(&feedInfoTables))
			assert.Equal(t, 1, feedInfoTables)
		})
	}
}
