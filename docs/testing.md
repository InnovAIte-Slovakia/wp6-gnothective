# Testing

Test strategy, the deterministic quality replay, and the automatic gates that
must pass before a change is releasable.

## Test pyramid

| Layer | Where | What it proves |
|---|---|---|
| Unit | `*_test.go` next to the package under `internal/` and `cmd/` | Pure logic: parsing, role resolution, redaction, state machines, budget accounting. No network, no database |
| Integration | Package tests that start a PostgreSQL instance | Real SQL against the real schema: migrations, repositories, outbox drain, read APIs, boot guard |
| Build-tagged suites | Repository-wide, selected with `-tags` | End-to-end behaviour, contract checks and one-off reproduction harnesses |
| Browser UI suite | `tests/ui/` (pytest and Playwright) | The rendered web interface against a running demo stack |

Unit and integration tests need no external service by default. Database-backed
tests start a throwaway PostgreSQL container through testcontainers. When no
container runtime is available — a CI runner without a Docker socket, for
example — the same tests use an external throwaway database named by
`GNOT_TEST_DB_DSN`, creating and dropping a scratch database per test. Both
paths exercise identical schema and identical isolation.

## Running the suite

```bash
go build ./...
go test ./...
```

The canonical local run adds the race detector and is the shape used by the
pipeline:

```bash
go test -race ./...
```

`make test` runs the same command. Expect a longer runtime: the race detector
multiplies the cost of the database-backed tests.

Race detection excludes suites that cannot run under it: the live-model exit
suite and the OpenAPI validation harness. Both are still executed, in their own
pipeline jobs, without the race detector and with their own tooling.

## Build-tagged suites

| Tag | Focus |
|---|---|
| `e2e` | End-to-end flows over a real HTTP server: probes, notification path, dead-letter requeue, OIDC replay |
| `openapi` | OpenAPI document validation and the contract gate over the served specification |
| `qualityreplay` | Determinism and metric-stability checks of the offline quality replay |
| `m2exit` | Milestone exit checks for the persistence and report layer |
| `m3exit` | Milestone exit checks that talk to a live model gateway — never part of the default run |
| `m4exit` | Milestone exit checks for the notification and outbox layer |
| `ct1` | Cross-layer wiring checks: adapters mounted, seams bound, no route registered without its dependency |
| `retention` | Retention sweep semantics: window boundaries, batching, idempotency |
| `ak1repro` | Reproductions of specific historical acceptance findings, kept as regression harnesses |

Invoke one suite directly:

```bash
go test -tags=e2e ./cmd/gnothective/functest
go test -tags=retention ./cmd/gnothective
go test -tags=qualityreplay ./internal/qualityreplay
```

Suites that require a database read the same `GNOT_TEST_DB_DSN` convention as
the integration layer. Suites that require a live model gateway are skipped
unless their endpoint and key are configured; a skipped live suite is reported
as a skip, never as a pass.

## Deterministic quality replay

`replay-quality` re-scores a frozen corpus offline and writes byte-stable
metrics. It needs no database, no network and no model: the corpus carries
everything, and every case file is verified against the SHA-256 recorded in the
manifest, so a tampered or truncated corpus fails loudly.

```bash
go run ./cmd/gnothective replay-quality \
  --corpus testdata/replay_synthetic \
  --baseline testdata/replay_synthetic/metrics_baseline.json
```

The shipped synthetic corpus (`testdata/replay_synthetic`) contains four
investigations — two `PROVEN`, one `UNPROVEN`, one `UNRESOLVED` — plus
synthetic blind-arbitration labels and a baseline metrics file. It is fully
synthetic: documentation hostnames and documentation IP ranges only.

Flags:

| Flag | Meaning |
|---|---|
| `--corpus` | Directory with `manifest.json` and `corpus/` |
| `--baseline` | Baseline metrics file for a delta report |
| `--prev-cycle` | Previous cycle metrics file for a cycle report |
| `--out` | Output directory; empty prints to stdout only |

The replay is deterministic by construction: identical corpus, identical
output bytes. That property is what makes it usable as a regression gate for
quality metrics rather than a report.

## Browser UI suite

The web interface has its own pytest suite under `tests/ui/`. It logs in
through the real identity provider, then drives the pages with Playwright. The
full procedure — prerequisites, environment variables, database reset, seed,
login-state reset — is in `tests/ui/README.md`.

Run it after the Go suites; it needs the demo stack, not the Go test harness.

## Automatic gates

The pipeline (defined in the repository's .gitlab-ci.yml file, which is a
continuous-integration definition rather than a delivered artifact) runs these
gates on every merge request and on every push to the main branch:

| Gate | Tool / command | Blocking |
|---|---|---|
| Compilation | `go build ./...` | Yes |
| Unit and integration tests with race detection | `go test -race ./...` | Yes |
| Coverage threshold | `go tool cover` over the race-run profile; minimum aggregate 90 % of statements | Yes |
| Static analysis (core) | `golangci-lint` with the repository configuration | Yes |
| Static analysis (advisory) | Separate advisory configuration, allowed to report without blocking | No |
| Security scanning | `gosec` over the Go sources | Yes |
| Vulnerability scan | `govulncheck` against the module graph | Yes |
| Secret scan | `gitleaks` in directory mode with the repository allowlist | Yes |
| Complexity ratchet | `ci/invariants` compared with `ci/invariants/baseline.json` | Yes |
| English UI baseline | `ci/enuibaseline` compared with `tests/ui/fixtures/en_ui_baseline.txt` | Yes |
| Documentation gate | `go test ./tests/docs/...` | Yes |
| OpenAPI validation | Contract gate over the served specification | Yes |
| Container build | Static binary build and image packaging | Yes |

Two gates deserve a sentence each.

The **complexity ratchet** fails when a measured metric exceeds the committed
baseline: system prompt size, tool manifest size, distinct reason markers,
decision points in the investigation loop and status mutators. It is a
deterministic, offline measurement. Raising a metric requires lowering another
in the same change, or a waiver naming an issue and an expiry date.

The **English UI baseline** freezes the set of user-visible strings extracted
from templates, handlers and front-end scripts. A string that appears,
disappears or changes produces a visible baseline diff in the change itself. It
is what keeps the interface from drifting back into mixed languages.

The **documentation gate** validates the documentation as code: every relative
link must resolve, every backticked repository path must exist, every diagram
must satisfy the house style (well-formed XML, accessible title and
description, palette classes, no scripts or external images), and no shipped
document may contain an internal reference. Rules that are not yet enabled are
implemented and negative-tested, so they can be turned on without new code.

## AI provenance markers

Every file written or modified by an AI assistant carries exactly one marker
line, in one canonical shape: the fixed phrase, the agent name, `, used model `
and the model identifier. Nothing else belongs in
the marker — no issue numbers, no parenthetical notes; that history lives in the
commits. The canonical shape is the regular expression
`^Generated/modified by AI [A-Za-z0-9][A-Za-z0-9 ._-]*, used model [A-Za-z0-9][A-Za-z0-9._/-]*$`.

The gate counts markers syntactically, never by naive line matching: a Go marker
must be a comment, a Markdown marker must be prose outside a fenced block or a
code span, and a marker that is data — a golden-test attribution constant, the
description string in `dashboards/APP-GNOTHECTIVE.json`, an SVG fixture, the
header table in `ci/enuibaseline/main.go` — is neither counted as provenance nor
edited. The ten such files are pinned in `tests/docs/ai_marker_test.go` with
their expected line and comment counts; a stale entry fails the gate as loudly as
an unlisted file with two markers. `ana/` is outside the gate (internal
analytics, never shipped) and `.gitlab-ci.yml` is exempt because the campaign
freeze forbids editing it. The suite also proves its own sensitivity: a
duplicate marker, an annotated variant and a second Markdown footer each fail in
a temporary tree.

## Coverage

Coverage is measured on the race-enabled run, because database-backed tests
only execute there. The aggregate floor is 90 % of statements. Per-package
coverage is not gated: the floor protects the total, and the test pyramid keeps
the expensive paths — migrations, outbox, retention — inside the measured set
rather than excluded from it.

## What a change must include

- A test that fails before the fix and passes after it.
- No weakening of an existing assertion, threshold or gate.
- For a schema change: a new forward migration; `down` is a reverse, never an
  edit of an applied migration.
- For a new route or CLI flag: the documentation gate will require it to be
  documented once the corresponding registry rule is enabled, so document it in
  the same change.
- For a new metric: register the name in the telemetry contract, otherwise the
  dashboard test rejects it.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
