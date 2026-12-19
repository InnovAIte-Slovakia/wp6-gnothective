# Security

Authentication, authorization, secret handling and degradation behaviour of the
gnothective service.

Two clients are supported and they authenticate differently: the web interface
uses an OIDC authorization-code flow with PKCE and a server-side session, while
the REST API accepts a Bearer JSON Web Token.

## Web interface — OIDC authorization code with PKCE

Flow, end to end:

1. `GET /login` generates a fresh PKCE pair (`state`, `verifier`, `nonce`) and
   stores it in a single-use pending map keyed by `state`.
2. The browser is redirected to the identity provider with `response_type=code`,
   `code_challenge_method=S256`, the `code_challenge`, `state`, `nonce` and
   scope `openid email`.
3. The provider redirects back to `/gui/callback`. The callback consumes the
   pending record by `state` — a state value is accepted exactly once and
   expires after its short time-to-live, which defeats state fixation and
   replay.
4. The code is exchanged for tokens **on the server**. The `id_token` is
   validated, including its `nonce`.
5. The browser receives only an opaque, high-entropy session identifier in an
   `httpOnly` cookie. Access, refresh and ID tokens stay on the server and are
   never written into browser storage.

Session cookie attributes are fixed:

| Attribute | Value |
|---|---|
| `HttpOnly` | Always — the cookie is invisible to scripts |
| `SameSite` | `Lax` |
| `Path` | `/` |
| `Secure` | Always |

When the session is missing or invalid the request continues as an anonymous
`guest`; a protected handler then redirects to `/login`.

The provider-side client must be a public client with PKCE enabled and the
callback URI registered (`GNOT_GUI_OIDC_CLIENT` names it). No client secret is
configured for the web interface.

## REST API — Bearer JWT

REST clients obtain a token from the identity provider (for service accounts,
the OAuth2 `client_credentials` grant) and send it as
`Authorization: Bearer <token>`.

Validation is deliberately narrow:

| Check | Rule |
|---|---|
| Algorithm | `RS256` only, enforced as an allowlist before any key lookup. `none`, `HS256` and every other algorithm are rejected outright |
| Issuer | Exact match with `GNOT_OIDC_ISSUER` |
| Audience | The token audience must contain `GNOT_OIDC_AUDIENCE` |
| Expiry | `exp` is mandatory; `nbf` is always validated |
| Signature key | Selected by `kid` from the provider's JWKS endpoint. An unknown `kid` rejects the token |

Signing keys are cached. The cache refreshes in the background every
`GNOT_JWKS_CACHE_TTL` and merges new keys by `kid` without evicting keys still
inside their window, so a provider key rotation does not break valid tokens. If
a refresh fails, previously fetched keys keep working — the fail-closed
decision applies to unknown keys, not to a provider hiccup.

Failures are distinguishable: a missing or invalid token yields 401 with a
`WWW-Authenticate` challenge, and a valid token with an insufficient role yields
403 with a `required_role` property naming the level that was needed.

## Role model

Four levels form a strict hierarchy; a higher level includes every right of the
lower one:

| Level | Value | Typical capability |
|---|---|---|
| `guest` | 0 | No recognized service role. Session-level access to public pages only; REST calls are rejected |
| `viewer` | 1 | Read endpoints: dashboards, problems, investigations, review queue, flows, arbitration state |
| `editor` | 2 | All mutations: investigate, acknowledge, review decisions, mute rules, arbitration run, feedback |
| `admin` | 3 | Admin surface: runtime and maintenance controls, reprocess, usage, audit, dead-letter list and requeue |

Role resolution reads two claim locations with deliberately different rules:

| Claim source | Rule |
|---|---|
| `realm_access.roles` | **Fail-closed.** Only roles carrying the `gnothective:` prefix are accepted; the prefix is stripped to obtain the canonical name. An unprefixed realm role such as `admin` is ignored |
| `resource_access["gnothective-api"].roles` | Roles from the API's own audience, used by service accounts. A `gnothective:` prefix, if present, is stripped |

The effective level is the maximum of the recognized roles. Zero recognized
roles means `guest`. Unknown role names are dropped rather than mapped to a
default.

The fail-closed realm rule matters in shared realms: a user who is an `admin`
of some other application must not become an admin here merely because the
realm role exists. Granting gnothective access always means granting a
`gnothective:`-prefixed role.

## Secrets

Only names and purposes are listed here. No value belongs in this repository,
in a values file, or in an issue.

| Secret / variable | Purpose |
|---|---|
| `gnothective-db` / `database-url` | Runtime PostgreSQL DSN |
| `gnothective-db` / `migration-database-url` | Optional direct DSN for DDL migrations |
| `gnothective-litellm-key` / `litellm-key` | LLM gateway API key (`GNOT_LITELLM_KEY`) |
| `gnothective-orbit-db` / `dsn` | Optional dependency-database DSN (`ORBIT_DB_DSN`) |
| `gnothective-smtp` / `host`, `port`, `from` | SMTP relay settings |
| `gnothective-zabbix` / `api-key` | Monitoring API token (primary auth path) |
| `gnothective-zabbix` / `user`, `password` | Monitoring fallback credentials |
| `gnothective-cursor-hmac` / `cursor-hmac-key` | HMAC key for pagination cursors; 64 hex characters (32 bytes) |
| `HARBOR_TOKEN` | Optional container-registry API token for the artifact tool |
| `ARGOCD_AUTH_TOKEN` | Optional deployment-controller token for the deployment tool |
| `GITLAB_PAT` | Optional source-control token for the code tools |
| `SONAR_TOKEN` | Optional code-quality token for the analysis tool |
| `GNOT_SMTP_*` | Mail transport variables (host, port, sender, recipient allowlist, STARTTLS verification name) |

Credentials for optional integrations are only read when the integration is
configured. A missing token disables that tool; it does not weaken
authentication of the service itself.

Mail transport is constrained in two ways, both fail-closed:

- `GNOT_SMTP_ALLOWED_DOMAINS` is a recipient allowlist matched
  case-insensitively. An empty list is **not** allow-all: the transport rejects
  every recipient permanently, so a deployment that forgets the value stops
  delivering instead of becoming an open relay. The rejection reason names the
  configured allowed domains (or states that the allowlist is empty); the
  rejected addresses travel in the detail field, never inside the reason.
- The STARTTLS server certificate is always verified. `GNOT_SMTP_TLS_SERVER_NAME`
  only selects which name is checked when the relay presents a name missing from
  its certificate SAN/CN; verification is never disabled.

There is no certificate or private key in the repository. A custom trust bundle
is supplied by the deploying platform (see below), and the chart's SealedSecret
values are placeholders that are encrypted offline against the target cluster.

## Token redaction in tool output

Tool results pass a central sanitizer before they reach the model or the
evidence store. It removes credential-shaped substrings:

| Pattern | Replacement |
|---|---|
| Personal access tokens with the `glpat-` prefix | `glpat-***REDACTED***` |
| Secret keys with the `sk-` prefix | `sk-***REDACTED***` |
| Password segment inside a DSN | `://user:***REDACTED***@host` |
| `password=`, `passwd=`, `pwd=` parameters | `***REDACTED***` |
| Anything after `Bearer ` | `Bearer ***REDACTED***` |

Only the password part of a DSN is masked; host and database name survive so
that diagnostics stay useful. Redaction runs before persistence, so a secret
cannot leak into stored evidence even if it appeared in a data source response.

Operational logs follow the same discipline: the migration tool logs DSNs
redacted, and database connection failures report the reason without echoing
credentials.

## Degradation matrix

The service degrades quality; it does not stop. Only the database is fatal.

| Loss | Observable state | Behaviour | Recovery |
|---|---|---|---|
| PostgreSQL | `deps.db = down`, `/readyz` 503 with `"blocking": "db"` | The only fatal dependency. The pod leaves the Service endpoints; data reads fail with errors; the process is not restarted | Automatic when the database answers again |
| LLM gateway | `deps.llm = degraded` then `down` | Investigations keep running through each role's fallback chain. A verdict produced without the primary model is marked degraded, never silently promoted. Claims that cannot be grounded remain `UNRESOLVED` | Next runs use the primary again; no restart needed |
| SMTP relay | `deps.smtp = degraded`, then `down` with a `reason` after the threshold | Messages accumulate in the outbox and are retried with backoff; after the attempt ceiling they become dead letters and need a manual requeue | Automatic drain resumes when the relay answers |
| Loki / Prometheus / Tempo (query APIs) | Corresponding tool calls fail or report absence | Investigation continues with the remaining data sources; a claim supported only by the lost source is reported as unproven rather than invented | Queries succeed again on the next run |
| OTel collector | One startup warning; export disabled | Spans are kept in memory, so `traceId` and `spanId` still correlate logs. Metrics and logs are unaffected | Exporter reconnects on the next process start unless the endpoint itself was wrong |
| Identity provider (JWKS endpoint) | Cached keys keep validating | Already issued tokens continue to work while the cached key set is valid. New logins fail until the provider is back | Automatic on the next successful refresh |

The design rule behind the table: an outage costs freshness and completeness of
evidence, and that loss must be visible in the dependency map, in the
`/healthz` reason field and in the metrics — never hidden behind a plausible
answer.

## Bring your own CA

The runtime image is distroless and ships only the public trust store. When the
backend must reach HTTPS endpoints signed by a private CA, give the pod a
bundle. Setting `SSL_CERT_FILE` replaces the **whole** Go trust pool, so the
bundle must contain every root the service needs, including public ones if the
same pod also talks to public endpoints.

Two schemes, in precedence order:

1. Reference a ConfigMap that already exists in the cluster (primary; nothing is
   rendered by the chart):

```bash
kubectl -n gnothective create configmap gnothective-ca \
  --from-file=ca-bundle.crt=./ca-bundle.crt

helm upgrade --install gnothective ./helm/gnothective \
  --namespace gnothective \
  -f ./values.yaml \
  --set caBundle.enabled=true \
  --set caBundle.existingConfigMap=gnothective-ca
```

2. Supply the PEM inline; the chart renders the ConfigMap:

```bash
helm upgrade --install gnothective ./helm/gnothective \
  --namespace gnothective \
  -f ./values.yaml \
  --set caBundle.enabled=true \
  --set-file caBundle.pem=./ca-bundle.crt
```

`caBundle.key` (default `ca-bundle.crt`) is simultaneously the ConfigMap key,
the mounted file name and the file `SSL_CERT_FILE` points at. A rotated bundle
needs a new pod: the Go trust pool is built once per process. The Deployment
hashes only the chart-rendered ConfigMap; for a bundle referenced through
`existingConfigMap`, restart the workload yourself after the ConfigMap changes.

Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
