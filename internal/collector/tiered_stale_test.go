// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"errors"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hyperping "github.com/hyperping/hyperping-go"
)

func TestTieredRefresher_ScrapeOKReflectsLatestHotAttempt(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)

	tr.refreshHot(context.Background())
	require.True(t, tr.buildCollectorSnapshot().scrapeOK, "first successful refresh")

	api.monitorsErr = errors.New("api down")
	tr.refreshHot(context.Background())
	snap := tr.buildCollectorSnapshot()
	assert.False(t, snap.scrapeOK, "a failed refresh must surface as scrape_success=0 even though a snapshot is retained")
	assert.Len(t, snap.monitors, 1, "previous snapshot data keeps being served")

	api.monitorsErr = nil
	tr.refreshHot(context.Background())
	assert.True(t, tr.buildCollectorSnapshot().scrapeOK, "recovery restores scrape_success=1")
}

func TestTieredRefresher_ScrapeOKFalseOnHealthcheckFailure(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	api.healthchecksErr = errors.New("hc down")
	tr.refreshHot(context.Background())
	assert.False(t, tr.buildCollectorSnapshot().scrapeOK)
}

func TestTieredRefresher_WarmTotalFailureRetainsSnapshotAndAge(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	prevAt := time.Now().Add(-10 * time.Minute)
	prev := &warmSnapshot{totalAlerts: 5, refreshedAt: prevAt}
	tr.warm.Store(prev)
	tr.warmLastSuccess.Store(prevAt.Unix())

	api.reportsErr = errors.New("reports down")
	api.maintenanceErr = errors.New("maintenance down")
	tr.refreshWarm(context.Background())

	assert.Same(t, prev, tr.warm.Load(), "total warm failure must keep the previous snapshot")
	assert.Equal(t, prevAt.Unix(), tr.warmLastSuccess.Load())
	assert.GreaterOrEqual(t, tr.buildCollectorSnapshot().dataAges["warm"], 590.0,
		"warm data age must keep growing, not reset to 0")
}

func TestTieredRefresher_WarmPartialFailureStillPublishes(t *testing.T) {
	api := &mockAPI{
		monitors:       []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}},
		reportsErr:     errors.New("reports down"),
		maintenanceErr: nil,
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())
	tr.refreshWarm(context.Background())
	assert.NotNil(t, tr.warm.Load(), "one surviving fetch is enough to publish")
}

func TestTieredRefresher_OutageListFailureRetainsPreviousOutages(t *testing.T) {
	api := &mockAPI{
		monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "down"}},
		outages:  []hyperping.Outage{{UUID: "out_1", Monitor: hyperping.MonitorReference{UUID: "mon_1"}}},
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())
	require.Len(t, tr.buildCollectorSnapshot().outageIndex, 1)

	api.outagesErr = errors.New("outages down")
	tr.refreshHot(context.Background())
	assert.Len(t, tr.buildCollectorSnapshot().outageIndex, 1,
		"a failed ListOutages must not clear the active outage set")

	api.outagesErr = nil
	api.outages = nil
	tr.refreshHot(context.Background())
	assert.Empty(t, tr.buildCollectorSnapshot().outageIndex, "a successful empty list clears outages")
}

func allMCPToolsFailing() *mockMCPTransport {
	err := errors.New("mcp down")
	return &mockMCPTransport{errors: map[string]error{
		"list_recent_alerts":        err,
		"get_monitor_response_time": err,
		"get_monitor_mtta":          err,
		"get_monitor_anomalies":     err,
	}}
}

func TestTieredRefresher_WarmTotalFailureWithMCPConfiguredRetainsSnapshotAndAge(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.mcp = hyperping.NewMCPClient(allMCPToolsFailing())
	tr.refreshHot(context.Background())

	prevAt := time.Now().Add(-10 * time.Minute)
	prev := &warmSnapshot{totalAlerts: 5, refreshedAt: prevAt}
	tr.warm.Store(prev)
	tr.warmLastSuccess.Store(prevAt.Unix())

	api.reportsErr = errors.New("reports down")
	api.maintenanceErr = errors.New("maintenance down")
	tr.refreshWarm(context.Background())

	assert.Same(t, prev, tr.warm.Load(), "reports+maintenance+every MCP call failing must keep the previous snapshot")
	assert.GreaterOrEqual(t, tr.buildCollectorSnapshot().dataAges["warm"], 590.0,
		"warm data age must keep growing when MCP is configured but fully down")
}

func TestTieredRefresher_WarmPartialMCPSuccessStillPublishes(t *testing.T) {
	api := &mockAPI{
		monitors:       []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}},
		reportsErr:     errors.New("reports down"),
		maintenanceErr: errors.New("maintenance down"),
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	transport := allMCPToolsFailing()
	delete(transport.errors, "list_recent_alerts")
	transport.results = map[string]any{"list_recent_alerts": map[string]any{"totalAlerts": 7}}
	tr.mcp = hyperping.NewMCPClient(transport)

	prev := &warmSnapshot{refreshedAt: time.Now().Add(-10 * time.Minute)}
	tr.warm.Store(prev)
	tr.refreshWarm(context.Background())

	got := tr.warm.Load()
	require.NotSame(t, prev, got, "a surviving MCP call is enough to publish")
	assert.Equal(t, 7, got.totalAlerts)
}

func TestCollect_TierTTLSeconds(t *testing.T) {
	api := &mockAPI{}
	c := NewCollector(api, nil, 60*time.Second, newTestLogger(), "hyperping",
		WithCacheMode(CacheModeTiered),
		WithTierTTLs(30*time.Second, 30*time.Minute, 2*time.Hour),
		WithTierEnable(true, true, false),
	)
	expected := `
# HELP hyperping_tier_ttl_seconds Effective refresh interval in seconds of each active cache tier (hot, warm, cold). Legacy mode reports a single hot tier equal to --cache-ttl. Used by HyperpingDataStale to derive per-tier staleness thresholds.
# TYPE hyperping_tier_ttl_seconds gauge
hyperping_tier_ttl_seconds{project="default",tier="hot"} 30
hyperping_tier_ttl_seconds{project="default",tier="warm"} 1800
`
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(expected), "hyperping_tier_ttl_seconds"))

	expectedTTL := `
# HELP hyperping_cache_ttl_seconds Cache refresh interval in seconds (value of --cache-ttl in legacy mode, the effective hot TTL in tiered mode).
# TYPE hyperping_cache_ttl_seconds gauge
hyperping_cache_ttl_seconds{project="default"} 30
`
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(expectedTTL), "hyperping_cache_ttl_seconds"))
}

func TestCollect_TierTTLSecondsLegacyMode(t *testing.T) {
	c := NewCollector(&mockAPI{}, nil, 45*time.Second, newTestLogger(), "hyperping")
	expected := `
# HELP hyperping_tier_ttl_seconds Effective refresh interval in seconds of each active cache tier (hot, warm, cold). Legacy mode reports a single hot tier equal to --cache-ttl. Used by HyperpingDataStale to derive per-tier staleness thresholds.
# TYPE hyperping_tier_ttl_seconds gauge
hyperping_tier_ttl_seconds{project="default",tier="hot"} 45
`
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(expected), "hyperping_tier_ttl_seconds"))
}

func TestCollect_ScrapeSuccessZeroOnHotFailureTiered(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	c := NewCollector(api, nil, 60*time.Second, newTestLogger(), "hyperping",
		WithCacheMode(CacheModeTiered))
	c.tiered.refreshHot(context.Background())
	api.monitorsErr = errors.New("api down")
	c.tiered.refreshHot(context.Background())
	expected := `
# HELP hyperping_scrape_success Whether the last API scrape succeeded (1) or failed (0).
# TYPE hyperping_scrape_success gauge
hyperping_scrape_success{project="default"} 0
`
	require.NoError(t, testutil.CollectAndCompare(c, strings.NewReader(expected), "hyperping_scrape_success"))
}

func TestTieredRefresher_NeverSucceededTierAgeCountsFromStart(t *testing.T) {
	tr := newTieredRefresherForTest(&mockAPI{})
	tr.startedAt = time.Now().Add(-10 * time.Minute)
	tr.coldDisabled = true

	ages := tr.buildCollectorSnapshot().dataAges
	assert.GreaterOrEqual(t, ages["hot"], 590.0, "hot never succeeded: age runs from process start")
	assert.GreaterOrEqual(t, ages["warm"], 590.0, "warm never succeeded: age runs from process start")
	assert.NotContains(t, ages, "cold", "a disabled tier must not emit an age series")
}

func TestTieredRefresher_AgeSwitchesToLastSuccessOnceTierSucceeds(t *testing.T) {
	api := &mockAPI{monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "up"}}}
	tr := newTieredRefresherForTest(api)
	tr.startedAt = time.Now().Add(-10 * time.Minute)
	tr.refreshHot(context.Background())
	tr.refreshWarm(context.Background())

	ages := tr.buildCollectorSnapshot().dataAges
	assert.Less(t, ages["hot"], 5.0)
	assert.Less(t, ages["warm"], 5.0)
	assert.GreaterOrEqual(t, ages["cold"], 590.0, "cold has still never succeeded")
}

func TestTieredRefresher_OutageRetentionIsBounded(t *testing.T) {
	api := &mockAPI{
		monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "down"}},
		outages:  []hyperping.Outage{{UUID: "out_1", Monitor: hyperping.MonitorReference{UUID: "mon_1"}}},
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())

	api.outagesErr = errors.New("outages down")
	for i := 0; i < maxOutageRetentionTicks; i++ {
		tr.refreshHot(context.Background())
		snap := tr.buildCollectorSnapshot()
		require.Len(t, snap.outageIndex, 1, "failure %d is within the retention window", i+1)
		require.True(t, snap.scrapeOK)
	}

	tr.refreshHot(context.Background())
	snap := tr.buildCollectorSnapshot()
	assert.Empty(t, snap.outageIndex, "outage state past the retention bound is unknown and must be dropped")
	assert.False(t, snap.scrapeOK, "dropping unknown outage state must surface as scrape_success=0")
	assert.Len(t, snap.monitors, 1, "the rest of the hot snapshot keeps publishing")

	api.outagesErr = nil
	tr.refreshHot(context.Background())
	snap = tr.buildCollectorSnapshot()
	assert.Len(t, snap.outageIndex, 1, "recovery restores the outage set")
	assert.True(t, snap.scrapeOK)
}

func TestTieredRefresher_OutageRetentionResetsOnSuccess(t *testing.T) {
	api := &mockAPI{
		monitors: []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "down"}},
		outages:  []hyperping.Outage{{UUID: "out_1", Monitor: hyperping.MonitorReference{UUID: "mon_1"}}},
	}
	tr := newTieredRefresherForTest(api)
	for round := 0; round < 3; round++ {
		api.outagesErr = nil
		tr.refreshHot(context.Background())
		api.outagesErr = errors.New("outages down")
		for i := 0; i < maxOutageRetentionTicks; i++ {
			tr.refreshHot(context.Background())
		}
		require.Len(t, tr.buildCollectorSnapshot().outageIndex, 1, "round %d: a success in between resets the budget", round)
	}
}

func tieredRateLimitedThenOK(failFirst int32, calls *atomic.Int32) *funcMCPTransport {
	return &funcMCPTransport{call: func(_ context.Context, tool string, _ map[string]any) (any, error) {
		if tool == "get_monitor_response_time" {
			if calls.Add(1) <= failFirst {
				return nil, hyperping.NewRateLimitError(0)
			}
			return map[string]any{"avgResponseTime": 0.25, "monitors": []any{map[string]any{"uuid": "mon_1", "avgResponseTime": 0.25}}}, nil
		}
		return nil, nil
	}}
}

func TestFetchMcpDataForTier_RetriesOn429(t *testing.T) {
	var calls atomic.Int32
	tr := newTieredRefresherForTest(&mockAPI{})
	tr.mcp = hyperping.NewMCPClient(tieredRateLimitedThenOK(2, &calls))
	tr.mcpBackoffBase = time.Millisecond

	res, err := tr.fetchMcpDataForTier(context.Background(), []hyperping.Monitor{{UUID: "mon_1"}}, "warm")
	require.NoError(t, err)
	assert.Equal(t, int32(3), calls.Load())
	assert.InDelta(t, 0.25, res.responseTime["mon_1"], 1e-9)
	assert.False(t, res.partial)
}

func TestFetchMcpDataForTier_429BackoffIsBounded(t *testing.T) {
	var calls atomic.Int32
	tr := newTieredRefresherForTest(&mockAPI{})
	tr.mcp = hyperping.NewMCPClient(tieredRateLimitedThenOK(1<<30, &calls))
	tr.mcpBackoffBase = time.Millisecond

	res, err := tr.fetchMcpDataForTier(context.Background(), []hyperping.Monitor{{UUID: "mon_1"}}, "warm")
	require.NoError(t, err)
	assert.Equal(t, int32(mcpMaxAttempts), calls.Load(), "retries must stop after the attempt cap")
	assert.NotContains(t, res.responseTime, "mon_1")
	assert.True(t, res.partial)
}

func TestFetchMcpDataForTier_429BackoffAbortsOnContext(t *testing.T) {
	var calls atomic.Int32
	tr := newTieredRefresherForTest(&mockAPI{})
	tr.mcp = hyperping.NewMCPClient(tieredRateLimitedThenOK(1<<30, &calls))
	tr.mcpBackoffBase = time.Hour // would hang if the sleep ignored ctx

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := tr.fetchMcpDataForTier(ctx, []hyperping.Monitor{{UUID: "mon_1"}}, "warm")
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 3*time.Second)
}

// A failed ListMaintenance keeps the previous maintenance windows for a few
// ticks, like outages: an empty list would set in_maintenance=0 for every
// monitor and let HyperpingMonitorDown page for monitors under maintenance.
// Past the bound the state is unknown: dropped, and scrape_success=0.
func TestTieredRefresher_MaintenanceRetentionIsBounded(t *testing.T) {
	api := &mockAPI{
		monitors:           []hyperping.Monitor{{UUID: "mon_1", Name: "Web", Status: "down"}},
		maintenanceWindows: []hyperping.Maintenance{{UUID: "mw_1", Status: "ongoing", Monitors: []string{"mon_1"}}},
	}
	tr := newTieredRefresherForTest(api)
	tr.refreshHot(context.Background())
	require.True(t, tr.buildCollectorSnapshot().maintenanceIndex["mon_1"])

	api.maintenanceErr = errors.New("maintenance down")
	for i := 0; i < maxOutageRetentionTicks; i++ {
		tr.refreshHot(context.Background())
		snap := tr.buildCollectorSnapshot()
		require.True(t, snap.maintenanceIndex["mon_1"], "failure %d is within the retention window", i+1)
		require.True(t, snap.scrapeOK)
	}

	tr.refreshHot(context.Background())
	snap := tr.buildCollectorSnapshot()
	assert.False(t, snap.maintenanceIndex["mon_1"], "maintenance state past the retention bound is dropped")
	assert.False(t, snap.scrapeOK, "dropping unknown maintenance state surfaces as scrape_success=0")

	api.maintenanceErr = nil
	tr.refreshHot(context.Background())
	snap = tr.buildCollectorSnapshot()
	assert.True(t, snap.maintenanceIndex["mon_1"], "recovery restores the windows")
	assert.True(t, snap.scrapeOK)
}
