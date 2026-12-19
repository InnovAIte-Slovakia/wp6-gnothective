// Testy review finding: pravidlo+recept memory_write v systémovom prompte
// (AK-1) a one-shot nudge v slučke (AK-2). Čisto in-memory (fake LLM/writer/
// recorder), žiadna DB ani reálny model — rovnaký scripted precedens ako
// ak6ScriptResponses (memory_context_bytes_test.go).
package agentloop

import (
	"context"
	"strings"
	"testing"
)

// TestBuildSystemPromptMemoryRulePin — AK-1: prompt MUSÍ niesť imperatívne
// pravidlo (nie „môžeš") a recept s evidence_ids. Pinuje presné podreťazce,
// aby pravidlo nezmyzlo tichým regresom (vzor pinov #186/#249/#250).
func TestBuildSystemPromptMemoryRulePin(t *testing.T) {
	p := BuildSystemPrompt()
	for _, want := range []string{
		// imperatívne pravidlo: zistenie meniace smer sa MUSÍ zapísať.
		"you MUST record that fact immediately with memory_write",
		"this is mandatory, not optional",
		// recept: presný tvar tool_callu vrátane evidence_ids.
		`{"action":"tool_call","tool":"memory_write","args":{"fact":"1-2 sentences: what changed and why it matters","evidence_ids":"<id>,<id>"}}`,
		"evidence_ids are the ids that support the fact (at least one, comma-separated)",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje %q VERBATIM:\n%s", want, p)
		}
	}
	// Sekcia stojí za EVIDENCE RULES a pred CLAIMS (memory je evidence-disciplína).
	memIdx := strings.Index(p, "MEMORY (memory_write)\n")
	evIdx := strings.Index(p, "EVIDENCE RULES\n")
	claimsIdx := strings.Index(p, "CLAIMS\n")
	if memIdx < 0 || evIdx < 0 || claimsIdx < 0 {
		t.Fatalf("chýba MEMORY/EVIDENCE RULES/CLAIMS sekcia (mem=%d ev=%d claims=%d)", memIdx, evIdx, claimsIdx)
	}
	if evIdx >= memIdx || memIdx >= claimsIdx {
		t.Fatalf("MEMORY nie je za EVIDENCE RULES a pred CLAIMS (ev=%d mem=%d claims=%d)", evIdx, memIdx, claimsIdx)
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d B > %d B (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
	t.Logf("BuildSystemPrompt: %d B / cap %d B (rezerva %d B)", len(p), MaxSystemPromptBytes, MaxSystemPromptBytes-len(p))
}

// withMemoryNudgeThreshold — dočasne zníži hranicu nudge (package var), aby
// test nemusel skriptovať 12+ turnov; cleanup vráti pôvodnú hodnotu.
func withMemoryNudgeThreshold(t *testing.T, n int) {
	t.Helper()
	old := memoryNudgeStepThreshold
	memoryNudgeStepThreshold = n
	t.Cleanup(func() { memoryNudgeStepThreshold = old })
}

// nudgeRequestIndexes — indexy requestov, ktoré nesú nudge text. Hľadá presnú
// zhodu message contentu s konštantou (transient append), po jednom zázname
// na request.
func nudgeRequestIndexes(reqs []LLMRequest) []int {
	var out []int
	for i, r := range reqs {
		for _, m := range r.Messages {
			if m.Content == memoryNudgeInstruction {
				out = append(out, i)
				break
			}
		}
	}
	return out
}

// memoryNudgeScript — scripted beh: `tools` turnov (tool_call loki, ev-1..ev-N;
// writeTurn ≥0 nahradí daný turn memory_write), potom tri plány a final_report.
func memoryNudgeScript(tools, writeTurn int) []LLMResponse {
	responses := make([]LLMResponse, 0, tools+4)
	for i := 0; i < tools; i++ {
		if i == writeTurn {
			responses = append(responses, memoryWriteCall("turn changed the investigation direction", "ev-1"))
			continue
		}
		responses = append(responses, resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5))
	}
	return append(responses,
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"plan"}`, 5, 5),
		finalReportResp(),
	)
}

// nudgeLoop — loop s writerom (pamäť zapnutá) + recorderom (tool_call vyrába
// evidence id, bez ktorého by len(evidenceIDs) ostal 0) + scripted modelom.
func nudgeLoop(llm *fakeLLM, writer *fakeMemoryWriter) *AgentLoop {
	return NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}, InvestigationMemory: writer})
}

// TestMemoryNudgeOneShotNextRequest — AK-2: po dosiahnutí hranice (steps ≥ 3,
// evidence ≥ 3, 0 faktov) sa nudge objaví presne v NAJBLIŽŠOM requeste a už
// nikdy viac; neskoršie requesty ho nemajú (transcript *msgs sa nemutuje).
func TestMemoryNudgeOneShotNextRequest(t *testing.T) {
	withMemoryNudgeThreshold(t, 3)
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: memoryNudgeScript(6, -1)}
	loop := nudgeLoop(llm, writer)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(llm.reqs) != 10 {
		t.Fatalf("requesty=%d, čakám 10", len(llm.reqs))
	}
	got := nudgeRequestIndexes(llm.reqs)
	// Hranica dosiahnutá po turne 2 (3 dokončené kroky, 3 evidence, 0 faktov)
	// → nudge v requeste turnu 3, potom už nikdy (one-shot flag).
	if len(got) != 1 || got[0] != 3 {
		t.Fatalf("nudge requesty=%v, čakám práve [3]", got)
	}
	if strings.Contains(requestNudgeText(llm.reqs[4]), memoryNudgeInstruction) {
		t.Fatal("nudge sa objavil aj v nasledujúcom requeste (transcript mutácia / chýbajúci one-shot)")
	}
	if len(writer.facts) != 0 {
		t.Fatalf("fakty=%d, čakám 0 (nudge scenár nezapisuje)", len(writer.facts))
	}
}

// TestMemoryNudgeSkippedWhenFactSaved — AK-2 negatív: keď beh už fakt zapísal,
// nudge sa nepošle ani po prekročení hranice krokov/evidence.
func TestMemoryNudgeSkippedWhenFactSaved(t *testing.T) {
	withMemoryNudgeThreshold(t, 3)
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: memoryNudgeScript(6, 1)}
	loop := nudgeLoop(llm, writer)

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.facts) != 1 {
		t.Fatalf("fakty=%d, čakám 1 (memory_write v turne 1)", len(writer.facts))
	}
	if got := nudgeRequestIndexes(llm.reqs); len(got) != 0 {
		t.Fatalf("nudge requesty=%v, čakám žiadny (fakt už zapísaný)", got)
	}
}

// TestMemoryNudgeFlagResetsAcrossRuns — AK-2: one-shot flag je per-run; ten istý
// AgentLoop dostane nudge v každom behu znova (reset v Run).
func TestMemoryNudgeFlagResetsAcrossRuns(t *testing.T) {
	withMemoryNudgeThreshold(t, 3)
	writer := &fakeMemoryWriter{backing: map[string]EvidenceBacking{
		"ev-1": {ID: "ev-1", Exists: true, Complete: true},
	}}
	llm := &fakeLLM{responses: memoryNudgeScript(6, -1)}
	loop := nudgeLoop(llm, writer)
	ctx := context.Background()

	if out := loop.Run(ctx, baseInput()); out.Err != nil {
		t.Fatalf("run 1: Err=%v, čakám nil", out.Err)
	}
	firstRun := len(llm.reqs)
	llm.responses = append(llm.responses, memoryNudgeScript(6, -1)...)
	if out := loop.Run(ctx, baseInput()); out.Err != nil {
		t.Fatalf("run 2: Err=%v, čakám nil", out.Err)
	}
	second := llm.reqs[firstRun:]
	if got := nudgeRequestIndexes(second); len(got) != 1 || got[0] != 3 {
		t.Fatalf("run 2 nudge requesty=%v, čakám práve [3] (flag sa neresetoval)", got)
	}
	if got := nudgeRequestIndexes(llm.reqs); len(got) != 2 {
		t.Fatalf("celkovo nudge requestov=%v, čakám 2 (jeden na beh)", got)
	}
}

// requestNudgeText — všetky message contennty requestu spojené (pomocná
// kontrola neprítomnosti nudge v ďalšom requeste).
func requestNudgeText(req LLMRequest) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
