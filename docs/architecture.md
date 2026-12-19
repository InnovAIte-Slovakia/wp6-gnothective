# gnothective — System Architecture and Core Mechanics

gnothective is an AI-assisted incident investigation service. It ingests signals
from logs, traces, metrics and dependency health, reduces them through a
deterministic triage funnel, runs a tool-using investigation loop over the
surviving problems, verifies every claim in the resulting report against
retrieved evidence, and routes notifications and review decisions to the people
responsible for the affected services.

This page describes the architecture and the core mechanics as implemented in
the source tree. Every component, package and metric named here exists in the
repository.

![Layered system architecture](media/gnothective-system-architecture.svg)

## 1. Layered Go architecture

The service is a single Go binary (Go 1.26 toolchain) with five layers and one
embedded presentation package.

| Layer | Location | Responsibility |
|---|---|---|
| Composition root | `cmd/gnothective` | Reads configuration, constructs pools, repositories, model clients and workers, wires every seam, owns process lifecycle |
| Migration CLI | `cmd/migrate` | Applies and inspects the embedded SQL migrations |
| Transport | `internal/api` | `net/http` with the chi v5 router: REST `/api/v1`, Server-Sent Events, HTMX GUI, health probes, OpenAPI document |
| Core | `internal/core/*` | Domain logic: ingestion, deterministic triage, investigation loop, citation verification, reporting, notifications, dependency health |
| Persistence | `internal/store` | PostgreSQL access through pgx v5 and the repository pattern; schema migrations embedded in the binary |
| Presentation | `web` | `html/template` skeletons and vendored client assets, embedded with `go:embed` |

The dependency direction is one-way in practice: `internal/core` never imports
`internal/store` or `internal/api`; `internal/api` never imports
`internal/store`. Persistence implementations reach the core and the transport
through small interfaces that the composition root satisfies. The single
adapter exception is `internal/store`, which maps investigation state types
from `internal/core/investigate` onto rows when it persists an investigation.

### Presentation stack

The GUI is server-rendered HTML with progressive enhancement, embedded in the
binary:

- Go `html/template` for all markup (`web/templates`, 16 template files),
- vendored HTMX 2.0.11 plus the HTMX SSE extension (`web/assets/static/htmx.min.js`,
  `web/assets/static/htmx-ext-sse.min.js`),
- vanilla JavaScript in `web/assets/static/app.js`,
- one CSS file, `web/assets/static/app.css`.

There is no Node build step and no CDN reference at runtime. Alpine.js is not
part of the stack: it was removed and the templates carry no `x-*` directives.
The GUI talks to the same server through full-page requests, HTMX partial
swaps and SSE streams; it is a thin client over the same read models as the
REST API.

## 2. Runtime flow

1. **Ingest** polls external systems and normalizes findings into
   `orbit_event` rows: a log/metric event stream, Loki log pulls, Tempo traces,
   and dependency probes for the external providers the deployment uses.
2. **Triage** runs deterministically over the normalized events and maintains
   `problem_instance` and `problem_cluster` rows.
3. **Investigation** is dispatched for problems that pass the funnel and the
   acknowledgement/mute gates. A worker pool executes one agent loop per
   investigation under a shared budget guard.
4. **Verification** runs the citation gate over the produced report and, for
   `PROVEN` candidates, a second-model quorum verifier.
5. **Delivery** persists the report, emits metrics and spans, writes
   notifications into the outbox, and offers the finding through the REST API,
   the GUI and the review queue.

## 3. Deterministic triage funnel (L1–L5)

The funnel is pure Go logic with no model calls. It is a sequence of five
stages; each stage narrows what the next one sees.

### L1 — routing and noise channels

Every normalized event is routed by flow name and flow type into one of three
channels:

- **blacklist** — test and synthetic flows never enter triage,
- **state-track** — condition flows feed a passive per-flow inventory (on/off,
  last seen, counts, trend) instead of problem creation,
- **full triage** — everything else continues down the funnel.

Flows classified as noisy are tagged at L1 with a penalty that L4 subtracts
from the score. L1 itself only tags; it never drops events.

### L2 — fingerprinting and deduplication

The fingerprint is an anchor-based hash: extracted entity anchors are hashed
with SHA-256 and the first 16 hex characters become the problem key
(fingerprint version 5). Recurring occurrences of the same fingerprint update
the existing problem instead of creating a new one, so duplicate and repeated
events collapse into one problem instance.

### L3 — correlation

Problems with compatible categories and a shared typed anchor inside a 30-minute
activity gap are merged into a cluster. Category adjacency is explicit (for
example DNS, connection and HTTP 5xx errors correlate with each other and with
network faults; Kubernetes correlates with network). Anchors correlate only in
type-compatible pairs: host-to-host, IP-to-IP (port ignored), IP-to-host through
a host inventory seam, and Kubernetes pod-to-service.

The rule set is deliberately conservative: `err:` and `svc:` anchors never
correlate on their own, pod-to-pod and service-to-service pairs do not
correlate, and correlation is merge-only — splitting a cluster is an explicit
operator action, never an automatic decision. Missing inputs degrade the rule
to under-merging, never over-merging.

### L4 — prioritization

Each problem receives a score in `[0, 1]` from a weighted formula:

```text
score = w1·severity_median + w2·novelty + w3·impact + w4·trend − w5·staleness
```

Components are normalized individually: severity weight maps to quarters,
novelty decays linearly over a six-hour window from `last_seen`, impact grows
with the number of distinct entities, trend follows the 24-hour recurrence
delta, and staleness is a capped per-day penalty. The positive weights sum to
0.90 and the result is clamped. Scores map to four priority bands: P1 for
critical severity or the top 10 % of the active population, P2 for high
severity or the top 25 %, then P3 for medium and P4 for low. Percentiles are
computed over problems seen in the last seven days.

### L5 — capacity supervision

L5 is an alerting stage, not a filtering stage. A supervisor loop compares the
EWMA arrival rate of new problems (time constant one hour) with the achievable
investigation throughput, which is the concurrency slider divided by the average
investigation duration. If arrivals exceed throughput continuously for
30 minutes, one administrative alert is emitted with queue depth, catch-up ETA,
the three oldest items and the current slider. Re-alerts require both a 30 %
deeper queue and at least 30 minutes since the previous alert. The queue depth
is exported as the `gnothective_queue_depth` gauge. The supervisor never drops
work; a backlog is drained, not discarded.

### Illustrative reduction

The funnel is designed to reduce volume by about two orders of magnitude. In a
purely illustrative example, a deployment that ingests 10 000 records over
24 hours ends the day with about 100 investigated problems — a hundredfold
reduction. The numbers are synthetic and round on purpose: the real ratio
depends on the deployment's flow mix and on how much of the traffic lands in
the state-track channel.

![Triage and investigation pipeline](media/gnothective-triage-investigation-pipeline.svg)

## 4. Autonomous investigation

An investigation is an agent loop with explicit budgets, roles and repair
paths. The loop is implemented in `internal/core/agentloop`; scheduling,
concurrency and stall classification live in `internal/core/investigate`.

### Loop protocol

Each turn the lead model answers with exactly one structured action:

| Action | Meaning |
|---|---|
| `plan` | Record or revise the investigation plan |
| `tool_call` | Call one registered tool (log query, metric query, trace lookup, dependency state, …) |
| `finding` | Record a hypothesis with supporting or counter evidence |
| `final_report` | Close the investigation with a report |

Tool results are truncated to a bounded head window before they enter the
model context; truncated results can be re-fetched in chunks. Every request
carries a deterministic sampling seed derived from the investigation ID, so a
retried investigation is reproducible.

### Roles and fallback chains

Model configuration is organized as four roles, each with a primary model and
an ordered fallback chain:

| Role | Purpose |
|---|---|
| `lead` | Coordinates the loop, writes hypotheses and the final report |
| `search` | Retrieves evidence with read-only tools |
| `analyze` | Synthesizes one conclusion over supplied evidence |
| `verify` | Independent citation verifier (see section 5) |

Chains are configurable per role. A call escalates to the next chain member on
transport failure, timeout or unusable output; the escalation path is counted
in `gnothective_llm_fallback_total`. Empty completions are classified and
counted per model and role in `gnothective_llm_empty_output_total`.

### Budgets

One budget guard is shared by the lead and all sub-agents of an investigation:

| Limit | Default |
|---|---|
| Total tokens | 1 000 000 (`GNOT_BUDGET_TOKENS`) |
| Total tool calls | 100 (`GNOT_BUDGET_CALLS`) |
| Wall clock | 20 minutes |
| Lead steps | 100 |
| Search / verify sub-agent steps | 20 |
| Analyze sub-agent steps | 1 |
| Verifier steps | 1 (30 000-token mini cap) |
| Search / verify per call | 60 000 tokens, 5 minutes |
| Analyze per call | 16 000 tokens, 10 minutes |

At 85 % consumption the guard signals an emergency summary state; the caller
injects the summarization instruction. A repair reserve of `min(50 000,
TokenTotal/10)` is kept outside normal accounting so citation repair can finish
while an investigation is still alive.

### Repair loops

Three independent repair paths keep a run from failing on recoverable defects:

- **Protocol repair** — malformed model output is re-parsed tolerantly; XML and
  DSML-style tool calls are converted into the canonical action envelope, and a
  didactic repair turn is issued before a parse failure is final.
- **Citation repair** — when the citation gate rejects a claim, a repair turn
  asks the lead to re-ground the statement or withdraw it.
- **Closure repair** — before `final_report` is accepted, undecided hypotheses
  are enumerated and the lead is asked to decide them with evidence.

Exhausted investigations are classified (stall reason) and either retried,
downgraded or moved to the dead-letter queue, where an operator can requeue
them.

## 5. Citation verification and verdict semantics

### Citation gate

Every claim in a report is checked against the evidence it cites. The gate is
deterministic:

- each cited evidence ID must resolve to evidence of this investigation,
- numeric tokens (versions, counts, durations, timestamps) must occur in the
  cited evidence,
- quoted text must be supported by the cited excerpt,
- a statement must have a grounding basis in the cited evidence.

A claim that fails any check is a citation failure. Failures never invent a
verdict on their own — they feed the adjudicator and, where the finding is
otherwise valuable, the review queue.

### Quorum verifier

For a `PROVEN` candidate the service runs a second, independent model from the
`verify` chain, with a single call and a citation-only mandate: it judges
whether facts, numbers and statements stand on the supplied evidence, not
whether the causal story is plausible. The verdict maps to report state through
one truth table:

- no failures and an approving verdict → `approved`, not degraded,
- failures without a phantom evidence reference → `degraded`; the report keeps
  its verdict, unverified claims are flagged for review,
- any reference to evidence that does not exist → hard rejection: the report is
  downgraded to `UNRESOLVED`, because a phantom evidence ID is a hallucination,
- a verify chain that resolves entirely to the producing model → the verifier is
  skipped, the report is marked degraded, and `PROVEN` stands on the citation
  gate alone (documented collision ruling).

### Verdict automaton

The adjudicator is the single authority over the root-cause status. Its rules
are ordered:

| Rule | Condition | Verdict |
|---|---|---|
| R2 | every hypothesis is refuted by counter-evidence or a conclusive absence | `ELIMINATED_ALL` |
| R1 | no hypothesis carries verified supporting evidence | legacy survivor arithmetic |
| R3 | exactly one supported hypothesis, all rivals refuted, citations verified | `PROVEN` |
| R4 | exactly one supported hypothesis, at least one rival not refuted | `POTENTIAL_CANDIDATE` |
| R5 | two or more supported hypotheses | `UNPROVEN` |
| R6 | one supported hypothesis but its citation is unverified | `UNRESOLVED` |

Verdict meanings:

| Verdict | Meaning |
|---|---|
| `PROVEN` | Exactly one verified survivor; every elimination is backed by counter-evidence; all citations verified |
| `UNPROVEN` | Two or more grounded survivors — a valuable finding that names multiple live candidates |
| `ELIMINATED_ALL` | All hypotheses are refuted with evidence; the service proved that none of the considered causes holds |
| `UNRESOLVED` | The evidence does not settle the question; the report says so instead of guessing |
| `POTENTIAL_CANDIDATE` | One supported candidate remains but at least one rival is not refuted |

### Honest downgrade

Verdicts only move downward automatically. A `PROVEN` candidate whose
eliminations are not all backed by verified counter-evidence is downgraded to
`UNRESOLVED` before the report is saved. A verifier rejection cannot be
overridden by the producing model. The reverse direction — promoting a weaker
verdict — is not implemented anywhere: an operator can act on a finding, but
the machine never upgrades a report it could not prove.

Findings that are valuable but not provable (`UNPROVEN`,
`POTENTIAL_CANDIDATE`, unverified claims on degraded reports) are placed in the
review queue. Reviewers can confirm, downgrade, reopen the investigation or
close the item as a finding; confirmation of a `PROVEN` verdict requires a
two-step confirmation.

![Verdict state machine](media/gnothective-verdict-state-machine.svg)

## 6. Persistence

PostgreSQL is the system of record. The schema is applied from 45 embedded
migrations under `internal/store/migrations`, each with an up and a down file.
Conventions are uniform:

- primary keys are UUIDv7 generated by the application, so migrations do not
  depend on database-side UUID functions,
- timestamps are `timestamptz`, carried on the wire as RFC 3339 UTC,
- enumerations are `text` with `CHECK` constraints, not PostgreSQL enum types,
  so extending a value is a data change rather than a locking type change,
- document-shaped fields are `jsonb`, and the store layer does not decode them;
  marshalling belongs to the core.

The main tables cover the event stream (`orbit_event`), environment snapshots
(`orbit_env_snapshot`), problems and clusters (`problem_instance`,
`problem_cluster`, `problem_cluster_member`), investigations
(`investigation`, `investigation_event`, `investigation_memory`, `evidence`,
`hypothesis`, `report`), feedback and review (`investigation_feedback`,
`review_queue`, `correction_memory`, `arbitration`), governance
(`acknowledgement`, `known_pattern`, `mute_rule`, `service_config`,
`audit_log`, `idempotency_key`), ingestion cursors (`ingest_source`), and
notification delivery (`notification_rule`, `notification_sent`,
`notification_outbox`, `notification_tier_state`, `dead_letter`).

The repository contract is uniform across entities: not-found is always a typed
sentinel error, deduplication is a successful no-op rather than an error,
event/journey/audit tables are append-only, and ingest watermarks only advance.

## 7. Interfaces

- **REST API** — 41 documented `/api/v1` paths, JSON with cursor pagination,
  ETags on stable reads, idempotency keys on mutating calls, and RFC 9457
  problem responses. See [the reference register](reference.md).
- **Server-Sent Events** — investigation progress and report streaming. The
  REST stream authenticates with a short-lived one-time ticket; the GUI stream
  uses the session.
- **HTMX GUI** — dashboard, problems, investigation detail with a live log,
  review queue, administration and quality views. Mutating GUI actions live
  outside `/api/v1` and are guarded by role and audit.
- **Probes** — `/healthz` (liveness with build identity and dependency state),
  `/readyz` (readiness, 503 when a blocking dependency is down), `/version`,
  `/metrics`, `/openapi.json` and `/docs` (Swagger UI).

## 8. Observability

Telemetry follows the deployment's OpenTelemetry contract:

- traces are exported over OTLP HTTP; spans are named by constants or by
  `METHOD /route/template`, never by raw paths or identifiers,
- identity attributes (`project`, `service.namespace`, `service.name`,
  `service.version`, `deployment.environment.name`, `service.instance.id`) are
  set once at start-up and never overridden from the environment,
- logs are structured JSON on stdout with trace and span correlation when a
  context carries a span,
- business metrics carry the `gnothective_` prefix; durations are histograms,
  counters are monotonic.

The key operational series include `gnothective_investigations_total`,
`gnothective_investigations_failed_total`, `gnothective_investigations_stalled`,
`gnothective_verifier_verdicts_total`, `gnothective_funnel_l1_routed_total`,
`gnothective_funnel_l3_merged_total`, `gnothective_funnel_l4_bands_total`,
`gnothective_ingest_events_total`, `gnothective_ingest_lag_seconds`,
`gnothective_agent_slots_busy`, `gnothective_queue_depth`,
`gnothective_outbox_depth` and `gnothective_deps_state`. A curated register of
the key metrics is in [the reference](reference.md); the complete instrumented
set is defined in `internal/telemetry/metrics.go`.


## 9. Security boundary

- The GUI uses an OpenID Connect authorization-code flow with PKCE and a
  server-side session; the identity token is verified against the provider's
  JWKS.
- The REST API accepts JWT bearer tokens. Public keys are cached and refreshed
  in the background: a failed refresh keeps the existing keys usable, and
  refresh merges by key ID without evicting keys that may still sign tokens in
  rotation.
- Authorization is role-based: guest, viewer, editor, admin. A rejected call
  returns `403` with the canonical `required_role` in the problem body, so a
  client can tell what it is missing.
- Mutating REST calls may require an idempotency key; replaying the same key
  returns the original outcome, and a conflicting reuse is rejected.
- Pagination cursors are HMAC-protected, so a client cannot forge a cursor into
  an arbitrary position.
- Credentials and DSNs are supplied by the deployment as secrets; logs carry a
  redacted DSN (host, port, database, user) and redacted query summaries, never
  values.

## 10. Design invariants

- **Determinism first.** Triage, scoring, correlation, adjudication and the
  citation gate are pure functions over explicit inputs. Models are used where
  judgement is genuinely needed, and their output is verified before it can
  affect a verdict.
- **No silent degradation.** A missing optional dependency produces an honest
  absence (an empty section, a degraded report) and a log entry; a missing
  required dependency fails at start-up or readiness.
- **Verified claims only.** A statement that cannot be grounded is downgraded,
  not softened.
- **Single authority per decision.** One adjudicator owns the verdict, one gate
  owns citation validity, one guard owns budgets. No component re-implements
  another's rule.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
