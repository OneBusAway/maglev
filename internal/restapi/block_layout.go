package restapi

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
)

// blockLayout is the part of a block's scheduled snapshots that does not
// depend on the time of day: the block's trips on one service date, split
// into shifts and laid out stop by stop. Snapshots read it and never write
// to it.
type blockLayout struct {
	shifts []shiftLayout
	// shiftByTrip indexes shifts by the trip IDs they contain.
	shiftByTrip map[string]int
}

// shiftLayout is one shift of a block: its trips in order, their stops with
// distances and slack along the shift, and each trip's offset along it.
type shiftLayout struct {
	trips       []layoutTrip
	stops       []blockStopMetric
	tripOffsets []float64
	stopIndex   map[scheduledStopKey]int
	tripIDs     map[string]struct{}
}

// layoutTrip is what a snapshot reads of one block trip to fill its active
// trip fields.
type layoutTrip struct {
	id           string
	shapePoints  []gtfs.ShapePoint
	cumDistances []float64
	totalDist    float64
}

// buildBlockLayout lays out the block that contains targetTripID on
// serviceDate. A trip with no block is laid out as a one-trip block. complete
// is false when a query failed, so the layout may be degraded; missing data,
// such as a trip with no shape, is the same on every build and still counts
// as complete.
func (api *RestAPI) buildBlockLayout(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) (layout *blockLayout, complete bool) {
	blockTrips, _, refsComplete := api.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	layout, tripsComplete := api.layoutBlockTrips(ctx, blockTrips)
	return layout, refsComplete && tripsComplete
}

// blockLayoutFor is buildBlockLayout through the layout cache. A layout is
// cached only when it is a whole block and no query failed while building it,
// so a degraded layout is never served past its own request.
func (api *RestAPI) blockLayoutFor(
	ctx context.Context,
	targetTripID string,
	serviceDate time.Time,
) *blockLayout {
	// Take the generation the request's rows may come from, before reading
	// any: its read memo can hold block rows from before an import, so a
	// layout built across an import is stored under the older one and dropped.
	importGeneration := api.GtfsManager.GtfsDB.ImportGenerationFor(ctx)
	blockTrips, layoutKey, refsComplete := api.blockTripsForServiceDate(ctx, targetTripID, serviceDate)
	isCacheable := layoutKey.blockID != ""
	if isCacheable {
		if layout, ok := api.blockLayouts.get(importGeneration, layoutKey); ok {
			return layout
		}
	}
	layout, tripsComplete := api.layoutBlockTrips(ctx, blockTrips)
	if isCacheable && refsComplete && tripsComplete {
		api.blockLayouts.add(importGeneration, layoutKey, layout)
	}
	return layout
}

// layoutBlockTrips loads the stop times, shapes and stops of blockTrips and
// lays them out. complete is false when a query failed.
func (api *RestAPI) layoutBlockTrips(ctx context.Context, blockTrips []blockTripRef) (*blockLayout, bool) {
	trips, tripsComplete := api.loadBlockTripData(ctx, blockTrips)
	slices.SortFunc(trips, func(a, b blockTripData) int {
		return cmp.Compare(a.firstSeconds, b.firstSeconds)
	})

	unionStopIDs := make([]string, 0, len(trips)*40)
	for _, trip := range trips {
		unionStopIDs = append(unionStopIDs, trip.stopIDs()...)
	}
	// Block metrics degrade to zero distances rather than failing the
	// snapshot; the helper logs the cause.
	stopByID, stopsErr := api.fetchStopCoords(ctx, unionStopIDs)

	return layoutBlock(trips, stopByID), tripsComplete && stopsErr == nil
}

// layoutBlock lays out each shift of the time-sorted block trips.
func layoutBlock(trips []blockTripData, stopByID map[string]gtfsdb.Stop) *blockLayout {
	projections := newBlockProjectionCache(stopByID)
	layout := &blockLayout{shiftByTrip: make(map[string]int, len(trips))}
	for _, shiftTrips := range splitShifts(trips) {
		layout.addShift(layoutShift(shiftTrips, projections))
	}
	return layout
}

// addShift appends shift and indexes its trips. A trip ID already indexed
// keeps its first shift, as keepShiftContainingTrip picks the first match.
func (l *blockLayout) addShift(shift shiftLayout) {
	for _, trip := range shift.trips {
		if _, seen := l.shiftByTrip[trip.id]; !seen {
			l.shiftByTrip[trip.id] = len(l.shifts)
		}
	}
	l.shifts = append(l.shifts, shift)
}

// shiftFor returns the shift that contains tripID.
func (l *blockLayout) shiftFor(tripID string) (*shiftLayout, bool) {
	index, ok := l.shiftByTrip[tripID]
	if !ok {
		return nil, false
	}
	return &l.shifts[index], true
}

// stopCount returns how many stops the layout holds across its shifts.
func (l *blockLayout) stopCount() int {
	count := 0
	for _, shift := range l.shifts {
		count += len(shift.stops)
	}
	return count
}

// splitShifts splits time-sorted block trips wherever a trip starts before
// the previous one ends: the same boundaries keepShiftContainingTrip finds
// around one trip.
func splitShifts(trips []blockTripData) [][]blockTripData {
	if len(trips) == 0 {
		return nil
	}
	var shifts [][]blockTripData
	start := 0
	for i := 1; i < len(trips); i++ {
		if trips[i].firstSeconds < trips[i-1].lastSeconds {
			shifts = append(shifts, trips[start:i])
			start = i
		}
	}
	return append(shifts, trips[start:])
}

// layoutShift lays out one shift's stops and slack and keeps only what
// snapshots read of its trips.
func layoutShift(trips []blockTripData, projections *blockProjectionCache) shiftLayout {
	stops, tripOffsets := emitBlockStops(trips, projections)
	accumulateBlockSlack(stops, trips, tripOffsets)

	layoutTrips := make([]layoutTrip, len(trips))
	for i, trip := range trips {
		layoutTrips[i] = layoutTrip{
			id:           trip.id,
			shapePoints:  trip.shapePoints,
			cumDistances: trip.cumDistances,
			totalDist:    trip.totalDist,
		}
	}
	return newShiftLayout(layoutTrips, stops, tripOffsets)
}

// newShiftLayout indexes a shift's stops and trip IDs.
func newShiftLayout(trips []layoutTrip, stops []blockStopMetric, tripOffsets []float64) shiftLayout {
	stopIndex := make(map[scheduledStopKey]int, len(stops))
	for i, stop := range stops {
		stopIndex[scheduledStopKey{TripID: stop.TripID, StopSequenceInTrip: stop.StopSequenceInTrip}] = i
	}
	tripIDs := make(map[string]struct{}, len(trips))
	for _, trip := range trips {
		tripIDs[trip.id] = struct{}{}
	}
	return shiftLayout{
		trips:       trips,
		stops:       stops,
		tripOffsets: tripOffsets,
		stopIndex:   stopIndex,
		tripIDs:     tripIDs,
	}
}
