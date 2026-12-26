package restapi

import (
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/utils"
)

// addMentioned records the stops and trips that a trip's status and schedule name.
func addMentioned(refs *reference.Collector, status *models.TripStatus, stopTimes []models.StopTime, linkedTrips ...string) {
	addMentionedStops(refs, status, stopTimes)
	if status != nil {
		linkedTrips = append(linkedTrips, status.ActiveTripID)
	}
	for _, id := range linkedTrips {
		if _, tripID, err := utils.ExtractAgencyIDAndCodeID(id); err == nil {
			refs.AddTrip(tripID)
		}
	}
}

// addCombinedStop records stops given by their combined IDs.
func addCombinedStop(refs *reference.Collector, ids ...string) {
	for _, id := range ids {
		if agencyID, stopID, err := utils.ExtractAgencyIDAndCodeID(id); err == nil {
			refs.AddStop(agencyID, stopID)
		}
	}
}

// addMentionedStops records only the stops that a status and schedule name.
func addMentionedStops(refs *reference.Collector, status *models.TripStatus, stopTimes []models.StopTime) {
	if status != nil {
		addCombinedStop(refs, status.ClosestStop, status.NextStop)
	}
	for _, st := range stopTimes {
		addCombinedStop(refs, st.StopID)
	}
}
