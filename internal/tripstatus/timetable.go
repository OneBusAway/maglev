package tripstatus

// PROTOTYPE: copied from internal/restapi (scheduled_block_helper.go, shape_distance_helpers.go,
// trips_for_location_handler.go, trips_helper.go, vehicles_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// timetable reads the static feed: a trip's stops, shape, frequencies, agency and
// neighbors in its block.
type timetable struct {
	manager *internalgtfs.Manager
	// tripAgencies memoizes tripAgencyID, which building a trip-update vehicle
	// makes for each named update on the block.
	tripAgencies map[string]tripAgency
}

func newTimetable(manager *internalgtfs.Manager) *timetable {
	return &timetable{manager: manager, tripAgencies: make(map[string]tripAgency)}
}

type tripAgency struct {
	agencyID string
	known    bool
}

// fetchStopCoords fetches the unique stops in stopIDs, batching
// the lookup so an unbounded caller — the scheduled-position candidate set
// among them — cannot overflow the bind variable limit. Returns the error on
// failure; a request-path caller should propagate it rather than degrade
// silently. Block-snapshot callers that intentionally tolerate a degraded
// result discard the error explicitly at the call site.
func (tt *timetable) fetchStopCoords(
	ctx context.Context,
	stopIDs []string,
) (map[string]gtfsdb.Stop, error) {
	seen := make(map[string]struct{}, len(stopIDs))
	ids := make([]string, 0, len(stopIDs))
	for _, stopID := range stopIDs {
		if _, ok := seen[stopID]; ok {
			continue
		}
		seen[stopID] = struct{}{}
		ids = append(ids, stopID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	stops, err := utils.QueryInBatches(ctx, ids, tt.manager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		slog.Warn("fetchStopCoords: GetStopsByIDs failed",
			slog.Int("stop_count", len(ids)), slog.String("error", err.Error()))
		return nil, err
	}
	byID := make(map[string]gtfsdb.Stop, len(stops))
	for _, s := range stops {
		byID[s.ID] = s
	}
	return byID, nil
}

// stopIDsOf returns each stop time's stop ID, in order.
func stopIDsOf(stopTimes []gtfsdb.StopTime) []string {
	stopIDs := make([]string, len(stopTimes))
	for i, stopTime := range stopTimes {
		stopIDs[i] = stopTime.StopID
	}
	return stopIDs
}

// shapeOf returns the shape through a trip's shape rows. Its distances are
// measured, since the rows carry no shape_dist_traveled.
func shapeOf(rows []gtfsdb.GetShapePointsByTripIDRow) *shapematch.Shape {
	points := make([]gtfs.ShapePoint, len(rows))
	for i, row := range rows {
		points[i] = gtfs.ShapePoint{Latitude: row.Lat, Longitude: row.Lon}
	}
	return shapematch.New(points)
}

// shapePointsByShapeIDs returns the points of each shape, keyed by shape ID.
// A shape with no points is absent.
func (tt *timetable) shapePointsByShapeIDs(ctx context.Context, shapeIDs []string) (map[string][]gtfs.ShapePoint, error) {
	byID := make(map[string][]gtfs.ShapePoint, len(shapeIDs))
	if len(shapeIDs) == 0 {
		return byID, nil
	}

	shapePoints, err := utils.QueryInBatches(ctx, shapeIDs, tt.manager.GtfsDB.Queries.GetShapePointsByIDs)
	if err != nil {
		return nil, err
	}
	for _, point := range shapePoints {
		byID[point.ShapeID] = append(byID[point.ShapeID], gtfs.ShapePoint{
			Latitude:  point.Lat,
			Longitude: point.Lon,
		})
	}
	return byID, nil
}

// activeTripAgencyID returns the agency that owns bareTripID in the static
// GTFS (the agency of its route). That is the agency references emit the trip
// under, so combined active-trip IDs built with it always resolve — matching
// Java, which sets activeTripId from the active TripBean's own agency
// (BeanFactoryV2.getTripStatus). Falls back to fallbackAgency when the trip
// or its route is unknown.
func (tt *timetable) activeTripAgencyID(ctx context.Context, bareTripID, fallbackAgency string) string {
	memo := tt.manager.GtfsDB.Queries.Memo(ctx)
	trip, err := memo.GetTrip(ctx, bareTripID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Debug("failed to query trip for active trip agency", "trip_id", bareTripID, "error", err)
		}
		return fallbackAgency
	}
	route, err := memo.GetRoute(ctx, trip.RouteID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Debug("failed to query route for active trip agency", "route_id", trip.RouteID, "error", err)
		}
		return fallbackAgency
	}
	return route.AgencyID
}

// statusLookupTripID determines which trip ID to use for DB lookups (stop times,
// shapes, etc.). Usually activeTripRawID (which may differ from tripID when a
// vehicle is reassigned to a different trip in the same block). For DUPLICATED
// trips, activeTripRawID may be a synthetic ID not in the DB, so fall back to tripID.
func (tt *timetable) statusLookupTripID(ctx context.Context, activeTripRawID, tripID string) string {
	if activeTripRawID == tripID {
		return activeTripRawID
	}
	_, lookupErr := tt.manager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, activeTripRawID)
	if lookupErr == nil {
		return activeTripRawID
	}
	if !errors.Is(lookupErr, sql.ErrNoRows) {
		slog.Warn("BuildTripStatus: failed to resolve active trip ID, falling back to trip ID",
			slog.String("active_trip_id", activeTripRawID),
			slog.String("trip_id", tripID),
			slog.String("error", lookupErr.Error()))
	}
	return tripID
}

// statusStopTimes returns the trip's stop times. A failed query logs and returns
// none, so the status falls back to what it can report without them.
func (tt *timetable) statusStopTimes(ctx context.Context, dbTripID string) []gtfsdb.StopTime {
	stopTimes, err := tt.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get stop times",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return stopTimes
}

// statusShape returns the trip's shape. A failed query logs and returns one with
// no points, so the status falls back to what it can report without them.
func (tt *timetable) statusShape(ctx context.Context, dbTripID string) *shapematch.Shape {
	shapeRows, err := tt.manager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, dbTripID)
	if err != nil {
		slog.Warn("buildTripStatusCore: failed to get shape points",
			slog.String("trip_id", dbTripID),
			slog.String("error", err.Error()))
	}
	return shapeOf(shapeRows)
}

// frequencyForEntry returns the frequency row whose window contains
// currentTime (earliest when none matches), from freqMap or a per-trip
// fallback query. Empty results yield nil; DB errors propagate.
func (tt *timetable) frequencyForEntry(ctx context.Context, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceDate, currentTime time.Time) (*models.Frequency, error) {
	freqs, ok := freqMap[tripID]
	if !ok {
		rows, err := tt.manager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
		if err != nil {
			return nil, err
		}
		freqs = rows
		if freqMap != nil {
			freqMap[tripID] = rows
		}
	}
	if len(freqs) == 0 {
		return nil, nil
	}
	converted := models.NewFrequencyFromDB(*selectFrequency(freqs, serviceDate, currentTime), serviceDate)
	return &converted, nil
}

// selectFrequency returns the row whose [start_time, end_time) window
// contains effectiveTime, falling back to freqs[0].
func selectFrequency(freqs []gtfsdb.Frequency, serviceDate, effectiveTime time.Time) *gtfsdb.Frequency {
	return selectFrequencyFromStart(freqs, servicedate.OffsetBase(serviceDate), effectiveTime)
}

// selectFrequencyFromStart is selectFrequency with the windows measured from serviceStart.
func selectFrequencyFromStart(freqs []gtfsdb.Frequency, serviceStart, effectiveTime time.Time) *gtfsdb.Frequency {
	for i := range freqs {
		start := serviceStart.Add(time.Duration(freqs[i].StartTime))
		end := serviceStart.Add(time.Duration(freqs[i].EndTime))
		if !effectiveTime.Before(start) && effectiveTime.Before(end) {
			return &freqs[i]
		}
	}
	return &freqs[0]
}

// getFirstStopOfNextTripInBlock uses LEAD() window function to find the next trip
// in the block and directly fetches its first stop in a single SQL query.
func (tt *timetable) getFirstStopOfNextTripInBlock(ctx context.Context, currentTripID string) *gtfsdb.StopTime {
	trip, err := tt.manager.GtfsDB.Queries.GetTrip(ctx, currentTripID)
	if err != nil {
		slog.Warn("getFirstStopOfNextTripInBlock: failed to get trip",
			slog.String("trip_id", currentTripID),
			slog.String("error", err.Error()))
		return nil
	}
	if !trip.BlockID.Valid {
		return nil
	}

	// Use optimized query with LEAD() window function
	stopTime, err := tt.manager.GtfsDB.Queries.GetFirstStopOfNextTripInBlock(ctx, gtfsdb.GetFirstStopOfNextTripInBlockParams{
		BlockID:    trip.BlockID,
		ServiceIds: []string{trip.ServiceID},
		TripID:     currentTripID,
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("getFirstStopOfNextTripInBlock: query failed",
				slog.String("trip_id", currentTripID),
				slog.String("block_id", nulls.StringOrEmpty(trip.BlockID)),
				slog.String("error", err.Error()))
		}
		return nil
	}

	return &stopTime
}

// tripAgencyID returns the agency of tripID's route. It is memoized per
// trip.
func (tt *timetable) tripAgencyID(ctx context.Context, tripID string) (string, bool) {
	agency, cached := tt.tripAgencies[tripID]
	if !cached {
		agency.agencyID, agency.known = tt.loadTripAgencyID(ctx, tripID)
		tt.tripAgencies[tripID] = agency
	}
	return agency.agencyID, agency.known
}

func (tt *timetable) loadTripAgencyID(ctx context.Context, tripID string) (string, bool) {
	trip, err := tt.manager.GtfsDB.Queries.GetTrip(ctx, tripID)
	if err != nil {
		return "", false
	}
	route, err := tt.manager.GtfsDB.Queries.GetRoute(ctx, trip.RouteID)
	if err != nil {
		return "", false
	}
	return route.AgencyID, true
}
