// GET /openapi.json — OpenAPI 3.1 dokument servírovaný priamo z binárky
// (kontrakt servírovaný priamo z binary, Swagger UI na /docs bez CDN).
//
// Dokument žije ako Go raw-string konštanta, NIE ako .json súbor (JSON
// neunesie komentár, takže by sa nedalo označovať podľa EU AI Act;
// značenie musí svedčiť priamo pri kontrakte). Obsluha aj CI brána
// (ci/openapi-validate) pracujú s tou istou konštantou → žiadny drift
// medzi „čo validujeme" a „čo dostane klient".
//
// Mapa endpointov = štyri vrstvy podľa RBAC. Metódy, cesty
// aj filtre sa PREBERAJÚ EXAKTNE zo zdroja pravdy; pridaním `x-status`
// dokument hovorí pravdu o aktuálnej montáži (server.go routes()):
//   - implemented = cesta je v runtime zaregistrovaná,
//   - planned     = v kontrakte je, v runtime NIE (404) — žiadne fake huby,
//     kultúra: poctivejšia je otvorená neprítomnosť.
//
// `x-required-role` deklaruje RBAC kontrakt, ktorý je reálne VYNÚTENÝ
// (OIDC validácia + RequireLevel v protectRead/protectMutating
// reťazci cmd montáže — 401 bez Bearer tokenu, 403 pri nedostatočnej role).
// Konvencie RFC 9457 a kursorovej paginácie sú zopakované
// v info.description, aby ich agent čítal priamo zo stroja čitateľného
// kontraktu.
//
// Rozsah tela strážia testy (maxServedSpecBytes 4 MiB = parita s bránou
// ci/openapi-validate gate.go maxSpecBytes); handler sám krátenie nerobí —
// dokument je fixný a testovaný, skrátená odpoveď by bola klamstvo.
package api

import "net/http"

// maxServedSpecBytes — strop veľkosti OpenAPI dokumentu (parita s bránou
// ci/openapi-validate, gate.go: maxSpecBytes = 4 << 20).
const maxServedSpecBytes = 4 << 20

// openapiSpec — kompletný OpenAPI 3.1 kontrakt služby (jediný zdroj).
const openapiSpec = `{
  "openapi": "3.1.0",
  "info": {
    "title": "gnothective API",
    "version": "1.0.0",
    "x-service": {
      "name": "gnothective",
      "namespace": "gnothective",
      "service-name": "gnothective-backend"
    },
    "description": "gnothective — API-first microservice for incident detection, triage and investigation. Conventions that hold for the whole contract:\n\n - Versions: the /api/v1 prefix; a breaking change ships as a parallel /api/v2, never as a mutation of v1.\n - IDs: UUIDv7 (time-sortable). Times: RFC 3339, always UTC.\n - Pagination: keyset ?limit=50&cursor=... (limit max 200); the cursor is base64(HMAC of filter+sort+position)); response {items[], next_cursor, total_estimate}. Offset is intentionally absent — the feed mutates.\n - Sort: ?sort=-field, the - prefix means descending.\n - Errors: RFC 9457 application/problem+json; 401 + WWW-Authenticate; 403 returns required_role; validation errors return errors[] with per-field hints so an agent can correct itself without human intervention.\n - Idempotency: mutating POSTs accept Idempotency-Key (24 h dedup window); without the header the request is processed normally.\n - Actions: only imperative sub-resources (/investigate, /cancel, /acknowledge); no GET with a side effect.\n - Navigation: _links.self/next in every list.\n\nRBAC: every operation declares x-required-role (guest < viewer < editor < admin, a higher role inherits the lower one). The declared bearerAuth security scheme is enforced: clients MUST send Authorization: Bearer <JWT> (OIDC validation + RBAC middleware + per-subject rate limits); a missing or invalid token is 401 with WWW-Authenticate, an insufficient role is 403 with required_role. Waiting for an investigation verdict is a polling contract (GET /api/v1/investigations/{id} every 30 s, ETag 304, max 40 min); SSE only carries live progress.\n\n - ETag: every GET operation of layer 1 (anomalies, problems, investigations, report, flows, acknowledgements, stats) returns a strong ETag validator (RFC 7232); If-None-Match returns 304 with an empty body and the ETag header again.\n - Filter reduction: GET /api/v1/anomalies does not offer the service/entity filters — the anomaly record has no such column (affected_service was intentionally left out; source is the source family, not an affected service). Supported filters are flow/level/since/until; service/entity return only when the schema allows them."
  },
  "paths": {
    "/healthz": {
      "get": {
        "operationId": "getHealthz",
        "summary": "Kube liveness probe plus dependency and outbox aggregate",
        "description": "Process liveness: always 200 while the process lives — it NEVER fails on external dependencies (that is /readyz, which fails only when the database is down: an outage degrades quality, never stops the service). The body additionally carries the dependency aggregate (db|loki|llm|keycloak|smtp) and the outbox fields: outbox_depth = pending rows, oldest_pending_seconds = age of the oldest pending row, pending_count = badge-relevant count. The deps/outbox_* fields are omitted when the aggregate is not mounted (minimal binary). Bodies ALWAYS carry the identity of the running build (build_sha, build_time, schema_version; 'unknown' for builds without ldflags) — without it an operator cannot tell that an old image runs in the cluster (demo 2026-10-21: ccedec0f was running while the fix was already merged). Bodies also carry the delivery-outage evidence: 'reason' (continuing delivery outage above the threshold) and 'dead_letter_count' (notifications in the terminal dead-letter after N attempts) — the same values feed the admin outbox card and the global GUI banner.",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Process is alive; liveness does not check dependencies. Optional fields carry the dependency aggregate and the outbox surface.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "status": { "type": "string" },
                    "service": { "type": "string" },
                    "build_sha": {
                      "type": "string",
                      "description": "Full commit SHA of the running image (ldflag -X domain.ServiceBuildSHA=${CI_COMMIT_SHA}; comparable with the docker label org.opencontainers.image.revision and 'git rev-parse HEAD'). 'unknown' for builds without ldflags.",
                      "example": "9eb3bc5e1f0a2b3c4d5e6f708192a3b4c5d6e7f8"
                    },
                    "build_time": {
                      "type": "string",
                      "description": "Build commit time (ldflag -X domain.ServiceBuildTime=${CI_COMMIT_TIMESTAMP}, RFC 3339). 'unknown' for builds without ldflags.",
                      "example": "2026-10-25T08:38:42Z"
                    },
                    "schema_version": {
                      "type": "string",
                      "description": "Highest migration the binary knows from the embedded FS (the same source the boot guard compares with the live database at startup). 'unknown' when the seam is not mounted.",
                      "example": "32"
                    },
                    "deps": {
                      "type": "object",
                      "description": "Dependency status: name (db|loki|llm|keycloak|smtp) → ok|degraded|down|unknown. Absent when the aggregate is not mounted.",
                      "additionalProperties": { "type": "string" }
                    },
                    "outbox_depth": {
                      "type": "integer",
                      "description": "Number of pending delivery-queue rows (same value as the gnothective_outbox_depth gauge)."
                    },
                    "oldest_pending_seconds": {
                      "type": "number",
                      "description": "Age of the oldest pending row in seconds; 0 for an empty queue."
                    },
                    "pending_count": {
                      "type": "integer",
                      "description": "Badge-relevant count of unprocessed messages (the data source of the GUI badge)."
                    },
                    "reason": {
                      "type": "string",
                      "description": "Human-readable reason of a CONTINUING delivery outage, e.g. 'smtp unreachable >5m (since 2026-10-27T20:00:00Z)'. The field is absent when no outage exceeded the GNOT_SMTP_DEGRADED_AFTER threshold — an empty string is never sent, so 'reason' means escalation, not noise. Source for the operator and for the GUI banner.",
                      "example": "smtp unreachable >5m (od 2026-10-27T20:00:00Z)"
                    },
                    "dead_letter_count": {
                      "type": "integer",
                      "description": "Number of notification messages that ended in the terminal dead_letter state after N attempts (GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS, default 5). 0 is an explicit, measurable value (no terminal failure), not a missing field. The same aggregate feeds the admin outbox card and the global 'notifications are not being delivered' banner."
                    }
                  }
                }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/readyz": {
      "get": {
        "operationId": "getReadyz",
        "summary": "Kube readiness gate plus dependency aggregate (fails only when the database is down)",
        "description": "Process readiness: the gate fails ONLY when the database is down (the single fatal dependency; an unreachable Loki or an unfetched JWKS never fails readiness — degradation is reported in the body). A decision, not a forensic trace: 200 = K8s adds the pod to endpoints, 503 = K8s removes it (NOT a restart; the pod returns after the database heals). Bodies carry the dependency aggregate (db|loki|llm|keycloak|smtp) identical to /healthz (operator visibility); the 503 body additionally carries the blocking field naming the database as the gate-blocking dependency (only-DB semantics). The blocking and deps fields are absent when the aggregate is not mounted (minimal binary) — then the 503 response is 'unknown' (never falsely green).",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Ready: the gate is open, K8s adds the pod to endpoints. Bodies carry the dependency aggregate (deps) and the outbox surface, the same shape as /healthz.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "status": { "type": "string", "example": "ready" },
                    "service": { "type": "string" },
                    "deps": {
                      "type": "object",
                      "description": "Dependency status: name (db|loki|llm|keycloak|smtp) → ok|degraded|down|unknown. Absent when the aggregate is not mounted.",
                      "additionalProperties": { "type": "string" }
                    },
                    "blocking": { "type": "string", "description": "Gate-blocking dependency; empty = ready (200).", "example": "" }
                  }
                }
              }
            }
          },
          "503": {
            "description": "Not ready — database down (the only readiness-blocking dependency). Bodies carry the dependency aggregate and blocking=db (only-DB semantics); when the seam is not mounted, blocking=unknown.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "status": { "type": "string", "example": "not-ready" },
                    "service": { "type": "string" },
                    "deps": {
                      "type": "object",
                      "description": "Dependency status (db|loki|llm|keycloak|smtp → ok|degraded|down|unknown); absent without the mounted aggregate.",
                      "additionalProperties": { "type": "string" }
                    },
                    "blocking": { "type": "string", "description": "Gate-blocking dependency: db when the database is down, unknown when the seam is not mounted.", "example": "db" }
                  }
                }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/version": {
      "get": {
        "operationId": "getVersion",
        "summary": "Service version, commit and build date",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Identity of the running build (the version string is injected via -ldflags). build_sha/build_time/schema_version are comparable with image docker labels and 'git rev-parse HEAD'; 'unknown' for builds without ldflags.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "properties": {
                    "service": { "type": "string" },
                    "version": { "type": "string" },
                    "go": { "type": "string" },
                    "build_sha": {
                      "type": "string",
                      "description": "Full commit SHA of the running image (ldflag -X domain.ServiceBuildSHA=${CI_COMMIT_SHA}). 'unknown' for builds without ldflags.",
                      "example": "9eb3bc5e1f0a2b3c4d5e6f708192a3b4c5d6e7f8"
                    },
                    "build_time": {
                      "type": "string",
                      "description": "Build commit time (ldflag -X domain.ServiceBuildTime=${CI_COMMIT_TIMESTAMP}, RFC 3339). 'unknown' for builds without ldflags.",
                      "example": "2026-10-25T08:38:42Z"
                    },
                    "schema_version": {
                      "type": "string",
                      "description": "Highest migration the binary knows from the embedded FS (the boot-guard source). 'unknown' when the seam is not mounted.",
                      "example": "32"
                    }
                  }
                }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/metrics": {
      "get": {
        "operationId": "getMetrics",
        "summary": "Prometheus export — intentionally unauthenticated (scrape convention)",
        "description": "The missing authentication is a scrape convention: access only from the monitoring namespace (NetworkPolicy plus strict mTLS peer authentication). Metrics are redacted — no entity names or content, aggregates only.",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Prometheus text export (aggregates, redacted).",
            "content": {
              "text/plain; version=0.0.4; charset=utf-8": {
                "schema": { "type": "string" }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/meta": {
      "get": {
        "operationId": "getMeta",
        "summary": "Machine-readable service self-description",
        "description": "Machine-readable catalogue: name/version, capabilities, roles and links (openapi.json, docs). An LLM agent learns here what the service can do, without human documentation.",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Catalogue of service capabilities and roles.",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/MetaResponse" }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/openapi.json": {
      "get": {
        "operationId": "getOpenapiJson",
        "summary": "OpenAPI 3.1 document of this service",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Tento dokument (OpenAPI 3.1, JSON).",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/docs": {
      "get": {
        "operationId": "getDocs",
        "summary": "Swagger UI (embedded, bez CDN)",
        "description": "Vendored Swagger UI assets embedded in the binary (go:embed), no external CDN.",
        "x-required-role": "guest",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Swagger UI HTML page loading /openapi.json from the same binary.",
            "content": {
              "text/html": {
                "schema": { "type": "string" }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/anomalies": {
      "get": {
        "operationId": "listAnomalies",
        "summary": "Overview of ingested findings",
        "description": "Fixed ordering ts DESC, id DESC (keyset pagination; the sort parameter is not declared). The service/entity filters are REDUCED — the anomaly store has no such column (see info.description); supported filters are flow/level/since/until.",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "flow", "in": "query", "description": "Filter by flow name (case-insensitive).", "schema": { "type": "string" } },
          { "name": "level", "in": "query", "description": "Filter by finding level (critical|high|medium|low, exact match).", "schema": { "type": "string" } },
          { "name": "since", "in": "query", "description": "Lower time bound (RFC 3339 UTC).", "schema": { "type": "string", "format": "date-time" } },
          { "name": "until", "in": "query", "description": "Upper time bound (RFC 3339 UTC, half-open window).", "schema": { "type": "string", "format": "date-time" } },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of findings in the {items[], next_cursor, total_estimate} envelope.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/anomalies/{id}": {
      "get": {
        "operationId": "getAnomalyById",
        "summary": "Full anomaly record plus a link to the derived problem",
        "description": "raw is the verbatim jsonb event record; problem_id/_links.problem are omitted while the fingerprint has no problem yet (an empty link would be a lie).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the finding.", "schema": { "type": "string", "format": "uuid" } }
        ],
        "responses": {
          "200": {
            "description": "Finding detail.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/problems": {
      "get": {
        "operationId": "listProblems",
        "summary": "Triage output (problems) with filters and ordering",
        "description": "Default ordering ?sort=-first_seen_at (freshest problems first); sort=first_seen_at reverses the direction. The priority filter accepts the P-band P1..P4 (exact value) — the band is derived from priority_score inside a 7-day percentile window with a severity safety weight (equivalent to the triage band assignment). entity_host/entity_ip filter through the anchors jsonb (containment operator @>).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "priority", "in": "query", "description": "Filter by priority P-band (P1|P2|P3|P4, exact value).", "schema": { "type": "string", "enum": ["P1", "P2", "P3", "P4"] } },
          { "name": "state", "in": "query", "description": "Filter by problem state (active|stale|muted|resolved).", "schema": { "type": "string" } },
          { "name": "flow", "in": "query", "description": "Filter by flow name (through fingerprint→orbit_event, case-insensitive).", "schema": { "type": "string" } },
          { "name": "entity_host", "in": "query", "description": "Filter by entity host (anchor type=host).", "schema": { "type": "string" } },
          { "name": "entity_ip", "in": "query", "description": "Filter by entity IP (anchor type=ip).", "schema": { "type": "string" } },
          { "name": "since", "in": "query", "description": "Lower time bound (RFC 3339 UTC; first_seen >= since).", "schema": { "type": "string", "format": "date-time" } },
          { "$ref": "#/components/parameters/Sort" },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of problems in the {items[], next_cursor, total_estimate} envelope.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/problems/{id}": {
      "get": {
        "operationId": "getProblemById",
        "summary": "Problem detail: fingerprint, anchors, correlation cluster",
        "description": "Latest N occurrences (N=10, ts DESC — most recently recorded first), together with the correlation copies and their members. The ETag feed is the last_seen value: 304 holds while last_seen does not move — copies and occurrences may appear without moving it (documented mapping limitation).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the problem.", "schema": { "type": "string", "format": "uuid" } }
        ],
        "responses": {
          "200": {
            "description": "Problem detail including the latest occurrences.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/problems/{id}/occurrences": {
      "get": {
        "operationId": "listProblemOccurrences",
        "summary": "Occurrence list of the problem (anomaly IDs plus timestamps)",
        "description": "Fingerprint chronicle: ts ASC, id ASC (fixed; the sort parameter is not declared). 404 is returned for an unknown problem id; the cursor is bound to the fingerprint (a foreign cursor is a 400 scope mismatch).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the problem.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of occurrences in the {items[], next_cursor, total_estimate} envelope.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations": {
      "get": {
        "operationId": "listInvestigations",
        "summary": "Investigation list with state and verdict filters",
        "description": "Fixed ordering id DESC (UUIDv7 is chronological; the sort parameter is not declared). problem_id is the problem_cluster_id — the unit of investigation is the cluster. The verdict filter matches root_cause_status from the report (1:1 join; the keyset pagination order is unchanged).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "state", "in": "query", "description": "Filter by investigation state (new|queued|investigating|verifying|reported|closed|stalled|failed|canceled).", "schema": { "type": "string" } },
          { "name": "verdict", "in": "query", "description": "Filter by verdict (root_cause_status: PROVEN|ELIMINATED_ALL|UNRESOLVED).", "schema": { "type": "string" } },
          { "name": "problem_id", "in": "query", "description": "Filter by problem cluster (problem_cluster_id).", "schema": { "type": "string", "format": "uuid" } },
          { "name": "since", "in": "query", "description": "Lower time bound (RFC 3339 UTC; started_at >= since).", "schema": { "type": "string", "format": "date-time" } },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of investigations in the {items[], next_cursor, total_estimate} envelope.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations/{id}": {
      "get": {
        "operationId": "getInvestigationById",
        "summary": "State, hypotheses, evidence and cost of the investigation",
        "description": "The canonical wait-for-verdict contract is polling this endpoint every 30 s with an ETag (304 = nothing changed, backoff x2, max 40 min). Before a retry the reader must read the stall_reason of the previous investigation. The ETag feed is the state hash (state+attempt+finished_at+stall_reason+token_cost) — an added piece of evidence does not change the state, so the 304 is free for the poller.",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the investigation.", "schema": { "type": "string", "format": "uuid" } }
        ],
        "responses": {
          "200": {
            "description": "Investigation state with hypotheses and evidence.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations/{id}/report": {
      "get": {
        "operationId": "getInvestigationReport",
        "summary": "Final investigation report (markdown and JSON)",
        "description": "Content negotiation through the Accept header: absent or '*/*' or application/json (or application/*) → JSON; text/markdown (or text/*) without JSON → markdown; a mix of both → JSON wins; any other value → 406. 404 is returned for an unknown investigation, 409 for an existing one that has no report yet (poll until the state is reported).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the investigation.", "schema": { "type": "string", "format": "uuid" } }
        ],
        "responses": {
          "200": {
            "description": "Report in the negotiated format (application/json by default, text/markdown on request).",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              },
              "text/markdown": {
                "schema": { "type": "string" }
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "406": { "$ref": "#/components/responses/NotAcceptable" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations/{id}/stream": {
      "get": {
        "operationId": "streamInvestigation",
        "summary": "SSE live progress of the investigation",
        "description": "Server-Sent Events (text/event-stream, EventSource-compatible): the server first sends retry: 5000, then replays the history from the cursor and appends live events by polling. Holding an open stream is NOT the canonical way to wait for a verdict — that remains polling GET /{id} with an ETag. Two replay inputs exist: the after_event query parameter (seq ≥ -1) and the Last-Event-ID header (automatic on an EventSource reconnect); Last-Event-ID takes precedence over after_event. Opening the stream requires a single-use stream_ticket (401 when missing; 410 when already used, expired or bound to another subject). The emitted event subset is phase, done and error: phase = a chain transition ingest→triage→agent→verifier→report, done = a terminal state reported/failed/canceled (the server closes the stream afterwards), error = a scheduled retry after a stall (not terminal). The event types hypothesis, evidence, verdict and token_usage are declared forward-compatible; no producer emits them today and the server skips them. The connection is kept alive by a heartbeat ping every 15 s; the maximum lifetime of one stream is 45 min (bound to the ticket TTL).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the investigation.", "schema": { "type": "string", "format": "uuid" } },
          { "name": "after_event", "in": "query", "description": "Replay point: after a reconnect, events with a sequence ID after this cursor are delivered (seq ≥ -1; -1 = the whole history).", "schema": { "type": "integer" } },
          { "name": "stream_ticket", "in": "query", "required": true, "description": "Single-use stream ticket: bound to this investigation and subject, TTL 45 min, single-use (revoked after use). Missing → 401; used, expired or cross-bound → 410. The route is also behind Bearer auth (viewer+), so the client sends both the token and the ticket; tickets are minted by the ticket store (the production mint endpoint is not part of the routes).", "schema": { "type": "string", "format": "uuid" } },
          { "name": "Last-Event-ID", "in": "header", "description": "Resume cursor from an EventSource reconnect (the sequence ID of the last received event); it takes precedence over the after_event query parameter.", "required": false, "schema": { "type": "integer" } }
        ],
        "responses": {
          "200": {
            "description": "Open SSE stream of investigation events (text/event-stream).",
            "content": {
              "text/event-stream": {
                "schema": { "type": "string" }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "401": { "$ref": "#/components/responses/Unauthorized" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "410": { "$ref": "#/components/responses/Gone" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/flows": {
      "get": {
        "operationId": "listFlows",
        "summary": "Inventory of CONDITION flows (single view: inventory ∪ acknowledgement)",
        "description": "The ETag is a snapshot hash: the inventory has no updated_at, so the validator hashes the filter+sort fingerprint and the serialized page — a 304 is returned exactly when the body would be byte-identical.",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "category", "in": "query", "description": "Filter by flow category.", "schema": { "type": "string" } },
          { "name": "muted", "in": "query", "description": "Filter by muted state.", "schema": { "type": "boolean" } },
          { "$ref": "#/components/parameters/Sort" },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of the flow inventory.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/FlowListEnvelope" }
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/flows/{name}": {
      "get": {
        "operationId": "getFlowByName",
        "summary": "Flow profile: daily volume, noise ratio, acknowledgement state",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "description": "Canonical flow name.", "schema": { "type": "string" } }
        ],
        "responses": {
          "200": {
            "description": "Profile of a single flow including its acknowledgement state.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/FlowItem" }
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/flows/{name}/acknowledge": {
      "post": {
        "operationId": "flowAcknowledge",
        "summary": "Mute the flow for the TTL (FlowAcknowledgement)",
        "description": "200 rather than 201: the state of an existing flow is mutated, and repeating the call legitimately extends the TTL. The TTL is enforced by the server (default 24 h, max 168 h). The flow name is not verified against the inventory — the acknowledgement state survives a restart, the inventory does not.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "description": "Canonical flow name.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "description": "Optional body: without it the server defaults apply.",
          "content": {
            "application/json": {
              "schema": { "$ref": "#/components/schemas/FlowAcknowledgeRequest" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Acknowledgement state of the flow after the mutation.",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/FlowAck" }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/flows/{name}/rearm": {
      "post": {
        "operationId": "flowRearm",
        "summary": "Re-arm — early cancellation of the flow mute",
        "description": "Idempotent by target state: an already active flow returns the active state (not 409).",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "name", "in": "path", "required": true, "description": "Canonical flow name.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "description": "Optional body: an empty body is a valid intervention.",
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "created_by": { "type": "string", "description": "Operator identity in the audit trail: the subject of the verified OIDC token; without a mounted authenticator the constant marker unauthenticated-api is used as a fallback." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Flow ack state after re-arm.",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/FlowAck" }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/acknowledgements": {
      "get": {
        "operationId": "listAcknowledgements",
        "summary": "Active acknowledgements and mutes",
        "description": "CANONICAL path for active acknowledgements. Only valid acknowledgements are returned (expires_at > now), ordered by expires_at ASC, id (fixed). The items deliberately carry no _links: there is no GET for a single acknowledgement (deletion arrives with a later layer).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "kind", "in": "query", "description": "Filter by acknowledgement kind (flow|problem).", "schema": { "type": "string", "enum": ["flow", "problem"] } },
          { "name": "expires_before", "in": "query", "description": "Only acknowledgements ending before the instant (RFC 3339 UTC, strictly <).", "schema": { "type": "string", "format": "date-time" } },
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of active acknowledgements in the {items[], next_cursor, total_estimate} envelope.",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/stats": {
      "get": {
        "operationId": "getStats",
        "summary": "Daily summaries: new problems, verdicts, token cost, queue depth",
        "description": "Observability without budget quotas: queue depth, concurrency slider and an ETA for draining the backlog. WINDOW: ?days=1..30 (default 14), anchored to UTC midnight — the tiles correlate with the UTC day of the aggregates. verifier.pass_rate is omitted until the domain defines the set of pass values of verifier_verdict (the coverage fields stay truthful without it). backlog_eta is omitted when the queue does not grow at a drainable rate (a fake ETA is a worse lie than an honest absence). ETag = content hash of the response.",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "days", "in": "query", "description": "Window size in days (default 14, max 30).", "required": false, "schema": { "type": "integer", "minimum": 1, "maximum": 30, "default": 14 } }
        ],
        "responses": {
          "200": {
            "description": "Daily operations summary (window window_from..window_to).",
            "headers": { "ETag": { "$ref": "#/components/headers/ETag" } },
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/StatsResponse" }
              }
            }
          },
          "304": { "$ref": "#/components/responses/NotModified" },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations/{id}/feedback": {
      "post": {
        "operationId": "postInvestigationFeedback",
        "summary": "Human feedback on a closed investigation (editor+)",
        "description": "Extends the service memory: rating plus a root-cause correction.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the investigation.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "required": ["rating"],
                "properties": {
                  "rating": { "type": "string", "enum": ["confirmed", "incorrect", "partial"] },
                  "corrected_root_cause": { "type": "string" },
                  "note": { "type": "string" },
                  "evidence": { "type": "array", "items": {} }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Feedback recorded.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/problems/{id}/investigate": {
      "post": {
        "operationId": "investigateProblem",
        "summary": "Manually start an investigation of the problem",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the problem.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "responses": {
          "200": {
            "description": "The investigation was accepted for processing.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/investigations/{id}/cancel": {
      "post": {
        "operationId": "cancelInvestigation",
        "summary": "Stop a running investigation",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the investigation.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "responses": {
          "200": {
            "description": "The investigation was stopped.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/problems/{id}/acknowledge": {
      "post": {
        "operationId": "acknowledgeProblem",
        "summary": "Mute the problem (FlowAcknowledgement, server-enforced TTL)",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the problem.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "content": {
            "application/json": {
              "schema": { "$ref": "#/components/schemas/FlowAcknowledgement" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Problem muted (acknowledgement accepted).",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/acknowledgements/{id}": {
      "delete": {
        "operationId": "deleteAcknowledgement",
        "summary": "Re-arm — early cancellation of the acknowledgement",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the acknowledgement.", "schema": { "type": "string", "format": "uuid" } }
        ],
        "responses": {
          "200": {
            "description": "Acknowledgement cancelled; the flow or problem emits signals again.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/clusters/{id}/split": {
      "post": {
        "operationId": "splitCluster",
        "summary": "Split a cluster — move member instances to a target or a new cluster",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 identifier of the source cluster whose members are moved.", "schema": { "type": "string", "format": "uuid" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": { "$ref": "#/components/schemas/ClusterSplitRequest" }
            }
          }
        },
        "responses": {
          "201": {
            "description": "A NEW target cluster was created; members were moved from the source (target_cluster_id empty).",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/ClusterSplitResponse" }
              }
            }
          },
          "200": {
            "description": "Members were moved into an existing target cluster (target_cluster_id supplied).",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/ClusterSplitResponse" }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/config/triage": {
      "get": {
        "operationId": "getTriageConfig",
        "summary": "L1–L5 parametre triage (routing, penalty weights, recurrence okno)",
        "x-required-role": "editor",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Current triage configuration.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      },
      "put": {
        "operationId": "putTriageConfig",
        "summary": "Set the L1–L5 triage parameters",
        "x-required-role": "editor",
        "x-status": "implemented",
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": { "type": "object" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Triage configuration stored.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/config/models": {
      "get": {
        "operationId": "getModelsConfig",
        "summary": "Paleta modelov, role sub-agentov, budgety, reasoning-effort",
        "x-required-role": "editor",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Current model configuration.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      },
      "put": {
        "operationId": "putModelsConfig",
        "summary": "Set the model palette and sub-agent roles",
        "x-required-role": "editor",
        "x-status": "implemented",
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": { "type": "object" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Model configuration stored.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/config/notifications": {
      "get": {
        "operationId": "getNotificationsConfig",
        "summary": "Two-tier notification rules and recipients",
        "x-required-role": "editor",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Current notification configuration.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      },
      "put": {
        "operationId": "putNotificationsConfig",
        "summary": "Set the two-tier rules and recipients",
        "x-required-role": "editor",
        "x-status": "implemented",
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": { "type": "object" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Notification configuration stored.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/config/mute-rules": {
      "get": {
        "operationId": "listMuteRules",
        "summary": "List of mute rules",
        "description": "The full list of configuration-layer mute rules (service/flow/severity/window + TTL + permanent). A plain array without cursor pagination: a configuration object has a bounded small volume, and a cursor HMAC would be pointless here — moreover, without GNOT_CURSOR_HMAC_KEY the route would return 500, breaking the configuration endpoint. Reading is bounded by a cap of 500 items — above the cap the list is truncated, this is not pagination. Always an array (never null): an empty list means no mute rule exists.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Zoznam mute pravidiel.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "array",
                  "items": { "$ref": "#/components/schemas/MuteRule" }
                }
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      },
      "post": {
        "operationId": "createMuteRule",
        "summary": "Create a mute rule",
        "description": "Creates a new mute rule. 201 Created (a resource with its own id comes into existence, unlike acknowledge/rearm which mutate flow state → 200). The TTL is enforced by the server: absent = default 24 h, max 168 h (the normative cap, not an environment default); a value above the cap is 422, an invalid shape is 400. permanent requires the admin role → a non-admin gets 403 required_role=admin (RBAC enforced by middleware). When the authenticator is not mounted, the identity is guest, so permanent remains fail-closed 403. The body is optional (empty = default ttl 24 h plus wildcard dimensions).",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "description": "Optional body: without it the server defaults apply (ttl 24 h, wildcard).",
          "content": {
            "application/json": {
              "schema": { "$ref": "#/components/schemas/MuteRuleRequest" }
            }
          }
        },
        "responses": {
          "201": {
            "description": "Mute rule created.",
            "content": {
              "application/json": {
                "schema": { "$ref": "#/components/schemas/MuteRule" }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/config/mute-rules/{id}": {
      "delete": {
        "operationId": "deleteMuteRule",
        "summary": "Cancel a mute rule",
        "description": "Cancelling a mute is a DELETE (parallel to re-arm): both a permanent and a temporary rule are cancelled through the same path. 404 when the rule does not exist, otherwise 204 No Content (there is no GET for a single rule).",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUID mute pravidla.", "schema": { "type": "string" } }
        ],
        "responses": {
          "204": { "description": "Mute rule cancelled." },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/runtime": {
      "get": {
        "operationId": "getRuntimeConfig",
        "summary": "Konkurencia, rate limity, ingest interval",
        "x-required-role": "admin",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Current runtime profile of the service.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      },
      "put": {
        "operationId": "putRuntimeConfig",
        "summary": "Set concurrency, rate limits and ingest interval",
        "x-required-role": "admin",
        "x-status": "implemented",
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": { "type": "object" }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Runtime profile saved.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/reprocess": {
      "post": {
        "operationId": "postAdminReprocess",
        "summary": "Re-ingest Loki okna {from, to}",
        "x-required-role": "admin",
        "x-status": "implemented",
        "parameters": [
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "required": ["from", "to"],
                "properties": {
                  "from": { "type": "string", "format": "date-time" },
                  "to": { "type": "string", "format": "date-time" }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Window re-ingest accepted.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "422": { "$ref": "#/components/responses/UnprocessableEntity" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/maintenance": {
      "post": {
        "operationId": "postAdminMaintenance",
        "summary": "Maintenance mode (pauza ingestu aj agentov)",
        "x-required-role": "admin",
        "x-status": "implemented",
        "parameters": [
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "responses": {
          "200": {
            "description": "Operating mode changed.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/usage": {
      "get": {
        "operationId": "getAdminUsage",
        "summary": "Token usage per day / model / investigation",
        "description": "Observability, not a quota: spending budgets were abolished, so the usage name tells the truth and no budget is enforced.",
        "x-required-role": "admin",
        "x-status": "implemented",
        "responses": {
          "200": {
            "description": "Usage at the requested granularity (day / model / investigation).",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/audit": {
      "get": {
        "operationId": "getAdminAudit",
        "summary": "Mutation audit log (who, what, when)",
        "x-required-role": "admin",
        "x-status": "implemented",
        "parameters": [
          { "$ref": "#/components/parameters/Limit" },
          { "$ref": "#/components/parameters/Cursor" }
        ],
        "responses": {
          "200": {
            "description": "Page of audit records in the {items[], next_cursor, total_estimate} envelope.",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/dead-letters": {
      "get": {
        "operationId": "getAdminDeadLetters",
        "summary": "DLQ — dropped investigations",
        "description": "Operator visibility of dropped investigations: the most recent dead_letter rows ordered by failed_at DESC, id (auto-retry exhausted or a non-transient budget). No cursor — the ListRecent repository does not support one; ?limit= 1..100, default 20. Requeue (a manual operator decision) is POST /api/v1/admin/dead-letters/{id}/requeue; there is no auto-requeue loop and no auto-delete.",
        "x-required-role": "admin",
        "x-status": "implemented",
        "parameters": [
          {
            "name": "limit",
            "in": "query",
            "description": "Page size (1..100, default 20).",
            "required": false,
            "schema": { "type": "integer", "minimum": 1, "maximum": 100, "default": 20 }
          }
        ],
        "responses": {
          "200": {
            "description": "The most recent DLQ rows in the {items[], next_cursor, total_estimate, _links} envelope; items carry id, entity_type, entity_id, reason, attempts, failed_at (RFC 3339 UTC) and payload (a JSON snapshot of the investigation).",
            "content": {
              "application/json": {
                "schema": {}
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/admin/dead-letters/{id}/requeue": {
      "post": {
        "operationId": "postAdminDeadLetterRequeue",
        "summary": "Manual requeue of a dropped investigation (DLQ)",
        "description": "An operator decision that returns a dropped investigation from dead_letter back to the queue: the investigation goes failed→queued (outside the runtime state matrix — a state repair following the recovery_resume precedent) and its attempt is reset to 1; the DLQ row REMAINS as a forensic record and carries attempts=1 plus the original reason (UpdateAttempts). The mutation is an admin action (NOT an agent tool — the frozen read-only principle for agent tools holds), writes audit_log and requires Idempotency-Key (the same key twice means the second request is 409 before the mutation, so exactly one requeue is executed). 409 also for an unknown DLQ id or for an investigation that is not failed. No auto-delete, no auto-requeue loop, no SMTP.",
        "x-required-role": "admin",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUID of the dead_letter row.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "responses": {
          "200": {
            "description": "Requeue executed: {id: DLQ row, requeued: true}. The investigation is in state queued with attempt=1; the DLQ row remains.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "requeued"],
                  "properties": {
                    "id": { "type": "string", "description": "UUID dead_letter riadku." },
                    "requeued": { "type": "boolean" }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/review-queue": {
      "get": {
        "operationId": "listReviewQueue",
        "summary": "Review queue of disputed verdicts plus calibration",
        "description": "List of review points (unproven_finding and disputed_proven) with optional status/kind filters and a bounded limit (1..200, default 50). No cursor is used: the queue is bounded and decisions shrink it, and a cursor HMAC would fail the route with 500 when GNOT_CURSOR_HMAC_KEY is unset. The response also carries calibration: confirmed/downgraded/reinvestigated and confirmed_ratio = confirmed/(confirmed+downgraded). Thresholds: above 80 % confirmations means the verifier is over-calibrated (too lenient), below 20 % means it is pointless (too strict); the target ratio is at most 30 % confirmations. An empty queue is items [] (never null). Without the deployed seam the route is not registered (404).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "status", "in": "query", "required": false, "description": "Filter stavu review bodu.", "schema": { "type": "string", "enum": ["pending", "resolved", "expired"] } },
          { "name": "kind", "in": "query", "required": false, "description": "Filter druhu review bodu.", "schema": { "type": "string", "enum": ["disputed_proven", "unproven_finding"] } },
          { "$ref": "#/components/parameters/Limit" }
        ],
        "responses": {
          "200": {
            "description": "Queue plus calibration. items is always an array; a point's optional fields are null when they do not exist (pending has no resolved_at, unproven_finding has no expires_at).",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["items", "calibration"],
                  "properties": {
                    "items": {
                      "type": "array",
                      "items": {
                        "type": "object",
                        "required": ["id", "investigation_id", "kind", "statement", "status", "created_at"],
                        "properties": {
                          "id": { "type": "string", "description": "UUIDv7 review bodu." },
                          "investigation_id": { "type": "string", "description": "UUIDv7 of the investigation the decision concerns." },
                          "kind": { "type": "string", "enum": ["disputed_proven", "unproven_finding"] },
                          "statement": { "type": "string", "description": "Text of the disputed statement or finding (audit)." },
                          "verifier_objection": { "description": "Verifier objection (disputed_proven only; null otherwise)." },
                          "contradicting_evidence_ids": { "description": "IDs of contradicting evidence from citation failures (disputed_proven only; null otherwise)." },
                          "survivors": { "description": "Snapshot of survivors [{id, evidence_ids}] (unproven_finding only; null otherwise) — the store does not interpret it, the API emits it verbatim." },
                          "status": { "type": "string", "enum": ["pending", "resolved", "expired"] },
                          "action": { "type": "string", "description": "Decision (confirm_proven|downgrade_unresolved|reinvestigate|close_as_finding); empty until the point is terminal." },
                          "actor": { "type": "string", "description": "Who decided (OIDC subject; empty until the point is terminal)." },
                          "note": { "type": "string", "description": "Why (bounded to 1024 characters; empty until the point is terminal)." },
                          "created_at": { "type": "string", "description": "RFC 3339 UTC." },
                          "expires_at": { "type": "string", "description": "RFC 3339 UTC or null (a 7-day TTL for disputed_proven only)." },
                          "resolved_at": { "type": "string", "description": "RFC 3339 UTC or null (timestamp of the terminal transition)." }
                        }
                      }
                    },
                    "calibration": {
                      "type": "object",
                      "required": ["confirmed", "downgraded", "reinvestigated", "confirmed_ratio"],
                      "properties": {
                        "confirmed": { "type": "integer", "description": "Number of disputed PROVEN verdicts confirmed by a reviewer." },
                        "downgraded": { "type": "integer", "description": "Number downgraded to UNRESOLVED." },
                        "reinvestigated": { "type": "integer", "description": "Number sent to a new run (not counted in the ratio)." },
                        "confirmed_ratio": { "type": "number", "description": "confirmed/(confirmed+downgraded); 0 without decisions. Thresholds: above 80 % means an over-calibrated verifier, below 20 % a pointless one; the target is at most 30 %." }
                      }
                    }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/review-queue/{id}/confirm": {
      "post": {
        "operationId": "postReviewQueueConfirm",
        "summary": "Confirm a disputed PROVEN verdict",
        "description": "The reviewer confirms PROVEN despite the verifier objection: the queue entry becomes resolved with action=confirm_proven plus note (why), and the report is NOT changed (PROVEN stays, the objection is rejected). Only the disputed_proven kind; any other kind is 409. Every decision writes audit_log (who/when/endpoint; EU AI Act Art. 14) — the audit runs inside the protectMutating chain. The note is at most 1024 characters.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 review bodu.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "note": { "type": "string", "description": "Why the reviewer confirmed (max 1024 characters; empty means no note)." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Decision recorded: {id, status: resolved, action: confirm_proven, investigation_id}. The report stays PROVEN.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "status", "action", "investigation_id"],
                  "properties": {
                    "id": { "type": "string" },
                    "status": { "type": "string" },
                    "action": { "type": "string" },
                    "investigation_id": { "type": "string" }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/review-queue/{id}/downgrade": {
      "post": {
        "operationId": "postReviewQueueDowngrade",
        "summary": "Downgrade a disputed PROVEN verdict to UNRESOLVED",
        "description": "The reviewer rejects PROVEN: the queue entry becomes resolved with action=downgrade_unresolved and the report root_cause_status becomes UNRESOLVED with a reason segment carrying the reviewer note (bounded to 300 characters in the segment, the whole note in review_queue.note). The queue and the report change in a single transaction — if another reviewer decided the point meanwhile, the rollback also reverts the report (no downgrade without a decision). Only the disputed_proven kind; any other kind is 409. Audit trail through protectMutating.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 review bodu.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "note": { "type": "string", "description": "Why the reviewer downgraded (max 1024 characters)." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Decision recorded: {id, status: resolved, action: downgrade_unresolved, investigation_id, report_root_cause_status: UNRESOLVED}.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "status", "action", "investigation_id", "report_root_cause_status"],
                  "properties": {
                    "id": { "type": "string" },
                    "status": { "type": "string" },
                    "action": { "type": "string" },
                    "investigation_id": { "type": "string" },
                    "report_root_cause_status": { "type": "string", "example": "UNRESOLVED" }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/review-queue/{id}/reinvestigate": {
      "post": {
        "operationId": "postReviewQueueReinvestigate",
        "summary": "Send a review point to a new investigation run",
        "description": "The reviewer requests a new, deeper run over the underlying problem cluster (valid for both unproven_finding and disputed_proven): the queue entry becomes resolved with action=reinvestigate plus a new investigation through the existing trigger seam (standard toolset in v1; an extended toolset is out of scope). Trigger-before-resolve ordering: when the trigger refuses (muted problem, running equivalent, 12 h anti-redundancy window), the queue entry REMAINS pending — a point must not claim it was sent to a new run without one; a trigger conflict is 409 with details (the running investigation plus the rest of the window). Both point kinds are allowed. Audit trail through protectMutating.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 review bodu.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "note": { "type": "string", "description": "Why the reviewer requests a new run (max 1024 characters)." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Decision recorded and a new run started: {id, status: resolved, action: reinvestigate, investigation_id, new_investigation_id}.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "status", "action", "investigation_id", "new_investigation_id"],
                  "properties": {
                    "id": { "type": "string" },
                    "status": { "type": "string" },
                    "action": { "type": "string" },
                    "investigation_id": { "type": "string" },
                    "new_investigation_id": { "type": "string", "description": "UUIDv7 of the newly created run." }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/review-queue/{id}/close": {
      "post": {
        "operationId": "postReviewQueueClose",
        "summary": "Close a valuable unproven finding as a finding",
        "description": "The reviewer closes an unproven_finding as a finding: the queue entry becomes resolved with action=close_as_finding, and the report stays UNPROVEN (close as finding). Only the unproven_finding kind; any other kind is 409. Audit trail through protectMutating.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "name": "id", "in": "path", "required": true, "description": "UUIDv7 review bodu.", "schema": { "type": "string" } },
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "note": { "type": "string", "description": "Why the reviewer closes the finding (max 1024 characters)." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Decision recorded: {id, status: resolved, action: close_as_finding, investigation_id}. The report stays UNPROVEN.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "status", "action", "investigation_id"],
                  "properties": {
                    "id": { "type": "string" },
                    "status": { "type": "string" },
                    "action": { "type": "string" },
                    "investigation_id": { "type": "string" }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/quality/arbitration": {
      "get": {
        "operationId": "getLatestQualityArbitration",
        "summary": "The latest run of the blind quality arbitration",
        "description": "The latest stored arbitration run: aggregate metrics, false_proven_ids/missed_proven_ids, the counts object, the entries array (per-investigation arbitration answers), the spot_check array (a deterministic sample plus any human verdicts) and provenance — when/by whom/with which model. The response also carries entries_count and a run block (running/started_at/started_by/last_error) so a client sees the trigger state without a second call. Optional corpus_digest filter: SHA-256 hex of the corpus (64 characters); empty means the latest run regardless of corpus. The api does not decode jsonb fields into domain types — they are emitted verbatim, so counts is an object and entries/spot_check are arrays (never an escaped string); empty values are {} / []. Without the deployed seam the route returns 404 problem+json with a hint (the route stays mounted, never a falsely working response).",
        "x-required-role": "viewer",
        "x-status": "implemented",
        "parameters": [
          { "name": "corpus_digest", "in": "query", "required": false, "description": "SHA-256 hex digest of the corpus (64 characters); empty means the latest run without a filter. An invalid shape is 400.", "schema": { "type": "string", "minLength": 64, "maxLength": 64 } }
        ],
        "responses": {
          "200": {
            "description": "The latest arbitration run plus the run block. counts is always an object, entries/spot_check and false_proven_ids/missed_proven_ids are always arrays (empty means {} / []), and started_at is null until a run has run.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["id", "created_at", "corpus_digest", "scope", "model", "schema_version", "m1a", "m1b", "m8", "false_proven_ids", "missed_proven_ids", "counts", "parse_errors", "blindness_note", "spot_check", "entries", "entries_count", "actor", "note", "run"],
                  "properties": {
                    "id": { "type": "integer", "description": "BIGSERIAL id behu (arbitration.id)." },
                    "created_at": { "type": "string", "description": "RFC 3339 UTC timestamp of the run's first write." },
                    "corpus_digest": { "type": "string", "description": "SHA-256 hex digest of the corpus the run ran over." },
                    "scope": { "type": "string", "enum": ["proven", "all"], "description": "Run scope (proven = PROVEN investigations only, all = non-PROVEN as well)." },
                    "model": { "type": "string", "description": "Arbiter model that performed the run." },
                    "schema_version": { "type": "integer", "description": "Verzia tvaru arbitration fixture." },
                    "m1a": { "type": "number", "description": "M1a podiel (citation integrity)." },
                    "m1b": { "type": "number", "description": "M1b podiel (single survivor)." },
                    "m8": { "type": "number", "description": "M8 podiel (elimination counter evidence)." },
                    "false_proven_ids": { "type": "array", "items": { "type": "string" }, "description": "PROVEN investigations the arbiter marked as false proven (always an array)." },
                    "missed_proven_ids": { "type": "array", "items": { "type": "string" }, "description": "Non-PROVEN investigations the arbiter marked as true proven (scope=all only; always an array)." },
                    "counts": { "type": "object", "description": "ArbitrationCounts snapshot verbatim (entries, proven_entries, non_proven_entries, true_proven, false_proven, missed_proven, citation_integrity_pass, elimination_counter_evidence_pass)." },
                    "parse_errors": { "type": "integer", "description": "Number of unparsable arbiter answers (auditability, not interpretation)." },
                    "blindness_note": { "type": "string", "description": "Note on blindness to the model that produced the report (the v1 corpus does not record it)." },
                    "spot_check": { "type": "array", "items": { "description": "Sample id or an object carrying a human verdict (the store does not interpret the content, the api emits it verbatim)." }, "description": "Deterministic sample plus any human verdicts (always an array)." },
                    "entries": { "type": "array", "items": { "type": "object", "properties": { "investigation_id": { "type": "string" }, "true_proven": { "type": "boolean" }, "answers": { "type": "object", "description": "Three separate answers {citation_integrity, single_survivor, elimination_counter_evidence}, each {pass, note}." } } }, "description": "Per-investigation arbitration entries (always an array)." },
                    "entries_count": { "type": "integer", "description": "Number of entries in this run (the length of the entries array)." },
                    "actor": { "type": "string", "description": "Who recorded the run (OIDC subject or CLI actor)." },
                    "note": { "type": "string", "description": "Run writer note (empty means none)." },
                    "run": {
                      "type": "object",
                      "required": ["running", "started_at", "started_by", "last_error"],
                      "properties": {
                        "running": { "type": "boolean", "description": "True while the triggered run is in progress." },
                        "started_at": { "type": "string", "description": "RFC 3339 UTC of the last trigger start, or null (never started)." },
                        "started_by": { "type": "string", "description": "Who started the trigger (OIDC subject; empty until a trigger happened)." },
                        "last_error": { "type": "string", "description": "Last run error (empty means no error)." }
                      }
                    }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "500": { "$ref": "#/components/responses/InternalError" }
        }
      }
    },
    "/api/v1/quality/arbitration/run": {
      "post": {
        "operationId": "postQualityArbitrationRun",
        "summary": "Start a blind quality arbitration run",
        "description": "Manual trigger of an arbitration run — the API equivalent of the gnothective arbitrate CLI command. The run is accepted synchronously (200 {status:\"accepted\", model, corpus_digest}) and continues in the adapter (following the admin reprocess precedent); the run state is carried by the run block of the GET response. The body is OPTIONAL: {model, scope}; empty means adapter defaults (GNOT_ARBITER_MODEL, scope proven). scope=all is the only way to measure missed_proven_ids. Unknown fields are rejected (400). A concurrent run is 409 (a second run would overwrite the measurement), an unreadable corpus is 503 (GNOT_QUALITY_CORPUS_DIR). Every trigger writes audit_log (who/when/endpoint; EU AI Act Art. 14) — the audit runs inside the protectMutating chain. Without the deployed seam the route returns 404 problem+json with a hint.",
        "x-required-role": "editor",
        "x-status": "implemented",
        "parameters": [
          { "$ref": "#/components/parameters/IdempotencyKey" }
        ],
        "requestBody": {
          "required": false,
          "description": "Optional body: without it the adapter defaults apply (model from GNOT_ARBITER_MODEL, scope proven).",
          "content": {
            "application/json": {
              "schema": {
                "type": "object",
                "properties": {
                  "model": { "type": "string", "description": "Arbiter model (max 200 characters); empty means GNOT_ARBITER_MODEL." },
                  "scope": { "type": "string", "enum": ["proven", "all"], "description": "proven = PROVEN investigations only (default), all = non-PROVEN as well (measures missed_proven_ids)." }
                }
              }
            }
          }
        },
        "responses": {
          "200": {
            "description": "Run accepted (status=accepted); it continues asynchronously in the adapter — follow the state through the run block of GET /api/v1/quality/arbitration.",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["status", "model", "corpus_digest"],
                  "properties": {
                    "status": { "type": "string", "enum": ["accepted"] },
                    "model": { "type": "string", "description": "Model the run executes with (default from GNOT_ARBITER_MODEL)." },
                    "corpus_digest": { "type": "string", "description": "SHA-256 hex digest of the corpus the run executes over." }
                  }
                }
              }
            }
          },
          "400": { "$ref": "#/components/responses/BadRequest" },
          "403": { "$ref": "#/components/responses/Forbidden" },
          "404": { "$ref": "#/components/responses/NotFound" },
          "409": { "$ref": "#/components/responses/Conflict" },
          "500": { "$ref": "#/components/responses/InternalError" },
          "503": { "$ref": "#/components/responses/ServiceUnavailable" }
        }
      }
    }
  },
  "components": {
    "securitySchemes": {
      "bearerAuth": {
        "type": "http",
        "scheme": "bearer",
        "bearerFormat": "JWT",
        "description": "OIDC JWT from the configured realm. Validation (RS256 from JWKS, iss/aud/exp/nbf, alg-guard), RBAC enforcement (RequireLevel per x-required-role) and per-subject rate limits are implemented and active: 401 + WWW-Authenticate on a missing or invalid token, 403 + required_role on an insufficient level, 429 + Retry-After when exhausted."
      }
    },
    "parameters": {
      "Limit": {
        "name": "limit",
        "in": "query",
        "description": "Page size (default 50, max 200).",
        "required": false,
        "schema": { "type": "integer", "minimum": 1, "maximum": 200, "default": 50 }
      },
      "Cursor": {
        "name": "cursor",
        "in": "query",
        "description": "Cursor from the previous response (next_cursor). An HMAC signature over filter+sort+position — a client must not construct it itself.",
        "required": false,
        "schema": { "type": "string" }
      },
      "Sort": {
        "name": "sort",
        "in": "query",
        "description": "Ordering ?sort=-field; the - prefix means descending.",
        "required": false,
        "schema": { "type": "string" }
      },
      "IdempotencyKey": {
        "name": "Idempotency-Key",
        "in": "header",
        "description": "A 24 h dedup window. An absent header means the request is processed normally.",
        "required": false,
        "schema": { "type": "string" }
      }
    },
    "headers": {
      "ETag": {
        "description": "Strong ETag representation validator (RFC 7232). An If-None-Match request with this value returns 304 with an empty body and the ETag header repeated.",
        "schema": { "type": "string" }
      }
    },
    "responses": {
      "BadRequest": {
        "description": "Invalid request shape (parameter or body); validation errors carry errors[] with per-field hints.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "NotFound": {
        "description": "The resource does not exist or the route is not registered (a path with x-status planned is 404 at runtime).",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "NotAcceptable": {
        "description": "The Accept header matches no served format (406, RFC 9457; errors[] names the valid values).",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "NotModified": {
        "description": "The representation has not changed (If-None-Match matches the current ETag, RFC 7232). The body IS EMPTY and the ETag header is repeated — the polling contract (304 means the poller doubles its backoff).",
        "headers": { "ETag": { "$ref": "#/components/headers/ETag" } }
      },
      "Conflict": {
        "description": "Conflict with the resource state or with the idempotency key.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "Forbidden": {
        "description": "The caller lacks the required role (x-required-role). RBAC is enforced by middleware (OIDC validation + RequireLevel): 403 carries an RFC 9457 problem+json with a required_role field (canonical role name guest<viewer<editor<admin). 403 also on a permanent mute requested by a non-admin.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "UnprocessableEntity": {
        "description": "A syntactically valid shape with a value out of range, semantically out of range (for example a TTL > 168 h); errors[] names the boundary.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "InternalError": {
        "description": "Unexpected server error; the response does not expose internal details.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "ServiceUnavailable": {
        "description": "The capability is temporarily unavailable (for example the quality corpus is not readable — a missing GNOT_QUALITY_CORPUS_DIR). errors[] names the configuration to check — never a false 200.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "Unauthorized": {
        "description": "Missing or invalid authentication (OIDC validation + RBAC middleware). The response returns a WWW-Authenticate challenge (RFC 6750 Bearer) to the client. For GET /investigations/{id}/stream: a missing or empty single-use stream_ticket (a pre-auth contract) is 401 without that challenge; an invalid path parameter shape is 400, not 401.",
        "headers": {
          "WWW-Authenticate": {
            "description": "RFC 6750 Bearer challenge; realm=\"gnothective-api\", plus error=\"invalid_token\" on an invalid token. For a stream 401 (missing ticket) the header is not sent.",
            "schema": { "type": "string" }
          }
        },
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      },
      "Gone": {
        "description": "The resource was valid but is no longer available and its return is not expected (RFC 9110 §15.5.11). For GET /investigations/{id}/stream: the stream_ticket was already used (single-use), expired (a 45 min TTL) or is bound to a different investigation/subject (cross-binding) → 410; on 404 (unknown investigation) the ticket is NOT consumed.",
        "content": {
          "application/problem+json": {
            "schema": { "$ref": "#/components/schemas/Problem" }
          }
        }
      }
    },
    "schemas": {
      "MetaResponse": {
        "type": "object",
        "description": "Machine-readable service self-description — a catalogue for LLM agents.",
        "required": ["service", "version", "capabilities", "roles", "_links"],
        "properties": {
          "service": { "type": "string", "description": "Service name (domain.ServiceName)." },
          "version": { "type": "string", "description": "Verzia buildu (domain.ServiceVersion, -ldflags injection)." },
          "capabilities": {
            "type": "array",
            "description": "Platform API capabilities the contract already holds; entries with the _planned suffix are those a later task is to deliver.",
            "items": { "type": "string" }
          },
          "roles": {
            "type": "array",
            "description": "Roles in the guest ⊂ viewer ⊂ editor ⊂ admin hierarchy (a higher role inherits the lower one; only Keycloak assigns them, the API merely consumes them).",
            "items": { "type": "string" }
          },
          "_links": {
            "type": "object",
            "required": ["self", "openapi", "docs"],
            "properties": {
              "self": { "type": "string" },
              "openapi": { "type": "string" },
              "docs": { "type": "string" }
            }
          }
        }
      },
      "StatsResponse": {
        "type": "object",
        "description": "Daily operations summaries for GET /api/v1/stats. The schema is authored in this contract and every field's binding to a data source is justified per field.",
        "required": ["window_from", "window_to", "days", "queue"],
        "properties": {
          "window_from": { "type": "string", "description": "Window start (RFC 3339 UTC, UTC midnight N days ago)." },
          "window_to": { "type": "string", "description": "Window end (RFC 3339 UTC, UTC midnight after today; half-open [from, to))." },
          "days": {
            "type": "array",
            "description": "All days of the window in chronological order (ISO keys sort lexicographically and chronologically) — zero days included, so a consumer gets a contiguous window tile without gaps.",
            "items": { "$ref": "#/components/schemas/StatsDay" }
          },
          "queue": { "$ref": "#/components/schemas/StatsQueue" }
        }
      },
      "StatsDay": {
        "type": "object",
        "description": "One UTC summary tile.",
        "required": ["day", "new_problems", "verdicts", "verifier", "investigations_finished", "token_cost"],
        "properties": {
          "day": { "type": "string", "description": "UTC calendar day (YYYY-MM-DD; the same tile as date_trunc('day', … AT TIME ZONE 'UTC') in the aggregates)." },
          "new_problems": { "type": "integer", "description": "New problems per day (CountCreatedBetween; the arrival window is (from, to] — the boundary instant belongs to the previous day)." },
          "verdicts": {
            "type": "array",
            "description": "Verdict distribution per day (always-array convention).",
            "items": { "$ref": "#/components/schemas/StatsVerdictGroup" }
          },
          "verifier": { "$ref": "#/components/schemas/StatsVerifier" },
          "investigations_finished": { "type": "integer", "description": "Finished investigations per day (the finished_at tile; running ones have no closed account — deliberately excluded)." },
          "token_cost": { "type": "integer", "description": "Sum of token_cost of finished investigations per day." }
        }
      },
      "StatsVerdictGroup": {
        "type": "object",
        "description": "Group of reports per day by (root_cause_status, verifier_verdict).",
        "required": ["root_cause_status", "reports"],
        "properties": {
          "root_cause_status": { "type": "string", "description": "Root cause status (PROVEN|ELIMINATED_ALL|UNRESOLVED)." },
          "verifier_verdict": { "type": "string", "description": "Verifier verdict; omitted means a report without a verdict (NULL)." },
          "reports": { "type": "integer" }
        }
      },
      "StatsVerifier": {
        "type": "object",
        "description": "Inputs for the verifier pass-rate. pass_rate is OPTIONAL: the set of verifier_verdict values that mean pass has no producer in the domain (the column is free text and the investigation module comes later) — hardcoding a private value set would mean coding against unknown values. The coverage fields (total/verified) are truthful even without it.",
        "required": ["reports_total", "reports_verified", "reports_passed"],
        "properties": {
          "reports_total": { "type": "integer" },
          "reports_verified": { "type": "integer", "description": "Reports with some verifier verdict (coverage)." },
          "reports_passed": { "type": "integer", "description": "Reports with a pass value; 0 and undeterminable until the pass values are supplied — exact afterwards." },
          "pass_rate": { "type": "number", "description": "reports_passed / reports_total; present only when the pass values are defined." }
        }
      },
      "StatsQueue": {
        "type": "object",
        "description": "Capacity view: queue depth, slider, throughput, arrival rate, catch-up ETA.",
        "required": ["depth", "concurrency_limit", "throughput_per_hour", "arrival_rate_per_hour"],
        "properties": {
          "depth": { "type": "integer", "description": "Queue depth CountQueue (the same definition as the gnothective_queue_depth gauge)." },
          "clusterable": { "type": "integer", "description": "Queue split: instances with at least one typed host/ip/k8s anchor (correlatable); clusterable+ghost = depth." },
          "ghost": { "type": "integer", "description": "Queue split: instances without a typed anchor (anchors=[] or only svc/err); clusterable+ghost = depth." },
          "concurrency_limit": { "type": "integer", "description": "Concurrency slider GNOT_MAX_CONCURRENT (the value is changeable at runtime)." },
          "throughput_per_hour": { "type": "number", "description": "Throughput = slider / mean investigation duration (the normative triage.ThroughputPerHour definition)." },
          "arrival_rate_per_hour": { "type": "number", "description": "Queue arrivals over the last hour (CountCreatedBetween(now-1h, now]; a direct reading, NOT a monitoring EWMA)." },
          "backlog_eta": { "type": "string", "description": "Estimated queue catch-up (triage.CatchUpETA); omitted when the backlog cannot be caught up (a false ETA is a worse lie than a truthful absence)." }
        }
      },
      "FlowListEnvelope": {
        "type": "object",
        "description": "List envelope — every cursor-based list shares this shape.",
        "required": ["items", "next_cursor", "total_estimate", "_links"],
        "properties": {
          "items": {
            "type": "array",
            "items": { "$ref": "#/components/schemas/FlowItem" }
          },
          "next_cursor": {
            "type": ["string", "null"],
            "description": "Cursor of the next page; null means the end of pagination (no endless loop for an agent)."
          },
          "total_estimate": {
            "type": "integer",
            "description": "Estimate of the total number of records matching the filter — a LOWER BOUND (limit+1 sentinel), not an exact COUNT; GUI consumers must not display it as an exact count, consistently with the decision not to add COUNT over the filter."
          },
          "_links": {
            "type": "object",
            "required": ["self"],
            "properties": {
              "self": { "type": "string" },
              "next": { "type": ["string", "null"] }
            }
          }
        }
      },
      "FlowItem": {
        "type": "object",
        "description": "One row of the flow inventory (inventory ∪ ack state).",
        "required": ["name", "state", "muted", "events", "trend", "_links"],
        "properties": {
          "name": { "type": "string" },
          "flow_type": { "type": "string" },
          "category": { "type": "string" },
          "state": { "type": "string", "description": "Flow state from the inventory (for example ON/OFF/TROUBLED)." },
          "muted": { "type": "boolean", "description": "Effective mute (inventory ∪ active ack)." },
          "events": { "type": "integer" },
          "first_seen": { "type": "string", "description": "RFC 3339 UTC; omitted only for a zero time." },
          "last_seen": { "type": "string", "description": "RFC 3339 UTC." },
          "last_fingerprint": { "type": "string" },
          "trend": {
            "type": "array",
            "description": "Always an array (never null) — consumers iterate without a check.",
            "items": {}
          },
          "ack_state": { "type": "string", "description": "active|acknowledged_noise; omitted means the engine knows nothing about the flow." },
          "ack_expires_at": { "type": "string", "description": "RFC 3339 UTC." },
          "last_recheck": { "type": "string", "description": "RFC 3339 UTC — the last revalidation of the muted state." },
          "ack_reason": { "type": "string" },
          "ack_note": { "type": "string" },
          "ack_events_while_muted": { "type": "integer", "description": "Muted but not discarded: proof that a mute loses nothing." },
          "_links": {
            "type": "object",
            "required": ["self"],
            "properties": { "self": { "type": "string" } }
          }
        }
      },
      "FlowAck": {
        "type": "object",
        "description": "Flow ack state after the mutation (the response of POST acknowledge/rearm).",
        "required": ["flow", "state", "muted", "ttl_hours", "events_while_muted", "_links"],
        "properties": {
          "flow": { "type": "string" },
          "state": { "type": "string" },
          "muted": { "type": "boolean" },
          "ttl_hours": { "type": "integer" },
          "expires_at": { "type": "string", "description": "RFC 3339 UTC." },
          "acked_at": { "type": "string", "description": "RFC 3339 UTC." },
          "note": { "type": "string" },
          "created_by": { "type": "string" },
          "last_recheck": { "type": "string", "description": "RFC 3339 UTC." },
          "last_reason": { "type": "string" },
          "events_while_muted": { "type": "integer" },
          "_links": {
            "type": "object",
            "required": ["self"],
            "properties": { "self": { "type": "string" } }
          }
        }
      },
      "FlowAcknowledgeRequest": {
        "type": "object",
        "description": "Body of POST /api/v1/flows/{name}/acknowledge (an implemented contract).",
        "properties": {
          "ttl_hours": {
            "type": "integer",
            "description": "Enforced by the server: absent means the default 24 h, max 168 h; a value out of range is 422, an invalid shape is 400."
          },
          "note": { "type": "string" },
          "created_by": { "type": "string", "description": "Subject of the verified OIDC token; the unauthenticated-api fallback applies only when the authenticator is not mounted." }
        }
      },
      "MuteRuleRequest": {
        "type": "object",
        "description": "Body of POST /api/v1/config/mute-rules (an implemented contract). The body is optional — absent fields take server defaults.",
        "properties": {
          "service": { "type": "string", "description": "Match dimension; absent or empty means a wildcard (it applies to any service)." },
          "flow": { "type": "string", "description": "Match dimension; absent or empty means a wildcard." },
          "severity": { "type": "string", "description": "Match dimension; absent or empty means a wildcard. Exact match against the MaxSeverity copy (critical|high|medium|low)." },
          "starts_at": { "type": "string", "description": "Start of the rule's own UTC window (RFC 3339); absent means a window from creation." },
          "ends_at": { "type": "string", "description": "End of the rule's own UTC window (RFC 3339); absent means a window up to TTL expiry." },
          "ttl_hours": { "type": "integer", "minimum": 1, "maximum": 168, "description": "Mute duration in hours (1..168). Absent means the default 24 h (DefaultMuteTTLHours); a value above 168 is 422 (the normative MaxMuteTTLHours cap)." },
          "permanent": { "type": "boolean", "description": "Permanent mute; allowed for the admin role only. From a non-admin it is 403 with required_role=admin (RBAC enforced)." }
        }
      },
      "MuteRule": {
        "type": "object",
        "description": "Mute rule — a config-layer object. The response of both the GET list and POST create. It is NOT notification_rule (that schema is frozen).",
        "required": ["id", "ttl_hours", "permanent", "created_at"],
        "properties": {
          "id": { "type": "string", "description": "UUID pravidla." },
          "service": { "type": ["string", "null"], "description": "Match dimenzia; null = wildcard." },
          "flow": { "type": ["string", "null"], "description": "Match dimenzia; null = wildcard." },
          "severity": { "type": ["string", "null"], "description": "Match dimenzia; null = wildcard." },
          "starts_at": { "type": "string", "description": "Window start (RFC 3339 UTC); omitted means an open boundary." },
          "ends_at": { "type": "string", "description": "Window end (RFC 3339 UTC); omitted means an open boundary." },
          "ttl_hours": { "type": "integer", "description": "Mute duration (1..168)." },
          "permanent": { "type": "boolean", "description": "Permanent mute (admin only)." },
          "created_by": { "type": "string", "description": "Identity of the rule creator (auditability)." },
          "created_at": { "type": "string", "description": "Creation time (RFC 3339 UTC)." },
          "expires_at": { "type": "string", "description": "Expiry time (created_at + ttl_hours); omitted means permanent (valid until DELETE)." }
        }
      },
      "FlowAcknowledgement": {
        "type": "object",
        "description": "Problem mute (planned): the server enforces the TTL, default 24 h.",
        "properties": {
          "kind": { "type": "string" },
          "ttl_hours": { "type": "integer", "maximum": 168, "description": "max 168 h = 7 days." },
          "note": { "type": "string" }
        }
      },
      "ClusterSplitRequest": {
        "type": "object",
        "description": "Cluster split: moving member instances from the source cluster {id} to the target. Matryoshka semantics: members leave the source and enter the target (an existing one or a newly created one) — one atomic transaction. The target is determined by target_cluster_id: absent or empty means a NEW cluster is created (response 201), present means a move into an existing one (200, an unknown target is 404). The body cap is the shared 4 KiB like every mutating endpoint — roughly 100 UUIDs fit; a larger cluster must be split over several calls.",
        "required": ["member_instance_ids"],
        "properties": {
          "member_instance_ids": {
            "type": "array",
            "minItems": 1,
            "description": "Member instances (UUIDv7) to move out of the source cluster. Duplicates are silently deduplicated; an empty array is 400.",
            "items": { "type": "string", "format": "uuid" }
          },
          "target_cluster_id": {
            "type": "string",
            "format": "uuid",
            "description": "Target cluster (UUIDv7). Absent or empty means a new cluster is created (201); non-empty means a move into an existing one (200; unknown is 404)."
          }
        }
      },
      "ClusterSplitResponse": {
        "type": "object",
        "description": "Result of the cluster split.",
        "required": ["target_cluster_id", "moved", "source_remaining"],
        "properties": {
          "target_cluster_id": { "type": "string", "format": "uuid", "description": "Target cluster the members were moved into (newly created on 201, supplied on 200)." },
          "moved": { "type": "integer", "description": "Number of moved member instances (== the number of deduplicated members that were in the source)." },
          "source_remaining": { "type": "integer", "description": "Remaining number of source cluster members after the split (0 is legal — an empty source after all members moved)." }
        }
      },
      "Problem": {
        "type": "object",
        "description": "RFC 9457 error response. errors[] is an extension beyond the RFC: RFC 9457 allows additional members and gnothective requires them so an agent can correct itself.",
        "x-rfc9457-extension": "errors[] and required_role are gnothective-specific; a consumer that does not know the extension processes only type/title/status/detail.",
        "required": ["type", "title", "status"],
        "properties": {
          "type": { "type": "string", "description": "A stable error class identifier (about:blank, not a document URL)." },
          "title": { "type": "string" },
          "status": { "type": "integer" },
          "detail": { "type": "string" },
          "required_role": {
            "type": ["string", "null"],
            "description": "Canonical role required for access on a 403 RBAC denial; present on 403 only, omitted elsewhere. The name follows the canonical hierarchy (guest<viewer<editor<admin)."
          },
          "errors": {
            "type": "array",
            "description": "Per-field validation errors (400/422 only).",
            "items": { "$ref": "#/components/schemas/ErrorItem" }
          }
        }
      },
      "ErrorItem": {
        "type": "object",
        "description": "Validation error of a single field with an actionable hint.",
        "required": ["field", "hint"],
        "properties": {
          "field": { "type": "string" },
          "hint": { "type": "string", "description": "How to fix the error (boundary, allowed values, shape)." }
        }
      }
    }
  }
}
`

// handleOpenapi — GET /openapi.json: napíše dokument ako bytes (žiadne
// JSON pre-encode — konštanta UŽ JE JSON, prepisovať ho by bol zbytočný
// a chybový krok). Content-Type application/json (variant
// application/vnd.oai.openapi+json by bol tiež v súlade s konvenciou,
// zostávame pri jednoduchej a konzumentmi isto pochopnej hodnote).
//
// Registrácia je bezpodmienná: kontrakt služby nesmie závisieť od nasadených
// seamov (na rozdiel od flows/metrics) — binary bez čohokoľvek musí vedieť
// aspoň povedať, čo v ňom je, inak by CI brána (ci/openapi-validate)
// nemala čo merať.
func (s *Server) handleOpenapi(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(openapiSpec))
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (outbox drain worker + smtp deps unit + healthz dependency aggregate + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config).

// Modified by AI Kilo, used model litellm/ornith-1.5 (mute-rules OpenAPI contract — /api/v1/config/mute-rules + /{id} planned→implemented, MuteRuleRequest/MuteRule schemas, 403 Forbidden response, x-required-role editor).

// Modified by AI Kilo, used model litellm/ornith-1.5 (created_by description reworded to the creator identity; GET list description documents the cap 500).

// Modified by AI Kilo, used model litellm/glm-5.3-flash (bearerAuth description + 401 WWW-Authenticate header + Problem.required_role + 403 Forbidden description — RBAC enforced).
// Modified by AI Kilo, used model litellm/ornith-1.5 (getAdminAudit x-status planned → implemented (GET /api/v1/admin/audit), x-required-role admin, Limit+Cursor parameters).

// Modified by AI Kilo, used model litellm/glm-5.3-flash (/api/v1/investigations/{id}/feedback x-status planned → implemented; readyz stays the only planned path).

// Modified by AI Kilo, used model litellm/glm-5.3-flash (openapi path block — POST /api/v1/clusters/{id}/split, operationId splitCluster, x-required-role editor, x-status implemented, IdempotencyKey $ref, ClusterSplitRequest/ClusterSplitResponse schemas, 201+200 responses, errors 400/403/404/409/422/500; 4 KiB cap + matryoshka semantics in the description).

// Modified by AI Kilo, used model litellm/ornith-1.5 (openapi path /api/v1/admin/dead-letters GET — operationId getAdminDeadLetters, x-required-role admin, x-status implemented, limit 1..100 default 20 parameter, 200/400/500; DLQ inspection contract).
// Modified by AI Kilo, used model litellm/ornith-1.5 (openapi POST /api/v1/admin/dead-letters/{id}/requeue — operationId postAdminDeadLetterRequeue, x-role admin, x-status implemented, Idempotency-Key parameter, 200/400/403/409/500).

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (openapi /healthz + /version 200 schemas — build_sha/build_time/schema_version fields and descriptions comparable with docker labels).

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (openapi /healthz 200 — `reason` (a continuing delivery outage above the threshold, absent when healthy) and `dead_letter_count` (terminal dead-letter after N attempts, explicit 0) fields plus the operation description; the same values are read by /healthz, the admin outbox card and the GUI banner).

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
