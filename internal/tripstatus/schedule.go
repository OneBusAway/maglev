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

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/shapematch"
	"maglev.onebusaway.org/internal/utils"
)

// namedSchedule is a schedule, with the plain ID of each stop and trip it names.
type namedSchedule struct {
	*models.Schedule
	stopIDs                    []string
	nextTripID, previousTripID string // empty if there is none
}

// buildTripSchedule returns the trip's schedule (stop times, block
// neighbors, frequency) resolved around serviceDate in the agency's timezone.
// Frequency offsets are added to servicedate.OffsetBase(serviceDate), the
// service-day start, not local midnight.
func (tt *timetable) buildTripSchedule(ctx context.Context, agencyID string, serviceDate time.Time, trip *gtfsdb.Trip, loc *time.Location, currentTime time.Time) (*namedSchedule, error) {
	stopTimes, err := tt.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, trip.ID)
	if err != nil {
		return nil, err
	}

	var shape *shapematch.Shape
	shapeRows, err := tt.manager.GtfsDB.Queries.Memo(ctx).GetShapePointsByTripID(ctx, trip.ID)
	if err != nil {
		slog.Warn(
			"buildTripSchedule: failed to get shape points",
			slog.String("trip_id", trip.ID),
			slog.String("error", err.Error()),
		)
	} else {
		shape = shapeOf(shapeRows)
	}

	nextTripID, previousTripID, err := tt.nextAndPreviousTripIDs(ctx, trip)
	if err != nil {
		return nil, err
	}

	// Batch-fetch all stop coordinates at once
	stopIDs := stopIDsOf(stopTimes)
	stops, err := tt.manager.GtfsDB.Queries.GetStopsByIDs(ctx, stopIDs)
	if err != nil {
		return nil, err
	}
	stopByID := make(map[string]gtfsdb.Stop, len(stops))
	for _, stop := range stops {
		stopByID[stop.ID] = stop
	}

	// Populate frequency data for the schedule sub-object.
	var scheduleFrequency *models.Frequency
	freqRows, freqErr := tt.manager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, trip.ID)
	if freqErr != nil {
		return nil, freqErr
	}
	if len(freqRows) > 0 {
		serviceStart := servicedate.Of(serviceDate).Start(loc)
		converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqRows, serviceStart, currentTime), serviceStart)
		scheduleFrequency = &converted
	}

	return &namedSchedule{
		Schedule: &models.Schedule{
			StopTimes:      publishedStopTimes(agencyID, stopTimes, shape.StopDistances(stopIDs, stopByID)),
			TimeZone:       loc.String(),
			Frequency:      scheduleFrequency,
			NextTripID:     utils.FormCombinedID(agencyID, nextTripID),
			PreviousTripID: utils.FormCombinedID(agencyID, previousTripID),
		},
		stopIDs:        stopIDs,
		nextTripID:     nextTripID,
		previousTripID: previousTripID,
	}, nil
}

// nextAndPreviousTripIDs returns the plain IDs of the trips after and before this
// one in its block. An ID is empty if there is no such trip.
func (tt *timetable) nextAndPreviousTripIDs(ctx context.Context, trip *gtfsdb.Trip) (next, previous string, err error) {
	if !trip.BlockID.Valid {
		return "", "", nil
	}
	neighbors, err := tt.manager.GtfsDB.Queries.GetNextAndPreviousTripsInBlock(ctx, gtfsdb.GetNextAndPreviousTripsInBlockParams{
		TripID:     trip.ID,
		BlockID:    trip.BlockID,
		ServiceIds: []string{trip.ServiceID},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return neighborTripID(trip.ID, neighbors.NextTripID), neighborTripID(trip.ID, neighbors.PrevTripID), nil
}

// neighborTripID reads a trip ID from LAG or LEAD, which sqlc types as any. It is
// nil at either end of the block.
func neighborTripID(tripID string, value any) string {
	switch id := value.(type) {
	case nil:
		return ""
	case string:
		return id
	case []byte:
		return string(id)
	default:
		slog.Warn("nextAndPreviousTripIDs: unexpected type for a trip ID",
			slog.String("type", fmt.Sprintf("%T", value)),
			slog.String("trip_id", tripID))
		return ""
	}
}

func publishedStopTimes(agencyID string, stopTimes []gtfsdb.StopTime, distances []float64) []models.StopTime {
	published := make([]models.StopTime, len(stopTimes))
	for i, stopTime := range stopTimes {
		published[i] = models.StopTime{
			StopID:              utils.FormCombinedID(agencyID, stopTime.StopID),
			ArrivalTime:         models.NewModelDuration(time.Duration(stopTime.ArrivalTime)),
			DepartureTime:       models.NewModelDuration(time.Duration(stopTime.DepartureTime)),
			StopHeadsign:        nulls.StringOrEmpty(stopTime.StopHeadsign),
			DistanceAlongTrip:   distances[i],
			HistoricalOccupancy: "",
		}
	}
	return published
}
