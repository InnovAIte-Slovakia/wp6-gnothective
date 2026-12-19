# Security Policy

Security policy of the gnothective project: which versions receive security
fixes, how to report a vulnerability privately, what a useful report contains,
and which parts of the delivery are in scope. The runtime security design —
authentication, authorization, secret handling and degradation behaviour — is
documented in [docs/security.md](docs/security.md); this page is the intake and
disclosure policy.

## Supported versions

| Version | Supported |
|---|---|
| Latest `1.0.x` release | Yes — security fixes land in a patch release |
| `main` branch | Yes — development head; fixes land here first |
| Older releases | No — upgrade to the latest `1.0.x` release |

A fix is developed against `main`, backported to the latest `1.0.x` line and
named in the changelog of the release that carries it.

## Reporting a vulnerability

Do not open a public issue, a merge request or a discussion for a suspected
vulnerability: a public report exposes every deployment before a fix exists.
Report it privately through GitHub private vulnerability reporting:

1. Open the repository on GitHub.
2. Switch to the **Security** tab and choose **Report a vulnerability**.
3. Provide the details listed below.

If the advisory form is not available to you, contact the `InnovAIte-Slovakia`
organization on GitHub and ask for a private reporting channel. Never put
exploit details into a public message.

## What a report should contain

- The affected version, release tag or commit hash.
- Reproduction steps or a minimal proof of concept.
- The observed impact: what an attacker gains and which data or capability is
  exposed.
- The configuration context — deployment mode, identity provider and
  integration settings — with secrets already redacted.

## Our commitment

- We acknowledge a report within 5 working days.
- We keep the reporter informed while the report is triaged and fixed.
- We coordinate disclosure with the reporter: a public write-up happens only
  after a fix is available and both sides agree on the timing.

## Scope

In scope — the code and the artifacts this repository ships:

| Area | Path |
|---|---|
| Service entrypoints | `cmd/` |
| Implementation packages | `internal/` |
| Web interface templates and assets | `web/` |
| Standalone deployment manifests | `deploy/` |
| Helm chart | `helm/gnothective/` |
| In-repo CI gates | `ci/` |
| SBOM and notices tooling | `tools/sbomgen` |
| Citation golden-set tooling | `tools/goldengen` |
| Documentation set | `docs/` |

Out of scope — report these to the party that supplies them:

- Upstream dependencies: report to their own maintainers; the inventory with
  licenses is in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
- The LLM gateway and the models it serves.
- Operator-managed infrastructure: PostgreSQL, Loki, Prometheus, Tempo,
  Keycloak and the SMTP relay are supplied, configured and hardened by the
  deploying operator.
- Deployment secrets and the cluster configuration chosen by the operator.

A report about the service behaviour on top of that infrastructure stays in
scope: this policy covers the code this repository ships, not the environment
it runs in.

Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
