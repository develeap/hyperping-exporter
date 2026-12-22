#!/usr/bin/env bash
# Refuses to continue unless the tagged commit is reachable from origin/main,
# so a release cannot be cut from a feature branch. Mirrors the equivalent gate
# in chart-release.yml. Expects GITHUB_SHA and GITHUB_REF_NAME (set by Actions)
# and a checkout with full history (fetch-depth: 0).
set -euo pipefail

git fetch --no-tags origin main:refs/remotes/origin/main
if ! git merge-base --is-ancestor "${GITHUB_SHA}" refs/remotes/origin/main; then
  echo "::error::tag ${GITHUB_REF_NAME} points at ${GITHUB_SHA}, which is not reachable from origin/main. Refusing to publish a release from a non-main commit."
  exit 1
fi
