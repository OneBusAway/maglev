package appconf

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// defaultStaticFeedURL is used when no static feed key is configured.
const defaultStaticFeedURL = "https://www.soundtransit.org/GTFS-rail/40_gtfs.zip"

// DefaultStaticRefreshInterval is the refresh cadence for remote static feeds.
const DefaultStaticRefreshInterval = 24 * time.Hour

func parseStaticRefreshInterval(value string) (time.Duration, error) {
	if value == "" {
		return DefaultStaticRefreshInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Minute {
		return 0, fmt.Errorf("gtfs-static-refresh-interval must be a duration of at least 1 minute, got %q", value)
	}
	return interval, nil
}

// DefaultAdmissionQueueTimeout mirrors internal/restapi's default without
// importing the REST package from configuration.
const DefaultAdmissionQueueTimeout = 50 * time.Millisecond

func parseAdmissionQueueTimeout(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("queue-timeout must be a duration such as 50ms, got %q", value)
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("queue-timeout must be positive, got %q", value)
	}
	return timeout, nil
}

// GtfsStaticFeed represents one static GTFS feed configuration
type GtfsStaticFeed struct {
	ID               string            `json:"id,omitempty"`
	URL              string            `json:"url"`
	DefaultAgencyID  string            `json:"default-agency-id,omitempty"`
	AgencyIDMappings map[string]string `json:"agency-id-mappings,omitempty"`
	AuthHeaderName   string            `json:"auth-header-name,omitempty"`
	AuthHeaderValue  string            `json:"auth-header-value,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	EnableGTFSTidy   bool              `json:"enable-gtfs-tidy,omitempty"`
}

// RedactedValue replaces secret values in redacted config output.
const RedactedValue = "***REDACTED***"

// redactedURLUserinfo matches net/url.URL.Redacted's password placeholder so the output is familiar.
const redactedURLUserinfo = "xxxxx"

// Redacted returns a copy of the feed with its secrets hidden: URL query
// credentials and userinfo, AuthHeaderValue, and every Headers value.
// Update it when adding a field that can hold a secret.
func (feed GtfsStaticFeed) Redacted() GtfsStaticFeed {
	feed.URL = RedactURL(feed.URL)

	if feed.AuthHeaderValue != "" {
		feed.AuthHeaderValue = RedactedValue
	}
	feed.Headers = RedactHeaderValues(feed.Headers)
	return feed
}

// RedactHeaderValues keeps the header names and hides every value. It
// returns nil for no headers.
func RedactHeaderValues(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	redacted := make(map[string]string, len(headers))
	for name := range headers {
		redacted[name] = RedactedValue
	}
	return redacted
}

// RedactURL preserves ordinary local paths while hiding URL secrets: the
// query string (holds a signed URL's signature) and the full userinfo,
// including bare-username tokens (https://TOKEN@host/). URL references
// without a scheme are also handled. Malformed URL candidates fail closed.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)

	isHTTPStyle := strings.HasPrefix(lower, "http:") ||
		strings.HasPrefix(lower, "https:")

	if isHTTPStyle {
		// Fail closed for malformed HTTP schemes.
		if !strings.HasPrefix(lower, "http://") &&
			!strings.HasPrefix(lower, "https://") {
			return RedactedValue
		}

		// Do not normalize malformed URLs into apparently valid ones.
		if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
			return RedactedValue
		}
	} else if !strings.ContainsAny(trimmed, "?@") &&
		!strings.Contains(trimmed, "://") {
		// Ordinary local paths do not have URL query or userinfo markers.
		return raw
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return RedactedValue
	}

	if parsed.RawQuery != "" {
		parsed.RawQuery = RedactedValue
	}
	if parsed.User != nil {
		parsed.User = url.User(redactedURLUserinfo)
	}
	return parsed.String()
}

// replaceURLText replaces both the literal URL and its Go-quoted form. The
// quoted form is used by url.Error.Error and parse errors for URLs containing
// control characters.
func replaceURLText(message, raw, safe string) string {
	if raw == "" {
		return message
	}
	message = strings.ReplaceAll(message, strconv.Quote(raw), strconv.Quote(safe))
	return strings.ReplaceAll(message, raw, safe)
}

const redirectLocationErrorPrefix = "failed to parse Location header "

// redactRedirectLocationDiagnostics hides credentials in redirect targets
// embedded in net/http's malformed-Location diagnostic. net/http formats the
// Location value with %q, so parse that quoted value with strconv instead of
// using a regular expression (the value can contain apostrophes and escapes).
func redactRedirectLocationDiagnostics(message string) string {
	searchFrom := 0

	for searchFrom < len(message) {
		relativeIndex := strings.Index(message[searchFrom:], redirectLocationErrorPrefix)
		if relativeIndex < 0 {
			break
		}

		quotedStart := searchFrom + relativeIndex + len(redirectLocationErrorPrefix)
		quotedLocation, err := strconv.QuotedPrefix(message[quotedStart:])
		if err != nil {
			// The marker identifies a redirect diagnostic, but its quoted value
			// is not parseable. Fail closed rather than returning a message that
			// may still contain the raw Location.
			return message[:quotedStart] + strconv.Quote(RedactedValue)
		}

		location, err := strconv.Unquote(quotedLocation)
		if err != nil {
			return message[:quotedStart] + strconv.Quote(RedactedValue)
		}

		safeLocation := RedactURL(location)
		if safeLocation == location {
			searchFrom = quotedStart + len(quotedLocation)
			continue
		}

		// Replace both the raw and Go-quoted Location. url.Parse's error,
		// included after the header diagnostic, can quote the same raw URL
		// again (for example: parse "/bad%zz?token=SECRET": invalid URL escape).
		message = replaceURLText(message, location, safeLocation)

		// url.Parse removes the fragment before constructing its parse error,
		// so that diagnostic can contain a second, fragmentless copy of the
		// Location. Redact that representation separately as well.
		if fragmentless, _, hasFragment := strings.Cut(location, "#"); hasFragment {
			safeFragmentless := RedactURL(fragmentless)
			message = replaceURLText(message, fragmentless, safeFragmentless)
		}

		// Replacing the raw Location can change offsets before quotedStart.
		// Restart the scan; the redacted value is stable, so the next pass
		// advances normally.
		searchFrom = 0
	}

	return message
}

// redactErrorMessage sanitizes configured source URLs and redirect targets
// in diagnostic text.
func redactErrorMessage(message string, sourceURLs ...string) string {
	for _, source := range sourceURLs {
		if source != "" {
			message = replaceURLText(
				message,
				source,
				RedactURL(source),
			)
		}
	}

	return redactRedirectLocationDiagnostics(message)
}

// RedactURLError sanitizes source URLs in an error message while preserving
// errors.Is matching without exposing the original cause through Unwrap.
// sourceURLs covers errors from request construction, which may include the
// raw URL without wrapping it in a *url.Error.
func RedactURLError(err error, sourceURLs ...string) error {
	if err == nil {
		return nil
	}

	originalMessage := err.Error()
	message := redactErrorMessage(originalMessage, sourceURLs...)

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		safeURL := RedactURL(urlErr.URL)
		message = replaceURLText(message, urlErr.URL, safeURL)

		// Preserve errors.Is matching without exposing the original cause message.
		causeSources := append(append([]string(nil), sourceURLs...), urlErr.URL)
		var safeErr error
		if urlErr.Err != nil {
			safeErr = &redactedCauseError{
				message: redactErrorMessage(
					urlErr.Err.Error(),
					causeSources...,
				),
				cause: urlErr.Err,
			}
		}
		// Put a sanitized *url.Error in the unwrap chain as well. Returning the
		// original one would let errors.As recover its secret-bearing URL field.
		safeCause := &url.Error{Op: urlErr.Op, URL: safeURL, Err: safeErr}
		return &redactedURLError{message: message, cause: safeCause}
	}

	if message != originalMessage {
		return &redactedCauseError{
			message: message,
			cause:   err,
		}
	}
	return err
}

type redactedURLError struct {
	message string
	cause   error
}

func (err *redactedURLError) Error() string { return err.message }
func (err *redactedURLError) Unwrap() error { return err.cause }

// redactedCauseError retains error matching without exposing the original
// error through Unwrap. The original cause can contain sensitive diagnostic
// text, so it must remain private.
type redactedCauseError struct {
	message string
	cause   error
}

func (err *redactedCauseError) Error() string {
	return err.message
}

// Is preserves errors.Is matching without exposing the original cause.
func (err *redactedCauseError) Is(target error) bool {
	return err.cause != nil && errors.Is(err.cause, target)
}

// GtfsRtFeed represents a single GTFS-RT feed configuration
type GtfsRtFeed struct {
	ID                      string            `json:"id"`
	AgencyIDs               []string          `json:"agency-ids"` // When set, only realtime data for these agencies is included
	TripUpdatesURL          string            `json:"trip-updates-url"`
	VehiclePositionsURL     string            `json:"vehicle-positions-url"`
	ServiceAlertsURL        string            `json:"service-alerts-url"`
	RealTimeAuthHeaderName  string            `json:"realtime-auth-header-name"`
	RealTimeAuthHeaderValue string            `json:"realtime-auth-header-value"`
	Headers                 map[string]string `json:"headers"`
	RefreshInterval         int               `json:"refresh-interval"`
	Enabled                 *bool             `json:"enabled"`
}

// validate checks a realtime feed's settings. Half of the legacy auth header
// pair is an error, as it is for a static feed: dropping it would fetch the
// feed without auth.
func (feed GtfsRtFeed) validate() error {
	if (feed.RealTimeAuthHeaderName != "") != (feed.RealTimeAuthHeaderValue != "") {
		return fmt.Errorf("both realtime-auth-header-name and realtime-auth-header-value must be provided together")
	}
	if feed.RefreshInterval < 0 {
		return fmt.Errorf("refresh-interval must not be negative")
	}
	return nil
}

// JSONConfig represents the JSON configuration file structure
type JSONConfig struct {
	Role              string   `json:"role"`
	Port              int      `json:"port"`
	Host              string   `json:"host"`
	Env               string   `json:"env"`
	ApiKeys           []string `json:"api-keys"`
	ProtectedApiKeys  []string `json:"protected-api-keys"`
	ExemptApiKeys     []string `json:"exempt-api-keys"`
	RateLimit         int      `json:"rate-limit"`
	MaxInFlight       int      `json:"max-in-flight,omitempty"`
	MaxQueuedRequests int      `json:"max-queued-requests,omitempty"`
	QueueTimeout      string   `json:"queue-timeout,omitempty"`
	// maxQueuedRequestsExplicit records that the JSON document contained
	// max-queued-requests, so an explicit 0 disables waiting instead of
	// requesting the default.
	maxQueuedRequestsExplicit bool
	// GtfsStaticFeed is the legacy single-feed key. It is a pointer so an
	// absent key can be told apart from an empty one.
	GtfsStaticFeed *GtfsStaticFeed `json:"gtfs-static-feed"`
	// GtfsStaticFeeds is nil when the key is absent and empty for "[]".
	GtfsStaticFeeds []GtfsStaticFeed `json:"gtfs-static-feeds"`
	// BundleInputsURL points at an obacloud bundle-inputs.json manifest that
	// lists the static feeds. It replaces both static feed keys.
	BundleInputsURL string       `json:"gtfs-bundle-inputs-url"`
	GtfsRtFeeds     []GtfsRtFeed `json:"gtfs-rt-feeds"`
	DataPath        string       `json:"data-path"`
	LogLevel        string       `json:"log-level"`
	LogFormat       string       `json:"log-format"`
	TLSCertPath     string       `json:"tls-cert-path"`
	TLSKeyPath      string       `json:"tls-key-path"`

	StaticRefreshInterval string `json:"gtfs-static-refresh-interval,omitempty"`

	// staticFeedsKey names the key GtfsStaticFeeds came from, for errors.
	staticFeedsKey string
}

const (
	legacyStaticFeedKey = "gtfs-static-feed"
	staticFeedListKey   = "gtfs-static-feeds"
	bundleInputsURLKey  = "gtfs-bundle-inputs-url"
)

// UnmarshalJSON distinguishes an absent max-queued-requests key from an
// explicit zero, which disables queueing.
func (j *JSONConfig) UnmarshalJSON(data []byte) error {
	type alias JSONConfig
	aux := struct {
		*alias
		MaxQueuedRequests *int `json:"max-queued-requests"`
	}{
		alias: (*alias)(j),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	j.maxQueuedRequestsExplicit = aux.MaxQueuedRequests != nil
	if aux.MaxQueuedRequests != nil {
		j.MaxQueuedRequests = *aux.MaxQueuedRequests
	}
	return nil
}

// normalizeStaticFeeds moves the legacy gtfs-static-feed key into
// GtfsStaticFeeds, records which key the feeds came from and fills in
// missing feed IDs. Calling it again is harmless.
func (j *JSONConfig) normalizeStaticFeeds() error {
	if j.GtfsStaticFeed != nil && j.GtfsStaticFeeds != nil {
		return fmt.Errorf("gtfs-static-feed and gtfs-static-feeds cannot both be set")
	}
	hasStaticFeedKey := j.GtfsStaticFeed != nil || j.GtfsStaticFeeds != nil
	if j.isManifestMode() && hasStaticFeedKey {
		return fmt.Errorf("gtfs-bundle-inputs-url cannot be set together with gtfs-static-feed or gtfs-static-feeds")
	}
	if j.GtfsStaticFeed != nil {
		j.GtfsStaticFeeds = []GtfsStaticFeed{*j.GtfsStaticFeed}
		j.GtfsStaticFeed = nil
		j.staticFeedsKey = legacyStaticFeedKey
	}
	if j.GtfsStaticFeeds != nil && j.staticFeedsKey == "" {
		j.staticFeedsKey = staticFeedListKey
	}
	for i := range j.GtfsStaticFeeds {
		j.GtfsStaticFeeds[i].ID = feedIDOrDefault(i, j.GtfsStaticFeeds[i].ID)
	}
	return nil
}

// isManifestMode reports whether the static feeds come from a
// bundle-inputs manifest instead of the config file.
func (j *JSONConfig) isManifestMode() bool { return j.BundleInputsURL != "" }

// feedIDOrDefault returns id, or "feed-{index}" when id is empty.
func feedIDOrDefault(index int, id string) string {
	if id != "" {
		return id
	}
	return fmt.Sprintf("feed-%d", index)
}

// DefaultProtectedAPIKeys returns the protected API keys used when none are
// configured. Only development and test get a default; production must
// supply its own keys.
func DefaultProtectedAPIKeys(env string) []string {
	if env == "development" || env == "test" {
		return []string{"protected-test-key"}
	}
	return nil
}

// ProtectedAPIKeysFromEnv returns the comma-separated keys in
// GTFS_PROTECTED_API_KEYS with surrounding whitespace and empty entries
// removed, or nil when none are set.
func ProtectedAPIKeysFromEnv() []string {
	var keys []string
	for _, key := range strings.Split(os.Getenv("GTFS_PROTECTED_API_KEYS"), ",") {
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			keys = append(keys, trimmed)
		}
	}
	return keys
}

// setDefaults applies default values to the JSON config if fields are missing or zero
func (j *JSONConfig) setDefaults() {
	if j.Role == "" {
		j.Role = RoleAll
	}
	if j.Port == 0 {
		j.Port = 4000
	}
	if j.Env == "" {
		j.Env = "development"
	}
	if len(j.ApiKeys) == 0 {
		j.ApiKeys = []string{"test"}
	}
	if len(j.ProtectedApiKeys) == 0 {
		j.ProtectedApiKeys = DefaultProtectedAPIKeys(j.Env)
	}
	if len(j.ExemptApiKeys) == 0 {
		j.ExemptApiKeys = []string{"org.onebusaway.iphone"}
	}
	if j.RateLimit == 0 {
		j.RateLimit = 100
	}
	j.setAdmissionDefaults()
	j.setStaticFeedDefaults()
	if len(j.GtfsRtFeeds) == 0 {
		j.GtfsRtFeeds = []GtfsRtFeed{
			{
				TripUpdatesURL:      "https://api.pugetsound.onebusaway.org/api/gtfs_realtime/trip-updates-for-agency/40.pb?key=org.onebusaway.iphone",
				VehiclePositionsURL: "https://api.pugetsound.onebusaway.org/api/gtfs_realtime/vehicle-positions-for-agency/40.pb?key=org.onebusaway.iphone",
			},
		}
	}
	if j.DataPath == "" {
		j.DataPath = "./gtfs.db"
	}
	if j.LogLevel == "" {
		j.LogLevel = "info"
	}
	if j.LogFormat == "" {
		j.LogFormat = "text"
	}
}

// setAdmissionDefaults applies queue defaults when admission control is enabled.
func (j *JSONConfig) setAdmissionDefaults() {
	if j.MaxInFlight <= 0 {
		return
	}
	if j.MaxQueuedRequests == 0 && !j.maxQueuedRequestsExplicit {
		j.MaxQueuedRequests = j.MaxInFlight * 2
	}
	if j.QueueTimeout == "" {
		j.QueueTimeout = DefaultAdmissionQueueTimeout.String()
	}
}

// setStaticFeedDefaults adds the default feed when no static feed key is
// set, and gives the legacy single feed the default URL when it has none.
// A gtfs-static-feeds list is left alone, and so is manifest mode, which
// gets its feeds at startup. It expects normalized feeds.
func (j *JSONConfig) setStaticFeedDefaults() {
	if j.isManifestMode() {
		return
	}
	if j.GtfsStaticFeeds == nil {
		j.GtfsStaticFeeds = []GtfsStaticFeed{{ID: feedIDOrDefault(0, ""), URL: defaultStaticFeedURL}}
		j.staticFeedsKey = legacyStaticFeedKey
		return
	}
	if j.staticFeedsKey == legacyStaticFeedKey && j.GtfsStaticFeeds[0].URL == "" {
		j.GtfsStaticFeeds[0].URL = defaultStaticFeedURL
	}
}

// validate checks that the configuration is valid
func (j *JSONConfig) Validate() error {
	if err := j.normalizeStaticFeeds(); err != nil {
		return err
	}

	if j.Port < 1 || j.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535, got %d", j.Port)
	}

	validEnvs := map[string]bool{
		"development": true,
		"test":        true,
		"production":  true,
	}
	if !validEnvs[j.Env] {
		return fmt.Errorf("env must be one of [development, test, production], got %q", j.Env)
	}

	if j.RateLimit < 1 {
		return fmt.Errorf("rate-limit must be at least 1, got %d", j.RateLimit)
	}

	if j.MaxInFlight < 0 {
		return fmt.Errorf("max-in-flight must not be negative, got %d", j.MaxInFlight)
	}
	if j.MaxQueuedRequests < 0 {
		return fmt.Errorf("max-queued-requests must not be negative, got %d", j.MaxQueuedRequests)
	}
	if _, err := parseAdmissionQueueTimeout(j.QueueTimeout); err != nil {
		return err
	}

	if len(j.ApiKeys) == 0 {
		return fmt.Errorf("api-keys cannot be empty")
	}

	if len(j.ProtectedApiKeys) == 0 {
		return fmt.Errorf("protected-api-keys cannot be empty")
	}

	// Check for duplicate API keys
	seen := make(map[string]bool)
	for _, key := range j.ApiKeys {
		if key == "" {
			return fmt.Errorf("api-keys cannot contain empty strings")
		}
		if seen[key] {
			return fmt.Errorf("duplicate API key found: %q", key)
		}
		seen[key] = true
	}

	// Check for duplicate Protected API keys
	seenProtected := make(map[string]bool)
	for _, key := range j.ProtectedApiKeys {
		if key == "" {
			return fmt.Errorf("protected-api-keys cannot contain empty strings")
		}
		if seenProtected[key] {
			return fmt.Errorf("duplicate protected API key found: %q", key)
		}
		seenProtected[key] = true
	}

	validLogLevels := map[string]bool{
		"debug": true,
		"info":  true,
		"warn":  true,
		"error": true,
	}
	if !validLogLevels[j.LogLevel] {
		return fmt.Errorf("log level must be one of [debug, info, warn, error], got %q", j.LogLevel)
	}

	validLogFormats := map[string]bool{
		"text": true,
		"json": true,
	}
	if !validLogFormats[j.LogFormat] {
		return fmt.Errorf("log format must be one of [text, json], got %q", j.LogFormat)
	}

	validRoles := map[string]bool{
		RoleAll:      true,
		RoleIngester: true,
		RoleServer:   true,
	}
	if !validRoles[j.Role] {
		return fmt.Errorf("role must be one of [all, ingester, server], got %q", j.Role)
	}

	if _, err := parseStaticRefreshInterval(j.StaticRefreshInterval); err != nil {
		return err
	}

	// Validate DataPath for path traversal attempts
	if err := validatePath(j.DataPath, "data-path"); err != nil {
		return err
	}

	// TLS: both cert and key must be provided together
	if (j.TLSCertPath != "" && j.TLSKeyPath == "") || (j.TLSCertPath == "" && j.TLSKeyPath != "") {
		return fmt.Errorf("both tls-cert-path and tls-key-path must be provided together")
	}
	if err := validatePath(j.TLSCertPath, "tls-cert-path"); err != nil {
		return err
	}
	if err := validatePath(j.TLSKeyPath, "tls-key-path"); err != nil {
		return err
	}

	for i, feed := range j.GtfsRtFeeds {
		if err := feed.validate(); err != nil {
			return fmt.Errorf("gtfs-rt-feeds[%d]: %w", i, err)
		}
	}

	if j.isManifestMode() {
		return validateSource(j.BundleInputsURL, bundleInputsURLKey)
	}
	return j.validateStaticFeeds()
}

// validateStaticFeeds applies the configuration-time checks to the
// normalized static feed list: a non-empty list, unique ids and default
// agencies, and valid fields in each feed.
func (j *JSONConfig) validateStaticFeeds() error {
	if j.GtfsStaticFeeds != nil && len(j.GtfsStaticFeeds) == 0 {
		return fmt.Errorf("gtfs-static-feeds cannot be empty")
	}
	return ValidateStaticFeeds(j.GtfsStaticFeeds, j.staticFeedsKey)
}

// ValidateStaticFeeds checks a static feed list wherever it came from:
// unique ids, unique default agencies, and valid fields in each feed.
// key names the list's source in errors.
func ValidateStaticFeeds(feeds []GtfsStaticFeed, key string) error {
	seenIDs := make(map[string]bool)
	seenDefaultAgencyIDs := make(map[string]bool)
	for _, feed := range feeds {
		if seenIDs[feed.ID] {
			return fmt.Errorf("duplicate %s id: %q", key, feed.ID)
		}
		seenIDs[feed.ID] = true

		if feed.DefaultAgencyID != "" {
			if seenDefaultAgencyIDs[feed.DefaultAgencyID] {
				return fmt.Errorf("duplicate %s default-agency-id: %q", key, feed.DefaultAgencyID)
			}
			seenDefaultAgencyIDs[feed.DefaultAgencyID] = true
		}

		if err := feed.validate(); err != nil {
			return fmt.Errorf("%s %q: %w", key, feed.ID, err)
		}
	}
	return nil
}

// validate checks one static feed's agency IDs, auth pair and URL. Agency
// IDs must not contain "_", which separates the agency from the entity in
// combined IDs.
func (feed GtfsStaticFeed) validate() error {
	if strings.Contains(feed.DefaultAgencyID, "_") {
		return fmt.Errorf("default-agency-id %q must not contain '_'", feed.DefaultAgencyID)
	}
	for _, from := range slices.Sorted(maps.Keys(feed.AgencyIDMappings)) {
		to := feed.AgencyIDMappings[from]
		if from == "" {
			return fmt.Errorf("agency-id-mappings key for %q cannot be empty", to)
		}
		if to == "" {
			return fmt.Errorf("agency-id-mappings target for %q cannot be empty", from)
		}
		if strings.Contains(to, "_") {
			return fmt.Errorf("agency-id-mappings target %q for %q must not contain '_'", to, from)
		}
	}

	if (feed.AuthHeaderName != "") != (feed.AuthHeaderValue != "") {
		return fmt.Errorf("both auth-header-name and auth-header-value must be provided together")
	}

	if feed.URL == "" {
		return fmt.Errorf("url is required")
	}
	return validateSource(feed.URL, "url")
}

// validateSource checks an http(s) URL or local path read at startup:
// file:// URLs and path traversal are rejected.
func validateSource(source, fieldName string) error {
	if strings.HasPrefix(strings.ToLower(source), "file://") {
		return fmt.Errorf("file:// URLs are not allowed in %s for security reasons", fieldName)
	}
	if IsHTTPURL(source) {
		return nil
	}
	return validatePath(source, fieldName)
}

// IsHTTPURL reports whether source is an http:// or https:// URL rather
// than a local path.
func IsHTTPURL(source string) bool {
	lowered := strings.ToLower(source)
	return strings.HasPrefix(lowered, "http://") || strings.HasPrefix(lowered, "https://")
}

// validatePath checks a file path for security issues
func validatePath(path, fieldName string) error {
	if path == "" {
		return nil
	}

	// Special case: allow :memory: for SQLite
	if path == ":memory:" {
		return nil
	}

	// Normalize the path
	cleanPath := filepath.Clean(path)

	// Check if the cleaned path tries to escape using ..
	if strings.HasPrefix(cleanPath, "..") {
		return fmt.Errorf("%s cannot start with '..' for security reasons", fieldName)
	}

	// Check for path traversal sequences in the middle of the path
	if strings.Contains(cleanPath, string(filepath.Separator)+".."+string(filepath.Separator)) ||
		strings.HasSuffix(cleanPath, string(filepath.Separator)+"..") {
		return fmt.Errorf("%s cannot contain path traversal sequences for security reasons", fieldName)
	}

	return nil
}

// ToAppConfig converts JSONConfig to appconf.Config
func (j *JSONConfig) ToAppConfig() Config {
	queueTimeout, _ := parseAdmissionQueueTimeout(j.QueueTimeout)
	return Config{
		Role:              j.Role,
		Port:              j.Port,
		Host:              j.Host,
		Env:               EnvFlagToEnvironment(j.Env),
		ApiKeys:           j.ApiKeys,
		ProtectedApiKeys:  j.ProtectedApiKeys,
		ExemptApiKeys:     j.ExemptApiKeys,
		RateLimit:         j.RateLimit,
		MaxInFlight:       j.MaxInFlight,
		MaxQueuedRequests: j.MaxQueuedRequests,
		QueueTimeout:      queueTimeout,
		LogLevel:          j.LogLevel,
		LogFormat:         j.LogFormat,
		TLSCertPath:       j.TLSCertPath,
		TLSKeyPath:        j.TLSKeyPath,
	}
}

// RTFeedConfigData holds per-feed GTFS-RT configuration
type RTFeedConfigData struct {
	ID                  string   // Note it will be generated if missing
	AgencyIDs           []string // When set, only realtime data for these agencies is included
	TripUpdatesURL      string
	VehiclePositionsURL string
	ServiceAlertsURL    string
	Headers             map[string]string
	RefreshInterval     int  // seconds, default 30
	Enabled             bool // default true
}

// GtfsConfigData holds GTFS configuration data without importing gtfs package
// This avoids import cycles
type GtfsConfigData struct {
	// StaticFeeds lists every static feed in load order, with ids filled in.
	// In manifest mode it is empty until UseStaticFeeds fills it.
	StaticFeeds []GtfsStaticFeed
	// BundleInputsURL is the manifest that lists the static feeds, if any.
	BundleInputsURL string
	RTFeeds         []RTFeedConfigData
	GTFSDataPath    string
	Env             Environment

	StaticRefreshInterval time.Duration
}

// UseStaticFeeds replaces the static feed list, as manifest mode does once
// it has read the manifest, and warns about the feeds the importer skips.
func (cfg *GtfsConfigData) UseStaticFeeds(feeds []GtfsStaticFeed) {
	cfg.StaticFeeds = feeds
	warnIgnoredStaticFeeds(feeds)
}

// ToGtfsConfigData converts JSONConfig to GtfsConfigData
func (j *JSONConfig) ToGtfsConfigData() (GtfsConfigData, error) {
	if err := j.normalizeStaticFeeds(); err != nil {
		return GtfsConfigData{}, err
	}

	refreshInterval, err := parseStaticRefreshInterval(j.StaticRefreshInterval)
	if err != nil {
		return GtfsConfigData{}, err
	}

	cfg := GtfsConfigData{
		StaticRefreshInterval: refreshInterval,
		StaticFeeds:           j.GtfsStaticFeeds,
		BundleInputsURL:       j.BundleInputsURL,
		GTFSDataPath:          j.DataPath,
		Env:                   EnvFlagToEnvironment(j.Env),
	}
	// The importer still loads only the first static feed.
	feeds := j.GtfsStaticFeeds
	warnIgnoredStaticFeeds(feeds)
	if len(feeds) > 0 {
		warnUnusedStaticFeedFields(feeds[0])
	}

	seen := make(map[string]struct{})

	for i, feed := range j.GtfsRtFeeds {
		feedID := feedIDOrDefault(i, feed.ID)

		if _, exists := seen[feedID]; exists {
			return GtfsConfigData{}, fmt.Errorf("duplicate feed ID found: %q", feedID)
		}
		seen[feedID] = struct{}{}

		headers := make(map[string]string, len(feed.Headers))
		for k, v := range feed.Headers {
			headers[k] = v
		}
		// Validate rejects a half-set legacy pair, so it is complete or empty.
		if feed.RealTimeAuthHeaderName != "" && feed.RealTimeAuthHeaderValue != "" {
			if _, exists := headers[feed.RealTimeAuthHeaderName]; !exists {
				headers[feed.RealTimeAuthHeaderName] = feed.RealTimeAuthHeaderValue
			} else {
				slog.Warn("Legacy auth header key conflicts with headers map; legacy value discarded",
					slog.String("feed", feedID),
					slog.String("header", feed.RealTimeAuthHeaderName),
				)
			}
		}

		// Default refresh interval is 30 seconds
		refreshInterval := feed.RefreshInterval
		if refreshInterval <= 0 {
			refreshInterval = 30
		}

		// Default enabled to true
		enabled := true
		if feed.Enabled != nil {
			enabled = *feed.Enabled
		}

		cfg.RTFeeds = append(cfg.RTFeeds, RTFeedConfigData{
			ID:                  feedID,
			AgencyIDs:           feed.AgencyIDs,
			TripUpdatesURL:      feed.TripUpdatesURL,
			VehiclePositionsURL: feed.VehiclePositionsURL,
			ServiceAlertsURL:    feed.ServiceAlertsURL,
			Headers:             headers,
			RefreshInterval:     refreshInterval,
			Enabled:             enabled,
		})
	}

	return cfg, nil
}

// warnIgnoredStaticFeeds logs the static feeds after the first, which the
// importer skips until multi-feed import lands.
func warnIgnoredStaticFeeds(feeds []GtfsStaticFeed) {
	if len(feeds) <= 1 {
		return
	}
	ignoredIDs := make([]string, 0, len(feeds)-1)
	for _, feed := range feeds[1:] {
		ignoredIDs = append(ignoredIDs, feed.ID)
	}
	slog.Warn("only the first static feed is loaded until multi-feed import lands",
		"component", "config_loader",
		"loaded_feed", feeds[0].ID,
		"ignored_feeds", ignoredIDs)
}

// warnUnusedStaticFeedFields logs the fields of the loaded static feed that
// the importer does not apply yet, so a config that sets them does not fail
// silently at fetch or import time.
func warnUnusedStaticFeedFields(feed GtfsStaticFeed) {
	// default-agency-id is not listed: setting it now is recommended, and the
	// example configs do.
	var unused []string
	if len(feed.AgencyIDMappings) > 0 {
		unused = append(unused, "agency-id-mappings")
	}
	if len(unused) == 0 {
		return
	}
	slog.Warn("static feed fields are accepted but not applied until multi-feed import lands",
		"component", "config_loader",
		"feed", feed.ID,
		"unused_fields", unused)
}

// applyStaticAuthEnvOverrides sets the static feed auth header from
// GTFS_STATIC_AUTH_NAME and GTFS_STATIC_AUTH_VALUE. The variables name no
// feed, so with more than one static feed they are an error: dropping a
// deployment secret silently would leave the feed fetching unauthenticated.
func (j *JSONConfig) applyStaticAuthEnvOverrides() error {
	name := os.Getenv("GTFS_STATIC_AUTH_NAME")
	value := os.Getenv("GTFS_STATIC_AUTH_VALUE")
	if name == "" && value == "" {
		return nil
	}

	if j.isManifestMode() {
		return fmt.Errorf("GTFS_STATIC_AUTH_NAME/GTFS_STATIC_AUTH_VALUE cannot be used with %s: manifest feeds take no auth headers", bundleInputsURLKey)
	}
	if len(j.GtfsStaticFeeds) == 0 {
		return nil // Validate rejects the empty list
	}
	if len(j.GtfsStaticFeeds) > 1 {
		return fmt.Errorf("GTFS_STATIC_AUTH_NAME/GTFS_STATIC_AUTH_VALUE apply to one static feed, but %d are configured; set auth-header-name and auth-header-value on each feed instead", len(j.GtfsStaticFeeds))
	}
	feed := &j.GtfsStaticFeeds[0]
	if name != "" {
		feed.AuthHeaderName = name
	}
	if value != "" {
		feed.AuthHeaderValue = value
	}
	return nil
}

// applyRealtimeAuthEnvOverrides sets the first realtime feed's legacy auth
// header pair from GTFS_REALTIME_AUTH_NAME and GTFS_REALTIME_AUTH_VALUE.
func (j *JSONConfig) applyRealtimeAuthEnvOverrides() {
	rtName := os.Getenv("GTFS_REALTIME_AUTH_NAME")
	rtValue := os.Getenv("GTFS_REALTIME_AUTH_VALUE")
	if rtName == "" && rtValue == "" {
		return
	}
	if len(j.GtfsRtFeeds) > 0 {
		if rtName != "" {
			j.GtfsRtFeeds[0].RealTimeAuthHeaderName = rtName
		}
		if rtValue != "" {
			j.GtfsRtFeeds[0].RealTimeAuthHeaderValue = rtValue
		}
		return
	}
	slog.Warn("GTFS_REALTIME_AUTH env vars set but no Realtime feeds configured",
		"component", "config_loader")
}

// EnvOverrideOptions controls which environment overrides ApplyEnvironmentOverrides applies.
type EnvOverrideOptions struct {
	// SkipAPIKeys leaves ApiKeys unchanged even when GTFS_API_KEYS is set.
	// Used on the flag path when -api-keys was explicitly visited.
	SkipAPIKeys bool
	// SkipStaticAuth leaves static feed auth headers unchanged when
	// GTFS_STATIC_AUTH_* is set. Used on the flag path when a static auth
	// header flag was visited.
	SkipStaticAuth bool
	// SkipRealtimeAuth leaves realtime feed auth headers unchanged when
	// GTFS_REALTIME_AUTH_* is set. Used on the flag path when a realtime auth
	// header flag was visited.
	SkipRealtimeAuth bool
}

// ApplyEnvironmentOverrides applies GTFS_API_KEYS and static/realtime feed-auth
// environment variables. It does not touch protected API keys or MAGLEV_LOG_*.
func (j *JSONConfig) ApplyEnvironmentOverrides(opts EnvOverrideOptions) error {
	if !opts.SkipAPIKeys {
		if envKeys := os.Getenv("GTFS_API_KEYS"); envKeys != "" {
			rawKeys := strings.Split(envKeys, ",")
			var cleanKeys []string
			for _, k := range rawKeys {
				if trimmed := strings.TrimSpace(k); trimmed != "" {
					cleanKeys = append(cleanKeys, trimmed)
				}
			}
			if len(cleanKeys) > 0 {
				j.ApiKeys = cleanKeys
			}
		}
	}

	if !opts.SkipStaticAuth {
		if err := j.applyStaticAuthEnvOverrides(); err != nil {
			return err
		}
	}
	if !opts.SkipRealtimeAuth {
		j.applyRealtimeAuthEnvOverrides()
	}
	return nil
}

// rejectNullLegacyStaticFeed reports an error when the config sets
// gtfs-static-feed to null. Decoding turns null into a nil pointer, which
// would read as an absent key and load the default feed, so the raw
// document is checked. The schema rejects the same value.
func rejectNullLegacyStaticFeed(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	if value, ok := keys[legacyStaticFeedKey]; ok && string(value) == "null" {
		return fmt.Errorf("%s cannot be null; remove the key to use the default feed", legacyStaticFeedKey)
	}
	return nil
}

// LoadFromFile loads configuration from a JSON file
func LoadFromFile(path string) (*JSONConfig, error) {
	logger := slog.Default().With("config_file", path)
	logger.Debug("loading configuration file")

	// Use Lstat to prevent symlink attacks
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat config file: %w", err)
	}

	// Check if it's a regular file (not a symlink, directory, or device)
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config file must be a regular file, not a %s", info.Mode().Type())
	}

	// Check file size to prevent loading extremely large files
	const maxConfigSize = 10 * 1024 * 1024 // 10MB limit
	if info.Size() > maxConfigSize {
		return nil, fmt.Errorf("config file too large: %d bytes (max: %d)", info.Size(), maxConfigSize)
	}

	// Read file
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	// Parse JSON
	var config JSONConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse JSON config: %w", err)
	}
	if err := rejectNullLegacyStaticFeed(data); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	if err := config.normalizeStaticFeeds(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	// Apply defaults
	config.setDefaults()

	// Override logging level and format
	if logLevel := strings.TrimSpace(os.Getenv("MAGLEV_LOG_LEVEL")); logLevel != "" {
		config.LogLevel = strings.ToLower(logLevel)
	}
	if logFormat := strings.TrimSpace(os.Getenv("MAGLEV_LOG_FORMAT")); logFormat != "" {
		config.LogFormat = strings.ToLower(logFormat)
	}

	// Override Protected API Keys
	if envProtectedKeys := ProtectedAPIKeysFromEnv(); len(envProtectedKeys) > 0 {
		config.ProtectedApiKeys = envProtectedKeys
	}

	if err := config.ApplyEnvironmentOverrides(EnvOverrideOptions{}); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	// Validate
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	logger.Debug("configuration loaded successfully",
		"port", config.Port,
		"env", config.Env,
		"api_keys_count", len(config.ApiKeys),
		"rate_limit", config.RateLimit,
		"log_level", config.LogLevel,
		"log_format", config.LogFormat)

	return &config, nil
}
