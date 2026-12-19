// Testy requirement — agentloop.Config.DataSourceContext seam: render
// datasource kontextu (Loki labely + inventár hodnôt + príklady LogQL) v PRVEJ
// user správe (buildUserContext) po UnavailableToolsNote bloku. Čisto
// in-memory (fake LLM) — žiadna DB ani Loki. Kľúčová garancia: prázdny
// DataSourceContext → byte-identický prompt (no-op), rovnaký princíp ako
// EvidenceHint (evidence_hint_test.go) a CorrectionMemory
// (correction_memory_prompt_test.go). Text + templating robí volajúci (cmd
// investigationExecutor.dataSourceContextFor), nie agentloop — core injection
// je VERBATIM.
package agentloop

import (
	"context"
	"strings"
	"testing"
)

// dsBlock — testovací datasource blok (produkcia ho dostáva verbatim; templating
// robí cmd investigationExecutor.dataSourceContextFor, nie agentloop). Jazyk =
// EN (rovnaký precedens ako EvidenceHint/CorrectionMemory — prvá user správa je
// celá EN, konzistencia promptu > jazyk docs). Nesie render kontrakt z cmd
// vrstvy: header + labely + hodnoty + príklad LogQL + anti-wildcard pravidlo.
func dsBlock() string {
	return "DATASOURCE CONTEXT (observability data for this run)\n" +
		"- Available Loki labels: namespace, service_name\n" +
		"- service_name values: argocd-server, gitaly\n" +
		"- Example LogQL: {service_name=\"gitaly\"} | logfmt | level=\"error\"\n" +
		"- RULE: never use empty wildcard selectors like {job=~\".+\"}; every selector must name at least one concrete label value.\n"
}

// TestDataSourceContext_RendersInFirstUserMessage (AK-1 seam)
// neprázdny DataSourceContext → prvá user správa obsahuje datasource blok
// (verbatim z Config.DataSourceContext).
func TestDataSourceContext_RendersInFirstUserMessage(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, DataSourceContext: dsBlock()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	for _, want := range []string{
		"DATASOURCE CONTEXT (observability data for this run)",
		"- Available Loki labels: namespace, service_name",
		"- service_name values: argocd-server, gitaly",
		`{service_name="gitaly"}`,
		"never use empty wildcard selectors",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
}

// TestDataSourceContext_EmptyIsNoOp (no-op guard): prázdny
// DataSourceContext → prvá user správa byte-identická s výstupom bez poľa
// (referenčný agentloop).
func TestDataSourceContext_EmptyIsNoOp(t *testing.T) {
	withField := NewAgentLoop(Config{LLMClient: &fakeLLM{}, DataSourceContext: ""})
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}})

	got := withField.buildUserContext(baseInput())
	want := reference.buildUserContext(baseInput())

	if got != want {
		t.Fatalf("prázdny DataSourceContext zmenil prompt:\ngot:  %q\nwant: %q", got, want)
	}
	if strings.Contains(got, "DATASOURCE CONTEXT") {
		t.Fatalf("prázdny DataSourceContext predsa renderuje obsah:\n%s", got)
	}
}

// TestDataSourceContext_PlacedAfterUnavailableToolsNote (placement)
// keď sú neprázdne OBE (UnavailableToolsNote AJ DataSourceContext),
// DataSourceContext sa renderuje AZA UnavailableToolsNote blokom (posledná
// sekcia prvej user správy — rovnaký insert-point princíp ako CorrectionMemory
// za EvidenceHint).
func TestDataSourceContext_PlacedAfterUnavailableToolsNote(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	note := "UNAVAILABLE TOOLS (registered but no handler this run — do NOT call): tempo_trace\n"
	loop := NewAgentLoop(Config{
		LLMClient:            llm,
		UnavailableToolsNote: note,
		DataSourceContext:    dsBlock(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	noteIdx := strings.Index(first, "UNAVAILABLE TOOLS")
	dsIdx := strings.Index(first, "DATASOURCE CONTEXT")
	if noteIdx < 0 || dsIdx < 0 {
		t.Fatalf("noteIdx=%d dsIdx=%d — obe musia byť >= 0", noteIdx, dsIdx)
	}
	if dsIdx < noteIdx {
		t.Fatalf("DataSourceContext renderovaný PRED UnavailableToolsNote (regresia poradia):\n%s", first)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
