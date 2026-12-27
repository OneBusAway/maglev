package tripstatus

import (
	"context"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
)

// Parts says which optional parts of a description the client wants.
type Parts struct {
	Status, Schedule bool
	Trip             bool // the trip itself, in the mentions
}

// Description is what the API says about one trip.
type Description = reference.Described[*models.TripDetails]

// Describe finds a trip and its run, and returns everything the API says about
// them. This is the method for handlers. The error is ErrNotFound if there is
// nothing to describe. Any other error means a lookup failed.
func (ts *Trips) Describe(ctx context.Context, r Request) (*Description, error) {
	ctx = gtfsdb.WithReadMemo(ctx)
	trip, run, err := ts.Find(ctx, r)
	if err != nil {
		return nil, err
	}
	d := &Description{
		Body: &models.TripDetails{
			TripID:       trip.PublishedID(),
			ServiceDate:  models.NewModelTime(trip.ServiceStart()),
			SituationIDs: trip.Alerts().IDs(),
		},
		Mentions: &reference.Mentions{},
	}
	d.Mentions.AddAgency(r.AgencyID)
	d.Mentions.AddSituations(trip.Alerts()...)
	if r.Parts.Trip {
		d.Mentions.AddTrip(trip.ID())
	}
	if d.Body.Frequency, err = trip.Frequency(ctx); err != nil {
		return nil, err
	}
	if r.Parts.Schedule {
		addSchedule(ctx, d, trip)
	}
	if r.Parts.Status {
		if err := addStatus(ctx, d, trip, run); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// addSchedule leaves out a schedule that can't be built, where addStatus fails.
// That is how the trip-details endpoint has always behaved.
func addSchedule(ctx context.Context, d *Description, trip *Trip) {
	schedule, mentions, err := trip.Schedule(ctx)
	if err != nil {
		logging.ForComponent(ctx, "tripstatus").Warn("leaving out schedule", "tripID", trip.ID(), "error", err)
		return
	}
	d.Body.Schedule = schedule
	d.Mentions.Merge(mentions)
}

// addStatus leaves out the status of a trip that isn't running: nothing is tracking
// it, and the timetable doesn't have it running now.
func addStatus(ctx context.Context, d *Description, trip *Trip, run *Run) error {
	status, mentions, err := run.StatusFor(ctx, trip)
	if err != nil {
		return err
	}
	if status.IsUntracked() {
		if scheduled, err := trip.ScheduledNow(ctx); err != nil || !scheduled {
			return err
		}
	}
	d.Body.Status = status
	d.Mentions.Merge(mentions)
	return nil
}
