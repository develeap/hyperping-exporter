# Security Policy

## Supported Versions

Security fixes are released against the latest minor version of the exporter (the most recent `v*` release). Older minors are not patched; upgrade to the latest release.

| Version | Supported |
|---------|-----------|
| Latest minor release | Yes |
| Older releases | No |

The Helm chart is versioned independently (`chart-v*` tags); only the latest published chart version is supported.

## Reporting a Vulnerability

**Do not open a public GitHub issue for security vulnerabilities.**

Report privately through GitHub private vulnerability reporting:
**[Report a Vulnerability](https://github.com/develeap/hyperping-exporter/security/advisories/new)**
(repository **Security** tab, then **Report a vulnerability**).

If you cannot use GitHub private reporting, contact the maintainer, [@KhaledSalhab-Develeap](https://github.com/KhaledSalhab-Develeap), through the contact details on their GitHub profile, and ask for a private channel. Do not post vulnerability details in public.

### What to include

- Description of the vulnerability and its impact
- Steps to reproduce or proof-of-concept
- Affected versions
- Suggested fix, if known

### Response SLA

| Stage | Target |
|-------|--------|
| Acknowledgement | 48 hours |
| Triage and severity assessment | 7 days |
| Fix release (critical/high) | 30 days |
| Fix release (medium/low) | 90 days |

We will coordinate disclosure timing with the reporter. We follow [coordinated vulnerability disclosure](https://en.wikipedia.org/wiki/Coordinated_vulnerability_disclosure).

## Scope

This policy covers the **hyperping-exporter** codebase only.

**Out of scope:**
- Vulnerabilities in the Hyperping API itself → report to [Hyperping](https://hyperping.io) directly
- Vulnerabilities in third-party dependencies → report to the respective upstream project; we will update our dependency once a fix is released
- Issues requiring physical access to infrastructure

## No Bug Bounty

There is currently no reward programme for vulnerability reports. We deeply appreciate responsible disclosure and will acknowledge reporters in the release notes (with permission).
