// Kontraktové testy config-layer mutačného API MuteRule (requirement, GitLab issue
// #21, decision record; — vrstva 2, rola editor+). Vzorka je
// handleFlowAcknowledge + flowack_test.go: ten istý režim vrstvenia (api nesmie
// importovať store/domain-less core, §4.5 — seam-y deklarované
// konzumentom, implementáciu nasadí kompozičný koreň), ten istý tvar chýb
// (RFC 9457 problem+json s errors[] + hintmi).
//
// Rozhodovacia logika (validácia TTL/permanent/window) patrí pod
// domain.ValidateMuteRule (domain/mute_test.go) — tu overujeme IBA kontraktné
// mapovanie: 422 (AK-1), 403 (AK-3), 201/204, 404 (repo konvencia), always-array
// GET a default 24 h pri vynechanom tele.
//
// callerIsAdmin je wired na OIDC identitu: nemontovaný
// authenticator = nulová identita (guest) → permanent 403 (fail-closed);
// admin token → 201; editor token → 403 s required_role=admin.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- stuby mute-rule seam-ov ------------------------------------------------

// muteReaderStub — MuteRuleReader v pamäti (GET zoznam).
type muteReaderStub struct {
	rules []domain.MuteRule
	err   error
}

func (r *muteReaderStub) ListMuteRules(context.Context, int32) ([]domain.MuteRule, error) {
	return r.rules, r.err
}

// muteCtlStub — MuteRuleControl v pamäti (POST create / DELETE). Zaznamenáva
// volania a vie vynútiť ErrMuteRuleNotFound pri DELETE (→ 404).
type muteCtlStub struct {
	created       []domain.MuteRule
	deleted       []string
	forceNotFound bool
}

func (c *muteCtlStub) CreateMuteRule(_ context.Context, rule domain.MuteRule, _ bool) (domain.MuteRule, error) {
	// Simulácia perzistencie: doplní id + časy ako reálny adaptér v cmd.
	rule.ID = "00000000-0000-0000-0000-000000000001"
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC)
	}
	if rule.TTLHours > 0 && rule.ExpiresAt.IsZero() && !rule.Permanent {
		rule.ExpiresAt = rule.CreatedAt.Add(time.Duration(rule.TTLHours) * time.Hour)
	}
	c.created = append(c.created, rule)
	return rule, nil
}

func (c *muteCtlStub) DeleteMuteRule(_ context.Context, id string) error {
	c.deleted = append(c.deleted, id)
	if c.forceNotFound {
		return ErrMuteRuleNotFound
	}
	return nil
}

// decodeMuteDTO — odpoveď POST create (201 Created) do mapy. decodeDTO z
// flowack_test.go vyžaduje 200, ale vznik nového prostriedku = 201 (rozdielný
// kontrakt, muterules.go:174) — vlastný helper.
func decodeMuteDTO(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, očakávam 201, telo = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, očakávam application/json", ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, rec.Body.String())
	}
	return out
}

// newMuteServer — montáž podľa nasadených seam-ov (nil = route sa neregistrujú,
// 404 — rovnaká kultúra ako WithFlowAcks, flowack_test.go:461). WithMuteRules
// nasadzuje čítací AJ mutovací seam naraz; ak je aspoň jeden nenulový, route sa
// zaregistrujú (GET podľa readeru, POST/DELETE podľa controlu).
func newMuteServer(reader MuteRuleReader, ctl MuteRuleControl) *Server {
	var opts []ServerOption
	if reader != nil || ctl != nil {
		opts = append(opts, WithMuteRules(reader, ctl))
	}
	return NewServer(domain.Config{Version: "test"}, opts...)
}

// ---- POST /api/v1/config/mute-rules -----------------------------------------

func TestMuteRuleCreateHappyPath(t *testing.T) {
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	rec := postBody(t, srv, "/api/v1/config/mute-rules",
		`{"service":"prometheus","flow":"node_health","severity":"high","ttl_hours":48}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, očakávam 201 (vzniká nový prostriedok), telo = %s", rec.Code, rec.Body.String())
	}
	dto := decodeMuteDTO(t, rec)
	if dto["id"] != "00000000-0000-0000-0000-000000000001" {
		t.Errorf("id = %v, očakávam doplnené perzistenciou", dto["id"])
	}
	if int(dto["ttl_hours"].(float64)) != 48 {
		t.Errorf("ttl_hours = %v, očakávam 48", dto["ttl_hours"])
	}
	if dto["service"] != "prometheus" || dto["flow"] != "node_health" || dto["severity"] != "high" {
		t.Errorf("dimenzie = %v/%v/%v, očakávam zadané hodnoty", dto["service"], dto["flow"], dto["severity"])
	}
	if dto["permanent"] != false {
		t.Errorf("permanent = %v, očakávam false", dto["permanent"])
	}
	// created_at RFC 3339 UTC (koncové Z), expires_at doplnené z TTL.
	for _, k := range []string{"created_at", "expires_at"} {
		v, ok := dto[k].(string)
		if !ok || !strings.HasSuffix(v, "Z") {
			t.Errorf("%s = %v, očakávam RFC 3339 UTC (Z)", k, dto[k])
		}
	}
	if len(ctl.created) != 1 || ctl.created[0].TTLHours != 48 {
		t.Fatalf("core dostalo %d volaní, očakávam 1 s ttl 48", len(ctl.created))
	}
}

func TestMuteRuleCreateDefaultTTL(t *testing.T) {
	// Prázdne telo = defaulta 24 h (E6, F-211) + wildcard dimenzie.
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	dto := decodeMuteDTO(t, postBody(t, srv, "/api/v1/config/mute-rules", ""))
	if int(dto["ttl_hours"].(float64)) != domain.DefaultMuteTTLHours {
		t.Errorf("ttl_hours = %v, očakávam serverovú defaultu %d", dto["ttl_hours"], domain.DefaultMuteTTLHours)
	}
	// nil dimenzie = wildcard, v DTO ostávajú ako JSON null (pole bez omitempty,
	// muterules.go:103 — wildcard dimenzia = null, nie "").
	for _, k := range []string{"service", "flow", "severity"} {
		if dto[k] != nil {
			t.Errorf("%s = %v, očakávam null (wildcard), nie hodnotu", k, dto[k])
		}
	}
	if ctl.created[0].TTLHours != domain.DefaultMuteTTLHours {
		t.Errorf("core ttl = %d, očakávam defaultu %d", ctl.created[0].TTLHours, domain.DefaultMuteTTLHours)
	}
}

func TestMuteRuleCreateTTLTooLongIs422(t *testing.T) {
	// AK-1: ttl_hours 249 > normatívny strop 168 → 422 (well-formed hodnota
	// mimo rozsahu, RFC 9457 problem+json s hintom na poli ttl_hours).
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	before := len(ctl.created)
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours": 249}`))
	if doc.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (AK-1)", doc.Status)
	}
	wantFieldError(t, doc, "ttl_hours")
	hint := doc.Errors[0].Hint
	if !strings.Contains(hint, "168") {
		t.Errorf("hint = %q, očakávam menovaný strop 168 h", hint)
	}
	// Hranicu vynútil CORE (domain.ValidateMuteRule): core zavolané bolo.
	if len(ctl.created) != before {
		t.Errorf("core volaní = %d, očakávam 0 (422 z validácie, perzistencia sa nekonala)", len(ctl.created)-before)
	}
}

func TestMuteRuleCreateBoundary168Is201(t *testing.T) {
	// Presne na strop (168) je platné — horná hranica inkluzívna.
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)
	if rec := postBody(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours": 168}`); rec.Code != http.StatusCreated {
		t.Errorf("ttl_hours 168 = %d, očakávam 201 (max je platná hodnota)", rec.Code)
	}
}

func TestMuteRuleCreatePermanentNonAdminIs403(t *testing.T) {
	// AK-3: permanent bez namontovaného authenticatora = nulová identita
	// (guest, IdentityFrom) → callerIsAdmin false → 403 (fail-closed). 403 teraz
	// prichádza cez writeAuthProblem (required_role=admin, BEZ errors[] poľa —
	// wantFieldError by Fatal-ol na prázdne errors[], preto decodeProblemMap).
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	rec := postBody(t, srv, "/api/v1/config/mute-rules", `{"permanent": true}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, očakávam 403 (AK-3: permanent len admin)", rec.Code)
	}
	body := decodeProblemMap(t, rec)
	if body["required_role"] != "admin" {
		t.Errorf("required_role = %v, očakávam \"admin\"", body["required_role"])
	}
	if body["status"].(float64) != float64(http.StatusForbidden) {
		t.Errorf("body status = %v, očakávam 403", body["status"])
	}
	// Perzistencia sa nekonala (guard pred CreateMuteRule).
	if len(ctl.created) != 0 {
		t.Errorf("permanent mute sa má zamietnuť PRED perzistenciou, created = %d", len(ctl.created))
	}
}

func TestMuteRuleCreatePermanentAdminIs201(t *testing.T) {
	// AK-1: admin bearer (gnothective:admin, distinct subject) → handler-level
	// guard prejde (callerIsAdmin = true) → 201 + perzistencia. Montáž
	// authenticatora + zahriaty JWKS podľa newAuthServer (auth_test.go), ale s
	// vlastným control stubom pre aserciu created.
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.Subject = "subj-admin"
	claims.RealmAccess.Roles = []string{"gnothective:admin"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	ctl := &muteCtlStub{}
	srv := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a), WithMuteRules(&muteReaderStub{}, ctl))

	rec := postKeyAuthz(t, srv, "/api/v1/config/mute-rules", `{"permanent": true}`, "",
		"Bearer "+signRS256(t, k1, claims))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, očakávam 201 (admin permanent prejde), telo = %s", rec.Code, rec.Body.String())
	}
	dto := decodeMuteDTO(t, rec)
	if dto["permanent"] != true {
		t.Errorf("DTO permanent = %v, očakávam true", dto["permanent"])
	}
	if len(ctl.created) != 1 || !ctl.created[0].Permanent {
		t.Errorf("perzistencia: created = %d, Permanent = %v, očakávam 1× true", len(ctl.created), ctl.created[0].Permanent)
	}
}

func TestMuteRuleCreatePermanentEditorTokenIs403RequiredAdmin(t *testing.T) {
	// AK-2: editor bearer (gnothective:editor, distinct subject) → route-level
	// RequireLevel (editor) prejde, ale handler-level admin guard zamietne
	// permanent 403 + required_role=admin, bez perzistencie. Bonus: viewer
	// token → 403 required_role=editor (route-level middleware fired pred
	// handlerom — handler sa ani nedostane k slovu).
	//
	// editor
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims()
	claims.Subject = "subj-editor"
	claims.RealmAccess.Roles = []string{"gnothective:editor"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	ctl := &muteCtlStub{}
	srv := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a), WithMuteRules(&muteReaderStub{}, ctl))

	rec := postKeyAuthz(t, srv, "/api/v1/config/mute-rules", `{"permanent": true}`, "",
		"Bearer "+signRS256(t, k1, claims))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, očakávam 403 (editor < admin permanent guard), telo = %s", rec.Code, rec.Body.String())
	}
	body := decodeProblemMap(t, rec)
	if body["required_role"] != "admin" {
		t.Errorf("editor: required_role = %v, očakávam \"admin\" (handler-level guard)", body["required_role"])
	}
	if body["status"].(float64) != float64(http.StatusForbidden) {
		t.Errorf("editor: body status = %v, očakávam 403", body["status"])
	}
	if len(ctl.created) != 0 {
		t.Errorf("editor permanent: guard PRED perzistenciou, created = %d", len(ctl.created))
	}

	// viewer: route-level 403 (need=editor), handler-level guard sa nedotkne.
	vClaims := baseClaims()
	vClaims.Subject = "subj-viewer"
	vClaims.RealmAccess.Roles = []string{"gnothective:viewer"}
	viewerRec := postKeyAuthz(t, srv, "/api/v1/config/mute-rules", `{"permanent": true}`, "",
		"Bearer "+signRS256(t, k1, vClaims))
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("viewer: status = %d, očakávam 403 (route-level need=editor)", viewerRec.Code)
	}
	vBody := decodeProblemMap(t, viewerRec)
	if vBody["required_role"] != "editor" {
		t.Errorf("viewer: required_role = %v, očakávam \"editor\" (route-level middleware)", vBody["required_role"])
	}
}

func TestMuteRuleCreateMalformedBodyIs400(t *testing.T) {
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	for _, body := range []string{`{`, `{"ttl_hours":"x"}`, `{}{}`} {
		doc := decodeProblem(t, postBody(t, srv, "/api/v1/config/mute-rules", body))
		if doc.Status != http.StatusBadRequest {
			t.Errorf("telo %q = %d, očakávam 400", body, doc.Status)
		}
	}
	// Neznáme pole sa odmietne (decodeOptionalJSON: DisallowUnknownFields).
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours":24,"typo":1}`))
	if doc.Status != http.StatusBadRequest {
		t.Errorf("neznáme pole = %d, očakávam 400 (ticho by klamalo klienta)", doc.Status)
	}
	if len(ctl.created) != 0 {
		t.Error("chybné telo sa odmietne PRED volaním core")
	}
}

func TestMuteRuleCreateInvalidWindowIs400(t *testing.T) {
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	// ends_at skôr ako starts_at → 400 (neplatný interval, D3).
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/config/mute-rules",
		`{"starts_at":"2026-09-17T00:00:00Z","ends_at":"2026-09-16T00:00:00Z"}`))
	if doc.Status != http.StatusBadRequest {
		t.Fatalf("neplatné okno = %d, očakávam 400", doc.Status)
	}
	// Neplatný RFC 3339 tvar → 400 s hintom poľa.
	doc = decodeProblem(t, postBody(t, srv, "/api/v1/config/mute-rules", `{"starts_at":"16.09.2026"}`))
	if doc.Status != http.StatusBadRequest {
		t.Fatalf("neplatný čas = %d, očakávam 400", doc.Status)
	}
	wantFieldError(t, doc, "starts_at")
}

// ---- DELETE /api/v1/config/mute-rules/{id} ----------------------------------

func TestMuteRuleDeleteNotFoundIs404(t *testing.T) {
	ctl := &muteCtlStub{forceNotFound: true}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	rec := do(t, srv, http.MethodDelete, "/api/v1/config/mute-rules/00000000-0000-0000-0000-000000000009")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("DELETE neexistujúce = %d, očakávam 404 (repo konvencia: ErrNotFound)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	wantFieldError(t, doc, "id")
}

func TestMuteRuleDeleteSuccessIs204(t *testing.T) {
	ctl := &muteCtlStub{}
	srv := newMuteServer(&muteReaderStub{}, ctl)

	rec := do(t, srv, http.MethodDelete, "/api/v1/config/mute-rules/00000000-0000-0000-0000-000000000001")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, očakávam 204 (žiadne telo — GET jednotlivého pravidla neexistuje)", rec.Code)
	}
	if len(rec.Body.Bytes()) != 0 {
		t.Errorf("204 má prázdne telo, dostal %s", rec.Body.String())
	}
	if len(ctl.deleted) != 1 || ctl.deleted[0] != "00000000-0000-0000-0000-000000000001" {
		t.Errorf("deleted = %v, očakávam jedno volanie s daným id", ctl.deleted)
	}
}

// ---- GET /api/v1/config/mute-rules ------------------------------------------

func TestMuteRuleListAlwaysArray(t *testing.T) {
	ts := time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC)
	reader := &muteReaderStub{rules: []domain.MuteRule{
		{ID: "id-1", TTLHours: 24, CreatedAt: ts},
		{ID: "id-2", Permanent: true, CreatedAt: ts},
	}}
	srv := newMuteServer(reader, &muteCtlStub{})

	rec := do(t, srv, http.MethodGet, "/api/v1/config/mute-rules")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d, očakávam 200, telo = %s", rec.Code, rec.Body.String())
	}
	var arr []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatalf("GET vrátil neplatný JSON (nie pole): %v (%s)", err, rec.Body.String())
	}
	if len(arr) != 2 {
		t.Fatalf("položiek = %d, očakávam 2", len(arr))
	}
	// always-array: aj prázdny zoznam je pole, nie null.
	empty := &muteReaderStub{}
	srvEmpty := newMuteServer(empty, &muteCtlStub{})
	rec = do(t, srvEmpty, http.MethodGet, "/api/v1/config/mute-rules")
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, očakávam application/json", ct)
	}
	if !strings.HasPrefix(strings.TrimSpace(rec.Body.String()), "[") {
		t.Errorf("prázdny zoznam nie je JSON pole: %s", rec.Body.String())
	}
}

// ---- montáž bez seam-ov (404, pitfall note kultúra) ------------------------

func TestMuteRulesRoutesNotRegisteredByDefault(t *testing.T) {
	// Server BEZ WithMuteRules: mutačné route sa neregistrujú → 404.
	srv := NewServer(domain.Config{Version: "test"})

	if rec := postBody(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours":24}`); rec.Code != http.StatusNotFound {
		t.Errorf("POST bez seamu = %d, očakávam 404 (mute-rule seam nenasadený)", rec.Code)
	}
	if rec := do(t, srv, http.MethodDelete, "/api/v1/config/mute-rules/x"); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE bez seamu = %d, očakávam 404", rec.Code)
	}
	if rec := do(t, srv, http.MethodGet, "/api/v1/config/mute-rules"); rec.Code != http.StatusNotFound {
		t.Errorf("GET bez seamu = %d, očakávam 404", rec.Code)
	}
	// Iná metóda na neregistrovanej ceste: chi 404 (nie 405 — cesta neexistuje).
	if rec := do(t, srv, http.MethodPut, "/api/v1/config/mute-rules"); rec.Code != http.StatusNotFound {
		t.Errorf("PUT bez seamu = %d, očakávam 404", rec.Code)
	}
}

// ---- POST idempotencia (S8) — wiring overená na mute-rule route -------------

func TestMuteRuleCreateIdempotentWhenStoreMounted(t *testing.T) {
	// S nasadeným dedup oknom (s.idem != nil) je POST route obalená s.idempotent
	// (rovnaká kultúra ako ack/rearm, server.go:169-174): prvý POST s kľúčom
	// claim → mutácia → Complete, endpoint je súčasť claimu (endpointMuteRuleCreate).
	store := newFakeIdemStore()
	ctl := &muteCtlStub{}
	srv := NewServer(domain.Config{Version: "test"},
		WithMuteRules(&muteReaderStub{}, ctl), WithIdempotencyStore(store))

	rec := postKey(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours": 24}`, "mk-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if store.claimCount() != 1 || store.completeCount() != 1 {
		t.Errorf("claim/Complete = %d/%d, očakávam 1/1 (POST route je idempotent-objalená)",
			store.claimCount(), store.completeCount())
	}
	if len(ctl.created) != 1 {
		t.Errorf("core create volaní = %d, očakávam 1", len(ctl.created))
	}
}

func TestMuteRuleCreateIdempotentDuplicateIs409(t *testing.T) {
	// Dokončený claim (response_hash nastavený) v 24 h okne → druhý pokus s tým
	// istým kľúčom = 409 a padá PRED mutáciou (core sa nevolá).
	store := newFakeIdemStore()
	store.seed("mk-2", anonymousSubject, endpointMuteRuleCreate, "hash", store.now().Add(idempotencyWindow))
	ctl := &muteCtlStub{}
	srv := NewServer(domain.Config{Version: "test"},
		WithMuteRules(&muteReaderStub{}, ctl), WithIdempotencyStore(store))

	rec := postKey(t, srv, "/api/v1/config/mute-rules", `{"ttl_hours": 24}`, "mk-2")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409 (dokončený claim v dedup okne)", rec.Code)
	}
	if len(ctl.created) != 0 {
		t.Errorf("409 duplikát sa odmietne PRED perzistenciou, created = %d", len(ctl.created))
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L2: idempotency wiring testy — TestMuteRuleCreateIdempotentWhenStoreMounted/DuplicateIs409)

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
