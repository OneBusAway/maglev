package restapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	gtfs "github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// TripParams holds the common query parameters for trip-related endpoints
// (trip-details, trip-for-vehicle, etc.).
type TripParams struct {
	ServiceDate     *time.Time
	IncludeTrip     bool
	IncludeSchedule bool
	IncludeStatus   bool
	Time            *time.Time
	VehicleID       string
}

// TripParamDefaults holds the values the include* params take when the request
// omits them. They differ per endpoint: trip-details defaults includeTrip and
// includeSchedule to true, trip-for-vehicle defaults both to false.
type TripParamDefaults struct {
	IncludeTrip     bool
	IncludeSchedule bool
}

// Layouts accepted by the serviceDate and time params, alongside Unix millis.
const (
	serviceDateLayout = "2006-01-02"          // e.g. "2024-06-15"
	tripTimeLayout    = "2006-01-02_15-04-05" // e.g. "2024-06-15_14-30-00"
)

const (
	errInvalidServiceDate = "must be a valid Unix timestamp in milliseconds or a date in yyyy-MM-dd format"
	errInvalidTime        = "must be a valid Unix timestamp in milliseconds or a datetime in yyyy-MM-dd_HH-mm-ss format"
)

// parseEpochOrLayoutTime parses a param accepting either a Unix timestamp in
// milliseconds or a timestamp in the given layout. A missing param yields a nil
// time and no error; epochs must contain only ASCII digits.
func parseEpochOrLayoutTime(value, layout string, loc *time.Location) (parsed *time.Time, ok bool) {
	if value == "" {
		return nil, true
	}

	if epochMillis, ok := utils.ParseEpochMillis(value); ok {
		fromEpoch := time.UnixMilli(epochMillis)
		return &fromEpoch, true
	}

	fromLayout, err := time.ParseInLocation(layout, value, loc)
	if err != nil {
		return nil, false
	}

	return &fromLayout, true
}

// localizeTripTimes re-expresses the parsed times in loc, so that downstream
// Year()/Month()/Day()/Format() calls extract the agency's calendar date rather
// than UTC's — time.Unix() alone would land those endpoints a day out for
// agencies at a positive UTC offset.
func localizeTripTimes(params *TripParams, loc *time.Location) {
	if params.ServiceDate != nil {
		localized := servicedate.FromInstant(*params.ServiceDate, loc).Midnight(loc)
		params.ServiceDate = &localized
	}
	if params.Time != nil {
		localized := params.Time.In(loc)
		params.Time = &localized
	}
}

// runningServiceDateForTrip returns the service date of the trip instance
// running at currentTime when the request names no serviceDate: the query day's
// instance if it is running, otherwise the newest earlier one still running,
// otherwise the query day. An earlier instance can be days old, because GTFS
// stop times may run past 48:00:00 on long-distance rail. An instance counts as
// running within the same window as in trips-for-route and trips-for-location.
func (api *RestAPI) runningServiceDateForTrip(ctx context.Context, trip gtfsdb.Trip, currentTime time.Time, loc *time.Location) (servicedate.Date, error) {
	queryDay := servicedate.FromInstant(currentTime, loc)
	// The previous day's instance can only be running if the trip's span
	// reaches this far past that day's start (the same bound the loop applies),
	// so other trips resolve to the query day without reading the calendar.
	sincePreviousDayStart := currentTime.Sub(queryDay.AddDays(-1).Start(loc))
	if !trip.MaxDepartureTime.Valid || time.Duration(trip.MaxDepartureTime.Int64) < sincePreviousDayStart-runningLate {
		return queryDay, nil
	}
	for day := queryDay; ; day = day.AddDays(-1) {
		sinceDayStart := currentTime.Sub(day.Start(loc))
		if time.Duration(trip.MaxDepartureTime.Int64) < sinceDayStart-runningLate {
			return queryDay, nil
		}
		if !tripWindowOverlapsRange(trip, sinceDayStart-runningLate, sinceDayStart+runningEarly) {
			continue
		}
		active, err := api.serviceActiveOn(ctx, trip.ServiceID, day)
		if err != nil {
			return servicedate.Date{}, err
		}
		if active {
			return day, nil
		}
	}
}

// omittedServiceDateForTrip returns the service date for a request that names
// no serviceDate or vehicleId: the run the trip's realtime data describes when
// realtimeRunServiceDate finds one, so a bus late past midnight or early
// before it keeps its status, and otherwise runningServiceDateForTrip's.
func (api *RestAPI) omittedServiceDateForTrip(ctx context.Context, trip gtfsdb.Trip, currentTime time.Time, loc *time.Location) (servicedate.Date, error) {
	date, ok, err := api.realtimeRunServiceDate(ctx, trip, currentTime, loc)
	if err != nil || ok {
		return date, err
	}
	return api.runningServiceDateForTrip(ctx, trip, currentTime, loc)
}

func (api *RestAPI) resolveTripQueryTime(queryTime *time.Time, loc *time.Location) time.Time {
	if queryTime != nil {
		return *queryTime
	}
	return api.Clock.Now().In(loc)
}

// resolveLocation returns the caller-supplied timezone, or UTC when absent.
func resolveLocation(loc ...*time.Location) *time.Location {
	if len(loc) > 0 && loc[0] != nil {
		return loc[0]
	}
	return time.UTC
}

// parseTimeField parses the time-valued query param key into a timestamp,
// recording a field error when it matches neither Unix millis nor layout.
func parseTimeField(query url.Values, key, layout, errMsg string, loc *time.Location, fieldErrors map[string][]string) *time.Time {
	parsed, ok := parseEpochOrLayoutTime(query.Get(key), layout, loc)
	if !ok {
		fieldErrors[key] = []string{errMsg}
		return nil
	}
	return parsed
}

func parseServiceDateField(query url.Values, loc *time.Location, fieldErrors map[string][]string) *time.Time {
	return parseTimeField(query, "serviceDate", serviceDateLayout, errInvalidServiceDate, loc, fieldErrors)
}

// parseTripParams parses and validates the common trip query params, applying
// the caller's per-endpoint defaults to any include* param the request omits.
func (api *RestAPI) parseTripParams(r *http.Request, defaults TripParamDefaults, loc ...*time.Location) (TripParams, map[string][]string) {
	query := r.URL.Query()

	// Timestamps without an explicit offset are read in the agency's timezone when
	// the caller supplies one, and in UTC otherwise.
	parseLoc := resolveLocation(loc...)

	params := TripParams{
		IncludeTrip:     defaults.IncludeTrip,
		IncludeSchedule: defaults.IncludeSchedule,
		IncludeStatus:   true,
		VehicleID:       query.Get("vehicleId"),
	}

	fieldErrors := make(map[string][]string)

	params.ServiceDate = parseServiceDateField(query, parseLoc, fieldErrors)
	params.Time = parseTimeField(query, "time", tripTimeLayout, errInvalidTime, parseLoc, fieldErrors)

	params.IncludeTrip, fieldErrors = utils.ParseBoolParam(query, "includeTrip", params.IncludeTrip, fieldErrors)
	params.IncludeSchedule, fieldErrors = utils.ParseBoolParam(query, "includeSchedule", params.IncludeSchedule, fieldErrors)
	params.IncludeStatus, fieldErrors = utils.ParseBoolParam(query, "includeStatus", params.IncludeStatus, fieldErrors)

	if len(fieldErrors) > 0 {
		return params, fieldErrors
	}

	localizeTripTimes(&params, parseLoc)

	return params, nil
}

// tripDetailsHandler returns extended information for a trip, including its schedule,
// real-time status, and optionally the full stop time sequence.
func (api *RestAPI) tripDetailsHandler(w http.ResponseWriter, r *http.Request) {
	reqLogger := logging.ForComponent(r.Context(), "http_server")
	agencyID, tripID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return
	}

	// Share database reads and block snapshots across service-date and status lookups.
	ctx := WithSnapshotCache(gtfsdb.WithReadMemo(r.Context()), newSnapshotCache())
	defaults := TripParamDefaults{IncludeTrip: true, IncludeSchedule: true}

	// Format errors do not need the agency timezone. Catch them before GetTrip so
	// an unknown ID still returns a field error instead of 404. Localized parse
	// stays after the lookup, where loc is available.
	_, fieldErrors := api.parseTripParams(r, defaults)
	includeReferences, fieldErrors := ShouldIncludeReferences(r, fieldErrors)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	trip, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetTrip(ctx, tripID)
	if err != nil {
		api.dbErrorResponse(w, r, err)
		return
	}

	route, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetRoute(ctx, trip.RouteID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	if route.AgencyID != agencyID {
		api.sendNotFound(w, r)
		return
	}

	agency, err := api.GtfsManager.GtfsDB.Queries.GetAgency(ctx, route.AgencyID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	loc, err := loadAgencyLocation(agency.ID, agency.Timezone)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	// Parse query params with the agency's timezone so that serviceDate and time
	// are localized at parse time, preventing UTC date-extraction bugs.
	params, fieldErrors := api.parseTripParams(r, defaults, loc)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return
	}

	currentTime := api.resolveTripQueryTime(params.Time, loc)

	var date servicedate.Date
	switch {
	case params.ServiceDate != nil:
		date = servicedate.FromInstant(*params.ServiceDate, loc)
	case params.VehicleID != "":
		date, err = api.vehicleServiceDate(ctx, api.positionVehicleByID(params.VehicleID, agencyID), trip.ID, currentTime, loc)
	default:
		date, err = api.omittedServiceDateForTrip(ctx, trip, currentTime, loc)
	}
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}
	serviceDate := date.Midnight(loc)
	serviceStart := date.Start(loc)

	// When serviceDate is explicitly provided, validate that the trip operates on
	// that date. Per the wiki spec: "serviceDate is provided but no
	// block instance exists for that service date → HTTP 404".
	if params.ServiceDate != nil {
		serviceActive, svcErr := api.serviceActiveOn(ctx, trip.ServiceID, date)
		if svcErr != nil {
			api.serverErrorResponse(w, r, svcErr)
			return
		}
		if !serviceActive {
			api.sendNotFound(w, r)
			return
		}
	}

	var vehicle *gtfs.Vehicle
	if params.VehicleID != "" {
		vehicle, err = api.requestedVehicleForTrip(ctx, params.VehicleID, agencyID, trip.ID, serviceDate)
		if err != nil {
			api.dbErrorResponse(w, r, err)
			return
		}
		if vehicle == nil {
			api.sendNotFound(w, r)
			return
		}
	}

	// Fetch the trip's frequency rows once and share them with the status builder.
	freqRows, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, tripID)
	if err != nil {
		api.serverErrorResponse(w, r, err)
		return
	}

	var schedule *models.Schedule
	var status *models.TripStatus
	var statusExtras *tripStatusExtras
	statusFreqMap := map[string][]gtfsdb.Frequency{trip.ID: freqRows}

	if params.IncludeStatus {
		if vehicle == nil {
			vehicle, err = api.vehicleForTrip(ctx, trip.ID, serviceDate)
			if err != nil {
				api.dbErrorResponse(w, r, err)
				return
			}
		}
		var statusErr error
		status, statusExtras, statusErr = api.buildTripStatusForVehicle(ctx, agencyID, trip.ID, vehicle, serviceDate, currentTime, statusFreqMap)
		if statusErr != nil {
			api.serverErrorResponse(w, r, statusErr)
			return
		}

		// Without a tracking record Java still reports where the schedule puts
		// the trip (AbstractBlockLocationServiceImpl.getBlockLocation); it has no
		// status only when the schedule places it nowhere. So drop the untracked
		// placeholder only when the trip is not scheduled to be running.
		if status != nil && status.IsUntracked() {
			// The serviceDate check above already returned 404 unless the
			// trip's service runs that day.
			serviceConfirmed := params.ServiceDate != nil
			scheduled, schedErr := api.tripScheduledToRunAt(ctx, trip, freqRows, date, currentTime.Sub(serviceStart), serviceConfirmed)
			if schedErr != nil {
				api.serverErrorResponse(w, r, schedErr)
				return
			}
			if !scheduled {
				status = nil
			}
		}
		if status != nil {
			startTripStatusAtServiceStart(status, statusFreqMap, trip.ID, serviceStart, currentTime)
		}
	}

	if params.IncludeSchedule {
		schedule, err = api.BuildTripSchedule(ctx, agencyID, serviceDate, &trip, loc, currentTime)
		if err != nil {
			reqLogger.Warn("BuildTripSchedule failed",
				"trip_id", trip.ID,
				"error", err.Error())
			schedule = nil
		}
	}

	// trip is looked up by tripID and BuildTripStatus was given trip.ID, so when
	// the status was built its situations are this trip's and are reused here.
	situationsIDs, situationRefs := api.tripSituationsFor(ctx, tripID, statusExtras)

	var frequency *models.Frequency
	if len(freqRows) > 0 {
		// TripDetails has one frequency field; take the window-matched row.
		converted := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(freqRows, serviceStart, currentTime), serviceStart)
		frequency = &converted
	}

	tripDetails := &models.TripDetails{
		TripID:       utils.FormCombinedID(agencyID, trip.ID),
		ServiceDate:  models.NewModelTime(serviceStart),
		Schedule:     schedule,
		Frequency:    frequency,
		SituationIDs: situationsIDs,
	}

	if status != nil {
		tripDetails.Status = status
	}

	references := models.NewEmptyReferences()

	if includeReferences {
		tripsToInclude := []string{}

		// Schedule and status add their trip references independently of includeTrip.
		if params.IncludeTrip {
			tripsToInclude = append(tripsToInclude, utils.FormCombinedID(agencyID, trip.ID))
		}

		if params.IncludeSchedule {
			tripsToInclude = append(tripsToInclude, scheduleLinkedTripIDs(schedule)...)
		}

		if params.IncludeStatus && status != nil && status.ActiveTripID != "" {
			tripsToInclude = append(tripsToInclude, status.ActiveTripID)
		}

		if len(tripsToInclude) > 0 {
			referencedTrips, err := api.buildReferencedTrips(ctx, tripsToInclude)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}

			for _, t := range referencedTrips {
				references.Trips = append(references.Trips, *t)
			}
		}

		agencyModel := models.AgencyReferenceFromDatabase(&agency)
		references.Agencies = append(references.Agencies, agencyModel)

		references.Situations = append(references.Situations, situationRefs...)

		stopIDs, err := referencedStopIDs(status, schedule)
		if err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}

		if len(stopIDs) > 0 {
			stops, _, err := BuildStopReferencesAndRouteIDsForStops(api, ctx, agencyID, stopIDs)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}
			references.Stops = stops

			routes, err := api.BuildRouteReferences(ctx, agencyID, stops)
			if err != nil {
				api.serverErrorResponse(w, r, err)
				return
			}

			references.Routes = routes
		}

		if err := api.appendTripRouteReferences(ctx, references, agencyID); err != nil {
			api.serverErrorResponse(w, r, err)
			return
		}
	}

	response := models.NewEntryResponse(tripDetails, *references, api.Clock)
	api.sendResponse(w, r, response)
}

// serviceActiveOn reports whether serviceID runs on serviceDate.
func (api *RestAPI) serviceActiveOn(ctx context.Context, serviceID string, serviceDate servicedate.Date) (bool, error) {
	activeServiceIDs, err := api.GtfsManager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, serviceDate.String())
	if err != nil {
		return false, err
	}
	return slices.Contains(activeServiceIDs, serviceID), nil
}

// tripScheduledToRunAt reports whether trip's schedule has it running at
// scheduleOffset after the start of serviceDate: scheduleOffset falls within
// its scheduled span and its service runs that day. serviceConfirmed skips the
// calendar query when the caller has already checked the service.
func (api *RestAPI) tripScheduledToRunAt(ctx context.Context, trip gtfsdb.Trip, freqs []gtfsdb.Frequency, serviceDate servicedate.Date, scheduleOffset time.Duration, serviceConfirmed bool) (bool, error) {
	if !tripSpanCovers(trip, freqs, scheduleOffset) {
		return false, nil
	}
	if serviceConfirmed {
		return true, nil
	}
	return api.serviceActiveOn(ctx, trip.ServiceID, serviceDate)
}

// tripSpanCovers reports whether offset (since the service-day start) falls in the
// trip's scheduled span. For a frequency-based trip that span is each frequency
// window plus one run; the template stop times give only the run's length, since
// they may be relative to the window rather than real times of day.
func tripSpanCovers(trip gtfsdb.Trip, freqs []gtfsdb.Frequency, offset time.Duration) bool {
	if len(freqs) == 0 {
		return tripWindowOverlapsRange(trip, offset, offset)
	}
	if !trip.MinArrivalTime.Valid || !trip.MaxDepartureTime.Valid {
		return false
	}
	runDuration := trip.MaxDepartureTime.Int64 - trip.MinArrivalTime.Int64
	for _, freq := range freqs {
		if freq.StartTime <= offset.Nanoseconds() && offset.Nanoseconds() <= freq.EndTime+runDuration {
			return true
		}
	}
	return false
}

// frequencyWindowsOverlapRange reports whether any of the trip's frequency
// windows, each plus one run as in tripSpanCovers, overlaps [start, end]. A
// trip with no windows runs at its own stop times, so it is always true.
func frequencyWindowsOverlapRange(trip gtfsdb.Trip, freqs []gtfsdb.Frequency, start, end time.Duration) bool {
	runDuration := trip.MaxDepartureTime.Int64 - trip.MinArrivalTime.Int64
	return len(freqs) == 0 || slices.ContainsFunc(freqs, func(freq gtfsdb.Frequency) bool {
		return freq.StartTime <= end.Nanoseconds() && freq.EndTime+runDuration >= start.Nanoseconds()
	})
}

// tripScheduledSpan returns the offsets (since the service-day start) of the
// first and last moment of the trip's scheduled span, as tripSpanCovers
// defines it; across a frequency trip's windows it runs from the first
// window's start to the last window's end plus one run. ok is false for a
// trip with no stop times.
func tripScheduledSpan(trip gtfsdb.Trip, freqs []gtfsdb.Frequency) (start, end time.Duration, ok bool) {
	if !trip.MinArrivalTime.Valid || !trip.MaxDepartureTime.Valid {
		return 0, 0, false
	}
	start, end = time.Duration(trip.MinArrivalTime.Int64), time.Duration(trip.MaxDepartureTime.Int64)
	if len(freqs) == 0 {
		return start, end, true
	}
	runDuration := end - start
	start, end = time.Duration(freqs[0].StartTime), time.Duration(freqs[0].EndTime)
	for _, freq := range freqs[1:] {
		start = min(start, time.Duration(freq.StartTime))
		end = max(end, time.Duration(freq.EndTime))
	}
	return start, end + runDuration, true
}

// referencedTripEntry pairs a trip reference's response ID with the bare trip
// ID used to look it up.
type referencedTripEntry struct {
	combinedID string
	refTripID  string
}

// uniqueReferencedTrips keeps the first occurrence of each combined trip ID in
// request order and returns the bare IDs to batch fetch.
func uniqueReferencedTrips(tripsToInclude []string) ([]referencedTripEntry, []string) {
	orderedEntries := make([]referencedTripEntry, 0, len(tripsToInclude))
	uniqueTripIDs := make([]string, 0, len(tripsToInclude))
	seenCombinedIDs := make(map[string]bool)
	seenBareIDs := make(map[string]bool)

	for _, tripID := range tripsToInclude {
		if seenCombinedIDs[tripID] {
			continue
		}
		_, refTripID, err := utils.ExtractAgencyIDAndCodeID(tripID)
		if err != nil {
			continue
		}
		seenCombinedIDs[tripID] = true
		orderedEntries = append(orderedEntries, referencedTripEntry{combinedID: tripID, refTripID: refTripID})
		if !seenBareIDs[refTripID] {
			seenBareIDs[refTripID] = true
			uniqueTripIDs = append(uniqueTripIDs, refTripID)
		}
	}
	return orderedEntries, uniqueTripIDs
}

func (api *RestAPI) buildReferencedTrips(ctx context.Context, tripsToInclude []string) ([]*models.Trip, error) {
	referencedTrips := []*models.Trip{}
	orderedEntries, uniqueTripIDs := uniqueReferencedTrips(tripsToInclude)

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// batch fetch
	batchedTrips, err := api.GtfsManager.GtfsDB.Queries.GetTripsByIDs(ctx, uniqueTripIDs)
	if err != nil {
		return referencedTrips, fmt.Errorf("batch fetch trips: %w", err)
	}

	tripMap := make(map[string]gtfsdb.Trip)
	routeIDSet := make(map[string]bool)
	for _, t := range batchedTrips {
		tripMap[t.ID] = t
		routeIDSet[t.RouteID] = true
	}

	// batch fetch
	routeIDs := make([]string, 0, len(routeIDSet))
	for rid := range routeIDSet {
		routeIDs = append(routeIDs, rid)
	}

	batchedRoutes, err := api.GtfsManager.GtfsDB.Queries.GetRoutesByIDs(ctx, routeIDs)
	if err != nil {
		return referencedTrips, fmt.Errorf("batch fetch routes: %w", err)
	}

	routeMap := make(map[string]gtfsdb.Route)
	for _, rt := range batchedRoutes {
		routeMap[rt.ID] = rt
	}

	for _, entry := range orderedEntries {
		refTrip, tripExists := tripMap[entry.refTripID]
		if !tripExists {
			continue
		}

		refRoute, routeExists := routeMap[refTrip.RouteID]
		if !routeExists {
			continue
		}

		// Every ID but the trip's own is filed under its route's agency, which
		// differs from the request's in a two-agency block. For blockId this
		// matches Java. Java gives serviceId and shapeId the feed's default agency
		// instead, but maglev uses the route's agency because shape/{id} only
		// resolves a shape under the agency of a route that uses it.
		tripAgencyID := refRoute.AgencyID
		blockID := utils.FormBlockID(tripAgencyID, nulls.StringOrEmpty(refTrip.BlockID), refTrip.ID)

		refTripModel := &models.Trip{
			ID:                   entry.combinedID,
			RouteID:              utils.FormCombinedID(tripAgencyID, refTrip.RouteID),
			ServiceID:            utils.FormCombinedID(tripAgencyID, refTrip.ServiceID),
			ShapeID:              utils.FormCombinedID(tripAgencyID, nulls.StringOrEmpty(refTrip.ShapeID)),
			TripHeadsign:         nulls.StringOrEmpty(refTrip.TripHeadsign),
			TripShortName:        nulls.StringOrEmpty(refTrip.TripShortName),
			DirectionID:          nulls.DirectionIDString(refTrip.DirectionID),
			BlockID:              blockID,
			RouteShortName:       "",
			TimeZone:             "",
			PeakOffPeak:          0,
			WheelchairAccessible: utils.MapTripWheelchairAccessible(refTrip.WheelchairAccessible),
			BikesAllowed:         utils.MapTripBikesAllowed(refTrip.BikesAllowed),
		}

		referencedTrips = append(referencedTrips, refTripModel)
	}

	return referencedTrips, nil
}
