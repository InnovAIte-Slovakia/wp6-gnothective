// GUI SSE live stream endpoint (requirement UC-04 "live priebeh
// viditeľný") — akceptačné testy.
//
// Overujeme spustiteľnú akceptanciu frozen-spec D1/D5 (S3 zo 5): (1) nová GUI
// route GET /investigations/{id}/stream (mimo /api/v1, F16) je registrovaná IBA
// keď s.stream != nil (seam parita, mirror routesStream) + session middleware +
// guiGuard(viewer); (2) guard/ID gating vracia PLAIN problem+json (nie HTML —
// toto je SSE transport, nie stránka): unauth ⇒ 302 /login, below-role ⇒ 403
// required_role, nekanonický {id} ⇒ 400, neznámy {id} ⇒ 404; (3) happy path =
// session identita namiesto jednorazového lístka (U4) → s.runStream (recyklovaný
// requirement transport, ticket-free) → text/event-stream + replay + live-tail
// (per-frame flush, short-circuit na stlačených intervaloch); (4) šablóna
// investigation_detail.html zobrazí SSE pane (sse-connect + sse-close="done")
// IBA keď server derivoval Live=true (ne-terminál + seam), inak úprimne žiadny
// sse-connect. Sieť: session store in-memory (fake clock), fakeStreamSource
// (stream_test.go), žiadny live Keycloak/DB (frozen-spec MUST NOT).
package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// newGUIStreamServer — montáž pre GUI stream testy: plne nasadené GUI (store +
// flow + renderer, aby routesGUI zaregistrovala HTML + session cesty) + stream
// seam (fakeStreamSource) + investigation reader (fakeStreamInvRead). Intervaly
// stlačené na milisekundy (live-tail bez čakania, mirror newStreamTestServer),
// takže runStream short-circuitne po replay/termináli/max-duration.
func newGUIStreamServer(t *testing.T, src StreamEventSource, inv InvestigationReadProvider) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		WithStreamEventSource(src),
		WithInvestigationReader(inv))
	s.streamPollInterval = 5 * time.Millisecond
	s.streamHeartbeatInterval = 10 * time.Millisecond
	s.streamMaxDuration = 60 * time.Millisecond
	return s, store
}

// --- GUI nemontovaná ⇒ stream route 404 (seam parita) ------------------------

// Bez WithWebGUI sa routesGUI early-return ⇒ HTML (vrátane stream) cesty 404.
// Doplnok k TestGUI_Unmounted_AllPaths404 (pridaná stream cesta).
func TestGUIStream_Unmounted404(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+testStreamInvID+"/stream", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stream route bez GUI = %d, očakávame 404 (routesGUI early-return)", rec.Code)
	}
}

// --- stream seam nil ⇒ route 404 (gate s.stream != nil, mirror routesStream) --

// Aj s nasadeným GUI, ale BEZ stream seamu, sa /investigations/{id}/stream
// NEREGISTRUJE ⇒ 404 (rovnaká seam-kultúra ako /api/v1 …/stream a /metrics).
func TestGUIStream_NilSeam404(t *testing.T) {
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{store: store, cfg: GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience}}
	// GUI nasadené, ale s.stream == nil (žiadny WithStreamEventSource).
	s := NewServer(domain.Config{Version: "test"}, WithWebGUI(store, flow, renderer),
		WithInvestigationReader(fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}))
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+testStreamInvID+"/stream", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stream route bez seamu = %d, očakávame 404 (gate s.stream != nil)", rec.Code)
	}
}

// --- guards + ID gating (plain problem+json, NIE HTML — SSE transport) --------

func TestGUIStream_GuardsAndIDGates(t *testing.T) {
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	s, store := newGUIStreamServer(t, newFakeStreamSource(), inv)
	viewer := guiMint(t, store, LevelViewer, "v")
	guest := guiMint(t, store, LevelGuest, "g")

	// unauth (žiadna session) ⇒ 302 /login (GUI nemá Bearer 401, session = token arm).
	recUnauth := guiReq(t, s, http.MethodGet, "/investigations/"+testStreamInvID+"/stream", "")
	if recUnauth.Code != http.StatusFound {
		t.Fatalf("unauth = %d, očakávame 302 /login", recUnauth.Code)
	}
	if loc := recUnauth.Header().Get("Location"); loc != "/login" {
		t.Errorf("Location = %q, očakávame /login", loc)
	}

	// below-role (guest < viewer) ⇒ 403 required_role problem+json.
	recGuest := guiReq(t, s, http.MethodGet, "/investigations/"+testStreamInvID+"/stream", guest)
	if recGuest.Code != http.StatusForbidden {
		t.Fatalf("guest = %d, očakávame 403 (below viewer)", recGuest.Code)
	}
	if ct := recGuest.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, recGuest)["required_role"]; got != "viewer" {
		t.Errorf("required_role = %v, očakávame viewer", got)
	}

	// nekanonický {id} ⇒ 400 plain problem+json (pathCanonicalID; SSE endpoint,
	// nie HTML stránka — zrkadlo api handleStream, nie gui detail).
	recBad := guiReq(t, s, http.MethodGet, "/investigations/not-a-uuid/stream", viewer)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("nekanonické id = %d, očakávame 400", recBad.Code)
	}
	if ct := recBad.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("400 Content-Type = %q, očakávame application/problem+json", ct)
	}

	// neznámy kanonický {id} ⇒ 404 plain problem+json (GetInvestigation not found).
	unknown := "019a5f47-1d2e-7b5d-8a71-4c2d1e3f5a6b"
	rec404 := guiReq(t, s, http.MethodGet, "/investigations/"+unknown+"/stream", viewer)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("neznámy id = %d, očakávame 404", rec404.Code)
	}
	if ct := rec404.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("404 Content-Type = %q, očakávame application/problem+json", ct)
	}
}

// --- happy path: live SSE frames over session cookie (runStream reuse) --------

// viewer session ⇒ priechod k s.runStream (bez lístka, U4): 200 text/event-stream,
// replay prepíše seednutý phase event, live-tail posiela heartbeat (per-frame
// flush, short-circuit stlačenými intervalmi). Framing overený na surovom výstupe
// (parseSSEFrames, mirror stream_test.go).
func TestGUIStream_LiveSSEFramesOverSession(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{"phase":"triage","state":"queued","attempt":0}`)},
	}
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	s, store := newGUIStreamServer(t, newFakeStreamSource(events...), inv)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet,
		"/investigations/"+testStreamInvID+"/stream", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, očakávame text/event-stream", ct)
	}
	frames := parseSSEFrames(rec.Body.String())
	if len(frames) == 0 || frames[0] != "retry: 5000" {
		t.Fatalf("prvý rámec = %q, očakávame \"retry: 5000\"", frames)
	}
	// replay prepísal seednutý phase event (id:1, event:phase) — dôkaz že runStream
	// (ListAfter + sseWriter per-frame flush) je recyklovaný 1:1.
	if !containsString(sseFrameIDs(frames, "id"), "1") {
		t.Errorf("chýba phase event seq 1: id = %v", sseFrameIDs(frames, "id"))
	}
	if !containsString(sseFrameIDs(frames, "event"), "phase") {
		t.Errorf("chýba event: phase: events = %v", sseFrameIDs(frames, "event"))
	}
	// idle heartbeat prítomný = live-tail bežal a flushoval po rámci (per-frame flush).
	if !containsString(frames, ": ping") {
		t.Errorf("chýba heartbeat : ping (live-tail per-frame flush), frames = %v", frames)
	}
}

// --- terminálny done short-circuit (uzavrie prúd bez idle heartbeatu) ---------

// Seednutý done event je terminál → runStream uzavrie prúd hneď po replay drain,
// bez spustenia live-tail (žiadny ": ping"). Overenie že terminál-kontrola
// (streamEventMapper.IsTerminal) short-circuitne aj na GUI route.
func TestGUIStream_TerminalDoneClosesNoHeartbeat(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 0, Type: "phase", Payload: []byte(`{"phase":"ingest"}`)},
		{Seq: 1, Type: "done", Payload: []byte(`{"state":"reported","attempt":0}`)},
	}
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	s, store := newGUIStreamServer(t, newFakeStreamSource(events...), inv)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet,
		"/investigations/"+testStreamInvID+"/stream?after_event=-1", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	frames := parseSSEFrames(rec.Body.String())
	if !containsString(sseFrameIDs(frames, "event"), "done") {
		t.Fatalf("chýba terminálny done event: frames = %v", frames)
	}
	// uzavreté počas replay (terminál) ⇒ live-tail sa nespustil ⇒ žiadny heartbeat.
	if containsString(frames, ": ping") {
		t.Errorf("po terminálnom done nemá byť heartbeat (prúd sa uzavrel počas replay)")
	}
}

// --- Last-Event-ID resume over session (mirror stream Replay_LastEventIDWins) --

// Session route rešpektuje Last-Event-ID hlavičku (reconnect resume, U4): header
// vyhrá nad ?after_event. Overenie že parseStreamAfter je recyklovaný 1:1.
func TestGUIStream_LastEventIDWins(t *testing.T) {
	events := []StreamEventRecord{
		{Seq: 1, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 2, Type: "phase", Payload: []byte(`{}`)},
		{Seq: 3, Type: "phase", Payload: []byte(`{}`)},
	}
	inv := fakeStreamInvRead{known: map[string]bool{testStreamInvID: true}}
	s, store := newGUIStreamServer(t, newFakeStreamSource(events...), inv)
	viewer := guiMint(t, store, LevelViewer, "v")

	// after_event=1 (query) by dal seq 2,3; Last-Event-ID=2 (header) dá iba seq 3.
	req := httptest.NewRequest(http.MethodGet,
		"/investigations/"+testStreamInvID+"/stream?after_event=1", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: viewer})
	req.Header.Set("Last-Event-ID", "2")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	ids := sseFrameIDs(parseSSEFrames(rec.Body.String()), "id")
	if containsString(ids, "2") {
		t.Errorf("after_event prehlušil Last-Event-ID: id = %v (má vyhrať header, iba seq 3)", ids)
	}
	if !containsString(ids, "3") {
		t.Errorf("Last-Event-ID=2 neodpíšalo seq 3: id = %v", ids)
	}
}

// --- template: Live flag gates the SSE pane ----------------------------------

// investigation_detail.html zobrazí SSE pane (sse-connect + sse-close="done")
// IBA keď server derivoval Live=true. Live=false (terminál alebo nil seam) ⇒
// úprimne žiadny sse-connect (D5: templates can't see Server fields, server
// rozhoduje cez guiInvestigationData.Live).
func TestInvestigationDetailTemplate_LiveSSEPane(t *testing.T) {
	r := newViewRenderer()
	inv := &InvestigationRow{ID: guiTestInvestigationID, State: "investigating"}
	wantConnect := `sse-connect="/investigations/` + guiTestInvestigationID + `/stream"`

	// Live=false ⇒ žiadny sse-connect.
	recOff := httptest.NewRecorder()
	r.render(recOff, "investigation", guiViewData{
		Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		InvestigationID: guiTestInvestigationID,
		Payload:         guiInvestigationData{Investigation: inv, Live: false},
	})
	if recOff.Code != http.StatusOK {
		t.Fatalf("Live=false render = %d, telo=%s", recOff.Code, recOff.Body.String())
	}
	if strings.Contains(recOff.Body.String(), "sse-connect") {
		t.Errorf("Live=false: šablóna NEMÁ obsahovať sse-connect, telo=%s", recOff.Body.String())
	}
	// Live=false ⇒ ani sse-close.
	if strings.Contains(recOff.Body.String(), `sse-close`) {
		t.Errorf("Live=false: šablóna NEMÁ obsahovať sse-close, telo=%s", recOff.Body.String())
	}

	// Live=true ⇒ sse-connect na session route + sse-close="done".
	recOn := httptest.NewRecorder()
	r.render(recOn, "investigation", guiViewData{
		Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		InvestigationID: guiTestInvestigationID,
		Payload:         guiInvestigationData{Investigation: inv, Live: true},
	})
	if recOn.Code != http.StatusOK {
		t.Fatalf("Live=true render = %d, telo=%s", recOn.Code, recOn.Body.String())
	}
	bodyOn := recOn.Body.String()
	if !strings.Contains(bodyOn, wantConnect) {
		t.Errorf("Live=true: chýba %s, telo=%s", wantConnect, bodyOn)
	}
	if !strings.Contains(bodyOn, `sse-close="done"`) {
		t.Errorf("Live=true: chýba sse-close=\"done\", telo=%s", bodyOn)
	}
	// hx-ext="sse" prítomný (extension registration).
	if !strings.Contains(bodyOn, `hx-ext="sse"`) {
		t.Errorf("Live=true: chýba hx-ext=\"sse\", telo=%s", bodyOn)
	}
}

// --- payload: Live derivácia (ne-terminál + seam ⇒ true, inak false) ----------

// fakeStateInvRead — InvestigationReadProvider, kde GetInvestigation vracia
// konkrétny stav (na rozdiel od fakeStreamInvRead, ktorý vracia empty row).
type fakeStateInvRead struct{ state string }

func (fakeStateInvRead) ListInvestigations(context.Context, InvestigationListQuery) ([]InvestigationRow, error) {
	return nil, nil
}
func (f fakeStateInvRead) GetInvestigation(_ context.Context, id string) (InvestigationRow, bool, error) {
	return InvestigationRow{ID: id, State: f.state}, true, nil
}
func (fakeStateInvRead) ListHypotheses(context.Context, string) ([]HypothesisRow, error) {
	return nil, nil
}
func (fakeStateInvRead) ListEvidence(context.Context, string) ([]EvidenceRow, error) { return nil, nil }
func (fakeStateInvRead) ListInvestigationMemory(context.Context, string) ([]MemoryRow, error) {
	return nil, nil
}
func (fakeStateInvRead) GetReport(context.Context, string) (ReportRow, bool, error) {
	return ReportRow{}, false, nil
}

var _ InvestigationReadProvider = (*fakeStateInvRead)(nil)

// guiInvestigationDetailPayload.Live = s.stream != nil && !terminal (D5: server
// derivuje Live, šablóna ho len číta). Unit overenie server-side rozhodnutia pre
// kombinácie stav × seam.
func TestGUIInvestigationPayload_LiveDerivation(t *testing.T) {
	cases := []struct {
		name     string
		state    string
		stream   bool
		wantLive bool
	}{
		{"beží + seam", "investigating", true, true},
		{"verifying + seam", "verifying", true, true},
		{"queued + seam", "queued", true, true},
		{"terminál reported + seam", "reported", true, false},
		{"failed + seam", "failed", true, false},
		{"beží + nil seam", "investigating", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var src StreamEventSource
			if c.stream {
				src = newFakeStreamSource()
			}
			s := NewServer(domain.Config{Version: "test"},
				WithStreamEventSource(src),
				WithInvestigationReader(fakeStateInvRead{state: c.state}))
			d, status := s.guiInvestigationDetailPayload(context.Background(), guiTestInvestigationID)
			if status != http.StatusOK {
				t.Fatalf("status = %d, očakávame 200", status)
			}
			if d.Investigation == nil || d.Investigation.State != c.state {
				t.Fatalf("Investigation row = %+v, očakávame state=%s", d.Investigation, c.state)
			}
			if d.Live != c.wantLive {
				t.Errorf("Live = %v, očakávame %v (stream=%v state=%s terminal=%v)",
					d.Live, c.wantLive, c.stream, c.state, d.Terminal)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
