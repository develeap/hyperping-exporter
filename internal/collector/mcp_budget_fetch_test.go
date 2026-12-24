// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hyperping "github.com/hyperping/hyperping-go"
)

// recordingMCP answers like the Hyperping MCP server for the warm-tier tools:
// list tools return one entry per requested uuid. It records every call.
type recordingMCP struct {
	mu        sync.Mutex
	calls     []string              // tool names, in call order
	uuidsArg  map[string][][]string // tool -> monitor_uuids of each call
	anomalyOf []string              // uuid of each get_monitor_anomalies call
	failAt    map[int]error         // global call index (0-based) -> error
	latency   time.Duration         // per-call delay, like a real server
}

func newRecordingMCP() *recordingMCP {
	return &recordingMCP{uuidsArg: map[string][][]string{}, failAt: map[int]error{}}
}

func (r *recordingMCP) count(tool string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c == tool {
			n++
		}
	}
	return n
}

func (r *recordingMCP) call(_ context.Context, tool string, args map[string]any) (any, error) {
	r.mu.Lock()
	idx := len(r.calls)
	r.calls = append(r.calls, tool)
	var uuids []string
	if u, ok := args["monitor_uuids"].([]string); ok {
		uuids = u
		r.uuidsArg[tool] = append(r.uuidsArg[tool], u)
	}
	if tool == "get_monitor_anomalies" {
		r.anomalyOf = append(r.anomalyOf, args["uuid"].(string))
	}
	err := r.failAt[idx]
	r.mu.Unlock()
	time.Sleep(r.latency)
	if err != nil {
		return nil, err
	}
	switch tool {
	case "list_recent_alerts":
		return map[string]any{"totalAlerts": 2}, nil
	case "get_monitor_response_time":
		entries := make([]any, 0, len(uuids))
		for _, u := range uuids {
			entries = append(entries, map[string]any{"uuid": u, "avgResponseTime": 0.5})
		}
		// The aggregate differs from every per-monitor value, so a test
		// can tell which one was read.
		return map[string]any{"avgResponseTime": 9.9, "monitors": entries}, nil
	case "get_monitor_mtta":
		entries := make([]any, 0, len(uuids))
		for _, u := range uuids {
			entries = append(entries, map[string]any{"uuid": u, "mtta": 30.0})
		}
		return map[string]any{"mtta": 99.0, "monitors": entries}, nil
	case "get_monitor_anomalies":
		return map[string]any{"anomalies": []any{map[string]any{"score": 0.7}}}, nil
	}
	return nil, nil
}

func monitorsN(n int) []hyperping.Monitor {
	out := make([]hyperping.Monitor, n)
	for i := range out {
		out[i] = hyperping.Monitor{UUID: fmt.Sprintf("mon_%03d", i)}
	}
	return out
}

func budgetedRefresher(t *testing.T, rec *recordingMCP, budget *MCPBudget, warmTTL time.Duration) (*tieredRefresher, *MCPMetrics) {
	t.Helper()
	m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
	tr := newTieredRefresherForTest(&mockAPI{})
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: rec.call})
	tr.mcpMetrics = m
	tr.mcpBackoffBase = time.Millisecond
	tr.mcpBudget = budget
	tr.warmTTL = warmTTL
	return tr, m
}

func notRefreshed(m *MCPMetrics, tier, metric string) float64 {
	return testutil.ToFloat64(m.MonitorsNotRefreshed.WithLabelValues(tier, metric))
}

// Response time and MTTA are fetched with one list call for the project
// (batches only above mcpUUIDBatchSize) instead of one call per monitor, and each monitor's own entry is used, not the
// aggregate.
func TestWarmMCP_BatchesResponseTimeAndMtta(t *testing.T) {
	rec := newRecordingMCP()
	tr, m := budgetedRefresher(t, rec, nil, 5*time.Minute)
	mons := monitorsN(68)

	res, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
	require.NoError(t, err)

	assert.Equal(t, 1, rec.count("get_monitor_response_time"), "the whole project in one call, as the tool asks")
	assert.Equal(t, 1, rec.count("get_monitor_mtta"))
	assert.Len(t, rec.uuidsArg["get_monitor_response_time"][0], 68)
	assert.Equal(t, 68, rec.count("get_monitor_anomalies"), "no budget: every monitor")
	require.Len(t, res.responseTime, 68)
	assert.InDelta(t, 0.5, res.responseTime["mon_067"], 1e-9, "per-monitor entry, not the 9.9 aggregate")
	assert.InDelta(t, 30.0, res.mtta["mon_000"], 1e-9)
	assert.Len(t, res.anomalyScore, 68)
	assert.False(t, res.partial)
	assert.Equal(t, 0.0, notRefreshed(m, "warm", "anomalies"))
}

// A monitor missing from the list reply keeps its previous value instead of
// being set to the aggregate or to 0.
func TestWarmMCP_MonitorMissingFromBatchKeepsStaleValue(t *testing.T) {
	tr, _ := budgetedRefresher(t, newRecordingMCP(), nil, 5*time.Minute)
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: func(_ context.Context, tool string, _ map[string]any) (any, error) {
		if tool == "get_monitor_response_time" {
			return map[string]any{"avgResponseTime": 9.9, "monitors": []any{map[string]any{"uuid": "mon_000", "avgResponseTime": 0.5}}}, nil
		}
		return nil, nil
	}})
	tr.warm.Store(&warmSnapshot{responseTime: map[string]float64{"mon_001": 7.0}})

	res, err := tr.fetchMcpDataForTier(context.Background(), monitorsN(2), "warm")
	require.NoError(t, err)
	assert.InDelta(t, 0.5, res.responseTime["mon_000"], 1e-9)
	assert.InDelta(t, 7.0, res.responseTime["mon_001"], 1e-9)
}

// With a budget, a cycle spends at most its share: the batched calls first,
// then per-monitor anomaly calls for as many monitors as fit. The next cycle
// continues where the previous one stopped, so every monitor is refreshed in
// turn. Skipped monitors are counted.
func TestWarmMCP_BudgetShareAndRotation(t *testing.T) {
	rec := newRecordingMCP()
	// 3600/h never binds the hour window; 0.9*3600*20s/1h = 18 calls/cycle.
	budget := NewMCPBudget(1000, 3600)
	tr, m := budgetedRefresher(t, rec, budget, 20*time.Second)
	mons := monitorsN(30)
	require.Equal(t, 18, budget.CycleShare(20*time.Second))

	_, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
	require.NoError(t, err)
	// alerts + 1 response-time batch + 1 MTTA batch = 3, leaving 15 anomaly calls.
	assert.Equal(t, 15, rec.count("get_monitor_anomalies"))
	assert.Equal(t, 15.0, notRefreshed(m, "warm", "anomalies"))
	assert.Equal(t, 0.0, notRefreshed(m, "warm", "response_time"))
	assert.Equal(t, 0.0, notRefreshed(m, "warm", "mtta"))
	first := append([]string(nil), rec.anomalyOf...)

	_, err = tr.fetchMcpDataForTier(context.Background(), mons, "warm")
	require.NoError(t, err)
	second := rec.anomalyOf[len(first):]
	require.Len(t, second, 15)
	seen := map[string]bool{}
	for _, u := range append(first, second...) {
		seen[u] = true
	}
	assert.Len(t, seen, 30, "two cycles cover all 30 monitors once")
}

// A rate-limit reply ends the cycle's MCP calls: no retry, no further calls,
// stale values kept, the budget paused.
func TestWarmMCP_RateLimitStopsTheCycle(t *testing.T) {
	rec := newRecordingMCP()
	rl := errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call" (60/60 per minute)`)
	// Calls 0-2 are alerts and the two batches (order between them is not
	// fixed); fail the 2nd anomaly call.
	rec.failAt[4] = rl
	rec.latency = 20 * time.Millisecond
	budget, clk := newFakeBudget(1000, 100000)
	fetchStart := clk.Now()
	tr, m := budgetedRefresher(t, rec, budget, time.Hour)
	tr.warm.Store(&warmSnapshot{anomalyScore: map[string]float64{"mon_039": 0.3}})

	// 40 monitors, 10 workers: the stop must leave most monitors uncalled.
	res, err := tr.fetchMcpDataForTier(context.Background(), monitorsN(40), "warm")
	require.NoError(t, err)

	// Calls already running when the reply arrives may finish, and a worker
	// finishing at the same moment may start one more; nothing after that.
	assert.LessOrEqual(t, rec.count("get_monitor_anomalies"), 2+2*mcpAnomalyWorkers)
	assert.True(t, res.partial)
	assert.InDelta(t, 0.3, res.anomalyScore["mon_039"], 1e-9, "stale value kept")
	assert.Greater(t, notRefreshed(m, "warm", "anomalies"), 0.0)
	assert.Greater(t, testutil.ToFloat64(m.CallsDeferredTotal), 0.0)

	// The budget is paused for a minute after the rate-limit reply.
	budget.mu.Lock()
	pausedFor := budget.pausedUntil.Sub(fetchStart)
	budget.mu.Unlock()
	assert.GreaterOrEqual(t, pausedFor, 59*time.Second)
}

// Legacy mode: the budget caps per-monitor calls per refresh and rotates the
// monitors, and a rate-limit reply is not retried.
func TestLegacyMCP_BudgetShareAndRotation(t *testing.T) {
	rec := newRecordingMCP()
	m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
	budget := NewMCPBudget(1000, 3600)
	// 0.9*3600*20s/1h = 18 calls: alerts + 5 monitors x 3 calls = 16.
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: rec.call}), 20*time.Second,
		newTestLogger(), "hyperping", WithMCPMetrics(m), WithMCPBudget(budget))
	mons := monitorsN(10)

	_, err := c.fetchMcpData(context.Background(), mons)
	require.NoError(t, err)
	assert.Equal(t, 5, rec.count("get_monitor_anomalies"))
	assert.Equal(t, 5, rec.count("get_monitor_response_time"))
	assert.Equal(t, 5.0, notRefreshed(m, "legacy", "anomalies"))
	first := append([]string(nil), rec.anomalyOf...)

	_, err = c.fetchMcpData(context.Background(), mons)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, u := range rec.anomalyOf {
		seen[u] = true
	}
	assert.Len(t, first, 5)
	assert.Len(t, seen, 10, "the second refresh covers the other five monitors")
}

func TestLegacyMCP_RateLimitIsNotRetriedWithBudget(t *testing.T) {
	var calls int
	var mu sync.Mutex
	call := func(_ context.Context, _ string, _ map[string]any) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil, errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
	}
	budget, _ := newFakeBudget(1000, 100000)
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: call}), time.Hour,
		newTestLogger(), "hyperping", WithMCPBudget(budget))
	c.mcpBackoffBase = time.Millisecond

	_, err := c.fetchMcpData(context.Background(), []hyperping.Monitor{})
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "list_recent_alerts rate-limited once, not retried")
}

// The reported setup: 68 monitors, default budget (50/min, 450/h), 5m warm
// interval, against a server enforcing Hyperping's limits (60/min, 600/h).
// Over one simulated hour no call is rejected, and every monitor's anomaly
// score is refreshed within the first three cycles.
func TestWarmMCP_ReportedScenarioStaysUnderHyperpingLimits(t *testing.T) {
	budget, clk := newFakeBudget(50, 450)
	var (
		mu       sync.Mutex
		stamps   []time.Time
		rejected int
	)
	server := func(ctx context.Context, tool string, args map[string]any) (any, error) {
		mu.Lock()
		now := clk.Now()
		inMinute, inHour := 0, 0
		for _, s := range stamps {
			if now.Sub(s) < time.Minute {
				inMinute++
			}
			if now.Sub(s) < time.Hour {
				inHour++
			}
		}
		if inMinute >= 60 || inHour >= 600 {
			rejected++
			mu.Unlock()
			return nil, errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
		}
		stamps = append(stamps, now)
		mu.Unlock()
		return newRecordingMCP().call(ctx, tool, args)
	}
	tr, m := budgetedRefresher(t, newRecordingMCP(), budget, 5*time.Minute)
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: server})
	mons := monitorsN(68)

	cycleStart := clk.Now()
	for cycle := 1; cycle <= 12; cycle++ {
		res, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
		require.NoError(t, err)
		tr.warm.Store(&warmSnapshot{
			responseTime: res.responseTime, mtta: res.mtta,
			anomalyCount: res.anomalyCount, anomalyScore: res.anomalyScore,
		})
		if cycle == 3 {
			assert.Len(t, res.anomalyScore, 68, "all monitors refreshed within 3 cycles")
		}
		assert.Len(t, res.responseTime, 68, "response time covers every monitor every cycle")
		// Next tick, 5 minutes after this cycle started.
		cycleStart = cycleStart.Add(5 * time.Minute)
		clk.mu.Lock()
		if clk.now.Before(cycleStart) {
			clk.now = cycleStart
		}
		clk.mu.Unlock()
	}
	assert.Zero(t, rejected, "no call over Hyperping's limits")
	assert.LessOrEqual(t, len(stamps), 450)
	assert.Equal(t, 0.0, notRefreshed(m, "warm", "response_time"))
	assert.Equal(t, 38.0, notRefreshed(m, "warm", "anomalies"), "30 of 68 refreshed per cycle")
}

// Review fixes.

// Without a budget a rate-limit reply keeps the old behaviour: retried with
// backoff, and the other monitors are still fetched.
func TestWarmMCP_NoBudgetRateLimitDoesNotStopTheCycle(t *testing.T) {
	rl := errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
	var mu sync.Mutex
	anomalyCalls := 0
	tr, _ := budgetedRefresher(t, newRecordingMCP(), nil, 5*time.Minute)
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: func(ctx context.Context, tool string, args map[string]any) (any, error) {
		if tool == "get_monitor_anomalies" {
			mu.Lock()
			anomalyCalls++
			mu.Unlock()
			if args["uuid"] == "mon_000" {
				return nil, rl
			}
			time.Sleep(2 * time.Millisecond)
		}
		return newRecordingMCP().call(ctx, tool, args)
	}})

	res, err := tr.fetchMcpDataForTier(context.Background(), monitorsN(100), "warm")
	require.NoError(t, err)
	assert.Equal(t, 99+mcpMaxAttempts, anomalyCalls, "mon_000 retried, every other monitor fetched")
	assert.Len(t, res.anomalyScore, 99)
	assert.True(t, res.partial)
}

// Planned-by-design coverage limits are not "deferred"; only calls the
// cycle meant to send and then skipped are.
func TestWarmMCP_DeferredCountsOnlySkippedCalls(t *testing.T) {
	budget := NewMCPBudget(1000, 3600)
	tr, m := budgetedRefresher(t, newRecordingMCP(), budget, 20*time.Second)
	_, err := tr.fetchMcpDataForTier(context.Background(), monitorsN(30), "warm")
	require.NoError(t, err)
	assert.Equal(t, 15.0, notRefreshed(m, "warm", "anomalies"))
	assert.Equal(t, 0.0, testutil.ToFloat64(m.CallsDeferredTotal), "15 monitors left out by the share are not deferred calls")
}

// A monitor whose call never went out (cut off by a rate-limit stop) does
// not advance the rotation: the next cycle starts with it.
func TestWarmMCP_RotationDoesNotSkipUncalledMonitors(t *testing.T) {
	rec := newRecordingMCP()
	rec.latency = 5 * time.Millisecond
	rec.failAt[3] = errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
	budget, _ := newFakeBudget(1000, 100000)
	tr, _ := budgetedRefresher(t, rec, budget, time.Hour)
	mons := monitorsN(40)

	_, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
	require.NoError(t, err)
	called := map[string]bool{}
	for _, u := range rec.anomalyOf {
		called[u] = true
	}
	// Every monitor before the cursor (this cycle started at 0) was called:
	// the rotation never moves past a monitor whose call did not go out.
	for i := 0; i < tr.anomalyCursor; i++ {
		assert.True(t, called[mons[i].UUID], "monitor %d skipped by the rotation without a call", i)
	}
	assert.Less(t, tr.anomalyCursor, len(mons), "the stop left monitors for the next cycle")
}

// A call already waiting for a slot honours a pause set while it waits.
func TestMCPBudget_WaitingCallHonoursLaterPause(t *testing.T) {
	b := NewMCPBudget(1, 1000)
	require.NoError(t, b.Wait(context.Background()))
	// The next slot is a minute away; shorten the test with a custom sleep
	// that sets a pause mid-wait.
	var slept []time.Duration
	clk := &fakeBudgetClock{now: time.Now()}
	b.now = clk.Now
	b.sleep = func(ctx context.Context, d time.Duration) error {
		slept = append(slept, d)
		if len(slept) == 1 {
			b.Pause(5 * time.Minute) // rate-limit reply arrives meanwhile
		}
		return clk.Sleep(ctx, d)
	}
	require.NoError(t, b.Wait(context.Background()))
	require.Len(t, slept, 2, "woke up, saw the pause, waited again")
}

// The cold tier's MTTA call runs under a deadline, so a long pause cannot
// block the cold refresh (and its REST reports) for its whole length.
func TestColdMCP_PausedBudgetDoesNotBlockColdRefresh(t *testing.T) {
	budget := NewMCPBudget(50, 500)
	budget.Pause(time.Hour)
	api := &mockAPI{}
	tr := newTieredRefresherForTest(api)
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: newRecordingMCP().call})
	tr.mcpBudget = budget
	tr.coldTTL = 400 * time.Millisecond
	tr.hot.Store(&hotSnapshot{monitors: monitorsN(3)})

	done := make(chan struct{})
	go func() { tr.refreshCold(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cold refresh blocked on the paused MCP budget")
	}
}

func TestLegacyMCP_NoMonitorsResetsNotRefreshedGauge(t *testing.T) {
	m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: newRecordingMCP().call}), 20*time.Second,
		newTestLogger(), "hyperping", WithMCPMetrics(m), WithMCPBudget(NewMCPBudget(1000, 3600)))
	_, err := c.fetchMcpData(context.Background(), monitorsN(10))
	require.NoError(t, err)
	require.Equal(t, 5.0, notRefreshed(m, "legacy", "anomalies"))
	_, err = c.fetchMcpData(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, 0.0, notRefreshed(m, "legacy", "anomalies"))
	assert.Equal(t, 0.0, testutil.ToFloat64(m.CallsDeferredTotal), "share-limited coverage is not deferred")
}

// A failed cold MTTA call (for example a 429) keeps the previous window's
// values, like a skipped one: the snapshot is still published because the
// reports succeeded, and the mtta_seconds{period} series must not vanish.
func TestColdMCP_FailedMttaKeepsPreviousValues(t *testing.T) {
	api := &mockAPI{}
	tr := newTieredRefresherForTest(api)
	tr.periods = []string{"7d"}
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: func(context.Context, string, map[string]any) (any, error) {
		return nil, errors.New("MCP error -32000: internal error")
	}})
	tr.hot.Store(&hotSnapshot{monitors: monitorsN(2)})
	tr.cold.Store(&coldSnapshot{mttaByPeriod: map[string]map[string]float64{"7d": {"mon_000": 42, "mon_001": 7}}})

	tr.refreshCold(context.Background())

	got := tr.cold.Load()
	require.NotNil(t, got)
	assert.Equal(t, map[string]float64{"mon_000": 42, "mon_001": 7}, got.mttaByPeriod["7d"])
}

// A real MCP failure (not a budget skip) is a WARN, at most once per tool
// and tier every mcpFailureWarnEvery; a whole-project batch failure must not
// hide in a Debug line.
func TestWarmMCP_FailureWarnsRateLimited(t *testing.T) {
	var buf strings.Builder
	tr, _ := budgetedRefresher(t, newRecordingMCP(), nil, 5*time.Minute)
	tr.logger = jsonTestLogger(&buf)
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: func(ctx context.Context, tool string, args map[string]any) (any, error) {
		if tool == "get_monitor_response_time" {
			return nil, errors.New("MCP error -32603: internal error")
		}
		return newRecordingMCP().call(ctx, tool, args)
	}})
	for i := 0; i < 3; i++ {
		_, err := tr.fetchMcpDataForTier(context.Background(), monitorsN(5), "warm")
		require.NoError(t, err)
	}
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, `"msg":"mcp call failed"`), out)
	assert.Contains(t, out, `"tool":"get_monitor_response_time"`)
	assert.Contains(t, out, `"level":"WARN"`)
}

// hyperping_mcp_oldest_value_age_seconds{tier,metric} is the age of the
// oldest per-monitor MCP value: it tells "refreshed in turn, by design"
// (bounded) from "starved" (growing), which monitors_not_refreshed can't.
func TestWarmMCP_OldestValueAge(t *testing.T) {
	budget := NewMCPBudget(1000, 3600)
	tr, m := budgetedRefresher(t, newRecordingMCP(), budget, 20*time.Second)
	clk := &fakeBudgetClock{now: time.Now()}
	m.Freshness.now = clk.Now
	mons := monitorsN(30)
	age := func(metric string) float64 {
		v, ok := m.Freshness.oldestAge("warm", metric)
		require.True(t, ok, metric)
		return v.Seconds()
	}

	_, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm") // anomalies 0-14
	require.NoError(t, err)
	_ = clk.Sleep(context.Background(), 5*time.Minute)
	_, err = tr.fetchMcpDataForTier(context.Background(), mons, "warm") // anomalies 15-29
	require.NoError(t, err)
	_ = clk.Sleep(context.Background(), time.Minute)
	assert.InDelta(t, 360, age("anomalies"), 1, "monitors 0-14 refreshed 6 minutes ago")
	assert.InDelta(t, 60, age("response_time"), 1, "one call refreshes every monitor")

	_, err = tr.fetchMcpDataForTier(context.Background(), mons, "warm") // anomalies 0-14 again
	require.NoError(t, err)
	assert.InDelta(t, 60, age("anomalies"), 1)

	// A deleted monitor no longer counts.
	_ = clk.Sleep(context.Background(), time.Hour)
	_, err = tr.fetchMcpDataForTier(context.Background(), mons[:1], "warm")
	require.NoError(t, err)
	assert.InDelta(t, 0, age("anomalies"), 1)
}

// Paused monitors produce no new data: they get no anomaly calls, and the
// budget goes to active ones.
func TestWarmMCP_PausedMonitorsGetNoAnomalyCalls(t *testing.T) {
	rec := newRecordingMCP()
	tr, m := budgetedRefresher(t, rec, nil, 5*time.Minute)
	mons := monitorsN(6)
	mons[1].Paused = true
	mons[4].Paused = true
	_, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
	require.NoError(t, err)
	assert.Equal(t, 4, rec.count("get_monitor_anomalies"))
	for _, u := range rec.anomalyOf {
		assert.NotContains(t, []string{"mon_001", "mon_004"}, u)
	}
	assert.Equal(t, 0.0, notRefreshed(m, "warm", "anomalies"))
}

func TestLegacyMCP_PausedMonitorsAreSkipped(t *testing.T) {
	rec := newRecordingMCP()
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(&funcMCPTransport{call: rec.call}), 20*time.Second, newTestLogger(), "hyperping")
	mons := monitorsN(3)
	mons[0].Paused = true
	_, err := c.fetchMcpData(context.Background(), mons)
	require.NoError(t, err)
	assert.Equal(t, 2, rec.count("get_monitor_anomalies"))
	assert.Equal(t, 2, rec.count("get_monitor_response_time"))
}

// A monitor missing from a successful response-time reply (paused past the
// 24h window, or no data yet) is still current: the whole batch counts as
// refreshed, like MTTA, so its age stays bounded instead of growing forever.
func TestWarmMCP_OldestValueAgeBoundedForMonitorsMissingFromReport(t *testing.T) {
	tr, m := budgetedRefresher(t, newRecordingMCP(), nil, 5*time.Minute)
	clk := &fakeBudgetClock{now: time.Now()}
	m.Freshness.now = clk.Now
	tr.mcp = hyperping.NewMCPClient(&funcMCPTransport{call: func(ctx context.Context, tool string, args map[string]any) (any, error) {
		if tool == "get_monitor_response_time" {
			return map[string]any{"avgResponseTime": 1.0, "monitors": []any{map[string]any{"uuid": "mon_000", "avgResponseTime": 0.5}}}, nil
		}
		return newRecordingMCP().call(ctx, tool, args)
	}})
	mons := monitorsN(2)
	mons[1].Paused = true
	for i := 0; i < 3; i++ {
		_, err := tr.fetchMcpDataForTier(context.Background(), mons, "warm")
		require.NoError(t, err)
		_ = clk.Sleep(context.Background(), time.Hour)
	}
	age, ok := m.Freshness.oldestAge("warm", "response_time")
	require.True(t, ok)
	assert.InDelta(t, time.Hour.Seconds(), age.Seconds(), 1, "bounded by the refresh interval, not growing")
}
