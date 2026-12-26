package tripstatus

import (
	"context"

	gogtfs "github.com/OneBusAway/go-gtfs"
	"maglev.onebusaway.org/gtfsdb"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
)

// Run is one bus working through its block, on one service day, seen at one
// moment. The bus may be on a different trip from the one that was asked for.
type Run struct {
	trips   *Trips
	serves  *Trip // the trip it was found from
	vehicle answer[*gogtfs.Vehicle]
}

// bus returns the vehicle, or nil if there is none. If the client didn't name one,
// this looks for it the first time.
func (r *Run) bus(ctx context.Context) *gogtfs.Vehicle {
	vehicle, _ := r.vehicle.get(func() (*gogtfs.Vehicle, error) {
		return r.trips.vehicles.vehicleForTrip(ctx, r.serves.row.ID, r.serves.midnight()), nil
	})
	return vehicle
}

// StatusFor returns the status to publish in the entry for trip, which is a trip
// in this run's block, and what the status mentions. The alerts, the place in the
// block and the agency prefixes are the trip's. The rest is about the bus.
//
// The status is never nil without an error. With no live data, it comes from the
// timetable, and its IsUntracked is true.
func (r *Run) StatusFor(ctx context.Context, trip *Trip) (*models.TripStatus, *reference.Mentions, error) {
	frequencies, err := trip.frequencyRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	byTrip := map[string][]gtfsdb.Frequency{trip.row.ID: frequencies}
	status, err := r.trips.statuses.buildTripStatusForVehicle(ctx, trip.agency.id, trip.row.ID, r.bus(ctx), trip.midnight(), trip.at, byTrip)
	if err != nil {
		return nil, nil, err
	}
	status.SituationIDs = trip.Alerts().IDs()
	startTripStatusAtServiceStart(status, byTrip, trip.row.ID, trip.ServiceStart(), trip.at)

	var mentions reference.Mentions
	mentions.AddStop(trip.agency.id, status.closestStopID, status.nextStopID)
	mentions.AddTrip(status.activeTripID)
	return status.TripStatus, &mentions, nil
}
