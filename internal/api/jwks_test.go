// JWKS klient — unit testy (requirement).
//
// Sieť je fake (httptest server, nie reálny Keycloak): server odpovedá
// openid-configuration + JWKS s vygenerovanými testovacími RSA kľúčmi. Čas je
// injectnuteľný (mutable clock), takže TTL expiry a refetch sa overujú posunom
// hodín, nie time.Sleep. Background refresh goroutine (StartRefreshLoop) sa
// nespúšťa — testujú sa jej primitíva (shouldRefresh + Refresh + Warm + Key).
package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- testovacie RSA kľúče + JWKS JSON ---

// testRSAKey — jedna vygenerovaná RSA dvojica + kid pre testy.
type testRSAKey struct {
	kid  string
	priv *rsa.PrivateKey
}

// newTestRSAKey — vygeneruje RSA kľúč (2048 bitov) s daným kid.
func newTestRSAKey(t *testing.T, kid string) *testRSAKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generovanie RSA kľúča: %v", err)
	}
	return &testRSAKey{kid: kid, priv: priv}
}

// jwkRecord — verejná časť kľúča ako JWK záznam pre JWKS endpoint (n/e base64url).
func (k *testRSAKey) jwkRecord() jwkRecord {
	return jwkRecord{
		Kty: "RSA",
		Kid: k.kid,
		N:   base64.RawURLEncoding.EncodeToString(k.priv.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.priv.E)).Bytes()),
	}
}

// --- fake JWKS server s ovládateľnými odpoveďami ---

// jwksControl — stav fake servera, meniteľný za behu (rotácia kľúčov, 5xx).
type jwksControl struct {
	mu              sync.Mutex
	jwksStatus      int
	discoveryStatus int
	keys            []jwkRecord
	hits            int // počet požiadaviek na jwks endpoint
}

func newCtrl(keys []jwkRecord) *jwksControl {
	return &jwksControl{jwksStatus: http.StatusOK, discoveryStatus: http.StatusOK, keys: keys}
}

func (c *jwksControl) jwksHits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits
}

func (c *jwksControl) setJWKSStatus(code int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jwksStatus = code
}

func (c *jwksControl) setKeys(keys []jwkRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = keys
}

// newJWKSServer — httptest server: /.well-known/openid-configuration vracia
// jwks_uri späť na seba (r.Host), /jwks.json vracia sadu kľúčov. Obe odpovede
// sú ovládateľné cez jwksControl (status + kľúče).
func newJWKSServer(t *testing.T, ctrl *jwksControl) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration"):
			ctrl.mu.Lock()
			code := ctrl.discoveryStatus
			ctrl.mu.Unlock()
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"jwks_uri": "http://" + r.Host + "/jwks.json",
			})
		case strings.HasSuffix(r.URL.Path, "/jwks.json"):
			ctrl.mu.Lock()
			code := ctrl.jwksStatus
			ctrl.keys = append([]jwkRecord(nil), ctrl.keys...) // snapshot
			ctrl.hits++
			ctrl.mu.Unlock()
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": ctrl.keys})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// newWarmedJWKS — JWKSClient napojený na fake server s danými kľúčmi a synchronne
// zahriaty (Warm). Spoločný helper pre jwt_test.go aj jwks_test.go.
func newWarmedJWKS(t *testing.T, clock func() time.Time, keys ...*testRSAKey) *JWKSClient {
	t.Helper()
	records := make([]jwkRecord, len(keys))
	for i, k := range keys {
		records[i] = k.jwkRecord()
	}
	ctrl := newCtrl(records)
	srv := newJWKSServer(t, ctrl)
	t.Cleanup(srv.Close)
	c := NewJWKSClient(srv.URL, srv.Client(), 5*time.Minute, clock)
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("JWKS Warm: %v", err)
	}
	return c
}

// --- testy ---

// Warm naplní cache z discovery → jwks_uri; Key vracia kľúč podľa kid, neznámy
// kid ⇒ false.
func TestJwksWarmAndKey(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	c := newWarmedJWKS(t, nil, k1)

	got, ok := c.Key("kid-1")
	if !ok {
		t.Fatal("Key(kid-1) = false, chceme true po Warm")
	}
	if got == nil || got.N.Cmp(k1.priv.N) != 0 {
		t.Errorf("Key(kid-1) vrátil zlý kľúč")
	}
	if _, ok := c.Key("neznámy"); ok {
		t.Error("Key(neznámy) = true, chceme false")
	}
	if _, ok := c.Key(""); ok {
		t.Error("Key(\"\") = true, chceme false")
	}
}

// shouldRefresh riadené injectnuteľnými hodinami: nikdy-neťahali ⇒ true,
// fresh ⇒ false, na/za TTL ⇒ true.
func TestJwksShouldRefresh(t *testing.T) {
	c := NewJWKSClient("https://issuer.test", nil, 5*time.Minute, nil)
	t0 := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		fetchedAt time.Time
		now       time.Time
		want      bool
	}{
		{"nikdy-neťahali", time.Time{}, t0, true},
		{"fresh", t0, t0.Add(5*time.Minute - time.Second), false},
		{"na-TTL", t0, t0.Add(5 * time.Minute), true},
		{"stale", t0, t0.Add(6 * time.Minute), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c.mu.Lock()
			c.fetchedAt = tc.fetchedAt
			c.mu.Unlock()
			if got := c.shouldRefresh(tc.now); got != tc.want {
				t.Errorf("shouldRefresh(now=%s, fetchedAt=%s) = %v, chceme %v", tc.now, tc.fetchedAt, got, tc.want)
			}
		})
	}
}

// Po Warm (1 fetch) posun hodín za TTL ⇒ shouldRefresh=true a Refresh znova
// ťahá (2. fetch). Overenie, že TTL expiry vedie k refetchu.
func TestJwksRefresh_RefetchAfterTTL(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	ctrl := newCtrl([]jwkRecord{k1.jwkRecord()})
	srv := newJWKSServer(t, ctrl)
	t.Cleanup(srv.Close)

	t0 := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	now := t0
	c := NewJWKSClient(srv.URL, srv.Client(), 5*time.Minute, func() time.Time { return now })
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	if hits := ctrl.jwksHits(); hits != 1 {
		t.Fatalf("po Warm očakávam 1 jwks fetch, dostal %d", hits)
	}

	// Ešte pod TTL: shouldRefresh hovorí, že netreba.
	now = t0.Add(4 * time.Minute)
	if c.shouldRefresh(now) {
		t.Fatal("shouldRefresh pod TTL = true, chceme false")
	}

	// Za TTL: treba refetch.
	now = t0.Add(5*time.Minute + time.Second)
	if !c.shouldRefresh(now) {
		t.Fatal("shouldRefresh za TTL = false, chceme true")
	}
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if hits := ctrl.jwksHits(); hits != 2 {
		t.Fatalf("po refetch za TTL očakávam 2 jwks fetch, dostal %d", hits)
	}
}

// Rotácia/odstránenie kľúča: refresh sadu, v ktorej kid-1 už nie je.
// MERGE-BY-KID ⇒ kid-1 ostáva (žiadna evikcia), kid-3 pribudne.
func TestJwksRefresh_MergeNoEviction(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	k2 := newTestRSAKey(t, "kid-2")
	k3 := newTestRSAKey(t, "kid-3")
	ctrl := newCtrl([]jwkRecord{k1.jwkRecord(), k2.jwkRecord()})
	srv := newJWKSServer(t, ctrl)
	t.Cleanup(srv.Close)

	c := NewJWKSClient(srv.URL, srv.Client(), 5*time.Minute, nil)
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("Warm: %v", err)
	}

	// Nová sada: kid-1 odstránený, kid-3 pridaný.
	ctrl.setKeys([]jwkRecord{k2.jwkRecord(), k3.jwkRecord()})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	for _, kid := range []string{"kid-1", "kid-2", "kid-3"} {
		if _, ok := c.Key(kid); !ok {
			t.Errorf("merge-by-kid: Key(%s) = false po refresh (kid-1 má ostať, kid-3 má pribudnúť)", kid)
		}
	}
}

// Keycloak 5xx počas refreshu: Refresh vráti chybu, ale staré kľúče ostávajú
// použiteľné (STALE-KEYS-KEEP-WORKING).
func TestJwksRefresh_500_StaleKeep(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	ctrl := newCtrl([]jwkRecord{k1.jwkRecord()})
	srv := newJWKSServer(t, ctrl)
	t.Cleanup(srv.Close)

	c := NewJWKSClient(srv.URL, srv.Client(), 5*time.Minute, nil)
	if err := c.Warm(context.Background()); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	if _, ok := c.Key("kid-1"); !ok {
		t.Fatal("kid-1 chýba po Warm")
	}

	// Realm padne počas refreshu.
	ctrl.setJWKSStatus(http.StatusInternalServerError)
	if err := c.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh pri HTTP 500 musí vrátiť chybu")
	}

	// Starý kľúč stále v cache ⇒ tokeny v obehu sa overia.
	if _, ok := c.Key("kid-1"); !ok {
		t.Error("stale-keep: kid-1 bol vyhodený napriek chybe refreshu")
	}
}

// parseRSA odmietne kľúč s nulovým modulom (obranná validácia).
func TestJwksParseRSA_ZeroModulus(t *testing.T) {
	rec := jwkRecord{
		Kty: "RSA",
		Kid: "bad",
		N:   base64.RawURLEncoding.EncodeToString(big.NewInt(0).Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(65537).Bytes()),
	}
	if _, err := parseRSA(rec); err == nil {
		t.Fatal("parseRSA s nulovým modulom musí zlyhať")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
