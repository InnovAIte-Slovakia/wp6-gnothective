// Testy S1 — agentloop.Config.HandledTools: run-reality filter sekcie
// AVAILABLE TOOLS (buildUserContext). Manifest render inzeruje IBA nástroje s
// reálnym handlerom pre tento beh (handled-set od cmd ∪ loop-internal call_agent
// + refetch_evidence keď EvidenceFetcher≠nil). Čisto in-memory (fake LLM,
// priamy buildUserContext call), žiadna DB ani LLM. Kľúčová garancia I7:
// prázdny/nil HandledTools → byte-identický prompt (no-op, rovnaký princíp ako
// EvidenceHint (evidence_hint_test.go) / UnavailableToolsNote
// (unavailable_tools_prompt_test.go)). Manifest() (enforcement) ostáva
// nefiltrovaný — filter je len v rende.
package agentloop

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// handledProdLike — runner-served mená, ktoré dodáva produkčný wiring (cmd
// handledToolsForRun s nenil mcp.Bridge): mcpToolsRunner 12 (loki/prom/tempo
// raw-query + loki_label_values discovery (#187) + orbit dvojica + dns_resolve
// + litellm_api + web_search/web_fetch/docs_query MCP; S2 rozšíril
// runner-set o tempo_trace/tempo_search/dns_resolve, S3 o orbit_executions/
// orbit_env_summary, S4b o litellm_api — statická advertisement,
// LITELLM_BASE_URL má default, #187 o loki_label_values). call_agent a
// refetch_evidence v ňom ZÁMERNE nie sú — tie pripája agentloop sám
// (loop-internal handlery).
var handledProdLike = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "litellm_api", "docs_query"}

// manifestLine — tool-riadok Manifest() formátu "- <name>: ..." na účely
// asercií (presný tvar z registry.Manifest, nie voľný substring).
func manifestLine(name string) string { return "- " + name + ":" }

// countToolLines — počet manifest tool-riadkov ("- name: ...") v prompte
// (tieň rovnakej klasifikácie ako filter — manifestToolLineName).
func countToolLines(prompt string) int {
	n := 0
	for _, line := range strings.Split(prompt, "\n") {
		if _, ok := manifestToolLineName(line); ok {
			n++
		}
	}
	return n
}

// TestHandledTools_AdvertisesOnlyAlive (AC): plný catalog (23) +
// handled 12 + non-nil EvidenceFetcher → AVAILABLE TOOLS inzeruje EXAKTNE 14
// alive (12 runner + call_agent + refetch_evidence); get_evidence/list_problems
// a 6 datasource F-309 nástrojov je NEPRÍTOMNÝch (dead → prompt klamal).
func TestHandledTools_AdvertisesOnlyAlive(t *testing.T) {
	loop := NewAgentLoop(Config{
		LLMClient:       &fakeLLM{},
		Tools:           tools.NewCatalog(),
		HandledTools:    handledProdLike,
		EvidenceFetcher: &fakeFetcher{raw: []byte("x")},
	})
	got := loop.buildUserContext(baseInput())

	if !strings.Contains(got, "AVAILABLE TOOLS") {
		t.Fatalf("chýba sekcia AVAILABLE TOOLS:\n%s", got)
	}
	alive := append(append([]string{}, handledProdLike...), CallAgentToolName, "refetch_evidence")
	for _, name := range alive {
		if !strings.Contains(got, manifestLine(name)) {
			t.Fatalf("alive nástroj %q chýba v AVAILABLE TOOLS:\n%s", name, got)
		}
	}
	for _, dead := range []string{
		"get_evidence", "list_problems",
		"k8s_read", "db_select", "zabbix_api", "gitlab_code_search",
		"argocd_api", "harbor_api",
	} {
		if strings.Contains(got, manifestLine(dead)) {
			t.Fatalf("dead nástroj %q inzerovaný v AVAILABLE TOOLS (regresia #152):\n%s", dead, got)
		}
	}
	if n := countToolLines(got); n != 15 {
		t.Fatalf("AVAILABLE TOOLS má %d tool-riadkov, čakám presne 15:\n%s", n, got)
	}
}

// TestHandledTools_RefetchAbsentWithoutFetcher (loop-internal Alive-iff):
// EvidenceFetcher nil → doRefetch je mŕtvy → refetch_evidence sa nesmie
// inzerovať; call_agent ANI (handleCallAgent je alive vždy).
func TestHandledTools_RefetchAbsentWithoutFetcher(t *testing.T) {
	loop := NewAgentLoop(Config{
		LLMClient:    &fakeLLM{},
		Tools:        tools.NewCatalog(),
		HandledTools: handledProdLike,
	})
	got := loop.buildUserContext(baseInput())
	if strings.Contains(got, manifestLine("refetch_evidence")) {
		t.Fatalf("refetch_evidence inzerovaný bez EvidenceFetcher (alive-iff regresia):\n%s", got)
	}
	if !strings.Contains(got, manifestLine(CallAgentToolName)) {
		t.Fatalf("call_agent chýba (loop-internal, alive vždy):\n%s", got)
	}
	if n := countToolLines(got); n != 14 {
		t.Fatalf("tool-riadkov=%d, čakám 14 (13 handled + call_agent):\n%s", n, got)
	}
}

// TestHandledTools_EmptyIsByteIdentical (I7, no-op guard): nil aj prázdny slice
// → byte-identický výstup oproti referenčnému loopu bez poľa — a ten nesie
// nefiltrovaných 23 nástrojov (stav pred #152).
func TestHandledTools_EmptyIsByteIdentical(t *testing.T) {
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}, Tools: tools.NewCatalog()}).buildUserContext(baseInput())
	for name, handled := range map[string][]string{"nil": nil, "prazdny": {}} {
		loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, Tools: tools.NewCatalog(), HandledTools: handled})
		if got := loop.buildUserContext(baseInput()); got != reference {
			t.Fatalf("HandledTools %s zmenil prompt:\ngot:  %q\nwant: %q", name, got, reference)
		}
	}
	// reference inzeruje aj dead nástrojov (dôkaz nefiltrovanej no-op identity).
	for _, spot := range []string{"get_evidence", "litellm_api", "refetch_evidence"} {
		if !strings.Contains(reference, manifestLine(spot)) {
			t.Fatalf("referenčný prompt neobsahuje %q (čakám nefiltrovaných 23):\n%s", spot, reference)
		}
	}
}

// TestHandledTools_UnregisteredNameIgnored (∩ registry): meno mimo registry sa
// do AVAILABLE TOOLS nemôže dostať — render pochádza len z Manifestu, filter
// dokáže iba odoberať, nie pridávať.
func TestHandledTools_UnregisteredNameIgnored(t *testing.T) {
	handled := append(append([]string{}, handledProdLike...), "no_such_tool")
	loop := NewAgentLoop(Config{
		LLMClient:       &fakeLLM{},
		Tools:           tools.NewCatalog(),
		HandledTools:    handled,
		EvidenceFetcher: &fakeFetcher{raw: []byte("x")},
	})
	got := loop.buildUserContext(baseInput())
	if strings.Contains(got, "no_such_tool") {
		t.Fatalf("neregistrované meno sa objavilo v prompte:\n%s", got)
	}
	if n := countToolLines(got); n != 15 {
		t.Fatalf("tool-riadkov=%d, čakám 15 (neregistr. pridaný nevadí):\n%s", n, got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
