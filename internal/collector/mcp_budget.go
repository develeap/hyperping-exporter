// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	hyperping "github.com/hyperping/hyperping-go"
)

// ErrMCPBudgetExhausted is returned by MCPBudget.Wait when the next free
// call slot lies past the caller's deadline. The call is skipped, not sent,
// and no slot is consumed.
var ErrMCPBudgetExhausted = errors.New("mcp call budget exhausted for this cycle")

// MCPBudget paces the MCP tool calls of one Hyperping project so they stay
// under Hyperping's documented per-project limits (60 tool calls a minute
// and 600 an hour). It keeps exact sliding windows of the calls it allowed,
// one per limit, so no window of that length ever holds more calls than the
// limit, whether the server counts in rolling or fixed windows.
//
// One MCPBudget is shared by every tier and path of a project (legacy
// refresh, warm, cold), because the server counts them together.
//
// A nil *MCPBudget is valid and never blocks.
type MCPBudget struct {
	mu          sync.Mutex
	windows     []*budgetWindow
	perHour     int
	pausedUntil time.Time
	// rlStreak counts rate-limit replies in a row that carried no
	// retry-after; each doubles the default pause.
	rlStreak int
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
}

type budgetWindow struct {
	size   time.Duration
	limit  int
	stamps []time.Time // sorted; reserved call times, possibly in the future
}

// NewMCPBudget returns a budget allowing at most perMinute calls in any
// minute and perHour calls in any hour. A limit <= 0 disables that window;
// with both disabled it returns nil (no pacing).
func NewMCPBudget(perMinute, perHour int) *MCPBudget {
	b := &MCPBudget{now: time.Now, sleep: sleepCtx}
	if perMinute > 0 {
		b.windows = append(b.windows, &budgetWindow{size: time.Minute, limit: perMinute})
	}
	if perHour > 0 {
		b.windows = append(b.windows, &budgetWindow{size: time.Hour, limit: perHour})
		b.perHour = perHour
	}
	if len(b.windows) == 0 {
		return nil
	}
	return b
}

// Wait reserves the next free call slot and sleeps until it. When that slot
// is later than ctx's deadline it returns ErrMCPBudgetExhausted at once
// without reserving anything, so a cycle that has run out of time skips its
// remaining calls instead of queueing them into the next cycle.
func (b *MCPBudget) Wait(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		// An abandoned call must not take a slot.
		return err
	}
	b.mu.Lock()
	now := b.now()
	at := now
	if b.pausedUntil.After(at) {
		at = b.pausedUntil
	}
	for _, w := range b.windows {
		w.prune(now)
		if n := len(w.stamps); n > 0 && w.stamps[n-1].After(at) {
			// Keep reservations in order so the window check below stays exact.
			at = w.stamps[n-1]
		}
		if n := len(w.stamps); n >= w.limit {
			if free := w.stamps[n-w.limit].Add(w.size); free.After(at) {
				at = free
			}
		}
	}
	// Compare how long the call would wait with how long ctx has left, so
	// the check holds whatever clock the budget runs on.
	if dl, ok := ctx.Deadline(); ok && at.Sub(now) > time.Until(dl) {
		b.mu.Unlock()
		return ErrMCPBudgetExhausted
	}
	for _, w := range b.windows {
		w.stamps = append(w.stamps, at)
	}
	b.mu.Unlock()

	if d := at.Sub(now); d > 0 {
		if err := b.sleep(ctx, d); err != nil {
			return err
		}
	}
	// A rate-limit reply may have paused the budget while this call slept
	// toward its slot: wait out the pause too (or skip if it outlasts ctx).
	for {
		b.mu.Lock()
		rest := b.pausedUntil.Sub(b.now())
		b.mu.Unlock()
		if rest <= 0 {
			return ctx.Err()
		}
		if dl, ok := ctx.Deadline(); ok && rest > time.Until(dl) {
			return ErrMCPBudgetExhausted
		}
		if err := b.sleep(ctx, rest); err != nil {
			return err
		}
	}
}

// Pause holds back every call until d from now, for example after the server
// answered with a rate-limit error.
func (b *MCPBudget) Pause(d time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := b.now().Add(d); until.After(b.pausedUntil) {
		b.pausedUntil = until
	}
}

// maxRateLimitPause caps the escalating pause used when a rate-limit reply
// says nothing about when to retry: 1, 2, 4, 8, then 16 minutes.
const maxRateLimitPause = 16 * time.Minute

// RateLimited pauses the budget after a rate-limit reply: for the server's
// retry-after when the reply carries one, otherwise for a minute, doubled
// for each such reply in a row (the hourly cap may be the one hit). Replies
// that arrive while the pause they caused is still running (one burst of
// concurrent calls) count once.
func (b *MCPBudget) RateLimited(err error) {
	if b == nil {
		return
	}
	d, ok := serverRetryAfter(err)
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if ok {
		b.rlStreak = 0
	} else {
		if now.Before(b.pausedUntil) {
			// Another reply from the same burst (concurrent calls): the
			// pause it caused is still running, so this is not a new
			// event and does not escalate.
			return
		}
		d = min(time.Minute<<min(b.rlStreak, 4), maxRateLimitPause)
		b.rlStreak++
	}
	if until := now.Add(d); until.After(b.pausedUntil) {
		b.pausedUntil = until
	}
}

// Succeeded resets the rate-limit pause escalation.
func (b *MCPBudget) Succeeded() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.rlStreak = 0
	b.mu.Unlock()
}

// cycleShareFraction is the part of the hourly budget a repeating refresh
// may plan to spend, leaving room for the other tiers of the same project
// (cold tier, alerts) and for other MCP clients using the same key.
const cycleShareFraction = 0.9

// CycleShare is how many calls a refresh repeating every interval may spend
// per run so that, run after run, it stays inside the hourly budget. It is
// -1 (no cap) without an hourly limit, and at least 1.
func (b *MCPBudget) CycleShare(interval time.Duration) int {
	if b == nil || b.perHour <= 0 {
		return -1
	}
	if interval > time.Hour {
		interval = time.Hour
	}
	share := int(float64(b.perHour) * cycleShareFraction * interval.Seconds() / time.Hour.Seconds())
	return max(share, 1)
}

func (w *budgetWindow) prune(now time.Time) {
	cut := 0
	for cut < len(w.stamps) && !w.stamps[cut].After(now.Add(-w.size)) {
		cut++
	}
	if cut > 0 {
		w.stamps = append(w.stamps[:0], w.stamps[cut:]...)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// reRetryAfter finds the retry_after_seconds value Hyperping documents for
// MCP rate-limit errors, in case it is part of the error text. The SDK does
// not expose the JSON-RPC error data, so this is best effort.
var reRetryAfter = regexp.MustCompile(`retry_after_seconds\D{0,5}(\d+)`)

// retryAfterFromError returns how long to pause after a rate-limit error:
// retry_after_seconds when present, otherwise one minute, which always frees
// the per-minute window.
func retryAfterFromError(err error) time.Duration {
	if d, ok := serverRetryAfter(err); ok {
		return d
	}
	return time.Minute
}

// serverRetryAfter returns the retry-after the server put in err, if any.
func serverRetryAfter(err error) (time.Duration, bool) {
	var apiErr *hyperping.APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return time.Duration(apiErr.RetryAfter) * time.Second, true
	}
	if m := reRetryAfter.FindStringSubmatch(err.Error()); m != nil {
		if s, convErr := strconv.Atoi(m[1]); convErr == nil && s > 0 {
			return time.Duration(s) * time.Second, true
		}
	}
	return 0, false
}

const (
	// mcpUUIDBatchSize is how many monitor uuids go into one list call
	// (get_monitor_response_time, get_monitor_mtta). The tools' own
	// descriptions say to pass every monitor in a single call, and the
	// server accepts a whole project; this only caps the request size for
	// very large projects.
	mcpUUIDBatchSize = 1000
	// mcpAnomalyWorkers bounds concurrent per-monitor anomaly calls.
	mcpAnomalyWorkers = 10
)

// mcpCycle tracks the MCP calls of one refresh: a context that ends at the
// refresh deadline (half the refresh interval when a budget is set, so a
// paced refresh never runs into the next one) or after a rate-limit reply,
// plus the call outcome counters.
type mcpCycle struct {
	parent      context.Context
	ctx         context.Context
	cancel      context.CancelFunc
	paced       bool // a budget is set: a rate-limit reply stops the cycle
	successes   atomic.Int64
	failures    atomic.Int64
	deferred    atomic.Int64
	rateLimited atomic.Bool
}

func newMcpCycle(parent context.Context, budget *MCPBudget, interval time.Duration) *mcpCycle {
	ctx, cancelDeadline := parent, context.CancelFunc(func() {})
	if budget != nil && interval > 0 {
		ctx, cancelDeadline = context.WithTimeout(parent, interval/2)
	}
	ctx, cancel := context.WithCancel(ctx)
	return &mcpCycle{parent: parent, ctx: ctx, cancel: func() { cancel(); cancelDeadline() }, paced: budget != nil}
}

func (r *mcpCycle) stop() { r.cancel() }

// sent reports whether a call that returned err actually reached the
// server: not skipped by the budget and not cut off by this cycle ending.
func (r *mcpCycle) sent(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, ErrMCPBudgetExhausted) {
		return false
	}
	return r.ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))
}

// failed records a call error and reports whether it is a real failure
// (worth logging, marks the refresh partial). A rate-limit reply is a
// failure and stops the rest of the refresh. A call skipped for lack of
// budget, or cut off by the refresh deadline or that stop, is deferred.
// An error caused by the parent context ending (shutdown) is neither.
func (r *mcpCycle) failed(err error) bool {
	switch {
	case r.parent.Err() != nil:
		return false
	case isMcpRateLimited(err):
		r.failures.Add(1)
		r.rateLimited.Store(true)
		if r.paced {
			// Without a budget the old behaviour stays: the call was
			// retried with backoff and the other calls carry on.
			r.cancel()
		}
		return true
	case errors.Is(err, ErrMCPBudgetExhausted) || r.ctx.Err() != nil:
		r.deferred.Add(1)
		return false
	default:
		r.failures.Add(1)
		return true
	}
}

// chunkMonitorUUIDs splits the monitors' uuids into batches of at most size.
func chunkMonitorUUIDs(monitors []hyperping.Monitor, size int) [][]string {
	var out [][]string
	for i := 0; i < len(monitors); i += size {
		batch := make([]string, 0, min(size, len(monitors)-i))
		for _, m := range monitors[i:min(i+size, len(monitors))] {
			batch = append(batch, m.UUID)
		}
		out = append(out, batch)
	}
	return out
}

func uuidSet(uuids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(uuids))
	for _, u := range uuids {
		set[u] = struct{}{}
	}
	return set
}

// mcpFailureWarnEvery bounds how often one tool's failures on one tier are
// logged at WARN; the rest go to Debug.
const mcpFailureWarnEvery = 10 * time.Minute

// warnLimiter lets a message through once per key per interval.
type warnLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (w *warnLimiter) allow(key string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]time.Time{}
	}
	if t, ok := w.last[key]; ok && now.Sub(t) < mcpFailureWarnEvery {
		return false
	}
	w.last[key] = now
	return true
}

// logMcpFailure logs a failed (not skipped) MCP call: WARN at most once per
// tier and tool every mcpFailureWarnEvery, Debug otherwise.
func logMcpFailure(logger *slog.Logger, w *warnLimiter, tier, tool string, monitors int, err error, extra ...any) {
	args := append([]any{"tier", tier, "tool", tool, "monitors", monitors, "error", err}, extra...)
	if w.allow(tier+"/"+tool, time.Now()) {
		logger.Warn("mcp call failed", append(args, "note", "values kept from the previous refresh; further failures of this call are logged at debug for 10m")...)
		return
	}
	logger.Debug("mcp call failed", args...)
}
