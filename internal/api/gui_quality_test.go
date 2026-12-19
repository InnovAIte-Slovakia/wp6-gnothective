// GUI quality end-to-end akceptačné testy (review finding S6: AK-2 trigger
// z UI, FS-4 posledná arbitráž + trigger).
//
// Overujeme spustiteľnú akceptanciu frozen-spec cez CELÝ server (full ServeHTTP
// router + session middleware + fake QualityArbitrationReadProvider/RunProvider),
// nie priamo na Server-metóde: render posledného behu (metriky, ID zoznamy,
// počet entries, actor/note), run status karta, nil-seam „-" (200, nie 500),
// žiadny uložený beh (ErrNotFound = úprimná absencia, nie chybová stránka),
// trigger 303 + seam dispatch (model/scope/actor), 409/503/400 banner, guard
// (viewer POST ⇒ 403, guest GET ⇒ 302 /login) a nil runner ⇒ 404 (route sa
// neregistruje). Sieť: session store in-memory (fake clock), žiadny live
// Keycloak/DB/LLM.
//
// Recyklované: guiCfgAdminServer (full montáž, gui_config_admin_test.go),
// guiMint/guiReq (gui_views_test.go), guiFeedbackReq (gui_feedback_gui_test.go),
// fakeQualityArbitrationRead/fakeQualityArbitrationRun/sampleQualityArbitrationInfo
// (quality_test.go).
package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// guiQualityServer — full montáž s voliteľnými quality seamami (nil argument =
// seam sa nenasadí, aby sa overila úprimná absencia / neregistrovaná POST route).
func guiQualityServer(t *testing.T, read QualityArbitrationReadProvider, run QualityArbitrationRunProvider) (*Server, *SessionStore) {
	t.Helper()
	opts := make([]ServerOption, 0, 2)
	if read != nil {
		opts = append(opts, WithQualityArbitrationRead(read))
	}
	if run != nil {
		opts = append(opts, WithQualityArbitrationRunner(run))
	}
	return guiCfgAdminServer(t, opts...)
}

// TestGUIQuality_EditorRendersLatestAndRunStatus — editor GET /quality: run
// status karta (beží/spustil/spustené/posledná chyba) + posledná arbitráž
// (metriky 4 desatinné, ID zoznamy, počet entries, actor/note) + trigger form.
func TestGUIQuality_EditorRendersLatestAndRunStatus(t *testing.T) {
	started := testT0
	read := &fakeQualityArbitrationRead{
		info: sampleQualityArbitrationInfo(),
		status: QualityArbitrationRunStatus{
			Running: true, StartedAt: &started, StartedBy: "e", LastError: "previous run failed",
		},
	}
	s, store := guiQualityServer(t, read, &fakeQualityArbitrationRun{})
	editor := guiMint(t, store, LevelEditor, "e")

	// UI-18: /quality je 302 /sprava#kvalita (sekcia konsolidovanej
	// Správy); obsahové asserty nezmenené, len sa čítajú na novom mieste.
	rec := guiSpravaFollow(t, s, "/quality", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quality (→ /sprava#kvalita) editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Quality",
		"Run state", "Run: running", "Started by e", "2026-09-09 07:00 UTC", "Last error: previous run failed",
		"Last arbitration", "<td>7</td>", qualityTestDigest(), "arbiter-x",
		"0.5000 / 0.2500 / 0.7500",
		"019a5f47-1d2e-7000-8000-000000000001", "019a5f47-1d2e-7000-8000-000000000002",
		"Entry count", "<td>2</td>", "subj-editor", "manual run",
		`action="/quality/arbitration/run"`, "Run arbitration",
		// Issue #314: EN labely sekcie kvality (SK „Digest korpusu"/„Rozsah" preč).
		`<th scope="row">Corpus digest</th>`, `<th scope="row">Scope</th>`, "<label>Scope",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("quality: telu chýba %q, telo=%s", want, body)
		}
	}
	// shell v1.2: /quality už NIE JE nav tab (práve 4 taby) —
	// stránka ostáva funkčná (tento GET = dôkaz), presmerovanie rieši UI-18.
	if strings.Contains(body, `data-testid="nav-kvalita"`) || strings.Contains(body, `<a class="tab" href="/quality"`) {
		t.Errorf("quality: /quality sa renderuje ako nav tab (shell v1.2 má práve 4 taby, issue #289)")
	}
}

// TestGUIQuality_ViewerSeesReadOnly — viewer vidí posledný beh (link aj dáta),
// ale žiadny trigger formulár; POST route je aj tak server-side guard (test nižšie).
func TestGUIQuality_ViewerSeesReadOnly(t *testing.T) {
	read := &fakeQualityArbitrationRead{info: sampleQualityArbitrationInfo()}
	s, store := guiQualityServer(t, read, &fakeQualityArbitrationRun{})
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiSpravaFollow(t, s, "/quality", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quality (→ /sprava#kvalita) viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "arbiter-x") {
		t.Errorf("viewer nevidí posledný beh (chýba arbiter-x), telo=%s", body)
	}
	if strings.Contains(body, `action="/quality/arbitration/run"`) {
		t.Errorf("viewer vidí trigger formulár (má byť len editor+), telo=%s", body)
	}
}

// TestGUIQuality_UnauthRedirectsToLogin — guest GET → 302 /login (GUI nemá
// Bearer 401, mirror guiGuard).
func TestGUIQuality_UnauthRedirectsToLogin(t *testing.T) {
	s, _ := guiQualityServer(t, &fakeQualityArbitrationRead{}, nil)
	rec := guiReq(t, s, http.MethodGet, "/quality", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /quality guest = %d, očakávame 302, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest Location = %q, očakávame /login", loc)
	}
}

// TestGUIQuality_NilSeamHonest — bez čítacieho seamu: 200 + úprimná absencia,
// žiadna run status karta ani tabuľka (D3; nikdy 500 za chýbajúce dáta).
func TestGUIQuality_NilSeamHonest(t *testing.T) {
	s, store := guiQualityServer(t, nil, nil)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/quality", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quality (→ /sprava#kvalita, nil seam) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Quality data unavailable (-).") {
		t.Errorf("nil seam: chýba úprimná absencia, telo=%s", body)
	}
	if strings.Contains(body, "Run state") || strings.Contains(body, "Last arbitration") {
		t.Errorf("nil seam: dáta sa nemajú renderovať, telo=%s", body)
	}
}

// TestGUIQuality_NoStoredRunHonest — seam nasadený, ale žiadny uložený beh
// (ErrNotFound): 200 + explicitný „žiadny beh" text, žiadny chybový banner.
func TestGUIQuality_NoStoredRunHonest(t *testing.T) {
	read := &fakeQualityArbitrationRead{err: ErrQualityArbitrationNotFound}
	s, store := guiQualityServer(t, read, nil)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/quality", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quality (→ /sprava#kvalita, no run) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "No stored arbitration run.") {
		t.Errorf("no run: chýba explicitný text, telo=%s", body)
	}
	if strings.Contains(body, "Action failed") {
		t.Errorf("no run: nemá byť chybový banner, telo=%s", body)
	}
	if !strings.Contains(body, "Run state") {
		t.Errorf("no run: run status karta má ostať (seam je nasadený), telo=%s", body)
	}
}

// TestGUIQuality_ReadErrorBanner — iná čítacia chyba: 200 s bannerom (degradované,
// nie 500 — čítací pohľad).
func TestGUIQuality_ReadErrorBanner(t *testing.T) {
	read := &fakeQualityArbitrationRead{err: errors.New("db down")}
	s, store := guiQualityServer(t, read, nil)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiSpravaFollow(t, s, "/quality", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quality (→ /sprava#kvalita, read error) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Quality data could not be read; try again later.") {
		t.Errorf("read error: chýba banner, telo=%s", rec.Body.String())
	}
}

// TestGUIQuality_Trigger303 — editor POST trigger: 303 späť na /quality a seam
// dostal orezaný model, scope a actor zo session identity (audit stopa AK-4).
func TestGUIQuality_Trigger303(t *testing.T) {
	run := &fakeQualityArbitrationRun{}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run",
		guiCfgAdminForm(map[string]string{"model": "  arbiter-y ", "scope": qualityArbitrationScopeAll}),
		editor, "http://localhost/quality")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor trigger = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/quality" {
		t.Errorf("Location = %q, očakávame /quality", loc)
	}
	if run.calls != 1 {
		t.Fatalf("seam StartRun = %d, očakávame 1", run.calls)
	}
	if run.got.Model != "arbiter-y" || run.got.Scope != qualityArbitrationScopeAll {
		t.Errorf("StartRun vstup = %+v, očakávame model=arbiter-y scope=all", run.got)
	}
	if run.got.Actor != "e" {
		t.Errorf("actor = %q, očakávame session subject \"e\"", run.got.Actor)
	}
}

// TestGUIQuality_AlreadyRunning409 — single-flight: 409 + banner (druhý beh by
// prepísal meranie).
func TestGUIQuality_AlreadyRunning409(t *testing.T) {
	run := &fakeQualityArbitrationRun{err: ErrQualityArbitrationRunning}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run", guiCfgAdminForm(map[string]string{}),
		editor, "http://localhost/quality")
	if rec.Code != http.StatusConflict {
		t.Fatalf("already running = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "already running") {
		t.Errorf("409 banner nemá dôvod, telo=%s", rec.Body.String())
	}
}

// TestGUIQuality_CorpusUnavailable503 — nedostupný korpus: 503 + banner
// (GNOT_QUALITY_CORPUS_DIR).
func TestGUIQuality_CorpusUnavailable503(t *testing.T) {
	run := &fakeQualityArbitrationRun{err: ErrQualityArbitrationCorpusUnavailable}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run", guiCfgAdminForm(map[string]string{}),
		editor, "http://localhost/quality")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("corpus unavailable = %d, očakávame 503, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Corpus is unavailable") {
		t.Errorf("503 banner nemá dôvod, telo=%s", rec.Body.String())
	}
}

// TestGUIQuality_InvalidScope400 — scope mimo domény: 400 banner, seam sa
// nevolá (bound zrkadlí API validáciu).
func TestGUIQuality_InvalidScope400(t *testing.T) {
	run := &fakeQualityArbitrationRun{}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run",
		guiCfgAdminForm(map[string]string{"scope": "bogus"}), editor, "http://localhost/quality")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("neplatný scope = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "bogus") || !strings.Contains(rec.Body.String(), "is not one of proven, all") {
		t.Errorf("400 banner nemá text o scope, telo=%s", rec.Body.String())
	}
	if run.calls != 0 {
		t.Errorf("seam sa volal pri neplatnom scope (calls=%d)", run.calls)
	}
}

// TestGUIQuality_ModelTooLong400 — model > qualityArbitrationModelMax: 400
// banner, seam sa nevolá (bound zrkadlí API).
func TestGUIQuality_ModelTooLong400(t *testing.T) {
	run := &fakeQualityArbitrationRun{}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run",
		guiCfgAdminForm(map[string]string{"model": strings.Repeat("m", qualityArbitrationModelMax+1)}),
		editor, "http://localhost/quality")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("model > max = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "model is 201 characters") {
		t.Errorf("400 banner nemá bound text, telo=%s", rec.Body.String())
	}
	if run.calls != 0 {
		t.Errorf("seam sa volal pri neplatnom modeli (calls=%d)", run.calls)
	}
}

// TestGUIQuality_ViewerPostForbidden — viewer POST: 403 required_role editor,
// seam sa nevolá (server-side guard, GUI nie je bezpečnostná hranica).
func TestGUIQuality_ViewerPostForbidden(t *testing.T) {
	run := &fakeQualityArbitrationRun{}
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, run)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run", guiCfgAdminForm(map[string]string{}),
		viewer, "http://localhost/quality")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer trigger = %d, očakávame 403, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("403 required_role = %v, očakávame \"editor\"", got)
	}
	if run.calls != 0 {
		t.Errorf("viewer POST prešiel do seamu (calls=%d)", run.calls)
	}
}

// TestGUIQuality_NilRunnerNotFound — bez run seamu sa POST route NEREGISTRUJE
// (404, seam-kultúra server.go) — GUI nesľubuje akciu, ktorú adaptér nemá.
func TestGUIQuality_NilRunnerNotFound(t *testing.T) {
	s, store := guiQualityServer(t, &fakeQualityArbitrationRead{}, nil)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, "/quality/arbitration/run", guiCfgAdminForm(map[string]string{}),
		editor, "http://localhost/quality")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("trigger bez seamu = %d, očakávame 404, telo=%s", rec.Code, rec.Body.String())
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
