// gui_apiaccess_test.go — variant 1 acceptance tests.
//
// Overujeme spustiteľnú akceptanciu: (1) viewer+ vidí sekciu s krok-za-krokom
// návodom, copy-to-clipboard tlačidlami a nav odkazom; (2) token endpoint je
// odvodený zo SERVEROVÉHO issuera (environment-correct, žiadne hardcoded URL)
// a audience fallback je gnothective-api; (3) API base URL sa derivuje
// z requestu (X-Forwarded-Proto + Host); (4) bez namontovaného auth (issuer
// prázdny) je sekcia AJ nav odkaz skrytá (404 + žiadny odkaz v dashboarde).
// Žiadny live Keycloak/DB — čisté httptest (frozen-spec MUST NOT).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// newGUIAPIAccessServer — GUI montáž s voliteľným API access info (issuer +
// audience). Prázdny issuer = auth nie je namontovaný (sekcia skrytá).
func newGUIAPIAccessServer(t *testing.T, issuer, audience string) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	opts := []ServerOption{WithWebGUI(store, flow, renderer)}
	if issuer != "" || audience != "" {
		opts = append(opts, WithAPIAccessInfo(issuer, audience))
	}
	return NewServer(domain.Config{Version: "test"}, opts...), store
}

// TestGUIAPIAccess_GuideRenders — viewer dostane guide so SKUTOČNÝM issuerom,
// client-id hintom, audience fallbackom a copy-to-clipboard hookmi. API base
// URL ide z requestu (X-Forwarded-Proto https + Host), nie z configu.
func TestGUIAPIAccess_GuideRenders(t *testing.T) {
	const issuer = "https://keycloak.example/realms/ashlin/"
	s, store := newGUIAPIAccessServer(t, issuer, "") // audience empty ⇒ default
	viewer := guiMint(t, store, LevelViewer, "v")

	req := httptest.NewRequest(http.MethodGet, "/api-access", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: viewer})
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "gnothective.example"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api-access viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	want := []string{
		`data-testid="api-access"`, // sekcia
		`https://keycloak.example/realms/ashlin/protocol/openid-connect/token`, // real issuer, trailing slash trimmed
		`data-testid="api-access-token-url"`,
		`gnothective-ci`,                                      // client-id hint
		`gnothective-api`,                                     // audience fallback
		`Authorization: Bearer $TOKEN`,                        // curl s bearer placeholderom
		`https://gnothective.example/api/v1/problems?limit=1`, // chránený read endpoint (#357)
		`client_credentials · TTL ~5 min`,                     // TTL podľa realmu (#357)
		`Access tokens live ~5 minutes`,                       // TTL sekcia (#357)
		`data-copy="`,                                         // copy-to-clipboard hook (app.js delegácia)
		`data-testid="api-access-copy-token"`,
		`data-testid="api-access-copy-curl"`,
		`href="/api-access"`, // nav odkaz
		`data-testid="nav-api-access"`,
		`aria-current="page"`, // aktívna view
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("GET /api-access: telu chýba %q", w)
		}
	}
	// #357: pracovný curl musí mieriť na CHRÁNENÝ endpoint — /api/v1/meta je
	// verejná vrstva 0, prejde aj s neplatným tokenom a auth by nedokazoval.
	if strings.Contains(body, "/api/v1/meta") {
		t.Errorf("GET /api-access: pracovný curl nesmie mieriť na verejný /api/v1/meta")
	}
	// #357: realm vydáva 5-min tokeny (live expires_in:300), nie 15 min.
	if strings.Contains(body, "15 min") {
		t.Errorf("GET /api-access: telo nesmie tvrdiť 15-min TTL")
	}
	// Variant 1: UI token NIKDY nezobrazuje — žiadny data-testid na reveal.
	if strings.Contains(body, `id="session-token"`) || strings.Contains(body, `data-reveal`) {
		t.Errorf("GET /api-access: UI nesmie zobrazovať session token (variant 1)")
	}
}

// TestGUIAPIAccess_IssuerEmptyHidden — bez namontovaného auth (issuer prázdny)
// je sekcia 404 a nav odkaz sa nevykreslí ani na dashboarde (skryté AJ AJ).
func TestGUIAPIAccess_IssuerEmptyHidden(t *testing.T) {
	s, store := newGUIAPIAccessServer(t, "", "")
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/api-access", viewer)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api-access bez issuera = %d, očakávame 404 (sekcia skrytá), telo=%s",
			rec.Code, rec.Body.String())
	}
	dash := guiReq(t, s, http.MethodGet, "/", viewer)
	if dash.Code != http.StatusOK {
		t.Fatalf("GET / = %d, očakávame 200", dash.Code)
	}
	if strings.Contains(dash.Body.String(), `href="/api-access"`) {
		t.Errorf("dashboard bez issuera: nav odkaz /api-access sa NESMIE vykresliť")
	}
}

// TestGUIAPIAccess_RoleGate — viewer+ (aj editor/admin) vidí guide; bez session
// 302 /login, guest 403 required_role (matrix pokrýva aj plnú tabuľku).
func TestGUIAPIAccess_RoleGate(t *testing.T) {
	s, store := newGUIAPIAccessServer(t, "https://kc.example/realms/ashlin", "gnothective-api")

	if rec := guiReq(t, s, http.MethodGet, "/api-access", ""); rec.Code != http.StatusFound {
		t.Errorf("unauth GET /api-access = %d, očakávame 302 /login", rec.Code)
	}
	guest := guiMint(t, store, LevelGuest, "g")
	if rec := guiReq(t, s, http.MethodGet, "/api-access", guest); rec.Code != http.StatusForbidden {
		t.Errorf("guest GET /api-access = %d, očakávame 403 required_role", rec.Code)
	}
	for _, lvl := range []RoleLevel{LevelViewer, LevelEditor, LevelAdmin} {
		cookie := guiMint(t, store, lvl, "u"+lvl.String())
		if rec := guiReq(t, s, http.MethodGet, "/api-access", cookie); rec.Code != http.StatusOK {
			t.Errorf("%s GET /api-access = %d, očakávame 200", lvl, rec.Code)
		}
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
