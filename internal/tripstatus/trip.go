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
	trips   *Trips
	row     gtfsdb.Trip
	agency  Agency
	at      time.Time
	day     servicedate.Date
	vehicle *gogtfs.Vehicle // the one the client asked for, or nil

	status      answer[*namedStatus]
	schedule    answer[*namedSchedule]
	situations  answer[situation.Alerts]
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
func (t *Trip) PublishedID() string { return utils.FormCombinedID(t.agency.id, t.row.ID) }

// ServiceStart is when the trip's service day starts: noon minus 12 hours,
// which isn't midnight on days when the clocks change.
func (t *Trip) ServiceStart() time.Time { return t.day.Start(t.agency.location) }

// midnight is what most of the copied code takes as a service date.
func (t *Trip) midnight() time.Time { return t.day.Midnight(t.agency.location) }

// ScheduledNow reports whether the timetable has the trip running at this
// moment. It ignores live data.
func (t *Trip) ScheduledNow(ctx context.Context) (bool, error) {
	frequencies, err := t.frequencyRows(ctx)
	if err != nil {
		return false, err
	}
	return t.trips.days.tripScheduledToRunAt(ctx, t.row, frequencies, t.day, t.at.Sub(t.ServiceStart()), false)
}

// Status is where the trip's bus is and how late it is. It is never nil without
// an error. A trip with no live data has a status whose IsUntracked is true.
func (t *Trip) Status(ctx context.Context) (*models.TripStatus, error) {
	status, err := t.namedStatus(ctx)
	if err != nil {
		return nil, err
	}
	return status.TripStatus, nil
}

func (t *Trip) namedStatus(ctx context.Context) (*namedStatus, error) {
	return t.status.get(func() (*namedStatus, error) {
		frequencies, err := t.frequencyRows(ctx)
		if err != nil {
			return nil, err
		}
		vehicle := t.vehicle
		if vehicle == nil {
			vehicle = t.trips.vehicles.vehicleForTrip(ctx, t.row.ID, t.midnight())
		}
		byTrip := map[string][]gtfsdb.Frequency{t.row.ID: frequencies}
		status, err := t.trips.statuses.buildTripStatusForVehicle(ctx, t.agency.id, t.row.ID, vehicle, t.midnight(), t.at, byTrip)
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
	schedule, err := t.namedSchedule(ctx)
	if err != nil {
		return nil, err
	}
	return schedule.Schedule, nil
}

func (t *Trip) namedSchedule(ctx context.Context) (*namedSchedule, error) {
	return t.schedule.get(func() (*namedSchedule, error) {
		return t.trips.timetable.buildTripSchedule(ctx, t.agency.id, t.midnight(), &t.row, t.agency.location, t.at)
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
func (t *Trip) Situations(context.Context) situation.Alerts {
	alerts, _ := t.situations.get(func() (situation.Alerts, error) {
		return situation.ForTrip(t.trips.manager, t.row.ID, t.row.RouteID, t.agency.id), nil
	})
	return alerts
}

// AddStatusTo adds the stops and the trip that Status names to mentions. Call it
// only if the status is published.
func (t *Trip) AddStatusTo(ctx context.Context, mentions *reference.Mentions) error {
	status, err := t.namedStatus(ctx)
	if err != nil {
		return err
	}
	mentions.AddStop(t.agency.id, status.closestStopID, status.nextStopID)
	mentions.AddTrip(status.activeTripID)
	return nil
}

// AddScheduleTo does the same for Schedule.
func (t *Trip) AddScheduleTo(ctx context.Context, mentions *reference.Mentions) error {
	schedule, err := t.namedSchedule(ctx)
	if err != nil {
		return err
	}
	mentions.AddStop(t.agency.id, schedule.stopIDs...)
	mentions.AddTrip(schedule.nextTripID, schedule.previousTripID)
	return nil
}
