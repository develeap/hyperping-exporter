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
		// (5+3)*60 = 480 REST + 450 MCP = 930 > 800: MCP will be held back.
		{"default quota", big, legacyCfg(), 800, "MCP calls will be held back"},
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
