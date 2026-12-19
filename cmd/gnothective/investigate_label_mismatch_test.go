// AK-3 (P-3) — label_mismatch repair-turn: claim používa v PRESNOM
// selektore `{label="value"}` hodnotu, ktorá nie je vo výsledku
// loki_label_values(label). Precondition v cmd adaptéri (single-source) vráti
// claim na prepis s návodom namiesto hard-rejectu (merane by zrazil 8/14
// PROVEN). Testy: adapter unit (hint + negatíva) a corpus-driven beh na
// zamrznutom 70f5bcb8 (READ-ONLY, SHA-pinned — pitfall note).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// lmWrongSelector — hodnota, ktorá v loki_label_values(app) NIE je.
	lmWrongSelector = `{app="demo-pp-input-schema"}`
	// lmGoodSelector — hodnota, ktorá v loki_label_values(app) JE.
	lmGoodSelector = `{app="sidekiq"}`
	// lmLabelValuesText — zoznam hodnôt labelu app (riadok na hodnotu).
	lmLabelValuesText = "event-exporter\ngitaly\nsidekiq\nwebservice"
	// lmNearMissQuote — nepresný citát (gate excerpt krok FAILne); claim text
	// nesie zlý selektor, takže sa uplatní P-3 precondition.
	lmNearMissQuote = `0 entries for {app="demo-pp-input-schema"} in the window`
)

// lmEvidenceRaw — jsonb obálka loki_query prázdneho výsledku (echo selektora).
func lmEvidenceRaw() []byte {
	return []byte(`{"text":` + strconv.Quote(`0 entries for `+lmWrongSelector+
		` in from 2026-10-21T12:15:00Z to 2026-10-21T12:50:00Z`) + `,"empty":true}`)
}

// labelMismatchFixture — sink nad dvoma evidence riadkami: loki_query (zlý
// selektor v query aj v raw echu) + loki_label_values(app) s reálnymi
// hodnotami. Vráti sink, investigation id a ids oboch dôkazov.
func labelMismatchFixture(t *testing.T) (*reportSinkAdapter, string, string, string) {
	t.Helper()
	invID := store.NewID().String()
	queryID := store.NewID().String()
	valuesID := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, queryID), Tool: toolLokiQuery, Query: lmWrongSelector, RawResult: lmEvidenceRaw()},
		{ID: mustUUID(t, valuesID), Tool: toolLokiLabelValues, Query: `{"label":"app"}`,
			RawResult: []byte(`{"text":` + strconv.Quote(lmLabelValuesText) + `}`)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	return sink, invID, queryID, valuesID
}

// labelMismatchHints — hinty pre jeden claim s daným textom (gate FAIL cez
// near-miss citát; claim cituje loki_query dôkaz).
func labelMismatchHints(t *testing.T, claimText string) []agentloop.GateRepairHint {
	t.Helper()
	sink, invID, queryID, _ := labelMismatchFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "label probe"},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{queryID},
			QuotedEvidence: []string{lmNearMissQuote},
		}},
	}
	_, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if passed {
		t.Fatal("passed=true, čakám false (near-miss citát FAILne gate)")
	}
	return hints
}

// labelHints — len hinty s reason label_mismatch.
func labelHints(hints []agentloop.GateRepairHint) []agentloop.GateRepairHint {
	out := make([]agentloop.GateRepairHint, 0, len(hints))
	for _, h := range hints {
		if h.Reason == labelMismatchRepairReason {
			out = append(out, h)
		}
	}
	return out
}

// TestAK3a_LabelMismatchHint — AK-3: zlý label v presnom selektore → JEDEN
// hint s reason label_mismatch, excerpt = loki_label_values zoznam,
// deterministické náhrady iba z TOHO ISTÉHO výsledku (single-source).
func TestAK3a_LabelMismatchHint(t *testing.T) {
	hints := labelMismatchHints(t, `0 entries for `+lmWrongSelector+` in the window`)
	lm := labelHints(hints)
	if len(lm) != 1 {
		t.Fatalf("label_mismatch hintov=%d (všetkých %d), čakám 1", len(lm), len(hints))
	}
	h := lm[0]
	if h.ClaimIndex != 0 {
		t.Fatalf("ClaimIndex=%d, čakám 0", h.ClaimIndex)
	}
	if h.EvidenceID == "" || !strings.Contains(h.EvidenceExcerpt, "sidekiq") {
		t.Fatalf("EvidenceID=%q excerpt=%q, čakám loki_label_values riadok so zoznamom hodnôt", h.EvidenceID, h.EvidenceExcerpt)
	}
	if h.LabelRewrite == nil {
		t.Fatal("LabelRewrite=nil, čakám deterministický prepis selektora")
	}
	if h.LabelRewrite.Selector != lmWrongSelector {
		t.Fatalf("Selector=%q, čakám %q", h.LabelRewrite.Selector, lmWrongSelector)
	}
	if len(h.LabelRewrite.Replacements) == 0 {
		t.Fatal("Replacements prázdne, čakám selektory z existujúcich hodnôt")
	}
	for _, repl := range h.LabelRewrite.Replacements {
		if !strings.HasPrefix(repl, `{app="`) || strings.Contains(repl, "demo-pp-input-schema") {
			t.Fatalf("replacement %q, čakám iba existujúce hodnoty labelu app", repl)
		}
	}
	if !contains(h.LabelRewrite.Replacements, lmGoodSelector) {
		t.Fatalf("Replacements=%v, čakám %q", h.LabelRewrite.Replacements, lmGoodSelector)
	}
}

// TestAK3a_LabelMismatchNegatives — AK-3 negatíva: existujúca hodnota,
// nepresné selektory (regex, bez úvodzoviek, viac párov) a chýbajúci
// loki_label_values riadok hint NEVYTVORIA.
func TestAK3a_LabelMismatchNegatives(t *testing.T) {
	cases := map[string]string{
		"existujúca hodnota": `0 entries for ` + lmGoodSelector + ` in the window`,
		"regex matcher":      `0 entries for {app=~"gnotheia.*"} in the window`,
		"bez úvodzoviek":     `0 entries for {app=demo-pp-input-schema} in the window`,
		"viac párov":         `0 entries for {app="x",namespace="y"} in the window`,
		"iný label":          `0 entries for {pod="nope-0"} in the window`,
		"žiadny selector":    `0 entries for demo-pp-input-schema in the window`,
	}
	for name, claimText := range cases {
		t.Run(name, func(t *testing.T) {
			if lm := labelHints(labelMismatchHints(t, claimText)); len(lm) != 0 {
				t.Fatalf("label_mismatch hintov=%d pre %q, čakám 0 (len presné selektory s chýbajúcou hodnotou)", len(lm), claimText)
			}
		})
	}
}

// TestAK3a_LabelMismatchPassClaimFlagNoHint — P-3 rezíduum (note
// 7344), INVERZIA pôvodného TestAK3a_LabelMismatchPassClaimNoHint: detekcia
// label-mismatchu beží AJ na PASS claimoch, ale PASS claim NIKDY nedostane
// repair hint (žiadny repair turn, žiadna spotreba repair budgetu) — jeho
// povrchom je report-only flag label_mismatch_pass, viditeľný per claim v
// report.json. Verdict ani evidence sa nemenia (gate ostáva PASS).
func TestAK3a_LabelMismatchPassClaimFlagNoHint(t *testing.T) {
	sink, invID, queryID, _ := labelMismatchFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "label probe"},
		Claims: []agentloop.Claim{{
			Text:           `0 entries for ` + lmWrongSelector + ` in the window`,
			EvidenceIDs:    []string{queryID},
			QuotedEvidence: []string{"0 entries for"},
		}},
	}
	gated, passed, hints := sink.GateWithRepair(context.Background(), invID, rep)
	if !passed {
		t.Fatalf("passed=false (hints=%d), čakám true (verbatim citát prejde)", len(hints))
	}
	if len(hints) != 0 {
		t.Fatalf("hints=%d pri gate-PASS, čakám 0 (PASS nikdy repair hint/turn)", len(hints))
	}
	if len(gated.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (PASS claim ostáva)", len(gated.Claims))
	}
	if !gated.Claims[0].LabelMismatchPass {
		t.Fatal("LabelMismatchPass=false, čakám true (PASS claim so zlým labelom nesie report-only flag)")
	}
	// Draft volajúceho zostáva nedotknutý — repair turn marshal-uje draft do
	// modelu, takže flag patrí LEN gated reportu (prompt byte-contract).
	if rep.Claims[0].LabelMismatchPass {
		t.Fatal("draft claim nesie label_mismatch_pass — flag patrí len gated reportu")
	}
	raw, err := json.Marshal(gated)
	if err != nil {
		t.Fatalf("marshal gated report: %v", err)
	}
	if !strings.Contains(string(raw), `"label_mismatch_pass":true`) {
		t.Fatalf("report JSON neobsahuje per-claim flag label_mismatch_pass: %s", raw)
	}
}

// --- corpus-driven (READ-ONLY, SHA-pinned) ----------------------------------

// lmCorpusDir — zamrznutý korpus z cmd/gnothective (repo root = ../../).
const lmCorpusDir = "../../tools/claim-audit/golden"

// lmCorpusClaim — minimálny tvar claimu zmrazeného reportu.
type lmCorpusClaim struct {
	Text           string   `json:"text"`
	EvidenceIDs    []string `json:"evidence_ids"`
	QuotedEvidence []string `json:"quoted_evidence"`
}

// lmCorpusFile — minimálny tvar korpusového súboru (claims + evidence).
type lmCorpusFile struct {
	Report struct {
		JSON struct {
			Claims []lmCorpusClaim `json:"claims"`
		} `json:"json"`
	} `json:"report"`
	Evidence []struct {
		ID        string          `json:"id"`
		Tool      string          `json:"tool"`
		Query     string          `json:"query"`
		RawResult json.RawMessage `json:"raw_result"`
	} `json:"evidence"`
}

// loadLabelMismatchCorpus — prečíta 70f5bcb8 READ-ONLY a overí SHA-256 proti
// manifestu (pitfall note: korpus sa nikdy nezapisuje ani nedumpuje).
func loadLabelMismatchCorpus(t *testing.T) lmCorpusFile {
	t.Helper()
	if _, err := os.Stat(lmCorpusDir); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	paths, err := filepath.Glob(filepath.Join(lmCorpusDir, "corpus", "70f5bcb8*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("fixture 70f5bcb8 nenájdená (paths=%v err=%v)", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	manRaw, err := os.ReadFile(filepath.Join(lmCorpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var mf struct {
		Files []struct {
			File   string `json:"file"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(manRaw, &mf); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	ok := false
	for _, f := range mf.Files {
		if filepath.Base(f.File) == filepath.Base(paths[0]) && f.SHA256 == got {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("fixture %s NIE je pristine (sha256=%s)", filepath.Base(paths[0]), got)
	}
	var inv lmCorpusFile
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return inv
}

// errLMExhausted — vyčerpaný skript (deterministická chyba testu).
var errLMExhausted = errors.New("label_mismatch test: LLM script exhausted")

// lmRecordingLLM — skriptovaný LLM so záznamom requestov (asercia obsahu
// repair turnu) a počtom volaní.
type lmRecordingLLM struct {
	resp []string
	reqs []agentloop.LLMRequest
}

func (l *lmRecordingLLM) Complete(_ context.Context, req agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	l.reqs = append(l.reqs, req)
	if len(l.reqs) > len(l.resp) {
		return agentloop.LLMResponse{}, errLMExhausted
	}
	return agentloop.LLMResponse{Content: l.resp[len(l.reqs)-1]}, nil
}

func (l *lmRecordingLLM) CompleteWithFallback(ctx context.Context, _ []string, req agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	r, err := l.Complete(ctx, req)
	return r, "", err
}

// lmRecordingSink — ReportSink wrapper, ktorý si zapamätá finálny report a
// deleguje Save na reálny adaptér (gate/JSON produkcí ).
type lmRecordingSink struct {
	inner *reportSinkAdapter
	saved []agentloop.FinalReport
}

func (s *lmRecordingSink) Save(ctx context.Context, investigationID string, report agentloop.FinalReport) error {
	s.saved = append(s.saved, report)
	return s.inner.Save(ctx, investigationID, report)
}

// lmStubTool — falošný ToolRunner: výsledok nehrá rolu (dôkaz sa v teste
// "zapíše" cez recorder s fixným ID), ide len o to, aby si loop zapamätal
// známe evidence ID (known set pre claim-ID kontrakt).
type lmStubTool struct{ result string }

func (t lmStubTool) Run(_ context.Context, _ string, _ map[string]any) (string, error) {
	return t.result, nil
}

// lmFixedRecorder — EvidenceRecorder vracajúci fixné evidence ID (korpusový
// loki_query riadok), takže claim cituje ID, ktoré loop pozná.
type lmFixedRecorder struct{ id string }

func (r lmFixedRecorder) Record(_ context.Context, _, _ string, _ time.Time, _ []byte) (string, error) {
	return r.id, nil
}

// TestAK3c_CorpusWrongLabelOneRepairTurn — AK-3 (fixture 70f5bcb8): claim so
// zlým labelom (`{app="demo-pp-input-schema"}`, hodnota v korpusovom
// loki_label_values NIE je) dostane JEDEN repair turn s návodom na prepis
// selektora; po prepise na existujúcu hodnotu (+ re-map na label_values dôkaz)
// re-gate PASS a report sa uloží — žiadny terminálny FAIL na prvom gate.
func TestAK3c_CorpusWrongLabelOneRepairTurn(t *testing.T) {
	inv := loadLabelMismatchCorpus(t)
	var claim lmCorpusClaim
	valuesID := ""
	for _, ev := range inv.Evidence {
		if ev.Tool == toolLokiLabelValues {
			valuesID = ev.ID
		}
	}
	for _, c := range inv.Report.JSON.Claims {
		if strings.Contains(c.Text, lmWrongSelector) {
			claim = c
			break
		}
	}
	if claim.Text == "" || valuesID == "" {
		t.Fatal("korpus neobsahuje zlý label alebo loki_label_values (fixture drift)")
	}
	rows := make([]store.Evidence, 0, len(inv.Evidence))
	for _, ev := range inv.Evidence {
		rows = append(rows, store.Evidence{
			ID: mustUUID(t, ev.ID), Tool: ev.Tool, Query: ev.Query, RawResult: []byte(ev.RawResult),
		})
	}
	repo := &mapEvidenceRepo{rows: rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	rec := &lmRecordingSink{inner: sink}
	citedID := claim.EvidenceIDs[0]
	repairedText := strings.ReplaceAll(claim.Text, lmWrongSelector, lmGoodSelector)
	// Skript: (1) tool_call zapíše známy dôkaz, (2) lead draft so zlým
	// selektorom a nepresným citátom (gate FAIL), (3) JEDEN repair turn:
	// prepis selektora + re-map na label_values dôkaz + verbatim citát.
	toolCall := `{"action":"tool_call","tool":"loki_query","args":{"query":` +
		strconv.Quote(lmWrongSelector) + `}}`
	lead := `{"action":"final_report","final_report":{` +
		`"root_cause":{"status":"PROVEN","statement":"label probe","confidence":0.5,"evidence_ids":[]},` +
		`"claims":[{"text":` + strconv.Quote(claim.Text) + `,"evidence_ids":[` + strconv.Quote(citedID) + `],` +
		`"quoted_evidence":[` + strconv.Quote(lmNearMissQuote) + `]}]}}`
	repair := `{"action":"final_report","final_report":{` +
		`"root_cause":{"status":"PROVEN","statement":"label probe","confidence":0.5,"evidence_ids":[]},` +
		`"claims":[{"text":` + strconv.Quote(repairedText) + `,"evidence_ids":[` +
		strconv.Quote(citedID) + `,` + strconv.Quote(valuesID) + `],` +
		`"quoted_evidence":["0 entries for"]}]}}`

	llm := &lmRecordingLLM{resp: []string{toolCall, lead, repair}}
	loop := agentloop.NewAgentLoop(agentloop.Config{
		LLMClient:        llm,
		ToolRunner:       lmStubTool{result: `{"text":"0 entries for x","empty":true}`},
		Tools:            tools.NewCatalog(),
		EvidenceRecorder: lmFixedRecorder{id: citedID},
		ReportSink:       rec,
		ReportGate:       sink,
		EvidenceFetcher:  newEvidenceFetcher(repo),
		Logger:           nilLogger(),
	})
	out := loop.Run(context.Background(), investigate.ExecutionInput{
		InvestigationID: store.NewID().String(), ClusterID: "cluster-label-mismatch", Attempt: 1,
	})
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (repair turn nie je chyba behu)", out.Err)
	}
	repairTurns := 0
	for _, req := range llm.reqs {
		if requestContains(req, "CITATION GATE REPAIR") {
			repairTurns++
		}
	}
	if repairTurns != 1 {
		t.Fatalf("repair turnov=%d (LLM volaní %d), čakám PRESNE 1", repairTurns, len(llm.reqs))
	}
	repairReq := llm.reqs[len(llm.reqs)-1]
	if !requestContains(repairReq, "label_mismatch") {
		t.Fatal("repair turn neobsahuje reason label_mismatch")
	}
	if !requestContains(repairReq, "loki_label_values") {
		t.Fatal("repair turn neobsahuje návod viazaný na loki_label_values")
	}
	if !requestContains(repairReq, "sidekiq") {
		t.Fatal("repair turn neobsahuje existujúcu hodnotu labelu (korpusový zoznam)")
	}
	if len(rec.saved) != 1 {
		t.Fatalf("Save volaní=%d, čakám 1", len(rec.saved))
	}
	saved := rec.saved[0]
	if saved.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("Status=%q, čakám PROVEN (re-gate PASS po prepise, nie terminálny FAIL)", saved.RootCause.Status)
	}
	if len(saved.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (claim po prepise zostáva)", len(saved.Claims))
	}
	if saved.Claims[0].Text != repairedText {
		t.Fatalf("claim text=%q, čakám prepis selektora na existujúcu hodnotu", saved.Claims[0].Text)
	}
	if strings.Contains(saved.Claims[0].Text, "demo-pp-input-schema") {
		t.Fatal("claim text stále obsahuje neexistujúcu hodnotu labelu")
	}
}

// TestAK3d_PassClaimWrongLabelNoRepairTurn — P-3 rezíduum (note
// 7344): PASS claim so zlým labelom prejde gate, NEDOSTANE repair turn
// (žiadne LLM volanie navyše — repair budget sa nespotrebuje) a v uloženom
// reporte nesie report-only flag label_mismatch_pass; claim text aj
// evidence_ids zostávajú bez zmeny (verdict/evidence sa nemenia).
func TestAK3d_PassClaimWrongLabelNoRepairTurn(t *testing.T) {
	inv := loadLabelMismatchCorpus(t)
	queryID := ""
	for _, ev := range inv.Evidence {
		if ev.Tool == toolLokiQuery && ev.Query == lmWrongSelector {
			queryID = ev.ID
			break
		}
	}
	if queryID == "" {
		t.Fatal("korpus neobsahuje loki_query so zlým labelom (fixture drift)")
	}
	rows := make([]store.Evidence, 0, len(inv.Evidence))
	for _, ev := range inv.Evidence {
		rows = append(rows, store.Evidence{
			ID: mustUUID(t, ev.ID), Tool: ev.Tool, Query: ev.Query, RawResult: []byte(ev.RawResult),
		})
	}
	repo := &mapEvidenceRepo{rows: rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	rec := &lmRecordingSink{inner: sink}
	claimText := `0 entries for ` + lmWrongSelector + ` in the window`
	// Skript: (1) tool_call zapíše známy dôkaz, (2) lead draft so zlým
	// selektorom + verbatim citátom "0 entries for" → gate PASS. Žiadna
	// ďalšia odpoveď: repair turn by skript vyčerpal (errLMExhausted), takže
	// úspešný beh sám dokazuje, že repair turn NEBEŽAL.
	toolCall := `{"action":"tool_call","tool":"loki_query","args":{"query":` +
		strconv.Quote(lmWrongSelector) + `}}`
	lead := `{"action":"final_report","final_report":{` +
		`"root_cause":{"status":"UNPROVEN","statement":"label probe","confidence":0.4,"evidence_ids":[]},` +
		`"claims":[{"text":` + strconv.Quote(claimText) + `,"evidence_ids":[` +
		strconv.Quote(queryID) + `],"quoted_evidence":["0 entries for"]}]}}`

	llm := &lmRecordingLLM{resp: []string{toolCall, lead}}
	loop := agentloop.NewAgentLoop(agentloop.Config{
		LLMClient:        llm,
		ToolRunner:       lmStubTool{result: `{"text":"0 entries for x","empty":true}`},
		Tools:            tools.NewCatalog(),
		EvidenceRecorder: lmFixedRecorder{id: queryID},
		ReportSink:       rec,
		ReportGate:       sink,
		EvidenceFetcher:  newEvidenceFetcher(repo),
		Logger:           nilLogger(),
	})
	out := loop.Run(context.Background(), investigate.ExecutionInput{
		InvestigationID: store.NewID().String(), ClusterID: "cluster-label-mismatch-pass", Attempt: 1,
	})
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (PASS claim bez repair turnu)", out.Err)
	}
	if len(llm.reqs) != 2 {
		t.Fatalf("LLM volaní=%d, čakám PRESNE 2 (tool_call + final_report, žiadny repair turn)", len(llm.reqs))
	}
	for _, req := range llm.reqs {
		if requestContains(req, "CITATION GATE REPAIR") {
			t.Fatal("PASS claim dostal repair turn — P-3: PASS nikdy repair hint/turn")
		}
	}
	if len(rec.saved) != 1 {
		t.Fatalf("Save volaní=%d, čakám 1", len(rec.saved))
	}
	saved := rec.saved[0]
	if len(saved.Claims) != 1 {
		t.Fatalf("claims=%d, čakám 1 (PASS claim ostáva)", len(saved.Claims))
	}
	if !saved.Claims[0].LabelMismatchPass {
		t.Fatal("LabelMismatchPass=false, čakám true (report-only flag v uloženom reporte)")
	}
	if saved.Claims[0].Text != claimText || saved.Claims[0].EvidenceIDs[0] != queryID {
		t.Fatalf("claim zmenený (text=%q evidence=%v) — PASS flag nesmie meniť text ani evidence",
			saved.Claims[0].Text, saved.Claims[0].EvidenceIDs)
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatalf("marshal saved report: %v", err)
	}
	if !strings.Contains(string(raw), `"label_mismatch_pass":true`) {
		t.Fatalf("report.json neobsahuje per-claim flag label_mismatch_pass: %s", raw)
	}
}

// requestContains — obsah requestu (system + messages) obsahuje podreťazec.
func requestContains(req agentloop.LLMRequest, sub string) bool {
	if strings.Contains(req.System, sub) {
		return true
	}
	for _, m := range req.Messages {
		if strings.Contains(m.Content, sub) {
			return true
		}
	}
	return false
}

// contains — členstvo v reťazcovom zozname.
func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
