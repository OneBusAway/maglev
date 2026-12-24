package gtfs

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OneBusAway/go-gtfs"
	"github.com/OneBusAway/go-gtfs/extensions"
	gtfsrt "github.com/OneBusAway/go-gtfs/proto"
)

// ServiceDateLayout is the GTFS YYYYMMDD service date format.
const ServiceDateLayout = "20060102"

// AgencyTripUpdates is one agency's trip updates for the GTFS-RT trip
// updates export, read from one snapshot so its fields agree.
type AgencyTripUpdates struct {
	// TripUpdates have a trip_id, one per entity ID, sorted by entity ID.
	TripUpdates []TripUpdate
	// Timestamp is the newest data time of the feeds that contributed a trip
	// update, or the snapshot's build time when none did.
	Timestamp time.Time
	encoded   *encodedTripUpdates
}

// TripUpdate is an ingested trip update with its export entity ID.
type TripUpdate struct {
	EntityID string
	Trip     gtfs.Trip
	// Timestamp is when the trip's source feed produced its data.
	Timestamp time.Time
	// Duplicate is the original update for a duplicated run. It is read-only.
	Duplicate *gtfsrt.TripUpdate
}

// PredictionTime is when the trip's individual prediction was produced.
// A captured run has its own timestamp; a parsed template may represent a
// different run when go-gtfs merged several runs before attribution.
func (update TripUpdate) PredictionTime() time.Time {
	if update.Duplicate != nil {
		if seconds := int64(update.Duplicate.GetTimestamp()); seconds > 0 {
			return timestampInSeconds(time.Unix(seconds, 0), update.Timestamp)
		}
	} else if measuredAt := update.Trip.Timestamp; measuredAt != nil && measuredAt.Unix() > 0 {
		return *measuredAt
	}
	return update.Timestamp
}

// duplicatedTripUpdates is keyed by the original entity index of each parsed
// trip, which stays stable after static route attribution.
type duplicatedTripUpdates map[int][]*gtfsrt.TripUpdate

type duplicateTemplate struct {
	identity    tripUpdateIdentity
	routeID     string
	directionID gtfs.DirectionID
}

// duplicatedTripCapture keeps the runs before go-gtfs merges updates by
// TripDescriptor and discards TripProperties.
type duplicatedTripCapture struct {
	extensions.NoExtensionImpl
	byDescriptor map[duplicateTemplate][]*gtfsrt.TripUpdate
}

func (capture *duplicatedTripCapture) UpdateTrip(update *gtfsrt.TripUpdate, _ uint64) extensions.UpdateTripResult {
	trip := update.GetTrip()
	properties := update.GetTripProperties()
	if trip.GetScheduleRelationship() != gtfsrt.TripDescriptor_DUPLICATED ||
		trip.GetTripId() == "" || properties.GetTripId() == "" ||
		properties.GetStartDate() == "" || properties.GetStartTime() == "" {
		return extensions.UpdateTripResult{}
	}
	template := duplicateTemplate{
		identity:    tripUpdateIdentity{trip.GetTripId(), trip.GetStartDate(), trip.GetStartTime()},
		routeID:     trip.GetRouteId(),
		directionID: gtfs.DirectionID_Unspecified,
	}
	if trip.DirectionId != nil {
		template.directionID = gtfs.DirectionID_True
		if trip.GetDirectionId() == 0 {
			template.directionID = gtfs.DirectionID_False
		}
	}
	if capture.byDescriptor == nil {
		capture.byDescriptor = make(map[duplicateTemplate][]*gtfsrt.TripUpdate)
	}
	capture.byDescriptor[template] = append(capture.byDescriptor[template], update)
	return extensions.UpdateTripResult{}
}

// matchParsedTrips associates a capture only with the template the parser
// read it from. Match before attribution can replace a route ID.
func (capture *duplicatedTripCapture) matchParsedTrips(trips []gtfs.Trip) duplicatedTripUpdates {
	if len(capture.byDescriptor) == 0 {
		return nil
	}
	matched := make(duplicatedTripUpdates, len(capture.byDescriptor))
	for _, trip := range trips {
		if trip.ID.ScheduleRelationship != gtfsrt.TripDescriptor_DUPLICATED {
			continue
		}
		template := duplicateTemplate{
			identity:    exportTripUpdateIdentity(trip.ID),
			routeID:     trip.ID.RouteID,
			directionID: trip.ID.DirectionID,
		}
		if updates := capture.byDescriptor[template]; len(updates) != 0 {
			matched[trip.EntityIndex] = updates
		}
	}
	return matched
}

// encodedTripUpdates holds one serialization of an agency's trip updates,
// shared by every reader of the same snapshot.
type encodedTripUpdates struct {
	once sync.Once
	body []byte
	err  error
}

// TripUpdatesForAgency returns the current snapshot's trip updates for an
// agency. The trip updates are shared with every other reader and must not
// be modified.
func (manager *Manager) TripUpdatesForAgency(agencyID string) AgencyTripUpdates {
	merged := manager.mergedRealtime()
	if updates, ok := merged.tripUpdatesByAgency[agencyID]; ok {
		return updates
	}
	builtAt := merged.builtAt
	// No snapshot is built on a server without realtime feeds.
	if builtAt.IsZero() {
		builtAt = time.Now()
	}
	return AgencyTripUpdates{Timestamp: builtAt}
}

// Encoded returns encode's serialization of these trip updates. Copies read
// from the same snapshot share one result, so encode runs at most once per
// snapshot and agency. The bytes must not be modified.
func (updates AgencyTripUpdates) Encoded(encode func(AgencyTripUpdates) ([]byte, error)) ([]byte, error) {
	if updates.encoded == nil {
		return encode(updates)
	}
	updates.encoded.once.Do(func() {
		updates.encoded.body, updates.encoded.err = encode(updates)
	})
	return updates.encoded.body, updates.encoded.err
}

var tripIDEntityEscaper = strings.NewReplacer("%", "%25", "_", "%5F")

// tripUpdateIdentity uses the date and time as serialized in the descriptor.
// An empty date or time means the corresponding field was absent.
type tripUpdateIdentity struct {
	tripID, startDate, startTime string
}

func exportTripUpdateIdentity(trip gtfs.TripID) tripUpdateIdentity {
	identity := tripUpdateIdentity{tripID: trip.ID}
	if trip.HasStartDate {
		identity.startDate = trip.StartDate.Format(ServiceDateLayout)
	}
	if trip.HasStartTime {
		identity.startTime = FormatServiceTime(trip.StartTime)
	}
	return identity
}

// entityID escapes the trip ID before joining the optional date and time.
// Escaping percent signs preserves literal escape sequences in trip IDs.
func (identity tripUpdateIdentity) entityID() string {
	parts := []string{tripIDEntityEscaper.Replace(identity.tripID)}
	if identity.startDate != "" {
		parts = append(parts, identity.startDate)
	}
	if identity.startTime != "" {
		parts = append(parts, identity.startTime)
	}
	return strings.Join(parts, "_")
}

// FormatServiceTime renders a duration since the service day's start as
// GTFS HH:MM:SS, allowing hours past 24.
func FormatServiceTime(sinceServiceDayStart time.Duration) string {
	seconds := int64(sinceServiceDayStart / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

// buildTripUpdatesByAgency assembles every agency's trip updates from the
// per-feed trips and their ingestion-time agencies. Feeds are read in
// configuration order, so when two feeds publish the same trip identity for an
// agency the one listed first wins, as does the first copy within one feed.
// feedIDs must be sorted. Caller must hold realTimeMutex.
func (manager *Manager) buildTripUpdatesByAgency(feedIDs []string, builtAt time.Time) map[string]AgencyTripUpdates {
	collector := tripUpdateCollector{
		updatesByAgency: make(map[string][]TripUpdate),
		seen:            make(map[agencyTripUpdateKey]bool),
	}
	for _, feedID := range manager.feedIDsInConfigOrder(feedIDs) {
		agencies := manager.feedTripAgency[feedID]
		dataTime := manager.feedTripDataTime[feedID]
		for _, trip := range slices.Concat(manager.feedTrips[feedID], manager.feedUnattributedTrips[feedID]) {
			collector.add(trip, agencies[trip.ID.ID], dataTime, manager.feedDuplicatedTripUpdates[feedID][trip.EntityIndex])
		}
	}

	updatesByAgency := make(map[string]AgencyTripUpdates, len(collector.updatesByAgency))
	for agencyID, updates := range collector.updatesByAgency {
		updatesByAgency[agencyID] = assembleAgencyTripUpdates(updates, builtAt)
	}
	return updatesByAgency
}

type agencyTripUpdateKey struct {
	agencyID string
	trip     tripUpdateIdentity
}

// tripUpdateCollector files trip updates by agency, keeping the first one
// with each trip identity.
type tripUpdateCollector struct {
	updatesByAgency map[string][]TripUpdate
	seen            map[agencyTripUpdateKey]bool
}

// add files a trip under its agency. Trips go-gtfs made up from vehicle
// entities aren't trip updates, and trips without a trip_id or an agency
// can't be exported.
func (collector *tripUpdateCollector) add(trip gtfs.Trip, agencyID string, dataTime time.Time, duplicates []*gtfsrt.TripUpdate) {
	if !trip.IsEntityInMessage || trip.ID.ID == "" || agencyID == "" {
		return
	}
	update := TripUpdate{Trip: trip, Timestamp: dataTime}
	if len(duplicates) == 0 {
		collector.addUpdate(agencyID, exportTripUpdateIdentity(trip.ID), update)
		return
	}
	for _, duplicate := range duplicates {
		properties := duplicate.GetTripProperties()
		identity := tripUpdateIdentity{
			tripID: properties.GetTripId(), startDate: properties.GetStartDate(), startTime: properties.GetStartTime(),
		}
		update.Duplicate = duplicate
		collector.addUpdate(agencyID, identity, update)
	}
}

func (collector *tripUpdateCollector) addUpdate(agencyID string, identity tripUpdateIdentity, update TripUpdate) {
	key := agencyTripUpdateKey{agencyID: agencyID, trip: identity}
	if collector.seen[key] {
		return
	}
	collector.seen[key] = true
	update.EntityID = identity.entityID()
	collector.updatesByAgency[agencyID] = append(collector.updatesByAgency[agencyID], update)
}

func assembleAgencyTripUpdates(updates []TripUpdate, builtAt time.Time) AgencyTripUpdates {
	slices.SortFunc(updates, func(a, b TripUpdate) int {
		return strings.Compare(a.EntityID, b.EntityID)
	})
	agencyUpdates := AgencyTripUpdates{TripUpdates: updates, encoded: &encodedTripUpdates{}}
	for _, update := range updates {
		if update.Timestamp.After(agencyUpdates.Timestamp) {
			agencyUpdates.Timestamp = update.Timestamp
		}
	}
	if agencyUpdates.Timestamp.IsZero() {
		agencyUpdates.Timestamp = builtAt
	}
	return agencyUpdates
}
