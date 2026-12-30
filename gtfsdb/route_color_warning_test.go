package gtfsdb

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDroppedRouteColorsLogReportsCountAndExamples covers the warning the import
// emits once it commits: the number of values dropped, and a bounded set of the
// routes they came from.
func TestDroppedRouteColorsLogReportsCountAndExamples(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var dropped droppedRouteColors
	require.NotPanics(t, func() { dropped.log(logger) }, "nothing dropped logs nothing")
	require.Empty(t, buf.String())

	for i := 0; i < droppedRouteColorExamples+2; i++ {
		dropped.add("ROUTE_"+string(rune('A'+i)), "route_color", "#E31837")
	}
	dropped.log(logger)

	out := buf.String()
	require.Contains(t, out, "values=7")
	require.Contains(t, out, "examples_shown=5")
	require.Contains(t, out, "ROUTE_A route_color=")
	require.Contains(t, out, "#E31837")
	require.NotContains(t, out, "ROUTE_F", "examples are capped at five routes")
	require.NotContains(t, out, "ROUTE_G", "examples are capped at five routes")
	require.True(t, strings.HasPrefix(out, "time="), "the warning goes through the logger, not the buffer directly")
}

// TestDroppedRouteColorsLogTruncatesExamples covers a feed with a long route ID
// or color: each example is cut, so the warning stays one readable line.
func TestDroppedRouteColorsLogTruncatesExamples(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	longID := strings.Repeat("R", 200)
	longValue := strings.Repeat("\u00e9", 40) + "#E31837"
	var dropped droppedRouteColors
	dropped.add(longID, "route_color", longValue)
	dropped.log(logger)

	out := buf.String()
	require.Contains(t, out, "values=1")
	require.NotContains(t, out, longID, "the route ID is truncated")
	require.NotContains(t, out, strings.Repeat("\u00e9", 25), "the value is truncated")
	require.Contains(t, out, "...", "truncation is visible in the example")
}
