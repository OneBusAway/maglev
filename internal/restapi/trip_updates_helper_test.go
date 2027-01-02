package restapi

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

// devDate is a placeholder service date for tests that don't exercise the
// Time-based deviation path. Trip IDs in these mocks don't exist in the
// static DB, so the absolute-time selection logic falls back to the
// pickFirstAvailableSTUDelay branch (first STU with a Delay, forward order).
var devDate = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
var devNow = devDate.Add(12 * time.Hour) // arbitrary currentTime

func TestGetScheduleDeviation_NoUpdates(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"no-such-trip"}, devDate, devNow)
	assert.Equal(t, 0, deviation)
	assert.False(t, hasData, "no trip updates should return hasData=false")
}

// TestGetScheduleDeviation_TripLevelDelayWins: per Java's applyTripUpdatesToRecord,
// a trip-level `delay` short-circuits the per-stop selection — it is the schedule
// deviation, no further processing.
func TestGetScheduleDeviation_TripLevelDelayWins(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	tripDelay := 30 * time.Second
	stopID := "stop-1"
	stopDelay := 90 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Delay: &stopDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-precedence-test", &tripDelay, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-precedence-test"}, devDate, devNow)
	assert.Equal(t, 30, deviation, "trip-level Delay wins immediately (Java's tripUpdateHasDelay short-circuit)")
	assert.True(t, hasData)
}

func TestGetScheduleDeviation_TripLevelDelayWithoutStopUpdates(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	delay := 90 * time.Second
	api.GtfsManager.MockAddTripUpdate("trip-delay-test", &delay, nil)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-delay-test"}, devDate, devNow)
	assert.Equal(t, 90, deviation)
	assert.True(t, hasData)
}

func TestGetScheduleDeviation_StopLevelArrivalDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-1"
	arrivalDelay := 60 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Delay: &arrivalDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-arrival-test", nil, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-arrival-test"}, devDate, devNow)
	assert.Equal(t, 60, deviation, "delay-only update with no DB schedule falls through to pickFirstAvailableSTUDelay")
	assert.True(t, hasData)
}

func TestGetScheduleDeviation_StopLevelDepartureDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-1"
	departureDelay := 120 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Departure: &gtfs.StopTimeEvent{Delay: &departureDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-departure-test", nil, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-departure-test"}, devDate, devNow)
	assert.Equal(t, 120, deviation)
	assert.True(t, hasData)
}

func TestGetScheduleDeviation_StopUpdateWithNoDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-1"
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-nodelay-test", nil, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-nodelay-test"}, devDate, devNow)
	assert.Equal(t, 0, deviation)
	assert.True(t, hasData, "Java still builds a record, with a zero deviation, from an update with no times")
}

func TestGetScheduleDeviation_ZeroDeviationIsDistinguishedFromNoData(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	zeroDelay := time.Duration(0)
	api.GtfsManager.MockAddTripUpdate("trip-zero-delay", &zeroDelay, nil)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-zero-delay"}, devDate, devNow)
	assert.Equal(t, 0, deviation)
	assert.True(t, hasData, "zero delay with trip update should still report hasData=true")

	deviation2, hasData2 := api.GetScheduleDeviationForBlock(context.Background(), []string{"nonexistent-trip"}, devDate, devNow)
	assert.Equal(t, 0, deviation2)
	assert.False(t, hasData2, "nonexistent trip should report hasData=false")
}

func TestGetScheduleDeviation_BlockNotActiveDiscardsBogusDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// 168260s = 46h44m20s — well over Java's 1-hour threshold.
	bogus := 168260 * time.Second
	api.GtfsManager.MockAddTripUpdate("trip-bogus-delay", &bogus, nil)

	deviation, hasData := api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-bogus-delay"}, devDate, devNow)
	assert.Equal(t, 0, deviation,
		"bogus publisher delay must not propagate")
	assert.False(t, hasData,
		"|delay| > 1 hour → discard VehicleLocationRecord (Java's blockNotActive); caller falls back to schedule-only")

	// And the symmetric negative case.
	negBogus := -3700 * time.Second
	api.GtfsManager.MockAddTripUpdate("trip-bogus-negative", &negBogus, nil)
	deviation, hasData = api.GetScheduleDeviationForBlock(context.Background(), []string{"trip-bogus-negative"}, devDate, devNow)
	assert.Equal(t, 0, deviation)
	assert.False(t, hasData, "negative delays beyond -1h must also be discarded")
}

// TestGetScheduleDeviation_BlockNotActiveDoesNotFallThroughToSTU regresses
// the bug where blockNotActive returning (0,false) caused the caller to
// fall through to pickClosestSTUDeviation, surfacing per-stop delays from
// a record Java would have discarded.
func TestGetScheduleDeviation_BlockNotActiveDoesNotFallThroughToSTU(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// Bogus trip-level delay alongside a sane per-STU delay: the STU path
	// must NOT recover the per-stop value when blockNotActive has fired.
	bogus := 41 * time.Hour
	stop := "stop-A"
	stuDelay := 130 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stop, Arrival: &gtfs.StopTimeEvent{Delay: &stuDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-bogus-with-stu", &bogus, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(
		context.Background(), []string{"trip-bogus-with-stu"}, devDate, devNow,
	)
	assert.Equal(t, 0, deviation,
		"blockNotActive must discard the entire record — not fall through to STU")
	assert.False(t, hasData,
		"hasData=false signals the caller to skip the deviation shift entirely")
}

// TestGetScheduleDeviation_FallbackPicksFreshestSTU covers the Tier-3
// fallback (pickFirstAvailableSTUDelay) — the path that fires when the
// static schedule for a trip isn't in the DB and Java's closest-in-time
// picker can't run. A bus is currently 10 min late at its next stop, mid
// stop is 5 min late, terminal has absorbed the delay to 0s (recovery
// time built into the last leg). The right answer is 600s (freshest,
// closest to now); the terminal-STU-first behavior returned 0s and made
// tripStatus report "on time" while the bus was 10 minutes late.
func TestGetScheduleDeviation_FallbackPicksFreshestSTU(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	nextStop, midStop, endStop := "stop-next", "stop-mid", "stop-terminal"
	nextDelay := 600 * time.Second
	midDelay := 300 * time.Second
	endDelay := 0 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &nextStop, Arrival: &gtfs.StopTimeEvent{Delay: &nextDelay}},
		{StopID: &midStop, Arrival: &gtfs.StopTimeEvent{Delay: &midDelay}},
		{StopID: &endStop, Arrival: &gtfs.StopTimeEvent{Delay: &endDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-recovery-time-fallback", nil, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(
		context.Background(), []string{"trip-recovery-time-fallback"}, devDate, devNow,
	)
	assert.True(t, hasData)
	assert.Equal(t, 600, deviation,
		"fallback must return the freshest (first) STU's delay, not the terminal's 0s")
}

// TestGetScheduleDeviation_FallbackForwardWalkAcrossBlockTrips confirms the
// walk crosses block-trip boundaries in forward order — the first STU with
// a delay wins, even if it's in the last of several block trips (unusual,
// but the previous reverse-walk would have picked a terminal STU regardless).
func TestGetScheduleDeviation_FallbackForwardWalkAcrossBlockTrips(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	firstTripStop := "first-stop"
	firstDelay := 42 * time.Second
	firstUpdates := []gtfs.StopTimeUpdate{
		{StopID: &firstTripStop, Arrival: &gtfs.StopTimeEvent{Delay: &firstDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-block-forward-first", nil, firstUpdates)

	secondTripStop := "second-stop"
	secondDelay := 999 * time.Second
	secondUpdates := []gtfs.StopTimeUpdate{
		{StopID: &secondTripStop, Arrival: &gtfs.StopTimeEvent{Delay: &secondDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-block-forward-second", nil, secondUpdates)

	deviation, hasData := api.GetScheduleDeviationForBlock(
		context.Background(),
		[]string{"trip-block-forward-first", "trip-block-forward-second"},
		devDate, devNow,
	)
	assert.True(t, hasData)
	assert.Equal(t, 42, deviation,
		"outer walk must be forward — first block trip's STU wins over later trips'")
}

// TestGetScheduleDeviation_FallbackSkipsSkippedSTUs confirms that the
// pickFirstAvailableSTUDelay fallback ignores SKIPPED stop time updates and
// does not return a skipped stop's delay as the schedule deviation.
func TestGetScheduleDeviation_FallbackSkipsSkippedSTUs(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	skippedStop := "stop-skipped"
	skippedDelay := 999 * time.Second
	servedStop := "stop-served"
	servedDelay := 60 * time.Second
	skippedSTU := gtfs.StopTimeUpdate{StopID: &skippedStop, Arrival: &gtfs.StopTimeEvent{Delay: &skippedDelay}}
	skippedSTU.ScheduleRelationship = gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED
	updates := []gtfs.StopTimeUpdate{
		skippedSTU,
		{StopID: &servedStop, Arrival: &gtfs.StopTimeEvent{Delay: &servedDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-fallback-skip-skipped", nil, updates)

	deviation, hasData := api.GetScheduleDeviationForBlock(
		context.Background(), []string{"trip-fallback-skip-skipped"}, devDate, devNow,
	)
	assert.True(t, hasData)
	assert.Equal(t, 60, deviation,
		"fallback must skip SKIPPED STUs and return the first served stop's delay")
}

func TestGetStopDelaysFromTripUpdates_NoUpdates(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	delays := api.GetStopDelaysFromTripUpdates("no-such-trip", nil)
	assert.Equal(t, 0, delays.Len())
}

func TestGetStopDelaysFromTripUpdates_WithArrivalDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-A"
	futureTime := devNow.Add(30 * time.Minute)
	arrivalDelay := 45 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Time: &futureTime, Delay: &arrivalDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-stop-delays-arrival", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-stop-delays-arrival", nil)
	assert.Equal(t, 1, delays.Len())
	assert.Equal(t, int64(45), delayFor(delays, "stop-A").ArrivalDelay)
	assert.Equal(t, int64(0), delayFor(delays, "stop-A").DepartureDelay)
}

func TestGetStopDelaysFromTripUpdates_WithDepartureDelay(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-B"
	futureTime := devNow.Add(30 * time.Minute)
	departureDelay := 75 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Departure: &gtfs.StopTimeEvent{Time: &futureTime, Delay: &departureDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-stop-delays-departure", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-stop-delays-departure", nil)
	assert.Equal(t, 1, delays.Len())
	assert.Equal(t, int64(0), delayFor(delays, "stop-B").ArrivalDelay)
	assert.Equal(t, int64(75), delayFor(delays, "stop-B").DepartureDelay)
}

func TestGetStopDelaysFromTripUpdates_SkipsStopWithNoStopIDOrSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	futureTime := devNow.Add(30 * time.Minute)
	arrivalDelay := 30 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: nil, Arrival: &gtfs.StopTimeEvent{Time: &futureTime, Delay: &arrivalDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-nil-stopid", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-nil-stopid", nil)
	assert.Equal(t, 0, delays.Len(), "stop updates with neither StopID nor StopSequence should be skipped")
}

func TestGetStopDelaysFromTripUpdates_IncludesStopWithZeroDelays(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-C"
	futureTime := devNow.Add(30 * time.Minute)
	zeroDelay := time.Duration(0)
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Time: &futureTime, Delay: &zeroDelay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-zero-delays", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-zero-delays", nil)
	assert.Equal(t, 1, delays.Len(), "stops with zero delays should be included")
	_, hasC := delays.For("stop-C", 0)
	assert.True(t, hasC)
	assert.Equal(t, int64(0), delayFor(delays, "stop-C").ArrivalDelay)
}

// TestGetScheduleDeviationForBlock_ClosestInTimeAgainstRealSchedule
// exercises the path that the other deviation tests can't: when the trip
// IS in the static DB, loadScheduled returns real arrival/departure
// seconds and the closest-in-time-against-scheduled branch fires
// (rather than the reverse-walk fallback). A "decoy" STU 9999 s late at
// a far-from-currentTime stop must NOT win against the nearer 17 s
// candidate.
func TestGetScheduleDeviationForBlock_ClosestInTimeAgainstRealSchedule(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
	require.NoError(t, err, "GetStopTimesForTrip failed for %s: a real DB error must not be masked as a benign skip", trip.ID)
	require.GreaterOrEqual(t, len(stopTimes), 3, "RABA fixture must have a trip with >= 3 stop_times")

	// nearStop ≈ at currentTime (~12h into the service day in our default
	// devNow); farStop is the trip's first stop (typically early morning).
	nearStop := stopTimes[len(stopTimes)/2].StopID
	farStop := stopTimes[0].StopID
	nearDelay := 17 * time.Second
	farDelay := 9999 * time.Second // intentionally absurd; must NOT win

	api.GtfsManager.MockAddTripUpdate(trip.ID, nil, []gtfs.StopTimeUpdate{
		{StopID: &farStop, Arrival: &gtfs.StopTimeEvent{Delay: &farDelay}},
		{StopID: &nearStop, Arrival: &gtfs.StopTimeEvent{Delay: &nearDelay}},
	})

	// Align currentTime to the near stop's scheduled arrival so delta=0
	// at that candidate.
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, loc)
	var nearScheduledSec int64
	for _, st := range stopTimes {
		if st.StopID == nearStop {
			nearScheduledSec = st.ArrivalTime / int64(time.Second)
		}
	}
	currentTime := serviceDate.Add(time.Duration(nearScheduledSec) * time.Second)

	dev, hasData := api.GetScheduleDeviationForBlock(ctx, []string{trip.ID}, serviceDate, currentTime)
	assert.True(t, hasData)
	assert.Equal(t, 17, dev,
		"closest-in-time STU must win; the absurd 9999s decoy at a far stop must not")
}

// TestGetScheduleDeviationForBlock_ClosestInTime_SkipsSkippedSTUs verifies
// that a SKIPPED stop time update is excluded from the closest-in-time
// picker even when its prediction is nearer to currentTime than a served
// stop's prediction. Without the guard in pickClosestSTUDeviation the
// SKIPPED stop's 0s deviation would win; with it, the served stop's 42s
// must win.
func TestGetScheduleDeviationForBlock_ClosestInTime_SkipsSkippedSTUs(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stopTimes), 2, "RABA fixture must have a trip with >= 2 stop_times")

	// nearStop is the middle stop of the trip; we align currentTime to its
	// scheduled arrival (delta=0) and mark it SKIPPED so it must be ignored.
	// farStop is the first stop, far from currentTime, served with a 42s delay.
	nearStop := stopTimes[len(stopTimes)/2].StopID
	farStop := stopTimes[0].StopID
	skippedDelay := 0 * time.Second
	servedDelay := 42 * time.Second

	skippedSTU := gtfs.StopTimeUpdate{
		StopID:  &nearStop,
		Arrival: &gtfs.StopTimeEvent{Delay: &skippedDelay},
	}
	skippedSTU.ScheduleRelationship = gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED

	api.GtfsManager.MockAddTripUpdate(trip.ID, nil, []gtfs.StopTimeUpdate{
		{StopID: &farStop, Arrival: &gtfs.StopTimeEvent{Delay: &servedDelay}},
		skippedSTU,
	})

	// Align currentTime to the skipped stop so delta=0 for the excluded update.
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	serviceDate := time.Date(2024, 11, 4, 0, 0, 0, 0, loc)
	var nearScheduledSec int64
	for _, st := range stopTimes {
		if st.StopID == nearStop {
			nearScheduledSec = st.ArrivalTime / int64(time.Second)
			break
		}
	}
	currentTime := serviceDate.Add(time.Duration(nearScheduledSec) * time.Second)

	dev, hasData := api.GetScheduleDeviationForBlock(ctx, []string{trip.ID}, serviceDate, currentTime)
	assert.True(t, hasData)
	assert.Equal(t, 42, dev,
		"SKIPPED stop must be excluded even when closest to currentTime; served stop's 42s delay must win")
}

func TestGetStopDelaysFromTripUpdates_MultipleStops(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopA := "stop-A"
	stopB := "stop-B"
	stopC := "stop-C"
	futureTime := devNow.Add(30 * time.Minute)
	delayA := 30 * time.Second
	delayB := 60 * time.Second

	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Time: &futureTime, Delay: &delayA}},
		{StopID: &stopB, Departure: &gtfs.StopTimeEvent{Delay: &delayB}},
		{StopID: &stopC, Arrival: &gtfs.StopTimeEvent{Time: &futureTime}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-multi-stops", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-multi-stops", nil)
	assert.Equal(t, 3, delays.Len(), "all stops with StopID should be included")
	assert.Equal(t, int64(30), delayFor(delays, "stop-A").ArrivalDelay)
	assert.Equal(t, int64(60), delayFor(delays, "stop-B").DepartureDelay)
	_, hasC := delays.For("stop-C", 0)
	assert.True(t, hasC)
	assert.Equal(t, int64(0), delayFor(delays, "stop-C").ArrivalDelay)
	assert.Equal(t, int64(0), delayFor(delays, "stop-C").DepartureDelay)
}

// delayFor reads a stop_id-keyed entry the way the pre-stop_sequence tests did.
func delayFor(d StopDelays, stopID string) StopDelayInfo {
	info, _ := d.For(stopID, 0)
	return info
}

func TestGetStopDelaysFromTripUpdates_LoopTripKeyedBySequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// A loop trip visits stop-A at sequence 1 and again at sequence 3. The
	// feed reports different delays for the two visits.
	stopA := "stop-A"
	stopB := "stop-B"
	seq1, seq2, seq3 := uint32(1), uint32(2), uint32(3)
	onTime := 0 * time.Second
	late := 600 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopSequence: &seq1, StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Delay: &onTime}},
		{StopSequence: &seq2, StopID: &stopB, Arrival: &gtfs.StopTimeEvent{Delay: &onTime}},
		{StopSequence: &seq3, StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Delay: &late}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-loop", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-loop", nil)

	first, ok := delays.For("stop-A", 1)
	assert.True(t, ok)
	assert.Equal(t, int64(0), first.ArrivalDelay, "sequence 1 keeps its own delay")

	second, ok := delays.For("stop-A", 3)
	assert.True(t, ok)
	assert.Equal(t, int64(600), second.ArrivalDelay, "sequence 3 must not collapse into sequence 1")
}

func TestGetStopDelaysFromTripUpdates_SequenceOnlyUpdateIsKept(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	// GTFS-RT allows a StopTimeUpdate to carry stop_sequence with no stop_id.
	seq := uint32(4)
	delay := 120 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopSequence: &seq, StopID: nil, Departure: &gtfs.StopTimeEvent{Delay: &delay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-seq-only", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-seq-only", nil)
	info, ok := delays.For("any-stop", 4)
	assert.True(t, ok, "an update with stop_sequence but no stop_id must not be dropped")
	assert.Equal(t, int64(120), info.DepartureDelay)
}

func TestGetStopDelaysFromTripUpdates_FallsBackToStopIDWithoutSequence(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID := "stop-C"
	delay := 30 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Delay: &delay}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-id-only", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-id-only", nil)
	// The scheduled stop-time has a sequence the feed never mentioned, so the
	// lookup must fall through to stop_id.
	info, ok := delays.For("stop-C", 7)
	assert.True(t, ok)
	assert.Equal(t, int64(30), info.ArrivalDelay)
}

// TestGetScheduleDeviation_SequenceOnlySTUReachesScheduleMatch regresses the
// closest-in-time picker dropping updates that carry stop_sequence but no
// stop_id. The schedule lookup is keyed by stop_id, so such an update
// contributed a zero scheduled time and picker.consider discarded it.
//
// The update sets Arrival.Time rather than Arrival.Delay on purpose: the
// Tier-3 pickFirstAvailableSTUDelay fallback only reads Delay, so with Time
// the assertion can only be satisfied by the schedule-matching path.
func TestGetScheduleDeviation_SequenceOnlySTUReachesScheduleMatch(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	ctx := context.Background()

	var tripID string
	var stopSequence, arrivalNanos int64
	err := api.GtfsManager.GtfsDB.DB.QueryRowContext(ctx,
		`SELECT trip_id, stop_sequence, arrival_time FROM stop_times WHERE arrival_time > 0 LIMIT 1`,
	).Scan(&tripID, &stopSequence, &arrivalNanos)
	require.NoError(t, err, "test data should contain at least one scheduled stop time")

	scheduledSeconds := arrivalNanos / int64(time.Second)
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	const lateBySeconds = 120

	seq := uint32(stopSequence)
	predictedArrival := serviceDate.Add(time.Duration(scheduledSeconds+lateBySeconds) * time.Second)
	updates := []gtfs.StopTimeUpdate{
		{StopSequence: &seq, StopID: nil, Arrival: &gtfs.StopTimeEvent{Time: &predictedArrival}},
	}
	api.GtfsManager.MockAddTripUpdate(tripID, nil, updates)

	currentTime := serviceDate.Add(time.Duration(scheduledSeconds) * time.Second)
	deviation, hasData := api.GetScheduleDeviationForBlock(ctx, []string{tripID}, serviceDate, currentTime)

	assert.True(t, hasData, "an update with stop_sequence but no stop_id must still reach schedule matching")
	assert.Equal(t, lateBySeconds, deviation)
}

// TestGetStopDelaysFromTripUpdates_SequencedUpdateDoesNotSeedStopIDFallback
// pins that an update carrying a stop_sequence stays out of the stop_id
// fallback. A loop trip with an update only for the second visit must not
// serve that delay to a lookup for the first visit.
func TestGetStopDelaysFromTripUpdates_SequencedUpdateDoesNotSeedStopIDFallback(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopA := "stop-A"
	seq3 := uint32(3)
	late := 600 * time.Second
	updates := []gtfs.StopTimeUpdate{
		{StopSequence: &seq3, StopID: &stopA, Arrival: &gtfs.StopTimeEvent{Delay: &late}},
	}
	api.GtfsManager.MockAddTripUpdate("trip-seq-no-fallback", nil, updates)

	delays := api.GetStopDelaysFromTripUpdates("trip-seq-no-fallback", nil)

	_, ok := delays.For("stop-A", 1)
	assert.False(t, ok, "sequence 1 has no update and must not inherit sequence 3's delay")

	info, ok := delays.For("stop-A", 3)
	assert.True(t, ok)
	assert.Equal(t, int64(600), info.ArrivalDelay)
}

// TestGetStopDelaysFromTripUpdates_SequenceMustAgreeWithStopID covers feeds whose stop_sequence has drifted from the static schedule.
func TestGetStopDelaysFromTripUpdates_SequenceMustAgreeWithStopID(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()

	stopA, stopB, stopC := "stop-A", "stop-B", "stop-C"
	seq0, seq1, seq2, seq101 := uint32(0), uint32(1), uint32(2), uint32(101)
	static := []*gtfsdb.StopTime{
		{StopID: stopA, StopSequence: 1},
		{StopID: stopB, StopSequence: 2},
		{StopID: stopC, StopSequence: 3},
	}

	tests := []struct {
		name    string
		updates []gtfs.StopTimeUpdate
	}{
		{
			name: "sequences off by one",
			updates: []gtfs.StopTimeUpdate{
				{StopSequence: &seq0, StopID: &stopA, Arrival: delayEvent(30 * time.Second)},
				{StopSequence: &seq1, StopID: &stopB, Arrival: delayEvent(120 * time.Second)},
				{StopSequence: &seq2, StopID: &stopC, Arrival: delayEvent(300 * time.Second)},
			},
		},
		{
			name: "sequence outside the schedule",
			updates: []gtfs.StopTimeUpdate{
				{StopSequence: &seq101, StopID: &stopB, Arrival: delayEvent(120 * time.Second)},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			api.GtfsManager.MockAddTripUpdate("trip-drifted-sequence", nil, tt.updates)

			info, ok := api.GetStopDelaysFromTripUpdates("trip-drifted-sequence", static).For(stopB, 2)
			require.True(t, ok)
			assert.Equal(t, int64(120), info.ArrivalDelay)
		})
	}
}

func delayEvent(d time.Duration) *gtfs.StopTimeEvent {
	return &gtfs.StopTimeEvent{Delay: &d}
}

func TestDeviationAtScheduledArrival(t *testing.T) {
	samples := []deviationSample{
		{scheduledArrival: 100, deviation: 10},
		{scheduledArrival: 200, deviation: 20},
	}

	tests := []struct {
		name             string
		scheduledArrival int64
		wantDeviation    int
		wantPropagates   bool
	}{
		{name: "upstream of every sample", scheduledArrival: 50, wantPropagates: false},
		{name: "exact sample", scheduledArrival: 100, wantDeviation: 10, wantPropagates: true},
		{name: "between samples takes the previous one", scheduledArrival: 150, wantDeviation: 10, wantPropagates: true},
		{name: "downstream of every sample takes the last one", scheduledArrival: 300, wantDeviation: 20, wantPropagates: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deviation, propagates := deviationAtScheduledArrival(samples, tt.scheduledArrival)
			assert.Equal(t, tt.wantPropagates, propagates)
			assert.Equal(t, tt.wantDeviation, deviation)
		})
	}
}

func TestBlockDeviationSamples(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
	require.NoError(t, err)
	// Samples are keyed by scheduled arrival, so use stops whose arrivals
	// differ; consecutive stops can share one.
	stopTimes = slices.CompactFunc(stopTimes, func(a, b gtfsdb.StopTime) bool { return a.ArrivalTime == b.ArrivalTime })
	require.GreaterOrEqual(t, len(stopTimes), 3, "need a trip with at least 3 distinct stop arrival times")

	stuFor := func(st gtfsdb.StopTime, arrivalDelay, departureDelay *time.Duration) gtfs.StopTimeUpdate {
		stu := gtfs.StopTimeUpdate{StopID: &st.StopID}
		if arrivalDelay != nil {
			stu.Arrival = &gtfs.StopTimeEvent{Delay: arrivalDelay}
		}
		if departureDelay != nil {
			stu.Departure = &gtfs.StopTimeEvent{Delay: departureDelay}
		}
		return stu
	}
	arrivalOnly, arrivalDelay, departureDelay, skippedDelay := 60*time.Second, 30*time.Second, 90*time.Second, 500*time.Second
	skipped := stuFor(stopTimes[2], &skippedDelay, nil)
	skipped.ScheduleRelationship = gtfsrt.TripUpdate_StopTimeUpdate_SKIPPED
	api.GtfsManager.MockAddTripUpdate(trip.ID, nil, []gtfs.StopTimeUpdate{
		stuFor(stopTimes[0], &arrivalOnly, nil),
		stuFor(stopTimes[1], &arrivalDelay, &departureDelay),
		skipped,
	})

	samples := api.blockDeviationSamples(ctx, []string{trip.ID}, devDate, devNow)

	assert.Equal(t, []deviationSample{
		{scheduledArrival: utils.NanosToSeconds(stopTimes[0].ArrivalTime), deviation: 60},
		{scheduledArrival: utils.NanosToSeconds(stopTimes[1].ArrivalTime), deviation: 90},
	}, samples, "a departure prediction wins over an arrival one, and skipped stops contribute no sample")
}

// Java keeps a timepoint prediction as a sample only when its stop_sequence
// equals the stop's zero-based index in the trip, even though the feed value is
// the GTFS stop_sequence. Feeds numbering stops from 1 therefore build no
// samples, and Java falls back to the block's schedule deviation.
func TestBlockDeviationSamples_StopSequenceMustEqualZeroBasedIndex(t *testing.T) {
	api := createTestApi(t)
	defer api.Shutdown()
	ctx := context.Background()

	trip := mustGetTrip(t, api)
	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stopTimes), 2)
	const stopIndex = 1
	target := stopTimes[stopIndex]
	delay := 60 * time.Second

	tests := []struct {
		name         string
		stopSequence uint32
		wantSamples  []deviationSample
	}{
		{
			name:         "sequence equal to the zero-based index builds a sample",
			stopSequence: stopIndex,
			wantSamples:  []deviationSample{{scheduledArrival: utils.NanosToSeconds(target.ArrivalTime), deviation: 60}},
		},
		{
			name:         "one-based sequence builds no sample",
			stopSequence: stopIndex + 1,
			wantSamples:  []deviationSample{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			api.GtfsManager.MockAddTripUpdate(trip.ID, nil, []gtfs.StopTimeUpdate{{
				StopID:       &target.StopID,
				StopSequence: &tt.stopSequence,
				Arrival:      &gtfs.StopTimeEvent{Delay: &delay},
			}})

			assert.Equal(t, tt.wantSamples, api.blockDeviationSamples(ctx, []string{trip.ID}, devDate, devNow))
		})
	}
}

func TestDeviationSampleCache(t *testing.T) {
	serviceMidnight := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	nextServiceMidnight := serviceMidnight.AddDate(0, 0, 1)
	countingCompute := func(calls *int) func() []deviationSample {
		return func() []deviationSample {
			*calls++
			return []deviationSample{{scheduledArrival: 100, deviation: 60}}
		}
	}

	tests := []struct {
		name      string
		cache     deviationSampleCache
		lookups   [][]string
		midnights []time.Time
		wantCalls int
	}{
		{
			name:      "same block and service date computes once",
			cache:     deviationSampleCache{},
			lookups:   [][]string{{"A", "B"}, {"A", "B"}},
			midnights: []time.Time{serviceMidnight, serviceMidnight},
			wantCalls: 1,
		},
		{
			name:      "different blocks compute separately",
			cache:     deviationSampleCache{},
			lookups:   [][]string{{"A", "B"}, {"C"}},
			midnights: []time.Time{serviceMidnight, serviceMidnight},
			wantCalls: 2,
		},
		{
			name:      "different service dates compute separately",
			cache:     deviationSampleCache{},
			lookups:   [][]string{{"A", "B"}, {"A", "B"}},
			midnights: []time.Time{serviceMidnight, nextServiceMidnight},
			wantCalls: 2,
		},
		{
			name:      "nil cache always computes",
			cache:     nil,
			lookups:   [][]string{{"A", "B"}, {"A", "B"}},
			midnights: []time.Time{serviceMidnight, serviceMidnight},
			wantCalls: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			for i, blockTripIDs := range tt.lookups {
				samples := tt.cache.samplesFor(blockTripIDs, tt.midnights[i], deviationRecordKey{}, countingCompute(&calls))
				assert.Equal(t, []deviationSample{{scheduledArrival: 100, deviation: 60}}, samples)
			}
			assert.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestMatchScheduleEntry(t *testing.T) {
	seq1, seq2, seq99 := uint32(1), uint32(2), uint32(99)
	entry1 := schedEntry{seq: 1, arr: 1000, dep: 1060}
	entry2 := schedEntry{seq: 2, arr: 5000, dep: 5060}
	entry3 := schedEntry{seq: 3, arr: 9000, dep: 9060}

	// Fixtures where arrival delta and departure delta disagree on which entry is closest.
	arrDisagreesEntry1 := schedEntry{seq: 1, arr: 1000, dep: 1060}
	arrDisagreesEntry5 := schedEntry{seq: 5, arr: 3000, dep: 5000}

	depDisagreesEntry1 := schedEntry{seq: 1, arr: 3000, dep: 3060}
	depDisagreesEntry5 := schedEntry{seq: 5, arr: 1000, dep: 3950}

	// Tiebreak fixture where two entries have identical minimum absolute delta.
	tieEntry1 := schedEntry{seq: 1, arr: 1000, dep: 1060}
	tieEntry2 := schedEntry{seq: 2, arr: 2000, dep: 2060}

	tests := []struct {
		name          string
		entries       []schedEntry
		stuSeq        *uint32
		stuRefSeconds int64
		wantArr       int64
		wantDep       int64
	}{
		{
			name:    "empty entries returns no time",
			entries: nil,
			wantArr: noStopTimeSeconds,
			wantDep: noStopTimeSeconds,
		},
		{
			name:    "sequence match prefers matching sequence",
			entries: []schedEntry{entry1, entry2, entry3},
			stuSeq:  &seq2,
			wantArr: entry2.arr,
			wantDep: entry2.dep,
		},
		{
			name:          "single entry falls back to that entry",
			entries:       []schedEntry{entry1},
			stuRefSeconds: 8000,
			wantArr:       entry1.arr,
			wantDep:       entry1.dep,
		},
		{
			name:          "zero ref seconds falls back to first entry even when later entry is closer to zero",
			entries:       []schedEntry{entry3, entry2, entry1},
			stuRefSeconds: 0,
			wantArr:       entry3.arr,
			wantDep:       entry3.dep,
		},
		{
			name:          "negative ref seconds falls back to first entry even when later entry is closer to zero",
			entries:       []schedEntry{entry3, entry2, entry1},
			stuRefSeconds: -100,
			wantArr:       entry3.arr,
			wantDep:       entry3.dep,
		},
		{
			name:          "loop trip matches closest entry by arrival when departure delta disagrees",
			entries:       []schedEntry{arrDisagreesEntry1, arrDisagreesEntry5},
			stuRefSeconds: 3010,
			wantArr:       arrDisagreesEntry5.arr,
			wantDep:       arrDisagreesEntry5.dep,
		},
		{
			name:          "loop trip matches closest entry by departure when arrival delta disagrees",
			entries:       []schedEntry{depDisagreesEntry1, depDisagreesEntry5},
			stuRefSeconds: 3940,
			wantArr:       depDisagreesEntry5.arr,
			wantDep:       depDisagreesEntry5.dep,
		},
		{
			name:          "tie in closest proximity keeps first entry",
			entries:       []schedEntry{tieEntry1, tieEntry2},
			stuRefSeconds: 1530, // tieEntry1 dep delta 470, tieEntry2 arr delta 470
			wantArr:       tieEntry1.arr,
			wantDep:       tieEntry1.dep,
		},
		{
			name:          "sequence provided but missing falls back to closest reference time",
			entries:       []schedEntry{entry1, entry2, entry3},
			stuSeq:        &seq99,
			stuRefSeconds: 8900, // closest to entry3
			wantArr:       entry3.arr,
			wantDep:       entry3.dep,
		},
		{
			name:    "sequence match on first entry",
			entries: []schedEntry{entry1, entry2, entry3},
			stuSeq:  &seq1,
			wantArr: entry1.arr,
			wantDep: entry1.dep,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotArr, gotDep := matchScheduleEntry(tt.entries, tt.stuSeq, tt.stuRefSeconds)
			assert.Equal(t, tt.wantArr, gotArr)
			assert.Equal(t, tt.wantDep, gotDep)
		})
	}
}

func TestMatchScheduleEntryBySequence(t *testing.T) {
	entryMap := map[string][]schedEntry{
		"stop-1": {{seq: 1, arr: 100, dep: 120}},
		"stop-2": {{seq: 2, arr: 200, dep: 220}, {seq: 4, arr: 400, dep: 420}},
	}

	tests := []struct {
		name    string
		entries map[string][]schedEntry
		stuSeq  uint32
		wantArr int64
		wantDep int64
	}{
		{
			name:    "empty map returns no time",
			entries: nil,
			stuSeq:  1,
			wantArr: noStopTimeSeconds,
			wantDep: noStopTimeSeconds,
		},
		{
			name:    "missing sequence returns no time",
			entries: entryMap,
			stuSeq:  99,
			wantArr: noStopTimeSeconds,
			wantDep: noStopTimeSeconds,
		},
		{
			name:    "matching sequence returns arrival and departure",
			entries: entryMap,
			stuSeq:  4,
			wantArr: 400,
			wantDep: 420,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotArr, gotDep := matchScheduleEntryBySequence(tt.entries, tt.stuSeq)
			assert.Equal(t, tt.wantArr, gotArr)
			assert.Equal(t, tt.wantDep, gotDep)
		})
	}
}

func TestMinAbs(t *testing.T) {
	tests := []struct {
		name string
		a    int64
		b    int64
		want int64
	}{
		{
			name: "negative and positive picks smaller absolute value",
			a:    -10,
			b:    20,
			want: 10,
		},
		{
			name: "positive and negative picks smaller absolute value",
			a:    50,
			b:    -5,
			want: 5,
		},
		{
			name: "both negative picks smaller absolute value",
			a:    -30,
			b:    -40,
			want: 30,
		},
		{
			name: "zero and negative",
			a:    0,
			b:    -15,
			want: 0,
		},
		{
			name: "equal absolute values with opposing signs",
			a:    -25,
			b:    25,
			want: 25,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, minAbs(tt.a, tt.b))
		})
	}
}

func TestStuReferenceTime(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	currentTime := serviceDate.Add(3600 * time.Second) // 1:00 AM (3600 seconds)
	arrTime := serviceDate.Add(4000 * time.Second)
	depTime := serviceDate.Add(4200 * time.Second)
	delay60 := 60 * time.Second
	delay120 := 120 * time.Second

	tests := []struct {
		name string
		stu  gtfs.StopTimeUpdate
		want int64
	}{
		{
			name: "arrival time preferred over everything",
			stu: gtfs.StopTimeUpdate{
				Arrival:   &gtfs.StopTimeEvent{Time: &arrTime, Delay: &delay60},
				Departure: &gtfs.StopTimeEvent{Time: &depTime, Delay: &delay120},
			},
			want: 4000,
		},
		{
			name: "arrival delay used when arrival time nil",
			stu: gtfs.StopTimeUpdate{
				Arrival:   &gtfs.StopTimeEvent{Delay: &delay60},
				Departure: &gtfs.StopTimeEvent{Time: &depTime},
			},
			want: 3600 - 60, // 3540
		},
		{
			name: "departure time used when arrival nil",
			stu: gtfs.StopTimeUpdate{
				Departure: &gtfs.StopTimeEvent{Time: &depTime},
			},
			want: 4200,
		},
		{
			name: "departure time preferred over departure delay when arrival nil",
			stu: gtfs.StopTimeUpdate{
				Departure: &gtfs.StopTimeEvent{
					Time:  &depTime,
					Delay: &delay120,
				},
			},
			want: 4200,
		},
		{
			name: "departure delay used when arrival nil and departure time nil",
			stu: gtfs.StopTimeUpdate{
				Departure: &gtfs.StopTimeEvent{Delay: &delay120},
			},
			want: 3600 - 120, // 3480
		},
		{
			name: "empty update returns -1",
			stu:  gtfs.StopTimeUpdate{},
			want: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stuReferenceTime(tt.stu, serviceDate, currentTime)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestStuPredictedFromEvent(t *testing.T) {
	serviceDate := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	eventTime := serviceDate.Add(5000 * time.Second)
	delay := 150 * time.Second

	tests := []struct {
		name  string
		event *gtfs.StopTimeEvent
		sched int64
		want  int64
	}{
		{
			name:  "nil event returns no time",
			event: nil,
			sched: 1000,
			want:  noStopTimeSeconds,
		},
		{
			name:  "event with time returns seconds since service date",
			event: &gtfs.StopTimeEvent{Time: &eventTime},
			sched: 1000,
			want:  5000,
		},
		{
			name: "event with both time and delay prefers time",
			event: &gtfs.StopTimeEvent{
				Time:  &eventTime,
				Delay: &delay,
			},
			sched: 4000,
			want:  5000,
		},
		{
			name:  "event with delay and positive sched adds delay to sched",
			event: &gtfs.StopTimeEvent{Delay: &delay},
			sched: 4000,
			want:  4150,
		},
		{
			name:  "event with delay at a midnight stop adds delay to sched",
			event: &gtfs.StopTimeEvent{Delay: &delay},
			sched: 0,
			want:  150,
		},
		{
			name:  "event with time at a midnight stop returns that time",
			event: &gtfs.StopTimeEvent{Time: &eventTime},
			sched: 0,
			want:  5000,
		},
		{
			name:  "event for a stop with no scheduled time returns no time",
			event: &gtfs.StopTimeEvent{Time: &eventTime},
			sched: noStopTimeSeconds,
			want:  noStopTimeSeconds,
		},
		{
			name:  "event without time or delay returns no time",
			event: &gtfs.StopTimeEvent{},
			sched: 1000,
			want:  noStopTimeSeconds,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stuPredictedFromEvent(tt.event, tt.sched, serviceDate)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Mirrors Java's updateBestScheduleDeviation: the first upcoming stop displaces
// a past incumbent however far away it is, and after that only a strictly
// closer stop wins.
func TestSTUDeviationPicker(t *testing.T) {
	const now = int64(1000)
	type candidate struct{ scheduled, predicted int64 }

	tests := []struct {
		name       string
		candidates []candidate
		want       int
	}{
		{
			name:       "upcoming stop beats a closer past stop",
			candidates: []candidate{{scheduled: 919, predicted: 919}, {scheduled: 986, predicted: 1122}},
			want:       136,
		},
		{
			name:       "closest upcoming stop wins",
			candidates: []candidate{{scheduled: 1050, predicted: 1100}, {scheduled: 1170, predicted: 1200}},
			want:       50,
		},
		{
			name:       "closest past stop wins when none is upcoming",
			candidates: []candidate{{scheduled: 700, predicted: 800}, {scheduled: 880, predicted: 900}},
			want:       20,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			picker := newSTUDeviationPicker(now)
			for _, c := range tt.candidates {
				picker.consider(c.scheduled, c.predicted)
			}
			assert.True(t, picker.found)
			assert.Equal(t, tt.want, picker.bestDeviation)
		})
	}
}

func TestTripUpdateExpired(t *testing.T) {
	now := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	const reportingVehicleID, tripUpdateOnlyVehicleID = "reporting-vehicle", "trip-update-only-vehicle"
	api.GtfsManager.MockAddVehicle(reportingVehicleID, "some-trip", "some-route")
	timestampAt := func(offset time.Duration) *time.Time {
		timestamp := now.Add(offset)
		return &timestamp
	}

	tests := []struct {
		name      string
		timestamp *time.Time
		vehicleID string
		want      bool
	}{
		{name: "no timestamp is never expired", timestamp: nil, vehicleID: tripUpdateOnlyVehicleID, want: false},
		{name: "exactly five minutes old is kept", timestamp: timestampAt(-5 * time.Minute), vehicleID: tripUpdateOnlyVehicleID, want: false},
		{name: "older than five minutes is expired", timestamp: timestampAt(-5*time.Minute - time.Second), vehicleID: tripUpdateOnlyVehicleID, want: true},
		{name: "more than five minutes ahead is expired", timestamp: timestampAt(5*time.Minute + time.Second), vehicleID: tripUpdateOnlyVehicleID, want: true},
		{name: "old update without a vehicle is expired", timestamp: timestampAt(-time.Hour), vehicleID: "", want: true},
		{name: "a vehicle position does not keep an old update alive", timestamp: timestampAt(-time.Hour), vehicleID: reportingVehicleID, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tripUpdate := gtfs.Trip{Timestamp: tt.timestamp}
			if tt.vehicleID != "" {
				tripUpdate.Vehicle = &gtfs.Vehicle{ID: &gtfs.VehicleID{ID: tt.vehicleID}}
			}
			assert.Equal(t, tt.want, api.tripUpdateExpired(tripUpdate))
		})
	}
}

func TestGetStopDelaysFromTripUpdates_IgnoresExpiredTripUpdate(t *testing.T) {
	now := time.Date(2010, 1, 1, 8, 0, 0, 0, time.UTC)
	api := createTestApiWithClock(t, clock.NewMockClock(now))
	defer api.Shutdown()
	t.Cleanup(api.GtfsManager.MockResetRealTimeData)

	stopID, tripID := "stop-1", "trip-expired-update"
	expiredAt := now.Add(-time.Hour)
	delay := 60 * time.Second
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID:              gtfs.TripID{ID: tripID},
		Timestamp:       &expiredAt,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{StopID: &stopID, Arrival: &gtfs.StopTimeEvent{Delay: &delay}}},
	})

	assert.Equal(t, 0, api.GetStopDelaysFromTripUpdates(tripID, nil).Len())
}

func ptrInt64(v int64) *int64 { return &v }

// Java reprocesses a vehicle's record only when its timestamp advances
// (GtfsRealtimeSource.java:742), so the deviation stays the one chosen at the
// feed's time when that timestamp first arrived, even after later feeds repeat
// the same update.
func TestGetScheduleDeviationForBlock_PicksAtRecordTime(t *testing.T) {
	serviceDate := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	const firstStopDelay, secondStopDelay = 17, 99

	tests := []struct {
		name                  string
		seenSecondsAfterStamp *int64
		want                  int
	}{
		{name: "timestamp stands in when no feed recorded its arrival", want: firstStopDelay},
		{name: "first seen before the stop's prediction picks that stop", seenSecondsAfterStamp: ptrInt64(0), want: firstStopDelay},
		{name: "first seen after the stop's prediction picks the next stop", seenSecondsAfterStamp: ptrInt64(firstStopDelay + 1), want: secondStopDelay},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := createTestApiWithClock(t, clock.NewMockClock(serviceDate))
			defer api.Shutdown()
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			ctx := context.Background()

			trip := mustGetTrip(t, api)
			stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForTrip(ctx, trip.ID)
			require.NoError(t, err)
			stopTimes = slices.CompactFunc(stopTimes, func(a, b gtfsdb.StopTime) bool { return a.ArrivalTime == b.ArrivalTime })
			require.GreaterOrEqual(t, len(stopTimes), 2)
			first, second := stopTimes[0], stopTimes[1]
			require.Greater(t, second.ArrivalTime-first.ArrivalTime, int64(firstStopDelay+60)*int64(time.Second))

			firstDelay, secondDelay := firstStopDelay*time.Second, secondStopDelay*time.Second
			recordTime := serviceDate.Add(time.Duration(first.ArrivalTime))
			requestTime := recordTime.Add(time.Minute)
			api.Clock.(*clock.MockClock).Set(requestTime)
			api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
				ID:        gtfs.TripID{ID: trip.ID},
				Timestamp: &recordTime,
				StopTimeUpdates: []gtfs.StopTimeUpdate{
					{StopID: &first.StopID, Arrival: &gtfs.StopTimeEvent{Delay: &firstDelay}},
					{StopID: &second.StopID, Arrival: &gtfs.StopTimeEvent{Delay: &secondDelay}},
				},
			})
			if tt.seenSecondsAfterStamp != nil {
				api.GtfsManager.MockSetTripUpdateFirstSeen(trip.ID, recordTime.Add(time.Duration(*tt.seenSecondsAfterStamp)*time.Second))
			}

			deviation, hasData := api.GetScheduleDeviationForBlock(ctx, []string{trip.ID}, serviceDate, requestTime)

			assert.True(t, hasData)
			assert.Equal(t, tt.want, deviation)
		})
	}
}

func TestSampleEntryForSTU_SequenceWithoutStopID(t *testing.T) {
	serviceDate := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	sequence := uint32(2)
	stu := gtfs.StopTimeUpdate{StopSequence: &sequence}

	tests := []struct {
		name    string
		entries map[string][]schedEntry
		wantArr int64
	}{
		{
			name: "a one-based feed's stop is not at that index",
			entries: map[string][]schedEntry{
				"first":  {{seq: 1, position: 0, arr: 10, dep: 11}},
				"second": {{seq: 2, position: 1, arr: 20, dep: 21}},
				"third":  {{seq: 3, position: 2, arr: 30, dep: 31}},
			},
			wantArr: noStopTimeSeconds,
		},
		{
			name: "a zero-based feed's stop is at that index",
			entries: map[string][]schedEntry{
				"first":  {{seq: 0, position: 0, arr: 10, dep: 11}},
				"second": {{seq: 1, position: 1, arr: 20, dep: 21}},
				"third":  {{seq: 2, position: 2, arr: 30, dep: 31}},
			},
			wantArr: 30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrival, _ := sampleEntryForSTU(tt.entries, stu, serviceDate, serviceDate)
			assert.Equal(t, tt.wantArr, arrival)
		})
	}
}

// A stop at 00:00:00 is scheduled zero seconds into the service day, which is a
// real time. The one-minute-past control shows that only midnight is special.
func TestScheduleDeviation_MidnightStop(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(-5 * time.Minute)
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"mid,Midnight Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"route,mid,M,Midnight Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20200101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"first,First,37.7000,-122.4000\n" +
			"last,Last,37.7100,-122.4000\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"route,svc,at-midnight,Downtown,0\n" +
			"route,svc,minute-past,Downtown,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"at-midnight,00:00:00,00:00:00,first,1\n" +
			"at-midnight,00:10:00,00:10:00,last,2\n" +
			"minute-past,00:01:00,00:01:00,first,1\n" +
			"minute-past,00:11:00,00:11:00,last,2\n",
	}
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "midnight-stop-deviation.zip", files)
	const lateness = 5 * time.Minute

	tests := []struct {
		tripID    string
		scheduled time.Time
	}{
		{tripID: "at-midnight", scheduled: serviceDate},
		{tripID: "minute-past", scheduled: serviceDate.Add(time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.tripID, func(t *testing.T) {
			t.Cleanup(api.GtfsManager.MockResetRealTimeData)
			stopID, sequence, departure := "first", uint32(1), tt.scheduled.Add(lateness)
			api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
				ID:        gtfs.TripID{ID: tt.tripID, RouteID: "route", HasStartDate: true, StartDate: serviceDate},
				Timestamp: &now,
				StopTimeUpdates: []gtfs.StopTimeUpdate{{
					StopID:       &stopID,
					StopSequence: &sequence,
					Departure:    &gtfs.StopTimeEvent{Time: &departure},
				}},
			})

			resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
				"/api/where/arrivals-and-departures-for-stop/mid_first.json?key=TEST&minutesAfter=30")

			require.Equal(t, http.StatusOK, resp.StatusCode)
			index := slices.IndexFunc(model.Data.Entry.ArrivalsAndDepartures, func(a models.ArrivalAndDeparture) bool {
				return a.TripID == "mid_"+tt.tripID
			})
			require.NotEqual(t, -1, index)
			arrival := model.Data.Entry.ArrivalsAndDepartures[index]
			assert.True(t, arrival.PredictedDepartureTime.Equal(departure))
			require.NotNil(t, arrival.TripStatus)
			assert.Equal(t, int(lateness.Seconds()), arrival.TripStatus.ScheduleDeviation)
		})
	}
}

// A blank stop time after a midnight start is stored as 0. It must not be read
// as a second stop at midnight: the update's own delay is used instead.
func TestScheduleDeviation_BlankStopTimeAfterMidnight(t *testing.T) {
	serviceDate := time.Date(2025, 6, 12, 0, 0, 0, 0, time.UTC)
	now := serviceDate.Add(5 * time.Minute)
	files := map[string]string{
		"agency.txt": "agency_id,agency_name,agency_url,agency_timezone\n" +
			"mid,Midnight Agency,http://example.com,UTC\n",
		"routes.txt": "route_id,agency_id,route_short_name,route_long_name,route_type\n" +
			"route,mid,M,Midnight Route,3\n",
		"calendar.txt": "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\n" +
			"svc,1,1,1,1,1,1,1,20200101,20991231\n",
		"stops.txt": "stop_id,stop_name,stop_lat,stop_lon\n" +
			"first,First,37.7000,-122.4000\n" +
			"blank,Blank,37.7050,-122.4000\n" +
			"last,Last,37.7100,-122.4000\n",
		"trips.txt": "route_id,service_id,trip_id,trip_headsign,direction_id\n" +
			"route,svc,at-midnight,Downtown,0\n",
		"stop_times.txt": "trip_id,arrival_time,departure_time,stop_id,stop_sequence\n" +
			"at-midnight,00:00:00,00:00:00,first,1\n" +
			"at-midnight,,,blank,2\n" +
			"at-midnight,00:10:00,00:10:00,last,3\n",
	}
	api := createTestApiWithGTFSFixture(t, clock.NewMockClock(now), "blank-stop-time.zip", files)
	stopID, sequence := "blank", uint32(2)
	departure, delay := serviceDate.Add(6*time.Minute), time.Minute
	api.GtfsManager.MockAddFullTripUpdate(gtfs.Trip{
		ID:        gtfs.TripID{ID: "at-midnight", RouteID: "route", HasStartDate: true, StartDate: serviceDate},
		Timestamp: &now,
		StopTimeUpdates: []gtfs.StopTimeUpdate{{
			StopID:       &stopID,
			StopSequence: &sequence,
			Departure:    &gtfs.StopTimeEvent{Time: &departure, Delay: &delay},
		}},
	})

	resp, model := callAPIHandler[ArrivalsAndDeparturesResponse](t, api,
		"/api/where/arrivals-and-departures-for-stop/mid_last.json?key=TEST&minutesAfter=30")

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, model.Data.Entry.ArrivalsAndDepartures, 1)
	require.NotNil(t, model.Data.Entry.ArrivalsAndDepartures[0].TripStatus)
	assert.Equal(t, 60, model.Data.Entry.ArrivalsAndDepartures[0].TripStatus.ScheduleDeviation)
}
