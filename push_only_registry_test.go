// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package main

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pushOnlyCfg() config {
	bFalse := false
	return config{
		namespace: "hyperping",
		cacheMode: "tiered",
		hotTTL:    60_000_000_000,
		warmTTL:   300_000_000_000,
		coldTTL:   900_000_000_000,
		projects: []projectConfig{
			{ID: "p1", APIKey: "a"},
			{ID: "p2", APIKey: "b", Cache: &projectCacheOverride{WarmEnabled: &bFalse}},
		},
	}
}

func familyNames(t *testing.T, reg *prometheus.Registry) map[string]int {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	out := map[string]int{}
	for _, mf := range mfs {
		out[mf.GetName()] = len(mf.GetMetric())
	}
	return out
}

// Push-only registry carries every internal series that /metrics has, except
// the Collector snapshot families (already bridged as OTLP gauges) and
// process/go runtime metrics.
func TestBuildPushRegistry_ExposesInternalSeriesOnly(t *testing.T) {
	cfg := pushOnlyCfg()
	reg, _, err := buildPushRegistry(cfg, newDiscardLogger())
	require.NoError(t, err)

	got := familyNames(t, reg)
	assert.Equal(t, 1, got["hyperping_build_info"])
	assert.Equal(t, 2, got["hyperping_project_ready"])
	assert.Equal(t, 1, got["hyperping_exporter_tier_disabled"])
	assert.Contains(t, got, "hyperping_mcp_initialize_total")
	assert.Contains(t, got, "hyperping_mcp_session_lost_total")
	assert.Contains(t, got, "hyperping_mcp_partial_refresh_total")

	for name := range got {
		assert.NotContains(t, name, "process_")
		assert.NotContains(t, name, "go_")
		assert.NotEqual(t, "hyperping_monitor_up", name, "snapshot family must not be in push registry")
		assert.NotEqual(t, "hyperping_scrape_success", name)
	}
}

// Normal mode: each internal series is registered exactly once.
func TestNormalRegistry_InternalSeriesOnce(t *testing.T) {
	cfg := pushOnlyCfg()
	reg := newBaseRegistry(cfg.namespace)
	collectors, err := buildCollectors(cfg, reg, newDiscardLogger())
	require.NoError(t, err)
	for _, c := range collectors {
		reg.MustRegister(c)
	}
	registerProjectReadyGauge(reg, cfg.namespace, collectors)
	registerTierDisabledMetric(reg, cfg)

	got := familyNames(t, reg)
	assert.Equal(t, 1, got["hyperping_build_info"])
	assert.Equal(t, 2, got["hyperping_project_ready"])
	assert.Equal(t, 1, got["hyperping_exporter_tier_disabled"])
	assert.Contains(t, got, "process_cpu_seconds_total")
}
