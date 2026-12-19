package main

// GUI wiring unit testy (requirement, S4): guiServerOptions
// nil-seam parita (OIDCIssuer empty ⇒ nil; nil JWKS ⇒ nil — rovnaká kultúra ako
// authServerOptions) + montované GUI seamy zaregistrujú HTML route (/login 302
// na Keycloak authorize, nie 404). Žiadny live Keycloak: JWKS klient sa stavia
// BEZ Warm (verifier sa v teste nepoužije; /login len zostaví authorize URL +
// redirect, žiadna sieť). GUI route sú mimo /api/v1, takže /api/v1 bearer flow
// ostáva nedotknutý (F16).

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// guiTestJWKS — nezahriaty JWKS klient (žiadny Warm, žiadna sieť).
func guiTestJWKS(issuer string) *api.JWKSClient {
	return api.NewJWKSClient(issuer, nil, config.DefaultJWKSCacheTTL, nil)
}

// Prázdny OIDC issuer ⇒ nil (GUI seam nemontovaný, 404 parita, rovnaká spúšť
// ako authServerOptions).
func TestGuiServerOptions_NilWhenIssuerEmpty(t *testing.T) {
	cfg := config.Config{OIDCIssuer: "", GUIOIDCClient: config.DefaultGUIOIDCClient}
	if opts := guiServerOptions(cfg, guiTestJWKS(cfg.OIDCIssuer)); opts != nil {
		t.Fatalf("guiServerOptions(prázdny issuer) = %v, očakávame nil (seam nemontovaný)", opts)
	}
}

// Prítomný issuer ale nemontovaný JWKS klient ⇒ nil (issuer ⇒ GUI off, parita
// newSharedOIDCJWKSClient: bez klienta GUI verifier nemá čím overovať id_token).
func TestGuiServerOptions_NilWhenJWKSNil(t *testing.T) {
	cfg := config.Config{OIDCIssuer: "https://kc.ashlin/realms/ashlin", GUIOIDCClient: "gnothective-gui"}
	if opts := guiServerOptions(cfg, nil); opts != nil {
		t.Fatalf("guiServerOptions(issuer, nil jwks) = %v, očakávame nil", opts)
	}
}

// Populovaný issuer + JWKS ⇒ non-nil options (1× WithWebGUI) a po aplikácii na
// server sa zaregistruje HTML /login (302 redirect na Keycloak authorize, nie
// 404). GUIOIDCClient prázdny ⇒ padne na default gnothective-gui (§4.3).
func TestGuiServerOptions_MountedRegistersLogin(t *testing.T) {
	cfg := config.Config{OIDCIssuer: "https://kc.ashlin/realms/ashlin"} // GUIOIDCClient prázdny ⇒ default
	opts := guiServerOptions(cfg, guiTestJWKS(cfg.OIDCIssuer))
	if len(opts) != 3 {
		t.Fatalf("guiServerOptions(populovaný) = %d options, očakávame 3 (WithWebGUI + WithAPIAccessInfo + WithQuorumCollisionWarning)", len(opts))
	}
	srv := api.NewServer(domain.Config{Version: "test"}, opts...)

	// /login namontované ⇒ 302 na authorize URL (Keycloak štandardná cesta).
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("/login = %d, očakávame 302 (GUI login flow namontovaný)", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "/protocol/openid-connect/auth") {
		t.Errorf("Location = %q, očakávame Keycloak authorize cestu", loc)
	}
	// PKCE S256 prítomný v authorize URL (response_type=code, code_challenge_method).
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("authorize URL parse: %v", err)
	}
	for _, k := range []string{"response_type", "client_id", "scope", "code_challenge", "code_challenge_method", "nonce"} {
		if u.Query().Get(k) == "" {
			t.Errorf("authorize URL chýba parameter %q", k)
		}
	}
	if u.Query().Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q, očakávame S256 (PKCE)", u.Query().Get("code_challenge_method"))
	}
	if u.Query().Get("client_id") != config.DefaultGUIOIDCClient {
		t.Errorf("client_id = %q, očakávame default GUI client %q", u.Query().Get("client_id"), config.DefaultGUIOIDCClient)
	}

	// Bez GUI by /login bol 404 (seam nemontovaný — parita overenie).
	srvNoGUI := api.NewServer(domain.Config{Version: "test"})
	rec2 := httptest.NewRecorder()
	srvNoGUI.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("/login bez GUI = %d, očakávame 404 (seam nemontovaný)", rec2.Code)
	}
}

// TestGuiQuorumCollisionWarning — /config banner zdroj (requirement D6, #204 note
// 8341 item 3): default reťaze kolíziu negarantujú → nil (žiadny banner);
// reálna all-members kolízia (verify == lead primár) → 3 časti varovania.
func TestGuiQuorumCollisionWarning(t *testing.T) {
	for _, k := range []string{
		"GNOT_AGENT_MODEL", "GNOT_AGENT_FALLBACK",
		"GNOT_SEARCH_MODEL", "GNOT_SEARCH_FALLBACK",
		"GNOT_ANALYZE_MODEL", "GNOT_ANALYZE_FALLBACK",
		"GNOT_VERIFY_MODEL", "GNOT_VERIFY_FALLBACK",
	} {
		t.Setenv(k, "")
	}
	if parts := guiQuorumCollisionWarning(); parts != nil {
		t.Fatalf("default reťaze: parts=%v, čakám nil (žiadny banner)", parts)
	}

	t.Setenv("GNOT_VERIFY_MODEL", "deepseek-v4.1-flash")    // lead primár defaultu
	t.Setenv("GNOT_VERIFY_FALLBACK", "deepseek-v4.1-flash") // všetci členovia == producent
	parts := guiQuorumCollisionWarning()
	if len(parts) != 3 {
		t.Fatalf("kolízny config: parts=%v, čakám 3 časti (príčina/dôsledok/akcia)", parts)
	}
	if !strings.Contains(parts[0], "deepseek-v4.1-flash") {
		t.Fatalf("prvá časť nemá menovať kolidujúci model: %v", parts)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: TestGUIQuorumCollisionWarning option count assertion aktualizovaná z 1 na 2 (WithWebGUI + WithQuorumCollisionWarning) po doplnení quorum warning option do guiServerOptions)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: TestGuiQuorumCollisionWarning — default bez banneru, all-members kolízia → 3 časti)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (variant 1: option count 2→3 — guiServerOptions pridáva WithAPIAccessInfo pre /api-access guide)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
