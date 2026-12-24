package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hyperping/hyperping-go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/develeap/hyperping-exporter/internal/collector"
)

// The quota transport sits under the SDK's auth and TLS wrapping: the API
// key still reaches the server, and the response's ratelimit header still
// reaches the quota gauges.
func TestAPIQuota_ThroughSDKClient(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("ratelimit", `"2000-in-1hr"; r=1825; t=2315`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	reg := prometheus.NewRegistry()
	q := collector.NewAPIQuota(reg, "hyperping", "core")
	var first int
	q.OnFirstObservation(func(limit int) { first = limit })
	c := hyperping.NewClient("sk_test", hyperping.WithBaseURL(srv.URL), hyperping.WithNoCircuitBreaker(),
		hyperping.WithHTTPClient(&http.Client{Transport: q.Transport(newPooledTransport(), true)}))
	_, err := c.ListMonitors(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "Bearer sk_test", gotAuth)
	assert.Equal(t, 2000, first)
	assert.Equal(t, 1825.0, gaugeValue(t, reg, "hyperping_api_rate_limit_remaining"))
}

func gaugeValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}
