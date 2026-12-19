# `dashboards/` — Grafana dashboard

Grafana dashboard `APP / GNOTHECTIVE` for operator overview of a running
gnothective backend: ingest lag, queue depth, token cost, verifier verdict
distribution, LLM empty-output rate, fallback share and the
protocol parse-failed rate plus XML/DSML conversions.
The data is **read-only** — the panels query Prometheus over the `/metrics`
series the backend emits.

- scope: the seven panels listed below are the delivered dashboard contract
- metric contract: the telemetry contract (identity attribute
  `service.namespace=gnothective`, business/framework metric names) and the
  panel-to-metric mapping recorded with the dashboard
- format: classic dashboard model `schemaVersion 42` (final v1 dashboard API),
  `timezone: utc`, English panel titles, default time range `now-6h`

File: [`APP-GNOTHECTIVE.json`](./APP-GNOTHECTIVE.json) (`uid: app-gnothective`,
folder `General`).

## Panels → metrics

All panels filter on the gnothective identity
(`service_namespace="gnothective"`) and switch environment through the templated
variable `$env` (`deployment_environment_name=~"$env"`, options `dev`/`staging`/
`prod`, default `dev`). The datasource is the templated variable
`DS_PROMETHEUS` — import-agnostic, so no hard-coded datasource UID is required.

| # | Panel (title) | Type | PromQL base | Unit | Contract |
|---|---|---|---|---|---|
| 1 | `Ingest lag` | timeseries | `max by (source) (gnothective_ingest_lag_seconds{service_namespace="gnothective",deployment_environment_name=~"$env"})` | `s` | gauge, watermark age per `source`; healthy 0–30 s, orange threshold 60 s (Q-101) |
| 2 | `Queue depth` | timeseries | `gnothective_queue_depth{service_namespace="gnothective",deployment_environment_name=~"$env"}` | `short` | gauge; single-writer `triage.DepthGauge` (telemetry §2.8) |
| 3 | `Token cost` | timeseries | `sum by (model,token_type) (rate(gen_ai_client_token_usage_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))` | `short` | counter, framework family WITHOUT a prefix (`Rule 1`); `token_type ∈ {input,output}`; rate per model |
| 4 | `Verdict distribution` | timeseries | `sum by (verdict) (rate(gnothective_verifier_verdicts_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))` | `short` | counter; `verdict ∈ {approved,rejected,degraded}`; pass-rate = `sum(approved)/sum(all)` as a PromQL derivative (no new metric) |
| 5 | `LLM empty output` | timeseries | `sum by (model,role,class) (rate(gnothective_llm_empty_output_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))` | `short` | counter (AK-5); `class` = bounded 3-class taxonomy: `E-stop` (finish_reason=stop + content=""), `E-length` (finish_reason=length + content=""), `E-transport` (timeout/5xx/conn error on the fallback walk); +1 per classification per attempt; E-stop has been NEretryable since the fix, E-length escalates through the existing path (rate = attempts); labels `model`+`role`+`class` are bounded |
| 6 | `Fallback share` | timeseries | `sum(rate(gnothective_llm_fallback_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval])) / sum(rate(gnothective_investigations_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))` | `short` | counter ratio; fallback events per started investigation; the distinct-run share (runs with ≥1 fallback / all runs) is NOT derivable from counters — there is no run-ID label (§2.8 cardinality), so the proxy semantics are part of the panel description |
| 7 | `Protocol parse failed` | timeseries | target A: `sum by (model,role,class) (rate(gnothective_protocol_parse_failed_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))`, target B: `sum by (model,role) (rate(gnothective_protocol_xml_converted_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))`, target C: `sum by (model,role) (rate(gnothective_protocol_dsml_converted_total{service_namespace="gnothective",deployment_environment_name=~"$env"}[$__rate_interval]))` | `short` | counters (D3 + AC2, three targets in one panel); `class` = bounded triple `free_text` (free text without JSON), `malformed_json` (JSON does not parse), `truncated` (unterminated JSON after a stop); an XML envelope is NOT a failure class (the XML-envelope conversion handles it and it is counted in `xml_converted`); `+1` per failed attempt, conversions are success counters (the model sent XML → converted to a JSON envelope; the model sent a DSML `｜DSML｜` envelope → converted to a JSON envelope, AC2 — XML and DSML inputs are mutually exclusive); labels `model`+`role`(+`class`) are bounded |

None of the PromQL derivatives above (`rate`, `sum by`, pass-rate, fallback
share) adds a new metric — they work exclusively with the existing names from
`telemetry.BusinessMetricNames()` ∪ `telemetry.FrameworkMetricNames()`
(`internal/telemetry` unchanged; Q-311/C-9 redaction). Panels 5–6 reference the
contract counters added for the empty-output panel (`gnothective_llm_empty_output_total`,
`gnothective_llm_fallback_total`); panel 7 references the counters added in
the protocol layer D3 (`gnothective_protocol_parse_failed_total`,
`gnothective_protocol_xml_converted_total`) and AC2
(`gnothective_protocol_dsml_converted_total`). Their names live in
`BusinessMetricNames()` and are guarded by `dashboards/dashboard_test.go`
(T3 whitelist).

## Import (UI — manual step, `D6`)

The dashboard is **not** imported automatically — a deployment is visible to the
whole team, so it stays a deliberate manual action. Steps:

1. Open your Grafana instance and sign in.
2. **Dashboards → Import → Upload JSON file** → pick
   `dashboards/APP-GNOTHECTIVE.json` from this repository.
3. In the "Prometheus datasource" dialog (variable `DS_PROMETHEUS`) pick the
   Prometheus datasource that scrapes the gnothective backend.
4. Folder `General` → **Save**. Verify that `uid` = `app-gnothective` and that
   both variables (`DS_PROMETHEUS`, `env`) are populated.

## Versioning and distribution

The JSON is the source of truth for the panel queries and is kept in-repo so the
contract test (`dashboards/dashboard_test.go`, S2) can guard that panel queries
do not drift from the emitted metric names. When a dashboard is also published
to a shared monitoring repository, keep both copies in sync and change the
contract test's expectations together with the emitted metrics.






Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
