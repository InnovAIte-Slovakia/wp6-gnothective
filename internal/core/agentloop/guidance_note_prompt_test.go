// Testy requirement S4 — agentloop.Config.GuidanceNote seam: render
// dynamického INVESTIGATION GUIDANCE bloku (empty-result retry politika +
// category-gated argocd hint z cmd vrstvy) v PRVEJ user správe (buildUserContext)
// po DataSourceContext bloku (posledná sekcia). Čisto in-memory (fake LLM) —
// žiadna DB. Kľúčová garancia: prázdny GuidanceNote → byte-identický prompt
// (no-op), rovnaký princíp ako EvidenceHint/CorrectionMemory/DataSourceContext.
// Text + category gate robí volajúci (cmd investigationExecutor.guidanceNoteFor),
// nie agentloop — core injection je VERBATIM.
package agentloop

import (
	"context"
	"strings"
	"testing"
)

// gnBlock — testovací guidance blok (produkcia ho dostáva verbatim). Jazyk =
// EN (rovnaký precedens ako EvidenceHint/CorrectionMemory/DataSourceContext —
// prvá user správa je celá EN, konzistencia promptu > jazyk docs). Obsahuje
// obe časti (generickú aj category-gated) — seam renderuje verbatim, gating
// je vec cmd vrstvy.
func gnBlock() string {
	return "INVESTIGATION GUIDANCE (avoid false UNRESOLVED on empty results)\n" +
		"- If a query returns empty results, do NOT conclude UNRESOLVED immediately: retry with alternative label values via loki_label_values.\n" +
		"- Kubernetes category problems: when expected objects appear missing or absent (e.g. CRDs, Deployments), verify their declared state in Argo CD Applications via argocd_api before concluding they do not exist.\n"
}

// TestGuidanceNote_RendersInFirstUserMessage (S4 seam): neprázdny
// GuidanceNote → prvá user správa obsahuje guidance blok (verbatim z
// Config.GuidanceNote) s menovanými nástrojmi.
func TestGuidanceNote_RendersInFirstUserMessage(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, GuidanceNote: gnBlock()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	for _, want := range []string{
		"INVESTIGATION GUIDANCE (avoid false UNRESOLVED on empty results)",
		"loki_label_values",
		"argocd_api",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
}

// TestGuidanceNote_EmptyIsNoOp (S4 no-op guard): prázdny
// GuidanceNote → prvá user správa byte-identická s výstupom bez poľa
// (referenčný agentloop). I7 invariant.
func TestGuidanceNote_EmptyIsNoOp(t *testing.T) {
	withField := NewAgentLoop(Config{LLMClient: &fakeLLM{}, GuidanceNote: ""})
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}})

	got := withField.buildUserContext(baseInput())
	want := reference.buildUserContext(baseInput())

	if got != want {
		t.Fatalf("prázdny GuidanceNote zmenil prompt:\ngot:  %q\nwant: %q", got, want)
	}
	if strings.Contains(got, "INVESTIGATION GUIDANCE") {
		t.Fatalf("prázdny GuidanceNote predsa renderuje obsah:\n%s", got)
	}
}

// TestGuidanceNote_PlacedAfterDataSourceContext (S4 placement)
// keď sú neprázdne VŠETKY dynamické bloky (UnavailableToolsNote +
// DataSourceContext + GuidanceNote), guidance sa renderuje AZA
// DataSourceContext blokom (posledná sekcia prvej user správy — rovnaký
// insert-point princíp ako DataSourceContext za UnavailableToolsNote).
func TestGuidanceNote_PlacedAfterDataSourceContext(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	note := "UNAVAILABLE TOOLS (registered but no handler this run — do NOT call): tempo_trace\n"
	loop := NewAgentLoop(Config{
		LLMClient:            llm,
		UnavailableToolsNote: note,
		DataSourceContext:    dsBlock(),
		GuidanceNote:         gnBlock(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	noteIdx := strings.Index(first, "UNAVAILABLE TOOLS")
	dsIdx := strings.Index(first, "DATASOURCE CONTEXT")
	gnIdx := strings.Index(first, "INVESTIGATION GUIDANCE")
	if noteIdx < 0 || dsIdx < 0 || gnIdx < 0 {
		t.Fatalf("noteIdx=%d dsIdx=%d gnIdx=%d — všetky musia byť >= 0", noteIdx, dsIdx, gnIdx)
	}
	if gnIdx < dsIdx || dsIdx < noteIdx {
		t.Fatalf("poradie blokov regresia (chcené unavailable < datasource < guidance):\n%s", first)
	}
	// Posledná sekcia: guidance blok končí prompt (posledný riadok = posledný
	// riadok guidance bloku, žiadny trailing obsah za ním).
	if !strings.HasSuffix(first, "before concluding they do not exist.\n") {
		t.Fatalf("guidance blok nemá byť posledná sekcia prvej user správy:\n%s", first)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
