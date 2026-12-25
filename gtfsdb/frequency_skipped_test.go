package gtfsdb

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
)

// A frequency row the frequencies table cannot store must not vanish without a
// word: the import keeps the rows it can store, skips the others, and says which
// ones it skipped and why.
func TestFrequencyRowTheTableCannotStoreIsReported(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	files := map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,1,1,20260101,20271231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,06:00:00,06:00:00,st1,1\nt1,06:20:00,06:20:00,st2,2\n",
		"frequencies.txt": "trip_id,start_time,end_time,headway_secs\n" +
			"t1,06:00:00,09:00:00,600\n",
	}

	feed := zipFiles(t, files)
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("9", 64), Source: "source"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	appendUnstorableFrequency(t, data)

	client := newTestClient(t)
	if _, err := client.StoreGtfsData(t.Context(), data); err != nil {
		t.Fatalf("import must keep the rows it can store instead of failing: %v", err)
	}

	var stored int
	if err := client.DB.QueryRow(`SELECT count(*) FROM frequencies`).Scan(&stored); err != nil {
		t.Fatalf("count frequencies: %v", err)
	}
	if stored != 1 {
		t.Fatalf("stored %d frequency rows, want only the storable one", stored)
	}

	out := logs.String()
	if !strings.Contains(out, "frequencies_skipped") {
		t.Fatalf("the import did not log that a frequency row was skipped; logs:\n%s", out)
	}
	if !strings.Contains(out, "headway_secs must be positive") {
		t.Fatalf("the skip was not explained; logs:\n%s", out)
	}
	if !strings.Contains(out, `"trip_id":"t1"`) {
		t.Fatalf("the skipped row was not identified by trip; logs:\n%s", out)
	}
}

// The count of skipped rows has to reach an operator running with the default
// log level, not only one who turned debug logging on.
func TestFrequencySkipSummaryIsVisibleAtDefaultLevel(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	files := map[string]string{
		"agency.txt":     "agency_id,agency_name,agency_url,agency_timezone\na,A,http://a,America/Los_Angeles\n",
		"routes.txt":     "route_id,agency_id,route_type\nr,a,3\n",
		"calendar.txt":   "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\ns,1,1,1,1,1,1,1,20260101,20271231\n",
		"stops.txt":      "stop_id,stop_name,stop_lat,stop_lon\nst1,One,47.6,-122.3\nst2,Two,47.7,-122.4\n",
		"trips.txt":      "route_id,service_id,trip_id\nr,s,t1\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\nt1,06:00:00,06:00:00,st1,1\nt1,06:20:00,06:20:00,st2,2\n",
		"frequencies.txt": "trip_id,start_time,end_time,headway_secs\n" +
			"t1,06:00:00,09:00:00,600\n",
	}

	feed := zipFiles(t, files)
	data, err := ParseGtfsStream(bytes.NewReader(feed), int64(len(feed)), FeedIdentity{Hash: strings.Repeat("7", 64), Source: "source"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	appendUnstorableFrequency(t, data)

	// Verify the test setup before importing.
	frequencyCount := 0
	for _, trip := range data.Static.Trips {
		frequencyCount += len(trip.Frequencies)
	}
	if frequencyCount != 2 {
		t.Fatalf("got %d frequencies after injection, want 2", frequencyCount)
	}

	client := newTestClient(t)
	if _, err := client.StoreGtfsData(t.Context(), data); err != nil {
		t.Fatalf("import: %v", err)
	}

	out := logs.String()
	if !strings.Contains(out, "skipped frequency rows the frequencies table cannot store") {
		t.Fatalf("the skipped-row count was not logged at warning level; logs:\n%s", out)
	}
	if !strings.Contains(out, `"count":1`) {
		t.Fatalf("the warning did not carry the count; logs:\n%s", out)
	}
}

// appendUnstorableFrequency adds an invalid frequency after parsing so the
// tests exercise Maglev's storage validation independently of go-gtfs parsing.
func appendUnstorableFrequency(t *testing.T, data *GtfsData) {
	t.Helper()

	for i := range data.Static.Trips {
		trip := &data.Static.Trips[i]
		if trip.ID != "t1" {
			continue
		}

		trip.Frequencies = append(trip.Frequencies, gtfs.Frequency{
			StartTime: 10 * time.Hour,
			EndTime:   12 * time.Hour,
			Headway:   0,
		})
		return
	}

	t.Fatal("trip t1 not found")
}
