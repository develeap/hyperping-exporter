package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func intp(v int) *int { return &v }

// Legacy mode refreshes everything every --cache-ttl: 5 REST list calls plus
// one report call per period, on top of the MCP calls (which also count
// toward Hyperping's REST quota, 800/h by default). Warn at startup when a
// project's estimate can exceed that default quota.
func TestLogLegacyRESTQuota(t *testing.T) {
	cfg := config{
		cacheMode:         "legacy",
		cacheTTL:          60 * time.Second,
		mcpCallsPerMinute: 50,
		mcpCallsPerHour:   450,
		projects: []projectConfig{
			// (5+3)*60 = 480 REST + 450 MCP = 930 > 800: warn.
			{ID: "big", Periods: []string{"24h", "7d", "30d"}},
			// (5+1)*60 = 360 REST + 300 MCP = 660: no warning.
			{ID: "small", Periods: []string{"24h"}, MCPCallsPerHour: intp(300)},
			// Hourly limit off: Hyperping's own 600 applies, 360+600 > 800.
			{ID: "unlimited", Periods: []string{"24h"}, MCPCallsPerHour: intp(0)},
		},
	}
	var buf strings.Builder
	logLegacyRESTQuota(cfg, jsonLoggerTo(&buf))
	out := strings.TrimSpace(buf.String())
	lines := strings.Split(out, "\n")
	if out == "" {
		lines = nil
	}
	assert.Len(t, lines, 2, "got %q", out)
	assert.Contains(t, out, `"project":"big"`)
	assert.Contains(t, out, `"project":"unlimited"`)
	assert.NotContains(t, out, `"project":"small"`)
	for _, l := range lines {
		assert.Contains(t, l, `"level":"WARN"`)
		assert.Contains(t, l, "cache-mode=tiered")
	}
	assert.Contains(t, lines[0], `"rest_calls_per_hour":480`)
	assert.Contains(t, lines[0], `"mcp_calls_per_hour":450`)
}

func TestLogLegacyRESTQuota_QuietWhenNotAtRisk(t *testing.T) {
	for name, cfg := range map[string]config{
		"tiered mode": {cacheMode: "tiered", cacheTTL: 60 * time.Second, mcpCallsPerHour: 450,
			projects: []projectConfig{{ID: "a", Periods: []string{"24h", "7d", "30d"}}}},
		"longer cache-ttl": {cacheMode: "legacy", cacheTTL: 5 * time.Minute, mcpCallsPerHour: 450,
			projects: []projectConfig{{ID: "a", Periods: []string{"24h", "7d", "30d"}}}},
	} {
		var buf strings.Builder
		logLegacyRESTQuota(cfg, jsonLoggerTo(&buf))
		assert.Empty(t, buf.String(), name)
	}
}
