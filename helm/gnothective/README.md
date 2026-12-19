# gnothective Helm chart

Deploys the gnothective backend: a cognitive alert-triage service (LLM-driven
agent loop) that runs as a single stateless Deployment.

The chart ships **customer-neutral defaults**. Deployment-specific settings —
image registry, hostnames, endpoint URLs, model ids, the corporate CA bundle,
egress allowlists — belong to an overlay values file supplied per environment,
not to `values.yaml`.

## Requirements

- Kubernetes ≥ 1.28 (`kubeVersion: ">=1.28.0-0"` in `Chart.yaml`)
- Helm 3.12+ (no cluster access is needed for a dry run)
- Optional: Istio (only when `istio.virtualService.enabled=true`)
- Optional: the Cilium CRDs (only when `ciliumNetworkPolicy.enabled=true`)
- Optional: the SealedSecrets controller (only when `sealedSecrets.enabled=true`)

## Install

```bash
# Render only (no cluster contact) — the generic defaults render a valid chart:
helm template gnothective ./helm/gnothective

# Install into a cluster, with an environment overlay:
helm upgrade --install gnothective ./helm/gnothective \
  --namespace gnothective --create-namespace \
  -f ./my-values.yaml
```

Any values file passed with `-f` is merged over `values.yaml`; the last file
wins. Keep one overlay per environment and never edit `values.yaml` for a
single deployment.

## Values

### Image

| Key | Default | Description |
|---|---|---|
| `image.registry` | `""` | Optional registry prefix; concatenated as `<registry>/<repository>`. Leave empty when the repository already carries a prefix. |
| `image.repository` | `gnothective` | Image repository. |
| `image.tag` | `v1.0.0` | Concrete pin. An empty tag renders the mutable `:latest` — never leave it empty in a real deployment. |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `replicaCount` | `1` | Replica count (no HPA in this version: one replica, `concurrency=2`). |

### Exposure

| Key | Default | Description |
|---|---|---|
| `service.type` / `service.port` | `ClusterIP` / `8080` | ClusterIP Service in front of the backend. |
| `istio.virtualService.enabled` | `false` | Render an Istio VirtualService (no K8s Ingress is used by this chart). |
| `istio.virtualService.host` | `""` | DNS name served by the VirtualService — set it in the environment overlay. |
| `istio.ingress.gateway` | `istio-system/istio-gw` | Gateway reference used by the VirtualService. |

### Policy

| Key | Default | Description |
|---|---|---|
| `networkPolicy.enabled` | `true` | Render the K8s NetworkPolicy (ingress-only: monitoring namespace + ingress gateway on 8080). |
| `networkPolicy.monitoringNamespace` | `observability` | Namespace allowed to reach TCP 8080 (including `/metrics`). Set it to the namespace of your Prometheus; Kubernetes automatically labels every namespace with `kubernetes.io/metadata.name`. |
| `ciliumNetworkPolicy.enabled` | `false` | Render the Cilium CNP. Keep it off on clusters without the Cilium CRDs — a CR without its CRD breaks the whole sync. |
| `ciliumNetworkPolicy.egressFQDNs` | `[]` | Egress allowlist (TCP 443) for the CNP. No host is hardcoded in the chart; supply the complete list of HTTPS dependencies when enabling the policy. |

### TLS trust (bring your own CA)

The runtime image is distroless and carries no corporate root CA. If the
backend must reach internal HTTPS endpoints signed by a private CA, give the
pod a bundle; `SSL_CERT_FILE` then replaces the whole Go trust pool.

| Key | Default | Description |
|---|---|---|
| `caBundle.enabled` | `false` | Mount a CA bundle and set `SSL_CERT_FILE`. |
| `caBundle.existingConfigMap` | `""` | **Primary scheme.** Name of a ConfigMap that already exists in the cluster; the chart does not render it. |
| `caBundle.pem` | `""` | Inline PEM bundle; supply with `--set-file caBundle.pem=corp-ca.pem`. The chart renders the ConfigMap and mounts it. |
| `caBundle.key` | `ca-bundle.crt` | Key inside the ConfigMap, mounted file name and the file `SSL_CERT_FILE` points at. |

Precedence: `existingConfigMap` → inline `pem` → no bundle (image trust store).

Example with a ConfigMap owned outside the chart:

```bash
kubectl -n gnothective create configmap gnothective-ca \
  --from-file=ca-bundle.crt=corp-ca.pem

helm upgrade --install gnothective ./helm/gnothective --namespace gnothective \
  --set caBundle.enabled=true \
  --set caBundle.existingConfigMap=gnothective-ca
```

Example with an inline bundle:

```bash
helm upgrade --install gnothective ./helm/gnothective --namespace gnothective \
  --set caBundle.enabled=true \
  --set-file caBundle.pem=corp-ca.pem
```

A rotated bundle needs a new pod: the Go trust pool is built once per process.
The Deployment carries a `checksum/ca-bundle` annotation for the chart-rendered
ConfigMap only; for a bundle referenced by `existingConfigMap`, restart the
workload yourself after the ConfigMap changes.

### Secrets

Secret **names** are configurable; the keys inside them are an application
contract. Defaults keep the historical names, so existing installations render
unchanged.

| Key | Default |
|---|---|
| `secrets.database.existingSecret` | `gnothective-db` |
| `secrets.litellmKey.existingSecret` | `gnothective-litellm-key` |
| `secrets.orbitDb.existingSecret` | `gnothective-orbit-db` |
| `secrets.smtp.existingSecret` | `gnothective-smtp` |
| `secrets.zabbix.existingSecret` | `gnothective-zabbix` |
| `secrets.cursorHmac.existingSecret` | `gnothective-cursor-hmac` |

| `sealedSecrets.enabled` | `true` | Render SealedSecret CRs from `sealedData` (placeholders only — encrypt offline with `kubeseal`). Disable on clusters without the SealedSecrets controller and create plain Secrets out of band. |

### Application configuration

`configMap.data` holds non-secret `GNOT_*` / integration variables (model ids,
budgets, telemetry identity, feature switches). Endpoint values that depend on
the environment (`ZABBIX_BASE_URL`, `GNOT_OIDC_ISSUER`, `ORBIT_API_BASE`,
`LITELLM_BASE_URL`, `GNOT_SMTP_HOST`, `GNOT_SMTP_FROM`, `GNOT_INGEST_SOURCES`,
`GNOT_MCP_SERVERS`) are empty in `values.yaml` and supplied by the overlay.

#### Model ids

`configMap.data` carries eight model keys — `GNOT_AGENT_MODEL`,
`GNOT_SEARCH_MODEL`, `GNOT_ANALYZE_MODEL`, `GNOT_VERIFY_MODEL` and their
`*_FALLBACK` counterparts. The aliases in `values.yaml` are **example
overridable defaults for an OpenAI-compatible gateway endpoint**, not a fixed
routing catalog: a deployment points the chart at its own gateway and sets the
model ids that gateway exposes in the environment overlay. The chart pins no
provider — it renders whatever ids the overlay supplies.

| Key | Example default | Role |
|---|---|---|
| `GNOT_AGENT_MODEL` / `GNOT_AGENT_FALLBACK` | `deepseek-v4.1-flash` / `mimo-2.6-flash` | lead agent — the producer of the investigation |
| `GNOT_SEARCH_MODEL` / `GNOT_SEARCH_FALLBACK` | `mimo-2.6-flash` / `glm-5.3` | search sub-agent |
| `GNOT_ANALYZE_MODEL` / `GNOT_ANALYZE_FALLBACK` | `deepseek-v4.1-flash` / `mimo-2.6-flash` | synthesis sub-agent |
| `GNOT_VERIFY_MODEL` / `GNOT_VERIFY_FALLBACK` | `mimo-2.6-flash` / `glm-5.3-flash` | verification sub-agent |

Swap the ids together with the endpoint: the verifier chain deliberately stays
off the producer's model, so a partial swap can collapse the verifier onto the
producer and surface only later as `QuorumDegraded()` (the rationale is
commented in `values.yaml` next to `GNOT_VERIFY_MODEL`).

Two mail-transport keys are non-secret and therefore live in `configMap.data`
rather than in the `gnothective-smtp` Secret:

| Key | Default | Description |
|---|---|---|
| `GNOT_SMTP_ALLOWED_DOMAINS` | `example.com` | Recipient allowlist, CSV of domains matched case-insensitively. **Empty is fail-closed:** every recipient is rejected permanently, it never means "allow all". Set the deployment's own domain in the overlay. |
| `GNOT_SMTP_TLS_SERVER_NAME` | `""` | Name the STARTTLS certificate is verified against when it differs from `GNOT_SMTP_HOST`. Empty verifies the relay host. Certificate verification is never disabled. |

| Key | Default | Description |
|---|---|---|
| `resources.requests.cpu/memory/ephemeralStorage` | `100m` / `128Mi` / `64Mi` | Pod requests. |
| `resources.limits.cpu/memory` | `250m` / `256Mi` | Pod limits; raise them when the investigation worker runs a large backlog. |
| `probes.liveness.*` | `/healthz:8080` | Liveness probe — never depends on a data source. |
| `probes.readiness.*` | `/readyz:8080` | Readiness probe — fails when the database is unreachable. |
| `serviceAccount.create` / `.name` | `true` / `gnothective` | ServiceAccount; the API token is never auto-mounted. |

## Security posture

`runAsNonRoot` (UID/GID 65532), read-only root filesystem, all capabilities
dropped, `seccompProfile: RuntimeDefault`, `automountServiceAccountToken:
false`. No plaintext secret value is committed: `sealedData` holds placeholders
and the Deployment only references existing Secrets.

## Upgrading

`image.tag`, `.version` and `.appVersion` follow the chart-bump contract: a
release sets `image.tag` to the released `vX.Y.Z` and `.version`/`.appVersion`
to the same value without the `v`. Keep `image.tag` pinned to an immutable
value in every environment overlay.


Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
