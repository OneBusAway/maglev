package restapi

import (
	"cmp"
	"context"
	"database/sql"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// scheduleForStopHandler returns the full schedule for a stop on a given date,
// including arrival and departure times grouped by route.
func (api *RestAPI) scheduleForStopHandler(w http.ResponseWriter, r *http.Request) {
	includeReferences, referenceErrors := ShouldIncludeReferences(r, nil)
	if len(referenceErrors) > 0 {
		api.validationErrorResponse(w, r, referenceErrors)
		return
	}

	agencyID, stopID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	reqLogger := logging.ForComponent(ctx, "http_server")

	// Get the date parameter or use current date
	dateParam := r.URL.Query().Get("date")

	// An unparseable date is a field error even when the ID resolves to nothing, so it has
	// to be caught before the agency lookup below. Resolving the date to a service date
	// needs that agency's timezone, so the parse itself stays where it is.
	if dateParam != "" {
		if err := utils.ValidateServiceDate(dateParam); err != nil {
			api.validationErrorResponse(w, r, map[string][]string{"date": {err.Error()}})
			return
		}
	}

	agency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, agencyID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	loc, err := loadAgencyLocation(agency.ID, agency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	now := api.Clock.Now().In(loc)
	serviceDay := serviceDayFromQueryDate(dateParam, loc, now)
	// GTFS offsets are added to the service-day start. entry.date is the
	// requested instant: a YYYY-MM-DD date echoes local midnight.
	serviceStart := serviceDay.Start(loc)
	var responseDate int64

	if dateParam == "" {
		// Echo current wall-clock time if omitted
		responseDate = now.UnixMilli()
	} else if unixMillis, err := strconv.ParseInt(dateParam, 10, 64); err == nil {
		// Echo the exact Unix timestamp if provided
		responseDate = unixMillis
	} else {
		responseDate = serviceDay.Midnight(loc).UnixMilli()
	}

	targetDate := serviceDay.String()
	weekday := strings.ToLower(serviceDay.Weekday().String())

	// Verify stop exists
	stop, err := api.GtfsManager.GtfsDB.Queries.GetStop(ctx, stopID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	routesForStop, err := api.GtfsManager.GtfsDB.Queries.GetRoutesForStop(ctx, stopID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Natural-sort by short name (falling back to long name, then agency/route ID) so that
	// stopRouteSchedules can later be emitted in this same order, per spec.
	utils.SortRoutesForStopRowsByName(routesForStop)

	routeIDs := make([]string, 0, len(routesForStop))
	for _, rt := range routesForStop {
		routeIDs = append(routeIDs, rt.ID)
	}

	// A stop with no routes falls through the normal path: GetScheduleForStopOnDate
	// expands an empty route ID slice to IN (NULL) and returns no rows.
	params := gtfsdb.GetScheduleForStopOnDateParams{
		StopID:     stopID,
		TargetDate: targetDate,
		Weekday:    weekday,
		RouteIds:   routeIDs,
	}
	scheduleRows, err := api.GtfsManager.GtfsDB.Queries.GetScheduleForStopOnDate(ctx, params)

	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Extract unique block IDs directly from the scheduled rows
	uniqueBlockIDsMap := make(map[string]bool)
	for _, row := range scheduleRows {
		if blockID := nulls.StringOrEmpty(row.BlockID); blockID != "" {
			uniqueBlockIDsMap[blockID] = true
		}
	}

	// Batch fetch all trips within the identified blocks for the active service day
	// This allows us to establish the chronological sequence of trips per vehicle
	activeServiceBlockTripsMap := make(map[blockTripsKey][]gtfsdb.GetTripsByBlockIDsRow)
	uniqueBlockIDs := make([]sql.NullString, 0, len(uniqueBlockIDsMap))
	for blockID := range uniqueBlockIDsMap {
		uniqueBlockIDs = append(uniqueBlockIDs, nulls.String(blockID))
	}

	if len(uniqueBlockIDs) > 0 {
		activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, targetDate)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
		if len(activeServiceIDs) > 0 {
			blockTrips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByBlockIDs(ctx, gtfsdb.GetTripsByBlockIDsParams{
				BlockIds:   uniqueBlockIDs,
				ServiceIds: activeServiceIDs,
			})
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}
			// Group trips by agency and block ID, as Java keys blocks. The underlying query
			// inherently sorts by min_arrival_time ASC.
			for _, bt := range blockTrips {
				key := blockTripsKey{agencyID: bt.AgencyID, blockID: nulls.StringOrEmpty(bt.BlockID)}
				activeServiceBlockTripsMap[key] = append(activeServiceBlockTripsMap[key], bt)
			}
		}
	}

	// Batch-fetch frequencies for trips in this schedule (avoid N+1).
	freqMap := make(map[string][]gtfsdb.Frequency)
	if len(scheduleRows) > 0 {
		tripIDSet := make(map[string]bool, len(scheduleRows))
		for _, row := range scheduleRows {
			tripIDSet[row.TripID] = true
		}
		tripIDs := make([]string, 0, len(tripIDSet))
		for tripID := range tripIDSet {
			tripIDs = append(tripIDs, tripID)
		}
		var freqErr error
		freqMap, freqErr = api.fetchFrequenciesForTrips(ctx, tripIDs)
		if freqErr != nil {
			api.serverErrorResponse(w, r, freqErr)
			return
		}
	}

	firstStopDepartureByTrip, err := api.fetchFirstStopDepartureTimesForExactTrips(ctx, freqMap)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Group schedule data by route -> direction -> slice of stop times, and track
	// per-direction headsign vote counts, per spec steps 6-7.
	routeDirectionScheduleMap, routeDirectionFrequencyMap, routeDirectionHeadsignCounts, err := groupScheduleRowsByRouteAndDirection(
		ctx, scheduleRows, scheduleRowContext{
			agencyID:                   agencyID,
			startOfDay:                 serviceStart,
			serviceStart:               serviceStart,
			activeServiceBlockTripsMap: activeServiceBlockTripsMap,
			freqMap:                    freqMap,
			firstStopDepartureByTrip:   firstStopDepartureByTrip,
			logger:                     reqLogger,
		},
	)
	if err != nil {
		api.clientCanceledResponse(w, r, err)
		return
	}

	// Build the route schedules in the natural-sort order established above (spec step 10):
	// by route short name, falling back to long name, then agency/route ID.
	var routeSchedules []models.StopRouteSchedule
	for _, rt := range routesForStop {
		combinedRouteID := utils.FormCombinedID(rt.AgencyID, rt.ID)
		directionMap, hasStopTimes := routeDirectionScheduleMap[combinedRouteID]
		frequencyMap, hasFrequencies := routeDirectionFrequencyMap[combinedRouteID]
		if !hasStopTimes && !hasFrequencies {
			continue
		}

		// Iterate the union of direction IDs: frequency-only directions still need a group.
		dirIDs := make(map[string]bool, len(directionMap)+len(frequencyMap))
		for dirID := range directionMap {
			dirIDs[dirID] = true
		}
		for dirID := range frequencyMap {
			dirIDs[dirID] = true
		}

		var directionSchedules []models.StopRouteDirectionSchedule

		// Iterate in sorted direction-ID order so headsign ties deterministically
		// keep direction "0" before "1" instead of depending on map order.
		for _, dirID := range slices.Sorted(maps.Keys(dirIDs)) {
			tripHeadsign := pluralityHeadsign(routeDirectionHeadsignCounts, combinedRouteID, dirID)

			frequencies := frequencyMap[dirID]
			// Java OBA orders scheduleFrequencies by start time (FrequencyBeanComparator).
			slices.SortStableFunc(frequencies, func(a, b models.ScheduleFrequency) int {
				return cmp.Compare(a.StartTime.UnixMilli(), b.StartTime.UnixMilli())
			})

			stopTimes := directionMap[dirID]
			if stopTimes == nil {
				stopTimes = []models.ScheduleStopTime{}
			} else {
				slices.SortStableFunc(stopTimes, func(a, b models.ScheduleStopTime) int {
					return cmp.Compare(a.DepartureTime, b.DepartureTime)
				})
			}
			directionSchedule := models.NewStopRouteDirectionSchedule(tripHeadsign, stopTimes, frequencies)
			directionSchedules = append(directionSchedules, directionSchedule)
		}

		// Sort direction groups alphabetically by headsign
		slices.SortStableFunc(directionSchedules, func(a, b models.StopRouteDirectionSchedule) int {
			return cmp.Compare(a.TripHeadsign, b.TripHeadsign)
		})

		routeSchedule := models.NewStopRouteSchedule(combinedRouteID, directionSchedules)
		routeSchedules = append(routeSchedules, routeSchedule)
	}

	// Create the entry
	combinedStopID := utils.FormCombinedID(agencyID, stopID)
	entry := models.NewScheduleForStopEntry(combinedStopID, responseDate, routeSchedules)

	references := models.NewEmptyReferences()
	if includeReferences {
		references, err = api.buildScheduleForStopReferences(ctx, agencyID, stop, routesForStop)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}

	// Create and send response
	response := models.NewEntryResponse(entry, *references, api.Clock)
	api.sendResponse(w, r, response)
}

// buildScheduleForStopReferences builds the agency, route, and stop references
// for the schedule-for-stop entry. Only called when includeReferences=true.
// References describe the routes serving the stop, not just the ones running on
// the queried date, so they stay populated on dates with no active service.
func (api *RestAPI) buildScheduleForStopReferences(
	ctx context.Context,
	agencyID string,
	stop gtfsdb.Stop,
	routesForStop []gtfsdb.GetRoutesForStopRow,
) (*models.ReferencesModel, error) {
	routeRefs, agencyIDs := buildRouteRefs(routesForStop)

	agencyRefs, err := api.fetchAgencyRefs(ctx, agencyIDs)
	if err != nil {
		return nil, err
	}

	combinedRouteIDs := make([]string, 0, len(routesForStop))
	for _, route := range routesForStop {
		combinedRouteIDs = append(combinedRouteIDs, utils.FormCombinedID(route.AgencyID, route.ID))
	}

	queried := buildQueriedStopRef(agencyID, stop, combinedRouteIDs)
	references := models.NewEmptyReferences()
	references.Routes = utils.MapValues(routeRefs)
	references.Agencies = utils.MapValues(agencyRefs)
	references.Stops = append(references.Stops, queried)
	if err := api.mergeParentStopsIntoReferences(ctx, references, []models.Stop{queried}, agencyID); err != nil {
		return nil, err
	}

	return references, nil
}

// buildRouteRefs converts the stop's routes into a combined-ID-keyed reference map,
// alongside the distinct agency IDs those routes belong to.
func buildRouteRefs(routesForStop []gtfsdb.GetRoutesForStopRow) (map[string]models.Route, []string) {
	routeRefs := make(map[string]models.Route, len(routesForStop))
	agencyIDs := make([]string, 0, len(routesForStop))
	seenAgencies := make(map[string]bool, len(routesForStop))

	for _, route := range routesForStop {
		combinedRouteID := utils.FormCombinedID(route.AgencyID, route.ID)
		routeRefs[combinedRouteID] = models.NewRoute(
			combinedRouteID,
			route.AgencyID,
			nulls.StringOrEmpty(route.ShortName),
			nulls.StringOrEmpty(route.LongName),
			nulls.StringOrEmpty(route.Desc),
			models.RouteType(route.Type),
			nulls.StringOrEmpty(route.Url),
			nulls.StringOrEmpty(route.Color),
			nulls.StringOrEmpty(route.TextColor))

		if !seenAgencies[route.AgencyID] {
			seenAgencies[route.AgencyID] = true
			agencyIDs = append(agencyIDs, route.AgencyID)
		}
	}

	return routeRefs, agencyIDs
}

// fetchAgencyRefs batch-fetches agencies by ID and builds their
// ID-keyed reference map.
func (api *RestAPI) fetchAgencyRefs(ctx context.Context, agencyIDs []string) (map[string]models.AgencyReference, error) {
	agencyRefs := make(map[string]models.AgencyReference, len(agencyIDs))
	if len(agencyIDs) == 0 {
		return agencyRefs, nil
	}

	fetchedAgencies, err := api.GtfsManager.GtfsDB.Queries.GetAgenciesByIDs(ctx, agencyIDs)
	if err != nil {
		return nil, err
	}

	for _, a := range fetchedAgencies {
		agencyRefs[a.ID] = models.AgencyReferenceFromDatabase(&a)
	}

	return agencyRefs, nil
}

// buildQueriedStopRef builds the full stop reference for the queried stop.
func buildQueriedStopRef(agencyID string, stop gtfsdb.Stop, combinedRouteIDs []string) models.Stop {
	s := models.NewStop(
		nulls.StringOrNonEmpty(stop.Code, stop.ID),
		nulls.StringOrEmpty(stop.Direction),
		utils.FormCombinedID(agencyID, stop.ID),
		nulls.StringOrEmpty(stop.Name),
		parentStationID(agencyID, stop),
		utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stop.WheelchairBoarding)),
		stop.Lat,
		stop.Lon,
		int(stop.LocationType.Int64),
		combinedRouteIDs,
		combinedRouteIDs,
	)
	s.TTSStopName = nulls.StringOrEmpty(stop.TtsStopName)
	return s
}

// scheduleRowContext holds the values that stay constant across every row while building
// a stop's schedule, so callers don't have to thread each one individually through the
// row-building helpers below.
type scheduleRowContext struct {
	// agencyID is the requested stop's agency. Route and trip IDs use each row's own AgencyID; agencyID still names the serviceId, matching Java's feed-default-agency service naming (#2174).
	agencyID string
	// startOfDay is the service-day start (noon minus twelve hours), the base GTFS offsets are added to.
	startOfDay time.Time
	// serviceStart is noon less twelve hours on the service date, the base for stop time offsets.
	serviceStart time.Time
	// activeServiceBlockTripsMap maps agency and block ID to that block's trips, already filtered to
	// the queried date's active service IDs (see GetActiveServiceIDsForDate). The name is
	// load-bearing: blockBoundaries's first/last-in-block comparisons are only correct
	// against a map pre-filtered this way.
	activeServiceBlockTripsMap map[blockTripsKey][]gtfsdb.GetTripsByBlockIDsRow
	// freqMap maps trip ID to its frequency rows: exact_times=0 trips emit
	// scheduleFrequencies; exact_times=1 trips expand into stop times.
	freqMap map[string][]gtfsdb.Frequency
	// firstStopDepartureByTrip maps trip ID to the departure time of its first stop
	// (by stop_sequence), used as the offset base for exact_times=1 expansion.
	firstStopDepartureByTrip map[string]int64
	// logger reports malformed GTFS data; nil in tests.
	logger *slog.Logger
}

// fetchFirstStopDepartureTimesForExactTrips returns the first stop's
// departure_time (nanoseconds since midnight) for each trip in freqMap that has
// at least one exact_times=1 frequency entry.
func (api *RestAPI) fetchFirstStopDepartureTimesForExactTrips(ctx context.Context, freqMap map[string][]gtfsdb.Frequency) (map[string]int64, error) {
	var exactTripIDs []string
	for tripID, freqs := range freqMap {
		for _, freq := range freqs {
			if freq.ExactTimes != 0 {
				exactTripIDs = append(exactTripIDs, tripID)
				break
			}
		}
	}
	if len(exactTripIDs) == 0 {
		return nil, nil
	}

	rows, err := utils.QueryInBatches(ctx, exactTripIDs, api.GtfsManager.GtfsDB.Queries.GetFirstStopDepartureTimesForTrips)
	if err != nil {
		return nil, err
	}
	firstDepartures := make(map[string]int64, len(rows))
	for _, row := range rows {
		firstDepartures[row.TripID] = row.DepartureTime
	}
	return firstDepartures, nil
}

// routeDirection keys per-route, per-direction output buckets.
type routeDirection struct {
	combinedRouteID string
	directionID     string
}

// routeDirectionAccumulators holds the per-route, per-direction output buckets
// built from schedule rows: stop times, frequencies, and headsign votes.
type routeDirectionAccumulators struct {
	stopTimes      map[string]map[string][]models.ScheduleStopTime
	frequencies    map[string]map[string][]models.ScheduleFrequency
	headsignCounts map[string]map[string]map[string]int
}

// groupScheduleRowsByRouteAndDirection partitions schedule rows by route, then direction
// (defaulting to "0"), per spec steps 6-7. exact_times=0 trips go to the frequency map;
// exact_times=1 trips expand into stop times.
// Returns a non-nil error only if ctx is canceled.
func groupScheduleRowsByRouteAndDirection(
	ctx context.Context,
	scheduleRows []gtfsdb.GetScheduleForStopOnDateRow,
	rowCtx scheduleRowContext,
) (
	routeDirectionScheduleMap map[string]map[string][]models.ScheduleStopTime,
	routeDirectionFrequencyMap map[string]map[string][]models.ScheduleFrequency,
	routeDirectionHeadsignCounts map[string]map[string]map[string]int,
	err error,
) {
	acc := &routeDirectionAccumulators{
		stopTimes:      make(map[string]map[string][]models.ScheduleStopTime),
		frequencies:    make(map[string]map[string][]models.ScheduleFrequency),
		headsignCounts: make(map[string]map[string]map[string]int),
	}

	for _, row := range scheduleRows {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}

		directionID := directionIDForRow(row)
		dir := routeDirection{
			combinedRouteID: utils.FormCombinedID(row.AgencyID, row.RouteID),
			directionID:     directionID,
		}

		freqs, isFrequencyTrip := rowCtx.freqMap[row.TripID]
		if isFrequencyTrip && len(freqs) > 0 {
			processFrequencyTrip(row, freqs, rowCtx, acc, dir)
			continue
		}

		stopTime := buildScheduleStopTime(row, rowCtx)
		addStopTimeToDirectionGroup(acc, dir, stopTime)
		recordHeadsignVote(acc, dir, row.TripHeadsign, 1)
	}

	return acc.stopTimes, acc.frequencies, acc.headsignCounts, nil
}

// processFrequencyTrip routes a frequency trip's rows: exact_times=0 rows
// become schedule frequencies weighted by trips in the window, exact_times=1
// rows expand into discrete stop times (Java OBA).
func processFrequencyTrip(
	row gtfsdb.GetScheduleForStopOnDateRow,
	freqs []gtfsdb.Frequency,
	rowCtx scheduleRowContext,
	acc *routeDirectionAccumulators,
	dir routeDirection,
) {
	for _, freq := range freqs {
		if freq.ExactTimes != 0 {
			expanded := expandExactTimesStopTimes(row, freq, rowCtx)
			for _, st := range expanded {
				addStopTimeToDirectionGroup(acc, dir, st)
			}
			if len(expanded) > 0 {
				recordHeadsignVote(acc, dir, row.TripHeadsign, len(expanded))
			}
			continue
		}
		scheduleFreq := buildScheduleFrequency(row, freq, rowCtx)
		addFrequencyToDirectionGroup(acc, dir, scheduleFreq)
		// Weight frequency headsign votes by trips in the window (Java OBA).
		recordHeadsignVote(acc, dir, row.TripHeadsign, frequencyVoteWeight(freq))
	}
}

// directionIDForRow returns the row's GTFS direction_id as a string, defaulting to "0"
// when the feed does not specify one.
func directionIDForRow(row gtfsdb.GetScheduleForStopOnDateRow) string {
	if row.DirectionID.Valid {
		return strconv.FormatInt(row.DirectionID.Int64, 10)
	}
	return "0"
}

// newScheduleStopTime builds a ScheduleStopTime for the row, disabling the
// arrival/departure flags at the boundaries of its vehicle's block.
func newScheduleStopTime(row gtfsdb.GetScheduleForStopOnDateRow, rowCtx scheduleRowContext, arrivalMs, departureMs int64, isFirstInBlock, isLastInBlock bool) models.ScheduleStopTime {
	stopTime := models.NewScheduleStopTime(
		arrivalMs,
		departureMs,
		utils.FormCombinedID(rowCtx.agencyID, row.ServiceID),
		nulls.StringOrEmpty(row.StopHeadsign),
		utils.FormCombinedID(row.AgencyID, row.TripID),
	)

	// Blocks start with an arrival.
	if isFirstInBlock {
		stopTime.ArrivalEnabled = false
	}
	// Blocks end with a departure.
	if isLastInBlock {
		stopTime.DepartureEnabled = false
	}

	return stopTime
}

// buildScheduleStopTime converts a schedule row into a ScheduleStopTime, converting GTFS
// times (nanoseconds since midnight) to Unix millisecond timestamps.
func buildScheduleStopTime(row gtfsdb.GetScheduleForStopOnDateRow, rowCtx scheduleRowContext) models.ScheduleStopTime {
	arrivalTimeMs := rowCtx.serviceStart.Add(time.Duration(row.ArrivalTime)).UnixMilli()
	departureTimeMs := rowCtx.serviceStart.Add(time.Duration(row.DepartureTime)).UnixMilli()

	isFirstInBlock, isLastInBlock := blockBoundaries(row, rowCtx.activeServiceBlockTripsMap)
	return newScheduleStopTime(row, rowCtx, arrivalTimeMs, departureTimeMs, isFirstInBlock, isLastInBlock)
}

// blockBoundaries reports whether this stop time is the first (or last) stop time in the
// vehicle's entire block for the service day, meaning there is no inbound arrival (or
// onward departure) to speak of. activeServiceBlockTripsMap must already be filtered to
// the queried date's active service IDs; passing an unfiltered map will silently produce
// wrong results.
func blockBoundaries(
	row gtfsdb.GetScheduleForStopOnDateRow,
	activeServiceBlockTripsMap map[blockTripsKey][]gtfsdb.GetTripsByBlockIDsRow,
) (isFirstInBlock, isLastInBlock bool) {
	// First, verify if the stop is at the ends of its individual trip. Stop sequence is
	// used rather than time, because stops that share the first or last time are not
	// the trip's boundary stops (Java decides this by block position).
	isFirstInTrip := row.StopSequence == row.MinStopSequence
	isLastInTrip := row.StopSequence == row.MaxStopSequence

	blockID := nulls.StringOrEmpty(row.BlockID)
	if blockID == "" {
		return isFirstInTrip, isLastInTrip
	}

	// If the trip belongs to a block, refine the boundaries to the block level.
	bTrips, exists := activeServiceBlockTripsMap[blockTripsKey{agencyID: row.AgencyID, blockID: blockID}]
	if !exists || len(bTrips) == 0 {
		return isFirstInTrip, isLastInTrip
	}

	isFirstInBlock = isFirstInTrip && bTrips[0].ID == row.TripID
	isLastInBlock = isLastInTrip && bTrips[len(bTrips)-1].ID == row.TripID
	return isFirstInBlock, isLastInBlock
}

// addStopTimeToDirectionGroup appends stopTime to the route's direction bucket, creating
// the intermediate map when this is the route's first stop time seen so far.
func addStopTimeToDirectionGroup(acc *routeDirectionAccumulators, dir routeDirection, stopTime models.ScheduleStopTime) {
	if acc.stopTimes[dir.combinedRouteID] == nil {
		acc.stopTimes[dir.combinedRouteID] = make(map[string][]models.ScheduleStopTime)
	}
	acc.stopTimes[dir.combinedRouteID][dir.directionID] = append(acc.stopTimes[dir.combinedRouteID][dir.directionID], stopTime)
}

// expandExactTimesStopTimes expands an exact_times=1 trip's template stop time
// into one ScheduleStopTime per headway offset within its frequency window,
// matching Java OBA. An invalid (non-positive) headway yields nil.
func expandExactTimesStopTimes(row gtfsdb.GetScheduleForStopOnDateRow, freq gtfsdb.Frequency, rowCtx scheduleRowContext) []models.ScheduleStopTime {
	headwayNs := int64(freq.HeadwaySecs) * int64(time.Second)
	if headwayNs <= 0 {
		if rowCtx.logger != nil {
			rowCtx.logger.Warn("schedule-for-stop: skipping frequency trip with invalid headway",
				"trip_id", row.TripID, "headway_secs", freq.HeadwaySecs)
		}
		return nil
	}

	// Offset from the template's first stop departure time (GTFS frequencies
	// start_time anchors the first stop's departure), falling back to min
	// arrival or this row's arrival when first-stop departure is unavailable.
	var firstStopTime int64
	if firstDep, ok := rowCtx.firstStopDepartureByTrip[row.TripID]; ok {
		firstStopTime = firstDep
	} else if row.MinArrivalTime.Valid {
		firstStopTime = row.MinArrivalTime.Int64
	} else {
		firstStopTime = row.ArrivalTime
	}

	arrivalOffset := row.ArrivalTime - firstStopTime
	departureOffset := row.DepartureTime - firstStopTime

	isFirstInBlock, isLastInBlock := blockBoundaries(row, rowCtx.activeServiceBlockTripsMap)

	// Allow one departure per minute over a 48-hour service day while bounding
	// memory use for windows with unusually short headways.
	const (
		serviceDayDuration   = 48 * time.Hour
		referenceHeadway     = time.Minute
		maxExpandedStopTimes = int(serviceDayDuration / referenceHeadway)
	)
	expanded := make([]models.ScheduleStopTime, 0)
	for offset := int64(0); freq.StartTime+offset < freq.EndTime; offset += headwayNs {
		if len(expanded) >= maxExpandedStopTimes {
			if rowCtx.logger != nil {
				rowCtx.logger.Warn("schedule-for-stop: frequency expansion capped",
					"trip_id", row.TripID, "limit", maxExpandedStopTimes)
			}
			break
		}
		arrivalMs := rowCtx.serviceStart.Add(time.Duration(freq.StartTime + offset + arrivalOffset)).UnixMilli()
		departureMs := rowCtx.serviceStart.Add(time.Duration(freq.StartTime + offset + departureOffset)).UnixMilli()

		stopTime := newScheduleStopTime(row, rowCtx, arrivalMs, departureMs, isFirstInBlock, isLastInBlock)
		expanded = append(expanded, stopTime)
	}

	return expanded
}

// buildScheduleFrequency converts a trip's schedule row and frequency row into a
// ScheduleFrequency, deriving the arrival/departure flags from block position.
func buildScheduleFrequency(row gtfsdb.GetScheduleForStopOnDateRow, freq gtfsdb.Frequency, rowCtx scheduleRowContext) models.ScheduleFrequency {
	isFirstInBlock, isLastInBlock := blockBoundaries(row, rowCtx.activeServiceBlockTripsMap)

	// Deviates from Java OBA, which never sets stopHeadsign on frequency entries.
	return models.NewScheduleFrequencyFromDB(
		freq,
		rowCtx.startOfDay,
		utils.FormCombinedID(rowCtx.agencyID, row.ServiceID),
		utils.FormCombinedID(row.AgencyID, row.TripID),
		nulls.StringOrEmpty(row.StopHeadsign),
		!isFirstInBlock,
		!isLastInBlock,
	)
}

// addFrequencyToDirectionGroup appends scheduleFreq to the route's direction bucket.
func addFrequencyToDirectionGroup(acc *routeDirectionAccumulators, dir routeDirection, scheduleFreq models.ScheduleFrequency) {
	if acc.frequencies[dir.combinedRouteID] == nil {
		acc.frequencies[dir.combinedRouteID] = make(map[string][]models.ScheduleFrequency)
	}
	acc.frequencies[dir.combinedRouteID][dir.directionID] = append(acc.frequencies[dir.combinedRouteID][dir.directionID], scheduleFreq)
}

// frequencyVoteWeight returns headsign votes per frequency row: estimated departures in
// its window (range / headway), per Java OBA, falling back to 1 for bad headways.
func frequencyVoteWeight(freq gtfsdb.Frequency) int {
	if freq.HeadwaySecs <= 0 {
		return 1
	}
	durationSecs := (freq.EndTime - freq.StartTime) / int64(time.Second)
	weight := (durationSecs + freq.HeadwaySecs - 1) / freq.HeadwaySecs
	if weight <= 0 {
		return 1
	}
	return int(weight)
}

// pluralityHeadsign picks the direction's representative tripHeadsign: vote plurality,
// with ties resolved by the alphabetically first headsign.
func pluralityHeadsign(
	routeDirectionHeadsignCounts map[string]map[string]map[string]int,
	combinedRouteID, directionID string,
) string {
	tripHeadsign := ""
	maxCount := 0
	if dirHeadsigns, exists := routeDirectionHeadsignCounts[combinedRouteID][directionID]; exists {
		headsigns := make([]string, 0, len(dirHeadsigns))
		for headsign := range dirHeadsigns {
			headsigns = append(headsigns, headsign)
		}
		slices.Sort(headsigns)
		for _, headsign := range headsigns {
			count := dirHeadsigns[headsign]
			if count > maxCount {
				maxCount = count
				tripHeadsign = headsign
			}
		}
	}
	return tripHeadsign
}

// recordHeadsignVote tallies weight votes for a headsign under the route's direction
// bucket; blank headsigns cast no vote.
func recordHeadsignVote(acc *routeDirectionAccumulators, dir routeDirection, headsign sql.NullString, weight int) {
	headsignText := nulls.StringOrEmpty(headsign)
	if headsignText == "" {
		return
	}

	if weight < 1 {
		weight = 1
	}

	if acc.headsignCounts[dir.combinedRouteID] == nil {
		acc.headsignCounts[dir.combinedRouteID] = make(map[string]map[string]int)
	}
	if acc.headsignCounts[dir.combinedRouteID][dir.directionID] == nil {
		acc.headsignCounts[dir.combinedRouteID][dir.directionID] = make(map[string]int)
	}
	acc.headsignCounts[dir.combinedRouteID][dir.directionID][headsignText] += weight
}

// serviceDayFromQueryDate resolves a schedule date parameter to a service date.
// An empty param uses now. Unix milliseconds are an instant. YYYY-MM-DD is that calendar date.
// dateParam is validated before this is called.
func serviceDayFromQueryDate(dateParam string, loc *time.Location, now time.Time) servicedate.Date {
	if dateParam == "" {
		return servicedate.FromInstant(now, loc)
	}
	if unixMillis, err := strconv.ParseInt(dateParam, 10, 64); err == nil {
		return servicedate.FromInstant(time.UnixMilli(unixMillis), loc)
	}
	// A calendar date has no time of day. Parsing it in a zone that skips
	// local midnight, such as Santiago or Havana, lands on the previous day.
	parsed, _ := time.Parse("2006-01-02", dateParam)
	return servicedate.Of(parsed)
}
