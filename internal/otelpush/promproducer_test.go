// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package otelpush_test

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/develeap/hyperping-exporter/internal/otelpush"
)

func produce(t *testing.T, g prometheus.Gatherer) metricdata.ResourceMetrics {
	t.Helper()
	sm, err := otelpush.NewPromProducer(g).Produce(context.Background())
	require.NoError(t, err)
	return metricdata.ResourceMetrics{ScopeMetrics: sm}
}

func TestPromProducer_CounterBecomesMonotonicCumulativeSum(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "hyperping_mcp_call_rate_limited_total", Help: "h",
		ConstLabels: prometheus.Labels{"project": "p1"},
	}, []string{"method"})
	reg.MustRegister(c)
	c.WithLabelValues("tools/call").Add(3)

	m := findMetric(produce(t, reg), "hyperping_mcp_call_rate_limited_total")
	require.NotNil(t, m)
	sum, ok := m.Data.(metricdata.Sum[float64])
	require.True(t, ok, "got %T", m.Data)
	assert.True(t, sum.IsMonotonic)
	assert.Equal(t, metricdata.CumulativeTemporality, sum.Temporality)
	require.Len(t, sum.DataPoints, 1)
	assert.Equal(t, 3.0, sum.DataPoints[0].Value)
	v, _ := sum.DataPoints[0].Attributes.Value(attribute.Key("project"))
	assert.Equal(t, "p1", v.AsString())
	v, _ = sum.DataPoints[0].Attributes.Value(attribute.Key("method"))
	assert.Equal(t, "tools/call", v.AsString())
}

func TestPromProducer_CounterStartTimeStable(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "x_total", Help: "h"})
	reg.MustRegister(c)
	p := otelpush.NewPromProducer(reg)
	a, err := p.Produce(context.Background())
	require.NoError(t, err)
	c.Inc()
	b, err := p.Produce(context.Background())
	require.NoError(t, err)
	sa := a[0].Metrics[0].Data.(metricdata.Sum[float64]).DataPoints[0].StartTime
	sb := b[0].Metrics[0].Data.(metricdata.Sum[float64]).DataPoints[0].StartTime
	assert.False(t, sa.IsZero())
	assert.Equal(t, sa, sb)
}

func TestPromProducer_GaugeAndUntypedBecomeGauge(t *testing.T) {
	reg := prometheus.NewRegistry()
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "hyperping_build_info", Help: "h"},
		[]string{"version", "revision", "goversion"})
	reg.MustRegister(g)
	g.WithLabelValues("1.2.3", "abc", "go1.x").Set(1)
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "hyperping_project_ready", Help: "h", ConstLabels: prometheus.Labels{"project": "p1"},
	}, func() float64 { return 1 }))

	rm := produce(t, reg)
	bi := findMetric(rm, "hyperping_build_info")
	require.NotNil(t, bi)
	gauge, ok := bi.Data.(metricdata.Gauge[float64])
	require.True(t, ok, "got %T", bi.Data)
	require.Len(t, gauge.DataPoints, 1)
	assert.Equal(t, 1.0, gauge.DataPoints[0].Value)
	v, _ := gauge.DataPoints[0].Attributes.Value(attribute.Key("version"))
	assert.Equal(t, "1.2.3", v.AsString())

	pr := findMetric(rm, "hyperping_project_ready")
	require.NotNil(t, pr)
	_, ok = pr.Data.(metricdata.Gauge[float64])
	assert.True(t, ok)
}

func TestPromProducer_HistogramBucketsConvertedToPerBucketCounts(t *testing.T) {
	reg := prometheus.NewRegistry()
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "hyperping_client_api_call_duration_seconds", Help: "h",
		Buckets:     []float64{1, 5, 10},
		ConstLabels: prometheus.Labels{"project": "p1"},
	}, []string{"method"})
	reg.MustRegister(h)
	for _, v := range []float64{0.5, 0.7, 3, 7, 20, 30} { // 2 in <=1, 1 in <=5, 1 in <=10, 2 overflow
		h.WithLabelValues("GET").Observe(v)
	}

	m := findMetric(produce(t, reg), "hyperping_client_api_call_duration_seconds")
	require.NotNil(t, m)
	hist, ok := m.Data.(metricdata.Histogram[float64])
	require.True(t, ok, "got %T", m.Data)
	assert.Equal(t, metricdata.CumulativeTemporality, hist.Temporality)
	require.Len(t, hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	assert.Equal(t, []float64{1, 5, 10}, dp.Bounds)
	assert.Equal(t, []uint64{2, 1, 1, 2}, dp.BucketCounts)
	assert.Equal(t, uint64(6), dp.Count)
	assert.InDelta(t, 61.2, dp.Sum, 1e-9)
	v, _ := dp.Attributes.Value(attribute.Key("project"))
	assert.Equal(t, "p1", v.AsString())
}

func TestPromProducer_SummarySkipped(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := prometheus.NewSummary(prometheus.SummaryOpts{Name: "s_seconds", Help: "h"})
	reg.MustRegister(s)
	s.Observe(1)
	reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "g", Help: "h"}))

	rm := produce(t, reg)
	assert.Nil(t, findMetric(rm, "s_seconds"))
	assert.NotNil(t, findMetric(rm, "g"))
}

type errGatherer struct{}

func (errGatherer) Gather() ([]*dto.MetricFamily, error) { return nil, errors.New("boom") }

func TestPromProducer_GatherErrorSurfaced(t *testing.T) {
	sm, err := otelpush.NewPromProducer(errGatherer{}).Produce(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
	assert.Empty(t, sm)
}

func TestPromProducer_NilGathererProducesNothing(t *testing.T) {
	sm, err := otelpush.NewPromProducer(nil).Produce(context.Background())
	require.NoError(t, err)
	assert.Empty(t, sm)
}
