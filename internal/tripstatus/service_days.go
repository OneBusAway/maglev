package tripstatus

// PROTOTYPE: copied from internal/restapi (trip_details_handler.go, trips_for_route_handler.go, trips_helper.go).
// The originals stay there until the other endpoints use this package.

import (
	"context"
	"slices"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/servicedate"
)

// serviceDays answers: which service day is a trip on, and does it run then?
type serviceDays struct {
	manager *internalgtfs.Manager
}

// runningServiceDateForTrip returns the service date of the trip instance
// running at currentTime when the request names no serviceDate: the previous
// day's instance for a trip still running past midnight, otherwise the query
// day. It uses the same resolver as trips-for-route and trips-for-location.
func (sd *serviceDays) runningServiceDateForTrip(ctx context.Context, trip gtfsdb.Trip, currentTime time.Time, loc *time.Location) (servicedate.Date, error) {
	queryDay := servicedate.FromInstant(currentTime, loc)
	// The previous day's instance can only be running if the trip's span
	// reaches this far past that day's start (the same bound runsOn applies),
	// so other trips resolve to the query day without reading the calendar.
	sincePreviousDayStart := currentTime.Sub(queryDay.AddDays(-1).Start(loc))
	if !trip.MaxDepartureTime.Valid || time.Duration(trip.MaxDepartureTime.Int64) < sincePreviousDayStart-runningLate {
		return queryDay, nil
	}
	days, err := sd.serviceIDsForDays(ctx, queryDay)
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

// serviceActiveOn reports whether serviceID runs on serviceDate.
func (sd *serviceDays) serviceActiveOn(ctx context.Context, serviceID string, serviceDate servicedate.Date) (bool, error) {
	activeServiceIDs, err := sd.manager.GtfsDB.Queries.Memo(ctx).GetActiveServiceIDsForDate(ctx, serviceDate.String())
	if err != nil {
		return false, err
	}
	return slices.Contains(activeServiceIDs, serviceID), nil
}

// tripScheduledToRunAt reports whether trip's schedule has it running at
// scheduleOffset after the start of serviceDate: scheduleOffset falls within
// its scheduled span and its service runs that day. serviceConfirmed skips the
// calendar query when the caller has already checked the service.
func (sd *serviceDays) tripScheduledToRunAt(ctx context.Context, trip gtfsdb.Trip, freqs []gtfsdb.Frequency, serviceDate servicedate.Date, scheduleOffset time.Duration, serviceConfirmed bool) (bool, error) {
	if !tripSpanCovers(trip, freqs, scheduleOffset) {
		return false, nil
	}
	if serviceConfirmed {
		return true, nil
	}
	return sd.serviceActiveOn(ctx, trip.ServiceID, serviceDate)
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

// tripWindowOverlapsRange reports whether the trip's scheduled window
// (MinArrivalTime/MaxDepartureTime, ns since midnight) overlaps [start, end] —
// the same test the discovery queries apply to the previous day. Trips with no
// stop_times never overlap.
func tripWindowOverlapsRange(trip gtfsdb.Trip, start, end time.Duration) bool {
	if !trip.MinArrivalTime.Valid || !trip.MaxDepartureTime.Valid {
		return false
	}
	return trip.MinArrivalTime.Int64 <= end.Nanoseconds() &&
		trip.MaxDepartureTime.Int64 >= start.Nanoseconds()
}

const runningLate = 30 * time.Minute // runningLateWindow

const runningEarly = 10 * time.Minute // runningEarlyWindow

// serviceDateResolver picks the service date a trip instance belongs to at one
// moment in time. GTFS stop times may run past 24:00:00, so a trip still
// running just after midnight belongs to the previous day's service; reporting
// the query day would put serviceDate and the trip's stop-time offsets a day
// apart.
type serviceDateResolver struct {
	queryDayMidnight     time.Time
	previousDayMidnight  time.Time
	sinceStartNs         int64
	previousSinceStartNs int64
	queryDayServices     map[string]struct{}
	previousDayServices  map[string]struct{}
}

// serviceIDsByDay carries the service IDs active on the query day and the day
// before it, for callers that already loaded them.
type serviceIDsByDay struct {
	QueryDay    []string
	PreviousDay []string
}

// newServiceDateResolverFor builds a resolver from the service IDs the caller
// already fetched for queryDay and the day before it. Offsets are measured
// from each day's start, noon minus twelve hours. queryDay comes from
// servicedate.FromInstant, not from local midnight: in zones that skip
// midnight that instant falls on the previous day.
func newServiceDateResolverFor(queryDay servicedate.Date, loc *time.Location, currentTime time.Time, services serviceIDsByDay) *serviceDateResolver {
	previousDay := queryDay.AddDays(-1)
	return &serviceDateResolver{
		queryDayMidnight:     queryDay.Midnight(loc),
		previousDayMidnight:  previousDay.Midnight(loc),
		sinceStartNs:         currentTime.Sub(queryDay.Start(loc)).Nanoseconds(),
		previousSinceStartNs: currentTime.Sub(previousDay.Start(loc)).Nanoseconds(),
		queryDayServices:     serviceIDSet(services.QueryDay),
		previousDayServices:  serviceIDSet(services.PreviousDay),
	}
}

func serviceIDSet(serviceIDs []string) map[string]struct{} {
	if len(serviceIDs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(serviceIDs))
	for _, serviceID := range serviceIDs {
		set[serviceID] = struct{}{}
	}
	return set
}

// serviceIDsForDays fetches the service IDs active on queryDay and the day
// before it, for a caller that wants both days' raw IDs — e.g. to also run
// a second query with the same service-ID list, the way the block lookup in
// trips-for-location does. A lookup failure is not fatal — that day comes back
// empty.
func (sd *serviceDays) serviceIDsForDays(ctx context.Context, queryDay servicedate.Date) (serviceIDsByDay, error) {
	queryIDs, err := sd.activeServiceIDsForServiceDate(ctx, queryDay)
	if err != nil {
		return serviceIDsByDay{}, err
	}
	prevIDs, err := sd.activeServiceIDsForServiceDate(ctx, queryDay.AddDays(-1))
	if err != nil {
		return serviceIDsByDay{}, err
	}
	return serviceIDsByDay{
		QueryDay:    queryIDs,
		PreviousDay: prevIDs,
	}, nil
}

func (sd *serviceDays) activeServiceIDsForServiceDate(ctx context.Context, day servicedate.Date) ([]string, error) {
	serviceIDs, err := sd.manager.GtfsDB.Queries.GetActiveServiceIDsForDate(ctx, day.String())
	if err != nil {
		return nil, err
	}
	return serviceIDs, nil
}

// Resolve returns midnight of the service date trip belongs to.
func (r *serviceDateResolver) Resolve(trip gtfsdb.Trip) time.Time {
	if r.runsOn(r.queryDayServices, trip, r.sinceStartNs) {
		return r.queryDayMidnight
	}
	if r.runsOn(r.previousDayServices, trip, r.previousSinceStartNs) {
		return r.previousDayMidnight
	}
	return r.queryDayMidnight
}

// runsOn reports whether trip's service is active in services and its scheduled
// span overlaps the running window [sinceStartNs-runningLate,
// sinceStartNs+runningEarly], measured from that service day's start.
//
// Overlap rather than containment: requiring the span to contain sinceStartNs
// would classify a just-ended previous-day trip as not running and report it
// against the wrong service date — putting its position and schedule deviation
// a day out. The window matches trips-for-route's own selection window; other
// callers may select trips by a different window and still need this overlap
// check to resolve their service date correctly.
func (r *serviceDateResolver) runsOn(services map[string]struct{}, trip gtfsdb.Trip, sinceStartNs int64) bool {
	if _, active := services[trip.ServiceID]; !active {
		return false
	}
	if !trip.MinArrivalTime.Valid || !trip.MaxDepartureTime.Valid {
		return false
	}
	startsBeforeWindowEnds := trip.MinArrivalTime.Int64 <= sinceStartNs+int64(runningEarly)
	endsAfterWindowStarts := trip.MaxDepartureTime.Int64 >= sinceStartNs-int64(runningLate)
	return startsBeforeWindowEnds && endsAfterWindowStarts
}
