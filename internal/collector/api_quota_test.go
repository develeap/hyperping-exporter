package collector

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRateLimitHeader(t *testing.T) {
	for in, want := range map[string][3]int{
		`"2000-in-1hr"; r=1992; t=3481`: {2000, 1992, 3481}, // Hyperping docs example
		`"800-in-1hr"; r=0; t=3590`:     {800, 0, 3590},     // the 429 example
		`"800-in-1hr";r=640;t=2293`:     {800, 640, 2293},
		` "800-in-1hr" ; t=10 ; r=5 `:   {800, 5, 10},
		// What the production API actually sends (observed 2026-12-24 on
		// /v1/*, /v2/outages and the MCP endpoint).
		`limit=800, remaining=537, reset=790`:    {800, 537, 790},
		`limit=2000, remaining=1825, reset=2315`: {2000, 1825, 2315},
		`limit=800,remaining=0,reset=12`:         {800, 0, 12},
		`remaining=537, limit=800, reset=790`:    {800, 537, 790},
	} {
		limit, rem, reset, ok := parseRateLimitHeader(in)
		require.True(t, ok, in)
		assert.Equal(t, want, [3]int{limit, rem, int(reset / time.Second)}, in)
	}
	for _, bad := range []string{"", "garbage", `"800-in-1hr"; t=10`, `"x-in-1hr"; r=1; t=1`, `"800-in-1hr"; r=-1; t=1`, `r=1; t=1`,
		`limit=800, remaining=537`, `limit=0, remaining=0, reset=1`, `limit=800, remaining=x, reset=1`, `800;w=3600`} {
		_, _, _, ok := parseRateLimitHeader(bad)
		assert.False(t, ok, bad)
	}
}

func newTestQuota(t *testing.T) (*APIQuota, *prometheus.Registry, *fakeBudgetClock) {
	t.Helper()
	reg := prometheus.NewRegistry()
	q := NewAPIQuota(reg, "hyperping", "proj")
	q.registry = reg
	clk := &fakeBudgetClock{now: time.Now()}
	q.now = clk.Now
	return q, reg, clk
}

// Every REST (and MCP) response's `ratelimit` header updates the project's
// quota gauges: the server's own count, across pods and restarts.
func TestAPIQuota_TransportReadsHeaderAndExportsGauges(t *testing.T) {
	q, _, _ := newTestQuota(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ratelimit", `"800-in-1hr"; r=640; t=2293`)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := &http.Client{Transport: q.Transport(http.DefaultTransport, true)}
	resp, err := c.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()

	reg := q.registry
	assert.Equal(t, 800.0, mustGather(t, reg, "hyperping_api_rate_limit_limit"))
	assert.Equal(t, 640.0, mustGather(t, reg, "hyperping_api_rate_limit_remaining"))
	// reset is a timestamp: it stays right between responses.
	reset := mustGather(t, reg, "hyperping_api_rate_limit_reset_timestamp_seconds")
	assert.InDelta(t, float64(q.now().Add(2293*time.Second).Unix()), reset, 2)
}

func gatherValue(t *testing.T, reg *prometheus.Registry, name string) (float64, bool) {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0].GetGauge().GetValue(), true
		}
	}
	return 0, false
}

func mustGather(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	v, ok := gatherValue(t, reg, name)
	require.True(t, ok, "%s not exported", name)
	return v
}

// Before the first parsable header the quota series are absent, not 0: a
// "remaining < N" rule must not fire at every start, and absent() can tell
// "never read" apart.
func TestAPIQuota_NoSeriesBeforeFirstHeader(t *testing.T) {
	q, reg, _ := newTestQuota(t)
	for _, name := range []string{"hyperping_api_rate_limit_limit", "hyperping_api_rate_limit_remaining", "hyperping_api_rate_limit_reset_timestamp_seconds"} {
		_, ok := gatherValue(t, reg, name)
		assert.False(t, ok, name)
	}
	q.observe(800, 700, time.Hour)
	_, ok := gatherValue(t, reg, "hyperping_api_rate_limit_remaining")
	assert.True(t, ok)
}

// With several pods (or other clients) on one key, the server's remaining
// count drops faster than this process's own REST calls explain. The
// reserve follows the project-wide non-MCP rate, so pods can't spend what
// each other's REST calls need.
func TestAPIQuota_ReserveFollowsProjectWideUsage(t *testing.T) {
	q, _, clk := newTestQuota(t)
	rem := 800
	for i := 0; i < 11; i++ {
		q.recordREST() // own: 1 REST call a minute
		q.observe(800, rem, time.Duration(50-i)*time.Minute)
		rem -= 11 // the server counts 11 a minute: another pod is busy
		_ = clk.Sleep(context.Background(), time.Minute)
	}
	// 10 minutes of history. Own REST alone (1/min) would reserve 25+16;
	// the project-wide rate (11/min) reserves 275+16 = 291 for 25 minutes.
	q.observe(800, 280, 25*time.Minute)
	ok, _ := q.takeMCP()
	assert.False(t, ok, "280 left < 291 needed by the project's REST traffic")
	q.observe(800, 320, 25*time.Minute)
	ok, _ = q.takeMCP()
	assert.True(t, ok)
}

func TestAPIQuota_NoHeaderChangesNothing(t *testing.T) {
	q, _, _ := newTestQuota(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer srv.Close()
	c := &http.Client{Transport: q.Transport(http.DefaultTransport, false)}
	resp, err := c.Get(srv.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	ok, _ := q.takeMCP()
	assert.True(t, ok, "unknown quota never holds MCP back")
}

// MCP calls only spend quota that the exporter's own REST calls won't need
// before the window resets: REST carries the up/down data, so it wins.
func TestAPIQuota_MCPYieldsToREST(t *testing.T) {
	q, _, clk := newTestQuota(t)
	// 60 REST calls over the last 10 minutes = 0.1/s.
	for i := 0; i < 60; i++ {
		q.recordREST()
		_ = clk.Sleep(context.Background(), 10*time.Second)
	}
	q.observe(800, 100, 600*time.Second)
	// Reserve: 0.1/s * 600s = 60 REST calls + margin 16 (2% of 800) = 76.
	allowed := 0
	for {
		ok, _ := q.takeMCP()
		if !ok {
			break
		}
		allowed++
		require.Less(t, allowed, 200)
	}
	assert.Equal(t, 24, allowed, "100 remaining - 76 reserved")

	// Once the window resets the server's next header is awaited; until
	// then the old count no longer applies.
	_ = clk.Sleep(context.Background(), 601*time.Second)
	ok, _ := q.takeMCP()
	assert.True(t, ok)
}

func TestAPIQuota_PlentyOfQuotaNeverHolds(t *testing.T) {
	q, _, _ := newTestQuota(t)
	q.recordREST()
	q.observe(2000, 1825, 2315*time.Second)
	for i := 0; i < 500; i++ {
		ok, _ := q.takeMCP()
		require.True(t, ok, i)
	}
}

// The quota is asked before the budget: a held call is skipped (stale
// value kept, counted as deferred) and uses no budget slot.
func TestCallMcp_HonoursAPIQuota(t *testing.T) {
	q, _, _ := newTestQuota(t)
	q.observe(800, 3, time.Hour)
	b, _ := newFakeBudget(1, 1000)
	called := false
	err := callMcpWithBackoff(context.Background(), newTestLogger(), time.Millisecond, b, q, func(context.Context) error { called = true; return nil })
	assert.True(t, errors.Is(err, ErrMCPBudgetExhausted), "%v", err)
	assert.False(t, called)
	assert.Empty(t, b.windows[0].stamps, "no slot used")
}

// Turning pacing off (0/0, no budget) does not turn off the REST yield:
// unpaced MCP must not exhaust the quota the up/down data needs.
func TestCallMcp_NoBudgetStillHonoursAPIQuota(t *testing.T) {
	q, _, _ := newTestQuota(t)
	q.observe(800, 3, time.Hour)
	called := false
	err := callMcpWithBackoff(context.Background(), newTestLogger(), time.Millisecond, nil, q, func(context.Context) error { called = true; return nil })
	assert.True(t, errors.Is(err, ErrMCPBudgetExhausted), "%v", err)
	assert.False(t, called)

	q.observe(800, 700, time.Hour)
	err = callMcpWithBackoff(context.Background(), newTestLogger(), time.Millisecond, nil, q, func(context.Context) error { called = true; return nil })
	assert.NoError(t, err)
	assert.True(t, called)
}

func TestAPIQuota_OnFirstObservationOnce(t *testing.T) {
	q, _, _ := newTestQuota(t)
	var mu sync.Mutex
	var got []int
	q.OnFirstObservation(func(limit int) { mu.Lock(); got = append(got, limit); mu.Unlock() })
	q.observe(2000, 1999, time.Hour)
	q.observe(2000, 1998, time.Hour)
	assert.Equal(t, []int{2000}, got)
}

// Holding and releasing MCP calls is logged once per change, not per call.
func TestAPIQuota_LogsHoldAndRelease(t *testing.T) {
	q, _, clk := newTestQuota(t)
	var buf strings.Builder
	q.logger = jsonTestLogger(&buf)
	q.observe(800, 5, 10*time.Minute)
	for i := 0; i < 5; i++ {
		q.takeMCP()
	}
	_ = clk.Sleep(context.Background(), 11*time.Minute)
	q.observe(800, 790, time.Hour)
	q.takeMCP()
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "MCP calls held back"), out)
	assert.Equal(t, 1, strings.Count(out, "MCP calls resumed"), out)
}

func jsonTestLogger(w *strings.Builder) *slog.Logger { return slog.New(slog.NewJSONHandler(w, nil)) }

// If no response carries a header the parser understands, say so once
// (with what was received) instead of silently running without the quota.
func TestAPIQuota_LogsOnceWhenHeaderUnparsable(t *testing.T) {
	q, _, _ := newTestQuota(t)
	var buf strings.Builder
	q.logger = jsonTestLogger(&buf)
	for i := 0; i < 3*unparsedHeaderLimit; i++ {
		q.noteHeader(`something-new; x=1`)
	}
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "ratelimit header not understood"), out)
	assert.Contains(t, out, `something-new; x=1`)

	// A parsable header before the limit: no message.
	q2, _, _ := newTestQuota(t)
	var buf2 strings.Builder
	q2.logger = jsonTestLogger(&buf2)
	q2.noteHeader("")
	q2.noteHeader(`limit=800, remaining=537, reset=790`)
	for i := 0; i < 3*unparsedHeaderLimit; i++ {
		q2.noteHeader("")
	}
	assert.Empty(t, buf2.String())
}

// Right after a start the exporter has little REST-rate history; until the
// 10-minute window fills, the reserve assumes at least minRESTPerMinute, so
// a restart late in a quota window cannot let MCP take what REST needs.
func TestAPIQuota_ReserveFloorUntilHistoryFills(t *testing.T) {
	q, _, clk := newTestQuota(t)
	q.recordREST()
	q.observe(800, 300, 3000*time.Second)
	// Floor 6/min over 50 min = 300, plus 16 margin: nothing for MCP.
	ok, _ := q.takeMCP()
	assert.False(t, ok, "fresh start: REST floor reserves the rest of the window")

	// After 10 minutes of real history at a low rate, the floor no longer
	// applies: 11 calls/10min over 3000s = 55 + 16 = 71 reserved.
	for i := 0; i < 10; i++ {
		_ = clk.Sleep(context.Background(), time.Minute)
		q.recordREST()
	}
	q.observe(800, 300, 3000*time.Second)
	ok, _ = q.takeMCP()
	assert.True(t, ok)
}

// A call the quota allowed but the budget then skipped never reached the
// server: its decrement is refunded so the local count doesn't drift.
func TestCallMcp_BudgetSkipRefundsQuota(t *testing.T) {
	q, _, _ := newTestQuota(t)
	q.observe(800, 700, time.Hour)
	b := NewMCPBudget(50, 450)
	b.Pause(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := callMcpWithBackoff(ctx, newTestLogger(), time.Millisecond, b, q, func(context.Context) error { return nil })
	require.ErrorIs(t, err, ErrMCPBudgetExhausted)
	q.mu.Lock()
	defer q.mu.Unlock()
	assert.Equal(t, 700, q.remaining)
	assert.Equal(t, 0, q.mcpSinceHdr)
}
