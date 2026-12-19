// JWT validácia + roľová rezolúcia — unit testy (requirement).
//
// Tokeny sa podpisujú lokálne vygenerovanými RSA kľúčmi (newTestRSAKey v
// jwks_test.go), nie sieťou. Overujeme: platný RS256 token prejde; zamietnutie
// pre expired/nbf-future/wrong-aud/wrong-iss/none-alg/HS256-forgery/malformed/
// neznámy-kid; a maticu roľovej rezolúcie (realm + resource_access, hierarchia,
// žiadna rola ⇒ guest).
package api

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// testNow — pevný "teraz" pre všetky testy (injektuje sa do verifiera cez
// WithTimeFunc, takže exp/nbf sa overujú deterministicky).
var testNow = time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)

func fixedClock() func() time.Time { return func() time.Time { return testNow } }

const (
	testIssuer   = "https://oidc.example.com/realms/example"
	testAudience = "gnothective-api"
)

// baseClaims — platný token: iss/aud/exp/nbf/iat v poriadku, žiadne roly.
func baseClaims() *tokenClaims {
	return &tokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "user-123",
			Issuer:    testIssuer,
			Audience:  jwt.ClaimStrings{testAudience},
			IssuedAt:  jwt.NewNumericDate(testNow.Add(-time.Hour)),
			ExpiresAt: jwt.NewNumericDate(testNow.Add(time.Hour)),
			NotBefore: jwt.NewNumericDate(testNow.Add(-time.Hour)),
		},
		Email: "user@example.com",
	}
}

// mustJSON — marshal claims do JSON (pre ručne skladané tokeny: none-alg).
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	return b
}

// signRS256 — podpíš token RS256 s kid v hlavičke.
func signRS256(t *testing.T, key *testRSAKey, claims jwt.Claims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = key.kid
	s, err := token.SignedString(key.priv)
	if err != nil {
		t.Fatalf("sign RS256: %v", err)
	}
	return s
}

// noneToken — token s alg=none a prázdnym podpisom (musí byť zamietnutý).
func noneToken(t *testing.T, claims jwt.Claims) string {
	t.Helper()
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	p := base64.RawURLEncoding.EncodeToString(mustJSON(t, claims))
	return h + "." + p + "."
}

// signHS256Forgery — kanonický útok alg-confusion: útočník podpíše token HS256
// s "tajomstvom" = verejný modul kľúča. Verifier to musí zamietnuť (RS256 je
// jediný povolený alg; keyfunc vracia *rsa.PublicKey, nie []byte).
func signHS256Forgery(t *testing.T, key *rsa.PrivateKey, claims jwt.Claims) string {
	t.Helper()
	secret := key.N.Bytes()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := token.SignedString(secret)
	if err != nil {
		t.Fatalf("sign HS256: %v", err)
	}
	return s
}

// Platný RS256 token s realm rolou admin prejde; rezolúcia identity je správna.
func TestJwtVerify_Valid(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:admin", "gnothective:viewer"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())

	id, err := v.Verify(signRS256(t, k1, claims))
	if err != nil {
		t.Fatalf("platný token zamietnutý: %v", err)
	}
	if id == nil {
		t.Fatal("id je nil pri platnom tokene")
	}
	if id.Subject != "user-123" {
		t.Errorf("Subject = %q, chceme user-123", id.Subject)
	}
	if id.Email != "user@example.com" {
		t.Errorf("Email = %q, chceme user@example.com", id.Email)
	}
	if id.Level != LevelAdmin {
		t.Errorf("Level = %d (%s), chceme %d", id.Level, id.Level, LevelAdmin)
	}
}

// Zamietnutie: každý útočný/nekorektný token musí vrátiť chybu a nil identitu.
func TestJwtVerify_Rejections(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())

	// expired
	expired := baseClaims()
	expired.ExpiresAt = jwt.NewNumericDate(testNow.Add(-time.Minute))
	// nbf v budúcnosti
	nbfFuture := baseClaims()
	nbfFuture.NotBefore = jwt.NewNumericDate(testNow.Add(time.Hour))
	// zlá audience
	wrongAud := baseClaims()
	wrongAud.Audience = jwt.ClaimStrings{"ine-api"}
	// zlý issuer
	wrongIss := baseClaims()
	wrongIss.Issuer = "https://evil.example.com/realms/x"
	// neznámy kid (iný kľúč, iné kid)
	other := newTestRSAKey(t, "kid-other")

	cases := []struct {
		name string
		tok  string
	}{
		{"expired", signRS256(t, k1, expired)},
		{"nbf-future", signRS256(t, k1, nbfFuture)},
		{"wrong-aud", signRS256(t, k1, wrongAud)},
		{"wrong-iss", signRS256(t, k1, wrongIss)},
		{"none-alg", noneToken(t, baseClaims())},
		{"hs256-forgery", signHS256Forgery(t, k1.priv, baseClaims())},
		{"malformed", "toto.nenie.jwt"},
		{"unknown-kid", signRS256(t, other, baseClaims())},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, err := v.Verify(c.tok)
			if err == nil {
				t.Fatalf("očakávali chybu pre %s, identita = %+v", c.name, id)
			}
			if id != nil {
				t.Errorf("%s: identita musí byť nil keď je chyba", c.name)
			}
		})
	}
}

// Matica roľovej rezolúcie: realm roly (s prefixom), resource_access roly
// (service accounty, aj bez prefixu), mix, žiadna rola ⇒ guest, hierarchia
// (MAX úroveň vyhráva), neznáme roly sa ignorujú.
func TestIdentityResolveLevel(t *testing.T) {
	cases := []struct {
		name     string
		realm    []string
		resource []string
		want     RoleLevel
	}{
		{"žiadna rola", nil, nil, LevelGuest},
		{"realm guest", []string{"gnothective:guest"}, nil, LevelGuest},
		{"realm viewer", []string{"gnothective:viewer"}, nil, LevelViewer},
		{"realm editor", []string{"gnothective:editor"}, nil, LevelEditor},
		{"realm admin", []string{"gnothective:admin"}, nil, LevelAdmin},
		{"resource admin (service account, s prefixom)", nil, []string{"gnothective:admin"}, LevelAdmin},
		{"resource admin (service account, bez prefixu)", nil, []string{"admin"}, LevelAdmin},
		{"resource viewer (bez prefixu)", nil, []string{"viewer"}, LevelViewer},
		{"mix viewer(realm)+admin(resource) ⇒ admin", []string{"gnothective:viewer"}, []string{"admin"}, LevelAdmin},
		{"hierarchia viewer+editor ⇒ editor", []string{"gnothective:viewer", "gnothective:editor"}, nil, LevelEditor},
		{"neznáma realm rola ⇒ guest", []string{"gnothective:neznamarola"}, nil, LevelGuest},
		{"negaithective realm rola ⇒ guest", []string{"iny-realm:admin"}, nil, LevelGuest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims := &tokenClaims{}
			claims.RealmAccess.Roles = c.realm
			if c.resource != nil {
				claims.ResourceAccess = map[string]struct {
					Roles []string `json:"roles"`
				}{resourceAPI: {Roles: c.resource}}
			}
			got := resolveLevel(claims)
			if got != c.want {
				t.Errorf("resolveLevel(realm=%v, resource=%v) = %v (%s), chceme %v (%s)",
					c.realm, c.resource, got, got, c.want, c.want)
			}
		})
	}
}

// TestJWTRealmPrefixGuard — #275 (doplnenie zadania 2026-11-22, kroky 1-2):
// realm_access role BEZ prefixu "gnothective:" sa NESMIE vyhodnotiť — inak
// hociktorá realm rola pomenovaná "admin" (napr. z inej client aplikácie
// zdieľajúcej realm) eskaluje na LevelAdmin. Prefix je povinný výhradne pre
// realm zdroj; resource access (service accounty) ostáva bez zmeny — pin
// "resource admin (bez prefixu)" je v TestIdentityResolveLevel.
// Samostatná funkcia so snapshotom TestJWT* — akceptačný príkaz
// `go test ./internal/api -run TestJWT -count=1` ju musí spustiť.
// Pod (2): neprefixované realm roly sa zaznamenajú ako
// unrecognized_realm_role (Warn = ambiguita s reálnou rolou, Debug = iné).
func TestJWTRealmPrefixGuard(t *testing.T) {
	cases := []struct {
		name     string
		realm    []string
		resource []string
		want     RoleLevel
	}{
		{"realm admin BEZ prefixu ⇒ guest (fail-closed)", []string{"admin"}, nil, LevelGuest},
		{"realm editor BEZ prefixu ⇒ guest (fail-closed)", []string{"editor"}, nil, LevelGuest},
		{"realm admin bez prefixu + resource viewer ⇒ viewer", []string{"admin"}, []string{"viewer"}, LevelViewer},
		{"realm admin bez prefixu aj s prefixom ⇒ admin (s prefixom vyhráva)", []string{"admin", "gnothective:admin"}, nil, LevelAdmin},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims := &tokenClaims{}
			claims.RealmAccess.Roles = c.realm
			if c.resource != nil {
				claims.ResourceAccess = map[string]struct {
					Roles []string `json:"roles"`
				}{resourceAPI: {Roles: c.resource}}
			}
			got := resolveLevel(claims)
			if got != c.want {
				t.Errorf("resolveLevel(realm=%v, resource=%v) = %v (%s), chceme %v (%s)",
					c.realm, c.resource, got, got, c.want, c.want)
			}
		})
	}

	t.Run("neprefixované realm roly sa zaznamenajú do logu", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(prev)

		claims := &tokenClaims{}
		claims.RealmAccess.Roles = []string{"admin", "offline_access"}
		resolveLevel(claims)

		out := buf.String()
		if !strings.Contains(out, `"msg":"unrecognized_realm_role"`) {
			t.Fatalf("log neobsahuje unrecognized_realm_role, dostali sme: %q", out)
		}
		// ambiguita (reálna gnothective rola bez prefixu) = Warn — operátor
		// vidí príčinu straty oprávnenia; Keycloak systémová rola = Debug.
		if !strings.Contains(out, `"role":"admin"`) || !strings.Contains(out, `"level":"WARN"`) {
			t.Errorf("ambiguitná rola admin má ísť ako WARN, log: %q", out)
		}
		if !strings.Contains(out, `"role":"offline_access"`) || !strings.Contains(out, `"level":"DEBUG"`) {
			t.Errorf("systémová rola offline_access má ísť ako DEBUG, log: %q", out)
		}
	})
}

// collectRoles vráti len rozpoznané gnothective roly (audit-set), neznáme zahodí.
func TestIdentityCollectRoles(t *testing.T) {
	claims := &tokenClaims{}
	claims.RealmAccess.Roles = []string{"gnothective:admin", "gnothective:neznamarola"}
	claims.ResourceAccess = map[string]struct {
		Roles []string `json:"roles"`
	}{resourceAPI: {Roles: []string{"editor"}}}

	set := collectRoles(claims)
	if len(set) != 2 {
		t.Fatalf("collectRoles = %d rolí, chceme 2 (admin, editor)", len(set))
	}
	if _, ok := set[RoleAdmin]; !ok {
		t.Error("collectRoles neobsahuje admin")
	}
	if _, ok := set[RoleEditor]; !ok {
		t.Error("collectRoles neobsahuje editor")
	}
	if _, ok := set["neznamarola"]; ok {
		t.Error("collectRoles zahŕňa nerozpoznanú rolu 'neznamarola'")
	}
}

// roleLevelOf mapuje kanonické mená na úrovne, neznáme ⇒ -1.
func TestRoleLevelOf(t *testing.T) {
	cases := []struct {
		role Role
		want RoleLevel
	}{
		{RoleGuest, LevelGuest},
		{RoleViewer, LevelViewer},
		{RoleEditor, LevelEditor},
		{RoleAdmin, LevelAdmin},
		{"cudzia", RoleLevel(-1)},
	}
	for _, c := range cases {
		if got := roleLevelOf(c.role); got != c.want {
			t.Errorf("roleLevelOf(%q) = %v, chceme %v", c.role, got, c.want)
		}
	}
	// hierarchia: admin > editor > viewer > guest
	if LevelAdmin <= LevelEditor || LevelEditor <= LevelViewer || LevelViewer <= LevelGuest {
		t.Error("hierarchia úrovní nie je admin>editor>viewer>guest")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
