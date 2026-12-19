# Configuration reference

Every runtime setting of gnothective is read from the process environment.
This page is the complete reference: 99 variables, grouped by the section
banners of `.env.example`. The inventory was distilled from the runtime
readers — `internal/core/config/config.go` and the satellite packages for the
model chain, agent loop, citation gate, investigation budget, persistence
layer, telemetry and the command-line tools.

Read it with two rules in mind:

- **Missing versus empty.** A variable that is absent takes the built-in
  default. A variable that is present but empty is a validation error for most
  settings. Clear a value only when the description says that empty is a valid
  mode.
- **Secrets.** The `Secret` column marks values that carry credentials or
  connection strings. Inject them from a secret store; never commit them, and
  never paste them into tickets or chat. The service itself never logs a
  secret value — validation errors and DSN logging carry the variable name or
  a redacted form only.

At startup, validation collects every problem in one pass, so one restart
shows the full list of values to fix.

## Data sources

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `LOKI_BASE_URL` | URL | Built-in in-cluster service DNS | no | Base URL of the log query source (LogQL). |
| `TEMPO_BASE_URL` | URL | Built-in in-cluster service DNS | no | Base URL of the trace query source. |
| `PROM_BASE_URL` | URL | Built-in in-cluster service DNS | no | Base URL of the Prometheus-compatible metric query source. |
| `ORBIT_API_BASE` | URL | `https://orbit.example.com/api` | no | Base URL of the Orbit API. |
| `ORBIT_DB_DSN` | DSN | none — required | yes | Connection string of the Orbit database. |
| `GNOT_LITELLM_KEY` | string | none — required | yes | API key of the model gateway. |
| `LITELLM_BASE_URL` | URL | `https://litellm.example.com` | no | Base URL of the OpenAI-compatible model gateway. |
| `GNOT_INGEST_SOURCES` | CSV | `orbit-dev` | no | Ingest source allowlist. |

## Tool-handler clients

An absent value leaves the corresponding tool handler unmounted. Startup never
fails because an optional integration is not configured; investigations then
report the tool as unavailable instead of guessing.

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `ZABBIX_BASE_URL` | URL | none — handler unmounted when absent | no | Zabbix API base URL. |
| `ZABBIX_USER` | string | none | no | Zabbix user for the fallback authentication path. |
| `ZABBIX_PASS` | string | none | yes | Zabbix password for the fallback authentication path. |
| `ZABBIX_API_KEY` | string | none | yes | Zabbix API key — the primary authentication path. |
| `HARBOR_BASE_URL` | URL | none — handler unmounted when absent | no | Container registry API base URL. |
| `HARBOR_TOKEN` | string | none | yes | Container registry API token. |
| `ARGOCD_BASE_URL` | URL | none — handler unmounted when absent | no | Argo CD API base URL. |
| `ARGOCD_AUTH_TOKEN` | string | none | yes | Argo CD authentication token. |
| `GITLAB_API_BASE` | URL | none — handler unmounted when absent | no | Source-control API base URL. |
| `GITLAB_PAT` | string | none | yes | Source-control personal access token. |
| `SONAR_HOST_URL` | URL | none — handler unmounted when absent | no | Code-quality server base URL. |
| `SONAR_TOKEN` | string | none | yes | Code-quality server token. |
| `GNOT_MCP_SERVERS` | CSV | `exa,context7,jina` | no | MCP server allowlist used for tool discovery. |

## Models and fallbacks

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_AGENT_MODEL` | model id | `deepseek-v4.1-flash` | no | Lead investigation model. |
| `GNOT_SEARCH_MODEL` | model id | `mimo-2.6-flash` | no | Search and retrieval sub-agent model. |
| `GNOT_ANALYZE_MODEL` | model id | `deepseek-v4.1-flash` | no | Analysis sub-agent model. |
| `GNOT_AGENT_FALLBACK` | model id | `mimo-2.6-flash` | no | Lead model used when the primary fails. |
| `GNOT_SEARCH_FALLBACK` | model id | `glm-5.3` | no | Search fallback model. |
| `GNOT_ANALYZE_FALLBACK` | model id | `mimo-2.6-flash` | no | Analysis fallback model. |
| `GNOT_VERIFY_MODEL` | model id | empty — inherits the search model | no | Verification sub-agent model. |
| `GNOT_VERIFY_FALLBACK` | model id | empty — inherits the search fallback | no | Verification fallback model. |
| `GNOT_SO_ENVELOPE` | bool | `true` | no | Structured-output envelope for model requests; an unparsable value also resolves to `true`. |

## Quality and arbitration

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_ARBITER_MODEL` | model id | `deepseek-v4.1-flash` | no | Blind-arbitration model; choose one stronger than the producing model. |
| `GNOT_QUALITY_CORPUS_DIR` | path | empty — consumer default | no | Replay and quality corpus root. |
| `GNOT_ARBITER_MAX_TOKENS` | int | `16384` | no | Completion token cap for one arbitration answer. |
| `GNOT_ARBITER_REASONING_EFFORT` | enum string | empty — parameter omitted | no | Reasoning effort passed to the gateway; allowed values are model-specific. |
| `GNOT_ARBITER_DEBUG` | string | empty — off | no | Set to `1` to print raw-response diagnostics on parse failures. |
| `GNOT_CITATION_THRESHOLD` | float | `0.95` | no | Similarity threshold of the deterministic citation check. |

## Limits and budgets

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_MAX_CONCURRENT` | int, min 1 | `2` | no | Concurrent investigation slots; also exposed as a live runtime slider. |
| `GNOT_BUDGET_TOKENS` | int, min 1 | `1000000` | no | Token budget per investigation. |
| `GNOT_BUDGET_CALLS` | int | `100` | no | Model tool-call budget per investigation; an invalid value falls back to the default. |
| `GNOT_ACK_TTL_MAX` | int, 1–168 | `24` | no | Upper bound of the acknowledgement TTL in hours. |
| `GNOT_MAX_LLM_TOKENS` | int | `8192` | no | Per-request completion token cap. |
| `GNOT_LLM_TIMEOUT` | duration | `8m` | no | Per-call model timeout; an invalid value falls back to the default. |
| `GNOT_CLAIM_REPAIR_MAX` | int | `1` | no | Citation repair rounds per claim. |
| `GNOT_CLOSURE_REPAIR_MAX` | int | `3` | no | Closure repair rounds per run. |
| `GNOT_TOOL_RESULT_MAX_BYTES` | int bytes | `0` — no cap | no | Per-tool-result payload cap. |

## Calendar time zone

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_TIMEZONE` | IANA zone name | `UTC` | no | Calendar zone of the runtime day windows: the notification digest day key, the daily digest anchor (06:00 in this zone) and the GUI "today" window (calendar day, not a rolling 24 h). The value is validated at startup — an unknown zone stops the process instead of silently falling back. The internal staging overlay pins `Europe/Bratislava` so the digest day key and the "today" window keep their previous boundaries. |

## Triage funnel

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_TRIAGE_AVG_INVESTIGATION_HOURS` | float | `0.3333` (20 minutes) | no | Average investigation duration — the throughput denominator. |
| `GNOT_TRIAGE_ACK_REVALIDATE` | duration > 0 | `24h` | no | Re-validation period for muted flows. |
| `GNOT_TRIAGE_RESOLVE_AFTER` | duration > 0 | `168h` (7 days) | no | Stale-to-resolved window of the lifecycle sweep. |
| `GNOT_TRIAGE_NOISY_FLOWS` | CSV | `regex_error_scanner` | no | Flows routed to the noisy channel. |
| `GNOT_TRIAGE_NOISE_PENALTY` | float, 0–1 | `0.3` | no | Score penalty applied to noisy flows. |
| `GNOT_TRIAGE_TEST_FLOWS` | CSV | `tempo_sydafa_generator_test,tempo_sydafa_generator_test_js` | no | Flows routed to the test channel. |
| `GNOT_TRIAGE_CONDITION_FLOWS` | CSV | `prometheus_node_health,prometheus_litellm_failed_requests` | no | Flows routed to the condition channel. |

## Notifications and SMTP

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_NOTIFY_SERVICE_OWNERS` | CSV of `svc=address` pairs | empty — falls back to the routing rule target | no | Service-owner map used for routing. |
| `GNOT_NOTIFY_AI_RECIPIENT` | CSV | `operator-a` | no | Recipients for AI-category problems. |
| `GNOT_NOTIFY_INFRA_RECIPIENT` | CSV | empty — falls back to the routing rule target | no | Recipients for infrastructure problems. |
| `GNOT_NOTIFY_AI_SERVICES` | CSV | empty | no | Services treated as the AI path. |
| `GNOT_NOTIFY_INFRA_CATEGORIES` | CSV | `k8s,net` | no | Problem categories treated as infrastructure. |
| `GNOT_NOTIFY_FASTPATH_TIER1` | bool | `false` | no | Tier-1 fast-path feature flag. |
| `GNOT_UI_BASE_URL` | URL | empty — e-mails carry fallback text without links | no | Base URL of the web UI for direct links in notification e-mails (`/investigations/<investigation>`, `/problems/<cluster>`, `/review-queue`, evidence excerpts). The Helm chart passes it through `configMap.data`; the staging overlay sets the staging GUI host. An empty value is fail-visible: the body falls back to text, the service logs one startup warning and `gnothective_notify_links_total` has no series. |
| `GNOT_NOTIFY_OUTBOX_POLL` | duration > 0 | `30s` | no | Outbox drain period. |
| `GNOT_NOTIFY_OUTBOX_BATCH_LIMIT` | int, 1–1000 | `10` | no | Outbox rows claimed per drain. |
| `GNOT_NOTIFY_OUTBOX_LEASE` | duration > 0 | `90s` | no | Visibility window of an outbox claim. |
| `GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS` | int, 1–100 | `5` | no | Delivery attempts before a message is dead-lettered. |
| `GNOT_SMTP_HOST` | hostname | `smtp.example.com` | no | SMTP relay hostname. |
| `GNOT_SMTP_PORT` | int, 1–65535 | `25` | no | SMTP relay port. |
| `GNOT_SMTP_FROM` | email | `maintainers@example.com` | no | Envelope sender of notification mail. |
| `GNOT_SMTP_STARTTLS` | enum | `auto` | no | STARTTLS mode; `auto` is the only accepted value and always verifies the server certificate. |
| `GNOT_SMTP_DEGRADED_AFTER` | duration > 0 | `5m` | no | SMTP unavailability that raises the degraded banner. |
| `GNOT_SMTP_ALLOWED_DOMAINS` | CSV of domains | empty — fail-closed, every recipient is rejected | no | Domains that may receive notification mail, matched case-insensitively. **Empty is fail-closed, not allow-all:** clearing this value stops all delivery permanently until a domain is configured. |
| `GNOT_SMTP_TLS_SERVER_NAME` | hostname | empty — the relay host `GNOT_SMTP_HOST` is verified | no | Name the STARTTLS certificate is verified against when the relay presents a name absent from its SAN/CN. Verification is never disabled; this only selects which name is checked. |

## Dependency registry

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_DEPS_DISABLED` | CSV | empty — all dependencies monitored | no | Dependencies excluded from health monitoring. |
| `GNOT_DEPS_DB_INTERVAL` | duration > 0 | `30s` | no | Database health-ping period. |
| `GNOT_DEPS_LOKI_INTERVAL` | duration > 0 | `60s` | no | Log-source health-ping period. |
| `GNOT_DEPS_LLM_INTERVAL` | duration > 0 | `60s` | no | Model-gateway health-ping period. |
| `GNOT_DEPS_KEYCLOAK_INTERVAL` | duration > 0 | `120s` | no | Identity-provider health-ping period. |

## Authentication, OIDC and cursors

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_OIDC_ISSUER` | URL | `https://oidc.example.com/realms/example` | no | OpenID Connect issuer URL. |
| `GNOT_OIDC_AUDIENCE` | string | `gnothective-api` | no | Expected token audience of the API. |
| `GNOT_GUI_OIDC_CLIENT` | string | `gnothective-gui` | no | OIDC client identifier of the web GUI. |
| `GNOT_JWKS_CACHE_TTL` | duration | `5m` | no | Lifetime of the cached signing keys. |
| `GNOT_CURSOR_HMAC_KEY` | hex string | none — optional; cursor endpoints answer 500 until set | yes | HMAC signing key for pagination cursors, 64 hex characters (32 bytes). |
| `GNOT_ACTOR` | string | empty — falls back to `USER`, then `unknown` | no | Actor attribution written to audit rows by the command-line tools. |
| `USER` | OS-provided string | process owner | no | Operating-system user name; read, not set, by the deployment. |

## Telemetry identity

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_TEL_PROJECT` | string | Built-in project identity | no | Project identity attribute of every log, metric and span. |
| `GNOT_TEL_SERVICE_NAMESPACE` | string | `gnothective` | no | Service namespace attribute. |
| `GNOT_TEL_SERVICE_NAME` | string | `gnothective-backend` | no | Service name attribute. |
| `GNOT_TEL_BAGGAGE_ALLOWLIST` | CSV | empty — deny-all | no | Non-sensitive baggage keys accepted at the trust boundary; everything else is stripped. |
| `GNOT_DEPLOY_ENV` | enum | set per deployment | no | Deployment environment: `dev`, `staging`, `prod` or `local-dev`. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | URL | Built-in in-cluster service DNS | no | OTLP trace exporter endpoint. |

## Persistence and migrations

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_DATABASE_URL` | DSN | Local development DSN without credentials | yes | Runtime database connection string (pooler endpoint). |
| `GNOT_MIGRATION_DATABASE_URL` | DSN | empty — falls back to the runtime DSN | yes | Migration connection string; schema changes go to a direct endpoint, never through the transaction pooler. |
| `GNOT_MIGRATE_ON_BOOT` | bool | `false` | no | Apply pending migrations at startup; when false, a schema mismatch fails the start. |
| `GNOT_MIGRATE_ALLOW_POOLER` | bool | `false` | no | Allow schema changes through a pooler endpoint after explicit review. |
| `GNOT_DB_MAX_CONNS` | int > 0 | `4` | no | Connection pool ceiling. |

## Retention and offline workers

| Variable | Type | Default | Secret | Description |
|---|---|---|---|---|
| `GNOT_RETENTION_DAYS` | int | `90` | no | Evidence retention in days. |
| `GNOT_EVENT_RETENTION_DAYS` | int | `30` | no | Event retention in days. |
| `GNOT_RETENTION_BATCH` | int | `500` | no | Rows deleted per retention batch. |
| `GNOT_INVESTIGATE_ENABLED` | bool | `false` | no | Investigation worker switch. |
| `GNOT_INVESTIGATE_TICK` | duration > 0 | `30s` | no | Investigation worker tick period. |
| `GNOT_Q203_TICK` | duration > 0 | `60s` | no | Stalled-investigation supervision period. |

## Platform-provided attributes

Kubernetes injects the downward-API attributes `POD_NAME`, `POD_UID`,
`POD_NAMESPACE`, `POD_CONTAINER_NAME` and `POD_DEPLOYMENT_NAME`. They are read
by the telemetry layer as identity attributes and are not part of the operator
configuration surface above.

Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (priame odkazy v e-mailoch: investigation, problem, review queue, evidence; prázdna hodnota je fail-visible — fallback text, jeden WARN pri štarte, žiadne série notify_links_total; chart wiring cez configMap.data)
Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
