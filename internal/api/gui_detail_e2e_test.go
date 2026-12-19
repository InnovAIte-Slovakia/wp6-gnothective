// GUI detail end-to-end akceptačné testy (requirement S5 zo 5).
//
// Overujeme spustiteľnú akceptanciu frozen-spec UC-04 + UC-07 cez CELÝ server
// (full ServeHTTP router + session middleware + všetky čítacie/akčné/seam seamy),
// nie priamo na Server-metóde/handler (na rozdiel od gui_investigation_test.go,
// gui_stream_test.go, gui_feedback_gui_test.go). Montáž = guiE2EServer (requirement
// gui_e2e_test.go) ROZŠÍRENÁ o stream seam (WithStreamEventSource) + feedback seam
// (WithInvestigationFeedbackStore), aby sa zaregistrovali
// /investigations/{id}/stream AJ POST /investigations/{id}/feedback. Sieť: session
// store in-memory (fake clock), fakeStreamSource/fakeInvDetail/fakeInvestigationFeedbackStore,
// žiadny live Keycloak/DB (frozen-spec MUST NOT).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// guiE2EInvPath — base cesta detailu investigácie (sonar go:S1192: "/investigations/"
// ×6). Pomocné funkcie skladajú detail/stream/feedback URL pre dané {id}.
const guiE2EInvPath = "/investigations/"

// guiE2EDetailURL — GET /investigations/{id}.
func guiE2EDetailURL(id string) string { return guiE2EInvPath + id }

// guiE2EStreamURL — GET /investigations/{id}/stream.
func guiE2EStreamURL(id string) string { return guiE2EInvPath + id + "/stream" }

// guiE2EFeedbackURL — POST /investigations/{id}/feedback.
func guiE2EFeedbackURL(id string) string { return guiE2EInvPath + id + "/feedback" }

// guiDetailE2EServer — full montáž pre detail e2e (UC-04/UC-07): to isté čo
// guiE2EServer (full router + session + 5 čítacích seamov + akčné seamy) plus
// stream seam (WithStreamEventSource) + feedback seam (WithInvestigationFeedbackStore).
// Čítací seam investigácií dodaný callerom (ne-terminál pre UC-04 live pane,
// terminál pre UC-07 feedback). Intervaly stlačené na milisekundy (live-tail bez
// čakania, mirror newGUIStreamServer), takže runStream short-circuitne po replay.
func guiDetailE2EServer(t *testing.T, inv InvestigationReadProvider, src StreamEventSource, fb *fakeInvestigationFeedbackStore) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	fa := &fakeInvestigationActions{}
	fac := newFakeProblemAckControl()
	opts := []ServerOption{
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(inv),
		WithStatsReader(f.st),
		WithInvestigationActions(fa),
		WithProblemAckControl(fac),
		WithStreamEventSource(src),
		WithInvestigationFeedbackStore(fb),
	}
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	s.streamPollInterval = 5 * time.Millisecond
	s.streamHeartbeatInterval = 10 * time.Millisecond
	s.streamMaxDuration = 60 * time.Millisecond
	return s, store
}

// ---- UC-04: live priebeh viditeľný (SSE live log) ---------------------------

// UC-04: viewer session na detail s ne-terminálnou investigáciou + s.stream fake
// ⇒ GET detail 200 nesie sse-connect URL (Live pane, server-side derivované Live
// = s.stream != nil && !terminal) A GET /investigations/{id}/stream = text/event-stream
// s replay frames (requirement mapper tvary: id + event:phase). Session identita = UC-04
// "viewer+ token" arm (U4, žiadny jednorazový lístok). Overenie cez full router.
func TestGUIE2E_UC04_ViewerDetailSSELiveProgress(t *testing.T) {
	id := guiTestInvestigationID
	inv := &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, "investigating"), // ne-terminál → Live=true
	}}
	src := newFakeStreamSource(StreamEventRecord{
		Seq: 1, Type: "phase", Payload: []byte(`{"phase":"triage","state":"queued","attempt":0}`),
	})
	s, store := guiDetailE2EServer(t, inv, src, &fakeInvestigationFeedbackStore{})
	viewer := guiMint(t, store, LevelViewer, "v")

	// GET detail → 200, telo nesie sse-connect URL (Live SSE pane) + hx-ext.
	recDetail := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), viewer)
	if recDetail.Code != http.StatusOK {
		t.Fatalf("GET detail = %d, očakávame 200 (viewer priechod), telo=%s", recDetail.Code, recDetail.Body.String())
	}
	body := recDetail.Body.String()
	wantConnect := `sse-connect="/investigations/` + id + `/stream"`
	if !strings.Contains(body, wantConnect) {
		t.Errorf("detail: telu chýba %s (Live SSE pane sa nevykreslil; server Live derivácia zlyhala)", wantConnect)
	}
	if !strings.Contains(body, `hx-ext="sse"`) {
		t.Errorf("detail: chýba hx-ext=\"sse\" (SSE extension registration v layout/template)")
	}

	// GET /investigations/{id}/stream → text/event-stream + replay frames.
	recStream := guiReq(t, s, http.MethodGet, guiE2EStreamURL(id), viewer)
	if recStream.Code != http.StatusOK {
		t.Fatalf("GET stream = %d, očakávame 200 (viewer session = token arm, bez lístka), telo=%s", recStream.Code, recStream.Body.String())
	}
	if ct := recStream.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("stream Content-Type = %q, očakávame text/event-stream", ct)
	}
	frames := parseSSEFrames(recStream.Body.String())
	// replay prepísal seednutý phase event (requirement mapper tvary: id + event:phase).
	if !containsString(sseFrameIDs(frames, "id"), "1") {
		t.Errorf("stream: chýba phase event seq 1 (id): id = %v", sseFrameIDs(frames, "id"))
	}
	if !containsString(sseFrameIDs(frames, "event"), "phase") {
		t.Errorf("stream: chýba event: phase (T-603 mapper pomenovanie eventov): events = %v", sseFrameIDs(frames, "event"))
	}
}

// ---- UC-07: feedback na uzavretú investigáciu (editor+) ---------------------

// UC-07: editor session; investigácia reportovaná (terminál); GET detail → feedback
// formulár prítomný (render-gating {{ if ge .Level 2 }}); POST feedback form values
// → 303 späť na detail A seam dostal hodnoty (rating/note round-trip, evidence nil
// v1); druhý POST (idempotentné predĺženie/aktualizácia) → opäť 303, seam zaznamenal
// obe volania; viewer POST → 403 (below-role editor+). Overenie cez full router +
// form-urlencoded binding (nie priamo na handler).
func TestGUIE2E_UC07_EditorFeedbackFormRoundTrip(t *testing.T) {
	id := guiTestInvestigationID
	inv := &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, "reported"), // terminál
	}}
	fb := &fakeInvestigationFeedbackStore{}
	s, store := guiDetailE2EServer(t, inv, newFakeStreamSource(), fb)
	editor := guiMint(t, store, LevelEditor, "e")
	viewer := guiMint(t, store, LevelViewer, "v")
	path := guiE2EFeedbackURL(id)
	referer := "http://localhost/investigations/" + id

	// editor GET detail → feedback formulár prítomný (action cieľ + rating pole).
	recE := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), editor)
	if recE.Code != http.StatusOK {
		t.Fatalf("editor detail = %d, očakávame 200, telo=%s", recE.Code, recE.Body.String())
	}
	if !strings.Contains(recE.Body.String(), `action="/investigations/`+id+`/feedback"`) {
		t.Errorf("editor detail: chýba feedback formulár (action cieľ POST), render-gating zlyhal")
	}
	if !strings.Contains(recE.Body.String(), `name="rating"`) {
		t.Errorf("editor detail: chýba rating pole feedback formulára")
	}

	// viewer GET detail → feedback formulár NIE (render-gating UX).
	recV := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), viewer)
	if strings.Contains(recV.Body.String(), "/feedback") {
		t.Errorf("viewer detail: feedback formulár sa NEMÁ renderovať pod viewerom (render-gating {{ if ge .Level 2 }})")
	}

	// viewer POST feedback → 403 (below-role) A guard beží PO audite → pokus auditovaný.
	recVPost := guiFeedbackReq(t, s, path, "rating=confirmed", viewer, referer)
	if recVPost.Code != http.StatusForbidden {
		t.Fatalf("viewer feedback POST = %d, očakávame 403 (below-role editor+), telo=%s", recVPost.Code, recVPost.Body.String())
	}
	if got := decodeProblemMap(t, recVPost)["required_role"]; got != "editor" {
		t.Errorf("viewer feedback 403: required_role = %v, očakávame \"editor\"", got)
	}

	// editor POST feedback → 303 späť na detail (úspech, seam dostal hodnoty).
	form := "rating=incorrect&corrected_root_cause=H2+je+pravda&note=INC-42"
	rec := guiFeedbackReq(t, s, path, form, editor, referer)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor feedback POST = %d, očakávame 303 (úspech), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != guiE2EDetailURL(id) {
		t.Errorf("Location = %q, očakávame /investigations/%s (referer=detail)", loc, id)
	}

	// seam dostal hodnoty (rating/note round-trip z form-urlencoded).
	if len(fb.recordCalls) != 1 {
		t.Fatalf("recordCalls = %d, očakávame 1 (handler zavolal seam po 1. POST)", len(fb.recordCalls))
	}
	c := fb.recordCalls[0]
	if c.investigationID != id {
		t.Errorf("investigationID = %q, očakávame %q", c.investigationID, id)
	}
	if c.subject != "e" {
		t.Errorf("subject = %q, očakávame \"e\" (editor session subject)", c.subject)
	}
	if c.rating != "incorrect" {
		t.Errorf("rating = %q, očakávame incorrect (z form rating=incorrect)", c.rating)
	}
	if c.correctedRootCause != "H2 je pravda" {
		t.Errorf("correctedRootCause = %q, očakávame \"H2 je pravda\" (url-decoded form)", c.correctedRootCause)
	}
	if c.note != "INC-42" {
		t.Errorf("note = %q, očakávame INC-42 (z form note=INC-42)", c.note)
	}
	if c.evidence != nil {
		t.Errorf("evidence = %v, očakávame nil (formulár evidence v v1 nezbiera, úprimné)", c.evidence)
	}

	// druhý POST (aktualizácia/extension toho istého feedbacku) → opäť 303, seam
	// zaznamenal 2. volanie (idempotentné podľa cieľového stavu, nie nová entita).
	rec2 := guiFeedbackReq(t, s, path, "rating=confirmed&note=INC-42-revidované", editor, referer)
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("editor feedback 2. POST = %d, očakávame 303 (úspech), telo=%s", rec2.Code, rec2.Body.String())
	}
	if len(fb.recordCalls) != 2 {
		t.Errorf("recordCalls = %d, očakávame 2 (druhý POST opäť zavolal seam)", len(fb.recordCalls))
	}
	if fb.recordCalls[1].rating != "confirmed" || fb.recordCalls[1].note != "INC-42-revidované" {
		t.Errorf("2. recordCall = %+v, očakávame rating=confirmed + note=INC-42-revidované (round-trip)", fb.recordCalls[1])
	}
}

// ---- S4 (UI-9): side-panel detail — dual-mode + ?sel= readback ----

// panelE2EInvID / panelE2EReviewID — deterministické UUID panel e2e (posledná
// investigácia + pending review bod, na ktorý panel odkazuje ⚑ linkom).
const (
	panelE2EInvID    = "019a5f47-1d2e-7000-8000-0000000000a1"
	panelE2EReviewID = "019a5f47-1d2e-7000-8000-0000000000b2"
)

// fakePanelInvestigationRead — InvestigationReadProvider pre panel e2e:
// ListInvestigations vráti presne zadané riadky v poradí store kontraktu
// (ORDER BY id DESC = najnovšia prvá), takže panel má deterministickú „poslednú"
// investigáciu (inline verdikt). GetInvestigation deleguje na vložený fakeInvDetail.
type fakePanelInvestigationRead struct {
	fakeInvDetail
	listed []InvestigationRow
}

func (f *fakePanelInvestigationRead) ListInvestigations(context.Context, InvestigationListQuery) ([]InvestigationRow, error) {
	return f.listed, nil
}

// guiHXGet — GET s hlavičkou HX-Request: true (htmx fragment vetva, pattern).
func guiHXGet(t *testing.T, s *Server, path, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("HX-Request", "true")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// guiPanelE2EServer — montáž pre panel e2e: guiE2EServer rozšírený o review queue
// seam (⚑ odkaz na /review-queue?item={review_id}) a vlastný investigation
// provider (posledná investigácia problému). Rovnaké fake seamy, žiadna sieť.
func guiPanelE2EServer(t *testing.T, inv InvestigationReadProvider, rq ReviewQueueControl) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(inv),
		WithStatsReader(f.st),
		WithInvestigationActions(&fakeInvestigationActions{}),
		WithProblemAckControl(newFakeProblemAckControl()),
		WithReviewQueueControl(rq),
	)
	s.now = func() time.Time { return testT0 }
	return s, store
}

// TestGUIDetailE2E_ProblemPanelDualMode — AK cez full router
//  1. GET /problems/{id} s HX-Request ⇒ 200 FRAGMENT (žiadny layout) do #detail-panel;
//     panel nesie band tag, fingerprint, score, výskyty, anchors, inline verdikt
//     poslednej investigácie s odkazom /investigations/{id} a ⚑ /review-queue?item=.
//  2. Ten istý GET bez HX ⇒ 200 celá stránka s otvoreným panelom (deep-link).
//  3. GET /problems?sel={id} (F5 readback) ⇒ celá stránka s otvoreným panelom,
//     filtre z URL ostávajú (echo v Priority selecte), zoznam riadkov sa renderuje.
//  4. Riadok zoznamu nesie hx-get/hx-target="#detail-panel"/hx-push-url so `sel=`
//     (filtre + výber v URL, P-2 fallback §7.3).
//  5. Neznáme {id} pod HX ⇒ 404 fragment (úprimný status, žiadny layout).
func TestGUIDetailE2E_ProblemPanelDualMode(t *testing.T) {
	pid := ctProblemID(0)
	inv := &fakePanelInvestigationRead{listed: []InvestigationRow{{
		ID: panelE2EInvID, ProblemClusterID: ctClusterID(0), State: "reported", Attempt: 1,
		StartedAt: testT0.Add(-2 * time.Hour), FinishedAt: testT0.Add(-time.Hour),
		RootCauseStatus: "PROVEN", VerifierVerdict: "approved",
	}}}
	rq := &fakeReviewQueueControl{listResult: ReviewQueueList{Items: []ReviewQueueItem{{
		ID: panelE2EReviewID, InvestigationID: panelE2EInvID,
		Kind: reviewKindDisputedProven, Status: reviewStatusPending,
		CreatedAt: testT0.Add(-time.Hour),
	}}}}
	s, store := guiPanelE2EServer(t, inv, rq)
	viewer := guiMint(t, store, LevelViewer, "v")
	detailPath := "/problems/" + pid

	// 1. HX-Request ⇒ fragment (bez layoutu) s obsahom panelu.
	recFrag := guiHXGet(t, s, detailPath, viewer)
	if recFrag.Code != http.StatusOK {
		t.Fatalf("HX GET detail = %d, očakávame 200, telo=%s", recFrag.Code, recFrag.Body.String())
	}
	frag := recFrag.Body.String()
	if strings.Contains(frag, "<html") {
		t.Errorf("HX fragment obsahuje <html — htmx by swapol celú stránku do #detail-panel")
	}
	for _, want := range []string{
		`data-testid="detail-panel"`,
		`data-id="` + pid + `"`,
		`data-testid="detail-panel-band"`,
		`data-testid="detail-panel-fingerprint"`,
		`data-testid="detail-panel-score"`,
		`data-testid="detail-panel-occurrences"`,
		`data-testid="detail-panel-anchors"`,
		`/investigations/` + panelE2EInvID,
		`/review-queue?item=` + panelE2EReviewID,
	} {
		if !strings.Contains(frag, want) {
			t.Errorf("HX fragment neobsahuje %q (panel kontrakt issue #294)", want)
		}
	}

	// 2. Bez HX ⇒ celá stránka s otvoreným panelom (deep-link).
	recFull := guiReq(t, s, http.MethodGet, detailPath, viewer)
	if recFull.Code != http.StatusOK {
		t.Fatalf("GET detail = %d, očakávame 200, telo=%s", recFull.Code, recFull.Body.String())
	}
	full := recFull.Body.String()
	if !strings.Contains(full, "<html") {
		t.Errorf("deep-link GET detail nemá layout (celá stránka)")
	}
	if !strings.Contains(full, `data-testid="detail-panel" data-id="`+pid+`"`) {
		t.Errorf("deep-link GET detail: panel nie je otvorený (chýba data-id=%s)", pid)
	}

	// 3. ?sel= readback — panel otvorený, filtre z URL ostávajú.
	recSel := guiReq(t, s, http.MethodGet, "/problems?priority=P1&time=all&limit=50&sel="+pid, viewer)
	if recSel.Code != http.StatusOK {
		t.Fatalf("GET /problems?sel= = %d, očakávame 200, telo=%s", recSel.Code, recSel.Body.String())
	}
	selBody := recSel.Body.String()
	if !strings.Contains(selBody, `data-testid="detail-panel" data-id="`+pid+`"`) {
		t.Errorf("?sel=%s neotvoril panel na /problems (F5 readback)", pid)
	}
	if !strings.Contains(selBody, `value="P1" selected`) {
		t.Errorf("?sel= zhodil filter priority=P1 (URL readback musí filtre zachovať)")
	}
	if !strings.Contains(selBody, `data-testid="problem-row"`) {
		t.Errorf("?sel= nevykreslil zoznam riadkov (panel nesmie nahradiť tabuľku)")
	}

	// 4. Riadok zoznamu = htmx kontrakt panelu (hx-get + target + push-url so sel).
	for _, want := range []string{
		`hx-get="/problems/` + pid + `"`,
		`hx-target="#detail-panel"`,
		`sel=` + pid,
	} {
		if !strings.Contains(selBody, want) {
			t.Errorf("riadok zoznamu neobsahuje %q (htmx panel kontrakt)", want)
		}
	}

	// 5. Neznáme {id} pod HX ⇒ 404 fragment (status sa nesmie maskovať na 200).
	const unknownID = "019a5f47-1d2e-7000-8000-0000000000ff"
	rec404 := guiHXGet(t, s, "/problems/"+unknownID, viewer)
	if rec404.Code != http.StatusNotFound {
		t.Errorf("HX GET neznámy detail = %d, očakávame 404", rec404.Code)
	}
	if strings.Contains(rec404.Body.String(), "<html") {
		t.Errorf("404 panel fragment nesie layout (má byť fragment s chybou)")
	}
}

// ---- UI-15 (#300): klikateľné citácie + receipt dôkazov ---------------------

// citationInvID / citation evidence ids — deterministické UUID rodiny seedu M7;
// evValid + evNewer patria TEJTO investigácii, evForeign patrí INEJ (→ neaktívny
// chip „dôkaz nedostupný", nikdy cudzí excerpt — Blok K).
const (
	citationEvValid   = "00000000-0000-7000-8000-000000001325"
	citationEvForeign = "00000000-0000-7000-8000-000000001302"
	citationEvNewer   = "00000000-0000-7000-8000-000000001326"
)

// citationInvDoc — report.json pre UI-15: claim1 cituje VLASTNÝ aj CUDZÍ dôkaz
// (jeden chip aktívny, jeden „dôkaz nedostupný"), claim2 je bez citácií (text
// musí ostať čistý, žiadne UUID).
func citationInvDoc(claimText string) json.RawMessage {
	return json.RawMessage(`{"claims":[` +
		`{"text":"` + claimText + `","evidence_ids":["` + citationEvValid + `","` + citationEvForeign + `"]},` +
		`{"text":"Druhý claim bez citácií.","evidence_ids":[]}],` +
		`"data_coverage":{"ratio":0.5},"verifier_verdict":"approved"}`)
}

// citationPageBody — GET detail pre fixture UI-15 (viewer) a vráti telo stránky.
func citationPageBody(t *testing.T) string {
	t.Helper()
	id := guiTestInvestigationID
	const claimText = "Connection pool api-gw bol vyčerpaný pri špičke."
	fake := &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		reps: map[string]ReportRow{id: {
			ID: "rep-" + id, InvestigationID: id, RootCauseStatus: "PROVEN",
			Document: citationInvDoc(claimText), VerifierVerdict: "approved", CreatedAt: testT0,
		}},
		hyps: []HypothesisRow{
			{ID: "h-1", Ord: 1, Text: "Pool je vyčerpaný.", Status: "PROVEN",
				EvidenceIDs: []string{citationEvValid}},
			{ID: "h-2", Ord: 2, Text: "Sieť zlyhala.", Status: "ELIMINATED",
				EvidenceIDs: []string{citationEvValid}, Reason: "bez packet loss",
				EliminatedBy: []string{citationEvValid}, QuotedEvidence: []string{"21 riadkov, žiadny loss"}},
		},
		// Poradie v store je NEsortované podľa ts (novší prvý) — receipt panel
		// musí riadky zoradiť sám (AK: „zoradený podľa ts").
		evs: []EvidenceRow{
			{ID: citationEvNewer, Tool: "loki_query", Query: "q-newer",
				Ts: testT0, ResultHash: "h-newer", RawResult: json.RawMessage(`{"text":"novší dôkaz"}`)},
			{ID: citationEvValid, Tool: "orbit_query", Query: "q-valid",
				Ts: testT0.Add(-2 * time.Hour), ResultHash: "h-valid",
				RawResult: json.RawMessage(`{"rows":21,"note":"pool exhausted"}`)},
		},
	}
	s, store := guiDetailE2EServer(t, fake, newFakeStreamSource(), &fakeInvestigationFeedbackStore{})
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestCitationChipsReplaceRawUUIDs — UI-15 AK (TDD)
// každá citácia claimu/hypotézy = chip (tool + ts) otvárajúci excerpt dôkazu TEJ
// ISTEJ investigácie cez existujúcu UI-11 cestu (hx-get + slot), surové UUID
// v textoch zmiznú, cudzí/chýbajúci dôkaz = neaktívny chip „dôkaz nedostupný"
// (žiadny cudzí excerpt), receipt panel radí dôkazy podľa ts (čas · tool ·
// 1-riadkový excerpt) a nesie to isté popover zapojenie.
func TestCitationChipsReplaceRawUUIDs(t *testing.T) {
	id := guiTestInvestigationID
	body := citationPageBody(t)

	// (a) chipy existujú — claim1 (1 vlastný) + dve hypotézy (po 1) = 3.
	if got := strings.Count(body, `data-testid="cit-chip"`); got != 3 {
		t.Errorf("cit-chip = %d, očakávame 3 (claim1 vlastný + 2 hypotézy)", got)
	}
	// (b) každý chip = htmx cesta UI-11 + slot + data-evidence-id (nie text).
	for _, want := range []string{
		`hx-get="/investigations/` + id + `/evidence/` + citationEvValid + `"`,
		`hx-target="#inv-evidence-slot"`,
		`hx-swap="innerHTML"`,
		`data-evidence-id="` + citationEvValid + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("cit-chip nemá %q (kontrakt UI-11 popoveru)", want)
		}
	}
	if got := strings.Count(body, `hx-get="/investigations/`+id+`/evidence/`+citationEvValid+`"`); got < 3 {
		t.Errorf("hx-get vlastného dôkazu = %d, očakávame ≥3 (claim1 + 2 hypotézy)", got)
	}
	if !strings.Contains(body, `data-testid="inv-evidence-slot"`) {
		t.Errorf("chýba data-testid=\"inv-evidence-slot\" (cieľ popoveru)")
	}
	// (c) cudzí dôkaz → neaktívny chip „dôkaz nedostupný" BEZ hx-get.
	unavail := strings.Index(body, `data-testid="cit-unavailable"`)
	if unavail < 0 {
		t.Fatalf("cudzí dôkaz nemá data-testid=\"cit-unavailable\" (issue #300 AK)")
	}
	spanEnd := strings.Index(body[unavail:], "</span>")
	if spanEnd < 0 {
		t.Fatalf("cit-unavailable nemá uzavretý element")
	}
	spanBlock := body[unavail : unavail+spanEnd]
	if !strings.Contains(spanBlock, "evidence unavailable") {
		t.Errorf("cit-unavailable nemá text „evidence unavailable\": %q", spanBlock)
	}
	if strings.Contains(spanBlock, "hx-get") || strings.Contains(spanBlock, "<button") {
		t.Errorf("cit-unavailable je klikateľný (má hx-get/button) — cudzí excerpt sa nesmie dať otvoriť: %q", spanBlock)
	}
	if !strings.Contains(spanBlock, `data-evidence-id="`+citationEvForeign+`"`) {
		t.Errorf("cit-unavailable nenese data-evidence-id cudzieho dôkazu")
	}
	// (d) čistota claim textov: po odstránení chip elementov nesmie v sekcii
	// claimov ostať surové UUID (chipy nesú UUID len v atribútoch).
	chipSpan := regexp.MustCompile(`(?s)<button[^>]*data-testid="cit-chip"[^>]*>.*?</button>|<span[^>]*data-testid="cit-unavailable"[^>]*>.*?</span>`)
	claimsStart := strings.Index(body, `data-testid="claims-section"`)
	if claimsStart < 0 {
		t.Fatalf("chýba data-testid=\"claims-section\" (claims sekcia s chipmi)")
	}
	claimsEnd := strings.Index(body[claimsStart:], "</section>")
	if claimsEnd < 0 {
		t.Fatalf("claims-section nemá uzavretie </section>")
	}
	claimsBlock := chipSpan.ReplaceAllString(body[claimsStart:claimsStart+claimsEnd], "")
	if uuidRe := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-`); uuidRe.MatchString(claimsBlock) {
		t.Errorf("claims texty stále nesú surové UUID: %v", uuidRe.FindAllString(claimsBlock, -1))
	}
	// Hypotézy: počet citácií ostáva (regresia UI-14) a chip ide k riadku.
	if !strings.Contains(body, `data-testid="hyp-cits"`) {
		t.Errorf("hypotézy stratili data-testid=\"hyp-cits\" (regresia UI-14)")
	}
	// (e) receipt panel: riadok na dôkaz, zoradené podľa ts, 1-riadkový excerpt,
	// rovnaké popover zapojenie ako chipy.
	if !strings.Contains(body, `data-testid="receipt-panel"`) {
		t.Fatalf("chýba data-testid=\"receipt-panel\" (receipt dôkazov)")
	}
	if got := strings.Count(body, `data-testid="receipt-row"`); got != 2 {
		t.Fatalf("receipt-row = %d, očakávame 2 (oba dôkazy investigácie)", got)
	}
	older := strings.Index(body, `data-testid="receipt-row" data-evidence-id="`+citationEvValid+`"`)
	newer := strings.Index(body, `data-testid="receipt-row" data-evidence-id="`+citationEvNewer+`"`)
	if older < 0 || newer < 0 {
		t.Fatalf("receipt-row nenesie data-evidence-id (starší=%d novší=%d)", older, newer)
	}
	if older > newer {
		t.Errorf("receipt panel nie je zoradený podľa ts (starší dôkaz až za novším)")
	}
	if !strings.Contains(body, `hx-get="/investigations/`+id+`/evidence/`+citationEvNewer+`"`) {
		t.Errorf("receipt-row nemá hx-get na excerpt dôkazu (rovnaké zapojenie ako chip)")
	}
	if !strings.Contains(body, "pool exhausted") {
		t.Errorf("receipt-row nemá 1-riadkový excerpt z raw_result (note dôkazu)")
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

// ----: cluster crumb ⇒ 302 na prvú členskú inštanciu ---------------

// TestGUIDetailE2E_ClusterCrumbRedirectsToFirstMember — (AK #1/#2)
// breadcrumb /investigations/{id} → /problems/{ProblemClusterID}
// (investigation_detail.html:76) nesmie 404-ovať. Overenie cez full router:
//  1. investigation detail nesie crumb href na /problems/{clusterID} (zdroj =
//     Investigation.ProblemClusterID — východisko bugu).
//  2. GET /problems/{clusterID} (kopa s členmi) ⇒ 302 na PRVÚ členskú inštanciu
//     podľa poradia store ListMembers (merged_at, problem_instance_id): fake má
//     členov {ctProblemID(0), ctProblemID(1)} ⇒ Location = /problems/{0}, NIE {1}.
//  3. follow Location ⇒ 200 detail inštancie (panel s data-id prvej členky).
//  4. osirelá kopa (existuje, ale bez členov) ⇒ úprimná 404 bez Location
//     (žiadne tiché presmerovanie inam — AK #2).
//  5. neznáme ID ⇒ 404 (parita s TestGUIDetailE2E_ProblemPanelDualMode bod 5).
//  6. happy path inštancie cluster seam NEVOLÁ (fallback len v not-found vetve).
func TestGUIDetailE2E_ClusterCrumbRedirectsToFirstMember(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	clusterID := ctClusterID(0)
	first := ctProblemID(0)
	const unknownID = "019a5f47-1d2e-7000-8000-0000000000ff"

	// 1. zdroj crumbu: investigation ctInvID(2) patrí kope ctClusterID(0).
	recInv := guiReq(t, s, http.MethodGet, "/investigations/"+ctInvID(2), viewer)
	if recInv.Code != http.StatusOK {
		t.Fatalf("GET /investigations/%s = %d, očakávame 200", ctInvID(2), recInv.Code)
	}
	if !strings.Contains(recInv.Body.String(), `href="/problems/`+clusterID+`"`) {
		t.Errorf("crumb nemá href /problems/%s (issue #327 východisko)", clusterID)
	}
	// Investigation detail sám číta členov kopy (sekcia problémov klastra —
	// existujúci seam, nie nový fallback); počítame až volania detail route.
	f.prob.clusterCalls = nil

	// 2. cluster ID ⇒ 302 na prvú členku (deterministické poradie store).
	rec := guiReq(t, s, http.MethodGet, "/problems/"+clusterID, viewer)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /problems/{cluster} = %d, očakávame 302, telo=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if loc != "/problems/"+first {
		t.Errorf("Location = %q, očakávame /problems/%s (prvý člen podľa merged_at, problem_instance_id)", loc, first)
	}

	// 3. follow ⇒ 200 detail prvej členky.
	recFollow := guiReq(t, s, http.MethodGet, loc, viewer)
	if recFollow.Code != http.StatusOK {
		t.Fatalf("follow %q = %d, očakávame 200, telo=%s", loc, recFollow.Code, recFollow.Body.String())
	}
	if !strings.Contains(recFollow.Body.String(), `data-testid="detail-panel" data-id="`+first+`"`) {
		t.Errorf("detail po redirecte neotvoril panel inštancie %s", first)
	}

	// 4. osirelá kopa (ctClusterID(1) nemá členov) ⇒ úprimná 404, žiadny Location.
	recOrphan := guiReq(t, s, http.MethodGet, "/problems/"+ctClusterID(1), viewer)
	if recOrphan.Code != http.StatusNotFound {
		t.Errorf("osirelá kopa = %d, očakávame 404 (žiadny redirect inam)", recOrphan.Code)
	}
	if orphanLoc := recOrphan.Header().Get("Location"); orphanLoc != "" {
		t.Errorf("osirelá kopa poslala Location=%q (tiché presmerovanie zakázané)", orphanLoc)
	}
	if !strings.Contains(recOrphan.Body.String(), "problem not found") {
		t.Errorf("osirelá kopa nemá honest chybu „problem not found\"")
	}

	// 5. neznáme ID ostáva 404 (správanie pred sa nesmie zmeniť).
	if recUnknown := guiReq(t, s, http.MethodGet, "/problems/"+unknownID, viewer); recUnknown.Code != http.StatusNotFound {
		t.Errorf("neznáme ID = %d, očakávame 404", recUnknown.Code)
	}

	// 6. cluster seam: fallback sa pýta LEN s ID, ktoré nebolo inštanciou —
	// žiadne volanie ClusterProblemIDs({instance}) (happy path detailu inštancie
	// cluster fallback nespúšťa; volania s ID kopy patria existujúcemu bloku
	// korelácie, nie tomuto fallbacku).
	for _, c := range f.prob.clusterCalls {
		if c == ctProblemID(0) || c == ctProblemID(1) {
			t.Errorf("ClusterProblemIDs(%s) — fallback sa spýtal na ID inštancie (má sa pýtať len v not-found vetve)", c)
		}
	}
}

// TestGUIDetailPayload_ClusterLookupErrorIs500 — error vetva: keď sa
// členov kopy nedá prečítať, route nesmie klamať 404 („neznáme") — vráti 500
// (nedá sa rozlíšiť neznáme od nedostupného). Žiadny Location.
func TestGUIDetailPayload_ClusterLookupErrorIs500(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	f.prob.membersFail = errors.New("store down")
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/problems/"+ctClusterID(0), viewer)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("cluster lookup error = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("chyba čítania nesmie presmerovať (Location=%q)", loc)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
