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
	directions *gtfs.AdvancedDirectionCalculator
	clock      clock.Clock
}

func NewAssembler(manager *gtfs.Manager, directions *gtfs.AdvancedDirectionCalculator, clock clock.Clock) *Assembler {
	return &Assembler{manager: manager, directions: directions, clock: clock}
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
	trip, err := a.trip(ctx, q)
	if err != nil {
		return nil, nil, err
	}

	refs := reference.NewCollector(a.manager, a.directions)
	refs.AddAgency(q.AgencyID)
	refs.AddSituations(trip.Situations(ctx)...)
	if q.Include.Trip {
		refs.AddTrip(trip.ID())
	}
	entry, err := tripEntry(ctx, trip, q.Include, refs)
	if err != nil {
		return nil, nil, err
	}
	if !q.Include.References {
		return entry, models.NewEmptyReferences(), nil
	}

	references, err := refs.Build(ctx)
	if err != nil {
		return nil, nil, err
	}
	return entry, references, nil
}

// trip gets the trip that q asks about.
func (a *Assembler) trip(ctx context.Context, q TripQuery) (*tripstatus.Trip, error) {
	trips := tripstatus.NewTrips(a.manager, a.clock)
	agency, err := trips.Agency(ctx, q.AgencyID)
	if err != nil {
		return nil, notFoundOr(err)
	}
	location := agency.Location()
	request := tripstatus.Request{
		Agency: agency, TripID: q.TripID, VehicleID: q.VehicleID, At: q.Time.In(location, a.clock.Now()),
	}
	if q.ServiceDate.IsSet() {
		request.Day = servicedate.FromInstant(q.ServiceDate.In(location, time.Time{}), location)
	}
	trip, err := trips.Find(ctx, request)
	return trip, notFoundOr(err)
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

// tripEntry fills in one entry, and adds what it names to refs.
func tripEntry(ctx context.Context, trip *tripstatus.Trip, include Include, refs *reference.Collector) (*models.TripDetails, error) {
	entry := &models.TripDetails{
		TripID:       trip.PublishedID(),
		ServiceDate:  models.NewModelTime(trip.ServiceStart()),
		SituationIDs: trip.Situations(ctx).IDs(),
	}
	var err error
	if entry.Frequency, err = trip.Frequency(ctx); err != nil {
		return nil, err
	}

	if include.Schedule {
		// A schedule that can't be built is left out, but a status is a 500.
		// That is how the endpoint behaves today.
		if entry.Schedule, err = trip.Schedule(ctx); err != nil {
			logging.ForComponent(ctx, "tripdetails").Warn("leaving out schedule", "tripID", trip.ID(), "error", err)
		} else if err = trip.AddScheduleTo(ctx, refs); err != nil {
			return nil, err
		}
	}

	if include.Status {
		if entry.Status, err = publishedStatus(ctx, trip); err != nil {
			return nil, err
		}
		if entry.Status != nil {
			if err = trip.AddStatusTo(ctx, refs); err != nil {
				return nil, err
			}
		}
	}
	return entry, nil
}

// publishedStatus returns the trip's status, or nil if it has none to publish:
// nothing is tracking it, and the timetable doesn't have it running now.
func publishedStatus(ctx context.Context, trip *tripstatus.Trip) (*models.TripStatus, error) {
	status, err := trip.Status(ctx)
	if err != nil || !status.IsUntracked() {
		return status, err
	}
	scheduled, err := trip.ScheduledNow(ctx)
	if err != nil || !scheduled {
		return nil, err
	}
	return status, nil
}
