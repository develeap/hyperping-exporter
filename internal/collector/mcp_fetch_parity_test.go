// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

// Characterisation tests for the two MCP fetch paths:
//
//	Collector.fetchMcpData            (legacy, non-tiered mode)
//	tieredRefresher.fetchMcpDataForTier (WARM tier)
//
// The two functions look alike but differ in observable behaviour, so they
// were deliberately NOT merged into one shared implementation (a merge would
// need a hook per difference and could not stay strictly behaviour
// preserving). The first group of tests pins the behaviour both paths share.
// The second group pins the known divergences. A divergence test documents
// current behaviour; it does not endorse it.

package collector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hyperping "github.com/hyperping/hyperping-go"
)

const parityUUID = "mon_1"

// Seed values placed in the stale cache of each path before a fetch.
const (
	seedRT     = 9.0
	seedMtta   = 8.0
	seedCount  = 3
	seedScore  = 0.5
	seedAlerts = 11
)

// parityOK is a scripted MCP transport where every tool succeeds. The MTTA
// reply carries a matching per-monitor entry whose value equals the aggregate,
// so both paths agree on it.
func parityOK(_ context.Context, tool string, _ map[string]any) (any, error) {
	switch tool {
	case "list_recent_alerts":
		return map[string]any{"totalAlerts": 5}, nil
	case "get_monitor_response_time":
		// Legacy reads the aggregate (one uuid per call); tiered batches
		// uuids and reads the per-monitor entry. Both carry 0.25.
		return map[string]any{"avgResponseTime": 0.25, "monitors": []any{map[string]any{"uuid": parityUUID, "avgResponseTime": 0.25}}}, nil
	case "get_monitor_mtta":
		return map[string]any{
			"mtta":     42.0,
			"monitors": []any{map[string]any{"uuid": parityUUID, "mtta": 42.0}},
		}, nil
	case "get_monitor_anomalies":
		return map[string]any{"anomalies": []any{
			map[string]any{"score": 0.4}, map[string]any{"score": 0.9},
		}}, nil
	}
	return nil, nil
}

// failTools wraps parityOK, failing the named tools with a plain error.
func failTools(tools ...string) func(context.Context, string, map[string]any) (any, error) {
	failing := map[string]bool{}
	for _, tl := range tools {
		failing[tl] = true
	}
	return func(ctx context.Context, tool string, args map[string]any) (any, error) {
		if failing[tool] {
			return nil, errors.New("boom")
		}
		return parityOK(ctx, tool, args)
	}
}

var allMcpTools = []string{"list_recent_alerts", "get_monitor_response_time", "get_monitor_mtta", "get_monitor_anomalies"}

// fetchPath runs one fetch against a path with stale values seeded.
type fetchPath struct {
	name string
	run  func(t *testing.T, ctx context.Context, call func(context.Context, string, map[string]any) (any, error)) (mcpData, *MCPMetrics)
}

func parityPaths() []fetchPath {
	mon := []hyperping.Monitor{{UUID: parityUUID}}
	return []fetchPath{
		{"legacy", func(t *testing.T, ctx context.Context, call func(context.Context, string, map[string]any) (any, error)) (mcpData, *MCPMetrics) {
			m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
			c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: call}), time.Minute, newTestLogger(), "hyperping", WithMCPMetrics(m))
			c.mcpBackoffBase = time.Millisecond
			c.mu.Lock()
			c.responseTimeIndex[parityUUID] = seedRT
			c.mttaIndex[parityUUID] = seedMtta
			c.anomalyCountIndex[parityUUID] = seedCount
			c.anomalyScoreIndex[parityUUID] = seedScore
			c.totalAlerts = seedAlerts
			c.mu.Unlock()
			res, err := c.fetchMcpData(ctx, mon)
			require.NoError(t, err)
			return res, m
		}},
		{"tiered", func(t *testing.T, ctx context.Context, call func(context.Context, string, map[string]any) (any, error)) (mcpData, *MCPMetrics) {
			m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
			tr := newTieredRefresherForTest(&mockAPI{})
			tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: call})
			tr.mcpMetrics = m
			tr.mcpBackoffBase = time.Millisecond
			tr.warm.Store(&warmSnapshot{
				responseTime: map[string]float64{parityUUID: seedRT},
				mtta:         map[string]float64{parityUUID: seedMtta},
				anomalyCount: map[string]int{parityUUID: seedCount},
				anomalyScore: map[string]float64{parityUUID: seedScore},
				totalAlerts:  seedAlerts,
			})
			res, err := tr.fetchMcpDataForTier(ctx, mon, "warm")
			require.NoError(t, err)
			return res, m
		}},
	}
}

func partialCount(m *MCPMetrics) float64 { return testutil.ToFloat64(m.PartialRefreshTotal) }

// --- shared behaviour: both paths must agree ---

func TestMcpFetchParity_FullSuccess(t *testing.T) {
	for _, p := range parityPaths() {
		t.Run(p.name, func(t *testing.T) {
			res, m := p.run(t, context.Background(), parityOK)
			assert.InDelta(t, 0.25, res.responseTime[parityUUID], 1e-9)
			assert.InDelta(t, 42.0, res.mtta[parityUUID], 1e-9)
			assert.Equal(t, 2, res.anomalyCount[parityUUID])
			assert.InDelta(t, 0.9, res.anomalyScore[parityUUID], 1e-9)
			assert.Equal(t, 5, res.totalAlerts)
			assert.False(t, res.partial)
			assert.Equal(t, 0.0, partialCount(m))
		})
	}
}

func TestMcpFetchParity_PartialFailureKeepsStaleSeed(t *testing.T) {
	for _, p := range parityPaths() {
		t.Run(p.name, func(t *testing.T) {
			res, m := p.run(t, context.Background(), failTools("get_monitor_anomalies"))
			// Succeeded calls are refreshed, the failed one keeps its seed.
			assert.InDelta(t, 0.25, res.responseTime[parityUUID], 1e-9)
			assert.InDelta(t, 42.0, res.mtta[parityUUID], 1e-9)
			assert.Equal(t, 5, res.totalAlerts)
			assert.Equal(t, seedCount, res.anomalyCount[parityUUID])
			assert.InDelta(t, seedScore, res.anomalyScore[parityUUID], 1e-9)
			assert.True(t, res.partial)
			assert.Equal(t, 1.0, partialCount(m), "one partial refresh counts once, however many calls failed")
		})
	}
}

func TestMcpFetchParity_TotalFailureKeepsAllSeeds(t *testing.T) {
	for _, p := range parityPaths() {
		t.Run(p.name, func(t *testing.T) {
			res, m := p.run(t, context.Background(), failTools(allMcpTools...))
			assert.InDelta(t, seedRT, res.responseTime[parityUUID], 1e-9)
			assert.InDelta(t, seedMtta, res.mtta[parityUUID], 1e-9)
			assert.Equal(t, seedCount, res.anomalyCount[parityUUID])
			assert.InDelta(t, seedScore, res.anomalyScore[parityUUID], 1e-9)
			assert.Equal(t, seedAlerts, res.totalAlerts)
			assert.True(t, res.partial)
			assert.Equal(t, 0, res.succeeded)
			assert.Equal(t, 1.0, partialCount(m))
		})
	}
}

func TestMcpFetchParity_PlainCancelIsNotPartial(t *testing.T) {
	for _, p := range parityPaths() {
		t.Run(p.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			defer cancel()

			start := time.Now()
			res, m := p.run(t, ctx, hangUntilDone)
			assert.Less(t, time.Since(start), 3*time.Second, "cancel must abort the fetch promptly")
			assert.InDelta(t, seedRT, res.responseTime[parityUUID], 1e-9, "stale seed survives an abandoned fetch")
			assert.False(t, res.partial, "an abandoned refresh is not a partial one")
			assert.Equal(t, 0.0, partialCount(m))
		})
	}
}

// --- known divergences: pinned, not endorsed ---

// Legacy writes the project-wide aggregate report.Mtta into the per-monitor
// map whenever a report came back. Tiered (v1.8.2 fix) only records a value
// when report.Monitors has an entry for the queried uuid. For an aggregate-only
// reply the legacy path therefore leaks the aggregate as a per-monitor value.
// Follow-up: align legacy with tiered (behaviour change, out of scope here).
func TestMcpFetchDivergence_MttaAggregateVsPerUUID(t *testing.T) {
	aggregateOnly := func(ctx context.Context, tool string, args map[string]any) (any, error) {
		if tool == "get_monitor_mtta" {
			return map[string]any{"mtta": 77.0, "monitors": []any{}}, nil
		}
		return parityOK(ctx, tool, args)
	}
	paths := parityPaths()
	legacy, _ := paths[0].run(t, context.Background(), aggregateOnly)
	tiered, _ := paths[1].run(t, context.Background(), aggregateOnly)

	assert.InDelta(t, 77.0, legacy.mtta[parityUUID], 1e-9, "legacy leaks the aggregate")
	assert.InDelta(t, seedMtta, tiered.mtta[parityUUID], 1e-9, "tiered ignores the aggregate and keeps the seed")
	assert.False(t, legacy.partial)
	assert.False(t, tiered.partial)
}

// Only the tiered path counts successful calls (the warm guard reads it).
func TestMcpFetchDivergence_SucceededCount(t *testing.T) {
	paths := parityPaths()
	legacy, _ := paths[0].run(t, context.Background(), parityOK)
	tiered, _ := paths[1].run(t, context.Background(), parityOK)
	assert.Equal(t, 0, legacy.succeeded, "legacy never sets succeeded")
	assert.Equal(t, 4, tiered.succeeded, "alerts + response time + mtta + anomalies")
}

// A fetch that hits its deadline is partial in legacy only; tiered counts
// only failed calls, and calls aborted by the context are not failures.
func TestMcpFetchDivergence_DeadlineExceededPartial(t *testing.T) {
	paths := parityPaths()
	run := func(p fetchPath) (mcpData, *MCPMetrics) {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		return p.run(t, ctx, hangUntilDone)
	}
	legacy, lm := run(paths[0])
	tiered, tm := run(paths[1])
	assert.True(t, legacy.partial)
	assert.Equal(t, 1.0, partialCount(lm))
	assert.False(t, tiered.partial)
	assert.Equal(t, 0.0, partialCount(tm))
}

// Legacy seeds from the Collector cache indexes; tiered seeds only from the
// WARM snapshot and ignores the legacy indexes entirely.
func TestMcpFetchDivergence_SeedSource(t *testing.T) {
	mon := []hyperping.Monitor{{UUID: parityUUID}}
	failAll := failTools(allMcpTools...)

	tr := newTieredRefresherForTest(&mockAPI{})
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: failAll})
	tr.mcpBackoffBase = time.Millisecond
	res, err := tr.fetchMcpDataForTier(context.Background(), mon, "warm")
	require.NoError(t, err)
	assert.Empty(t, res.responseTime, "no warm snapshot means nothing to retain")
	assert.Equal(t, 0, res.totalAlerts)

	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: failAll}), time.Minute, newTestLogger(), "hyperping")
	c.mcpBackoffBase = time.Millisecond
	c.mu.Lock()
	c.responseTimeIndex[parityUUID] = seedRT
	c.mu.Unlock()
	lres, err := c.fetchMcpData(context.Background(), mon)
	require.NoError(t, err)
	assert.InDelta(t, seedRT, lres.responseTime[parityUUID], 1e-9, "legacy retains from the cache index")
}

// Without an MCP client legacy returns the zero struct (nil maps), tiered
// returns empty non-nil maps.
func TestMcpFetchDivergence_NilMCPShape(t *testing.T) {
	c := NewCollector(legacyTestAPI(), nil, time.Minute, newTestLogger(), "hyperping")
	lres, err := c.fetchMcpData(context.Background(), nil)
	require.NoError(t, err)
	assert.Nil(t, lres.responseTime)

	tr := newTieredRefresherForTest(&mockAPI{})
	tres, err := tr.fetchMcpDataForTier(context.Background(), nil, "warm")
	require.NoError(t, err)
	assert.NotNil(t, tres.responseTime)
	assert.Empty(t, tres.responseTime)
}
