// GUI mutujúce akcie — unit testy (requirement S2 zo 4).
//
// Overujeme spustiteľnú akceptanciu frozen-spec S4 pre GUI akcie (investigate +
// acknowledge): (1) guard matica na route (editor → priechod, viewer → 403
// required_role, guest bez session → 302 /login — mirror guiGuard); (2) error
// mapping guiTriggerBanner/guiAckBanner zrkadlí API handly (404/409/422/429/500
// + úprimný banner text + Retry-After); (3) sanitizácia refereru (same-host
// relatívne cesty, open-redirect ochrana) a voľba list-vs-detail; (4) úspech →
// 303 redirect späť na sanitizovaný referer; (5) render-gating: viewer stránka
// neobsahuje action formulár ({{ if ge .Level 2 }}). Plná e2e s fake seamami +
// UC-08/09/11 = S3; tu len minimálne unit testy guard/mapping/redirect. Sieť:
// session store in-memory (fake clock), fake InvestigationActions/ProblemAckControl,
// čisté httptest (frozen-spec MUST NOT live Keycloak/DB).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// newGUIActionsServer — montáž GUI (store + flow + renderer) + nasadené akčné
// seamy (investigationActions + problemAckCtl) aby sa zaregistrovali POST route
// (seam-gating, routesGUI). Vracia faky na nastavenie výsledku seamu.
func newGUIActionsServer(t *testing.T) (*Server, *SessionStore, *fakeInvestigationActions, *fakeProblemAckControl) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	fa := &fakeInvestigationActions{}
	fac := newFakeProblemAckControl()
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		WithInvestigationActions(fa),
		WithProblemAckControl(fac))
	return s, store, fa, fac
}

// guiActionReq — POST request s editor/session cookie + referer (na rozdiel od
// guiReq umožňuje nastaviť Referer a Host pre sanitizáciu spätného redirectu).
func guiActionReq(t *testing.T, s *Server, method, path, cookie, referer, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if host != "" {
		req.Host = host
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// --- (1) guard matica na route: editor priechod, viewer 403, guest 302 -------

func TestGUIActions_RoleGuardMatrix(t *testing.T) {
	s, store, _, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	viewer := guiMint(t, store, LevelViewer, "v")
	path := "/problems/" + guiTestInvestigationID + "/investigate"

	// editor → priechod k handleru (fake seam vráti outcome → 303 redirect).
	recE := guiActionReq(t, s, http.MethodPost, path, editor,
		"http://localhost"+path, "localhost")
	if recE.Code != http.StatusSeeOther {
		t.Fatalf("editor investigate = %d, očakávame 303 (priechod+redirect), telo=%s",
			recE.Code, recE.Body.String())
	}

	// viewer → 403 problem+json required_role (guard: viewer < editor).
	recV := guiActionReq(t, s, http.MethodPost, path, viewer, "", "")
	if recV.Code != http.StatusForbidden {
		t.Fatalf("viewer investigate = %d, očakávame 403 (below-role), telo=%s",
			recV.Code, recV.Body.String())
	}
	if ct := recV.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("viewer 403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, recV)["required_role"]; got != "editor" {
		t.Errorf("viewer 403 required_role = %v, očakávame \"editor\"", got)
	}

	// guest bez session → 302 /login (GUI nemá Bearer 401).
	recG := guiActionReq(t, s, http.MethodPost, path, "", "", "")
	if recG.Code != http.StatusFound {
		t.Fatalf("guest investigate = %d, očakávame 302 /login (unauth), telo=%s",
			recG.Code, recG.Body.String())
	}
	if loc := recG.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}
}

// acknowledge guard too (shared guiActionGuard, druhý seam).
func TestGUIActions_AcknowledgeGuardViewer403(t *testing.T) {
	s, store, _, _ := newGUIActionsServer(t)
	viewer := guiMint(t, store, LevelViewer, "v")
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	recV := guiActionReq(t, s, http.MethodPost, path, viewer, "", "")
	if recV.Code != http.StatusForbidden {
		t.Fatalf("viewer acknowledge = %d, očakávame 403 (below-role)", recV.Code)
	}
}

// --- (2) investigate: úspech 303 + id v seamu; anti-redundancy 429 + banner ---

func TestGUIProblemInvestigate_EditorSuccess303(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerOutcome = TriggerOutcome{
		InvestigationID: "019a5f47-1d2e-7000-8000-000000000009", State: "queued", Started: true}

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems", "localhost")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, očakávame 303 (úspech), telo=%s", rec.Code, rec.Body.String())
	}
	// referer = list (/problems) → redirect späť na list.
	if loc := rec.Header().Get("Location"); loc != "/problems" {
		t.Errorf("Location = %q, očakávame /problems (referer-list)", loc)
	}
	// handler posunul problémové ID do seamu.
	if len(fa.triggerCalls) != 1 || fa.triggerCalls[0] != guiTestInvestigationID {
		t.Errorf("triggerCalls = %v, očakávame [%q] (id pushnuté do seamu)", fa.triggerCalls, guiTestInvestigationID)
	}
}

func TestGUIProblemInvestigate_AntiRedundancy429Banner(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerErr = NewTriggerAntiRedundancy(guiTestInvestigationID, 30*time.Second)

	// referer = detail stránka (/problems/{id}), nie POST endpoint.
	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems/"+guiTestInvestigationID, "localhost")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, očakávame 429 (anti-redundancy), telo=%s", rec.Code, rec.Body.String())
	}
	// Retry-After zrkadlený (30 s).
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, očakávame \"30\"", got)
	}
	// úprimný banner text (detail stránka sa renderuje, referer = detail).
	body := rec.Body.String()
	if !strings.Contains(body, "already running") {
		t.Errorf("429 render: telu chýba banner text \"already running\" (telu=%s)", body)
	}
	if !strings.Contains(body, "Problem detail") {
		t.Errorf("429 render: očakávame problem_detail stránku späť (referer = detail)")
	}
}

func TestGUIProblemInvestigate_ProblemNotFound404(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/investigate"
	fa.triggerErr = NewTriggerProblemNotFound()

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems/"+guiTestInvestigationID, "localhost")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávame 404 (problem not found), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "No problem with id") {
		t.Errorf("404 render: telu chýba banner \"No problem with id\"")
	}
}

// --- (3) acknowledge: ttl default 24 pushnutý do seamu; ttl 200 → 422 hint;
//     malformed ttl → 400; success 303 --------------------------------------

func TestGUIProblemAcknowledge_EditorSuccessDefaultTTL(t *testing.T) {
	s, store, _, fac := newGUIActionsServer(t)
	editor := guiMint(t, store, LevelEditor, "e")
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	// ttl_hours prázdne → defaulta 24 (fake ctl.defaultTTL = 24).
	form := "note=observed+restart"
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Host = "localhost"
	req.Header.Set("Referer", "http://localhost/problems/"+guiTestInvestigationID)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: editor})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, očakávame 303 (ack úspech), telo=%s", rec.Code, rec.Body.String())
	}
	// úspech → 303 späť na referer (detail stránka /problems/{id}, nie POST endpoint).
	if loc := rec.Header().Get("Location"); loc != "/problems/"+guiTestInvestigationID {
		t.Errorf("Location = %q, očakávame /problems/%s (referer = detail stránka)", loc, guiTestInvestigationID)
	}
	// seam dostal ttl 24 (defaulta) + kind "problem" (prázdny normalizovaný).
	if fac.lastAck.TTLHours != 24 {
		t.Errorf("seam ttl = %d, očakávame 24 (defaulta z prázdneho ttl_hours)", fac.lastAck.TTLHours)
	}
	if fac.lastAck.Kind != ackKindProblem {
		t.Errorf("seam kind = %q, očakávame %q (prázdny → normalizovaný)", fac.lastAck.Kind, ackKindProblem)
	}
}

func TestGUIProblemAcknowledge_TTLTooLong422Hint(t *testing.T) {
	s, _, _, _ := newGUIActionsServer(t)
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	// ttl_hours = 200 > max 168 → 422 s hintom na maximum.
	form := "ttl_hours=200"
	rec := formAction(t, s, path, form, "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávame 422 (ttl too long), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "168") {
		t.Errorf("422 render: telu chýba hint \"168\" (maximum), telo=%s", rec.Body.String())
	}
}

func TestGUIProblemAcknowledge_MalformedTTL400(t *testing.T) {
	s, _, _, _ := newGUIActionsServer(t)
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	rec := formAction(t, s, path, "ttl_hours=abc", "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávame 400 (malformed ttl), telo=%s", rec.Code, rec.Body.String())
	}
}

func TestGUIProblemAcknowledge_ConflictMuted409(t *testing.T) {
	s, _, _, fac := newGUIActionsServer(t)
	path := "/problems/" + guiTestInvestigationID + "/acknowledge"
	fac.forcedAckErr = NewAckConflict()
	rec := formAction(t, s, path, "ttl_hours=24", "http://localhost/problems/"+guiTestInvestigationID)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávame 409 (muted conflict), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "muted") {
		t.Errorf("409 render: telu chýba banner \"muted\"")
	}
}

// --- (4) redirect sanitizácia (open-redirect ochrana) -----------------------

func TestGUISanitizeReferer(t *testing.T) {
	newReq := func(ref, host string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/problems/x/investigate", nil)
		if host != "" {
			r.Host = host
		}
		if ref != "" {
			r.Header.Set("Referer", ref)
		}
		return r
	}
	cases := []struct {
		name string
		ref  string
		host string
		want string
	}{
		{"prázdny referer", "", "localhost", ""},
		{"same-host absolútna", "http://localhost/problems", "localhost", "/problems"},
		{"same-host detail s query", "http://localhost/problems/abc?state=active", "localhost", "/problems/abc?state=active"},
		{"cudzí host → open-redirect", "http://evil.example.com/problems", "localhost", ""},
		{"nehttp schéma → javascript:", "javascript:alert(1)", "localhost", ""},
		{"absurd → defaulta", "not a url at all %%", "localhost", ""},
	}
	for _, c := range cases {
		got := guiSanitizeReferer(newReq(c.ref, c.host))
		if got != c.want {
			t.Errorf("[%s] guiSanitizeReferer(%q) = %q, očakávame %q", c.name, c.ref, got, c.want)
		}
	}
}

func TestGUIActionIsDetailPath(t *testing.T) {
	newReq := func(ref, host string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/problems/x/investigate", nil)
		if host != "" {
			r.Host = host
		}
		if ref != "" {
			r.Header.Set("Referer", ref)
		}
		return r
	}
	if !guiActionIsDetailPath(newReq("http://localhost/problems/"+guiTestInvestigationID, "localhost")) {
		t.Errorf("detail referer → očakávame IsDetailPath = true")
	}
	if guiActionIsDetailPath(newReq("http://localhost/problems", "localhost")) {
		t.Errorf("list referer → očakávame IsDetailPath = false")
	}
	if guiActionIsDetailPath(newReq("", "")) {
		t.Errorf("prázdny referer → očakávame IsDetailPath = false (defaulta = list)")
	}
}

// --- (5) render-gating: viewer stránka neobsahuje action formulár -----------

// TestGUIActions_ViewerRenderGating — viewer GET detail: stránka neobsahuje
// action formulár ({{ if ge .Level 2 }}), lebo routes by aj tak 403 (C4: render
// gating + server guard). Overenie že editor+ prvky sa pod viewerom nerenderujú.
// (Bez čítacieho seamu s.problems=nil → detail 404 HTML; použijeme editor na
// overenie že formulár sa VÔBEC vykreslí a viewer že ho NEmá — cez render priamo.)
func TestGUIActions_RenderGatingViewerVsEditor(t *testing.T) {
	r := newViewRenderer()
	id := guiTestInvestigationID
	detail := guiProblemDetailData{Problem: &ProblemRow{ID: id, Fingerprint: "fp=x"}}

	// editor render → action formulár prítomný.
	recE := httptest.NewRecorder()
	r.renderStatus(recE, "problem_detail", http.StatusOK,
		guiViewData{Level: int(LevelEditor), Role: "editor", Payload: detail})
	if !strings.Contains(recE.Body.String(), "/problems/"+id+"/investigate") {
		t.Errorf("editor detail: chýba investigate action formulár (render-gating zlyhal)")
	}

	// viewer render → action formulár NIE (UX gate, server renderuje len rolu).
	recV := httptest.NewRecorder()
	r.renderStatus(recV, "problem_detail", http.StatusOK,
		guiViewData{Level: int(LevelViewer), Role: "viewer", Payload: detail})
	if strings.Contains(recV.Body.String(), "/problems/"+id+"/investigate") {
		t.Errorf("viewer detail: action formulár sa NEMÁ renderovať pod viewerom")
	}
}

// --- helperY ---------------------------------------------------------------

// formAction — POST application/x-www-form-urlencoded s editor session + referer.
func formAction(t *testing.T, s *Server, path string, form, referer string) *httptest.ResponseRecorder {
	t.Helper()
	cookie := guiMint(t, s.guiSessionStore, LevelEditor, "e")
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Host = "localhost"
	req.Header.Set("Referer", referer)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
