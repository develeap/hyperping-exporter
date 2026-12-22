// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

package otelpush

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/develeap/hyperping-exporter/internal/collector"
)

type stubSource struct {
	snap    collector.Snapshot
	project string
}

func (f *stubSource) TakeSnapshot() collector.Snapshot { return f.snap }
func (f *stubSource) Project() string                  { return f.project }

func fixtureSource() []CollectorSource {
	return []CollectorSource{&stubSource{
		project: "p",
		snap:    collector.Snapshot{DataAges: map[string]float64{"hot": 1}},
	}}
}

// TestNewPusher_HTTPEndpointURLForm verifies a URL-form endpoint (the shape
// OTEL_EXPORTER_OTLP_ENDPOINT uses per the OTel spec) reaches the collector at
// <base path>/v1/metrics.
func TestNewPusher_HTTPEndpointURLForm(t *testing.T) {
	for name, basePath := range map[string]string{"no path": "", "with prefix": "/otel"} {
		t.Run(name, func(t *testing.T) {
			paths := make(chan string, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			p, err := newPusher(context.Background(), Config{
				Endpoint:  srv.URL + basePath,
				Protocol:  "http",
				Interval:  time.Hour,
				Namespace: "hyperping",
			}, fixtureSource())
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = p.Shutdown(ctx)

			select {
			case got := <-paths:
				assert.Equal(t, basePath+"/v1/metrics", got)
			case <-time.After(5 * time.Second):
				t.Fatal("collector never received an export")
			}
		})
	}
}

// TestNewPusher_GRPCEndpointURLForm verifies a URL-form gRPC endpoint dials
// the host:port inside the URL.
func TestNewPusher_GRPCEndpointURLForm(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- struct{}{}
			_ = c.Close()
		}
	}()

	p, err := newPusher(context.Background(), Config{
		Endpoint:  "http://" + ln.Addr().String(),
		Protocol:  "grpc",
		Interval:  time.Hour,
		Namespace: "hyperping",
	}, fixtureSource())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = p.Shutdown(ctx)

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("exporter never dialed the URL-form endpoint")
	}
}
