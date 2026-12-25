package tripstatus

// PROTOTYPE: copied from internal/restapi (trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/utils"
)

// applyStatusStops sets the status's closest and next stops from the vehicle or
// its schedule.
func (ts *Trips) applyStatusStops(
	ctx context.Context,
	status *models.TripStatus,
	input tripStatusInput,
	stopTimes []gtfsdb.StopTime,
	scheduleDeviation int,
) {
	if len(stopTimes) > 0 {
		stopTimesPtrs := make([]*gtfsdb.StopTime, len(stopTimes))
		for i := range stopTimes {
			stopTimesPtrs[i] = &stopTimes[i]
		}
		closestStopID, closestOffset, nextStopID, nextOffset := ts.findStatusStops(ctx, input, stopTimesPtrs, scheduleDeviation)
		if closestStopID != "" {
			status.ClosestStop = utils.FormCombinedID(input.agencyID, closestStopID)
			status.ClosestStopTimeOffset = closestOffset
		}
		if nextStopID != "" {
			status.NextStop = utils.FormCombinedID(input.agencyID, nextStopID)
			status.NextStopTimeOffset = nextOffset
		}
	}

	if status.ClosestStop == "" || status.NextStop == "" {
		ts.fillStopsFromSchedule(ctx, status, input.dbTripID, input.currentTime, input.serviceDate, input.agencyID, stopTimes)
	}
}

// findStatusStops picks the closest and next stops: from the feed when the vehicle
// reports a position, else from the schedule shifted by the trip update's delays.
func (ts *Trips) findStatusStops(
	ctx context.Context,
	input tripStatusInput,
	stopTimesPtrs []*gtfsdb.StopTime,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	vehicle := input.vehicle
	if vehicle != nil && vehicle.Position != nil {
		return ts.findStatusStopsForPosition(ctx, input, stopTimesPtrs, scheduleDeviation)
	}
	stopDelays := ts.stopDelaysFromTripUpdates(input.dbTripID, stopTimesPtrs)
	closestStopID, closestOffset = findClosestStopByTimeWithDelays(input.currentTime, input.serviceDate, stopTimesPtrs, stopDelays)
	nextStopID, nextOffset = findNextStopByTimeWithDelays(input.currentTime, input.serviceDate, stopTimesPtrs, stopDelays)
	return closestStopID, closestOffset, nextStopID, nextOffset
}

// findStatusStopsForPosition picks the closest and next stops for a vehicle with a
// position, from the stop or sequence it reports when it has one.
func (ts *Trips) findStatusStopsForPosition(
	ctx context.Context,
	input tripStatusInput,
	stopTimesPtrs []*gtfsdb.StopTime,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	vehicle, currentTime, serviceDate := input.vehicle, input.currentTime, input.serviceDate
	if vehicle.StopID != nil && *vehicle.StopID != "" {
		closestStopID = *vehicle.StopID
		closestOffset = ts.calculateOffsetForStop(closestStopID, stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
		isStoppedAt := vehicle.CurrentStatus != nil && *vehicle.CurrentStatus == gtfs.CurrentStatus(1)
		if !isStoppedAt {
			return closestStopID, closestOffset, closestStopID, closestOffset
		}
		nextStopID, nextOffset = ts.findNextStopAfter(closestStopID, stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
		return closestStopID, closestOffset, nextStopID, nextOffset
	}
	if vehicle.CurrentStopSequence != nil {
		closestStopID, closestOffset = ts.findClosestStopBySequence(
			stopTimesPtrs, *vehicle.CurrentStopSequence, currentTime, serviceDate, scheduleDeviation,
		)
		nextStopID, nextOffset = ts.findNextStopBySequence(
			ctx, stopTimesPtrs, *vehicle.CurrentStopSequence, currentTime, serviceDate, scheduleDeviation, vehicle, input.tripID,
		)
		return closestStopID, closestOffset, nextStopID, nextOffset
	}
	return ts.findStopsByScheduleDeviation(stopTimesPtrs, currentTime, serviceDate, scheduleDeviation)
}

func (ts *Trips) fillStopsFromSchedule(ctx context.Context, status *models.TripStatus, tripID string, currentTime time.Time, serviceDate time.Time, agencyID string, preloaded []gtfsdb.StopTime) {
	var stopTimes []gtfsdb.StopTime
	if len(preloaded) > 0 {
		stopTimes = preloaded
	} else {
		var err error
		stopTimes, err = ts.manager.GtfsDB.Queries.Memo(ctx).GetStopTimesForTrip(ctx, tripID)
		if err != nil {
			slog.Warn("fillStopsFromSchedule: failed to get stop times",
				slog.String("trip_id", tripID),
				slog.String("error", err.Error()))
			return
		}
	}
	if len(stopTimes) == 0 {
		return
	}

	currentSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	// Dereference schedule deviation safely, default to 0 if not set
	schedDev := int64(status.ScheduleDeviation)

	for i, st := range stopTimes {
		arrivalTime := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
		predictedArrival := arrivalTime + schedDev

		if predictedArrival > currentSeconds {
			if i > 0 && status.ClosestStop == "" {
				status.ClosestStop = utils.FormCombinedID(agencyID, stopTimes[i-1].StopID)
				closestArrival := utils.EffectiveStopTimeSeconds(stopTimes[i-1].ArrivalTime, stopTimes[i-1].DepartureTime)
				status.ClosestStopTimeOffset = int(closestArrival + schedDev - currentSeconds)
			}
			if status.NextStop == "" {
				status.NextStop = utils.FormCombinedID(agencyID, st.StopID)
				status.NextStopTimeOffset = int(predictedArrival - currentSeconds)
			}
			return
		}
	}

	if len(stopTimes) > 0 && status.ClosestStop == "" {
		lastStop := stopTimes[len(stopTimes)-1]
		status.ClosestStop = utils.FormCombinedID(agencyID, lastStop.StopID)
		arrivalTime := utils.EffectiveStopTimeSeconds(lastStop.ArrivalTime, lastStop.DepartureTime)
		status.ClosestStopTimeOffset = int(arrivalTime + schedDev - currentSeconds)
	}
}

// delayedStopTimeSeconds returns the scheduled stop-time in seconds since
// service-date midnight, shifted by whatever real-time delay applies to that
// stop visit. It reports false only for a negative time, which both callers skip.
//
// A stored 0 is 00:00:00. arrival_time and departure_time are NOT NULL, so
// midnight is a real stop, not a missing one.
//
// NOTE: Intentionally prefers DepartureTime over ArrivalTime, unlike
// utils.EffectiveStopTimeSeconds which prefers arrival. When per-stop delays
// are available (from GTFS-RT StopTimeUpdates), departure delays are the more
// relevant metric for predicting when the vehicle leaves a stop.
func delayedStopTimeSeconds(st *gtfsdb.StopTime, stopDelays stopDelaysByStop) (int64, bool) {
	var stopTimeSeconds int64
	fromDeparture := false
	switch {
	case st.DepartureTime > 0:
		stopTimeSeconds = utils.NanosToSeconds(st.DepartureTime)
		fromDeparture = true
	case st.ArrivalTime > 0:
		stopTimeSeconds = utils.NanosToSeconds(st.ArrivalTime)
	case st.ArrivalTime == 0 && st.DepartureTime == 0:
		fromDeparture = true
	default:
		return 0, false
	}

	if delayInfo, exists := stopDelays.For(st.StopID, st.StopSequence); exists {
		if fromDeparture && delayInfo.DepartureDelay != 0 {
			stopTimeSeconds += delayInfo.DepartureDelay
		} else if delayInfo.ArrivalDelay != 0 {
			stopTimeSeconds += delayInfo.ArrivalDelay
		}
	}
	return stopTimeSeconds, true
}

func findClosestStopByTimeWithDelays(currentTime time.Time, serviceDate time.Time, stopTimes []*gtfsdb.StopTime, stopDelays stopDelaysByStop) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	var minTimeDiff int64 = math.MaxInt64
	var closestStopTimeSeconds int64

	for _, st := range stopTimes {
		stopTimeSeconds, usable := delayedStopTimeSeconds(st, stopDelays)
		if !usable {
			continue
		}

		timeDiff := int64(math.Abs(float64(currentTimeSeconds - stopTimeSeconds)))
		if timeDiff < minTimeDiff {
			minTimeDiff = timeDiff
			stopID = st.StopID
			closestStopTimeSeconds = stopTimeSeconds
		}
	}

	if stopID != "" {
		offset = int(closestStopTimeSeconds - currentTimeSeconds)
	}

	return
}

func findNextStopByTimeWithDelays(currentTime time.Time, serviceDate time.Time, stopTimes []*gtfsdb.StopTime, stopDelays stopDelaysByStop) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	var minTimeDiff int64 = math.MaxInt64
	var nextStopTimeSeconds int64

	for _, st := range stopTimes {
		stopTimeSeconds, usable := delayedStopTimeSeconds(st, stopDelays)
		if !usable {
			continue
		}

		if stopTimeSeconds > currentTimeSeconds {
			timeDiff := stopTimeSeconds - currentTimeSeconds
			if timeDiff < minTimeDiff {
				minTimeDiff = timeDiff
				stopID = st.StopID
				nextStopTimeSeconds = stopTimeSeconds
			}
		}
	}

	if stopID != "" {
		offset = int(nextStopTimeSeconds - currentTimeSeconds)
	}

	return
}

func (ts *Trips) calculateOffsetForStop(
	stopID string,
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) int {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for _, st := range stopTimes {
		if st.StopID == stopID {
			stopTimeSeconds := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
			predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
			return int(predictedArrival - currentTimeSeconds)
		}
	}

	return 0
}

func (ts *Trips) findNextStopAfter(
	currentStopID string,
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (stopID string, offset int) {
	if len(stopTimes) == 0 {
		return "", 0
	}

	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for i, st := range stopTimes {
		if st.StopID == currentStopID {
			if i+1 < len(stopTimes) {
				nextSt := stopTimes[i+1]
				stopTimeSeconds := utils.EffectiveStopTimeSeconds(nextSt.ArrivalTime, nextSt.DepartureTime)
				predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
				return nextSt.StopID, int(predictedArrival - currentTimeSeconds)
			}
			break
		}
	}

	return "", 0
}

func (ts *Trips) findStopsByScheduleDeviation(
	stopTimes []*gtfsdb.StopTime,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (closestStopID string, closestOffset int, nextStopID string, nextOffset int) {
	if len(stopTimes) == 0 {
		return "", 0, "", 0
	}

	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)
	effectiveScheduleTime := currentTimeSeconds - int64(scheduleDeviation)

	var closestStop *gtfsdb.StopTime
	var closestTimeDiff int64 = math.MaxInt64
	var closestIndex int

	for i, st := range stopTimes {
		stopTime := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)

		timeDiff := stopTime - effectiveScheduleTime
		if timeDiff < 0 {
			timeDiff = -timeDiff
		}

		if timeDiff < closestTimeDiff {
			closestTimeDiff = timeDiff
			closestStop = st
			closestIndex = i
		}
	}

	if closestStop == nil {
		return "", 0, "", 0
	}

	closestStopID = closestStop.StopID

	closestStopTime := utils.EffectiveStopTimeSeconds(closestStop.ArrivalTime, closestStop.DepartureTime)
	predictedClosestArrival := closestStopTime + int64(scheduleDeviation)
	closestOffset = int(predictedClosestArrival - currentTimeSeconds)

	if closestIndex+1 < len(stopTimes) {
		nextSt := stopTimes[closestIndex+1]
		nextStopID = nextSt.StopID

		nextStopTime := utils.EffectiveStopTimeSeconds(nextSt.ArrivalTime, nextSt.DepartureTime)
		predictedNextArrival := nextStopTime + int64(scheduleDeviation)
		nextOffset = int(predictedNextArrival - currentTimeSeconds)
	}

	return closestStopID, closestOffset, nextStopID, nextOffset
}

func (ts *Trips) findClosestStopBySequence(
	stopTimes []*gtfsdb.StopTime,
	currentStopSequence uint32,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	for _, st := range stopTimes {
		if uint32(st.StopSequence) == currentStopSequence {
			stopTimeSeconds := utils.EffectiveStopTimeSeconds(st.ArrivalTime, st.DepartureTime)
			predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
			return st.StopID, int(predictedArrival - currentTimeSeconds)
		}
	}

	return "", 0
}

func (ts *Trips) findNextStopBySequence(
	ctx context.Context,
	stopTimes []*gtfsdb.StopTime,
	currentStopSequence uint32,
	currentTime time.Time,
	serviceDate time.Time,
	scheduleDeviation int,
	vehicle *gtfs.Vehicle,
	tripID string,
) (stopID string, offset int) {
	currentTimeSeconds := utils.CalculateSecondsSinceServiceDate(currentTime, serviceDate)

	isAtCurrentStop := vehicle != nil && vehicle.CurrentStatus != nil &&
		*vehicle.CurrentStatus == gtfs.CurrentStatus(1)

	for i, st := range stopTimes {
		if uint32(st.StopSequence) == currentStopSequence {
			var nextStop *gtfsdb.StopTime

			if isAtCurrentStop {
				if i+1 < len(stopTimes) {
					nextStop = stopTimes[i+1]
				} else {
					nextStop = ts.getFirstStopOfNextTripInBlock(ctx, tripID)
				}
			} else {
				nextStop = st
			}

			if nextStop != nil {
				stopTimeSeconds := utils.EffectiveStopTimeSeconds(nextStop.ArrivalTime, nextStop.DepartureTime)
				predictedArrival := stopTimeSeconds + int64(scheduleDeviation)
				return nextStop.StopID, int(predictedArrival - currentTimeSeconds)
			}
		}
	}

	return "", 0
}

// getFirstStopOfNextTripInBlock uses LEAD() window function to find the next trip
// in the block and directly fetches its first stop in a single SQL query.
func (ts *Trips) getFirstStopOfNextTripInBlock(ctx context.Context, currentTripID string) *gtfsdb.StopTime {
	trip, err := ts.manager.GtfsDB.Queries.GetTrip(ctx, currentTripID)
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
	stopTime, err := ts.manager.GtfsDB.Queries.GetFirstStopOfNextTripInBlock(ctx, gtfsdb.GetFirstStopOfNextTripInBlockParams{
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
