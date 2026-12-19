// JWKS klient pre OIDC (requirement §2.7.4).
//
// Prečo cache a nie per-request introspekcia: každý request by ťahal JWKS z
// Keycloaku = latencia navyše a tvrdá závislosť na dostupnosti realmu pri
// každom volaní. Namiesto toho sadu verejných kľúčov stiahneme raz za TTL
// (default 5 min) a podpis tokenu overujeme z pamäte. Introspekcia
// per-request je zámerne vynechaná (ju zakazuje).
//
// Dve životne dôležité vlastnosti pre výpadok Keycloaku
//   - STALE-KEYS-KEEP-WORKING: ak background refresh zlyhá (realmu 5xx alebo
//     nedostupnosť), staré kľúče ostávajú použiteľné — access token platí do
//     svojej exp (~15 min), nie do nášho cache okna. Vyhadzovať kľúče pri
//     chybe refreshu by lámalo platné tokeny (fail-closed na legitímnom
//     volajúcom).
//   - MERGE-BY-KID, ŽIADNA EVIKCIA VNÚTRI TTL: refresh kľúče do sady PRIDÁVA
//     (merge podľa kid), NIKDY ich neodstraňuje. Odstránený kľúč totiž môže
//     stále podpisovať tokeny v obehu medzi rotáciou; jeho vyhadzovanie by
//     lámalo tie tokeny skôr, než expirujú. Revokácia sa rieši krátkou exp
//     tokenu + rotáciou kľúčov, nie evikciou z cache (zdokumentované v
//     decision record).
//
// Testovateľnosť: clock aj http klient sú injectnuteľné (konštruktor), takže
// TTL expiry a výpadok refreshu sa overujú posunom hodín a fake serverom, nie
// reálnym časom ani sieťou.
package api

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// defaultJWKSCacheTTL — predvolená životnosť cache, ak volajúci nepošle svoju
// hodnotu (konštruktor). Nie je to ladenie: je to hodnota z normy
// = 5 min; config.DefaultJWKSCacheTTL). Používa sa len ako safety-net fallback
// pre konštrukciu s cacheTTL <= 0.
const defaultJWKSCacheTTL = 5 * time.Minute

// oidcDiscovery — časť OIDC discovery dokumentu (.well-known/openid-configuration,
// RFC 8414). Zaujíma nás jwks_uri (sadza kľúčov pre jwt.go), token_endpoint
// (gui_login.go: výmena authorization_code za tokeny, RFC 6749 §3.1) a
// end_session_endpoint (gui_login.go: RP-initiated logout, OIDC §5.2 —
// G2). Všetky tri sú štandardné členy RFC 8414 discovery; gui_login.go ich číta
// z tej istej štruktúry.
type oidcDiscovery struct {
	JWKSURI            string `json:"jwks_uri"`
	TokenEndpoint      string `json:"token_endpoint"`
	EndSessionEndpoint string `json:"end_session_endpoint"`
}

// jwkRecord — jeden RSA JWK záznam (RFC 7517). `n` (modul) a `e` (verejný
// exponent) sú base64url bez paddingu (RFC 7515 §2) — dekódajú sa na big.Int a
// zložia do *rsa.PublicKey. `kty` filtruje na RSA (RS256 = RSA), ostatné typy
// (EC, OKP) sa ignorujú.
type jwkRecord struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// jwksSet — množina JWK záznamov (.well-known/jwks.json, RFC 7517 §5).
type jwksSet struct {
	Keys []jwkRecord `json:"keys"`
}

// JWKSClient — cache RSA verejných kľúčov z OIDC JWKS endpointu.
//
// Vrstvenie (§4.5): tento klient je čistá doprava + cache kľúčov
// nepozná validáciu tokenu ani roly — tú robí JWTVerifier v jwt.go nad ním.
// api týmto balíkom neimportuje config ani store: issuer/audience/cacheTTL a
// httpClient/clock mu dodá konštruktor (kompozičný koreň cmd v S4).
type JWKSClient struct {
	issuer     string
	httpClient *http.Client
	cacheTTL   time.Duration
	clock      func() time.Time

	mu        sync.RWMutex
	kidToKey  map[string]*rsa.PublicKey // merge-by-kid, bez evikcie
	fetchedAt time.Time                 // čas posledného ÚSPEŠNÉHO fetchu
	jwksURI   string                    // z discovery; prázdny kým sa neodisponuje
}

// NewJWKSClient — klient s injectnuteľným clock + http klientom (testy).
// Nil httpClient/clock ⇒ produkčný default; cacheTTL <= 0 ⇒ defaultJWKSCacheTTL.
func NewJWKSClient(issuer string, httpClient *http.Client, cacheTTL time.Duration, clock func() time.Time) *JWKSClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if cacheTTL <= 0 {
		cacheTTL = defaultJWKSCacheTTL
	}
	if clock == nil {
		clock = time.Now
	}
	return &JWKSClient{
		issuer:     issuer,
		httpClient: httpClient,
		cacheTTL:   cacheTTL,
		clock:      clock,
		kidToKey:   make(map[string]*rsa.PublicKey),
	}
}

// Warm — synchronne načítaj kľúče pred prvou validáciou (jedna blocking cesta:
// discovery {issuer}/.well-known/openid-configuration → jwks_uri → JWKS sada).
// Samotný Warm je blocking fetch, no kompozičný koreň (cmd/gnothective/main.go:
// authServerOptions) ho spúšťa ASYNCHRÓNNE v gorutine a chybu spracuje ako WARN,
// NIE ako zlyhanie štartu: binárka musí nabehnúť aj keď realm nie je dosiahnuteľný
// (kube liveness + vrstva-0 route /healthz//openapi.json sú bez auth a musia ísť,
// e2e-smoke beží hermeticky). Kým sa kľúče nenačítajú, chránené route vracajú 401
// (token sa nedá overiť bez verejného kľúča — fail-closed na volajúcom, nie tichá
// illúzia funkčnej auth). Po ÚSPEŠNOM Warm je kidToKey naplnený a fetchedAt nastavený.
func (c *JWKSClient) Warm(ctx context.Context) error {
	return c.discoverAndFetch(ctx)
}

// discoverAndFetch — spoločné jadro pre Warm aj Refresh (S4144: telo identické
// s "Warm", extrahovaný shared helper): OIDC discovery → jwks_uri → fetchAndMerge.
// Obe cesty (blocking Warm, background Refresh) zdieľajú tú istú sekvenciu,
// rozdiel je len v doc-komentári a calling kontexte.
func (c *JWKSClient) discoverAndFetch(ctx context.Context) error {
	if err := c.ensureDiscovered(ctx); err != nil {
		return err
	}
	c.mu.RLock()
	uri := c.jwksURI
	c.mu.RUnlock()
	return c.fetchAndMerge(ctx, uri)
}

// Refresh — jeden background refresh JWKS sady (volaný refresh timerom po
// uplynutí cacheTTL). Merge + stale-keep: pri chybe (Keycloak výpadok/5xx) sa
// staré kľúče NEvyhodia, fetchedAt sa neaktualizuje — tokeny v obehu stále
// overíme do ich exp. Chyba sa vracia callerovi (ten ju zloguje), validácia
// touto cestou NEprestane bežať.
func (c *JWKSClient) Refresh(ctx context.Context) error {
	return c.discoverAndFetch(ctx)
}

// ensureDiscovered — ak sa ešte neobjavil jwks_uri, vykonaj OIDC discovery.
// Zámok držíme len na zápis výsledku; sieťový fetch ide mimo zámku, aby
// neblokoval čítanie kľúčov (Key).
func (c *JWKSClient) ensureDiscovered(ctx context.Context) error {
	c.mu.RLock()
	known := c.jwksURI != ""
	c.mu.RUnlock()
	if known {
		return nil
	}
	uri, err := c.discover(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.jwksURI = uri
	c.mu.Unlock()
	return nil
}

// discover — z {issuer}/.well-known/openid-configuration (RFC 8414) získa
// jwks_uri. Overí HTTP 200 + prítomnosť jwks_uri; inak chyba (fail-fast).
func (c *JWKSClient) discover(ctx context.Context) (string, error) {
	uri := strings.TrimSuffix(c.issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OIDC discovery %s: HTTP %d", uri, resp.StatusCode)
	}
	var d oidcDiscovery
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return "", fmt.Errorf("OIDC discovery %s: decode: %w", uri, err)
	}
	if d.JWKSURI == "" {
		return "", fmt.Errorf("OIDC discovery %s: chýba jwks_uri", uri)
	}
	return d.JWKSURI, nil
}

// fetchAndMerge — stiahni JWKS sadu z uri a ZLUČ ju do kidToKey (merge-by-kid,
// bez evikcie). Pri HTTP != 200 alebo chybe decode sa vracia chyba a staré
// kľúče ostávajú (fetchedAt sa neaktualizuje ⇒ ďalšie okno ostáva stale).
func (c *JWKSClient) fetchAndMerge(ctx context.Context, uri string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS %s: HTTP %d", uri, resp.StatusCode)
	}
	var set jwksSet
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return fmt.Errorf("JWKS %s: decode: %w", uri, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rec := range set.Keys {
		if rec.Kty != "RSA" {
			continue // RS256 = RSA; EC/OKP atď. z tejto sady nepoužívame
		}
		key, err := parseRSA(rec)
		if err != nil {
			// Jeden pokazený záznam v sade neláme celú sadu — preskočíme ho,
			// zvyšné kľúče sa zlučú normálne.
			continue
		}
		c.kidToKey[rec.Kid] = key // merge-by-kid: pridávame, nevyhadzujeme
	}
	c.fetchedAt = c.clock()
	return nil
}

// StartRefreshLoop — background refresh timer: každých cacheTTL volá Refresh
// v goroutine (neblokuje validáciu) a zastaví sa pri ctx.Done(). Kompozičný
// koreň ho spustí po Warm. onError dostane chybu refreshu na zlogovanie
// (cmd má logger; api ho nemá — injectneme ho, nie globálny log). Stale-keep
// garantuje, že výpadok realmu medzitým neláme platné tokeny.
//
// Unit testy túto goroutine nespúšťajú — TTL expiry a výpadok refreshu sa
// overujú priamo cez shouldRefresh + Refresh s injectnuteľným clockom.
func (c *JWKSClient) StartRefreshLoop(ctx context.Context, onError func(error)) {
	d := c.cacheTTL
	if d <= 0 {
		d = defaultJWKSCacheTTL
	}
	ticker := time.NewTicker(d)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := c.Refresh(ctx); err != nil && onError != nil {
					onError(err)
				}
			}
		}
	}()
}

// shouldRefresh — true ak cache expirovala (now - fetchedAt >= cacheTTL) alebo
// sme ešte nikdy neťahali. Clock je injectnuteľný ⇒ testovateľné bez time.Sleep;
// refresh timer (produkcia) na tejto predikáte nestojí, iba periodicky volá
// Refresh, ale táto metóda je kanonická definícia „stale" pre testy.
func (c *JWKSClient) shouldRefresh(now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.fetchedAt.IsZero() {
		return true
	}
	return now.Sub(c.fetchedAt) >= c.cacheTTL
}

// Key — verejný kľúč pre kid z cache. Žiadny fetch (validácia nesmie čakať na
// sieť). Kid "" alebo neznámy ⇒ ok=false; caller (keyFunc) to preloží na 401.
func (c *JWKSClient) Key(kid string) (*rsa.PublicKey, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	key, ok := c.kidToKey[kid]
	return key, ok
}

// parseRSA — base64url n/e → *rsa.PublicKey (RFC 7515 §2, RFC 3447).
func parseRSA(rec jwkRecord) (*rsa.PublicKey, error) {
	n, err := base64urlBigInt(rec.N)
	if err != nil {
		return nil, fmt.Errorf("kid %q: modul n: %w", rec.Kid, err)
	}
	e, err := base64urlBigInt(rec.E)
	if err != nil {
		return nil, fmt.Errorf("kid %q: exponent e: %w", rec.Kid, err)
	}
	if n.Sign() <= 0 {
		return nil, fmt.Errorf("kid %q: nulový modul", rec.Kid)
	}
	// RSA verejný exponent musí byť kladný 32-bit int (štandardne 65537 = 0x010001).
	// Porovnávame big.Int priamo (Int64() by tiše orezal); až potom konvertujeme.
	maxE := big.NewInt(1<<31 - 1)
	if e.Cmp(big.NewInt(0)) <= 0 || e.Cmp(maxE) > 0 {
		return nil, fmt.Errorf("kid %q: exponent %s mimo rozsah 32-bit int", rec.Kid, e.String())
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

// base64urlBigInt — base64url (RawURL, bez paddingu) → *big.Int.
func base64urlBigInt(s string) (*big.Int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(raw), nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 rem-c1 L-3: Warm doc — async WARN semantika, nie fail-fast startup claim, podľa main.go authServerOptions wiring)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #48 S2: oidcDiscovery rozšírený o token_endpoint pre GUI PKCE token výmenu, gui_login.go)
// Modified by AI Kilo, used model litellm/ornith-1.5 (G2/S5: oidcDiscovery rozšírený o end_session_endpoint pre RP-initiated OIDC logout, gui_login.go endSessionEndpoint)
