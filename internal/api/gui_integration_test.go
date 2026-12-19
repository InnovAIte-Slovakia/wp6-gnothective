// GUI integration test — end-to-end reťazec login → callback → session →
// dashboard (requirement, S4; §2.7.5 + §2.7.4).
//
// Sieť je fake (httptest server ako issuer, NIE živý Keycloak — A1): fake OIDC
// provider (newFakeOIDCProvider, gui_login_test.go) obsluhuje discovery + /jwks.json
// + /token; id_token je signed runtime RSA kľúčom (signRS256, rovnaký pattern ako
// oidc replay testy). Overujeme spustiteľný frozen-spec reťazec cez celý server
// (WithWebGUI: store + loginFlow + renderer):
//  1. GET /login ⇒ 302 na Keycloak authorize s PKCE S256 + state + nonce;
//  2. GET /gui/callback (state z authorize URL, code z realmu) ⇒ fake /token
//     vráti signed id_token ⇒ 302 na / + httpOnly session cookie;
//  3. GET / s cookie ⇒ 200 dashboard (viewer rola, session middleware injectol
//     identitu). Žiadny token v browseri — len httpOnly cookie identifikátor.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

func TestGUI_LoginCallbackSessionDashboard(t *testing.T) {
	key := newTestRSAKey(t, "kid-1")
	p := newFakeOIDCProvider(t, key, http.StatusOK, "")
	now := fixedClock()
	jwks := newWarmedJWKSFromProvider(t, p, now)

	// Celý GUI server: store + loginFlow (reálny, napojený na fake provider) +
	// renderer. session store = fake clock (idle/absolute TTL deterministické).
	store := NewSessionStore(now)
	verifier := NewJWTVerifier(jwks, p.url, guiTestAudience, now)
	flow := NewGUILoginFlow(store, verifier, GUIConfig{Issuer: p.url, ClientID: guiTestAudience}, p.srv.Client())
	s := NewServer(domain.Config{Version: "test", MaxConcurrent: 2}, WithWebGUI(store, flow, newViewRenderer()))

	// 1. /login ⇒ 302 na authorize URL (PKCE S256, state, nonce).
	rec1 := httptest.NewRecorder()
	s.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec1.Code != http.StatusFound {
		t.Fatalf("/login = %d, očakávame 302 redirect na authorize", rec1.Code)
	}
	authURL, err := url.Parse(rec1.Header().Get("Location"))
	if err != nil {
		t.Fatalf("authorize URL parse: %v", err)
	}
	if !strings.Contains(authURL.Path, "/protocol/openid-connect/auth") {
		t.Errorf("authorize path = %q, očakávame Keycloak authorize", authURL.Path)
	}
	state := authURL.Query().Get("state")
	nonce := authURL.Query().Get("nonce")
	if state == "" || nonce == "" {
		t.Fatalf("authorize URL bez state/nonce: state=%q nonce=%q", state, nonce)
	}
	if authURL.Query().Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q, očakávame S256", authURL.Query().Get("code_challenge_method"))
	}

	// 2. fake /token vráti signed id_token (iss=provider, aud=gui client, nonce
	// zhodný, viewer rola) — rovnaký tvar ako TestCallback_HappyPath.
	claims := &tokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "user-gui",
			Issuer:    p.url,
			Audience:  jwt.ClaimStrings{guiTestAudience},
			IssuedAt:  jwt.NewNumericDate(testNow.Add(-time.Hour)),
			ExpiresAt: jwt.NewNumericDate(testNow.Add(time.Hour)),
			NotBefore: jwt.NewNumericDate(testNow.Add(-time.Hour)),
		},
		Email: "gui@example.com",
		Nonce: nonce,
	}
	claims.RealmAccess.Roles = []string{"gnothective:viewer"}
	idToken := signRS256(t, key, claims)
	body, _ := json.Marshal(tokenResponse{
		IDToken:      idToken,
		AccessToken:  "access-1",
		RefreshToken: "refresh-1",
		TokenType:    "Bearer",
	})
	p.setToken(http.StatusOK, string(body))

	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/gui/callback?state="+state+"&code=good", nil))
	if rec2.Code != http.StatusFound {
		t.Fatalf("/gui/callback = %d, očakávame 302 redirect na /", rec2.Code)
	}
	if loc := rec2.Header().Get("Location"); loc != "/" {
		t.Errorf("callback Location = %q, očakávame /", loc)
	}
	var cookie *http.Cookie
	for _, c := range rec2.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("session cookie nenastavená po úspešnom callback")
	}
	if !cookie.HttpOnly {
		t.Error("session cookie nie je HttpOnly (token nikdy nie je v browseri, docs/02 §4.4)")
	}
	// Atribúty cookie nastavené natvrdo (gosec G124 / CWE-614, §4.4)
	// Secure=TRUE aj bez TLS (single-origin HTTPS deploy, localhost = secure
	// context), SameSite=Lax, Path=/.
	if !cookie.Secure {
		t.Error("session cookie nemá Secure=true (statická garancia, O3/#119)")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("session cookie SameSite = %v, očakávame Lax", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Errorf("session cookie Path = %q, očakávame /", cookie.Path)
	}
	if cookie.Value == "" {
		t.Fatal("session cookie prázdna hodnota")
	}
	// sedenie skutočne mintnuté server-side (tokeny v store, nie v cookie).
	rec2sess, ok := store.Get(cookie.Value)
	if !ok {
		t.Fatal("mintnuté sedenie neexistuje v store")
	}
	if rec2sess.subject != "user-gui" || rec2sess.level != LevelViewer {
		t.Errorf("identita v sedení = subject=%q level=%v, očakávame user-gui/viewer", rec2sess.subject, rec2sess.level)
	}
	if rec2sess.idToken != idToken || rec2sess.accessToken != "access-1" || rec2sess.refreshToken != "refresh-1" {
		t.Error("tokeny sa neuložili server-side do sedenia")
	}

	// 3. GET / s cookie ⇒ 200 dashboard (viewer session, role-gated skeleton).
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	req3.AddCookie(cookie)
	s.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("/ dashboard = %d, očakávame 200 (viewer session)", rec3.Code)
	}
	if !strings.Contains(rec3.Body.String(), "Dashboard") {
		t.Error("dashboard render: telu chýba 'Dashboard' (view sa nenačítala)")
	}
	// /static assety servírujú vendovaný htmx (NO CDN) — 200 + js content-type.
	rec4 := httptest.NewRecorder()
	s.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/static/htmx.min.js", nil))
	if rec4.Code != http.StatusOK {
		t.Fatalf("/static/htmx.min.js = %d, očakávame 200 (vendovaný asset)", rec4.Code)
	}
	if ct := rec4.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("/static/htmx.min.js Content-Type = %q, očakávame javascript", ct)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
