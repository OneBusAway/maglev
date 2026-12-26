// Package tripstatus answers: what does the API say about this trip, and where is
// its bus?
//
// Handlers call Trips.Describe, which returns a finished entry and what it mentions.
// Other transit packages can call Trips.Find, which returns a Trip, for what the
// timetable says, and a Run, for what the bus is doing.
//
// PROTOTYPE. This file, describe.go, trip.go and run.go are the package's public
// side, and all that a caller needs to read. The other files are copied from
// internal/restapi with few changes. Only what the trip-details endpoint needs is
// here.
package tripstatus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	gogtfs "github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/servicedate"
	"maglev.onebusaway.org/internal/utils"
)

// ErrNotFound means there is nothing to return. The errors below say why, and each
// of them is an ErrNotFound.
var ErrNotFound = errors.New("not found")

var (
	// ErrAgencyNotFound means there is no such agency.
	ErrAgencyNotFound = fmt.Errorf("%w: no such agency", ErrNotFound)
	// ErrTripNotFound means the agency has no such trip.
	ErrTripNotFound = fmt.Errorf("%w: no such trip", ErrNotFound)
	// ErrNotInService means the trip exists, but doesn't run on the day asked for.
	ErrNotInService = fmt.Errorf("%w: trip does not run on this day", ErrNotFound)
	// ErrVehicleNotOnTrip means the vehicle asked for isn't running the trip.
	ErrVehicleNotOnTrip = fmt.Errorf("%w: vehicle is not on this trip", ErrNotFound)
)

// Trips finds trips for one request. It connects the objects that answer each
// part of the question, and they remember their answers, so that work on a block
// is done once. Don't share one between requests.
type Trips struct {
	manager   *gtfs.Manager // for alerts
	clock     clock.Clock
	days      *serviceDays
	timetable *timetable
	vehicles  *vehicles
	statuses  *statusBuilder
}

// NewTrips returns a Trips for one request.
func NewTrips(manager *gtfs.Manager, clock clock.Clock) *Trips {
	// Each object uses only those created before it.
	timetable := newTimetable(manager)
	blocks := newBlocks(timetable)
	updates := newTripUpdates(manager, clock, timetable, blocks)
	deviations := &deviations{manager: manager, timetable: timetable}
	return &Trips{
		manager:   manager,
		clock:     clock,
		days:      &serviceDays{timetable: timetable},
		timetable: timetable,
		vehicles: &vehicles{
			manager: manager, clock: clock, timetable: timetable, blocks: blocks, updates: updates, deviations: deviations,
		},
		statuses: &statusBuilder{
			manager: manager, timetable: timetable, blocks: blocks, updates: updates, deviations: deviations,
		},
	}
}

// agency is an agency's ID with its time zone. Only Trips.agency makes one, so the
// two always match.
type agency struct {
	id       string
	location *time.Location
}

func (ts *Trips) agency(ctx context.Context, id string) (agency, error) {
	row, err := ts.timetable.agency(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return agency{}, ErrAgencyNotFound
	}
	if err != nil {
		return agency{}, err
	}
	location, err := servicedate.AgencyLocation(id, row.Timezone)
	if err != nil {
		return agency{}, err
	}
	return agency{id: id, location: location}, nil
}

// Request says which trip, and the moment to see it at.
type Request struct {
	AgencyID, TripID string            // the trip ID has no agency prefix
	Time             utils.RequestTime // optional: now if not set
	ServiceDate      utils.RequestTime // optional: found from Time if not set, or else the trip must run on it
	VehicleID        string            // optional: the vehicle the client asked for, with its agency prefix
	Parts            Parts             // Find ignores this
}

// Find returns one trip, and the run of the bus that serves it. This is the method
// for transit packages that need only part of a description. The error is
// ErrNotFound if there is nothing to return. Any other error means a lookup failed.
func (ts *Trips) Find(ctx context.Context, r Request) (*Trip, *Run, error) {
	agency, err := ts.agency(ctx, r.AgencyID)
	if err != nil {
		return nil, nil, err
	}
	row, err := ts.timetable.trip(ctx, r.TripID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrTripNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	route, err := ts.timetable.route(ctx, row.RouteID)
	if err != nil {
		return nil, nil, fmt.Errorf("route %q of trip %q: %w", row.RouteID, row.ID, err)
	}
	if route.AgencyID != agency.id {
		return nil, nil, ErrTripNotFound
	}

	trip := &Trip{trips: ts, row: row, agency: agency, at: r.Time.In(agency.location, ts.clock.Now())}
	if trip.day, err = ts.serviceDay(ctx, trip, r); err != nil {
		return nil, nil, err
	}
	run := &Run{trips: ts, serves: trip}
	if r.VehicleID != "" {
		vehicle := ts.vehicles.requestedVehicleForTrip(ctx, r.VehicleID, agency.id, row.ID, trip.midnight())
		if vehicle == nil {
			return nil, nil, ErrVehicleNotOnTrip
		}
		run.vehicle = answer[*gogtfs.Vehicle]{asked: true, value: vehicle}
	}
	return trip, run, nil
}

// serviceDay returns the day the client asked for, if the trip runs on it, or else
// the day the trip is running on.
func (ts *Trips) serviceDay(ctx context.Context, trip *Trip, r Request) (servicedate.Date, error) {
	if !r.ServiceDate.IsSet() {
		return ts.runningDay(ctx, trip, r.VehicleID != "")
	}
	location := trip.agency.location
	day := servicedate.FromInstant(r.ServiceDate.In(location, time.Time{}), location)
	runs, err := ts.days.serviceActiveOn(ctx, trip.row.ServiceID, day)
	if err == nil && !runs {
		err = ErrNotInService
	}
	return day, err
}

// runningDay returns the service day the trip is running on. After midnight,
// that can be yesterday. When the client named a vehicle, the vehicle decides.
func (ts *Trips) runningDay(ctx context.Context, trip *Trip, vehicleNamed bool) (servicedate.Date, error) {
	if vehicleNamed {
		return ts.vehicles.tripUpdateVehicleServiceDate(ctx, trip.row.ID, trip.at, trip.agency.location), nil
	}
	return ts.days.runningServiceDateForTrip(ctx, trip.row, trip.at, trip.agency.location)
}
