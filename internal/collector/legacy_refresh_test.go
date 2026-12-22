// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hyperping "github.com/hyperping/hyperping-go"
)

// funcMCPTransport lets a test script each MCP tool call.
type funcMCPTransport struct {
	call func(ctx context.Context, tool string, args map[string]any) (any, error)
}

func (f *funcMCPTransport) Initialize(_ context.Context) (map[string]any, error) { return nil, nil }

func (f *funcMCPTransport) CallTool(ctx context.Context, tool string, args map[string]any) (any, error) {
	return f.call(ctx, tool, args)
}

// hangUntilDone blocks every MCP call until its context ends, like a hung server.
func hangUntilDone(ctx context.Context, _ string, _ map[string]any) (any, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func legacyTestAPI() *mockAPI {
	return &mockAPI{
		monitors:     []hyperping.Monitor{{UUID: "mon_1", Name: "Web", HTTPMethod: "GET", Status: "up"}},
		healthchecks: []hyperping.Healthcheck{},
	}
}

func TestRefresh_CommitsCoreDataBeforeMCPFinishes(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Bool
	transport := &funcMCPTransport{call: func(ctx context.Context, _ string, _ map[string]any) (any, error) {
		started.Store(true)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(transport), time.Minute, newTestLogger(), "hyperping")

	done := make(chan struct{})
	go func() { c.Refresh(context.Background()); close(done) }()

	require.Eventually(t, started.Load, 5*time.Second, 5*time.Millisecond, "MCP fetch must have started")
	// MCP is still blocked here; REST data must already be served.
	require.Eventually(t, c.IsReady, 2*time.Second, 5*time.Millisecond, "core data must be committed while MCP is in flight")
	select {
	case <-done:
		t.Fatal("Refresh returned before MCP was released; test is not exercising the in-flight window")
	default:
	}
	assert.Equal(t, 1, testutil.CollectAndCount(c, "hyperping_monitor_up"))

	close(release)
	<-done
}

func TestRefresh_DeadlineBoundsHungMCP(t *testing.T) {
	m := NewMCPMetrics(prometheus.NewRegistry(), "hyperping", "default")
	transport := &funcMCPTransport{call: hangUntilDone}
	// 8s per-call timeouts would keep Refresh busy for >24s; the TTL-derived
	// deadline must cut it short.
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(transport), 300*time.Millisecond, newTestLogger(), "hyperping", WithMCPMetrics(m))

	start := time.Now()
	c.Refresh(context.Background())
	assert.Less(t, time.Since(start), 3*time.Second, "refresh must honour the cache-TTL deadline")

	assert.True(t, c.IsReady())
	assert.Equal(t, 1, testutil.CollectAndCount(c, "hyperping_monitor_up"))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.PartialRefreshTotal), "deadline hit must be reported as a partial refresh")
}

func rateLimitedThenOK(failFirst int32, calls *atomic.Int32) *funcMCPTransport {
	return &funcMCPTransport{call: func(_ context.Context, tool string, _ map[string]any) (any, error) {
		if tool == "get_monitor_response_time" {
			if calls.Add(1) <= failFirst {
				return nil, hyperping.NewRateLimitError(0)
			}
			return map[string]any{"avgResponseTime": 0.25}, nil
		}
		return nil, nil
	}}
}

func TestFetchMcpData_RetriesOn429(t *testing.T) {
	var calls atomic.Int32
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(rateLimitedThenOK(2, &calls)), time.Minute, newTestLogger(), "hyperping")
	c.mcpBackoffBase = time.Millisecond

	res, err := c.fetchMcpData(context.Background(), legacyTestAPI().monitors)
	require.NoError(t, err)
	assert.Equal(t, int32(3), calls.Load())
	assert.InDelta(t, 0.25, res.responseTime["mon_1"], 1e-9)
	assert.False(t, res.partial)
}

func TestFetchMcpData_429BackoffIsBounded(t *testing.T) {
	var calls atomic.Int32
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(rateLimitedThenOK(1<<30, &calls)), time.Minute, newTestLogger(), "hyperping")
	c.mcpBackoffBase = time.Millisecond

	res, err := c.fetchMcpData(context.Background(), legacyTestAPI().monitors)
	require.NoError(t, err)
	assert.Equal(t, int32(mcpMaxAttempts), calls.Load(), "retries must stop after the attempt cap")
	assert.NotContains(t, res.responseTime, "mon_1")
	assert.True(t, res.partial)
}

func TestFetchMcpData_429BackoffAbortsOnContext(t *testing.T) {
	var calls atomic.Int32
	c := NewCollector(legacyTestAPI(), hyperping.NewMCPClient(rateLimitedThenOK(1<<30, &calls)), time.Minute, newTestLogger(), "hyperping")
	c.mcpBackoffBase = time.Hour // would hang forever if the sleep ignored ctx

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.fetchMcpData(ctx, legacyTestAPI().monitors)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 3*time.Second)
}
