#!/usr/bin/env python3
"""Helm chart render tests for hyperping-exporter.

Drives `helm template -f <fixture>` for each test case, parses the rendered
YAML, and asserts:

  - The Deployment's first container args list matches an expected list
    exactly. This literal comparison is the harness's load-bearing
    apply-time-failure detector: any template-side regression in quoting,
    escaping, or flag ordering surfaces here.
  - The chart-managed Secret is present or absent according to whether
    inline apiKey is set (existingSecret-only path).
  - Every string-typed scalar in the rendered manifest is a real Python
    str and JSON-encodes cleanly (a smoke check that decode produced
    well-formed strings; not a strict-mode YAML validator and not a
    substitute for `kubectl apply --dry-run=client`).

PyYAML is the only third-party dependency. helm must be on PATH; when it
is not, this script exits with code 2 and prints a clear install hint.
Exit code 0 on success, 1 on any assertion failure.

TDD pattern for new render-test cases: add (or update) the fixture first
so the existing harness goes red against the missing fixture or stale
assertion, then land the chart change and update the expected-args
literal so the harness goes green. This keeps each case load-bearing
(a template-side regression flips the assertion) rather than tautological.
"""
from __future__ import annotations

import json
import shutil
import subprocess
import sys
from pathlib import Path

import yaml

HERE = Path(__file__).resolve().parent
CHART = HERE.parent              # deploy/helm/hyperping-exporter
FIXTURES = HERE / "fixtures"
HELM = "helm"


def helm_template(fixture: str) -> str:
    """Render the chart with `-f <fixture>` and return rendered YAML."""
    return subprocess.check_output(
        [HELM, "template", "testrel", str(CHART), "-f", str(FIXTURES / fixture)],
        text=True,
    )


def docs(rendered: str) -> list[dict]:
    return [d for d in yaml.safe_load_all(rendered) if d]


def find_deployment(rendered: str) -> dict:
    for d in docs(rendered):
        if d.get("kind") == "Deployment":
            return d
    raise AssertionError("Deployment not found")


def find_secret(rendered: str) -> dict | None:
    for d in docs(rendered):
        if d.get("kind") == "Secret":
            return d
    return None


def _extract_projects_yaml(rendered: str) -> str | None:
    """Locate the rendered projects.yaml document and return it as plain text.

    The chart base64-encodes the document into the chart-managed Secret's
    `data` map (key `projects.yaml`). Under ESO mode the chart-managed
    Secret still carries the projects.yaml entry alongside any ExternalSecret
    target; an explicit `stringData` carry-through is also accepted. Return
    None when no candidate exists.
    """
    import base64

    for d in docs(rendered):
        if d.get("kind") != "Secret":
            continue
        sd = (d.get("stringData") or {})
        if "projects.yaml" in sd and isinstance(sd["projects.yaml"], str):
            return sd["projects.yaml"]
        data = (d.get("data") or {})
        if "projects.yaml" in data and isinstance(data["projects.yaml"], str):
            try:
                return base64.b64decode(data["projects.yaml"]).decode("utf-8")
            except (ValueError, UnicodeDecodeError):
                continue
    return None


def find_external_secret(rendered: str) -> dict | None:
    for d in docs(rendered):
        if d.get("kind") == "ExternalSecret":
            return d
    return None


def find_pdb(rendered: str) -> dict | None:
    for d in docs(rendered):
        if d.get("kind") == "PodDisruptionBudget":
            return d
    return None


def find_network_policy(rendered: str) -> dict | None:
    for d in docs(rendered):
        if d.get("kind") == "NetworkPolicy":
            return d
    return None


def find_cilium_network_policy(rendered: str) -> dict | None:
    for d in docs(rendered):
        if d.get("kind") == "CiliumNetworkPolicy":
            return d
    return None


def deployment_env(rendered: str) -> list[dict]:
    return (
        find_deployment(rendered)["spec"]["template"]["spec"]["containers"][0]
        .get("env", [])
    )


def assert_fail(case_name: str, fixture: str, expected_stderr_substring: str,
                forbidden_stdout_substring: str | None = None) -> None:
    """Run helm template and assert it exits non-zero AND stderr contains the
    given substring. Optionally assert a forbidden substring is absent from
    captured stdout (leakage-proof per Contract C8.1)."""
    proc = subprocess.run(
        [HELM, "template", "testrel", str(CHART), "-f", str(FIXTURES / fixture)],
        capture_output=True, text=True,
    )
    if proc.returncode == 0:
        print(f"FAIL {case_name}: expected helm template to fail; got returncode 0", file=sys.stderr)
        print(f"  stdout: {proc.stdout[:500]}", file=sys.stderr)
        sys.exit(1)
    if expected_stderr_substring not in proc.stderr:
        print(f"FAIL {case_name}: expected stderr to contain {expected_stderr_substring!r}", file=sys.stderr)
        print(f"  stderr: {proc.stderr[:1000]}", file=sys.stderr)
        sys.exit(1)
    if forbidden_stdout_substring is not None:
        if forbidden_stdout_substring in proc.stdout:
            print(f"FAIL {case_name}: forbidden substring {forbidden_stdout_substring!r} leaked into stdout", file=sys.stderr)
            print(f"  stdout: {proc.stdout[:1000]}", file=sys.stderr)
            sys.exit(1)
    print(f"PASS {case_name}: assert_fail({expected_stderr_substring!r}) rc={proc.returncode}")


def deployment_args(rendered: str) -> list[str]:
    return find_deployment(rendered)["spec"]["template"]["spec"]["containers"][0]["args"]


def find_all(rendered: str, kind: str) -> list[dict]:
    """Return every parsed document matching the given Kubernetes kind."""
    return [d for d in docs(rendered) if d.get("kind") == kind]


def deployment_image(rendered: str) -> str:
    return find_deployment(rendered)["spec"]["template"]["spec"]["containers"][0]["image"]


def labels_with_version(rendered: str) -> dict[str, str]:
    """Map each rendered resource that carries `app.kubernetes.io/version`
    to its value, keyed by `<kind>/<metadata.name>`. Useful so a regression
    pinpoints exactly which resource's labels block drifted.
    """
    out: dict[str, str] = {}
    for d in docs(rendered):
        labels = (d.get("metadata") or {}).get("labels") or {}
        v = labels.get("app.kubernetes.io/version")
        if v is not None:
            key = f"{d.get('kind')}/{d['metadata'].get('name')}"
            out[key] = v
    return out


def assert_scalars_clean(rendered: str, label: str) -> None:
    """Smoke check that the YAML decoder produced Python `str` scalars
    (not bytes, not surrogate-bearing objects) and that each such scalar
    JSON-encodes without error.

    What this is NOT: a kubectl apply --dry-run=client substitute. PyYAML
    is lenient and will accept inputs that stricter YAML decoders (such
    as the one Kubernetes uses) would reject; this walk catches neither
    that class of bug nor schema-level violations. It is purely a check
    that `helm template` produced parseable text whose string scalars are
    well-formed Python strings.

    The real apply-time-failure detection in this harness is the literal
    `assert_eq(deployment_args(...), BASELINE_ARGS + [...])` comparisons:
    those fix the rendered container args list to an exact expected value
    so any quoting, escaping, or template-side regression on the contract
    surfaces immediately.
    """
    def walk(node):
        if isinstance(node, dict):
            for v in node.values():
                walk(v)
        elif isinstance(node, list):
            for v in node:
                walk(v)
        elif isinstance(node, str):
            # Will raise on un-encodable strings; success here means the
            # scalar is a real Python str with no parser-confused bytes.
            json.dumps(node)
    for d in docs(rendered):
        walk(d)
    print(f"PASS {label}: rendered scalars are clean")


def assert_eq(actual, expected, label: str) -> None:
    if actual != expected:
        print(f"FAIL {label}", file=sys.stderr)
        print(f"  expected: {expected!r}", file=sys.stderr)
        print(f"  actual:   {actual!r}", file=sys.stderr)
        sys.exit(1)
    print(f"PASS {label}")


# Baseline args list when only required values are set. Order matters and
# matches templates/deployment.yaml. The chart's `service.port` default is
# 9312; metricsPath default `/metrics`; cacheTTL `60s`; logLevel `info`;
# logFormat `text`. Any change to these defaults requires updating this
# constant (and is itself a behaviour change reviewers should notice).
BASELINE_ARGS = [
    "--listen-address=:9312",
    "--metrics-path=/metrics",
    "--cache-ttl=60s",
    "--log-level=info",
    "--log-format=text",
]


# Default image and version contract. The chart's `image.repository`
# default must resolve on Docker Hub, and `appVersion` must match a tag
# that actually understands the flags this chart now renders
# (`--mcp-url` since v1.2.0, `--exclude-name-pattern` since v1.3.0,
# `--cache-mode` / `--hot-ttl` / `--warm-ttl` / `--cold-ttl` since v1.5.0).
# Published binary: khaledsalhabdeveleap/hyperping-exporter:1.5.0 (the
# release that adds the tiered cache mode behind --cache-mode=tiered,
# bumps hyperping-go to v0.6.0 for WithStatus support, and adds the
# tier label to hyperping_data_age_seconds; chart 1.5.3 ships this
# image as its default).
EXPECTED_IMAGE_DEFAULT = "khaledsalhabdeveleap/hyperping-exporter:1.11.0"
EXPECTED_VERSION = "1.11.0"
EXPECTED_CHART_LABEL = "hyperping-exporter-1.11.0"


def main() -> int:
    if shutil.which(HELM) is None:
        print("ERROR: helm binary not on PATH. Install Helm v3.x.", file=sys.stderr)
        return 2

    # Case 1 — defaults: args list is exactly the baseline (contract 2).
    rendered = helm_template("default.values.yaml")
    assert_eq(deployment_args(rendered), BASELINE_ARGS,
              "defaults: args list equals baseline (no new flags emitted)")
    assert find_secret(rendered) is not None, \
        "FAIL defaults: chart-managed Secret should be present"
    print("PASS defaults: chart-managed Secret present")
    # Image and version-label contract: defaults must point at the
    # published binary, and every resource that carries the common
    # labels block must advertise the matching `app.kubernetes.io/version`.
    assert_eq(deployment_image(rendered), EXPECTED_IMAGE_DEFAULT,
              "defaults: Deployment image equals published Docker Hub tag")
    versions = labels_with_version(rendered)
    # Expect the label on every chart-labelled resource. Default render emits
    # Secret, Service, Deployment. NetworkPolicy is opt-in (architectural
    # decision: NP enablement is a cluster fact the chart cannot assume).
    # Cilium variant and ExternalSecret remain opt-in. Use set-difference
    # enumeration so a future additional resource produces a clear "new
    # resource" diff rather than a tuple mismatch (Contract C8.3).
    expected_versions: dict[str, str] = {}
    for kind in ("Secret", "Service", "Deployment"):
        for d in find_all(rendered, kind):
            expected_versions[f"{kind}/{d['metadata']['name']}"] = EXPECTED_VERSION
    # Lock the default-off contract: no NP/CNP under chart defaults.
    assert find_network_policy(rendered) is None, \
        "FAIL defaults: NetworkPolicy must be absent under chart defaults (NP is operator opt-in)"
    assert find_cilium_network_policy(rendered) is None, \
        "FAIL defaults: CiliumNetworkPolicy must be absent under chart defaults"
    print("PASS defaults: no NetworkPolicy / CiliumNetworkPolicy rendered (operator opt-in)")
    # Lock the tmpfs default-off contract: no volumes / volumeMounts under
    # chart defaults. Operators enable tmpfs.enabled explicitly for /tmp
    # scratch space against readOnlyRootFilesystem.
    dep_default = find_deployment(rendered)
    container_default = dep_default["spec"]["template"]["spec"]["containers"][0]
    assert "volumeMounts" not in container_default, \
        f"FAIL defaults: container must not have volumeMounts under defaults; got {container_default.get('volumeMounts')!r}"
    assert "volumes" not in dep_default["spec"]["template"]["spec"], \
        f"FAIL defaults: pod spec must not have volumes under defaults; got {dep_default['spec']['template']['spec'].get('volumes')!r}"
    print("PASS defaults: no volumes / volumeMounts (tmpfs opt-in)")
    missing = set(expected_versions) - set(versions)
    extra = set(versions) - set(expected_versions)
    if missing or extra:
        print(
            f"FAIL defaults: app.kubernetes.io/version label coverage drift; "
            f"missing={sorted(missing)} extra={sorted(extra)}",
            file=sys.stderr,
        )
        sys.exit(1)
    assert_eq(versions, expected_versions,
              f"defaults: app.kubernetes.io/version label is {EXPECTED_VERSION} on every labelled resource")
    # helm.sh/chart label coverage: every labelled resource carries the
    # chart-version label sourced from the CHART_VERSION anchor.
    chart_labels: dict[str, str] = {}
    for d in docs(rendered):
        labels = (d.get("metadata") or {}).get("labels") or {}
        v = labels.get("helm.sh/chart")
        if v is not None:
            chart_labels[f"{d.get('kind')}/{d['metadata'].get('name')}"] = v
    expected_chart_labels = {k: EXPECTED_CHART_LABEL for k in expected_versions}
    assert_eq(chart_labels, expected_chart_labels,
              f"defaults: helm.sh/chart label is {EXPECTED_CHART_LABEL} on every labelled resource")
    assert_scalars_clean(rendered, "defaults")

    # Case 2 — existingSecret path. No chart-managed Secret rendered; args
    # list is still exactly the baseline.
    rendered = helm_template("existing-secret.values.yaml")
    assert_eq(deployment_args(rendered), BASELINE_ARGS,
              "existing-secret: args list equals baseline")
    assert find_secret(rendered) is None, \
        "FAIL existing-secret: chart-managed Secret must NOT be present"
    print("PASS existing-secret: chart-managed Secret absent (external secret consumed)")
    # Deployment env still references the external secret name.
    env = find_deployment(rendered)["spec"]["template"]["spec"]["containers"][0]["env"]
    secret_ref = env[0]["valueFrom"]["secretKeyRef"]["name"]
    assert_eq(secret_ref, "my-external-secret",
              "existing-secret: container env references the external secret")
    assert_scalars_clean(rendered, "existing-secret")

    # Case 3 — ASCII regex. args list is baseline + exactly one new entry.
    rendered = helm_template("ascii-regex.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--exclude-name-pattern=^prod-"],
              "ascii regex: args list = baseline + one new entry")
    assert_scalars_clean(rendered, "ascii regex")

    # Case 4 — README documented example (contract 1, contract 4, load-bearing).
    # Exact README spelling: '\[DRILL|\[TEST'. The chart transports this
    # verbatim; whether the string is a "correct" RE2 regex is owned by
    # the README, not by the chart.
    pattern = r"\[DRILL|\[TEST"
    rendered = helm_template("readme-regex.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + [f"--exclude-name-pattern={pattern}"],
              "README example: args list contains the exact README literal")
    assert_scalars_clean(rendered, "README example")

    # Case 5 — regex containing a single quote (Option C handles it).
    rendered = helm_template("single-quote-regex.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--exclude-name-pattern=^test'name"],
              "single-quote regex: args list contains literal apostrophe")
    assert_scalars_clean(rendered, "single-quote regex")

    # Case 6 — mcpUrl alone.
    rendered = helm_template("mcp-url.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--mcp-url=https://mcp.example.com/v1/mcp"],
              "mcp-url: args list = baseline + one new entry")
    assert_scalars_clean(rendered, "mcp-url")

    # Case 7 — both flags together. Args list contains both new entries
    # in the order the template renders them (excludeNamePattern first).
    rendered = helm_template("both-flags.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + [
                  f"--exclude-name-pattern={pattern}",
                  "--mcp-url=https://mcp.example.com/v1/mcp",
              ],
              "combo: args list = baseline + both new entries in template order")
    assert_scalars_clean(rendered, "combo")

    # Case 8 — regex containing literal double quotes. YAML single-quoted
    # scalar `'"foo"'` decodes to the string `"foo"` (quotes intact).
    # toJson escapes those quotes; Kubernetes' YAML decoder reverses the
    # escape, so the container sees `--exclude-name-pattern="foo"` as a
    # single arg with embedded quote characters.
    rendered = helm_template("quote-regex.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ['--exclude-name-pattern="foo"'],
              "quote regex: args list contains literal double quotes")
    assert_scalars_clean(rendered, "quote regex")

    # Case 9 — mcpUrl whose query value embeds a literal `"` and `\`. This
    # is the load-bearing mutation test for the `toJson` rendering of
    # mcpUrl: both characters require JSON escaping, so a naive
    # `"--mcp-url={{ .Values.config.mcpUrl }}"` template would either fail
    # helm's YAML output or decode to a different string. The fixture's
    # single-quoted YAML preserves `\` literally; `toJson` escapes both
    # `"` and `\`; Kubernetes' YAML decoder reverses both escapes, so the
    # container sees the source URL byte-for-byte.
    rendered = helm_template("mcp-url-query.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + [
                  '--mcp-url=https://mcp.example.com/v1/mcp?token="ab\\cd"',
              ],
              "mcp-url query: URL with literal quote and backslash passes through verbatim")
    assert_scalars_clean(rendered, "mcp-url query")

    # ---- v1.5.0 cases ----
    # Case 10 — external-secret positive render.
    rendered = helm_template("external-secret.values.yaml")
    es = find_external_secret(rendered)
    assert es is not None, "FAIL external-secret: ExternalSecret missing"
    assert find_secret(rendered) is None, \
        "FAIL external-secret: chart-managed Secret must NOT render alongside ExternalSecret"
    assert_eq(es["spec"]["secretStoreRef"]["name"], "my-store",
              "external-secret: secretStoreRef.name passes through")
    assert_eq(es["spec"]["target"]["name"], "testrel-hyperping-exporter",
              "external-secret: target.name equals chart fullname")
    print("PASS external-secret: ExternalSecret rendered with chart Secret absent")
    assert_scalars_clean(rendered, "external-secret")

    # Case 11 — external-secret-defaults (default refreshInterval + apiVersion).
    # apiVersion default flipped to external-secrets.io/v1 in chart 1.5.1
    # (CRDs-catalog pin moved to a main-branch SHA that ships the v1 schema).
    rendered = helm_template("external-secret-defaults.values.yaml")
    es = find_external_secret(rendered)
    assert es is not None, "FAIL external-secret-defaults: ExternalSecret missing"
    assert_eq(es["apiVersion"], "external-secrets.io/v1",
              "external-secret-defaults: apiVersion default is v1")
    assert_eq(es["spec"]["refreshInterval"], "1h",
              "external-secret-defaults: refreshInterval default is 1h")
    assert_scalars_clean(rendered, "external-secret-defaults")

    # Case 11a — external-secret-v1beta1 backwards-compat path. Operators
    # pinned to ESO < 0.10 (no v1 CRD) explicitly opt into v1beta1.
    rendered = helm_template("external-secret-v1beta1.values.yaml")
    es = find_external_secret(rendered)
    assert es is not None, "FAIL external-secret-v1beta1: ExternalSecret missing"
    assert_eq(es["apiVersion"], "external-secrets.io/v1beta1",
              "external-secret-v1beta1: apiVersion honored as v1beta1")
    assert_scalars_clean(rendered, "external-secret-v1beta1")

    # Case 11b — tmpfs.enabled mounts an emptyDir at /tmp. Verifies the
    # opt-in knob for readOnlyRootFilesystem: true future-proofing.
    rendered = helm_template("tmpfs-enabled.values.yaml")
    dep_t = find_deployment(rendered)
    pod_spec = dep_t["spec"]["template"]["spec"]
    container_t = pod_spec["containers"][0]
    mounts = container_t.get("volumeMounts") or []
    tmp_mounts = [m for m in mounts if m.get("name") == "tmp"]
    assert len(tmp_mounts) == 1, f"FAIL tmpfs-enabled: expected one 'tmp' volumeMount, got {mounts!r}"
    assert_eq(tmp_mounts[0]["mountPath"], "/tmp",
              "tmpfs-enabled: mountPath is /tmp")
    volumes = pod_spec.get("volumes") or []
    tmp_vols = [v for v in volumes if v.get("name") == "tmp"]
    assert len(tmp_vols) == 1, f"FAIL tmpfs-enabled: expected one 'tmp' volume, got {volumes!r}"
    emptydir = tmp_vols[0].get("emptyDir") or {}
    assert_eq(emptydir.get("medium"), "Memory",
              "tmpfs-enabled: emptyDir.medium honored as Memory")
    assert_eq(emptydir.get("sizeLimit"), "16Mi",
              "tmpfs-enabled: emptyDir.sizeLimit honored as 16Mi")
    print("PASS tmpfs-enabled: /tmp emptyDir mount and volume rendered with knob values")
    assert_scalars_clean(rendered, "tmpfs-enabled")

    # Case 12 — external-secret-missing-store assert_fail.
    assert_fail("external-secret-missing-store",
                "external-secret-missing-store.values.yaml",
                "secretStoreRef.name is required")

    # Case 12a — externalSecret.apiVersion typo aborts the render (C-3).
    # Without this guard a value like `external-secrets.io/v1beata1`
    # rendered verbatim and surfaced only at apply time as
    # `no matches for kind ExternalSecret in version ...`.
    assert_fail("externalsecret-bad-apiversion",
                "externalsecret-bad-apiversion-fails.values.yaml",
                "externalSecret.apiVersion")

    # Case 12b — externalSecret.secretStoreRef.kind outside the supported
    # set aborts the render (C-3). Same rationale as the apiVersion guard.
    assert_fail("externalsecret-bad-storekind",
                "externalsecret-bad-storekind-fails.values.yaml",
                "externalSecret.secretStoreRef.kind")

    # Case 13 — replicas-zero positive render with NO source.
    rendered = helm_template("replicas-zero.values.yaml")
    dep = find_deployment(rendered)
    assert_eq(dep["spec"]["replicas"], 0,
              "replicas-zero: Deployment replicas is 0")
    env = deployment_env(rendered)
    assert all(e.get("name") != "HYPERPING_API_KEY" for e in env), \
        "FAIL replicas-zero: env block must omit HYPERPING_API_KEY when no source set"
    print("PASS replicas-zero: env block suppressed (no secret source)")
    assert find_pdb(rendered) is None, \
        "FAIL replicas-zero: PDB must be absent"
    print("PASS replicas-zero: PDB absent")
    assert_scalars_clean(rendered, "replicas-zero")

    # Case 14 — replicas-multi assert_fail.
    assert_fail("replicas-multi", "replicas-multi.values.yaml",
                "replicaCount must be 0 or 1")

    # Case 15 — apikey + existingSecret conflict.
    assert_fail("secret-conflict-apikey-and-existing",
                "secret-conflict-apikey-and-existing.values.yaml",
                "config.apiKey")
    # Re-check existingSecret named:
    proc = subprocess.run(
        [HELM, "template", "testrel", str(CHART),
         "-f", str(FIXTURES / "secret-conflict-apikey-and-existing.values.yaml")],
        capture_output=True, text=True,
    )
    assert "config.existingSecret" in proc.stderr, \
        f"FAIL secret-conflict-apikey-and-existing: stderr missing existingSecret mention: {proc.stderr[:300]}"
    print("PASS secret-conflict-apikey-and-existing: conflict names both sources")

    # Case 16 — apikey + externalSecret conflict.
    assert_fail("secret-conflict-apikey-and-external",
                "secret-conflict-apikey-and-external.values.yaml",
                "externalSecret.enabled")
    proc = subprocess.run(
        [HELM, "template", "testrel", str(CHART),
         "-f", str(FIXTURES / "secret-conflict-apikey-and-external.values.yaml")],
        capture_output=True, text=True,
    )
    assert "config.apiKey" in proc.stderr, \
        f"FAIL secret-conflict-apikey-and-external: stderr missing apiKey mention: {proc.stderr[:300]}"
    print("PASS secret-conflict-apikey-and-external: conflict names both sources")

    # Case 17 — existingSecret + externalSecret conflict.
    assert_fail("secret-conflict-existing-and-external",
                "secret-conflict-existing-and-external.values.yaml",
                "config.existingSecret")
    proc = subprocess.run(
        [HELM, "template", "testrel", str(CHART),
         "-f", str(FIXTURES / "secret-conflict-existing-and-external.values.yaml")],
        capture_output=True, text=True,
    )
    assert "externalSecret.enabled" in proc.stderr, \
        f"FAIL secret-conflict-existing-and-external: stderr missing externalSecret mention: {proc.stderr[:300]}"
    print("PASS secret-conflict-existing-and-external: conflict names both sources")

    # Case 18 — missing source at replicaCount: 1.
    assert_fail("secret-source-missing", "secret-source-missing.values.yaml",
                "secret-source missing")

    # Case 22 — cache-ttl-numeric (non-default quoted duration).
    rendered = helm_template("cache-ttl-numeric.values.yaml")
    args = deployment_args(rendered)
    expected = [a if not a.startswith("--cache-ttl=") else "--cache-ttl=30s" for a in BASELINE_ARGS]
    assert_eq(args, expected,
              "cache-ttl-numeric: non-default cacheTTL renders byte-clean through helper")
    assert_scalars_clean(rendered, "cache-ttl-numeric")

    # Case 23 — cache-ttl-int-fails (bare int aborts).
    assert_fail("cache-ttl-int-fails", "cache-ttl-int-fails.values.yaml",
                "must be a non-empty quoted Go duration")

    # Case 23a — cache-ttl empty string aborts (C-4). The kindIs string
    # check alone admitted "" and rendered `--cache-ttl=`, which the
    # binary's flag.Duration parser rejects at startup. validateCacheTTL
    # now rejects empty string at render time.
    assert_fail("cache-ttl-empty-fails", "cache-ttl-empty-fails.values.yaml",
                "empty string is rejected")

    # Case 24 — log-level-numeric (typed input renders clean).
    rendered = helm_template("log-level-numeric.values.yaml")
    args = deployment_args(rendered)
    for a in args:
        assert "%!s" not in a, f"FAIL log-level-numeric: Sprig formatting artefact in {a!r}"
        assert isinstance(a, str), f"FAIL log-level-numeric: non-str arg {a!r}"
    # The numeric logLevel coerces to a string in the rendered arg.
    assert any(a.startswith("--log-level=") for a in args), \
        f"FAIL log-level-numeric: no --log-level arg in {args!r}"
    print("PASS log-level-numeric: args contain no %!s artefacts")
    assert_scalars_clean(rendered, "log-level-numeric")

    # Case 25 — metrics-path-with-special-chars (quotes + backslash round-trip).
    rendered = helm_template("metrics-path-with-special-chars.values.yaml")
    args = deployment_args(rendered)
    assert '--metrics-path=/m"e\\trics' in args, \
        f"FAIL metrics-path-special: expected literal special-char path, got args={args!r}"
    print("PASS metrics-path-with-special-chars: special chars round-trip")
    assert_scalars_clean(rendered, "metrics-path-with-special-chars")

    # Case 19 — networkpolicy-default positive render. NP is opt-in, so the
    # fixture sets enabled: true explicitly. Asserts vanilla NP shape: DNS
    # egress targets default kube-dns selectors; TCP/443 egress carries the
    # RFC1918 except list.
    rendered = helm_template("networkpolicy-default.values.yaml")
    np = find_network_policy(rendered)
    assert np is not None, "FAIL networkpolicy-default: NetworkPolicy missing"
    assert find_cilium_network_policy(rendered) is None, \
        "FAIL networkpolicy-default: CiliumNetworkPolicy must be absent"
    egress = np["spec"]["egress"]
    # DNS rule: matches default kube-dns selectors in kube-system.
    dns_rules = [r for r in egress if any(p.get("port") == 53 for p in r.get("ports", []))]
    assert dns_rules, "FAIL networkpolicy-default: DNS egress rule missing"
    for r in dns_rules:
        peer = (r.get("to") or [{}])[0]
        ns_labels = (peer.get("namespaceSelector") or {}).get("matchLabels") or {}
        pod_labels = (peer.get("podSelector") or {}).get("matchLabels") or {}
        assert ns_labels.get("kubernetes.io/metadata.name") == "kube-system", \
            f"FAIL networkpolicy-default: DNS rule namespaceSelector drift: {ns_labels!r}"
        assert pod_labels.get("k8s-app") == "kube-dns", \
            f"FAIL networkpolicy-default: DNS rule podSelector drift: {pod_labels!r}"
    # HTTPS rule: 0.0.0.0/0 with RFC1918 except list restored (architectural
    # rollback of 1.5.0's "remove except" choice; operators on in-cluster
    # egress gateway override via networkPolicy.egress.except: []).
    https_rules = [r for r in egress if any(p.get("port") == 443 for p in r.get("ports", []))]
    assert https_rules, "FAIL networkpolicy-default: TCP/443 egress rule missing"
    # 169.254.0.0/16 (link-local) keeps cloud metadata endpoints such as
    # 169.254.169.254 (instance credentials) out of reach.
    expected_except = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"]
    for r in https_rules:
        for to in r.get("to", []):
            ipb = to.get("ipBlock") or {}
            assert ipb.get("cidr") == "0.0.0.0/0", \
                f"FAIL networkpolicy-default: HTTPS rule cidr drift: {ipb!r}"
            assert ipb.get("except") == expected_except, \
                f"FAIL networkpolicy-default: HTTPS rule except drift: got {ipb.get('except')!r}, want {expected_except!r}"
    print("PASS networkpolicy-default: vanilla NP egress shape (default DNS selectors + TCP/443 with RFC1918 except)")
    assert_scalars_clean(rendered, "networkpolicy-default")

    # Case 19a — networkpolicy DNS and egress knob override. Locks the
    # configurability contract: operators on NodeLocal-like setups or with
    # different CoreDNS labels can retarget the DNS rule; operators on
    # in-cluster egress gateways can clear the except list.
    rendered = helm_template("networkpolicy-dns-override.values.yaml")
    np = find_network_policy(rendered)
    assert np is not None, "FAIL networkpolicy-dns-override: NetworkPolicy missing"
    egress = np["spec"]["egress"]
    dns_rules = [r for r in egress if any(p.get("port") == 53 for p in r.get("ports", []))]
    assert dns_rules, "FAIL networkpolicy-dns-override: DNS egress rule missing"
    peer = dns_rules[0]["to"][0]
    ns_labels = peer["namespaceSelector"]["matchLabels"]
    pod_labels = peer["podSelector"]["matchLabels"]
    assert ns_labels.get("kubernetes.io/metadata.name") == "dns-system", \
        f"FAIL networkpolicy-dns-override: DNS rule namespaceSelector did not honor override: {ns_labels!r}"
    assert pod_labels == {"app": "coredns", "tier": "control-plane"}, \
        f"FAIL networkpolicy-dns-override: DNS rule podSelector did not honor override: {pod_labels!r}"
    https_rules = [r for r in egress if any(p.get("port") == 443 for p in r.get("ports", []))]
    for r in https_rules:
        for to in r.get("to", []):
            ipb = to.get("ipBlock") or {}
            assert "except" not in ipb, \
                f"FAIL networkpolicy-dns-override: empty except: [] should drop the key, got {ipb!r}"
    print("PASS networkpolicy-dns-override: dns.namespace, dns.podLabels, and egress.except: [] honored")
    assert_scalars_clean(rendered, "networkpolicy-dns-override")

    # PodDisruptionBudget was removed in chart 1.5.0. The exporter is a
    # singleton (validateReplicaCount aborts at replicaCount > 1), which
    # means a PDB rendering gate is unreachable for any production caller
    # (you cannot have a "max-unavailable" budget across a single replica
    # without blocking node drains). The chart no longer renders a PDB
    # under any input. The replicas-zero case above keeps a positive
    # `find_pdb is None` assertion to lock that in.

    # Case 30 — cilium-egress-only.
    rendered = helm_template("networkpolicy-cilium-defaults.values.yaml")
    cnp = find_cilium_network_policy(rendered)
    assert cnp is not None, "FAIL cilium-egress-only: CiliumNetworkPolicy missing"
    assert find_network_policy(rendered) is None, \
        "FAIL cilium-egress-only: vanilla NetworkPolicy must be absent"
    # Ingress lockdown asymmetry fix (R8): when ingressFrom is empty, the
    # Cilium variant must explicitly set enableDefaultDeny.ingress: true so
    # ingress is denied by default like vanilla NP. Without this Cilium
    # leaves ingress unrestricted (the implicit deny does NOT apply when an
    # endpoint has only egress rules).
    edd = cnp["spec"].get("enableDefaultDeny") or {}
    assert edd.get("ingress") is True, \
        f"FAIL cilium-egress-only: enableDefaultDeny.ingress must be true to match vanilla NP semantics; got {edd!r}"
    assert "ingress" not in cnp["spec"], \
        f"FAIL cilium-egress-only: ingress key must be DROPPED (not [])"
    assert "egress" in cnp["spec"], "FAIL cilium-egress-only: egress key required"
    # FQDN block in egress
    fqdn_rules = [r for r in cnp["spec"]["egress"] if "toFQDNs" in r]
    assert fqdn_rules, "FAIL cilium-egress-only: no toFQDNs rule"
    assert any(
        any(f.get("matchName") == "api.hyperping.io" for f in r.get("toFQDNs", []))
        for r in fqdn_rules
    ), "FAIL cilium-egress-only: api.hyperping.io matchName missing"
    # DNS proxy interception (R5): the DNS egress rule MUST carry
    # rules.dns under toPorts so Cilium's DNS proxy intercepts queries and
    # learns the FQDN-to-IP mapping consumed by the toFQDNs rule. Without
    # this block, toFQDNs never matches and egress to api.hyperping.io is
    # dropped on a real Cilium-enforced cluster.
    dns_rules = [
        r for r in cnp["spec"]["egress"]
        if any(
            (ep.get("matchLabels") or {}).get("k8s-app") == "kube-dns"
            for ep in r.get("toEndpoints", [])
        )
    ]
    assert dns_rules, "FAIL cilium-egress-only: kube-dns toEndpoints rule missing"
    dns_rule = dns_rules[0]
    to_ports = dns_rule.get("toPorts") or []
    assert to_ports, "FAIL cilium-egress-only: kube-dns rule missing toPorts"
    dns_proxy_spec = (to_ports[0].get("rules") or {}).get("dns")
    assert dns_proxy_spec, \
        f"FAIL cilium-egress-only: kube-dns toPorts must include rules.dns for FQDN interception; got {to_ports!r}"
    assert any("matchPattern" in entry or "matchName" in entry for entry in dns_proxy_spec), \
        f"FAIL cilium-egress-only: rules.dns must have matchPattern or matchName entries; got {dns_proxy_spec!r}"
    print("PASS cilium-egress-only: CiliumNetworkPolicy egress-only with toFQDNs + rules.dns + enableDefaultDeny.ingress")
    assert_scalars_clean(rendered, "cilium-egress-only")

    # Case 31 — cilium-ingress-matchlabels.
    # When the operator supplies only a podSelector (no namespaceSelector),
    # the rendered fromEndpoints peer MUST be namespace-scoped to the
    # release namespace via k8s:io.kubernetes.pod.namespace (R7). Cilium's
    # EndpointSelector matches across ALL namespaces in the absence of
    # this label, which would silently widen ingress trust compared to
    # vanilla NetworkPolicy.from.podSelector (which is scoped to the
    # policy's namespace).
    rendered = helm_template("networkpolicy-cilium-with-ingress.values.yaml")
    cnp = find_cilium_network_policy(rendered)
    assert cnp is not None, "FAIL cilium-matchlabels: CiliumNetworkPolicy missing"
    assert "ingress" in cnp["spec"], "FAIL cilium-matchlabels: ingress key required"
    from_endpoints = cnp["spec"]["ingress"][0]["fromEndpoints"]
    assert from_endpoints[0]["matchLabels"]["app.kubernetes.io/name"] == "prometheus", \
        f"FAIL cilium-matchlabels: matchLabels drift {from_endpoints!r}"
    ns_label = from_endpoints[0]["matchLabels"].get("k8s:io.kubernetes.pod.namespace")
    assert ns_label == "default", \
        f"FAIL cilium-matchlabels: namespace scoping label missing; expected k8s:io.kubernetes.pod.namespace=default, got {from_endpoints[0]['matchLabels']!r}"
    print("PASS cilium-ingress-matchlabels: matchLabels flatten into EndpointSelector and namespace-scope label is present")
    assert_scalars_clean(rendered, "cilium-ingress-matchlabels")

    # Case 32 — cilium-ingress-matchexpressions.
    rendered = helm_template("networkpolicy-cilium-matchexpressions.values.yaml")
    cnp = find_cilium_network_policy(rendered)
    assert cnp is not None, "FAIL cilium-matchexpressions: CiliumNetworkPolicy missing"
    me = cnp["spec"]["ingress"][0]["fromEndpoints"][0].get("matchExpressions")
    assert me, "FAIL cilium-matchexpressions: matchExpressions missing"
    assert me[0]["key"] == "app.kubernetes.io/name" and me[0]["operator"] == "In", \
        f"FAIL cilium-matchexpressions: drift {me!r}"
    print("PASS cilium-ingress-matchexpressions: matchExpressions preserved")
    assert_scalars_clean(rendered, "cilium-ingress-matchexpressions")

    # Case 33 — cilium-ingress-mixed (matchLabels + matchExpressions + ns shortcut).
    rendered = helm_template("networkpolicy-cilium-mixed.values.yaml")
    cnp = find_cilium_network_policy(rendered)
    assert cnp is not None, "FAIL cilium-mixed: CiliumNetworkPolicy missing"
    peer = cnp["spec"]["ingress"][0]["fromEndpoints"][0]
    assert peer["matchLabels"]["tier"] == "monitoring", \
        f"FAIL cilium-mixed: matchLabels lost"
    assert peer["matchLabels"]["k8s:io.kubernetes.pod.namespace"] == "monitoring", \
        f"FAIL cilium-mixed: namespace shortcut conversion lost: {peer!r}"
    assert peer["matchExpressions"][0]["key"] == "app.kubernetes.io/name", \
        f"FAIL cilium-mixed: matchExpressions lost"
    print("PASS cilium-ingress-mixed: matchLabels + matchExpressions + ns shortcut")
    assert_scalars_clean(rendered, "cilium-ingress-mixed")

    # Case 34 — cilium ipBlock-only abort.
    assert_fail("cilium-ipblock-only-fails",
                "networkpolicy-cilium-ipblock-only.values.yaml",
                "ipBlock peers are not supported")

    # Case 35 — cilium selectorless abort.
    assert_fail("cilium-selectorless-fails",
                "networkpolicy-cilium-selectorless.values.yaml",
                "peer must have a podSelector or namespaceSelector")

    # Case 36 — cilium foreign-ns-label abort.
    assert_fail("cilium-foreign-ns-label-fails",
                "networkpolicy-cilium-foreign-namespace-label.values.yaml",
                "k8s:io.kubernetes.pod.namespace.labels")

    # Case 39 — validateNoTestKeys rejects non-_test-prefixed keys (R4).
    # The chart currently has NO consumer of `internal._test*` keys (the
    # prior PDB rendering gate that honored `_testBypassReplicaCheck` was
    # removed in 57cbbb2). The `_test`-prefix carve-out is reserved for
    # future test-only knobs; this case exercises the REJECT path so a
    # future regression that drops the prefix check surfaces immediately.
    # The error message names the offending key and points the operator
    # at the `_test` prefix rule.
    assert_fail("internal-bogus-key-rejected",
                "internal-bogus-key-fails.values.yaml",
                "values.internal.bogus is not a documented chart key")

    # Case 39a — validateNoTestKeys PASS path (C-2). The `_test`-prefix
    # carve-out has no production consumer today but is reserved for
    # future test-only knobs. Setting `internal._testFoo` must render
    # normally, with the baseline args list and the chart-managed
    # Secret present. This locks in the PASS path so a future regression
    # that flips the prefix predicate would also surface here.
    rendered = helm_template("internal-test-key-passes.values.yaml")
    assert_eq(deployment_args(rendered), BASELINE_ARGS,
              "internal-test-key-passes: args list equals baseline")
    assert find_secret(rendered) is not None, \
        "FAIL internal-test-key-passes: chart-managed Secret should render"
    print("PASS internal-test-key-passes: _test-prefixed key under internal is accepted")
    assert_scalars_clean(rendered, "internal-test-key-passes")

    # Case 38 — config.webConfigFile without a mounted Secret is rejected:
    # the path cannot exist in the distroless image, so the Pod would
    # crash-loop. Operators must use config.webConfigSecret.name instead.
    assert_fail("web-config-file-no-secret",
                "web-config-file-no-secret-fails.values.yaml",
                "config.webConfigSecret.name")

    # Case 37 — servicemonitor enabled (template coverage).
    rendered = helm_template("servicemonitor-enabled.values.yaml")
    sm = [d for d in docs(rendered) if d.get("kind") == "ServiceMonitor"]
    assert sm, "FAIL servicemonitor-enabled: ServiceMonitor missing"
    assert_eq(sm[0]["apiVersion"], "monitoring.coreos.com/v1",
              "servicemonitor-enabled: apiVersion")
    assert_eq(sm[0]["spec"]["endpoints"][0]["interval"], "30s",
              "servicemonitor-enabled: interval passes through")
    assert_scalars_clean(rendered, "servicemonitor-enabled")

    # Case SA1 — scrapeAnnotations unset + ServiceMonitor: annotations switch off
    # automatically, so the Pod is not scraped twice and nothing needs extra flags.
    rendered = helm_template("servicemonitor-auto.values.yaml")
    assert find_all(rendered, "ServiceMonitor"), "FAIL SA1: ServiceMonitor missing"
    annos = find_deployment(rendered)["spec"]["template"]["metadata"].get("annotations") or {}
    assert not [k for k in annos if k.startswith("prometheus.io/")], \
        f"FAIL SA1: prometheus.io/* annotations must be absent when unset; got {annos!r}"
    print("PASS SA1: unset scrapeAnnotations + ServiceMonitor drops the annotations")

    # Case SA1b — an explicit scrapeAnnotations=true is respected (operator's choice).
    rendered = helm_template("servicemonitor-with-annotations.values.yaml")
    annos = find_deployment(rendered)["spec"]["template"]["metadata"]["annotations"]
    assert annos.get("prometheus.io/scrape") == "true", \
        f"FAIL SA1b: explicit true must keep the annotations; got {annos!r}"
    print("PASS SA1b: explicit scrapeAnnotations=true is honoured")

    # Case SA1c — the default (no ServiceMonitor) still renders the annotations.
    rendered = helm_template("default.values.yaml")
    annos = find_deployment(rendered)["spec"]["template"]["metadata"].get("annotations") or {}
    assert annos.get("prometheus.io/scrape") == "true", \
        f"FAIL SA1c: default must keep the annotations; got {annos!r}"
    print("PASS SA1c: default keeps prometheus.io/* annotations")

    # Case SA2 — opting out of the annotations lets the ServiceMonitor render.
    rendered = helm_template("servicemonitor-no-annotations.values.yaml")
    assert find_all(rendered, "ServiceMonitor"), "FAIL SA2: ServiceMonitor missing"
    annos = find_deployment(rendered)["spec"]["template"]["metadata"].get("annotations") or {}
    assert not [k for k in annos if k.startswith("prometheus.io/")], \
        f"FAIL SA2: prometheus.io/* annotations must be absent; got {annos!r}"
    print("PASS SA2: ServiceMonitor renders, prometheus.io/* annotations absent")

    # Case SA3 — scrapeAnnotations=false alone drops the annotations.
    rendered = helm_template("scrape-annotations-off.values.yaml")
    annos = find_deployment(rendered)["spec"]["template"]["metadata"].get("annotations") or {}
    assert not [k for k in annos if k.startswith("prometheus.io/")], \
        f"FAIL SA3: prometheus.io/* annotations must be absent; got {annos!r}"
    print("PASS SA3: scrapeAnnotations=false drops prometheus.io/* annotations")

    # Case DM3 — serviceMonitor.enabled=true + disableMetricsEndpoint=true:
    # the ServiceMonitor guard `if and serviceMonitor.enabled (not disableMetricsEndpoint)`
    # must suppress the resource so Prometheus does not try to scrape a
    # metrics endpoint that the binary is not serving.
    rendered = helm_template("servicemonitor-disabled-push-only.values.yaml")
    sm_dm3 = [d for d in docs(rendered) if d and d.get("kind") == "ServiceMonitor"]
    assert not sm_dm3, (
        f"FAIL DM3: ServiceMonitor must be suppressed when disableMetricsEndpoint=true; "
        f"got {sm_dm3!r}"
    )
    print("PASS DM3: ServiceMonitor absent when serviceMonitor.enabled=true + disableMetricsEndpoint=true")
    assert_scalars_clean(rendered, "DM3")

    # ---- Multi-project rendering (work item: exporter-chart-projects-values) ----
    # These cases pin down the chart contract for the new config.projects list.
    # They fail today because the templates / values.yaml have not yet been
    # extended; that failure IS the TDD red signal for the chart work item.

    # Legacy single-project rendering must be unchanged when config.projects
    # is empty/absent. The deployment must still emit the legacy --api-key env
    # path, not --projects-file.
    rendered = helm_template("default.values.yaml")
    args = deployment_args(rendered)
    assert not any(a.startswith("--projects-file") for a in args), (
        f"FAIL multiproject-legacy-unchanged: legacy default render must NOT emit "
        f"--projects-file; got args={args!r}"
    )
    print("PASS multiproject-legacy-unchanged: defaults still use the legacy single-key path")

    # Case M1 — projects-single (one project, externally-managed secret).
    # The deployment must switch to --projects-file=/etc/hyperping/projects.yaml
    # and mount a Secret carrying the project tuples. Even with a single
    # project, the projects path is taken so operators get one consistent
    # mode of operation.
    rendered = helm_template("projects-single.values.yaml")
    args = deployment_args(rendered)
    assert any(a == "--projects-file=/etc/hyperping/projects.yaml" for a in args), (
        f"FAIL projects-single: expected --projects-file=/etc/hyperping/projects.yaml in args; got {args!r}"
    )
    print("PASS projects-single: container args include --projects-file")
    dep = find_deployment(rendered)
    container = dep["spec"]["template"]["spec"]["containers"][0]
    mounts = container.get("volumeMounts", [])
    assert any(m.get("mountPath") == "/etc/hyperping" for m in mounts), (
        f"FAIL projects-single: container must mount /etc/hyperping; got {mounts!r}"
    )
    print("PASS projects-single: /etc/hyperping volume mounted")

    # Case M2 — projects-multi (two projects). The mount must carry one
    # entry per project; the volume can be a projected Secret OR a
    # ConfigMap referencing per-project Secrets — implementation chooses,
    # but the rendered Deployment must visibly thread both project IDs.
    rendered = helm_template("projects-multi.values.yaml")
    args = deployment_args(rendered)
    assert any(a == "--projects-file=/etc/hyperping/projects.yaml" for a in args), (
        f"FAIL projects-multi: expected --projects-file flag; got {args!r}"
    )
    # The rendered Deployment must reference both per-project Secrets
    # (hp-core, hp-infra) by name somewhere in its pod spec. The exact
    # shape (projected sources vs. envFrom) is up to the implementation;
    # we assert the names appear at least once.
    pod_spec_yaml = yaml.safe_dump(dep["spec"]["template"]["spec"])
    rendered_pod_spec = yaml.safe_dump(
        find_deployment(rendered)["spec"]["template"]["spec"]
    )
    assert "hp-core" in rendered_pod_spec, (
        f"FAIL projects-multi: hp-core secret reference missing from pod spec"
    )
    assert "hp-infra" in rendered_pod_spec, (
        f"FAIL projects-multi: hp-infra secret reference missing from pod spec"
    )
    print("PASS projects-multi: both per-project secrets referenced from pod spec")

    # Case M3 — duplicate project IDs must fail validateProjects.
    assert_fail("projects-duplicate-id-fails",
                "projects-duplicate-id-fails.values.yaml",
                "duplicate project id")

    # Case M4 — empty project ID must fail validateProjects.
    assert_fail("projects-empty-id-fails",
                "projects-empty-id-fails.values.yaml",
                "project id must match")

    # Case M5 — invalid project ID character (space) must fail.
    assert_fail("projects-invalid-id-fails",
                "projects-invalid-id-fails.values.yaml",
                "project id must match")

    # Case M6 — conflicting per-project secret sources must fail.
    assert_fail("projects-conflict-secret-source-fails",
                "projects-conflict-secret-source-fails.values.yaml",
                "exactly one of")

    # Case M6b — per-project existingSecret combined with
    # externalSecret.enabled=true must fail with a descriptive message.
    # The deployment.yaml projected-volume template would otherwise
    # silently drop the existingSecret mount under ESO mode, and
    # externalsecret.yaml's `required` filter would surface a confusing
    # "remoteRef.key is required" error for the project the operator
    # deliberately moved to a pre-existing Secret.
    assert_fail("projects-eso-existing-secret-fails",
                "projects-eso-existing-secret-fails.values.yaml",
                "existingSecret is incompatible with externalSecret.enabled")

    # Case M7 — dev-mode inline keys: the chart-managed Secret must
    # carry one data entry per project, keyed `api-key-<id>`.
    rendered = helm_template("projects-dev-inline.values.yaml")
    sec = find_secret(rendered)
    assert sec is not None, "FAIL projects-dev-inline: chart-managed Secret must be rendered"
    keys = set((sec.get("data") or {}).keys())
    assert "api-key-hyp_core" in keys, (
        f"FAIL projects-dev-inline: missing data key api-key-hyp_core; got {sorted(keys)!r}"
    )
    assert "api-key-hyp_infra" in keys, (
        f"FAIL projects-dev-inline: missing data key api-key-hyp_infra; got {sorted(keys)!r}"
    )
    print("PASS projects-dev-inline: Secret carries one data entry per project")

    # Case M8 — ESO multi-project: one ExternalSecret with one `data`
    # entry per project (single target Secret carries every project's key).
    rendered = helm_template("projects-externalsecret.values.yaml")
    es = find_external_secret(rendered)
    assert es is not None, "FAIL projects-externalsecret: ExternalSecret must be rendered"
    es_keys = {entry.get("secretKey") for entry in (es.get("spec", {}).get("data") or [])}
    assert "api-key-hyp_core" in es_keys, (
        f"FAIL projects-externalsecret: missing secretKey api-key-hyp_core; got {sorted(es_keys)!r}"
    )
    assert "api-key-hyp_infra" in es_keys, (
        f"FAIL projects-externalsecret: missing secretKey api-key-hyp_infra; got {sorted(es_keys)!r}"
    )
    print("PASS projects-externalsecret: ExternalSecret data fans out per project")

    # Case M9 — Chart version bump: chart 1.7.0 ships per-project cache
    # tier override support (feat/per-project-tier-cache). appVersion
    # stays at 1.7.0 because the rendered chart still targets the
    # existing binary tag; a new binary release will retire that pin.
    chart_label_versions = labels_with_version(rendered)
    # The chart label `app.kubernetes.io/version` is the appVersion of
    # Chart.yaml; the chart name+version label appears on every resource's
    # helm.sh/chart label. Walk the rendered ExternalSecret's labels.
    helm_chart_label = (es.get("metadata") or {}).get("labels", {}).get("helm.sh/chart")
    assert helm_chart_label is not None, "FAIL chart-version-bump: helm.sh/chart label missing"
    assert helm_chart_label == EXPECTED_CHART_LABEL, (
        f"FAIL chart-version-bump: chart label expected {EXPECTED_CHART_LABEL!r}, got {helm_chart_label!r}"
    )
    print(f"PASS chart-version-bump: chart label {EXPECTED_CHART_LABEL} rendered")

    # ---- Per-project cache tier overrides (work item: feat/per-project-tier-cache) ----
    # These cases pin down the chart contract for an optional `cache:` block
    # on each projects[] entry. They fail today because the projectsYaml
    # helper does not yet pass the cache: block through; that failure IS the
    # TDD red signal for this work item.

    # Case PC1 — projects-multi (no cache: block anywhere) must render the
    # SAME projects.yaml document it rendered before this feature shipped.
    # Walk the chart-managed Secret's projects.yaml stringData and assert no
    # `cache:` key appears. This is the byte-identical backward-compat
    # contract at the chart layer.
    rendered = helm_template("projects-multi.values.yaml")
    projects_yaml_text = _extract_projects_yaml(rendered)
    assert projects_yaml_text is not None, (
        "FAIL projects-multi-no-cache-keys: rendered projects.yaml document not located"
    )
    assert "cache:" not in projects_yaml_text, (
        f"FAIL projects-multi-no-cache-keys: zero-override config must NOT emit `cache:` "
        f"keys (byte-identical backward-compat); got:\n{projects_yaml_text}"
    )
    print("PASS projects-multi-no-cache-keys: no orphan cache: keys in zero-override render")

    # Case PC2 — projects-cache-override fixture: hyp_infra has a per-project
    # cache override (warmTTL=30m, coldEnabled=false). The rendered
    # projects.yaml MUST carry the cache block verbatim, and hyp_core's
    # entry MUST NOT carry a cache: key (no override on that project).
    rendered = helm_template("projects-cache-override.values.yaml")
    projects_yaml_text = _extract_projects_yaml(rendered)
    assert projects_yaml_text is not None, (
        "FAIL projects-cache-override: rendered projects.yaml document not located"
    )
    # Parse as YAML so we can assert structurally.
    parsed = yaml.safe_load(projects_yaml_text)
    assert isinstance(parsed, list) and len(parsed) == 2, (
        f"FAIL projects-cache-override: expected 2 project entries; got {parsed!r}"
    )
    by_id = {p["id"]: p for p in parsed}
    assert "cache" not in by_id["hyp_core"], (
        f"FAIL projects-cache-override: hyp_core has no override; cache: key must be absent; got {by_id['hyp_core']!r}"
    )
    infra_cache = by_id["hyp_infra"].get("cache")
    assert isinstance(infra_cache, dict), (
        f"FAIL projects-cache-override: hyp_infra.cache must be a map; got {infra_cache!r}"
    )
    assert infra_cache.get("warmTTL") == "30m", (
        f"FAIL projects-cache-override: hyp_infra.cache.warmTTL must equal '30m'; got {infra_cache.get('warmTTL')!r}"
    )
    assert infra_cache.get("coldEnabled") is False, (
        f"FAIL projects-cache-override: hyp_infra.cache.coldEnabled must equal False; got {infra_cache.get('coldEnabled')!r}"
    )
    print("PASS projects-cache-override: cache: block rendered verbatim for overriding project")

    # Case PC3 — per-project cache.hotEnabled: false must abort the render
    # so operators get the validation error at template time rather than at
    # pod boot. The binary rejects the same value at startup; catching it
    # here turns a CrashLoop pod into a clear render-time failure.
    assert_fail("projects-cache-hotenabled-false-fails",
                "projects-cache-hotenabled-false-fails.values.yaml",
                "cache.hotEnabled: false is rejected")

    # Case PC4 — per-project cache.hotTTL below the 30s floor must abort.
    # The global validateTierTTLs enforces this on config.hotTTL but does
    # not recurse into per-project cache: blocks; the chart loses its
    # safety net without an explicit per-project check.
    assert_fail("projects-cache-hot-below-floor-fails",
                "projects-cache-hot-below-floor-fails.values.yaml",
                "below the 30s floor")

    # Case PC5 — per-project cache.coldTTL below the 300s floor must abort.
    assert_fail("projects-cache-cold-below-floor-fails",
                "projects-cache-cold-below-floor-fails.values.yaml",
                "below the 300s floor")

    # Case MP1 — multi-period (chart 1.8.0). projects[*].periods is rendered
    # verbatim into projects.yaml for the project that sets it; a project
    # without an override must NOT carry a periods: key (defaulting is the
    # binary's job, not the chart's).
    rendered = helm_template("projects-multi-period.values.yaml")
    projects_yaml_text = _extract_projects_yaml(rendered)
    assert projects_yaml_text is not None, (
        "FAIL projects-multi-period: rendered projects.yaml document not located"
    )
    parsed = yaml.safe_load(projects_yaml_text)
    assert isinstance(parsed, list) and len(parsed) == 2, (
        f"FAIL projects-multi-period: expected 2 project entries; got {parsed!r}"
    )
    by_id = {p["id"]: p for p in parsed}
    assert by_id["hyp_core"].get("periods") == ["24h", "7d", "30d", "90d", "365d"], (
        f"FAIL projects-multi-period: hyp_core.periods must equal full list; got {by_id['hyp_core'].get('periods')!r}"
    )
    assert "periods" not in by_id["hyp_infra"], (
        f"FAIL projects-multi-period: hyp_infra has no override; periods: key must be absent (binary defaults); "
        f"got {by_id['hyp_infra']!r}"
    )
    print("PASS projects-multi-period: periods rendered verbatim; absent key not emitted as null")

    # Case MP2 — no-periods backward compat (chart 1.8.0). A projects-file
    # values.yaml that pre-dates the multi-period feature renders the same
    # projects.yaml shape as chart 1.7.x: no orphan `periods:` line, no
    # `null` placeholder. The dev-inline fixture (no periods on either
    # project) is the natural witness.
    rendered = helm_template("projects-dev-inline.values.yaml")
    projects_yaml_text = _extract_projects_yaml(rendered)
    assert projects_yaml_text is not None, (
        "FAIL projects-multi-period-absent: rendered projects.yaml document not located"
    )
    parsed = yaml.safe_load(projects_yaml_text)
    for p in parsed:
        assert "periods" not in p, (
            f"FAIL projects-multi-period-absent: project {p.get('id')!r} must NOT carry a periods: key when "
            f"unconfigured (binary's resolvePeriods owns the default); got {p!r}"
        )
    print("PASS projects-multi-period-absent: no orphan periods: keys in pre-1.8 values.yaml")

    # Case MP3 — invalid period token (chart 1.8.0). The chart does NOT
    # validate the period token alphabet; that responsibility lives in
    # the binary's resolvePeriods (main.go: allowedPeriods is the closed
    # set {24h,7d,30d,90d,365d}). The chart's job is to render the
    # operator's list verbatim into projects.yaml so the binary surfaces
    # the offending token in its error, with the project id wrapped.
    # This case pins that boundary so a future template-side validation
    # addition is a deliberate, test-visible change, and any regression
    # that drops the verbatim passthrough also fails here.
    rendered = helm_template("projects-multi-period-invalid-token.values.yaml")
    projects_yaml_text = _extract_projects_yaml(rendered)
    assert projects_yaml_text is not None, (
        "FAIL projects-multi-period-invalid-token: rendered projects.yaml not located"
    )
    parsed = yaml.safe_load(projects_yaml_text)
    assert isinstance(parsed, list) and len(parsed) == 1, (
        f"FAIL projects-multi-period-invalid-token: expected 1 project entry; got {parsed!r}"
    )
    assert parsed[0]["periods"] == ["24h", "42d"], (
        f"FAIL projects-multi-period-invalid-token: chart must pass periods through verbatim "
        f"(binary owns validation); got {parsed[0].get('periods')!r}"
    )
    print("PASS projects-multi-period-invalid-token: chart renders 42d verbatim; binary rejects at startup "
          "(see main.TestLoadProjectsFile_PeriodsInvalid)")

    # ---- OTLP push Helm wiring (work item: chore/38808c-helm-otlp-values) ----

    # Case OTLP1 — endpoint-only: core flags always render; optional flags
    # (headers, insecure) are suppressed at defaults.
    rendered = helm_template("otlp-endpoint-only.values.yaml")
    assert_eq(
        deployment_args(rendered),
        BASELINE_ARGS + [
            "--otlp-endpoint=localhost:4317",
            "--otlp-protocol=grpc",
            "--otlp-interval=60s",
        ],
        "otlp-endpoint-only: baseline + core OTLP args; no headers or insecure at defaults",
    )
    assert_scalars_clean(rendered, "otlp-endpoint-only")

    # Case OTLP2 — all five values set. Every optional arg renders because
    # headers is non-empty and insecure is true.
    rendered = helm_template("otlp-full.values.yaml")
    assert_eq(
        deployment_args(rendered),
        BASELINE_ARGS + [
            "--otlp-endpoint=otel-collector.monitoring:4317",
            "--otlp-protocol=http",
            "--otlp-headers=Authorization=Bearer tok,X-Scope=prod",
            "--otlp-interval=30s",
            "--otlp-insecure=true",
        ],
        "otlp-full: baseline + all five OTLP args in template order",
    )
    assert_scalars_clean(rendered, "otlp-full")

    # Case OTLP3 — invalid protocol aborts the render.
    assert_fail(
        "otlp-protocol-invalid-fails",
        "otlp-protocol-invalid-fails.values.yaml",
        "otlp.protocol",
    )

    # Case OTLP4 — empty interval aborts the render.
    assert_fail(
        "otlp-interval-empty-fails",
        "otlp-interval-empty-fails.values.yaml",
        "otlp.interval",
    )

    # ---- disable-metrics-endpoint (push-only mode, ticket #09d711) ----

    # Case DM1 — push-only mode renders correctly.
    # Service must be absent; Deployment must have no ports, no liveness/
    # readiness probes, no prometheus.io/* annotations; args include
    # --disable-metrics-endpoint and the OTLP args.
    rendered = helm_template("disable-metrics-endpoint.values.yaml")
    assert_eq(
        deployment_args(rendered),
        BASELINE_ARGS + [
            "--otlp-endpoint=otel-collector.monitoring:4317",
            "--otlp-protocol=grpc",
            "--otlp-interval=60s",
            "--disable-metrics-endpoint=true",
        ],
        "DM1: push-only args include OTLP flags and --disable-metrics-endpoint",
    )
    dep_dm1 = find_deployment(rendered)
    c_dm1 = dep_dm1["spec"]["template"]["spec"]["containers"][0]
    assert c_dm1.get("ports") is None, \
        f"FAIL DM1: ports must be absent in push-only mode; got {c_dm1.get('ports')!r}"
    print("PASS DM1: no ports in push-only mode")
    assert c_dm1.get("livenessProbe") is None, \
        f"FAIL DM1: livenessProbe must be absent in push-only mode"
    print("PASS DM1: no livenessProbe in push-only mode")
    assert c_dm1.get("readinessProbe") is None, \
        f"FAIL DM1: readinessProbe must be absent in push-only mode"
    print("PASS DM1: no readinessProbe in push-only mode")
    annotations_dm1 = dep_dm1["spec"]["template"]["metadata"].get("annotations") or {}
    for anno_key in ("prometheus.io/scrape", "prometheus.io/port", "prometheus.io/path"):
        assert anno_key not in annotations_dm1, \
            f"FAIL DM1: {anno_key} must be absent in push-only mode; got {annotations_dm1!r}"
    print("PASS DM1: no prometheus.io/* annotations in push-only mode")
    svc_dm1 = next((d for d in docs(rendered) if d and d.get("kind") == "Service"), None)
    assert svc_dm1 is None, \
        f"FAIL DM1: Service must not render in push-only mode; got {svc_dm1!r}"
    print("PASS DM1: Service absent in push-only mode")
    assert_scalars_clean(rendered, "DM1")

    # Case DM2 — disableMetricsEndpoint without otlp.endpoint aborts render.
    assert_fail(
        "DM2",
        "disable-metrics-no-otlp-fails.values.yaml",
        "disableMetricsEndpoint",
    )

    # ---- secret-backed OTLP headers, extraEnv, web config (TLS / basic auth) ----

    def container(r: str) -> dict:
        return find_deployment(r)["spec"]["template"]["spec"]["containers"][0]

    def env_by_name(r: str) -> dict[str, dict]:
        return {e["name"]: e for e in deployment_env(r)}

    # Case SE1 — headers from a Secret: env valueFrom, never a CLI arg.
    rendered = helm_template("otlp-headers-secret.values.yaml")
    assert_eq(
        env_by_name(rendered)["OTEL_EXPORTER_OTLP_HEADERS"],
        {"name": "OTEL_EXPORTER_OTLP_HEADERS",
         "valueFrom": {"secretKeyRef": {"name": "otlp-auth", "key": "headers"}}},
        "SE1: OTEL_EXPORTER_OTLP_HEADERS sourced from secretKeyRef",
    )
    assert not any(a.startswith("--otlp-headers") for a in deployment_args(rendered)), \
        "FAIL SE1: --otlp-headers must not be rendered when headersSecretRef is used"
    print("PASS SE1: no --otlp-headers CLI arg")
    assert "HYPERPING_API_KEY" in env_by_name(rendered), \
        "FAIL SE1: HYPERPING_API_KEY env must be preserved"
    print("PASS SE1: HYPERPING_API_KEY env preserved")
    assert_scalars_clean(rendered, "SE1")

    # Case SE2 — plain headers and a secret ref together abort the render.
    assert_fail("SE2", "otlp-headers-conflict-fails.values.yaml",
                "otlp.headers and otlp.headersSecretRef")
    # Case SE3 — secret ref needs both name and key.
    assert_fail("SE3", "otlp-headers-secret-incomplete-fails.values.yaml",
                "otlp.headersSecretRef requires both")

    # Case EE1 — extraEnv / extraEnvFrom render; chart env kept.
    rendered = helm_template("extra-env.values.yaml")
    assert_eq(env_by_name(rendered)["HTTPS_PROXY"]["value"],
              "http://proxy.internal:3128", "EE1: extraEnv rendered")
    assert "HYPERPING_API_KEY" in env_by_name(rendered), \
        "FAIL EE1: chart-managed HYPERPING_API_KEY must remain"
    print("PASS EE1: chart-managed env preserved")
    assert_eq(container(rendered)["envFrom"],
              [{"secretRef": {"name": "extra-secrets"}}], "EE1: extraEnvFrom rendered")
    # Case EE2 — extraEnv may not shadow chart-managed variables.
    assert_fail("EE2", "extra-env-conflict-fails.values.yaml", "extraEnv")

    # Case WC0 — defaults: no web config, HTTP probes, no envFrom.
    rendered = helm_template("default.values.yaml")
    c = container(rendered)
    assert_eq(c["livenessProbe"]["httpGet"].get("scheme"), None,
              "WC0: default liveness has no explicit scheme")
    assert "envFrom" not in c, "FAIL WC0: envFrom must be absent by default"
    assert not any(a.startswith("--web.config.file") for a in c["args"]), \
        "FAIL WC0: --web.config.file must be absent by default"
    print("PASS WC0: defaults unchanged (HTTP probes, no web config)")

    # Case WC1 — TLS: arg, mount, HTTPS probes, ServiceMonitor https+tlsConfig.
    rendered = helm_template("web-config-tls.values.yaml")
    c = container(rendered)
    assert_eq(c["args"], BASELINE_ARGS + ["--web.config.file=/etc/hyperping-web/web-config.yml"],
              "WC1: --web.config.file arg rendered")
    assert_eq(c["livenessProbe"]["httpGet"]["scheme"], "HTTPS", "WC1: liveness scheme HTTPS")
    assert_eq(c["readinessProbe"]["httpGet"]["scheme"], "HTTPS", "WC1: readiness scheme HTTPS")
    assert {"name": "web-config", "mountPath": "/etc/hyperping-web", "readOnly": True} \
        in c["volumeMounts"], "FAIL WC1: web-config mount missing"
    vols = find_deployment(rendered)["spec"]["template"]["spec"]["volumes"]
    assert {"name": "web-config", "secret": {"secretName": "exporter-web-config"}} in vols, \
        f"FAIL WC1: web-config volume missing; got {vols!r}"
    print("PASS WC1: web-config volume and mount")
    assert_eq(find_deployment(rendered)["spec"]["template"]["metadata"]["annotations"]
              ["prometheus.io/scheme"], "https", "WC1: prometheus.io/scheme annotation")
    assert not find_all(rendered, "ServiceMonitor"), "FAIL WC1: ServiceMonitor must stay off by default"
    rendered_sm = helm_template("web-config-tls-servicemonitor.values.yaml")
    ep = find_all(rendered_sm, "ServiceMonitor")[0]["spec"]["endpoints"][0]
    assert_eq(ep["scheme"], "https", "WC1: ServiceMonitor scheme https")
    assert_eq(ep["tlsConfig"]["serverName"], "hyperping-exporter", "WC1: ServiceMonitor tlsConfig")
    assert_eq(c["securityContext"]["readOnlyRootFilesystem"], True,
              "WC1: read-only rootfs preserved")
    assert_scalars_clean(rendered, "WC1")

    # Case WC2 — basic auth: probes cannot authenticate -> tcpSocket;
    # ServiceMonitor scheme stays http and carries basicAuth.
    rendered = helm_template("web-config-basic-auth.values.yaml")
    c = container(rendered)
    assert_eq(c["args"], BASELINE_ARGS + ["--web.config.file=/etc/hyperping-web/web.yml"],
              "WC2: custom key reflected in --web.config.file")
    assert_eq(c["livenessProbe"]["tcpSocket"], {"port": "http"}, "WC2: liveness tcpSocket")
    assert "httpGet" not in c["livenessProbe"], "FAIL WC2: httpGet must be replaced"
    assert_eq(c["readinessProbe"]["tcpSocket"], {"port": "http"}, "WC2: readiness tcpSocket")
    assert_eq(c["readinessProbe"]["periodSeconds"], 5, "WC2: probe timings preserved")
    ep = find_all(rendered, "ServiceMonitor")[0]["spec"]["endpoints"][0]
    assert_eq(ep["scheme"], "http", "WC2: ServiceMonitor scheme http")
    assert_eq(ep["basicAuth"]["password"], {"name": "scrape-auth", "key": "password"},
              "WC2: ServiceMonitor basicAuth")
    assert_scalars_clean(rendered, "WC2")

    # Case WC3 — tls/basicAuth flags without a Secret abort the render.
    assert_fail("WC3", "web-config-tls-no-secret-fails.values.yaml",
                "config.webConfigSecret.name")

    # PER1 — single-key `config.periods` renders one comma-joined --periods arg.
    rendered = helm_template("periods-single-key.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--periods=24h,7d,30d,90d"],
              "PER1: config.periods renders --periods=<comma-joined>")
    # PER2 — config.periods with config.projects would be ignored by the
    # binary; the chart refuses instead of silently dropping the setting.
    assert_fail(
        "PER2",
        "periods-with-projects-fails.values.yaml",
        "config.periods",
    )

    # MB2 — per-project MCP call budget keys are rendered into projects.yaml
    # for the project that sets them (0 included); absent keys stay absent so
    # the project inherits the global flags.
    rendered = helm_template("projects-mcp-call-budget.values.yaml")
    parsed = yaml.safe_load(_extract_projects_yaml(rendered) or "[]")
    by_id = {p["id"]: p for p in parsed}
    assert_eq((by_id["core"].get("mcpCallsPerMinute"), by_id["core"].get("mcpCallsPerHour")),
              (None, 550), "MB2: core renders only mcpCallsPerHour")
    assert_eq((by_id["infra"].get("mcpCallsPerMinute"), by_id["infra"].get("mcpCallsPerHour")),
              (30, 0), "MB2: infra renders both, 0 kept")
    assert_eq([k for k in by_id["other"] if k.startswith("mcpCalls")], [],
              "MB2: a project without overrides carries no mcpCalls* keys")

    # MB1 — the MCP call budget renders both flags; 0 is kept (it disables
    # a limit), so a falsy value must not be dropped.
    rendered = helm_template("mcp-call-budget.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--mcp-calls-per-minute=40", "--mcp-calls-per-hour=0"],
              "MB1: config.mcpCallsPerMinute/PerHour render their flags, 0 included")

    # KM1 — the projected API key files (and projects.yaml) are not world
    # readable: mode 0440, readable by the pod's fsGroup (65532) only.
    rendered = helm_template("projects-multi.values.yaml")
    vols = find_deployment(rendered)["spec"]["template"]["spec"]["volumes"]
    proj = [v for v in vols if v["name"] == "projects-file"][0]
    assert_eq(proj["projected"].get("defaultMode"), 0o440, "KM1: projected key files mode 0440")
    print("PASS KM1: projected key files are mode 0440")

    # MB3 — an MCP budget value that is not a non-negative integer must fail
    # the render. Sprig's int turns "fifty" into 0, and the binary reads 0 as
    # "no limit", so a typo used to silently remove the limit.
    assert_fail("mcp-call-budget-string-fails", "mcp-call-budget-string-fails.values.yaml",
                "config.mcpCallsPerMinute must be a non-negative integer")
    assert_fail("mcp-call-budget-negative-fails", "mcp-call-budget-negative-fails.values.yaml",
                "config.mcpCallsPerHour must be a non-negative integer")
    assert_fail("mcp-call-budget-fraction-fails", "mcp-call-budget-fraction-fails.values.yaml",
                "config.mcpCallsPerHour must be a non-negative integer")
    assert_fail("projects-mcp-call-budget-invalid-fails", "projects-mcp-call-budget-invalid-fails.values.yaml",
                "config.projects[0].mcpCallsPerHour must be a non-negative integer")
    # A numeric string (--set-string config.mcpCallsPerMinute=40) is fine.
    rendered = helm_template("mcp-call-budget-numeric-string.values.yaml")
    assert_eq(deployment_args(rendered),
              BASELINE_ARGS + ["--mcp-calls-per-minute=40", "--mcp-calls-per-hour=450"],
              "MB3: numeric strings render as integers")
    print("PASS MB3: invalid MCP budget values fail the render")

    # ID1 — image.digest pins the image: rendered as repository:tag@digest
    # (the tag stays for readability; the runtime pulls by digest).
    rendered = helm_template("image-digest.values.yaml")
    assert_eq(deployment_image(rendered),
              EXPECTED_IMAGE_DEFAULT + "@sha256:2fa3489c5f998dbf251be3c7c4b1bd39912ca44a01d07e1acca5ee40539338f3",
              "ID1: image.digest appended to repository:tag")
    assert_fail("image-digest-invalid-fails", "image-digest-invalid-fails.values.yaml",
                "image.digest must look like sha256:<64 hex>")
    print("PASS ID1: image.digest pins the image")

    print("\nALL RENDER TESTS PASSED")
    return 0


if __name__ == "__main__":
    sys.exit(main())
