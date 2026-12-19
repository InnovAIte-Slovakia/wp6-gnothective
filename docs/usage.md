# Usage guide

gnothective ships as two executables:

- **`gnothective`** — the API server and web GUI by default, plus the operator
  subcommands described below.
- **`migrate`** — the schema migration tool.

This page documents the complete command-line surface, the REST and streaming
interfaces, and the web screens. How the pieces fit together is illustrated by
the pipeline diagram `gnothective-triage-investigation-pipeline.svg` in the
media directory of this documentation set.

## The API server

Run the binary without arguments to start the API server and the web GUI:

```bash
./bin/gnothective
```

The server listens on port 8080, logs structured JSON to standard output, and
shuts down gracefully on `SIGINT` or `SIGTERM`. Exit codes:

- `0` — graceful shutdown after a signal.
- `1` — configuration, telemetry, database, or shutdown failure. Startup
  failures are fail-fast: a binary that cannot honor its contract does not
  serve.

## Subcommands

| Subcommand | Purpose |
|---|---|
| `retention-run` | One-shot retention sweep driven by a scheduler. |
| `backfill-hypotheses` | One-shot backfill of hypothesis statuses from stored reports. |
| `replay-quality` | Deterministic offline replay of a frozen corpus with quality metrics. |
| `arbitrate` | Blind arbitration of a frozen corpus using a model. |
| `arbitrate-spot-check-record` | Record filled human spot-check verdicts into the database. |
| `post-deploy-check` | Verify a deployed instance against this binary's expectations. |

The default mode is the API server; an unknown first argument prints the usage
line to standard error and exits with `2`.

### retention-run

```text
gnothective retention-run
```

A single retention sweep for closed investigations: materialize evidence
excerpts, delete expired evidence and expired events in batches. No flags.
Settings come from `GNOT_RETENTION_DAYS`, `GNOT_EVENT_RETENTION_DAYS` and
`GNOT_RETENTION_BATCH`, and the database from `GNOT_DATABASE_URL`.

Exit codes: `0` success, `1` any failure (configuration, database, sweep).

### backfill-hypotheses

```text
gnothective backfill-hypotheses [--dry-run]
```

Rewrites hypothesis statuses from the persisted investigation reports. The one
supported flag:

| Flag | Default | Meaning |
|---|---|---|
| `--dry-run` | off | Print the planned changes without writing them. |

Exit codes: `0` success, `1` failure (including a rolled-back transaction),
`2` unknown argument.

### replay-quality

```text
gnothective replay-quality [--corpus DIR] [--baseline FILE] [--prev-cycle FILE] [--out DIR]
```

Deterministic replay of a frozen corpus. No model and no network are needed;
output is byte-stable. When `GNOT_DATABASE_URL` is set, recorded arbitration
results for the corpus digest are hydrated before the metrics are computed; an
absent row leaves the arbitration metrics in their honest awaiting state and
is not an error.

| Flag | Default | Meaning |
|---|---|---|
| `--corpus` | `testdata/replay_synthetic` | Corpus directory containing `manifest.json` and `corpus/`. |
| `--baseline` | empty | Baseline `metrics.json` for the delta report. |
| `--prev-cycle` | empty | Previous-cycle `metrics.json` for `cycle_report.md`. |
| `--out` | empty | Output directory for `metrics.json` (plus delta and cycle report when requested); empty prints the metrics table to standard output only. |

The default `--corpus` path is `testdata/replay_synthetic`, the synthetic
replay corpus that ships with the repository, so the bare command works from a
clean checkout. An explicit `--corpus` overrides the default.

Exit codes: `0` success, `1` replay or I/O failure, `2` bad argument.

Example: replay the synthetic corpus that ships with the repository:

```bash
go run ./cmd/gnothective replay-quality --corpus testdata/replay_synthetic
```

### arbitrate

```text
gnothective arbitrate --corpus DIR --out FILE [--scope proven|all] [--spot-check 0.2] [--spot-check-out FILE] [--limit N]
```

Blind arbitration of a frozen corpus: three separate questions per
investigation, asked without the producing statuses in view. This is an
offline operator tool with a live model — not a CI step.

| Flag | Default | Meaning |
|---|---|---|
| `--corpus` | `testdata/replay_synthetic` | Corpus directory containing `manifest.json` and `corpus/`. |
| `--out` | none — required | Output arbitration fixture JSON. Must not be inside `--corpus`. |
| `--scope` | `proven` | `proven` arbitrates the PROVEN investigations; `all` adds non-PROVEN ones. |
| `--spot-check` | `0.2` | Fraction of entries selected for deterministic human spot-check; `0` disables. |
| `--spot-check-out` | `<out dir>/spot_check.md` | Markdown template for the human review. Must not be inside `--corpus`. |
| `--limit` | `0` — all | Smoke mode: arbitrate only the first N entries in sorted order. |

The default `--corpus` path is `testdata/replay_synthetic`, the synthetic
replay corpus that ships with the repository; an explicit `--corpus` overrides
it. The arbitration is an offline operator tool and needs a live model.

Environment: `GNOT_ARBITER_MODEL` must be set explicitly to the arbitration
model — the subcommand fails with exit `1` when it is unset rather than
silently picking a default. `GNOT_LITELLM_KEY` provides the gateway key;
`GNOT_ARBITER_MAX_TOKENS`, `GNOT_ARBITER_REASONING_EFFORT` and
`GNOT_ARBITER_DEBUG` tune the request. When `GNOT_DATABASE_URL` is set, the
aggregate result is also recorded in the arbitration table; when it is absent,
the run writes the fixture and notes that database persistence was skipped.

Exit codes: `0` success, `1` model, corpus, or I/O failure, `2` bad argument.

### arbitrate-spot-check-record

```text
gnothective arbitrate-spot-check-record --arbitration-id ID --spot-check-dir DIR
```

Reads the filled `spot_check*.md` template produced by `arbitrate`, validates
every verdict (`pass` or `fail`), and records them against the arbitration row.

| Flag | Default | Meaning |
|---|---|---|
| `--arbitration-id` | none — required | Identifier of the arbitration row the verdicts belong to. |
| `--spot-check-dir` | none — required | Directory holding the filled spot-check markdown. |

Environment: `GNOT_DATABASE_URL` is mandatory here — there is no DSN flag, by
design, so credentials never appear in shell history or process listings. The
recording identity resolves from `GNOT_ACTOR`, then `USER`, then `unknown`.

Exit codes: `0` success, `1` parse, database, or missing-record failure, `2`
bad argument.

### post-deploy-check

```text
gnothective post-deploy-check [--base-url URL] [--expected-sha SHA] [--timeout D] [--wait D] [--poll D]
```

Verifies the deployed instance with four checks:

1. **Build identity** — the `build_sha` reported by `/healthz` equals
   `--expected-sha` (default: the SHA this binary was built with). A stale
   image fails; there is no silent pass.
2. **Schema version** — the `schema_version` reported by `/healthz` equals the
   highest migration embedded in this binary.
3. **Behaviour** — the two most recent investigations with persisted hypotheses
   are not entirely `UNRESOLVED`.
4. **Report persistence** — the `report_persistence` dependency in the
   `/healthz` aggregate reports `ok`.

| Flag | Default | Meaning |
|---|---|---|
| `--base-url` | `http://localhost:8080` | Base URL of the running service. |
| `--expected-sha` | the build SHA of this binary | Expected build SHA; a short prefix of seven or more characters is accepted. |
| `--timeout` | `10s` | Cap for a single `/healthz` read. |
| `--wait` | `0` | `0` evaluates the two newest investigations immediately; a positive duration first waits up to that long for two new investigations. |
| `--poll` | `15s` | Poll interval while `--wait` is active. |

Environment: `GNOT_DATABASE_URL` supplies the database for check 3; without a
reachable database that check fails loudly.

Exit codes: `0` all checks passed, `1` a check failed or a read failed, `2`
bad argument.

## The migrate tool

```text
migrate [--dsn DSN] [up|down|version|latest]
```

| Flag | Default | Meaning |
|---|---|---|
| `--dsn` | `GNOT_MIGRATION_DATABASE_URL`, then `GNOT_DATABASE_URL` | Database connection string. |

Commands:

- `up` (the default) — apply all pending migrations; idempotent.
- `down` — revert the schema to version zero; idempotent.
- `version` — print the recorded schema version, the latest embedded version
  and the dirty flag; a dirty schema is an error.
- `latest` — print the highest migration embedded in the binary; no database
  contact.

`make migrate-up` and `make migrate-down` are convenience wrappers around
`go run ./cmd/migrate up` and `go run ./cmd/migrate down`.

Exit codes: `0` success, `1` any error (unreachable database, refused pooler
DSN, dirty schema, unknown command).

## REST API

The HTTP API lives under `/api/v1`. The interactive reference is served at
`/docs` and the OpenAPI document at `/openapi.json`.

### Authentication and roles

Every `/api/v1` route is authenticated with an OpenID Connect bearer token
unless the deployment runs the service without an issuer — the binary always
configures an issuer, so authentication is effectively always on. Roles:

- **viewer** — read routes.
- **editor** — mutations that act on investigations, problems, flows, the
  review queue and configuration sections.
- **admin** — runtime and maintenance controls, dead letters, usage reports.

Unauthenticated requests answer `401` with an RFC 9457 `application/problem+json`
body and a `WWW-Authenticate` challenge; requests with an insufficient role
answer `403`. Authenticated mutations may carry an optional `Idempotency-Key`
header; a repeated key inside the deduplication window returns the original
outcome instead of acting twice.

### Read routes

| Route | Returns |
|---|---|
| `GET /api/v1/meta` | Service self-description. |
| `GET /api/v1/flows` and `GET /api/v1/flows/{name}` | Flow inventory and one flow profile. |
| `GET /api/v1/anomalies` and `GET /api/v1/anomalies/{id}` | Anomaly list and detail. |
| `GET /api/v1/problems`, `GET /api/v1/problems/{id}`, `GET /api/v1/problems/{id}/occurrences` | Problem clusters, detail and occurrence timeline. |
| `GET /api/v1/investigations` and `GET /api/v1/investigations/{id}` | Investigation list and detail. |
| `GET /api/v1/investigations/{id}/report` | Finished report, JSON by default. |
| `GET /api/v1/investigations/{id}/stream` | Server-sent event stream of investigation progress. |
| `GET /api/v1/acknowledgements` | Active acknowledgements. |
| `GET /api/v1/stats` | Aggregate counters. |
| `GET /api/v1/review-queue` | Disputed and valuable findings awaiting review. |
| `GET /api/v1/quality/arbitration` | State of the last arbitration run. |
| `GET /api/v1/config/{section}` and `GET /api/v1/config/mute-rules` | Current configuration sections and mute rules. |
| `GET /api/v1/admin/audit`, `GET /api/v1/admin/dead-letters`, `GET /api/v1/admin/runtime`, `GET /api/v1/admin/usage` | Audit journal, dead-letter queue, runtime slider and token usage. |

### Mutation routes

| Route | Role | Effect |
|---|---|---|
| `POST /api/v1/flows/{name}/acknowledge` and `POST /api/v1/flows/{name}/rearm` | editor | Mute a flow for a bounded period, or re-arm it immediately. |
| `POST /api/v1/problems/{id}/acknowledge` and `DELETE /api/v1/acknowledgements/{id}` | editor | Acknowledge a problem, or end an acknowledgement early. |
| `POST /api/v1/problems/{id}/investigate` and `POST /api/v1/investigations/{id}/cancel` | editor | Start or cancel an investigation. |
| `POST /api/v1/investigations/{id}/feedback` | editor | Record operator feedback on a finished investigation. |
| `POST /api/v1/clusters/{id}/split` | editor | Split a problem cluster. |
| `POST /api/v1/review-queue/{id}/confirm`, `.../downgrade`, `.../reinvestigate`, `.../close` | editor | Resolve a review-queue item. |
| `PUT /api/v1/config/{section}`, `POST /api/v1/config/mute-rules`, `DELETE /api/v1/config/mute-rules/{id}` | editor | Edit configuration sections and mute rules. |
| `POST /api/v1/quality/arbitration/run` | editor | Trigger an arbitration run; `409` while another run is active, `503` when no corpus is configured. |
| `PUT /api/v1/admin/runtime`, `POST /api/v1/admin/maintenance`, `POST /api/v1/admin/reprocess`, `POST /api/v1/admin/dead-letters/{id}/requeue` | admin | Adjust the live concurrency slider, toggle maintenance, replay a log window, requeue a dead letter. |

### Pagination with signed cursors

List routes use cursor pagination. `limit` accepts an integer from 1 to 200
(default 50). The response carries `next_cursor`; pass it back verbatim as the
`cursor` query parameter to fetch the next page.

The cursor is opaque: a base64url token signed with HMAC-SHA256 under
`GNOT_CURSOR_HMAC_KEY`. It binds the filter, the sort order and the position,
so a cursor presented with different filters is rejected with `400` and a hint
to restart from the first page — never silently mixed. A tampered or malformed
cursor is also `400`. When the signing key is unset, cursor routes answer
`500`: the service refuses to paginate without signing rather than hand out
mutable cursors.

### Conditional requests

Every read route returns a strong `ETag`. Send it back in `If-None-Match` and
an unchanged resource answers `304` with an empty body and the same `ETag`.
Polling with conditional requests is the canonical way to wait for an
investigation verdict.

### Reports

`GET /api/v1/investigations/{id}/report` returns JSON by default. Send
`Accept: text/markdown` for the rendered report; an `Accept` header that
matches neither form is rejected with `406`.

### Investigation event stream

`GET /api/v1/investigations/{id}/stream` is a server-sent events stream. It
replays history first and then tails live updates; `Last-Event-ID` (set
automatically by `EventSource` on reconnect) takes precedence over the
`after_event` query parameter. Frames follow the standard `event:` / `data:`
shape. The stream currently emits `phase`, `done` and `error`; further event
types are reserved. A heartbeat comment is sent every 15 seconds and one
connection lives at most 45 minutes.

Opening the stream requires a one-time `stream_ticket` query parameter minted
by the web GUI for the signed-in subject. The ticket is bound to one
investigation and one subject, is single-use, and lives 45 minutes: a missing
ticket answers `401`, a used, expired or cross-bound ticket answers `410`.
Programmatic consumers that do not have a ticket use conditional polling on
`GET /api/v1/investigations/{id}` instead — that is the canonical wait path.

## Web GUI

Sign in through the configured OpenID Connect provider; the session is held in
an httpOnly cookie. The screens:

| Screen | Path | Purpose |
|---|---|---|
| Dashboard | `/` | KPI strip, status band, current problems and running investigations. |
| Wall display | `/?wall=1` | Full-screen NOC view over the same data: KPI strip, verdicts, P1 sources, running investigations and the "waiting for you" list; refreshes quietly every 15 seconds and has no forms. |
| Problems | `/problems` | Filterable problem list; drill-down at `/problems/{id}`. |
| Investigation detail | `/investigations/{id}` | Report, hypotheses, evidence and a live event log over the stream above; actions to cancel and to send feedback. |
| Review queue | `/review-queue` | Disputed PROVEN verdicts and valuable findings with the confirm, downgrade, reinvestigate and close actions. |
| Operator page | `/sprava` | Consolidated configuration, calibration and administration sections. The legacy paths `/config`, `/admin` and `/quality` redirect here. |
| API access guide | `/api-access` | Step-by-step token acquisition through the identity provider with a copy-ready request example; hidden when no issuer is mounted. |
| Login and logout | `/login`, `/logout` | OIDC authorization-code flow with PKCE. |

The GUI is server-rendered with vendored htmx for partial updates; every
mutating GUI action posts to a GUI route outside `/api/v1`.

Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
