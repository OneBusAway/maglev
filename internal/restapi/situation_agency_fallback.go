package restapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

// situationAgencyFallback resolves the first static agency for one request. An
// alert with no agency of its own on a feed with no agency-ids is published under
// that agency, as Java's createId does. It is read from the database rather than
// cached by the process, so a request sees the feed the database holds even when
// another process imported it.
//
// Create one per request and pass it to every helper that builds situation
// references, so they agree on the prefix and the agency is read at most once.
// Helpers carry on with "" after a failed read, many of them on paths that only
// log errors, so the handler must check err before it writes a response. It is
// not safe for concurrent use.
type situationAgencyFallback struct {
	queries *gtfsdb.Queries
	loaded  bool
	id      string
	readErr error
}

func (api *RestAPI) newSituationAgencyFallback() *situationAgencyFallback {
	return &situationAgencyFallback{queries: api.GtfsManager.GtfsDB.Queries}
}

// forAlerts returns the first static agency when one of alerts needs it, reading
// it on the first such call only. It returns "" without a query when none does,
// and "" when the feed has no agencies or the read failed; err tells those apart.
func (f *situationAgencyFallback) forAlerts(ctx context.Context, alerts []internalgtfs.FeedAlert) string {
	if f.loaded || !anyAlertNeedsStaticAgency(alerts) {
		return f.id
	}
	f.loaded = true
	id, err := f.queries.GetFirstAgencyID(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		f.readErr = fmt.Errorf("failed to read the first static agency: %w", err)
		return ""
	}
	f.id = id
	return id
}

// err reports a failed read of the first static agency. Situation IDs built
// after one lack their prefix, so the request must fail rather than return them.
func (f *situationAgencyFallback) err() error {
	return f.readErr
}

// refs pairs alerts with their situation IDs, as situationRefsFromAlerts does,
// after resolving the fallback agency they need. Each ID is kept once: the
// manager can't tell that an alert with no agency shares its ID with one that
// names the first static agency.
func (f *situationAgencyFallback) refs(ctx context.Context, alerts []internalgtfs.FeedAlert) []situationRef {
	return dedupeSituationRefs(situationRefsFromAlerts(alerts, f.forAlerts(ctx, alerts)))
}

// anyAlertNeedsStaticAgency reports whether an alert's situation ID or one of its
// informed entities would fall back to the first static agency: see
// agencyIDForAlert and entityFallbackAgency.
func anyAlertNeedsStaticAgency(alerts []internalgtfs.FeedAlert) bool {
	for _, alert := range alerts {
		if alert.ID == "" || alert.FeedAgencyID != "" {
			continue
		}
		if internalgtfs.AlertAgencyID(alert.Alert) == "" {
			return true
		}
		for _, entity := range alert.InformedEntities {
			if getStringValue(entity.AgencyID) == "" {
				return true
			}
		}
	}
	return false
}
