# Contributing to hyperping-exporter

Thank you for helping improve this project. Contributions of all kinds are welcome — bug fixes, new metrics, documentation improvements, and CI enhancements.

## Prerequisites

| Tool | Version |
|------|---------|
| Go | 1.22+ |
| golangci-lint | v2+ |
| Docker | any recent |
| GNU Make | any |

## Getting Started

```bash
git clone https://github.com/develeap/hyperping-exporter.git
cd hyperping-exporter
make build
```

## Running Tests

Tests use pre-recorded HTTP interactions via [go-vcr](https://github.com/dnaeon/go-vcr). **No real API key is required** for the test suite.

```bash
make test          # runs with race detector and coverage
```

To run a single test:

```bash
go test -run TestFunctionName ./internal/collector/
```

## Linting

```bash
make lint
```

The CI pipeline enforces a clean lint pass. Fix all reported issues before opening a PR.

## Vulnerability Scanning

```bash
make govulncheck
```

**Vulnerability scan** — `govulncheck ./...` is run as a dedicated CI job (pinned to v1.3.0); you can run it locally with `make govulncheck`. Fix any reported vulnerabilities before opening a PR.

## VCR Cassettes

Recorded HTTP interactions are stored in `internal/client/testdata/` as `.yaml` files. These cassettes allow the test suite to run offline and deterministically.

**To update cassettes** (e.g. after adding a new API call):
1. Delete the relevant `.yaml` file(s) in `internal/client/testdata/`
2. Set `HYPERPING_API_KEY` to a valid key
3. Re-run `make test` — go-vcr will record fresh interactions

Commit the updated cassette files alongside your code change.

## Pull Request Requirements

- **Conventional commits** — use `feat:`, `fix:`, `refactor:`, `test:`, `docs:`, `ci:`, `chore:`
- **Tests pass** — `make test` must succeed with no race conditions
- **Lint clean** — `make lint` must produce no errors
- **Coverage** — CI enforces a 90% minimum; the codebase is currently at ~98%, so aim to keep coverage high when adding new code
- **One concern per PR** — keep PRs focused; split unrelated changes

## Branch Naming

```
feature/short-description
fix/short-description
docs/short-description
```

## Commit Signing

Please sign your commits:

```bash
git commit -S -m "feat: add SLA breach metric"
```

If you haven't set up GPG signing, see [GitHub's guide](https://docs.github.com/en/authentication/managing-commit-signature-verification).

## Releasing

Releases are cut by maintainers. Both tags must point at a commit on `main`;
`release.yml` and `chart-release.yml` refuse to publish otherwise.

1. Open a PR that renames `## [Unreleased]` in `CHANGELOG.md` to
   `## [X.Y.Z] - YYYY-MM-DD` (leaving a fresh empty `## [Unreleased]` above
   it) and sets `version` and `appVersion` in
   `deploy/helm/hyperping-exporter/Chart.yaml` to `X.Y.Z`. Merge it.
2. Tag the merge commit `vX.Y.Z`. `release.yml` runs govulncheck, builds the
   binaries and images with GoReleaser, and signs the images with cosign.
3. Only after that succeeds, tag the same commit `chart-vX.Y.Z`.
   `chart-release.yml` requires `Chart.yaml` `version` to equal the tag and a
   `## [X.Y.Z]` heading to exist in `CHANGELOG.md` (its body becomes the
   release notes). The chart's `appVersion` image must already be published,
   which is why the app tag goes first.

Every PR also runs `goreleaser check` and a snapshot build (`Release dry-run`),
so config errors surface before tagging. To dry-run locally:
`make release-dry-run`.

The Docker Hub image defaults to `khaledsalhabdeveleap/hyperping-exporter`.
To publish elsewhere, set the `DOCKER_IMAGE` repository variable
(Settings -> Secrets and variables -> Actions -> Variables) to the new
`namespace/name`; the `DOCKERHUB_USERNAME` / `DOCKERHUB_TOKEN` secrets must
have push rights to it. The GHCR image (`ghcr.io/develeap/hyperping-exporter`)
is fixed in `release.yml`.

To check the workflows and release guards offline:
`bash .github/scripts/release_workflow_test.sh` (and `actionlint`).

## Security Vulnerabilities

Do **not** open a public issue for security vulnerabilities. See [SECURITY.md](SECURITY.md) for the responsible disclosure process.
