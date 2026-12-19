// GUI logout flow — RP-initiated OIDC logout unit testy (G2).
//
// Sieť je fake (httptest server, NIE živý Keycloak — A1): fakeLogoutDiscovery
// obsluhuje /.well-known/openid-configuration s konfigurovateľným
// end_session_endpoint (prítomný / prázdny doc / HTTP 5xx). Overujeme: redirect
// na end_session_endpoint s id_token_hint + post_logout_redirect_uri (url.Values
// encoding), fallback na derivovaný Keycloak path (keycloakLogoutPath) pri
// chýbajúcom poli alebo discovery chybe, lokálna cookie expire (MaxAge < 0) +
// store Destroy, no-session ⇒ 302 "/", a POST /logout = rovnaké správanie.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeLogoutDiscovery — httptest server vracaajúci OIDC discovery doc. endSession
// "" ⇒ pole end_session_endpoint sa do docu NEpridá (test chýbajúceho poľa);
// status != 200 ⇒ server vráti daný HTTP status (test discovery chyby). jwks_uri
// a token_endpoint smerujú späť na server (r.Host), aby doc bol kompletný.
func fakeLogoutDiscovery(t *testing.T, endSession string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"unavailable"}`))
			return
		}
		doc := map[string]string{
			"jwks_uri":       "http://" + r.Host + "/jwks.json",
			"token_endpoint": "http://" + r.Host + "/token",
		}
		if endSession != "" {
			doc["end_session_endpoint"] = endSession
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// assertLogoutCookieExpired — overí, že response nastavil expire cookie
// (sessionCookieName, MaxAge < 0). Vracia nastavenú cookie.
func assertLogoutCookieExpired(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	var expired *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			expired = c
		}
	}
	if expired == nil {
		t.Fatal("expire session cookie nebola nastavená (handleLogout ju musí vždy nastaviť)")
	}
	if expired.MaxAge >= 0 {
		t.Errorf("expire cookie MaxAge = %d, očakávame < 0 (MaxAge=-1 ju zmaže)", expired.MaxAge)
	}
	if expired.Value != "" {
		t.Errorf("expire cookie Value = %q, očakávame prázdne", expired.Value)
	}
	return expired
}

// Happy path: discovery vráti end_session_endpoint ⇒ handleLogout 302 naň s
// id_token_hint (server-side id token) + post_logout_redirect_uri (scheme+host+/,
// url.Values encoding), lokálna cookie expire, sedenie zničené (Destroy).
func TestLogout_HappyPath_RPInitiated(t *testing.T) {
	const endSession = "https://kc.example/realms/ashlin/protocol/openid-connect/logout"
	srv := fakeLogoutDiscovery(t, endSession, http.StatusOK)
	now, _ := newLoginTestClock()
	store := NewSessionStore(now)

	// Mint server-side sedenia (id_token držaný server-side, F-5).
	id, err := store.Mint(&identity{Subject: "user-1", Email: "u1@example.com", Level: LevelViewer}, "id-token-123", "access-1", "refresh-1")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	lf := &loginFlow{
		store:      store,
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}

	req := httptest.NewRequest(http.MethodGet, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("kód = %d, očakávame 302 redirect na end_session_endpoint", rec.Code)
	}
	loc := rec.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("Location nie je URL: %q (%v)", loc, err)
	}
	if base := u.Scheme + "://" + u.Host + u.Path; base != endSession {
		t.Errorf("redirect base = %q, očakávame end_session_endpoint %q", base, endSession)
	}
	q := u.Query()
	if got := q.Get("id_token_hint"); got != "id-token-123" {
		t.Errorf("id_token_hint = %q, očakávame id-token-123 (server-side id token)", got)
	}
	// post_logout_redirect_uri = scheme (http, žiadny X-Forwarded-Proto/TLS) +
	// r.Host (example.com) + "/".
	if got := q.Get("post_logout_redirect_uri"); got != "http://example.com/" {
		t.Errorf("post_logout_redirect_uri = %q, očakávame http://example.com/ (origin odvodená z requestu)", got)
	}
	// query musí byť url-encoded (gosec G710: escaping).
	if !strings.Contains(loc, "id_token_hint=id-token-123") || !strings.Contains(loc, "post_logout_redirect_uri=") {
		t.Errorf("Location %q: chýbajú url-encoded parametre", loc)
	}
	assertLogoutCookieExpired(t, rec)
	// sedenie zničené (Destroy) po logout
	if _, ok := store.Get(id); ok {
		t.Error("sedenie nebolo zničené (store.Destroy) po logout")
	}
}

// Discovery doc BEZ end_session_endpoint ⇒ fallback na derivovaný Keycloak path
// {issuer}/protocol/openid-connect/logout (keycloakLogoutPath).
func TestLogout_Fallback_MissingEndpoint(t *testing.T) {
	srv := fakeLogoutDiscovery(t, "", http.StatusOK)
	now, _ := newLoginTestClock()
	store := NewSessionStore(now)
	id, err := store.Mint(&identity{Subject: "user-1", Level: LevelViewer}, "id-token-9", "a", "r")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	lf := &loginFlow{
		store:      store,
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}
	req := httptest.NewRequest(http.MethodGet, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	wantBase := strings.TrimSuffix(srv.URL, "/") + keycloakLogoutPath
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, wantBase) {
		t.Errorf("Location = %q, očakávame fallback prefix %q (chýbajúci end_session_endpoint ⇒ derivovaný Keycloak path)", loc, wantBase)
	}
	if !strings.Contains(loc, "id_token_hint=id-token-9") {
		t.Errorf("Location %q: id_token_hint sa stratil vo fallback ceste", loc)
	}
	assertLogoutCookieExpired(t, rec)
}

// Discovery HTTP 5xx ⇒ fallback na derivovaný Keycloak path (logout nezlyhá
// blokovaním sieťou — fail-open).
func TestLogout_Fallback_DiscoveryHTTPError(t *testing.T) {
	srv := fakeLogoutDiscovery(t, "https://should-not-be-used/logout", http.StatusInternalServerError)
	now, _ := newLoginTestClock()
	store := NewSessionStore(now)
	id, err := store.Mint(&identity{Subject: "user-1", Level: LevelViewer}, "id-token-7", "a", "r")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	lf := &loginFlow{
		store:      store,
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}
	req := httptest.NewRequest(http.MethodGet, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	wantBase := strings.TrimSuffix(srv.URL, "/") + keycloakLogoutPath
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, wantBase) {
		t.Errorf("Location = %q, očakávame fallback prefix %q (discovery 5xx ⇒ derivovaný Keycloak path)", loc, wantBase)
	}
	if strings.Contains(loc, "should-not-be-used") {
		t.Errorf("Location %q: použil end_session z chybového discovery, očakávaný fallback", loc)
	}
	assertLogoutCookieExpired(t, rec)
}

// Žiadna cookie ⇒ lokálne odhlásenie: 302 "/" (žiadny id_token na hint,
// idempotentné pôvodné správanie).
func TestLogout_NoSession_NoCookie(t *testing.T) {
	srv := fakeLogoutDiscovery(t, "https://kc.example/logout", http.StatusOK)
	now, _ := newLoginTestClock()
	lf := &loginFlow{
		store:      NewSessionStore(now),
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}
	req := httptest.NewRequest(http.MethodGet, "/logout", nil) // žiadna cookie
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("kód = %d, očakávame 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, očakávame / (no-session lokálne odhlásenie)", loc)
	}
	assertLogoutCookieExpired(t, rec)
}

// Cookie prítomná, ale sedenie neznáme (store.Get = false) ⇒ tiež 302 "/",
// Destroy no-op, cookie expire.
func TestLogout_UnknownCookie_LocalOnly(t *testing.T) {
	srv := fakeLogoutDiscovery(t, "https://kc.example/logout", http.StatusOK)
	now, _ := newLoginTestClock()
	lf := &loginFlow{
		store:      NewSessionStore(now),
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}
	req := httptest.NewRequest(http.MethodGet, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "unknown-id-123"})
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, očakávame / (neznáme sedenie ⇒ lokálne odhlásenie)", loc)
	}
	assertLogoutCookieExpired(t, rec)
}

// POST /logout (layout Sign-out form, žiadne HX) ⇒ rovnaké RP-initiated
// správanie ako GET: redirect na end_session_endpoint s parametrami + cookie
// expire + Destroy.
func TestLogout_POST_SameBehavior(t *testing.T) {
	const endSession = "https://kc.example/realms/ashlin/protocol/openid-connect/logout"
	srv := fakeLogoutDiscovery(t, endSession, http.StatusOK)
	now, _ := newLoginTestClock()
	store := NewSessionStore(now)
	id, err := store.Mint(&identity{Subject: "user-1", Level: LevelViewer}, "id-token-post", "a", "r")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	lf := &loginFlow{
		store:      store,
		pending:    newPendingStore(now),
		httpClient: srv.Client(),
		cfg:        GUIConfig{Issuer: srv.URL, ClientID: guiTestAudience},
	}
	// POST form (bez HX) — rovnaký handler.
	form := url.Values{}
	form.Set("unused", "x")
	req := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: id})
	rec := httptest.NewRecorder()
	lf.handleLogout(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("kód = %d, očakávame 302 (POST /logout)", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, endSession) {
		t.Errorf("Location = %q, očakávame prefix end_session_endpoint %q (POST = rovnaké správanie)", loc, endSession)
	}
	if !strings.Contains(loc, "id_token_hint=id-token-post") {
		t.Errorf("Location %q: chýba id_token_hint pre POST /logout", loc)
	}
	assertLogoutCookieExpired(t, rec)
	if _, ok := store.Get(id); ok {
		t.Error("POST /logout: sedenie nebolo zničené")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
