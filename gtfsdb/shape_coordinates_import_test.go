package gtfsdb

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A feed whose shapes.txt carries a point the shapes table cannot store must still import. The
// point is dropped, the way a stop without coordinates is, instead of aborting the batch insert
// and with it the whole static import.
func TestStoreGtfsDataSkipsShapePointsWithoutUsableCoordinates(t *testing.T) {
	badPoints := map[string]string{
		"NaN latitude":           "sh1,NaN,-122.4,2",
		"infinite latitude":      "sh1,+Inf,-122.4,2",
		"out-of-range latitude":  "sh1,95.0,-122.4,2",
		"NaN longitude":          "sh1,47.6,NaN,2",
		"out-of-range longitude": "sh1,47.6,185.0,2",
	}
	for name, badPoint := range badPoints {
		t.Run(name, func(t *testing.T) {
			feed := zipFiles(t, map[string]string{
				"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
				"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
				"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n",
				"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
				"shapes.txt":     "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nsh1,47.6,-122.3,1\n" + badPoint + "\n",
				"trips.txt":      "route_id,service_id,trip_id,shape_id\nr,s,t1,sh1\n",
				"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
			})
			data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("a", 64), Source: "source"})
			require.NoError(t, err)

			client := newTestClient(t)
			_, err = client.StoreGtfsData(t.Context(), data)
			require.NoError(t, err, "the feed still imports")

			var stored int
			require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM shapes`).Scan(&stored))
			assert.Equal(t, 1, stored, "only the usable point is stored")

			var lat, lon float64
			require.NoError(t, client.DB.QueryRow(`SELECT lat, lon FROM shapes`).Scan(&lat, &lon))
			assert.InDelta(t, 47.6, lat, 1e-9)
			assert.InDelta(t, -122.3, lon, 1e-9)
		})
	}
}

// A shape whose points are all usable keeps every one of them.
func TestStoreGtfsDataKeepsUsableShapePoints(t *testing.T) {
	feed := zipFiles(t, map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"shapes.txt":     "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\nsh1,47.6,-122.3,1\nsh1,47.65,-122.35,2\n",
		"trips.txt":      "route_id,service_id,trip_id,shape_id\nr,s,t1,sh1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	})
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("b", 64), Source: "source"})
	require.NoError(t, err)

	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	require.NoError(t, err)

	var stored int
	require.NoError(t, client.DB.QueryRow(`SELECT count(*) FROM shapes`).Scan(&stored))
	assert.Equal(t, 2, stored)
}

// A feed whose shapes lose points says so once, with a count, instead of importing with every
// shape empty and nothing in the logs.
func TestStoreGtfsDataLogsSkippedShapePoints(t *testing.T) {
	feed := zipFiles(t, map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"shapes.txt":     "shape_id,shape_pt_lat,shape_pt_lon,shape_pt_sequence\n" + "sh1,47.6,-122.3,1\nsh1,47.6,185.0,2\nsh1,95.0,-122.4,3\n",
		"trips.txt":      "route_id,service_id,trip_id,shape_id\nr,s,t1,sh1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st2,2\n",
	})
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("e", 64), Source: "source"})
	require.NoError(t, err)

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	client := newTestClient(t)
	_, err = client.StoreGtfsData(t.Context(), data)
	slog.SetDefault(previousLogger)
	require.NoError(t, err)

	assert.Contains(t, logs.String(), "skipping shape points with unusable coordinates")
	assert.Contains(t, logs.String(), "shape_points=2")
}

// A stop whose coordinates the stops table cannot store is skipped the way a coordinate-less stop
// is, so an out-of-range value no longer aborts the import.
func TestStoreGtfsDataSkipsStopsWithUnstorableCoordinates(t *testing.T) {
	badStops := map[string]string{
		"NaN latitude":           "st2,Two,NaN,-122.4",
		"out-of-range latitude":  "st2,Two,95.0,-122.4",
		"out-of-range longitude": "st2,Two,47.7,185.0",
	}
	for name, badStop := range badStops {
		t.Run(name, func(t *testing.T) {
			feed := zipFiles(t, map[string]string{
				"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
				"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
				"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,0,0,20240101,20251231\n",
				"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst3,Three,47.8,-122.5\n" + badStop + "\n",
				"trips.txt":      "route_id,service_id,trip_id\nr,s,t1\n",
				"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,08:00:00,08:00:00,st1,1\nt1,08:10:00,08:10:00,st3,2\nt1,08:20:00,08:20:00,st2,3\n",
			})
			data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("f", 64), Source: "source"})
			require.NoError(t, err)

			client := newTestClient(t)
			_, err = client.StoreGtfsData(t.Context(), data)
			require.NoError(t, err, "the feed still imports")

			var ids []string
			rows, err := client.DB.Query(`SELECT id FROM stops ORDER BY id`)
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				require.NoError(t, rows.Scan(&id))
				ids = append(ids, id)
			}
			assert.Equal(t, []string{"st1", "st3"}, ids)
		})
	}
}
