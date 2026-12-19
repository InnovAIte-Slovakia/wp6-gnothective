# gnothective

gnothective is an AI-assisted incident investigation service. It ingests signals
from logs, traces, metrics and dependency health, reduces them through a
deterministic triage funnel, runs a tool-using investigation loop over the
surviving problems, verifies every claim in the resulting report against
retrieved evidence, and routes the verdict and its evidence to the people
responsible for the affected services.

The service is a single Go binary with an embedded PostgreSQL schema, an
OpenAPI-documented REST/SSE API and a server-rendered HTMX user interface. It is
designed for the case where an alerting pipeline produces more findings than a
human can investigate: the funnel removes noise deterministically, the agent
loop spends model budget only on problems that survived, and the citation gate
and the quorum verifier keep ungrounded statements out of the final verdict.

![gnothective — system architecture](docs/media/gnothective-system-architecture.svg)

Current version: 1.0.0

## Key capabilities

- **Ingest.** Polls external systems and normalizes their findings into a single
  event stream: a Loki log pull, Tempo traces, a metrics snapshot and
  dependency probes for the providers the deployment configures. Every source
  is optional; an absent source produces an honest gap, never a silent empty
  result.
- **Deterministic triage funnel (L1–L5).** Routing, anchor-based fingerprinting,
  deduplication, correlation, priority banding and capacity supervision are pure
  functions over explicit inputs. The funnel is what makes the service
  economical: a noisy day collapses to a small set of problems worth an
  investigation.
- **Autonomous investigation loop.** A worker pool runs one agent loop per
  investigation under a shared budget guard. The loop is a strict action
  protocol over read-only tools (log and metric queries, traces, cluster state,
  source search), with repair turns when the model output cannot be parsed,
  when a closure checklist is incomplete or when a claim cannot be grounded.
- **Citation verification and verdict semantics.** Every claim in a report must
  carry evidence identifiers, and the citation gate re-checks the quoted
  evidence before the claim may support a verdict. Candidates that survive are
  cross-checked by a second-model quorum verifier; a verdict that cannot be
  proven is downgraded honestly instead of being softened. The states are
  `PROVEN`, `ELIMINATED_ALL`, `UNRESOLVED`, `UNPROVEN` and
  `POTENTIAL_CANDIDATE`.
- **REST API over OpenAPI 3.1.** 41 `/api/v1` paths with cursor pagination,
  ETags on stable reads, idempotency keys on mutating calls and RFC 9457
  problem responses. The document is served at `/openapi.json` and the
  interactive reference at `/docs`.
- **Server-Sent Events.** Live investigation progress and report streaming. The
  REST stream authenticates with a short-lived one-time ticket; the GUI stream
  uses the session.
- **HTMX web GUI.** Dashboard, problems, investigation detail with a live log,
  review queue, configuration, administration and quality views. The GUI is a
  thin client over the same read models as the API; mutating GUI actions live
  outside `/api/v1` and are role-guarded and audited.
- **Identity and RBAC.** An OpenID Connect authorization-code flow with PKCE and
  a server-side session for the GUI, JWT bearer tokens for the API, and four
  roles — `guest`, `viewer`, `editor`, `admin`. A rejected call names the
  required role in the problem body.
- **Observability.** OpenTelemetry traces over OTLP HTTP, structured JSON logs
  on stdout with trace and span correlation, and business metrics under the
  `gnothective_` prefix. The service also ships Grafana dashboard definitions as
  code and a wall-display mode for a NOC screen.
- **Notifications and review.** A transactional outbox with retries and a
  dead-letter queue delivers e-mail summaries; the review queue and the quality
  arbitration view keep human decisions in the loop.

## How it works

1. **Ingest** normalizes findings into event rows.
2. **Triage** maintains problem instances and clusters, assigns priority bands
   and applies acknowledgement and mute gates.
3. **Investigation** is dispatched for the surviving problems; the agent loop
   collects evidence with read-only tools under a budget.
4. **Verification** runs the citation gate over the report and, for `PROVEN`
   candidates, the second-model quorum verifier.
5. **Delivery** persists the report, emits metrics and spans, writes the outbox
   notification and exposes the finding through the API, the GUI and the review
   queue.

## Quick start

The shortest path from a clean checkout to a running instance. For the full
walkthrough with troubleshooting, see the [quick start page](docs/quickstart.md).

Requirements: Go 1.26 or newer and either a local PostgreSQL 17 server or
Docker to run one.

```bash
# 1) Disposable PostgreSQL
docker run --name gnothective-postgres --rm \
  -e POSTGRES_USER=gnothective \
  -e POSTGRES_PASSWORD=gnothective \
  -e POSTGRES_DB=gnothective \
  -p 5432:5432 \
  -d postgres:17

# 2) Schema — applies all 45 embedded migration pairs, idempotent
export GNOT_DATABASE_URL='postgres://gnothective:gnothective@localhost:5432/gnothective?sslmode=disable'
export GNOT_MIGRATION_DATABASE_URL="$GNOT_DATABASE_URL"
make migrate-up

# 3) Minimal environment (the process reads the environment only)
export ORBIT_DB_DSN="$GNOT_DATABASE_URL"
export GNOT_LITELLM_KEY='local-development-placeholder'

# 4) Start the server on :8080
go run ./cmd/gnothective

# 5) Probes and API surface
curl -sS -o /dev/null -w 'healthz: %{http_code}\n' http://localhost:8080/healthz
curl -sS -o /dev/null -w 'readyz:  %{http_code}\n' http://localhost:8080/readyz
# interactive API reference: http://localhost:8080/docs
# OpenAPI document:          http://localhost:8080/openapi.json

# 6) Offline quality replay — no database, no network, no model key
unset GNOT_DATABASE_URL
go run ./cmd/gnothective replay-quality --corpus testdata/replay_synthetic
```

The API is authenticated by default: a protected route answers `401` without a
bearer token, which is the expected fail-closed answer. The token is issued by
the identity provider configured for the deployment; the
[quick start page](docs/quickstart.md) and the
[configuration reference](docs/configuration.md) describe the flow.

The verification loop on a development machine:

```bash
go test -race ./...                 # full suite with the race detector
go test -count=1 ./tests/docs/...   # documentation consistency gate
```

## Documentation map

Every page below ships with the repository. The
[documentation index](docs/README.md) describes the structure and the house
style of the set.

### Documentation pages

| Page | Contents |
|---|---|
| [docs/init.md](docs/init.md) | Installation — toolchain, database, build and first start |
| [docs/quickstart.md](docs/quickstart.md) | Quick start — five minutes to a running instance |
| [docs/configuration.md](docs/configuration.md) | Configuration — every runtime environment variable, defaults and failure modes |
| [docs/usage.md](docs/usage.md) | Usage — CLI subcommands, pagination, conditional requests, event streams |
| [docs/architecture.md](docs/architecture.md) | Architecture — layers, runtime flow, funnel, investigation loop, verdict semantics |
| [docs/reference.md](docs/reference.md) | Reference — package register, HTTP paths, error contract, metrics register, data model |
| [docs/operations.md](docs/operations.md) | Operations — deployment, probes, maintenance commands, incident procedures |
| [docs/observability.md](docs/observability.md) | Observability — telemetry contract, metrics, traces, logs, dashboards |
| [docs/security.md](docs/security.md) | Security — identity, RBAC matrix, secrets, supply chain, sanitization boundary |
| [docs/testing.md](docs/testing.md) | Testing — test pyramid, suites, tags, CI gates and how to reproduce them |
| [docs/release.md](docs/release.md) | Release — versioning, build identity, supply-chain artifacts, export boundary |
| [docs/README.md](docs/README.md) | Documentation index — page register, diagram register and style guide |

### Diagrams

| Diagram | Subject |
|---|---|
| [docs/media/gnothective-system-architecture.svg](docs/media/gnothective-system-architecture.svg) | Layered system architecture |
| [docs/media/gnothective-triage-investigation-pipeline.svg](docs/media/gnothective-triage-investigation-pipeline.svg) | Triage funnel and investigation pipeline end to end |
| [docs/media/gnothective-verdict-state-machine.svg](docs/media/gnothective-verdict-state-machine.svg) | Verdict automaton and honest downgrade |
| [docs/media/gnothective-kubernetes-observability.svg](docs/media/gnothective-kubernetes-observability.svg) | Kubernetes deployment and observability path |
| [docs/media/gnothective-security-degradation-lifecycle.svg](docs/media/gnothective-security-degradation-lifecycle.svg) | Security boundary and degradation lifecycle |

### Repository and release artifacts

| Artifact | Contents |
|---|---|
| [LICENSE](LICENSE) | Apache License, Version 2.0 — the license of this repository |
| [SECURITY.md](SECURITY.md) | Security policy — supported versions, vulnerability reporting and scope |
| [CHANGELOG.md](CHANGELOG.md) | Changelog — released and unreleased changes |
| [RELEASE_NOTES.md](RELEASE_NOTES.md) | Release notes — what is inside the 1.0.0 release |
| [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) | Third-party notices — component inventory with licenses |
| [docs/sbom.cdx.json](docs/sbom.cdx.json) | CycloneDX 1.6 software bill of materials (machine-readable) |
| [.env.example](.env.example) | Environment template — every runtime variable in commented groups |
| [docs/examples/report-example.md](docs/examples/report-example.md) | Example investigation report in Markdown |

## Quality and verification snapshot

The repository treats verification as a build gate, not as a report. Every
entry below is reproducible from the committed tree; the measured numbers and
their exact sources are recorded in the internal verification record.

- **Test suite.** The full Go suite runs with the race detector over 31
  packages (0 failures; main pipeline 6796 `test` job at `ec5f44eb`,
  2026-12-10); the CI `test` job also produces the coverage profile that the
  coverage gate consumes.
- **Coverage gate.** The blocking `coverage-gate` job enforces at least 90 %
  statement coverage over the same profile the tests produce; the measured
  value at the 1.0.0 baseline is 90.8 % (main pipeline 6796 `coverage-gate`
  job at `ec5f44eb`, 2026-12-10).
- **Documentation gate.** A blocking CI job runs the documentation consistency
  rules (link resolution, backticked path existence, SVG house style,
  environment-variable coverage, OpenAPI path coverage, CLI surface coverage,
  README index coverage, version parity between the README, the changelog, the
  release notes and the Helm chart, package register coverage) plus a scan for
  internal references. That scan is a repository-local mirror of the escrow
  sanitization gate of the internal export tooling (`innovaite-escrow-tools`),
  which owns the exported surface; the authoritative pass runs there, not here.
- **Static analysis.** Blocking `golangci-lint` runs in both the core and the
  advisory configuration; `gosec` and `govulncheck` run in the quality stage.
- **Quality gate.** The Sonar scan is blocking; debt and hotspot budgets are
  ratcheted from a committed baseline.
- **Supply chain.** `make sbom-check` proves the committed SBOM and notices are
  current for the module graph; the licensing decision is derived from the
  module cache rather than guessed.
- **AI provenance.** A blocking job asserts the AI marking inside every tracked
  Go and Markdown file; a conventional-commit gate validates the commit and
  merge-request titles.

Measured counts used across the documentation, each reproduced from the tree:

- 45 embedded database migration pairs in `internal/store/migrations/`;
- 41 live `/api/v1` paths in the OpenAPI document;
- 6 CLI subcommands with 15 flags in `cmd/gnothective`;
- 91 SBOM components: 88 libraries, 2 vendored browser assets and 1 container
  base image.

## Supply chain and licensing

- The license is Apache-2.0; the full text is in [LICENSE](LICENSE).
- The SBOM is CycloneDX 1.6, generated deterministically by the repository tool
  and checked in CI ([docs/sbom.cdx.json](docs/sbom.cdx.json)).
- The human-readable component inventory with per-module licenses is
  [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
- Container images are built from a pinned base and carry build identity
  (version, commit, build time) exposed at `/version`.

## License

This repository is licensed under the **Apache License, Version 2.0**. The
complete license text is in [LICENSE](LICENSE). A copy of the license is also
included with any redistribution of this work.

Third-party components and their licenses are listed in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md); the machine-readable
inventory is [docs/sbom.cdx.json](docs/sbom.cdx.json).

## Use and responsibility

This software is provided **"AS IS", without warranty of any kind**, express or
implied, including but not limited to the warranties of merchantability,
fitness for a particular purpose and non-infringement. Nothing in this
repository constitutes a warranty, a service-level commitment or professional
advice.

Any party deploying, integrating or operating this software is responsible for
its own due diligence: validating the software for the intended use, operating
it with its own monitoring, backups and access control, and complying with the
laws and regulations that apply to it. The authors and copyright holders are
not liable for any claim, damages or other liability arising from the software
or its use. The liability and warranty terms of the **Apache License 2.0** apply
in full — see Sections 7 ("Disclaimer of Warranty") and 8 ("Limitation of
Liability") of the license text in [LICENSE](LICENSE).

## Funding

Funded by the EU NextGenerationEU through the Recovery and Resilience Plan for Slovakia under the project No. 09I02-03-V01-00029.
