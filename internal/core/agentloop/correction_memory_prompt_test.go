// Testy requirement — agentloop.Config.CorrectionMemory seam: render
// korekčnej pamäte (z "incorrect" feedbacku) v PRVEJ user správe
// (buildUserContext) po EvidenceHint bloku. Čisto in-memory (fake LLM) — žiadna
// DB ani LLM. Kľúčová garancia: prázdny CorrectionMemory → byte-identický
// prompt (no-op), rovnaký princíp ako EvidenceHint (evidence_hint_test.go).
// Korekčný text + templating robí volajúci (cmd investigationExecutor), nie
// agentloop — core injection je VERBATIM (rovnaký precedens ako EvidenceHint).
package agentloop

import (
	"context"
	"strings"
	"testing"
)

const (
	cmEV1ID         = "44444444-4444-4444-8444-444444444444"
	cmInvestigation = "investigation-ref-0001"
)

// cmBlock — testovací korekčný blok (produkcia ho dostáva verbatim; templating
// robí cmd investigationExecutor.correctionMemoryFor, nie agentloop). Nesie
// header + investigation ref + original/corrected verdict + correction text +
// created_by/date (render kontrakt z cmd vrstvy). Jazyk = EN (rovnaký precedens
// ako EvidenceHint production fill + BuildSystemPrompt — prvá user správa je celá
// EN, konzistencia promptu > jazyk docs).
func cmBlock() string {
	return "CORRECTION MEMORY (past investigations of this type)\n" +
		"investigation: " + cmInvestigation + "\n" +
		"original verdict: misdiagnosed\n" +
		"corrected verdict: root cause in dependency, not config\n" +
		"correction: gitaly health probe false-positive; real cause was disk pressure\n" +
		"by: jane.doe@example.com at 2026-09-26T14:00:00Z\n"
}

// TestCorrectionMemory_RendersInFirstUserMessage (AC2): neprázdny
// CorrectionMemory → prvá user správa obsahuje korekčný text (verbatim z
// Config.CorrectionMemory).
func TestCorrectionMemory_RendersInFirstUserMessage(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, CorrectionMemory: cmBlock()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	for _, want := range []string{
		"CORRECTION MEMORY (past investigations of this type)",
		"investigation: " + cmInvestigation,
		"original verdict: misdiagnosed",
		"corrected verdict: root cause in dependency, not config",
		"gitaly health probe false-positive; real cause was disk pressure",
		"jane.doe@example.com",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
}

// TestCorrectionMemory_EmptyIsNoOp (no-op guard): prázdny
// CorrectionMemory → prvá user správa byte-identická s výstupom bez poľa
// (referenčný agentloop).
func TestCorrectionMemory_EmptyIsNoOp(t *testing.T) {
	withField := NewAgentLoop(Config{LLMClient: &fakeLLM{}, CorrectionMemory: ""})
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}})

	got := withField.buildUserContext(baseInput())
	want := reference.buildUserContext(baseInput())

	if got != want {
		t.Fatalf("prázdny CorrectionMemory zmenil prompt:\ngot:  %q\nwant: %q", got, want)
	}
	if strings.Contains(got, "CORRECTION MEMORY") || strings.Contains(got, "corrected verdict") {
		t.Fatalf("prázdny CorrectionMemory predsa renderuje obsah:\n%s", got)
	}
}

// TestCorrectionMemory_PlacedAfterEvidenceHint (placement): keď sú
// neprázdne OBE (EvidenceHint AJ CorrectionMemory), CorrectionMemory sa
// renderuje AZA EvidenceHint blokom (rovnaký insert-point princíp: po PROBLEM
// CONTEXT odseku, pred AVAILABLE TOOLS).
func TestCorrectionMemory_PlacedAfterEvidenceHint(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{
		LLMClient:        llm,
		EvidenceHint:     hintBlock(),
		CorrectionMemory: cmBlock(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	// EvidenceHint kľúčové slovo aj CorrectionMemory header prítomné.
	if !strings.Contains(first, "pre-loaded in the evidence store") {
		t.Fatalf("EvidenceHint sa nenašiel v prvej user správe:\n%s", first)
	}
	if !strings.Contains(first, "CORRECTION MEMORY") {
		t.Fatalf("CorrectionMemory sa nenašiel v prvej user správe:\n%s", first)
	}
	// Poradie: CorrectionMemory až ZA EvidenceHint (refetch_evidence z hintu
	// musí predchádzať correction headeru).
	hintIdx := strings.Index(first, "refetch_evidence")
	cmIdx := strings.Index(first, "CORRECTION MEMORY")
	if hintIdx < 0 || cmIdx < 0 {
		t.Fatalf("hintIdx=%d cmIdx=%d — obe musia byť >= 0", hintIdx, cmIdx)
	}
	if cmIdx < hintIdx {
		t.Fatalf("CorrectionMemory renderovaný PRED EvidenceHint (regresia poradia):\n%s", first)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
