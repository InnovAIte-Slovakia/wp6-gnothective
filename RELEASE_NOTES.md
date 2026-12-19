# Release notes — gnothective 1.0.0

Release version: 1.0.0
Release date: 2026-12-10

## About

gnothective is an AI-assisted incident investigation service. It ingests signals
from logs, traces, metrics and dependency health, reduces them through a
deterministic triage funnel, runs a tool-using investigation loop over the
surviving problems, verifies every claim in the resulting report against
retrieved evidence, and delivers the verdict with its evidence to the people
responsible for the affected services.

The service is a single Go binary: the PostgreSQL schema is embedded and applied
by an accompanying migration CLI, the REST/SSE API is documented with OpenAPI
3.1 that the binary serves itself, and the web GUI is server-rendered HTML with
vendored client assets — there is no Node build step and no runtime CDN
reference.

This is the 1.0.0 release — the first stable release of the escrow export line
and the version the package is handed over under. It packages the service, the
English documentation set and the supply-chain artifacts for handover, with
every verification gate blocking in the pipeline.

## Architecture at a glance

The source tree is organized in five layers plus one embedded presentation
package:

| Layer | Location | Responsibility |
|---|---|---|
| Composition root | `cmd/gnothective` | Configuration, pools, repositories, model clients and workers; process lifecycle |
| Migration CLI | `cmd/migrate` | Applies and inspects the embedded SQL migrations |
| Transport | `internal/api` | REST `/api/v1`, Server-Sent Events, HTMX GUI, probes, OpenAPI document |
| Core | `internal/core/*` | Ingestion, deterministic triage, investigation loop, citation verification, reporting, notifications, dependency health |
| Persistence | `internal/store` | PostgreSQL access through the repository pattern; embedded migrations |
| Presentation | `web` | Templates and vendored client assets, embedded with `go:embed` |

The runtime flow is: ingest → deterministic triage → investigation → citation
gate and quorum verification → delivery through the API, the GUI, the review
queue and the notification outbox. The layered diagram is
[`docs/media/gnothective-system-architecture.svg`](docs/media/gnothective-system-architecture.svg),
and the full description is the [architecture page](docs/architecture.md).

## What is inside

### Service

- **45 database migrations** (embedded SQL pairs in `internal/store/migrations/`,
  applied by `make migrate-up`, idempotent).
- **41 `/api/v1` paths** in the served OpenAPI document, with cursor pagination,
  ETags on stable reads, idempotency keys on mutating calls and RFC 9457
  problem responses.
- **6 CLI subcommands with 15 flags**: `retention-run`,
  `backfill-hypotheses`, `replay-quality`, `arbitrate`,
  `arbitrate-spot-check-record`, `post-deploy-check`. The list, the flags and
  their defaults are documented in the [usage guide](docs/usage.md).
- **Server-Sent Events** for investigation progress and report streaming; the
  REST stream authenticates with a single-use ticket bound to one
  investigation and one subject.
- **HTMX web GUI** with 16 templates: dashboard, problems, investigation detail
  with a live log, review queue, configuration, administration and quality
  views. Mutating GUI actions live outside `/api/v1` and are role-guarded and
  audited.
- **Identity and RBAC**: OpenID Connect authorization-code flow with PKCE and a
  server-side session for the GUI, JWT bearer tokens for the API, and the roles
  `guest`, `viewer`, `editor`, `admin`.
- **Observability**: OpenTelemetry traces over OTLP HTTP, structured JSON logs
  with trace and span correlation, business metrics under the `gnothective_`
  prefix, and Grafana dashboards shipped as code.
- **Quality replay**: the `replay-quality` subcommand replays the frozen
  synthetic corpus offline — no database, no network and no model key are
  required.

### Documentation

- Twelve English pages: installation, quick start, configuration, usage,
  architecture, reference, operations, observability, security, testing and
  release, plus the index. The [README documentation map](README.md#documentation-map)
  links every page and every diagram.
- Five SVG diagrams under `docs/media/` covering the system architecture, the
  triage and investigation pipeline, the verdict state machine, the Kubernetes
  observability path and the security and degradation lifecycle.
- An example investigation report in Markdown
  ([`docs/examples/report-example.md`](docs/examples/report-example.md)).

### Supply chain

- **Apache License, Version 2.0** as the repository license
  ([LICENSE](LICENSE)).
- **CycloneDX 1.6 SBOM** with 91 components — 88 libraries, 2 vendored browser
  assets (HTMX and its SSE extension) and 1 container base image
  ([`docs/sbom.cdx.json`](docs/sbom.cdx.json)).
- Human-readable component inventory with per-module licenses
  ([THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)). The SBOM and the notices
  are generated deterministically from the module graph and verified in CI
  (`make sbom-check`).
- Build identity is embedded and exposed at `/version` (version, commit, build
  time), and the container image is built from a pinned base.

### Verification

The measured verification record of this release, with the exact command and
source of every number, is recorded in the internal verification record. The pipeline that
produces it runs every gate in blocking mode: build, the race-enabled test
suite, the 90 % coverage gate, both `golangci-lint` configurations, `gosec`,
`govulncheck`, the Sonar quality gate with ratcheted debt and hotspot budgets,
the documentation consistency gate, the SBOM staleness check, the AI-marking
gate and the conventional-commit gate. The documentation gate carries a
repository-local mirror of the escrow sanitization scan; the authoritative
sanitization gate belongs to the internal export tooling
(`innovaite-escrow-tools`) and runs there, not in this repository.

## Known limitations

- **The Prometheus metrics register is curated, not exhaustive.** The register
  in the [reference](docs/reference.md) lists 41 entries — 38 of the 63
  business metric names the code defines, plus three framework instrumentation
  families — while the complete instrumented business set is the
  `businessMetricNames` contract in `internal/telemetry/metrics.go`. A name
  absent from the register is still instrumented and still carries the identity
  attributes.

- **Programmatic event streaming requires a ticket.** A client without a GUI
  session obtains a single-use stream ticket from the GUI flow; otherwise it
  uses conditional polling, which is documented as the supported fallback in
  the [usage guide](docs/usage.md).
- **Optional integrations degrade honestly.** A provider whose configuration
  is absent does not appear in the tool set and its data section is reported as
  an explicit absence; the service does not fabricate the data.
- **Version 1.0.0 is the escrow release.** The version is aligned with
  `helm/gnothective/Chart.yaml` across every version-bearing artifact, the
  annotated `v1.0.0` tag is issued on the release commit, and this file is the
  description of the GitLab Release published for that tag.


Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
