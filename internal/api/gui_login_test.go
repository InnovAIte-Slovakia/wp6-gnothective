// GUI login flow — PKCE unit testy (requirement).
//
// Sieť je fake (httptest server, NIE živý Keycloak — A1): fake OIDC provider
// (newFakeOIDCProvider) obsluhuje discovery (jwks_uri + token_endpoint späť na
// seba), /jwks.json (testovací RSA kľúč) a /token (odpoveď riadená testom).
// Čas je injectnuteľný (session + pending store fake clock), takže TTL/expiry
// sa overujú posunom hodín, nie time.Sleep. Overujeme: PKCE dĺžka + S256
// determinizmus, pending single-use + expiry, a callback error cesty (bad state,
// expired, token endpoint 4xx) + happy path (mint sedenia + httpOnly cookie).
package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// guiTestAudience — GUI OIDC client = audience id tokenu (§4.3
// GNOT_GUI_OIDC_CLIENT = gnothective-gui).
const guiTestAudience = "gnothective-gui"

// newLoginTestClock — shared fake clock pre session + pending store; setter
// posúva spoločnú premennú zachytenú v closure (rovnaký pattern ako
// newStreamTicketTestStore).
func newLoginTestClock() (func() time.Time, func(time.Time)) {
	base := testNow
	now := base
	return func() time.Time { return now }, func(t time.Time) { now = t }
}

// --- PKCE helpers ---

// code_verifier dĺžka: 32 B → base64url = 43 znakov (nad RFC 7636 §4.1 minimum
// 43). deterministický S256 challenge = base64url(sha256(verifier)).
func TestPKCE_VerifierLengthAndChallenge(t *testing.T) {
	v, err := randomURLSafe()
	if err != nil {
		t.Fatalf("randomURLSafe zlyhal: %v", err)
	}
	if len(v) != 43 {
		t.Errorf("verifier dĺžka = %d, očakávame 43 (32 B base64url)", len(v))
	}
	// S256 determinizmus: dva volania toho istého verifiera = ten istý challenge.
	c1 := pkceChallenge(v)
	c2 := pkceChallenge(v)
	if c1 != c2 {
		t.Errorf("challenge nie je deterministický: %q != %q", c1, c2)
	}
	// challenge = base64url(sha256(verifier)) (RFC 7636 §4.2).
	sum := sha256.Sum256([]byte(v))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if c1 != want {
		t.Errorf("challenge = %q, očakávame base64url(sha256(verifier)) = %q", c1, want)
	}
}

// state + nonce: 32 B → 43 znakov, URL-safe (base64url, žiadny padding/slash).
func TestPKCE_StateNonceShape(t *testing.T) {
	state, verifier, nonce, err := newPKCEPair()
	if err != nil {
		t.Fatalf("newPKCEPair zlyhal: %v", err)
	}
	// base64url (RawURL) abeceda: A–Z, a–z, 0–9, '-', '_' — raw URLEncoding
	// nepoužíva '+' ani '/' ani '=' padding, preto URL-safe (RFC 4648 §5).
	const urlSafeChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for name, s := range map[string]string{"state": state, "verifier": verifier, "nonce": nonce} {
		if len(s) != 43 {
			t.Errorf("%s dĺžka = %d, očakávame 43", name, len(s))
		}
		for _, c := range s {
			if !strings.ContainsRune(urlSafeChars, c) {
				t.Errorf("%s %q: ne-URL-safe znak %q", name, s, c)
			}
		}
	}
	// tri rôzne náhodné hodnoty navzájom rôzne (entropia).
	if state == verifier || state == nonce || verifier == nonce {
		t.Error("state/verifier/nonce sa zhodujú — málo entropie")
	}
}

// --- pending store ---

// single-use: prvá konzumácia OK (vráti verifier + nonce), druhá = false.
func TestPending_SingleUse(t *testing.T) {
	now, _ := newLoginTestClock()
	p := newPendingStore(now)
	p.store("s1", "verifier-1", "nonce-1")

	rec, ok := p.consume("s1")
	if !ok {
		t.Fatal("prvá konzumácia = false, očakávame true")
	}
	if rec.verifier != "verifier-1" || rec.nonce != "nonce-1" {
		t.Errorf("záznam = verifier=%q nonce=%q, očakávame verifier-1/nonce-1",
			rec.verifier, rec.nonce)
	}
	if _, ok := p.consume("s1"); ok {
		t.Error("druhá konzumácia = true, očakávame false (single-use)")
	}
}

// Neznámy state ⇒ false; expirovaný state (posun fake clockom za PendingStateTTL)
// ⇒ false + revokácia.
func TestPending_ExpiryAndUnknown(t *testing.T) {
	now, set := newLoginTestClock()
	p := newPendingStore(now)
	p.store("s1", "v1", "n1")
	p.store("s2", "v2", "n2")

	if _, ok := p.consume("neznámy"); ok {
		t.Error("consume(neznámy) = true, očakávame false")
	}
	// tesne pred TTL = OK
	set(base.Add(PendingStateTTL - time.Second))
	if _, ok := p.consume("s1"); !ok {
		t.Fatal("pred TTL: consume = false, očakávame true")
	}
	// za TTL = expired ⇒ false (a s2 bol medzitým mintnutý v base, takže jeho
	// TTL beží od base; posun za TTL base expiruje aj s2).
	set(base.Add(PendingStateTTL + time.Second))
	if _, ok := p.consume("s2"); ok {
		t.Fatal("za TTL: consume = true, očakávame false (expirácia)")
	}
}

// --- callback: error cesty (token endpoint = fake provider, NO live Keycloak) ---

// Bad state: callback s neznámym state ⇒ 400 invalid state, token endpoint sa
// NEdotkne (pending.consume zlyhal skôr).
func TestCallback_BadState(t *testing.T) {
	now, _ := newLoginTestClock()
	lf := &loginFlow{
		store:   NewSessionStore(now),
		pending: newPendingStore(now),
		cfg:     GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	req := httptest.NewRequest(http.MethodGet, "/gui/callback?state=wrong&code=xyz", nil)
	rec := httptest.NewRecorder()
	lf.handleCallback(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("kód = %d, očakávame 400 (bad state)", rec.Code)
	}
	assertProblemTitle(t, rec, "invalid state")
}

// Expired state: pending mintnutý, potom posun fake clockom za TTL ⇒ callback 400.
func TestCallback_ExpiredState(t *testing.T) {
	now, set := newLoginTestClock()
	p := newPendingStore(now)
	p.store("s1", "v1", "n1")
	lf := &loginFlow{
		store:   NewSessionStore(now),
		pending: p,
		cfg:     GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	set(base.Add(PendingStateTTL + time.Second))
	req := httptest.NewRequest(http.MethodGet, "/gui/callback?state=s1&code=xyz", nil)
	rec := httptest.NewRecorder()
	lf.handleCallback(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("kód = %d, očakávame 400 (expired state)", rec.Code)
	}
}

// Token endpoint 4xx: fake provider vráti 400 na /token ⇒ callback 502
// (token exchange failed), id_token validácia sa nekoná.
func TestCallback_TokenEndpointError(t *testing.T) {
	key := newTestRSAKey(t, "kid-1")
	p := newFakeOIDCProvider(t, key, http.StatusBadRequest, `{"error":"invalid_grant"}`)
	now, _ := newLoginTestClock()
	jwks := newWarmedJWKSFromProvider(t, p, now)
	lf := &loginFlow{
		store:      NewSessionStore(now),
		pending:    newPendingStore(now),
		verifier:   NewJWTVerifier(jwks, p.url, guiTestAudience, now),
		httpClient: p.srv.Client(),
		cfg:        GUIConfig{Issuer: p.url, ClientID: guiTestAudience},
	}
	lf.pending.store("s1", "v1", "n1")
	req := httptest.NewRequest(http.MethodGet, "/gui/callback?state=s1&code=xyz", nil)
	rec := httptest.NewRecorder()
	lf.handleCallback(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("kód = %d, očakávame 502 (token exchange failed)", rec.Code)
	}
	assertProblemTitle(t, rec, "token exchange failed")
}

// --- callback: happy path ---

// Platný flow: fake provider /token vráti signed id_token (iss=provider,
// aud=gui client, nonce zhodný, viewer rola) ⇒ 302 redirect na /, httpOnly
// session cookie nastavená, sedenie mintnuté v store.
func TestCallback_HappyPath(t *testing.T) {
	key := newTestRSAKey(t, "kid-1")
	p := newFakeOIDCProvider(t, key, http.StatusOK, "") // tokenBody prepísaný nižšie
	now, _ := newLoginTestClock()
	jwks := newWarmedJWKSFromProvider(t, p, now)
	lf := &loginFlow{
		store:      NewSessionStore(now),
		pending:    newPendingStore(now),
		verifier:   NewJWTVerifier(jwks, p.url, guiTestAudience, now),
		httpClient: p.srv.Client(),
		cfg:        GUIConfig{Issuer: p.url, ClientID: guiTestAudience},
	}

	const (
		state = "state-abc"
		nonce = "nonce-xyz"
	)
	lf.pending.store(state, "verifier-abc", nonce)

	// id_token: iss=provider URL, aud=gui client, nonce zhodný, viewer rola.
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

	req := httptest.NewRequest(http.MethodGet, "/gui/callback?state="+state+"&code=good", nil)
	rec := httptest.NewRecorder()
	lf.handleCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("kód = %d, očakávame 302 redirect na /", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Errorf("Location = %q, očakávame /", loc)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("session cookie nenastavená po úspešnom logine")
	}
	if !cookie.HttpOnly {
		t.Error("session cookie nie je HttpOnly (XSS ochrana, docs/02 §4.4)")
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
	// sedenie skutočne mintnuté (tokeny server-side)
	rec2, ok := lf.store.Get(cookie.Value)
	if !ok {
		t.Fatal("mintnuté sedenie neexistuje v store")
	}
	if rec2.subject != "user-gui" || rec2.level != LevelViewer {
		t.Errorf("identita v sedení = subject=%q level=%v, očakávame user-gui/viewer",
			rec2.subject, rec2.level)
	}
	if rec2.idToken != idToken || rec2.accessToken != "access-1" || rec2.refreshToken != "refresh-1" {
		t.Error("tokeny sa neuložili server-side do sedenia")
	}
}

// Nonce mismatch: id_token má iný nonce než pending ⇒ 502 nonce mismatch.
func TestCallback_NonceMismatch(t *testing.T) {
	key := newTestRSAKey(t, "kid-1")
	p := newFakeOIDCProvider(t, key, http.StatusOK, "")
	now, _ := newLoginTestClock()
	jwks := newWarmedJWKSFromProvider(t, p, now)
	lf := &loginFlow{
		store:      NewSessionStore(now),
		pending:    newPendingStore(now),
		verifier:   NewJWTVerifier(jwks, p.url, guiTestAudience, now),
		httpClient: p.srv.Client(),
		cfg:        GUIConfig{Issuer: p.url, ClientID: guiTestAudience},
	}
	lf.pending.store("s1", "v1", "stored-nonce")

	claims := &tokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "user-gui",
			Issuer:    p.url,
			Audience:  jwt.ClaimStrings{guiTestAudience},
			ExpiresAt: jwt.NewNumericDate(testNow.Add(time.Hour)),
		},
		Nonce: "DIFFERENT-nonce", // nesúhlasí so stored-nonce
	}
	body, _ := json.Marshal(tokenResponse{IDToken: signRS256(t, key, claims)})
	p.setToken(http.StatusOK, string(body))

	req := httptest.NewRequest(http.MethodGet, "/gui/callback?state=s1&code=good", nil)
	rec := httptest.NewRecorder()
	lf.handleCallback(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("kód = %d, očakávame 502 (nonce mismatch)", rec.Code)
	}
	assertProblemTitle(t, rec, "nonce mismatch")
}

// --- helper: fake OIDC provider ---

// fakeOIDCProvider — minimal fake provider pre callback test: discovery
// (jwks_uri + token_endpoint späť na seba), /jwks.json (kľúč), /token (riadené).
type fakeOIDCProvider struct {
	srv         *httptest.Server
	url         string
	tokenStatus int
	tokenBody   string
}

// newFakeOIDCProvider — zostaví provider; tokenStatus/tokenBody sú defaulty pre
// /token (happy path ich prepíše cez setToken).
func newFakeOIDCProvider(t *testing.T, key *testRSAKey, tokenStatus int, tokenBody string) *fakeOIDCProvider {
	p := &fakeOIDCProvider{tokenStatus: tokenStatus, tokenBody: tokenBody}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"jwks_uri":       "http://" + r.Host + "/jwks.json",
			"token_endpoint": "http://" + r.Host + "/token",
		})
	})
	mux.HandleFunc("/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []jwkRecord{key.jwkRecord()}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(p.tokenStatus)
		_, _ = w.Write([]byte(p.tokenBody))
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	p.url = p.srv.URL
	return p
}

// setToken — prepíše /token odpoveď (pre happy path test).
func (p *fakeOIDCProvider) setToken(status int, body string) {
	p.tokenStatus = status
	p.tokenBody = body
}

// newWarmedJWKSFromProvider — JWKSClient zahriaty z fake provider discovery.
func newWarmedJWKSFromProvider(t *testing.T, p *fakeOIDCProvider, clock func() time.Time) *JWKSClient {
	t.Helper()
	c := NewJWKSClient(p.url, p.srv.Client(), 5*time.Minute, clock)
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("JWKS Warm: %v", err)
	}
	return c
}

// assertProblemTitle — overí RFC 9457 problem+json title (konzistentné s api
// writeProblem konvenciou).
func assertProblemTitle(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, očakávame application/problem+json", ct)
	}
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode problem+json: %v (telo=%q)", err, rec.Body.String())
	}
	if doc.Title != want {
		t.Errorf("title = %q, očakávame %q", doc.Title, want)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
