//go:build openapi

// fixtures_test.go — OpenAPI fixtúry brány (AK2 dôkaz).
//
// Fixtúry sú Go string literály, NIE súbory v testdata/: AI-marking
// (EU AI Act Art. 50, AGENTS.md) vyžaduje označenie v každom súbore,
// JSON formát komentár neunesie → literál ho niesť môže a výnimka
// na testdata súbory nie je potrebná.
//
// Fixtúry sa líšia JEDNÝM defektom, pričom defekty pokrývajú obe vrstvy
// validateSpec: dangling $ref (loader) a duplicitné operationId (validátor).
// Test tak dokazuje, že zlyhanie neprináša len nekorektný parser.
package openapivalidate

// fixtureValid — minimálny PLATNý OpenAPI 3.1 dokument. Tvar
// napodobňuje kontrakt, ktorý má requirement (#42) produkovať: health probe
// + chybové telo RFC 9457 (application/problem+json) cez $ref.
const fixtureValid = `{
  "openapi": "3.1.0",
  "info": {
    "title": "gnothective gate fixture",
    "version": "1.0.0"
  },
  "servers": [
    { "url": "http://127.0.0.1:8080" }
  ],
  "paths": {
    "/healthz": {
      "get": {
        "operationId": "getHealthz",
        "summary": "Liveness probe",
        "responses": {
          "204": { "description": "service is alive" },
          "default": {
            "description": "error envelope (RFC 9457)",
            "content": {
              "application/problem+json": {
                "schema": { "$ref": "#/components/schemas/Problem" }
              }
            }
          }
        }
      }
    }
  },
  "components": {
    "schemas": {
      "Problem": {
        "type": "object",
        "required": ["type", "status"],
        "properties": {
          "type": { "type": "string" },
          "status": { "type": "integer" },
          "detail": { "type": "string" }
        }
      }
    }
  }
}`

// fixtureBrokenRef — ten istý dokument s JEDNÝM defektom: $ref ukazuje na
// neexistujúcu schému (chýbajúci #/components/schemas/Problem). JSON je
// inak platné, takže zlyhanie musí pochádzať od validátora/referencií.
const fixtureBrokenRef = `{
  "openapi": "3.1.0",
  "info": {
    "title": "gnothective gate fixture",
    "version": "1.0.0"
  },
  "servers": [
    { "url": "http://127.0.0.1:8080" }
  ],
  "paths": {
    "/healthz": {
      "get": {
        "operationId": "getHealthz",
        "summary": "Liveness probe",
        "responses": {
          "204": { "description": "service is alive" },
          "default": {
            "description": "error envelope (RFC 9457)",
            "content": {
              "application/problem+json": {
                "schema": { "$ref": "#/components/schemas/Problem" }
              }
            }
          }
        }
      }
    }
  },
  "components": {
    "schemas": {
      "Unused": {
        "type": "object",
        "required": ["type", "status"],
        "properties": {
          "type": { "type": "string" },
          "status": { "type": "integer" },
          "detail": { "type": "string" }
        }
      }
    }
  }
}`

// fixtureBrokenDuplicateOpID — dokument, ktorý SA NAČÍTATE (všetky $ref
// sedia), ale porušuje kontrakt: dva operationy s rovnakým operationId.
// Chytá ho až doc.Validate → test dokazuje vrstvu validátora, nie len loader.
const fixtureBrokenDuplicateOpID = `{
  "openapi": "3.1.0",
  "info": {
    "title": "gnothective gate fixture",
    "version": "1.0.0"
  },
  "servers": [
    { "url": "http://127.0.0.1:8080" }
  ],
  "paths": {
    "/healthz": {
      "get": {
        "operationId": "getProbe",
        "summary": "Liveness probe",
        "responses": {
          "204": { "description": "service is alive" }
        }
      }
    },
    "/readyz": {
      "get": {
        "operationId": "getProbe",
        "summary": "Readiness probe",
        "responses": {
          "204": { "description": "service is ready" }
        }
      }
    }
  }
}`

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
