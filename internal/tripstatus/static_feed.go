package tripstatus

import (
	"context"
	"database/sql"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/servicedate"
)

// These methods are how the rest of the package reads the static feed. Nothing but
// timetable queries the database, so loading many trips at once has one place to go.
// Rows can be shared with other callers, so don't modify them.

func (tt *timetable) queries(ctx context.Context) gtfsdb.MemoReader {
	return tt.manager.GtfsDB.Queries.Memo(ctx)
}

func (tt *timetable) agency(ctx context.Context, agencyID string) (gtfsdb.Agency, error) {
	return tt.manager.GtfsDB.Queries.GetAgency(ctx, agencyID)
}

func (tt *timetable) trip(ctx context.Context, tripID string) (gtfsdb.Trip, error) {
	return tt.queries(ctx).GetTrip(ctx, tripID)
}

func (tt *timetable) route(ctx context.Context, routeID string) (gtfsdb.Route, error) {
	return tt.queries(ctx).GetRoute(ctx, routeID)
}

func (tt *timetable) stopTimes(ctx context.Context, tripID string) ([]gtfsdb.StopTime, error) {
	return tt.queries(ctx).GetStopTimesForTrip(ctx, tripID)
}

func (tt *timetable) shapePoints(ctx context.Context, tripID string) ([]gtfsdb.GetShapePointsByTripIDRow, error) {
	return tt.queries(ctx).GetShapePointsByTripID(ctx, tripID)
}

func (tt *timetable) frequencies(ctx context.Context, tripID string) ([]gtfsdb.Frequency, error) {
	return tt.queries(ctx).GetFrequenciesForTrip(ctx, tripID)
}

// activeServiceIDs returns the services that run on day.
func (tt *timetable) activeServiceIDs(ctx context.Context, day servicedate.Date) ([]string, error) {
	return tt.queries(ctx).GetActiveServiceIDsForDate(ctx, day.String())
}

// blockTrips returns every trip in a block, on any service day.
func (tt *timetable) blockTrips(ctx context.Context, blockID sql.NullString) ([]gtfsdb.GetTripsByBlockIDRow, error) {
	return tt.queries(ctx).GetTripsByBlockID(ctx, blockID)
}

// blockTripIndex returns a trip's zero-based place among the block's trips that run
// on the given services.
func (tt *timetable) blockTripIndex(ctx context.Context, trip gtfsdb.Trip, serviceIDs []string) (int64, error) {
	return tt.queries(ctx).GetBlockTripSequence(ctx, gtfsdb.GetBlockTripSequenceParams{
		TripID: trip.ID, BlockID: trip.BlockID, ServiceIds: serviceIDs,
	})
}

// The rest read several trips in one query.

func (tt *timetable) tripTimeBounds(ctx context.Context, tripIDs []string) ([]gtfsdb.GetTripTimeBoundsByIDsRow, error) {
	return tt.manager.GtfsDB.Queries.GetTripTimeBoundsByIDs(ctx, tripIDs)
}

func (tt *timetable) stopTimesForTrips(ctx context.Context, tripIDs []string) ([]gtfsdb.StopTime, error) {
	return tt.manager.GtfsDB.Queries.GetStopTimesForTripIDs(ctx, tripIDs)
}

// blockStopTimes reads only the columns that placing a bus in its block needs.
func (tt *timetable) blockStopTimes(ctx context.Context, tripIDs []string) ([]gtfsdb.GetBlockStopTimesForTripIDsRow, error) {
	return tt.manager.GtfsDB.Queries.GetBlockStopTimesForTripIDs(ctx, tripIDs)
}
