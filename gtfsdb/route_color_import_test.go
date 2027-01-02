package gtfsdb

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/internal/appconf"
)

// createGTFSWithRouteColors builds a minimal GTFS feed with two routes.
// ROUTE_BAD uses the provided route_color and route_text_color values
// verbatim, allowing tests to exercise Maglev's color normalization and
// validation. ROUTE_OK provides a valid color pair as a control.
func createGTFSWithRouteColors(t *testing.T, color, textColor string) []byte {
	t.Helper()

	routesCSV := `route_id,agency_id,route_short_name,route_long_name,route_type,route_color,route_text_color
ROUTE_BAD,TEST_AGENCY,1,Bad Color,3,` + color + `,` + textColor + `
ROUTE_OK,TEST_AGENCY,2,Good Color,3,E31837,000000
`
	return createGTFSWithRoutesCSV(t, routesCSV)
}

// createGTFSWithRoutesCSV builds a minimal GTFS feed using the supplied
// routes.txt contents and common supporting files.
func createGTFSWithRoutesCSV(t *testing.T, routesCSV string) []byte {
	t.Helper()

	return writeGTFSZip(t, map[string]string{
		"agency.txt": `agency_id,agency_name,agency_url,agency_timezone
TEST_AGENCY,Test Transit,https://test.com,America/Los_Angeles
`,
		"routes.txt": routesCSV,
		"stops.txt": `stop_id,stop_name,stop_lat,stop_lon
STOP1,First Stop,40.7128,-74.0060
STOP2,Second Stop,40.7580,-73.9855
`,
		"calendar.txt": `service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date
WEEKDAY,1,1,1,1,1,0,0,20250101,20251231
`,
		"trips.txt": `route_id,service_id,trip_id,trip_headsign
ROUTE_BAD,WEEKDAY,TRIP1,Downtown
ROUTE_OK,WEEKDAY,TRIP2,Uptown
`,
		"stop_times.txt": `trip_id,arrival_time,departure_time,stop_id,stop_sequence
TRIP1,08:00:00,08:00:00,STOP1,1
TRIP1,08:15:00,08:15:00,STOP2,2
TRIP2,09:00:00,09:00:00,STOP2,1
TRIP2,09:15:00,09:15:00,STOP1,2
`,
	})
}

// importFeedWithRouteColors imports a feed whose ROUTE_BAD row carries the given
// colors and returns the stored routes.
func importFeedWithRouteColors(t *testing.T, color, textColor string) (Route, Route) {
	t.Helper()
	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	parsed, err := ParseGtfsData(createGTFSWithRouteColors(t, color, textColor), "test-route-colors")
	require.NoError(t, err)

	_, err = client.StoreGtfsData(context.Background(), parsed)
	require.NoError(t, err, "a cosmetic color must not abort the import")

	bad, err := client.Queries.GetRoute(context.Background(), "ROUTE_BAD")
	require.NoError(t, err)
	good, err := client.Queries.GetRoute(context.Background(), "ROUTE_OK")
	require.NoError(t, err)

	trips, err := client.Queries.ListTrips(context.Background())
	require.NoError(t, err)
	require.Len(t, trips, 2, "the rest of the feed survives alongside the dropped colors")

	return bad, good
}

// TestImportKeepsFeedWithUnstorableRouteColors verifies that invalid route
// colors do not abort the feed import. The routes table accepts NULL or
// six-character colors, so Maglev normalizes valid values and stores
// malformed non-empty values as NULL.
//
// Surrounding whitespace and one leading '#' are removed before validation.
// Values that remain empty are treated as absent, while other values must
// contain exactly six hexadecimal digits.
func TestImportKeepsFeedWithUnstorableRouteColors(t *testing.T) {
	cases := []struct {
		name      string
		color     string
		textColor string
		wantColor string
		wantText  string
	}{
		{"leading hash", "#E31837", "#FFFFFF", "E31837", "FFFFFF"},
		{"surrounding whitespace", " E31837 ", " FFFFFF ", "E31837", "FFFFFF"},
		{"whitespace around the hash", " #E31837\t", " #FFFFFF ", "E31837", "FFFFFF"},
		// One leading '#' is removed, not two.
		{"two leading hashes", "##E31837", "##FFFFFF", "", ""},
		// A lone '#' holds something once trimmed, so it is a bad value rather
		// than an absent one; TestImportReportsALoneHashButNotAWhitespaceCell
		// checks that it is reported.
		{"lone hash", "#", "#", "", ""},
		// Still not six hex digits once the trim and the strip are done.
		{"three characters", "F00", "000", "", ""},
		{"seven characters", "E318370", "0000000", "", ""},
		// Six bytes that are not six characters: the byte-length check this fix
		// started with would have let both of these through to the CHECK.
		{"six bytes of e acute", "\u00e9\u00e9\u00e9", "\u00e9\u00e9\u00e9", "", ""},
		{"six bytes of euro sign", "\u20ac\u20ac", "\u20ac\u20ac", "", ""},
		{"six characters that are not hex", "GGGGGG", "zzzzzz", "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad, good := importFeedWithRouteColors(t, tc.color, tc.textColor)

			if tc.wantColor == "" {
				require.False(t, bad.Color.Valid, "an unusable route_color is stored as NULL")
			} else {
				require.True(t, bad.Color.Valid, "a usable route_color is stored")
				require.Equal(t, tc.wantColor, bad.Color.String)
			}

			if tc.wantText == "" {
				require.False(t, bad.TextColor.Valid, "an unusable route_text_color is stored as NULL")
			} else {
				require.True(t, bad.TextColor.Valid, "a usable route_text_color is stored")
				require.Equal(t, tc.wantText, bad.TextColor.String)
			}

			require.Equal(t, "E31837", good.Color.String, "a six-digit hex color is kept")
			require.Equal(t, "000000", good.TextColor.String, "a six-digit hex text color is kept")
		})
	}
}

// TestImportKeepsOneRouteColorWhenTheOtherIsUnstorable checks that each field is
// handled on its own: a bad color must not take a valid text color with it, and
// the other way round.
func TestImportKeepsOneRouteColorWhenTheOtherIsUnstorable(t *testing.T) {
	t.Run("bad color, good text color", func(t *testing.T) {
		bad, _ := importFeedWithRouteColors(t, "F00", "FFFFFF")
		require.False(t, bad.Color.Valid)
		require.True(t, bad.TextColor.Valid)
		require.Equal(t, "FFFFFF", bad.TextColor.String)
	})

	t.Run("good color, bad text color", func(t *testing.T) {
		bad, _ := importFeedWithRouteColors(t, "E31837", "000")
		require.True(t, bad.Color.Valid)
		require.Equal(t, "E31837", bad.Color.String)
		require.False(t, bad.TextColor.Valid)
	})
}

// TestImportKeepsLowercaseHexRouteColors guards against the stricter rule
// rejecting colors the schema and the spec both allow.
func TestImportKeepsLowercaseHexRouteColors(t *testing.T) {
	bad, _ := importFeedWithRouteColors(t, "e31837", "00ff00")
	require.True(t, bad.Color.Valid)
	require.Equal(t, "e31837", bad.Color.String)
	require.True(t, bad.TextColor.Valid)
	require.Equal(t, "00ff00", bad.TextColor.String)
}

// TestImportLogsWarningForUnstorableRouteColors checks the warning from an
// actual import rather than from droppedRouteColors.log called directly: the
// import has to reach the point where it logs, with the count and the routes
// the values came from.
func TestImportLogsWarningForUnstorableRouteColors(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	bad, _ := importFeedWithRouteColors(t, "F00", "000")
	require.False(t, bad.Color.Valid)
	require.False(t, bad.TextColor.Valid)

	out := buf.String()
	require.Contains(t, out, "stored NULL for route colors that are not six hex digits")
	require.Contains(t, out, "values=2")
	require.Contains(t, out, "ROUTE_BAD route_color=")
	require.Contains(t, out, "ROUTE_BAD route_text_color=")
}

// TestImportReportsALoneHashButNotAWhitespaceCell pins the line between a value
// that is absent and a value that is unusable. A cell that is empty once
// trimmed is absent, the same as an empty cell, and is not reported. A cell
// that still holds something after the trim, such as a lone '#', is unusable
// and is reported with the others.
func TestImportReportsALoneHashButNotAWhitespaceCell(t *testing.T) {
	cases := []struct {
		name       string
		color      string
		textColor  string
		wantColor  string
		wantText   string
		wantLogged bool
	}{
		// Raw route colors are preserved by go-gtfs so Maglev can apply
		// its existing normalization. Whitespace-only values become NULL,
		// while a lone '#' remains invalid and is reported.
		{
			name:       "lone hash next to a whitespace-only cell",
			color:      "#",
			textColor:  " ",
			wantColor:  "",
			wantText:   "",
			wantLogged: true,
		},
		{
			name:      "whitespace-only cells",
			color:     " ",
			textColor: "\t",
			wantColor: "",
			wantText:  "",
		},
		{
			name:      "empty cells",
			color:     "",
			textColor: "",
			wantColor: "",
			wantText:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			bad, _ := importFeedWithRouteColors(t, tc.color, tc.textColor)
			if tc.wantColor == "" {
				require.False(t, bad.Color.Valid)
			} else {
				require.True(t, bad.Color.Valid)
				require.Equal(t, tc.wantColor, bad.Color.String)
			}

			if tc.wantText == "" {
				require.False(t, bad.TextColor.Valid)
			} else {
				require.True(t, bad.TextColor.Valid)
				require.Equal(t, tc.wantText, bad.TextColor.String)
			}

			out := buf.String()
			if !tc.wantLogged {
				require.NotContains(t, out, "stored NULL for route colors")
				return
			}
			require.Contains(t, out, "stored NULL for route colors that are not six hex digits")
			require.Contains(t, out, "values=1", "only the lone hash is reported, not the whitespace-only cell")
			require.Contains(t, out, "ROUTE_BAD route_color=")
			require.NotContains(t, out, "ROUTE_BAD route_text_color=")
		})
	}
}

func TestImportKeepsMissingRouteColorColumnsAsNull(t *testing.T) {
	routesCSV := `route_id,agency_id,route_short_name,route_long_name,route_type
ROUTE_BAD,TEST_AGENCY,1,Bad Color,3
ROUTE_OK,TEST_AGENCY,2,Good Color,3
`

	client, err := NewClient(Config{DBPath: ":memory:", Env: appconf.Test})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	feed := createGTFSWithRoutesCSV(t, routesCSV)

	parsed, err := ParseGtfsData(feed, "test-missing-route-color-columns")
	require.NoError(t, err)

	_, err = client.StoreGtfsData(context.Background(), parsed)
	require.NoError(t, err)

	for _, routeID := range []string{"ROUTE_BAD", "ROUTE_OK"} {
		route, err := client.Queries.GetRoute(context.Background(), routeID)
		require.NoError(t, err)

		require.False(t, route.Color.Valid, "missing route_color column should produce NULL")
		require.False(t, route.TextColor.Valid, "missing route_text_color column should produce NULL")
	}
}
