#!/usr/bin/env bash
# Offline checks for the release path. Run from anywhere:
#   bash .github/scripts/release_workflow_test.sh
# Covers the tag-on-main guard (against throwaway git repos) and static
# invariants of release.yml that no schema linter can express.
set -euo pipefail

SCRIPTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPTS_DIR}/../.." && pwd)"
GUARD="${SCRIPTS_DIR}/verify-tag-on-main.sh"
RELEASE_YML="${REPO_ROOT}/.github/workflows/release.yml"

FAILURES=0
fail() { echo "FAIL: $*" >&2; FAILURES=$((FAILURES + 1)); }
pass() { echo "ok:   $*"; }

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# Builds origin (bare) + a clone with main and a side branch; leaves SHAs in
# MAIN_SHA and SIDE_SHA.
setup_repos() {
  git init -q --bare -b main "${WORK}/origin.git"
  git clone -q "${WORK}/origin.git" "${WORK}/clone" 2>/dev/null
  (
    cd "${WORK}/clone"
    git config user.email t@example.com
    git config user.name t
    git commit -q --allow-empty -m "main 1"
    git push -q origin main
    git checkout -q -b side
    git commit -q --allow-empty -m "side only"
    git push -q origin side
    git checkout -q main
  )
  MAIN_SHA="$(git -C "${WORK}/clone" rev-parse main)"
  SIDE_SHA="$(git -C "${WORK}/clone" rev-parse side)"
}

run_guard() { # <sha>
  (cd "${WORK}/clone" && GITHUB_SHA="$1" GITHUB_REF_NAME="v9.9.9" bash "${GUARD}") >"${WORK}/out" 2>&1
}

if [ ! -f "${GUARD}" ]; then
  fail "guard script ${GUARD} does not exist"
else
  setup_repos
  if run_guard "${MAIN_SHA}"; then
    pass "tag on main is accepted"
  else
    fail "tag on main was rejected: $(cat "${WORK}/out")"
  fi
  if run_guard "${SIDE_SHA}"; then
    fail "tag on a non-main commit was accepted"
  elif grep -q 'not reachable from origin/main' "${WORK}/out"; then
    pass "tag off main is rejected"
  else
    fail "rejection lacks the expected message: $(cat "${WORK}/out")"
  fi
fi

# release.yml must call the guard before anything is published.
guard_line=$(grep -n 'verify-tag-on-main.sh' "${RELEASE_YML}" | head -1 | cut -d: -f1 || true)
login_line=$(grep -n 'Log in to Docker Hub' "${RELEASE_YML}" | head -1 | cut -d: -f1 || true)
if [ -n "${guard_line}" ] && [ -n "${login_line}" ] && [ "${guard_line}" -lt "${login_line}" ]; then
  pass "release.yml runs the main-ancestry guard before registry login"
else
  fail "release.yml must run verify-tag-on-main.sh before the Docker Hub login step"
fi

# The Docker Hub image must come from exactly one expression that falls back
# to the published image when the DOCKER_IMAGE repo variable is unset.
refs=$(grep -c 'vars\.DOCKER_IMAGE' "${RELEASE_YML}" || true)
if [ "${refs}" = "1" ] && grep -q "vars\.DOCKER_IMAGE || 'khaledsalhabdeveleap/hyperping-exporter'" "${RELEASE_YML}"; then
  pass "DOCKER_IMAGE resolves once, with a fallback"
else
  fail "release.yml must reference vars.DOCKER_IMAGE exactly once, with a '|| khaledsalhabdeveleap/hyperping-exporter' fallback (found ${refs} references)"
fi

# Downloaded tool binaries must be checksum-verified, and the Makefile must pin
# the same govulncheck as CI.
for wf in chart-release.yml helm-ci.yml; do
  if grep -q 'KUBECONFORM_SHA256' "${REPO_ROOT}/.github/workflows/${wf}" && grep -q 'sha256sum -c' "${REPO_ROOT}/.github/workflows/${wf}"; then
    pass "${wf} verifies the kubeconform checksum"
  else
    fail "${wf} must verify the kubeconform download with sha256sum -c (KUBECONFORM_SHA256)"
  fi
done
ci_vuln=$(grep -o 'govulncheck@v[0-9.]*' "${REPO_ROOT}/.github/workflows/ci.yml" | head -1)
mk_vuln=$(grep -o 'govulncheck@v[0-9.]*' "${REPO_ROOT}/Makefile" | head -1)
if [ -n "${ci_vuln}" ] && [ "${ci_vuln}" = "${mk_vuln}" ]; then
  pass "Makefile and CI pin the same govulncheck (${ci_vuln})"
else
  fail "govulncheck pin differs: ci.yml=${ci_vuln:-none} Makefile=${mk_vuln:-none}"
fi

# CHANGELOG.md keeps a single [Unreleased] section and no duplicate headings
# among app releases >= 1.7 (chart-release.yml extracts notes by heading).
CHANGELOG="${CHANGELOG_FILE:-${REPO_ROOT}/CHANGELOG.md}"
unreleased=$(grep -c '^## \[Unreleased\]' "${CHANGELOG}" || true)
if [ "${unreleased}" = "1" ]; then
  pass "CHANGELOG has exactly one [Unreleased] heading"
else
  fail "CHANGELOG must have exactly one [Unreleased] heading (found ${unreleased})"
fi
for v in 1.7.0 1.7.1; do
  if grep -q "^## \[${v}\] - [0-9]\{4\}-[0-9]\{2\}-[0-9]\{2\}" "${CHANGELOG}"; then
    pass "CHANGELOG has a dated [${v}] heading"
  else
    fail "CHANGELOG is missing a dated [${v}] heading"
  fi
done

if [ "${FAILURES}" -ne 0 ]; then
  echo "${FAILURES} check(s) failed" >&2
  exit 1
fi
echo "all release workflow checks passed"
