// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package collector

import (
	"context"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// ClientMetrics implements client.Metrics using Prometheus counters,
// histograms, and gauges registered under the "hyperping_client" namespace.
type ClientMetrics struct {
	apiCallDuration     *prometheus.HistogramVec
	retryTotal          *prometheus.CounterVec
	circuitBreakerState *prometheus.GaugeVec
}

// NewClientMetrics creates and registers all client operational metrics.
// project is emitted as a constLabel on every series so multi-project
// fan-out can register one client-metrics set per project without Desc
// collision. Empty project collapses to "default" for back-compat with
// single-project deployments.
func NewClientMetrics(registry *prometheus.Registry, namespace, project string) *ClientMetrics {
	clientNS := namespace + "_client"
	cl := prometheus.Labels{"project": resolveProjectID(project)}
	m := &ClientMetrics{
		apiCallDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace:   clientNS,
			Name:        "api_call_duration_seconds",
			Help:        "Duration of Hyperping API calls in seconds.",
			Buckets:     prometheus.DefBuckets,
			ConstLabels: cl,
		}, []string{"method", "path", "status_code"}),

		retryTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace:   clientNS,
			Name:        "retry_total",
			Help:        "Total number of Hyperping API call retries.",
			ConstLabels: cl,
		}, []string{"method", "path", "attempt"}),

		circuitBreakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace:   clientNS,
			Name:        "circuit_breaker_state",
			Help:        "Current circuit breaker state (1 = active). Labels: state={closed,open,half-open}.",
			ConstLabels: cl,
		}, []string{"state"}),
	}

	registry.MustRegister(m.apiCallDuration, m.retryTotal, m.circuitBreakerState)
	return m
}

// RecordAPICall implements client.Metrics.
func (m *ClientMetrics) RecordAPICall(_ context.Context, method, path string, statusCode int, durationSec float64) {
	path = strings.SplitN(path, "?", 2)[0]
	m.apiCallDuration.WithLabelValues(method, path, strconv.Itoa(statusCode)).Observe(durationSec)
}

// RecordRetry implements client.Metrics.
func (m *ClientMetrics) RecordRetry(_ context.Context, method, path string, attempt int) {
	path = strings.SplitN(path, "?", 2)[0]
	m.retryTotal.WithLabelValues(method, path, strconv.Itoa(attempt)).Inc()
}

// RecordCircuitBreakerState implements client.Metrics.
// It resets all state gauges to 0 before setting the current state to 1
// so the active state is always unambiguous.
func (m *ClientMetrics) RecordCircuitBreakerState(_ context.Context, state string) {
	for _, s := range []string{"closed", "open", "half-open"} {
		m.circuitBreakerState.WithLabelValues(s).Set(0)
	}
	m.circuitBreakerState.WithLabelValues(state).Set(1)
}

// MCPMetrics groups the four MCP-transport-layer counters that surface the
// rate-limit / session-id failure class described in
// https://github.com/develeap/hyperping-exporter/issues/60.
//
// With hyperping-go v0.5.0+ (which propagates Mcp-Session-Id and performs
// one-shot session-loss recovery transparently), a healthy steady state is:
//   - InitializeTotal == 1 (set at startup by main.go's eager Initialize
//     through ObservedTransport; see CounterOpts.Help below for why
//     in-process transparent recoveries do not bump this counter)
//   - SessionLostTotal == 0
//   - CallRateLimited{*} == 0
//   - PartialRefreshTotal == 0 modulo legitimate per-monitor MCP outages
//
// SessionLostTotal counts ONLY cases where the SDK's one-shot recovery
// exhausted and the error bubbled to the caller. Transparent recoveries
// (success on first retry after re-init) are invisible at this layer
// because the SDK's lazy init bypasses the MCPTransport interface (calls
// its own receiver method directly).
type MCPMetrics struct {
	InitializeTotal     prometheus.Counter
	SessionLostTotal    prometheus.Counter
	CallRateLimited     *prometheus.CounterVec
	PartialRefreshTotal prometheus.Counter
	// MonitorsNotRefreshed is, per tier and per-monitor MCP metric, how
	// many monitors did not get a fresh value in the last refresh (call
	// budget, a rate-limit stop or an error); they keep their previous
	// value.
	MonitorsNotRefreshed *prometheus.GaugeVec
	// CallsDeferredTotal counts MCP calls a refresh planned but did not
	// send, because the per-project call budget had no room before the
	// refresh deadline or the refresh stopped after a rate-limit reply.
	CallsDeferredTotal prometheus.Counter
	// Freshness exports the age of the oldest per-monitor MCP value.
	Freshness *MCPFreshness
}

// NewMCPMetrics creates and registers the MCP observability counters.
// Namespace matches the exporter's chosen prefix (default "hyperping") so the
// resulting metric names are e.g. hyperping_mcp_initialize_total.
// project is emitted as a constLabel on every metric so multi-project fan-out
// keeps per-project counters distinct (Desc identity includes constLabel
// values, so registering two MCPMetrics sets does not panic). Empty project
// collapses to "default" for back-compat.
func NewMCPMetrics(registry *prometheus.Registry, namespace, project string) *MCPMetrics {
	cl := prometheus.Labels{"project": resolveProjectID(project)}
	m := &MCPMetrics{
		InitializeTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "initialize_total",
			Help:        "Number of MCP `initialize` handshakes observed through the ObservedTransport. main.go eagerly initializes once at process start, so this is `1` in steady state. Transparent session-loss recoveries inside the SDK bypass the MCPTransport interface and are NOT counted here — they appear only via SessionLostTotal (if recovery exhausts) or CallRateLimited (if a regression sends sessionless requests). A value of 0 means the eager init failed and the SDK is doing a lazy init on first tool call instead.",
			ConstLabels: cl,
		}),
		SessionLostTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "session_lost_total",
			Help:        "Number of MCP tool calls that returned ErrSessionLost after the SDK's one-shot recovery (re-initialize + retry) failed. Steady state is 0. Non-zero values mean two consecutive session expirations on the same call OR the server is rejecting newly-issued session ids. Transparent successful recoveries are NOT counted here (see InitializeTotal).",
			ConstLabels: cl,
		}),
		CallRateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "call_rate_limited_total",
			Help:        "Number of MCP tool calls rejected by the server with a rate-limit error. Steady state is 0. Non-zero indicates either the Hyperping account has burst above its tool-call budget, or (regression) the SDK is sending sessionless requests again (issue #60).",
			ConstLabels: cl,
		}, []string{"method"}),
		PartialRefreshTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "partial_refresh_total",
			Help:        "Number of cache refreshes where one or more per-monitor MCP fetches failed and the cached values were retained as graceful degradation. A non-zero rate indicates intermittent MCP-side errors not captured by InitializeTotal/SessionLostTotal/CallRateLimited.",
			ConstLabels: cl,
		}),
		MonitorsNotRefreshed: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "monitors_not_refreshed",
			Help:        "Monitors whose per-monitor MCP value (metric: response_time, mtta, anomalies) was not refreshed in the last refresh of the tier, because of the MCP call budget, the REST quota, a rate-limit reply or an error. They keep their previous value. With a budget, monitors are refreshed in turn, so this is non-zero by design on large projects; alert on hyperping_mcp_oldest_value_age_seconds instead.",
			ConstLabels: cl,
		}, []string{"tier", "metric"}),
		CallsDeferredTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace:   namespace,
			Subsystem:   "mcp",
			Name:        "calls_deferred_total",
			Help:        "MCP calls a refresh planned but did not send: the per-project call budget (--mcp-calls-per-minute, --mcp-calls-per-hour) had no room before the refresh deadline, the project's REST quota had no room beyond what REST needs, or the refresh stopped after a rate-limit reply.",
			ConstLabels: cl,
		}),
	}
	m.Freshness = newMCPFreshness(namespace, cl)
	registry.MustRegister(m.InitializeTotal, m.SessionLostTotal, m.CallRateLimited, m.PartialRefreshTotal, m.MonitorsNotRefreshed, m.CallsDeferredTotal, m.Freshness)
	return m
}
