// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package otelpush

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// promScopeName is the instrumentation scope reported for series that come
// from the Prometheus registry.
const promScopeName = "hyperping-exporter/prometheus"

// promProducer is a sdkmetric.Producer that gathers a Prometheus Gatherer on
// every export and converts the families to OTLP data. It lets push-only
// deployments export the series that otherwise exist only on /metrics
// (API-client and MCP internals, build_info, project_ready, ...).
//
// Names, labels (constant and variable) and values are passed through
// unchanged, with an empty unit, so the OTLP series carry the same names as
// /metrics. A Prometheus-compatible OTLP receiver that applies name
// translation may still add suffixes, as it does for the snapshot gauges.
type promProducer struct {
	gatherer prometheus.Gatherer
	// start is the fixed start time of every cumulative series; a stable
	// value keeps counters and histograms valid for the receiver.
	start time.Time
}

// NewPromProducer returns a Producer that exports the metric families of g.
// Counters become monotonic cumulative sums, gauges and untyped metrics become
// gauges, and classic histograms become cumulative histograms. Summaries are
// skipped. A nil g produces nothing.
func NewPromProducer(g prometheus.Gatherer) sdkmetric.Producer {
	return &promProducer{gatherer: g, start: time.Now()}
}

// Produce implements sdkmetric.Producer.
func (p *promProducer) Produce(context.Context) ([]metricdata.ScopeMetrics, error) {
	if p.gatherer == nil {
		return nil, nil
	}
	mfs, err := p.gatherer.Gather()
	// Gather may return partial results together with an error. The error is
	// reported through the OTel error handler and never returned: the
	// periodic reader skips the whole export when a producer fails, which
	// would also drop the snapshot gauges, and push-only mode has no /metrics
	// fallback.
	if err != nil {
		otel.Handle(fmt.Errorf("gather prometheus registry: %w", err))
	}
	now := time.Now()
	metrics := make([]metricdata.Metrics, 0, len(mfs))
	for _, mf := range mfs {
		if m, ok := p.convert(mf, now); ok {
			metrics = append(metrics, m)
		}
	}
	if len(metrics) == 0 {
		return nil, nil
	}
	return []metricdata.ScopeMetrics{{
		Scope:   instrumentation.Scope{Name: promScopeName},
		Metrics: metrics,
	}}, nil
}

func (p *promProducer) convert(mf *dto.MetricFamily, now time.Time) (metricdata.Metrics, bool) {
	m := metricdata.Metrics{Name: mf.GetName(), Description: mf.GetHelp()}
	switch mf.GetType() {
	case dto.MetricType_COUNTER:
		dps := make([]metricdata.DataPoint[float64], 0, len(mf.Metric))
		for _, pm := range mf.Metric {
			dps = append(dps, metricdata.DataPoint[float64]{
				Attributes: attrs(pm), StartTime: p.start, Time: now, Value: pm.GetCounter().GetValue(),
			})
		}
		m.Data = metricdata.Sum[float64]{DataPoints: dps, Temporality: metricdata.CumulativeTemporality, IsMonotonic: true}
	case dto.MetricType_GAUGE, dto.MetricType_UNTYPED:
		dps := make([]metricdata.DataPoint[float64], 0, len(mf.Metric))
		for _, pm := range mf.Metric {
			v := pm.GetGauge().GetValue()
			if mf.GetType() == dto.MetricType_UNTYPED {
				v = pm.GetUntyped().GetValue()
			}
			dps = append(dps, metricdata.DataPoint[float64]{Attributes: attrs(pm), Time: now, Value: v})
		}
		m.Data = metricdata.Gauge[float64]{DataPoints: dps}
	case dto.MetricType_HISTOGRAM:
		dps := make([]metricdata.HistogramDataPoint[float64], 0, len(mf.Metric))
		for _, pm := range mf.Metric {
			h := pm.GetHistogram()
			bounds := make([]float64, 0, len(h.Bucket))
			counts := make([]uint64, 0, len(h.Bucket)+1)
			var prev uint64
			for _, b := range h.Bucket {
				if math.IsInf(b.GetUpperBound(), +1) {
					continue // implicit +Inf bucket, derived below
				}
				bounds = append(bounds, b.GetUpperBound())
				counts = append(counts, b.GetCumulativeCount()-prev)
				prev = b.GetCumulativeCount()
			}
			var overflow uint64
			if h.GetSampleCount() > prev {
				overflow = h.GetSampleCount() - prev
			}
			counts = append(counts, overflow) // +Inf overflow
			dps = append(dps, metricdata.HistogramDataPoint[float64]{
				Attributes: attrs(pm), StartTime: p.start, Time: now,
				Count: h.GetSampleCount(), Sum: h.GetSampleSum(),
				Bounds: bounds, BucketCounts: counts,
			})
		}
		m.Data = metricdata.Histogram[float64]{DataPoints: dps, Temporality: metricdata.CumulativeTemporality}
	default:
		return metricdata.Metrics{}, false // summaries are not exported
	}
	return m, true
}

func attrs(pm *dto.Metric) attribute.Set {
	kv := make([]attribute.KeyValue, 0, len(pm.Label))
	for _, l := range pm.Label {
		kv = append(kv, attribute.String(l.GetName(), l.GetValue()))
	}
	return attribute.NewSet(kv...)
}
