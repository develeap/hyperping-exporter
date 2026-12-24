package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
		// The format the production API sends.
		w.Header().Set("ratelimit", "limit=2000, remaining=1825, reset=2315")
		w.Header().Set("ratelimit-policy", "2000;w=3600")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	reg := prometheus.NewRegistry()
	q := collector.NewAPIQuota(reg, "hyperping", "core")
	var first int
	q.OnFirstObservation(func(limit int) { first = limit })
	c := newProjectAPIClient("sk_test", q, hyperping.WithBaseURL(srv.URL), hyperping.WithNoCircuitBreaker())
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

// The MCP transport is wired the same way: the API key reaches the server
// and the header reaches the quota.
func TestAPIQuota_ThroughSDKMCPTransport(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("ratelimit", "limit=800, remaining=537, reset=790")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"t","version":"1"}}}`))
	}))
	defer srv.Close()

	reg := prometheus.NewRegistry()
	q := collector.NewAPIQuota(reg, "hyperping", "infra")
	tr, err := newProjectMCPTransport("sk_test", srv.URL, q)
	require.NoError(t, err)
	_, _ = tr.Initialize(context.Background())

	assert.Equal(t, "Bearer sk_test", gotAuth)
	assert.Equal(t, 537.0, gaugeValue(t, reg, "hyperping_api_rate_limit_remaining"))
}

// Neither client follows redirects: the SDK sets the API key on every
// request with no host pinning, so a cross-host 3xx would carry it.
func TestProjectClients_DoNotFollowRedirects(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirect.Close()

	q := collector.NewAPIQuota(prometheus.NewRegistry(), "hyperping", "p")
	c := newProjectAPIClient("sk_test", q, hyperping.WithBaseURL(redirect.URL), hyperping.WithNoCircuitBreaker(), hyperping.WithMaxRetries(0))
	_, _ = c.ListMonitors(context.Background())
	tr, err := newProjectMCPTransport("sk_test", redirect.URL, q)
	require.NoError(t, err)
	_, _ = tr.Initialize(context.Background())

	assert.False(t, leaked.Load(), "the API key followed a redirect to another host")
}

// A custom --mcp-url (or per-project mcpUrl) outside Hyperping receives the
// project's API key: warn at startup.
func TestLogCustomMCPURL(t *testing.T) {
	cfg := config{projects: []projectConfig{
		{ID: "default"},
		{ID: "hp", MCPURL: "https://api.hyperping.io/v1/mcp"},
		{ID: "hp2", MCPURL: "https://mcp.hyperping.com/v1/mcp"},
		{ID: "dev", MCPURL: "http://localhost:8080/mcp"},
		{ID: "proxy", MCPURL: "https://mcp-proxy.example.com/v1/mcp"},
		{ID: "trick", MCPURL: "https://hyperping.io.evil.example/mcp"},
	}}
	var buf strings.Builder
	logCustomMCPURL(cfg, jsonLoggerTo(&buf))
	out := buf.String()
	assert.Equal(t, 2, strings.Count(out, `"level":"WARN"`), out)
	assert.Contains(t, out, `"project":"proxy"`)
	assert.Contains(t, out, `"project":"trick"`)
	assert.Contains(t, out, "mcp-proxy.example.com")
}
