package situation

import (
	"maglev.onebusaway.org/internal/gtfs"
)

// Alerts is a list of alerts, each under the ID it is published with. Use the
// same list for an entry's situationIds and for reference.Mentions, whose
// builder publishes the full records, so that every ID has a record.
type Alerts []Ref

// ForTrip returns the alerts for a trip as a whole, its route and its agency.
// They aren't alerts for one of its stops. The IDs have no agency prefix.
func ForTrip(manager *gtfs.Manager, tripID, routeID, agencyID string) Alerts {
	alerts := manager.GetAlertsByIDs(tripID, routeID, agencyID)
	return DedupeRefs(RefsFromAlerts(alerts, manager.FirstStaticAgencyID()))
}

// IDs returns every alert's ID, in order. It is never nil.
func (a Alerts) IDs() []string { return IDsFromRefs(a) }
