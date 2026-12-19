// Sub-agent protocol + whitelist (requirement F-305:104–108
// §2.3b:192–197). Tri druhy sub-agentov (search/analyze/verify), ich
// priradené modely a normatívne per-type whitelisty read-only nástrojov.
//
// Whitelist je ZDROJOM pravdy pre requirement (registrač nástrojov): overuje sa
// NÁZOV nástroja, nie existencia jeho implementácie. `call_agent` nie je
// v žiadnom whiteliste — fork-bomb guard priamo v kóde (nie v prompte):
// sub-agent nemôže spawnúť ďalšieho sub-agenta.
//
// ČISTÉ core jadro (D5 layering): stdlib-only + investigate (AgentKind). Žiadny
// store/config/cmd import. Exportované mapy (SubAgentModel, SubAgentToolWhitelist)
// sú source-of-truth pre neskorší tool registry (requirement) a wiring.
package agentloop

import (
	"context"
	"strings"
	"sync"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// CallAgentToolName — názov nástroja, ktorým lead spawnuje sub-agenta
// (§2.3b: jeden tool `call_agent(type, task, max_tokens)`). Zároveň
// fork-bomb sentinel: sub-agent emitujúci tento nástroj = hard error.
const CallAgentToolName = "call_agent"

// MaxConcurrentSubAgents — hard strop súbežných sub-agentov na jednu investigáciu
// (F-305: max 3 paralelne; efektívny parallelizmus navyše viazaný shared
// SlotAllocator na GNOT_MAX_CONCURRENT). Enforcement na orchestrátor level,
// NIE cez budget guard.
const MaxConcurrentSubAgents = 3

// SubAgentType — druh sub-agenta (search/analyze/verify). Lead nie je sub-agent.
type SubAgentType string

const (
	// SubAgentSearch — vyhľadávací sub-agent (dôkazy z read-only zdrojov).
	SubAgentSearch SubAgentType = "search"
	// SubAgentAnalyze — syntetizačný sub-agent (reasoning nad dodanou evidenciou).
	SubAgentAnalyze SubAgentType = "analyze"
	// SubAgentVerify — overovací sub-agent (replikácia dopytov).
	SubAgentVerify SubAgentType = "verify"
)

// SubAgentModel — per-type priradený model, odvodený z modelconfig defaultov
// (single source of truth, §2.3b:153): search=mimo-2.6-flash (#194)
// analyze=deepseek-v4.1-flash (#149), verify=mimo-2.6-flash (#194). Mapa ostáva
// exportovaná pre existujúce testy (SubAgentModelFor, IsValidSubAgentType); requirement gap (hard-coded
// hodnoty) je tým uzavretý — hodnoty sú teraz derivované z modelconfig, nie
// duplikované literály. Fallback reťazec rieši CompleteWithFallback (S2/S3 wiring),
// nie táto single-model mapa.
var SubAgentModel = map[SubAgentType]string{
	SubAgentSearch:  modelconfig.DefaultChain(modelconfig.RoleSearch).Primary(),
	SubAgentAnalyze: modelconfig.DefaultChain(modelconfig.RoleAnalyze).Primary(),
	SubAgentVerify:  modelconfig.DefaultChain(modelconfig.RoleVerify).Primary(),
}

// subAgentRole — modelconfig rola pre sub-agent typ (search/verify/analyze
// majú vlastnú rolu; lead nie je sub-agent → RoleLead). Použité pri chain
// rezolúcii (requirement wiring).
func subAgentRole(t SubAgentType) modelconfig.Role {
	switch t {
	case SubAgentSearch:
		return modelconfig.RoleSearch
	case SubAgentVerify:
		return modelconfig.RoleVerify
	case SubAgentAnalyze:
		return modelconfig.RoleAnalyze
	default:
		return modelconfig.RoleLead
	}
}

// SubAgentToolWhitelist — per-type whitelist povolených nástrojov
// (normatívna tabuľka §2.3b:192–197, verbatim názvy; requirement
// S3 dopĺňa write nástroj gitlab_create_issue LEN do analyze — write politika
// §2.3: "write len v analyze fáze, nie v explorácii"; search/verify
// write nástroj nikdy nedostanú — prípadný tool_call naň je hard error cez
// SubAgentAllows). review finding (§E4.2): analyze dostáva
// loki_query + prom_query — bez observability nástrojov nemal analyze čím
// získať protidôkaz k vlastnému tvrdeniu, takže delegácia bola mŕtvy kód
// (0/12 investigácií, RC-E). Search/verify zoznamy sa NEMENIA. `call_agent`
// nie je v žiadnom riadku (fork-bomb guard). Overuje sa NÁZOV, nie implementácia
// (registrač nástrojov = requirement).
var SubAgentToolWhitelist = map[SubAgentType][]string{
	SubAgentSearch: {
		"loki_query", "prom_query", "tempo_trace", "tempo_search",
		"orbit_executions", "orbit_env_summary", "k8s_read", "db_select",
		"dns_resolve", "zabbix_api", "litellm_api", "web_search",
		"web_fetch", "gitlab_code_search",
	},
	SubAgentAnalyze: {"get_evidence", "loki_query", "prom_query", "gitlab_create_issue"},
	SubAgentVerify:  {"get_evidence", "loki_query", "prom_query"},
}

// subAgentAllowedSet — cacheovaná O(1) množina povolených nástrojov per type
// (postavená raz z SubAgentToolWhitelist).
var subAgentAllowedSet = buildSubAgentAllowedSet()

func buildSubAgentAllowedSet() map[SubAgentType]map[string]struct{} {
	set := make(map[SubAgentType]map[string]struct{}, len(SubAgentToolWhitelist))
	for t, tools := range SubAgentToolWhitelist {
		m := make(map[string]struct{}, len(tools))
		for _, tool := range tools {
			m[tool] = struct{}{}
		}
		set[t] = m
	}
	return set
}

// IsValidSubAgentType — true pre search/analyze/verify.
func IsValidSubAgentType(t SubAgentType) bool {
	_, ok := SubAgentModel[t]
	return ok
}

// SubAgentModelFor — priradený model pre typ (neznámy → "").
func SubAgentModelFor(t SubAgentType) string {
	return SubAgentModel[t]
}

// subAgentKind — investigate.AgentKind pre budget accounting per type
// (search→SearchAgent, verify→VerifyAgent, analyze→AnalyzeAgent).
func subAgentKind(t SubAgentType) investigate.AgentKind {
	switch t {
	case SubAgentSearch:
		return investigate.SearchAgent
	case SubAgentVerify:
		return investigate.VerifyAgent
	case SubAgentAnalyze:
		return investigate.AnalyzeAgent
	default:
		return investigate.LeadAgent
	}
}

// subAgentMaxSteps — normatívny max krokov sub-agenta (search/verify
// investigate.DefaultSubAgentMaxSteps = 20 po D4 analyze
// AnalyzeMaxSteps = 1). Hodnota sa NEčíta z literálu: ide cez
// investigate.DefaultBudgetLimits(), takže jediný zdroj pravdy zostáva
// budget.go (parita pin v subagent_test.go).
func subAgentMaxSteps(t SubAgentType) int {
	limits := investigate.DefaultBudgetLimits()
	switch subAgentKind(t) {
	case investigate.AnalyzeAgent:
		return limits.AnalyzeMaxSteps
	default:
		return limits.SubAgentMaxSteps
	}
}

// SubAgentAllows — true keď tool patrí do whitelisty typu. `call_agent` je
// zamietnutý vždy (fork-bomb guard priamo tu, aj keby sa niekedy ocitol v mape).
func SubAgentAllows(t SubAgentType, tool string) bool {
	tool = strings.TrimSpace(tool)
	if tool == CallAgentToolName {
		return false
	}
	set, ok := subAgentAllowedSet[t]
	if !ok {
		return false
	}
	_, allowed := set[tool]
	return allowed
}

// subAgentLimiter — per-investigation brána súbežných sub-agentov (max 3).
// Channel-semaphore: acquire blokuje kým je voľný slot (alebo ctx), release je
// idempotentný. Zároveň slúži ako wait-group: activeCount() = práve bežiace.
type subAgentLimiter struct {
	sem chan struct{}
}

// newSubAgentLimiter — maxConcurrent ≤ 0 → MaxConcurrentSubAgents.
func newSubAgentLimiter(maxConcurrent int) *subAgentLimiter {
	if maxConcurrent <= 0 {
		maxConcurrent = MaxConcurrentSubAgents
	}
	return &subAgentLimiter{sem: make(chan struct{}, maxConcurrent)}
}

// acquire — získa slot (blokuje do uvoľnenia alebo zrušenia ctx). Vrátaný
// release closure je idempotentný (sync.Once) — double-release safe.
func (l *subAgentLimiter) acquire(ctx context.Context) (func(), error) {
	select {
	case l.sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-l.sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// activeCount — počet práve držaných slotov (0..max); testovací invariant.
func (l *subAgentLimiter) activeCount() int { return len(l.sem) }

// Generated/modified by AI Kilo, used model litellm/glm-5.3
