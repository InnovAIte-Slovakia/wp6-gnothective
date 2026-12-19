// GUI config/admin end-to-end akceptačné testy (requirement S5 zo 6).
//
// Overujeme spustiteľnú akceptanciu frozen-spec UC-13/14/15 cez CELÝ server
// (full ServeHTTP router + session middleware + fake čítacie/akčné/audit/health
// seamy), nie priamo na Server-metóde/handleri (na rozdiel od config_test.go/
// admin_test.go/muterules_test.go — tam je handler kontrakt /api/v1). Montáž =
// guiCfgAdminServer (full router + session + viewRenderer) ROZŠÍRENÁ o requirement
// seamy (WithConfigControl/WithMuteRules/WithRuntimeControl/WithMaintenanceControl/
// WithReprocessControl/WithUsageReader/WithAuditStore/WithHealthStatus +
// WithQuorumCollisionWarning). Sieť: session store in-memory (fake clock), žiadny
// live Keycloak/DB (frozen-spec MUST NOT). Recyklované faky: fakeConfigControl/
// fakeRuntimeControl/fakeMaintenanceControl/fakeReprocessControl/fakeUsageReader/
// fakeAuditStore (api testy), muteReaderStub/muteCtlStub (muterules_test.go),
// staticHealth (readyz_test.go).
//
// Delenie zodpovednosti (aby sa testy nekryli):
//   - config_test.go / admin_test.go / muterules_test.go — /api/v1 handler kontrakt
//     (seam-výsledok → HTTP mapovanie + validácia tela + route prítomnosť);
//   - TENTO súbor — GUI /config + /admin e2e: RBAC matica (302/403/200) cez full
//     router, PUT/mute CRUD/runtime/maintenance/reprocess happy + failure,
//     usage days validácia, nil-seam „—" degradácia, outbox badge + quorum warning.
//   - gui_views_test.go — per-route RBAC guard matica + render cache (nil seamy).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- faky + montáž ----------------------------------------------------------

// guiCfgAdminFakeHealth — HealthStatusProvider nosič pre outbox badge test
// (admin.html badge = HealthStatus.PendingCount, frozen-spec D6/F-803). Pending=7
// → badge zobrazí 7; použité aj na deps snapshot (db/loki ok).
type guiCfgAdminFakeHealth struct{ pending int }

func (h guiCfgAdminFakeHealth) HealthStatus() HealthStatus {
	return HealthStatus{
		Deps:                 []HealthDep{{Name: "db", State: "ok"}, {Name: "loki", State: "ok"}},
		OutboxDepth:          h.pending,
		OldestPendingSeconds: 42.5,
		PendingCount:         h.pending,
	}
}

// guiCfgAdminStr — helper: string → *string (domain.MuteRule dimenzie sú *string,
// nil = wildcard). Meno s guiCfgAdmin prefixom aby nekolidovalo s ptr(float64).
func guiCfgAdminStr(s string) *string { return &s }

// guiCfgAdminForm — url-encode form polí (mirror guiFeedbackReq telo). Používané
// pre POST akcie (/config/{section} doc, /admin/runtime max_concurrent, …).
func guiCfgAdminForm(fields map[string]string) string {
	v := url.Values{}
	for k, val := range fields {
		v.Set(k, val)
	}
	return v.Encode()
}

// guiCfgAdminServer — full montáž pre config/admin e2e: GUI (store + flow +
// renderer) + voliteľné requirement seamy (caller ich pridaním zapne príslušné route).
// Session store = fake clock; flow minimálny (view testy nevolajú login).
func guiCfgAdminServer(t *testing.T, opts ...ServerOption) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	base := make([]ServerOption, 0, 1+len(opts))
	base = append(base, WithWebGUI(store, flow, renderer))
	s := NewServer(domain.Config{Version: "test"}, append(base, opts...)...)
	return s, store
}

// ---- UC-13: GET /config (editor+) -------------------------------------------

// UC-13: guest (žiadna session) GET /config → 302 /login (GUI nemá Bearer 401).
func TestGUICfgAdmin_UnauthConfigRedirectsToLogin(t *testing.T) {
	s, _ := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()))

	rec := guiReq(t, s, http.MethodGet, "/config", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /config guest = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}
}

// UC-13: viewer GET /config → 403 required_role editor (guiViewMinRole config=editor).
func TestGUICfgAdmin_ViewerConfigForbidden403(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()))
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/config", viewer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /config viewer = %d, očakávame 403 (below-role editor+), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("viewer /config 403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("viewer /config 403: required_role = %v, očakávame \"editor\"", got)
	}
}

// UC-13: editor GET /config BEZ configControl seamu → 200, sekcie „—" honest
// (config.html else-vetva „config seam not wired", nie 500 za chýbajúce dáta — D2).
func TestGUICfgAdmin_EditorConfigRendersNilSeamHonest(t *testing.T) {
	s, store := guiCfgAdminServer(t) // žiadny configControl ani muteRules
	editor := guiMint(t, store, LevelEditor, "e")

	// UI-18: /config je 302 /sprava#config (sekcia konsolidovanej
	// Správy); obsahové asserty nezmenené, len sa čítajú na novom mieste.
	rec := guiSpravaFollow(t, s, "/config", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config (→ /sprava#config) editor (nil seam) = %d, očakávame 200 (úprimná absencia), telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Config sections unavailable") {
		t.Errorf("nil configControl: telu chýba úprimná absenčná sekcia (Config sections unavailable), telo=%s", body)
	}
	if strings.Contains(body, "Config data unavailable") {
		t.Errorf("nil configControl: payload SA má vyrenderovať (200), nie „Config data unavailable\"")
	}
}

// UC-13: editor GET /config s fake ConfigControl vracajúcim docs → 200, docs
// prítomné v tele (triage section + textarea + Save tlačidlo).
func TestGUICfgAdmin_EditorConfigRendersStoredDocs(t *testing.T) {
	f := newFakeConfigControl()
	f.docs[ConfigSectionTriage] = json.RawMessage(`{"l1":"a","penalty":0.3}`)
	f.metas[ConfigSectionTriage] = ConfigMeta{UpdatedBy: "editor-1",
		UpdatedAt: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/config", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config (→ /sprava#config) editor (docs) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"triage", "l1", "penalty", "Save triage", `name="doc"`} {
		if !strings.Contains(body, want) {
			t.Errorf("config docs: telu chýba %q (section/doc render z ConfigControl.Get), telo=%s", want, body)
		}
	}
	// GET skutočne volal seam pre triage (dáta sa neodkiaľ iniaľ).
	found := false
	for _, sec := range f.getCalls {
		if sec == ConfigSectionTriage {
			found = true
		}
	}
	if !found {
		t.Errorf("config GET: ConfigControl.Get nevolaný pre triage (getCalls=%v)", f.getCalls)
	}
}

// ---- UC-13: POST /config/{section} (config overlay save, editor+) -------------

// UC-13: editor POST /config/triage (doc=valid JSON) → 303 späť na /config A
// ConfigControl.Put volaný s section=triage + doc + updatedBy=email identity.
func TestGUICfgAdmin_EditorConfigPut303WithSeamDispatch(t *testing.T) {
	f := newFakeConfigControl()
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": `{"x":1}`}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor config PUT = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/config" {
		t.Errorf("Location = %q, očakávame /config (referer=list)", loc)
	}
	if len(f.putCalls) != 1 {
		t.Fatalf("putCalls = %d, očakávame 1 (handler zavolal ConfigControl.Put)", len(f.putCalls))
	}
	c := f.putCalls[0]
	if c.section != ConfigSectionTriage {
		t.Errorf("Put section = %q, očakávame triage", c.section)
	}
	if string(c.doc) != `{"x":1}` {
		t.Errorf("Put doc = %q, očakávame {\"x\":1} (verbatim overlay)", c.doc)
	}
	if c.updatedBy != "e@example.com" {
		t.Errorf("Put updatedBy = %q, očakávame e@example.com (session identita email)", c.updatedBy)
	}
}

// UC-13: editor POST /config/triage doc=INVALID JSON → 200 re-render s ActionErr
// bannerom „configuration body must be valid JSON" (D6 json.Valid guard).
func TestGUICfgAdmin_ConfigPutInvalidJSONBanner(t *testing.T) {
	f := newFakeConfigControl()
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "not-json"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("config PUT invalid JSON = %d, očakávame 400 (re-render banner, frozen-spec D6), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "configuration body must be valid JSON") {
		t.Errorf("invalid JSON: telu chýba banner „configuration body must be valid JSON\", telo=%s", rec.Body.String())
	}
	if len(f.putCalls) != 0 {
		t.Errorf("putCalls = %d, očakávame 0 (neplatný JSON ⇒ Put NIEvolaný)", len(f.putCalls))
	}
}

// UC-13: editor POST /config/unknown (section mimo whitelist) → 400 banner
// „unknown configuration section" (configSections whitelist, handler vracia
// StatusBadRequest — pozn.: dispatch položka 7 hovorí 404, reálny kód + frozen-spec
// D3 vracia 400; testovaný je skutočný kontrakt).
func TestGUICfgAdmin_ConfigPutUnknownSection400(t *testing.T) {
	f := newFakeConfigControl()
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/unknown", guiCfgAdminForm(map[string]string{"doc": "{}"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("config PUT unknown section = %d, očakávame 400 (reálny handler), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "unknown configuration section") {
		t.Errorf("unknown section: telu chýba banner „unknown configuration section\", telo=%s", rec.Body.String())
	}
}

// UC-13: ConfigControl.Put vracia ConfigErrValidation → banner „Invalid
// configuration body" (KindConfigValidation mapovanie guiConfigPutBanner).
func TestGUICfgAdmin_ConfigPutValidationErrorBanner(t *testing.T) {
	f := newFakeConfigControl()
	f.putErr = NewConfigValidation("body is not an object")
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("config PUT validation err = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Invalid configuration body: body is not an object") {
		t.Errorf("validation err: telu chýba banner „Invalid configuration body: body is not an object\", telo=%s", rec.Body.String())
	}
}

// UC-13: nil configControl ⇒ POST /config/triage route NIEje registrovaná → 404
// (seam-gating routesGUI, rovnaká kultúra ako /api/v1).
func TestGUICfgAdmin_ConfigPutNilSeam404(t *testing.T) {
	s, store := guiCfgAdminServer(t) // bez WithConfigControl
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("config PUT nil seam = %d, očakávame 404 (route neregistrovaná), telo=%s", rec.Code, rec.Body.String())
	}
}

// UC-13: viewer POST /config/triage → 403 (guard beží v handleri, editor+).
func TestGUICfgAdmin_ViewerConfigPutForbidden403(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()))
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}),
		viewer, "http://localhost/config")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer config PUT = %d, očakávame 403 (below-role editor+), telo=%s", rec.Code, rec.Body.String())
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("viewer config PUT 403: required_role = %v, očakávame \"editor\"", got)
	}
}

// ---- UC-13: mute-rules CRUD (editor+) ---------------------------------------

// UC-13: editor GET /config s fake MuteRuleReader → 200, pravidlá vykreslené
// (service/severity stĺpce z domain.MuteRule).
func TestGUICfgAdmin_MuteRulesListRenders(t *testing.T) {
	reader := &muteReaderStub{rules: []domain.MuteRule{
		{ID: "id-1", Service: guiCfgAdminStr("checkout"), Severity: guiCfgAdminStr("P1")},
	}}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/config", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config (→ /sprava#config) mute list = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"checkout", "P1", "Mute rules"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("mute list: telu chýba %q (fake MuteRuleReader zoznam), telo=%s", want, rec.Body.String())
		}
	}
}

// UC-13: editor GET /config → create formulár prítomný (render-gating {{ ge $.Level 2 }}).
func TestGUICfgAdmin_MuteCreateFormGatedEditor(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/config", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config (→ /sprava#config) create form = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `action="/config/mute-rules"`) {
		t.Errorf("editor: chýba create mute-rule formulár (action /config/mute-rules), render-gating zlyhal")
	}
	if !strings.Contains(rec.Body.String(), `name="service"`) {
		t.Errorf("editor: chýba service pole create formulára")
	}
}

// UC-13: editor POST /config/mute-rules (happy) → 303 späť, seam CreateMuteRule
// volaný (round-trip service/severity/ttl z form-urlencoded).
func TestGUICfgAdmin_MuteRuleCreate303WithSeamDispatch(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	form := guiCfgAdminForm(map[string]string{
		"service": "checkout", "severity": "P1", "ttl_hours": "48",
	})
	rec := guiFeedbackReq(t, s, "/config/mute-rules", form, editor, "http://localhost/config")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("mute create = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/config" {
		t.Errorf("Location = %q, očakávame /config", loc)
	}
	if len(ctl.created) != 1 {
		t.Fatalf("ctl.created = %d, očakávame 1 (CreateMuteRule volaný)", len(ctl.created))
	}
	rule := ctl.created[0]
	if rule.Service == nil || *rule.Service != "checkout" {
		t.Errorf("created Service = %v, očakávame \"checkout\"", rule.Service)
	}
	if rule.Severity == nil || *rule.Severity != "P1" {
		t.Errorf("created Severity = %v, očakávame \"P1\"", rule.Severity)
	}
	if rule.TTLHours != 48 {
		t.Errorf("created TTLHours = %d, očakávame 48 (z form ttl_hours)", rule.TTLHours)
	}
}

// UC-13: editor POST /config/mute-rules/{id}/delete (happy) → 303 + seam
// DeleteMuteRule volaný s id.
func TestGUICfgAdmin_MuteRuleDelete303WithSeamDispatch(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/mute-rules/id-1/delete", "", editor, "http://localhost/config")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("mute delete = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/config" {
		t.Errorf("Location = %q, očakávame /config", loc)
	}
	if len(ctl.deleted) != 1 || ctl.deleted[0] != "id-1" {
		t.Errorf("ctl.deleted = %v, očakávame [\"id-1\"] (DeleteMuteRule s id)", ctl.deleted)
	}
}

// UC-13: nil muteRuleCtl ⇒ POST /config/mute-rules route NIEje registrovaná → 404
// (seam-gating; GET /config zostáva, lebo reader je montovaný).
func TestGUICfgAdmin_MuteRuleCreateNilCtl404(t *testing.T) {
	reader := &muteReaderStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, nil)) // reader only, no control
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/mute-rules", guiCfgAdminForm(map[string]string{"service": "x"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("mute create nil ctl = %d, očakávame 404 (route neregistrovaná), telo=%s", rec.Code, rec.Body.String())
	}
}

// ---- UC-14/15: GET /admin (admin) -------------------------------------------

// UC-14: guest GET /admin → 302 /login.
func TestGUICfgAdmin_UnauthAdminRedirectsToLogin(t *testing.T) {
	s, _ := guiCfgAdminServer(t, WithRuntimeControl(newFakeRuntimeControl()))

	rec := guiReq(t, s, http.MethodGet, "/admin", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /admin guest = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}
}

// UC-14: viewer GET /admin → 403 required_role admin; editor GET /admin → 403.
func TestGUICfgAdmin_ViewerAndEditorAdminForbidden403(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithRuntimeControl(newFakeRuntimeControl()))
	viewer := guiMint(t, store, LevelViewer, "v")
	editor := guiMint(t, store, LevelEditor, "e")

	recV := guiReq(t, s, http.MethodGet, "/admin", viewer)
	if recV.Code != http.StatusForbidden {
		t.Fatalf("GET /admin viewer = %d, očakávame 403 (below-role admin), telo=%s", recV.Code, recV.Body.String())
	}
	if got := decodeProblemMap(t, recV)["required_role"]; got != "admin" {
		t.Errorf("viewer /admin 403: required_role = %v, očakávame \"admin\"", got)
	}

	recE := guiReq(t, s, http.MethodGet, "/admin", editor)
	if recE.Code != http.StatusForbidden {
		t.Fatalf("GET /admin editor = %d, očakávame 403 (below-role admin), telo=%s", recE.Code, recE.Body.String())
	}
	if got := decodeProblemMap(t, recE)["required_role"]; got != "admin" {
		t.Errorf("editor /admin 403: required_role = %v, očakávame \"admin\"", got)
	}
}

// UC-14: editor POST /admin/runtime → 403 (guard LevelAdmin); unauth → 302.
func TestGUICfgAdmin_EditorAndUnauthAdminRuntimeForbidden(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithRuntimeControl(newFakeRuntimeControl()))
	editor := guiMint(t, store, LevelEditor, "e")

	recE := guiFeedbackReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}),
		editor, "http://localhost/admin")
	if recE.Code != http.StatusForbidden {
		t.Fatalf("editor POST /admin/runtime = %d, očakávame 403 (below-role admin), telo=%s", recE.Code, recE.Body.String())
	}

	recG := guiFeedbackReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}),
		"", "http://localhost/admin")
	if recG.Code != http.StatusFound {
		t.Fatalf("unauth POST /admin/runtime = %d, očakávame 302 /login, telo=%s", recG.Code, recG.Body.String())
	}
}

// UC-14/15: admin GET /admin → 200 s runtime profilom, usage tabuľkami, audit
// riadkami A outbox badgom (HealthStatus.PendingCount=7 → badge „7").
func TestGUICfgAdmin_AdminRendersRuntimeUsageAuditBadge(t *testing.T) {
	audit := &fakeAuditStore{}
	if err := audit.Create(context.Background(), AuditEntry{
		ID: "a1", Subject: "e", Email: "e@example.com", Role: "editor",
		Endpoint: endpointGUIConfigPut, Mutation: http.MethodPost, PayloadHash: "deadbeef",
	}); err != nil {
		t.Fatalf("audit seed: %v", err)
	}
	s, store := guiCfgAdminServer(t,
		WithRuntimeControl(newFakeRuntimeControl()),
		WithUsageReader(newFakeUsageReader()),
		WithAuditStore(audit),
		WithHealthStatus(guiCfgAdminFakeHealth{pending: 7}),
	)
	admin := guiMint(t, store, LevelAdmin, "a")

	// UI-18: /admin je 302 /sprava#admin — outbox + admin sekcie
	// konsolidovanej Správy; obsahové asserty nezmenené.
	rec := guiSpravaFollow(t, s, "/admin", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin (→ /sprava#admin) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"max_concurrent", "4", // fake runtime profile MaxConcurrent=4
		"glm-5.3", "Tokens per day", "Tokens per model", "Recent investigations", // usage tables
		"Audit log (last 20)", "e@example.com", "editor", // audit rows (row renders Email, not raw ID)
		"Outbox", "pending", "7", // badge PendingCount=7
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin render: telu chýba %q (z fake seamov), telo=%s", want, body)
		}
	}
}

// UC-14/15: maintenance checkbox v /admin MUST trackovať .Payload.Runtime.Maintenance
// (GitLab #125) — default (Maintenance=false) SA renderuje BEZ checked, flipped
// (Maintenance=true) S checked. Rovnaká montáž ako
// TestGUICfgAdmin_AdminRendersRuntimeUsageAuditBadge (WithRuntimeControl + WithUsageReader
// + WithAuditStore + WithHealthStatus{pending:7}); newFakeRuntimeControl().profile.Maintenance
// je api-lokálne pole (admin_test.go:31-44), priamo setnuteľné; Runtime neprázdny ⇒
// .Payload.Runtime nie je nil ⇒ template sa vyrenderí (nie nil-seam honest skip). Plain
// stdlib strings.Contains, žiadny testify.
func TestGUICfgAdmin_MaintenanceCheckboxTracksPayload(t *testing.T) {
	audit := &fakeAuditStore{}
	if err := audit.Create(context.Background(), AuditEntry{
		ID: "a1", Subject: "e", Email: "e@example.com", Role: "editor",
		Endpoint: endpointGUIConfigPut, Mutation: http.MethodPost, PayloadHash: "deadbeef",
	}); err != nil {
		t.Fatalf("audit seed: %v", err)
	}
	render := func(maintenance bool) string {
		f := newFakeRuntimeControl()
		f.profile.Maintenance = maintenance
		s, store := guiCfgAdminServer(t,
			WithRuntimeControl(f),
			WithUsageReader(newFakeUsageReader()),
			WithAuditStore(audit),
			WithHealthStatus(guiCfgAdminFakeHealth{pending: 7}),
		)
		admin := guiMint(t, store, LevelAdmin, "a")
		rec := guiSpravaFollow(t, s, "/admin", admin)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /admin (→ /sprava#admin, maintenance=%v) = %d, očakávame 200, telo=%s", maintenance, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	const wantChecked = `name="enabled" value="on" checked`
	bodyDefault := render(false)
	if strings.Contains(bodyDefault, wantChecked) {
		t.Errorf("maintenance=false: checkbox SA má renderovať BEZ checked (profile.Maintenance=false), telo=%s", bodyDefault)
	}
	bodyMaint := render(true)
	if !strings.Contains(bodyMaint, wantChecked) {
		t.Errorf("maintenance=true: checkbox SA má renderovať S checked (profile.Maintenance=true), telo=%s", bodyMaint)
	}
}

// UC-15: admin GET /admin bez health seamu → 200, outbox badge sekcia úprimne
// skip („Health/outbox badge unavailable"), nie 500.
func TestGUICfgAdmin_AdminNilHealthBadgeHonestSkip(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithRuntimeControl(newFakeRuntimeControl()))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiSpravaFollow(t, s, "/admin", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin (→ /sprava#admin, nil health) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Health/outbox badge unavailable") {
		t.Errorf("nil health: telu chýba úprimný skip badge sekcie, telo=%s", rec.Body.String())
	}
}

// ---- UC-14/15: POST /admin akcie --------------------------------------------

// UC-14: admin POST /admin/runtime max_concurrent=5 → 303 A SetRuntime volaný s 5.
func TestGUICfgAdmin_RuntimeSet5_303WithSeamDispatch(t *testing.T) {
	f := newFakeRuntimeControl()
	s, store := guiCfgAdminServer(t, WithRuntimeControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiFeedbackReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}),
		admin, "http://localhost/admin")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("runtime set 5 = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.setCalls) != 1 || f.setCalls[0] != 5 {
		t.Errorf("SetRuntime calls = %v, očakávame [5]", f.setCalls)
	}
}

// UC-14: admin POST /admin/runtime max_concurrent=0 a 1001 → 422 banner
// (bounds 1..1000, mirror runtime PUT); non-numeric → 400 banner.
func TestGUICfgAdmin_RuntimeBoundsAndNonNumericBanners(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithRuntimeControl(newFakeRuntimeControl()))
	admin := guiMint(t, store, LevelAdmin, "a")

	cases := []struct {
		name, val  string
		wantStatus int
	}{
		{"below", "0", http.StatusUnprocessableEntity},
		{"above", "1001", http.StatusUnprocessableEntity},
		{"nonnumeric", "abc", http.StatusBadRequest},
		{"empty", "", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := guiFeedbackReq(t, s, "/admin/runtime",
				guiCfgAdminForm(map[string]string{"max_concurrent": c.val}), admin, "http://localhost/admin")
			if rec.Code != c.wantStatus {
				t.Fatalf("runtime %q = %d, očakávame %d, telo=%s", c.val, rec.Code, c.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "1..1000") && c.wantStatus == http.StatusUnprocessableEntity {
				t.Errorf("runtime %q: telu chýba bounds hint „1..1000\", telo=%s", c.val, rec.Body.String())
			}
		})
	}
}

// UC-14: admin POST /admin/maintenance enabled=on → SetMaintenance(true) 303;
// absent checkbox → SetMaintenance(false) 303 (checkbox semantika D7).
func TestGUICfgAdmin_MaintenanceToggle(t *testing.T) {
	f := &fakeMaintenanceControl{}
	s, store := guiCfgAdminServer(t, WithMaintenanceControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	// enabled=on → true
	rec := guiFeedbackReq(t, s, "/admin/maintenance", guiCfgAdminForm(map[string]string{"enabled": "on"}),
		admin, "http://localhost/admin")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("maintenance on = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.calls) != 1 || f.calls[0] != true {
		t.Errorf("SetMaintenance calls = %v, očakávame [true] (enabled=on)", f.calls)
	}

	// absent → false
	rec2 := guiFeedbackReq(t, s, "/admin/maintenance", "", admin, "http://localhost/admin")
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("maintenance absent = %d, očakávame 303, telo=%s", rec2.Code, rec2.Body.String())
	}
	if len(f.calls) != 2 || f.calls[1] != false {
		t.Errorf("SetMaintenance calls = %v, očakávame [true false] (absent checkbox = false)", f.calls)
	}
}

// UC-14: admin POST /admin/reprocess valid from<to (≤24h) → 303 Status accepted
// A Reprocess volaný; from>to → 400 banner; window>24h → 422 banner;
// maintenance-active → 409 banner.
func TestGUICfgAdmin_ReprocessWindowAndErrors(t *testing.T) {
	f := newFakeReprocessControl()
	s, store := guiCfgAdminServer(t, WithReprocessControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	// valid window 6h → 303 accepted
	valid := guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"})
	rec := guiFeedbackReq(t, s, "/admin/reprocess", valid, admin, "http://localhost/admin")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("reprocess valid = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.calls) != 1 {
		t.Fatalf("Reprocess calls = %d, očakávame 1 (valid window)", len(f.calls))
	}

	// from >= to → 400
	recBad := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T06:00", "to": "2026-09-01T00:00"}),
		admin, "http://localhost/admin")
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("reprocess from>=to = %d, očakávame 400, telo=%s", recBad.Code, recBad.Body.String())
	}
	if !strings.Contains(recBad.Body.String(), "from must be strictly before to") {
		t.Errorf("from>=to: telu chýba banner „from must be strictly before to\", telo=%s", recBad.Body.String())
	}

	// window > 24h → 422
	recBig := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-03T00:00"}),
		admin, "http://localhost/admin")
	if recBig.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reprocess >24h = %d, očakávame 422, telo=%s", recBig.Code, recBig.Body.String())
	}
	if !strings.Contains(recBig.Body.String(), "24 h") {
		t.Errorf(">24h: telu chýba banner „≤ 24 h\", telo=%s", recBig.Body.String())
	}

	// maintenance active → 409
	f.err = NewReprocessMaintenanceActive()
	recMaint := guiFeedbackReq(t, s, "/admin/reprocess", valid, admin, "http://localhost/admin")
	if recMaint.Code != http.StatusConflict {
		t.Fatalf("reprocess maintenance = %d, očakávame 409, telo=%s", recMaint.Code, recMaint.Body.String())
	}
	if !strings.Contains(recMaint.Body.String(), "maintenance mode active") {
		t.Errorf("maintenance: telu chýba 409 banner „maintenance mode active\", telo=%s", recMaint.Body.String())
	}
}

// UC-15: usage ?days=0 a ?days=91 → banner error (GET view re-render 200 s
// UsageErr); ?days=7 → 200 usage passthrough (tabuľky z fake UsageReader).
func TestGUICfgAdmin_UsageDaysValidation(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithUsageReader(newFakeUsageReader()))
	admin := guiMint(t, store, LevelAdmin, "a")

	// days=0 → UsageErr banner (422-equivalent, GET view re-render)
	// UI-18: /admin je 302 /sprava#admin; query (?days) sa prenáša
	// PRED fragment, takže usage okno ostáva na novom mieste funkčné.
	rec0 := guiSpravaFollow(t, s, "/admin?days=0", admin)
	if rec0.Code != http.StatusOK {
		t.Fatalf("usage days=0 (→ /sprava?days=0#admin) = %d, očakávame 200 (re-render banner), telo=%s", rec0.Code, rec0.Body.String())
	}
	if !strings.Contains(rec0.Body.String(), "days must be an integer 1..90") {
		t.Errorf("days=0: telu chýba UsageErr banner „days must be an integer 1..90\", telo=%s", rec0.Body.String())
	}

	// days=91 → UsageErr banner
	rec91 := guiSpravaFollow(t, s, "/admin?days=91", admin)
	if !strings.Contains(rec91.Body.String(), "days must be an integer 1..90") {
		t.Errorf("days=91: telu chýba UsageErr banner, telo=%s", rec91.Body.String())
	}

	// days=7 → usage passthrough (tabuľky z fake)
	rec7 := guiSpravaFollow(t, s, "/admin?days=7", admin)
	if rec7.Code != http.StatusOK {
		t.Fatalf("usage days=7 (→ /sprava?days=7#admin) = %d, očakávame 200, telo=%s", rec7.Code, rec7.Body.String())
	}
	if !strings.Contains(rec7.Body.String(), "glm-5.3") {
		t.Errorf("days=7: telu chýba fake usage model „glm-5.3\" (UsageReader passthrough), telo=%s", rec7.Body.String())
	}
}

// UC-14: nil admin seamy ⇒ POST /admin/runtime + /admin/maintenance +
// /admin/reprocess route NIEsú registrované → 404 (seam-gating parita).
func TestGUICfgAdmin_AdminActionsNilSeam404(t *testing.T) {
	s, store := guiCfgAdminServer(t) // žiadne admin seamy
	admin := guiMint(t, store, LevelAdmin, "a")

	routes := map[string]string{
		"/admin/runtime":     guiCfgAdminForm(map[string]string{"max_concurrent": "5"}),
		"/admin/maintenance": guiCfgAdminForm(map[string]string{"enabled": "on"}),
		"/admin/reprocess":   guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
	}
	for route, form := range routes {
		rec := guiFeedbackReq(t, s, route, form, admin, "http://localhost/admin")
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s nil seam = %d, očakávame 404 (route neregistrovaná), telo=%s", route, rec.Code, rec.Body.String())
		}
	}
}

// ---- Quorum collision warning (D6) ------------------------------------------

// Quorum: editor GET /config s WithQuorumCollisionWarning(["kolízia…"]) → banner
// text prítomný v tele; bez option → žiadny banner (nil-parita).
func TestGUICfgAdmin_QuorumWarningBannerPresence(t *testing.T) {
	warning := []string{"quorum collision — verify lead primary before deployment"}

	// s warningom → banner
	s, store := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()),
		WithQuorumCollisionWarning(warning))
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiSpravaFollow(t, s, "/config", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("config s quorum warning (→ /sprava#config) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "quorum collision") {
		t.Errorf("quorum warning: telu chýba banner text „kolízia kvóra\", telo=%s", rec.Body.String())
	}

	// bez option → žiadny banner
	s2, store2 := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()))
	editor2 := guiMint(t, store2, LevelEditor, "e")
	rec2 := guiSpravaFollow(t, s2, "/config", editor2)
	if strings.Contains(rec2.Body.String(), "quorum collision") {
		t.Errorf("bez quorum warning: banner sa NEMÁ vyrenderiť (nil-parita), telo=%s", rec2.Body.String())
	}
}

// ---- dodatočné vetvy: error-path bannre + referer fallbacky + validácia ------

// guiCfgAdminMuteCtlErr — MuteRuleControl stub: CreateMuteRule vždy vráti chybu
// (handleGUIConfigMuteCreate seam-failure branch → 500), DeleteMuteRule ju vratí
// ako je (handleGUIConfigMuteDelete iná chyba → 500).
type guiCfgAdminMuteCtlErr struct{ err error }

func (c *guiCfgAdminMuteCtlErr) CreateMuteRule(context.Context, domain.MuteRule, bool) (domain.MuteRule, error) {
	return domain.MuteRule{}, c.err
}

func (c *guiCfgAdminMuteCtlErr) DeleteMuteRule(context.Context, string) error { return c.err }

// UC-13: editor POST /config/triage s prázdnym doc → Put volaný s „{}" (D6
// prázdny overlay = {} defaulta, nie prázdny reťazec; handleGUIConfigPut 178-180).
func TestGUICfgAdmin_ConfigPutEmptyDocDefaultsToEmptyJSON(t *testing.T) {
	f := newFakeConfigControl()
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": ""}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("config PUT empty doc = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.putCalls) != 1 || string(f.putCalls[0].doc) != "{}" {
		t.Errorf("empty doc: Put doc = %+v, očakávame [{}] (prázdny overlay → {} defaulta)", f.putCalls)
	}
}

// UC-13: editor POST /config/triage s cudzím hostom v refereri → 303 späť na
// „/config" (guiConfigReturnPath fallback, guiSanitizeReferer cudzí host ⇒ „").
func TestGUICfgAdmin_ConfigPutCrossHostRefererFallsBack(t *testing.T) {
	f := newFakeConfigControl()
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}),
		editor, "http://evil.example/config")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("config PUT cross-host = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/config" {
		t.Errorf("cross-host referer: Location = %q, očakávame /config (same-host fallback)", loc)
	}
}

// UC-13: ConfigControl.Put vracia rôzne ConfigError kindy → guiConfigPutBanner
// mapovanie (TooLarge→422, Conflict→409, Internal→500; Validation už krytá).
func TestGUICfgAdmin_ConfigPutBannerKinds(t *testing.T) {
	cases := []struct {
		name       string
		putErr     *ConfigError
		wantStatus int
		wantSub    string
	}{
		{"toolarge", NewConfigTooLarge(1024), http.StatusUnprocessableEntity, "exceeds the 1024 byte limit"},
		{"conflict", NewConfigConflict(), http.StatusConflict, "in conflict"},
		{"internal", NewConfigInternal(), http.StatusInternalServerError, "could not be saved"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeConfigControl{putErr: c.putErr}
			s, store := guiCfgAdminServer(t, WithConfigControl(f))
			editor := guiMint(t, store, LevelEditor, "e")

			rec := guiFeedbackReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}),
				editor, "http://localhost/config")
			if rec.Code != c.wantStatus {
				t.Fatalf("config PUT %s = %d, očakávame %d, telo=%s", c.name, rec.Code, c.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.wantSub) {
				t.Errorf("config PUT %s: telu chýba banner %q, telo=%s", c.name, c.wantSub, rec.Body.String())
			}
		})
	}
}

// UC-13: editor POST /config/mute-rules s chybnými vstupmi → guiMuteRuleFromForm
// validácia + guiMuteRuleBanner (starts_at/ends_at parse→400, ttl neint→400,
// ttl=0→400 [MinMuteTTLHours], ttl>168→422 [ErrMuteTTLTooLong], permanent
// ne-admin→403 [RBAC gate pred ValidateMuteRule]).
func TestGUICfgAdmin_MuteCreateValidationBanners(t *testing.T) {
	cases := []struct {
		name       string
		form       map[string]string
		wantStatus int
		wantSub    string
	}{
		{"bad-starts", map[string]string{"starts_at": "nope"}, http.StatusBadRequest, "invalid starts_at"},
		{"bad-ends", map[string]string{"ends_at": "nope"}, http.StatusBadRequest, "invalid ends_at"},
		{"ttl-nan", map[string]string{"ttl_hours": "abc"}, http.StatusBadRequest, "is not an integer"},
		{"ttl-zero", map[string]string{"ttl_hours": "0"}, http.StatusBadRequest, "invalid mute rule"},
		{"ttl-toolong", map[string]string{"ttl_hours": "999"}, http.StatusUnprocessableEntity, "exceeds the normative cap"},
		{"perm-editor", map[string]string{"permanent": "on"}, http.StatusForbidden, "permanent mute requires admin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reader := &muteReaderStub{}
			ctl := &muteCtlStub{}
			s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
			editor := guiMint(t, store, LevelEditor, "e")

			rec := guiFeedbackReq(t, s, "/config/mute-rules", guiCfgAdminForm(c.form), editor, "http://localhost/config")
			if rec.Code != c.wantStatus {
				t.Fatalf("mute create %s = %d, očakávame %d, telo=%s", c.name, rec.Code, c.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.wantSub) {
				t.Errorf("mute create %s: telu chýba banner %q, telo=%s", c.name, c.wantSub, rec.Body.String())
			}
		})
	}
}

// UC-13: editor POST /config/mute-rules, seam CreateMuteRule vráti chybu → 500
// banner „mute rule could not be created" (handleGUIConfigMuteCreate failure).
func TestGUICfgAdmin_MuteCreateSeamError(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &guiCfgAdminMuteCtlErr{err: errors.New("boom")}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/config/mute-rules", guiCfgAdminForm(map[string]string{"service": "checkout"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("mute create seam err = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mute rule could not be created") {
		t.Errorf("mute create seam err: telu chýba banner „mute rule could not be created\", telo=%s", rec.Body.String())
	}
}

// UC-13: POST /config/mute-rules/{id}/delete: seam ErrMuteRuleNotFound → 404,
// iná seam chyba → 500 (handleGUIConfigMuteDelete failure vetvy).
func TestGUICfgAdmin_MuteDeleteErrors(t *testing.T) {
	reader := &muteReaderStub{}

	// iná chyba → 500
	ctlErr := &guiCfgAdminMuteCtlErr{err: errors.New("boom")}
	sErr, storeErr := guiCfgAdminServer(t, WithMuteRules(reader, ctlErr))
	editor := guiMint(t, storeErr, LevelEditor, "e")
	rec := guiFeedbackReq(t, sErr, "/config/mute-rules/id-1/delete", "", editor, "http://localhost/config")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("mute delete seam err = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mute rule could not be deleted") {
		t.Errorf("mute delete seam err: telu chýba banner „mute rule could not be deleted\", telo=%s", rec.Body.String())
	}

	// NotFound → 404 (muteCtlStub.forceNotFound, už existujúci mechanizmus)
	ctlNF := &muteCtlStub{forceNotFound: true}
	sNF, storeNF := guiCfgAdminServer(t, WithMuteRules(reader, ctlNF))
	editorNF := guiMint(t, storeNF, LevelEditor, "e")
	recNF := guiFeedbackReq(t, sNF, "/config/mute-rules/id-1/delete", "", editorNF, "http://localhost/config")
	if recNF.Code != http.StatusNotFound {
		t.Fatalf("mute delete notfound = %d, očakávame 404, telo=%s", recNF.Code, recNF.Body.String())
	}
}

// UC-14: admin POST /admin/runtime, seam SetRuntime vráti chybu → 500 banner
// „runtime could not be updated" (handleGUIAdminRuntime failure branch).
func TestGUICfgAdmin_RuntimeSetError(t *testing.T) {
	f := &fakeRuntimeControl{setErr: errors.New("boom")}
	s, store := guiCfgAdminServer(t, WithRuntimeControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiFeedbackReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}),
		admin, "http://localhost/admin")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("runtime set err = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "runtime could not be updated") {
		t.Errorf("runtime set err: telu chýba banner „runtime could not be updated\", telo=%s", rec.Body.String())
	}
}

// UC-14: admin POST /admin/maintenance, seam SetMaintenance vráti chybu → 500
// banner „maintenance state could not be set" (handleGUIAdminMaintenance failure).
func TestGUICfgAdmin_MaintenanceSetError(t *testing.T) {
	f := &fakeMaintenanceControl{err: errors.New("boom")}
	s, store := guiCfgAdminServer(t, WithMaintenanceControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiFeedbackReq(t, s, "/admin/maintenance", guiCfgAdminForm(map[string]string{"enabled": "on"}),
		admin, "http://localhost/admin")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("maintenance set err = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "maintenance state could not be set") {
		t.Errorf("maintenance set err: telu chýba banner „maintenance state could not be set\", telo=%s", rec.Body.String())
	}
}

// UC-15: admin POST /admin/reprocess s neplatnými dátumami → 400 (guiParseDateTimeLocal
// zlyhá na všetkých layoutoch → guiParseReprocessWindow 400); úspešný window s cudzím
// hostom v refereri → 303 späť na „/admin" (guiAdminReturnPath fallback).
func TestGUICfgAdmin_ReprocessBadDatesAndRefererFallback(t *testing.T) {
	f := newFakeReprocessControl()
	s, store := guiCfgAdminServer(t, WithReprocessControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	// neplatný from → 400 „from must be a valid datetime"
	recFrom := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "nope", "to": "2026-09-01T06:00"}),
		admin, "http://localhost/admin")
	if recFrom.Code != http.StatusBadRequest {
		t.Fatalf("reprocess bad from = %d, očakávame 400, telo=%s", recFrom.Code, recFrom.Body.String())
	}
	if !strings.Contains(recFrom.Body.String(), "from must be a valid datetime") {
		t.Errorf("reprocess bad from: telu chýba banner, telo=%s", recFrom.Body.String())
	}

	// neplatný to → 400 „to must be a valid datetime"
	recTo := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "nope"}),
		admin, "http://localhost/admin")
	if recTo.Code != http.StatusBadRequest {
		t.Fatalf("reprocess bad to = %d, očakávame 400, telo=%s", recTo.Code, recTo.Body.String())
	}
	if !strings.Contains(recTo.Body.String(), "to must be a valid datetime") {
		t.Errorf("reprocess bad to: telu chýba banner, telo=%s", recTo.Body.String())
	}

	// cudzí host referer → /admin fallback (303)
	recFall := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
		admin, "http://evil.example/admin")
	if recFall.Code != http.StatusSeeOther {
		t.Fatalf("reprocess cross-host = %d, očakávame 303, telo=%s", recFall.Code, recFall.Body.String())
	}
	if loc := recFall.Header().Get("Location"); loc != "/admin" {
		t.Errorf("cross-host referer: Location = %q, očakávame /admin (fallback)", loc)
	}
}

// UC-15: admin POST /admin/reprocess: seam vráti obyčajnú chybu (nie maintenance)
// → 500 „reprocess could not be started"; obe prázdne from/to → 400 „from and to
// are required" (guiParseReprocessWindow prázdny check).
func TestGUICfgAdmin_ReprocessGenericErrorAndBothEmpty(t *testing.T) {
	f := newFakeReprocessControl()
	s, store := guiCfgAdminServer(t, WithReprocessControl(f))
	admin := guiMint(t, store, LevelAdmin, "a")

	// obyčajná chyba seamu → 500
	f.err = errors.New("boom")
	recErr := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
		admin, "http://localhost/admin")
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("reprocess generic err = %d, očakávame 500, telo=%s", recErr.Code, recErr.Body.String())
	}
	if !strings.Contains(recErr.Body.String(), "reprocess could not be started") {
		t.Errorf("reprocess generic err: telu chýba banner, telo=%s", recErr.Body.String())
	}

	// obe prázdne → 400
	f.err = nil
	recEmpty := guiFeedbackReq(t, s, "/admin/reprocess", guiCfgAdminForm(map[string]string{"from": "", "to": ""}),
		admin, "http://localhost/admin")
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("reprocess both empty = %d, očakávame 400, telo=%s", recEmpty.Code, recEmpty.Body.String())
	}
	if !strings.Contains(recEmpty.Body.String(), "from and to are required") {
		t.Errorf("reprocess both empty: telu chýba banner, telo=%s", recEmpty.Body.String())
	}
}

// UC-13/14: viewer POST /config/mute-rules + /config/mute-rules/{id}/delete → 403
// (guiActionGuard LevelEditor; handleGUIConfigMuteCreate/MuteDelete guard !ok vetva).
func TestGUICfgAdmin_MuteActionsViewerForbidden(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	viewer := guiMint(t, store, LevelViewer, "v")

	recC := guiFeedbackReq(t, s, "/config/mute-rules", guiCfgAdminForm(map[string]string{"service": "x"}),
		viewer, "http://localhost/config")
	if recC.Code != http.StatusForbidden {
		t.Fatalf("viewer mute create = %d, očakávame 403, telo=%s", recC.Code, recC.Body.String())
	}

	recD := guiFeedbackReq(t, s, "/config/mute-rules/id-1/delete", "", viewer, "http://localhost/config")
	if recD.Code != http.StatusForbidden {
		t.Fatalf("viewer mute delete = %d, očakávame 403, telo=%s", recD.Code, recD.Body.String())
	}
}

// UC-14: viewer POST /admin/maintenance + /admin/reprocess → 403 (guiActionGuardLevel
// LevelAdmin; handleGUIAdminMaintenance/Reprocess guard !ok vetva).
func TestGUICfgAdmin_MaintenanceReprocessViewerForbidden(t *testing.T) {
	s, store := guiCfgAdminServer(t,
		WithMaintenanceControl(&fakeMaintenanceControl{}),
		WithReprocessControl(newFakeReprocessControl()),
	)
	viewer := guiMint(t, store, LevelViewer, "v")

	recM := guiFeedbackReq(t, s, "/admin/maintenance", guiCfgAdminForm(map[string]string{"enabled": "on"}),
		viewer, "http://localhost/admin")
	if recM.Code != http.StatusForbidden {
		t.Fatalf("viewer maintenance = %d, očakávame 403, telo=%s", recM.Code, recM.Body.String())
	}

	recR := guiFeedbackReq(t, s, "/admin/reprocess",
		guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
		viewer, "http://localhost/admin")
	if recR.Code != http.StatusForbidden {
		t.Fatalf("viewer reprocess = %d, očakávame 403, telo=%s", recR.Code, recR.Body.String())
	}
}

// Sonar new-code QG (pipeline 2376): po period-advance (PREVIOUS_VERSION=218fb10,
// náš vlastný predchádzajúci scan) = „new code" diff 218fb10..3f8150f = konštanta
// guiFormParseErrMsg + 5 ParseForm-error call sites v gui_config_admin.go. Všetky
// 5 = r.ParseForm() chyba → 400 banner. Deterministický trigger: body „%zz=x"
// (url.ParseQuery „invalid URL escape") + Content-Type form-urlencoded; guard
// prejde (editor/admin session), ParseForm zlyhá SKÔR než akýkoľvek seam → seam
// zostane nevolaný (putCalls/created/setCalls/calls = 0). guiFeedbackReq berie
// `form` ako RAW telo (strings.NewReader) + vždy nastaví form-urlencoded header,
// takže malformed telo stačí poslať ako `form` argument.
func TestGUICfgAdmin_ParseFormErrorBanners(t *testing.T) {
	// config PUT (editor+): guiActionGuard, fakeConfigControl.putCalls = 0
	fCfg := newFakeConfigControl()
	sCfg, storeCfg := guiCfgAdminServer(t, WithConfigControl(fCfg))
	editor := guiMint(t, storeCfg, LevelEditor, "e")
	t.Run("config_put", func(t *testing.T) {
		rec := guiFeedbackReq(t, sCfg, "/config/triage", "%zz=x", editor, "http://localhost/config")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("config PUT malformed = %d, očakávame 400 (ParseForm chyba), telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "form could not be parsed") {
			t.Errorf("config PUT malformed: telu chýba banner „form could not be parsed\", telo=%s", rec.Body.String())
		}
		if len(fCfg.putCalls) != 0 {
			t.Errorf("config PUT malformed: Put NEMAL byť volaný (ParseForm zlyhá skôr), putCalls=%d", len(fCfg.putCalls))
		}
	})

	// mute create (editor+): guiActionGuard, muteCtlStub.created = 0
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	sMute, storeMute := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editorM := guiMint(t, storeMute, LevelEditor, "e")
	t.Run("mute_create", func(t *testing.T) {
		rec := guiFeedbackReq(t, sMute, "/config/mute-rules", "%zz=x", editorM, "http://localhost/config")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("mute create malformed = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "form could not be parsed") {
			t.Errorf("mute create malformed: telu chýba banner, telo=%s", rec.Body.String())
		}
		if len(ctl.created) != 0 {
			t.Errorf("mute create malformed: CreateMuteRule NEMAL byť volaný, created=%d", len(ctl.created))
		}
	})

	// runtime (admin+): guiActionGuardLevel(LevelAdmin), fakeRuntimeControl.setCalls = 0
	fRt := newFakeRuntimeControl()
	sRt, storeRt := guiCfgAdminServer(t, WithRuntimeControl(fRt))
	admin := guiMint(t, storeRt, LevelAdmin, "a")
	t.Run("runtime", func(t *testing.T) {
		rec := guiFeedbackReq(t, sRt, "/admin/runtime", "%zz=x", admin, "http://localhost/admin")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("runtime malformed = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "form could not be parsed") {
			t.Errorf("runtime malformed: telu chýba banner, telo=%s", rec.Body.String())
		}
		if len(fRt.setCalls) != 0 {
			t.Errorf("runtime malformed: SetRuntime NEMAL byť volaný, setCalls=%d", len(fRt.setCalls))
		}
	})

	// maintenance (admin+): guiActionGuardLevel(LevelAdmin), fakeMaintenanceControl.calls = 0
	fMaint := &fakeMaintenanceControl{}
	sMaint, storeMaint := guiCfgAdminServer(t, WithMaintenanceControl(fMaint))
	adminM := guiMint(t, storeMaint, LevelAdmin, "a")
	t.Run("maintenance", func(t *testing.T) {
		rec := guiFeedbackReq(t, sMaint, "/admin/maintenance", "%zz=x", adminM, "http://localhost/admin")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("maintenance malformed = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "form could not be parsed") {
			t.Errorf("maintenance malformed: telu chýba banner, telo=%s", rec.Body.String())
		}
		if len(fMaint.calls) != 0 {
			t.Errorf("maintenance malformed: SetMaintenance NEMAL byť volaný, calls=%d", len(fMaint.calls))
		}
	})

	// reprocess (admin+): guiActionGuardLevel(LevelAdmin), fakeReprocessControl.calls = 0
	fRep := newFakeReprocessControl()
	sRep, storeRep := guiCfgAdminServer(t, WithReprocessControl(fRep))
	adminR := guiMint(t, storeRep, LevelAdmin, "a")
	t.Run("reprocess", func(t *testing.T) {
		rec := guiFeedbackReq(t, sRep, "/admin/reprocess", "%zz=x", adminR, "http://localhost/admin")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("reprocess malformed = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "form could not be parsed") {
			t.Errorf("reprocess malformed: telu chýba banner, telo=%s", rec.Body.String())
		}
		if len(fRep.calls) != 0 {
			t.Errorf("reprocess malformed: Reprocess NEMAL byť volaný, calls=%d", len(fRep.calls))
		}
	})
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2 P7: TestGUICfgAdmin_QuorumWarningBannerPresence WithQuorumCollisionWarning(string)→([]string{…}) a warning string→[]string (kompilácia po zmene option signature; "kolízia kvóra" banner Contains + nil-parita assertion ostávajú))

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
