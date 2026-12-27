package appconf

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdmissionControl_DisabledByDefault(t *testing.T) {
	config := &JSONConfig{}
	config.setDefaults()

	assert.Zero(t, config.MaxInFlight)
	assert.Zero(t, config.MaxQueuedRequests)
	assert.Empty(t, config.QueueTimeout)

	appCfg := config.ToAppConfig()
	assert.Zero(t, appCfg.MaxInFlight)
	assert.Zero(t, appCfg.MaxQueuedRequests)
	assert.Zero(t, appCfg.QueueTimeout)
}

func TestAdmissionControl_DefaultsQueueWhenEnabled(t *testing.T) {
	config := &JSONConfig{MaxInFlight: 64}
	config.setDefaults()

	assert.Equal(t, 64, config.MaxInFlight)
	assert.Equal(t, 128, config.MaxQueuedRequests)
	assert.Equal(t, "50ms", config.QueueTimeout)

	appCfg := config.ToAppConfig()
	assert.Equal(t, 64, appCfg.MaxInFlight)
	assert.Equal(t, 128, appCfg.MaxQueuedRequests)
	assert.Equal(t, 50*time.Millisecond, appCfg.QueueTimeout)
}

func TestAdmissionControl_PreservesExplicitQueueAndTimeout(t *testing.T) {
	config := &JSONConfig{
		MaxInFlight:       32,
		MaxQueuedRequests: 10,
		QueueTimeout:      "250ms",
	}
	config.setDefaults()

	appCfg := config.ToAppConfig()
	assert.Equal(t, 32, appCfg.MaxInFlight)
	assert.Equal(t, 10, appCfg.MaxQueuedRequests)
	assert.Equal(t, 250*time.Millisecond, appCfg.QueueTimeout)
}

func TestValidate_AdmissionControl(t *testing.T) {
	valid := func() *JSONConfig {
		return &JSONConfig{
			Port:             4000,
			Env:              "development",
			ApiKeys:          []string{"test"},
			ProtectedApiKeys: []string{"test"},
			RateLimit:        100,
			Role:             "all",
			LogLevel:         "info",
			LogFormat:        "text",
			DataPath:         "./gtfs.db",
		}
	}

	tests := []struct {
		name      string
		configure func(*JSONConfig)
		wantError string
	}{
		{
			name:      "disabled is valid",
			configure: func(c *JSONConfig) {},
		},
		{
			name: "enabled with defaults is valid",
			configure: func(c *JSONConfig) {
				c.MaxInFlight = 64
			},
		},
		{
			name: "negative max-in-flight",
			configure: func(c *JSONConfig) {
				c.MaxInFlight = -1
			},
			wantError: "max-in-flight must not be negative",
		},
		{
			name: "negative max-queued-requests",
			configure: func(c *JSONConfig) {
				c.MaxQueuedRequests = -1
			},
			wantError: "max-queued-requests must not be negative",
		},
		{
			name: "unparsable queue-timeout",
			configure: func(c *JSONConfig) {
				c.QueueTimeout = "soon"
			},
			wantError: "queue-timeout must be a duration",
		},
		{
			name: "zero queue-timeout",
			configure: func(c *JSONConfig) {
				c.QueueTimeout = "0s"
			},
			wantError: "queue-timeout must be positive",
		},
		{
			name: "negative queue-timeout",
			configure: func(c *JSONConfig) {
				c.QueueTimeout = "-10ms"
			},
			wantError: "queue-timeout must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := valid()
			tt.configure(config)
			err := config.Validate()
			if tt.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestLoadFromFile_AdmissionControl(t *testing.T) {
	dir := t.TempDir()
	writeConfig := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}

	t.Run("defaults queue and timeout when max-in-flight is set", func(t *testing.T) {
		path := writeConfig("admission-defaults.json", `{
			"env": "development",
			"api-keys": ["test"],
			"max-in-flight": 64
		}`)
		config, err := LoadFromFile(path)
		require.NoError(t, err)

		appCfg := config.ToAppConfig()
		assert.Equal(t, 64, appCfg.MaxInFlight)
		assert.Equal(t, 128, appCfg.MaxQueuedRequests)
		assert.Equal(t, 50*time.Millisecond, appCfg.QueueTimeout)
	})

	t.Run("explicit values are kept", func(t *testing.T) {
		path := writeConfig("admission-explicit.json", `{
			"env": "development",
			"api-keys": ["test"],
			"max-in-flight": 32,
			"max-queued-requests": 8,
			"queue-timeout": "250ms"
		}`)
		config, err := LoadFromFile(path)
		require.NoError(t, err)

		appCfg := config.ToAppConfig()
		assert.Equal(t, 32, appCfg.MaxInFlight)
		assert.Equal(t, 8, appCfg.MaxQueuedRequests)
		assert.Equal(t, 250*time.Millisecond, appCfg.QueueTimeout)
	})

	t.Run("explicit zero queue size is kept", func(t *testing.T) {
		path := writeConfig("admission-zero-queue.json", `{
			"env": "development",
			"api-keys": ["test"],
			"max-in-flight": 32,
			"max-queued-requests": 0
		}`)
		config, err := LoadFromFile(path)
		require.NoError(t, err)

		appCfg := config.ToAppConfig()
		assert.Equal(t, 32, appCfg.MaxInFlight)
		assert.Zero(t, appCfg.MaxQueuedRequests)
		assert.Equal(t, 50*time.Millisecond, appCfg.QueueTimeout)
	})

	t.Run("invalid queue timeout is rejected", func(t *testing.T) {
		path := writeConfig("admission-invalid-timeout.json", `{
			"env": "development",
			"api-keys": ["test"],
			"max-in-flight": 32,
			"queue-timeout": "later"
		}`)
		_, err := LoadFromFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "queue-timeout must be a duration")
	})

	t.Run("negative queue size is rejected", func(t *testing.T) {
		path := writeConfig("admission-negative-queue.json", `{
			"env": "development",
			"api-keys": ["test"],
			"max-in-flight": 32,
			"max-queued-requests": -1
		}`)
		_, err := LoadFromFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max-queued-requests must not be negative")
	})
}
