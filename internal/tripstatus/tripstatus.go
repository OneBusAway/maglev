// Package tripstatus answers: where is this bus, and how late is it?
//
// Start with Trips.Agency, then Trips.Find, which returns a Trip. Ask the Trip
// questions in any order. It works out each answer when first asked, and remembers
// it.
//
// PROTOTYPE. This file and trip.go are the package's public side, and all that a
// caller needs to read. The other files are copied from internal/restapi with
// few changes. Only what the trip-details endpoint needs is here: OnRoute,
// InBounds, LocateVehicle, AtStop, Canceled and VehicleID are not built.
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
)

var (
	// ErrAgencyNotFound means there is no such agency.
	ErrAgencyNotFound = errors.New("no such agency")
	// ErrTripNotFound means the agency has no such trip.
	ErrTripNotFound = errors.New("no such trip")
	// ErrNotInService means the trip exists, but doesn't run on the day asked for.
	ErrNotInService = errors.New("trip does not run on this day")
	// ErrVehicleNotOnTrip means the vehicle asked for isn't running the trip.
	ErrVehicleNotOnTrip = errors.New("vehicle is not on this trip")
)

// Trips finds trips for one request. It connects the objects that answer each
// part of the question, and they remember their answers, so that work on a block
// is done once. Don't share one between requests.
type Trips struct {
	manager   *gtfs.Manager
	days      *serviceDays
	timetable *timetable
	vehicles  *vehicles
	statuses  *statusBuilder
}

// NewTrips returns a Trips for one request.
func NewTrips(manager *gtfs.Manager, clock clock.Clock) *Trips {
	// Each object uses only those created before it.
	timetable := newTimetable(manager)
	blocks := newBlocks(manager, timetable)
	updates := newTripUpdates(manager, clock, blocks)
	deviations := &deviations{manager: manager}
	return &Trips{
		manager:   manager,
		days:      &serviceDays{manager: manager},
		timetable: timetable,
		vehicles: &vehicles{
			manager: manager, clock: clock, timetable: timetable, blocks: blocks, updates: updates, deviations: deviations,
		},
		statuses: &statusBuilder{
			manager: manager, timetable: timetable, blocks: blocks, updates: updates, deviations: deviations,
		},
	}
}

// Agency is an agency's ID with its time zone. Only Trips.Agency makes one, so the
// two always match.
type Agency struct {
	id       string
	location *time.Location
}

// Location is the time zone that the agency's service days and stop times are in.
func (a Agency) Location() *time.Location { return a.location }

// Agency looks up an agency. The error is ErrAgencyNotFound if there is no such
// agency. Any other error means the lookup failed.
func (ts *Trips) Agency(ctx context.Context, id string) (Agency, error) {
	row, err := ts.manager.GtfsDB.Queries.GetAgency(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Agency{}, ErrAgencyNotFound
	}
	if err != nil {
		return Agency{}, err
	}
	location, err := servicedate.AgencyLocation(id, row.Timezone)
	if err != nil {
		return Agency{}, err
	}
	return Agency{id: id, location: location}, nil
}

// Request says which trip to find, and the moment to see it at.
type Request struct {
	Agency    Agency // from Trips.Agency
	TripID    string // no agency prefix
	At        time.Time
	Day       servicedate.Date // optional: found from At if not set, or else the trip must run on it
	VehicleID string           // optional: the vehicle the client asked for
}

// Find returns one trip, and the run of the bus that serves it. The error is
// ErrTripNotFound, ErrNotInService or ErrVehicleNotOnTrip if there is nothing to
// return. Any other error means a lookup failed.
func (ts *Trips) Find(ctx context.Context, r Request) (*Trip, *Run, error) {
	queries := ts.manager.GtfsDB.Queries.Memo(ctx)
	row, err := queries.GetTrip(ctx, r.TripID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrTripNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	route, err := queries.GetRoute(ctx, row.RouteID)
	if err != nil {
		return nil, nil, fmt.Errorf("route %q of trip %q: %w", row.RouteID, row.ID, err)
	}
	if route.AgencyID != r.Agency.id {
		return nil, nil, ErrTripNotFound
	}

	trip := &Trip{trips: ts, row: row, agency: r.Agency, at: r.At, day: r.Day}
	if r.Day == (servicedate.Date{}) {
		if trip.day, err = ts.runningDay(ctx, trip, r.VehicleID != ""); err != nil {
			return nil, nil, err
		}
	} else if runs, err := ts.days.serviceActiveOn(ctx, row.ServiceID, r.Day); err != nil {
		return nil, nil, err
	} else if !runs {
		return nil, nil, ErrNotInService
	}
	run := &Run{trips: ts, serves: trip}
	if r.VehicleID != "" {
		vehicle := ts.vehicles.requestedVehicleForTrip(ctx, r.VehicleID, r.Agency.id, row.ID, trip.midnight())
		if vehicle == nil {
			return nil, nil, ErrVehicleNotOnTrip
		}
		run.vehicle = answer[*gogtfs.Vehicle]{asked: true, value: vehicle}
	}
	return trip, run, nil
}

// runningDay returns the service day the trip is running on. After midnight,
// that can be yesterday. When the client named a vehicle, the vehicle decides.
func (ts *Trips) runningDay(ctx context.Context, trip *Trip, vehicleNamed bool) (servicedate.Date, error) {
	if vehicleNamed {
		return ts.vehicles.tripUpdateVehicleServiceDate(ctx, trip.row.ID, trip.at, trip.agency.location), nil
	}
	return ts.days.runningServiceDateForTrip(ctx, trip.row, trip.at, trip.agency.location)
}
