package restapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parityTripTimes are the moments each trip's snapshot is pinned at, as
// offsets from the trip's first and last scheduled stop: before the trip,
// during it, at the layover after it and well after its block has ended.
var parityTripTimes = []struct {
	name        string
	fromLast    bool
	offsetInSec int64
}{
	{name: "before", offsetInSec: -30 * 60},
	{name: "during", offsetInSec: 10 * 60},
	{name: "layover", fromLast: true, offsetInSec: 60},
	{name: "after", fromLast: true, offsetInSec: 6 * 60 * 60},
}

// paritySnapshot is the part of a scheduledBlockSnapshot that can change a
// response. StopIndex is left out because it is derived from Stops, and the
// active trip's shape is reduced to its size.
type paritySnapshot struct {
	TripID             string
	At                 string
	Stops              []blockStopMetric
	NextStopIndex      int
	DistanceAlongBlock float64
	InRange            bool
	ActiveTripID       string
	ActiveShapePoints  int
	ActiveScheduled    float64
	ActiveTotal        float64
	ShiftTripIDs       []string
}

// TestParityBlockSnapshots pins the scheduled block snapshot of every RABA
// trip at four moments, as one digest per block. A change meant to keep the
// snapshot must leave block-snapshots.json untouched.
func TestParityBlockSnapshots(t *testing.T) {
	// A fresh import: the shared test DB also holds trips other tests add.
	api := createTestApiWithFeed(t, "../../testdata/raba.zip")
	ctx := context.Background()
	db := api.GtfsManager.GtfsDB.DB

	rowsByBlock := map[string][]string{}
	trips := queryStringRows(t, db, `SELECT t.id, COALESCE(t.block_id, ''),
		CAST(MIN(st.arrival_time) / 1000000000 AS TEXT), CAST(MAX(st.departure_time) / 1000000000 AS TEXT)
		FROM trips t JOIN stop_times st ON st.trip_id = t.id GROUP BY t.id ORDER BY t.id`)
	for _, trip := range trips {
		tripID, blockID := trip[0], trip[1]
		var firstSeconds, lastSeconds int64
		_, err := fmt.Sscan(trip[2], &firstSeconds)
		require.NoError(t, err)
		_, err = fmt.Sscan(trip[3], &lastSeconds)
		require.NoError(t, err)

		for _, moment := range parityTripTimes {
			seconds := firstSeconds + moment.offsetInSec
			if moment.fromLast {
				seconds = lastSeconds + moment.offsetInSec
			}
			currentTime := rabaServiceDate.Add(time.Duration(seconds) * time.Second)
			snap := api.computeScheduledBlockSnapshot(ctx, tripID, currentTime, rabaServiceDate)
			rowsByBlock[blockID] = append(rowsByBlock[blockID], paritySnapshotRow(t, tripID, moment.name, snap))
		}
	}

	rowsByBlock["degraded"] = degradedSnapshotRows(t, api)

	digests := map[string]tableDigest{}
	for blockID, rows := range rowsByBlock {
		sum := sha256.Sum256([]byte(strings.Join(rows, "\n")))
		digests["block "+blockID] = tableDigest{Rows: len(rows), SHA256: hex.EncodeToString(sum[:])}
	}
	if !assertParityGolden(t, "block-snapshots.json", digests, *updateParity) {
		dir := writeParityDumps(t, rowsByBlock)
		t.Logf("snapshot rows written to %s; run the same test on main and diff the two directories", dir)
	}
}

// blockSnapshotQueries are the queries a block snapshot reads. A failure in
// any of them degrades the snapshot instead of failing the request.
var blockSnapshotQueries = []string{
	"GetTrip",
	"GetTripsByBlockID",
	"GetActiveServiceIDsForDate",
	"GetBlockStopTimesForTripIDs",
	"GetShapePointsByIDs",
	"GetStopsByIDs",
}

// degradedSnapshotRows pins the snapshot of one block trip, mid-trip, with
// each of blockSnapshotQueries failing in turn.
func degradedSnapshotRows(t *testing.T, api *RestAPI) []string {
	t.Helper()
	tripID := findTripWithBlockAndShape(t, api)
	currentTime := rabaServiceDate.Add(12 * time.Hour)
	var rows []string
	for _, query := range blockSnapshotQueries {
		t.Run("degraded "+query, func(t *testing.T) {
			counter := swapInQueryCounter(t, api)
			counter.failOn(query)
			snap := api.computeScheduledBlockSnapshot(context.Background(), tripID, currentTime, rabaServiceDate)
			assert.Positive(t, counter.countOf(query), "the failing query should have run")
			rows = append(rows, paritySnapshotRow(t, tripID, query, snap))
		})
	}
	return rows
}

func paritySnapshotRow(t *testing.T, tripID, at string, snap *scheduledBlockSnapshot) string {
	t.Helper()
	row := paritySnapshot{TripID: tripID, At: at}
	if snap != nil {
		row.Stops = snap.Stops
		row.NextStopIndex = snap.NextStopIndex
		row.DistanceAlongBlock = snap.DistanceAlongBlock
		row.InRange = snap.InRange
		row.ActiveTripID = snap.ActiveTripID
		row.ActiveShapePoints = len(snap.ActiveTripShape)
		row.ActiveScheduled = snap.ActiveTripScheduledDistance
		row.ActiveTotal = snap.ActiveTripTotalDistance
		row.ShiftTripIDs = slices.Sorted(maps.Keys(snap.ShiftTripIDs))
	}
	encoded, err := json.Marshal(row)
	require.NoError(t, err)
	return string(encoded)
}
