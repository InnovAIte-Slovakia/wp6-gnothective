# Operations

Day-two operations for a gnothective deployment: installation and upgrades,
database migrations, the retention sweep, notification outbox and dead-letter
handling, health probes, post-deploy verification and troubleshooting.

This page is the customer-facing operations guide. It replaces the internal
runbook, which is not part of the software escrow export.

## Prerequisites

| Component | Version / shape |
|---|---|
| Kubernetes | 1.28 or newer |
| Helm | 3.12 or newer |
| PostgreSQL | 16 recommended; the migration set is versioned and forward-only |
| OIDC identity provider | Any provider that publishes a JWKS endpoint (Keycloak compatible claim layout) |
| SMTP relay | Plain relay without AUTH; used for notifications only |
| Istio | Optional — only when `istio.virtualService.enabled` is set |
| Cilium CRDs | Optional — only when `ciliumNetworkPolicy.enabled` is set |
| SealedSecrets controller | Optional — only when `sealedSecrets.enabled` is set |

The service runs as one stateless Deployment with one replica and a
concurrency limit of two investigations. There is no horizontal autoscaler in
this version.

## Install

The Helm chart lives in `helm/gnothective`. Its `values.yaml` holds
customer-neutral defaults; every deployment-specific value (image registry,
hostnames, endpoint URLs, the CA bundle, egress allowlists) belongs to an
environment overlay file that you own.

```bash
helm template gnothective ./helm/gnothective
```

Rendering first is a safe check: it contacts no cluster and must succeed with
the shipped defaults.

Create the namespace, apply the Secrets (next section), then install:

```bash
helm upgrade --install gnothective ./helm/gnothective \
  --namespace gnothective --create-namespace \
  -f ./values.yaml
```

`-f` values merge over the chart defaults; the last file wins. Keep one overlay
per environment and never edit the chart's own `values.yaml` for a single
deployment. The full values reference (image, exposure, policy, TLS trust,
Secrets, resources, probes) is in `helm/gnothective/README.md`.

### Values you will normally set

```yaml
image:
  registry: "registry.example.com"
  repository: "gnothective"
  tag: "v0.1.0"

istio:
  virtualService:
    enabled: true
    host: "gnothective.example.com"

configMap:
  data:
    GNOT_OIDC_ISSUER: "https://identity.example.com/realms/main"
    LITELLM_BASE_URL: "https://llm-gateway.example.com"
    LOKI_BASE_URL: "https://loki.example.com"
    PROM_BASE_URL: "https://prometheus.example.com"
    TEMPO_BASE_URL: "https://tempo.example.com"
    OTEL_EXPORTER_OTLP_ENDPOINT: "http://otel-collector.observability.example.com:4318"
    ZABBIX_BASE_URL: "https://monitoring.example.com"
    GNOT_DEPLOY_ENV: "prod"
```

The example values are RFC 2606 documentation names; replace them with your
own endpoints. `GNOT_DEPLOY_ENV` must be exactly one of `dev`, `staging`,
`prod`, `local-dev`.

## Secrets

The chart references Secrets by name and never stores a value. Default names
keep the historical `gnothective-*` scheme; change `secrets.*.existingSecret`
in your overlay if your platform uses different names.

| Secret | Key | Purpose |
|---|---|---|
| `gnothective-db` | `database-url` | Runtime PostgreSQL DSN (pooler endpoint) |
| `gnothective-db` | `migration-database-url` | Optional direct (non-pooler) DSN for DDL; falls back to the runtime DSN |
| `gnothective-litellm-key` | `litellm-key` | LLM gateway API key |
| `gnothective-orbit-db` | `dsn` | Optional dependency-database DSN |
| `gnothective-smtp` | `host`, `port`, `from` | SMTP relay endpoint and sender address |
| `gnothective-zabbix` | `api-key` | Monitoring API token (primary) |
| `gnothective-zabbix` | `user`, `password` | Monitoring credentials (fallback when no token is used) |
| `gnothective-cursor-hmac` | `cursor-hmac-key` | HMAC key for pagination cursors; 64 hex characters (32 bytes). When absent, cursor endpoints answer 500 |

Two provisioning routes:

1. SealedSecrets (default `sealedSecrets.enabled: true`): the chart renders
   SealedSecret resources whose encrypted payload you produce offline with
   `kubeseal` against the cluster certificate. The values committed to
   `values.yaml` are placeholders, never secrets. Disable this on clusters
   without the SealedSecrets controller — a custom resource without its CRD
   breaks the whole sync.
2. Plain Secrets created out of band (`sealedSecrets.enabled: false`):

```bash
kubectl -n gnothective create secret generic gnothective-db \
  --from-file=database-url=./secrets/database-url

kubectl -n gnothective create secret generic gnothective-litellm-key \
  --from-file=litellm-key=./secrets/litellm-key
```

The Deployment mounts no service account token and the pod does not call the
Kubernetes API.

## Database migrations

Migrations are embedded in the binary and applied by a separate CLI
(`cmd/migrate`). The DSN ladder is: `--dsn` flag, then
`GNOT_MIGRATION_DATABASE_URL`, then `GNOT_DATABASE_URL`.

DDL must go to the primary, not through a connection pooler. The tool refuses
a pooled endpoint unless `GNOT_MIGRATE_ALLOW_POOLER` is set explicitly.

```bash
go run ./cmd/migrate version
go run ./cmd/migrate up
```

`version` prints the current and the latest available migration and fails when
the schema is in a dirty state (an unfinished migration that needs manual
correction). `up` is idempotent: running it at the latest version is a no-op.

A boot guard compares the schema version with the newest migration embedded in
the running binary. When the schema is behind, the process refuses to serve
unless `GNOT_MIGRATE_ON_BOOT` is `true` (default `false`). In production,
prefer running the migration job before rolling out the new image and leaving
the boot guard strict.

## Retention sweep

Retention is a standalone CronJob, not part of the Helm chart. Its reference
manifests live in `deploy/gnot-retention/`; apply them after adjusting the
image reference to your registry.

```bash
kubectl apply -f deploy/gnot-retention/
```

Contract of the shipped manifest:

| Field | Value |
|---|---|
| Schedule | `17 3 * * *`, time zone `UTC` (neutral default, no DST) |
| Concurrency | `Forbid` — daily retention is sequential |
| Job history | 3 successful, 3 failed |
| Retry | `backoffLimit: 2`, pod `restartPolicy: Never` |
| Command | `/gnothective retention-run` |
| Network | default-deny ingress; egress limited to DNS and PostgreSQL 5432 |

Runtime parameters are environment variables on the container:

| Variable | Shipped value | Meaning |
|---|---|---|
| `GNOT_RETENTION_DAYS` | `90` | Retention window for investigation evidence |
| `GNOT_EVENT_RETENTION_DAYS` | `30` | Retention window for events |
| `GNOT_RETENTION_BATCH` | `500` | Rows per delete batch |

The sweep deletes in batches and is idempotent; a failed run leaves older rows
in place and is retried as a new Job. It needs no LLM access, no outbound
webhooks and no read access to Loki.

## Notification outbox and dead letters

Notifications are not sent inline. Every message is first written to the
`notification_outbox` table and drained by a background worker. The state
machine is `pending` → `delivered`, or `pending` → `failed`, or
`pending` → `dead_letter` when the attempt ceiling is reached. A dead-letter
row keeps the plan, the last error and the attempt count; it is never deleted
automatically.

| Setting | Purpose |
|---|---|
| `GNOT_NOTIFY_OUTBOX_POLL` | Drain poll interval |
| `GNOT_NOTIFY_OUTBOX_BATCH_LIMIT` | Rows claimed per drain pass |
| `GNOT_NOTIFY_OUTBOX_LEASE` | Lease applied to a claimed row |
| `GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS` | Attempt ceiling before a row becomes a dead letter |

Observable signals:

- `gnothective_outbox_depth` — number of pending rows (also reported as
  `outbox_depth` in the `/healthz` body).
- `gnothective_notification_dead_letter_total` — incremented exactly once per
  transition into the dead-letter state.
- `/healthz` fields `pending_count`, `oldest_pending_seconds`,
  `dead_letter_count` and, when an outage lasts past its threshold, a
  human-readable `reason`.

Operators inspect dead letters on the admin page of the web interface, which
reads `GET /api/v1/admin/dead-letters` (admin role, `limit` 1–100, default 20).
Requeue is a deliberate manual action, available as a per-row button to the
admin role; it resets the attempt counter and returns the row to `pending`.
The dead-letter row itself stays as a forensic record, and requeue is neither
automatic nor agent-invoked.

## Health probes and version

| Endpoint | Purpose | Behaviour |
|---|---|---|
| `/healthz` | Kubernetes liveness | Always 200 while the process lives; never depends on a data source. Body carries `status`, `service`, `build_sha`, `build_time`, `schema_version`, the dependency map `deps` (`ok` / `degraded` / `down` / `unknown`) and the outbox fields |
| `/readyz` | Kubernetes readiness | 200 when ready; 503 with `"blocking": "db"` when the database is down. The pod leaves the Service endpoints but is not restarted, and returns when the database recovers |
| `/version` | Build identity | JSON with `service`, `version`, `go`, `build_sha`, `build_time`, `schema_version` |

The Service listens on port 8080. The container port is named `metrics`,
because Prometheus discovery in most platforms keys on the port name; the
Service target port and the probes use the numeric value.

## Post-deploy verification

`gnothective post-deploy-check` verifies the deployed image, not the source
tree. It exits 0 only when all four checks pass.

```bash
gnothective post-deploy-check \
  --base-url http://gnothective:8080 \
  --expected-sha "$(git rev-parse HEAD)" \
  --wait 10m
```

| Flag | Default | Meaning |
|---|---|---|
| `--base-url` | `http://localhost:8080` | Base URL of the running service |
| `--expected-sha` | The build SHA of the binary itself | Expected value of `build_sha` in `/healthz`; a short prefix of 7 or more characters is accepted |
| `--timeout` | `10s` | Per-request ceiling for the health read |
| `--wait` | `0` | Zero evaluates the two most recent investigations immediately; a positive duration waits up to that long for two new ones |
| `--poll` | `15s` | Poll interval while waiting |

Checks performed:

1. `build_sha` in `/healthz` equals the expected SHA. Without an expected SHA
   (local build without linker flags and without the flag) the check fails
   rather than pass silently.
2. `schema_version` in `/healthz` equals the newest migration embedded in the
   binary.
3. The two most recent investigations with persisted hypotheses are not 100 %
   `UNRESOLVED`.
4. The `report_persistence` dependency row in `/healthz` is `ok`.

The command needs `GNOT_DATABASE_URL` for check 3; a missing or unreachable
database is a FAIL, never a skip. Exit codes: 0 all checks passed, 1 a check
failed or a read error occurred, 2 a bad argument.

## Upgrade and rollback

```bash
helm upgrade --install gnothective ./helm/gnothective \
  --namespace gnothective \
  -f ./values.yaml \
  --set image.tag=v0.2.0
```

The Deployment carries a checksum annotation over the rendered ConfigMap, so a
configuration change rolls the pod automatically. A CA bundle supplied through
`caBundle.existingConfigMap` is outside the chart and is not hashed — restart
the workload yourself after rotating it.

Rollback is a normal Helm rollback to the previous release revision. Keep
`image.tag` pinned to an immutable value in the overlay; an empty tag renders
the mutable `:latest`.

## Troubleshooting

### The pod starts but exits immediately

Almost always the boot guard: the embedded migrations are newer than the
database schema. Read the log line that names the current and the required
version, run the migration, then restart:

```bash
go run ./cmd/migrate version
go run ./cmd/migrate up
kubectl -n gnothective rollout restart deployment/gnothective
```

A second cause is identity configuration. Telemetry identity and
`GNOT_DEPLOY_ENV` are validated at startup and a bad value is fatal by design;
the process will not run with an identity nobody can trace.

### Investigations degrade because the model is unavailable

`deps.llm` reports `degraded` or `down`. The service does not stop: each role
walks its configured chain (primary, then fallback) and a verdict produced
without the primary model is marked degraded rather than silently accepted.
Watch `gnothective_llm_fallback_total` and the empty-output counter
`gnothective_llm_empty_output_total` with its bounded `class` label.

If fallbacks are also unreachable, investigations fail their claims and
surface as `UNRESOLVED`; nothing is fabricated. Restore the gateway and the next
runs recover without a restart.

### Notifications stop arriving

Check in this order:

1. `deps.smtp` in `/healthz`. A first failure reports `degraded`; an outage
   longer than `GNOT_SMTP_DEGRADED_AFTER` (default `5m`) reports `down` and the
   body gains a `reason`, which the web interface shows as a banner.
2. `gnothective_outbox_depth` and `oldest_pending_seconds`. A growing depth with
   an old head means the drain is running but deliveries fail.
3. `dead_letter_count` and `gnothective_notification_dead_letter_total`. Once
   the attempt ceiling is reached the message is a dead letter and needs a
   manual requeue from the admin page.

While SMTP is down nothing is lost: messages stay in the outbox and are retried
with backoff until the ceiling.

### The database is unreachable

This is the only fatal dependency. `/readyz` turns 503, the pod leaves the
Service endpoints and the web interface and REST API return errors for data
reads. The process is not killed — liveness stays 200 — and recovery is
automatic once the database answers again. Do not restart the pod to "fix" it;
restarting does not help and loses the outbox worker's lease state.

### Traces are missing but logs and metrics are fine

The trace exporter degrades instead of failing: when the collector cannot be
constructed, one warning is logged at startup and spans are kept in memory with
export disabled. Log correlation (`traceId`, `spanId`) keeps working. See the
observability guide for the full telemetry contract.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
