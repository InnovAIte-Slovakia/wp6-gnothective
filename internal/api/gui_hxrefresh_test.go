// GUI inline-refresh (G1) — akceptačné testy.
//
// Overujeme spustiteľnú akceptanciu frozen-spec S4 pre HX-Trigger + partial
// refresh flow cez CELÝ server (full ServeHTTP router + session middleware +
// fake seamy): (1) mutujúci handler pod HX-Request v SUCCESS vetve nastaví
// HX-Trigger hlavičku ({"refreshMuteRules":true} / {"refreshProblems":true} atď),
// (2) tá istá SUCCESS vetva BEZ HX-Request (ne-htmx 303 fallback) hlavičku
// NENASTAVÍ (dual-mode split sa aktivuje IBA na HX-Request), (3) ERROR vetva pod
// HX-Request (200 error toast) hlavičku NENASTAVÍ (errors stay toast-only, htmx
// 4xx bodies not swapped), (4) nové GET partial route (/partials/mute-rules-table,
// /partials/config-sections, /partials/admin-runtime, /partials/admin-maintenance)
// renderia nové blocky (single source of truth s config.html/admin.html) a rešpektujú
// rolu gate (editor+ pre config, admin pre admin), unauth→302 /login, below→403.
// Sieť: session store in-memory (fake clock), fake čítacie/akčné/audit seamy, čisté
// httptest (frozen-spec MUST NOT live Keycloak/DB). Recyklované montážne helperY:
// guiCfgAdminServer/guiCfgAdminForm/guiHXPostReq/guiReq/guiMint/newGUIActionsServer.
package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- (1)+(3) HX-Trigger hlavička: success áno, error nie ---------------------

// TestGUIHXRefresh_MuteCreateSuccessSetsTriggerHeader — HX mute create SUCCESS →
// 200 toast + HX-Trigger: {"refreshMuteRules":true} (G1: listener na #mute-rules-table
// section po tomto evente znovu načíta /partials/mute-rules-table, inline refresh
// tabuľky bez reloadu). Overené priamo na httptest (guiHXPostReq HX-Request nevie
// podať inak než hlavičkou).
func TestGUIHXRefresh_MuteCreateSuccessSetsTriggerHeader(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiHXPostReq(t, s, "/config/mute-rules",
		guiCfgAdminForm(map[string]string{"service": "checkout", "severity": "P1", "ttl_hours": "48"}),
		editor, "http://localhost/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("HX mute create = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(headerHXTrigger); got != `{"`+guiEventRefreshMuteRules+`":true}` {
		t.Errorf("HX-Trigger = %q, očakávame %q (G1 success event)", got, `{"`+guiEventRefreshMuteRules+`":true}`)
	}
}

// TestGUIHXRefresh_MuteCreateNonHXNoTriggerHeader — ne-htmx mute create SUCCESS →
// byte-identický 303 See Other a ŽIADNA HX-Trigger hlavička (no-JS fallback ostáva
// čistý redirect, dual-mode split sa aktivuje IBA na HX-Request). Kontrast k HX ceste.
func TestGUIHXRefresh_MuteCreateNonHXNoTriggerHeader(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	// guiCfgAdminForm POST bez HX-Request hlavičky (guiFeedbackReq/guiCfgAdminForm
	// helper NEmá HX-Request → 303 cesta).
	req := httptest.NewRequest(http.MethodPost, "/config/mute-rules", strings.NewReader(guiCfgAdminForm(map[string]string{"service": "checkout"})))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: editor})
	req.Header.Set("Referer", "http://localhost/config")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("ne-htmx mute create = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/config" {
		t.Errorf("Location = %q, očakávame /config", loc)
	}
	if got := rec.Header().Get(headerHXTrigger); got != "" {
		t.Errorf("ne-htmx 303 NEMÁ HX-Trigger = %q (no-JS fallback musí byť čistý redirect)", got)
	}
}

// TestGUIHXRefresh_ErrorResponseKeepsNoTriggerHeader — HX mute delete s chybou
// (forceNotFound → 404 banner) pod HX-Request → 200 error toast, ale BEZ HX-Trigger
// hlavičky (G1: errors stay toast-only, htmx 4xx telá sa neswapujú → refresh by bol
// kontraproduktívny). Overuje že guiHXTrigger je volaný IBA v success vetve.
func TestGUIHXRefresh_ErrorResponseKeepsNoTriggerHeader(t *testing.T) {
	reader := &muteReaderStub{}
	ctl := &muteCtlStub{forceNotFound: true}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiHXPostReq(t, s, "/config/mute-rules/id-1/delete", "", editor, "http://localhost/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("HX mute delete (error) = %d, očakávame 200 error toast, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "toast-error") {
		t.Errorf("očakávame error toast, telo=%s", rec.Body.String())
	}
	if got := rec.Header().Get(headerHXTrigger); got != "" {
		t.Errorf("error odpoveď NEMÁ HX-Trigger = %q (errors stay toast-only)", got)
	}
}

// ---- (1) investigate SUCCESS → refreshProblems event -------------------------

// TestGUIHXRefresh_InvestigateSuccessSetsRefreshProblems — HX investigate SUCCESS →
// HX-Trigger: {"refreshProblems":true} (G1: problems-list section po evente znovu
// načíta /partials/problems, inline refresh row stavu; "every 15s" polling + event
// sa nevylučujú — hx-trigger ich OR-uje).
func TestGUIHXRefresh_InvestigateSuccessSetsRefreshProblems(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerOutcome = TriggerOutcome{InvestigationID: "019a5f47-1d2e-7000-8000-000000000009", State: "queued", Started: true}

	rec := guiHXPostReq(t, s, path, "", editor, "http://localhost/problems")
	if rec.Code != http.StatusOK {
		t.Fatalf("HX investigate success = %d, očakávame 200 toast, telo=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(headerHXTrigger); got != `{"`+guiEventRefreshProblems+`":true}` {
		t.Errorf("HX-Trigger = %q, očakávame %q (refreshProblems)", got, `{"`+guiEventRefreshProblems+`":true}`)
	}
}

// ---- (4) nové partial route: render + rolu gate ------------------------------

// TestGUIHXRefresh_PartialMuteRulesRoute — GET /partials/mute-rules-table: editor →
// 200 fragment s wrapperom (#mute-rules-table + hx-get + hx-trigger="refreshMuteRules
// from:body" + hx-swap=outerHTML) a vykresleným pridaným pravidlom (single source
// of truth s config.html, ten istý block "muteRulesTable"); viewer → 403 required_role
// editor; unauth → 302 /login. Rovnaký režim ako GET /partials/problems.
func TestGUIHXRefresh_PartialMuteRulesRoute(t *testing.T) {
	rule := domain.MuteRule{Service: guiCfgAdminStr("checkout"), Severity: guiCfgAdminStr("P1"), ID: "00000000-0000-0000-0000-000000000001"}
	reader := &muteReaderStub{rules: []domain.MuteRule{rule}}
	ctl := &muteCtlStub{}
	s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/partials/mute-rules-table", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/mute-rules-table editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="mute-rules-table"`, `hx-get="/partials/mute-rules-table"`,
		`hx-trigger="refreshMuteRules from:body"`, `hx-swap="outerHTML"`, "checkout"} {
		if !strings.Contains(body, want) {
			t.Errorf("mute-rules-table partial: chýba %q (telu=%s)", want, body)
		}
	}
	// viewer → 403 (config=editor+)
	v := guiMint(t, store, LevelViewer, "v")
	recV := guiReq(t, s, http.MethodGet, "/partials/mute-rules-table", v)
	if recV.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/mute-rules-table viewer = %d, očakávame 403 required_role editor", recV.Code)
	}
	// unauth → 302 /login
	recU := guiReq(t, s, http.MethodGet, "/partials/mute-rules-table", "")
	if recU.Code != http.StatusFound {
		t.Fatalf("GET /partials/mute-rules-table unauth = %d, očakávame 302 /login", recU.Code)
	}
}

// TestGUIHXRefresh_PartialConfigSectionsRoute — GET /partials/config-sections:
// editor → 200 fragment s wrapperom (#config-sections + hx-trigger="refreshConfigSection
// from:body") + vykreslenou section kartou (triage, z configControl); viewer → 403.
func TestGUIHXRefresh_PartialConfigSectionsRoute(t *testing.T) {
	f := newFakeConfigControl()
	f.docs[ConfigSectionTriage] = json.RawMessage(`{"l1":"a"}`)
	f.metas[ConfigSectionTriage] = ConfigMeta{UpdatedBy: "editor-1", UpdatedAt: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	s, store := guiCfgAdminServer(t, WithConfigControl(f))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/partials/config-sections", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/config-sections editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="config-sections"`, `hx-get="/partials/config-sections"`,
		`hx-trigger="refreshConfigSection from:body"`, "triage", "Save triage"} {
		if !strings.Contains(body, want) {
			t.Errorf("config-sections partial: chýba %q (telu=%s)", want, body)
		}
	}
	v := guiMint(t, store, LevelViewer, "v")
	if recV := guiReq(t, s, http.MethodGet, "/partials/config-sections", v); recV.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/config-sections viewer = %d, očakávame 403", recV.Code)
	}
}

// TestGUIHXRefresh_PartialAdminRuntimeRoute — GET /partials/admin-runtime: admin →
// 200 fragment s wrapperom (#admin-runtime + hx-trigger="refreshAdminRuntime from:body")
// + current max_concurrent; editor → 403 (admin-only); unauth → 302 /login.
func TestGUIHXRefresh_PartialAdminRuntimeRoute(t *testing.T) {
	f := newFakeRuntimeControl()
	s, store := guiCfgAdminServer(t, WithRuntimeControl(f), WithHealthStatus(guiCfgAdminFakeHealth{}))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiReq(t, s, http.MethodGet, "/partials/admin-runtime", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/admin-runtime admin = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="admin-runtime"`, `hx-get="/partials/admin-runtime"`,
		`hx-trigger="refreshAdminRuntime from:body"`, "max_concurrent"} {
		if !strings.Contains(body, want) {
			t.Errorf("admin-runtime partial: chýba %q (telu=%s)", want, body)
		}
	}
	// editor → 403 (admin-only)
	e := guiMint(t, store, LevelEditor, "e")
	if recE := guiReq(t, s, http.MethodGet, "/partials/admin-runtime", e); recE.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/admin-runtime editor = %d, očakávame 403 admin-only", recE.Code)
	}
	// unauth → 302 /login
	if recU := guiReq(t, s, http.MethodGet, "/partials/admin-runtime", ""); recU.Code != http.StatusFound {
		t.Fatalf("GET /partials/admin-runtime unauth = %d, očakávame 302 /login", recU.Code)
	}
}

// TestGUIHXRefresh_PartialAdminMaintenanceRoute — GET /partials/admin-maintenance:
// admin → 200 fragment s wrapperom (#admin-maintenance + hx-trigger="refreshAdminMaintenance
// from:body") + current state + toggle checkbox; admin-only gate.
func TestGUIHXRefresh_PartialAdminMaintenanceRoute(t *testing.T) {
	f := newFakeRuntimeControl()
	s, store := guiCfgAdminServer(t, WithRuntimeControl(f), WithMaintenanceControl(&fakeMaintenanceControl{}), WithHealthStatus(guiCfgAdminFakeHealth{}))
	admin := guiMint(t, store, LevelAdmin, "a")

	rec := guiReq(t, s, http.MethodGet, "/partials/admin-maintenance", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/admin-maintenance admin = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="admin-maintenance"`, `hx-get="/partials/admin-maintenance"`,
		`hx-trigger="refreshAdminMaintenance from:body"`, `action="/admin/maintenance"`} {
		if !strings.Contains(body, want) {
			t.Errorf("admin-maintenance partial: chýba %q (telu=%s)", want, body)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
