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
	"database/sql"
	"errors"
	"fmt"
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

// Finder answers questions about trips. There is one for the whole server. It
// keeps nothing between calls, so many requests can use it at once.
type Finder struct {
	manager    *gtfs.Manager
	directions *gtfs.AdvancedDirectionCalculator
	clock      clock.Clock
}

func NewFinder(manager *gtfs.Manager, directions *gtfs.AdvancedDirectionCalculator, clock clock.Clock) *Finder {
	return &Finder{manager: manager, directions: directions, clock: clock}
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
func (f *Finder) ForTrip(ctx context.Context, q TripQuery) (*models.TripDetails, *models.ReferencesModel, error) {
	ctx = gtfsdb.WithReadMemo(ctx)
	trip, err := f.find(ctx, q)
	if err != nil {
		return nil, nil, err
	}

	refs := reference.NewSet(f.manager, f.directions)
	refs.AddAgency(q.AgencyID)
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
	references.Situations = trip.Situations(ctx).References(ctx)
	return entry, references, nil
}

func (f *Finder) find(ctx context.Context, q TripQuery) (*tripstatus.Trip, error) {
	location, err := f.location(ctx, q.AgencyID)
	if err != nil {
		return nil, err
	}
	request := tripstatus.Request{
		AgencyID: q.AgencyID, TripID: q.TripID, VehicleID: q.VehicleID,
		Location: location, At: q.Time.In(location, f.clock.Now()),
	}
	if q.ServiceDate.IsSet() {
		request.Day = servicedate.FromInstant(q.ServiceDate.In(location, time.Time{}), location)
	}

	trip, err := tripstatus.NewTrips(f.manager, f.clock).Find(ctx, request)
	if errors.Is(err, tripstatus.ErrTripNotFound) || errors.Is(err, tripstatus.ErrVehicleNotOnTrip) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	// Per the wiki, naming a service date the trip doesn't run on is a 404.
	if q.ServiceDate.IsSet() {
		runs, err := trip.InService(ctx)
		if err != nil {
			return nil, err
		}
		if !runs {
			return nil, ErrNotFound
		}
	}
	return trip, nil
}

func (f *Finder) location(ctx context.Context, agencyID string) (*time.Location, error) {
	agency, err := f.manager.GtfsDB.Queries.GetAgency(ctx, agencyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	location, err := time.LoadLocation(agency.Timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone for agency %q: %w", agencyID, err)
	}
	return location, nil
}

// tripEntry fills in one entry, and adds what it names to refs.
func tripEntry(ctx context.Context, trip *tripstatus.Trip, include Include, refs *reference.Set) (*models.TripDetails, error) {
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
