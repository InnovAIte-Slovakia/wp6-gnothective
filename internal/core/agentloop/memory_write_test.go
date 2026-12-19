// Testy core nástroja memory_write (review finding S2): turn pečiatka
// AK-7 vynútenie ≥1 dôkazu, P3 predikát (Complete || FullLoaded), cap-1
// supplementation cez EvidenceFetcher, AK-4 flag bez demigrácie, lead-only
// izolácia a no-op regresia (writer nil → nástroj sa NEinzeruje). Čisto
// in-memory (fake LLM/writer/fetcher), žiadna DB ani LLM.
package agentloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// fakeMemoryWriter — InvestigationMemoryWriter dvojník: per-id P3 stavy z mapy
// (chýbajúci id = Exists=false, teda „mimo investigácie"); zapisuje volania
// a MarkEvidenceFullLoaded id-y pre asercie.
type fakeMemoryWriter struct {
	backing   map[string]EvidenceBacking
	saves     []memorySaveCall
	marked    []string
	facts     []MemoryFact // S3: per-turn read cesta (ListFacts)
	listErr   error
	listCalls int
	// fullBacked — S4 P3 dotaz pri final_report: id → plne podložené; chýbajúci
	// id = false (rovnaká hrana ako store: neznáme id nikdy ticho "backed").
	fullBacked      map[string]bool
	fullBackedCalls [][]string
	fullBackedErr   error
}

type memorySaveCall struct {
	investigationID string
	turn            int
	fact            string
	ids             []string
}

func (f *fakeMemoryWriter) SaveFact(_ context.Context, investigationID string, turn int,
	fact string, evidenceIDs []string,
) (MemoryFactSaveResult, error) {
	backing := make([]EvidenceBacking, 0, len(evidenceIDs))
	allExist := true
	for _, id := range evidenceIDs {
		bk, ok := f.backing[id]
		if !ok {
			bk = EvidenceBacking{ID: id}
		}
		if !bk.Exists {
			allExist = false
		}
		backing = append(backing, bk)
	}
	if !allExist {
		return MemoryFactSaveResult{Backing: backing}, nil // riadok sa neuložil
	}
	f.saves = append(f.saves, memorySaveCall{investigationID: investigationID, turn: turn, fact: fact, ids: evidenceIDs})
	f.facts = append(f.facts, MemoryFact{Turn: turn, Fact: fact, EvidenceIDs: append([]string(nil), evidenceIDs...)})
	return MemoryFactSaveResult{FactID: "mem-1", Backing: backing}, nil
}

func (f *fakeMemoryWriter) MarkEvidenceFullLoaded(_ context.Context, evidenceID string) error {
	f.marked = append(f.marked, evidenceID)
	return nil
}

// ListFacts — S3 read cesta: vracia uložené fakty (chronologické poradie);
// listErr simuluje zlyhanie čítania pamäte (turn musí pokračovať bez bloku).
func (f *fakeMemoryWriter) ListFacts(_ context.Context, _ string) ([]MemoryFact, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]MemoryFact(nil), f.facts...), nil
}

// EvidenceFullBacked — S4 P3: vráti nastavenú mapu pre požadované id (chýbajúce
// = false) a zaznamená volanie pre asercie (scoping/cap testy).
func (f *fakeMemoryWriter) EvidenceFullBacked(_ context.Context, _ string, evidenceIDs []string) (map[string]bool, error) {
	f.fullBackedCalls = append(f.fullBackedCalls, append([]string(nil), evidenceIDs...))
	if f.fullBackedErr != nil {
		return nil, f.fullBackedErr
	}
	out := make(map[string]bool, len(evidenceIDs))
	for _, id := range evidenceIDs {
		out[id] = f.fullBacked[id]
	}
	return out, nil
}

// memoryWriteCall — tool_call JSON pre memory_write.
func memoryWriteCall(fact, evidenceIDs string) LLMResponse {
	fb, _ := json.Marshal(fact)
	ib, _ := json.Marshal(evidenceIDs)
	return resp(`{"action":"tool_call","tool":"memory_write","args":{"fact":`+
		string(fb)+`,"evidence_ids":`+string(ib)+`}}`, 5, 5)
}

// lastRequestContent — obsah posledného LLM requestu (po dispatchnutí toolu).
func lastRequestContent(llm *fakeLLM) string {
	if len(llm.reqs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, m := range llm.reqs[len(llm.reqs)-1].Messages {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// TestMemoryWrite_HappyPath — fakt sa uloží s turn pečiatkou dispatch turnu,
// dedup ids, tool-result správa nesie stav dôkazov; ToolRunner sa NEvolá.
func TestMemoryWrite_HappyPath(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
		"ev-2": {ID: "ev-2", Exists: true, FullLoaded: true},
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"plan"}`, 5, 5),
		memoryWriteCall("tokio pool sa vyčerpal pred restartom", "ev-1, ev-1, ev-2"),
		finalReportResp(),
	}}
	tr := &fakeToolRunner{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, ReportSink: &fakeSink{}, InvestigationMemory: writer})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 1 {
		t.Fatalf("SaveFact volaný %d×, čakám 1", len(writer.saves))
	}
	save := writer.saves[0]
	if save.investigationID != "inv-1" {
		t.Fatalf("investigation_id=%q, čakám inv-1", save.investigationID)
	}
	if save.turn != 2 {
		t.Fatalf("turn=%d, čakám 2 (tretí lead turn, 0-based counter)", save.turn)
	}
	if save.fact != "tokio pool sa vyčerpal pred restartom" {
		t.Fatalf("fact=%q", save.fact)
	}
	if len(save.ids) != 2 || save.ids[0] != "ev-1" || save.ids[1] != "ev-2" {
		t.Fatalf("ids=%v, čakám dedup [ev-1 ev-2]", save.ids)
	}
	last := lastRequestContent(llm)
	for _, want := range []string{
		"memory_write: fakt zaznamenaný (turn 2); dôkazy:",
		"ev-1 (plné dáta)",
		"ev-2 (plné dáta)",
	} {
		if !strings.Contains(last, want) {
			t.Fatalf("tool-result správa neobsahuje %q:\n%s", want, last)
		}
	}
	if strings.Contains(last, "plné dáta nedostupné") {
		t.Fatalf("happy path nesie chybový flag:\n%s", last)
	}
	if tr.calls != 0 {
		t.Fatalf("ToolRunner volaný %d× — memory_write je loop-internal", tr.calls)
	}
}

// TestMemoryWrite_FactTooLong — fact >500 znakov → tool_error, žiadny zápis.
func TestMemoryWrite_FactTooLong(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall(strings.Repeat("a", memoryFactMaxChars+1), "ev-1"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 0 {
		t.Fatalf("SaveFact volaný %d×, čakám 0 (validácia pred zápisom)", len(writer.saves))
	}
	if !hasContent(allContents(llm.reqs), "tool_error") || !hasContent(allContents(llm.reqs), "max 500") {
		t.Fatalf("transcript nemá tool_error pre dlhý fact: %v", allContents(llm.reqs))
	}
}

// TestMemoryWrite_EmptyEvidenceIDs — AK-7: bez evidence_ids sa nič neuloží.
func TestMemoryWrite_EmptyEvidenceIDs(t *testing.T) {
	writer := &fakeMemoryWriter{}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("fakt bez dôkazu", "  ,  "),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 0 {
		t.Fatalf("SaveFact volaný %d×, čakám 0 (AK-7)", len(writer.saves))
	}
	if !hasContent(allContents(llm.reqs), "evidence_ids je prázdne") {
		t.Fatalf("transcript nemá AK-7 chybu: %v", allContents(llm.reqs))
	}
}

// TestMemoryWrite_UnknownEvidenceID — id mimo investigácie → chyba s menom id,
// riadok sa NEULoží (model môže retry s platnými id).
func TestMemoryWrite_UnknownEvidenceID(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("fakt s cudzím dôkazom", "ev-1, ev-2"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 0 {
		t.Fatalf("SaveFact volaný %d×, čakám 0", len(writer.saves))
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, "neznáme evidence id") || !hasContent(conts, "ev-2") || !hasContent(conts, "fakt neuložený") {
		t.Fatalf("transcript nemá chybu s chýbajúcim id: %v", conts)
	}
}

// TestMemoryWrite_SupplementationAddsRender — nepodložený dôkaz (Complete=false,
// FullLoaded=false) → JEDEN fetch, render do tool-result správy, MarkFullLoaded.
func TestMemoryWrite_SupplementationAddsRender(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
		"ev-2": {ID: "ev-2", Exists: true},
	}}
	fetcher := &fakeFetcher{raw: []byte(linesN(60))}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("dôkaz ev-2 bol orezaný", "ev-1, ev-2"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{
		LLMClient: llm, EvidenceFetcher: fetcher,
		ReportSink: &fakeSink{}, InvestigationMemory: writer,
	})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 1 {
		t.Fatalf("SaveFact volaný %d×, čakám 1 (riadok sa uloží aj bez plnej formy)", len(writer.saves))
	}
	if fetcher.calls != 1 || len(fetcher.ids) != 1 || fetcher.ids[0] != "ev-2" {
		t.Fatalf("fetch calls=%d ids=%v, čakám 1× ev-2 (cap-1 supplementation)", fetcher.calls, fetcher.ids)
	}
	if len(writer.marked) != 1 || writer.marked[0] != "ev-2" {
		t.Fatalf("MarkEvidenceFullLoaded=%v, čakám [ev-2]", writer.marked)
	}
	last := lastRequestContent(llm)
	for _, want := range []string{
		"ev-2 (doplnené plné dáta)",
		"memory_evidence ev-2 (plný uložený dôkaz):",
		"line-000",
	} {
		if !strings.Contains(last, want) {
			t.Fatalf("tool-result správa neobsahuje %q:\n%s", want, last)
		}
	}
	if strings.Contains(last, memorySupplementNoteText) {
		t.Fatalf("úspešná supplementation nesie AK-4 note:\n%s", last)
	}
}

// TestMemoryWrite_SupplementationUnavailable — fetch nedostupný (nil fetcher) →
// fakt sa uloží, správa nesie AK-4 flag „nepoužívať ako protidôkaz".
func TestMemoryWrite_SupplementationUnavailable(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-2": {ID: "ev-2", Exists: true},
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("dôkaz bez plnej formy", "ev-2"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.saves) != 1 {
		t.Fatalf("SaveFact volaný %d×, čakám 1 (AK-4: bez demigrácie)", len(writer.saves))
	}
	if len(writer.marked) != 0 {
		t.Fatalf("MarkEvidenceFullLoaded=%v, čakám prázdne (fetch nedostupný)", writer.marked)
	}
	last := lastRequestContent(llm)
	for _, want := range []string{"ev-2 (plné dáta nedostupné)", "memory_note: " + memorySupplementNoteText} {
		if !strings.Contains(last, want) {
			t.Fatalf("tool-result správa neobsahuje %q:\n%s", want, last)
		}
	}
}

// TestMemoryWrite_NotAdvertisedWithoutWriter — no-op regresia: writer nil →
// memory_write sa NEinzeruje (AVAILABLE TOOLS byte-identický s pre-#254);
// writer non-nil → riadok pribudne.
func TestMemoryWrite_NotAdvertisedWithoutWriter(t *testing.T) {
	reg := tools.NewCatalog()
	base := Config{LLMClient: &fakeLLM{}, Tools: reg}
	without := NewAgentLoop(base).buildUserContext(baseInput())
	if strings.Contains(without, manifestLine(memoryWriteToolName)) {
		t.Fatalf("memory_write inzerovaný bez writer-a (no-op regresia):\n%s", without)
	}
	if n := countToolLines(without); n != reg.Len()-1 {
		t.Fatalf("tool-riadkov bez writer-a=%d, čakám %d (celý katalóg mínus memory_write)", n, reg.Len()-1)
	}
	with := NewAgentLoop(Config{LLMClient: &fakeLLM{}, Tools: reg, InvestigationMemory: &fakeMemoryWriter{}}).buildUserContext(baseInput())
	if !strings.Contains(with, manifestLine(memoryWriteToolName)) {
		t.Fatalf("memory_write chýba v AVAILABLE TOOLS s writer-om:\n%s", with)
	}
	if n := countToolLines(with); n != reg.Len() {
		t.Fatalf("tool-riadkov s writer-om=%d, čakám %d", n, reg.Len())
	}
}

// TestMemoryWrite_DispatchWithoutWriter — writer nil + tool_call memory_write →
// čistý tool_error (pamäť nedostupná), žiadny pád, ToolRunner nevolaný.
func TestMemoryWrite_DispatchWithoutWriter(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("fakt", "ev-1"),
		finalReportResp(),
	}}
	tr := &fakeToolRunner{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, ReportSink: &fakeSink{}})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (nil writer = feature off, nie pád)", out.Err)
	}
	if !hasContent(allContents(llm.reqs), "pamäť investigácie nedostupná") {
		t.Fatalf("transcript nemá unavailable chybu: %v", allContents(llm.reqs))
	}
	if tr.calls != 0 {
		t.Fatalf("ToolRunner volaný %d× napriek nil writeru", tr.calls)
	}
}

// TestMemoryWrite_SubAgentWhitelistOmission — memory_write je lead-only: žiadny
// sub-agent typ ho nesmie volať (whitelist omission + SubAgentAllows).
func TestMemoryWrite_SubAgentWhitelistOmission(t *testing.T) {
	for _, st := range []SubAgentType{SubAgentSearch, SubAgentAnalyze, SubAgentVerify} {
		if SubAgentAllows(st, memoryWriteToolName) {
			t.Fatalf("memory_write povolený sub-agentovi %q (lead-only porušené)", st)
		}
		for _, name := range SubAgentToolWhitelist[st] {
			if name == memoryWriteToolName {
				t.Fatalf("memory_write v SubAgentToolWhitelist[%q]", st)
			}
		}
	}
}

// TestMemoryWrite_CatalogCell — core row tvar: t5s, rate 0, AuthNone, target
// "investigation memory", DegNA, ReadOnly=false, Core=true, args kontrakt.
func TestMemoryWrite_CatalogCell(t *testing.T) {
	spec, ok := tools.NewCatalog().Lookup(memoryWriteToolName)
	if !ok {
		t.Fatal("memory_write nie je v katalógu")
	}
	if !spec.Core || spec.ReadOnly {
		t.Fatalf("Core=%v ReadOnly=%v, čakám Core=true ReadOnly=false", spec.Core, spec.ReadOnly)
	}
	if spec.Target != "investigation memory" || spec.Auth != tools.AuthNone || spec.Degraded != tools.DegNA {
		t.Fatalf("cell=%+v, čakám investigation memory/none/n-a", spec)
	}
	names := spec.ArgNames()
	if len(names) != 2 || names[0] != "fact" || names[1] != "evidence_ids" {
		t.Fatalf("Args=%v, čakám [fact evidence_ids]", names)
	}
	if err := tools.ValidateArgs(spec, map[string]any{"fact": "f", "evidence_ids": "ev-1"}); err != nil {
		t.Fatalf("ValidateArgs: %v", err)
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
