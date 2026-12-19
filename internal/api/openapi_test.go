// Testy OpenAPI kontraktu (requirement §2.7.1/§2.7.2).
//
// Dva pohľady, dva dôvody:
//   - validácia kin-openapi v0.149.0 (ten istý validátor a ten istý
//     způsob volania ako CI brána ci/openapi-validate) — dokument musí
//     prejsť už tu, nie až v pipeline (AK2; U3 požiadavky 1–5),
//   - vlastné konvencie, ktoré validátor sám nekontroluje: unikátne
//     operationId (redundantné s validátorom, lacné assert navyše),
//     x-required-role na KAŽDEJ operácii, veľkosť pod paritou brány
//     (maxServedSpecBytes) a zhoda obslúženého tela s konštantou.
//
// Test je bez build tagu zámerne: CI brána beží za tagom `openapi` a
// vyžaduje DSN; tento test musí byť signálový aj pri `go test ./...`.
package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestOpenAPIDocumentValidates — kin-openapi LoadFromData + Validate s
// EnableMultiError (rovnaká dvojica ako validate.go brány). MultiError je
// nutný kvôli diagnostike: pri defekte vidíme všetky chyby naraz, nie len
// prvú zástavku.
func TestOpenAPIDocumentValidates(t *testing.T) {
	loader := openapi3.NewLoader()

	doc, err := loader.LoadFromData([]byte(openapiSpec))
	if err != nil {
		t.Fatalf("LoadFromData: %v", err)
	}
	if err := doc.Validate(t.Context(), openapi3.EnableMultiError()); err != nil {
		t.Fatalf("doc.Validate: %v", err)
	}
}

// TestOpenAPIDocumentConventions — konvencie, ktoré validátor nedokáže
// vyžadovať sám: rozmer dokumentu, unikátne operationId, x-required-role na
// každej operácii a pravdivé x-status hodnoty.
func TestOpenAPIDocumentConventions(t *testing.T) {
	if n := len(openapiSpec); n >= maxServedSpecBytes {
		t.Fatalf("dokument má %d B, strop brány je %d B", n, maxServedSpecBytes)
	}

	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData([]byte(openapiSpec))
	if err != nil {
		t.Fatalf("LoadFromData: %v", err)
	}

	const (
		extRole  = "x-required-role"
		extState = "x-status"
	)
	roles := map[string]bool{"guest": true, "viewer": true, "editor": true, "admin": true}
	states := map[string]bool{"implemented": true, "planned": true}

	seen := make(map[string]string)
	ops := 0
	for _, path := range doc.Paths.Keys() {
		item := doc.Paths.Value(path)
		for method, op := range item.Operations() {
			ops++
			if op.OperationID == "" {
				t.Errorf("%s %s: chýba operationId", method, path)
			}
			if other, dup := seen[op.OperationID]; dup {
				t.Errorf("operationId %q duplicitné: %s %s a %s", op.OperationID, method, path, other)
			}
			seen[op.OperationID] = method + " " + path

			role, ok := op.Extensions[extRole]
			if !ok {
				t.Errorf("%s %s: chýba %s", method, path, extRole)
			} else if rs, isStr := role.(string); !isStr || !roles[rs] {
				t.Errorf("%s %s: x-required-role=%v nie je platná rola", method, path, role)
			}

			state, ok := op.Extensions[extState]
			if !ok {
				t.Errorf("%s %s: chýba %s", method, path, extState)
			} else if ss, isStr := state.(string); !isStr || !states[ss] {
				t.Errorf("%s %s: x-status=%v nie je implemented|planned", method, path, state)
			}

			if op.Responses == nil || op.Responses.Len() == 0 {
				t.Errorf("%s %s: operácia bez odpovede", method, path)
			}
		}
	}
	if ops == 0 {
		t.Fatal("dokument neobsahuje ani jednu operáciu")
	}
}

// TestOpenapiHandlerServesDocument — kontrakt obsluhy: 200, Content-Type
// application/json a telo BYTES equality s konštantou (konzument musí
// dostať presne to, čo sme validujú — žiadne pre-encode, žiadny drift).
func TestOpenapiHandlerServesDocument(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	rec := do(t, s, http.MethodGet, "/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json", ct)
	}
	if got := rec.Body.String(); got != openapiSpec {
		t.Errorf("telo sa nezhoduje s konštantou (%d vs %d bajtov)", len(got), len(openapiSpec))
	}

	var probe map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &probe); err != nil {
		t.Fatalf("telo nie je platné JSON: %v", err)
	}
	if probe["openapi"] != "3.1.0" {
		t.Errorf("openapi = %v, chceme 3.1.0", probe["openapi"])
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
