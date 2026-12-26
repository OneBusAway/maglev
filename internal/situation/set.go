package situation

import (
	"maglev.onebusaway.org/internal/gtfs"
)

// Set is an ordered set of alerts, each under the ID it is published with. An
// entry's situationIds and the response's references.situations come from the
// same Set, so they always match. A nil Set reads as an empty one.
type Set struct {
	manager *gtfs.Manager
	refs    []Ref
	seen    map[string]struct{}
}

// NewSet returns an empty Set.
func NewSet(manager *gtfs.Manager) *Set {
	return &Set{manager: manager, seen: map[string]struct{}{}}
}

// ForTrip returns the alerts for a trip as a whole, its route and its agency.
// They aren't alerts for one of its stops. The IDs have no agency prefix.
func ForTrip(manager *gtfs.Manager, tripID, routeID, agencyID string) *Set {
	set := NewSet(manager)
	set.Add(manager.GetAlertsByIDs(tripID, routeID, agencyID))
	return set
}

// Add records alerts and returns their IDs, including any already in the set.
func (s *Set) Add(alerts []gtfs.FeedAlert) []string {
	return s.add(RefsFromAlerts(alerts, s.manager.FirstStaticAgencyID()))
}

// Merge records everything in other and returns other's IDs.
func (s *Set) Merge(other *Set) []string {
	if other == nil {
		return []string{}
	}
	return s.add(other.refs)
}

// IDs returns every ID, in the order added. It is never nil.
func (s *Set) IDs() []string {
	if s == nil {
		return []string{}
	}
	return IDsFromRefs(s.refs)
}

// Refs returns every alert with its ID, in the same order as IDs. Give them to
// reference.Set, which publishes the full records.
func (s *Set) Refs() []Ref {
	if s == nil {
		return nil
	}
	return s.refs
}

func (s *Set) add(refs []Ref) []string {
	refs = DedupeRefs(refs)
	for _, ref := range refs {
		if _, ok := s.seen[ref.ID]; !ok {
			s.seen[ref.ID] = struct{}{}
			s.refs = append(s.refs, ref)
		}
	}
	return IDsFromRefs(refs)
}
