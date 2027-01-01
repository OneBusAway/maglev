package gtfs

import (
	"time"

	"maglev.onebusaway.org/internal/appconf"
	"maglev.onebusaway.org/internal/clock"
	"maglev.onebusaway.org/internal/metrics"
)

// Configuration for a single GTFS-RT feed.
type RTFeedConfig struct {
	ID                  string
	AgencyIDs           []string // When set, only realtime data for these agencies is included
	TripUpdatesURL      string
	VehiclePositionsURL string
	ServiceAlertsURL    string
	Headers             map[string]string
	RefreshInterval     int // seconds, default 30
	Enabled             bool
}

// Config holds GTFS configuration for the manager.
type Config struct {
	// StaticFeeds lists every static feed in load order. StaticFeeds[0] is
	// authoritative: GtfsURL, StaticAuthHeader*, StaticHeaders, and
	// EnableGTFSTidy are derived from it, and the importer still reads only
	// those fields.
	StaticFeeds []appconf.GtfsStaticFeed
	// BundleInputsURL is the manifest StaticFeeds was read from, if any.
	BundleInputsURL       string
	GtfsURL               string
	StaticAuthHeaderKey   string
	StaticAuthHeaderValue string
	StaticHeaders         map[string]string
	RTFeeds               []RTFeedConfig
	GTFSDataPath          string
	Env                   appconf.Environment
	EnableGTFSTidy        bool
	StaticRefreshInterval time.Duration
	StaticRefreshTimeout  time.Duration
	StartupRetries        []time.Duration
	Metrics               *metrics.Metrics
	Clock                 clock.Clock
}

// enabledFeeds returns only the enabled feeds that have at least one URL configured.
func (config Config) enabledFeeds() []RTFeedConfig {
	var feeds []RTFeedConfig
	for _, feed := range config.RTFeeds {
		if feed.Enabled && (feed.TripUpdatesURL != "" || feed.VehiclePositionsURL != "" || feed.ServiceAlertsURL != "") {
			feeds = append(feeds, feed)
		}
	}
	return feeds
}

// firstAgencyForFeed returns the first agency-ids entry configured for feedID.
// Java's GtfsRealtimeEntitySource qualifies entity IDs that are absent from
// the static feed with _agencyIds.get(0), so that agency has to travel with
// the feed's alerts. Maglev's agency-ids are optional; a feed without one has
// no configured first agency.
func (config Config) firstAgencyForFeed(feedID string) string {
	for _, feed := range config.RTFeeds {
		if feed.ID != feedID || len(feed.AgencyIDs) == 0 {
			continue
		}
		return feed.AgencyIDs[0]
	}
	return ""
}

// feedAgencyFilters maps each enabled feed's ID to its configured agency-ids.
// Disabled feeds are left out: they never poll, so an entry for one would
// make the metrics endpoint report its agencies as permanently unknown.
// Feeds without agency-ids get no entry, meaning they cover every agency.
func (config Config) feedAgencyFilters() map[string]map[string]bool {
	filters := make(map[string]map[string]bool)
	for _, feed := range config.enabledFeeds() {
		if len(feed.AgencyIDs) == 0 {
			continue
		}
		filter := make(map[string]bool, len(feed.AgencyIDs))
		for _, id := range feed.AgencyIDs {
			filter[id] = true
		}
		filters[feed.ID] = filter
	}
	return filters
}

// staticFeedID is the ID of the static feed the importer loads, or "" when
// the config lists no static feeds.
func (config Config) staticFeedID() string {
	if len(config.StaticFeeds) == 0 {
		return ""
	}
	return config.StaticFeeds[0].ID
}

func (config Config) isLocalFile() bool {
	return !appconf.IsHTTPURL(config.GtfsURL)
}
