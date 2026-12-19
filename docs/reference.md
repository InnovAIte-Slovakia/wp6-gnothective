# gnothective — Module, HTTP API, Metrics and Data Model Register

This page is the lookup register for the service: every Go package, every
documented HTTP path, the error contract, the business metrics and the database
entities. It is generated from and checked against the source tree — a package
listed here exists, and a path listed here is served.

Module: a single Go module on the Go 1.26 toolchain. Router: chi v5 on
`net/http`. Database: PostgreSQL through pgx v5 with golang-migrate v4 reading
embedded migrations. Telemetry: OpenTelemetry SDK 1.47 with OTLP HTTP export
and a Prometheus exporter.

- [Architecture and core mechanics](architecture.md)
- Component notes: [`internal/core/triage`](../internal/core/triage/README.md),
  [`internal/store`](../internal/store/README.md),
  [`internal/telemetry`](../internal/telemetry/README.md)

## 1. Go package register

Every non-test package under `internal/`, `cmd/`, `web/` and `ci/`.

### Core (`internal/core`)

| Package | Role |
|---|---|
| `internal/core/agentloop` | Tool-using investigation loop: protocol envelope, model fallback and escalation, budgets integration, sub-agents, quorum verifier, citation repair, closure repair, adjudication |
| `internal/core/anchorextract` | Shared extraction of stable entity anchors (hosts, IPs, services, Kubernetes objects) from free text |
| `internal/core/citation` | Deterministic citation gate: claim checks, numeric grounding, quote support, statement grounding, absence overrides, repair hints |
| `internal/core/config` | Environment-driven service configuration and validation |
| `internal/core/deps` | Dependency registry and health ping: state model (`ok`, `degraded`, `down`) consumed by health and GUI surfaces |
| `internal/core/domain` | Core entities, value types, severity and state vocabularies, report and notification payload types |
| `internal/core/httpfetch` | Shared HTTP response-body helpers used by ingest adapters and tool clients |
| `internal/core/ingest` | Anomaly sources and adapters: event stream, log pull, traces, dependency probes, normalization and robust parsing |
| `internal/core/investigate` | Investigation state machine, scheduling manager, concurrency semaphore, budget guard, stall classification, dead-letter handling |
| `internal/core/mcp` | REST bridge to the model gateway's MCP tool surface |
| `internal/core/modelconfig` | Per-role model chains (primary plus fallbacks), publication matrix and generation settings |
| `internal/core/notify` | Notification rules engine, authority matrix, tier state and dispatcher seam |
| `internal/core/reportgen` | Report assembly and rendering helpers |
| `internal/core/textutil` | Deterministic text helpers: truncation, rune-safe slicing, normalization |
| `internal/core/tools` | Registry of read-only investigation tool metadata and handlers |
| `internal/core/triage` | Deterministic L1–L5 triage: routing, fingerprints, correlation, prioritization, lifecycle, capacity supervision |

### Persistence, transport, telemetry, test support

| Package | Role |
|---|---|
| `internal/store` | PostgreSQL persistence: pgx pool, repository pattern, embedded migrations, lifecycle mapping |
| `internal/api` | HTTP transport: chi router, REST `/api/v1`, SSE, HTMX GUI, probes, OpenAPI document, auth and RBAC, rate limiting, idempotency |
| `internal/telemetry` | Telemetry contract: identity attributes, logging profiles, span naming, query redaction, metric names, propagation |
| `internal/qualityreplay` | Blind arbitration over a frozen quality corpus: replay, comparison and arbitration reports |
| `internal/testutil/golden` | Golden-dataset loader shared by replay and quality tests |

### Commands

| Package | Role |
|---|---|
| `cmd/gnothective` | Composition root: configuration, datastores, workers, HTTP server, lifecycle and graceful shutdown |
| `cmd/migrate` | Migration CLI: `version`, `latest`, `up`, `down`, `force` |

### Presentation (`web`)

| Package | Role |
|---|---|
| `web` | Embedded presentation: `html/template` skeletons and vendored static assets (HTMX 2.0.11, SSE extension, `app.css`, `app.js`); no Node build |

### CI tooling (`ci`)

| Package | Role |
|---|---|
| `ci/enuibaseline` | Freezes user-visible English UI strings and fails when a translated string regresses |
| `ci/invariants` | Deterministic complexity ratchet against a committed baseline |
| `ci/openapi-validate` | OpenAPI document validator and HTTP probe, compiled under the `openapi` build tag |

### Other Go packages

| Package | Role |
|---|---|
| `dashboards` | Grafana dashboard definitions kept as code and embedded for export |
| `tools/sbomgen` | CycloneDX software bill-of-materials generator |
| `tests/docs` | Documentation consistency gates, including a repository-local mirror of the escrow sanitization scan owned by the internal export tooling (`innovaite-escrow-tools`) |

## 2. HTTP API register

### 2.1 Documented `/api/v1` paths

All 41 paths of the OpenAPI document served at `/openapi.json`. Access levels:
**P** public (layer 0, no role guard), **V** viewer, **E** editor, **A** admin.
Reads are rate-limited and role-guarded; mutations pass through
authentication, rate limiting, optional idempotency and audit.

| Method | Path | Access | Purpose |
|---|---|---|---|
| GET | `/api/v1/meta` | P | Machine-readable self-description: name, version, capabilities, roles, contract links |
| GET | `/api/v1/anomalies` | V | Anomaly (cluster) list with filters and cursor pagination |
| GET | `/api/v1/anomalies/{id}` | V | Anomaly detail with member problems |
| GET | `/api/v1/problems` | V | Problem list with filters, sorting and cursor pagination |
| GET | `/api/v1/problems/{id}` | V | Problem detail |
| GET | `/api/v1/problems/{id}/occurrences` | V | Occurrence timeline of one problem |
| GET | `/api/v1/investigations` | V | Investigation list |
| GET | `/api/v1/investigations/{id}` | V | Investigation detail with hypotheses and evidence references |
| GET | `/api/v1/investigations/{id}/report` | V | Stored investigation report |
| GET | `/api/v1/investigations/{id}/stream` | V | Server-Sent Events progress stream (ticket-authenticated) |
| GET | `/api/v1/flows` | V | Flow inventory (state-tracked condition flows) |
| GET | `/api/v1/flows/{name}` | V | Flow detail |
| POST | `/api/v1/flows/{name}/acknowledge` | E | Mute a noisy flow for a TTL window |
| POST | `/api/v1/flows/{name}/rearm` | E | Re-arm a muted flow immediately |
| GET | `/api/v1/acknowledgements` | V | Acknowledgement list |
| GET | `/api/v1/stats` | V | Aggregate counters for the dashboard |
| POST | `/api/v1/investigations/{id}/feedback` | E | Attach reviewer feedback to an investigation |
| POST | `/api/v1/problems/{id}/investigate` | E | Start an investigation for a problem |
| POST | `/api/v1/investigations/{id}/cancel` | E | Cancel a running investigation |
| POST | `/api/v1/problems/{id}/acknowledge` | E | Acknowledge a problem for a TTL window |
| DELETE | `/api/v1/acknowledgements/{id}` | E | Remove an acknowledgement |
| POST | `/api/v1/clusters/{id}/split` | E | Move member problems out of a cluster into a new or existing cluster |
| GET | `/api/v1/config/triage` | E | Triage configuration section |
| PUT | `/api/v1/config/triage` | E | Update the triage configuration section |
| GET | `/api/v1/config/models` | E | Model chain configuration section |
| PUT | `/api/v1/config/models` | E | Update the model chain configuration section |
| GET | `/api/v1/config/notifications` | E | Notification configuration section |
| PUT | `/api/v1/config/notifications` | E | Update the notification configuration section |
| GET | `/api/v1/config/mute-rules` | E | Mute rule list |
| POST | `/api/v1/config/mute-rules` | E | Create a mute rule (permanent rules require admin) |
| DELETE | `/api/v1/config/mute-rules/{id}` | E | Delete a mute rule |
| GET | `/api/v1/admin/runtime` | A | Runtime profile: concurrency slider and effective settings |
| PUT | `/api/v1/admin/runtime` | A | Change the runtime profile |
| POST | `/api/v1/admin/reprocess` | A | Replay a time window through triage |
| POST | `/api/v1/admin/maintenance` | A | Toggle maintenance mode |
| GET | `/api/v1/admin/usage` | A | Model usage and cost breakdown |
| GET | `/api/v1/admin/audit` | A | Mutation audit log |
| GET | `/api/v1/admin/dead-letters` | A | Dead-letter queue overview |
| POST | `/api/v1/admin/dead-letters/{id}/requeue` | A | Requeue a dead-lettered investigation |
| GET | `/api/v1/review-queue` | V | Review queue of valuable or disputed findings |
| POST | `/api/v1/review-queue/{id}/confirm` | E | Confirm a finding (two-step for `PROVEN`) |
| POST | `/api/v1/review-queue/{id}/downgrade` | E | Downgrade a finding |
| POST | `/api/v1/review-queue/{id}/reinvestigate` | E | Reopen the investigation |
| POST | `/api/v1/review-queue/{id}/close` | E | Close the item as a finding |
| GET | `/api/v1/quality/arbitration` | V | Latest quality-arbitration run |
| POST | `/api/v1/quality/arbitration/run` | E | Trigger a quality-arbitration run |

The configuration section paths are served by one parametrised registration
(`/api/v1/config/{section}` for GET and PUT) and documented in the OpenAPI
document as the three concrete sections above.

### 2.2 Unauthenticated probes and documents

| Method | Path | Mount | Purpose |
|---|---|---|---|
| GET | `/healthz` | always | Liveness with build identity and dependency state |
| GET | `/readyz` | always | Readiness; `503` when a blocking dependency is down |
| GET | `/version` | always | Build version |
| GET | `/openapi.json` | always | OpenAPI 3.1 document |
| GET | `/docs` | always | Swagger UI over vendored assets |
| GET | `/metrics` | when a metrics handler is wired | Prometheus exposition |

`/metrics` is intentionally not registered when no handler is supplied: the
service prefers a real `404` over a placeholder that looks like an exporter.

### 2.3 HTMX GUI routes

The GUI is served from the same binary, outside `/api/v1`.

| Kind | Routes |
|---|---|
| Views | `/` (dashboard), `/problems`, `/problems/{id}`, `/investigations/{id}`, `/review-queue`, `/sprava` (administration hub), `/config` and `/admin` (redirects into the hub), `/quality` (redirect), `/api-access` |
| Partials | `/partials/nav-health`, `/partials/dashboard-kpi`, `/partials/problems`, `/partials/mute-rules-table`, `/partials/config-sections`, `/partials/admin-runtime`, `/partials/admin-maintenance` |
| Streaming | `/investigations/{id}/stream` (session-authenticated SSE) |
| Evidence excerpts | `/investigations/{id}/evidence/{evidence_id}`, `/review-queue/{id}/evidence/{evidence_id}` |
| Session | `/login`, `/gui/callback`, `/logout` (GET and POST) |
| Editor actions | `POST /problems/{id}/investigate`, `POST /investigations/{id}/cancel`, `POST /problems/{id}/acknowledge`, `POST /investigations/{id}/feedback`, `POST /config/{section}`, `POST /config/mute-rules`, `POST /config/mute-rules/{id}/delete`, `POST /review-queue/{id}/decide`, `POST /review-queue/{id}/undo`, `POST /review-queue/{id}/claim`, `POST /theme` |
| Admin actions | `POST /admin/runtime`, `POST /admin/maintenance`, `POST /admin/reprocess`, `POST /admin/dead-letters/{id}/requeue` |
| Quality | `POST /quality/arbitration/run` |
| Assets | `/static/*` (embedded files, no CDN) |

### 2.4 Wall display

The dashboard supports a wall-display mode selected with the `?wall=1` query
parameter: a chrome-free layout with large KPI and status band elements that
refreshes silently every 15 seconds through HTMX. It has no forms and no
mutating requests.

## 3. Error contract (RFC 9457)

Every REST error is `application/problem+json` with the standard members plus
two documented extensions:

| Member | Type | Meaning |
|---|---|---|
| `type` | string | Stable error-class identifier. Always `about:blank` today: the class is carried by status and title, not by a documentation URL |
| `title` | string | Short, machine-stable summary |
| `status` | integer | HTTP status repeated in the body |
| `detail` | string | Human-readable explanation, omitted for some classes |
| `errors` | array | gnothective extension, present on `400` and `422`: per-field `{field, hint}` so a client can correct itself |
| `required_role` | string | gnothective extension, present on `403`: the canonical role the caller lacks (`viewer`, `editor`, `admin`) |

Status classes in use, with representative titles from the handlers:

| Status | Class | Representative titles |
|---|---|---|
| `400` | Malformed request | `invalid body`, `invalid cursor`, `invalid window`, `invalid limit`, `invalid sort`, `invalid id`, `invalid state`, `invalid note`, `invalid from` / `invalid to`, `invalid model`, `invalid scope` |
| `401` | Unauthenticated | `missing stream ticket` |
| `403` | Forbidden | `permanent mute requires admin` (with `required_role`) |
| `404` | Not found | `problem not found`, `investigation not found`, `anomaly not found`, `flow not found`, `acknowledgement not found`, `mute rule not found`, `review item not found`, `config section not found`, `arbitration run not found`, `quality arbitration unavailable` |
| `406` | Not acceptable | `unsupported Accept` |
| `409` | State conflict | `problem muted`, `investigation not terminal`, `investigation terminal`, `idempotency key conflict`, `config conflict`, `acknowledgement inactive`, `review already resolved`, `review already claimed`, `undo not allowed`, `maintenance active`, `arbitration already running`, `dead letter cannot be requeued` |
| `410` | Gone | `stream ticket invalid` |
| `413` | Body too large | `request body too large` |
| `422` | Semantically invalid | `ttl too long`, `ttl invalid`, `rating invalid`, `body too large`, `window too large`, `invalid max_concurrent`, `two-step confirmation required` |
| `429` | Rate limited | `investigation in progress` |
| `500` | Server error | `internal error`, `acknowledgement failed`, `server misconfiguration`, `streaming unsupported` |
| `502` | Upstream failure | `token exchange failed`, `token verification failed`, `nonce mismatch` |
| `503` | Dependency unavailable | `audit store unavailable`, `acknowledgement store unavailable`, `idempotency store unavailable`, `quality corpus unavailable` |

## 4. Prometheus metrics register

Business metrics carry the `gnothective_` prefix (the service namespace).
Durations are histograms in seconds, counters are monotonic and end in
`_total`, and labels are bounded to enumerated vocabularies — never to
investigation, cluster or evidence identifiers.

The register is curated, not exhaustive: it lists 41 entries — 38 of the 63
business metric names the code defines, plus the three framework
instrumentation families. The complete instrumented business set is the
`businessMetricNames` contract in `internal/telemetry/metrics.go`; a name that
is absent from this table is still instrumented and still carries the identity
attributes.


| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `gnothective_investigation_duration_seconds` | histogram | — | Per-attempt investigation duration |
| `gnothective_inv_e2e_duration_seconds` | histogram | — | End-to-end investigation duration |
| `gnothective_investigations_total` | counter | — | Investigations started |
| `gnothective_investigations_failed_total` | counter | — | Investigations failed |
| `gnothective_investigations_stalled` | gauge | — | Non-terminal investigations older than 24 hours |
| `gnothective_verifier_verdicts_total` | counter | `verdict` ∈ {approved, rejected, degraded} | Quorum verifier decisions |
| `gnothective_verifier_feed_truncated_total` | counter | `reason` | Verifier evidence feed cut by the excerpt budget |
| `gnothective_llm_fallback_total` | counter | `from`, `to`, `reason` | Model fallback escalations |
| `gnothective_llm_empty_output_total` | counter | `model`, `role`, `class` | Empty completions by class |
| `gnothective_tool_errors_total` | counter | `tool` | Tool call errors |
| `gnothective_tool_empty_results_total` | counter | `tool` | Successful but empty tool results |
| `gnothective_protocol_parse_failed_total` | counter | `model`, `role`, `class` | Model output rejected by the action protocol |
| `gnothective_protocol_xml_converted_total` | counter | `model`, `role` | XML envelopes converted to the canonical protocol |
| `gnothective_protocol_dsml_converted_total` | counter | `model`, `role` | DSML envelopes converted to the canonical protocol |
| `gnothective_protocol_didactic_repair_success_total` | counter | — | Repair turn after an unknown action produced a valid envelope |
| `gnothective_closure_repair_rounds_total` | counter | — | Closure repair rounds sent before `final_report` |
| `gnothective_closure_repair_success_total` | counter | — | Closure repair rounds that removed all undecided rivals |
| `gnothective_hypotheses_undecided_at_final_total` | counter | — | Undecided hypotheses in accepted reports |
| `gnothective_statement_grounding_skipped_total` | counter | `reason` | Claims whose grounding was skipped |
| `gnothective_citation_quote_support_flags_total` | counter | `kind` | Quote-support flags on passing claims |
| `gnothective_absence_unflagged_total` | counter | — | Absence claims without an explicit flag |
| `gnothective_fastpath_ttfa_seconds` | histogram | — | Time to first answer on the fast path |
| `gnothective_ingest_events_total` | counter | `source` | New events inserted |
| `gnothective_ingest_duplicates_total` | counter | `source` | Duplicate events discarded |
| `gnothective_ingest_truncated_lines_total` | counter | — | Ingest lines truncated at the parser cap |
| `gnothective_ingest_lag_seconds` | gauge | `source` | Ingest lag per source |
| `gnothective_funnel_l1_routed_total` | counter | — | Events routed into full triage |
| `gnothective_funnel_l1_condition_total` | counter | — | Events routed into state tracking |
| `gnothective_funnel_l1_blacklist_total` | counter | — | Events routed into the blacklist |
| `gnothective_funnel_l3_merged_total` | counter | — | New L3 cluster merges |
| `gnothective_funnel_l4_bands_total` | counter | `band` ∈ {P1, P2, P3, P4} | Problems assigned per priority band |
| `gnothective_flow_ack_events_total` | counter | `flow` | Events counted while their flow is muted |
| `gnothective_trigger_suppressed_total` | counter | — | Redundant investigation triggers suppressed |
| `gnothective_agent_slots_busy` | gauge | — | Investigation worker slots in use |
| `gnothective_queue_depth` | gauge | — | Investigation queue depth |
| `gnothective_outbox_depth` | gauge | — | Notification outbox backlog |
| `gnothective_notification_dead_letter_total` | counter | — | Notifications written to the dead-letter queue |
| `gnothective_deps_state` | gauge | `dep`, `state` | Dependency health per provider |
| `http_server_request_duration_seconds` | histogram | route template, method, status | HTTP server latency |
| `db_client_operation_duration_seconds` | histogram | operation | Database client latency |
| `gen_ai_client_token_usage_total` | counter | model, direction | Model token consumption |


The legacy `gnot_` prefix is rejected by the metric-name constructors; new
business metrics can only be created under `gnothective_`.

## 5. Data model

The schema is applied from 45 embedded migrations under
`internal/store/migrations`, each with an `.up.sql` and a `.down.sql` file.
The migration bookkeeping table is named `gnothective_schema_migrations`, so it
cannot collide with other applications in a shared cluster.

Conventions:

- `id uuid` primary keys, UUIDv7 generated by the application (`store.NewID`),
  so migrations run on any supported PostgreSQL without database-side UUID
  functions,
- `timestamptz` for time, carried as RFC 3339 UTC on the wire and as
  `pgtype.Timestamptz` in Go,
- enumerations as `text` plus `CHECK` constraints, never PostgreSQL enum types,
- document fields as `jsonb` (`NOT NULL DEFAULT '{}'`, arrays `'[]'`), left
  undecoded by the store layer.

### Main tables

| Area | Tables |
|---|---|
| Events and inventory | `orbit_event`, `orbit_env_snapshot`, `ingest_source` |
| Problems | `problem_instance`, `problem_cluster`, `problem_cluster_member` |
| Investigations | `investigation`, `investigation_event`, `investigation_memory`, `evidence`, `hypothesis`, `report` |
| Review and quality | `investigation_feedback`, `review_queue`, `correction_memory`, `arbitration` |
| Governance | `acknowledgement`, `known_pattern`, `mute_rule`, `service_config`, `audit_log`, `idempotency_key` |
| Notifications | `notification_rule`, `notification_sent`, `notification_outbox`, `notification_tier_state`, `dead_letter` |

Repository contracts that callers rely on: a missing row is always a typed
not-found error; deduplicating inserts report a successful no-op; event,
investigation-event and audit tables are append-only; ingest watermarks only
advance; and state changes validate the state vocabulary before touching SQL.

## 6. Component READMEs

- [`internal/core/triage/README.md`](../internal/core/triage/README.md) — the deterministic funnel, correlation rules, lifecycle and capacity supervision
- [`internal/store/README.md`](../internal/store/README.md) — DSNs, migrations, repositories and schema conventions
- [`internal/telemetry/README.md`](../internal/telemetry/README.md) — identity attributes, log profiles, span conventions, redaction and the metric contract

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
