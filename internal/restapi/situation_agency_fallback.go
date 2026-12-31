package restapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"maglev.onebusaway.org/gtfsdb"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
)

// situationAgencyFallback resolves the first static agency for one request. An
// alert with no agency of its own on a feed with no agency-ids is published under
// that agency, as Java's createId does. It is read from the database rather than
// cached by the process, so a request sees the feed the database holds even when
// another process imported it.
//
// Create one per request and pass it to every helper that builds situation IDs or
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

// agencyID returns the first static agency, reading it on the first call only.
// Call it only for an ID that can't be qualified without it, so a failed read
// fails no request that could do without. It returns "" when the feed has no
// agencies or the read failed; err tells those apart.
func (f *situationAgencyFallback) agencyID(ctx context.Context) string {
	if f.loaded {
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

// seed resolves the fallback from the feed's agency IDs, in ID order, when a
// helper has loaded them anyway. A value or error already read is kept.
func (f *situationAgencyFallback) seed(orderedAgencyIDs []string) {
	if f.loaded {
		return
	}
	f.loaded = true
	if len(orderedAgencyIDs) > 0 {
		f.id = orderedAgencyIDs[0]
	}
}

// err reports a failed read of the first static agency. IDs built after one lack
// their prefix, so the request must fail rather than return them.
func (f *situationAgencyFallback) err() error {
	return f.readErr
}

// refs pairs alerts with their situation IDs, as situationRefsFromAlerts does,
// reading the fallback agency only when an ID needs it. Each ID is kept once: the
// manager can't tell that an alert with no agency shares its ID with one that
// names the first static agency.
func (f *situationAgencyFallback) refs(ctx context.Context, alerts []internalgtfs.FeedAlert) []situationRef {
	firstStaticAgencyID := ""
	if slices.ContainsFunc(alerts, situationIDNeedsStaticAgency) {
		firstStaticAgencyID = f.agencyID(ctx)
	}
	return dedupeSituationRefs(situationRefsFromAlerts(alerts, firstStaticAgencyID))
}

// situationIDNeedsStaticAgency reports whether neither the alert nor its feed
// names an agency to prefix the situation ID with.
func situationIDNeedsStaticAgency(alert internalgtfs.FeedAlert) bool {
	return alert.ID != "" && agencyIDForAlert(alert, "") == ""
}
