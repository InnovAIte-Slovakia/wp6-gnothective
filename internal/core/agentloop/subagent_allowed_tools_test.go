// Testy S3 — subagent BUILD ALLOWED TOOLS run-reality filter
// BuildSubAgentPrompt inzeruje whitelist ∩ handled-set (handled =
// Config.HandledTools, prebieha z loop.go runSubAgentLoop). Whitelist arrays
// (SubAgentToolWhitelist) a enforcement (SubAgentAllows, názová kontrola) sú
// NEDOTKNUTÉ — filter je len v rende. Čisto in-memory (priamy build + dispatch
// s fakeLLM), žiadna DB ani LLM. I7: prázdny handled → unchanged rendering.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// allowedToolsSentence — veta ALLOWED TOOLS so zoznamom pre asercie
// (presný tvar BuildSubAgentPrompt renderu).
func allowedToolsSentence(list string) string {
	return "You may ONLY use these tools: " + list + ". "
}

// noneToolsSentence — L1 veta pre prázdny prienik whitelist∩handled (R1:
// explicitná nula nástrojov namiesto dangling ": . ").
const noneToolsSentence = "You may ONLY use these tools: (none — reason from context, do not call any tool). "

// TestBuildSubAgentPrompt_EmptyHandledUnchanged (I7, R1/L2 hardened): nil aj
// prázdny handled → WHOLE-PROMPT byte-identity oproti referencii bez handled
// (mirror lead-side TestHandledTools_EmptyIsByteIdentical) + kotva pred#152
// tvaru (celá whitelist veta, žiadny L1 "(none" marker — ten patrí len do
// non-empty handled s prázdnom prienikom).
func TestBuildSubAgentPrompt_EmptyHandledUnchanged(t *testing.T) {
	for _, subType := range []SubAgentType{SubAgentSearch, SubAgentAnalyze, SubAgentVerify} {
		wl := SubAgentToolWhitelist[subType]
		reference := BuildSubAgentPrompt(subType, wl, nil)
		if got := BuildSubAgentPrompt(subType, wl, []string{}); got != reference {
			t.Fatalf("%s: empty handled zmenil prompt (whole-prompt identity):\ngot:  %q\nwant: %q", subType, got, reference)
		}
		if want := allowedToolsSentence(strings.Join(wl, ", ")); !strings.Contains(reference, want) {
			t.Fatalf("%s: chýba unchanged veta pred #152 %q:\n%s", subType, want, reference)
		}
		if strings.Contains(reference, "(none") {
			t.Fatalf("%s: empty-handled render obsahuje L1 empty-intersection marker (I7 regresia):\n%s", subType, reference)
		}
	}
}

// TestBuildSubAgentPrompt_VerifyHidesDeadGetEvidence (AC #152): verify
// whitelist {get_evidence, loki_query, prom_query} ∩ handled 8 → inzeruje len
// loki_query/prom_query; get_evidence (dead — subagent zdieľa l.runTool, tam
// taktiež zomiera) nesmie byť v prompte nijak.
func TestBuildSubAgentPrompt_VerifyHidesDeadGetEvidence(t *testing.T) {
	got := BuildSubAgentPrompt(SubAgentVerify, SubAgentToolWhitelist[SubAgentVerify], handledProdLike)
	if !strings.Contains(got, allowedToolsSentence("loki_query, prom_query")) {
		t.Fatalf("verify: chýba filtrovaná veta (whitelist poradie zachované):\n%s", got)
	}
	if strings.Contains(got, "get_evidence") {
		t.Fatalf("verify prompt inzeruje dead get_evidence (regresia #152):\n%s", got)
	}
}

// TestBuildSubAgentPrompt_AnalyzeIntersection: analyze whitelist
// {get_evidence, loki_query, prom_query, gitlab_create_issue} (review finding #249 E4.2
// pridal observability nástroje) ∩ handledProdLike → {loki_query, prom_query}
// v poradí whitelistu; get_evidence (dead) ani create_issue (write bez handlera
// v handledProdLike) sa neinzerujú. L1 explicitná "(none …)" veta ostáva
// pokrytá nižšie pre prienik, ktorý je naozaj prázdny (whitelist array samotný
// je nedotknutý, I4).
func TestBuildSubAgentPrompt_AnalyzeIntersection(t *testing.T) {
	got := BuildSubAgentPrompt(SubAgentAnalyze, SubAgentToolWhitelist[SubAgentAnalyze], handledProdLike)
	if strings.Contains(got, "get_evidence") {
		t.Fatalf("analyze prompt inzeruje dead get_evidence (regresia #152):\n%s", got)
	}
	if strings.Contains(got, "gitlab_create_issue") {
		t.Fatalf("analyze prompt inzeruje create_issue bez handlera (regresia #152/#180):\n%s", got)
	}
	if !strings.Contains(got, allowedToolsSentence("loki_query, prom_query")) {
		t.Fatalf("analyze: chýba filtrovaná veta loki_query, prom_query (poradie whitelistu, E4):\n%s", got)
	}
	if strings.Contains(got, allowedToolsSentence("")) {
		t.Fatalf("analyze: dangling \": . \" vety (L1 regresia):\n%s", got)
	}

	// I4: whitelist array je nedotknutý (source-of-truth pre enforcement).
	wl := SubAgentToolWhitelist[SubAgentAnalyze]
	want := []string{"get_evidence", "loki_query", "prom_query", "gitlab_create_issue"}
	if len(wl) != len(want) {
		t.Fatalf("SubAgentToolWhitelist[analyze]=%v, čakám %v", wl, want)
	}
	for i := range want {
		if wl[i] != want[i] {
			t.Fatalf("SubAgentToolWhitelist[analyze][%d]=%q, čakám %q", i, wl[i], want[i])
		}
	}

	// L1: prienik, ktorý je naozaj prázdny (handled bez prieniku s whitelistom),
	// musí aj naďalej renderovať explicitnú nulovú vetu — žiadny dangling ": . ".
	disjoint := BuildSubAgentPrompt(SubAgentAnalyze, SubAgentToolWhitelist[SubAgentAnalyze], []string{"tempo_trace"})
	if !strings.Contains(disjoint, noneToolsSentence) {
		t.Fatalf("analyze (disjoint handled): chýba L1 explicitná veta s nulovými nástrojmi:\n%s", disjoint)
	}
}

// TestBuildSubAgentPrompt_AnalyzeAdvertisesWriteTool — requirement S3
// keď handled obsahuje write nástroj gitlab_create_issue (env-gated klient
// nakonfigurovaný), analyze ALLOWED TOOLS ho inzeruje (whitelist ∩ handled);
// search/verify prompt ho NIKDY neinzerujú (write politika — zápisy len
// analyze fáza; SubAgentAllows ich aj tak odmietne).
func TestBuildSubAgentPrompt_AnalyzeAdvertisesWriteTool(t *testing.T) {
	handled := append(append([]string{}, handledProdLike...), "gitlab_create_issue")
	got := BuildSubAgentPrompt(SubAgentAnalyze, SubAgentToolWhitelist[SubAgentAnalyze], handled)
	// review finding #249 E4.2: analyze má aj loki_query/prom_query (observability), takže
	// veta je whitelist ∩ handled v poradí whitelistu — create_issue je POSLEDNÝ.
	if !strings.Contains(got, allowedToolsSentence("loki_query, prom_query, gitlab_create_issue")) {
		t.Fatalf("analyze prompt neinzeruje create_issue s handlerom:\n%s", got)
	}
	for _, subType := range []SubAgentType{SubAgentSearch, SubAgentVerify} {
		other := BuildSubAgentPrompt(subType, SubAgentToolWhitelist[subType], handled)
		if strings.Contains(other, "gitlab_create_issue") {
			t.Fatalf("%s prompt inzeruje write nástroj (write politika: len analyze):\n%s", subType, other)
		}
	}
}

// TestBuildSubAgentPrompt_SearchIntersectionOrder: search whitelist (14 mien)
// ∩ handled 12 (S2: tempo_trace/tempo_search/dns_resolve; S3
// orbit_executions/orbit_env_summary pribudli do runner-setu; S4b: litellm_api
// — statická advertisement; #187: loki_label_values runner-served, ale MIMO
// whitelistu → ∩ ho nepridáva) → {loki_query, prom_query, tempo_trace,
// tempo_search, orbit_executions, orbit_env_summary, dns_resolve, litellm_api,
// web_search, web_fetch} v poradí whitelistu (docs_query nie je v search
// whiteliste — ∩ ho nepridáva; zvyšné datasource mená z whitelistu vypadnú).
func TestBuildSubAgentPrompt_SearchIntersectionOrder(t *testing.T) {
	got := BuildSubAgentPrompt(SubAgentSearch, SubAgentToolWhitelist[SubAgentSearch], handledProdLike)
	if !strings.Contains(got, allowedToolsSentence("loki_query, prom_query, tempo_trace, tempo_search, orbit_executions, orbit_env_summary, dns_resolve, litellm_api, web_search, web_fetch")) {
		t.Fatalf("search: chýba veta loki_query, prom_query, tempo_trace, tempo_search, orbit_executions, orbit_env_summary, dns_resolve, litellm_api, web_search, web_fetch (poradie whitelistu):\n%s", got)
	}
	for _, dead := range []string{"k8s_read", "db_select"} {
		if strings.Contains(got, dead) {
			t.Fatalf("search prompt inzeruje dead %q (regresia #152):\n%s", dead, got)
		}
	}
}

// TestCallAgent_HandledToolsThreadSubAgentPrompt: handled-set pretečie celou
// dispatch cestou (Config → runSubAgentLoop → BuildSubAgentPrompt) — verify
// sub-agent request má v system prompte filtrovanú ALLOWED TOOLS sekciu
// (get_evidence absent, loki/prom prítomné).
func TestCallAgent_HandledToolsThreadSubAgentPrompt(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"verify","task":"verify X"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5), // verify sub-agent
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{
		LLMClient:        llm,
		Tools:            tools.NewCatalog(),
		ToolRunner:       &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{},
		ReportSink:       &fakeSink{},
		HandledTools:     handledProdLike,
	})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	found := false
	for _, r := range llm.reqs {
		if !strings.Contains(r.System, "verify SUB-AGENT") {
			continue // lead / iný sub-agent request
		}
		found = true
		if strings.Contains(r.System, "get_evidence") {
			t.Fatalf("dispatch: verify system prompt inzeruje dead get_evidence:\n%s", r.System)
		}
		if !strings.Contains(r.System, allowedToolsSentence("loki_query, prom_query")) {
			t.Fatalf("dispatch: chýba filtrovaná ALLOWED TOOLS veta:\n%s", r.System)
		}
	}
	if !found {
		t.Fatal("žiadny verify SUB-AGENT request v fakeLLM.reqs (dispatch neprebehol?)")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
