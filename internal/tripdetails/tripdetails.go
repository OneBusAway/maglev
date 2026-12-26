// Package tripdetails answers: what does the API say about this trip? It returns
// a finished entry, with the trip's status, schedule and alerts, and the
// references that go with it.
//
// It doesn't work out where a bus is. Package tripstatus does that, and this
// package puts the answers together.
//
// PROTOTYPE. Only ForTrip is built. ForVehicle, ForRoute and ForLocation are not.
package tripdetails

import (
	"context"
	"errors"
	"time"

	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/tripstatus"
	"maglev.onebusaway.org/internal/utils"
)

// ErrNotFound means there is no such trip, or it isn't running as asked.
var ErrNotFound = errors.New("no such trip")

// Assembler puts together everything the API says about a trip: the entry, and the
// references for what it names. It decides what to leave out. Package tripstatus
// finds the trip and works out the answers.
//
// There is one for the whole server. It keeps nothing between calls, so many
// requests can use it at once.
type Assembler struct {
	manager    *gtfs.Manager
	references *reference.Builder
	clock      clock.Clock
}

func NewAssembler(manager *gtfs.Manager, references *reference.Builder, clock clock.Clock) *Assembler {
	return &Assembler{manager: manager, references: references, clock: clock}
}

// Include says which optional parts the client asked for.
type Include struct {
	Status, Schedule, Trip, References bool
}

// TripQuery asks about one trip.
type TripQuery struct {
	AgencyID, TripID  string
	VehicleID         string            // optional: must be running the trip
	ServiceDate, Time utils.RequestTime // optional
	Include           Include
}

// ForTrip returns one trip, and the references for everything it names. The
// references are never nil without an error.
func (a *Assembler) ForTrip(ctx context.Context, q TripQuery) (*models.TripDetails, *models.ReferencesModel, error) {
	ctx = gtfsdb.WithReadMemo(ctx)
	trip, run, err := a.find(ctx, q)
	if err != nil {
		return nil, nil, err
	}

	var mentions reference.Mentions
	mentions.AddAgency(q.AgencyID)
	mentions.AddSituations(trip.Alerts()...)
	if q.Include.Trip {
		mentions.AddTrip(trip.ID())
	}
	entry, err := tripEntry(ctx, trip, run, q.Include, &mentions)
	if err != nil {
		return nil, nil, err
	}
	if !q.Include.References {
		return entry, models.NewEmptyReferences(), nil
	}

	references, err := a.references.Build(ctx, &mentions)
	if err != nil {
		return nil, nil, err
	}
	return entry, references, nil
}

// find gets the trip that q asks about, and the run of its bus.
func (a *Assembler) find(ctx context.Context, q TripQuery) (*tripstatus.Trip, *tripstatus.Run, error) {
	trips := tripstatus.NewTrips(a.manager, a.clock)
	agency, err := trips.Agency(ctx, q.AgencyID)
	if err != nil {
		return nil, nil, notFoundOr(err)
	}
	location := agency.Location()
	request := tripstatus.Request{
		Agency: agency, TripID: q.TripID, VehicleID: q.VehicleID, At: q.Time.In(location, a.clock.Now()),
	}
	if q.ServiceDate.IsSet() {
		request.Day = servicedate.FromInstant(q.ServiceDate.In(location, time.Time{}), location)
	}
	trip, run, err := trips.Find(ctx, request)
	return trip, run, notFoundOr(err)
}

// notFoundOr returns ErrNotFound if err means there is nothing to return, or else
// err itself, which means a lookup failed.
func notFoundOr(err error) error {
	for _, nothing := range []error{
		tripstatus.ErrAgencyNotFound, tripstatus.ErrTripNotFound, tripstatus.ErrNotInService, tripstatus.ErrVehicleNotOnTrip,
	} {
		if errors.Is(err, nothing) {
			return ErrNotFound
		}
	}
	return err
}

// tripEntry fills in one entry, and adds what it mentions to mentions.
func tripEntry(ctx context.Context, trip *tripstatus.Trip, run *tripstatus.Run, include Include, mentions *reference.Mentions) (*models.TripDetails, error) {
	entry := &models.TripDetails{
		TripID:       trip.PublishedID(),
		ServiceDate:  models.NewModelTime(trip.ServiceStart()),
		SituationIDs: trip.Alerts().IDs(),
	}
	var err error
	if entry.Frequency, err = trip.Frequency(ctx); err != nil {
		return nil, err
	}

	if include.Schedule {
		// A schedule that can't be built is left out, but a status is a 500.
		// That is how the endpoint behaves today.
		schedule, named, err := trip.Schedule(ctx)
		if err != nil {
			logging.ForComponent(ctx, "tripdetails").Warn("leaving out schedule", "tripID", trip.ID(), "error", err)
		} else {
			entry.Schedule = schedule
			mentions.Merge(named)
		}
	}

	if include.Status {
		status, named, err := run.StatusFor(ctx, trip)
		if err != nil {
			return nil, err
		}
		publish := !status.IsUntracked()
		if !publish {
			// Nothing is tracking it, so it has a status only if the timetable
			// has it running now.
			if publish, err = trip.ScheduledNow(ctx); err != nil {
				return nil, err
			}
		}
		if publish {
			entry.Status = status
			mentions.Merge(named)
		}
	}
	return entry, nil
}
