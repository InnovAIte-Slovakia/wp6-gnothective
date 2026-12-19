// GUI toasty dual-mode POST — akceptačné testy (P3 S3, toast system).
//
// Overujeme spustiteľnú akceptanciu frozen-spec S3 pre toast flow cez CELÝ
// server (full ServeHTTP router + session middleware + fake seamy): (1) toasts.html
// block "toastItem" sa parse-uje standalone a renderí success/error/info varianty
// s markup zhodným so S2 (app.css/app.js selektory: .toast-message/.toast-dismiss,
// success/info = data-toast-duration auto-dismiss, error = data-toast-type sticky
// BEZ duration); (2) každý konvertovaný POST handler (investigate/acknowledge/
// config-put/mute-create/mute-delete/runtime/maintenance/reprocess) pod HX-Request
// vráti 200 toast (success = presná hláška, failure = ten istý banner text ako
// ne-htmx cesta) a NIE 303; (3) guard (guiActionGuardLevel) pod HX-Request vráti
// 200 error toast namiesto 302 /login / 403; (4) feedback úspech pod HX-Request =
// inline „Ďakujeme" + OOB toast (hx-swap-oob="beforeend:#toast-stack"); (5) ne-htmx
// cesta ostáva byte-identický 303 + ActionErr (existujúce testy sa nemenia). Sieť:
// session store in-memory (fake clock), fake čítacie/akčné/audit seamy, čisté
// httptest (frozen-spec MUST NOT live Keycloak/DB). Recyklované montážne helperY:
// newGUIActionsServer (gui_actions_test.go), guiCfgAdminServer (gui_config_admin_test.go),
// newGUIFeedbackServer (gui_feedback_gui_test.go), guiMint/guiCfgAdminForm.
package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// guiHXPostReq — POST request s nastavenou hlavičkou HX-Request: true (htmx flow)
// + editor/session cookie + referer (na sanitizáciu spätného smeru). Mirror
// guiActionReq/guiFeedbackReq ale s hx-request flagom, ktorý aktivuje toast vetvu.
func guiHXPostReq(t *testing.T, s *Server, path, form, cookie, referer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Host = "localhost"
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true") // htmx flow → toast vetva (nie 303)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// ---- (1) toasts.html template: standalone parse + variant markup -------------

// TestGUIToastTemplate_RendersVariants — toasts.html block "toastItem" sa parse-uje
// do samostatnej množiny (LoadTemplates, mimo per-view cache) a renderí 3 varianty
// s markup zhodným so S2 (app.css/app.js selektory). Success/info = data-toast-
// duration (auto-dismiss, default 2600 ms — anti-spam); error = data-toast-type="error" BEZ
// data-toast-duration (app.js scheduleToast = sticky až po × .toast-dismiss).
func TestGUIToastTemplate_RendersVariants(t *testing.T) {
	r := newViewRenderer()
	if r.toasts == nil {
		t.Fatalf("toasts template-množina nie je načítaná (LoadTemplates/ParseFS toasts.html)")
	}
	render := func(toast guiToast) string {
		var sb strings.Builder
		if err := r.toasts.ExecuteTemplate(&sb, "toastItem", toast); err != nil {
			t.Fatalf("ExecuteTemplate toastItem (%s): %v", toast.Type, err)
		}
		return sb.String()
	}
	// success → toast-success + toast-message + data-toast-duration, BEZ data-toast-type
	ok := render(guiToast{Type: "success", Message: "done", DurationMs: 2600})
	for _, want := range []string{`class="toast toast-success"`, `class="toast-message"`,
		`data-toast-duration="2600"`, "done", `aria-label="Dismiss"`, `class="toast-dismiss"`} {
		if !strings.Contains(ok, want) {
			t.Errorf("success toast: chýba '%s' (telu=%s)", want, ok)
		}
	}
	if strings.Contains(ok, "data-toast-type") {
		t.Errorf("success toast NEMÁ mať data-toast-type (má byť auto-dismiss), telu=%s", ok)
	}
	// info → default 2600 aj pri DurationMs=0 (S2 semantika, anti-spam)
	info := render(guiToast{Type: "info", Message: "note"})
	if !strings.Contains(info, `class="toast toast-info"`) || !strings.Contains(info, `data-toast-duration="2600"`) {
		t.Errorf("info toast: očakávame toast-info + data-toast-duration=2600 (default), telu=%s", info)
	}
	// error → toast-error + data-toast-type="error", BEZ data-toast-duration (sticky)
	errT := render(guiToast{Type: "error", Message: "boom"})
	for _, want := range []string{`class="toast toast-error"`, `data-toast-type="error"`, "boom"} {
		if !strings.Contains(errT, want) {
			t.Errorf("error toast: chýba '%s' (telu=%s)", want, errT)
		}
	}
	if strings.Contains(errT, "data-toast-duration") {
		t.Errorf("error toast NEMÁ mať data-toast-duration (má byť sticky), telu=%s", errT)
	}
}

// ---- (2) investigate + acknowledge HX toasts --------------------------------

func TestGUIProblemInvestigate_HXSuccess200Toast(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerOutcome = TriggerOutcome{InvestigationID: "019a5f47-1d2e-7000-8000-000000000009", State: "queued", Started: true}

	rec := guiHXPostReq(t, s, path, "", editor, "http://localhost/problems")
	if rec.Code != http.StatusOK {
		t.Fatalf("HX investigate success = %d, očakávame 200 toast, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, očakávame prázdne (nie 303)", loc)
	}
	if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Investigation started") {
		t.Errorf("očakávame success toast 'Investigation started', telo=%s", rec.Body.String())
	}
	if len(fa.triggerCalls) != 1 || fa.triggerCalls[0] != guiTestInvestigationID {
		t.Errorf("triggerCalls = %v, očakávame [%q] (seam volaný)", fa.triggerCalls, guiTestInvestigationID)
	}
}

func TestGUIProblemInvestigate_HXFailure200ErrorToast(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerErr = NewTriggerProblemNotFound() // banner "No problem with id"

	rec := guiHXPostReq(t, s, path, "", editor, "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX investigate failure = %d, očakávame 200 error toast, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, očakávame prázdne (nie full-page re-render)", loc)
	}
	if !strings.Contains(rec.Body.String(), "toast-error") || !strings.Contains(rec.Body.String(), "No problem with id") {
		t.Errorf("očakávame error toast s bannerom 'No problem with id' (ten istý text ako ne-htmx), telo=%s", rec.Body.String())
	}
	_ = fa
}

func TestGUIProblemAcknowledge_HXSuccess200Toast(t *testing.T) {
	s, store, _, fac := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"

	rec := guiHXPostReq(t, s, path, "note=observed", editor, "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX acknowledge success = %d, očakávame 200 toast, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, očakávame prázdne (nie 303)", loc)
	}
	if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Problem acknowledged") {
		t.Errorf("očakávame success toast 'Problem acknowledged', telo=%s", rec.Body.String())
	}
	if fac.lastAck.TTLHours != 24 {
		t.Errorf("seam ttl = %d, očakávame 24 (defaulta z prázdneho ttl_hours; seam volaný)", fac.lastAck.TTLHours)
	}
}

func TestGUIProblemAcknowledge_HXFailure200ErrorToast(t *testing.T) {
	s, store, _, fac := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	fac.forcedAckErr = NewAckConflict() // banner obsahuje "muted"

	rec := guiHXPostReq(t, s, path, "ttl_hours=24", editor, "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX acknowledge failure = %d, očakávame 200 error toast, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("Location = %q, očakávame prázdne (nie full-page re-render)", loc)
	}
	if !strings.Contains(rec.Body.String(), "toast-error") || !strings.Contains(rec.Body.String(), "muted") {
		t.Errorf("očakávame error toast s bannerom 'muted' (ten istý text ako ne-htmx), telo=%s", rec.Body.String())
	}
	_ = fac
}

// ---- (3) config/admin HX toasts — každý konvertovaný handler (success) --------

// TestGUIConfigAdmin_HXSuccessToasts_explicit — každý konvertovaný config/admin
// handler: HX-Request úspech → 200 toast-success (presná hláška), žiadny Location,
// seam volaný; ne-htmx by bol 303 (overené inde).
func TestGUIConfigAdmin_HXSuccessToasts_explicit(t *testing.T) {
	t.Run("config-put", func(t *testing.T) {
		f := newFakeConfigControl()
		s, store := guiCfgAdminServer(t, WithConfigControl(f))
		editor := guiMint(t, store, LevelEditor, "e")
		rec := guiHXPostReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": `{"x":1}`}), editor, "http://localhost/config")
		if rec.Code != http.StatusOK {
			t.Fatalf("HX config put = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("Location = %q, očakávame prázdne (nie 303)", loc)
		}
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Config section updated") {
			t.Errorf("očakávame success toast 'Config section updated', telo=%s", rec.Body.String())
		}
		if len(f.putCalls) != 1 {
			t.Errorf("putCalls = %d, očakávame 1 (seam volaný)", len(f.putCalls))
		}
	})
	t.Run("mute-create", func(t *testing.T) {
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
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Mute rule created") {
			t.Errorf("očakávame success toast 'Mute rule created', telo=%s", rec.Body.String())
		}
		if len(ctl.created) != 1 {
			t.Errorf("ctl.created = %d, očakávame 1 (CreateMuteRule volaný)", len(ctl.created))
		}
	})
	t.Run("mute-delete", func(t *testing.T) {
		reader := &muteReaderStub{}
		ctl := &muteCtlStub{}
		s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
		editor := guiMint(t, store, LevelEditor, "e")
		rec := guiHXPostReq(t, s, "/config/mute-rules/id-1/delete", "", editor, "http://localhost/config")
		if rec.Code != http.StatusOK {
			t.Fatalf("HX mute delete = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Mute rule deleted") {
			t.Errorf("očakávame success toast 'Mute rule deleted', telo=%s", rec.Body.String())
		}
		if len(ctl.deleted) != 1 || ctl.deleted[0] != "id-1" {
			t.Errorf("ctl.deleted = %v, očakávame [\"id-1\"] (DeleteMuteRule volaný)", ctl.deleted)
		}
	})
	t.Run("runtime", func(t *testing.T) {
		f := newFakeRuntimeControl()
		s, store := guiCfgAdminServer(t, WithRuntimeControl(f))
		admin := guiMint(t, store, LevelAdmin, "a")
		rec := guiHXPostReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}), admin, "http://localhost/admin")
		if rec.Code != http.StatusOK {
			t.Fatalf("HX runtime = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Runtime profile updated") {
			t.Errorf("očakávame success toast 'Runtime profile updated', telo=%s", rec.Body.String())
		}
		if len(f.setCalls) != 1 || f.setCalls[0] != 5 {
			t.Errorf("SetRuntime calls = %v, očakávame [5]", f.setCalls)
		}
	})
	t.Run("maintenance-on", func(t *testing.T) {
		f := &fakeMaintenanceControl{}
		s, store := guiCfgAdminServer(t, WithMaintenanceControl(f))
		admin := guiMint(t, store, LevelAdmin, "a")
		rec := guiHXPostReq(t, s, "/admin/maintenance", guiCfgAdminForm(map[string]string{"enabled": "on"}), admin, "http://localhost/admin")
		if rec.Code != http.StatusOK {
			t.Fatalf("HX maintenance = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Maintenance mode enabled") {
			t.Errorf("očakávame success toast 'Maintenance mode enabled', telo=%s", rec.Body.String())
		}
		if len(f.calls) != 1 || f.calls[0] != true {
			t.Errorf("SetMaintenance calls = %v, očakávame [true]", f.calls)
		}
	})
	t.Run("reprocess", func(t *testing.T) {
		f := newFakeReprocessControl()
		s, store := guiCfgAdminServer(t, WithReprocessControl(f))
		admin := guiMint(t, store, LevelAdmin, "a")
		rec := guiHXPostReq(t, s, "/admin/reprocess",
			guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
			admin, "http://localhost/admin")
		if rec.Code != http.StatusOK {
			t.Fatalf("HX reprocess = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "toast-success") || !strings.Contains(rec.Body.String(), "Reprocess scheduled") {
			t.Errorf("očakávame success toast 'Reprocess scheduled', telo=%s", rec.Body.String())
		}
		if len(f.calls) != 1 {
			t.Errorf("Reprocess calls = %d, očakávame 1 (valid window)", len(f.calls))
		}
	})
}

func TestGUIConfigAdmin_HXFailureToasts(t *testing.T) {
	cases := []struct {
		name    string
		build   func(t *testing.T) *httptest.ResponseRecorder
		wantSub string
	}{
		{
			name: "config-put-validation",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				f := newFakeConfigControl()
				f.putErr = NewConfigValidation("body is not an object")
				s, store := guiCfgAdminServer(t, WithConfigControl(f))
				editor := guiMint(t, store, LevelEditor, "e")
				return guiHXPostReq(t, s, "/config/triage", guiCfgAdminForm(map[string]string{"doc": "{}"}), editor, "http://localhost/config")
			},
			wantSub: "Invalid configuration body: body is not an object",
		},
		{
			name: "mute-create-seam-error",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				reader := &muteReaderStub{}
				ctl := &guiCfgAdminMuteCtlErr{err: errors.New("boom")}
				s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
				editor := guiMint(t, store, LevelEditor, "e")
				return guiHXPostReq(t, s, "/config/mute-rules", guiCfgAdminForm(map[string]string{"service": "checkout"}), editor, "http://localhost/config")
			},
			wantSub: "mute rule could not be created",
		},
		{
			name: "mute-delete-seam-error",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				reader := &muteReaderStub{}
				ctl := &guiCfgAdminMuteCtlErr{err: errors.New("boom")}
				s, store := guiCfgAdminServer(t, WithMuteRules(reader, ctl))
				editor := guiMint(t, store, LevelEditor, "e")
				return guiHXPostReq(t, s, "/config/mute-rules/id-1/delete", "", editor, "http://localhost/config")
			},
			wantSub: "mute rule could not be deleted",
		},
		{
			name: "runtime-seam-error",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				f := &fakeRuntimeControl{setErr: errors.New("boom")}
				s, store := guiCfgAdminServer(t, WithRuntimeControl(f))
				admin := guiMint(t, store, LevelAdmin, "a")
				return guiHXPostReq(t, s, "/admin/runtime", guiCfgAdminForm(map[string]string{"max_concurrent": "5"}), admin, "http://localhost/admin")
			},
			wantSub: "runtime could not be updated",
		},
		{
			name: "maintenance-seam-error",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				f := &fakeMaintenanceControl{err: errors.New("boom")}
				s, store := guiCfgAdminServer(t, WithMaintenanceControl(f))
				admin := guiMint(t, store, LevelAdmin, "a")
				return guiHXPostReq(t, s, "/admin/maintenance", guiCfgAdminForm(map[string]string{"enabled": "on"}), admin, "http://localhost/admin")
			},
			wantSub: "maintenance state could not be set",
		},
		{
			name: "reprocess-maintenance-active",
			build: func(t *testing.T) *httptest.ResponseRecorder {
				f := newFakeReprocessControl()
				f.err = NewReprocessMaintenanceActive()
				s, store := guiCfgAdminServer(t, WithReprocessControl(f))
				admin := guiMint(t, store, LevelAdmin, "a")
				return guiHXPostReq(t, s, "/admin/reprocess",
					guiCfgAdminForm(map[string]string{"from": "2026-09-01T00:00", "to": "2026-09-01T06:00"}),
					admin, "http://localhost/admin")
			},
			wantSub: "maintenance mode active",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := c.build(t)
			if rec.Code != http.StatusOK {
				t.Fatalf("HX %s = %d, očakávame 200 error toast, telo=%s", c.name, rec.Code, rec.Body.String())
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("%s: Location = %q, očakávame prázdne (nie full-page re-render)", c.name, loc)
			}
			if !strings.Contains(rec.Body.String(), "toast-error") {
				t.Errorf("HX %s: telu chýba 'toast-error', telo=%s", c.name, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), c.wantSub) {
				t.Errorf("HX %s: telu chýba banner %q (ten istý text ako ne-htmx), telo=%s", c.name, c.wantSub, rec.Body.String())
			}
		})
	}
}

// ---- (4) guard HX toasts + ne-htmx parity ------------------------------------

// TestGUIActions_HXGuardToasts — guiActionGuard/guiActionGuardLevel pod HX-Request:
// unauth ⇒ 200 error toast "Session expired - reload the page" (nie 302 /login);
// below-role (viewer < editor) ⇒ 200 error toast "Forbidden - editor role required"
// (nie 403 problem+json); editor ⇒ 200 success toast + seam volaný.
func TestGUIActions_HXGuardToasts(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	viewer := guiMint(t, store, LevelViewer, "v")
	path := "/problems/" + guiTestInvestigationID + "/investigate"

	// unauth (guest) HX-Request → 200 error toast, žiadny Location
	recG := guiHXPostReq(t, s, path, "", "", "http://localhost"+path)
	if recG.Code != http.StatusOK {
		t.Fatalf("guest HX investigate = %d, očakávame 200 error toast, telo=%s", recG.Code, recG.Body.String())
	}
	if loc := recG.Header().Get("Location"); loc != "" {
		t.Errorf("guest HX: Location = %q, očakávame prázdne (nie 302 /login)", loc)
	}
	if ct := recG.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("guest HX: Content-Type = %q, očakávame text/html", ct)
	}
	if !strings.Contains(recG.Body.String(), "toast-error") || !strings.Contains(recG.Body.String(), "Session expired - reload the page") {
		t.Errorf("guest HX: očakávame error toast 'Session expired - reload the page', telo=%s", recG.Body.String())
	}

	// viewer (below-role) HX-Request → 200 error toast, nie 403 problem+json
	recV := guiHXPostReq(t, s, path, "", viewer, "http://localhost"+path)
	if recV.Code != http.StatusOK {
		t.Fatalf("viewer HX investigate = %d, očakávame 200 error toast, telo=%s", recV.Code, recV.Body.String())
	}
	if ct := recV.Header().Get("Content-Type"); ct == "application/problem+json" {
		t.Errorf("viewer HX: Content-Type = %q, očakávame text/html (toast, nie problem+json)", ct)
	}
	if !strings.Contains(recV.Body.String(), "toast-error") || !strings.Contains(recV.Body.String(), "Forbidden - editor role required") {
		t.Errorf("viewer HX: očakávame error toast 'Forbidden - editor role required', telo=%s", recV.Body.String())
	}

	// editor HX-Request → 200 success toast + seam volaný
	fa.triggerOutcome = TriggerOutcome{InvestigationID: "019a5f47-1d2e-7000-8000-000000000009", State: "queued", Started: true}
	recE := guiHXPostReq(t, s, path, "", editor, "http://localhost/problems")
	if recE.Code != http.StatusOK {
		t.Fatalf("editor HX investigate = %d, očakávame 200 success toast, telo=%s", recE.Code, recE.Body.String())
	}
	if loc := recE.Header().Get("Location"); loc != "" {
		t.Errorf("editor HX: Location = %q, očakávame prázdne (nie 303)", loc)
	}
	if !strings.Contains(recE.Body.String(), "toast-success") || !strings.Contains(recE.Body.String(), "Investigation started") {
		t.Errorf("editor HX: očakávame success toast 'Investigation started', telo=%s", recE.Body.String())
	}
	if len(fa.triggerCalls) != 1 {
		t.Errorf("editor HX: triggerCalls = %d, očakávame 1 (seam volaný)", len(fa.triggerCalls))
	}
}

// TestGUIProblemInvestigate_NonHXStill303 — bez HX-Request ostáva byte-identický
// 303 See Other (dual-mode split sa aktivuje IBA na HX-Request). Kontrast k HX ceste.
func TestGUIProblemInvestigate_NonHXStill303(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	fa.triggerOutcome = TriggerOutcome{InvestigationID: "019a5f47-1d2e-7000-8000-000000000009", State: "queued", Started: true}
	path := "/problems/" + guiTestInvestigationID + "/investigate"

	// guiActionReq (gui_actions_test.go) NEmá HX-Request → 303 cesta
	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems", "localhost")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("non-HX investigate = %d, očakávame 303 (nezmenený no-JS fallback), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/problems" {
		t.Errorf("non-HX: Location = %q, očakávame /problems (303)", loc)
	}
	if strings.Contains(rec.Body.String(), "toast-") {
		t.Errorf("non-HX: telo NEMÁ obsahovať toast (303 path), telo=%s", rec.Body.String())
	}
}

// ---- (5) feedback OOB toast --------------------------------------------------

// TestGUIInvestigationFeedback_HXSuccessOOBToast — feedback úspech pod HX-Request:
// main response = inline „Ďakujeme" fragment (zachovaný, #feedback-form outerHTML)
// ROZŠÍRENÝ o OOB toast (hx-swap-oob="beforeend:#toast-stack") → app.js/htmx ho
// pridá do #toast-stack. 200, žiadny Location, seam volaný (mirror
// TestGUIInvestigationFeedback_HTMXSuccess200Fragment + OOB assert).
func TestGUIInvestigationFeedback_HXSuccessOOBToast(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateClosed), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	req := httptest.NewRequest(http.MethodPost, guiFeedbackURL(id), strings.NewReader(guiRatingConfirmed))
	req.Host = "localhost"
	req.Header.Set("Referer", guiDetailReferer(id))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true") // htmx inline flow
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: editor})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("htmx feedback OOB: status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("htmx feedback OOB: Location = %q, očakávame prázdne (žiadny 303)", loc)
	}
	body := rec.Body.String()
	// inline poďakovanie (main response, #feedback-form outerHTML)
	if !strings.Contains(body, "Thank you") {
		t.Errorf("htmx feedback OOB: chýba inline 'Thank you' (main response), telo=%s", body)
	}
	// OOB toast cieľ (htmx 2.0.11 out-of-band swap do #toast-stack)
	if !strings.Contains(body, `hx-swap-oob="beforeend:#toast-stack"`) {
		t.Errorf("htmx feedback OOB: chýba hx-swap-oob beforeend:#toast-stack, telo=%s", body)
	}
	// success toast variant
	if !strings.Contains(body, "toast-success") {
		t.Errorf("htmx feedback OOB: chýba toast-success (OOB toast), telo=%s", body)
	}
	// seam dostal rating (rovnaký režim ako 303 cesta)
	if len(fb.recordCalls) != 1 {
		t.Fatalf("htmx feedback OOB: recordCalls = %d, očakávam 1 (handler zavolal seam)", len(fb.recordCalls))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
