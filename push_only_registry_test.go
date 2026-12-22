// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/develeap/hyperping-exporter/internal/otelpush"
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

func TestBuildOTLPConfig_GathererOnlyInPushOnlyMode(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := pushOnlyCfg()
	cfg.otlpEndpoint = "collector:4317"
	cfg.otlpProtocol = "grpc"

	got := buildOTLPConfig(cfg, reg)
	assert.Nil(t, got.Gatherer, "hybrid mode keeps /metrics as the source of truth")
	assert.Equal(t, "collector:4317", got.Endpoint)
	assert.Equal(t, "hyperping", got.Namespace)

	cfg.disableMetricsEndpoint = true
	got = buildOTLPConfig(cfg, reg)
	require.NotNil(t, got.Gatherer)
	assert.Same(t, reg, got.Gatherer)
}

// internalVecDescs are the vec-based families that only appear in a gather
// after the first observation; their descriptors are checked by probing the
// registry with an identical Desc (AlreadyRegisteredError means the name,
// help, constant and variable labels all match).
func internalVecDescs(ns, project string) map[string]*prometheus.Desc {
	cl := prometheus.Labels{"project": project}
	return map[string]*prometheus.Desc{
		ns + "_client_api_call_duration_seconds": prometheus.NewDesc(ns+"_client_api_call_duration_seconds",
			"Duration of Hyperping API calls in seconds.", []string{"method", "path", "status_code"}, cl),
		ns + "_client_retry_total": prometheus.NewDesc(ns+"_client_retry_total",
			"Total number of Hyperping API call retries.", []string{"method", "path", "attempt"}, cl),
		ns + "_client_circuit_breaker_state": prometheus.NewDesc(ns+"_client_circuit_breaker_state",
			"Current circuit breaker state (1 = active). Labels: state={closed,open,half-open}.", []string{"state"}, cl),
		ns + "_mcp_call_rate_limited_total": prometheus.NewDesc(ns+"_mcp_call_rate_limited_total",
			"Number of MCP tool calls rejected by the server with a rate-limit error. Steady state is 0. Non-zero indicates either the Hyperping account has burst above its tool-call budget, or (regression) the SDK is sending sessionless requests again (issue #60).",
			[]string{"method"}, cl),
	}
}

type descProbe struct{ d *prometheus.Desc }

func (p descProbe) Describe(ch chan<- *prometheus.Desc) { ch <- p.d }
func (p descProbe) Collect(chan<- prometheus.Metric)    {}

func assertVecDescsRegistered(t *testing.T, reg *prometheus.Registry, project string) {
	t.Helper()
	for name, d := range internalVecDescs("hyperping", project) {
		err := reg.Register(descProbe{d})
		var are prometheus.AlreadyRegisteredError
		assert.ErrorAs(t, err, &are, "%s must be registered with the /metrics labels", name)
	}
}

// End to end: the push-only registry, converted by the producer next to the
// snapshot bridge on one reader, yields every internal series once with the
// names and labels of /metrics.
func TestPushOnly_ManualReader_AllInternalSeries(t *testing.T) {
	cfg := pushOnlyCfg()
	pushReg, collectors, err := buildPushRegistry(cfg, newDiscardLogger())
	require.NoError(t, err)

	normalReg := newBaseRegistry(cfg.namespace)
	_, err = buildCollectors(cfg, normalReg, newDiscardLogger())
	require.NoError(t, err)

	for _, p := range []string{"p1", "p2"} {
		assertVecDescsRegistered(t, pushReg, p)
		assertVecDescsRegistered(t, normalReg, p)
	}

	sources := make([]otelpush.CollectorSource, len(collectors))
	for i, c := range collectors {
		sources[i] = c
	}
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(otelpush.NewPromProducer(pushReg)))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, otelpush.RegisterBridgeCallbacks(provider, sources, cfg.namespace))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	seen := map[string]int{}
	attrKeys := map[string]map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen[m.Name]++
			if g, ok := m.Data.(metricdata.Gauge[float64]); ok {
				for _, dp := range g.DataPoints {
					if attrKeys[m.Name] == nil {
						attrKeys[m.Name] = map[string]bool{}
					}
					for _, kv := range dp.Attributes.ToSlice() {
						attrKeys[m.Name][string(kv.Key)] = true
					}
				}
			}
		}
	}
	for name, n := range seen {
		assert.Equal(t, 1, n, "%s exported %d times", name, n)
	}
	for _, name := range []string{
		"hyperping_build_info", "hyperping_project_ready", "hyperping_exporter_tier_disabled",
		"hyperping_mcp_initialize_total", "hyperping_mcp_session_lost_total", "hyperping_mcp_partial_refresh_total",
	} {
		assert.Contains(t, seen, name)
	}

	// Labels equal /metrics for the families that have samples without
	// observations.
	normalMFs, err := normalReg.Gather()
	require.NoError(t, err)
	for _, mf := range normalMFs {
		keys, ok := attrKeys[mf.GetName()]
		if !ok {
			continue
		}
		want := map[string]bool{}
		for _, pm := range mf.GetMetric() {
			for _, lp := range pm.GetLabel() {
				want[lp.GetName()] = true
			}
		}
		assert.Equal(t, want, keys, "labels of %s", mf.GetName())
	}
}
