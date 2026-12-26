package tripstatus

import (
	"context"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

// Trip is one trip in the timetable, on one service day, seen at one moment. It
// knows nothing about buses: see Run.
type Trip struct {
	trips  *Trips
	row    gtfsdb.Trip
	agency Agency
	at     time.Time
	day    servicedate.Date

	alerts      answer[situation.Alerts]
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

// Schedule is the trip's timetable, and what it mentions.
func (t *Trip) Schedule(ctx context.Context) (*models.Schedule, *reference.Mentions, error) {
	schedule, err := t.trips.timetable.buildTripSchedule(ctx, t.agency.id, t.midnight(), &t.row, t.agency.location, t.at)
	if err != nil {
		return nil, nil, err
	}
	var mentions reference.Mentions
	mentions.AddStop(t.agency.id, schedule.stopIDs...)
	mentions.AddTrip(schedule.nextTripID, schedule.previousTripID)
	return schedule.Schedule, &mentions, nil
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

// Alerts are the alerts for the trip as a whole, its route and its agency. They
// aren't alerts for one of its stops. This can't fail: Find has already loaded all
// it needs, and alerts are in memory.
func (t *Trip) Alerts() situation.Alerts {
	alerts, _ := t.alerts.get(func() (situation.Alerts, error) {
		return situation.ForTrip(t.trips.manager, t.row.ID, t.row.RouteID, t.agency.id), nil
	})
	return alerts
}
