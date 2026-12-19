// Testy per-turn injekcie pamäte investigácie (review finding S3, P2/AK-2)
// fakt zapísaný v skorom turne je v request messages každého ďalšieho turnu;
// prázdna pamäť / nil writer → request byte-identický (no-op); blok je bounded
// (N najnovších + byte cap, nikdy rez uprostred faktu); read error turn nezhodí;
// sub-agent transkripty blok NIKDY nedostanú (lead-only). Čisto in-memory.
package agentloop

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// seededMemoryWriter — writer s predplnenými faktmi (read-only scenáre).
func seededMemoryWriter(facts ...MemoryFact) *fakeMemoryWriter {
	return &fakeMemoryWriter{backing: map[string]EvidenceBacking{}, facts: facts}
}

// requestMemoryBlock — posledná message requestu, ak je pamäťový blok;
// prázdny reťazec = request bez bloku.
func requestMemoryBlock(req LLMRequest) string {
	if len(req.Messages) == 0 {
		return ""
	}
	last := req.Messages[len(req.Messages)-1].Content
	if strings.Contains(last, memoryContextHeader) {
		return last
	}
	return ""
}

// TestMemoryContext_AK2_FactFromTurn3VisibleAtTurn20 — jadro AK-2: fakt
// zapísaný v turne 3 (memory_write) je v kontexte turnov ≥4; requesty 0–3
// (pre-write) blok NEMAJÚ. Blok je posledná message a v každom requeste
// práve RAZ (transient kópia — žiadna akumulácia do transkriptu).
func TestMemoryContext_AK2_FactFromTurn3VisibleAtTurn20(t *testing.T) {
	const fact = "DNS záznam ukazuje CNAME na legacy host"
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	responses := make([]LLMResponse, 0, 21)
	responses = append(responses,
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"plan"}`, 5, 5),
		memoryWriteCall(fact, "ev-1"), // turn 3
	)
	for i := 4; i < 20; i++ { // turns 4..19
		responses = append(responses, resp(`{"action":"plan"}`, 5, 5))
	}
	responses = append(responses, finalReportResp()) // turn 20

	llm := &fakeLLM{responses: responses}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(llm.reqs) != 21 {
		t.Fatalf("requestov=%d, čakám 21 (turny 0–20)", len(llm.reqs))
	}
	// Pre-write turny 0–3: žiadny blok (fakt ešte neexistuje).
	for i := 0; i <= 3; i++ {
		if got := requestMemoryBlock(llm.reqs[i]); got != "" {
			t.Fatalf("turn %d (pre-write) nesie pamäťový blok:\n%s", i, got)
		}
	}
	// Turny 4+: blok s faktom, turn pečiatkou a dôkazom.
	for _, i := range []int{4, 10, 15, 20} {
		block := requestMemoryBlock(llm.reqs[i])
		if block == "" {
			t.Fatalf("turn %d: chýba pamäťový blok (AK-2)", i)
		}
		for _, want := range []string{memoryContextHeader, "- [t3] " + fact, "dôkazy: ev-1"} {
			if !strings.Contains(block, want) {
				t.Fatalf("turn %d: blok neobsahuje %q:\n%s", i, want, block)
			}
		}
	}
	// Transient: turn 20 request = 1 init user + 20 assistant + 1 tool_result
	// + 1 blok = 23 messages; blok presne raz, ako posledná message.
	req := llm.reqs[20]
	if len(req.Messages) != 23 {
		t.Fatalf("turn 20: messages=%d, čakám 23 (bez akumulácie bloku do transkriptu)", len(req.Messages))
	}
	if n := strings.Count(req.Messages[len(req.Messages)-1].Content, memoryContextHeader); n != 1 {
		t.Fatalf("turn 20: hlavička bloku %d× v poslednej message", n)
	}
}

// TestMemoryContext_NoOp_EmptyAndNilWriter — nil writer a writer s prázdnou
// pamäťou musia produkovať BYTE-IDENTICKÉ requesty (no-op guarantee).
func TestMemoryContext_NoOp_EmptyAndNilWriter(t *testing.T) {
	responses := func() []LLMResponse {
		return []LLMResponse{
			resp(`{"action":"plan"}`, 5, 5),
			resp(`{"action":"finding","finding":"x"}`, 5, 5),
			finalReportResp(),
		}
	}
	nilLLM := &fakeLLM{responses: responses()}
	nilLoop := NewAgentLoop(Config{LLMClient: nilLLM, ToolRunner: &fakeToolRunner{}, ReportSink: &fakeSink{}})
	if out := nilLoop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("nil writer: Err=%v", out.Err)
	}
	emptyLLM := &fakeLLM{responses: responses()}
	emptyLoop := NewAgentLoop(Config{LLMClient: emptyLLM, ToolRunner: &fakeToolRunner{},
		ReportSink: &fakeSink{}, InvestigationMemory: &fakeMemoryWriter{}})
	if out := emptyLoop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("empty memory: Err=%v", out.Err)
	}
	if len(nilLLM.reqs) != len(emptyLLM.reqs) {
		t.Fatalf("počty requestov sa líšia: nil=%d empty=%d", len(nilLLM.reqs), len(emptyLLM.reqs))
	}
	for i := range nilLLM.reqs {
		if !reflect.DeepEqual(nilLLM.reqs[i], emptyLLM.reqs[i]) {
			t.Fatalf("request %d sa líši (prázdna pamäť musí byť no-op):\nnil=%#v\nempty=%#v",
				i, nilLLM.reqs[i], emptyLLM.reqs[i])
		}
	}
	if hasContent(allContents(emptyLLM.reqs), memoryContextHeader) {
		t.Fatalf("prázdna pamäť vyrobila blok")
	}
}

// TestMemoryContext_DefaultsResolve — writer prítomný + nulové Config polia →
// default 10 faktov / 4096 B; záporná hodnota → injekcia off; bez writera off.
func TestMemoryContext_DefaultsResolve(t *testing.T) {
	writer := seededMemoryWriter()
	on := NewAgentLoop(Config{InvestigationMemory: writer})
	if on.memCtxFacts != defaultMemoryContextFacts || on.memCtxMaxBytes != defaultMemoryContextMaxBytes {
		t.Fatalf("defaulty=%d/%d, čakám %d/%d", on.memCtxFacts, on.memCtxMaxBytes,
			defaultMemoryContextFacts, defaultMemoryContextMaxBytes)
	}
	off := NewAgentLoop(Config{InvestigationMemory: writer, MemoryContextFacts: -1})
	if off.memCtxFacts != 0 || off.memCtxMaxBytes != 0 {
		t.Fatalf("negatívny facts: %d/%d, čakám 0/0 (off)", off.memCtxFacts, off.memCtxMaxBytes)
	}
	noWriter := NewAgentLoop(Config{MemoryContextMaxBytes: -1})
	if noWriter.memCtxFacts != 0 || noWriter.memCtxMaxBytes != 0 {
		t.Fatalf("bez writera: %d/%d, čakám 0/0", noWriter.memCtxFacts, noWriter.memCtxMaxBytes)
	}
}

// TestMemoryContext_NewestNOnly — 15 faktov → blok má presne 10 najnovších
// (t5..t14), chronologicky ASC, staršie (t0..t4) vynechané.
func TestMemoryContext_NewestNOnly(t *testing.T) {
	var facts []MemoryFact
	for i := 0; i < 15; i++ {
		facts = append(facts, MemoryFact{Turn: i, Fact: fmt.Sprintf("fakt-%d", i), EvidenceIDs: []string{"ev-1"}})
	}
	block := buildMemoryContextBlock(facts, defaultMemoryContextFacts, defaultMemoryContextMaxBytes)
	if n := strings.Count(block, "\n- [t"); n != 10 {
		t.Fatalf("faktov v bloku=%d, čakám 10:\n%s", n, block)
	}
	for _, want := range []string{"- [t5] fakt-5", "- [t14] fakt-14", memoryContextHeader} {
		if !strings.Contains(block, want) {
			t.Fatalf("blok neobsahuje %q:\n%s", want, block)
		}
	}
	for _, absent := range []string{"fakt-0", "fakt-4"} {
		if strings.Contains(block, absent) {
			t.Fatalf("blok obsahuje starý fakt %q:\n%s", absent, block)
		}
	}
	if strings.Index(block, "[t5]") > strings.Index(block, "[t14]") {
		t.Fatalf("blok nie je chronologický ASC:\n%s", block)
	}
}

// TestMemoryContext_ByteCap — dlhé fakty + malý cap: nikdy neprekročí cap,
// nikdy nereže fakt uprostred (len vynechá celý fakt).
func TestMemoryContext_ByteCap(t *testing.T) {
	long := strings.Repeat("x", 100)
	var facts []MemoryFact
	for i := 0; i < 10; i++ {
		facts = append(facts, MemoryFact{Turn: i, Fact: fmt.Sprintf("fakt-%d-%s", i, long), EvidenceIDs: []string{"ev-1"}})
	}
	const maxBytes = 250
	block := buildMemoryContextBlock(facts, defaultMemoryContextFacts, maxBytes)
	if block == "" {
		t.Fatalf("cap %d má ešte uniesť aspoň jeden fakt", maxBytes)
	}
	if len(block) > maxBytes {
		t.Fatalf("blok %d B prekročil cap %d", len(block), maxBytes)
	}
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "- [t") && !strings.HasSuffix(line, "(dôkazy: ev-1)") {
			t.Fatalf("fakt je odrezaný uprostred: %q", line)
		}
	}
	// Najnovší fakt má prednosť.
	if !strings.Contains(block, "[t9]") {
		t.Fatalf("cap-ovaný blok nemá najnovší fakt:\n%s", block)
	}
	// Jeden fakt väčší než cap → blok prázdny (nikdy rez / prázdna hlavička).
	huge := []MemoryFact{{Turn: 1, Fact: strings.Repeat("y", 300), EvidenceIDs: []string{"ev-1"}}}
	if got := buildMemoryContextBlock(huge, 10, 120); got != "" {
		t.Fatalf("fakt nad cap vyrobil blok: %q", got)
	}
}

// TestMemoryContext_ReadErrorTurnContinues — ListFacts error → turn pokračuje
// bez bloku, beh neskončí chybou (pamäť je best-effort kontext).
func TestMemoryContext_ReadErrorTurnContinues(t *testing.T) {
	writer := &fakeMemoryWriter{
		facts:   []MemoryFact{{Turn: 0, Fact: "stale fakt", EvidenceIDs: []string{"ev-1"}}},
		listErr: errors.New("boom"),
	}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("read error nesmie zhodiť beh: Err=%v", out.Err)
	}
	if writer.listCalls == 0 {
		t.Fatalf("ListFacts sa nevolal (writer prítomný)")
	}
	if hasContent(allContents(llm.reqs), memoryContextHeader) {
		t.Fatalf("read error vyrobil blok")
	}
}

// TestMemoryContext_NegativeOff — MemoryContextFacts < 0 → injekcia off:
// ListFacts sa NEVOLÁ ani pri prítomnom writerovi s faktmi.
func TestMemoryContext_NegativeOff(t *testing.T) {
	writer := seededMemoryWriter(MemoryFact{Turn: 0, Fact: "fakt", EvidenceIDs: []string{"ev-1"}})
	llm := &fakeLLM{responses: []LLMResponse{resp(`{"action":"plan"}`, 5, 5), finalReportResp()}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{},
		ReportSink: &fakeSink{}, InvestigationMemory: writer, MemoryContextFacts: -1})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	if writer.listCalls != 0 {
		t.Fatalf("ListFacts volaný %d× pri vypnutej injekcii", writer.listCalls)
	}
	if hasContent(allContents(llm.reqs), memoryContextHeader) {
		t.Fatalf("vypnutá injekcia vyrobila blok")
	}
}

// TestMemoryContext_LeadOnly_SubAgentNoBlock — sub-agent requesty (Role ≠
// lead) nikdy nenesú pamäťový blok, aj keď lead ho má.
func TestMemoryContext_LeadOnly_SubAgentNoBlock(t *testing.T) {
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		memoryWriteCall("fakt pre lead kontext", "ev-1"), // turn 0 (lead)
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"find X"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	leadSeen, subSeen := 0, 0
	for _, req := range llm.reqs {
		if strings.Contains(req.System, "INVESTIGATION LEAD") {
			if requestMemoryBlock(req) != "" {
				leadSeen++
			}
			continue
		}
		subSeen++
		if requestMemoryBlock(req) != "" {
			t.Fatalf("sub-agent request (role=%q) nesie pamäťový blok", req.Role)
		}
	}
	if subSeen == 0 {
		t.Fatalf("test nemá žiadny sub-agent request (harness nesedí)")
	}
	if leadSeen == 0 {
		t.Fatalf("lead requesty nemajú blok (očakávaný aspoň 1)")
	}
}

// Generated/modified by AI Kilo, used model deepseek-v4.1-flash
