package tripstatus

// PROTOTYPE: copied from internal/restapi (trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// buildTripSchedule returns the trip's schedule (stop times, block
// neighbors, frequency) resolved around serviceDate in the agency's timezone.
// Frequency offsets are added to servicedate.OffsetBase(serviceDate), the
// service-day start, not local midnight.
func (ts *Trips) buildTripSchedule(ctx context.Context, agencyID string, serviceDate time.Time, trip *gtfsdb.Trip, loc *time.Location, currentTime time.Time) (*models.Schedule, error) {
	stopTimes, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
	if err != nil {
		return nil, err
	}

	shapeRows, err := ts.manager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, trip.ID)
	if err != nil {
		slog.Warn(
			"buildTripSchedule: failed to get shape points",
			slog.String("trip_id", trip.ID),
			slog.String("error", err.Error()),
		)
	}

	var shapePoints []gtfs.ShapePoint
	if err == nil && len(shapeRows) > 0 {
		shapePoints = shapeRowsToPoints(shapeRows)
	}

	var nextTripID, previousTripID string
	nextTripID, previousTripID, _, err = ts.nextAndPreviousTripIDs(ctx, trip, agencyID, serviceDate)
	if err != nil {
		return nil, err
	}

	// Batch-fetch all stop coordinates at once
	stopIDs := make([]string, len(stopTimes))
	for i, st := range stopTimes {
		stopIDs[i] = st.StopID
	}

	stops, err := ts.manager.GtfsDB.Queries.GetStopsByIDs(ctx, stopIDs)
	if err != nil {
		return nil, err
	}

	stopCoords := make(map[string]struct{ lat, lon float64 })
	for _, stop := range stops {
		stopCoords[stop.ID] = struct{ lat, lon float64 }{lat: stop.Lat, lon: stop.Lon}
	}

	stopTimesVals := ts.calculateBatchStopDistances(stopTimes, shapePoints, stopCoords, agencyID)

	// Populate frequency data for the schedule sub-object.
	var scheduleFrequency *models.Frequency
	freqRows, freqErr := ts.manager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, trip.ID)
	if freqErr != nil {
		return nil, freqErr
	}
	if len(freqRows) > 0 {
		serviceStart := servicedate.Of(serviceDate).Start(loc)
		converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqRows, serviceStart, currentTime), serviceStart)
		scheduleFrequency = &converted
	}

	return &models.Schedule{
		StopTimes:      stopTimesVals,
		TimeZone:       loc.String(),
		Frequency:      scheduleFrequency,
		NextTripID:     nextTripID,
		PreviousTripID: previousTripID,
	}, nil
}

func (ts *Trips) nextAndPreviousTripIDs(ctx context.Context, trip *gtfsdb.Trip, agencyID string, serviceDate time.Time) (nextTripID string, previousTripID string, stopTimes []gtfsdb.StopTime, err error) {
	if !trip.BlockID.Valid {
		stopTimes, stopErr := ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
		if stopErr != nil {
			return "", "", nil, stopErr
		}
		return "", "", stopTimes, nil
	}

	navResult, err := ts.manager.GtfsDB.Queries.GetNextAndPreviousTripsInBlock(ctx, gtfsdb.GetNextAndPreviousTripsInBlockParams{
		TripID:     trip.ID,
		BlockID:    trip.BlockID,
		ServiceIds: []string{trip.ServiceID},
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			// Real DB error (timeout, connection failure, etc.) — propagate it.
			return "", "", nil, err
		}
		// ErrNoRows: trip not in block for this service date — no prev/next, but
		// still fetch stop times so callers get the schedule for the trip itself.
		stopTimes, stopErr := ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
		if stopErr != nil {
			return "", "", nil, stopErr
		}
		return "", "", stopTimes, nil
	}

	// LAG/LEAD return interface{} (nullable); type-switch to handle both string and []byte
	switch prev := navResult.PrevTripID.(type) {
	case string:
		if prev != "" {
			previousTripID = utils.FormCombinedID(agencyID, prev)
		}
	case []byte:
		if len(prev) > 0 {
			previousTripID = utils.FormCombinedID(agencyID, string(prev))
		}
	case nil:
		// Expected for the first trip in the block.
	default:
		slog.Warn("nextAndPreviousTripIDs: unexpected type for prev_trip_id",
			slog.String("type", fmt.Sprintf("%T", prev)),
			slog.String("trip_id", trip.ID))
	}

	switch next := navResult.NextTripID.(type) {
	case string:
		if next != "" {
			nextTripID = utils.FormCombinedID(agencyID, next)
		}
	case []byte:
		if len(next) > 0 {
			nextTripID = utils.FormCombinedID(agencyID, string(next))
		}
	case nil:
		// Expected for the last trip in the block.
	default:
		slog.Warn("nextAndPreviousTripIDs: unexpected type for next_trip_id",
			slog.String("type", fmt.Sprintf("%T", next)),
			slog.String("trip_id", trip.ID))
	}

	stopTimes, err = ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
	if err != nil {
		return nextTripID, previousTripID, nil, err
	}

	return nextTripID, previousTripID, stopTimes, nil
}

// calculateBatchStopDistances builds a per-stop models.StopTime slice for the
// trip response, filling DistanceAlongTrip via shapematch.StopDistances — the
// same sequence-aware projection the block-level path uses. Sharing that
// projection keeps distanceAlongTrip in trip-details stopTimes consistent
// with distanceFromStop in arrivals responses (they used to drift because
// each path had its own copy of the projection loop, and only one of the
// copies had the loop-route cursor advance).
func (ts *Trips) calculateBatchStopDistances(
	timeStops []gtfsdb.StopTime,
	shapePoints []gtfs.ShapePoint,
	stopCoords map[string]struct{ lat, lon float64 },
	agencyID string,
) []models.StopTime {
	stopTimesList := make([]models.StopTime, 0, len(timeStops))

	// Pre-compute the shape's cumulative distances once so shapematch.StopDistances
	// can operate on them without re-walking the polyline. When the shape is
	// missing / too short, shapematch.StopDistances returns zeros — the response
	// still emits every stop with distanceAlongTrip=0 (same as before).
	var cumulativeDistances []float64
	var distances []float64
	if len(shapePoints) >= 2 {
		cumulativeDistances = shapematch.CumulativeDistances(shapePoints)
	}
	if len(cumulativeDistances) == len(shapePoints) {
		stopByID := stopByIDFromCoords(timeStops, stopCoords)
		distances = shapematch.StopDistances(stopIDsOf(timeStops), stopByID, shapePoints, cumulativeDistances)
	} else {
		distances = make([]float64, len(timeStops))
	}

	for i, stopTime := range timeStops {
		stopTimesList = append(stopTimesList, models.StopTime{
			StopID:              utils.FormCombinedID(agencyID, stopTime.StopID),
			ArrivalTime:         models.NewModelDuration(time.Duration(stopTime.ArrivalTime)),
			DepartureTime:       models.NewModelDuration(time.Duration(stopTime.DepartureTime)),
			StopHeadsign:        nulls.StringOrEmpty(stopTime.StopHeadsign),
			DistanceAlongTrip:   distances[i],
			HistoricalOccupancy: "",
		})
	}
	return stopTimesList
}

// stopByIDFromCoords bridges calculateBatchStopDistances's stopCoords map
// (its callers pass an untyped {lat, lon} pair) to the gtfsdb.Stop shape
// shapematch.StopDistances expects. Only the stops referenced in timeStops
// are added, and any stop whose coords are missing is left out — matching
// shapematch.StopDistances's own "unknown stop → distance 0" branch.
func stopByIDFromCoords(
	timeStops []gtfsdb.StopTime,
	stopCoords map[string]struct{ lat, lon float64 },
) map[string]gtfsdb.Stop {
	out := make(map[string]gtfsdb.Stop, len(stopCoords))
	for _, st := range timeStops {
		if _, done := out[st.StopID]; done {
			continue
		}
		coords, ok := stopCoords[st.StopID]
		if !ok {
			continue
		}
		out[st.StopID] = gtfsdb.Stop{ID: st.StopID, Lat: coords.lat, Lon: coords.lon}
	}
	return out
}
