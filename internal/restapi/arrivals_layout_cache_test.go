package restapi

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/internal/clock"
)

// RABA block 1 runs weekday trips on one service ID and Saturday trips on
// another, so its layout depends on the date's active service IDs.
const (
	rabaBlock1WeekdayTrip  = "84f4520e-88b6-4ee6-8975-856799bc1359"
	rabaBlock1SaturdayTrip = "35d76dbd-c57e-4071-9312-2cd24a88c323"
)

var (
	rabaMonday   = time.Date(2024, 11, 4, 0, 0, 0, 0, time.UTC)
	rabaTuesday  = time.Date(2024, 11, 5, 0, 0, 0, 0, time.UTC)
	rabaSaturday = time.Date(2024, 11, 9, 0, 0, 0, 0, time.UTC)
)

// TestArrivalsForStopReadsBlockLayoutsOncePerImport checks that block
// snapshots take their layouts from the cache: a second request for the same
// stop reads no block stop times or stop coordinates.
func TestArrivalsForStopReadsBlockLayoutsOncePerImport(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	counter := swapInQueryCounter(t, api)
	mux := http.NewServeMux()
	api.SetRoutes(mux)

	serveArrivals(t, mux, arrivalsForStopWideWindowURL())
	coldStopTimes := counter.countOf("GetBlockStopTimesForTripIDs")
	coldStops := counter.countOf("GetStopsByIDs")
	require.Positive(t, coldStopTimes, "the first request should lay out the blocks")

	serveArrivals(t, mux, arrivalsForStopWideWindowURL())
	assert.Equal(t, coldStopTimes, counter.countOf("GetBlockStopTimesForTripIDs"))
	const stopReferenceReads = 1 // loadStopReferenceData, once per response
	assert.Equal(t, coldStops+stopReferenceReads, counter.countOf("GetStopsByIDs"))
}

// TestBlockLayoutForCachesOnlyCompleteBuilds checks that a layout built while
// a query failed is used once and built again by the next lookup.
func TestBlockLayoutForCachesOnlyCompleteBuilds(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()
	tripID := findTripWithBlockAndShape(t, api)

	for _, query := range blockSnapshotQueries {
		t.Run(query+" fails", func(t *testing.T) {
			counter := swapInQueryCounter(t, api)
			counter.failOn(query)
			api.blockLayoutFor(ctx, tripID, rabaServiceDate)
			require.Positive(t, counter.countOf(query), "the failing query should have run")
			assert.Zero(t, api.blockLayouts.stats().stopsHeld, "a degraded layout must not be cached")

			counter.failOn("")
			builds := counter.countOf("GetBlockStopTimesForTripIDs")
			api.blockLayoutFor(ctx, tripID, rabaServiceDate)
			assert.Greater(t, counter.countOf("GetBlockStopTimesForTripIDs"), builds, "the next lookup should build again")
			assert.Positive(t, api.blockLayouts.stats().stopsHeld, "the complete layout should be cached")
		})
	}
}

// TestBlockLayoutForKeysByActiveServiceIDs checks that dates running the same
// trips of a block share its layout and dates running other trips do not.
func TestBlockLayoutForKeysByActiveServiceIDs(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()

	monday := api.blockLayoutFor(ctx, rabaBlock1WeekdayTrip, rabaMonday)
	tuesday := api.blockLayoutFor(ctx, rabaBlock1WeekdayTrip, rabaTuesday)
	saturday := api.blockLayoutFor(ctx, rabaBlock1SaturdayTrip, rabaSaturday)

	assert.Same(t, monday, tuesday, "weekdays run the same trips")
	assert.NotSame(t, monday, saturday)
	_, ok := saturday.shiftFor(rabaBlock1WeekdayTrip)
	assert.False(t, ok, "the Saturday layout holds no weekday trip")
	_, ok = monday.shiftFor(rabaBlock1SaturdayTrip)
	assert.False(t, ok, "the weekday layout holds no Saturday trip")

	freshSaturday, complete := api.buildBlockLayout(ctx, rabaBlock1SaturdayTrip, rabaSaturday)
	require.True(t, complete)
	assert.Equal(t, freshSaturday, saturday)
}

// TestBlockLayoutForAfterReload checks that a changed import replaces cached
// layouts and an unchanged one keeps them.
func TestBlockLayoutForAfterReload(t *testing.T) {
	tests := []struct {
		name        string
		latitudeAdd float64
		wantChanged bool
	}{
		{name: "changed feed", latitudeAdd: 0.01, wantChanged: true},
		{name: "unchanged feed", wantChanged: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			feedPath := filepath.Join(t.TempDir(), "raba.zip")
			writeRabaWithShiftedStops(t, feedPath, 0)
			api := createTestApiWithFeed(t, feedPath)
			ctx := context.Background()
			before := api.blockLayoutFor(ctx, rabaBlock1WeekdayTrip, rabaMonday)

			if tt.wantChanged {
				writeRabaWithShiftedStops(t, feedPath, tt.latitudeAdd)
			}
			changed, err := api.GtfsManager.ReloadStatic(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.wantChanged, changed)
			after := api.blockLayoutFor(ctx, rabaBlock1WeekdayTrip, rabaMonday)

			if !tt.wantChanged {
				assert.Same(t, before, after)
				return
			}
			beforeStop, afterStop := before.shifts[0].stops[0], after.shifts[0].stops[0]
			require.NotNil(t, beforeStop.Location)
			require.NotNil(t, afterStop.Location)
			assert.InDelta(t, beforeStop.Location.Lat+tt.latitudeAdd, afterStop.Location.Lat, 1e-9,
				"the reloaded feed's stops are laid out")
		})
	}
}

// TestBlockLayoutForKeepsNoLayoutFromStaleMemo checks that a request whose
// read memo began before an import cannot cache a layout for the new import:
// its memoized block rows come from the old feed while its stop times come
// from the new one.
func TestBlockLayoutForKeepsNoLayoutFromStaleMemo(t *testing.T) {
	feedPath := filepath.Join(t.TempDir(), "raba.zip")
	writeRabaWithShiftedStops(t, feedPath, 0)
	api := createTestApiWithFeed(t, feedPath)
	ctx := context.Background()
	staleCtx := api.GtfsManager.GtfsDB.WithReadMemo(ctx)
	api.blockTripsForServiceDate(staleCtx, rabaBlock1WeekdayTrip, rabaMonday)

	writeRabaWithShiftedStops(t, feedPath, 0.01)
	changed, err := api.GtfsManager.ReloadStatic(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	api.blockLayoutFor(staleCtx, rabaBlock1WeekdayTrip, rabaMonday)
	api.blockLayoutFor(ctx, rabaBlock1WeekdayTrip, rabaMonday)

	assert.Equal(t, 2, api.blockLayouts.stats().misses, "a later request must lay the block out from the new import")
}

// TestArrivalsLeaveCachedLayoutsUnchanged checks that nothing on the arrivals
// path writes into the layouts it shares through the cache.
func TestArrivalsLeaveCachedLayoutsUnchanged(t *testing.T) {
	api := createTestApiWithClock(t, clock.NewMockClock(arrivalsTestClock))
	mux := http.NewServeMux()
	api.SetRoutes(mux)
	serviceDate := time.Date(arrivalsTestClock.Year(), arrivalsTestClock.Month(), arrivalsTestClock.Day(), 0, 0, 0, 0, arrivalsTestClock.Location())

	serveArrivals(t, mux, arrivalsForStopWideWindowURL())
	require.NotEmpty(t, api.blockLayouts.entries)

	for key, element := range api.blockLayouts.entries {
		cached := element.Value.(cachedBlockLayout).layout
		tripID := cached.shifts[0].trips[0].id
		layoutDate, ok := dateWithLayoutKey(api, tripID, key, serviceDate)
		require.True(t, ok, "block %s matches neither service date in the window", key.blockID)
		fresh, complete := api.buildBlockLayout(context.Background(), tripID, layoutDate)
		require.True(t, complete)
		assert.Equal(t, fresh, cached, "block %s changed while it was cached", key.blockID)
	}
}

// dateWithLayoutKey returns serviceDate or the day before, whichever lays
// tripID's block out under key: a 12-hour window reaches back into the
// previous service day.
func dateWithLayoutKey(api *RestAPI, tripID string, key blockLayoutKey, serviceDate time.Time) (time.Time, bool) {
	for _, date := range []time.Time{serviceDate, serviceDate.AddDate(0, 0, -1)} {
		if _, dateKey, _ := api.blockTripsForServiceDate(context.Background(), tripID, date); dateKey == key {
			return date, true
		}
	}
	return time.Time{}, false
}

// writeRabaWithShiftedStops copies the RABA feed to path with every stop moved
// north by latitudeAdd degrees.
func writeRabaWithShiftedStops(t *testing.T, path string, latitudeAdd float64) {
	t.Helper()
	source, err := zip.OpenReader(filepath.Join("../../testdata", "raba.zip"))
	require.NoError(t, err)
	defer source.Close()
	out, err := os.Create(path)
	require.NoError(t, err)
	defer out.Close()
	archive := zip.NewWriter(out)
	defer func() { require.NoError(t, archive.Close()) }()

	for _, file := range source.File {
		reader, err := file.Open()
		require.NoError(t, err)
		writer, err := archive.Create(file.Name)
		require.NoError(t, err)
		if file.Name == "stops.txt" {
			shiftStopLatitudes(t, reader, writer, latitudeAdd)
		} else {
			_, err = io.Copy(writer, reader)
			require.NoError(t, err)
		}
		require.NoError(t, reader.Close())
	}
}

func shiftStopLatitudes(t *testing.T, reader io.Reader, writer io.Writer, latitudeAdd float64) {
	t.Helper()
	rows, err := csv.NewReader(reader).ReadAll()
	require.NoError(t, err)
	latColumn := -1
	for i, name := range rows[0] {
		if name == "stop_lat" {
			latColumn = i
		}
	}
	require.GreaterOrEqual(t, latColumn, 0)
	for _, row := range rows[1:] {
		if row[latColumn] == "" {
			continue
		}
		lat, err := strconv.ParseFloat(row[latColumn], 64)
		require.NoError(t, err)
		row[latColumn] = strconv.FormatFloat(lat+latitudeAdd, 'f', -1, 64)
	}
	require.NoError(t, csv.NewWriter(writer).WriteAll(rows))
}
