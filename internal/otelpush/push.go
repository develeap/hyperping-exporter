// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

// Package otelpush drives periodic OTLP metric export from one or more
// Hyperping Collectors. It wraps the OTel Go SDK periodic reader and
// registers async gauge callbacks that read from the Collector's cached
// snapshot on every export tick.
package otelpush

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/develeap/hyperping-exporter/internal/collector"
)

// Config holds the OTLP push configuration.
type Config struct {
	// Endpoint is the gRPC or HTTP endpoint of the OTel collector, either
	// host:port ("localhost:4317") or a URL ("http://localhost:4318"). For
	// the HTTP protocol a URL is a base URL; "/v1/metrics" is appended.
	Endpoint string
	// Protocol selects the transport: "grpc" (default) or "http".
	// Case-insensitive; any other value is rejected by NewPusher.
	Protocol string
	// Headers are key=value pairs appended to every export request.
	// Used for auth tokens (e.g. "Authorization=Bearer <token>").
	Headers map[string]string
	// Interval is the push cadence. Zero falls back to 60 seconds.
	Interval time.Duration
	// Insecure disables TLS verification. Intended for dev/localhost only.
	Insecure bool
	// Namespace is the metric name prefix, e.g. "hyperping". It is used as
	// both the OTel instrumentation scope name and the metric name prefix.
	Namespace string
	// Gatherer, when non-nil, is gathered on every export and its metric
	// families are exported alongside the collector snapshot gauges (see
	// NewPromProducer). Nil keeps the snapshot-only behaviour.
	Gatherer prometheus.Gatherer
}

// CollectorSource is the interface the bridge uses to read per-collector
// snapshot data. *collector.Collector satisfies it after WI-3.
// It is exported so tests can provide their own implementation.
type CollectorSource interface {
	TakeSnapshot() collector.Snapshot
	Project() string
}

// Pusher drives periodic OTLP metric export. Create it with NewPusher and
// call Shutdown when the process exits.
type Pusher struct {
	provider *sdkmetric.MeterProvider
}

// NewPusher creates a MeterProvider backed by an OTLP exporter and registers
// async gauge callbacks that read from the supplied collectors on every
// export tick.
//
// cfg.Protocol must be "grpc" or "http" (case-insensitive); any other value
// returns an error. The returned Pusher must be shut down via Shutdown.
func NewPusher(ctx context.Context, cfg Config, colls []*collector.Collector) (*Pusher, error) {
	sources := make([]CollectorSource, len(colls))
	for i, c := range colls {
		sources[i] = c
	}
	return newPusher(ctx, cfg, sources)
}

func newPusher(ctx context.Context, cfg Config, sources []CollectorSource) (*Pusher, error) {
	exp, err := newExporter(ctx, cfg)
	if err != nil {
		return nil, err
	}

	interval := cfg.Interval
	if interval <= 0 {
		interval = 60 * time.Second
	}

	readerOpts := []sdkmetric.PeriodicReaderOption{sdkmetric.WithInterval(interval)}
	if cfg.Gatherer != nil {
		readerOpts = append(readerOpts, sdkmetric.WithProducer(NewPromProducer(cfg.Gatherer)))
	}
	reader := sdkmetric.NewPeriodicReader(exp, readerOpts...)
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	if err := RegisterBridgeCallbacks(provider, sources, cfg.Namespace); err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = provider.Shutdown(shutdownCtx)
		return nil, fmt.Errorf("register bridge callbacks: %w", err)
	}

	return &Pusher{provider: provider}, nil
}

// Shutdown flushes buffered metrics and closes the underlying MeterProvider.
// Call it during graceful shutdown before the process exits.
func (p *Pusher) Shutdown(ctx context.Context) error {
	return p.provider.Shutdown(ctx)
}

// newExporter constructs the appropriate OTLP exporter based on cfg.Protocol.
func newExporter(ctx context.Context, cfg Config) (sdkmetric.Exporter, error) {
	switch strings.ToLower(cfg.Protocol) {
	case "grpc":
		return newGRPCExporter(ctx, cfg)
	case "http":
		return newHTTPExporter(ctx, cfg)
	default:
		return nil, fmt.Errorf("unsupported OTLP protocol %q: must be \"grpc\" or \"http\"", cfg.Protocol)
	}
}

func newGRPCExporter(ctx context.Context, cfg Config) (sdkmetric.Exporter, error) {
	var opts []otlpmetricgrpc.Option
	if strings.Contains(cfg.Endpoint, "://") {
		// URL form (OTEL_EXPORTER_OTLP_ENDPOINT spec shape); the scheme
		// selects TLS, the path is irrelevant to gRPC.
		opts = append(opts, otlpmetricgrpc.WithEndpointURL(cfg.Endpoint))
	} else {
		opts = append(opts, otlpmetricgrpc.WithEndpoint(cfg.Endpoint))
	}
	if cfg.Insecure {
		opts = append(opts, otlpmetricgrpc.WithInsecure())
	}
	if len(cfg.Headers) > 0 {
		opts = append(opts, otlpmetricgrpc.WithHeaders(cfg.Headers))
	}
	return otlpmetricgrpc.New(ctx, opts...)
}

func newHTTPExporter(ctx context.Context, cfg Config) (sdkmetric.Exporter, error) {
	var opts []otlpmetrichttp.Option
	if strings.Contains(cfg.Endpoint, "://") {
		// URL form: per the OTel spec the generic endpoint is a base URL and
		// the signal path is appended to it. WithEndpointURL uses the path
		// verbatim, so append it here.
		u, err := url.Parse(cfg.Endpoint)
		if err != nil {
			// Not %w: url.Error's text repeats the whole input, userinfo
			// included.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return nil, fmt.Errorf("invalid OTLP endpoint %q: %v", RedactEndpoint(cfg.Endpoint), err)
		}
		u.Path = strings.TrimRight(u.Path, "/") + "/v1/metrics"
		opts = append(opts, otlpmetrichttp.WithEndpointURL(u.String()))
	} else {
		opts = append(opts, otlpmetrichttp.WithEndpoint(cfg.Endpoint))
	}
	if cfg.Insecure {
		opts = append(opts, otlpmetrichttp.WithInsecure())
	}
	if len(cfg.Headers) > 0 {
		opts = append(opts, otlpmetrichttp.WithHeaders(cfg.Headers))
	}
	return otlpmetrichttp.New(ctx, opts...)
}

// RedactEndpoint returns an OTLP endpoint safe for logs and errors: any
// "user[:password]@" before the host is removed, for URL ("scheme://...")
// and host:port forms, even when the rest does not parse.
func RedactEndpoint(endpoint string) string {
	prefix, rest := "", endpoint
	if i := strings.Index(endpoint, "://"); i != -1 {
		prefix, rest = endpoint[:i+3], endpoint[i+3:]
	}
	authority, _, _ := strings.Cut(rest, "/")
	if at := strings.LastIndex(authority, "@"); at != -1 {
		rest = rest[at+1:]
	}
	return prefix + rest
}
