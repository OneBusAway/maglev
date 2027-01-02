package restapi

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// stopArrivalsInput identifies one stop and the window to compute arrivals over.
// Location is the agency timezone the window is anchored in; QueryTime must
// already be expressed in it.
type stopArrivalsInput struct {
	StopCode        string
	AgencyID        string
	Location        *time.Location
	QueryTime       time.Time
	Before          time.Duration
	After           time.Duration
	FrequencyBefore time.Duration
	FrequencyAfter  time.Duration
	RouteTypes      []int // nil or empty means no route-type filter
}

// arrivalsAccumulator gathers the entities that the arrivals of one or more
// stops reference, so a caller looping over several stops builds a single
// deduplicated references block. Construct it with newArrivalsAccumulator.
type arrivalsAccumulator struct {
	trips       map[string]*gtfsdb.Trip
	routes      map[string]*gtfsdb.Route
	stopIDs     map[string]bool
	statusStops map[string]statusStopReference
	situations  *situationCollector

	// deviationSamples lets arrivals on the same block share the deviation
	// samples the schedule-deviation fallback builds.
	deviationSamples deviationSampleCache
}

func newArrivalsAccumulator() *arrivalsAccumulator {
	return &arrivalsAccumulator{
		trips:            make(map[string]*gtfsdb.Trip),
		routes:           make(map[string]*gtfsdb.Route),
		stopIDs:          make(map[string]bool),
		statusStops:      make(map[string]statusStopReference),
		situations:       newSituationCollector(),
		deviationSamples: deviationSampleCache{},
	}
}

// stopArrivalsResult is what one stop contributed to a request.
type stopArrivalsResult struct {
	Arrivals []models.ArrivalAndDeparture
}

// activeStopTime pairs a stop_time row with the service date it was matched on,
// since the ±1-day window can match the same trip on adjacent service days.
type activeStopTime struct {
	gtfsdb.GetStopTimesForStopInWindowRow
	ServiceDate servicedate.Date
	Location    *time.Location
	// FirstDepartureTime is when the trip leaves its first stop. It is set
	// only for frequency trips.
	FirstDepartureTime int64
}

// frequencyStop returns the times a frequency trip is projected from.
func (ast activeStopTime) frequencyStop() frequencyStop {
	return frequencyStop{
		arrival:        ast.ArrivalTime,
		departure:      ast.DepartureTime,
		firstDeparture: ast.FirstDepartureTime,
	}
}

// arrivalWindow is the scheduled window and the frequency window for one
// request. Grouped so the choice between them is not four same-typed
// durations in a row.
type arrivalWindow struct {
	before          time.Duration
	after           time.Duration
	frequencyBefore time.Duration
	frequencyAfter  time.Duration
}

// forTrip returns the frequency window for a frequency trip and the
// scheduled window otherwise.
func (w arrivalWindow) forTrip(frequency bool) (before, after time.Duration) {
	if frequency {
		return w.frequencyBefore, w.frequencyAfter
	}
	return w.before, w.after
}

// arrivalsForStop computes the arrivals and departures for a single stop over
// the requested window, recording the routes, trips, stops and situations they
// reference into acc.
//
// Callers are responsible for installing a request-scoped snapshot cache
// (WithSnapshotCache) before the first call — BuildTripStatus is invoked once
// per arrival row, and across a wide window or many stops the uncached compute
// chain dominates the request.
func (api *RestAPI) arrivalsForStop(ctx context.Context, in stopArrivalsInput, acc *arrivalsAccumulator) (stopArrivalsResult, error) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	stopID := utils.FormCombinedID(in.AgencyID, in.StopCode)
	result := stopArrivalsResult{Arrivals: make([]models.ArrivalAndDeparture, 0)}

	allActiveStopTimes, err := api.activeStopTimesForWindow(ctx, in)
	if err != nil {
		return result, err
	}
	if len(allActiveStopTimes) == 0 {
		return result, nil
	}
	routes, trips, tripStops, frequencies, err := api.batchArrivalEntities(ctx, allActiveStopTimes)
	if err != nil {
		return result, err
	}
	lookups := batchedArrivalLookups{routes: routes, trips: trips, tripStops: tripStops, frequencies: frequencies}

	for _, ast := range allActiveStopTimes {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}

		st := ast.GetStopTimesForStopInWindowRow

		window := arrivalWindow{
			before: in.Before, after: in.After,
			frequencyBefore: in.FrequencyBefore, frequencyAfter: in.FrequencyAfter,
		}
		frequencies, inWindow := api.arrivalRowsInWindow(ctx, ast, ast.Location, in.QueryTime, window, lookups.frequencies[st.TripID])

		route, trip, reportable := lookups.resolveRouteAndTrip(st, in.RouteTypes, reqLogger)
		if !reportable {
			continue
		}

		row := arrivalInput{
			stopTime:         st,
			frequencyStop:    ast.frequencyStop(),
			route:            route,
			serviceDate:      ast.ServiceDate,
			location:         ast.Location,
			queryTime:        in.QueryTime,
			stopCode:         in.StopCode,
			stopID:           stopID,
			totalStopsInTrip: lookups.tripStops.stopCounts[st.TripID],
			stopPosition:     lookups.tripStops.stopPosition(st.TripID, st.StopSequence),
			freqMap:          lookups.frequencies,
			freqBefore:       in.FrequencyBefore,
			freqAfter:        in.FrequencyAfter,
		}
		if !inWindow && !api.inheritedTimeInArrivalWindow(ctx, row, in.Before, in.After, acc.deviationSamples) {
			continue
		}
		acc.stopIDs[in.StopCode] = true

		result.Arrivals = append(result.Arrivals, api.buildStopArrivals(ctx, row.perFrequency(frequencies), trip, acc)...)
	}

	return result, nil
}

// buildStopArrivals builds the finished arrivals of one stop visit: one row, or
// one per frequency interval. It records the route and trip they reference.
func (api *RestAPI) buildStopArrivals(ctx context.Context, rows []arrivalInput, trip gtfsdb.Trip, acc *arrivalsAccumulator) []models.ArrivalAndDeparture {
	arrivals := make([]models.ArrivalAndDeparture, 0, len(rows))
	for _, row := range rows {
		arrival, vehicle := api.buildScheduledArrival(ctx, row, acc)
		if arrival == nil {
			break
		}

		acc.routes[row.route.ID] = &row.route
		acc.trips[trip.ID] = &trip
		extras := api.attachTripStatus(ctx, arrival, &statusPendingArrival{input: row, vehicle: vehicle}, acc)
		api.applyTripStatusPrediction(ctx, arrival, arrival.TripStatus, extras, row, acc.deviationSamples)
		if repeatsPrediction(arrival, row) {
			break
		}
		applyRowFrequency(arrival, row)
		arrivals = append(arrivals, *arrival)
	}
	return arrivals
}

// timezoneGroup holds the agencies sharing a single distinct timezone
// *time.Location. Service days and query windows depend only on the timezone,
// so one pass per group keeps the query count flat no matter how many agencies
// share that timezone.
type timezoneGroup struct {
	location *time.Location
	agencies map[string]struct{}
}

// activeStopTimesForWindow collects stop_times across the service days reached
// by the candidate window, resolving each agency in its own timezone.
// Agencies sharing a timezone share one scan, with one active-service lookup
// and at most one stop-time query per scanned service day.
func (api *RestAPI) activeStopTimesForWindow(ctx context.Context, in stopArrivalsInput) ([]activeStopTime, error) {
	discovery, err := api.discoverStopAgencies(ctx, in)
	if err != nil {
		return nil, err
	}
	groups, groupKeys := groupAgenciesByTimezone(discovery.locations)
	primaryGroupKey := in.Location.String()

	var allActiveStopTimes []activeStopTime
	for _, key := range groupKeys {
		groupRows, err := api.collectGroupWindow(ctx, in, discovery.routeAgency, groups[key], key == primaryGroupKey)
		if err != nil {
			return nil, err
		}
		allActiveStopTimes = append(allActiveStopTimes, groupRows...)
	}

	// Stable sort over a deterministic input order: ties on scheduled arrival
	// (e.g. two agencies' trips due the same minute) keep a fixed order
	// instead of varying per request with the map iteration order.
	slices.SortStableFunc(allActiveStopTimes, func(a, b activeStopTime) int {
		timeA := a.ServiceDate.Start(a.Location).Add(time.Duration(a.ArrivalTime))
		timeB := b.ServiceDate.Start(b.Location).Add(time.Duration(b.ArrivalTime))
		if timeA.Before(timeB) {
			return -1
		}
		if timeA.After(timeB) {
			return 1
		}
		if c := cmp.Compare(a.TripID, b.TripID); c != 0 {
			return c
		}
		return cmp.Compare(a.StopSequence, b.StopSequence)
	})

	return allActiveStopTimes, nil
}

// stopAgencyDiscovery holds what activeStopTimesForWindow learns about a stop
// before evaluating service days: which agency each route belongs to, and the
// timezone location of every agency serving the stop.
type stopAgencyDiscovery struct {
	routeAgency map[string]string
	locations   map[string]*time.Location
}

// discoverStopAgencies finds the routes and agencies serving a stop and resolves
// each agency's timezone location. Database errors during route discovery or
// agency lookup, as well as invalid timezones, are returned to fail the request
// rather than silently dropping arrivals or calculating them in the wrong timezone.
// Agencies missing entirely from the database (sql.ErrNoRows) are skipped.
func (api *RestAPI) discoverStopAgencies(ctx context.Context, in stopArrivalsInput) (stopAgencyDiscovery, error) {
	discovery := stopAgencyDiscovery{
		routeAgency: make(map[string]string),
		locations:   make(map[string]*time.Location),
	}

	routes, err := api.GtfsManager.GtfsDB.Queries.GetRoutesForStop(ctx, in.StopCode)
	if err != nil {
		return stopAgencyDiscovery{}, fmt.Errorf("fetch routes for stop %s: %w", in.StopCode, err)
	}
	for _, r := range routes {
		discovery.routeAgency[r.ID] = r.AgencyID
		if _, exists := discovery.locations[r.AgencyID]; !exists {
			discovery.locations[r.AgencyID] = nil
		}
	}

	// Always ensure the stop's primary agency is represented with its known location
	discovery.locations[in.AgencyID] = in.Location

	// Resolve timezone locations for all other agencies serving this stop
	for agencyID, loc := range discovery.locations {
		if loc != nil {
			continue
		}
		agencyLoc, err := api.resolveAgencyLocation(ctx, agencyID)
		if err != nil {
			return stopAgencyDiscovery{}, err
		}
		if agencyLoc == nil {
			delete(discovery.locations, agencyID)
			continue
		}
		discovery.locations[agencyID] = agencyLoc
	}
	return discovery, nil
}

// resolveAgencyLocation loads one agency's timezone location. If the agency row
// is missing (sql.ErrNoRows), it returns (nil, nil) so the agency can be skipped.
// Real database or timezone loading errors are returned.
func (api *RestAPI) resolveAgencyLocation(ctx context.Context, agencyID string) (*time.Location, error) {
	ag, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, agencyID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("fetch agency %s for timezone resolution: %w", agencyID, err)
	}
	agLoc, err := loadAgencyLocation(ag.ID, ag.Timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone for agency %s: %w", ag.ID, err)
	}
	return agLoc, nil
}

// groupAgenciesByTimezone clusters agency IDs by distinct timezone and returns
// the groups with their keys in sorted order, so callers iterate deterministically.
func groupAgenciesByTimezone(locations map[string]*time.Location) (map[string]*timezoneGroup, []string) {
	groups := make(map[string]*timezoneGroup)
	for agencyID, agencyLoc := range locations {
		key := agencyLoc.String()
		group, ok := groups[key]
		if !ok {
			group = &timezoneGroup{location: agencyLoc, agencies: make(map[string]struct{})}
			groups[key] = group
		}
		group.agencies[agencyID] = struct{}{}
	}
	return groups, slices.Sorted(maps.Keys(groups))
}

// arrivalDayRange returns the first and last service day, as offsets from the
// query's service day, that can have stop times inside the window. It starts one
// day early because trips can run past midnight. GTFS days start at noon minus
// twelve hours, so on a spring-forward date the next service day can start before
// midnight.
func arrivalDayRange(queryTime, windowStart, windowEnd time.Time, loc *time.Location) (int, int) {
	queryDay := servicedate.Of(queryTime.In(loc))
	minDay := serviceDayOffset(queryDay, servicedate.Of(windowStart.In(loc))) - 1
	endDay := servicedate.Of(windowEnd.In(loc))
	for next := endDay.AddDays(1); !next.Start(loc).After(windowEnd); next = endDay.AddDays(1) {
		endDay = next
	}
	maxDay := serviceDayOffset(queryDay, endDay)
	return minDay, maxDay
}

// serviceDayOffset returns the number of calendar days from reference to d.
// It counts in UTC so DST changes do not matter.
func serviceDayOffset(reference, d servicedate.Date) int {
	ref := time.Date(reference.Year, reference.Month, reference.Day, 12, 0, 0, 0, time.UTC)
	day := time.Date(d.Year, d.Month, d.Day, 12, 0, 0, 0, time.UTC)
	return int(day.Sub(ref) / (24 * time.Hour))
}

// collectGroupWindow gathers the stop_times across the service days covering the
// request window for one timezone group. A day-0 failure in any group is returned
// so the request fails loud instead of emitting a 200 with the most important day's
// arrivals missing; window-spillover days are best-effort and only log on error.
func (api *RestAPI) collectGroupWindow(ctx context.Context, in stopArrivalsInput, routeAgencyMap map[string]string, group *timezoneGroup, isPrimaryGroup bool) ([]activeStopTime, error) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	windowStart, windowEnd := arrivalCandidateWindow(in.QueryTime,
		max(in.Before, in.FrequencyBefore), max(in.After, in.FrequencyAfter))
	queryDate := servicedate.Of(in.QueryTime.In(group.location))

	var groupRows []activeStopTime
	// A trip can run for days, so look back as far as the feed needs. Always
	// include tomorrow, whose trips can run early into the window.
	minDay, maxDay := arrivalDayRange(in.QueryTime, windowStart, windowEnd, group.location)
	minDay = min(minDay, api.firstServiceDayOffset(ctx, queryDate, group.location, windowStart, []string{in.StopCode}))
	maxDay = max(maxDay, 1)
	for dayOffset := minDay; dayOffset <= maxDay; dayOffset++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		dayStopTimes, err := api.stopTimesForGroupServiceDay(ctx, in, group, isPrimaryGroup, routeAgencyMap, dayOffset)
		if err != nil {
			if windowDayFailureIsFatal(ctx, dayOffset, err) {
				return nil, err
			}
			reqLogger.Warn("failed to query stop times for window-spillover day, skipping",
				slog.String("timezone", group.location.String()),
				slog.Int("day_offset", dayOffset),
				slog.Any("error", err))
			continue
		}
		groupRows = append(groupRows, dayStopTimes...)
	}
	return groupRows, nil
}

type stopTimeCandidateKey struct {
	stopID       string
	tripID       string
	stopSequence int64
}

// addFrequencyStopTimes appends the frequency visits missing from stopTimes,
// whose query sees only stop_times.txt and not the trips' intervals. It also
// returns when each frequency trip leaves its first stop, by trip ID.
func (api *RestAPI) addFrequencyStopTimes(ctx context.Context, stopTimes []gtfsdb.GetStopTimesForStopInWindowRow, stopIDs []string, startNanos, endNanos int64) ([]gtfsdb.GetStopTimesForStopInWindowRow, map[string]int64, error) {
	freqRows, err := utils.QueryInBatchesReserving(ctx, stopIDs, 2, func(ctx context.Context, batch []string) ([]gtfsdb.GetFrequencyStopTimesForStopsInWindowRow, error) {
		return api.GtfsManager.GtfsDB.Queries.GetFrequencyStopTimesForStopsInWindow(ctx, gtfsdb.GetFrequencyStopTimesForStopsInWindowParams{
			StopIds:          batch,
			WindowStartNanos: startNanos,
			WindowEndNanos:   endNanos,
		})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("query frequency stop times in window: %w", err)
	}
	if len(freqRows) == 0 {
		return stopTimes, nil, nil
	}

	seen := make(map[stopTimeCandidateKey]bool, len(stopTimes))
	for _, st := range stopTimes {
		seen[stopTimeCandidateKey{stopID: st.StopID, tripID: st.TripID, stopSequence: st.StopSequence}] = true
	}
	firstDepartures := make(map[string]int64, len(freqRows))
	for _, fr := range freqRows {
		firstDepartures[fr.TripID] = fr.FirstDepartureTime
		if seen[stopTimeCandidateKey{stopID: fr.StopID, tripID: fr.TripID, stopSequence: fr.StopSequence}] {
			continue
		}
		stopTimes = append(stopTimes, gtfsdb.GetStopTimesForStopInWindowRow{
			TripID:        fr.TripID,
			ArrivalTime:   fr.ArrivalTime,
			DepartureTime: fr.DepartureTime,
			StopID:        fr.StopID,
			StopSequence:  fr.StopSequence,
			StopHeadsign:  fr.StopHeadsign,
			RouteID:       fr.RouteID,
			ServiceID:     fr.ServiceID,
			TripHeadsign:  fr.TripHeadsign,
			BlockID:       fr.BlockID,
		})
	}
	return stopTimes, firstDepartures, nil
}

// windowDayFailureIsFatal reports whether a stop-times query failure for one
// service day must fail the request. A failure on the requested service day
// (dayOffset 0) always fails loud, as does any canceled or timed-out request,
// so day-0 arrivals are never silently missing behind a 200. Window-spillover
// days are best-effort and may be skipped.
func windowDayFailureIsFatal(ctx context.Context, dayOffset int, err error) bool {
	return dayOffset == 0 ||
		ctx.Err() != nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// stopTimesForGroupServiceDay returns the stop_times of a single service day for one
// timezone group that fall inside the window, keeping only those whose service is
// active that day and whose route belongs to the group. Rows whose route has no
// known agency are attributed to the primary group only, so they are neither
// dropped nor duplicated.
func (api *RestAPI) stopTimesForGroupServiceDay(
	ctx context.Context,
	in stopArrivalsInput,
	group *timezoneGroup,
	isPrimaryGroup bool,
	routeAgencyMap map[string]string,
	dayOffset int,
) ([]activeStopTime, error) {
	agencyLoc := group.location
	// Fetch both trip windows before frequency metadata is available.
	windowStart, windowEnd := arrivalCandidateWindow(in.QueryTime,
		max(in.Before, in.FrequencyBefore), max(in.After, in.FrequencyAfter))
	serviceDate := servicedate.Of(in.QueryTime.In(agencyLoc)).AddDays(dayOffset)
	serviceStart := serviceDate.Start(agencyLoc)
	serviceDateStr := serviceDate.String()

	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, serviceDateStr)
	if err != nil {
		return nil, fmt.Errorf("query active service IDs for %s: %w", serviceDateStr, err)
	}
	if len(activeServiceIDs) == 0 {
		return nil, nil
	}

	endOffset := windowEnd.Sub(serviceStart)
	if endOffset < 0 {
		return nil, nil
	}

	stopTimes, err := api.GtfsManager.GtfsDB.Queries.GetStopTimesForStopInWindow(ctx, gtfsdb.GetStopTimesForStopInWindowParams{
		StopID:           in.StopCode,
		WindowStartNanos: windowStart.Sub(serviceStart).Nanoseconds(),
		WindowEndNanos:   endOffset.Nanoseconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("query stop times in window for stop %s: %w", in.StopCode, err)
	}

	stopTimes, firstDepartures, err := api.addFrequencyStopTimes(ctx, stopTimes, []string{in.StopCode},
		windowStart.Sub(serviceStart).Nanoseconds(), endOffset.Nanoseconds())
	if err != nil {
		return nil, err
	}

	activeServiceIDSet := make(map[string]bool, len(activeServiceIDs))
	for _, sid := range activeServiceIDs {
		activeServiceIDSet[sid] = true
	}

	dayStopTimes := make([]activeStopTime, 0, len(stopTimes))
	for _, st := range stopTimes {
		if routeAgency, ok := routeAgencyMap[st.RouteID]; ok {
			if _, inGroup := group.agencies[routeAgency]; !inGroup {
				continue
			}
		} else if !isPrimaryGroup {
			continue
		}
		if activeServiceIDSet[st.ServiceID] {
			dayStopTimes = append(dayStopTimes, activeStopTime{
				GetStopTimesForStopInWindowRow: st,
				ServiceDate:                    serviceDate,
				Location:                       agencyLoc,
				FirstDepartureTime:             firstDepartures[st.TripID],
			})
		}
	}
	return dayStopTimes, nil
}

// multiStopArrivalsInput carries the per-request values the batched multi-stop
// arrivals pipeline needs.
type multiStopArrivalsInput struct {
	Stops           []gtfsdb.Stop
	Agencies        *stopAgencyIndex
	QueryTime       time.Time
	Before          time.Duration
	After           time.Duration
	FrequencyBefore time.Duration
	FrequencyAfter  time.Duration
	RouteTypes      []int // nil or empty means no route-type filter
}

// batchedActiveStopTime pairs a stop_time row matched for one stop with that
// stop's agency and query instant, so the shared row loop builds arrivals
// exactly as the per-stop pipeline would.
type batchedActiveStopTime struct {
	activeStopTime
	StopCode  string
	AgencyID  string
	Location  *time.Location
	QueryTime time.Time
}

// batchedArrivalLookups groups the four entity maps batchArrivalEntities
// resolves, so the row loop takes one lookups parameter instead of four.
type batchedArrivalLookups struct {
	routes      map[string]gtfsdb.Route
	trips       map[string]gtfsdb.Trip
	tripStops   tripStopIndex
	frequencies map[string][]gtfsdb.Frequency
}

// resolveRouteAndTrip returns the route and trip a stop_time belongs to, and
// whether the row is reportable at all. A row is dropped when either entity
// missed the batch fetch — which is a data gap worth logging, not an error —
// or when the request's route-type filter excludes its route.
func (lookups batchedArrivalLookups) resolveRouteAndTrip(st gtfsdb.GetStopTimesForStopInWindowRow, routeTypes []int, reqLogger *slog.Logger) (gtfsdb.Route, gtfsdb.Trip, bool) {
	route, routeExists := lookups.routes[st.RouteID]
	if !routeExists {
		reqLogger.Debug("skipping stop time: route not found in batch fetch",
			slog.String("routeID", st.RouteID),
			slog.String("tripID", st.TripID))
		return gtfsdb.Route{}, gtfsdb.Trip{}, false
	}

	trip, tripExists := lookups.trips[st.TripID]
	if !tripExists {
		reqLogger.Debug("skipping stop time: trip not found in batch fetch",
			slog.String("tripID", st.TripID),
			slog.String("routeID", st.RouteID))
		return gtfsdb.Route{}, gtfsdb.Trip{}, false
	}

	if !isRouteTypeAllowed(route.Type, routeTypes) {
		return gtfsdb.Route{}, gtfsdb.Trip{}, false
	}

	return route, trip, true
}

// multiStopArrivalsResult is the batched multi-stop arrivals pipeline before
// trip status is attached. Arrivals carry schedule and prediction only.
// Stop-level alerts are not collected here. The caller adds them after
// truncation, including when the window matched no stop_time.
type multiStopArrivalsResult struct {
	Arrivals []statusPendingArrival
}

// statusPendingArrival carries the data needed to finish trip status after
// maxCount, including any record already read for a block prediction.
type statusPendingArrival struct {
	arrival  models.ArrivalAndDeparture
	input    arrivalInput
	vehicle  *gtfs.Vehicle
	prepared *preparedTripStatus
}

// arrivalsForStops computes arrivals for every stop in the input with one
// batched pass: active service IDs resolve once per service date, stop_times
// load once per agency per day, and arrival entities resolve once for the whole
// request. Filtering and accumulator semantics match the per-stop
// arrivalsForStop pipeline it replaces for multi-stop callers.
//
// Trip status is left unset. The caller attaches it after truncation via
// finishArrivalTripStatus, then adds stop-level alerts. Callers still install a
// request-scoped snapshot cache (WithSnapshotCache) before the first call.
func (api *RestAPI) arrivalsForStops(ctx context.Context, in multiStopArrivalsInput, acc *arrivalsAccumulator) (multiStopArrivalsResult, error) {
	var result multiStopArrivalsResult

	groups := groupStopsByAgency(in.Stops, in.Agencies, in.QueryTime)

	// Active service IDs per YYYYMMDD date, shared by every group whose agency
	// resolves to the same service day.
	activeByDate := make(map[string]map[string]bool)

	allActive, err := api.loadBatchedStopTimes(ctx, in, groups, activeByDate)
	if err != nil {
		return result, err
	}

	if len(allActive) == 0 {
		return result, nil
	}

	plain := make([]activeStopTime, len(allActive))
	for i, b := range allActive {
		plain[i] = b.activeStopTime
		acc.stopIDs[b.StopCode] = true
	}

	routesLookup, tripsLookup, tripStops, freqMap, err := api.batchArrivalEntities(ctx, plain)
	if err != nil {
		return result, err
	}

	result.Arrivals, err = api.buildArrivalsFromRows(ctx, allActive, in, acc, batchedArrivalLookups{
		routes:      routesLookup,
		trips:       tripsLookup,
		tripStops:   tripStops,
		frequencies: freqMap,
	})
	if err != nil {
		return result, err
	}

	if err := api.applyLocationArrivalPredictions(ctx, result.Arrivals, acc.deviationSamples); err != nil {
		return result, err
	}
	result.Arrivals = slices.DeleteFunc(result.Arrivals, func(pending statusPendingArrival) bool {
		return repeatsPrediction(&pending.arrival, pending.input)
	})
	for i := range result.Arrivals {
		applyRowFrequency(&result.Arrivals[i].arrival, result.Arrivals[i].input)
	}
	return result, nil
}

// applyLocationArrivalPredictions resolves fallback times before sorting so
// maxCount ranks the same arrival times that the response will publish.
func (api *RestAPI) applyLocationArrivalPredictions(ctx context.Context, arrivals []statusPendingArrival, samples deviationSampleCache) error {
	if len(api.GtfsManager.GetAllTripUpdates()) == 0 {
		return nil
	}
	for i := range arrivals {
		if err := ctx.Err(); err != nil {
			return err
		}
		api.applyLocationArrivalPrediction(ctx, &arrivals[i], samples)
	}
	return nil
}

// applyLocationArrivalPrediction fills one row's fallback prediction, or clears
// a frequency row's prediction when its record is discarded.
func (api *RestAPI) applyLocationArrivalPrediction(ctx context.Context, pending *statusPendingArrival, samples deviationSampleCache) {
	// A frequency row takes its scheduled time from the prediction, so its
	// record is checked even when the stop already has a predicted time.
	if pending.arrival.Predicted && len(pending.input.freqMap[pending.input.stopTime.TripID]) == 0 {
		return
	}
	// Without a vehicle, only the trip's own update can supply a deviation.
	if pending.vehicle == nil && len(api.GtfsManager.GetTripUpdatesForTrip(pending.input.stopTime.TripID)) == 0 {
		return
	}
	prepared := api.prepareArrivalTripStatus(ctx, pending)
	pending.prepared = prepared
	if prepared.extras.recordDiscarded {
		clearPrediction(&pending.arrival)
		return
	}
	if pending.arrival.Predicted || !prepared.extras.deviationResolved {
		return
	}
	if len(api.statusStopTimes(ctx, prepared.input.dbTripID)) > 0 {
		prepared.extras.snapshot = api.statusBlockSnapshot(ctx, nil, prepared.input, prepared.extras.record, prepared.status.ScheduleDeviation)
	}
	api.applyTripStatusPrediction(ctx, &pending.arrival, prepared.status, &prepared.extras, pending.input, samples)
}

// finishArrivalTripStatus fills trip status on arrivals that survived maxCount.
// pending must be the same rows in the same order; arrivals is the response
// slice those rows were copied into. Dropped rows never reach BuildTripStatus,
// so their trip alerts are not collected.
func (api *RestAPI) finishArrivalTripStatus(ctx context.Context, arrivals []models.ArrivalAndDeparture, pending []statusPendingArrival, acc *arrivalsAccumulator) error {
	for i := range arrivals {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		api.attachTripStatus(ctx, &arrivals[i], &pending[i], acc)
	}
	return nil
}

// addStopLevelArrivalAlerts records one alert set per searched stop. The
// collector is the caller's: the location endpoint keeps stop alerts on the
// entry, apart from the alerts the arrivals themselves carry.
func (api *RestAPI) addStopLevelArrivalAlerts(ctx context.Context, stops []gtfsdb.Stop, agencies *stopAgencyIndex, situations *situationCollector) error {
	for _, stop := range stops {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		agencyID := agencies.agencyIDFor(stop.ID)
		situations.add(api.GtfsManager.GetAlertsForStop(stop.ID, agencyID), api.GtfsManager.FirstStaticAgencyID())
	}
	return nil
}

// addRouteAlertsForStops records alerts for every route that serves one of
// stopCodes, which are bare GTFS stop ids. Agency and route ids stay in
// separate columns: an agency id can contain an underscore, so the combined
// agency_code form is not split back apart. Alerts are indexed by the bare
// route id.
func (api *RestAPI) addRouteAlertsForStops(ctx context.Context, stopCodes []string, situations *situationCollector) error {
	if len(stopCodes) == 0 {
		return nil
	}

	rows, err := utils.QueryInBatches(ctx, stopCodes, api.GtfsManager.GtfsDB.Queries.GetRoutesForStops)
	if err != nil {
		return err
	}

	seen := make(map[routeAlertKey]struct{})
	for _, row := range rows {
		key := routeAlertKey{agencyID: row.AgencyID, routeID: row.ID}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		situations.add(api.GtfsManager.GetAlertsForRoute(row.ID), api.GtfsManager.FirstStaticAgencyID())
	}
	return nil
}

// routeAlertKey is one route serving a requested stop. The same route is
// returned once per stop it serves, and only the first copy is recorded.
type routeAlertKey struct {
	agencyID string
	routeID  string
}

// agencyGroup is one timezone-shared set of stops: a single query instant,
// window and set of service dates covers the whole group.
type agencyGroup struct {
	agencyID  string
	location  *time.Location
	queryTime time.Time
	stopIDs   []string
}

// groupStopsByAgency groups stops by agency. Groups track first-seen order so
// the pre-sort arrival sequence stays deterministic.
func groupStopsByAgency(stops []gtfsdb.Stop, agencies *stopAgencyIndex, queryTime time.Time) []agencyGroup {
	groupIndex := make(map[string]int)
	var groups []agencyGroup
	for _, stop := range stops {
		agencyID := agencies.agencyIDFor(stop.ID)
		if i, ok := groupIndex[agencyID]; ok {
			groups[i].stopIDs = append(groups[i].stopIDs, stop.ID)
			continue
		}
		location := agencies.locationFor(stop.ID)
		groupIndex[agencyID] = len(groups)
		groups = append(groups, agencyGroup{
			agencyID:  agencyID,
			location:  location,
			queryTime: queryTime.In(location),
			stopIDs:   []string{stop.ID},
		})
	}
	return groups
}

// loadBatchedStopTimes collects the active stop_times for every group across the
// service days covering the request window, keeping first-seen group order and
// query-row order within a day.
func (api *RestAPI) loadBatchedStopTimes(ctx context.Context, in multiStopArrivalsInput, groups []agencyGroup, activeByDate map[string]map[string]bool) ([]batchedActiveStopTime, error) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	var allActive []batchedActiveStopTime
	for _, group := range groups {
		windowStart, windowEnd := arrivalCandidateWindow(group.queryTime,
			max(in.Before, in.FrequencyBefore), max(in.After, in.FrequencyAfter))
		queryDate := servicedate.Of(group.queryTime.In(group.location))
		// Same day range as collectGroupWindow.
		minDay, maxDay := arrivalDayRange(group.queryTime, windowStart, windowEnd, group.location)
		minDay = min(minDay, api.firstServiceDayOffset(ctx, queryDate, group.location, windowStart, group.stopIDs))
		maxDay = max(maxDay, 1)
		for dayOffset := minDay; dayOffset <= maxDay; dayOffset++ {
			err := api.appendBatchedStopTimesForDay(ctx, group, dayOffset, in, activeByDate, &allActive)
			if err != nil {
				if windowDayFailureIsFatal(ctx, dayOffset, err) {
					return nil, err
				}
				reqLogger.Warn("failed to query stop times for window-spillover day, skipping",
					slog.String("agency_id", group.agencyID),
					slog.Int("day_offset", dayOffset),
					slog.Any("error", err))
			}
		}
	}
	return allActive, nil
}

// appendBatchedStopTimesForDay appends one group's stop_times for one service
// day, filtered to routes serving the day and times inside the window.
func (api *RestAPI) appendBatchedStopTimesForDay(ctx context.Context, group agencyGroup, dayOffset int, in multiStopArrivalsInput, activeByDate map[string]map[string]bool, allActive *[]batchedActiveStopTime) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	serviceDate := servicedate.Of(group.queryTime.In(group.location)).AddDays(dayOffset)
	serviceStart := serviceDate.Start(group.location)
	serviceDateStr := serviceDate.String()

	activeSet, err := api.activeServicesForDate(ctx, serviceDateStr, dayOffset, activeByDate)
	if err != nil {
		return err
	}
	if activeSet == nil || len(activeSet) == 0 {
		return nil
	}

	windowStart, windowEnd := arrivalCandidateWindow(group.queryTime,
		max(in.Before, in.FrequencyBefore), max(in.After, in.FrequencyAfter))
	windowStartNanos := windowStart.Sub(serviceStart).Nanoseconds()
	windowEndNanos := windowEnd.Sub(serviceStart).Nanoseconds()
	if windowEndNanos < 0 {
		return nil
	}

	rows, err := utils.QueryInBatchesReserving(ctx, group.stopIDs, 2, func(ctx context.Context, batch []string) ([]gtfsdb.GetStopTimesForStopsInWindowRow, error) {
		return api.GtfsManager.GtfsDB.Queries.GetStopTimesForStopsInWindow(ctx, gtfsdb.GetStopTimesForStopsInWindowParams{
			StopIds:          batch,
			WindowStartNanos: windowStartNanos,
			WindowEndNanos:   windowEndNanos,
		})
	})
	if err != nil {
		return fmt.Errorf("query stop times in window: %w", err)
	}

	stopTimes := make([]gtfsdb.GetStopTimesForStopInWindowRow, len(rows))
	for i, row := range rows {
		stopTimes[i] = convertStopsInWindowRow(row)
	}
	stopTimes, firstDepartures, err := api.addFrequencyStopTimes(ctx, stopTimes, group.stopIDs, windowStartNanos, windowEndNanos)
	if err != nil {
		return err
	}

	for _, st := range stopTimes {
		if !activeSet[st.ServiceID] {
			continue
		}
		*allActive = append(*allActive, batchedActiveStopTime{
			activeStopTime: activeStopTime{
				GetStopTimesForStopInWindowRow: st,
				ServiceDate:                    serviceDate,
				FirstDepartureTime:             firstDepartures[st.TripID],
			},
			StopCode:  st.StopID,
			AgencyID:  group.agencyID,
			Location:  group.location,
			QueryTime: group.queryTime,
		})
	}
	return nil
}

// activeServicesForDate resolves the active service IDs for one service date,
// memoizing them in activeByDate. A nil map (with nil error) means the caller
// should skip the day: a window-spillover day's failure is best-effort, while
// a dayOffset==0 failure is fatal because the user's actual service date is
// the most important day's arrivals.
func (api *RestAPI) activeServicesForDate(ctx context.Context, serviceDateStr string, dayOffset int, activeByDate map[string]map[string]bool) (map[string]bool, error) {
	if set, ok := activeByDate[serviceDateStr]; ok {
		return set, nil
	}

	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, serviceDateStr)
	if err != nil {
		if dayOffset == 0 {
			return nil, fmt.Errorf("query active service IDs for %s: %w", serviceDateStr, err)
		}
		logging.ForComponent(ctx, "http_server").Warn("failed to resolve services for window-spillover day, skipping",
			slog.Int("day_offset", dayOffset),
			slog.Any("error", err))
		return nil, nil
	}

	set := make(map[string]bool, len(activeServiceIDs))
	for _, sid := range activeServiceIDs {
		set[sid] = true
	}
	activeByDate[serviceDateStr] = set
	return set, nil
}

// buildArrivalsFromRows converts the batched stop_times into arrivals,
// registering the routes and trips the rows need. Trip status is not built
// here; the caller does that after maxCount truncation.
func (api *RestAPI) buildArrivalsFromRows(ctx context.Context, allActive []batchedActiveStopTime, in multiStopArrivalsInput, acc *arrivalsAccumulator, lookups batchedArrivalLookups) ([]statusPendingArrival, error) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	arrivals := make([]statusPendingArrival, 0, len(allActive))

	for _, b := range allActive {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		st := b.GetStopTimesForStopInWindowRow

		route, trip, reportable := lookups.resolveRouteAndTrip(st, in.RouteTypes, reqLogger)
		if !reportable {
			continue
		}

		window := arrivalWindow{
			before: in.Before, after: in.After,
			frequencyBefore: in.FrequencyBefore, frequencyAfter: in.FrequencyAfter,
		}
		frequencies, inWindow := api.arrivalRowsInWindow(ctx, b.activeStopTime, b.Location, b.QueryTime, window, lookups.frequencies[st.TripID])

		row := arrivalInput{
			stopTime:         st,
			frequencyStop:    b.frequencyStop(),
			route:            route,
			serviceDate:      b.ServiceDate,
			location:         b.Location,
			queryTime:        b.QueryTime,
			stopCode:         b.StopCode,
			stopID:           utils.FormCombinedID(b.AgencyID, b.StopCode),
			totalStopsInTrip: lookups.tripStops.stopCounts[st.TripID],
			stopPosition:     lookups.tripStops.stopPosition(st.TripID, st.StopSequence),
			freqMap:          lookups.frequencies,
			freqBefore:       in.FrequencyBefore,
			freqAfter:        in.FrequencyAfter,
		}
		if !inWindow && !api.inheritedTimeInArrivalWindow(ctx, row, in.Before, in.After, acc.deviationSamples) {
			continue
		}

		for _, row := range row.perFrequency(frequencies) {
			arrival, vehicle := api.buildScheduledArrival(ctx, row, acc)
			if arrival == nil {
				break
			}

			rCopy := route
			acc.routes[route.ID] = &rCopy
			tCopy := trip
			acc.trips[trip.ID] = &tCopy
			arrivals = append(arrivals, statusPendingArrival{
				arrival: *arrival,
				input:   row,
				vehicle: vehicle,
			})
		}
	}
	return arrivals, nil
}

// arrivalCandidateWindow returns the range the stop-time queries search. Like
// Java's getArrivalsAndDeparturesForStopInTimeRange, it pads the requested
// window by runningLate before and runningEarly after, so a late or early bus
// whose scheduled time falls outside the window still becomes a candidate.
// stopTimeInArrivalWindow and inheritedTimeInArrivalWindow then apply the
// requested window to scheduled and predicted times.
func arrivalCandidateWindow(queryTime time.Time, before, after time.Duration) (start, end time.Time) {
	return queryTime.Add(-before - runningLate), queryTime.Add(after + runningEarly)
}

// yesterdayOffset is the service-day offset every arrivals window reads back
// to, whatever the feed's trip lengths.
const yesterdayOffset = -1

// earliestServiceDayOffset returns the oldest service day, relative to the
// query's service date, whose trips can still reach the stops inside the
// window. It is never later than yesterday. A trip can stop days after its
// service date (GTFS times past 48:00:00 on long-distance rail), so it steps
// back while that day's start plus the stops' latest departure still reaches
// windowStart, like Java's ServiceInterval-based service date lookup.
func earliestServiceDayOffset(queryDate servicedate.Date, location *time.Location, windowStart time.Time, latestDeparture time.Duration) int {
	offset := yesterdayOffset
	for !queryDate.AddDays(offset - 1).Start(location).Add(latestDeparture).Before(windowStart) {
		offset--
	}
	return offset
}

// firstServiceDayOffset returns earliestServiceDayOffset for the stops. It
// first tries the feed's latest trip departure, cached at load: when even the
// longest trip cannot reach the window from before yesterday, no trip at these
// stops can either, so the per-stop query is skipped. Only feeds with trips
// running more than a day past their service date, or whose bound is
// unknown, pay for that query.
func (api *RestAPI) firstServiceDayOffset(ctx context.Context, queryDate servicedate.Date, location *time.Location, windowStart time.Time, stopIDs []string) int {
	if api.feedEndsByYesterday(queryDate, location, windowStart) {
		return yesterdayOffset
	}
	return earliestServiceDayOffset(queryDate, location, windowStart, api.latestDepartureForStops(ctx, stopIDs))
}

// feedEndsByYesterday reports whether even the feed's longest trip, cached at
// load, cannot reach windowStart from before yesterday. An unknown longest
// trip reports false.
func (api *RestAPI) feedEndsByYesterday(queryDate servicedate.Date, location *time.Location, windowStart time.Time) bool {
	feedLatest, feedLatestKnown := api.GtfsManager.LatestTripDeparture()
	return feedLatestKnown && earliestServiceDayOffset(queryDate, location, windowStart, feedLatest) == yesterdayOffset
}

// latestDepartureForStops returns the latest departure offset served at the
// stops, reading them in batches under SQLite's bind limit. A failed lookup is
// logged and returns zero, which keeps the yesterday-to-tomorrow window.
func (api *RestAPI) latestDepartureForStops(ctx context.Context, stopIDs []string) time.Duration {
	latestPerBatch, err := utils.QueryInBatches(ctx, stopIDs, func(ctx context.Context, batch []string) ([]int64, error) {
		latest, err := api.GtfsManager.GtfsDB.Queries.GetLatestDepartureForStops(ctx, batch)
		return []int64{latest}, err
	})
	if err != nil {
		logging.ForComponent(ctx, "http_server").Warn("failed to query latest departure for stops",
			slog.Any("error", err))
		return 0
	}
	var latest int64
	for _, batchLatest := range latestPerBatch {
		latest = max(latest, batchLatest)
	}
	return time.Duration(latest)
}

// stopTimeInArrivalWindow checks scheduled and available predicted times against
// the trip's window before expensive trip-status and reference construction.
// Bounds are inclusive, matching the candidate queries and Java's range check.
func (api *RestAPI) stopTimeInArrivalWindow(ctx context.Context, ast activeStopTime, location *time.Location, queryTime time.Time, before, after time.Duration) bool {
	start, end := queryTime.Add(-before), queryTime.Add(after)
	inRange := func(t time.Time) bool {
		return !t.IsZero() && !t.Before(start) && !t.After(end)
	}
	serviceStart := ast.ServiceDate.Start(location)
	arrival := serviceStart.Add(time.Duration(ast.ArrivalTime))
	departure := serviceStart.Add(time.Duration(ast.DepartureTime))
	if inRange(arrival) || inRange(departure) {
		return true
	}
	// Slack only shrinks a positive deviation, so an adjusted time stays
	// between the scheduled time and the dwell-only prediction. The block
	// snapshot is needed only when that span overlaps the window. The
	// dwell-only call still carries the service date, so a predicted Time
	// is measured from the offset base instead of a zero clock.
	serviceMidnight := ast.ServiceDate.Midnight(location)
	scheduled := scheduledTimes{arrival: arrival, departure: departure}
	rawClock := predictionClock{queryTime: queryTime, serviceDate: serviceMidnight, dwellOnly: true}
	rawArrival, rawDeparture, predicted, _ := api.getPredictedTimes(ctx, ast.TripID, ast.StopID, int64(ast.StopSequence), scheduled, rawClock)
	if !predicted || (!spanOverlapsWindow(arrival, rawArrival, start, end) && !spanOverlapsWindow(departure, rawDeparture, start, end)) {
		return false
	}
	fullClock := predictionClock{queryTime: queryTime, serviceDate: serviceMidnight}
	predictedArrival, predictedDeparture, predicted, _ := api.getPredictedTimes(ctx, ast.TripID, ast.StopID, int64(ast.StopSequence), scheduled, fullClock)
	if !predicted || (!inRange(predictedArrival) && !inRange(predictedDeparture)) {
		return false
	}
	// The row drops a discarded record and shows the scheduled time, which is
	// already outside the window. Use that record, not this stop's own gap: a
	// block 65 minutes late with a stop update 50 minutes late would otherwise
	// stay, and the reverse would drop a row the record still predicts.
	return !api.recordDiscardedForWindow(ctx, ast.TripID, serviceMidnight, queryTime)
}

// recordDiscardedForWindow reports whether the row for tripID will drop its
// real-time record for being more than an hour off schedule.
func (api *RestAPI) recordDiscardedForWindow(ctx context.Context, tripID string, serviceMidnight, queryTime time.Time) bool {
	vehicle, err := api.vehicleForTrip(ctx, tripID, serviceMidnight)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server").With("tripID", tripID),
			"vehicle lookup failed for arrival window check", err)
	}
	_, _, _, discarded := api.statusRecordDeviation(ctx, tripStatusInput{
		dbTripID:    tripID,
		vehicle:     vehicle,
		serviceDate: serviceMidnight,
		currentTime: queryTime,
	}, api.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceMidnight))
	return discarded
}

// arrivalRowsInWindow reports whether a stop time belongs in the response. For
// a frequency trip it also returns the intervals to list, one row each.
func (api *RestAPI) arrivalRowsInWindow(ctx context.Context, ast activeStopTime, location *time.Location, queryTime time.Time, window arrivalWindow, freqs []gtfsdb.Frequency) ([]gtfsdb.Frequency, bool) {
	before, after := window.forTrip(len(freqs) > 0)
	if len(freqs) == 0 {
		return nil, api.stopTimeInArrivalWindow(ctx, ast, location, queryTime, before, after)
	}
	inWindow := api.frequencyTripInWindow(ctx, ast, location, queryTime, before, after, freqs)
	return inWindow, len(inWindow) > 0
}

// frequencyTripInWindow returns the intervals of a frequency trip to list. A
// prediction decides when the row will keep one, and describes one run of the
// trip, so it gives one interval. Otherwise each interval's projected scheduled
// time decides.
func (api *RestAPI) frequencyTripInWindow(ctx context.Context, ast activeStopTime, location *time.Location, queryTime time.Time, before, after time.Duration, freqs []gtfsdb.Frequency) []gtfsdb.Frequency {
	inRange := func(t time.Time) bool {
		return !t.IsZero() && !t.Before(queryTime.Add(-before)) && !t.After(queryTime.Add(after))
	}
	serviceStart := ast.ServiceDate.Start(location)
	arrival := serviceStart.Add(time.Duration(ast.ArrivalTime))
	departure := serviceStart.Add(time.Duration(ast.DepartureTime))
	serviceMidnight := ast.ServiceDate.Midnight(location)
	predictedArrival, predictedDeparture, predicted, skipped := api.getPredictedTimes(ctx, ast.TripID, ast.StopID, int64(ast.StopSequence),
		scheduledTimes{arrival: arrival, departure: departure}, predictionClock{queryTime: queryTime, serviceDate: serviceMidnight})
	if skipped {
		return nil
	}
	st := ast.frequencyStop()
	if predicted && !api.recordDiscardedForWindow(ctx, ast.TripID, serviceMidnight, queryTime) {
		if !inRange(predictedArrival) && !inRange(predictedDeparture) {
			return nil
		}
		return []gtfsdb.Frequency{*currentFrequency(st, freqs, serviceStart, queryTime, before, after)}
	}
	return frequenciesInWindow(st, freqs, serviceStart, queryTime, before, after)
}

// frequenciesInWindow returns the intervals whose projected scheduled time at
// the stop falls inside the window, with the interval current at queryTime first.
func frequenciesInWindow(st frequencyStop, freqs []gtfsdb.Frequency, serviceStart, queryTime time.Time, before, after time.Duration) []gtfsdb.Frequency {
	start, end := queryTime.Add(-before), queryTime.Add(after)
	inRange := func(t time.Time) bool { return !t.Before(start) && !t.After(end) }
	current := currentFrequency(st, freqs, serviceStart, queryTime, before, after)
	var matched []gtfsdb.Frequency
	for i := range freqs {
		arrival, departure := frequencyScheduledTimes(st, &freqs[i], serviceStart, queryTime, before)
		if !inRange(arrival) && !inRange(departure) {
			continue
		}
		if &freqs[i] == current {
			matched = slices.Insert(matched, 0, freqs[i])
		} else {
			matched = append(matched, freqs[i])
		}
	}
	return matched
}

// currentFrequency returns the interval whose vehicles are at the stop at
// queryTime, or the nearest one. GTFS interval times are departures from the
// first stop, so they are moved by the stop's offset into the trip.
func currentFrequency(st frequencyStop, freqs []gtfsdb.Frequency, serviceStart, queryTime time.Time, before, after time.Duration) *gtfsdb.Frequency {
	return selectFrequencyFromStart(freqs, serviceStart.Add(frequencyStopOffset(st)), queryTime, before, after)
}

// singleArrivalFrequency returns the interval the list endpoints put first with
// the same window, or the current one when no interval is inside it.
func singleArrivalFrequency(st frequencyStop, freqs []gtfsdb.Frequency, serviceStart, queryTime time.Time, before, after time.Duration) *gtfsdb.Frequency {
	if inWindow := frequenciesInWindow(st, freqs, serviceStart, queryTime, before, after); len(inWindow) > 0 {
		return &inWindow[0]
	}
	return currentFrequency(st, freqs, serviceStart, queryTime, before, after)
}

// inheritedTimeInArrivalWindow reports whether a delay from another trip on the
// block brings a row stopTimeInArrivalWindow rejected into the window. Java
// applies the block's deviation to every candidate before its range check.
//
// Most padded candidates stay outside, so the block's deviation, resolved once
// per request, is checked before the vehicle lookup and the block snapshot.
// Frequency trips are left to frequencyTripInWindow.
func (api *RestAPI) inheritedTimeInArrivalWindow(ctx context.Context, row arrivalInput, before, after time.Duration, samples deviationSampleCache) bool {
	st := row.stopTime
	if nulls.StringOrEmpty(st.BlockID) == "" || len(row.freqMap[st.TripID]) > 0 || len(api.GtfsManager.GetAllTripUpdates()) == 0 {
		return false
	}
	serviceMidnight := row.serviceDate.Midnight(row.location)
	if len(api.updatesOnServiceDate(ctx, api.blockTripUpdates([]string{st.TripID}), serviceMidnight)) > 0 {
		return false
	}
	start, end := row.queryTime.Add(-before), row.queryTime.Add(after)
	serviceStart := row.serviceDate.Start(row.location)
	block := api.inheritedBlockDeviation(ctx, st.TripID, serviceMidnight, row.queryTime)
	if !block.mayReachWindow(serviceStart, st.ArrivalTime, st.DepartureTime, start, end) {
		return false
	}

	vehicle, err := api.vehicleForTrip(ctx, st.TripID, serviceMidnight)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server").With("tripID", st.TripID),
			"vehicle lookup failed for inherited arrival window check", err)
	}
	pending := statusPendingArrival{input: row, vehicle: vehicle}
	api.applyLocationArrivalPrediction(ctx, &pending, samples)
	inRange := func(t time.Time) bool {
		return !t.IsZero() && !t.Before(start) && !t.After(end)
	}
	return inRange(pending.arrival.PredictedArrivalTime.Time) || inRange(pending.arrival.PredictedDepartureTime.Time)
}

// inheritedDeviation is what a block's trip updates say about the lateness of
// its trips that have no update of their own.
type inheritedDeviation struct {
	seconds int
	samples []deviationSample
	// resolved reports that the updates give a usable deviation.
	resolved bool
	// severalRecords reports that the updates belong to more than one vehicle,
	// so which deviation applies is known only once a trip's vehicle is.
	severalRecords bool
}

// inheritedBlockDeviation resolves the deviation of tripID's block from its trip
// updates alone. The request's snapshotCache keeps one result per block shift.
func (api *RestAPI) inheritedBlockDeviation(ctx context.Context, tripID string, serviceMidnight, queryTime time.Time) inheritedDeviation {
	tripIDs := api.blockShiftTripIDsSortedByStartTime(ctx, tripID, serviceMidnight)
	if len(tripIDs) == 0 {
		return inheritedDeviation{}
	}
	cache := snapshotCacheFrom(ctx)
	key := blockShiftKey{tripID: tripIDs[0], serviceDateUnix: serviceMidnight.UnixNano()}
	if cache != nil {
		if block, ok := cache.inheritedDeviations[key]; ok {
			return block
		}
	}

	var block inheritedDeviation
	updates := api.updatesOnServiceDate(ctx, api.blockTripUpdates(tripIDs), serviceMidnight)
	if namesSeveralRecords(updates) {
		block.severalRecords = true
	} else if !api.vehicleRecordExpired(updates) {
		block.seconds, block.resolved, _ = api.recordDeviation(ctx, updates, serviceMidnight, queryTime)
		if block.resolved {
			block.samples = api.recordDeviationSamples(ctx, updates, serviceMidnight, queryTime)
		}
	}
	if cache != nil {
		cache.inheritedDeviations[key] = block
	}
	return block
}

// namesSeveralRecords reports whether updates cannot all belong to one vehicle's
// record: they name different vehicles, or only some of them name one.
func namesSeveralRecords(updates []tripUpdateForTrip) bool {
	vehicleID := func(update tripUpdateForTrip) string {
		if namesVehicle(update.tu) {
			return update.tu.Vehicle.ID.ID
		}
		return ""
	}
	return slices.ContainsFunc(updates, func(update tripUpdateForTrip) bool {
		return vehicleID(update) != vehicleID(updates[0])
	})
}

// mayReachWindow reports whether the deviation can move a stop time into
// [start, end]. Slack only shrinks a late deviation, so the predicted time lies
// between the scheduled time and the scheduled time plus the deviation.
func (d inheritedDeviation) mayReachWindow(serviceStart time.Time, arrivalNanos, departureNanos int64, start, end time.Time) bool {
	if d.severalRecords {
		return true
	}
	if !d.resolved {
		return false
	}
	seconds := d.seconds
	if len(d.samples) > 0 {
		var propagates bool
		seconds, propagates = deviationAtScheduledArrival(d.samples, utils.NanosToSeconds(arrivalNanos))
		if !propagates {
			return false
		}
	}
	deviation := time.Duration(seconds) * time.Second
	arrival := serviceStart.Add(time.Duration(arrivalNanos))
	departure := serviceStart.Add(time.Duration(departureNanos))
	return spanOverlapsWindow(arrival, arrival.Add(deviation), start, end) ||
		spanOverlapsWindow(departure, departure.Add(deviation), start, end)
}

// spanOverlapsWindow reports whether the range from scheduled to predicted
// intersects [start, end]. Both ends are inclusive.
func spanOverlapsWindow(scheduled, predicted, start, end time.Time) bool {
	if predicted.IsZero() {
		return false
	}
	lo, hi := scheduled, predicted
	if hi.Before(lo) {
		lo, hi = hi, lo
	}
	return !hi.Before(start) && !lo.After(end)
}

// convertStopsInWindowRow adapts the multi-stop window row to the single-stop
// row shape the rest of the arrivals pipeline consumes. The columns are
// identical; only the sqlc-generated Go types differ per query.
func convertStopsInWindowRow(row gtfsdb.GetStopTimesForStopsInWindowRow) gtfsdb.GetStopTimesForStopInWindowRow {
	return gtfsdb.GetStopTimesForStopInWindowRow{
		TripID:        row.TripID,
		ArrivalTime:   row.ArrivalTime,
		DepartureTime: row.DepartureTime,
		StopID:        row.StopID,
		StopSequence:  row.StopSequence,
		StopHeadsign:  row.StopHeadsign,
		RouteID:       row.RouteID,
		ServiceID:     row.ServiceID,
		TripHeadsign:  row.TripHeadsign,
		BlockID:       row.BlockID,
	}
}

// batchArrivalEntities resolves every route, trip, per-trip stop index and
// frequency row the matched stop_times need in four queries rather than per
// row. Any lookup failure is returned to the handler rather than publishing
// arrivals with incomplete entity data.
func (api *RestAPI) batchArrivalEntities(ctx context.Context, allActiveStopTimes []activeStopTime) (
	routesLookup map[string]gtfsdb.Route,
	tripsLookup map[string]gtfsdb.Trip,
	tripStops tripStopIndex,
	freqMap map[string][]gtfsdb.Frequency,
	err error,
) {
	uniqueRouteIDs, uniqueTripIDs := uniqueRouteAndTripIDs(allActiveStopTimes)

	allRoutes, err := utils.QueryInBatches(ctx, uniqueRouteIDs, api.GtfsManager.GtfsDB.Queries.GetRoutesByIDs)
	if err != nil {
		return nil, nil, tripStopIndex{}, nil, err
	}

	allTrips, err := utils.QueryInBatches(ctx, uniqueTripIDs, api.GtfsManager.GtfsDB.Queries.GetTripsByIDs)
	if err != nil {
		return nil, nil, tripStopIndex{}, nil, err
	}

	routesLookup = make(map[string]gtfsdb.Route, len(allRoutes))
	for _, route := range allRoutes {
		routesLookup[route.ID] = route
	}

	tripsLookup = make(map[string]gtfsdb.Trip, len(allTrips))
	for _, trip := range allTrips {
		tripsLookup[trip.ID] = trip
	}

	freqMap = make(map[string][]gtfsdb.Frequency)
	if len(uniqueTripIDs) > 0 {
		freqMap, err = api.fetchFrequenciesForTrips(ctx, uniqueTripIDs)
		if err != nil {
			return nil, nil, tripStopIndex{}, nil, err
		}
	}

	tripStops, err = api.buildTripStopIndex(ctx, uniqueTripIDs)
	if err != nil {
		return nil, nil, tripStopIndex{}, nil, err
	}
	return routesLookup, tripsLookup, tripStops, freqMap, nil
}

// bestArrivalMillis is the instant Java's ArrivalAndDepartureComparator sorts
// on. A positive predicted arrival is hasPredictedArrivalTime(); otherwise
// the scheduled arrival is used.
func bestArrivalMillis(a models.ArrivalAndDeparture) int64 {
	if a.PredictedArrivalTime.UnixMilli() > 0 {
		return a.PredictedArrivalTime.UnixMilli()
	}
	return a.ScheduledArrivalTime.UnixMilli()
}

// compareBestArrival orders two arrivals by bestArrivalMillis, then by trip ID
// and stop sequence so equal times come out the same on every request.
// arrivals-and-departures-for-stop sorts on this alone. The location endpoint
// sorts by stop distance first and uses this only within one stop.
func compareBestArrival(a, b models.ArrivalAndDeparture) int {
	if c := cmp.Compare(bestArrivalMillis(a), bestArrivalMillis(b)); c != 0 {
		return c
	}
	if c := cmp.Compare(a.TripID, b.TripID); c != 0 {
		return c
	}
	return cmp.Compare(a.StopSequence, b.StopSequence)
}

// sortArrivalsByBestTime orders a single stop's arrivals with compareBestArrival.
func sortArrivalsByBestTime(arrivals []models.ArrivalAndDeparture) {
	slices.SortStableFunc(arrivals, compareBestArrival)
}

// uniqueRouteAndTripIDs collects the distinct route and trip IDs referenced by
// a set of matched stop_times.
func uniqueRouteAndTripIDs(allActiveStopTimes []activeStopTime) (routeIDs, tripIDs []string) {
	routeIDSet := make(map[string]bool)
	tripIDSet := make(map[string]bool)

	for _, ast := range allActiveStopTimes {
		st := ast.GetStopTimesForStopInWindowRow
		if st.RouteID != "" {
			routeIDSet[st.RouteID] = true
		}
		if st.TripID != "" {
			tripIDSet[st.TripID] = true
		}
	}

	return slices.Collect(maps.Keys(routeIDSet)), slices.Collect(maps.Keys(tripIDSet))
}

// tripStopKey identifies one visit of a stop on a trip by the feed's own
// stop_sequence value, which GTFS guarantees is unique within a trip.
type tripStopKey struct {
	tripID       string
	stopSequence int64
}

// tripStopIndex holds the two per-trip facts an arrival row needs from a trip's
// full ordered stop list: how many stops the trip has, and where in that list
// each stop_time falls.
type tripStopIndex struct {
	stopCounts map[string]int
	positions  map[tripStopKey]int
}

// stopPosition returns the zero-based index of a stop_time within its trip's
// ordered stop list — the "index of the stop into the sequence of stops" the
// spec defines stopSequence as. It is deliberately not the feed's raw
// stop_sequence: GTFS only requires that value to increase along the trip, so a
// 0-based or sparsely numbered feed makes the two differ.
//
// An unknown trip yields 0.
func (idx tripStopIndex) stopPosition(tripID string, stopSequence int64) int {
	return idx.positions[tripStopKey{tripID: tripID, stopSequence: stopSequence}]
}

// buildTripStopIndex resolves each trip's stop count and per-stop positions in
// one batched query rather than a pair of per-arrival lookups. A failed lookup
// is returned so a database failure cannot be mistaken for a first stop.
func (api *RestAPI) buildTripStopIndex(ctx context.Context, tripIDs []string) (tripStopIndex, error) {
	idx := tripStopIndex{
		stopCounts: make(map[string]int, len(tripIDs)),
		positions:  make(map[tripStopKey]int),
	}
	if len(tripIDs) == 0 {
		return idx, nil
	}

	// Ordered by (trip_id, stop_sequence), so each trip's running count is also
	// the next row's position within that trip.
	stopTimes, err := utils.QueryInBatches(ctx, tripIDs, api.GtfsManager.GtfsDB.Queries.GetStopTimesForTripIDs)
	if err != nil {
		return tripStopIndex{}, fmt.Errorf("query stop times for trip index: %w", err)
	}

	for _, st := range stopTimes {
		key := tripStopKey{tripID: st.TripID, stopSequence: st.StopSequence}
		idx.positions[key] = idx.stopCounts[st.TripID]
		idx.stopCounts[st.TripID]++
	}
	return idx, nil
}

// arrivalInput carries the per-row values an arrival is built from. Grouped into a
// struct because several are same-typed strings and times that would be
// indistinguishable as positional arguments.
type arrivalInput struct {
	stopTime         gtfsdb.GetStopTimesForStopInWindowRow
	frequencyStop    frequencyStop
	route            gtfsdb.Route
	serviceDate      servicedate.Date
	location         *time.Location
	queryTime        time.Time
	stopCode         string
	stopID           string
	totalStopsInTrip int
	stopPosition     int
	freqMap          map[string][]gtfsdb.Frequency
	freqBefore       time.Duration
	freqAfter        time.Duration
	// frequency is the interval this row reports, nil for an ordinary trip.
	frequency *gtfsdb.Frequency
	// extraInterval marks the second and later rows of one stop visit.
	extraInterval bool
}

// perFrequency returns one row per interval, or in itself for an ordinary
// trip. Each row's freqMap holds only its own interval for the trip, so the
// trip status reports the same frequency as the arrival.
func (in arrivalInput) perFrequency(frequencies []gtfsdb.Frequency) []arrivalInput {
	if len(frequencies) == 0 {
		return []arrivalInput{in}
	}
	rows := make([]arrivalInput, len(frequencies))
	for i := range frequencies {
		rows[i] = in
		rows[i].frequency = &frequencies[i]
		rows[i].extraInterval = i > 0
		rows[i].freqMap = withFrequency(in.freqMap, in.stopTime.TripID, frequencies[i])
	}
	return rows
}

// withFrequency returns a copy of freqMap with frequency as tripID's only interval.
func withFrequency(freqMap map[string][]gtfsdb.Frequency, tripID string, frequency gtfsdb.Frequency) map[string][]gtfsdb.Frequency {
	if len(freqMap[tripID]) == 1 {
		return freqMap
	}
	narrowed := maps.Clone(freqMap)
	narrowed[tripID] = []gtfsdb.Frequency{frequency}
	return narrowed
}

// repeatsPrediction reports whether the row shows the same prediction as the
// first row of its stop visit. A prediction describes one run of the trip.
func repeatsPrediction(arrival *models.ArrivalAndDeparture, in arrivalInput) bool {
	return in.extraInterval && arrival.Predicted
}

// buildScheduledArrival fills the schedule, prediction and vehicle fields an
// arrival needs in order to be sorted and trimmed. Trip status stays empty, for
// attachTripStatus to fill. The vehicle is returned so attachTripStatus does not
// look it up again.
//
// A canceled trip's arrival is nil: Java hides it by default (hideCanceledTrips,
// ArrivalsAndDeparturesBeanServiceImpl.java:267), as the wiki's SD-03 adopts.
func (api *RestAPI) buildScheduledArrival(ctx context.Context, in arrivalInput, acc *arrivalsAccumulator) (*models.ArrivalAndDeparture, *gtfs.Vehicle) {
	st := in.stopTime
	route := in.route
	serviceStart := in.serviceDate.Start(in.location)

	scheduledArrivalTime := serviceStart.Add(time.Duration(st.ArrivalTime))
	scheduledDepartureTime := serviceStart.Add(time.Duration(st.DepartureTime))

	// Get vehicle if available. The response's top-level `vehicleId`
	// is the combined {agencyId}_{vehicleId} form per spec, matching
	// tripStatus.vehicleId (set by BuildTripStatus below). Internal
	// lookups (GetVehicleForTrip / GetVehicleByID) use the raw RT id
	// unchanged; the combined form is an output-only concern.
	// One row's failed lookup leaves that row without a vehicle rather than
	// failing the whole list, as tripStatusForArrival does for its status.
	vehicle, err := api.vehicleForTrip(ctx, st.TripID, in.serviceDate.Midnight(in.location))
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server").With("tripID", st.TripID),
			"vehicle lookup failed for arrival", err)
	}
	if api.arrivalCanceled(ctx, st.TripID, vehicle, in.serviceDate.Midnight(in.location)) {
		return nil, nil
	}
	vehicleID := api.combinedVehicleID(ctx, vehicle, route.AgencyID, st.TripID)

	// The raw feed stop_sequence, not in.stopPosition: GTFS-RT
	// stop_time_update.stop_sequence refers to the feed's own numbering, so
	// matching a prediction needs the unmodified value. The response's
	// stopSequence field is a position within the trip instead — see
	// tripStopIndex.stopPosition.
	predictedArrivalTime, predictedDepartureTime, predicted, skipped := api.getPredictedTimes(
		ctx,
		st.TripID,
		in.stopCode,
		int64(st.StopSequence),
		scheduledTimes{arrival: scheduledArrivalTime, departure: scheduledDepartureTime},
		predictionClock{queryTime: in.queryTime, serviceDate: in.serviceDate.Midnight(in.location)},
	)

	if skipped {
		return nil, nil
	}

	lastUpdateTime := api.GtfsManager.GetVehicleLastUpdateTime(vehicle)

	tripHeadsignAtStop := nulls.StringOrNonEmpty(st.StopHeadsign, nulls.StringOrEmpty(st.TripHeadsign))

	arrival := models.NewArrivalAndDeparture(
		utils.FormCombinedID(route.AgencyID, route.ID),  // routeID
		nulls.StringOrEmpty(route.ShortName),            // routeShortName
		nulls.StringOrEmpty(route.LongName),             // routeLongName
		utils.FormCombinedID(route.AgencyID, st.TripID), // tripID
		tripHeadsignAtStop,                              // tripHeadsign
		in.stopID,                                       // stopID
		vehicleID,                                       // vehicleID
		serviceStart,                                    // serviceDate
		scheduledArrivalTime,                            // scheduledArrivalTime
		scheduledDepartureTime,                          // scheduledDepartureTime
		predictedArrivalTime,                            // predictedArrivalTime
		predictedDepartureTime,                          // predictedDepartureTime
		lastUpdateTime,                                  // lastUpdateTime
		predicted,                                       // predicted
		true,                                            // arrivalEnabled
		true,                                            // departureEnabled
		in.stopPosition,                                 // stopSequence (Zero-based position in the trip's stop list)
		in.totalStopsInTrip,                             // totalStopsInTrip
		0,                                               // numberOfStopsAway
		0,                                               // blockTripSequence
		0,                                               // distanceFromStop
		"default",                                       // status
		"",                                              // occupancyStatus
		"",                                              // predicted occupancy
		"",                                              // historical occupancy
		nil,                                             // tripStatus
		nil,                                             // situationIDs, filled by attachTripStatus
	)

	return arrival, vehicle
}

// attachTripStatus fills the block-derived fields buildScheduledArrival left
// empty. Trip-scoped situations come from BuildTripStatus; route+stop and
// trip+stop alerts are merged on here for this arrival's stop.
func (api *RestAPI) attachTripStatus(ctx context.Context, arrival *models.ArrivalAndDeparture, pending *statusPendingArrival, acc *arrivalsAccumulator) *tripStatusExtras {
	tripStatus, statusExtras, distanceFromStop, numberOfStopsAway := api.tripStatusForArrival(ctx, pending, acc)

	arrival.TripStatus = tripStatus
	if tripStatus != nil {
		arrival.OccupancyStatus = tripStatus.OccupancyStatus
	}
	applyVehicleRecordUpdateTime(arrival, tripStatus, statusExtras)
	arrival.DistanceFromStop = distanceFromStop
	arrival.NumberOfStopsAway = numberOfStopsAway
	// Already computed by BuildTripStatus; reuse rather than redoing the block
	// lookup for every arrival row.
	arrival.BlockTripSequence = statusExtras.tripBlockSequence
	// Route+stop and trip+stop belong on the arrival (Java's
	// getServiceAlertsForStopCall). TripStatus keeps the vehicle-journey set
	// BuildTripStatus already stored. addRefs feeds references.situations only;
	// the stop entry list is built from a separate collector (stop + serving
	// routes), matching arrivals-and-departures-for-location.
	in := pending.input
	merged := api.appendStopScopedSituationRefs(statusExtras.situations, in.stopTime.TripID, in.route.ID, in.stopCode)
	arrival.SituationIDs = acc.situations.addRefs(merged)
	return statusExtras
}

// applyTripStatusPrediction fills an unpredicted arrival's predicted times
// from its trip status's schedule deviation when getPredictedTimes found no
// per-stop prediction.
func (api *RestAPI) applyTripStatusPrediction(ctx context.Context, arrival *models.ArrivalAndDeparture, tripStatus *models.TripStatus, statusExtras *tripStatusExtras, in arrivalInput, sampleCache deviationSampleCache) {
	if statusExtras != nil && statusExtras.recordDiscarded {
		clearPrediction(arrival)
		return
	}
	if arrival.Predicted {
		return
	}
	serviceStart := in.serviceDate.Start(in.location)
	predictedArrival, predictedDeparture, ok := api.predictedTimesFromScheduleDeviation(ctx, scheduleDeviationFallback{
		status:             tripStatus,
		extras:             statusExtras,
		tripID:             in.stopTime.TripID,
		sampleCache:        sampleCache,
		stopSequence:       int64(in.stopTime.StopSequence),
		stopArrivalSeconds: utils.NanosToSeconds(in.stopTime.ArrivalTime),
		serviceMidnight:    in.serviceDate.Midnight(in.location),
		currentTime:        in.queryTime,
		scheduledArrival:   serviceStart.Add(time.Duration(in.stopTime.ArrivalTime)),
		scheduledDeparture: serviceStart.Add(time.Duration(in.stopTime.DepartureTime)),
	})
	if !ok {
		return
	}
	arrival.PredictedArrivalTime = models.NewModelTime(predictedArrival)
	arrival.PredictedDepartureTime = models.NewModelTime(predictedDeparture)
	arrival.Predicted = true
}

// clearPrediction leaves arrival with its scheduled times only.
func clearPrediction(arrival *models.ArrivalAndDeparture) {
	arrival.Predicted = false
	arrival.PredictedArrivalTime = models.ModelTime{}
	arrival.PredictedDepartureTime = models.ModelTime{}
}

// applyRowFrequency applies the row's frequency to arrival. Call it once the
// prediction is final: a kept prediction replaces the scheduled time.
func applyRowFrequency(arrival *models.ArrivalAndDeparture, in arrivalInput) {
	applyFrequency(arrival, in.frequencyStop, in.frequency, in.serviceDate.Start(in.location), in.queryTime, in.freqBefore)
}

// applyFrequency attaches freq to arrival, if the trip has one, and, when
// no live prediction is present, projects the scheduled arrival/departure times
// across the active headway interval to match Java OneBusAway.
func applyFrequency(arrival *models.ArrivalAndDeparture, st frequencyStop, freq *gtfsdb.Frequency, serviceStart, queryTime time.Time, before time.Duration) {
	if freq == nil {
		return
	}
	converted := models.NewFrequencyFromServiceStart(*freq, serviceStart)
	arrival.Frequency = &converted

	if arrival.Predicted {
		if arrival.PredictedArrivalTime.UnixMilli() > 0 {
			arrival.ScheduledArrivalTime = arrival.PredictedArrivalTime
		}
		if arrival.PredictedDepartureTime.UnixMilli() > 0 {
			arrival.ScheduledDepartureTime = arrival.PredictedDepartureTime
		}
		return
	}

	schedArrival, schedDeparture := frequencyScheduledTimes(st, freq, serviceStart, queryTime, before)
	arrival.ScheduledArrivalTime = models.NewModelTime(schedArrival)
	arrival.ScheduledDepartureTime = models.NewModelTime(schedDeparture)
}

// frequencyStop holds the stop_times.txt times a frequency trip is projected
// from, in nanoseconds from the start of the service day.
type frequencyStop struct {
	arrival, departure, firstDeparture int64
}

// frequencyStopOffset returns how long after leaving its first stop the trip
// leaves the row's stop.
func frequencyStopOffset(st frequencyStop) time.Duration {
	return max(0, time.Duration(st.departure-st.firstDeparture))
}

// frequencyScheduledTimes projects scheduled arrival and departure times for a
// frequency trip, preserving dwell time. An exact_times=1 interval gives its
// first departure at or after queryTime-before, or its last one when none is
// left. An exact_times=0 interval gives queryTime + headway/2, limited to the
// interval. Both are moved by the stop's offset into the trip.
func frequencyScheduledTimes(st frequencyStop, freq *gtfsdb.Frequency, serviceStart, queryTime time.Time, before time.Duration) (time.Time, time.Time) {
	dwell := max(0, time.Duration(st.departure-st.arrival))
	offset := frequencyStopOffset(st)
	fStart := serviceStart.Add(time.Duration(freq.StartTime) + offset)
	fEnd := serviceStart.Add(time.Duration(freq.EndTime) + offset)
	headway := time.Duration(freq.HeadwaySecs) * time.Second

	if freq.ExactTimes != 0 {
		if headway <= 0 {
			dep := serviceStart.Add(time.Duration(st.departure))
			return dep.Add(-dwell), dep
		}
		dep := nextExactDeparture(fStart, fEnd, headway, queryTime.Add(-before))
		return dep.Add(-dwell), dep
	}
	dep := clampTime(queryTime.Add(headway/2), fStart, fEnd)
	return dep.Add(-dwell), dep
}

// nextExactDeparture returns the first departure at or after earliest on the
// grid start, start+headway, and so on, or the last departure when none is
// left. end is exclusive, as in expandExactTimesStopTimes.
func nextExactDeparture(start, end time.Time, headway time.Duration, earliest time.Time) time.Time {
	last := max(0, (end.Sub(start)-1)/headway)
	next := max(0, (earliest.Sub(start)+headway-1)/headway)
	return start.Add(min(next, last) * headway)
}

// clampTime limits t to [earliest, latest].
func clampTime(t, earliest, latest time.Time) time.Time {
	if t.Before(earliest) {
		return earliest
	}
	if t.After(latest) {
		return latest
	}
	return t
}

// startTripStatusAtServiceStart reports the trip status's serviceDate and frequency from serviceStart.
func startTripStatusAtServiceStart(status *models.TripStatus, freqMap map[string][]gtfsdb.Frequency, tripID string, serviceStart, queryTime time.Time, window ...time.Duration) {
	status.ServiceDate = models.NewModelTime(serviceStart)
	if status.Frequency == nil {
		return
	}
	freqs := freqMap[tripID]
	if _, activeTripID, err := utils.ExtractAgencyIDAndCodeID(status.ActiveTripID); err == nil && len(freqMap[activeTripID]) > 0 {
		freqs = freqMap[activeTripID]
	}
	if len(freqs) == 0 {
		return
	}
	converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqs, serviceStart, queryTime, window...), serviceStart)
	status.Frequency = &converted
}

// combinedVehicleID renders a vehicle's ID for an arrival: see responseVehicleID.
// It is empty when the trip has no vehicle assigned.
func (api *RestAPI) combinedVehicleID(ctx context.Context, vehicle *gtfs.Vehicle, agencyID, tripID string) string {
	if vehicle == nil || vehicle.Trip == nil {
		return ""
	}
	reqLogger := logging.ForComponent(ctx, "http_server")
	if vehicle.ID == nil {
		reqLogger.Warn("vehicle with nil ID descriptor found for trip", "tripID", tripID)
		return ""
	}
	return responseVehicleID(agencyID, vehicle)
}

func (api *RestAPI) prepareArrivalTripStatus(ctx context.Context, pending *statusPendingArrival) *preparedTripStatus {
	in := pending.input
	return api.prepareTripStatus(ctx, tripStatusInput{
		agencyID:    in.route.AgencyID,
		tripID:      in.stopTime.TripID,
		vehicle:     pending.vehicle,
		serviceDate: in.serviceDate.Midnight(in.location),
		currentTime: in.queryTime,
	}, in.freqMap)
}

// tripStatusForArrival builds the trip status attached to every arrival, along
// with the per-stop block metrics and the extras resolved alongside it. The
// returned extras is never nil.
//
// Java attaches a BlockLocation — real-time or scheduled — to every arrival, so
// a status is expected here rather than being an optional extra.
func (api *RestAPI) tripStatusForArrival(
	ctx context.Context,
	pending *statusPendingArrival,
	acc *arrivalsAccumulator,
) (status *models.TripStatus, extras *tripStatusExtras, distanceFromStop float64, numberOfStopsAway int) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	in := pending.input
	st := in.stopTime

	prepared := pending.prepared
	if prepared == nil {
		prepared = api.prepareArrivalTripStatus(ctx, pending)
	}
	status, extras, err := api.completeTripStatus(ctx, prepared)
	if err != nil {
		reqLogger.Warn("BuildTripStatus failed for arrival",
			"tripID", st.TripID, "error", err)
	}
	if extras == nil {
		extras = &tripStatusExtras{}
	}
	if status == nil {
		return nil, extras, 0, 0
	}
	startTripStatusAtServiceStart(status, in.freqMap, st.TripID, in.serviceDate.Start(in.location), in.queryTime, in.freqBefore, in.freqAfter)

	api.recordTripStatusReferences(ctx, status, in.route.AgencyID, st.TripID, acc)

	// Reuse the snapshot BuildTripStatus already computed for this trip.
	// BuildTripStatus applies the same schedule-deviation shift internally,
	// so recomputing here just to run metricsForStop was doubling every
	// per-arrival snapshot cost — a real problem on the plural handler
	// where minutesBefore/minutesAfter can be 24h in each direction.
	if extras.snapshot != nil {
		if d, n, ok := extras.snapshot.metricsForStop(st.TripID, int(st.StopSequence)); ok {
			distanceFromStop = d
			numberOfStopsAway = n
		}
	}

	return status, extras, distanceFromStop, numberOfStopsAway
}

// extractBareEntityID strips the agency prefix used to produce the ID.
func extractBareEntityID(combinedID, agencyID string) string {
	if agencyID != "" {
		if bareID, ok := strings.CutPrefix(combinedID, agencyID+"_"); ok {
			return bareID
		}
	}
	return ""
}

type statusStopReference struct {
	stopID   string
	agencyID string
}

// A shared stop can appear under more than one route agency in trip status.
func recordStatusStop(acc *arrivalsAccumulator, combinedStopID, agencyID string) {
	if stopID := extractBareEntityID(combinedStopID, agencyID); stopID != "" {
		acc.statusStops[combinedStopID] = statusStopReference{stopID: stopID, agencyID: agencyID}
	}
}

// recordTripStatusReferences pulls the stops and the reassigned active trip that
// a trip status points at into the references accumulator, so every ID the
// arrival emits resolves in the response.
func (api *RestAPI) recordTripStatusReferences(ctx context.Context, status *models.TripStatus, agencyID, scheduledTripID string, acc *arrivalsAccumulator) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	recordStatusStop(acc, status.NextStop, agencyID)
	recordStatusStop(acc, status.ClosestStop, agencyID)

	if status.ActiveTripID == "" {
		return
	}
	activeTripID := extractBareEntityID(status.ActiveTripID, agencyID)
	if activeTripID == "" || activeTripID == scheduledTripID {
		return
	}
	if _, exists := acc.trips[activeTripID]; exists {
		return
	}

	activeTrip, err := api.GtfsManager.GtfsDB.Queries.GetTrip(ctx, activeTripID)
	if err != nil {
		reqLogger.Debug("skipping active trip reference: trip not found",
			slog.String("activeTripID", activeTripID),
			slog.String("scheduledTripID", scheduledTripID),
			slog.Any("error", err))
		return
	}
	acc.trips[activeTrip.ID] = &activeTrip

	activeRoute, err := api.GtfsManager.GtfsDB.Queries.GetRoute(ctx, activeTrip.RouteID)
	if err != nil {
		reqLogger.Warn("failed to fetch route for active trip reference",
			"tripID", activeTripID, "routeID", activeTrip.RouteID, "error", err)
		return
	}
	acc.routes[activeRoute.ID] = &activeRoute
}

// isRouteTypeAllowed reports whether a route survives the routeType filter. An
// empty filter accepts everything.
func isRouteTypeAllowed(routeType int64, allowed []int) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, t := range allowed {
		if int64(t) == routeType {
			return true
		}
	}
	return false
}

// stopRouteSets holds agency-prefixed route IDs per stop.
type stopRouteSets map[string]map[string]bool

// arrivalsReferencesInput supplies agency IDs and optional route filters for the
// entities gathered in an arrivalsAccumulator.
type arrivalsReferencesInput struct {
	fallbackAgencyID string
	stopAgencies     map[string]string
	primaryAgency    *gtfsdb.Agency
	stopRouteIDs     stopRouteSets // keyed by serialized stop ID; an empty set means no routes qualify
}

// buildArrivalsReferences assembles the references block for a set of arrivals:
// their trips, the stops those arrivals and trip statuses point at, the routes
// serving them, and every route's agency.
func (api *RestAPI) buildArrivalsReferences(ctx context.Context, in arrivalsReferencesInput, acc *arrivalsAccumulator) (*models.ReferencesModel, error) {
	references := models.NewEmptyReferences()

	addedAgencyIDs := make(map[string]bool)
	if in.primaryAgency != nil {
		references.Agencies = append(references.Agencies, models.AgencyReferenceFromDatabase(in.primaryAgency))
		addedAgencyIDs[in.primaryAgency.ID] = true
	}

	api.appendTripReferences(ctx, references, acc)

	if err := api.appendStopReferences(ctx, references, in, acc); err != nil {
		return nil, err
	}

	api.appendRouteReferences(ctx, references, addedAgencyIDs, acc)

	return references, nil
}

func (api *RestAPI) appendTripReferences(ctx context.Context, references *models.ReferencesModel, acc *arrivalsAccumulator) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	for _, trip := range acc.trips {
		// Get the route to determine the correct agency for trip/route IDs
		route, ok := acc.routes[trip.RouteID]
		if !ok {
			fetchedRoute, err := api.GtfsManager.GtfsDB.Queries.GetRoute(ctx, trip.RouteID)
			if err != nil {
				reqLogger.Warn("failed to fetch route for trip reference", "tripID", trip.ID, "routeID", trip.RouteID, "error", err)
				continue // Skip instead of falling back to the stop's agency
			}
			route = &fetchedRoute
			acc.routes[trip.RouteID] = route
		}
		routeAgencyID := route.AgencyID

		tripRef := models.NewTripReference(
			utils.FormCombinedID(routeAgencyID, trip.ID),        // Use route agency for trip ID
			utils.FormCombinedID(routeAgencyID, trip.RouteID),   // Use route agency for route ID
			utils.FormCombinedID(routeAgencyID, trip.ServiceID), // Use route agency for service ID
			nulls.StringOrEmpty(trip.TripHeadsign),
			nulls.StringOrEmpty(trip.TripShortName),
			nulls.DirectionIDString(trip.DirectionID),
			utils.FormBlockID(routeAgencyID, nulls.StringOrEmpty(trip.BlockID), trip.ID), // Use route agency for block ID
			utils.FormCombinedID(routeAgencyID, nulls.StringOrEmpty(trip.ShapeID)),       // Use route agency for shape ID
		)
		tripRef.WheelchairAccessible = utils.MapTripWheelchairAccessible(trip.WheelchairAccessible)
		tripRef.BikesAllowed = utils.MapTripBikesAllowed(trip.BikesAllowed)
		references.Trips = append(references.Trips, *tripRef)
	}
}

func resolveStopAgency(stopID string, stopAgencies map[string]string, fallbackAgencyID string) string {
	if agencyID := stopAgencies[stopID]; agencyID != "" {
		return agencyID
	}
	return fallbackAgencyID
}

func stopReferenceAgencies(in arrivalsReferencesInput, acc *arrivalsAccumulator) map[string][]string {
	agenciesByStop := make(map[string][]string, len(acc.stopIDs))
	canonicalIDs := make(map[string]struct{}, len(acc.stopIDs))
	for stopID := range acc.stopIDs {
		agencyID := resolveStopAgency(stopID, in.stopAgencies, in.fallbackAgencyID)
		agenciesByStop[stopID] = []string{agencyID}
		canonicalIDs[utils.FormCombinedID(agencyID, stopID)] = struct{}{}
	}
	// Different agency and stop pairs can serialize to the same ID.
	// Keep the canonical stop when an alias collides with its ID.
	for combinedID, ref := range acc.statusStops {
		if _, exists := canonicalIDs[combinedID]; !exists {
			agenciesByStop[ref.stopID] = append(agenciesByStop[ref.stopID], ref.agencyID)
		}
	}
	return agenciesByStop
}

func (api *RestAPI) appendStopReferences(ctx context.Context, references *models.ReferencesModel, in arrivalsReferencesInput, acc *arrivalsAccumulator) error {
	reqLogger := logging.ForComponent(ctx, "http_server")
	agenciesByStop := stopReferenceAgencies(in, acc)
	stopsByID, routesByStop, err := api.loadStopReferenceData(ctx, slices.Collect(maps.Keys(agenciesByStop)))
	if err != nil {
		return err
	}

	agenciesByReferenceID := make(map[string]string)
	for stopID, agencyIDs := range agenciesByStop {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		stopData, ok := stopsByID[stopID]
		if !ok {
			reqLogger.Debug("skipping stop reference: stop not found", slog.String("stopID", stopID))
			continue
		}

		staticRouteIDs := collectStopRoutes(routesByStop[stopID], acc)
		stop := models.Stop{
			Name:               nulls.StringOrEmpty(stopData.Name),
			Lat:                stopData.Lat,
			Lon:                stopData.Lon,
			Code:               nulls.StringOrNonEmpty(stopData.Code, stopData.ID),
			Direction:          api.DirectionCalculator.CalculateStopDirection(ctx, stopData.ID, stopData.Direction),
			LocationType:       int(stopData.LocationType.Int64),
			TTSStopName:        nulls.StringOrEmpty(stopData.TtsStopName),
			WheelchairBoarding: utils.MapWheelchairBoarding(nulls.WheelchairBoardingOrUnknown(stopData.WheelchairBoarding)),
			StaticRouteIDs:     staticRouteIDs,
		}
		for _, agencyID := range agencyIDs {
			stop.ID = utils.FormCombinedID(agencyID, stopID)
			stop.RouteIDs = filterStopRouteIDs(staticRouteIDs, in.stopRouteIDs, stop.ID)
			stop.Parent = parentStationID(agencyID, stopData)
			if stop.Parent != "" {
				agenciesByReferenceID[stop.ID] = agencyID
			}
			references.Stops = append(references.Stops, stop)
		}
	}

	added, parentRoutes, err := api.missingParentStopsWithAgencies(ctx, references.Stops, agenciesByReferenceID)
	if err != nil {
		reqLogger.Warn("failed to resolve parent stops", slog.Any("error", err))
		return nil
	}
	references.Stops = append(references.Stops, added...)
	collectStopRoutes(parentRoutes, acc)

	return nil
}

func filterStopRouteIDs(staticRouteIDs []string, stopRouteIDs stopRouteSets, stopID string) []string {
	eligibleRoutes, filtered := stopRouteIDs[stopID]
	if !filtered {
		return staticRouteIDs
	}

	routeIDs := make([]string, 0, len(eligibleRoutes))
	for _, routeID := range staticRouteIDs {
		if eligibleRoutes[routeID] {
			routeIDs = append(routeIDs, routeID)
		}
	}
	return routeIDs
}

// loadStopReferenceData batch-fetches the stops and their routes in one shot
// instead of a query per stop.
//
// Both stop and route lookup failures are logged and degrade gracefully: a
// failed stop lookup costs the response its stop references, and a failed
// route lookup only costs each stop its routeIds. Neither is worth a 500 for
// what is otherwise a complete arrivals response.
func (api *RestAPI) loadStopReferenceData(ctx context.Context, stopIDs []string) (
	map[string]gtfsdb.Stop,
	map[string][]gtfsdb.GetRoutesForStopsRow,
	error,
) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	stops, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetStopsByIDs)
	if err != nil {
		reqLogger.Warn("failed to batch fetch stop references", slog.Any("error", err))
		stops = nil
	}

	stopsByID := make(map[string]gtfsdb.Stop, len(stops))
	for _, s := range stops {
		stopsByID[s.ID] = s
	}

	routesByStop := make(map[string][]gtfsdb.GetRoutesForStopsRow)
	routeRows, err := utils.QueryInBatches(ctx, stopIDs, api.GtfsManager.GtfsDB.Queries.GetRoutesForStops)
	if err != nil {
		reqLogger.Warn("failed to batch fetch routes for stop references", slog.Any("error", err))
		return stopsByID, routesByStop, nil
	}
	utils.SortRoutesForStopsRowsByName(routeRows)
	for _, row := range routeRows {
		routesByStop[row.StopID] = append(routesByStop[row.StopID], row)
	}

	return stopsByID, routesByStop, nil
}

// collectStopRoutes renders one stop's routes as combined IDs, recording any
// route not already known into the accumulator so it reaches references.routes.
func collectStopRoutes(routesForStop []gtfsdb.GetRoutesForStopsRow, acc *arrivalsAccumulator) []string {
	combinedRouteIDs := make([]string, len(routesForStop))
	for i, route := range routesForStop {
		// Use route.AgencyID instead of the stop's agency
		combinedRouteIDs[i] = utils.FormCombinedID(route.AgencyID, route.ID)

		if _, exists := acc.routes[route.ID]; exists {
			continue
		}
		copied := routeFromStopRow(route)
		acc.routes[route.ID] = &copied
	}
	return combinedRouteIDs
}

func (api *RestAPI) appendRouteReferences(ctx context.Context, references *models.ReferencesModel, addedAgencyIDs map[string]bool, acc *arrivalsAccumulator) {
	reqLogger := logging.ForComponent(ctx, "http_server")
	for _, route := range acc.routes {
		references.Routes = append(references.Routes, models.NewRoute(
			utils.FormCombinedID(route.AgencyID, route.ID),
			route.AgencyID,
			nulls.StringOrEmpty(route.ShortName),
			nulls.StringOrEmpty(route.LongName),
			nulls.StringOrEmpty(route.Desc),
			models.RouteType(route.Type),
			nulls.StringOrEmpty(route.Url),
			nulls.StringOrEmpty(route.Color),
			nulls.StringOrEmpty(route.TextColor)))

		// Add route agency to references if not already added
		if !addedAgencyIDs[route.AgencyID] {
			routeAgency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, route.AgencyID)
			if err != nil {
				reqLogger.Warn("failed to fetch route agency for reference", "agencyID", route.AgencyID, "error", err)
				continue
			}
			references.Agencies = append(references.Agencies, models.AgencyReferenceFromDatabase(&routeAgency))
			addedAgencyIDs[route.AgencyID] = true
		}
	}
	utils.SortModelRoutesByName(references.Routes)
}
