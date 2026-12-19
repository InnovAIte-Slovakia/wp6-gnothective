// GUI investigation detail — akceptačné unit testy (requirement, GitLab #50, S2/5, D4).
//
// Overujeme spustiteľnú akceptanciu D4: (1) unauth ⇒ 302 /login; (2) guest
// (below viewer) ⇒ 403 required_role=viewer; (3) viewer ⇒ 200 render so state +
// verdictom keď je report prítomný; (4) neznámy {id} ⇒ 404 HTML s Err; (5) nil
// čítací seam ⇒ 404 (úprimná absencia, route existuje ale seam chýba); (6)
// nekanonický {id} ⇒ 400 (pathCanonicalID); (7) terminál bez reportu ⇒ sekcia
// „Report not available yet"; (7b) closed happy-path ⇒ verdikt viditeľný, nie
// „Pending" (DEC-1, nález 3, guiInvestigationDone); (8) neteeminálny
// stav ⇒ „Pending", žiadny verdikt;
// (9) render-gating: feedback sekcia len pre editor+ ({{ if ge .Level 2 }}).
// Sieť/netreba: session store in-memory (fake clock), žiadny live Keycloak,
// čisté httptest (frozen-spec MUST NOT).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// errTestRead — simulované zlyhanie čítania investigácie pre degradované/500 vetvy
// (GetInvestigation err → 500 jadra; ListHypotheses/ListEvidence/GetReport err →
// úprimná degradácia sekcie na „—", nie 500; parseStreamAfter nie je dotknutý).
var errTestRead = errors.New("simulated investigation read error")

// fakeInvDetail — lokálny InvestigationReadProvider pre detail render testy
// (umožňuje nastaviť hypotézy/dôkazy/report nezávisle od readapi_test fake, ktorý
// vracia vždy nil). Existenciu + terminál overuje handler cez GetInvestigation;
// stub len doručí kontraktný výsledok (rovnaký dôvod ako fakeInvestigationRead).
// Chybové polia (getErr/hypErr/evErr/repErr) injektujú zlyhanie jednotlivých
// čítaní — overenie úprimnej degradácie (sekcia „—", nie 500 za sekundárne dáta).
type fakeInvDetail struct {
	byID map[string]InvestigationRow
	reps map[string]ReportRow
	hyps []HypothesisRow
	evs  []EvidenceRow
	// mem — investigation_memory riadky (review finding S7, AK-7); memErr
	// simuluje zlyhanie čítania pamäte (sekcia sa nevykreslí, detail ide ďalej).
	mem    []MemoryRow
	memErr error
	// getErr — GetInvestigation zlyhanie (→ 500 jadra, nie 404). hypErr/evErr/repErr
	// degradujú príslušnú sekundu na „—" (parciálna úprimnosť, detail ide ďalej).
	getErr, hypErr, evErr, repErr error
}

func (f *fakeInvDetail) ListInvestigations(context.Context, InvestigationListQuery) ([]InvestigationRow, error) {
	return nil, nil
}
func (f *fakeInvDetail) GetInvestigation(_ context.Context, id string) (InvestigationRow, bool, error) {
	r, ok := f.byID[id]
	return r, ok, f.getErr
}
func (f *fakeInvDetail) ListHypotheses(context.Context, string) ([]HypothesisRow, error) {
	return f.hyps, f.hypErr
}
func (f *fakeInvDetail) ListEvidence(context.Context, string) ([]EvidenceRow, error) {
	return f.evs, f.evErr
}
func (f *fakeInvDetail) ListInvestigationMemory(context.Context, string) ([]MemoryRow, error) {
	return f.mem, f.memErr
}
func (f *fakeInvDetail) GetReport(_ context.Context, id string) (ReportRow, bool, error) {
	r, ok := f.reps[id]
	return r, ok, f.repErr
}

var _ InvestigationReadProvider = (*fakeInvDetail)(nil)

// newGUIInvestigationServer — montáž pre detail testy: GUI (store+flow+renderer)
// + zadaný čítací seam investigácií. Bez authenticatoru/idem/audit (route prejde
// bezo zmeny — rovnaký dôvod ako gui_views_test newGUITestServer).
func newGUIInvestigationServer(t *testing.T, inv InvestigationReadProvider) (*Server, *SessionStore) {
	t.Helper()
	s, store := newGUITestServer(t)
	s.investigations = inv
	return s, store
}

// invDetailRow — kanonický riadok investigácie (terminal state "reported" default).
func invDetailRow(id, state string) InvestigationRow {
	return InvestigationRow{
		ID: id, ProblemClusterID: "pc-1", State: state, Attempt: 1,
		AgentModel: "glm-5.3-flash", VerifierModel: "ornith-1.5",
		StartedAt:  time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC),
		FinishedAt: time.Date(2026, 9, 24, 10, 30, 0, 0, time.UTC),
		TokenCost:  12345, RootCauseStatus: "PROVEN", VerifierVerdict: "approved",
	}
}

// reportRow — kanonický report (terminal, approved, confidence 0.87).
func reportRow(id string) ReportRow {
	conf := 0.87
	return ReportRow{
		ID: "rep-" + id, InvestigationID: id, RootCauseStatus: "PROVEN",
		Confidence: &conf, Markdown: "# Report\nroot cause found",
		VerifierVerdict: "approved", CreatedAt: time.Date(2026, 9, 24, 10, 30, 0, 0, time.UTC),
	}
}

// --- (1) unauth ⇒ 302 /login ---

func TestGUIInvestigationDetail_UnauthRedirects(t *testing.T) {
	s, _ := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{
		guiTestInvestigationID: invDetailRow(guiTestInvestigationID, "reported"),
	}})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+guiTestInvestigationID, "")
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, očakávame 302 /login (unauth), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("Location = %q, očakávame /login", loc)
	}
}

// --- (2) below-role (guest) ⇒ 403 required_role=viewer ---

func TestGUIInvestigationDetail_BelowRole403(t *testing.T) {
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{
		guiTestInvestigationID: invDetailRow(guiTestInvestigationID, "reported"),
	}})
	cookie := guiMint(t, store, LevelGuest, "g")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+guiTestInvestigationID, cookie)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, očakávame 403 (guest < viewer), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "viewer" {
		t.Errorf("required_role = %v, očakávame viewer", got)
	}
}

// --- (3) ok render: state + verdict keď je report prítomný ---

func TestGUIInvestigationDetail_RenderOkWithReport(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		reps: map[string]ReportRow{id: reportRow(id)},
		hyps: []HypothesisRow{{ID: "h1", Ord: 1, Text: "H1 text", Status: "PROVEN", Reason: "dôkaz"}},
		evs:  []EvidenceRow{{ID: "e1", Tool: "grep", Query: "error", ResultHash: "abc123", Ts: time.Date(2026, 9, 24, 10, 5, 0, 0, time.UTC)}},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// S3/P4b: dd "Root cause" = guiVerdictCauseText odstrihne úvodné "<STATUSWORD> · "
	// (status už nesie chip), zostane "verifier approved"; status chip nesie
	// guiVerdictClassify Label "RESOLVED" (PROVEN→RESOLVED).
	// UI-14: holé confidence ("0.87") sa už NERENDERUJE — banner nesie
	// cause vetu + certainty komponenty (nahradenie pôvodnej confidence asercie).
	for _, want := range []string{
		"Investigation detail", id, "reported", "glm-5.3-flash", "ornith-1.5",
		"RESOLVED", "verifier approved", "Root cause",
		`data-testid="inv-banner"`, `data-testid="banner-cause"`,
		`data-testid="banner-certainty"`, `data-testid="inv-badge"`,
		"root cause found", "grep",
		"2026-09-24 10:05 UTC",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("render: telu chýba %q (state/verdict banner+cause/report/evidence)", want)
		}
	}
	// UI-15: tabuľka dôkazov → receipt panel (čas · tool · excerpt)
	// ResultHash sa v detaile už nezobrazuje (nie je to čitateľný dôkaz), riadok
	// nesie hx-get na excerpt tej istej investigácie (UI-11 popover).
	for _, want := range []string{
		`data-testid="receipt-panel"`, `data-testid="receipt-row"`,
		`hx-target="#inv-evidence-slot"`, `data-testid="inv-evidence-slot"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("render: receipt panelu chýba %q (issue #300)", want)
		}
	}
	// UI-14: hypotézy už NIE sú gátované na prázdny ReportHTML —
	// E-06 je samostatný zdroj a protidôkaz musí byť viditeľný aj pri reporte.
	if !strings.Contains(body, `<section class="hypotheses">`) {
		t.Errorf("hypotézy sa majú renderovať aj keď je ReportHTML prítomný (issue #299: ungate)")
	}
	if !strings.Contains(body, "H1 text") {
		t.Errorf("hypotéza H1 chýba v tele (hyp-row karty sú samostatný zdroj, nie markdown)")
	}
	// confidence bar bol z detailu odstránený (holé % bez kontextu).
	if strings.Contains(body, "confidence-bar") {
		t.Errorf("detail nesie .confidence-bar — confidence percentá majú byť odstránené (issue #299 AK)")
	}
	// D7: report sa už nerenderuje ako raw <pre> (markdown → HTML, goldmark).
	if strings.Contains(body, "<pre") {
		t.Errorf("report sa NEMÁ renderovať ako raw <pre> (D7: markdown → HTML via goldmark)")
	}
}

// --- (4) 404: neznámy {id} ---

func TestGUIInvestigationDetail_404UnknownID(t *testing.T) {
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{}})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+guiTestInvestigationID, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávame 404 (neznámy id), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Investigation detail") {
		t.Errorf("404: chýba investigation detail view title")
	}
	if !strings.Contains(rec.Body.String(), "investigation not found") {
		t.Errorf("404: chýba Err banner 'investigation not found'")
	}
}

// --- (5) nil-seam degradácia: s.investigations == nil ⇒ 404 (úprimná absencia) ---

func TestGUIInvestigationDetail_NilSeamDegrades(t *testing.T) {
	s, store := newGUIInvestigationServer(t, nil) // žiadny čítací seam
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+guiTestInvestigationID, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávame 404 (nil seam, úprimná absencia), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "investigation data unavailable") {
		t.Errorf("404: chýba Err 'investigation data unavailable' (nil seam)")
	}
}

// --- (6) nekanonický {id} ⇒ 400 (pathCanonicalID, nie 404) ---

func TestGUIInvestigationDetail_NonCanonical400(t *testing.T) {
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{}})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/not-a-uuid", cookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávame 400 (nekanonický UUID), telo=%s", rec.Code, rec.Body.String())
	}
}

// --- (7) terminál bez reportu ⇒ sekcia „Report not available yet" ---

func TestGUIInvestigationDetail_TerminalNoReportDegrades(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		reps: map[string]ReportRow{}, // terminál ale report ešte nie je
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Report not available yet") {
		t.Errorf("terminál bez reportu: chýba honest 'Report not available yet' sekcia")
	}
}

// --- (7b) closed happy-path ⇒ verdikt viditeľný, nie „Pending" (DEC-1, #125) ---

// closed je GUI-done (guiInvestigationDone), takže verdict sekcia sa renderuje
// (GetReport volaný) a report sa zobrazí; „Pending" placeholder (neteeminál) sa
// NEobjaví. Toto je priama oprava #125 nálezu 3: dnes by closed → „Pending".
func TestGUIInvestigationDetail_ClosedVerdictVisible(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "closed")},
		reps: map[string]ReportRow{id: reportRow(id)},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("closed detail: status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// S3/P4b: dd "Root cause" = guiVerdictCauseText odstrihne úvodné "PROVEN · "
	// (status už nesie chip), zostane "verifier approved"; status chip nesie
	// guiVerdictClassify Label "RESOLVED" (PROVEN→RESOLVED). "root cause found" = report.
	for _, want := range []string{"RESOLVED", "verifier approved", "root cause found"} {
		if !strings.Contains(body, want) {
			t.Errorf("closed detail: telu chýba verdikt/report %q (done ⇒ verdict viditeľný)", want)
		}
	}
	// „Pending" je placeholder pre bežiace (neteeminál) investigácie — closed už nie.
	if strings.Contains(body, "Pending") {
		t.Errorf("closed detail: „Pending\" sa NEMÁ zobrazovať (closed je GUI-done, report existuje)")
	}
}

// --- (8) neteeminálny stav ⇒ „Pending", žiadny verdikt/report ---

func TestGUIInvestigationDetail_NonTerminalNoVerdict(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: invDetailRow(id, "investigating")},
		reps: map[string]ReportRow{id: reportRow(id)}, // report ignorovaný (neteeminál)
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Pending") {
		t.Errorf("neteeminál: chýba 'Pending' placeholder (report sa produkuje až v termináli)")
	}
	if strings.Contains(body, "root cause found") {
		t.Errorf("neteeminál: report sa NEMÁ renderovať kým investigation running")
	}
	// state label = fáza reťazca (statePhaseOf("investigating") = "agent")
	if !strings.Contains(body, "(agent)") {
		t.Errorf("neteeminál: chýba state label fázy '(agent)'")
	}
}

// --- (9) render-gating: feedback sekcia len pre editor+ ({{ if ge .Level 2 }}) ---

func TestGUIInvestigationDetail_FeedbackRenderGating(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, "reported"),
	}})

	// viewer: feedback sekcia sa NEMÁ renderovať.
	viewer := guiMint(t, store, LevelViewer, "v")
	recV := guiReq(t, s, http.MethodGet, "/investigations/"+id, viewer)
	if recV.Code != http.StatusOK {
		t.Fatalf("viewer: status = %d, očakávame 200", recV.Code)
	}
	if strings.Contains(recV.Body.String(), "Feedback") {
		t.Errorf("viewer: feedback sekcia sa NEMÁ renderovať pod viewerom (render-gating {{ if ge .Level 2 }})")
	}

	// editor: feedback sekcia prítomná.
	editor := guiMint(t, store, LevelEditor, "e")
	recE := guiReq(t, s, http.MethodGet, "/investigations/"+id, editor)
	if recE.Code != http.StatusOK {
		t.Fatalf("editor: status = %d, očakávame 200", recE.Code)
	}
	if !strings.Contains(recE.Body.String(), "Feedback") {
		t.Errorf("editor: chýba feedback sekcia (render-gating zlyhal)")
	}
}

// --- (9b) S7 (D8): done ⇒ details-wrapped form s 3 choice kartami + hx-post ---

// done investigácia (reported) pod editorom: feedback = collapsed <details>
// „Rate this investigation" + 3 choice karty (Confirmed/Incorrect/Partial,
// radio-backed) + corrected+note textarea; form = hx-post na tú istú route
// /investigations/{id}/feedback (hx-target #feedback-form, hx-swap outerHTML),
// action/method = no-JS 303 fallback.
func TestGUIInvestigationDetail_FeedbackDoneCardsAndHxPost(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, "reported"), // done (guiInvestigationDone)
	}})
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("done feedback: status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	// collapsed <details> (feedback-details) so summary + 3 choice karty (rádiový backing).
	for _, want := range []string{"feedback-details", "Rate this investigation",
		"choice-card", "Confirmed", "Incorrect", "Partial",
		`name="rating"`, `value="confirmed"`, `value="incorrect"`, `value="partial"`,
		"corrected_root_cause", "note", `id="feedback-form"`,
		`hx-post="/investigations/`, `hx-target="#feedback-form"`, `hx-swap="outerHTML"`} {
		if !strings.Contains(body, want) {
			t.Errorf("done feedback: telu chýba '%s' (S7: details+3 karty+hx-post; telo=%s)", want, body)
		}
	}
}

// --- (9c) S7: running ⇒ form skrytý/disabled s hintom (done-gate v UI) --------

// running (investigating, nie done) pod editorom: interaktívny feedback form sa
// NErenderuje (handler by inak vrátil 409 done-gate). Úprimný disabled hint
// (manuál §5.4 k stavu mlčí → disabled + hint).
func TestGUIInvestigationDetail_FeedbackRunningDisabled(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{byID: map[string]InvestigationRow{
		id: invDetailRow(id, "investigating"), // running (nie done)
	}})
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("running feedback: status = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	// žiadny interaktívny feedback form / choice karty / feedback hx-post (ešte nie
	// done); `feedback-details` = trieda špecifická pre feedback <details> (nie
	// layout user-menu).: running detail NESIE hx-post Stop formulára
	// (/cancel), preto sa neprítomnosť viaže na FEEDBACK routu, nie na akýkoľvek
	// hx-post — pôvodná širšia asercia by zamieňala dve rôzne akcie.
	for _, absent := range []string{"feedback-details", "choice-card", `id="feedback-form"`,
		`hx-post="/investigations/` + id + `/feedback"`} {
		if strings.Contains(body, absent) {
			t.Errorf("running feedback: '%s' sa NEMÁ renderovať (running nie je done; telo=%s)", absent, body)
		}
	}
	// úprimný disabled hint: feedback až po uzavretí investigácie.
	if !strings.Contains(body, "Feedback is available once the investigation closes") {
		t.Errorf("running feedback: chýba disabled hint (manuál §5.4, úprimný stav kým nie je done)")
	}
}

// ---- coverage: guiVerdictDisplay (D4, requirement #50 S2) ------------------------

// guiVerdictDisplay — prázdny verifier_verdict = preskočený ("" = agentloop skip):
// výsledok je len root_cause status, bez „verifier" prípony; prázdny status ⇒ „—".
func TestGUIVerdictDisplay_EmptyVerifierSkipped(t *testing.T) {
	if got := guiVerdictDisplay(ReportRow{RootCauseStatus: "PROVEN"}); got != "PROVEN" {
		t.Errorf("empty verifier: got %q, want \"PROVEN\" (verifier skipped, len status)", got)
	}
	if got := guiVerdictDisplay(ReportRow{}); got != "—" {
		t.Errorf("prázdny report: got %q, want „—\"", got)
	}
}

// guiVerdictDisplay — QuorumDegraded označí verdikt príponou „(provisional —
// degraded verification)" (úprimné značenie nedôveryhodného kvóra, nie tiché OK).
func TestGUIVerdictDisplay_QuorumDegradedProvisional(t *testing.T) {
	rep := ReportRow{RootCauseStatus: "PROVEN", VerifierVerdict: "approved", QuorumDegraded: true}
	want := "PROVEN · verifier approved (provisional — degraded verification)"
	if got := guiVerdictDisplay(rep); got != want {
		t.Errorf("quorum degraded: got %q, want %q", got, want)
	}
}

// ---- coverage: layers conflict warn-para (requirement, AK-1) -----------

// guiLayersConflict — helper table unit (zrkadlo TestGUIVerdictReason): nil/
// prázdny document, starý report bez poľa, {} aj neplatné JSON ⇒ false;
// layers_conflict=true ⇒ true; ne-bool hodnota ⇒ false (úprimná degradácia).
func TestGUILayersConflict(t *testing.T) {
	cases := []struct {
		name string
		doc  json.RawMessage
		want bool
	}{
		{"nil document", nil, false},
		{"prazdny document", json.RawMessage(``), false},
		{"empty object (stary report)", json.RawMessage(`{}`), false},
		{"stary report bez pola", json.RawMessage(`{"root_cause_status":"PROVEN"}`), false},
		{"layers_conflict true", json.RawMessage(`{"layers_conflict":true}`), true},
		{"layers_conflict false", json.RawMessage(`{"layers_conflict":false}`), false},
		{"ne-bool hodnota", json.RawMessage(`{"layers_conflict":"yes"}`), false},
		{"neplatny JSON", json.RawMessage(`{"layers_conflict":`), false},
	}
	for _, c := range cases {
		if got := guiLayersConflict(c.doc); got != c.want {
			t.Errorf("%s: guiLayersConflict = %v, want %v", c.name, got, c.want)
		}
	}
}

// Terminál s report.json nesúcim layers_conflict=true ⇒ warn-para
// role="alert" za degraded parou (honest warning, nie tiché OK); starý report
// bez poľa ⇒ žiadny warn (pôvodné správanie bez zmeny).
func TestGUIInvestigationDetail_LayersConflictWarnPara(t *testing.T) {
	id := guiTestInvestigationID
	inv, rep := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep.Document = json.RawMessage(`{"layers_conflict":true,"verdict_reason":"verifier approved but citation gate rejected 2 claims"}`)
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("layers conflict: status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `role="alert">`) || !strings.Contains(body, "Layers conflict — verifier approved but citation gate rejected claims") {
		t.Errorf("layers conflict: chýba warn-para s role=\"alert\" (issue #160/T-918 AK-1; telo=%s)", body)
	}

	// starý report bez layers_conflict ⇒ warn-para sa NErenderuje.
	inv2, rep2 := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep2.Document = json.RawMessage(`{"verdict_reason":"no citations"}`)
	s2, store2 := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv2},
		reps: map[string]ReportRow{id: rep2},
	})
	rec2 := guiReq(t, s2, http.MethodGet, "/investigations/"+id, guiMint(t, store2, LevelViewer, "v"))
	if rec2.Code != http.StatusOK {
		t.Fatalf("stary report: status = %d, očakávame 200", rec2.Code)
	}
	if strings.Contains(rec2.Body.String(), "Layers conflict") {
		t.Errorf("starý report bez layers_conflict nesmie renderovať warn-para (telo=%s)", rec2.Body.String())
	}
}

// ---- coverage: data-limited badge (requirement, AK-3) ------------------

// guiDataLimited / guiDataLimitedSources — helper tabuľka (zrkadlo
// TestGUILayersConflict): nil/prázdny document, starý report bez poľa, {} aj
// neplatné JSON ⇒ false / prázdne mená; ne-bool flag ⇒ false; legacy
// dokument (sources bez flagu — v1.0 cite-only tvar, ktorý v1.1 generátor už
// negeneruje) ⇒ flag false AJ tak mená parsované (flag riadi, sources sa
// neinferujú); flag true bez mien ⇒ true / prázdne (šablóna fallback bez
// zoznamu); položka bez mena sa vynechá.
func TestGUIDataLimited(t *testing.T) {
	cases := []struct {
		name    string
		doc     json.RawMessage
		flag    bool
		sources []string
	}{
		{"nil document", nil, false, nil},
		{"prazdny document", json.RawMessage(``), false, nil},
		{"empty object (stary report)", json.RawMessage(`{}`), false, nil},
		{"stary report bez poli", json.RawMessage(`{"root_cause_status":"UNRESOLVED"}`), false, nil},
		{"flag true + mena", json.RawMessage(`{"data_limited":true,"data_limited_sources":[{"name":"k8s_read","provenance":"attempt"},{"name":"db_select","provenance":"heuristic"}]}`), true, []string{"k8s_read", "db_select"}},
		{"flag false", json.RawMessage(`{"data_limited":false}`), false, nil},
		{"flag true bez mien", json.RawMessage(`{"data_limited":true}`), true, nil},
		{"legacy tvar (sources bez flagu)", json.RawMessage(`{"data_limited_sources":[{"name":"k8s_read","provenance":"heuristic"}]}`), false, []string{"k8s_read"}},
		{"ne-bool flag", json.RawMessage(`{"data_limited":"yes"}`), false, nil},
		{"sources ne-array", json.RawMessage(`{"data_limited":true,"data_limited_sources":"k8s_read"}`), true, nil},
		{"sources pokazena polozka", json.RawMessage(`{"data_limited":true,"data_limited_sources":[{"name":123}]}`), true, nil},
		{"prazdne meno sa vynecha", json.RawMessage(`{"data_limited":true,"data_limited_sources":[{"name":"","provenance":"attempt"},{"name":"db_select","provenance":"attempt"}]}`), true, []string{"db_select"}},
		{"neplatny JSON", json.RawMessage(`{"data_limited":`), false, nil},
	}
	for _, c := range cases {
		if got := guiDataLimited(c.doc); got != c.flag {
			t.Errorf("%s: guiDataLimited = %v, want %v", c.name, got, c.flag)
		}
		if got := guiDataLimitedSources(c.doc); !reflect.DeepEqual(got, c.sources) {
			t.Errorf("%s: guiDataLimitedSources = %v, want %v", c.name, got, c.sources)
		}
	}
}

// Terminál s report.json data_limited=true + menami zdrojov (provenance mix
// attempt/heuristic — v1.1: obe vetvy flag zapínajú) ⇒ badge role="alert"
// s natívnym tooltipom nesúcim mená (k8s_read, db_select); starý report bez
// poľa aj legacy dokument (sources bez flagu — v1.0 cite-only tvar; v1.1
// generátor ho už negeneruje) ⇒ badge sa NErenderuje (flag riadi, nie
// prítomnosť sources); flag=true bez mien ⇒ badge áno, tooltip bez zoznamu
// (úprimný fallback).
func TestGUIInvestigationDetail_DataLimitedBadge(t *testing.T) {
	id := guiTestInvestigationID

	// (a) flag true + mená zdrojov ⇒ badge + tooltip s menami.
	inv, rep := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep.Document = json.RawMessage(`{"data_limited":true,"data_limited_sources":[{"name":"k8s_read","provenance":"attempt"},{"name":"db_select","provenance":"heuristic"}]}`)
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
	})
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, guiMint(t, store, LevelViewer, "v"))
	if rec.Code != http.StatusOK {
		t.Fatalf("data limited: status = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data-limited") {
		t.Errorf("data limited: chýba badge 'data-limited' (issue #177/T-931 AK-3; telo=%s)", body)
	}
	if !strings.Contains(body, `title="UNRESOLVED due to missing sources: k8s_read, db_select"`) {
		t.Errorf("data limited: tooltip nemá čiarou oddelené mená zdrojov (telo=%s)", body)
	}

	// (b) starý report bez poľa ⇒ badge sa NErenderuje.
	inv2, rep2 := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep2.Document = json.RawMessage(`{"claims":2}`)
	s2, store2 := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv2},
		reps: map[string]ReportRow{id: rep2},
	})
	rec2 := guiReq(t, s2, http.MethodGet, "/investigations/"+id, guiMint(t, store2, LevelViewer, "v"))
	if rec2.Code != http.StatusOK {
		t.Fatalf("stary report: status = %d, očakávame 200", rec2.Code)
	}
	if strings.Contains(rec2.Body.String(), "data-limited") {
		t.Errorf("starý report bez data_limited nesmie renderovať badge (telo=%s)", rec2.Body.String())
	}

	// (c) legacy tvar (sources bez flagu — v1.0 cite-only; v1.1 generátor tento
	// tvar negeneruje, staré uložené dokumenty tolerujeme) ⇒ badge NIE
	// (flag riadi, nie prítomnosť sources).
	inv3, rep3 := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep3.Document = json.RawMessage(`{"data_limited_sources":[{"name":"k8s_read","provenance":"heuristic"}]}`)
	s3, store3 := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv3},
		reps: map[string]ReportRow{id: rep3},
	})
	rec3 := guiReq(t, s3, http.MethodGet, "/investigations/"+id, guiMint(t, store3, LevelViewer, "v"))
	if rec3.Code != http.StatusOK {
		t.Fatalf("legacy tvar: status = %d, očakávame 200", rec3.Code)
	}
	body3 := rec3.Body.String()
	if strings.Contains(body3, "data-limited") {
		t.Errorf("legacy dokument nesmie zapnúť badge — flag riadi, nie sources (telo=%s)", body3)
	}
	if strings.Contains(body3, "k8s_read") {
		t.Errorf("legacy dokument: mená zdrojov sa nesmú objaviť (badge je jediný vynášač; telo=%s)", body3)
	}

	// (d) flag true, žiadne mená ⇒ badge áno + tooltip bez zoznamu (graceful).
	inv4, rep4 := reportMarkdownInv(id, "reported", "UNRESOLVED", 0.4, "# Root cause")
	rep4.Document = json.RawMessage(`{"data_limited":true}`)
	s4, store4 := newGUIInvestigationServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv4},
		reps: map[string]ReportRow{id: rep4},
	})
	rec4 := guiReq(t, s4, http.MethodGet, "/investigations/"+id, guiMint(t, store4, LevelViewer, "v"))
	if rec4.Code != http.StatusOK {
		t.Fatalf("bez mien: status = %d, očakávame 200", rec4.Code)
	}
	body4 := rec4.Body.String()
	if !strings.Contains(body4, "data-limited") {
		t.Errorf("flag=true bez mien: badge musí ostať (flag riadi; telo=%s)", body4)
	}
	if !strings.Contains(body4, `title="UNRESOLVED due to missing sources"`) {
		t.Errorf("flag=true bez mien: tooltip bez visiaceho zoznamu (úprimný fallback; telo=%s)", body4)
	}
}

// ---- coverage: guiInvestigationDetailPayload — jadro err → 500 (requirement #50 S2)

// GetInvestigation chyba (nie neznalosť) ⇒ 500 jadra s Err, nie 404.
func TestGUIInvestigationDetailPayload_GetInvestigationErr500(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID:   map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		getErr: errTestRead,
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GetInvestigation err: status = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "could not be read") {
		t.Errorf("500 jadra: chýba Err 'investigation could not be read' (telo=%s)", rec.Body.String())
	}
}

// Sekundárne čítania (hypotézy/dôkazy/report) zlyhajú ⇒ degradujú sa na „—",
// jadro (investigácia) sa vykreslí naďalej (úprimne parciálne, nie 500).
func TestGUIInvestigationDetailPayload_SecondaryReadErrorsDegrade(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIInvestigationServer(t, &fakeInvDetail{
		byID:   map[string]InvestigationRow{id: invDetailRow(id, "reported")},
		reps:   map[string]ReportRow{id: reportRow(id)},
		hyps:   []HypothesisRow{{ID: "h1", Ord: 1, Text: "H1 text", Status: "PROVEN"}},
		evs:    []EvidenceRow{{ID: "e1", Tool: "grep", Query: "error"}},
		hypErr: errTestRead, evErr: errTestRead, repErr: errTestRead,
	})
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("sekundárne err: status = %d, očakávame 200 (jadro ide ďalej), telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "H1 text") {
		t.Errorf("hypErr: hypotéza sa NEMÁ vykresliť pri chybe ListHypotheses (úprimná degradácia)")
	}
	if strings.Contains(body, "grep") {
		t.Errorf("evErr: dôkaz sa NEMÁ vykresliť pri chybe ListEvidence (úprimná degradácia)")
	}
	if !strings.Contains(body, "Report not available yet") {
		t.Errorf("repErr: zlyhanie GetReport ⇒ sekcia 'Report not available yet' (degradované, nie 500)")
	}
}

// ---- coverage: handleGUIInvestigationStream (requirement #50 S3) -----------------

// nil čítací seam investigácií ⇒ 500 (defenzíva; route je registrovaná cez stream
// seam, ale lookup nemá čím spraviť — úprimná absencia, nie 404).
func TestGUIInvestigationStream_NilReader500(t *testing.T) {
	id := testStreamInvID
	s, store := newGUIStreamServer(t, newFakeStreamSource(), nil) // investigations seam = nil
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id+"/stream", viewer)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("nil reader stream: status = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
}

// GetInvestigation chyba ⇒ 500 (plain problem+json, SSE transport, nie HTML).
func TestGUIInvestigationStream_GetInvestigationErr500(t *testing.T) {
	id := testStreamInvID
	s, store := newGUIStreamServer(t, newFakeStreamSource(),
		&fakeInvDetail{byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")}, getErr: errTestRead})
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id+"/stream", viewer)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("stream GetInvestigation err: status = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
}

// Neplatný after_event (nie celé číslo >= -1) ⇒ 400 (recyklovaný parseStreamAfter,
// rovnaký režim ako api/v1 stream — TestGUIStream_GuardsAndIDGates nekanonický route).
func TestGUIInvestigationStream_ParseStreamAfterInvalid400(t *testing.T) {
	id := testStreamInvID
	s, store := newGUIStreamServer(t, newFakeStreamSource(),
		&fakeInvDetail{byID: map[string]InvestigationRow{id: invDetailRow(id, "reported")}})
	viewer := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+id+"/stream?after_event=abc", viewer)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("parseStreamAfter invalid: status = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
}

// ---- coverage: handleGUIInvestigationFeedback (requirement #50 S4) ---------------

// Nekanonický {id} ⇒ 400 (pathCanonicalID), detail stránka späť s bannerom.
func TestGUIInvestigationFeedback_NonCanonicalID400(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), &fakeInvestigationFeedbackStore{})
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiFeedbackReq(t, s, "/investigations/not-a-uuid/feedback", guiRatingConfirmed, editor,
		guiDetailReferer(id))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nekanonický id feedback: status = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
}

// Malformed formulár (neplatné %% escape) ⇒ ParseForm zlyhá ⇒ 400 + re-render detailu.
func TestGUIInvestigationFeedback_ParseFormMalformed400(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), &fakeInvestigationFeedbackStore{})
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), "x=%zz", editor, guiDetailReferer(id))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed form: status = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Investigation detail") {
		t.Errorf("malformed form: očakávame re-render detail stránky späť s bannerom")
	}
}

// nil feedback seam (cesta registrovaná cez WithInvestigationFeedbackStore v NewServer,
// ale schopnosť odmontovaná po ňom) ⇒ 500: defenzívna úprimná absencia, handler beží,
// seam chýba (nie 404 — route existuje, rovnaký dôvod ako guiRenderInvestigationActionFailure).
func TestGUIInvestigationFeedback_NilSeam500(t *testing.T) {
	id := guiTestInvestigationID
	s, store := newGUIFeedbackServer(t, feedbackTerminalInv(id, guiStateReported), &fakeInvestigationFeedbackStore{})
	s.feedback = nil // route ostáva registrovaná; handler narazí na chýbajúci seam
	editor := guiMint(t, store, LevelEditor, "e")
	rec := guiFeedbackReq(t, s, guiFeedbackURL(id), guiRatingConfirmed, editor, guiDetailReferer(id))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("nil feedback seam: status = %d, očakávame 500, telo=%s", rec.Code, rec.Body.String())
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4/4 sonar-fixpack: coverage vetvy — guiVerdictDisplay empty-verifier + quorum-degraded, guiInvestigationDetailPayload GetInvestigation err→500 + sekundárne read err→degradácia, handleGUIInvestigationStream nil-reader→500/GetInvestigation err→500/parseStreamAfter invalid→400, handleGUIInvestigationFeedback non-canonical id→400/malformed form→400/nil seam→500; fakeInvDetail rozšírený o getErr/hypErr/evErr/repErr injektory)
// Modified by AI Kilo, used model litellm/ornith-1.5 (#125 nález 3 S1/8 (DEC-1): TestGUIInvestigationDetail_ClosedVerdictVisible — closed happy-path ⇒ verdict/render viditeľný (PROVEN + verifier approved + report), „Pending\" neprítomný (done predicate, nie len terminál))
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D7/S6: TestGUIInvestigationDetail_RenderOkWithReport/ClosedVerdictVisible/NonTerminalNoVerdict aktualizované z "# Report" raw-pre na vykastrovaný report + žiadny <pre>; nový gui_report_markdown_test.go — guiRenderReportMarkdown (<script> inertný, javascript: URL neutralizovaná, hlavičky/odseky/odkazy sanitizované), guiVerdictClassify (RESOLVED/UNRESOLVED/FAILED), guiConfidencePct (nil→0/0.87→87/clamp), TestGUIInvestigationDetail_VerdictBlockResolved/Unresolved/Failed (verdict-chip + confidence bar + vykastrovaný report, žiadny raw <pre>))
// Modified by AI Kilo, used model litellm/ornith-1.5 (GUI P2 D8/S7 (MR-2 stacked, branch feat/128-gui-p2-screens): feedback render testy — TestGUIInvestigationDetail_FeedbackDoneCardsAndHxPost (done editor ⇒ details+summary „Rate this investigation"+3 choice karty Confirmed/Incorrect/Partial+corrected_root_cause/note+id=feedback-form + hx-post/hx-target/hx-swap na tú istú route) + TestGUIInvestigationDetail_FeedbackRunningDisabled (running editor ⇒ žiadny feedback-details/choice-card/id=feedback-form/hx-post, úprimný disabled hint „Feedback is available once the investigation closes"); feedback-details trieda = špecifická pre feedback, nie layout user-menu <details>)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
