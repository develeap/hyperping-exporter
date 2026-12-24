# hyperping-exporter

[![CI](https://github.com/develeap/hyperping-exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/develeap/hyperping-exporter/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/develeap/hyperping-exporter)](https://github.com/develeap/hyperping-exporter/releases/latest)
[![Go Report Card](https://goreportcard.com/badge/github.com/develeap/hyperping-exporter)](https://goreportcard.com/report/github.com/develeap/hyperping-exporter)
[![License: MIT](https://img.shields.io/badge/License-MIT-brightgreen.svg)](LICENSE)
[![Docker](https://img.shields.io/docker/v/khaledsalhabdeveleap/hyperping-exporter/latest?logo=docker&label=docker%20hub)](https://hub.docker.com/r/khaledsalhabdeveleap/hyperping-exporter)

> Get Hyperping monitor metrics into Prometheus in 30 seconds.

A standalone [Prometheus](https://prometheus.io/) exporter for [Hyperping](https://hyperping.io/) monitoring. Exposes monitor status, healthchecks, SLA ratios, outage metrics, and tenant health scores as Prometheus gauges.

Extracted from [develeap/terraform-provider-hyperping](https://github.com/develeap/terraform-provider-hyperping) to serve as a standalone, reusable exporter. The same battle-tested API client (with circuit breaker, retry, and rate-limit handling) is embedded here with zero runtime dependency on the provider.

Maintained by [Develeap](https://develeap.com).

---

## Quick start

> [!NOTE]
> **Get your API key first:** Log in to [Hyperping](https://hyperping.io) →
> Account Settings → API → Create API Key.

```bash
docker run -p 9312:9312 \
  -e HYPERPING_API_KEY=your_key \
  khaledsalhabdeveleap/hyperping-exporter:latest
```

```bash
curl -s http://localhost:9312/metrics | grep hyperping_monitor_up
```

If you see output, you're done.

<details><summary>Other installation methods</summary>

**Binary download** — grab the latest release from the [Releases](https://github.com/develeap/hyperping-exporter/releases) page. Each archive includes an SBOM (`*.sbom.json`) for supply-chain verification. Then:

```bash
HYPERPING_API_KEY=your_key ./hyperping-exporter
```

**Install with Go**

```bash
go install github.com/develeap/hyperping-exporter@latest
HYPERPING_API_KEY=your_key hyperping-exporter
```

**Helm chart** — published to a GitHub Pages helm repo on `chart-v*` tags.

```bash
helm repo add develeap https://develeap.github.io/hyperping-exporter
helm repo update
helm install hyperping-exporter develeap/hyperping-exporter \
  --set config.existingSecret=hyperping-api-key
```

See `deploy/helm/hyperping-exporter/values.yaml` for the full value reference and `CHANGELOG.md` for upgrade notes between chart versions.

**OTLP push** — enable metric push to an OpenTelemetry collector alongside `/metrics`:

```bash
helm install hyperping-exporter develeap/hyperping-exporter \
  --set config.existingSecret=hyperping-api-key \
  --set otlp.endpoint=otel-collector.monitoring:4317 \
  --set otlp.protocol=grpc \
  --set otlp.interval=60s
```

| Value | Default | Description |
|-------|---------|-------------|
| `otlp.endpoint` | `""` | OTLP collector `host:port`. Empty disables push. Env: `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `otlp.protocol` | `"grpc"` | Transport: `"grpc"` (port 4317) or `"http"` (port 4318). Env: `OTEL_EXPORTER_OTLP_PROTOCOL`. |
| `otlp.headers` | `""` | Comma-separated `key=value` pairs for OTLP request headers. Rendered as a CLI argument, so **not recommended for credentials**; use `otlp.headersSecretRef`. Env: `OTEL_EXPORTER_OTLP_HEADERS`. |
| `otlp.headersSecretRef` | `{name: "", key: ""}` | Read the headers from a Secret key (sets `OTEL_EXPORTER_OTLP_HEADERS` via `secretKeyRef`). Mutually exclusive with `otlp.headers`. |
| `otlp.interval` | `"60s"` | Push interval (quoted Go duration). Env: none (use `otlp.interval`). |
| `otlp.insecure` | `false` | Disable TLS (dev/localhost only). Env: `OTEL_EXPORTER_OTLP_INSECURE`. |

**Push-only exports** — with `config.disableMetricsEndpoint=true` (`--disable-metrics-endpoint`) the OTLP stream carries the monitor, SLA, report and tenant metrics plus `hyperping_client_api_call_duration_seconds`, `hyperping_client_retry_total`, `hyperping_client_circuit_breaker_state`, `hyperping_mcp_initialize_total`, `hyperping_mcp_session_lost_total`, `hyperping_mcp_call_rate_limited_total`, `hyperping_mcp_partial_refresh_total`, `hyperping_mcp_monitors_not_refreshed`, `hyperping_mcp_calls_deferred_total`, `hyperping_api_rate_limit_limit`, `hyperping_api_rate_limit_remaining`, `hyperping_api_rate_limit_reset_timestamp_seconds`, `hyperping_mcp_oldest_value_age_seconds`, `hyperping_build_info`, `hyperping_project_ready` and `hyperping_exporter_tier_disabled`, with the same names and labels as `/metrics`. Counters are cumulative sums and the client histogram keeps its buckets. `process_*` and `go_*` are intentionally not exported. A receiver that translates Prometheus names may add unit or `_total` suffixes. These internal series are exported only in push-only mode; with `/metrics` enabled they stay on `/metrics`.

Keep bearer tokens out of the Pod spec by storing them in a Secret:

```bash
kubectl create secret generic otlp-auth --from-literal=headers='Authorization=Bearer <token>'
helm install hyperping-exporter develeap/hyperping-exporter \
  --set config.existingSecret=hyperping-api-key \
  --set otlp.endpoint=otel-collector.monitoring:4317 \
  --set otlp.headersSecretRef.name=otlp-auth \
  --set otlp.headersSecretRef.key=headers
```

**Extra environment** — `extraEnv` and `extraEnvFrom` are passed to the container verbatim (e.g. `HTTPS_PROXY`). They may not redefine variables the chart manages (`HYPERPING_API_KEY`, and `OTEL_EXPORTER_OTLP_HEADERS` when `otlp.headersSecretRef` is set).

**TLS / basic auth on `/metrics`** — put an [exporter-toolkit web config](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md) and the certificate files it references in a Secret; the chart mounts it read-only at `/etc/hyperping-web` and passes `--web.config.file`:

```bash
kubectl create secret generic exporter-web-config \
  --from-file=web-config.yml --from-file=tls.crt --from-file=tls.key
helm install hyperping-exporter develeap/hyperping-exporter \
  --set config.existingSecret=hyperping-api-key \
  --set config.webConfigSecret.name=exporter-web-config \
  --set config.webConfigSecret.tls=true
```

`web-config.yml` must reference `/etc/hyperping-web/tls.crt` and `/etc/hyperping-web/tls.key`. `config.webConfigSecret.tls=true` switches the probes to HTTPS, the ServiceMonitor endpoint to `https` (supply `serviceMonitor.tlsConfig` to verify the certificate) and adds `prometheus.io/scheme: https`. With `config.webConfigSecret.basicAuth=true` the kubelet cannot authenticate `httpGet` probes, so the chart replaces them with `tcpSocket` probes; give Prometheus credentials via `serviceMonitor.basicAuth`. `config.webConfigFile` alone is rejected because the file would not exist in the container.

**Scraping note**: the Pod carries `prometheus.io/*` scrape annotations by default. Setting `serviceMonitor.enabled=true` turns them off automatically so every series is scraped once; set `scrapeAnnotations` explicitly to `true` or `false` to override (`true` together with a ServiceMonitor scrapes twice). `networkPolicy.enabled` is `false` by default; enable it (see `values.yaml`) to restrict who can reach `/metrics`.

**Network policy note**: the chart's default `networkPolicy.egress` allows TCP/443 to `0.0.0.0/0` minus RFC1918. An in-cluster OTLP collector (gRPC 4317 / HTTP 4318) in private RFC1918 space is blocked by the default `except` list. Set `networkPolicy.egress.except: []` or use `networkPolicy.fqdnRestriction.enabled: true` (Cilium) to permit intra-cluster OTLP traffic.

</details>

Metrics are served at `http://localhost:9312/metrics`.

> [!WARNING]
> `/metrics` is unauthenticated by default and binds any-interface
> (`:9312`). The exposed payload includes monitor names, full URLs
> (query parameters stripped), tenant tags, and project UUIDs. Do
> not expose the listen port to the public internet without
> protection. Restrict the port to a trusted network (reverse proxy,
> k8s NetworkPolicy, host firewall) or enable basic-auth/TLS via
> `--web.config.file`. See `README.docker.md` for a one-line example
> and the [exporter-toolkit web-configuration docs](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md).

---

## Configuration

All flags can also be set via environment variables.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--api-key-file` | `(flag only)` | *(none)* | Path to a file containing the Hyperping API key (one trailing newline is stripped). Recommended for shared hosts. |
| `--api-key` | `HYPERPING_API_KEY` | *(required)* | Hyperping API key. **`--api-key` is DEPRECATED**: the value is visible to any local user via `ps`, `/proc/<pid>/cmdline`, process accounting, and container introspection. Prefer the env var or `--api-key-file`. |
| `--listen-address` | `(flag only)` | `:9312` | Address to listen on |
| `--metrics-path` | `(flag only)` | `/metrics` | Path to expose metrics on |
| `--cache-ttl` | `(flag only)` | `60s` | How often to refresh data from the API |
| `--log-level` | `(flag only)` | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `--log-format` | `(flag only)` | `text` | Log format: `text` or `json` |
| `--namespace` | `HYPERPING_EXPORTER_NAMESPACE` | `hyperping` | Metric name prefix. Must match `[a-zA-Z_][a-zA-Z0-9_]{0,63}`. |
| `--mcp-url` | `(flag only)` | `(official)` | Custom Hyperping MCP server URL. |
| `--exclude-name-pattern` | `(flag only)` | *(none)* | RE2 regex; monitors whose name matches are dropped from all per-monitor metrics and tenant aggregates. Typical use: `'\[DRILL|\[TEST'` to keep synthetic monitors out of fleet health. |
| `--mcp-calls-per-minute` | `HYPERPING_MCP_CALLS_PER_MINUTE` | `50` | Most MCP tool calls per project in any minute (Hyperping allows 60). `0` disables the limit. Helm: `config.mcpCallsPerMinute`. |
| `--mcp-calls-per-hour` | `HYPERPING_MCP_CALLS_PER_HOUR` | `450` | Most MCP tool calls per project in any hour (Hyperping allows 600). Decides how many per-monitor MCP values each refresh can update; see [MCP call budget](#mcp-call-budget). `0` disables the limit. Helm: `config.mcpCallsPerHour`. |
| `--periods` | `HYPERPING_PERIODS` | `24h,7d,30d` | Single-key mode only. Comma-separated SLA report windows (`24h`, `7d`, `30d`, `90d`, `365d`). `hyperping_tenant_health_score` requires `30d`; narrowing the list drops the series that depend on the removed windows. Rejected together with `--projects-file` (set `periods` per project there). Helm: `config.periods`. |
| `--projects-file` | `HYPERPING_PROJECTS_FILE` | *(none)* | Path to a YAML list of `{id, apiKey\|apiKeyFile, mcpUrl?, excludeNamePattern?, mcpCallsPerMinute?, mcpCallsPerHour?}` entries. Mutually exclusive with `--api-key` / `--api-key-file` / `HYPERPING_API_KEY`. Enables multi-project mode: every metric series carries a `project` constLabel set to the entry's `id`. See the [Multi-project deployments](#multi-project-deployments) section. |
| `--web.config.file` | `(flag only)` | *(none)* | Path to web config file for TLS / basic auth. See [exporter-toolkit web-configuration](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md). |
| `--disable-metrics-endpoint` | `HYPERPING_DISABLE_METRICS_ENDPOINT` | `false` | Skip the HTTP server entirely (push-only mode). Requires `--otlp-endpoint`. Suppresses `/metrics`, `/healthz`, `/readyz`. The chart also suppresses ports, probes, and Service. See the push-only mode section above for probe strategy guidance. Push-only mode exports the monitor, SLA, report and tenant metrics plus the API-client and MCP internal metrics, `build_info`, `project_ready` and `exporter_tier_disabled`, with the same names and labels as `/metrics`. `process_*` and `go_*` runtime metrics are intentionally not exported. |

> Only `HYPERPING_API_KEY` is read from the environment by default;
> all other options use CLI flags, which map cleanly to Docker `command:`
> entries. Use `HYPERPING_EXPORTER_NAMESPACE` for the namespace flag.

### Performance Tuning
| Concern | Recommendation |
|---------|---------------|
| **Freshness vs API load** | Default 60s TTL makes 5 REST parallel API calls + per-monitor MCP calls. MCP calls are paced by the [MCP call budget](#mcp-call-budget). |
| **Worker Pool** | MCP metrics use a worker pool of 10 concurrent requests, paced by the MCP call budget. |
| **Cardinality** | Each monitor contributes about 12 series, plus one per region (`up_by_region`) and 6 per report period (`sla_ratio`, `outages`, `downtime_seconds`, `longest_outage_seconds`, `mttr_seconds`, `mtta_seconds`). With 3 regions that is about 33 series at the default 3 periods and about 45 at 5 periods; 100 monitors ≈ 3,300–4,500 series. Some series exist only when they apply (SSL days for HTTPS, outage status code during an outage). |
| **Scrape interval** | Set Prometheus scrape interval ≥ cache-ttl. Scraping faster than the cache refreshes returns identical data. |

### MCP call budget

Hyperping allows **60 MCP tool calls a minute and 600 an hour per project**, and MCP calls also count toward the **800 requests an hour REST quota**. The exporter paces every MCP call of a project (legacy refresh, warm and cold tiers together) to `--mcp-calls-per-minute` (default 50) and `--mcp-calls-per-hour` (default 450). In tiered mode with default intervals the REST calls are about 330 an hour, so REST plus MCP stays under 800. Legacy mode's REST calls are about 480 an hour at the 60s default (5 core calls plus the report periods per refresh); with the default budget its MCP calls are about 180 an hour (one monitor per refresh), which fits an 800/h quota. A bigger budget or shorter `--cache-ttl` may not: the exporter compares legacy mode's projected calls with each project's real quota once the first response arrives, and warns only when they don't fit. It also warns at startup when `--cache-ttl` is so short that a refresh can't afford even one monitor's MCP calls.

- Tiered mode fetches response time and MTTA with one list call each for the whole project, as the tools ask (above 1000 monitors, one call per 1000). Anomalies have no list form, so they cost one call per monitor.
- Each refresh spends at most its share of the hourly budget (90% of it, spread over the refresh interval). It refreshes as many monitors' anomalies as that share allows, starting where the previous refresh stopped, so every monitor is refreshed in turn. With the default 5m warm interval a refresh can afford 33 calls (30 of them for anomalies), so on a project with 68 monitors each anomaly score is refreshed about every 10–15 minutes. Legacy mode has no list calls (3 calls per monitor) and refreshes every 60s, so each refresh covers 1 monitor and a 68-monitor project takes about an hour; use tiered mode for large projects.
- Monitors not refreshed keep their previous value: dashboards show older values, not gaps. `hyperping_mcp_monitors_not_refreshed{tier,metric}` shows how many monitors missed the last refresh (non-zero by design on large projects), `hyperping_mcp_oldest_value_age_seconds{tier,metric}` shows how old the oldest value is (bounded in steady state, growing when MCP is starved: alert on this one), and `hyperping_mcp_calls_deferred_total` counts planned calls that were skipped (no budget before the refresh deadline, no REST quota to spare, or the refresh stopped after a rate-limit reply). Paused monitors get no per-monitor MCP calls. A failing MCP call is logged at WARN once per tool and tier every 10 minutes.
- A rate-limit reply is not retried: the refresh stops its remaining MCP calls and the budget pauses for the server's `retry_after_seconds`. Without one the pause is a minute, doubled for each such reply in a row up to 16 minutes; a successful call resets it.
- A longer warm interval (`--warm-ttl`) or a higher budget refreshes more monitors per cycle. `0` disables a limit (not recommended).
- **The REST quota comes from the server.** Every Hyperping response carries a `ratelimit` header (the production API sends `limit=800, remaining=537, reset=790`; the docs show `"800-in-1hr"; r=640; t=2293`; both are read): the limit, requests left, seconds to reset. If the first 10 responses carry no header the exporter understands, it logs one warning with the value received. The exporter reads it for each project and exports it as `hyperping_api_rate_limit_limit`, `hyperping_api_rate_limit_remaining` and `hyperping_api_rate_limit_reset_timestamp_seconds`, absent until a header has been read (so `absent()` can tell "never read"). Because the server counts every client of the project, this covers restarts and overlapping pods during a rolling update.
- **MCP yields to REST.** REST carries the up/down data; MCP carries the per-monitor extras. Before each MCP call the exporter keeps back what REST is projected to need until the window resets, plus 2% of the limit. The rate is the larger of its own REST calls and the project-wide usage seen in the headers beyond its own MCP calls (other pods, other clients of the key), over the last 10 minutes, and at least 6 calls a minute until 10 minutes of history exist, so a restart late in a window is safe. This applies even with both MCP limits at `0`. If the quota has no more room, MCP calls are skipped until it resets (their values stay stale) and one warning is logged, then one line when they resume.
- Hyperping does not report the MCP-specific limits (60/min, 600/h) remaining, so those are paced in memory per process. After a restart a few calls may be rejected; the pause handles it. With several replicas against one project, split `mcpCallsPerHour` between them.
- The budget is a ceiling, not a target: a refresh only makes the calls it needs. A full warm refresh of N monitors costs N + 3 calls (one alerts call, one response-time call and one MTTA call).
- Hyperping quotas differ per project (the REST quota is 800/h by default and can be raised). Each `projects:` entry can set its own `mcpCallsPerMinute` / `mcpCallsPerHour`; absent keys inherit the flags. Check a project's quota with `hyperping_api_rate_limit_limit`. The hot tier is the largest REST consumer (5 or more list calls per `--hot-ttl`), so raising `--hot-ttl` frees the most REST quota.

```yaml
- id: proj_core          # 2000/h REST quota
  apiKeyFile: /etc/hyperping/api-key-proj_core
  mcpCallsPerHour: 550
- id: proj_infra         # default 800/h REST quota: keep the global 450 or lower
  apiKeyFile: /etc/hyperping/api-key-proj_infra
  mcpCallsPerHour: 300
```

### Multi-project deployments

A single exporter Pod can serve multiple Hyperping projects (separate
accounts / API keys / billing scopes). Each project's metrics carry a
`project` constLabel set to the project's `id`, so series from
different projects coexist in one Prometheus tenant without name
collisions.

Single-project (legacy) deployments need no changes: the binary
synthesises a single `project="default"` entry from `--api-key` /
`HYPERPING_API_KEY` / `--api-key-file` and every metric series keeps
the same names as in chart 1.5.x.

To opt in, point `--projects-file` (or `HYPERPING_PROJECTS_FILE`) at a
YAML list:

```yaml
- id: hyp_core
  apiKeyFile: /etc/hyperping/api-key-hyp_core
  excludeNamePattern: '\[DRILL|\[TEST'  # per-project override
- id: hyp_infra
  apiKeyFile: /etc/hyperping/api-key-hyp_infra
```

Project ids must match `[a-zA-Z0-9._-]{1,64}` (same alphabet as the
tenant regex) and are globally unique within the file. Each entry sets
exactly one of `apiKey` (inline; dev only) or `apiKeyFile` (path to a
file containing the API key); the per-project `mcpUrl` and
`excludeNamePattern` fall back to the corresponding global flags when
empty, and the optional `mcpCallsPerMinute` / `mcpCallsPerHour` override
`--mcp-calls-per-minute` / `--mcp-calls-per-hour` for that project (see
[MCP call budget](#mcp-call-budget)).

The Helm chart's `config.projects` values knob renders the projects
file and the projected Secret volume that surfaces each project's API
key on disk; see `deploy/helm/hyperping-exporter/values.yaml` for the
full schema. Dashboards and alerts must be updated to add a
`project=<id>` (or `project=~<regex>`) selector during the rollout;
the dashboard migration in
[hyperping-automation](https://github.com/develeap/hyperping-automation)
tracks alongside this release.

> Set Grafana dashboard `$project` variable defaults to an explicit
> project id, **not** `All` or `.*`. The latter silently includes drill
> or staging series in headline numbers.

### Per-project cache tier overrides

When `--cache-mode=tiered` is set, the global `--hot-ttl` / `--warm-ttl`
/ `--cold-ttl` flags define the default refresh intervals applied to
every project. Some workloads want different settings per project: the
core production tenant may want HOT refreshes every 30s while a noisy
third-party tenant only needs SLA snapshots every few hours. The
projects file accepts an optional `cache:` block on any entry that
overrides any subset of the global tier knobs for that project:

```yaml
- id: hyp_core
  apiKeyFile: /etc/hyperping/api-key-hyp_core
  # No cache: block — inherits every global tier setting verbatim.

- id: hyp_infra
  apiKeyFile: /etc/hyperping/api-key-hyp_infra
  cache:
    warmTTL: "30m"  # Override only WARM; hot/cold inherit the globals.
    coldTTL: "2h"

- id: hyp_thirdparty
  apiKeyFile: /etc/hyperping/api-key-hyp_thirdparty
  cache:
    warmEnabled: false   # Skip WARM ticker entirely on this project.
    coldEnabled: false   # Skip COLD ticker entirely on this project.
```

Fields are all optional; absent keys inherit the corresponding global.
TTL values are Go duration strings (`60s`, `30m`, `2h`); enable flags
are bools.

Semantics:

- `<tier>TTL`: overrides the matching global TTL for this project only.
- `<tier>Enabled: false`: skips that tier's ticker for this project.
  No API calls land for that tier, and no series for that tier appear
  on the project's `/metrics` output. The other tiers and other
  projects are untouched.
- `hotEnabled: false` is rejected at startup: HOT carries every
  per-monitor up/down series and is the readiness gate, so disabling
  it produces a Pod that never readies and never scrapes.
- `<tier>TTL` set alongside `<tier>Enabled: false` is accepted with a
  startup warning. The enable flag wins; the TTL is ignored. Operators
  using config-merging tooling (overlays, patches) can land in this
  state during a rollout; we surface it instead of failing the boot.

At startup the binary emits one structured log line per project
showing the effective tier configuration after override resolution:

```
level=INFO msg="effective tier configuration" project=hyp_infra hot_ttl=1m0s warm_ttl=30m0s cold_ttl=2h0m0s hot_enabled=true warm_enabled=true cold_enabled=true
```

For dashboards, a new self-metric distinguishes "tier disabled by
operator" from "tier broken / no data":

```
hyperping_exporter_tier_disabled{project="hyp_thirdparty",tier="warm"} 1
hyperping_exporter_tier_disabled{project="hyp_thirdparty",tier="cold"} 1
```

The series is absence-based: only disabled (project, tier) pairs emit
a sample. A no-override config produces zero series here, and an
upgrade with no `cache:` blocks anywhere adds zero new series to the
registry.

A config with no `cache:` blocks anywhere produces byte-identical
behaviour to chart 1.6.x: same effective TTLs, same API call volume,
same series. The Helm chart's `config.projects[*].cache` knob passes
the block through to the rendered projects file verbatim; see
`deploy/helm/hyperping-exporter/values.yaml` for the schema.

### Multi-period metric emission

The period-bearing metric set (SLA ratio, downtime, outages, longest
outage, MTTR, MTTA, and the tenant SLA average) fans out across the
SLA report windows configured for each project. In projects-file mode the default window is
`24h` so a chart 1.7.x values.yaml renders byte-identical projects.yaml
on the wire; operators opt into the additional windows by setting the
`periods` field on a project entry (single-key mode uses `--periods` /
`HYPERPING_PERIODS` instead, defaulting to `24h,7d,30d` as before 1.8 so
`hyperping_tenant_health_score` and the 7d/30d SLA series keep working):

```yaml
- id: hyp_core
  apiKeyFile: /etc/hyperping/api-key-hyp_core
  periods: ["24h", "7d", "30d", "90d", "365d"]

- id: hyp_infra
  apiKeyFile: /etc/hyperping/api-key-hyp_infra
  # No periods field; resolves to ["24h"] (legacy behaviour).
```

Allowed tokens are `24h`, `7d`, `30d`, `90d`, `365d`. Any other token
produces an actionable parse-time error (the offending token and the
project id are both echoed in the error message). Duplicate tokens are
deduplicated; an empty list resolves to the `["24h"]` default.

Period -> tier mapping (fixed):

| Period      | Tier  |
|-------------|-------|
| `24h`       | warm  |
| `7d`        | cold  |
| `30d`       | cold  |
| `90d`       | cold  |
| `365d`      | cold  |

The mapping is enforced at emission: a project that disables the cold
tier (`cache.coldEnabled: false`) emits no `7d`/`30d`/`90d`/`365d`
series, regardless of what its `periods` list contains. The same is
true symmetrically for warm-disabled projects and the `24h` series.

The exporter takes one MCP `get_monitor_mtta` call per cold-mapped
period, passing the full list of HOT-known monitor UUIDs as
`monitor_uuids`. So 5 configured periods cost 5 MCP calls per cold
refresh tick rather than `N x 5` for a project with `N` monitors.
Per-period MTTR is sourced from the SLA report endpoint (which already
carries `MTTR` per window) so no extra MCP call is issued for MTTR
fan-out.

The cold MTTA call relies on the HOT snapshot having published; on the
first cold tick after a cold-start (HOT eager refresh runs first, so
this race is brief) it is skipped and recovers on the next tick.

> v1.8.0 shipped a pre-1.8.1 bug here: the cold MTTA call sent an
> empty `monitor_uuids` slice on the wrong assumption that this meant
> "every monitor". The actual MCP server semantic is the opposite
> (empty `monitor_uuids` returns project-level aggregate only,
> `monitors: []`), so cold MTTA series were silently empty in v1.8.0.
> v1.8.1 sends explicit UUIDs.

The `hyperping_data_age_seconds` self-metric gains a `period` label
alongside the existing `tier` label so operators can write
`max(data_age_seconds{period="30d"})` to see the freshness of a
specific window's source data. The label scheme in v1.8.0:

- HOT tier (legacy single-refresh ticker, or the tiered HOT tier that
  serves up/down state) has no window and emits one series with
  `period=""`.
- WARM and COLD tiers emit one series per configured period that maps
  to them (24h -> warm; 7d/30d/90d/365d -> cold). No empty-period
  legacy series is emitted for these tiers.

PromQL migration from 1.7.x:

```
# before
sum(data_age_seconds{tier="warm"})
# after: still works; counts the period(s) mapped to warm
sum(data_age_seconds{tier="warm"})
# explicit per-period query (new)
data_age_seconds{tier="warm", period="24h"}
```

The `hyperping_monitor_mtta_seconds` metric gains a `period` label in
v1.8.0; series identity for this metric is therefore different from
chart 1.7.x. PromQL referencing the unlabelled form must be updated.
See the CHANGELOG entry for v1.8.0 for the rollout notes.

---

## Available metrics

### Monitor metrics

| Metric | Type | Description | Labels |
|--------|------|-------------|--------|
| `hyperping_monitor_up` | Gauge | 1 if the monitor is up, 0 if down. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_paused` | Gauge | 1 if paused, 0 if active. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_check_interval_seconds` | Gauge | Frequency of checks. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_info` | Gauge | Metadata about the monitor. | `uuid`, `name`, `protocol`, `url`, `project_uuid`, `http_method` |
| `hyperping_monitor_ssl_expiration_days` | Gauge | Days until SSL cert expires. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_outage_active` | Gauge | 1 if currently in outage. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_active_outage_status_code` | Gauge | HTTP status code of active outage. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_escalation_tier` | Gauge | 1 (info only). | `uuid`, `name`, `tier` |
| `hyperping_monitor_in_maintenance` | Gauge | 1 if in a maintenance window. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_up_by_region` | Gauge | 1 if up in region, 0 if down. | `uuid`, `name`, `tenant`, `tier`, `region` |
| `hyperping_monitor_response_time_seconds` | Gauge | Average response time via MCP. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_mtta_seconds` | Gauge | Mean Time To Acknowledge via MCP. | `uuid`, `name`, `tenant`, `tier`, `period` |
| `hyperping_monitor_anomaly_count` | Gauge | Detected anomalies count via MCP. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_monitor_anomaly_score` | Gauge | Highest anomaly score via MCP. | `uuid`, `name`, `tenant`, `tier` |
| `hyperping_alerts` | Gauge | Recent alert snapshot count via MCP. | |
| `hyperping_monitor_sla_ratio` | Gauge | Monitor SLA (0–1). | `uuid`, `name`, `tenant`, `tier`, `period` |
| `hyperping_monitor_outages` | Gauge | Count of outages in period. | `uuid`, `name`, `tenant`, `tier`, `period` |
| `hyperping_monitor_downtime_seconds` | Gauge | Total downtime seconds in period. | `uuid`, `name`, `tenant`, `tier`, `period` |
| `hyperping_monitor_longest_outage_seconds` | Gauge | Longest outage seconds in period. | `uuid`, `name`, `tenant`, `tier`, `period` |
| `hyperping_monitor_mttr_seconds` | Gauge | Mean Time To Resolve in period. | `uuid`, `name`, `tenant`, `tier`, `period` |

### MTTA precondition (why the metric may be absent)

`hyperping_monitor_mtta_seconds` measures the mean time between an alert
firing upstream and a human acknowledging it. The metric has a hard
upstream precondition that the exporter cannot work around: the
Hyperping project must have **acknowledged** alerts in the queried
window. If `list_recent_alerts.rawAlerts[*].acknowledgedAt` is null for
every alert (no on-call schedule, no ack flow configured), MTTA is
empty across every configured period regardless of the exporter's
behavior. This is layer 3 of a three-layer chain:

1. **Layer 1 (server shape):** the MCP `get_monitor_mtta` tool must be
   called with the correct `monitor_uuids` shape. Pre-v1.8.1 the cold
   path sent empty uuids and got aggregate-only data; v1.8.1 fixed this
   for cold and v1.8.2 carries the fix into warm.
2. **Layer 2 (wiring quirk):** the warm tier must record per-monitor
   values from the response's `monitors` array, not the top-level
   aggregate. Pre-v1.8.2 this leaked aggregate zeros into per-monitor
   series. v1.8.2 fixes the wiring so warm matches cold semantically.
3. **Layer 3 (upstream data):** the project must actually acknowledge
   alerts. Layers 1 and 2 only get the exporter to "honest absence";
   the metric requires acks to exist.

Operator self-check:

- Hit MCP `list_recent_alerts` directly and look for non-null
  `acknowledgedAt` on at least one alert in the window.
- In Prometheus:
  `hyperping_alerts > 0 unless ignoring(period) hyperping_monitor_mtta_seconds`
  flags projects with alert history but no MTTA series at all.

v1.8.2 deliberately moves the metric from "misleadingly zero-emitting"
to "honest absence" for projects without acks. Dashboards and alerts
that treated MTTA series as always-present should switch to
`absent_over_time()` or accept gaps.

### Healthcheck metrics

| Metric | Type | Description | Labels |
|--------|------|-------------|--------|
| `hyperping_healthcheck_up` | Gauge | 1 if healthcheck is up. | `uuid`, `name` |
| `hyperping_healthcheck_paused` | Gauge | 1 if paused. | `uuid`, `name` |
| `hyperping_healthcheck_period_seconds` | Gauge | Expected ping interval. | `uuid`, `name` |

### Tenant & Global metrics

| Metric | Type | Description | Labels |
|--------|------|-------------|--------|
| `hyperping_tenant_monitors_up_ratio` | Gauge | Fraction of monitors up (0–1). | |
| `hyperping_tenant_active_outages` | Gauge | Total active outages. | |
| `hyperping_tenant_avg_sla_ratio` | Gauge | Average SLA ratio across visible monitors for the labelled period. | `period` |
| `hyperping_tenant_health_score` | Gauge | Composite health score (0–100). Requires the `30d` period. | |
| `hyperping_incidents_open` | Gauge | Count of open incidents. | |
| `hyperping_maintenance_windows_active` | Gauge | Active maintenance windows. | |
| `hyperping_monitors` | Gauge | Visible monitors (post `--exclude-name-pattern`). | |
| `hyperping_excluded_monitors` | Gauge | Monitors filtered out by `--exclude-name-pattern` (0 when no pattern set). | |
| `hyperping_healthchecks` | Gauge | Total healthchecks discovered. | |
| `hyperping_build_info` | Gauge | 1, labelled with build metadata. | `version`, `revision`, `goversion` |
| `hyperping_project_ready` | Gauge | 1 once the project's first refresh succeeded, else 0. Pod `/readyz` is the OR over all projects. | `project` |
| `hyperping_exporter_tier_disabled` | Gauge | 1 for each (project, tier) the projects file disables; absent when enabled. | `project`, `tier` |
| `hyperping_client_api_call_duration_seconds` | Histogram | Hyperping REST call latency. | `method`, `path`, `status_code` |
| `hyperping_client_retry_total` | Counter | REST retries by the SDK. | `method`, `path`, `attempt` |
| `hyperping_client_circuit_breaker_state` | Gauge | 1 for the SDK circuit breaker's current state. | `state` |
| `hyperping_mcp_initialize_total` | Counter | MCP `initialize` handshakes (1 in steady state). | |
| `hyperping_mcp_session_lost_total` | Counter | MCP calls that failed after the SDK's session recovery. | |
| `hyperping_mcp_call_rate_limited_total` | Counter | MCP calls the server rejected with a rate-limit error. | `method` |
| `hyperping_mcp_partial_refresh_total` | Counter | Refreshes where an MCP call failed and cached values were kept (MCP errors only; budget skips are not counted). | |
| `hyperping_scrape_success` | Gauge | 1 if last API scrape succeeded. Also 0 when outage or maintenance state is unknown after repeated ListOutages or ListMaintenance failures (tiered mode: more than 5 consecutive hot ticks), while monitors still publish. Until then the previous outage set and maintenance windows are kept. | |
| `hyperping_scrape_duration_seconds` | Gauge | Duration of last scrape. | |
| `hyperping_data_age_seconds` | Gauge | Seconds since last successful refresh of the tier; for a tier that has never succeeded, seconds since exporter start. | `tier`, `period` |
| `hyperping_cache_ttl_seconds` | Gauge | Hot refresh interval: `--cache-ttl` in legacy mode, the effective hot TTL in tiered mode. | |
| `hyperping_tier_ttl_seconds` | Gauge | Effective refresh interval of each active cache tier. Used by `HyperpingDataStale` for self-configuring per-tier thresholds. | `tier` |
| `hyperping_mcp_monitors_not_refreshed` | Gauge | Monitors whose per-monitor MCP value was not refreshed in the last refresh (MCP call budget, a rate-limit reply or an error); they keep their previous value. | `tier` (`warm`, `legacy`), `metric` (`response_time`, `mtta`, `anomalies`) |
| `hyperping_mcp_calls_deferred_total` | Counter | MCP calls a refresh planned but did not send because the call budget had no room before the refresh deadline, or the refresh stopped after a rate-limit reply. Monitors left out by design (the refresh's budget share) are not counted here; see `hyperping_mcp_monitors_not_refreshed`. | |
| `hyperping_api_rate_limit_limit` | Gauge | The project's Hyperping REST quota per window (800 an hour by default), from the `ratelimit` response header. MCP calls count toward it. | |
| `hyperping_api_rate_limit_remaining` | Gauge | Requests left in the project's current quota window, counted by Hyperping across every client of the project. MCP calls are held back when it would drop below what REST still needs. | |
| `hyperping_api_rate_limit_reset_timestamp_seconds` | Gauge | Unix time at which the project's quota window resets, as of the last response. Absent, like the other two, until a header has been read. | |
| `hyperping_mcp_oldest_value_age_seconds` | Gauge | Age of the oldest per-monitor MCP value: time since that monitor's value was last refreshed. Bounded in steady state, even when monitors are refreshed in turn; growing means MCP data is starved (quota held, rate limited or failing). | `tier` (`warm`, `legacy`), `metric` (`response_time`, `mtta`, `anomalies`) |

---

## Docker Compose full stack

### Exporter only (bring-your-own Prometheus)

If you already run Prometheus, add just the exporter:

```yaml
services:
  hyperping-exporter:
    image: khaledsalhabdeveleap/hyperping-exporter:latest
    environment:
      HYPERPING_API_KEY: "${HYPERPING_API_KEY}"
    ports:
      - "127.0.0.1:9312:9312"
    restart: unless-stopped
```

Then add this scrape config to your `prometheus.yml`:

```yaml
scrape_configs:
  - job_name: hyperping
    static_configs:
      - targets: ['localhost:9312']
    scrape_interval: 60s
```

### Full stack

Starts the exporter, Prometheus (with alert + recording rules), and Grafana:

```bash
# One-time setup: copy the example and fill in your credentials
cp deploy/.env.example deploy/.env
$EDITOR deploy/.env

# Then start the stack
make compose-up
```

`deploy/.env` is gitignored — never commit it. `GRAFANA_ADMIN_PASSWORD` is required; the stack will fail loudly if it is not set. All services bind to `127.0.0.1` only for local dev safety.

---

## Prometheus alerting rules

Pre-configured rules in `deploy/prometheus/alerts.yml`:

| Alert | Severity | Condition |
|-------|----------|-----------|
| `HyperpingMonitorDown` | critical | Monitor down for > 2 min (suppressed during active maintenance) |
| `HyperpingMonitorActiveOutage` | critical | Active outage for > 1 min (suppressed during active maintenance); keeps firing 90s after it clears |
| `HyperpingMultipleActiveOutages` | critical | > 10% of monitors with concurrent active outages |
| `HyperpingCoreMonitorDown` | critical | Core-tier monitor down for > 1 min (suppressed during active maintenance) |
| `HyperpingNoMonitors` | warning | Scrape succeeds but API returns zero monitors for > 10 min |
| `HyperpingOpenIncidents` | warning | Unresolved Hyperping incidents > 0 for 30 min |
| `HyperpingMonitorRegionalOutage` | warning | Monitor down in some regions but up in others (partial regional failure) for > 5 min |
| `HyperpingSSLExpiryWarning` | warning | SSL cert expiry < 14 days |
| `HyperpingSSLExpiryCritical` | critical | SSL cert expiry < 3 days |
| `HyperpingMonitorSLABreach24h` | warning | 24h SLA < 99% |
| `HyperpingMonitorSLABreach7d` | warning | 7d SLA < 99.5% |
| `HyperpingTenantSLADegraded` | critical | Fleet-wide 24h SLA < 95% |
| `HyperpingHealthcheckDown` | warning | Healthcheck missed for > 5 min |
| `HyperpingTenantHealthDegraded` | warning | Health score < 80 |
| `HyperpingTenantHealthCritical` | critical | Health score < 60 |
| `HyperpingMonitorAnomalyHigh` | warning | MCP anomaly score > 0.8 for > 15 min (MCP data; MCP is always on) |
| `HyperpingMonitorMTTAHigh` | warning | 24h MCP MTTA > 10 min for 1 hr (MCP data; MCP is always on) |
| `HyperpingExporterDown` | critical | Prometheus cannot scrape the exporter for > 5 min (`up == 0`; adjust the job matcher to your scrape job) |
| `HyperpingExporterScrapeFailure` | warning | API unreachable for > 5 min |
| `HyperpingOutageStateUnknown` | critical | `hyperping_scrape_success == 0` for > 1 min. Outage state is unknown after repeated ListOutages failures and `hyperping_monitor_outage_active` has been reset, so resolved outage alerts do not mean recovery. Not covered by the documented inhibit rule. `HyperpingMonitorActiveOutage` keeps firing for 90s after the reset (`keep_firing_for`), so there is no gap before this alert fires |
| `HyperpingDataStale` | warning | Any tier's data age > 2× that tier's `hyperping_tier_ttl_seconds` (so it follows `--hot-ttl` / `--warm-ttl` / `--cold-ttl` and per-project overrides). A tier that has never refreshed ages from exporter start, so it is covered too |

---

## Grafana dashboards

Importable JSON in `deploy/grafana/dashboards/`. Each dashboard declares a `DS_PROMETHEUS` input and can be loaded via Grafana's "Dashboards → Import → Upload JSON file":

| File | UID | Purpose |
|------|-----|---------|
| `fleet-overview.json` | `hyperping-fleet-overview` | Live UP/DOWN counts, active outages, tier SLA comparison for on-call. |
| `shared-infrastructure.json` | `hyperping-shared-infra` | Error-code breakdown and 422 anomaly detection across monitors. |
| `tenant-health.json` | `hyperping-tenant-health` | Per-tenant health score, SLA gauge, all-tenants ranking. |
| `sre-mcp.json` | `hyperping-sre-mcp` | MCP-derived response time, MTTA, anomaly score, and recent alerts. Backs `HyperpingMonitorAnomalyHigh` / `HyperpingMonitorMTTAHigh`; requires `--mcp-url`. |

The full Docker Compose stack auto-provisions all four via `deploy/grafana/provisioning/`.

---

## Relationship to terraform-provider-hyperping

This exporter shares the same API client as [hyperping/terraform-provider-hyperping](https://github.com/hyperping/terraform-provider-hyperping) via the [`github.com/hyperping/hyperping-go`](https://github.com/hyperping/hyperping-go) module. Both are now maintained by Hyperping; they began life as `develeap/hyperping-go` and `develeap/terraform-provider-hyperping`. There is no runtime dependency on the provider.

---

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| `error: API key required` at startup | `HYPERPING_API_KEY` not set | Export the env var or use `--api-key` |
| `/readyz` returns 503 | No successful API scrape yet | Wait up to `--cache-ttl`; check logs |
| `hyperping_scrape_success 0` | API unreachable or auth failure; or, in tiered mode, outage state unknown after more than 5 consecutive failed ListOutages hot ticks (monitors still publish, `hyperping_monitor_outage_active` is reset to 0) | Check API key, network, and logs. For the outage case check the Hyperping outages endpoint, the log line `hot tier list outages keeps failing` and alert `HyperpingOutageStateUnknown`. Do not read resolved outage alerts as recovery while it fires |
| `hyperping_data_age_seconds` rising | Circuit breaker open | Check Hyperping API status; wait 30s |
| Rate limit errors in logs | `--cache-ttl` too low | Increase cache-ttl to 60s or higher |

---

## License

MIT. See [LICENSE](LICENSE).
