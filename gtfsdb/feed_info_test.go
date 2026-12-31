package gtfsdb

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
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

// TestDatabaseMigration_FeedInfoTable checks that upgrading a version 6
// database creates feed_info. The upgrade clears file_hash, so the next
// startup re-imports the feed and fills the table.
func TestDatabaseMigration_FeedInfoTable(t *testing.T) {
	ctx := context.Background()
	client, err := NewClient(Config{DBPath: filepath.Join(t.TempDir(), "v6.db"), Env: appconf.Development})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// A version 6 database has the current schema without feed_info.
	_, err = client.DB.ExecContext(ctx, `
		DROP TABLE feed_info;
		INSERT INTO import_metadata (id, file_hash, import_time, file_source)
		VALUES (1, 'abc12345', 1000, 'https://example.com/gtfs.zip');
		PRAGMA user_version = 6;
	`)
	require.NoError(t, err)

	require.NoError(t, performDatabaseMigration(ctx, client.DB))

	var feedInfoTables int
	require.NoError(t, client.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'feed_info'`,
	).Scan(&feedInfoTables))
	assert.Equal(t, 1, feedInfoTables)

	var fileHash string
	require.NoError(t, client.DB.QueryRowContext(ctx,
		`SELECT file_hash FROM import_metadata WHERE id = 1`,
	).Scan(&fileHash))
	assert.Empty(t, fileHash, "a schema upgrade re-imports the feed")
}

func TestSkipIfImported_FeedIDChangeReimports(t *testing.T) {
	client := newTestClient(t)
	feed := feedWithFeedInfo(t, fullFeedInfo)
	storeFeed(t, client, feed, FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "metro"})

	skipped, err := client.SkipIfImported(t.Context(), FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "metro"})
	require.NoError(t, err)
	assert.True(t, skipped, "the same feed ID is already imported")

	skipped, err = client.SkipIfImported(t.Context(), FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "other"})
	require.NoError(t, err)
	assert.False(t, skipped, "a changed feed ID must not keep the old feed_info row")

	storeFeed(t, client, feed, FeedIdentity{Hash: smallFeedHash, Source: "source", FeedID: "other"})
	rows, err := client.Queries.ListFeedInfo(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "other", rows[0].FeedID)
}
