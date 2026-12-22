// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package otelpush_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/develeap/hyperping-exporter/internal/otelpush"
)

// With the producer on the same reader as the bridge, registry series appear
// alongside the snapshot gauges and no snapshot metric is exported twice.
func TestPromProducer_AlongsideBridge_NoDuplicates(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "hyperping_mcp_initialize_total", Help: "h"}))

	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(otelpush.NewPromProducer(reg)))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, otelpush.RegisterBridgeCallbacks(provider, nil, "hyperping"))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.NotNil(t, findMetric(rm, "hyperping_mcp_initialize_total"))

	seen := map[string]int{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seen[m.Name]++
		}
	}
	for n, c := range seen {
		assert.Equal(t, 1, c, "metric %s exported %d times", n, c)
	}
}

func pushBodies(t *testing.T, gatherer prometheus.Gatherer) string {
	t.Helper()
	var mu sync.Mutex
	var sb strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sb.Write(b)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p, err := otelpush.NewPusher(context.Background(), otelpush.Config{
		Endpoint: srv.URL, Protocol: "http", Insecure: true, Namespace: "hyperping",
		Interval: 50 * time.Millisecond, Gatherer: gatherer,
	}, nil)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	_ = p.Shutdown(context.Background())
	mu.Lock()
	defer mu.Unlock()
	return sb.String()
}

func TestNewPusher_GathererSeriesReachSink(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "hyperping_mcp_initialize_total", Help: "h"}))
	assert.Contains(t, pushBodies(t, reg), "hyperping_mcp_initialize_total")
}

func TestNewPusher_NilGathererUnchanged(t *testing.T) {
	assert.NotContains(t, pushBodies(t, nil), "hyperping_mcp_initialize_total")
}
