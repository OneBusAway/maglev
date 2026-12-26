package restapi

import (
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/reference"
	"maglev.onebusaway.org/internal/utils"
)

// addMentioned records the stops and trips that a trip's status and schedule name.
func addMentioned(mentions *reference.Mentions, status *models.TripStatus, stopTimes []models.StopTime, linkedTrips ...string) {
	addMentionedStops(mentions, status, stopTimes)
	if status != nil {
		linkedTrips = append(linkedTrips, status.ActiveTripID)
	}
	for _, id := range linkedTrips {
		if _, tripID, err := utils.ExtractAgencyIDAndCodeID(id); err == nil {
			mentions.AddTrip(tripID)
		}
	}
}

// addCombinedStop records stops given by their combined IDs.
func addCombinedStop(mentions *reference.Mentions, ids ...string) {
	for _, id := range ids {
		if agencyID, stopID, err := utils.ExtractAgencyIDAndCodeID(id); err == nil {
			mentions.AddStop(agencyID, stopID)
		}
	}
}

// addMentionedStops records only the stops that a status and schedule name.
func addMentionedStops(mentions *reference.Mentions, status *models.TripStatus, stopTimes []models.StopTime) {
	if status != nil {
		addCombinedStop(mentions, status.ClosestStop, status.NextStop)
	}
	for _, st := range stopTimes {
		addCombinedStop(mentions, st.StopID)
	}
}
