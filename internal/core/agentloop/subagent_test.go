// Sub-agent protocol + whitelist unit testy (requirement F-305).
// Overujú: typy/modely, per-type whitelisty, fork-bomb guard (call_agent v
// žiadnom whiteliste), a per-investigation concurrency limiter (max 3).
package agentloop

import (
	"context"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestSubAgentTypeConstants: tri typy + modely per F-305:105 (verbatim).
func TestSubAgentTypeConstants(t *testing.T) {
	if SubAgentSearch != "search" || SubAgentAnalyze != "analyze" || SubAgentVerify != "verify" {
		t.Fatalf("typy: search=%q analyze=%q verify=%q", SubAgentSearch, SubAgentAnalyze, SubAgentVerify)
	}
	if got := SubAgentModelFor(SubAgentAnalyze); got != "deepseek-v4.1-flash" {
		t.Fatalf("analyze model=%q, čakám deepseek-v4.1-flash", got)
	}
	if got := SubAgentModelFor(SubAgentSearch); got != "mimo-2.6-flash" {
		t.Fatalf("search model=%q, čakám mimo-2.6-flash", got)
	}
	if got := SubAgentModelFor(SubAgentVerify); got != "mimo-2.6-flash" {
		t.Fatalf("verify model=%q, čakám mimo-2.6-flash", got)
	}
	if IsValidSubAgentType("search") && IsValidSubAgentType("lead") {
		t.Fatalf("lead nemá byť validný sub-agent typ")
	}
	if IsValidSubAgentType("bogus") {
		t.Fatalf("neznámy typ nemá byť validný")
	}
}

// TestSubAgentWhitelist_Search: search whitelist = §2.3b riadok
// (verbatim, Frozen Spec v1 rozhodnutie pridáva orbit_env_summary +
// gitlab_code_search); call_agent/write/get_evidence NIE sú povolené.
func TestSubAgentWhitelist_Search(t *testing.T) {
	want := []string{
		"loki_query", "prom_query", "tempo_trace", "tempo_search",
		"orbit_executions", "orbit_env_summary", "k8s_read", "db_select",
		"dns_resolve", "zabbix_api", "litellm_api", "web_search",
		"web_fetch", "gitlab_code_search",
	}
	got := SubAgentToolWhitelist[SubAgentSearch]
	if len(got) != len(want) {
		t.Fatalf("search whitelist len=%d, čakám %d (%v)", len(got), len(want), got)
	}
	for _, w := range want {
		if !SubAgentAllows(SubAgentSearch, w) {
			t.Fatalf("search nemá povolený %q (čakán povolený)", w)
		}
	}
	// search NEMÁ: call_agent, write tooly (gitlab_create_issue — write politika
	// len analyze fáza), get_evidence (analyze tool).
	for _, forbidden := range []string{"call_agent", "write", "gitlab_create_issue", "get_evidence"} {
		if SubAgentAllows(SubAgentSearch, forbidden) {
			t.Fatalf("search NESMIE povoliť %q", forbidden)
		}
	}
}

// TestSubAgentWhitelist_Analyze: analyze = {get_evidence, loki_query,
// prom_query, gitlab_create_issue} — write nástroj (requirement S3
// §2.3 write politika) je dostupný LEN analyze fáze; review finding (#249
// §E4.2) pridáva observability nástroje, bez ktorých analyze nemal čím
// získať protidôkaz k vlastnému tvrdeniu (delegácia bola mŕtvy kód, RC-E).
// Whitelist je jediný zdroj enforce (SubAgentAllows) aj render.
func TestSubAgentWhitelist_Analyze(t *testing.T) {
	want := []string{"get_evidence", "loki_query", "prom_query", "gitlab_create_issue"}
	got := SubAgentToolWhitelist[SubAgentAnalyze]
	if len(got) != len(want) {
		t.Fatalf("analyze whitelist=%v, čakám %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("analyze whitelist[%d]=%q, čakám %q (%v)", i, got[i], w, got)
		}
		if !SubAgentAllows(SubAgentAnalyze, w) {
			t.Fatalf("analyze nemá povolený %q", w)
		}
	}
	// analyze NEMÁ web/k8s search tooly ani call_agent (fork-bomb guard).
	for _, forbidden := range []string{"web_search", "web_fetch", "call_agent", "k8s_read", "db_select"} {
		if SubAgentAllows(SubAgentAnalyze, forbidden) {
			t.Fatalf("analyze NESMIE povoliť %q", forbidden)
		}
	}
}

// TestSubAgentWhitelist_Verify: verify = {get_evidence, loki_query, prom_query}.
func TestSubAgentWhitelist_Verify(t *testing.T) {
	got := SubAgentToolWhitelist[SubAgentVerify]
	if len(got) != 3 {
		t.Fatalf("verify whitelist len=%d, čakám 3 (%v)", len(got), got)
	}
	for _, w := range []string{"get_evidence", "loki_query", "prom_query"} {
		if !SubAgentAllows(SubAgentVerify, w) {
			t.Fatalf("verify nemá povolený %q", w)
		}
	}
	// verify NEMÁ: call_agent, web_*, k8s_*, write tooly (gitlab_create_issue —
	// write len analyze fáza).
	for _, forbidden := range []string{"call_agent", "web_search", "web_fetch", "k8s_read", "db_select", "gitlab_create_issue"} {
		if SubAgentAllows(SubAgentVerify, forbidden) {
			t.Fatalf("verify NESMIE povoliť %q", forbidden)
		}
	}
}

// TestSubAgentWhitelist_NoCallAgent: call_agent NIE JE v žiadnom sub-agent
// whiteliste — fork-bomb guard priamo v mape/pomôcke (in code, not prompt).
func TestSubAgentWhitelist_NoCallAgent(t *testing.T) {
	for _, typ := range []SubAgentType{SubAgentSearch, SubAgentAnalyze, SubAgentVerify} {
		for _, tool := range SubAgentToolWhitelist[typ] {
			if tool == CallAgentToolName {
				t.Fatalf("call_agent sa ocitol v whiteliste typu %q (fork-bomb)", typ)
			}
		}
		// Explicitná guard: aj keby bol názov v mape, SubAgentAllows ho zamietne.
		if SubAgentAllows(typ, CallAgentToolName) {
			t.Fatalf("SubAgentAllows(%q, call_agent) = true, čakám false", typ)
		}
	}
}

// TestSubAgentKind: mapping na investigate.AgentKind.
func TestSubAgentKind(t *testing.T) {
	if subAgentKind(SubAgentSearch) != investigate.SearchAgent {
		t.Fatalf("search kind")
	}
	if subAgentKind(SubAgentVerify) != investigate.VerifyAgent {
		t.Fatalf("verify kind")
	}
	if subAgentKind(SubAgentAnalyze) != investigate.AnalyzeAgent {
		t.Fatalf("analyze kind")
	}
	if subAgentMaxSteps(SubAgentAnalyze) != investigate.DefaultBudgetLimits().AnalyzeMaxSteps {
		t.Fatalf("analyze max steps")
	}
	if subAgentMaxSteps(SubAgentSearch) != investigate.DefaultBudgetLimits().SubAgentMaxSteps {
		t.Fatalf("search max steps")
	}
}

// TestSubAgentMaxSteps_D4Parity — review finding (#249, §E4.4 + §8 D4): jediný
// zdroj pravdy je investigate.DefaultSubAgentMaxSteps (20). Pinuje tri strany
// naraz — konštantu, DefaultBudgetLimits a enforcement helper — takže hardcode
// drift v ktoromkoľvek z nich test zhodí. Capy, ktoré sa NEMENIA (3 paralelné,
// lead 10 call_agent), sú pinuté nižšie ako regresia.
func TestSubAgentMaxSteps_D4Parity(t *testing.T) {
	if investigate.DefaultSubAgentMaxSteps != 20 {
		t.Fatalf("DefaultSubAgentMaxSteps=%d, čakám 20 (D4)", investigate.DefaultSubAgentMaxSteps)
	}
	if got := investigate.DefaultBudgetLimits().SubAgentMaxSteps; got != 20 {
		t.Fatalf("DefaultBudgetLimits().SubAgentMaxSteps=%d, čakám 20", got)
	}
	for _, typ := range []SubAgentType{SubAgentSearch, SubAgentVerify} {
		if got := subAgentMaxSteps(typ); got != 20 {
			t.Fatalf("subAgentMaxSteps(%q)=%d, čakám 20 (single source)", typ, got)
		}
	}
	// analyze ostáva 1 (D4 sa ho netýka).
	if got := subAgentMaxSteps(SubAgentAnalyze); got != 1 {
		t.Fatalf("analyze steps=%d, čakám 1 (D4 nezmenené)", got)
	}
}

// TestSubAgentCapsUnchanged — review finding §E4.4: concurrency 3 a lead 10 call_agent
// sú BEZ ZMENY (mení sa len SubAgentMaxSteps). Regresný pin proti tichému
// rozšíreniu capov pri E4.
func TestSubAgentCapsUnchanged(t *testing.T) {
	if MaxConcurrentSubAgents != 3 {
		t.Fatalf("MaxConcurrentSubAgents=%d, čakám 3 (bez zmeny)", MaxConcurrentSubAgents)
	}
	if got := investigate.DefaultBudgetLimits().LeadMaxCallAgent; got != 10 {
		t.Fatalf("LeadMaxCallAgent=%d, čakám 10 (bez zmeny)", got)
	}
}

// TestSubAgentLimiter_Max3: max 3 súbežné; 4. acquire blokuje kým sa slot
// neuvoľní (wait-group invariant).
func TestSubAgentLimiter_Max3(t *testing.T) {
	pool := newSubAgentLimiter(MaxConcurrentSubAgents)

	var releases []func()
	for i := 0; i < MaxConcurrentSubAgents; i++ {
		rel, err := pool.acquire(context.Background())
		if err != nil {
			t.Fatalf("acquire %d zlyhal: %v", i, err)
		}
		releases = append(releases, rel)
	}
	if pool.activeCount() != MaxConcurrentSubAgents {
		t.Fatalf("activeCount=%d, čakám %d", pool.activeCount(), MaxConcurrentSubAgents)
	}

	// 4. acquire blokuje (slot plný) → ctx timeout.
	blockCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := pool.acquire(blockCtx); err == nil {
		t.Fatalf("4. acquire sa nemal obslúžiť (sloty plné)")
	}

	// Uvoľni jeden slot → ďalší acquire prejde.
	releases[0]()
	if pool.activeCount() != MaxConcurrentSubAgents-1 {
		t.Fatalf("activeCount po release=%d, čakám %d", pool.activeCount(), MaxConcurrentSubAgents-1)
	}
	rel, err := pool.acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire po uvoľnení zlyhal: %v", err)
	}
	rel() // idempotentný release
	rel() // double-release nesmie panicnúť
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
