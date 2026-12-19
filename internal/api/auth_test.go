// RBAC middleware — unit testy (requirement §2.7.4).
//
// Overujeme správanie middleware, nie maticu (matica rola × endpoint príde v
// S3, rbac_matrix_test.go): 401 (missing vs invalid token + WWW-Authenticate),
// 403 (required_role), 200 (dostatočná úroveň), threadovanie identity do
// contextu (IdentityFrom) a kľúčovú kultúru seamu — nil authenticator = route
// odpovedá pre-requirement štýlom (open parita, žiadny 401/403). Tokeny sa podpisujú
// lokálnymi RSA kľúčmi (newTestRSAKey/signRS256 z jwt_test.go), nie sieťou.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// newAuthServer — server s nasadeným authenticatorom + token pre danú úroveň.
// JWKS je zahriaty tým istým kľúčom, ktorým token podpisujeme, takže verify
// prejde (iss/aud/exp/nbf z baseClaims, RS256 z JWKS). realm = testAudience.
func newAuthServer(t *testing.T, level RoleLevel) (*Server, string) {
	t.Helper()
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:" + level.String()}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	srv := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a),
		WithStatsReader(&fakeStatsRead{}),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}))
	return srv, signRS256(t, k1, claims)
}

// doAuth — request s voliteľnou Authorization hlavičkou (mirror do z flows_test).
func doAuth(t *testing.T, srv http.Handler, method, target, authz string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if authz != "" {
		req.Header.Set(authorizationHeader, authz)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// decodeProblem — telo chyby (RFC 9457 problem+json) do mapy; overí content-type.
func decodeProblemMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("neplatný problem+json: %v (%s)", err, rec.Body.String())
	}
	return out
}

// Missing token (žiadna Authorization hlavička) ⇒ 401 + WWW-Authenticate s čistým
// realmom (bez error="invalid_token", lebo Bearer schéma chýba).
func TestRequireLevel_401_MissingToken(t *testing.T) {
	srv, _ := newAuthServer(t, LevelEditor)

	rec := doAuth(t, srv, http.MethodGet, "/api/v1/config/mute-rules", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, chceme 401 (missing token)", rec.Code)
	}
	want := `Bearer realm="gnothective-api"`
	if got := rec.Header().Get(wwwAuthenticateHeader); got != want {
		t.Errorf("WWW-Authenticate = %q, chceme %q", got, want)
	}
	body := decodeProblemMap(t, rec)
	if body["status"].(float64) != float64(http.StatusUnauthorized) {
		t.Errorf("body status = %v, chceme 401", body["status"])
	}
	if _, hasRole := body["required_role"]; hasRole {
		t.Error("401 nesmie niesť required_role (to patrí až 403)")
	}
}

// Invalid token (Bearer prítomný, ale verify zlyhá) ⇒ 401 + WWW-Authenticate s
// error="invalid_token" (rozlíšenie missing-vs-invalid podľa Bearer prítomnosti).
func TestRequireLevel_401_InvalidToken(t *testing.T) {
	srv, _ := newAuthServer(t, LevelEditor)

	rec := doAuth(t, srv, http.MethodGet, "/api/v1/config/mute-rules", "Bearer garbage.token.value")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, chceme 401 (invalid token)", rec.Code)
	}
	got := rec.Header().Get(wwwAuthenticateHeader)
	if got != `Bearer realm="gnothective-api", error="invalid_token"` {
		t.Errorf("WWW-Authenticate = %q, chceme realm + error=\"invalid_token\"", got)
	}
}

// Viewer na editor route (mute-rules GET = editor per U4) ⇒ 403 + required_role
// = kanonické meno požadovanej úrovne (verbatim).
func TestRequireLevel_403_InsufficientLevel(t *testing.T) {
	srv, viewerToken := newAuthServer(t, LevelViewer)

	rec := doAuth(t, srv, http.MethodGet, "/api/v1/config/mute-rules", "Bearer "+viewerToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, chceme 403 (viewer < editor)", rec.Code)
	}
	body := decodeProblemMap(t, rec)
	if body["required_role"] != "editor" {
		t.Errorf("required_role = %v, chceme \"editor\"", body["required_role"])
	}
	if body["status"].(float64) != float64(http.StatusForbidden) {
		t.Errorf("body status = %v, chceme 403", body["status"])
	}
}

// Editor na editor route ⇒ 200 (dostatočná úroveň prejde na handler; mute-rules
// GET vráti prázdne pole = 200, always-array).
func TestRequireLevel_200_SufficientLevel(t *testing.T) {
	srv, editorToken := newAuthServer(t, LevelEditor)

	rec := doAuth(t, srv, http.MethodGet, "/api/v1/config/mute-rules", "Bearer "+editorToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (editor >= editor), telo = %s", rec.Code, rec.Body.String())
	}
}

// Viewer na viewer route (stats) ⇒ 200; ten istý viewer na editor route ⇒ 403.
// Overenie, že RequireLevel rozlišuje úrovne per-route.
func TestRequireLevel_Viewer_ReadAllowed_MutateForbidden(t *testing.T) {
	srv, viewerToken := newAuthServer(t, LevelViewer)

	if rec := doAuth(t, srv, http.MethodGet, "/api/v1/stats", "Bearer "+viewerToken); rec.Code != http.StatusOK {
		t.Errorf("stats (viewer) = %d, chceme 200, telo = %s", rec.Code, rec.Body.String())
	}
	if rec := doAuth(t, srv, http.MethodGet, "/api/v1/config/mute-rules", "Bearer "+viewerToken); rec.Code != http.StatusForbidden {
		t.Errorf("mute-rules GET (viewer) = %d, chceme 403", rec.Code)
	}
}

// Platný token ⇒ identita sa threadne do contextu (subject/email/level), nie
// anonymousSubject. Overené priamo cez handler, ktorý číta IdentityFrom.
func TestRequireLevel_ThreadsIdentity(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:editor"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)

	var gotSubject, gotEmail string
	var gotLevel RoleLevel
	h := a.RequireLevel(LevelViewer)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := IdentityFrom(r.Context())
		gotSubject, gotEmail, gotLevel = id.Subject, id.Email, id.Level
		w.WriteHeader(http.StatusOK)
	}))

	rec := doAuth(t, h, http.MethodGet, "/x", "Bearer "+signRS256(t, k1, claims))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200", rec.Code)
	}
	if gotSubject != "user-123" || gotEmail != "user@example.com" || gotLevel != LevelEditor {
		t.Errorf("identity = (%q,%q,%v), chceme (user-123, user@example.com, editor)",
			gotSubject, gotEmail, gotLevel)
	}
}

// IdentityFrom: neprítomný kľúč ⇒ nulová identita (guest, prázdny subject);
// prítomný ⇒ vráti vloženú identitu.
func TestIdentityFrom(t *testing.T) {
	if id := IdentityFrom(context.Background()); id.Level != LevelGuest || id.Subject != "" {
		t.Errorf("absent IdentityFrom = %+v, chceme guest + prázdny subject", id)
	}
	want := identity{Subject: "user-1", Email: "u@e.com", Level: LevelEditor}
	got := IdentityFrom(context.WithValue(context.Background(), identityKey{}, want))
	if got.Subject != want.Subject || got.Email != want.Email || got.Level != want.Level {
		t.Errorf("IdentityFrom = %+v, chceme %+v", got, want)
	}
}

// Nil authenticator = nemontované: chránené route odpovedajú pre-requirement štýlom
// (seam kultúra, frozen-spec: nesadiť = open). Žiadny 401/403 — čítacia route
// (stats) = 200 a mutačná route (mute-rule POST) = 201, ako pred requirement.
func TestNilAuthenticator_OpenBehaviorParity(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"},
		WithStatsReader(&fakeStatsRead{}),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}))

	// viewer read route bez tokenu → 200 (nie 401)
	if rec := do(t, srv, http.MethodGet, "/api/v1/stats"); rec.Code != http.StatusOK {
		t.Errorf("stats bez authenticatoru = %d, chceme 200 (open parita)", rec.Code)
	}
	// editor mutačná route bez tokenu → 201 (nie 401): POST prejde až na handler
	rec := postBody(t, srv, "/api/v1/config/mute-rules",
		`{"service":"prometheus","flow":"node_health","severity":"high","ttl_hours":48}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mute-rule POST bez authenticatoru = %d, chceme 201 (open parita), telo = %s",
			rec.Code, rec.Body.String())
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
