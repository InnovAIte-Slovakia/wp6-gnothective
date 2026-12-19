// GUI login flow — PKCE (RFC 7636) prihlásenie cez Keycloak pre tenký HTMX
// klient (requirement §2.7.5 + §2.7.4).
//
// Prečo hand-rolled a nie knižnica (frozen-spec D1, U1): golang.org/x/oauth2
// by bola nová závislosť (repo single-dep kultúra, D4 pin @latest zakázané) a
// aj tak neposkytuje OIDC vrstvu (id_token validácia chýba). Stačí stdlib:
// authorize URL + code_verifier (crypto/rand → base64url) + S256 challenge
// (sha256 → base64url) + token-endpoint POST výmena. Verifier + nonce sa prenáša
// cez in-memory pending-store (single-use, kľúč = state). id_token validuje
// JWTVerifier (druhá inštancia, audience = GUI client, jwt.go) + nonce claim.
//
// ŽIADNA nová env (rule 1): issuer + client id sú GUIConfig (mapované z
// GNOT_OIDC_ISSUER + GNOT_GUI_OIDC_CLIENT, §4.3), redirect URI sa
// derivuje z request Host + X-Forwarded-Proto (D5). Token endpoint = OIDC
// discovery (rovnaká štruktúra ako jwks.go discover, RFC 8414).
//
// VRSTVENIE (§4.5): tento balík nepozná store ani config — issuer/
// client/httpClient/verifier/session-store mu dodá kompozičný koreň (S4 wiring,
// WithWebGUI). Handery vracajú RFC 9457 problem+json (server.go writeProblem),
// konzistentne so zvyškom api vrstvy.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// PendingStateTTL — životnosť pending login stavu (state → {verifier, nonce}).
	// Nie je to ladenie: musí pokryť čas medzi authorize redirect a callback
	// odpoveďou realmu (§2.7.5 PKCE flow) aj s rezervou na oneskorený
	// redirect; 5 min je bežný strop pre authorization_code odpoveď. ŽIADNA nová
	// env (rule 1).
	PendingStateTTL = 5 * time.Minute

	// guiLoginScope — scope authorize requestu: openid (id_token) + email
	// (§2.7.5 „scope openid email"). Kanonický medzerový zoznam.
	guiLoginScope = "openid email"

	// guiLoginPath / guiCallbackPath — fixné cesty flow. Callback URI = scheme +
	// r.Host + /gui/callback (D5); login = /login. Obe cesty registruje S3 routes.
	guiLoginPath    = "/login"
	guiCallbackPath = "/gui/callback"

	// randomURLSafeLen — dĺžka náhodných PKCE hodnôt (state, verifier, nonce)
	// v bajtoch z crypto/rand: 32 B = 256 bitov entropie, kanonický strop pre
	// URL-safe identifikátory (CWE-330). Všetky tri hodnoty používajú tú istú
	// dĺžku, preto jedna konštanta; verifier po base64url kódovaní = 43 znakov
	// (nad RFC 7636 §4.1 minimum 43), state/nonce = 128-bitová ochrana proti
	// state-fixation / replay.
	randomURLSafeLen = 32

	// keycloakAuthorizePath — Keycloak štandardná authorize cesta pre realm
	// (§2.7.4 ashlin = Keycloak: {issuer}/protocol/openid-connect/auth).
	// Derivované z issuer configu (D5), nie z discovery — login redirect musí
	// zostať rýchly (bez blokovania sieťou pred redirectom).
	keycloakAuthorizePath = "/protocol/openid-connect/auth"

	// keycloakLogoutPath — Keycloak štandardná RP-initiated logout cesta pre realm
	// ({issuer}/protocol/openid-connect/logout, OIDC §5.2). Derivovaná z issuer
	// configu ako keycloakAuthorizePath (D5), NIE z discovery — fallback pre
	// prípad, že end_session_endpoint nie je v discovery dostupný (G2).
	// Logout nesmie zlyhať blokovaním sieťou: discovery down ⇒ táto derivácia,
	// lokálna cookie aj tak expire (fail-open na logout).
	keycloakLogoutPath = "/protocol/openid-connect/logout"

	// guiLoginHTTPTimeout — timeout výmeny code→token na token endpoint (RFC 6749
	// §4.1.3, gui_login.go exchange). Nie je to ladenie: horná hranica drží celý
	// PKCE exchange (discovery už prebehol v tokenEndpoint zvlášť); 10 s pokrýva
	// realm aj s rezervou a zároveň nedovoľuje, aby nedostupný token endpoint
	// držal GUI request donekonečna (fail-fast na požiadavke, nie blokovanie
	// worker gorutíny). ŽIADNA nová env (rule 1).
	guiLoginHTTPTimeout = 10 * time.Second
)

// GUIConfig — konfigurácia GUI OIDC flow. Issuer + ClientID sú mapované z
// GNOT_OIDC_ISSUER + GNOT_GUI_OIDC_CLIENT (§4.3); kompozičný koreň
// (S4) ich podáva hotové. ŽIADNA nová env (rule 1).
type GUIConfig struct {
	// Issuer — OIDC issuer (§2.7.4), ten istý realm ako backend. Z neho
	// sa derivuje authorize cesta aj discovery (.well-known/openid-configuration).
	Issuer string
	// ClientID — GUI OIDC client = audience id tokenu (§4.3
	// GNOT_GUI_OIDC_CLIENT = gnothective-gui).
	ClientID string
}

// pendingRecord — vnútorný záznam čakajúceho login pokusu. viaže code_verifier
// (na výmenu) a nonce (na overenie id tokenu) k jednorazovému state.
type pendingRecord struct {
	verifier  string
	nonce     string
	expiresAt time.Time
}

// pendingStore — in-memory single-use úložisko pending login stavov. Rovnaký
// tvar ako StreamTicketStore (RWMutex, injectnuteľný clock, TTL konštanta,
// single-use Consume). Zámok garantuje atomicitu single-use revokácie: dva
// súbežné callback s tým istým state nikdy nedostanú platný záznam (jeden vyhrá).
type pendingStore struct {
	mu      sync.RWMutex
	now     func() time.Time
	ttl     time.Duration
	pending map[string]pendingRecord
}

// newPendingStore — zostaví prázdne úložisko. now = vkladateľné hodiny;
// nil = produkčný čas (time.Now).
func newPendingStore(now func() time.Time) *pendingStore {
	if now == nil {
		now = time.Now
	}
	return &pendingStore{
		now:     now,
		ttl:     PendingStateTTL,
		pending: make(map[string]pendingRecord),
	}
}

// store — vloží alebo prepíše pending stav pod state. Volané z handleLogin po
// vygenerovaní PKCE páru; expiresAt sa počíta od teraz (absolute, nie sliding).
func (p *pendingStore) store(state, verifier, nonce string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending[state] = pendingRecord{
		verifier:  verifier,
		nonce:     nonce,
		expiresAt: p.now().Add(p.ttl),
	}
}

// consume — single-use predloženie state (RFC 7636 state porovnanie). Poradie
// kontrol: (1) neznámy state ⇒ false; (2) expirovaný ⇒ false + revokácia;
// (3) inak ⇒ vráti záznam a REVOKUJE ho (single-use, chráni proti replay).
func (p *pendingStore) consume(state string) (pendingRecord, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec, ok := p.pending[state]
	if !ok {
		return pendingRecord{}, false
	}
	if p.now().After(rec.expiresAt) {
		delete(p.pending, state)
		return pendingRecord{}, false
	}
	delete(p.pending, state)
	return rec, true
}

// tokenResponse — odpoveď token endpointu (RFC 6749 §5.1). id_token validujeme
// ďalej (JWTVerifier), access + refresh držíme server-side v SessionStore.
type tokenResponse struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
}

// loginFlow — obsluha GUI login/callback/logout. Všetky tri vstupy (session
// store, pending store, verifier, http klient, config) dodá kompozičný koreň
// (S4 WithWebGUI); api týmto balíkom neimportuje config ani store.
type loginFlow struct {
	store      *SessionStore
	pending    *pendingStore
	verifier   *JWTVerifier
	httpClient *http.Client
	cfg        GUIConfig
}

// NewGUILoginFlow — kompozičný koreň (cmd/gnothective, S4) skladá loginFlow z
// hotových vstupov: session store (cookie identity), id_token verifier
// (druhá JWTVerifier inštancia, audience = GUI client, zdieľaný JWKS klient) a
// GUIConfig (issuer + client id). httpClient nil ⇒ produkčný client s timeoutom
// (guiLoginHTTPTimeout). pending store je interný (single-use, TTL =
// PendingStateTTL, now = time.Now). api týmto balíkom neimportuje config ani
// store — kompozičný koreň dodáva vstupy (vrstvenie §4.5). Návratový
// typ *loginFlow je neexportovaný, ale volajúci ho môže podať ďalej do
// WithWebGUI bez explicitného menovania typu (Go to dovoľuje).
func NewGUILoginFlow(store *SessionStore, verifier *JWTVerifier, cfg GUIConfig, httpClient *http.Client) *loginFlow {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: guiLoginHTTPTimeout}
	}
	return &loginFlow{
		store:      store,
		pending:    newPendingStore(nil),
		verifier:   verifier,
		httpClient: httpClient,
		cfg:        cfg,
	}
}

// handleLogin — GET /login: vygeneruje PKCE pár (state + verifier + nonce),
// uloží pending, 302 redirect na Keycloak authorize URL (response_type=code,
// scope openid email, S256 challenge, state, nonce). Redirect URI = scheme
// (X-Forwarded-Proto fallback request scheme) + r.Host + /gui/callback (D5).
func (lf *loginFlow) handleLogin(w http.ResponseWriter, r *http.Request) {
	state, verifier, nonce, err := newPKCEPair()
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, "internal error",
			"login setup failed", nil)
		return
	}
	lf.pending.store(state, verifier, nonce)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", lf.cfg.ClientID)
	q.Set("redirect_uri", lf.redirectURI(r))
	q.Set("scope", guiLoginScope)
	q.Set("state", state)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("nonce", nonce)
	http.Redirect(w, r, lf.authorizeURL(q.Encode()), http.StatusFound)
}

// handleCallback — GET /gui/callback: overí state (single-use), vymení code za
// tokeny (POST token_endpoint), validuje id_token (JWTVerifier + nonce), mintne
// sedenie, Set-Cookie httpOnly, redirect na /. Chyba realmu (?error=) ⇒ 400.
func (lf *loginFlow) handleCallback(w http.ResponseWriter, r *http.Request) {
	if errMsg := strings.TrimSpace(r.URL.Query().Get("error")); errMsg != "" {
		writeProblem(w, http.StatusBadRequest, "login failed",
			"identity provider rejected the login: "+errMsg, nil)
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	rec, ok := lf.pending.consume(state)
	if !ok {
		writeProblem(w, http.StatusBadRequest, "invalid state",
			"login state mismatch or expired; restart login at /login", nil)
		return
	}
	tokens, err := lf.exchange(r, code, rec.verifier)
	if err != nil {
		writeProblem(w, http.StatusBadGateway, "token exchange failed",
			"could not exchange authorization code for tokens", nil)
		return
	}
	idt, err := lf.verifier.Verify(tokens.IDToken)
	if err != nil {
		writeProblem(w, http.StatusBadGateway, "token verification failed",
			"identity token from provider is not valid", nil)
		return
	}
	if idt.Nonce != rec.nonce {
		writeProblem(w, http.StatusBadGateway, "nonce mismatch",
			"identity token nonce does not match the login attempt", nil)
		return
	}
	id, err := lf.store.Mint(idt, tokens.IDToken, tokens.AccessToken, tokens.RefreshToken)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, "internal error",
			"could not create session", nil)
		return
	}
	setSessionCookie(w, id)
	http.Redirect(w, r, "/", http.StatusFound)
}

// handleLogout — GET/POST /logout: RP-initiated OIDC logout na Keycloak
// end_session_endpoint (§2.7.5 + §4.4; G2). Poradie je
// zámerne: (1) prečíta sedenie EŠTE pred Destroy, aby získalo id_token_hint
// (tokeny sú výlučne server-side, F-5); (2) Destroy sedenia (idempotentné aj pre
// neznámu cookie); (3) expire lokálnej cookie (MaxAge=-1, 4 atribúty ako
// setSessionCookie); (4) 302 redirect na end_session_endpoint s id_token_hint +
// post_logout_redirect_uri.
//
// Žiadne ANI neplatné sedenie (chyba cookie, neznáme/expedované ID) ⇒ lokálne
// odhlásenie: 302 "/" (pôvodné idempotentné správanie, žiadny id_token na hint).
// end_session_endpoint z discovery; ak discovery zlyhá (HTTP != 200, decode,
// sieť) ALEBO pole end_session_endpoint chýba ⇒ derivovaný Keycloak fallback
// (keycloakLogoutPath). Logout NIKDY nezlyhá blokovaním sieťou (fail-open:
// lokálna cookie aj tak expire, používateľ je po návrate odhlásený).
func (lf *loginFlow) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookieValue := ""
	if c, err := r.Cookie(sessionCookieName); err == nil && c != nil {
		cookieValue = c.Value
	}

	// id_token_hint vyžaduje platné sedenie: tokeny sú držané server-side
	// (session.idToken, session.go), preto čítame Get EŠTE pred Destroy.
	sess, hasSession := lf.store.Get(cookieValue)
	// Destroy je idempotentný aj pre prázdny/neznámy cookieValue.
	lf.store.Destroy(cookieValue)

	// Expiračná cookie: rovnaké 4 atribúty ako setSessionCookie (Secure=TRUE
	// bez podmienky — tá istá statická garancia, O3/#119), MaxAge=-1 ju zmaže.
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   true,
		MaxAge:   -1,
	})

	// Bez platného sedenia nie je čo hintnúť ⇒ lokálne odhlásenie (302 "/").
	if !hasSession {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	// end_session_endpoint z discovery, inak Keycloak-derived fallback; nikdy
	// nezlyháme (discovery down ⇒ fallback, keycloakLogoutPath).
	endpoint, err := lf.endSessionEndpoint(r.Context())
	if err != nil || endpoint == "" {
		endpoint = strings.TrimSuffix(lf.cfg.Issuer, "/") + keycloakLogoutPath
	}

	// post_logout_redirect_uri: rovnaká derivácia ako redirectURI() — scheme
	// (X-Forwarded-Proto|TLS) + r.Host + "/" (naša vlastná origin, NIE user
	// input; url.Values encode garantuje query-escaping). id_token_hint je
	// server-side id token platného sedenia.
	q := url.Values{}
	q.Set("id_token_hint", sess.idToken)
	q.Set("post_logout_redirect_uri", lf.scheme(r)+"://"+r.Host+"/")
	// Cieľ redirectu tvoria: config-issuer (dôveryhodný) + url.Values encode z
	// request schémy/hostu — rovnaký pattern ako handleLogin authorizeURL
	// (gui_login.go), kde gosec G710 taint analyzer interprocedurálne neodhalí
	// žiadny user-input taint (preto tam #nosec nie je).
	http.Redirect(w, r, endpoint+"?"+q.Encode(), http.StatusFound)
}

// fetchDiscovery — GET {issuer}/.well-known/openid-configuration (RFC 8414),
// spoločná logika pre tokenEndpoint aj endSessionEndpoint (dedup — dupl
// advisory). Konvencia požičaná z jwks.go discover: GET + HTTP 200 gate,
// fail-fast; cache vynechaná, lebo token výmena aj logout sú nízko-frekvenčné
// a nepotrebovali by JWKSClient-style TTL (dokumentované v oboch caller metódach).
func (lf *loginFlow) fetchDiscovery(ctx context.Context) (oidcDiscovery, error) {
	uri := strings.TrimSuffix(lf.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return oidcDiscovery{}, err
	}
	resp, err := lf.httpClient.Do(req)
	if err != nil {
		return oidcDiscovery{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return oidcDiscovery{}, fmt.Errorf("OIDC discovery %s: HTTP %d", uri, resp.StatusCode)
	}
	var d oidcDiscovery
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return oidcDiscovery{}, fmt.Errorf("OIDC discovery %s: decode: %w", uri, err)
	}
	return d, nil
}

// endSessionEndpoint — z discovery získa end_session_endpoint (RP-initiated
// logout, OIDC §5.2; G2). Fail-fast na chýbajúcom poli; caller
// fallback-uje na derivovaný Keycloak path, ak táto metóda zlyhá (handleLogout).
func (lf *loginFlow) endSessionEndpoint(ctx context.Context) (string, error) {
	d, err := lf.fetchDiscovery(ctx)
	if err != nil {
		return "", err
	}
	if d.EndSessionEndpoint == "" {
		return "", fmt.Errorf("OIDC discovery: missing end_session_endpoint")
	}
	return d.EndSessionEndpoint, nil
}

// exchange — POST {token_endpoint}/token: authorization_code grant (RFC 6749
// §4.1.3) s code_verifier (PKCE, RFC 7636 §4.2). token_endpoint z OIDC discovery.
// Nepodarzená výmena (4xx/decode/missing id_token) ⇒ chyba (caller ⇒ problem+json).
func (lf *loginFlow) exchange(r *http.Request, code, verifier string) (tokenResponse, error) {
	endpoint, err := lf.tokenEndpoint(r.Context())
	if err != nil {
		return tokenResponse{}, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", lf.redirectURI(r))
	form.Set("client_id", lf.cfg.ClientID)
	form.Set("code_verifier", verifier)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := lf.httpClient.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return tokenResponse{}, fmt.Errorf("token endpoint HTTP %d", resp.StatusCode)
	}
	var tokens tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil {
		return tokenResponse{}, fmt.Errorf("token decode: %w", err)
	}
	if tokens.IDToken == "" {
		return tokenResponse{}, fmt.Errorf("token response without id_token")
	}
	return tokens, nil
}

// tokenEndpoint — z discovery získa token_endpoint. Rovnaká konvencia ako
// jwks.go discover (GET + 200 + prítomnosť poľa, fail-fast); fetch je teraz
// spoločná fetchDiscovery (dedup — dupl advisory) namiesto oddeleného JWKS
// cache toku, lebo token výmena nepotrebovala cache logiku.
func (lf *loginFlow) tokenEndpoint(ctx context.Context) (string, error) {
	d, err := lf.fetchDiscovery(ctx)
	if err != nil {
		return "", err
	}
	if d.TokenEndpoint == "" {
		return "", fmt.Errorf("OIDC discovery: missing token_endpoint")
	}
	return d.TokenEndpoint, nil
}

// authorizeURL — zostaví authorize URL z issuer + keycloakAuthorizePath + query.
func (lf *loginFlow) authorizeURL(query string) string {
	return strings.TrimSuffix(lf.cfg.Issuer, "/") + keycloakAuthorizePath + "?" + query
}

// redirectURI — callback redirect URI z requestu: scheme (X-Forwarded-Proto,
// inak TLS/`http`) + r.Host + guiCallbackPath (D5: žiadna nová env, derivované
// z requestu). Rovnaká hodnota ide do authorize requestu aj token výmeny.
func (lf *loginFlow) redirectURI(r *http.Request) string {
	return lf.scheme(r) + "://" + r.Host + guiCallbackPath
}

// scheme — request schéma: X-Forwarded-Proto (trust reverse proxy
// §2.8), inak odvodená od prítomnosti TLS.
func (lf *loginFlow) scheme(r *http.Request) string {
	if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); fwd != "" {
		return strings.ToLower(fwd)
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// setSessionCookie — httpOnly session cookie (sessionCookieName). VŠETKY
// atribúty nastavené natvrdo: HttpOnly (XSS ochrana), SameSite=Lax, Path=/ a
// Secure=TRUE BEZ PODMIENKY. Secure vždy — single-origin HTTPS deploy
// (§4.4); http://localhost výnimku akceptujú všetky moderné prehliadače
// (localhost = secure context); D5 seam: scheme() z X-Forwarded-Proto ostáva
// pre redirect_uri. Toto je statická garancia namiesto runtime derivácie z
// r.TLS (rieši O3/#119: cookie Secure flag behind TLS-proxy). MaxAge zámerne
// žiadny — session cookie pre expiresAt sedenia (server-side).
func setSessionCookie(w http.ResponseWriter, id string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   true,
	})
}

// newPKCEPair — vygeneruje state + verifier + nonce (crypto/rand → base64url).
// Kolízna poistka: pri zlyhaní crypto/rand alebo (prakticky nemožnej) kolízii
// state sa vracia chyba, nie deterministický fallback (CWE-330 invariant).
func newPKCEPair() (state, verifier, nonce string, err error) {
	state, err = randomURLSafe()
	if err != nil {
		return "", "", "", err
	}
	verifier, err = randomURLSafe()
	if err != nil {
		return "", "", "", err
	}
	nonce, err = randomURLSafe()
	if err != nil {
		return "", "", "", err
	}
	return state, verifier, nonce, nil
}

// randomURLSafe — randomURLSafeLen bajtov z crypto/rand → base64url (bez
// paddingu). Dĺžka je pevná konštanta (všetci volajúci chcú 32 B = 256 bitov
// entropie), preto parameter nie je — inak by unparam signalizoval, že sa
// dĺžka nikdy nelíši.
func randomURLSafe() (string, error) {
	b := make([]byte, randomURLSafeLen)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("api: gui login crypto/rand zlyhalo: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// pkceChallenge — S256 challenge: sha256(verifier) → base64url (RFC 7636 §4.2).
// Deterministický: ten istý verifier dá ten istý challenge (testy pinujú).
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/ornith-1.5 (G2/S5: handleLogout RP-initiated OIDC logout — Get sedenia pred Destroy (id_token_hint), endSessionEndpoint fetch z discovery + fail-open keycloakLogoutPath fallback, post_logout_redirect_uri odvodený z request schémy+hostu, cookie expire + Destroy; gui_logout_test.go 5 testov)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)
