# Observability

Telemetry contract of the gnothective backend: structured logs, metrics,
distributed traces, the identity every signal carries, and what happens when
the telemetry backend is unavailable.

The reference dashboard is `dashboards/APP-GNOTHECTIVE.json`; its import steps
and panel-to-metric mapping are documented in `dashboards/README.md`.

## Identity attributes

Identity is resolved once at startup and never changes for the life of the
process. Six attributes are mandatory on every signal:

| Attribute | Source |
|---|---|
| `project` | `GNOT_TEL_PROJECT` |
| `service.namespace` | `GNOT_TEL_SERVICE_NAMESPACE` |
| `service.name` | `GNOT_TEL_SERVICE_NAME` |
| `service.version` | Build linker flags only — no environment override, so the binary version and the reported version cannot drift |
| `deployment.environment.name` | `GNOT_DEPLOY_ENV`, exactly one of `dev`, `staging`, `prod`, `local-dev` |
| `service.instance.id` | Derived: pod UID plus container name on Kubernetes, otherwise hostname and process id |

Kubernetes workload attributes (`k8s.namespace.name`, `k8s.pod.name`,
`k8s.pod.uid`, `k8s.container.name`, `k8s.deployment.name`) are added from the
downward API when present; empty values never enter the resource.

An invalid identity value is a fatal startup error, not a warning: telemetry
that nobody can trace back to a service is worse than no telemetry.

## Logs

Logs are structured JSON. The delivery profile is derived from the environment
and is not selectable:

| Profile | Environment | Channel |
|---|---|---|
| stdout | `dev`, `staging`, `prod` | JSON lines on stdout; the cluster log collector parses JSON into Loki labels |
| loki push | `local-dev` | Direct push channel for local development |

Mixing profiles is validated at startup and rejected — for example an
in-cluster collector URL while `GNOT_DEPLOY_ENV` is `local-dev`.

Every record carries these fields:

```text
timestamp, level, logger, message, project, service_namespace, service_name,
deployment_environment_name, service_instance_id, version
```

Two correlation fields appear only when a span is active:

```text
traceId, spanId
```

Correlation is populated by the context-aware logging calls (`InfoContext`,
`ErrorContext`, …). A plain call with an empty context has no span, and
therefore no correlation fields — that is absence of a span, not a defect.

On error, two additional fields appear:

```text
error, stack
```

The field names are a parser contract: Loki queries and dashboards key on the
JSON body, not on transport metadata. Legacy labels such as `service`,
`namespace` and `environment` are actively rejected in favour of the
attributes above.

## Metrics

The backend exposes a Prometheus scrape endpoint at `/metrics` on port 8080.
The Deployment carries the standard scrape annotations:

```yaml
prometheus.io/scrape: "true"
prometheus.io/port: "8080"
prometheus.io/path: "/metrics"
```

The endpoint serves a private registry: no runtime or process collectors from
a default registry are mixed in, so the export is deterministic and the series
identity comes only from the service resource.

Every series carries the constant identity labels `project`,
`service_namespace`, `service_name` and `deployment_environment_name`. High
cardinality attributes (pod identity) stay in `target_info`, never on every
series.

Two naming families coexist:

| Family | Shape | Examples |
|---|---|---|
| Business metrics | `gnothective_` prefix | `gnothective_investigations_total`, `gnothective_ingest_lag_seconds`, `gnothective_queue_depth`, `gnothective_outbox_depth`, `gnothective_deps_state`, `gnothective_notification_dead_letter_total` |
| Framework metrics | Semantic-convention names without the service prefix | `http_server_request_duration_seconds`, `db_client_operation_duration_seconds`, `gen_ai_client_token_usage_total` |

`gnothective_deps_state` is a numeric encoding of dependency health: `ok` is 0,
`degraded` 1, `down` 2 and `unknown` 3. It is the metric counterpart of the
`deps` map in the `/healthz` body.

The container port is named `metrics` because discovery on many platforms keys
on the port name. Renaming it is a scrape-visibility change only — the Service
target port, the probes and the VirtualService use the numeric port 8080.

## Traces

Traces are exported over OTLP/HTTP. The single endpoint variable is
`OTEL_EXPORTER_OTLP_ENDPOINT`; a value without a path posts to `/v1/traces`, an
explicit path is honoured.

```text
http://otel-collector.observability.example.com:4318
```

Sampling is parent-based and always-on: every root trace is sampled, and a
child respects the parent decision, including a remote one. No ratio sampler is
configurable, because a head sampler cannot guarantee retention of error
traces.

Span names are bounded by contract. A span name is either `domain.action`
(for example `investigation.run`, `llm.call`, `tool.loki_query`) or
`METHOD /route/template` for HTTP. A name that looks like data — a concrete
identifier, a UUID, a long number, a query string — is replaced with the single
constant fallback name `telemetry.invalid_span_name`, so cardinality stays
bounded even with a buggy caller.

Query text in spans is redacted to a summary attribute (`db.query.summary`).
W3C `traceparent` and `tracestate` propagate inbound and outbound, and the trace
context follows work handed to background workers, so an investigation keeps one
trace across asynchronous steps.

## Graceful degradation

The exporter degrades; identity does not.

| Condition | Behaviour |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` unset | Export disabled. Spans are still created in memory, so log correlation keeps working |
| Collector unreachable or exporter construction fails | One warning at startup, no batch exporter, spans kept in memory with export disabled. The service does not crash and requests are unaffected |
| `GNOT_DEPLOY_ENV` or identity invalid | Fatal startup error — configuration cannot be repaired at runtime |

There is no fallback channel and no silent switch to another transport. Metrics
to Prometheus and logs to stdout are independent of the trace exporter, so a
collector outage costs traces only.

## Dashboards

Import `dashboards/APP-GNOTHECTIVE.json` into Grafana:

1. Dashboards → Import → Upload JSON file, pick the file from the repository.
2. Map the templated datasource variable `DS_PROMETHEUS` to the Prometheus
   instance that scrapes the backend.
3. Save into folder `General`; the dashboard keeps the fixed identifier
   `app-gnothective`.

The dashboard filters every panel on the service identity and switches
environment through the `$env` variable, whose options are `dev`, `staging` and
`prod`. Its default range is the last six hours.

Panels cover ingest lag, queue depth, token cost, verifier verdict distribution,
LLM empty-output rate, fallback share and protocol parse failures. All values are
PromQL derivatives over the metric families above — the dashboard adds no
metric of its own and queries nothing outside the documented names.

## What to alert on

Useful starting signals, all available as metrics:

| Signal | Why it matters |
|---|---|
| `gnothective_deps_state{dep="db"} > 0` | The only fatal dependency; readiness will fail |
| `gnothective_deps_state{dep="smtp"} >= 2` for longer than the degradation threshold | Notifications are not being delivered |
| `gnothective_notification_dead_letter_total` increase | Messages exhausted their retries and need an operator |
| `gnothective_outbox_depth` sustained growth | Drain is slower than production |
| `gnothective_ingest_lag_seconds` over 60 | The ingest watermark is stale |
| `gnothective_llm_empty_output_total` rate | Model output quality regression |

Keep alert thresholds out of the dashboard definitions and in your alerting
rules: dashboards are documentation, alerts are policy.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
