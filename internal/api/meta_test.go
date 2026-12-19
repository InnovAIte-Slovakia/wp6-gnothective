// Kontraktový test GET /api/v1/meta (requirement F-601).
//
// Katalóg je pre strojového konzumenta, preto test číta vyžarovaný JSON
// (mapy), nie Go štruktúru: overujeme kľúče kontraktu, nie to, že sa to
// preložilo.
//
// Druhá vetva (pitfall note) je guest vrstva: meta sa registruje
// bezpodmienečne, teda testuje sa AJ server bez akýchkoľvek seamov —
// presne ten, čo bootuje CI brána.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestMetaServesSelfDescription — 200 + tvar tela + exaktne odkazy.
func TestMetaServesSelfDescription(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	rec := do(t, s, http.MethodGet, "/api/v1/meta")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json", ct)
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("telo nie je platné JSON: %v", err)
	}

	if body["service"] != domain.ServiceName {
		t.Errorf("service = %v, chceme %q", body["service"], domain.ServiceName)
	}
	if body["version"] != domain.ServiceVersion {
		t.Errorf("version = %v, chceme %q", body["version"], domain.ServiceVersion)
	}

	caps, ok := body["capabilities"].([]any)
	if !ok || len(caps) == 0 {
		t.Fatalf("capabilities prázdne alebo nie sú pole: %v", body["capabilities"])
	}
	// Poradie rolí je kontrakt (hierarchia sa číta z neho).
	roles, ok := body["roles"].([]any)
	if !ok {
		t.Fatalf("roles nie sú pole: %v", body["roles"])
	}
	wantRoles := []any{"guest", "viewer", "editor", "admin"}
	if !reflect.DeepEqual(roles, wantRoles) {
		t.Errorf("roles = %v, chceme %v", roles, wantRoles)
	}

	links, ok := body["_links"].(map[string]any)
	if !ok {
		t.Fatalf("_links chýba alebo nie je objekt: %v", body["_links"])
	}
	wantLinks := map[string]string{"self": "/api/v1/meta", "openapi": "/openapi.json", "docs": "/docs"}
	for k, want := range wantLinks {
		if links[k] != want {
			t.Errorf("_links.%s = %v, chceme %q", k, links[k], want)
		}
	}
}

// TestMetaLinksResolveOnSameServer — odkazy musia viesť na skutočne
// namontované cesty tej istej binárky: /openapi.json aj /docs sa overujú
// priamo (obe sú implemented; keby ktorýkoľvek odkaz ukázal na neexistujúcu
// cestu, test padne — presne na to je).
func TestMetaLinksResolveOnSameServer(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	rec := do(t, s, http.MethodGet, "/api/v1/meta")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("meta JSON: %v", err)
	}
	self, _ := body["_links"].(map[string]any)["self"].(string)
	if self == "" {
		t.Fatal("_links.self je prázdny")
	}
	if rr := do(t, s, http.MethodGet, self); rr.Code != http.StatusOK {
		t.Errorf("GET %s (self) = %d, chceme 200", self, rr.Code)
	}
	if rr := do(t, s, http.MethodGet, "/openapi.json"); rr.Code != http.StatusOK {
		t.Errorf("GET /openapi.json (openapi link) = %d, chceme 200", rr.Code)
	}
	if rr := do(t, s, http.MethodGet, "/docs"); rr.Code != http.StatusOK {
		t.Errorf("GET /docs (docs link) = %d, chceme 200", rr.Code)
	}
}

// TestMetaIsGuestLayer — vrstva 0: bez tokena 200 A aj s hocijakým tokenom
// 200 (RBAC vynucovanie prináša requirement; meta sa nesmie tváriť chránená
// keď chránená nie je — ani náhodou).
func TestMetaIsGuestLayer(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/meta", nil)
	req.Header.Set("Authorization", "Bearer not-a-real-token")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status s tokenom = %d, chceme 200 (auth je T-604)", rec.Code)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
