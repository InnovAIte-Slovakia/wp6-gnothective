// GUI feedback form — akceptačné unit testy (requirement, GitLab #50, S4/5, D2b).
//
// Overujeme spustiteľnú akceptanciu frozen-spec D2b pre GUI feedback form na
// detail stránke investigácie: (1) unauth ⇒ 302 /login; (2) viewer ⇒ 403
// required_role=editor (guiActionGuard); (3) editor happy ⇒ 303 späť na
// sanitizovaný referer + seam dostal ID + subject + rating; (4) seam NotFound ⇒
// 404 banner + re-render detailu; (5) seam NotClosed ⇒ 409 banner; (6) neplatný
// rating ⇒ 422, seam NEvolaný; (7) nil feedback seam ⇒ route NEREGISTRUJÚ ⇒ 404;
// (8) sanitizácia refereru (evil host ⇒ fallback k známemu {id}, nie neexistujúci
// zoznam). Rovnaký režim ako gui_actions_test.go: api nesmie importovať
// core/store, fake InvestigationFeedbackStore seam (api-lokálna FeedbackError),
// session store in-memory (fake clock), čistý httptest (frozen-spec MUST NOT live
// Keycloak/DB).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Lit konštanty (sonar go:S1192 — duplicitné literály): mechanické URL/form/
// stavové reťazce recyklované vo viacerých testoch, nie domainové hodnoty.
// Pomocné funkcie skladajú cestu/referer pre dané {id}; header konštanta podľa
// konvencie balíka (auth.go: authorizationHeader).
const (
	guiInvPath            = "/investigations/"
	guiFeedbackSuffix     = "/feedback"
	guiRefererBase        = "http://localhost/investigations/"
	guiRatingConfirmed    = "rating=confirmed"
	guiStateReported      = "reported"
	guiStateClosed        = "closed"
	guiStateInvestigating = "investigating"
	guiLocationHeader     = "Location"
)

// guiFeedbackURL — POST /investigations/{id}/feedback (requirement #50).
func guiFeedbackURL(id string) string { return guiInvPath + id + guiFeedbackSuffix }

// guiDetailURL — GET /investigations/{id}.
func guiDetailURL(id string) string { return guiInvPath + id }

// guiDetailReferer — same-host referer na detail stránku.
func guiDetailReferer(id string) string { return guiRefererBase + id }

// newGUIFeedbackServer — montáž GUI (store+flow+renderer) + čítací seam
// investigácií + feedback seam. Feedback seam sa montuje CEZ WithInvestigationFeedbackStore
// v NewServer (nie priradením po ňom): routesGUI gateuje POST route na prítomnosť
// seamu, takže route sa zaregistruje len keď je seam nasadený už pri registrácii
// (seam-gating, rovnaký dôvod ako newGUIActionsServer + WithInvestigationActions).
// Čítací seam investigácií sa priraďuje dodatočne (GET /investigations/{id} NIE je
// gateovaný na seam, mirror newGUIInvestigationServer). Vracia faky na nastavenie
// výsledku seamu.
func newGUIFeedbackServer(t *testing.T, inv InvestigationReadProvider, fb *fakeInvestigationFeedbackStore) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		WithInvestigationFeedbackStore(fb))
	s.investigations = inv
	return s, store
}

// guiFeedbackReq — POST application/x-www-form-urlencoded s session cookie +
// referer (mirror gui_actions_test.formAction, ale pre ľubovoľnú rolu cookie).
func guiFeedbackReq(t *testing.T, s *Server, path, form, cookie, referer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Host = "localhost"
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// feedbackTerminalInv — čítací seam s jednou terminálnou investigáciou (handler
// overí terminál cez GetInvestigation; stateTerminal = {reported, failed, canceled}).
func feedbackTerminalInv(id, state string) *fakeInvDetail {
	return &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, state),
	}}
}

// --- (1) unauth ⇒ 302 /login -------------------------------------------------

func TestGUIInvestigationFeedback_UnauthRedirects(t *testing.T) {
	id := guiTestInvestigationID
	s, _ := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), &fakeInvestigationFeedbackStore{})
	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, očakávame 302 /login (unauth), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get(guiLocationHeader); loc != "/login" {
		t.Errorf("Location = %q, očakávame /login", loc)
	}
}

// --- (2) viewer ⇒ 403 required_role=editor -----------------------------------

func TestGUIInvestigationFeedback_Viewer403(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), &fakeInvestigationFeedbackStore{})
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, viewer,
		guiDetailReferer(id))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, očakávame 403 (below-role), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("viewer 403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("viewer 403 required_role = %v, očakávame \"editor\"", got)
	}
}

// --- (3) editor happy ⇒ 303 + seam dostal hodnoty ----------------------------

func TestGUIInvestigationFeedback_EditorSuccess303(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")
	referer := "http://localhost/investigations/" + id

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id),
		"rating=incorrect&corrected_root_cause=H2+je+pravda&note=INC-42", editor, referer)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, očakávame 303 (úspech), telo=%s", rec.Code, rec.Body.String())
	}
	// úspech → 303 späť na sanitizovaný referer (detail stránka, nie POST endpoint).
	if loc := rec.Header().Get(guiLocationHeader); loc != guiDetailURL(id) {
		t.Errorf("Location = %q, očakávame %q (referer = detail stránka)", loc, guiDetailURL(id))
	}
	// handler posunul ID + subject (editor) + rating + korekciu + poznámku do seamu.
	if len(fb.recordCalls) != 1 {
		t.Fatalf("recordCalls = %d, očakávam 1 (handler zavolal seam)", len(fb.recordCalls))
	}
	c := fb.recordCalls[0]
	if c.investigationID != id {
		t.Errorf("investigationID = %q, očakávam %q", c.investigationID, id)
	}
	if c.subject != "e" {
		t.Errorf("subject = %q, očakávam \"e\" (editor session subject)", c.subject)
	}
	if c.rating != "incorrect" {
		t.Errorf("rating = %q, očakávam incorrect", c.rating)
	}
	if c.correctedRootCause != "H2 je pravda" {
		t.Errorf("correctedRootCause = %q, očakávam \"H2 je pravda\" (url-decoded form)", c.correctedRootCause)
	}
	if c.note != "INC-42" {
		t.Errorf("note = %q, očakávam INC-42", c.note)
	}
	// evidence v1 formulár nezbiera → seam dostane nil (úprimné, nefabrikované).
	if c.evidence != nil {
		t.Errorf("evidence = %v, očakávam nil (formulár evidence v v1 nezbiera)", c.evidence)
	}
}

// --- (4) seam NotFound ⇒ 404 banner + re-render detailu ----------------------

func TestGUIInvestigationFeedback_SeamNotFound404Banner(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{forcedErr: NewFeedbackNotFound()}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávame 404 (seam NotFound), telo=%s", rec.Code, rec.Body.String())
	}
	// úprimný banner text + re-render detail stránky (nie problem+json, GUI je HTML-first).
	body := rec.Body.String()
	if !strings.Contains(body, "No investigation with id") {
		t.Errorf("404 render: telu chýba banner \"No investigation with id\" (telu=%s)", body)
	}
	if !strings.Contains(body, "Investigation detail") {
		t.Errorf("404 render: očakávame investigation detail stránku späť (referer = detail)")
	}
	// detail sa re-renderoval s ActionErr bannerom.
	if !strings.Contains(body, "Action failed") {
		t.Errorf("404 render: chýba ActionErr banner \"Action failed\"")
	}
}

// --- (5) seam NotClosed ⇒ 409 banner (obrana race medzi checkom a zápisom) -----

func TestGUIInvestigationFeedback_SeamNotClosed409Banner(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{forcedErr: NewFeedbackNotClosed("investigating")}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávame 409 (seam NotClosed), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "still running") {
		t.Errorf("409 render: telu chýba banner \"still running\" (telu=%s)", rec.Body.String())
	}
}

// --- (6) neplatný rating ⇒ 422, seam NEvolaný --------------------------------

func TestGUIInvestigationFeedback_InvalidRating422(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), "rating=awesome", editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávame 422 (rating mimo enumu), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "confirmed, incorrect, partial") {
		t.Errorf("422 render: telu chýba enum hint (telu=%s)", rec.Body.String())
	}
	// seam sa NEmal zavolať (rating zlyhal ešte pred ním).
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (neplatný rating sa neodovzdá seamu)", len(fb.recordCalls))
	}
}

// Chýbajúci rating (len note) ⇒ 422 (rating required).
func TestGUIInvestigationFeedback_MissingRating422(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), "note=bez ratingu", editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávame 422 (rating required), telo=%s", rec.Code, rec.Body.String())
	}
}

// --- done-gate (DEC-1, nález 3): closed prijatý, running zamietnutý -

// closed je GUI-done (guiInvestigationDone = stateTerminal||closed): editorov
// feedback sa prijme → 303, seam dostane hodnoty (rovnaký režim ako reported).
func TestGUIInvestigationFeedback_ClosedAccepted303(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateClosed), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("closed feedback: status = %d, očakávame 303 (done prijatý), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get(guiLocationHeader); loc != guiDetailURL(id) {
		t.Errorf("closed feedback: Location = %q, očakávame %q", loc, guiDetailURL(id))
	}
	if len(fb.recordCalls) != 1 {
		t.Fatalf("closed feedback: recordCalls = %d, očakávam 1 (done prešiel done-gate)", len(fb.recordCalls))
	}
}

// --- htmx inline flow (S7, §5.4): HX-Request ⇒ 200 „Ďakujeme" fragment -

// htmx request (HX-Request: true) na done (closed) investigácii → úspech = 200
// inline „Ďakujeme" fragment (nie 303 redirect, žiadny Location header). Cieľ
// hx-swap (#feedback-form outerHTML). seam dostane hodnoty (rovnaký režim ako
// 303 cesta). Overené priamo na httptest (guiFeedbackReq HX-Request nevie podať).
func TestGUIInvestigationFeedback_HTMXSuccess200Fragment(t *testing.T) {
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

	// htmx úspech → 200 inline fragment (nie 303 redirect).
	if rec.Code != http.StatusOK {
		t.Fatalf("htmx feedback: status = %d, očakávame 200 (inline fragment), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get(guiLocationHeader); loc != "" {
		t.Errorf("htmx feedback: Location = %q, očakávame prázdne (žiadny 303 redirect)", loc)
	}
	// fragment nesie inline „Ďakujeme" stav (server-side, bez redirectu).
	if !strings.Contains(rec.Body.String(), "Thank you") {
		t.Errorf("htmx feedback: telu chýba inline 'Thank you' fragment (telu=%s)", rec.Body.String())
	}
	// seam dostal ID + subject + rating (rovnaký režim ako 303 cesta).
	if len(fb.recordCalls) != 1 {
		t.Fatalf("htmx feedback: recordCalls = %d, očakávam 1 (handler zavolal seam)", len(fb.recordCalls))
	}
	if c := fb.recordCalls[0]; c.rating != "confirmed" {
		t.Errorf("htmx feedback: rating = %q, očakávam confirmed", c.rating)
	}
}

// running (investigating, nie done) ⇒ done-gate zamietne 409 „still running"
// BEZ volania seamu (recordCalls = 0) — zatvára medzeru, kde GUI prijímalo
// feedback aj na bežiacej investigácii (adapter+store terminál nekontrolujú).
func TestGUIInvestigationFeedback_RunningRejected409(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateInvestigating), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("running feedback: status = %d, očakávame 409 (done-gate, running), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "still running") {
		t.Errorf("running feedback: telu chýba banner \"still running\" (telu=%s)", rec.Body.String())
	}
	if len(fb.recordCalls) != 0 {
		t.Errorf("running feedback: recordCalls = %d, očakávam 0 (running sa seamu NEdodá)", len(fb.recordCalls))
	}
}

// Done-gate (DEC-1): handler MERIA done (guiInvestigationDone = stateTerminal||closed)
// — running vracia 409 (TestGUIInvestigationFeedback_RunningRejected409Banner). Pre
// done (reported|failed|canceled|closed) deleguje na seam: ten vráti NotClosed ⇒ 409
// (TestGUIInvestigationFeedback_SeamNotClosed409Banner, race-obrana) alebo NotFound ⇒
// 404. Handler je inak úprimne tenký: rating validácia → seam → mapovanie chyby.

// --- (7) nil feedback seam ⇒ route NEREGISTRUJÚ ⇒ 404 ------------------------

func TestGUIInvestigationFeedback_RouteAbsentWithoutSeam(t *testing.T) {
	id := guiTestInvestigationID
	// newGUITestServer má defaultne investigations seam, ale ŽIADNY feedback seam →
	// route sa neregistrí (seam-gating, routesGUI).
	s, store := newGUITestServer(t)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("feedback route = %d, očakávam 404 (route nezaregistrovaná bez seamu)", rec.Code)
	}
}

// --- (8) sanitizácia refereru: evil host ⇒ fallback k známemu {id} -----------

func TestGUIInvestigationFeedback_RefererSanitization(t *testing.T) {
	id := guiTestInvestigationID
	fb := &fakeInvestigationFeedbackStore{}
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), fb)
	editor := guiMint(t, store, LevelEditor, "e")

	// evil cudzí host → open-redirect ochrana: fallback k známemu {id} z route,
	// NIE cudzia URL a NIE neexistujúci zoznam /investigations.
	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		"http://evil.example.com/investigations/other")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, očakávame 303 (úspech)", rec.Code)
	}
	if loc := rec.Header().Get(guiLocationHeader); loc != guiDetailURL(id) {
		t.Errorf("evil referer: Location = %q, očakávame fallback %q", loc, guiDetailURL(id))
	}

	// same-host detail → späť na tú istú detail stránku (s query).
	rec2 := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor,
		guiDetailReferer(id)+"?x=1")
	if loc := rec2.Header().Get(guiLocationHeader); loc != guiDetailURL(id)+"?x=1" {
		t.Errorf("same-host referer: Location = %q, očakávame %q", loc, guiDetailURL(id)+"?x=1")
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#125 nález 3 S1/8 (DEC-1): done-gate testy — TestGUIInvestigationFeedback_ClosedAccepted303 (closed=done ⇒ 303, seam dostal rating), TestGUIInvestigationFeedback_RunningRejected409 (investigating ⇒ 409 „still running", recordCalls=0, seam NEvolaný); guiStateClosed/guiStateInvestigating lit konštanty; aktualizovaný komentár k terminál/delegovanie na seam)
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D8/S7 (MR-2 stacked, branch feat/128-gui-p2-screens): htmx inline flow test — TestGUIInvestigationFeedback_HTMXSuccess200Fragment (HX-Request: true na closed ⇒ 200 inline „Ďakujeme" fragment, žiadny Location 303, seam dostal rating); priama httptest konštrukcia s HX-Request hlavičkou, TestGUIInvestigationFeedback_ClosedAccepted303 ponechaný ako ne-htmx 303 fallback)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
