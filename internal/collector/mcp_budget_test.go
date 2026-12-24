// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBudgetClock drives an MCPBudget without real sleeping: sleep advances
// the clock.
type fakeBudgetClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeBudgetClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeBudgetClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	return nil
}

func newFakeBudget(perMinute, perHour int) (*MCPBudget, *fakeBudgetClock) {
	// Start at the real time: deadlines in tests come from real contexts.
	clk := &fakeBudgetClock{now: time.Now()}
	b := NewMCPBudget(perMinute, perHour)
	b.now = clk.Now
	b.sleep = clk.Sleep
	return b, clk
}

// maxInWindow returns the largest number of stamps inside any window of the
// given size (stamps sorted).
func maxInWindow(stamps []time.Time, size time.Duration) int {
	best := 0
	for i := range stamps {
		n := 0
		for j := i; j < len(stamps) && stamps[j].Sub(stamps[i]) < size; j++ {
			n++
		}
		best = max(best, n)
	}
	return best
}

func TestNewMCPBudget_DisabledWhenBothLimitsZero(t *testing.T) {
	assert.Nil(t, NewMCPBudget(0, 0))
	var b *MCPBudget
	require.NoError(t, b.Wait(context.Background()), "a nil budget never blocks")
	b.Pause(time.Minute) // must not panic
	assert.Equal(t, -1, b.CycleShare(time.Minute))
}

func TestMCPBudget_NeverExceedsPerMinuteLimit(t *testing.T) {
	b, clk := newFakeBudget(50, 100000)
	var stamps []time.Time
	for i := 0; i < 205; i++ {
		require.NoError(t, b.Wait(context.Background()))
		stamps = append(stamps, clk.Now())
	}
	assert.LessOrEqual(t, maxInWindow(stamps, time.Minute), 50)
	assert.Equal(t, 50, maxInWindow(stamps, time.Minute), "the budget is used fully, not under-used")
	// 205 calls at 50/min need just over 4 minutes.
	assert.Less(t, stamps[len(stamps)-1].Sub(stamps[0]), 5*time.Minute)
}

func TestMCPBudget_NeverExceedsPerHourLimit(t *testing.T) {
	b, clk := newFakeBudget(1000, 120)
	var stamps []time.Time
	for i := 0; i < 300; i++ {
		require.NoError(t, b.Wait(context.Background()))
		stamps = append(stamps, clk.Now())
	}
	assert.LessOrEqual(t, maxInWindow(stamps, time.Hour), 120)
}

func TestMCPBudget_SkipsWithoutConsumingWhenSlotIsPastDeadline(t *testing.T) {
	b, clk := newFakeBudget(2, 1000)
	start := clk.Now()
	require.NoError(t, b.Wait(context.Background()))
	require.NoError(t, b.Wait(context.Background()))

	ctx, cancel := context.WithDeadline(context.Background(), clk.Now().Add(30*time.Second))
	defer cancel()
	err := b.Wait(ctx)
	require.ErrorIs(t, err, ErrMCPBudgetExhausted)
	assert.Equal(t, start, clk.Now(), "a skipped call must not sleep")

	// The skipped call did not reserve a slot: the next free slot is still
	// one minute after the first call.
	require.NoError(t, b.Wait(context.Background()))
	assert.Equal(t, time.Minute, clk.Now().Sub(start))
}

func TestMCPBudget_CancelledContextTakesNoSlot(t *testing.T) {
	b, clk := newFakeBudget(1, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, b.Wait(ctx), context.Canceled)
	start := clk.Now()
	require.NoError(t, b.Wait(context.Background()))
	assert.Equal(t, start, clk.Now(), "the cancelled call reserved nothing")
}

func TestMCPBudget_PauseDelaysNextCall(t *testing.T) {
	b, clk := newFakeBudget(50, 500)
	start := clk.Now()
	b.Pause(45 * time.Second)
	require.NoError(t, b.Wait(context.Background()))
	assert.Equal(t, 45*time.Second, clk.Now().Sub(start))
}

func TestMCPBudget_CycleShareLeavesHeadroomForOtherTiers(t *testing.T) {
	b := NewMCPBudget(50, 500)
	assert.Equal(t, 37, b.CycleShare(5*time.Minute), "90% of 500/h over 5m")
	assert.Equal(t, 225, b.CycleShare(30*time.Minute))
	assert.Equal(t, 450, b.CycleShare(2*time.Hour), "capped at one hour of budget")
	assert.Equal(t, 1, b.CycleShare(time.Second), "never zero")
	assert.Equal(t, -1, NewMCPBudget(50, 0).CycleShare(time.Minute), "no hourly limit means no share cap")
}

func TestRetryAfterFromError(t *testing.T) {
	assert.Equal(t, 17*time.Second, retryAfterFromError(errors.New(`MCP error -32000: rate limit exceeded for "tools/call" {"retry_after_seconds": 17}`)))
	assert.Equal(t, time.Minute, retryAfterFromError(errors.New("MCP error -32000: Hyperping MCP rate limit exceeded for \"tools/call\"")))
}

// A rate-limit reply without retry_after_seconds pauses a minute; each
// further such reply in a row doubles the pause (the hourly cap may be the
// one hit), up to 16 minutes. A successful call resets it; a server-given
// retry-after is always used as is.
func TestMCPBudget_RateLimitPauseEscalates(t *testing.T) {
	b, clk := newFakeBudget(1000, 100000)
	bare := errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
	pauseFor := func() time.Duration { return b.pausedUntil.Sub(clk.Now()) }

	for _, want := range []time.Duration{1, 2, 4, 8, 16, 16} {
		b.RateLimited(bare)
		assert.Equal(t, want*time.Minute, pauseFor())
		_ = clk.Sleep(context.Background(), pauseFor())
	}
	b.Succeeded()
	b.RateLimited(bare)
	assert.Equal(t, time.Minute, pauseFor(), "a success resets the escalation")
	_ = clk.Sleep(context.Background(), pauseFor())

	b.RateLimited(bare)
	_ = clk.Sleep(context.Background(), pauseFor())
	b.RateLimited(errors.New(`MCP error -32000: rate limit exceeded {"retry_after_seconds": 17}`))
	assert.Equal(t, 17*time.Second, pauseFor(), "server retry-after wins")
}

// Several rate-limit replies from one burst (10 anomaly workers) count as a
// single event: the pause escalates only once the previous pause is over.
func TestMCPBudget_ConcurrentRateLimitRepliesEscalateOnce(t *testing.T) {
	b, clk := newFakeBudget(1000, 100000)
	bare := errors.New(`MCP error -32000: Hyperping MCP rate limit exceeded for "tools/call"`)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); b.RateLimited(bare) }()
	}
	wg.Wait()
	assert.Equal(t, time.Minute, b.pausedUntil.Sub(clk.Now()), "one burst, one minute")

	_ = clk.Sleep(context.Background(), time.Minute)
	b.RateLimited(bare)
	b.RateLimited(bare)
	assert.Equal(t, 2*time.Minute, b.pausedUntil.Sub(clk.Now()), "next event after the pause doubles once")
}
