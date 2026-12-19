// GUI P2 S4 (D5) render testy — sekcia „Investigations history" v
// problem detail (§5.3): zoznam investigácií viazaných na kôp problému
// (join cez cluster_id, guiProblemInvestigations = ListInvestigations{ProblemID},
// GUI-path-only, ten istý seam čo guiRecentlyFinished). Overené cez full ServeHTTP
// router s fake seamami (guiE2EServer). Riadok = iid (mono) + state chip + verdict
// (guiInvestigationVerdict: running⇒"Pending", done⇒root_cause_status·verifier) +
// started/finished čas + →detail odkaz (/investigations/{iid}, navigačná medzera
// problém→investigácia). Žiadne nové seamy — recyklované čítacie seamy z
// gui_e2e_test.go.
package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// S4 (§5.3): problem detail (viewer) pre problém s kôpou + investigáciami
// (fixture: ctProblemID(0) → ctClusterID(0) má ctInvID(0) queued, ctInvID(1)
// investigating, ctInvID(2) reported/PROVEN) — história sa vykreslí s 3 riadkami,
// každý s detail linkom, state chipom a verdictom (running⇒Pending, done⇒PROVEN).
func TestGUIE2E_S4_InvestigationsHistoryRenders(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	id := ctProblemID(0)

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// nadpis sekcie
	if !strings.Contains(body, "Investigations history") {
		t.Errorf("detail: chýba sekcia Investigations history (docs/07 §5.3), telo=%s", body)
	}
	// 3 investigácie kopy ctClusterID(0) ⇒ 3 detail linky /investigations/{iid}
	// v sekcii histórie. Bočný panel (UI-9) nesie vlastný inline odkaz
	// na poslednú investigáciu, preto sa počíta len časť tela od nadpisu sekcie —
	// test ostáva presný na históriu (3 riadky), nie na počet odkazov na stránke.
	history := body
	if i := strings.Index(body, "Investigations history"); i >= 0 {
		history = body[i:]
	}
	n := strings.Count(history, `href="/investigations/`)
	if n != 3 {
		t.Errorf("history: očakávame 3 detail linky (/investigations/{iid}), dostali sme %d", n)
	}
	for _, invID := range []string{ctInvID(0), ctInvID(1), ctInvID(2)} {
		if !strings.Contains(body, `/investigations/`+invID) {
			t.Errorf("history: chýba detail link pre investigáciu %s", invID)
		}
	}
	// →detail text + iid (mono code) viditeľné
	if !strings.Contains(body, "→ detail") {
		t.Errorf("history: chýba →detail odkaz na investigáciu")
	}
	// state chipy per riadok (state-{state}, CSS alias farba)
	for _, want := range []string{`chip state-queued`, `chip state-investigating`, `chip state-reported`} {
		if !strings.Contains(body, want) {
			t.Errorf("history: chýba state chip %q", want)
		}
	}
}

// S4 (§5.3): verdict mapping — bežiace investigácie ukazujú „Pending" (nie
// terminálny verdikt), done investigácia (reported) ukazuje zložený verdikt
// root_cause_status · verifier (guiInvestigationVerdict, done-semantika S1).
func TestGUIE2E_S4_InvestigationsVerdictMapping(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	id := ctProblemID(0)

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} viewer = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	// running (queued/investigating) ⇒ Pending
	if !strings.Contains(body, "Pending") {
		t.Errorf("history: running investigácia nemá verdict \"Pending\" (guiInvestigationVerdict done-predicate)")
	}
	// done (reported, PROVEN/confirmed z fixture) ⇒ zložený verdikt
	if !strings.Contains(body, "PROVEN") || !strings.Contains(body, "· verifier confirmed") {
		t.Errorf("history: done investigácia nemá verdikt PROVEN · verifier confirmed (guiVerdictDisplay z InvestigationRow), telo=%s", body)
	}
	// časy: started/finished stĺpce (guiTime) — reported má FinishedAt, queued nie
	if !strings.Contains(body, "Started (UTC)") || !strings.Contains(body, "Finished (UTC)") {
		t.Errorf("history: chýbajú stĺpce Started/Finished (guiTime časy)")
	}
}

// S4 (§5.3): prázdny stav — problém bez korelačnej kopy (fixture: ctProblemID(2)
// nemá entry v clust mape ⇒ guiProblemDetailPayload.Investigations zostáva nil)
// vykreslí úprimnú „—" sekciu, nie crash ani 500.
func TestGUIE2E_S4_InvestigationsHistoryEmptyState(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	id := ctProblemID(2) // fp-gamma, resolved, bez kopy

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// sekcia prítomná, ale s úprimným prázdnym stavom (nie tabuľka s riadkami)
	if !strings.Contains(body, "Investigations history") {
		t.Errorf("detail: chýba nadpis Investigations history (sekcia sa má vykresliť aj prázdna)")
	}
	if !strings.Contains(body, "No investigations for this problem") {
		t.Errorf("detail: prázdny problém nemá úprimný stav \"No investigations for this problem (—)\"")
	}
	if strings.Contains(body, `href="/investigations/`) {
		t.Errorf("detail: prázdny problém nemá detail linky investigácií (má byť empty state)")
	}
}

// bannerInvDoc — report.json Document pre banner testy (UI-14): claims
// (text + evidence_ids), data_coverage (ratio + sources), verdict_reason a
// verifier_verdict — presne tie polia, z ktorých banner derivuje cause-vetu,
// „citácie overené x/y" a coverage. Shape je zrkadlom producera report.json
// (agentloop FinalReport), api ho číta lokálnym minimálnym mirror structom.
func bannerInvDoc(evidenceID, claimText string) json.RawMessage {
	return json.RawMessage(`{"claims":[{"text":"` + claimText + `","evidence_ids":["` + evidenceID + `"]}],` +
		`"data_coverage":{"ratio":1.0,"sources":[{"tool":"orbit_query","status":"ok"}]},` +
		`"verdict_reason":"connection pool exhausted na 192.0.2.9",` +
		`"verifier_verdict":"approved"}`)
}

// TestInvestigationBannerHasCauseAndTwoAxes — UI-14 AK (TDD)
// verdict banner nesie DVE osi (procesný stav = inv-badge ZVLÁŠŤ od verdiktu =
// inv-verdict-chip), dôvod verdiktu vetou („Prečo PROVEN (1 veta):" + prvý claim),
// certainty riadok s piatimi komponentmi (survivors, eliminácie s protidôkazom,
// citácie overené, coverage, verifier) a hypotézy s protidôkazom. Holé confidence
// percento (starý .confidence-bar blok) sa už NESMIE renderovať — % smie byť len
// pri coverage. Stepper patrí NAD obsah (index banner < index stepper), aby stav
// behu bol viditeľný bez skrolovania (nález C z prototypu QA).
func TestInvestigationBannerHasCauseAndTwoAxes(t *testing.T) {
	id := guiTestInvestigationID
	const (
		evID      = "00000000-0000-7000-8000-000000001325"
		claimText = "Zlyhanie api-gw v dôsledku vyčerpania connection poolu na 192.0.2.9."
		survivor  = "Connection pool api-gw je vyčerpaný."
		elimText  = "Node 192.0.2.9 je mimo siete."
		elimWhy   = "node odpovedal na health check do 20 ms"
	)
	inv := invDetailRow(id, "reported")
	rep := ReportRow{
		ID: "rep-" + id, InvestigationID: id, RootCauseStatus: "PROVEN",
		Markdown: "# Root cause\n\nconnection pool exhausted",
		Document: bannerInvDoc(evID, claimText), VerifierVerdict: "approved",
		CreatedAt: testT0,
	}
	fake := &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
		hyps: []HypothesisRow{
			{ID: "h-1", Ord: 1, Text: survivor, Status: "PROVEN", EvidenceIDs: []string{evID}},
			{ID: "h-2", Ord: 2, Text: elimText, Status: "ELIMINATED", EvidenceIDs: []string{evID},
				Reason: elimWhy, EliminatedBy: []string{evID}, QuotedEvidence: []string{"api-gw neodpovedal na health check"}},
		},
		evs: []EvidenceRow{{ID: evID, Tool: "orbit_query", Query: "flow=availability AND ip=192.0.2.9",
			Ts: testT0, ResultHash: "gui-m7-seed-evidence-hash-25"}},
	}
	s, store := guiDetailE2EServer(t, fake, newFakeStreamSource(), &fakeInvestigationFeedbackStore{})
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// (a) banner existuje.
	if !strings.Contains(body, `data-testid="inv-banner"`) {
		t.Errorf("chýba data-testid=\"inv-banner\" (verdict banner hore, issue #299 AK)")
	}
	// (b) dve osi: verdikt chip + PROCESNÝ stav badge ako samostatné prvky.
	if !strings.Contains(body, `data-testid="inv-verdict-chip"`) {
		t.Errorf("chýba data-testid=\"inv-verdict-chip\" (veľký verdikt chip)")
	}
	if !strings.Contains(body, `data-testid="inv-badge"`) {
		t.Errorf("chýba data-testid=\"inv-badge\" (procesný stav = druhá os, nesmie splynúť s verdiktom)")
	}
	// (c) kauzálna veta s dôvodom (prvý claim report.json).
	if !strings.Contains(body, `data-testid="banner-cause"`) {
		t.Errorf("chýba data-testid=\"banner-cause\" (dôvod verdiktu vetou)")
	}
	if !strings.Contains(body, "Why PROVEN (1 sentence):") {
		t.Errorf("chýba label „Prečo PROVEN (1 veta):\" v banner-cause")
	}
	if !strings.Contains(body, claimText) {
		t.Errorf("banner-cause nenesie claim text z report.json (%q)", claimText)
	}
	// (d) certainty riadok — všetkých päť komponentov.
	if !strings.Contains(body, `data-testid="banner-certainty"`) {
		t.Errorf("chýba data-testid=\"banner-certainty\" (certainty riadok)")
	}
	for _, want := range []string{
		"survivors 1",
		"eliminations with counter-evidence 1/1",
		"citations verified 1/1",
		"verifier approved",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("banner-certainty neobsahuje %q", want)
		}
	}
	if !strings.Contains(body, `data-testid="coverage-value">100 %`) {
		t.Errorf("chýba coverage komponent (data-testid=\"coverage-value\">100 %%) v certainty riadku")
	}
	if n := strings.Count(body, `data-testid="coverage-value"`); n < 2 {
		t.Errorf("coverage-value = %d výskytov, očakávame banner + Beh panel (≥2)", n)
	}
	// (e) žiadne holé confidence percento (odstránený starý .confidence-bar blok).
	if strings.Contains(body, "confidence-bar") {
		t.Errorf("telo stále renderuje .confidence-bar (holé %% bez kontextu — issue #299 AK)")
	}
	if strings.Contains(body, `data-testid="confidence"`) {
		t.Errorf("telo nesie data-testid=\"confidence\" (confidence nie je kontrakt banneru)")
	}
	// (f) hypotézy: každá vyradená má NEprázdny protidôkaz + počet citácií.
	if !strings.Contains(body, `data-testid="hyp-row"`) {
		t.Errorf("chýba data-testid=\"hyp-row\" (hypotézy sú samostatné riadky, nie gated na ReportHTML)")
	}
	if !strings.Contains(body, `data-testid="hyp-cits"`) {
		t.Errorf("chýba data-testid=\"hyp-cits\" (počet citácií hypotézy)")
	}
	const ceMarker = `data-testid="counter-evidence">`
	ce := strings.Index(body, ceMarker)
	if ce < 0 {
		t.Fatalf("eliminated hypotéza nemá data-testid=\"counter-evidence\" (AK: každý ELIMINATED má protidôkaz)")
	}
	rest := body[ce+len(ceMarker):]
	if end := strings.Index(rest, "<"); end <= 0 || strings.TrimSpace(rest[:end]) == "" {
		t.Errorf("counter-evidence je prázdny (AK: non-empty na každom ELIMINATED riadku)")
	}
	// (g) stepper je NAD obsahom — banner (a teda aj stepper) hore, before-fold.
	if !strings.Contains(body, `data-testid="inv-stepper"`) {
		t.Errorf("chýba data-testid=\"inv-stepper\" (stepper hore, nález C)")
	}
	bi := strings.Index(body, `data-testid="inv-banner"`)
	si := strings.Index(body, `data-testid="inv-stepper"`)
	if bi < 0 || si < 0 || bi > si {
		t.Errorf("poradie banner(%d) → stepper(%d): stepper musí nasledovať banner (hore, nie na dne)", bi, si)
	}
	// Beh panel = pravý stĺpec (model/verifier/tokeny/volania/trvanie/coverage).
	if !strings.Contains(body, `data-testid="beh-panel"`) {
		t.Errorf("chýba data-testid=\"beh-panel\" (pravý stĺpec Beh)")
	}
	// Issue #314: EN label stĺpca volaní — SK „Volania / budget" je preč.
	if !strings.Contains(body, "<dt>Calls / budget</dt>") {
		t.Errorf("Beh panel nemá EN label <dt>Calls / budget</dt> (issue #314)")
	}
}

// TestInvestigationBannerFallbacksWithoutClaims — UI-14 honestita
// report.json bez claims/data_coverage (starý alebo prázdny dokument) ⇒ banner
// nesmie vymýšľať vetu ani číslo: cause = úprimná veta z root_cause_status,
// citácie 0/0, coverage „—". Vyradená hypotéza bez ULOŽENÉHO protidôkazu
// (žiadne quoted_evidence/eliminated_by/reason) ⇒ certainty ukáže 0/1 a riadok
// nesie úprimné „protidôkaz neuložený (—)" — text nie je prázdny, ale NEPOČÍTA
// sa ako podložený. Terminál bez reportu ⇒ banner sa vôbec nerenderuje.
func TestInvestigationBannerFallbacksWithoutClaims(t *testing.T) {
	id := guiTestInvestigationID
	inv := invDetailRow(id, "reported")
	rep := ReportRow{
		ID: "rep-" + id, InvestigationID: id, RootCauseStatus: "PROVEN",
		Markdown: "# Root cause", Document: json.RawMessage(`{}`),
		VerifierVerdict: "approved", CreatedAt: testT0,
	}
	fake := &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv},
		reps: map[string]ReportRow{id: rep},
		hyps: []HypothesisRow{{ID: "h-9", Ord: 1, Text: "Bez uloženého protidôkazu.", Status: "ELIMINATED"}},
	}
	s, store := guiDetailE2EServer(t, fake, newFakeStreamSource(), &fakeInvestigationFeedbackStore{})
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, guiE2EDetailURL(id), viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Report has no claim text — root cause status PROVEN.") {
		t.Errorf("banner-cause nemá úprimnú fallback vetu pri reporte bez claims (issue #299 honestita)")
	}
	for _, want := range []string{"citations verified 0/0", "eliminations with counter-evidence 0/1"} {
		if !strings.Contains(body, want) {
			t.Errorf("banner-certainty nemá úprimný komponent %q", want)
		}
	}
	if !strings.Contains(body, `data-testid="coverage-value">—`) {
		t.Errorf("coverage bez data_coverage.ratio má byť „—\" (nikdy vymyslené číslo)")
	}
	if !strings.Contains(body, "counter-evidence not stored (—)") {
		t.Errorf("eliminovaná hypotéza bez protidôkazu nemá úprimný fallback text")
	}
	// Terminál bez reportu: banner nie je (sekcia „Report not available yet").
	s2, store2 := guiDetailE2EServer(t, &fakeInvDetail{
		byID: map[string]InvestigationRow{id: inv}, reps: map[string]ReportRow{},
	}, newFakeStreamSource(), &fakeInvestigationFeedbackStore{})
	viewer2 := guiMint(t, store2, LevelViewer, "v")
	rec2 := guiReq(t, s2, http.MethodGet, guiE2EDetailURL(id), viewer2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET detail (bez reportu) = %d, očakávame 200", rec2.Code)
	}
	body2 := rec2.Body.String()
	if strings.Contains(body2, `data-testid="inv-banner"`) {
		t.Errorf("terminál bez reportu nemá renderovať banner (chýba verdikt — žiadne vymýšľanie)")
	}
	if !strings.Contains(body2, "Report not available yet") {
		t.Errorf("terminál bez reportu má úprimný placeholder „Report not available yet\"")
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
