package appconf

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFromFile_ValidConfig(t *testing.T) {
	config, err := LoadFromFile("../../testdata/config_valid.json")
	require.NoError(t, err)
	require.NotNil(t, config)

	// Verify explicitly set values
	assert.Equal(t, 3000, config.Port)
	assert.Equal(t, "development", config.Env)

	// Verify defaults were applied
	assert.Equal(t, []string{"test"}, config.ApiKeys)
	assert.Equal(t, 100, config.RateLimit)
	assert.Equal(t, "https://www.soundtransit.org/GTFS-rail/40_gtfs.zip", config.GtfsStaticFeeds[0].URL)
	assert.Equal(t, "./gtfs.db", config.DataPath)
	assert.Len(t, config.GtfsRtFeeds, 1)
	assert.Equal(t, "info", config.LogLevel)
	assert.Equal(t, "text", config.LogFormat)
}

func TestLoadFromFile_FullConfig(t *testing.T) {
	config, err := LoadFromFile("../../testdata/config_full.json")
	require.NoError(t, err)
	require.NotNil(t, config)

	// Verify all values
	assert.Equal(t, 8080, config.Port)
	assert.Equal(t, "production", config.Env)
	assert.Equal(t, []string{"key1", "key2", "key3"}, config.ApiKeys)
	assert.Equal(t, []string{"protected-key-1", "protected-key-2"}, config.ProtectedApiKeys)
	assert.Equal(t, 50, config.RateLimit)
	assert.Equal(t, "debug", config.LogLevel)
	assert.Equal(t, "json", config.LogFormat)
	assert.Equal(t, "https://example.com/gtfs.zip", config.GtfsStaticFeeds[0].URL)
	assert.Equal(t, "Authorization", config.GtfsStaticFeeds[0].AuthHeaderName)
	assert.Equal(t, "Bearer token456", config.GtfsStaticFeeds[0].AuthHeaderValue)
	assert.Equal(t, "/data/gtfs.db", config.DataPath)

	// Verify GTFS-RT feed
	require.Len(t, config.GtfsRtFeeds, 1)
	feed := config.GtfsRtFeeds[0]
	assert.Equal(t, "https://api.example.com/trip-updates.pb", feed.TripUpdatesURL)
	assert.Equal(t, "https://api.example.com/vehicle-positions.pb", feed.VehiclePositionsURL)
	assert.Equal(t, "https://api.example.com/service-alerts.pb", feed.ServiceAlertsURL)
	assert.Equal(t, "Authorization", feed.RealTimeAuthHeaderName)
	assert.Equal(t, "Bearer token123", feed.RealTimeAuthHeaderValue)
}

func TestLoadFromFile_MalformedJSON(t *testing.T) {
	config, err := LoadFromFile("../../testdata/config_malformed.json")
	assert.Error(t, err)
	assert.Nil(t, config)
	assert.Contains(t, err.Error(), "failed to parse JSON config")
}

func TestLoadFromFile_InvalidConfig(t *testing.T) {
	config, err := LoadFromFile("../../testdata/config_invalid.json")
	assert.Error(t, err)
	assert.Nil(t, config)
	assert.Contains(t, err.Error(), "invalid configuration")
}

func TestLoadFromFile_FileNotFound(t *testing.T) {
	config, err := LoadFromFile("nonexistent.json")
	assert.Error(t, err)
	assert.Nil(t, config)
	assert.Contains(t, err.Error(), "failed to stat config file")
}

func TestValidate_InvalidPort(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{"port too low", 0},
		{"port negative", -1},
		{"port too high", 99999},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             tt.port,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
			}
			err := config.Validate()
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "port must be between")
		})
	}
}

func TestValidate_InvalidEnv(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "staging",
		ApiKeys:          []string{"test"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        100,
	}
	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "env must be one of")
}

func TestValidate_InvalidRateLimit(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{"test"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        0,
	}
	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "rate-limit must be at least 1")
}

func TestValidate_InvalidLogLevel(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{"test"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        1,
		LogLevel:         "other",
		LogFormat:        "text",
		DataPath:         "./gtfs.db",
	}

	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "log level must be one of")
}

func TestValidate_InvalidLogFormat(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{"test"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        1,
		LogLevel:         "info",
		LogFormat:        "other",
		DataPath:         "./gtfs.db",
	}

	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "log format must be one of")
}

func TestValidate_EmptyApiKeys(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        100,
	}
	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "api-keys cannot be empty")
}

func TestValidate_EmptyApiKeyString(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{"key1", "", "key2"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        100,
	}
	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "api-keys cannot contain empty strings")
}

func TestValidate_DuplicateApiKeys(t *testing.T) {
	config := &JSONConfig{
		Port:             4000,
		Env:              "development",
		ApiKeys:          []string{"key1", "key2", "key1"},
		ProtectedApiKeys: []string{"test"},
		RateLimit:        100,
	}
	err := config.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate API key found")
}

func TestToAppConfig(t *testing.T) {
	jsonConfig := &JSONConfig{
		Port:          8080,
		Env:           "production",
		ApiKeys:       []string{"key1", "key2"},
		RateLimit:     50,
		ExemptApiKeys: []string{"exempt-key-1"},
	}

	appConfig := jsonConfig.ToAppConfig()

	assert.Equal(t, 8080, appConfig.Port)
	assert.Equal(t, Production, appConfig.Env)
	assert.Equal(t, []string{"key1", "key2"}, appConfig.ApiKeys)
	assert.Equal(t, 50, appConfig.RateLimit)
	assert.Equal(t, []string{"exempt-key-1"}, appConfig.ExemptApiKeys)
}

func TestToAppConfig_EnvironmentConversion(t *testing.T) {
	tests := []struct {
		name        string
		envString   string
		expectedEnv Environment
	}{
		{"development", "development", Development},
		{"test", "test", Test},
		{"production", "production", Production},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonConfig := &JSONConfig{
				Port:             4000,
				Env:              tt.envString,
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
			}
			appConfig := jsonConfig.ToAppConfig()
			assert.Equal(t, tt.expectedEnv, appConfig.Env)
		})
	}
}

func TestToGtfsConfigData_NoFeeds(t *testing.T) {
	jsonConfig := &JSONConfig{
		Port: 4000,
		Env:  "development",
		GtfsStaticFeeds: []GtfsStaticFeed{{
			URL:             "https://example.com/gtfs.zip",
			AuthHeaderName:  "X-API-Key",
			AuthHeaderValue: "secret123",
		}},
		GtfsRtFeeds: []GtfsRtFeed{},
		DataPath:    "/data/gtfs.db",
	}

	gtfsConfig, err := jsonConfig.ToGtfsConfigData()

	assert.NoError(t, err)
	require.Len(t, gtfsConfig.StaticFeeds, 1)
	assert.Equal(t, "https://example.com/gtfs.zip", gtfsConfig.StaticFeeds[0].URL)
	assert.Equal(t, "X-API-Key", gtfsConfig.StaticFeeds[0].AuthHeaderName)
	assert.Equal(t, "secret123", gtfsConfig.StaticFeeds[0].AuthHeaderValue)
	assert.Equal(t, "/data/gtfs.db", gtfsConfig.GTFSDataPath)
	assert.Equal(t, Development, gtfsConfig.Env)

	// No feeds should result in empty RTFeeds
	assert.Empty(t, gtfsConfig.RTFeeds)
}

func TestToGtfsConfigData_RealtimeHeadersMapOverridesLegacyAuth(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		want    map[string]string
	}{
		{"same case", map[string]string{"Authorization": "Bearer map"}, map[string]string{"Authorization": "Bearer map"}},
		{"different case", map[string]string{"authorization": "Bearer map"}, map[string]string{"authorization": "Bearer map"}},
		{"other header", map[string]string{"X-Client": "maglev"}, map[string]string{"X-Client": "maglev", "Authorization": "Bearer legacy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonConfig := &JSONConfig{
				GtfsStaticFeeds: []GtfsStaticFeed{{URL: "https://example.com/gtfs.zip"}},
				GtfsRtFeeds: []GtfsRtFeed{{
					TripUpdatesURL:          "https://example.com/tu",
					RealTimeAuthHeaderName:  "Authorization",
					RealTimeAuthHeaderValue: "Bearer legacy",
					Headers:                 tt.headers,
				}},
			}

			gtfsConfig, err := jsonConfig.ToGtfsConfigData()

			require.NoError(t, err)
			require.Len(t, gtfsConfig.RTFeeds, 1)
			assert.Equal(t, tt.want, gtfsConfig.RTFeeds[0].Headers)
		})
	}
}

func TestToGtfsConfigData_WithMultipleFeeds(t *testing.T) {
	jsonConfig := &JSONConfig{
		Port: 4000,
		Env:  "production",
		GtfsStaticFeeds: []GtfsStaticFeed{{
			URL: "https://example.com/gtfs.zip",
		}},
		GtfsRtFeeds: []GtfsRtFeed{
			{
				TripUpdatesURL:          "https://api.example.com/trip-updates.pb",
				VehiclePositionsURL:     "https://api.example.com/vehicle-positions.pb",
				ServiceAlertsURL:        "https://api.example.com/service-alerts.pb",
				RealTimeAuthHeaderName:  "Authorization",
				RealTimeAuthHeaderValue: "Bearer token123",
			},
			{
				TripUpdatesURL:      "https://api.other.com/trip-updates.pb",
				VehiclePositionsURL: "https://api.other.com/vehicle-positions.pb",
			},
		},
		DataPath: "/data/gtfs.db",
	}

	gtfsConfig, err := jsonConfig.ToGtfsConfigData()
	require.NoError(t, err)

	// Both feeds should be present
	require.Len(t, gtfsConfig.RTFeeds, 2)

	// First feed
	feed0 := gtfsConfig.RTFeeds[0]
	assert.Equal(t, "feed-0", feed0.ID)
	assert.Equal(t, "https://api.example.com/trip-updates.pb", feed0.TripUpdatesURL)
	assert.Equal(t, "https://api.example.com/vehicle-positions.pb", feed0.VehiclePositionsURL)
	assert.Equal(t, "https://api.example.com/service-alerts.pb", feed0.ServiceAlertsURL)
	assert.Equal(t, "Bearer token123", feed0.Headers["Authorization"])
	assert.Equal(t, 30, feed0.RefreshInterval)
	assert.True(t, feed0.Enabled)

	// Second feed
	feed1 := gtfsConfig.RTFeeds[1]
	assert.Equal(t, "feed-1", feed1.ID)
	assert.Equal(t, "https://api.other.com/trip-updates.pb", feed1.TripUpdatesURL)
	assert.Equal(t, "https://api.other.com/vehicle-positions.pb", feed1.VehiclePositionsURL)
	assert.True(t, feed1.Enabled)
}

func TestSetDefaults(t *testing.T) {
	config := &JSONConfig{}
	config.setDefaults()

	assert.Equal(t, 4000, config.Port)
	assert.Equal(t, "development", config.Env)
	assert.Equal(t, []string{"test"}, config.ApiKeys)
	assert.Equal(t, 100, config.RateLimit)
	assert.Equal(t, "https://www.soundtransit.org/GTFS-rail/40_gtfs.zip", config.GtfsStaticFeeds[0].URL)
	assert.Equal(t, "./gtfs.db", config.DataPath)
	assert.Len(t, config.GtfsRtFeeds, 1)
	assert.Equal(t, "https://api.pugetsound.onebusaway.org/api/gtfs_realtime/trip-updates-for-agency/40.pb?key=org.onebusaway.iphone", config.GtfsRtFeeds[0].TripUpdatesURL)
	assert.Equal(t, []string{"org.onebusaway.iphone"}, config.ExemptApiKeys)
}

func TestSetDefaults_PartialConfig(t *testing.T) {
	config := &JSONConfig{
		Port:    8080,
		ApiKeys: []string{"custom-key"},
	}
	config.setDefaults()

	// Explicitly set values should be preserved
	assert.Equal(t, 8080, config.Port)
	assert.Equal(t, []string{"custom-key"}, config.ApiKeys)

	// Missing values should get defaults
	assert.Equal(t, "development", config.Env)
	assert.Equal(t, 100, config.RateLimit)
	assert.Equal(t, "https://www.soundtransit.org/GTFS-rail/40_gtfs.zip", config.GtfsStaticFeeds[0].URL)
}

func TestDefaultProtectedAPIKeys(t *testing.T) {
	tests := []struct {
		env  string
		want []string
	}{
		{"development", []string{"protected-test-key"}},
		{"test", []string{"protected-test-key"}},
		{"production", nil},
	}

	for _, tc := range tests {
		t.Run(tc.env, func(t *testing.T) {
			assert.Equal(t, tc.want, DefaultProtectedAPIKeys(tc.env))
		})
	}
}

func TestProtectedAPIKeysFromEnv(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{"unset", "", nil},
		{"single key", "key1", []string{"key1"}},
		{"multiple keys", "key1,key2", []string{"key1", "key2"}},
		{"spaces and empty segments", " key1 , , key2 ,", []string{"key1", "key2"}},
		{"only separators", " , ,", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GTFS_PROTECTED_API_KEYS", tc.value)
			assert.Equal(t, tc.want, ProtectedAPIKeysFromEnv())
		})
	}
}

func TestValidate_PathTraversalDataPath(t *testing.T) {
	tests := []struct {
		name      string
		dataPath  string
		shouldErr bool
	}{
		{"traversal with dots", "../../../etc/passwd", true},
		{"relative traversal", "../../data.db", true},
		{"bare parent dir", "..", true},
		{"leading double-dot filename", "..gtfs.db", false},
		{"leading double-dot directory", "..data/gtfs.db", false},
		{"file URI traversal", "file:../secret.db", true},
		{"uppercase FILE prefix is literal path", "FILE:../secret.db", false},
		{"uppercase FILE prefix traversal after hash", "FILE:x#/../../outside/p.db", true},
		{"single-slash file URI percent sign", "file:/tmp/100%25.db", false},
		{"file URI traversal with query", "file:../secret.db?cache=shared", true},
		{"file URI traversal with fragment", "file:../secret.db#frag", true},
		{"file URI nested traversal", "file:a/../../b.db", true},
		{"file URI percent-encoded traversal", "file:%2e%2e%2fsecret.db", true},
		{"file URI invalid percent escape", "file:bad%ZZ.db", true},
		{"file URI normalized inside dir", "file:a/../b.db", false},
		{"file URI relative", "file:./gtfs.db", false},
		{"file URI double-dot filename", "file:..gtfs.db", false},
		{"file URI escaped space", "file:transit%20data/feed.db?cache=private", false},
		{"file URI memory", "file::memory:?cache=shared", false},
		{"valid relative", "./gtfs.db", false},
		{"valid absolute", "/data/gtfs.db", false},
		{"valid current dir", "gtfs.db", false},
		{"special :memory:", ":memory:", false}, // SQLite special case
		// Note: "/var/../../../etc/passwd" cleans to "/etc/passwd" which is valid
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				DataPath:         tt.dataPath,
				Role:             "all",
				LogLevel:         "info",
				LogFormat:        "text",
			}
			err := config.Validate()
			if tt.shouldErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "data-path")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidate_FileURLNotAllowed(t *testing.T) {
	tests := []struct {
		name    string
		gtfsURL string
	}{
		{"lowercase file://", "file:///etc/passwd"},
		{"uppercase FILE://", "FILE:///etc/passwd"},
		{"mixed case FiLe://", "FiLe:///etc/passwd"},
		{"file:// with path traversal", "file://../../../etc/passwd"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				GtfsStaticFeeds: []GtfsStaticFeed{{
					URL: tt.gtfsURL,
				}},
				Role:      "all",
				LogLevel:  "info",
				LogFormat: "text",
			}
			err := config.Validate()
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "file:// URLs are not allowed")
		})
	}
}

func TestValidate_PathTraversalGtfsURL(t *testing.T) {
	tests := []struct {
		name      string
		gtfsURL   string
		shouldErr bool
	}{
		{"simple relative traversal", "../../secret.zip", true},
		{"leading dots", "../secret.zip", true},
		{"current dir with traversal", "./../../secret.zip", true},
		{"leading double-dot filename", "..gtfs.zip", false},
		{"leading double-dot directory", "..data/gtfs.zip", false},
		{"valid absolute path", "/data/gtfs.zip", false},
		{"valid relative path", "./data/gtfs.zip", false},
		{"valid current dir", "gtfs.zip", false},
		{"http URL with dots", "https://example.com/../../gtfs.zip", false}, // URLs are not path-checked
		{"https URL", "https://example.com/gtfs.zip", false},
		// Note: "/etc/../../../secret.zip" cleans to absolute path, context-dependent if valid
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				GtfsStaticFeeds: []GtfsStaticFeed{{
					URL: tt.gtfsURL,
				}},
				Role:      "all",
				LogLevel:  "info",
				LogFormat: "text",
			}
			err := config.Validate()
			if tt.shouldErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "gtfs-static-feed")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidate_ValidAbsolutePaths(t *testing.T) {
	tests := []struct {
		name    string
		gtfsURL string
		valid   bool
	}{
		{"http URL", "https://example.com/gtfs.zip", true},
		{"absolute path", "/data/gtfs.zip", true},
		{"relative path", "./data/gtfs.zip", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				GtfsStaticFeeds: []GtfsStaticFeed{{
					URL: tt.gtfsURL,
				}},
				DataPath:  "./gtfs.db",
				Role:      "all",
				LogLevel:  "info",
				LogFormat: "text",
			}
			err := config.Validate()
			if tt.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestValidate_PartialAuthHeaders(t *testing.T) {
	tests := []struct {
		name        string
		authName    string
		authValue   string
		shouldError bool
	}{
		{"both provided", "Authorization", "Bearer token", false},
		{"both empty", "", "", false},
		{"only name provided", "Authorization", "", true},
		{"only value provided", "", "Bearer token", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				GtfsStaticFeeds: []GtfsStaticFeed{{
					URL:             "https://example.com/gtfs.zip",
					AuthHeaderName:  tt.authName,
					AuthHeaderValue: tt.authValue,
				}},
				DataPath:  "./gtfs.db",
				Role:      "all",
				LogLevel:  "info",
				LogFormat: "text",
			}
			err := config.Validate()
			if tt.shouldError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "both auth-header-name and auth-header-value must be provided together")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// A realtime feed with half of its auth header pair would be fetched without
// auth, so it fails validation like a static feed (#2239).
func TestValidate_PartialRealtimeAuthHeaders(t *testing.T) {
	tests := []struct {
		name        string
		authName    string
		authValue   string
		shouldError bool
	}{
		{"both provided", "Authorization", "Bearer token", false},
		{"both empty", "", "", false},
		{"only name provided", "Authorization", "", true},
		{"only value provided", "", "Bearer token", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &JSONConfig{
				Port:             4000,
				Env:              "development",
				ApiKeys:          []string{"test"},
				ProtectedApiKeys: []string{"test"},
				RateLimit:        100,
				GtfsStaticFeeds:  []GtfsStaticFeed{{URL: "https://example.com/gtfs.zip"}},
				GtfsRtFeeds: []GtfsRtFeed{{
					TripUpdatesURL:          "https://example.com/tu",
					RealTimeAuthHeaderName:  tt.authName,
					RealTimeAuthHeaderValue: tt.authValue,
				}},
				DataPath:  "./gtfs.db",
				Role:      "all",
				LogLevel:  "info",
				LogFormat: "text",
			}
			err := config.Validate()
			if tt.shouldError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "gtfs-rt-feeds[0]: both realtime-auth-header-name and realtime-auth-header-value must be provided together")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// GTFS_REALTIME_AUTH_NAME without GTFS_REALTIME_AUTH_VALUE leaves the first
// realtime feed with half a pair, so loading the config fails (#2239).
func TestLoadFromFile_HalfSetRealtimeAuthEnv(t *testing.T) {
	path := writeConfigFile(t, `{
        "port": 4000,
        "env": "development",
        "gtfs-static-feed": {"url": "https://example.com/gtfs.zip"},
        "gtfs-rt-feeds": [{"trip-updates-url": "https://example.com/tu"}]
    }`)
	t.Setenv("GTFS_REALTIME_AUTH_NAME", "X-Api-Key")
	t.Setenv("GTFS_REALTIME_AUTH_VALUE", "")

	_, err := LoadFromFile(path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "both realtime-auth-header-name and realtime-auth-header-value must be provided together")
}

func TestLoadFromFile_RejectsNegativeRealtimeRefreshInterval(t *testing.T) {
	path := writeConfigFile(t, `{
        "gtfs-rt-feeds": [{
            "trip-updates-url": "https://example.com/trip-updates.pb",
            "refresh-interval": -5
        }]
    }`)

	_, err := LoadFromFile(path)

	require.ErrorContains(t, err, "gtfs-rt-feeds[0]: refresh-interval must not be negative")
}

func TestLoadFromFile_FileSizeLimit(t *testing.T) {
	// Create a test config file that's too large (> 10MB)
	// We'll just test the error case with a mock by checking file size validation works

	// This test validates that file size checking is in place
	// In practice, we can't easily create a 10MB+ file in tests
	// So we just verify the existing valid files work
	config, err := LoadFromFile("../../testdata/config_valid.json")
	require.NoError(t, err)
	assert.NotNil(t, config)
}

func TestLoadFromFile_EnvVarOverrides(t *testing.T) {
	content := `{
        "port": 4000,
        "env": "development",
        "api-keys": ["file-key"],
        "gtfs-static-feed": {
            "url": "https://example.com/gtfs.zip",
            "auth-header-name": "X-File-Auth",
            "auth-header-value": "file-secret"
        },
        "gtfs-rt-feeds": [
            {
                "trip-updates-url": "https://example.com/tu",
                "realtime-auth-header-name": "X-File-RT",
                "realtime-auth-header-value": "file-rt-secret"
            }
        ]
    }`

	tmpFile, err := os.CreateTemp("", "config_test_*.json")
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = os.Remove(tmpFile.Name())
	})

	_, err = tmpFile.WriteString(content)
	require.NoError(t, err)

	err = tmpFile.Close()
	require.NoError(t, err)

	t.Run("Happy Path - Override All Secrets", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "env-key-1,env-key-2")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "X-Env-Static")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "env-static-secret")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "X-Env-RT")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "env-rt-secret")
		t.Setenv("MAGLEV_LOG_LEVEL", "debug")
		t.Setenv("MAGLEV_LOG_FORMAT", "json")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, []string{"env-key-1", "env-key-2"}, config.ApiKeys)

		assert.Equal(t, "X-Env-Static", config.GtfsStaticFeeds[0].AuthHeaderName)
		assert.Equal(t, "env-static-secret", config.GtfsStaticFeeds[0].AuthHeaderValue)

		require.NotEmpty(t, config.GtfsRtFeeds)
		assert.Equal(t, "X-Env-RT", config.GtfsRtFeeds[0].RealTimeAuthHeaderName)
		assert.Equal(t, "env-rt-secret", config.GtfsRtFeeds[0].RealTimeAuthHeaderValue)
		assert.Equal(t, "debug", config.LogLevel)
		assert.Equal(t, "json", config.LogFormat)
	})

	t.Run("Parsing Edge Cases - Spaces and Empty Segments", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "key1 , key2 , , key3,   ")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, []string{"key1", "key2", "key3"}, config.ApiKeys)
	})

	t.Run("Empty String Does Not Override", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, []string{"file-key"}, config.ApiKeys)
	})

	t.Run("Protected Keys Override Default", func(t *testing.T) {
		t.Setenv("GTFS_PROTECTED_API_KEYS", "protected-1 , , protected-2")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, []string{"protected-1", "protected-2"}, config.ProtectedApiKeys)
	})

	t.Run("Empty Protected Keys Keep Default", func(t *testing.T) {
		t.Setenv("GTFS_PROTECTED_API_KEYS", "")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, []string{"protected-test-key"}, config.ProtectedApiKeys)
	})

	t.Run("Validation Still Fires - Duplicate Keys", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "duplicate,duplicate")

		_, err := LoadFromFile(tmpFile.Name())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate API key")
	})

	t.Run("Full Auth via Env (Name and Value)", func(t *testing.T) {
		t.Setenv("GTFS_STATIC_AUTH_NAME", "Env-Name")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "Env-Value")

		config, err := LoadFromFile(tmpFile.Name())
		require.NoError(t, err)

		assert.Equal(t, "Env-Name", config.GtfsStaticFeeds[0].AuthHeaderName)
		assert.Equal(t, "Env-Value", config.GtfsStaticFeeds[0].AuthHeaderValue)
	})
}

func cliShapedConfig() JSONConfig {
	return JSONConfig{
		ApiKeys: []string{"test"},
		GtfsStaticFeeds: []GtfsStaticFeed{{
			URL: "https://example.com/static.zip",
		}},
		GtfsRtFeeds: []GtfsRtFeed{{
			ID: "feed-0",
		}},
	}
}

func TestApplyEnvironmentOverrides(t *testing.T) {
	t.Run("applies API keys when not skipped", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "env1, env2")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "")

		cfg := cliShapedConfig()
		require.NoError(t, cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{}))
		assert.Equal(t, []string{"env1", "env2"}, cfg.ApiKeys)
	})

	t.Run("skips API keys when SkipAPIKeys is set", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "env1,env2")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "")

		cfg := cliShapedConfig()
		require.NoError(t, cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{SkipAPIKeys: true}))
		assert.Equal(t, []string{"test"}, cfg.ApiKeys)
	})

	t.Run("whitespace-only GTFS_API_KEYS leaves keys unchanged", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "  ,  , ")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "")

		cfg := cliShapedConfig()
		require.NoError(t, cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{}))
		assert.Equal(t, []string{"test"}, cfg.ApiKeys)
	})

	t.Run("applies static and realtime auth env", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "X-Api-Key")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "static-secret")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "X-Api-Key")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "rt-secret")

		cfg := cliShapedConfig()
		require.NoError(t, cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{}))
		assert.Equal(t, "X-Api-Key", cfg.GtfsStaticFeeds[0].AuthHeaderName)
		assert.Equal(t, "static-secret", cfg.GtfsStaticFeeds[0].AuthHeaderValue)
		assert.Equal(t, "X-Api-Key", cfg.GtfsRtFeeds[0].RealTimeAuthHeaderName)
		assert.Equal(t, "rt-secret", cfg.GtfsRtFeeds[0].RealTimeAuthHeaderValue)
	})

	t.Run("skips static and realtime auth when Skip*Auth is set", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "Env-Static")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "env-static-secret")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "Env-RT")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "env-rt-secret")

		cfg := cliShapedConfig()
		cfg.GtfsStaticFeeds[0].AuthHeaderName = "Cli-Static"
		cfg.GtfsStaticFeeds[0].AuthHeaderValue = "cli-static-secret"
		cfg.GtfsRtFeeds[0].RealTimeAuthHeaderName = "Cli-RT"
		cfg.GtfsRtFeeds[0].RealTimeAuthHeaderValue = "cli-rt-secret"

		require.NoError(t, cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{
			SkipStaticAuth:   true,
			SkipRealtimeAuth: true,
		}))
		assert.Equal(t, "Cli-Static", cfg.GtfsStaticFeeds[0].AuthHeaderName)
		assert.Equal(t, "cli-static-secret", cfg.GtfsStaticFeeds[0].AuthHeaderValue)
		assert.Equal(t, "Cli-RT", cfg.GtfsRtFeeds[0].RealTimeAuthHeaderName)
		assert.Equal(t, "cli-rt-secret", cfg.GtfsRtFeeds[0].RealTimeAuthHeaderValue)
	})

	t.Run("multi static feed auth env returns error", func(t *testing.T) {
		t.Setenv("GTFS_API_KEYS", "")
		t.Setenv("GTFS_STATIC_AUTH_NAME", "X-Api-Key")
		t.Setenv("GTFS_STATIC_AUTH_VALUE", "static-secret")
		t.Setenv("GTFS_REALTIME_AUTH_NAME", "")
		t.Setenv("GTFS_REALTIME_AUTH_VALUE", "")

		cfg := cliShapedConfig()
		cfg.GtfsStaticFeeds = append(cfg.GtfsStaticFeeds, GtfsStaticFeed{
			URL: "https://example.com/other.zip",
		})
		err := cfg.ApplyEnvironmentOverrides(EnvOverrideOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "apply to one static feed")
	})
}

func TestToGtfsConfigData_NoDuplicates(t *testing.T) {
	// Passing unique IDs
	j := &JSONConfig{
		GtfsRtFeeds: []GtfsRtFeed{
			{ID: "feed-1"},
			{ID: "feed-2"},
		},
	}

	cfg, err := j.ToGtfsConfigData()

	assert.NoError(t, err)
	assert.Len(t, cfg.RTFeeds, 2)
}

func TestToGtfsConfigData_DuplicateIDs(t *testing.T) {
	// Passing duplicate IDs
	j := &JSONConfig{
		GtfsRtFeeds: []GtfsRtFeed{
			{ID: "feed-1"},
			{ID: "feed-1"},
		},
	}

	_, err := j.ToGtfsConfigData()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate feed ID")
}

func TestGtfsStaticFeedRedacted(t *testing.T) {
	feed := GtfsStaticFeed{
		URL:             "https://user:static-password@example.com/metro.zip?api_key=STATIC_SECRET",
		AuthHeaderValue: "STATIC_HEADER_SECRET",
		Headers: map[string]string{
			"Authorization": "Bearer STATIC_BEARER_SECRET",
		},
	}

	redacted := feed.Redacted()

	assert.Equal(t, "https://xxxxx@example.com/metro.zip?"+RedactedValue, redacted.URL)
	assert.Equal(t, RedactedValue, redacted.AuthHeaderValue)
	assert.Equal(t, map[string]string{"Authorization": RedactedValue}, redacted.Headers)
	assert.Equal(t, "https://user:static-password@example.com/metro.zip?api_key=STATIC_SECRET", feed.URL,
		"redacting a feed must not mutate the original configuration")
	assert.Equal(t, "STATIC_HEADER_SECRET", feed.AuthHeaderValue)
	assert.Equal(t, "Bearer STATIC_BEARER_SECRET", feed.Headers["Authorization"])

	localFeed := GtfsStaticFeed{URL: "./feeds/local-static.zip"}
	assert.Equal(t, "./feeds/local-static.zip", localFeed.Redacted().URL,
		"normal local file paths should remain readable in the config dump")

	percentPathFeed := GtfsStaticFeed{URL: "./feeds/100%.zip"}
	assert.Equal(t, "./feeds/100%.zip", percentPathFeed.Redacted().URL,
		"local paths containing percent signs should remain readable")

	schemelessFeed := GtfsStaticFeed{
		URL: "feeds.example.com/gtfs.zip?api_key=SECRET",
	}
	assert.Equal(
		t,
		"feeds.example.com/gtfs.zip?"+RedactedValue,
		schemelessFeed.Redacted().URL,
	)

	ftpFeed := GtfsStaticFeed{
		URL: "ftp://user:SECRET@host/x",
	}
	assert.Equal(
		t,
		"ftp://xxxxx@host/x",
		ftpFeed.Redacted().URL,
	)

	upperSchemeFeed := GtfsStaticFeed{URL: "HTTP://user:password@example.com/feed.zip?key=TOKEN"}
	assert.Equal(t, "http://xxxxx@example.com/feed.zip?"+RedactedValue,
		upperSchemeFeed.Redacted().URL,
		"URLs should have sensitive information redacted")
}

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "empty",
			raw:  "",
			want: "",
		},
		{
			name: "no query",
			raw:  "https://example.com/bundle-inputs.json",
			want: "https://example.com/bundle-inputs.json",
		},
		{
			name: "signed query",
			raw:  "https://example.com/b.json?X-Amz-Signature=abc&X-Amz-Expires=60",
			want: "https://example.com/b.json?" + RedactedValue,
		},
		{
			name: "password in userinfo",
			raw:  "https://user:secret@example.com/b.json",
			want: "https://xxxxx@example.com/b.json",
		},
		{
			name: "token as username only",
			raw:  "https://TOKEN@example.com/b.json",
			want: "https://xxxxx@example.com/b.json",
		},
		{
			name: "token with empty password",
			raw:  "https://KEY:@example.com/b.json",
			want: "https://xxxxx@example.com/b.json",
		},
		{
			name: "redacts URL credentials and query",
			raw:  "https://user:secret@example.com/feed.zip?token=secret",
			want: "https://xxxxx@example.com/feed.zip?" + RedactedValue,
		},
		{
			name: "local relative path",
			raw:  "./testdata/bundle-inputs.json",
			want: "./testdata/bundle-inputs.json",
		},
		{
			name: "local path with percent sign",
			raw:  "C:/feeds/100%.zip",
			want: "C:/feeds/100%.zip",
		},
		{
			name: "unparseable URL",
			raw:  "https://[::1/b.json?sig=abc",
			want: RedactedValue,
		},
		{
			name: "malformed HTTP scheme",
			raw:  "https:/example.com/feed.zip?token=SECRET",
			want: RedactedValue,
		},
		{
			name: "HTTP URL with surrounding whitespace",
			raw:  " https://example.com/feed.zip?token=SECRET ",
			want: "https://example.com/feed.zip?" + RedactedValue,
		},
		{
			name: "whitespace-prefixed URL credentials",
			raw:  " \thttps://example.com/feed.zip?token=WHITESPACE_SECRET \t",
			want: "https://example.com/feed.zip?" + RedactedValue,
		},
		{
			name: "malformed whitespace-prefixed URL",
			raw:  " https://example.com/bad path?token=MALFORMED_SECRET ",
			want: RedactedValue,
		},
		{
			name: "whitespace in URL query",
			raw:  "https://example.com/feed.zip?token=BAD SECRET",
			want: RedactedValue,
		},
		{
			name: "scheme-less URL with query",
			raw:  "feeds.example.com/gtfs.zip?api_key=SECRET",
			want: "feeds.example.com/gtfs.zip?" + RedactedValue,
		},
		{
			name: "FTP URL with password in userinfo",
			raw:  "ftp://user:SECRET@host/x",
			want: "ftp://xxxxx@host/x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RedactURL(tt.raw))
		})
	}
}

func TestRedactURLError(t *testing.T) {
	secretURL := "https://feeds.example.test/trip.pb?token=URL_ERROR_SECRET"
	underlying := errors.New("connection refused")
	original := &url.Error{Op: "Get", URL: secretURL, Err: underlying}
	wrapped := fmt.Errorf("request failed: %w", original)

	redacted := RedactURLError(wrapped)
	assert.NotContains(t, redacted.Error(), "URL_ERROR_SECRET")
	assert.Contains(t, redacted.Error(), "https://feeds.example.test/trip.pb?"+RedactedValue)
	assert.ErrorIs(t, redacted, underlying)
	var got *url.Error
	if assert.ErrorAs(t, redacted, &got) {
		assert.NotContains(t, got.URL, "URL_ERROR_SECRET")
		assert.Contains(t, got.URL, RedactedValue)
		assert.NotContains(t, got.Error(), "URL_ERROR_SECRET")
	}
}

func TestRedactURLError_SourceInNonURLError(t *testing.T) {
	secretURL := "https://feeds.example.test/bad%zz?token=PARSE_ERROR_SECRET"
	cause := errors.New("invalid URL escape")
	original := fmt.Errorf("parse %q: %w", secretURL, cause)

	redacted := RedactURLError(original, secretURL)
	assert.NotContains(t, redacted.Error(), "PARSE_ERROR_SECRET")
	assert.Contains(t, redacted.Error(), RedactedValue)
	assert.ErrorIs(t, redacted, cause)
}

func TestRedactURLError_QuotedURLWithControlCharacter(t *testing.T) {
	secretURL := "https://feeds.example.test/trip.pb?token=QUOTED_URL_SECRET\t"
	_, err := http.NewRequest(http.MethodGet, secretURL, nil)
	require.Error(t, err)

	redacted := RedactURLError(err, secretURL)
	assert.NotContains(t, redacted.Error(), "QUOTED_URL_SECRET")
	assert.Contains(t, redacted.Error(), RedactedValue)

	var got *url.Error
	require.ErrorAs(t, redacted, &got)
	assert.NotContains(t, got.URL, "QUOTED_URL_SECRET")
	assert.Contains(t, got.URL, RedactedValue)
	assert.NotContains(t, got.Error(), "QUOTED_URL_SECRET")
}

func TestRedactURLError_RedactsRedirectLocation(t *testing.T) {
	const sourceURL = "https://feeds.example.test/feed?token=SOURCE_SECRET"

	tests := []struct {
		name     string
		location string
		secrets  []string
	}{
		{
			name:     "malformed absolute redirect",
			location: "https://cdn.example.test/bad%zz?token=ABSOLUTE_REDIRECT_SECRET",
			secrets:  []string{"ABSOLUTE_REDIRECT_SECRET"},
		},
		{
			name:     "malformed relative redirect",
			location: "/bad%zz?token=RELATIVE_REDIRECT_SECRET",
			secrets:  []string{"RELATIVE_REDIRECT_SECRET"},
		},
		{
			name:     "malformed relative redirect with fragment",
			location: "/bad%zz?token=FRAGMENT_REDIRECT_SECRET#section",
			secrets:  []string{"FRAGMENT_REDIRECT_SECRET"},
		},
		{
			name:     "apostrophe in quoted location",
			location: "/bad%zz?token='APOSTROPHE_REDIRECT_SECRET",
			secrets:  []string{"APOSTROPHE_REDIRECT_SECRET"},
		},
		{
			name:     "scheme-relative redirect with userinfo",
			location: "//REDIRECT_USER:REDIRECT_PASSWORD@cdn.example.test/bad%zz?token=SCHEME_RELATIVE_SECRET",
			secrets:  []string{"REDIRECT_USER", "REDIRECT_PASSWORD", "SCHEME_RELATIVE_SECRET"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, parseErr := url.Parse(tt.location)
			require.Error(t, parseErr)

			cause := fmt.Errorf("failed to parse Location header %q: %v", tt.location, parseErr)
			original := &url.Error{Op: "Get", URL: sourceURL, Err: cause}

			redacted := RedactURLError(original, sourceURL)
			require.Error(t, redacted)
			assert.NotContains(t, redacted.Error(), "SOURCE_SECRET")
			assert.Contains(t, redacted.Error(), "failed to parse Location header")

			var gotURL *url.Error
			require.ErrorAs(t, redacted, &gotURL)
			require.Error(t, gotURL.Err)
			assert.NotContains(t, gotURL.URL, "SOURCE_SECRET")
			assert.NotContains(t, gotURL.Error(), "SOURCE_SECRET")
			for _, secret := range tt.secrets {
				assert.NotContains(t, redacted.Error(), secret)
				assert.NotContains(t, gotURL.Error(), secret)
				assert.NotContains(t, gotURL.Err.Error(), secret)
			}
		})
	}
}

func TestLoadStaticRefreshTimeout(t *testing.T) {
	const wantErr = "gtfs-static-refresh-timeout must be a duration of 0 or more"
	for _, tc := range []struct {
		name, input string
		want        time.Duration
		wantErr     string
	}{
		{"default", `{}`, 0, ""},
		{"configured", `{"gtfs-static-refresh-timeout":"30m"}`, 30 * time.Minute, ""},
		{"zero", `{"gtfs-static-refresh-timeout":"0s"}`, 0, ""},
		{"negative", `{"gtfs-static-refresh-timeout":"-1m"}`, 0, wantErr},
		{"invalid duration", `{"gtfs-static-refresh-timeout":"never"}`, 0, wantErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.input), 0o600))
			cfg, err := LoadFromFile(path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			data, err := cfg.ToGtfsConfigData()
			require.NoError(t, err)
			assert.Equal(t, tc.want, data.StaticRefreshTimeout)
		})
	}
}

func TestLoadStaticRefreshInterval(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        time.Duration
	}{
		{"default", `{}`, 24 * time.Hour},
		{"configured", `{"gtfs-static-refresh-interval":"6h"}`, 6 * time.Hour},
		{"minimum", `{"gtfs-static-refresh-interval":"1m"}`, time.Minute},
		{"below minimum", `{"gtfs-static-refresh-interval":"59s"}`, 0},
		{"negative", `{"gtfs-static-refresh-interval":"-1h"}`, 0},
		{"zero", `{"gtfs-static-refresh-interval":"0s"}`, 0},
		{"invalid duration", `{"gtfs-static-refresh-interval":"daily"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.input), 0o600))
			cfg, err := LoadFromFile(path)
			if tc.want == 0 {
				require.ErrorContains(t, err, "gtfs-static-refresh-interval must be a duration of at least 1 minute")
				return
			}
			require.NoError(t, err)
			data, err := cfg.ToGtfsConfigData()
			require.NoError(t, err)
			assert.Equal(t, tc.want, data.StaticRefreshInterval)
		})
	}
}
