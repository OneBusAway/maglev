package restapi

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"maglev.onebusaway.org/gtfsdb"
)

// layoutTestTrip is a block trip with one stop time per stop ID, running from
// first to last seconds after midnight.
func layoutTestTrip(id string, first, last int64, stopIDs ...string) blockTripData {
	trip := shiftTrip(id, first, last)
	for i, stopID := range stopIDs {
		trip.stopTimes = append(trip.stopTimes, gtfsdb.GetBlockStopTimesForTripIDsRow{
			TripID:        id,
			StopID:        stopID,
			StopSequence:  int64(i + 1),
			ArrivalTime:   (first + int64(i)*60) * int64(time.Second),
			DepartureTime: (first + int64(i)*60) * int64(time.Second),
		})
	}
	return trip
}

func TestSplitShiftsMatchesKeepShiftContainingTrip(t *testing.T) {
	tests := []struct {
		name       string
		trips      []blockTripData
		wantShifts [][]string
	}{
		{name: "no trips", trips: nil, wantShifts: nil},
		{
			name:       "one shift",
			trips:      []blockTripData{shiftTrip("A", 0, 100), shiftTrip("B", 100, 200), shiftTrip("C", 300, 400)},
			wantShifts: [][]string{{"A", "B", "C"}},
		},
		{
			name:       "overlap starts a new shift",
			trips:      []blockTripData{shiftTrip("A", 0, 100), shiftTrip("B", 50, 200), shiftTrip("C", 250, 400)},
			wantShifts: [][]string{{"A"}, {"B", "C"}},
		},
		{
			name: "every trip overlaps",
			trips: []blockTripData{
				shiftTrip("A", 0, 100), shiftTrip("B", 10, 110), shiftTrip("C", 20, 120),
			},
			wantShifts: [][]string{{"A"}, {"B"}, {"C"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotShifts [][]string
			for _, shift := range splitShifts(tt.trips) {
				gotShifts = append(gotShifts, shiftIDs(shift))
				for _, trip := range shift {
					assert.Equal(t, shiftIDs(keepShiftContainingTrip(tt.trips, trip.id)), shiftIDs(shift),
						"trip %s", trip.id)
				}
			}
			assert.Equal(t, tt.wantShifts, gotShifts)
		})
	}
}

// TestBlockLayoutShiftFor checks that each trip gets its own shift's stops,
// offsets and trip IDs only.
func TestBlockLayoutShiftFor(t *testing.T) {
	trips := []blockTripData{
		layoutTestTrip("A", 0, 120, "s1", "s2", "s3"),
		layoutTestTrip("B", 60, 120, "s4", "s5"),
		layoutTestTrip("C", 600, 660, "s6", "s7"),
	}
	layout := layoutBlock(trips, nil)
	require.Len(t, layout.shifts, 2)

	tests := []struct {
		tripID      string
		wantTripIDs []string
		wantStopIDs []string
	}{
		{tripID: "A", wantTripIDs: []string{"A"}, wantStopIDs: []string{"s1", "s2", "s3"}},
		{tripID: "B", wantTripIDs: []string{"B", "C"}, wantStopIDs: []string{"s4", "s5", "s6", "s7"}},
		{tripID: "C", wantTripIDs: []string{"B", "C"}, wantStopIDs: []string{"s4", "s5", "s6", "s7"}},
	}
	for _, tt := range tests {
		t.Run(tt.tripID, func(t *testing.T) {
			shift, ok := layout.shiftFor(tt.tripID)
			require.True(t, ok)
			var stopIDs []string
			for i, stop := range shift.stops {
				stopIDs = append(stopIDs, stop.StopID)
				assert.Equal(t, i, stop.BlockSequence, "block sequence restarts in each shift")
				assert.Equal(t, i, shift.stopIndex[scheduledStopKey{TripID: stop.TripID, StopSequenceInTrip: stop.StopSequenceInTrip}])
			}
			assert.Equal(t, tt.wantStopIDs, stopIDs)
			assert.Equal(t, tt.wantTripIDs, slices.Sorted(maps.Keys(shift.tripIDs)))
			assert.Len(t, shift.tripOffsets, len(tt.wantTripIDs))
		})
	}

	_, ok := layout.shiftFor("not-in-block")
	assert.False(t, ok)
}

func TestBuildBlockLayoutCompleteness(t *testing.T) {
	api := createTestApi(t)
	ctx := context.Background()
	tripID := findTripWithBlockAndShape(t, api)

	t.Run("every query succeeds", func(t *testing.T) {
		swapInQueryCounter(t, api)
		layout, complete := api.buildBlockLayout(ctx, tripID, rabaServiceDate)
		assert.True(t, complete)
		_, ok := layout.shiftFor(tripID)
		assert.True(t, ok)
	})

	t.Run("trip not in the feed", func(t *testing.T) {
		swapInQueryCounter(t, api)
		layout, complete := api.buildBlockLayout(ctx, "trip-does-not-exist", rabaServiceDate)
		assert.True(t, complete, "a missing trip is the same on every build")
		_, ok := layout.shiftFor("trip-does-not-exist")
		assert.False(t, ok)
	})

	for _, query := range blockSnapshotQueries {
		t.Run(query+" fails", func(t *testing.T) {
			counter := swapInQueryCounter(t, api)
			counter.failOn(query)
			_, complete := api.buildBlockLayout(ctx, tripID, rabaServiceDate)
			assert.False(t, complete)
			assert.Positive(t, counter.countOf(query), "the failing query should have run")
		})
	}
}

// TestSnapshotFromLayoutLeavesLayoutUnchanged checks that taking snapshots
// writes nothing into the layout, so one layout can serve many snapshots.
func TestSnapshotFromLayoutLeavesLayoutUnchanged(t *testing.T) {
	api := createTestApi(t)
	tripID := findTripWithBlockAndShape(t, api)
	layout, complete := api.buildBlockLayout(context.Background(), tripID, rabaServiceDate)
	require.True(t, complete)
	shift, ok := layout.shiftFor(tripID)
	require.True(t, ok)

	wantStops := slices.Clone(shift.stops)
	wantStopIndex := maps.Clone(shift.stopIndex)
	wantTripIDs := maps.Clone(shift.tripIDs)
	wantTrips := slices.Clone(shift.trips)
	wantOffsets := slices.Clone(shift.tripOffsets)

	for _, hour := range []time.Duration{6, 12, 23} {
		snap := snapshotFromLayout(shift, rabaServiceDate.Add(hour*time.Hour), rabaServiceDate)
		require.NotNil(t, snap)
	}

	assert.Equal(t, wantStops, shift.stops)
	assert.Equal(t, wantStopIndex, shift.stopIndex)
	assert.Equal(t, wantTripIDs, shift.tripIDs)
	assert.Equal(t, wantTrips, shift.trips)
	assert.Equal(t, wantOffsets, shift.tripOffsets)
}

// TestBuildBlockLayoutHoldsNoSpareMemory checks that a layout, which the
// layout cache keeps for a whole import, holds its stops in exact-size slices
// and stores each stop ID once rather than once per stop time.
func TestBuildBlockLayoutHoldsNoSpareMemory(t *testing.T) {
	api := createTestApi(t)
	layout, complete := api.buildBlockLayout(context.Background(), rabaBlock1WeekdayTrip, rabaMonday)
	require.True(t, complete)
	require.NotEmpty(t, layout.shifts)

	stopIDData := map[string]*byte{}
	repeated := 0
	for _, shift := range layout.shifts {
		assert.Equal(t, len(shift.stops), cap(shift.stops))
		for _, stop := range shift.stops {
			data := unsafe.StringData(stop.StopID)
			if first, seen := stopIDData[stop.StopID]; seen {
				repeated++
				assert.Same(t, first, data, "stop %s holds its own copy of the ID", stop.StopID)
				continue
			}
			stopIDData[stop.StopID] = data
		}
	}
	require.Positive(t, repeated, "the block should visit some stop more than once")
}
