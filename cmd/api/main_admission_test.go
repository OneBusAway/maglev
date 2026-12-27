package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain_DumpConfigAdmissionControl(t *testing.T) {
	t.Run("disabled by default omits queue settings", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -data-path :memory:", nil)
		require.Equal(t, 0, exitCode, output)

		dumped := parseDumpConfigJSON(t, output)
		assert.Equal(t, float64(0), dumped["max-in-flight"])
		assert.NotContains(t, dumped, "max-queued-requests")
		assert.NotContains(t, dumped, "queue-timeout")
	})

	t.Run("enabled defaults queue to twice max-in-flight", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -data-path :memory: -max-in-flight 64", nil)
		require.Equal(t, 0, exitCode, output)

		dumped := parseDumpConfigJSON(t, output)
		assert.Equal(t, float64(64), dumped["max-in-flight"])
		assert.Equal(t, float64(128), dumped["max-queued-requests"])
		assert.Equal(t, "50ms", dumped["queue-timeout"])
	})

	t.Run("explicit queue size and timeout are kept", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -data-path :memory: -max-in-flight 64 -max-queued-requests 4 -queue-timeout 250ms", nil)
		require.Equal(t, 0, exitCode, output)

		dumped := parseDumpConfigJSON(t, output)
		assert.Equal(t, float64(64), dumped["max-in-flight"])
		assert.Equal(t, float64(4), dumped["max-queued-requests"])
		assert.Equal(t, "250ms", dumped["queue-timeout"])
	})

	t.Run("explicit zero queue size disables waiting", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -data-path :memory: -max-in-flight 64 -max-queued-requests 0", nil)
		require.Equal(t, 0, exitCode, output)

		dumped := parseDumpConfigJSON(t, output)
		assert.Equal(t, float64(64), dumped["max-in-flight"])
		assert.Equal(t, float64(0), dumped["max-queued-requests"])
	})

	t.Run("negative max-in-flight is rejected", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -max-in-flight -1", nil)
		assert.Equal(t, 1, exitCode, output)
		assert.Contains(t, output, "max-in-flight must not be negative")
	})

	t.Run("invalid queue timeout is rejected", func(t *testing.T) {
		exitCode, output := runMainWithArgs(t, "-dump-config -env development -max-in-flight 64 -queue-timeout soon", nil)
		assert.Equal(t, 1, exitCode, output)
		assert.Contains(t, output, "queue-timeout must be a duration")
	})
}
