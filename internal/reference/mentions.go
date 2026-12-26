package reference

import (
	"maglev.onebusaway.org/internal/situation"
	"maglev.onebusaway.org/internal/utils"
)

// Mentions records what one response mentions. It never touches the database:
// Builder.Build loads the details. The zero value is ready to use.
type Mentions struct {
	agencies, routes, trips ordered
	stops                   []stopKey
	seenStops               map[string]struct{} // by published ID
	situations              []situation.Ref
}

type stopKey struct{ agencyID, id string }

// AddAgency, AddRoute and AddTrip take database IDs, without an agency prefix.
func (m *Mentions) AddAgency(ids ...string) { m.agencies.add(ids...) }
func (m *Mentions) AddRoute(ids ...string)  { m.routes.add(ids...) }
func (m *Mentions) AddTrip(ids ...string)   { m.trips.add(ids...) }

// AddStop records stops under the agency whose prefix the response gave them.
func (m *Mentions) AddStop(agencyID string, ids ...string) {
	if m.seenStops == nil {
		m.seenStops = map[string]struct{}{}
	}
	for _, id := range ids {
		published := utils.FormCombinedID(agencyID, id)
		if _, ok := m.seenStops[published]; ok || published == "" {
			continue
		}
		m.seenStops[published] = struct{}{}
		m.stops = append(m.stops, stopKey{agencyID, id})
	}
}

// AddSituations records alerts under the IDs that the response gives them.
func (m *Mentions) AddSituations(refs ...situation.Ref) {
	m.situations = append(m.situations, refs...)
}

// Merge adds everything in other, which it doesn't change.
func (m *Mentions) Merge(other *Mentions) {
	m.AddAgency(other.agencies.ids...)
	m.AddRoute(other.routes.ids...)
	m.AddTrip(other.trips.ids...)
	for _, stop := range other.stops {
		m.AddStop(stop.agencyID, stop.id)
	}
	m.AddSituations(other.situations...)
}

// ordered is a set of IDs that remembers insertion order.
type ordered struct {
	seen map[string]struct{}
	ids  []string
}

func (o *ordered) add(ids ...string) {
	if o.seen == nil {
		o.seen = map[string]struct{}{}
	}
	for _, id := range ids {
		if _, ok := o.seen[id]; ok || id == "" {
			continue
		}
		o.seen[id] = struct{}{}
		o.ids = append(o.ids, id)
	}
}
