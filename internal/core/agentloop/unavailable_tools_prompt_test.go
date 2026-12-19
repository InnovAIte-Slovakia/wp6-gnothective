// Testy S3 (D2) — agentloop.Config.UnavailableToolsNote seam: render
// zoznamu nástrojov bez handlera v PRVEJ user správe (buildUserContext) PO
// AVAILABLE TOOLS bloku. Čisto in-memory (fake LLM) — žiadna DB ani LLM.
// Kľúčová garancia: prázdny UnavailableToolsNote → byte-identický prompt (no-op),
// rovnaký princíp ako EvidenceHint (evidence_hint_test.go) a CorrectionMemory
// (correction_memory_prompt_test.go). Text plní volajúci (cmd investigation-
// Executor), nie agentloop — core injection je VERBATIM.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// unavailBlock — testovací blok unavailable nástrojov (produkcia ho dostáva
// verbatim; templating robí cmd unavailableToolsNote, nie agentloop).
func unavailBlock() string {
	return "UNAVAILABLE TOOLS (registered but no handler this run — do NOT call, " +
		"calling wastes budget): tempo_trace, tempo_search\n" +
		"If you previously used these, pick an available tool or reason from " +
		"existing evidence instead.\n"
}

// TestUnavailableToolsNote_RendersAfterAvailableTools (AC: D2 blok sa
// vkladá po AVAILABLE TOOLS): neprázdny UnavailableToolsNote + registry s
// manifestom → prvá user správa obsahuje AVAILABLE TOOLS AJ UNAVAILABLE TOOLS,
// pričom unavailable príde AZA available.
func TestUnavailableToolsNote_RendersAfterAvailableTools(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	reg := tools.NewCatalog() // 21 registrovaných → Manifest non-empty
	loop := NewAgentLoop(Config{
		LLMClient:            llm,
		Tools:                reg,
		UnavailableToolsNote: unavailBlock(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	for _, want := range []string{
		"AVAILABLE TOOLS",
		"UNAVAILABLE TOOLS (registered but no handler this run — do NOT call",
		"tempo_trace, tempo_search",
		"pick an available tool or reason from existing evidence instead.",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
	// Poradie: UNAVAILABLE TOOLS až ZA AVAILABLE TOOLS (nie pred ním).
	availIdx := strings.Index(first, "AVAILABLE TOOLS")
	unavailIdx := strings.Index(first, "UNAVAILABLE TOOLS")
	if availIdx < 0 || unavailIdx < 0 {
		t.Fatalf("availIdx=%d unavailIdx=%d — obe musia byť >= 0", availIdx, unavailIdx)
	}
	if unavailIdx < availIdx {
		t.Fatalf("UNAVAILABLE TOOLS renderovaný PRED AVAILABLE TOOLS (regresia poradia):\n%s", first)
	}
}

// TestUnavailableToolsNote_EmptyIsNoOp (no-op guard): prázdny
// UnavailableToolsNote → prvá user správa byte-identická s výstupom bez poľa
// (referenčný agentloop).
func TestUnavailableToolsNote_EmptyIsNoOp(t *testing.T) {
	withField := NewAgentLoop(Config{LLMClient: &fakeLLM{}, UnavailableToolsNote: ""})
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}})

	got := withField.buildUserContext(baseInput())
	want := reference.buildUserContext(baseInput())

	if got != want {
		t.Fatalf("prázdny UnavailableToolsNote zmenil prompt:\ngot:  %q\nwant: %q", got, want)
	}
	if strings.Contains(got, "UNAVAILABLE TOOLS") {
		t.Fatalf("prázdny UnavailableToolsNote predsa renderuje obsah:\n%s", got)
	}
}

// TestUnavailableToolsNote_PlacedAfterEvidenceHintAndManifest: keď sú neprázdne
// EvidenceHint AJ UnavailableToolsNote (s registry), unavailable príde až za
// AVAILABLE TOOLS manifestom (posledná sekcia prvej user správy).
func TestUnavailableToolsNote_PlacedAfterEvidenceHintAndManifest(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{
		LLMClient:            llm,
		Tools:                tools.NewCatalog(),
		EvidenceHint:         hintBlock(),
		UnavailableToolsNote: unavailBlock(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}
	first := firstUserContent(t, llm)
	hintIdx := strings.Index(first, "refetch_evidence")
	availIdx := strings.Index(first, "AVAILABLE TOOLS")
	unavailIdx := strings.Index(first, "UNAVAILABLE TOOLS")
	if hintIdx < 0 || availIdx < 0 || unavailIdx < 0 {
		t.Fatalf("hintIdx=%d availIdx=%d unavailIdx=%d — všetky >= 0", hintIdx, availIdx, unavailIdx)
	}
	// hint (po PROBLEM CONTEXT) < available manifest < unavailable note.
	if hintIdx >= availIdx || availIdx >= unavailIdx {
		t.Fatalf("zlé poradie sekcií: hint=%d avail=%d unavail=%d (čakám hint<avail<unavail):\n%s",
			hintIdx, availIdx, unavailIdx, first)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
