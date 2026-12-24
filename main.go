// Copyright (c) 2026 Develeap
// SPDX-License-Identifier: MIT

// Command hyperping-exporter is a Prometheus exporter for the Hyperping
// monitoring service. It serves Hyperping monitor health, SLA, outage, and
// MCP-derived metrics on /metrics.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/exporter-toolkit/web"
	"gopkg.in/yaml.v3"

	hyperping "github.com/hyperping/hyperping-go"
	"github.com/develeap/hyperping-exporter/internal/collector"
	"github.com/develeap/hyperping-exporter/internal/otelpush"
)

var version = "dev"
var revision = "unknown"

func main() {
	os.Exit(run())
}

type config struct {
	listenAddr         string
	metricsPath        string
	apiKey             string
	apiKeyFile         string
	projectsFile       string
	cacheTTL           time.Duration
	cacheMode          string
	hotTTL             time.Duration
	warmTTL            time.Duration
	coldTTL            time.Duration
	logLevel           string
	logFormat          string
	webConfigFile      string
	namespace          string
	mcpURL             string
	excludeNamePattern string
	excludeNameRx      *regexp.Regexp

	otlpEndpoint string
	otlpProtocol string
	otlpHeaders  string
	otlpInterval time.Duration
	otlpInsecure bool

	periods                string // raw --periods value (single-key mode); parsed into projects[0].Periods
	disableMetricsEndpoint bool

	// MCP call budget per project (0 disables that window). Hyperping
	// documents 60 tool calls a minute and 600 an hour per project; the
	// defaults leave room for other MCP clients on the same project.
	mcpCallsPerMinute int
	mcpCallsPerHour   int

	// projects is the resolved list of per-project configurations. The
	// legacy single-key path (--api-key / --api-key-file / HYPERPING_API_KEY
	// without --projects-file) synthesises a single entry with ID="default"
	// so downstream code can iterate a non-empty list unconditionally.
	projects []projectConfig
}

// projectConfig is one entry in cfg.projects. ID is the Prometheus
// `project` constLabel value emitted on every series sourced from this
// project's Collector. MCPURL and ExcludeNamePattern are per-project
// overrides; when empty, the globals (--mcp-url / --exclude-name-pattern)
// apply. ExcludeRx is the compiled form of ExcludeNamePattern, populated
// by loadProjectsFile (or by parseConfigOut for the legacy single-key
// synthesised project) so buildCollectors does not re-compile the same
// pattern N+1 times when every project falls back to the global value.
type projectConfig struct {
	ID                 string         `yaml:"id"`
	APIKey             string         `yaml:"apiKey"`
	APIKeyFile         string         `yaml:"apiKeyFile"`
	MCPURL             string         `yaml:"mcpUrl"`
	ExcludeNamePattern string         `yaml:"excludeNamePattern"`
	ExcludeRx          *regexp.Regexp `yaml:"-"`

	// Cache carries optional per-project tier overrides. A nil pointer
	// (no cache: block in YAML) inherits every global value byte-for-byte,
	// which is the backward-compat path for upgrades from chart 1.6.x.
	// See projectCacheOverride for the per-field pointer semantics. The
	// yaml tag carries no omitempty: that flag only affects encode, and we
	// only decode here.
	Cache *projectCacheOverride `yaml:"cache"`

	// Periods is the optional list of SLA report windows that
	// period-bearing metrics (sla_ratio, downtime_seconds, outages,
	// longest_outage_seconds, mttr_seconds, mtta_seconds,
	// tenant_avg_sla_ratio) are fanned out over for this project.
	//
	// Allowed tokens: "24h", "7d", "30d", "90d", "365d".
	//
	// Absent or empty list resolves to ["24h"] at load time so existing
	// projects-file YAML byte-identical to chart 1.7.x continues to emit
	// only the legacy 24h series.
	//
	// Period -> tier mapping is enforced at emission time:
	//   - "24h"                       -> warm tier
	//   - "7d", "30d", "90d", "365d"  -> cold tier
	// A period whose mapped tier is disabled on this project (via the
	// cache: block) emits no series for that period; this is the same
	// "tier-disabled" semantic introduced in chart 1.7.0.
	Periods []string `yaml:"periods"`

	// MCPCallsPerMinute / MCPCallsPerHour optionally override the global
	// --mcp-calls-per-minute / --mcp-calls-per-hour for this project
	// (Hyperping quotas differ per project). Pointers: absent inherits
	// the global value, 0 disables that limit.
	MCPCallsPerMinute *int `yaml:"mcpCallsPerMinute"`
	MCPCallsPerHour   *int `yaml:"mcpCallsPerHour"`
}

// effectiveMCPCallBudget returns the MCP call limits for project p: its own
// override when set, otherwise the global flag values.
func effectiveMCPCallBudget(p projectConfig, cfg config) (perMinute, perHour int) {
	perMinute, perHour = cfg.mcpCallsPerMinute, cfg.mcpCallsPerHour
	if p.MCPCallsPerMinute != nil {
		perMinute = *p.MCPCallsPerMinute
	}
	if p.MCPCallsPerHour != nil {
		perHour = *p.MCPCallsPerHour
	}
	return perMinute, perHour
}

// projectCacheOverride is one optional `cache:` block on a project entry.
// Every field is a pointer because the override must distinguish absent
// (inherit the global) from present-and-zero (the operator explicitly set
// "0s" or false, an arguably misconfigured but valid value). Value-typed
// time.Duration / bool would collapse those two cases onto the zero value
// and silently lose the "inherit" signal.
//
//   - <tier>TTL    pointer: when non-nil, overrides the global TTL for
//     that tier on this project only.
//   - <tier>Enabled pointer: when non-nil and false, skips that tier's
//     ticker entirely for this project (no goroutine launched, no API
//     calls, no series emitted for that tier).
//
// Constraint: HotEnabled may be true or unset (defaults true). HotEnabled
// pointing to false is rejected at parse time: a project with HOT
// disabled produces no scrape at all, which is a misconfiguration.
type projectCacheOverride struct {
	HotTTL      *time.Duration `yaml:"hotTTL"`
	WarmTTL     *time.Duration `yaml:"warmTTL"`
	ColdTTL     *time.Duration `yaml:"coldTTL"`
	HotEnabled  *bool          `yaml:"hotEnabled"`
	WarmEnabled *bool          `yaml:"warmEnabled"`
	ColdEnabled *bool          `yaml:"coldEnabled"`
}

// effectiveTierTTLs returns the resolved (hot, warm, cold) tier TTLs for
// the given project, falling back to the global cfg.{hot,warm,cold}TTL
// when the project's cache block omits a field or is absent entirely.
// The function is total: it never returns a zero Duration when the
// global is set, so callers can plug the result straight into
// WithTierTTLs.
func effectiveTierTTLs(p projectConfig, cfg config) (hot, warm, cold time.Duration) {
	hot = cfg.hotTTL
	warm = cfg.warmTTL
	cold = cfg.coldTTL
	if p.Cache == nil {
		return
	}
	if p.Cache.HotTTL != nil {
		hot = *p.Cache.HotTTL
	}
	if p.Cache.WarmTTL != nil {
		warm = *p.Cache.WarmTTL
	}
	if p.Cache.ColdTTL != nil {
		cold = *p.Cache.ColdTTL
	}
	return
}

// effectiveTierEnabled returns the resolved (hot, warm, cold) tier enable
// flags for the given project. Defaults are (true, true, true); only a
// non-nil cache.<tier>Enabled pointer of value false flips a flag.
// HotEnabled is enforced as true at parse time, so the returned hot is
// always true in normal operation.
func effectiveTierEnabled(p projectConfig) (hot, warm, cold bool) {
	hot, warm, cold = true, true, true
	if p.Cache == nil {
		return
	}
	if p.Cache.HotEnabled != nil {
		hot = *p.Cache.HotEnabled
	}
	if p.Cache.WarmEnabled != nil {
		warm = *p.Cache.WarmEnabled
	}
	if p.Cache.ColdEnabled != nil {
		cold = *p.Cache.ColdEnabled
	}
	return
}

// reProjectID is the alphabet for project ids. It matches the tenant
// regex used in the collector so the `project` constLabel cannot inject
// characters that downstream label matchers (recording-rules, alert
// selectors) cannot escape.
var reProjectID = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

// allowedPeriods is the closed set of accepted tokens for projectConfig.Periods.
// Operators picking a window outside this set get a parse-time error rather
// than a silent omit; an unknown token would otherwise build a Desc with a
// label value the rest of the pipeline never references.
var allowedPeriods = map[string]struct{}{
	"24h":  {},
	"7d":   {},
	"30d":  {},
	"90d":  {},
	"365d": {},
}

// defaultPeriods is the resolved value of Periods when the projects-file
// omits the field or supplies an empty list. Picked as a single-element
// slice (not an empty slice) so the downstream fan-out loop always runs at
// least once and the rendered metric set stays byte-identical to chart
// 1.7.x for any pre-existing projects-file.
var defaultPeriods = []string{"24h"}

// defaultSingleKeyPeriods is the period set used in single-key mode when
// --periods / HYPERPING_PERIODS is unset. It matches what the exporter
// emitted before multi-period support (1.7.x hardcoded 24h + 7d + 30d), so
// the 7d/30d SLA series and hyperping_tenant_health_score (which needs 30d
// reports) are not silently lost on upgrade. projects-file mode keeps the
// cheaper defaultPeriods because each entry opts in explicitly there.
var defaultSingleKeyPeriods = []string{"24h", "7d", "30d"}

// parsePeriodsList splits a comma-separated --periods value and validates it
// through resolvePeriods. An empty value yields defaultSingleKeyPeriods.
func parsePeriodsList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return append([]string(nil), defaultSingleKeyPeriods...), nil
	}
	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return resolvePeriods(parts)
}

// resolvePeriods returns the effective periods slice for a project,
// applying the default + validation policy:
//
//   - nil or empty Periods -> defaultPeriods (["24h"]).
//   - Any token outside allowedPeriods -> error with the offending token.
//   - Duplicate tokens collapse to a single entry preserving first-seen
//     order. We dedupe rather than reject because the YAML decode path can
//     accept the same key twice in different overlay layers; an error
//     would penalize a legitimate operator workflow.
//
// The slice returned is a fresh allocation so the caller can mutate it
// without aliasing the input.
func resolvePeriods(in []string) ([]string, error) {
	if len(in) == 0 {
		// Return a defensive copy so callers can append without aliasing
		// the package-level defaultPeriods.
		out := make([]string, len(defaultPeriods))
		copy(out, defaultPeriods)
		return out, nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		if _, ok := allowedPeriods[p]; !ok {
			return nil, fmt.Errorf("invalid period %q: allowed values are 24h, 7d, 30d, 90d, 365d", p)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out, nil
}

// periodToTier maps a period token to the cache tier the period's data
// lives on. The mapping is fixed by D2 of the multi-period design:
//
//	24h                  -> warm
//	7d, 30d, 90d, 365d   -> cold
//
// Periods not in allowedPeriods produce the empty string; callers should
// have validated the token via resolvePeriods first.
func periodToTier(period string) string {
	switch period {
	case "24h":
		return "warm"
	case "7d", "30d", "90d", "365d":
		return "cold"
	default:
		return ""
	}
}

// parseConfig is the production entry point; it writes diagnostics to os.Stderr.
// Tests call parseConfigOut directly so they can capture the deprecation
// warning without racing on the real stderr.
func parseConfig() (config, bool) {
	return parseConfigOut(os.Stderr)
}

// parseConfigOut parses CLI flags + env vars and resolves the API key from one
// of three sources, in this priority order:
//  1. --api-key-file <path> (recommended: file is readable only by the
//     exporter user, never appears in /proc/<pid>/cmdline).
//  2. HYPERPING_API_KEY env var (recommended for container runtimes).
//  3. --api-key <key> (DEPRECATED: leaks via ps/proc; emits a stderr warning
//     and best-effort scrubs os.Args after parse).
//
// stderr is an io.Writer so tests can capture warnings deterministically.
func parseConfigOut(stderr io.Writer) (config, bool) {
	var cfg config
	flag.StringVar(&cfg.listenAddr, "listen-address", ":9312", "Address to listen on for metrics")
	flag.StringVar(&cfg.metricsPath, "metrics-path", "/metrics", "Path under which to expose metrics")
	flag.StringVar(&cfg.apiKey, "api-key", "",
		"DEPRECATED: Hyperping API key (visible via /proc/<pid>/cmdline). Prefer HYPERPING_API_KEY or --api-key-file.")
	flag.StringVar(&cfg.apiKeyFile, "api-key-file", "",
		"Path to a file containing the Hyperping API key (one trailing newline is stripped).")
	flag.DurationVar(&cfg.cacheTTL, "cache-ttl", 60*time.Second, "How often to refresh data from the API (legacy mode only)")
	flag.StringVar(&cfg.cacheMode, "cache-mode", "legacy", `Cache refresh strategy: "legacy" (single ticker, default) or "tiered" (three independent HOT/WARM/COLD tickers; see docs/tiered-cache-design.md)`)
	flag.DurationVar(&cfg.hotTTL, "hot-ttl", 60*time.Second, "Tiered mode HOT-tier refresh interval (only honored when --cache-mode=tiered)")
	flag.DurationVar(&cfg.warmTTL, "warm-ttl", 5*time.Minute, "Tiered mode WARM-tier refresh interval (only honored when --cache-mode=tiered)")
	flag.DurationVar(&cfg.coldTTL, "cold-ttl", 15*time.Minute, "Tiered mode COLD-tier refresh interval (only honored when --cache-mode=tiered)")
	flag.StringVar(&cfg.logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&cfg.logFormat, "log-format", "text", "Log format (text, json)")
	flag.StringVar(&cfg.webConfigFile, "web.config.file", "", "Path to web config (TLS/basic-auth). See https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md")
	flag.StringVar(&cfg.namespace, "namespace", "", `Metric name prefix (env: HYPERPING_EXPORTER_NAMESPACE, default: "hyperping")`)
	flag.StringVar(&cfg.mcpURL, "mcp-url", "", "Custom Hyperping MCP server URL (default: https://api.hyperping.io/v1/mcp)")
	flag.StringVar(&cfg.excludeNamePattern, "exclude-name-pattern", "", "RE2 regex; monitors whose name matches are excluded from all metrics and tenant aggregates")
	flag.StringVar(&cfg.projectsFile, "projects-file", "", "Path to a YAML list of {id, apiKey|apiKeyFile, mcpUrl?, excludeNamePattern?} entries. Mutually exclusive with --api-key/--api-key-file/HYPERPING_API_KEY. Env: HYPERPING_PROJECTS_FILE.")
	flag.StringVar(&cfg.otlpEndpoint, "otlp-endpoint", "", `OTLP collector endpoint (e.g. localhost:4317). When set, metrics are pushed via OTLP in addition to /metrics. Env: OTEL_EXPORTER_OTLP_ENDPOINT.`)
	flag.StringVar(&cfg.otlpProtocol, "otlp-protocol", "grpc", `OTLP transport protocol: "grpc" (default), "http" or "http/protobuf" (alias of http). Env: OTEL_EXPORTER_OTLP_PROTOCOL.`)
	flag.StringVar(&cfg.otlpHeaders, "otlp-headers", "", `Comma-separated key=value pairs for OTLP request headers (e.g. "Authorization=Bearer tok"). Env: OTEL_EXPORTER_OTLP_HEADERS.`)
	flag.DurationVar(&cfg.otlpInterval, "otlp-interval", 60*time.Second, "OTLP push interval.")
	flag.BoolVar(&cfg.otlpInsecure, "otlp-insecure", false, "Disable TLS for OTLP transport (dev/localhost only). Env: OTEL_EXPORTER_OTLP_INSECURE.")
	flag.IntVar(&cfg.mcpCallsPerMinute, "mcp-calls-per-minute", 50, "Most MCP tool calls per project in any minute (Hyperping allows 60). 0 disables this limit. Env: HYPERPING_MCP_CALLS_PER_MINUTE.")
	flag.IntVar(&cfg.mcpCallsPerHour, "mcp-calls-per-hour", 450, "Most MCP tool calls per project in any hour (Hyperping allows 600, and MCP calls also count toward the 800/h REST quota). Sets how many per-monitor MCP values each refresh can update; the rest keep their previous value and are refreshed in turn. 0 disables this limit. Env: HYPERPING_MCP_CALLS_PER_HOUR.")
	flag.StringVar(&cfg.periods, "periods", "", `Comma-separated SLA report windows for single-key mode (allowed: 24h,7d,30d,90d,365d; default "24h,7d,30d"). hyperping_tenant_health_score requires 30d. Not valid with --projects-file (set periods per project). Env: HYPERPING_PERIODS.`)
	flag.BoolVar(&cfg.disableMetricsEndpoint, "disable-metrics-endpoint", false, "Skip the Prometheus HTTP metrics endpoint entirely. Requires --otlp-endpoint. Push-only mode exports the monitor metrics plus API-client and MCP internals, build_info, project_ready and exporter_tier_disabled over OTLP; process_* and go_* are not exported. Env: HYPERPING_DISABLE_METRICS_ENDPOINT.")
	flag.Parse()

	// HYPERPING_PROJECTS_FILE env fallback (mirrors --api-key/HYPERPING_API_KEY pattern).
	if cfg.projectsFile == "" {
		cfg.projectsFile = os.Getenv("HYPERPING_PROJECTS_FILE")
	}

	// OTLP env fallbacks per OTEL_EXPORTER_OTLP_* convention.
	if cfg.otlpEndpoint == "" {
		cfg.otlpEndpoint = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	if cfg.otlpProtocol == "grpc" && os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL") != "" {
		cfg.otlpProtocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	// Prefer the metrics-specific variable, per the OTel spec. Headers
	// usually carry credentials, so the env route keeps them off the CLI.
	if cfg.otlpHeaders == "" {
		cfg.otlpHeaders = os.Getenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS")
	}
	if cfg.otlpHeaders == "" {
		cfg.otlpHeaders = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
	}
	if !cfg.otlpInsecure && os.Getenv("OTEL_EXPORTER_OTLP_INSECURE") == "true" {
		cfg.otlpInsecure = true
	}
	if cfg.periods == "" {
		cfg.periods = os.Getenv("HYPERPING_PERIODS")
	}
	setFlags := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
	for _, b := range []struct {
		name, env string
		dst       *int
	}{
		{"mcp-calls-per-minute", "HYPERPING_MCP_CALLS_PER_MINUTE", &cfg.mcpCallsPerMinute},
		{"mcp-calls-per-hour", "HYPERPING_MCP_CALLS_PER_HOUR", &cfg.mcpCallsPerHour},
	} {
		if v := os.Getenv(b.env); v != "" && !setFlags[b.name] {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "error: invalid %s %q: must be a whole number (--%s)\n", b.env, v, b.name)
				return cfg, false
			}
			*b.dst = n
		}
		if *b.dst < 0 {
			_, _ = fmt.Fprintf(stderr, "error: invalid --%s %d: must be >= 0 (0 disables the limit)\n", b.name, *b.dst)
			return cfg, false
		}
	}
	envDisable := os.Getenv("HYPERPING_DISABLE_METRICS_ENDPOINT")
	if !cfg.disableMetricsEndpoint && (envDisable == "true" || envDisable == "1") {
		cfg.disableMetricsEndpoint = true
	}

	// Mutual exclusion: --api-key / --api-key-file / HYPERPING_API_KEY
	// cannot combine with --projects-file. Letting both through would
	// silently shadow one source; explicit refusal forces operators to
	// pick one mode.
	envAPIKey := os.Getenv("HYPERPING_API_KEY")
	if cfg.projectsFile != "" && (cfg.apiKey != "" || cfg.apiKeyFile != "" || envAPIKey != "") {
		_, _ = fmt.Fprintln(stderr, "error: --projects-file is mutually exclusive with --api-key / --api-key-file / HYPERPING_API_KEY; pick one configuration source")
		return cfg, false
	}

	// Resolve the API key. Precedence: --api-key-file > HYPERPING_API_KEY > --api-key.
	// --api-key remains supported for one deprecation cycle to avoid breaking
	// existing deployments mid-upgrade; using it emits a stderr warning and
	// triggers best-effort os.Args scrubbing so /proc/<pid>/cmdline no longer
	// carries the secret. Process accounting or kernel logs that captured argv
	// before this scrub are still a leak, hence "best-effort".
	apiKeyFromFlag := cfg.apiKey
	// projectsFile mode skips the single-key resolution path entirely; the
	// per-project keys are loaded later from the YAML.
	if cfg.projectsFile == "" {
		if cfg.apiKeyFile != "" {
			data, err := os.ReadFile(cfg.apiKeyFile)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "error: read --api-key-file %q: %v\n", cfg.apiKeyFile, err)
				return cfg, false
			}
			// Strip any trailing CR/LF combo so Unix LF, Windows CRLF, and
			// classic-Mac CR endings all yield the same key. Multiple trailing
			// newlines (e.g. "key\n\n" from a here-doc) are also tolerated.
			// Internal and leading whitespace is preserved verbatim.
			cfg.apiKey = strings.TrimRight(string(data), "\r\n")
		} else if cfg.apiKey == "" {
			cfg.apiKey = os.Getenv("HYPERPING_API_KEY")
		}
	}
	if cfg.projectsFile == "" && cfg.apiKey == "" {
		_, _ = fmt.Fprintln(stderr, "error: API key required (use HYPERPING_API_KEY, --api-key-file, --api-key, or --projects-file)")
		return cfg, false
	}
	if apiKeyFromFlag != "" {
		_, _ = fmt.Fprintln(stderr, "warning: --api-key is DEPRECATED and exposes the secret via /proc/<pid>/cmdline; "+
			"use HYPERPING_API_KEY or --api-key-file instead. Scrubbing os.Args is best-effort; "+
			"process accounting or kernel logs may still have captured the original argv.")
		os.Args = sanitizeArgs(os.Args, apiKeyFromFlag)
	}
	if cfg.namespace == "" {
		cfg.namespace = os.Getenv("HYPERPING_EXPORTER_NAMESPACE")
	}
	if cfg.namespace == "" {
		cfg.namespace = "hyperping"
	}
	if err := validateNamespace(cfg.namespace); err != nil {
		_, _ = fmt.Fprintf(stderr, "error: invalid namespace: %v\n", err)
		return cfg, false
	}
	if cfg.mcpURL != "" {
		if !isAllowedMCPURL(cfg.mcpURL) {
			_, _ = fmt.Fprintf(stderr, "error: invalid mcp-url %q: must start with \"https://\" (or \"http://localhost\" for dev)\n", cfg.mcpURL)
			return cfg, false
		}
	}
	// time.NewTicker panics on non-positive durations; fail at boot instead.
	if cfg.cacheTTL <= 0 {
		_, _ = fmt.Fprintf(stderr, "error: invalid --cache-ttl %s: must be > 0\n", cfg.cacheTTL)
		return cfg, false
	}
	// Validate --cache-mode (case-insensitive) so an unrecognised value
	// fails fast at boot rather than silently falling back to one of the
	// two valid modes. Same shape as validateNamespace's negative path.
	switch strings.ToLower(cfg.cacheMode) {
	case "legacy", "tiered":
		cfg.cacheMode = strings.ToLower(cfg.cacheMode)
	default:
		_, _ = fmt.Fprintf(stderr, "error: invalid --cache-mode %q: must be \"legacy\" or \"tiered\"\n", cfg.cacheMode)
		return cfg, false
	}
	if cfg.cacheMode == "tiered" {
		for _, t := range []struct {
			flag string
			ttl  time.Duration
		}{{"--hot-ttl", cfg.hotTTL}, {"--warm-ttl", cfg.warmTTL}, {"--cold-ttl", cfg.coldTTL}} {
			if t.ttl <= 0 {
				_, _ = fmt.Fprintf(stderr, "error: invalid %s %s: must be > 0\n", t.flag, t.ttl)
				return cfg, false
			}
		}
	}
	if cfg.excludeNamePattern != "" {
		rx, err := regexp.Compile(cfg.excludeNamePattern)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: invalid --exclude-name-pattern %q: %v\n", cfg.excludeNamePattern, err)
			return cfg, false
		}
		cfg.excludeNameRx = rx
	}
	if cfg.otlpEndpoint != "" {
		switch strings.ToLower(cfg.otlpProtocol) {
		case "grpc":
			cfg.otlpProtocol = "grpc"
		case "http", "http/protobuf":
			cfg.otlpProtocol = "http"
		default:
			_, _ = fmt.Fprintf(stderr, "error: invalid --otlp-protocol %q: must be \"grpc\", \"http\" or \"http/protobuf\"\n", cfg.otlpProtocol)
			return cfg, false
		}
	}
	if cfg.disableMetricsEndpoint && cfg.otlpEndpoint == "" {
		_, _ = fmt.Fprintln(stderr, "error: --disable-metrics-endpoint requires --otlp-endpoint (push-only mode produces no output without an OTLP collector)")
		return cfg, false
	}

	// Resolve cfg.projects. Two shapes:
	//   1. --projects-file=<path>: parse the YAML list, validate each entry,
	//      apply global fallbacks for empty MCPURL / ExcludeNamePattern.
	//   2. Legacy single-key path: synthesise one project with ID="default"
	//      so downstream code always iterates a non-empty list.
	if cfg.projectsFile != "" {
		if cfg.periods != "" {
			_, _ = fmt.Fprintln(stderr, "error: --periods/HYPERPING_PERIODS cannot be combined with --projects-file (set `periods` on each project entry)")
			return cfg, false
		}
		projects, err := loadProjectsFile(cfg.projectsFile, cfg.mcpURL, cfg.excludeNamePattern, cfg.excludeNameRx, stderr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			return cfg, false
		}
		cfg.projects = projects
	} else {
		legacyPeriods, err := parsePeriodsList(cfg.periods)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: --periods: %v\n", err)
			return cfg, false
		}
		cfg.projects = []projectConfig{{
			ID:                 "default",
			APIKey:             cfg.apiKey,
			MCPURL:             cfg.mcpURL,
			ExcludeNamePattern: cfg.excludeNamePattern,
			ExcludeRx:          cfg.excludeNameRx,
			Periods:            legacyPeriods,
		}}
	}
	return cfg, true
}

// loadProjectsFile reads, parses, and validates the YAML projects file
// at path. globalMCPURL and globalExcludeNamePattern are applied as
// fallbacks for any project entry whose own value is empty. The returned
// slice is guaranteed to have unique, regex-clean IDs and exactly one
// API key source (inline APIKey OR APIKeyFile) per project.
func loadProjectsFile(path, globalMCPURL, globalExcludeNamePattern string, globalExcludeRx *regexp.Regexp, stderr io.Writer) ([]projectConfig, error) {
	// #nosec G304 G703 -- path is the operator-supplied --projects-file CLI flag (chart-mounted), not external/user input.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read --projects-file %q: %w", path, err)
	}
	// Strict decode: KnownFields(true) turns a typo like cache.icyTTL or
	// excludeNamePatten into a parse error instead of silently dropping the
	// key. Tolerant decoding is the worst kind of operator footgun in a
	// config file: the typo passes CI, the value never reaches the binary,
	// and the only signal is "why is my override not taking effect?" hours
	// after the rollout. The schema is fully documented in projectConfig
	// and projectCacheOverride, so a strict decoder is safe here.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var projects []projectConfig
	if err := dec.Decode(&projects); err != nil {
		return nil, fmt.Errorf("parse --projects-file %q: %w", path, err)
	}
	if len(projects) == 0 {
		return nil, fmt.Errorf("--projects-file %q: must contain at least one project entry", path)
	}
	seen := make(map[string]struct{}, len(projects))
	for i := range projects {
		p := &projects[i]
		p.ID = strings.TrimSpace(p.ID)
		if !reProjectID.MatchString(p.ID) {
			return nil, fmt.Errorf("--projects-file: invalid project id %q at index %d (must match [a-zA-Z0-9._-]{1,64})", p.ID, i)
		}
		if _, dup := seen[p.ID]; dup {
			return nil, fmt.Errorf("--projects-file: duplicate project id %q at index %d", p.ID, i)
		}
		seen[p.ID] = struct{}{}

		if p.APIKey != "" && p.APIKeyFile != "" {
			return nil, fmt.Errorf("--projects-file: project %q has both apiKey and apiKeyFile; pick one", p.ID)
		}
		if p.APIKey == "" && p.APIKeyFile == "" {
			return nil, fmt.Errorf("--projects-file: project %q must set apiKey or apiKeyFile", p.ID)
		}
		if p.APIKeyFile != "" {
			body, err := os.ReadFile(p.APIKeyFile)
			if err != nil {
				return nil, fmt.Errorf("--projects-file: project %q apiKeyFile %q: %w", p.ID, p.APIKeyFile, err)
			}
			p.APIKey = strings.TrimRight(string(body), "\r\n")
			if p.APIKey == "" {
				return nil, fmt.Errorf("--projects-file: project %q apiKeyFile %q is empty", p.ID, p.APIKeyFile)
			}
		}
		// Fall back to globals when the per-project override is empty.
		if p.MCPURL == "" {
			p.MCPURL = globalMCPURL
		}
		// Resolve the exclude regex: per-project pattern compiles a
		// new *regexp.Regexp, absence reuses the already-compiled
		// global so the same pattern is not recompiled N+1 times.
		if p.ExcludeNamePattern != "" {
			rx, err := regexp.Compile(p.ExcludeNamePattern)
			if err != nil {
				return nil, fmt.Errorf("--projects-file: project %q invalid excludeNamePattern %q: %w", p.ID, p.ExcludeNamePattern, err)
			}
			p.ExcludeRx = rx
		} else {
			p.ExcludeNamePattern = globalExcludeNamePattern
			p.ExcludeRx = globalExcludeRx
		}
		// Apply the same scheme validation the global --mcp-url path
		// uses (parseConfigOut). A typo like "htttps://..." in the
		// projects file would otherwise pass parseConfig unchecked and
		// either surface as an opaque MCP transport error or silently
		// route the project's API key to an attacker-controlled http://
		// endpoint over plaintext. Reject anything that is not https://
		// or http://localhost so the per-project path cannot bypass the
		// defence already in place for the global flag.
		if p.MCPURL != "" {
			if !isAllowedMCPURL(p.MCPURL) {
				return nil, fmt.Errorf("--projects-file: project %q invalid mcpUrl %q: must start with \"https://\" (or \"http://localhost\" for dev)", p.ID, p.MCPURL)
			}
		}
		// Resolve + validate the optional periods list. Absent or empty
		// collapses to ["24h"] (defaultPeriods) so a pre-multi-period
		// projects-file is byte-identical on the wire.
		periods, err := resolvePeriods(p.Periods)
		if err != nil {
			return nil, fmt.Errorf("--projects-file: project %q %w", p.ID, err)
		}
		p.Periods = periods
		for _, lim := range []struct {
			key string
			val *int
		}{{"mcpCallsPerMinute", p.MCPCallsPerMinute}, {"mcpCallsPerHour", p.MCPCallsPerHour}} {
			if lim.val != nil && *lim.val < 0 {
				return nil, fmt.Errorf("--projects-file: project %q invalid %s %d: must be >= 0 (0 disables the limit)", p.ID, lim.key, *lim.val)
			}
		}
	}
	// Per-project cache override validation is consolidated into a single
	// pass over the parsed list so an operator with multiple typos gets
	// every warning at once rather than fixing one at a time. Fatal
	// conditions (hotEnabled: false) short-circuit the whole load so a
	// no-op binary never enters Refresh.
	if err := validateProjectsCacheBlocks(projects, stderr); err != nil {
		return nil, err
	}
	return projects, nil
}

// validateProjectsCacheBlocks walks every project's cache: block once
// and reports issues in one consolidated pass to stderr (for warnings)
// or as a returned error (for fatal conditions). The single-pass shape
// is deliberate: operators editing a 20-project config want to fix every
// warning at once, not chase them through successive boot attempts.
//
// Fatal (returns error):
//
//   - cache.hotEnabled: false  — HOT is the readiness gate and the source
//     of every per-monitor up/down series; disabling it produces a Pod
//     that boots, never readies, and emits no scrape. Better to refuse.
//
// Warning (writes to stderr, parse continues):
//
//   - cache.<tier>TTL set alongside cache.<tier>Enabled: false. The
//     enable flag wins; the TTL is dead config. We surface the warning
//     so operators can clean it up, but we do not fail the boot because
//     config-merging tooling (overlays, kustomize-style patches) can
//     legitimately produce this combination during a multi-step rollout.
func validateProjectsCacheBlocks(projects []projectConfig, stderr io.Writer) error {
	for _, p := range projects {
		if p.Cache == nil {
			continue
		}
		if p.Cache.HotEnabled != nil && !*p.Cache.HotEnabled {
			return fmt.Errorf("--projects-file: project %q has cache.hotEnabled: false; HOT must remain enabled because /readyz and every per-monitor up/down series depend on it. Set hotEnabled to true or remove the field", p.ID)
		}
		// Reject non-positive per-project TTLs at parse time. time.NewTicker
		// panics on d <= 0, so a project with cache.warmTTL: "0s" would
		// crash the binary the moment its WARM goroutine starts. The Helm
		// chart's validateTierTTLs guards the global tier TTLs but does NOT
		// recurse into the per-project cache: block (a chart change to do
		// so would couple validateTierTTLs to the projects schema and we
		// prefer the binary to own this contract). Enforce it here so a
		// raw --projects-file (no chart) is also safe.
		if p.Cache.HotTTL != nil && *p.Cache.HotTTL <= 0 {
			return fmt.Errorf("--projects-file: project %q has cache.hotTTL %s; must be > 0 (time.NewTicker panics on non-positive durations)", p.ID, *p.Cache.HotTTL)
		}
		if p.Cache.WarmTTL != nil && *p.Cache.WarmTTL <= 0 {
			return fmt.Errorf("--projects-file: project %q has cache.warmTTL %s; must be > 0 (time.NewTicker panics on non-positive durations)", p.ID, *p.Cache.WarmTTL)
		}
		if p.Cache.ColdTTL != nil && *p.Cache.ColdTTL <= 0 {
			return fmt.Errorf("--projects-file: project %q has cache.coldTTL %s; must be > 0 (time.NewTicker panics on non-positive durations)", p.ID, *p.Cache.ColdTTL)
		}
		if p.Cache.WarmEnabled != nil && !*p.Cache.WarmEnabled && p.Cache.WarmTTL != nil {
			_, _ = fmt.Fprintf(stderr, "warning: --projects-file project %q sets cache.warmTTL alongside cache.warmEnabled: false; the TTL is ignored (enabled wins). Remove warmTTL to silence this warning.\n", p.ID)
		}
		if p.Cache.ColdEnabled != nil && !*p.Cache.ColdEnabled && p.Cache.ColdTTL != nil {
			_, _ = fmt.Fprintf(stderr, "warning: --projects-file project %q sets cache.coldTTL alongside cache.coldEnabled: false; the TTL is ignored (enabled wins). Remove coldTTL to silence this warning.\n", p.ID)
		}
	}
	return nil
}

// sanitizeArgs overwrites the API-key value carried in args with an equal
// number of 'x' bytes. Both forms are handled:
//   - "--api-key=value"   → suffix after '=' is replaced
//   - "--api-key" "value" → the next arg is replaced
//
// Only args literally tied to --api-key are touched. An unrelated arg whose
// value happens to contain the secret bytes as a substring is left alone, so
// a listen address, log path, or similar value that incidentally shares
// bytes with the key is not mangled. Returns the same slice (mutated in
// place) for caller convenience. An empty secret is a no-op so callers can
// unconditionally invoke this without guarding.
//
// Limitation: this only scrubs the in-process copy of argv that Go exposes via
// os.Args. The kernel's copy in /proc/<pid>/cmdline is updated only when the
// process modifies its argv[] memory directly, which Go does not do. Callers
// should treat this as defense-in-depth, not a substitute for using
// --api-key-file or the env var.
func sanitizeArgs(args []string, secret string) []string {
	if secret == "" {
		return args
	}
	mask := strings.Repeat("x", len(secret))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--api-key":
			// The value lives in the next arg, if present.
			if i+1 < len(args) {
				if args[i+1] == secret {
					args[i+1] = mask
				}
				i++ // skip the value arg; it has been handled
			}
		case strings.HasPrefix(a, "--api-key="):
			suffix := a[len("--api-key="):]
			if suffix == secret {
				args[i] = "--api-key=" + mask
			}
		}
	}
	return args
}

// isAllowedMCPURL reports whether raw is an https URL with a host, or an
// http URL whose hostname is exactly "localhost" (dev). A prefix check would
// accept http://localhost.evil.com and send the API key over plaintext.
func isAllowedMCPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return u.Hostname() != ""
	case "http":
		return u.Hostname() == "localhost"
	}
	return false
}

var reNamespace = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// validateNamespace enforces Prometheus metric-name compatible characters and
// caps length at 64 so a typo cannot generate metric names that exceed the
// 63-character limit imposed by Kubernetes label values and many storage
// backends. Prometheus itself does not impose a length limit, so 64 is
// chosen for safety in downstream systems rather than for protocol reasons.
func validateNamespace(ns string) error {
	if ns == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(ns) > 64 {
		return fmt.Errorf("must be 64 characters or fewer (got %d)", len(ns))
	}
	if !reNamespace.MatchString(ns) {
		return fmt.Errorf("%q must match [a-zA-Z_][a-zA-Z0-9_]*", ns)
	}
	return nil
}

// newBaseRegistry creates a Prometheus registry pre-loaded with the standard
// process/Go/build-info collectors. The caller is responsible for registering
// any additional collectors (e.g. the Hyperping collector, client metrics).
func newBaseRegistry(namespace string) *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	registry.MustRegister(collectors.NewGoCollector())

	registerBuildInfo(registry, namespace)
	return registry
}

// registerBuildInfo registers the <namespace>_build_info gauge.
func registerBuildInfo(registry *prometheus.Registry, namespace string) {
	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "build_info",
		Help:      "A metric with constant value 1 labeled with build metadata.",
	}, []string{"version", "revision", "goversion"})
	buildInfo.WithLabelValues(version, revision, runtime.Version()).Set(1)
	registry.MustRegister(buildInfo)
}

// buildPushRegistry builds the collectors for push-only mode together with the
// registry exported over OTLP. It holds the API-client and MCP internals,
// build_info, project_ready and tier_disabled. The Collectors are deliberately
// not registered: their snapshot metrics are already bridged as OTLP gauges
// and registering them would export every one twice. process_* and go_* are
// intentionally omitted.
func buildPushRegistry(cfg config, logger *slog.Logger) (*prometheus.Registry, []*collector.Collector, error) {
	registry := prometheus.NewRegistry()
	collectors, err := buildCollectors(cfg, registry, logger)
	if err != nil {
		return nil, nil, err
	}
	registerBuildInfo(registry, cfg.namespace)
	registerProjectReadyGauge(registry, cfg.namespace, collectors)
	registerTierDisabledMetric(registry, cfg)
	return registry, collectors, nil
}

// buildOTLPConfig builds the OTLP pusher configuration. The registry is only
// exported over OTLP in push-only mode; otherwise it is served on /metrics.
func buildOTLPConfig(cfg config, registry *prometheus.Registry) otelpush.Config {
	c := otelpush.Config{
		Endpoint:  cfg.otlpEndpoint,
		Protocol:  cfg.otlpProtocol,
		Headers:   parseOTLPHeaders(cfg.otlpHeaders),
		Interval:  cfg.otlpInterval,
		Insecure:  cfg.otlpInsecure,
		Namespace: cfg.namespace,
	}
	if cfg.disableMetricsEndpoint {
		c.Gatherer = registry
	}
	return c
}

// maybeWarnUnauthenticatedBind emits a single warning at startup when the
// exporter binds to any-interface (":port", "0.0.0.0:port", "[::]:port")
// without a web-config file. The default bind is intentionally any-interface
// (operators rely on network policy / k8s NetworkPolicies / firewalls to
// restrict access), but a startup hint catches the case where someone
// forgot the reverse-proxy / basic-auth step on a host that is reachable
// from the public internet.
//
// The check is conservative: any specific IP, loopback, or the presence of
// --web.config.file keeps the warning silent. The word "unauthenticated"
// appears in the log line so operators can grep for it during incident
// response.
func maybeWarnUnauthenticatedBind(logger *slog.Logger, listenAddr, webConfigFile string) {
	if webConfigFile != "" {
		return
	}
	if !isAnyInterfaceBind(listenAddr) {
		return
	}
	logger.Warn("metrics endpoint is unauthenticated and bound to any interface; "+
		"restrict via network policy or set --web.config.file for basic-auth/TLS "+
		"(see https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md)",
		"listen_address", listenAddr,
	)
}

// isAnyInterfaceBind returns true when addr resolves to "all interfaces":
// the bare ":port" form, "0.0.0.0:port", and "[::]:port". A specific IP
// (loopback or otherwise) is treated as an intentional choice.
func isAnyInterfaceBind(addr string) bool {
	if strings.HasPrefix(addr, ":") {
		return true
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		return true
	}
	if strings.HasPrefix(addr, "[::]:") {
		return true
	}
	return false
}

// newHTTPServer builds the exporter's http.Server with conservative timeouts
// and a header-size cap. The values are chosen for an unauthenticated metrics
// endpoint that may be exposed to opportunistic scanners:
//
//	ReadHeaderTimeout 10s   slow-loris guard during request line + headers
//	ReadTimeout       30s   request body bound (we do not read bodies, but the
//	                        promhttp handler may briefly read on POST attempts)
//	WriteTimeout      30s   response body bound for slow clients
//	IdleTimeout      120s   keep-alive idle-connection DoS guard; without this
//	                        a peer can pin file descriptors indefinitely
//	MaxHeaderBytes   1 MiB  header-bomb guard; default is 1 MiB in stdlib but
//	                        explicit so a future refactor cannot accidentally
//	                        bump it
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

// registerProjectReadyGauge exposes one hyperping_project_ready gauge per
// collector, value 1 once the project's first successful refresh has
// landed and 0 until then. Because /readyz now ORs across collectors a
// degraded project does not strip the Pod from Service endpoints; this
// per-project gauge is the dashboard / alerting signal for which tenant
// is failing. The `project` constLabel matches the value carried on
// every other hyperping_* series for that project so a join on
// `project` works in PromQL.
func registerProjectReadyGauge(registry *prometheus.Registry, namespace string, collectors []*collector.Collector) {
	for _, c := range collectors {
		c := c
		g := prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace:   namespace,
			Name:        "project_ready",
			Help:        "1 if this project has completed its first successful refresh, 0 otherwise. Independent of pod /readyz, which is OR over all projects.",
			ConstLabels: prometheus.Labels{"project": c.Project()},
		}, func() float64 {
			if c.IsReady() {
				return 1
			}
			return 0
		})
		registry.MustRegister(g)
	}
}

// probeHandler implements the Prometheus multi-target pattern: one scrape per
// named module (project), using a throwaway per-request registry so the
// response contains only hyperping_* series for the requested project with no
// process_*, go_*, or build_info clutter. HTTP 400 is returned for a missing
// or unrecognised module parameter; HTTP 200 for any known module regardless
// of data freshness (operators alert on hyperping_scrape_success == 0).
func probeHandler(collectorIndex map[string]*collector.Collector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		module := r.URL.Query().Get("module")
		if module == "" {
			http.Error(w, "missing required parameter: module", http.StatusBadRequest)
			return
		}
		c, ok := collectorIndex[module]
		if !ok {
			http.Error(w, fmt.Sprintf("unknown module: %q", module), http.StatusBadRequest)
			return
		}
		reg := prometheus.NewRegistry()
		reg.MustRegister(c)
		h := promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true})
		h.ServeHTTP(w, r)
	}
}

func newMux(metricsPath string, registry *prometheus.Registry, collectors []*collector.Collector,
	collectorIndex map[string]*collector.Collector) (http.Handler, error) {
	mux := http.NewServeMux()
	mux.Handle(metricsPath, promhttp.HandlerFor(registry, promhttp.HandlerOpts{EnableOpenMetrics: true}))
	mux.Handle("/probe", probeHandler(collectorIndex))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	// Readiness is the OR over every Collector. As long as at least one
	// project has completed its first successful refresh /readyz returns
	// 200 so the Service does not strip the Pod from endpoints when one
	// tenant is misconfigured (revoked API key, persistent 429) while
	// healthy peers keep producing fresh data. Per-project readiness is
	// surfaced separately via the hyperping_project_ready gauge so
	// dashboards and alerts can pinpoint the failing project. With a
	// single project (legacy path) the OR and AND policies are
	// indistinguishable.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		anyReady := false
		for _, c := range collectors {
			if c.IsReady() {
				anyReady = true
				break
			}
		}
		if anyReady {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "ready")
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintln(w, "not ready")
		}
	})
	landingPage, err := web.NewLandingPage(web.LandingConfig{
		Name:        "Hyperping Exporter",
		Description: "Prometheus exporter for Hyperping monitoring service.",
		Version:     version,
		Links: []web.LandingLinks{
			{Address: metricsPath, Text: "Metrics"},
			{Address: "/probe", Text: "Probe (multi-target)"},
			{Address: "/healthz", Text: "Health"},
			{Address: "/readyz", Text: "Readiness"},
		},
	})
	if err != nil {
		return nil, err
	}
	mux.Handle("/", landingPage)
	return mux, nil
}

// parseOTLPHeaders parses comma-separated key=value pairs into a map.
// It follows the OTEL_EXPORTER_OTLP_HEADERS spec: pairs are split on comma,
// and each pair is split on the first '=' character. Pairs that lack an '='
// or have an empty key are silently skipped. Returns nil for empty input.
func parseOTLPHeaders(raw string) map[string]string {
	if raw == "" {
		return nil
	}
	headers := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && k != "" {
			headers[k] = v
		}
	}
	return headers
}

func run() int {
	cfg, ok := parseConfig()
	if !ok {
		return 1
	}

	logger := setupLogger(cfg.logLevel, cfg.logFormat)

	if cfg.excludeNameRx != nil {
		logger.Info("monitor exclusion filter active", "pattern", cfg.excludeNamePattern)
	}
	if cfg.cacheMode == "tiered" {
		logger.Info("cache mode: tiered",
			"hot_ttl", cfg.hotTTL,
			"warm_ttl", cfg.warmTTL,
			"cold_ttl", cfg.coldTTL,
		)
	}

	// In push-only mode the registry is not served over HTTP; it is gathered
	// by the OTLP pusher so client/MCP internals, build_info, project_ready
	// and tier_disabled reach the collector too.
	var registry *prometheus.Registry
	var collectors []*collector.Collector
	var err error
	if cfg.disableMetricsEndpoint {
		registry, collectors, err = buildPushRegistry(cfg, logger)
	} else {
		registry = newBaseRegistry(cfg.namespace)
		collectors, err = buildCollectors(cfg, registry, logger)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: build collectors: %v\n", err)
		return 1
	}

	// Operator visibility: structured log lines for effective tier config.
	// These run regardless of --disable-metrics-endpoint because they emit
	// log lines, not Prometheus metrics.
	logEffectiveTierConfig(cfg, logger)
	logDeadPeriods(cfg, logger)
	logLegacyMCPCoverage(cfg, logger)
	logCustomMCPURL(cfg, logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.otlpEndpoint != "" {
		otelCfg := buildOTLPConfig(cfg, registry)
		pusher, err := otelpush.NewPusher(ctx, otelCfg, collectors)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: initialize OTLP pusher: %v\n", err)
			return 1
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := pusher.Shutdown(shutdownCtx); err != nil {
				logger.Error("OTLP pusher shutdown error", "error", err)
			}
		}()
		logger.Info("OTLP push enabled",
			"endpoint", otelpush.RedactEndpoint(cfg.otlpEndpoint),
			"protocol", cfg.otlpProtocol,
			"interval", cfg.otlpInterval,
		)
	}

	// One Start per Collector so each project's tieredRefresher (or
	// legacy ticker) runs independently. A rate-limit pause on one
	// project does not stall the others.
	for _, c := range collectors {
		go c.Start(ctx)
	}

	if cfg.disableMetricsEndpoint {
		logger.Info("push-only mode: HTTP metrics endpoint disabled; liveness/readiness must be provided externally",
			"version", version,
			"namespace", cfg.namespace,
		)
		<-ctx.Done()
		logger.Info("shutting down")
		return 0
	}

	// --- HTTP scrape path (default) ---
	for _, c := range collectors {
		registry.MustRegister(c)
	}
	registerProjectReadyGauge(registry, cfg.namespace, collectors)
	registerTierDisabledMetric(registry, cfg)
	collectorIndex := make(map[string]*collector.Collector, len(collectors))
	for _, c := range collectors {
		collectorIndex[c.Project()] = c
	}
	mux, err := newMux(cfg.metricsPath, registry, collectors, collectorIndex)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: create landing page: %v\n", err)
		return 1
	}

	noSocket := false
	srv := newHTTPServer(cfg.listenAddr, mux)
	webFlags := &web.FlagConfig{
		WebListenAddresses: &[]string{cfg.listenAddr},
		WebSystemdSocket:   &noSocket,
		WebConfigFile:      &cfg.webConfigFile,
	}

	go func() {
		<-ctx.Done()
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown error", "error", err)
		}
	}()

	logger.Info("starting hyperping exporter",
		"version", version,
		"address", cfg.listenAddr,
		"metrics_path", cfg.metricsPath,
		"cache_ttl", cfg.cacheTTL,
		"namespace", cfg.namespace,
	)
	maybeWarnUnauthenticatedBind(logger, cfg.listenAddr, cfg.webConfigFile)
	if err := web.ListenAndServe(srv, webFlags, logger); err != nil && err != http.ErrServerClosed {
		logger.Error("server error", "error", err)
		return 1
	}
	return 0
}

// buildCollectors constructs one *collector.Collector per cfg.projects
// entry, registering per-project client/MCP metrics into the supplied
// registry. Each Collector carries its project ID as a constLabel so
// series from different projects coexist without Desc collision.
//
// Per-project state:
//   - hyperping.NewClient with the project's APIKey, wired to its own
//     NewClientMetrics(reg, ns, project) so hyperping_client_* histograms
//     are project-scoped.
//   - NewMCPMetrics(reg, ns, project) so hyperping_mcp_* counters are
//     project-scoped.
//   - hyperping.NewMcpTransport with the project's APIKey and resolved
//     MCPURL (per-project override, falling back to the global flag).
//   - collector.NewCollector with WithProject(project), the project's
//     compiled excludePattern, and shared cache-mode / tier-TTL options.
//
// Errors short-circuit (no partial registration); the caller wraps the
// returned error for stderr output. The MCP eager-initialize step is
// best-effort per project: a failure is logged but does not block the
// other projects.
func buildCollectors(cfg config, registry *prometheus.Registry, logger *slog.Logger) ([]*collector.Collector, error) {
	if len(cfg.projects) == 0 {
		return nil, fmt.Errorf("buildCollectors called with empty cfg.projects (parseConfig should have synthesised a default project)")
	}
	type pending struct {
		project   projectConfig
		transport *collector.ObservedTransport
		excludeRx *regexp.Regexp
		client    *hyperping.Client
		mcpMx     *collector.MCPMetrics
		quota     *collector.APIQuota
	}
	out := make([]*collector.Collector, 0, len(cfg.projects))
	queue := make([]pending, 0, len(cfg.projects))
	for _, p := range cfg.projects {
		clientMetrics := collector.NewClientMetrics(registry, cfg.namespace, p.ID)
		mcpMetrics := collector.NewMCPMetrics(registry, cfg.namespace, p.ID)
		// The project's REST quota as the server reports it; both clients
		// feed it from the `ratelimit` response header. Each project gets
		// its own http.Client: the SDK wraps the client's transport with
		// the project's API key, so a shared client would mix keys.
		quota := collector.NewAPIQuota(registry, cfg.namespace, p.ID).WithLogger(logger.With("project", p.ID))
		project := p
		quota.OnFirstObservation(func(limit int) { logLegacyQuota(project, cfg, limit, logger) })
		apiClient := newProjectAPIClient(p.APIKey, quota, hyperping.WithMaxRetries(2), hyperping.WithMetrics(clientMetrics))

		mcpTransport, err := newProjectMCPTransport(p.APIKey, p.MCPURL, quota)
		if err != nil {
			return nil, fmt.Errorf("project %q: initialize MCP transport: %w", p.ID, err)
		}
		observedTransport := collector.NewObservedTransport(mcpTransport, mcpMetrics)

		// Per-project exclude regex is already resolved by parseConfig
		// (per-project pattern compiles once in loadProjectsFile;
		// absence reuses the global compile from parseConfigOut). A
		// late compile here would re-do the global pattern N times.
		queue = append(queue, pending{
			project:   p,
			transport: observedTransport,
			excludeRx: p.ExcludeRx,
			client:    apiClient,
			mcpMx:     mcpMetrics,
			quota:     quota,
		})
	}

	// Best-effort eager MCP init, fanned out so total wall-time is
	// bounded by the slowest project's 10s budget rather than the sum.
	// Sequential init at 10s per project would otherwise blow past the
	// default Kubernetes liveness probe budget (~40s) for N>=4 hung
	// projects and trap the Pod in CrashLoopBackOff before the HTTP
	// server is even up. A failure on any single project is logged
	// and does not block the others (the SDK lazy-retries on first
	// tool call).
	var wg sync.WaitGroup
	for i := range queue {
		wg.Add(1)
		go func(item *pending) {
			defer wg.Done()
			initCtx, initCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer initCancel()
			if _, initErr := item.transport.Initialize(initCtx); initErr != nil {
				logger.Warn("eager MCP initialize failed; SDK will lazy-retry on first tool call",
					"project", item.project.ID, "error", initErr)
			}
		}(&queue[i])
	}
	wg.Wait()

	for _, q := range queue {
		mcpClient := hyperping.NewMCPClient(q.transport)
		opts := []collector.Option{
			collector.WithProject(q.project.ID),
			collector.WithExcludePattern(q.excludeRx),
			collector.WithMCPMetrics(q.mcpMx),
			collector.WithPeriods(q.project.Periods),
			// One budget per project: Hyperping counts MCP calls per
			// project, across every tier.
			// The budget also yields to the REST quota (MCP calls count
			// toward it), read from the server: restarts and replicas
			// included.
			collector.WithMCPBudget(collector.NewMCPBudget(effectiveMCPCallBudget(q.project, cfg))),
			collector.WithAPIQuota(q.quota),
		}
		if cfg.cacheMode == "tiered" {
			hot, warm, cold := effectiveTierTTLs(q.project, cfg)
			hotE, warmE, coldE := effectiveTierEnabled(q.project)
			opts = append(opts,
				collector.WithCacheMode(collector.CacheModeTiered),
				collector.WithTierTTLs(hot, warm, cold),
				collector.WithTierEnable(hotE, warmE, coldE),
			)
		}
		c := collector.NewCollector(
			q.client, mcpClient, cfg.cacheTTL, logger, cfg.namespace,
			opts...,
		)
		out = append(out, c)
	}
	return out, nil
}

// logEffectiveTierConfig emits one structured log line per project showing
// the resolved tier TTLs and enable flags after per-project overrides are
// applied. Operators rely on this to verify what the binary is actually
// running without grepping source. The line is emitted at info level so
// it lands in central logging by default; the project id is the natural
// search key.
//
// Only emitted when cacheMode == "tiered"; legacy mode has no per-tier
// concept and the existing cache_ttl log line already covers it.
func logEffectiveTierConfig(cfg config, logger *slog.Logger) {
	if cfg.cacheMode != "tiered" {
		return
	}
	for _, p := range cfg.projects {
		hot, warm, cold := effectiveTierTTLs(p, cfg)
		hotE, warmE, coldE := effectiveTierEnabled(p)
		perMin, perHour := effectiveMCPCallBudget(p, cfg)
		// v1.8.0: surface the per-project periods slice + the
		// period->tier mapping so operators can read the effective
		// multi-period configuration without grepping the binary.
		periodMap := make(map[string]string, len(p.Periods))
		for _, period := range p.Periods {
			periodMap[period] = periodToTier(period)
		}
		logger.Info("effective tier configuration",
			"project", p.ID,
			"hot_ttl", hot.String(),
			"warm_ttl", warm.String(),
			"cold_ttl", cold.String(),
			"hot_enabled", hotE,
			"warm_enabled", warmE,
			"cold_enabled", coldE,
			"periods", p.Periods,
			"period_tier_mapping", periodMap,
			"mcp_calls_per_minute", perMin,
			"mcp_calls_per_hour", perHour,
		)
	}
}

// jsonLoggerTo builds a JSON-encoded slog.Logger that writes to the
// supplied writer. Tests use this to capture the structured output of
// logEffectiveTierConfig without depending on a global logger or stderr
// interception. Kept tiny on purpose; the production path uses
// setupLogger.
func jsonLoggerTo(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

// newPooledTransport is a plain *http.Transport with the SDK's connection
// pool limits. Being a bare *http.Transport, the SDK still applies its own
// TLS profile to it, so no TLS settings are duplicated here.
func newPooledTransport() *http.Transport {
	return &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConnsPerHost: 10,
		MaxConnsPerHost:     20,
		IdleConnTimeout:     90 * time.Second,
	}
}

// noRedirects stops the clients from following redirects. The SDK sets the
// API key on every request without pinning the host, so a cross-host 3xx
// would carry the key; Hyperping's API does not redirect.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// logCustomMCPURL warns, per project, when the MCP URL points outside
// Hyperping (and is not localhost): that host receives the project's API key.
func logCustomMCPURL(cfg config, logger *slog.Logger) {
	for _, p := range cfg.projects {
		if p.MCPURL == "" {
			continue
		}
		u, err := url.Parse(p.MCPURL)
		if err != nil {
			continue
		}
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" ||
			host == "hyperping.io" || strings.HasSuffix(host, ".hyperping.io") ||
			host == "hyperping.com" || strings.HasSuffix(host, ".hyperping.com") {
			continue
		}
		logger.Warn("custom MCP URL outside Hyperping: this host receives the project's API key on every MCP call",
			"project", p.ID, "mcp_host", host)
	}
}

// newProjectAPIClient builds a project's REST client whose responses feed
// q. The SDK wraps the given client's transport with its TLS profile and
// the API key; the quota observer then wraps the finished chain from the
// outside, so the SDK's transport stays untouched. One http.Client per
// project: the SDK binds the API key to it.
func newProjectAPIClient(apiKey string, q *collector.APIQuota, opts ...hyperping.Option) *hyperping.Client {
	hc := &http.Client{Timeout: hyperping.DefaultTimeout, Transport: newPooledTransport(), CheckRedirect: noRedirects}
	c := hyperping.NewClient(apiKey, append(opts, hyperping.WithHTTPClient(hc))...)
	hc.Transport = q.Transport(hc.Transport, true)
	return c
}

// newProjectMCPTransport is the MCP counterpart of newProjectAPIClient.
func newProjectMCPTransport(apiKey, mcpURL string, q *collector.APIQuota) (*hyperping.McpTransport, error) {
	hc := &http.Client{Timeout: hyperping.DefaultMCPTimeout, Transport: newPooledTransport(), CheckRedirect: noRedirects}
	t, err := hyperping.NewMcpTransport(apiKey, mcpURL, hyperping.WithMCPHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	hc.Transport = q.Transport(hc.Transport, false)
	return t, nil
}

// hyperpingMCPCallsPerHour is Hyperping's own hourly MCP limit, used when
// the exporter's hourly budget is turned off.
const hyperpingMCPCallsPerHour = 600

// legacyRESTCallsPerRefresh is what one legacy refresh costs in REST calls
// besides the report periods: monitors, healthchecks, outages, maintenance
// and incidents (more if a list paginates).
const legacyRESTCallsPerRefresh = 5

// legacyMCPCallsPerHour is the most MCP calls legacy mode makes for p in an
// hour: each refresh covers as many monitors (3 calls each) as its budget
// share allows, capped by the hourly budget and Hyperping's own 600. Without
// a budget (0/0) it is Hyperping's 600.
func legacyMCPCallsPerHour(p projectConfig, cfg config) int {
	perMin, perHour := effectiveMCPCallBudget(p, cfg)
	b := collector.NewMCPBudget(perMin, perHour)
	if b == nil {
		return hyperpingMCPCallsPerHour
	}
	calls := hyperpingMCPCallsPerHour
	if share := b.CycleShare(cfg.cacheTTL); share >= 0 {
		calls = 3 * max(0, (share-1)/3) * int(time.Hour/cfg.cacheTTL)
	}
	if perHour > 0 {
		calls = min(calls, perHour)
	}
	return min(calls, hyperpingMCPCallsPerHour)
}

// logLegacyMCPCoverage warns, per project, when legacy mode's per-refresh
// budget share cannot cover even one monitor's 3 MCP calls (a very short
// --cache-ttl or a small hourly budget), so no per-monitor MCP data would be
// fetched at all.
func logLegacyMCPCoverage(cfg config, logger *slog.Logger) {
	if cfg.cacheMode == "tiered" || cfg.cacheTTL <= 0 {
		return
	}
	for _, p := range cfg.projects {
		perMin, perHour := effectiveMCPCallBudget(p, cfg)
		share := collector.NewMCPBudget(perMin, perHour).CycleShare(cfg.cacheTTL)
		if share < 0 || (share-1)/3 > 0 {
			continue
		}
		logger.Warn("legacy cache mode: each refresh's MCP budget share is too small for one monitor's 3 calls, so no per-monitor MCP data (response time, MTTA, anomalies) is fetched; use --cache-mode=tiered, raise --cache-ttl or mcpCallsPerHour",
			"project", p.ID, "cache_ttl", cfg.cacheTTL.String(), "mcp_calls_per_hour", perHour, "calls_per_refresh", share)
	}
}

// logLegacyQuota compares legacy mode's projected hourly calls for project
// p with the project's real REST quota (limit, from the first `ratelimit`
// header) and warns when they don't fit. MCP calls count toward the quota;
// the MCP budget then holds them back so the REST calls (the up/down data)
// keep working, which slows per-monitor MCP data. Tiered mode refreshes the
// slow data less often and is the fix.
func logLegacyQuota(p projectConfig, cfg config, limit int, logger *slog.Logger) {
	if cfg.cacheMode == "tiered" || cfg.cacheTTL <= 0 || limit <= 0 {
		return
	}
	rest := (legacyRESTCallsPerRefresh + max(len(p.Periods), 1)) * int(time.Hour/cfg.cacheTTL)
	mcp := legacyMCPCallsPerHour(p, cfg)
	fields := []any{
		"project", p.ID, "quota_per_hour", limit, "cache_ttl", cfg.cacheTTL.String(),
		"rest_calls_per_hour", rest, "mcp_calls_per_hour", mcp,
	}
	switch {
	case rest > limit:
		logger.Warn("legacy cache mode: REST calls alone exceed the project's Hyperping quota, so monitoring data will be rejected for part of each hour; use --cache-mode=tiered or raise --cache-ttl", fields...)
	case rest+mcp > limit:
		logger.Warn("legacy cache mode: REST plus MCP calls exceed the project's Hyperping quota; MCP calls will be held back so the up/down data keeps working, and per-monitor MCP values refresh more slowly. Use --cache-mode=tiered, raise --cache-ttl or lower mcpCallsPerHour", fields...)
	}
}

// logDeadPeriods emits one WARN log line per (project, period) where the
// period's mapped tier is disabled. Operators investigating "why is my 7d
// data missing?" otherwise have to cross-reference the periods list, the
// per-project cache: block, and the period->tier mapping by hand. The
// hyperping_exporter_tier_disabled self-metric signals the disabled tier
// but says nothing about which configured periods become silent
// no-ops; this log line closes that gap explicitly.
//
// Only emitted when cacheMode == "tiered"; legacy mode has a single
// refresh loop with no tier concept, so the dead-period condition cannot
// arise there. Each warn line follows the shape:
//
//	WARN project=<id> period=<token> tier=<warm|cold>
//	  "period maps to disabled tier; no series will be emitted"
//
// so operators can `grep` for the affected (project, period) pair when a
// dashboard query returns empty data.
func logDeadPeriods(cfg config, logger *slog.Logger) {
	if cfg.cacheMode != "tiered" {
		return
	}
	for _, p := range cfg.projects {
		_, warmE, coldE := effectiveTierEnabled(p)
		for _, period := range p.Periods {
			tier := periodToTier(period)
			disabled := (tier == "warm" && !warmE) || (tier == "cold" && !coldE)
			if !disabled {
				continue
			}
			logger.Warn("period maps to disabled tier; no series will be emitted for this period",
				"project", p.ID,
				"period", period,
				"tier", tier,
			)
		}
	}
}

// registerTierDisabledMetric publishes one
//
//	hyperping_exporter_tier_disabled{project="<id>", tier="warm"|"cold"} 1
//
// gauge per (project, tier) pair where the operator has disabled the
// tier via the per-project cache override. The series is absence-based:
// no series is emitted for tiers that remain enabled, so an upgrade with
// no cache: blocks adds zero new series to the registry.
//
// HOT is never disabled (parse-time fatal), so this function only ever
// considers WARM and COLD. Each series carries a constant value of 1
// because Prometheus best practice for enum-style self-metrics is
// "present == 1" rather than a bimodal 0/1 gauge.
func registerTierDisabledMetric(registry *prometheus.Registry, cfg config) {
	desc := prometheus.NewDesc(
		cfg.namespace+"_exporter_tier_disabled",
		"1 for each (project, tier) pair where the operator has explicitly disabled the tier in projects-file. Absent (no series) when the tier is enabled. Distinguishes \"no data because disabled\" from \"no data because broken\" for dashboards/alerts.",
		[]string{"project", "tier"}, nil,
	)
	var disabled []tierDisabledPair
	for _, p := range cfg.projects {
		_, warmE, coldE := effectiveTierEnabled(p)
		if !warmE {
			disabled = append(disabled, tierDisabledPair{project: p.ID, tier: "warm"})
		}
		if !coldE {
			disabled = append(disabled, tierDisabledPair{project: p.ID, tier: "cold"})
		}
	}
	// Absence-based metric: when nothing is disabled we still register
	// the Desc (so the metric name is discoverable via /metrics-help)
	// but emit zero series. Upgrades with no cache: blocks anywhere
	// therefore add zero new series to the registry.
	registry.MustRegister(&tierDisabledCollector{desc: desc, disabled: disabled})
}

type tierDisabledPair struct {
	project string
	tier    string
}

type tierDisabledCollector struct {
	desc     *prometheus.Desc
	disabled []tierDisabledPair
}

func (c *tierDisabledCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *tierDisabledCollector) Collect(ch chan<- prometheus.Metric) {
	for _, p := range c.disabled {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1.0, p.project, p.tier)
	}
}

func setupLogger(level, format string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{Level: lvl}
	var handler slog.Handler
	if format == "json" {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		handler = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(handler)
}
