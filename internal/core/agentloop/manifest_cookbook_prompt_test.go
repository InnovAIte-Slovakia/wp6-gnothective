// Testy review finding — cookbook v AVAILABLE TOOLS (prvá user správa)
// cookbook sa renderuje IBA pre nástroje, ktoré prešli handled-setom
// (cmd handledToolsForRun + env-gated filter); vyfiltrovaný nástroj zmizne AJ
// s cookbookom. Bez handled-setu (legacy no-op cesta) sa cookbook NErenderuje —
// Manifest() ostáva byte-identický (pokryté TestHandledTools_EmptyIsByteIdentical).
package agentloop

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// cookbookBanned — texty cookbooku nástrojov MIMO handled-setu (nesmú sa
// objaviť v prompte; zabbix_api je env-gated nástroj bez klienta).
var cookbookBanned = []string{
	"problem.get",     // zabbix_api cookbook (env-gated, tento beh bez klienta)
	`"tags":true`,     // tempo_search cookbook
	"dash-normalized", // orbit_executions cookbook
}

// TestCookbook_OnlyHandledTools (review finding): handled subset
// {loki_query, prom_query, litellm_api} → ich cookbook je v prompte; cookbook
// vyfiltrovaných nástrojov (zabbix_api env-gated, tempo_search,
// orbit_executions) NIE; ich tool-riadky tiež nie.
func TestCookbook_OnlyHandledTools(t *testing.T) {
	loop := NewAgentLoop(Config{
		LLMClient:    &fakeLLM{},
		Tools:        tools.NewCatalog(),
		HandledTools: []string{"loki_query", "prom_query", "litellm_api"},
	})
	got := loop.buildUserContext(baseInput())

	for _, want := range []string{
		`use {service_name="litellm"} |= "error"`,
		`avoid {app="litellm"}`,
		"use litellm_deployment_failure_responses_total",
		`use {"resource":"health"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("handled nástroj cookbook chýba %q:\n%s", want, got)
		}
	}
	for _, dead := range []string{"zabbix_api", "tempo_search", "orbit_executions"} {
		if strings.Contains(got, manifestLine(dead)) {
			t.Fatalf("nehandled nástroj %q inzerovaný:\n%s", dead, got)
		}
	}
	for _, banned := range cookbookBanned {
		if strings.Contains(got, banned) {
			t.Fatalf("cookbook nehandled nástroja sa objavil v prompte (%q):\n%s", banned, got)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
