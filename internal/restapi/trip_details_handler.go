package restapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/nulls"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/tripstatus"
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
// running at currentTime when the request names no serviceDate: the previous
// day's instance for a trip still running past midnight, otherwise the query
// day. It uses the same resolver as trips-for-route and trips-for-location.
func (api *RestAPI) runningServiceDateForTrip(ctx context.Context, trip gtfsdb.Trip, currentTime time.Time, loc *time.Location) (servicedate.Date, error) {
	queryDay := servicedate.FromInstant(currentTime, loc)
	// The previous day's instance can only be running if the trip's span
	// reaches this far past that day's start (the same bound runsOn applies),
	// so other trips resolve to the query day without reading the calendar.
	sincePreviousDayStart := currentTime.Sub(queryDay.AddDays(-1).Start(loc))
	if !trip.MaxDepartureTime.Valid || time.Duration(trip.MaxDepartureTime.Int64) < sincePreviousDayStart-runningLate {
		return queryDay, nil
	}
	days, err := api.serviceIDsForDays(ctx, queryDay)
	if err != nil {
		return servicedate.Date{}, err
	}
	resolver := newServiceDateResolverFor(queryDay, loc, currentTime.In(loc), days)
	// Compare the resolved midnight rather than reading a date from it: on a
	// day with no local midnight, Midnight normalizes into the previous day.
	previousDay := queryDay.AddDays(-1)
	if resolver.Resolve(trip).Equal(previousDay.Midnight(loc)) {
		return previousDay, nil
	}
	return queryDay, nil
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
	request, includeReferences, ok := api.parseTripDetails(w, r)
	if !ok {
		return
	}
	description, err := api.trips().Describe(r.Context(), request)
	if err != nil {
		api.lookupErrorResponse(w, r, err)
		return
	}
	api.sendEntry(w, r, description.Entry, description.Mentions, includeReferences)
}

// parseTripDetails reads the request, or sends the error response and reports
// false.
func (api *RestAPI) parseTripDetails(w http.ResponseWriter, r *http.Request) (request tripstatus.Request, includeReferences, ok bool) {
	agencyID, tripID, ok := api.extractAndValidateAgencyCodeID(w, r)
	if !ok {
		return request, false, false
	}
	params := r.URL.Query()
	request = tripstatus.Request{AgencyID: agencyID, TripID: tripID, VehicleID: params.Get("vehicleId")}

	fieldErrors := make(map[string][]string)
	if request.ServiceDate, ok = utils.ParseRequestTime(params.Get("serviceDate"), serviceDateLayout); !ok {
		fieldErrors["serviceDate"] = []string{errInvalidServiceDate}
	}
	if request.Time, ok = utils.ParseRequestTime(params.Get("time"), tripTimeLayout); !ok {
		fieldErrors["time"] = []string{errInvalidTime}
	}
	request.Parts.Trip, fieldErrors = utils.ParseBoolParam(params, "includeTrip", true, fieldErrors)
	request.Parts.Schedule, fieldErrors = utils.ParseBoolParam(params, "includeSchedule", true, fieldErrors)
	request.Parts.Status, fieldErrors = utils.ParseBoolParam(params, "includeStatus", true, fieldErrors)
	includeReferences, fieldErrors = ShouldIncludeReferences(r, fieldErrors)
	if len(fieldErrors) > 0 {
		api.validationErrorResponse(w, r, fieldErrors)
		return request, false, false
	}
	return request, includeReferences, true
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

func (api *RestAPI) buildReferencedTrips(ctx context.Context, agencyID string, tripsToInclude []string) ([]*models.Trip, error) {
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

		blockID := utils.FormBlockID(agencyID, nulls.StringOrEmpty(refTrip.BlockID), refTrip.ID)

		refTripModel := &models.Trip{
			ID:                   entry.combinedID,
			RouteID:              utils.FormCombinedID(refRoute.AgencyID, refTrip.RouteID),
			ServiceID:            utils.FormCombinedID(agencyID, refTrip.ServiceID),
			ShapeID:              utils.FormCombinedID(agencyID, nulls.StringOrEmpty(refTrip.ShapeID)),
			TripHeadsign:         nulls.StringOrEmpty(refTrip.TripHeadsign),
			TripShortName:        nulls.StringOrEmpty(refTrip.TripShortName),
			DirectionID:          nulls.DirectionIDString(refTrip.DirectionID),
			BlockID:              blockID,
			RouteShortName:       "",
			TimeZone:             "",
			PeakOffPeak:          0,
			WheelchairAccessible: models.WheelchairAccessible(refTrip.WheelchairAccessible),
		}

		referencedTrips = append(referencedTrips, refTripModel)
	}

	return referencedTrips, nil
}
