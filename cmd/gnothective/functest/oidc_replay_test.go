//go:build e2e

// OIDC replay fixtúra pre e2e smoke (requirement): aby e2e bežal
// nad MONTOVANOU auth (binárka montuje OIDC authenticator keď GNOT_OIDC_ISSUER
// nenulová — main.go:471-507), replay server musí hrať Keycloak: obslúži
// .well-known/openid-configuration (jwks_uri späť na seba) + jwks.json s verejným
// RSA kľúčom a vie podpísať RS256 access token (issuer=replay base/realms/ashlin,
// audience=gnothective-api). Binárka si tak zahriaje JWKS cache z replay stubu
// (async Warm, nie blokovanie štartu) a sondy posielajú Bearer token ním podpísaný.
//
// Vzor je rovnaký ako internal/api jwks_test.go (newTestRSAKey + fake discovery/
// JWKS server), ale v tomto balíku: helpers sú runtime-generované v fixtúre, nie
// importované (test-only helpers iného balíka sa importovať nedajú). Kľúč SA
// generuje v teste (crypto/rsa 2048), nie predgenerovaný — žiadny tajný materiál
// v repozitári.
package functest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// fixtureRealmPath — kanonická realm cesta replay issuera. GNOT_OIDC_ISSUER je
// {replayBase}/realms/ashlin (support_test.go serviceEnv), takže discovery beží
// na {base}/realms/ashlin/.well-known/openid-configuration a jwks_uri na
// {base}/realms/ashlin/jwks.json — rovnaký tvar ako reálny Keycloak ashlin realm.
const fixtureRealmPath = "/realms/ashlin"

// fixtureOIDCIssuer — zostaví issuer z replay base (support_test.go:397 semantika:
// GNOT_OIDC_ISSUER = replayBase + /realms/ashlin).
func fixtureOIDCIssuer(base string) string { return base + fixtureRealmPath }

// fixtureRSAKey — jedna runtime-generovaná RSA dvojica + kid pre OIDC fixtúru
// (rovnaký vzor ako newTestRSAKey v internal/api jwks_test.go:28-41).
type fixtureRSAKey struct {
	kid  string
	priv *rsa.PrivateKey
}

// newFixtureRSAKey — vygeneruje RSA kľúč (2048 bitov) s daným kid.
func newFixtureRSAKey(t *testing.T, kid string) *fixtureRSAKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generovanie RSA kľúča pre OIDC fixtúru: %v", err)
	}
	return &fixtureRSAKey{kid: kid, priv: priv}
}

// jwkRecord — verejná časť kľúča ako JWK záznam (.well-known/jwks.json, RFC 7517):
// n (modul) a e (verejný exponent) base64url bez paddingu, kty=RSA (RS256 = RSA).
func (k *fixtureRSAKey) jwkRecord() map[string]string {
	return map[string]string{
		"kty": "RSA",
		"kid": k.kid,
		"n":   base64.RawURLEncoding.EncodeToString(k.priv.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.priv.E)).Bytes()),
	}
}

// fixtureClaims — claimy access tokenu ashlin realmu (zrkadlo tokenClaims z
// internal/api jwt.go:103 — RegisteredClaims nesie iss/aud/exp/nbf/sub/iat,
// realm_access je Keycloak-špecifické). Používa sa len na podpis v fixtúre;
// overenie robí produkčný tokenClaims v binárke.
type fixtureClaims struct {
	jwt.RegisteredClaims
	RealmAccess struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	Email string `json:"email"`
}

// signFixtureToken — podpíš RS256 access token daným fixtúra-kľúčom. iss/aud/sub
// a realm roly dodá caller; iat/nbf/exp sa viažu na terajšok (binárka overuje
// time.Now, takže token musí platiť „teraz" — nie injectnuteľné hodiny ako v
// internal/api testoch, lebo e2e beží nad reálnym procesom).
func signFixtureToken(t *testing.T, key *fixtureRSAKey, issuer, audience, subject string, roles []string) string {
	t.Helper()
	now := time.Now()
	claims := &fixtureClaims{}
	claims.Subject = subject
	claims.Issuer = issuer
	claims.Audience = jwt.ClaimStrings{audience}
	claims.IssuedAt = jwt.NewNumericDate(now)
	claims.NotBefore = jwt.NewNumericDate(now.Add(-time.Minute))
	claims.ExpiresAt = jwt.NewNumericDate(now.Add(time.Hour))
	claims.RealmAccess.Roles = roles
	claims.Email = subject + "@replay.invalid"

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = key.kid
	s, err := token.SignedString(key.priv)
	if err != nil {
		t.Fatalf("podpis RS256 fixtúra tokenu: %v", err)
	}
	return s
}

// mountOIDCReplay — pripojí OIDC replay endpointy na mux replay servera:
//   - {realm}/.well-known/openid-configuration ⇒ {jwks_uri: http://r.Host{realm}/jwks.json}
//     (jwks_uri cez r.Host, takže nepotrebuje poznať base URL vopred — rovnaký
//     trik ako newJWKSServer v internal/api jwks_test.go:89);
//   - {realm}/jwks.json ⇒ {"keys":[{verejný kľúč fixtúry}]}.
//
// Registerácia pred catch-all "/" (ServeMux uprednostňuje konkrétnejší pattern,
// ale poradie držím explicitné kvôli čitateľnosti). Zvyšok ciest ostáva na
// existujúcom catch-all (deps pingy + hermetický 200).
func mountOIDCReplay(mux *http.ServeMux, key *fixtureRSAKey) {
	discoveryPath := fixtureRealmPath + "/.well-known/openid-configuration"
	jwksPath := fixtureRealmPath + "/jwks.json"

	mux.HandleFunc(discoveryPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": "http://" + r.Host + jwksPath})
	})
	mux.HandleFunc(jwksPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{key.jwkRecord()}})
	})
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
