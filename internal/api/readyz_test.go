// GET /readyz — kontraktové testy readiness gate (requirement, F-803/DEP-06
// §2.10/§2.7.1 vrstva 0, F-803, Q-202, DEP-06).
//
// Overujú rozhodnutie sondy (200/503), nie forenznú stopu (parity health.go:
// infra_test.go):
//   - Ready()==true  → 200 s F-803 agregátom (deps + outbox),
//   - Ready()==false → 503 s blocking="db" (only-DB semantika, DEP-06),
//   - nil seam       → 503 honest (blocking="unknown", žiadna falošne zelená),
//   - routing/auth   → guest vrstva 0 (200 aj bez tokenu, aj s nasadeným auth),
//   - /healthz       → NEMENNÝ liveness (200 aj pri DB down).
//
// DEP-06 scenár: falošný provider false → 503 (K8s odoberie pod), potom true →
// 200 (recovery = pod sa vráti po DB heal, parita reinstalácie podu).
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeReadinessTest — mutable ReadinessProvider pre readyz testy (scenáre
// DEP-06 recovery). Nie je to ten istý stub ako fakeReadiness v rbac_matrix_test.go
// (tam je nemenný pripravený pre maticu).
type fakeReadinessTest struct{ ready bool }

func (f *fakeReadinessTest) Ready() bool { return f.ready }

// TestReadyzReady200 — Ready()==true: gate otvorený, 200, status „ready",
// F-803 agregát prítomný (deps z health seamu ak je nasadený).
func TestReadyzReady200(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"},
		WithReadinessProvider(&fakeReadinessTest{ready: true}),
		WithHealthStatus(fakeHealthOK()))
	rec := do(t, srv, http.MethodGet, "/readyz")

	body := decodeReadyMap(t, rec)
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz (ready) = %d, chceme 200 (telo: %s)", rec.Code, rec.Body.Bytes())
	}
	if body["status"] != "ready" {
		t.Errorf("status = %v, chceme \"ready\"", body["status"])
	}
	if body["service"] != domain.ServiceName {
		t.Errorf("service = %v, chceme %q", body["service"], domain.ServiceName)
	}
	if _, has := body["blocking"]; has {
		t.Errorf("blocking prítomné pri pripravenom stave (200) — má chýbať: %v", body["blocking"])
	}
}

// TestReadyzNotReady503 — Ready()==false: gate zatvorený, 503, „DB down" tvar
// (blocking="db", only-DB semantika DEP-06/ Q-202).
func TestReadyzNotReady503(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"},
		WithReadinessProvider(&fakeReadinessTest{ready: false}),
		WithHealthStatus(fakeHealthDBDown()))
	rec := do(t, srv, http.MethodGet, "/readyz")

	body := decodeReadyMap(t, rec)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz (DB down) = %d, chceme 503 (telo: %s)", rec.Code, rec.Body.Bytes())
	}
	if body["status"] != "not-ready" {
		t.Errorf("status = %v, chceme \"not-ready\"", body["status"])
	}
	// Kľúčový dôkaz only-DB semantiky: blokujúca závislosť je DB.
	if body["blocking"] != "db" {
		t.Errorf("blocking = %v, chceme \"db\" (DB down je jediná readiness-brána, DEP-06)", body["blocking"])
	}
	// F-803 agregát: db riadok je down (operátorská viditeľnosť, nie forenzná stopa).
	deps, ok := body["deps"].(map[string]any)
	if !ok {
		t.Fatalf("deps chýba alebo nie je objekt (telo: %s)", rec.Body.Bytes())
	}
	if deps["db"] != "down" {
		t.Errorf("deps.db = %v, chceme \"down\" (DB down = readiness fail)", deps["db"])
	}
}

// TestReadyzNilProvider503 — nil seam: pripravenosť sa nedá určiť → 503 honest
// (blocking="unknown"). Žiadna falošne zelená (CHANGELOG:138 + nil-seam parity).
func TestReadyzNilProvider503(t *testing.T) {
	// Žiadne WithReadinessProvider: seam nenasadený (minimal binary / test).
	srv := NewServer(domain.Config{Version: "test"})
	rec := do(t, srv, http.MethodGet, "/readyz")

	body := decodeReadyMap(t, rec)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz (nil seam) = %d, chceme 503 honest (telo: %s)", rec.Code, rec.Body.Bytes())
	}
	if body["status"] != "not-ready" {
		t.Errorf("status = %v, chceme \"not-ready\"", body["status"])
	}
	if body["blocking"] != "unknown" {
		t.Errorf("blocking = %v, chceme \"unknown\" (nil seam = nevieme-readiness, nie false-green)", body["blocking"])
	}
}

// TestReadyzGuestExemptAuth — routing: /readyz je vrstva 0 (guest-exempt). 200
// pre žiadny token AJ guest, aj keď JE nasadený authenticator (dôkaz, že route
// je guest, nie že auth chýba — /api/v1/stats na tom istom servri 401 bez tokenu).
func TestReadyzGuestExemptAuth(t *testing.T) {
	key := newTestRSAKey(t, "kid-1")
	jwks := newWarmedJWKS(t, fixedClock(), key)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)

	srv := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a),
		WithStatsReader(&fakeStatsRead{}), // /api/v1/stats = viewer: 401 bez tokenu (dôkaz že auth funguje)
		WithReadinessProvider(&fakeReadinessTest{ready: true}))

	// žiadny token → 200 (guest vrstva 0, auth sa na route nemontuje)
	if rec := do(t, srv, http.MethodGet, "/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz bez tokenu = %d, chceme 200 (guest-exempt vrstva 0)", rec.Code)
	}
	// guest token → 200
	guest := bearerPrefix + matrixTokens(t, key)[LevelGuest]
	if rec := doAuth(t, srv, http.MethodGet, "/readyz", guest); rec.Code != http.StatusOK {
		t.Fatalf("/readyz guest = %d, chceme 200", rec.Code)
	}
	// dôkaz že auth reálne funguje: viewer-only cesta bez tokenu = 401
	if rec := do(t, srv, http.MethodGet, "/api/v1/stats"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("/api/v1/stats bez tokenu = %d, chceme 401 (auth je montovaný, /readyz je teda guest-exempt)", rec.Code)
	}
}

// TestReadyzHealthzUnaffected — liveness disciplina untouched: /healthz ostáva
// 200 aj pri DB down (Ready()==false). Regression guard F-803/Q-202: readiness
// gate padá, liveness nie (Q-202 — proces žije).
func TestReadyzHealthzUnaffected(t *testing.T) {
	srv := NewServer(domain.Config{Version: "test"},
		WithReadinessProvider(&fakeReadinessTest{ready: false}), // DB down
		WithHealthStatus(fakeHealthDBDown()))

	if rec := do(t, srv, http.MethodGet, "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz (DB down) = %d, chceme 503", rec.Code)
	}
	if rec := do(t, srv, http.MethodGet, "/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("/healthz (DB down) = %d, chceme 200 (liveness NIKDY nepadá na závislostiach, F-803/Q-202)", rec.Code)
	}
}

// TestReadyzDEP06Recovery — DEP-06 scenár: false → 503 (K8s odoberie pod z
// endpoints), potom true → 200 (recovery = pod sa vráti po DB heal). Ten istý
// server, mení sa len stav provideru (parita reinstalácie podu, nie rebuild).
func TestReadyzDEP06Recovery(t *testing.T) {
	fake := &fakeReadinessTest{ready: false}
	srv := NewServer(domain.Config{Version: "test"}, WithReadinessProvider(fake))

	// Fáza 1: DB down → 503 (K8s pod odoberie).
	if rec := do(t, srv, http.MethodGet, "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz fáza DB-down = %d, chceme 503 (K8s odoberie pod z endpoints, DEP-06)", rec.Code)
	}
	// Fáza 2: DB heal → 200 (K8s pod vráti do endpoints).
	fake.ready = true
	if rec := do(t, srv, http.MethodGet, "/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("readyz fáza recovery = %d, chceme 200 (pod sa vracia po DB heal, DEP-06)", rec.Code)
	}
}

// TestHelmProbesMatchReadyzContract — „K8s probes testy" (AK requirement): helmové
// probe path/port konzistencia s /readyz kontraktom. Číta deployment.yaml +
// values.yaml (verify-only, žiadna editácia helm súborov). deployment.yaml
// sondy templating-uje z values ({{ .Values.probes.* }}), skutočné cesty sú
// teda v values.yaml: liveness = /healthz:8080, readiness = /readyz:8080.
// Lacný strážny test, že probe neodriftujú od endpointov, ktoré server reálne
// registruje (requirement).
func TestHelmProbesMatchReadyzContract(t *testing.T) {
	const (
		deploymentRel = "../../helm/gnothective/templates/deployment.yaml"
		valuesRel     = "../../helm/gnothective/values.yaml"
	)
	deployment, err := os.ReadFile(filepath.Clean(deploymentRel))
	if err != nil {
		t.Fatalf("čítanie %s: %v (helm chart musí existovať pre K8s probes)", deploymentRel, err)
	}
	values, err := os.ReadFile(filepath.Clean(valuesRel))
	if err != nil {
		t.Fatalf("čítanie %s: %v", valuesRel, err)
	}

	// deployment.yaml: obe sondy prítomné na hlavnom liste (requirement).
	for _, kind := range []string{"livenessProbe", "readinessProbe"} {
		if !strings.Contains(string(deployment), kind+":") {
			t.Fatalf("deployment.yaml neobsahuje %s: — K8s sonda chýba (T-906)", kind)
		}
	}
	// deployment.yaml: liveness httpGet berie cestu aj port z .Values.probes.liveness,
	// readiness z .Values.probes.readiness (templating, nie natvrdená cesta).
	for _, want := range []string{
		"{{ .Values.probes.liveness.path }}",
		"{{ .Values.probes.liveness.port }}",
		"{{ .Values.probes.readiness.path }}",
		"{{ .Values.probes.readiness.port }}",
	} {
		if !strings.Contains(string(deployment), want) {
			t.Errorf("deployment.yaml netemplating-uje %q — probe musí byť viazaný z values (nie natvrdený)", want)
		}
	}

	// values.yaml: skutočné cesty + port. liveness = /healthz, readiness =
	// /readyz, obe na hlavnom liste 8080 (nie 2080).
	if !strings.Contains(string(values), "path: /healthz") {
		t.Errorf("values.yaml liveness.path ≠ /healthz (probe contract drift)")
	}
	if !strings.Contains(string(values), "path: /readyz") {
		t.Errorf("values.yaml readiness.path ≠ /readyz (probe contract drift — server /readyz musí existovať, T-803 #56)")
	}
	// probes.*.port = 8080 (obe sondy na listenPort, nie vedľajší port).
	if !strings.Contains(string(values), "port: 8080") {
		t.Errorf("values.yaml neobsahuje port: 8080 — probe port drift od listenPort")
	}
}

// decodeReadyMap — telo /readyz do mapy (overujeme vyžarovaný kontrakt na drôte).
func decodeReadyMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	ct := rec.Header().Get("Content-Type")
	if ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json (telo: %s)", ct, rec.Body.Bytes())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, rec.Body.Bytes())
	}
	return out
}

// fakeHealthOK / fakeHealthDBDown — HealthStatusProvider stuby pre readyz testy
// (deps snapshot: ok vs db=down). Overenie agregátu patrí do healthz testov, tu
// len nosič deps stavu do tela /readyz.
func fakeHealthOK() HealthStatusProvider {
	return staticHealth{deps: map[string]string{"db": "ok", "loki": "ok", "smtp": "ok"}}
}

func fakeHealthDBDown() HealthStatusProvider {
	return staticHealth{deps: map[string]string{"db": "down", "loki": "degraded", "smtp": "unknown"}}
}

// staticHealth — nemenný HealthStatusProvider (testovací nosič deps).
type staticHealth struct{ deps map[string]string }

func (s staticHealth) HealthStatus() HealthStatus {
	out := HealthStatus{}
	for name, state := range s.deps {
		out.Deps = append(out.Deps, HealthDep{Name: name, State: state})
	}
	return out
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
