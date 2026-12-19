# `internal/telemetry` — telemetry contract package

Implementation of the deployment's telemetry standard: identity, profiles, span
names, redaction and propagation. The package defines the **contract**; it does
not implement the metrics transport or operational verification in a tracing
backend.

Layering: an infrastructure package. It **must not import `core` or `api`** —
identity arrives as plain values (`string`), and the mapping is done by
`cmd/gnothective`.

## Configuration (environment)

Variable names are constants in `config.go` (`EnvProject`, …). Documentation
always names the variable, never its value from a running environment.

| Variable | Constant | Required | Default | Note |
| --- | --- | --- | --- | --- |
| `GNOT_TEL_PROJECT` | `EnvProject` | yes (default) | `ashlin` | attribute `project` |
| `GNOT_TEL_SERVICE_NAMESPACE` | `EnvServiceNamespace` | yes (default) | `gnothective` | `service.namespace`, also the business metric prefix |
| `GNOT_TEL_SERVICE_NAME` | `EnvServiceName` | yes (default) | `gnothective-backend` | `service.name`; **not overridden** by `OTEL_SERVICE_NAME` (merge order) |
| `GNOT_DEPLOY_ENV` | `EnvDeployEnv` | **yes, no default** | — | exactly one of `{dev,staging,prod,local-dev}`, case-sensitive (`dev ≠ DEV`) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `EnvOTLPEndpoint` | no | empty = export disabled | form `scheme://host[:port][/path]`; an absolute URL with a host is required |
| `GNOT_TEL_BAGGAGE_ALLOWLIST` | `EnvBaggageAllowlist` | no | empty = **deny all** | comma-separated keys, stripped at the trust boundary |
| `POD_NAME` | `EnvPodName` | no | — | downward API to `k8s.pod.name` |
| `POD_UID` | `EnvPodUID` | no | — | `k8s.pod.uid`; together with the container name it is the source of `service.instance.id` |
| `POD_NAMESPACE` | `EnvPodNamespace` | no | — | `k8s.namespace.name` |
| `POD_CONTAINER_NAME` | `EnvPodContainerName` | no | — | `k8s.container.name` |
| `POD_DEPLOYMENT_NAME` | `EnvDeploymentName` | no | — | `k8s.deployment.name` |

**Two identities are deliberately not read from the environment:**

- `service.version` — the only source is the linker build-info
  (`domain.ServiceVersion`, set with `-X` in the build stage). There is no
  environment override, so the binary version and the identity version cannot
  drift apart.
- `service.instance.id` — derived as `<pod-uid>.<container-name>` on Kubernetes
  and as `hostname@pid` elsewhere.

Endpoint examples by profile:

```sh
# in-cluster (dev/staging/prod): cluster-internal collector, no path
export GNOT_DEPLOY_ENV="staging"
export OTEL_EXPORTER_OTLP_ENDPOINT="http://otel-collector.observability.example.com:4318"
```

```sh
# local-dev: public collector over HTTPS (in-cluster http:// MIXING profiles is forbidden)
export GNOT_DEPLOY_ENV="local-dev"
export OTEL_EXPORTER_OTLP_ENDPOINT="https://tempo.example.com/v1/traces"
```

An invalid value is a **fatal start-up error** (`Init` → `Config.Validate`),
not a warning: identity and environment cannot be repaired at runtime.

## Log profiles (mixing is forbidden)

The profile is **not optional** — it is derived from `GNOT_DEPLOY_ENV`
(`Config.Profile()`):

| Profile | Environment | Channel | Reason |
| --- | --- | --- | --- |
| `stdout` | `dev`, `staging`, `prod` | structured JSON on stdout | the log collector DaemonSet parses JSON into log labels |
| `loki-push` | `local-dev` | log push plus OTLP over HTTPS | no collector runs in local development |

An in-cluster collector (`http://`) in `local-dev` is profile mixing, so
`Config.Validate` returns an error and the process does not start. Profiles are
never merged partially: without an OTLP endpoint the exporter layer simply does
not exist (identity in logs remains), and there is no fallback to another
channel.

The log push **writer is not implemented in this package** — it is a seam:
`NewLoggerProvider(cfg, w io.Writer)` takes an `io.Writer`, defaulting to
`os.Stdout`. The push schema cannot be coded from an estimate, and the local
development guide is not part of this repository.

### Required JSON fields of every log record

`timestamp`, `level`, `logger`, `message`, `project`, `service_namespace`,
`service_name`, `deployment_environment_name`, `service_instance_id`,
`version`; plus `traceId`/`spanId` only when a span is active, and
`error`+`stack` only on error (`LogError`). Names are snake_case — the collector
parses the JSON body, not resource attributes. `slog` defaults are translated
(`time→timestamp`, `msg→message`); nothing else is.

Correlation works only through the `*Context` variants (`InfoContext`,
`ErrorContext`): a plain `Info()` carries an empty context, so `traceId` and
`spanId` do not appear.

## Identity (resource attributes, set once at start-up)

Six required attributes (`Config.IdentityAttributes`, semantic conventions
v1.34.0):

```text
project, service.namespace, service.name, service.version,
deployment.environment.name, service.instance.id
```

Plus Kubernetes workload attributes only when they exist
(`k8s.namespace.name`, `k8s.pod.name`, `k8s.pod.uid`, `k8s.container.name`,
`k8s.deployment.name`) — empty values never reach the resource.

**Forbidden legacy labels** `service`, `namespace` and `environment` are
actively blocked (`legacyForbiddenKeys` → `noLegacyKeys` while building the
resource). Log records therefore must not carry a `service` log attribute —
identity goes through `service_name` and the resource attributes.

## Span conventions

- Names are **constants**, not templates: `investigation.run`, `llm.call`,
  `tool.loki_query`; only `tool.<registry-name>` and `llm.<…>` are derived (the
  tool registry is bounded).
- `ValidateSpanName` accepts two shapes: `domain.action` and
  `METHOD /route/template` (with `{param}`), capped at 64 characters.
- Names that look like data (a concrete ID, a UUID, a long number, a query
  string) are **rejected**. `Telemetry.Start` falls back to the single constant
  name `telemetry.invalid_span_name`, so cardinality stays bounded even with
  faulty caller code.
- HTTP: `MiddlewareRoute("GET /healthz", h)` produces an exact name; the global
  `HTTPMiddleware` cannot know the route template (the mux knows it only after
  the match), so it falls back to `METHOD` — never to the raw path
  (`HTTPSpanName`).
- Attributes: `db.query.summary`, `gnothective.tool`,
  `gnothective.investigation.id`, `gen_ai.request.model`,
  `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`. Identifiers belong
  in attributes, never in a name.
- Sampling: `ParentBased(AlwaysSample)` — always on, including production; a
  10 % head sampler does not guarantee retention of error traces.
- Propagation: W3C `traceparent` plus `tracestate` and `baggage`, inbound
  (`HTTPMiddleware`/`ExtractHTTPContext`) and outbound
  (`OutboundTransport`/`InjectHTTPHeaders`). `HandoffTrace` carries the trace
  into a background worker without cancellation or request values;
  `InjectCarrier`/`ExtractCarrier` serve queues and the outbox (JSONB).

## Query redaction

`QuerySummary` (raw SQL or log query to `db.query.summary`) keeps the structure
and drops values to `?`:

```text
{app="checkout",env="prod"} |= "tok-9f2c" | json
  -> {app=?,env=?} |= ? | json
```

Rules run in a fixed order (comments and string literals before numbers —
otherwise the numeric rule would leave pieces of sensitive data, such as `2fa`
from a token). The guarantee is tested by `redact_contract_test.go`: the output
contains no string literal, IP address, number or comment from the input, its
length is at most `MaxQuerySummaryLen` (128, cut on rune boundaries so UTF-8
stays valid), and the operation is idempotent. `SetDBQuery` writes **only** the
summary; the raw query never leaves the process.

## Metrics (contract; transport is a separate concern)

Business metrics carry the `gnothective_` prefix (= `service.namespace`). The
entire `gnot_` family is bindingly rejected: `BusinessMetricName` and
`RegisterGauge` refuse it (the error suggests the target name).
Framework/runtime metrics carry **no** prefix — identity lives in series
labels. Durations are **histograms** (summaries are forbidden), counters are
monotonic and end in `_total`, units are seconds. Without a metric reader the
MeterProvider is a no-op; `/metrics` is served by the HTTP layer's own
implementation.

## How to measure and test

```sh
# contract tests of the package (race plus explicit timeout, -count=1 to avoid cache)
go test -race -timeout 600s -count=1 ./internal/telemetry/

# the whole repository suite (local development; CI runs without -race)
go test -race -timeout 600s -count=1 ./...

# formatting and static checks
gofmt -l .
go vet ./...
```

The tests are **contract, not white-box**: they run against the real SDK
(`ManualReader` plus `metricdata`, `SimpleSpanProcessor` plus an OTLP protobuf
decoder on an `httptest` receiver), so they assert on data just before export,
not merely on constants. The tests touch neither the network nor Docker.

## Limitation: tracing backend is deployment-gated

Locally verified: the wire format and the contract (identity, span names,
`db.query.summary`, endpoint path, W3C context, SERVER/CLIENT kind, tracestate
propagation). **Not** locally verified:

- reachability of the in-cluster collector from a pod and acceptance of the
  export by the backend,
- `SearchTags` and lookup of traces by `service.name` plus `service.version`
  (real acceptance requires a deployment),
- retention, sampling and TraceQL queries over a real corpus,
- the local-dev path to a public backend and the log push (the writer is a
  seam).

These points are deployment-gated — the state of this package is not proof that
the pipeline works end to end.

One related finding: `otlptracehttp.WithEndpointURL` sets `URLPath="/"` for a
URL without a path, which would be `POST /` and a 404 from the collector, and it
only logs parse errors. The endpoint is therefore decomposed by
`newTraceExporter`: without a path the default `/v1/traces` is kept, and an
invalid URL is caught earlier by `Config.Validate`.

## Wiring

`cmd/gnothective/main.go`: `ConfigFromEnv()` → `cfg.ServiceVersion =
domain.ServiceVersion` → `telemetry.Init` → `tel.Logger("api")` for `slog` plus
`tel.HTTPMiddleware` before `api.NewServer` → `tel.Shutdown` on every exit path
(otherwise the batcher discards unwritten spans). An `Init` error means exit 1;
a failed flush means exit 1.



Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
