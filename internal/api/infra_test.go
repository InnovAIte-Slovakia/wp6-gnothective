// Kontraktové testy vrstvy 0 bez parametrov: GET /healthz a GET /version
// (requirement, S9; §2.7.1).
//
// Prečo samostatný súbor a prečo vôbec (pitfall note): obe route boli
// doteraz zachytené len náhodou — ako sanitka v testoch flows/flowack
// (status 200) a v scrape kontrakte /metrics iného balíka. Nič nestriežilo
// ich telo: prázdné „service" alebo premenované kľúče by prešli a zmizla
// by jediná odpoveď, ktorú si liveness sonda aj človek prečítajú. Default
// cesta týchto rout nie je „triviálna", je to cesta bez seamov — teda
// presne tá, čo bootuje CI brána.
//
// 405 pre inú metódu už strážia flowack_test.go a flows_test.go, preto sa
// tu neopakuje: test sa viaže na default GET cestu a tvar odpovede.
package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// decodeJSONMap — telo do mapy: testuje VYŽAROVANÝ kontrakt (kľúče), nie
// Go štruktúru handleru.
func decodeJSONMap(t *testing.T, code int, body []byte) map[string]any {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (telo: %s)", code, body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, body)
	}
	return out
}

// TestHealthzDefaultPath — sonda bez parametrov a bez seamov: 200, JSON a
// obe polia telá pravdivé (status ok, identita služby).
func TestHealthzDefaultPath(t *testing.T) {
	rec := do(t, NewServer(domain.Config{Version: "test"}), http.MethodGet, "/healthz")

	body := decodeJSONMap(t, rec.Code, rec.Body.Bytes())
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json", ct)
	}
	if body["status"] != "ok" {
		t.Errorf("status = %v, chceme \"ok\"", body["status"])
	}
	if body["service"] != domain.ServiceName {
		t.Errorf("service = %v, chceme %q", body["service"], domain.ServiceName)
	}
}

// TestVersionDefaultPath — identita binárky bez parametrov: 200 a všetky tri
// polia neprázdne. „go" je dev mimo release buildu (goVer sa mení -ldflags),
// preto sa overuje len že nie je prázdne — hodnotu nemôže test poznať.
func TestVersionDefaultPath(t *testing.T) {
	rec := do(t, NewServer(domain.Config{Version: "test"}), http.MethodGet, "/version")

	body := decodeJSONMap(t, rec.Code, rec.Body.Bytes())
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json", ct)
	}
	if body["service"] != domain.ServiceName {
		t.Errorf("service = %v, chceme %q", body["service"], domain.ServiceName)
	}
	if body["version"] != domain.ServiceVersion {
		t.Errorf("version = %v, chceme %q", body["version"], domain.ServiceVersion)
	}
	if goVer, _ := body["go"].(string); goVer == "" {
		t.Error("go je prázdne — konzument nedokáže rozlíšiť build")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
