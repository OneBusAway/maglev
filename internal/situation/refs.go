// Package situation turns GTFS-RT alerts into the situations a response
// carries, and into the IDs that refer to them.
//
// An entry's situationIds and the response's references.situations must use the
// same ID, or the IDs resolve to nothing. Everything that derives one derives
// the other, so the two cannot drift apart.
package situation

import internalgtfs "maglev.onebusaway.org/internal/gtfs"

// Ref pairs an alert with the situation ID that both list entries and
// situation references use to refer to it.
type Ref struct {
	ID    string
	Alert internalgtfs.FeedAlert
}

// RefsFromAlerts drops alerts with no ID and pairs the rest with the
// situation ID used to refer to them.
func RefsFromAlerts(alerts []internalgtfs.FeedAlert, firstStaticAgencyID string) []Ref {
	refs := make([]Ref, 0, len(alerts))
	for _, alert := range alerts {
		if alert.ID == "" {
			continue
		}
		refs = append(refs, Ref{ID: internalgtfs.SituationID(alert.ID, AgencyIDForAlert(alert, firstStaticAgencyID)), Alert: alert})
	}
	return refs
}

// DedupeRefs returns the refs with each situation ID kept once, in the
// order they first appear. Resolving one entry from more than one trip reaches
// the same alert through each of them.
func DedupeRefs(refs []Ref) []Ref {
	seen := make(map[string]struct{}, len(refs))
	unique := make([]Ref, 0, len(refs))
	for _, ref := range refs {
		if _, ok := seen[ref.ID]; ok {
			continue
		}
		seen[ref.ID] = struct{}{}
		unique = append(unique, ref)
	}
	return unique
}

// IDsFromRefs returns the situation IDs of already-resolved references,
// so entry IDs are always derived the same way the references are.
func IDsFromRefs(refs []Ref) []string {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	return ids
}

// AgencyIDForAlert returns the agency whose prefix an alert's situation ID
// carries. It prefers the alert's own informed entity, then the feed's first
// configured agency, which is what Java's createId uses. For a feed with no
// agency-ids, Java defaults to the full agency set, so the first static agency
// is the fallback.
//
// The result depends only on the alert and the feed, never on the request, so
// one alert is published under one ID whichever path reaches it.
func AgencyIDForAlert(alert internalgtfs.FeedAlert, firstStaticAgencyID string) string {
	if agencyID := internalgtfs.AlertAgencyID(alert.Alert); agencyID != "" {
		return agencyID
	}
	if alert.FeedAgencyID != "" {
		return alert.FeedAgencyID
	}
	return firstStaticAgencyID
}

// Collector deduplicates the alerts referenced by list entries so the
// response emits one situation reference per distinct situation ID.
type Collector struct {
	seen map[string]struct{}
	refs []Ref
}

// NewCollector returns an empty Collector.
func NewCollector() *Collector {
	return &Collector{seen: make(map[string]struct{})}
}

// Add records the alerts affecting one trip and returns their situation IDs.
func (c *Collector) Add(alerts []internalgtfs.FeedAlert, firstStaticAgencyID string) []string {
	return c.AddRefs(RefsFromAlerts(alerts, firstStaticAgencyID))
}

// AddRefs records already-resolved situation references and returns their IDs.
func (c *Collector) AddRefs(refs []Ref) []string {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.ID)
		if _, ok := c.seen[ref.ID]; ok {
			continue
		}
		c.seen[ref.ID] = struct{}{}
		c.refs = append(c.refs, ref)
	}
	return ids
}

// Refs returns the distinct references recorded so far, in the order they were
// first added.
func (c *Collector) Refs() []Ref {
	return c.refs
}
