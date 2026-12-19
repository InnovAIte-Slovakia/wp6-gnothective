// (review finding) AK-6 — offline upper-bound proxy pre token dopad per-turn
// injekcie pamäte. Live tokeny/inv delta sa meria len živým behom (§6
// m3exit trieda) — tento test dáva DETERMINISTICKÝ offline odhad: koľko bajtov
// pamäťový blok pridá do requestu za turn a koľko to je ~tokenov (bytes/4).
//
// Metóda: dva scripted behy s IDENTICKÝM počtom turnov a identickým systémovým
// promptom (writer prítomný v oboch → manifest/`memory_write` rovnaký):
//   - baseline: 12× plan, žiadny zápis (prázdna pamäť → žiadny blok),
//   - pamäť: memory_write v turnoch 1,3,5,7,9 + plan, final_report v turn 11.
//
// Merané: blok bajty na turn (transient append), celkový prírastok prompt bajtov
// (vrátane tool-result správ zápisov — súčasť mechanizmu), ~tokeny a podiel
// z baseline. Worst-case: 10 faktov s maximálnou dĺžkou (500 znakov) → blok
// musí ostať pod byte capom. Čísla sú informatívne (t.Logf), test pinuje len
// cap a prítomnosť bloku — rovnaká disciplína ako #253 AK-6 harness.
package agentloop

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const (
	ak6BaselineTurns = 12
	ak6MaxFactRunes  = 500
)

// ak6PromptBytes — proxy veľkosti promptu: systém + všetky message obsahy
// (role/framing sa v oboch behoch líši len pridanými správami).
func ak6PromptBytes(req LLMRequest) int {
	n := len(req.System)
	for i := range req.Messages {
		n += len(req.Messages[i].Content)
	}
	return n
}

// ak6ScriptResponses — 12 odpovedí; writeAt = turny s memory_write (nil = plan).
func ak6ScriptResponses(writeAt map[int]bool) []LLMResponse {
	responses := make([]LLMResponse, 0, ak6BaselineTurns)
	for turn := 0; turn < ak6BaselineTurns; turn++ {
		if turn == ak6BaselineTurns-1 {
			responses = append(responses, finalReportResp())
			continue
		}
		if writeAt[turn] {
			responses = append(responses, memoryWriteCall(
				fmt.Sprintf("turn %d: DNS záznam %d ukazuje CNAME na legacy host, TTL 300 s", turn, turn),
				"ev-1"))
			continue
		}
		responses = append(responses, resp(`{"action":"plan"}`, 5, 5))
	}
	return responses
}

// ak6RunScripted — spustí beh a vráti requesty + writer (fakty pre asercie).
func ak6RunScripted(t *testing.T, writeAt map[int]bool) (*fakeLLM, *fakeMemoryWriter) {
	t.Helper()
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: ak6ScriptResponses(writeAt)}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{},
		ReportSink: &fakeSink{}, InvestigationMemory: writer})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	return llm, writer
}

// TestAK6MemoryPromptByteProxy — meranie bajtov/turn + worst-case cap.
func TestAK6MemoryPromptByteProxy(t *testing.T) {
	baselineLLM, baselineWriter := ak6RunScripted(t, nil)
	memLLM, memWriter := ak6RunScripted(t, map[int]bool{1: true, 3: true, 5: true, 7: true, 9: true})

	if len(baselineLLM.reqs) != ak6BaselineTurns || len(memLLM.reqs) != ak6BaselineTurns {
		t.Fatalf("requesty: baseline=%d pamäť=%d, chcem %d/%d",
			len(baselineLLM.reqs), len(memLLM.reqs), ak6BaselineTurns, ak6BaselineTurns)
	}
	if len(baselineWriter.facts) != 0 || len(memWriter.facts) != 5 {
		t.Fatalf("fakty: baseline=%d pamäť=%d, chcem 0/5", len(baselineWriter.facts), len(memWriter.facts))
	}

	baselineTotal, memTotal := 0, 0
	injectedTotal, injectedTurns, maxBlock := 0, 0, 0
	for i := 0; i < ak6BaselineTurns; i++ {
		baselineTotal += ak6PromptBytes(baselineLLM.reqs[i])
		memTotal += ak6PromptBytes(memLLM.reqs[i])
		block := requestMemoryBlock(memLLM.reqs[i])
		if block == "" {
			continue
		}
		injectedTurns++
		injectedTotal += len(block)
		if len(block) > maxBlock {
			maxBlock = len(block)
		}
		if len(block) > defaultMemoryContextMaxBytes {
			t.Fatalf("turn %d: blok %d B > cap %d", i, len(block), defaultMemoryContextMaxBytes)
		}
	}
	if injectedTurns == 0 {
		t.Fatal("pamäťový beh nemá ani jeden blok (harness nesedí)")
	}
	// Prvý zápis je v turne 1 → blok sa prvýkrát objaví v requeste turnu 2
	// (request turnu N+1 sa stavia až po dispatchnutí toolu turnu N).
	if injectedTurns != ak6BaselineTurns-2 {
		t.Fatalf("blokov=%d, čakám %d (turny 2..11)", injectedTurns, ak6BaselineTurns-2)
	}

	// Worst-case: 10 faktov na maxime (500 znakov) + reálne UUID dôkazy.
	const uuid = "6f1c2e9a-1b7d-4c3e-9a58-2d0e4b7c8f10"
	facts := make([]MemoryFact, defaultMemoryContextFacts)
	for i := range facts {
		facts[i] = MemoryFact{
			Turn:        i,
			Fact:        strings.Repeat("x", ak6MaxFactRunes),
			EvidenceIDs: []string{uuid, uuid},
		}
	}
	worst := buildMemoryContextBlock(facts, defaultMemoryContextFacts, defaultMemoryContextMaxBytes)
	if worst == "" {
		t.Fatal("worst-case blok je prázdny (cap nemá uniesť ani jeden fakt — harness nesedí)")
	}
	if len(worst) > defaultMemoryContextMaxBytes {
		t.Fatalf("worst-case blok %d B > cap %d", len(worst), defaultMemoryContextMaxBytes)
	}

	overhead := memTotal - baselineTotal
	t.Logf("AK-6 ER-69b prompt bytes: baseline=%d B pamäť=%d B overhead=+%d B (%.1f%%), ~tokeny +%d (bytes/4)",
		baselineTotal, memTotal, overhead, 100*float64(overhead)/float64(baselineTotal), overhead/4)
	t.Logf("AK-6 ER-69b injektované bloky: turns=%d total=%d B avg=%.0f B/turn max=%d B (~%.0f tokenov/turn, bytes/4)",
		injectedTurns, injectedTotal, float64(injectedTotal)/float64(injectedTurns), maxBlock,
		float64(injectedTotal)/float64(injectedTurns)/4)
	t.Logf("AK-6 ER-69b worst-case blok (%d faktov × %d znakov): %d B (~%d tokenov, cap %d B)",
		len(facts), ak6MaxFactRunes, len(worst), len(worst)/4, defaultMemoryContextMaxBytes)
}

// Generated/modified by AI Kilo, used model ornith-1.5
