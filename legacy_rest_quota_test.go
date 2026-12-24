package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func intp(v int) *int { return &v }

func legacyCfg() config {
	return config{cacheMode: "legacy", cacheTTL: 60 * time.Second, mcpCallsPerMinute: 50, mcpCallsPerHour: 450}
}

// Legacy mode refreshes everything every --cache-ttl: 5 REST list calls plus
// one report call per period, and MCP calls count toward the same quota.
// The warning compares that with the project's real quota, read from the
// first response's `ratelimit` header, so a raised quota gives no warning.
func TestLogLegacyQuota(t *testing.T) {
	big := projectConfig{ID: "big", Periods: []string{"24h", "7d", "30d"}}
	cases := []struct {
		name  string
		p     projectConfig
		cfg   config
		limit int
		want  string // "" = no output
	}{
		// Default install: 480 REST, and legacy's realized MCP is 1 monitor
		// (3 calls) per 60s refresh = 180/h, not the 450 ceiling: 660 fits.
		{"default install", big, legacyCfg(), 800, ""},
		// A big hourly budget: legacy spends up to Hyperping's 600 MCP
		// calls an hour, and 480 + 600 > 800.
		{"big mcp budget", big, func() config { c := legacyCfg(); c.mcpCallsPerHour = 2000; return c }(), 800, "MCP calls will be held back"},
		// Same project on a 2000/h quota: fine.
		{"raised quota", big, legacyCfg(), 2000, ""},
		// 360 REST + 300 MCP = 660 <= 800.
		{"fits", projectConfig{ID: "s", Periods: []string{"24h"}, MCPCallsPerHour: intp(300)}, legacyCfg(), 800, ""},
		// Hourly limit off: Hyperping's own 600 applies, 360+600 > 800.
		{"unlimited mcp", projectConfig{ID: "u", Periods: []string{"24h"}, MCPCallsPerHour: intp(0)}, legacyCfg(), 800, "MCP calls will be held back"},
		// 10s cache-ttl: (5+3)*360 = 2880 REST alone > 2000.
		{"rest alone over", big, func() config { c := legacyCfg(); c.cacheTTL = 10 * time.Second; return c }(), 2000, "REST calls alone exceed"},
		{"tiered mode", big, func() config { c := legacyCfg(); c.cacheMode = "tiered"; return c }(), 800, ""},
	}
	for _, tc := range cases {
		var buf strings.Builder
		logLegacyQuota(tc.p, tc.cfg, tc.limit, jsonLoggerTo(&buf))
		out := buf.String()
		if tc.want == "" {
			assert.Empty(t, out, tc.name)
			continue
		}
		assert.Contains(t, out, tc.want, tc.name)
		assert.Contains(t, out, `"level":"WARN"`, tc.name)
		assert.Contains(t, out, `"project":"`+tc.p.ID+`"`, tc.name)
		assert.Contains(t, out, "cache-mode=tiered", tc.name)
	}
}

// With a very short --cache-ttl a legacy refresh's budget share is too
// small for even one monitor's 3 MCP calls: say so instead of silently
// emitting no per-monitor MCP data.
func TestLogLegacyMCPCoverage(t *testing.T) {
	short := legacyCfg()
	short.cacheTTL = 30 * time.Second
	short.projects = []projectConfig{{ID: "a"}, {ID: "b", MCPCallsPerHour: intp(2000)}}
	var buf strings.Builder
	logLegacyMCPCoverage(short, jsonLoggerTo(&buf))
	out := buf.String()
	assert.Contains(t, out, `"project":"a"`)
	assert.NotContains(t, out, `"project":"b"`, "a bigger budget covers a monitor per refresh")
	assert.Contains(t, out, "no per-monitor MCP")

	for name, cfg := range map[string]config{
		"default 60s": func() config { c := legacyCfg(); c.projects = []projectConfig{{ID: "a"}}; return c }(),
		"tiered":      func() config { c := short; c.cacheMode = "tiered"; return c }(),
		"unpaced": func() config {
			c := short
			c.mcpCallsPerMinute, c.mcpCallsPerHour = 0, 0
			c.projects = []projectConfig{{ID: "a"}}
			return c
		}(),
	} {
		buf.Reset()
		logLegacyMCPCoverage(cfg, jsonLoggerTo(&buf))
		assert.Empty(t, buf.String(), name)
	}
}
