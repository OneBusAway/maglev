package situation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/OneBusAway/go-gtfs"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
	internalgtfs "maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/logging"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

type situationEntityIDs struct {
	routes, stops, trips []string
}

type situationAgencyLookup struct {
	known                map[string]struct{}
	firstStaticAgencyID  string
	routes, stops, trips map[string]string
}

// collectSituationEntityIDs includes raw and possibly qualified IDs so database
// resolution can take precedence over an alert's fallback agency.
func collectSituationEntityIDs(alerts []internalgtfs.FeedAlert) situationEntityIDs {
	var ids situationEntityIDs
	for _, alert := range alerts {
		for _, entity := range alert.InformedEntities {
			route, stop, trip := extractRawEntityIDs(entity)
			ids.routes = appendSituationCandidates(ids.routes, route)
			ids.stops = appendSituationCandidates(ids.stops, stop)
			ids.trips = appendSituationCandidates(ids.trips, trip)
		}
	}
	return ids
}

// appendSituationCandidates also tries the suffix after the first underscore;
// the database lookup later decides whether that underscore was a prefix.
func appendSituationCandidates(ids []string, id string) []string {
	if id == "" {
		return ids
	}
	ids = append(ids, id)
	if parts := strings.SplitN(id, "_", 2); len(parts) == 2 {
		ids = append(ids, parts[1])
	}
	return ids
}

// loadSituationAgencies keeps independent lookup failures local: missing maps
// fall back during qualification rather than preventing situation construction.
func loadSituationAgencies(ctx context.Context, manager *internalgtfs.Manager, alerts []internalgtfs.FeedAlert) situationAgencyLookup {
	agencies := situationAgencyLookup{
		known: make(map[string]struct{}), routes: make(map[string]string),
		stops: make(map[string]string), trips: make(map[string]string),
	}
	if manager == nil || manager.GtfsDB == nil || manager.GtfsDB.Queries == nil {
		return agencies
	}
	ids := collectSituationEntityIDs(alerts)
	agencies.firstStaticAgencyID = manager.FirstStaticAgencyID()
	loadSituationKnownAgencies(ctx, manager, agencies.known)
	loadSituationRouteAgencies(ctx, manager, ids.routes, agencies.routes, "routes")
	loadSituationStopAgencies(ctx, manager, ids.stops, agencies.stops)
	loadSituationTripAgencies(ctx, manager, ids.trips, agencies)
	return agencies
}

// loadSituationKnownAgencies identifies prefixes that qualification may retain
// even when the referenced entity is absent from the static feed.
func loadSituationKnownAgencies(ctx context.Context, manager *internalgtfs.Manager, agencies map[string]struct{}) {
	ids, err := manager.GtfsDB.Queries.ListAgencyIds(ctx)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server"), "failed to fetch agencies for situation reference", err)
		return
	}
	for _, id := range ids {
		agencies[id] = struct{}{}
	}
}

// loadSituationRouteAgencies deduplicates candidates and publishes results only
// after every batch succeeds, leaving the existing map intact on failure.
func loadSituationRouteAgencies(ctx context.Context, manager *internalgtfs.Manager, ids []string, agencies map[string]string, purpose string) {
	slices.Sort(ids)
	routes, err := utils.QueryInBatches(ctx, slices.Compact(ids), manager.GtfsDB.Queries.GetRoutesByIDs)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server"), "failed to fetch "+purpose+" for situation reference", err)
		return
	}
	for _, route := range routes {
		agencies[route.ID] = route.AgencyID
	}
}

// loadSituationStopAgencies keeps the first agency returned for a shared stop;
// GetAgenciesForStops orders those rows by agency ID.
func loadSituationStopAgencies(ctx context.Context, manager *internalgtfs.Manager, ids []string, agencies map[string]string) {
	slices.Sort(ids)
	rows, err := utils.QueryInBatches(ctx, slices.Compact(ids), manager.GtfsDB.Queries.GetAgenciesForStops)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server"), "failed to fetch stops for situation reference", err)
		return
	}
	for _, row := range rows {
		if _, exists := agencies[row.StopID]; !exists {
			agencies[row.StopID] = row.ID
		}
	}
}

// loadSituationTripAgencies reuses loaded routes and fetches only missing route
// candidates, retaining already resolved trip agencies if that lookup fails.
func loadSituationTripAgencies(ctx context.Context, manager *internalgtfs.Manager, ids []string, agencies situationAgencyLookup) {
	slices.Sort(ids)
	trips, err := utils.QueryInBatches(ctx, slices.Compact(ids), manager.GtfsDB.Queries.GetTripsByIDs)
	if err != nil {
		logQueryError(logging.ForComponent(ctx, "http_server"), "failed to fetch trips for situation reference", err)
		return
	}
	var missingRouteIDs []string
	for _, trip := range trips {
		if agency, ok := agencies.routes[trip.RouteID]; ok {
			agencies.trips[trip.ID] = agency
		} else {
			missingRouteIDs = append(missingRouteIDs, trip.RouteID)
		}
	}
	if len(missingRouteIDs) == 0 {
		return
	}
	loadSituationRouteAgencies(ctx, manager, missingRouteIDs, agencies.routes, "missing routes")
	for _, trip := range trips {
		if agency, ok := agencies.routes[trip.RouteID]; ok {
			agencies.trips[trip.ID] = agency
		}
	}
}

// situationConsequences preserves an empty array for absent or unknown effects.
func situationConsequences(effect gtfs.AlertEffect) []models.SituationConsequence {
	consequences := make([]models.SituationConsequence, 0)
	if alertHasEffect(effect) {
		consequences = append(consequences, models.SituationConsequence{
			Condition: "",
			ConditionDetails: &models.SituationConditionDetails{
				DiversionPath: models.Polyline{}, DiversionStopIDs: []string{},
			},
		})
	}
	return consequences
}

// situationSeverityNoImpact is the severity of every GTFS-RT situation. Java
// never copies a severity from a GTFS-RT alert, so it always serves its
// default ("noImpact"), whatever the alert's effect.
const situationSeverityNoImpact = "noImpact"

// buildSituationReference constructs one situation without reordering selectors
// or consulting the database again.
func buildSituationReference(alert internalgtfs.FeedAlert, agencies situationAgencyLookup) models.Situation {
	situation := models.Situation{
		ID:                 alert.ID,
		CreationTime:       models.NewModelTime(time.Time{}),
		ActiveWindows:      situationActiveWindows(alert.Alert),
		AllAffects:         situationAffectedEntities(alert, agencies),
		ConsequenceMessage: "",
		Consequences:       situationConsequences(alert.Effect),
		PublicationWindows: []any{},
		Reason:             mapAlertCauseToReason(alert.Cause),
		Severity:           situationSeverityNoImpact,
	}

	situation.Summary = firstSituationTranslation(alert.Header)
	situation.Description = firstSituationTranslation(alert.Description)
	situation.URL = firstSituationTranslation(alert.URL)
	return situation
}

// firstSituationTranslation considers only the first entry; an empty first
// text suppresses the field even when a later translation is populated.
func firstSituationTranslation(texts []gtfs.AlertText) *models.TranslatedString {
	if len(texts) == 0 || texts[0].Text == "" {
		return nil
	}
	return &models.TranslatedString{Value: texts[0].Text, Lang: texts[0].Language}
}

// situationActiveWindows preserves input order. An open end stays zero. See
// ActiveWindow for how each bound is written to the JSON.
func situationActiveWindows(alert gtfs.Alert) []models.ActiveWindow {
	windows := make([]models.ActiveWindow, 0, len(alert.ActivePeriods))
	for _, period := range alert.ActivePeriods {
		window := models.ActiveWindow{}
		if period.StartsAt != nil {
			window.From = period.StartsAt.UnixMilli()
		}
		if period.EndsAt != nil {
			window.To = period.EndsAt.UnixMilli()
		}
		windows = append(windows, window)
	}
	return windows
}

// situationAffectedEntities preserves repeated selectors and their order while
// qualifying IDs from database ownership before applying fallback agencies.
func situationAffectedEntities(alert internalgtfs.FeedAlert, agencies situationAgencyLookup) []models.AffectedEntity {
	entities := make([]models.AffectedEntity, 0, len(alert.InformedEntities))
	for _, entity := range alert.InformedEntities {
		rawRouteID, rawStopID, rawTripID := extractRawEntityIDs(entity)

		fallbackAgency := entityFallbackAgency(alert, entity, agencies.firstStaticAgencyID)

		routeID := qualifyEntityID(rawRouteID, fallbackAgency, agencies.routes, agencies.known)
		stopID := qualifyEntityID(rawStopID, fallbackAgency, agencies.stops, agencies.known)
		tripID := qualifyEntityID(rawTripID, fallbackAgency, agencies.trips, agencies.known)

		affectedEntity := models.AffectedEntity{
			AgencyID:      getStringValue(entity.AgencyID),
			ApplicationID: "",
			DirectionID:   "", // Java never sets this from a GTFS-RT selector
			RouteID:       routeID,
			StopID:        stopID,
			TripID:        tripID,
		}

		entities = append(entities, affectedEntity)
	}
	return entities
}

// BuildReferences converts collected alerts into situation references,
// attaching the IDs and alert creation times retained by the collector.
// buildFromAlerts emits raw alert IDs and preserves input order one-for-one.
func BuildReferences(ctx context.Context, manager *internalgtfs.Manager, refs []Ref) []models.Situation {
	if len(refs) == 0 {
		return []models.Situation{}
	}

	alerts := make([]internalgtfs.FeedAlert, 0, len(refs))
	for _, ref := range refs {
		alerts = append(alerts, ref.Alert)
	}

	reqLogger := logging.ForComponent(ctx, "http_server")
	situations := buildFromAlerts(ctx, manager, alerts)
	if len(situations) != len(refs) {
		// Metadata is paired by position, so a length change in
		// buildFromAlerts would silently misattribute it.
		reqLogger.Error("situation reference count does not match the alerts it was built from", "error",
			fmt.Errorf("built %d situations from %d alerts", len(situations), len(refs)))
		return situations
	}

	for i := range situations {
		situations[i].ID = refs[i].ID
		situations[i].CreationTime = models.NewModelTime(refs[i].Alert.CreatedAt)
	}
	return situations
}

// buildFromAlerts converts GTFS-RT alerts into situation models,
// prefixing route, stop, and trip IDs in allAffects with their agency from
// the database, and emitting Java-parity consequence entries.
func buildFromAlerts(ctx context.Context, manager *internalgtfs.Manager, alerts []internalgtfs.FeedAlert) []models.Situation {
	agencies := loadSituationAgencies(ctx, manager, alerts)
	situations := make([]models.Situation, 0, len(alerts))
	for _, alert := range alerts {
		situations = append(situations, buildSituationReference(alert, agencies))
	}
	return situations
}

// entityFallbackAgency returns the agency an unknown entity ID gets qualified
// with: the publishing feed's first configured agency, then the entity's own
// declared agency (a declared difference from Java, see the PR description),
// then firstStaticAgencyID. Keeping the chain here keeps
// buildFromAlerts at its pre-existing cognitive complexity.
func entityFallbackAgency(alert internalgtfs.FeedAlert, entity gtfs.AlertInformedEntity, firstStaticAgencyID string) string {
	fallbackAgency := alert.FeedAgencyID
	if fallbackAgency == "" {
		fallbackAgency = getStringValue(entity.AgencyID)
	}
	if fallbackAgency == "" {
		fallbackAgency = firstStaticAgencyID
	}
	return fallbackAgency
}

// qualifyEntityID formats an entity identifier with its owning agency ID.
// If the raw ID is found in the database, that entity agency is used.
// If the ID is already qualified (e.g. agency_id), it is preserved.
func qualifyEntityID(id, fallbackAgency string, rawToAgency map[string]string, knownAgencies map[string]struct{}) string {
	if id == "" {
		return ""
	}
	// 1. If id is directly a raw ID in the database, use that entity agency.
	if agency, ok := rawToAgency[id]; ok && agency != "" {
		return utils.FormCombinedID(agency, id)
	}
	// 2. If id is split as agency_rawID, check if the agency is known or rawID matches DB.
	if parts := strings.SplitN(id, "_", 2); len(parts) == 2 {
		prefixAgency := parts[0]
		rawID := parts[1]
		if actualAgency, ok := rawToAgency[rawID]; ok && actualAgency == prefixAgency {
			return id
		}
		if _, ok := knownAgencies[prefixAgency]; ok {
			return id
		}
	}
	// 3. Fallback to alert/entity agency if available.
	if fallbackAgency != "" {
		if strings.HasPrefix(id, fallbackAgency+"_") {
			return id
		}
		return utils.FormCombinedID(fallbackAgency, id)
	}
	return id
}

// extractRawEntityIDs extracts raw route, stop, and trip IDs from an EntitySelector.
// Java only fills routeId from trip.route_id when trip_id is empty and route_id is not already set.
func extractRawEntityIDs(entity gtfs.AlertInformedEntity) (routeID, stopID, tripID string) {
	routeID = getStringValue(entity.RouteID)
	stopID = getStringValue(entity.StopID)
	if entity.TripID != nil {
		tripID = entity.TripID.ID
		if tripID == "" && routeID == "" && entity.TripID.RouteID != "" {
			routeID = entity.TripID.RouteID
		}
	}
	return routeID, stopID, tripID
}

// alertHasEffect reports whether an alert has an effect that warrants a consequence entry.
// go-gtfs decodes an absent protobuf effect as UNKNOWN_EFFECT (8), not 0.
// Java GtfsRealtimeAlertLibrary.java:72 adds a consequence whenever an effect is present (including NO_EFFECT).
func alertHasEffect(effect gtfs.AlertEffect) bool {
	return effect > 0 && effect != gtfs.UnknownEffect
}

func getStringValue(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

// mapAlertCauseToReason returns the GTFS-RT cause name (matching Java's
// ServiceAlertBeanHelper.getCauseAsReason) and falls back to UNKNOWN_CAUSE for
// values outside the Alert_Cause enum.
func mapAlertCauseToReason(cause gtfs.AlertCause) string {
	if name, ok := gtfsrt.Alert_Cause_name[int32(cause)]; ok {
		return name
	}
	return gtfs.UnknownCause.String()
}

// logQueryError logs database query errors, skipping client side cancellations
// on purpose to avoid noisy logs.
func logQueryError(logger *slog.Logger, msg string, err error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		logger.Warn(msg, "error", err)
	case !errors.Is(err, context.Canceled):
		logger.Error(msg, "error", err)
	}
}
