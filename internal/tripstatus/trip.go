package tripstatus

import (
	"context"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

// Trip is one trip, on one service day, seen at one moment. Asking a question
// again returns the same value, so don't modify what it returns.
type Trip struct {
	trips    *Trips
	row      gtfsdb.Trip
	agencyID string
	location *time.Location
	at       time.Time
	day      servicedate.Date
	vehicle  *gogtfs.Vehicle // the one the client asked for, or nil

	status      answer[*models.TripStatus]
	schedule    answer[*models.Schedule]
	situations  answer[*situation.Set]
	frequencies answer[[]gtfsdb.Frequency]
}

// answer remembers the result of a question.
type answer[T any] struct {
	asked bool
	value T
	err   error
}

func (a *answer[T]) get(find func() (T, error)) (T, error) {
	if !a.asked {
		a.value, a.err = find()
		a.asked = true
	}
	return a.value, a.err
}

// ID is the trip's ID in the timetable, with no agency prefix.
func (t *Trip) ID() string { return t.row.ID }

// PublishedID is the trip's ID as the API writes it.
func (t *Trip) PublishedID() string { return utils.FormCombinedID(t.agencyID, t.row.ID) }

// ServiceStart is when the trip's service day starts: noon minus 12 hours,
// which isn't midnight on days when the clocks change.
func (t *Trip) ServiceStart() time.Time { return t.day.Start(t.location) }

// midnight is what most of the copied code takes as a service date.
func (t *Trip) midnight() time.Time { return t.day.Midnight(t.location) }

// InService reports whether the calendar has the trip running on its day.
func (t *Trip) InService(ctx context.Context) (bool, error) {
	return t.trips.serviceActiveOn(ctx, t.row.ServiceID, t.day)
}

// ScheduledNow reports whether the timetable has the trip running at this
// moment. It ignores live data.
func (t *Trip) ScheduledNow(ctx context.Context) (bool, error) {
	frequencies, err := t.frequencyRows(ctx)
	if err != nil {
		return false, err
	}
	return t.trips.tripScheduledToRunAt(ctx, t.row, frequencies, t.day, t.at.Sub(t.ServiceStart()), false)
}

// Status is where the trip's bus is and how late it is. It is never nil without
// an error. A trip with no live data has a status whose IsUntracked is true.
func (t *Trip) Status(ctx context.Context) (*models.TripStatus, error) {
	return t.status.get(func() (*models.TripStatus, error) {
		frequencies, err := t.frequencyRows(ctx)
		if err != nil {
			return nil, err
		}
		vehicle := t.vehicle
		if vehicle == nil {
			vehicle = t.trips.vehicleForTrip(ctx, t.row.ID, t.midnight())
		}
		byTrip := map[string][]gtfsdb.Frequency{t.row.ID: frequencies}
		status, err := t.trips.buildTripStatusForVehicle(ctx, t.agencyID, t.row.ID, vehicle, t.midnight(), t.at, byTrip)
		if err != nil {
			return nil, err
		}
		status.SituationIDs = t.Situations(ctx).IDs()
		startTripStatusAtServiceStart(status, byTrip, t.row.ID, t.ServiceStart(), t.at)
		return status, nil
	})
}

// Schedule is the trip's timetable.
func (t *Trip) Schedule(ctx context.Context) (*models.Schedule, error) {
	return t.schedule.get(func() (*models.Schedule, error) {
		return t.trips.buildTripSchedule(ctx, t.agencyID, t.midnight(), &t.row, t.location, t.at)
	})
}

// Frequency is the frequency window that applies, or nil for an ordinary trip.
func (t *Trip) Frequency(ctx context.Context) (*models.Frequency, error) {
	rows, err := t.frequencyRows(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	frequency := models.NewFrequencyFromServiceStart(*selectFrequencyFromStart(rows, t.ServiceStart(), t.at), t.ServiceStart())
	return &frequency, nil
}

func (t *Trip) frequencyRows(ctx context.Context) ([]gtfsdb.Frequency, error) {
	return t.frequencies.get(func() ([]gtfsdb.Frequency, error) {
		return t.trips.manager.GtfsDB.Queries.Memo(ctx).GetFrequenciesForTrip(ctx, t.row.ID)
	})
}

// Situations are the alerts for the trip as a whole, its route and its agency.
// They aren't alerts for one of its stops. This can't fail: Find has already
// loaded all it needs, and alerts are in memory.
func (t *Trip) Situations(context.Context) *situation.Set {
	set, _ := t.situations.get(func() (*situation.Set, error) {
		alerts := situation.NewSet(t.trips.manager)
		alerts.Add(t.trips.manager.GetAlertsByIDs(t.row.ID, t.row.RouteID, t.agencyID))
		return alerts, nil
	})
	return set
}

// AddStatusTo adds the stops and the trip that Status names to refs. Call it
// only if the status is published.
func (t *Trip) AddStatusTo(ctx context.Context, refs *reference.Set) error {
	status, err := t.Status(ctx)
	if err != nil {
		return err
	}
	t.addStops(refs, status.ClosestStop, status.NextStop)
	addTrips(refs, status.ActiveTripID)
	return nil
}

// AddScheduleTo does the same for Schedule.
func (t *Trip) AddScheduleTo(ctx context.Context, refs *reference.Set) error {
	schedule, err := t.Schedule(ctx)
	if err != nil {
		return err
	}
	for _, stopTime := range schedule.StopTimes {
		t.addStops(refs, stopTime.StopID)
	}
	addTrips(refs, schedule.NextTripID, schedule.PreviousTripID)
	return nil
}

// addStops takes published stop IDs. A trip publishes its stops under its own
// agency, so the prefix to remove is known.
func (t *Trip) addStops(refs *reference.Set, publishedIDs ...string) {
	for _, id := range publishedIDs {
		refs.AddStop(t.agencyID, utils.ExtractBareEntityID(id, t.agencyID))
	}
}

// addTrips takes published trip IDs. A linked trip can belong to another agency,
// so this splits at the first underscore, which is wrong for an agency ID that
// contains one. The copied code should return bare IDs and remove the need.
func addTrips(refs *reference.Set, publishedIDs ...string) {
	for _, id := range publishedIDs {
		if _, tripID, err := utils.ExtractAgencyIDAndCodeID(id); err == nil {
			refs.AddTrip(tripID)
		}
	}
}
