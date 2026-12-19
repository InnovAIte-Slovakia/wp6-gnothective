package main

// MCP tool runner: dispatch entry point, integration dispatch, handled/unavailable
// tool sets and runner-served tool advertisement.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// mcpToolRunnerFor — per-run MCP ToolRunner (closure viaa investigationID,
// rovnaký vzor ako fallbackEventRecorder / EvidenceRecorder: porty sú
// bez-investigačné, viažu sa per-run z ExecutionInput). nil bridge → nil runner
// (agentloop runTool nil-safe → honest tool_error do agent kontextu).
func (e *investigationExecutor) mcpToolRunnerFor(investigationID string) agentloop.ToolRunner {
	if e.mcpBridge == nil {
		return nil
	}
	return &mcpToolsRunner{
		bridge:          e.mcpBridge,
		log:             e.log,
		investigationID: investigationID,
		// S2: raw-query klienty pre loki/prom/tempo
		// handlery; nil keď baseURL nebol nastavený → handler vráti honest
		// nil-seam error.
		lokiObs:  e.lokiObs,
		promObs:  e.promObs,
		tempoObs: e.tempoObs,
		// S3: orbit klient pre orbit_executions/orbit_env_summary
		// nil → honest nil-seam error ("orbit source not configured…").
		orbitObs: e.orbitObs,
		// S4a: harbor klient pre harbor_api; nil → honest
		// nil-seam error ("harbor source not configured…") — env-gated.
		harborObs: e.harborObs,
		// S4a: argocd klient pre argocd_api; nil → honest
		// nil-seam error ("argocd source not configured…") — env-gated.
		argocdObs: e.argocdObs,
		// S4b: gitlab klient pre gitlab_code_search; nil →
		// honest nil-seam error ("gitlab source not configured…") — env-gated.
		gitlabObs: e.gitlabObs,
		// S4b: litellm klient pre litellm_api; nil len pri
		// explicitne blanknutom env → honest nil-seam error ("litellm source
		// not configured…") — statická advertisement (LITELLM_BASE_URL default).
		litellmObs: e.litellmObs,
		// S5: zabbix klient pre zabbix_api; nil → honest
		// nil-seam error ("zabbix source not configured…") — env-gated.
		zabbixObs: e.zabbixObs,
		// requirement: sonar klient pre sonarqube_api; nil → honest
		// nil-seam error ("sonar source not configured…") — env-gated.
		sonarObs: e.sonarObs,
		// S3: audit_log repo pre write nástroj gitlab_create_issue
		// (riadok per úspešný create; nil v test wiringoch → skip).
		audit: e.repos.Audit,
	}
}

// unavailableToolsHandledThisRun — nástroje, ktoré MAJÚ pre tento beh reálny
// handler a preto NIE sú "unavailable" (model ich smie volať). 12 obsluhuje
// mcpToolsRunner: loki_query/loki_label_values (discovery hodnôt labelov,
// requirement S3)/prom_query/tempo_trace/tempo_search (raw-query
// S2 + S2) + orbit_executions/orbit_env_summary (orbit
// REST, S3) + dns_resolve (net.Resolver, S2) +
// litellm_api (LiteLLM proxy, S4b; statická advertisement) + 3 MCP
// nástroje (web_search/web_fetch/docs_query cez mcp.Bridge). call_agent
// sem patrí tiež, hoci ho mcpToolsRunner NEobsluhuje — obsluhuje ho priamo lead
// v agentloop.handleCallAgent (loop.go:756, sub-agent dispatch) SKÔR než bežný
// tool_call dôjde do mcpToolsRunner; je registrovaný (non-core) ale handler má,
// takže z unavailable zoznamu vypadáva (code-truth: inak by sme modelu tvrdili
// "nevolaj call_agent", hoci funguje).
//
// Pozn. (S2 zistenie, doplnené S4a): mapa je STATICKÁ — handledToolsForRun pre
// native klienty s in-cluster defaultom nerobí nil-drop (loki_query sa inzeruje
// aj s nil lokiObs; volanie vráti nil-seam honest error). Výnimky shrinku:
// MCP nástroje (nil-bridge) a env-gated nástroje (envGatedToolNames — AK-7,
// bez nakonfigurovaného klienta sa NEinzerujú).
var unavailableToolsHandledThisRun = map[string]bool{
	"loki_query": true, toolLokiLabelValues: true, toolLokiLabelNames: true, "prom_query": true,
	"tempo_trace": true, "tempo_search": true,
	"orbit_executions": true, "orbit_env_summary": true,
	"dns_resolve": true,
	"litellm_api": true,
	"web_search":  true, "web_fetch": true, "docs_query": true,
	"call_agent": true,
}

// envGatedToolNames — AK-7: nástroje, ktorých handler je
// PODMIENENÝ konfiguráciou — env pre ich endpoint NEMÁ default (na rozdiel od
// TEMPO_BASE_URL/ORBIT_API_BASE), takže bez vyplneného env klient nevznikne a
// handler reálne neexistuje. Inzerujú sa LEN keď je klient pre tento beh
// nakonfigurovaný (configuredEnvGated v toolHandledThisRun); inak ostávajú
// v unavailable note — prompt parita s pre-change stavom (AK-7: available
// tools note sa mení len pri nakonfigurovaných env). Množina je DISJOINT od
// statickej mapy (guard test); obe deklarácie (handled filter + note) idú cez
// toolHandledThisRun → drift je nemožný.
var envGatedToolNames = map[string]bool{
	toolHarborApi:         true, // HARBOR_BASE_URL (+ HARBOR_TOKEN) — S4a
	toolArgoCDApi:         true, // ARGOCD_BASE_URL (+ ARGOCD_AUTH_TOKEN) — S4a
	toolGitLabCodeSearch:  true, // GITLAB_API_BASE (+ GITLAB_PAT) — S4b
	toolGitLabCreateIssue: true, // GITLAB_API_BASE + GITLAB_PAT (write-ready) — S3/#180
	toolZabbixApi:         true, // ZABBIX_BASE_URL (+ ZABBIX_API_KEY alebo ZABBIX_USER+PASS) — S5/#179
	toolSonarQubeApi:      true, // SONAR_HOST_URL + SONAR_TOKEN (Bearer-only) — requirement
}

// toolHandledThisRun — má nástroj pre tento beh reálny handler? Statická mapa
// unavailableToolsHandledThisRun = vždy handled (in-cluster klienti/defaulty);
// env-gated tabuľka envGatedToolNames = handled LEN keď klient tohoto behu
// existuje (configuredEnvGated). Jediné miesto rozhodnutia pre
// handledToolsForRun AJ unavailableToolsNote → deklarácie nemôžu driftovať.
func toolHandledThisRun(name string, configuredEnvGated map[string]bool) bool {
	if envGatedToolNames[name] {
		return configuredEnvGated[name]
	}
	return unavailableToolsHandledThisRun[name]
}

// handledToolsForRun — JEDNÝ výpočet runner-served mien s handlerom pre tento
// beh, kŕmi agentloop.Config.HandledTools → AVAILABLE TOOLS run-reality filter
// Zdieľaný zdroj pravdy s unavailableToolsNote je helper
// toolHandledThisRun (statická mapa + env-gated tabuľka; note algoritmus je
// #134 pinnutý testami — drift oboch deklarácií je tak nemožný). Pravidlá:
//   - mená berieme z registry NameList (stabilné registračné poradie,
//     ∩ registry implicitné — filter dokáže iba odoberať z Manifestu),
//   - call_agent VYLÚČENÝ: handler síce má (agentloop.handleCallAgent intercept),
//     ale nie je runner-served — agentloop si ho pripája do filtru sám,
//   - nil-bridge shrink: MCP nástroje (web_search/web_fetch/docs_query) mimo
//     množiny, lebo bez bridgy nie sú obslúžené (mcpToolRunnerFor → nil runner),
//   - env-gated shrink (AK-7, S4a): nástroje z envGatedToolNames sa
//     inzerujú len keď je ich klient nakonfigurovaný (configuredEnvGated),
//     inak reálne nemajú handler → dead (parita s nil-bridge shrinkom).
//
// nil registry → nil → prázdny HandledTools → byte-identický prompt (no-op, I7).
func handledToolsForRun(reg *tools.Registry, bridge *mcp.Bridge, configuredEnvGated map[string]bool) []string {
	if reg == nil {
		return nil
	}
	var out []string
	for _, name := range reg.NameList() {
		if !toolHandledThisRun(name, configuredEnvGated) {
			continue // žiadny handler tento beh → dead, neinzerovať
		}
		if name == agentloop.CallAgentToolName {
			continue // loop-internal handler, nie runner-served
		}
		if bridge == nil && mcp.IsMCPTool(name) {
			continue // nil-bridge shrink: MCP nástroje reálne bez handlera
		}
		out = append(out, name)
	}
	return out
}

// subAgentOnlyToolsForRun — write nástroje vyhradené sub-agentom TOHTO behu
// (requirement S3; write politika §2.3: "write len v analyze
// fáze, nie v explorácii"). Feed pre agentloop.Config.SubAgentOnlyTools: lead
// tieto mená neinzeruje ani nevykoná (enforcement v agentloop.dispatchToolCall);
// smie ich volať len sub-agent typ, ktorého whitelist ich menuje
// (SubAgentToolWhitelist[analyze] — SubAgentAllows enforcement). Bez
// nakonfigurovaného write klienta → nil (no-op: prompt aj správanie
// byte-identické, I7 kultúra — env-gated gitlab_create_issue sa bez
// GITLAB_API_BASE+GITLAB_PAT ani neinzeruje).
func subAgentOnlyToolsForRun(configuredEnvGated map[string]bool) []string {
	if !configuredEnvGated[toolGitLabCreateIssue] {
		return nil
	}
	return []string{toolGitLabCreateIssue}
}

// unavailableToolSetForRun — requirement: menná množina registrovaných
// NIE-core nástrojov bez handlera pre tento beh — JEDEN výpočet zdieľaný medzi
// unavailableToolsNote (prompt deklarácia, set⇄note nemôžu driftovať) a
// reportSinkAdapter (heuristický sken data_limited_sources). Algoritmus:
// registry NameList (single source of truth) → vyraď core evidence nástroje
// (Spec.Core) a vyraď handled (toolHandledThisRun: statická mapa + env-gated
// s nakonfigurovaným klientom) → zvyšok sú "unavailable". Poradie =
// registračné (NameList stabilné); nil registry → nil (no-op).
func unavailableToolSetForRun(reg *tools.Registry, configuredEnvGated map[string]bool) []string {
	if reg == nil {
		return nil
	}
	var missing []string
	for _, name := range reg.NameList() {
		spec, ok := reg.Lookup(name)
		if !ok || spec.Core {
			continue // core evidence nástroje + neznáme → nikdy unavailable
		}
		if toolHandledThisRun(name, configuredEnvGated) {
			continue // má handler tento beh (runner 11 + loop call_agent + env-gated s klientom)
		}
		missing = append(missing, name)
	}
	return missing
}

// toolDatasourceVocabulary — review finding (#218 nález 1/AK-1(c)): ohraničený slovník
// datasource mien pre matching free-text eliminačných dôvodov. Zdroj =
// deployment source registry (tools.Registry.NameList — jediný zdroj pravdy
// katalógu nástrojov, rovnaká kultúra ako unavailableToolSetForRun); call_agent
// sa vynechá (loop-internal orchestrácia, nie datasource). Žiadny druhý
// zoznam sa nezavádza — nový nástroj sa do detekcie dostane registráciou.
// nil registry → nil (no-op: žiadny matching).
func toolDatasourceVocabulary(reg *tools.Registry) []string {
	if reg == nil {
		return nil
	}
	names := reg.NameList()
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || name == agentloop.CallAgentToolName {
			continue
		}
		out = append(out, name)
	}
	return out
}

// unavailableToolsNote — D2: zoznam registrovaných NIE-core
// nástrojov bez implementovaného handlera pre tento beh → krátky VERBATIM blok
// vložený do prvej user správy (agentloop.Config.UnavailableToolsNote,
// buildUserContext, po AVAILABLE TOOLS). Prázdny → byte-identický prompt (no-op,
// rovnaký princíp ako EvidenceHint/CorrectionMemory).
//
// Algoritmus: zdieľaný výpočet unavailableToolSetForRun (requirement —
// jeden zdroj pre note AJ report-sink heuristiku; menná množina aj poradie
// identické s pre-change stavom). Žiadna transformácia mien, žiadna závislosť
// od poradia (NameList je stabilné).
//
// nil-seam parita: prázdna/nil registry ALEBO žiadny chýbajúci handler → "" →
// no-op (produkcia má vždy plný catalog → 6 unavailable pri nevyplnených env;
// testovací catalog bez externých nástrojov → "").
func unavailableToolsNote(reg *tools.Registry, configuredEnvGated map[string]bool) string {
	missing := unavailableToolSetForRun(reg, configuredEnvGated)
	if len(missing) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("UNAVAILABLE TOOLS (registered but no handler this run — do NOT call, ")
	b.WriteString("calling wastes budget): ")
	b.WriteString(strings.Join(missing, ", "))
	b.WriteString("\n")
	b.WriteString("If you previously used these, pick an available tool or reason from ")
	b.WriteString("existing evidence instead.\n")
	return b.String()
}

// --- mcpToolsRunner: agentloop.ToolRunner pre MCP nástroje (requirement) ----------

// mcpToolsRunner — agentloop.ToolRunner adaptér (requirement
// S2 pre loki_query/prom_query; S2 pre tempo_trace/tempo_search/
// dns_resolve; S3 pre orbit_executions/orbit_env_summary; issue
// #174 S4a pre harbor_api/argocd_api; S4b pre gitlab_code_search/
// litellm_api; S5 pre zabbix_api; requirement S3 pre
// loki_label_values):
// obsluhuje 3 MCP nástroje (web_search/web_fetch/docs_query) cez mcp.Bridge +
// 4 observability raw-query nástroje (loki_query/prom_query/tempo_trace/
// tempo_search) + loki_label_values (discovery hodnôt labelov, zdieľaný
// lokiObs klient, requirement S3) cez ingest klientov + 2 orbit nástroje (orbit_executions/
// orbit_env_summary) cez ingest.OrbitClient + dns_resolve cez net.Resolver
// (systémový resolver, žiadna env konfigurácia → vždy dostupný) + harbor_api/
// argocd_api/gitlab_code_search/zabbix_api cez env-gated ingest klientov (bez
// klienta nil-seam honest error a nástroj sa NEinzeruje — envGatedToolNames) +
// litellm_api cez ingest.LiteLLMClient (staticky inzerovaný — LITELLM_BASE_URL
// má default; nil klient → nil-seam honest error) + sonarqube_api cez
// ingest.SonarClient (requirement; env-gated SONAR_HOST_URL+SONAR_TOKEN
// argless quality gate); ostatné
// registrované nástroje → honest error (NIE panic) podľa rozhodnutia 6, od
// D6 v explicitnom nasadenovom tvare: "<tool> not available in
// this deployment (demo env: read-only Loki/Prom/LiteLLM/Orbit/Zabbix)".
// loop.go runTool volá tento handler až PO registry enforcement (lookup/
// rate-limit/WBTimeout) — bridge teda sedí POD runTool ako handler, nie nad ním.
//
// Per-run väzba: každý MCP call loguje event "mcp_call" {tool, server,
// cost_usd, fallback_used, investigation_id} cez e.log (rovnaký vzor ako
// fallbackEventRecorder); každý loki_query/prom_query/orbit_* call loguje
// "tool_call" {tool, ok, investigation_id} (lokálny, bez cost). fallback_used
// detegovaný z FallbackMarker prefixu výsledku (mcp.Bridge.Call fallback vetva).
//
// nil-seam: nil lokiObs/promObs/tempoObs → príslušný tool vráti honest error
// "observability source not configured (nil client); <tool>" (parita s MCP
// nil-bridge seamom, symetrické pre Loki, Prom aj Tempo); nil orbitObs →
// "orbit source not configured (nil client); <tool>".
type mcpToolsRunner struct {
	bridge          *mcp.Bridge
	log             investigate.Logger
	investigationID string
	// lokiObs/promObs/tempoObs — raw LogQL/PromQL/TraceQL klienty
	// S2, S2). nil ⇒ honest nil-seam error pre daný tool
	// (buildInvestigateExecutor stavia z appCfg, prázdna baseURL → nil).
	lokiObs  *ingest.LokiQueryClient
	promObs  *ingest.PromQueryClient
	tempoObs *ingest.TempoClient
	// lokiHelp/tempoHelp — in-memory cache TAIL help blokov (P-1
	// invariant: TTL ~5 min, mutex-protected, per tool). Prázdny blok je
	// platná negatívna hodnota — soft-fail sa necachuje navždy, len do TTL.
	lokiHelp  obsHelpCache
	tempoHelp obsHelpCache
	// lokiSelectorHelp — E5 (addendum): keyed cache selector-scoped
	// `label help:` blokov prázdnych loki_query výsledkov (kľúč = množina
	// label kľúčov selectora); oddelená od cluster-wide lokiHelp cache.
	lokiSelectorHelp obsHelpKeyedCache
	// promSelectorHelp — D1: keyed cache selector-scoped
	// `label help:` blokov prázdnych prom_query výsledkov (kľúč = match[]
	// výraz + množina label kľúčov); oddelená od lokiSelectorHelp.
	promSelectorHelp obsHelpKeyedCache
	// orbitObs — Orbit REST klient pre orbit_executions/orbit_env_summary
	// handlery (S3; NO auth headerov — §3.5). nil ⇒ honest
	// nil-seam error "orbit source not configured (nil client); <tool>"
	// (samostatný text — orbit nie je observability vrstva).
	orbitObs *ingest.OrbitClient
	// harborObs — Harbor API klient pre harbor_api handler (S4a
	// env-gated — bez HARBOR_BASE_URL klient nevznikne a nástroj sa ani
	// NEinzeruje, envGatedToolNames). nil ⇒ honest nil-seam error "harbor
	// source not configured (nil client); harbor_api".
	harborObs *ingest.HarborClient
	// argocdObs — ArgoCD REST klient pre argocd_api handler (S4a
	// env-gated — bez ARGOCD_BASE_URL klient nevznikne a nástroj sa ani
	// NEinzeruje, envGatedToolNames). nil ⇒ honest nil-seam error "argocd
	// source not configured (nil client); argocd_api".
	argocdObs *ingest.ArgoCDClient
	// gitlabObs — GitLab REST klient pre gitlab_code_search handler (issue
	// #174 S4b; env-gated — bez GITLAB_API_BASE klient nevznikne a nástroj sa
	// ani NEinzeruje, envGatedToolNames). nil ⇒ honest nil-seam error "gitlab
	// source not configured (nil client); gitlab_code_search".
	gitlabObs *ingest.GitLabSearchClient
	// litellmObs — LiteLLM proxy klient pre litellm_api handler
	// S4b; staticky inzerovaný — LITELLM_BASE_URL má default, parita s tempo/
	// orbit; NIE env-gated). nil ⇒ honest nil-seam error "litellm source not
	// configured (nil client); litellm_api" (len pri explicitne blanknutom env).
	litellmObs *ingest.LiteLLMClient
	// zabbixObs — Zabbix JSON-RPC klient pre zabbix_api handler
	// S5; env-gated — bez ZABBIX_BASE_URL klient nevznikne a nástroj sa ani
	// NEinzeruje, envGatedToolNames). nil ⇒ honest nil-seam error "zabbix
	// source not configured (nil client); zabbix_api".
	zabbixObs *ingest.ZabbixClient
	// sonarObs — SonarQube quality gate klient pre sonarqube_api handler (issue
	// requirement; env-gated — bez SONAR_HOST_URL alebo SONAR_TOKEN klient
	// nevznikne a nástroj sa ani NEinzeruje, envGatedToolNames). nil ⇒ honest
	// nil-seam error "sonar source not configured (nil client); sonarqube_api".
	sonarObs *ingest.SonarClient
	// audit — E-14 audit_log repository pre write nástroje (requirement
	// S3: audit_log riadok per úspešný gitlab_create_issue). Produkcia:
	// repos.Audit (NewRepos ho nastaví vždy); nil (staršie/testovacie wiringy)
	// → audit sa preskočí (mirror lifecycleSweep.audit nil-guard). Zápis je
	// best-effort PO mutácii (issue už existuje → WARN, nie fail-closed).
	audit store.AuditRepository
	// dns — resolver pre dns_resolve handler (S2): nil ⇒ systémový
	// resolver (net.DefaultResolver, demo na Macu cez VPN — pozn.).
	// dns_resolve nemá konfiguráciu → je vždy dostupný (nikdy nil-seam error);
	// mock v testoch (AK-2) ide sem.
	dns dnsLookup
	// unavailableAttempts — requirement: mená registrovaných nástrojov
	// bez handlera pre tento beh, pri ktorých Run vrátil unavailable honest
	// error (fact (b)) — deterministický zdroj report.json data_limited.
	// Mutex: Run môže byť volaný súbežne (dispatch/sub-agent gorutiny);
	// nil mapa = zatiaľ žiadny pokus.
	unavailableAttemptsMu sync.Mutex
	unavailableAttempts   map[string]struct{}
}

var _ agentloop.ToolRunner = (*mcpToolsRunner)(nil)

// toolLokiQuery/toolPromQuery — registrované observability raw-query nástroje
// (tools.DefaultCatalog F-309:127-128), read-only, AuthInCluster.
// toolTempoTrace/toolTempoSearch — registrované Tempo nástroje (F-309:128-129,
// S2), read-only, AuthInCluster.
// toolOrbitExecutions/toolOrbitEnvSummary — registrované Orbit nástroje
// (F-309:130-131, S3), read-only, AuthPublicAPI (bez auth headerov).
// toolHarborApi/toolArgoCDApi/toolGitLabCodeSearch/toolZabbixApi — registrované
// env-gated nástroje (F-309:134/138/140/141, S4a/S4b/S5), read-only
// handlery podmieňuje konfigurácia (envGatedToolNames, AK-7).
const (
	toolLokiQuery = "loki_query"
	// S3 (requirement): loki_label_values — discovery reálnych hodnôt
	// labelov (F-311 supplement; GET /loki/api/v1/label/<name>/values cez
	// zdieľaný in-cluster lokiObs klient). Lead-only: mimo všetkých
	// SubAgentToolWhitelist → SubAgentAllows ho sub-agentom odmietne.
	toolLokiLabelValues = "loki_label_values"
	// review finding D3: mená label kľúčov (GET /loki/api/v1/labels).
	toolLokiLabelNames  = "loki_label_names"
	toolPromQuery       = "prom_query"
	toolTempoTrace      = "tempo_trace"
	toolTempoSearch     = "tempo_search"
	toolOrbitExecutions = "orbit_executions"
	toolOrbitEnvSummary = "orbit_env_summary"
	toolDnsResolve      = "dns_resolve"
	// S4b: litellm_api — staticky inzerovaný (LITELLM_BASE_URL
	// má default; NIE env-gated — drží sa mimo envGatedToolNames).
	toolLiteLLMApi = "litellm_api"
	// S4a: mená env-gated toolov (konštanty aj pre S4b/S5 —
	// jediná tabuľka envGatedToolNames drží gating, žiadne string literály).
	toolHarborApi        = "harbor_api"
	toolArgoCDApi        = "argocd_api"
	toolGitLabCodeSearch = "gitlab_code_search"
	// S3 (requirement): prvý write nástroj — analyze-only (write
	// politika), env-gated GITLAB_API_BASE+GITLAB_PAT, idempotentný.
	toolGitLabCreateIssue = "gitlab_create_issue"
	toolZabbixApi         = "zabbix_api"
	// requirement: sonarqube_api — quality gate stav (env-gated
	// SONAR_HOST_URL+SONAR_TOKEN; Bearer-only; projectKey CONST v klientovi).
	toolSonarQubeApi = "sonarqube_api"
)

// Run — agentloop.ToolRunner:
//   - loki_query/prom_query → read-only raw-query handler (ingest klient,
//     nil-seam: nil klient → honest error, loop pokračuje).
//   - loki_label_values → read-only Loki discovery handler (requirement
//     S3, LokiQueryClient.LabelValues, rovnaký nil-seam text ako loki_query).
//   - tempo_trace/tempo_search → read-only Tempo handler (ingest
//     TempoClient, rovnaký nil-seam).
//   - orbit_executions/orbit_env_summary → read-only Orbit handler
//     S3, ingest.OrbitClient, samostatný nil-seam text).
//   - harbor_api/argocd_api/gitlab_code_search → read-only env-gated handler
//     (S4a/S4b, ingest klienti, samostatné nil-seam texty).
//   - litellm_api → read-only LiteLLM proxy handler (S4b, ingest
//     LiteLLMClient, staticky inzerovaný — LITELLM_BASE_URL má default;
//     samostatný nil-seam text).
//   - zabbix_api → read-only Zabbix JSON-RPC handler (S5, ingest
//     ZabbixClient, env-gated — bez ZABBIX_BASE_URL sa NEinzeruje; samostatný
//     nil-seam text; read-only allowlist 6 metód vynucuje klient).
//   - sonarqube_api → read-only SonarQube quality gate handler (requirement
//     ingest.SonarClient, env-gated SONAR_HOST_URL+SONAR_TOKEN — bez env sa
//     NEinzeruje; samostatný nil-seam text; argless).
//   - MCP nástroj (web_search/web_fetch/docs_query) → mcp.Bridge.Call.
//   - ostatné registrované nástroje → honest error podľa rozhodnutia 6
//     (nie panic → loop pokračuje, model dostane tool_error do kontextu,
//     konečný report vznikne z dostupnej evidencie).
func (r *mcpToolsRunner) Run(ctx context.Context, tool string, args map[string]any) (string, error) {
	// S2 (rozšírené S2–S5): observability/orbit raw-query
	// aj klientské integračné handlery — riešené pred IsMCPTool, lebo
	// loki_query/prom_query/tempo_*/orbit_*/harbor_*/argocd_*/gitlab_*/
	// litellm_*/zabbix_*/dns_resolve NIE sú MCP nástroje (mcp.IsMCPTool = len 3).
	// S7 (requirement S7, gocognit): vetvy sú v dispatchObsTool +
	// dispatchIntegrationTool — poradie aj správanie vetiev bez zmeny.
	if out, err, ok := r.dispatchObsTool(ctx, tool, args); ok {
		return out, err
	}
	if out, err, ok := r.dispatchIntegrationTool(ctx, tool, args); ok {
		return out, err
	}
	if !mcp.IsMCPTool(tool) {
		// requirement (fact (b)): pokus o nástroj bez handlera tohoto behu
		// sa zaznamenáva LEN tu (ErrToolUnknown/MCP/nil-seam vetvy sem
		// nepatria) — deterministický zdroj data_limited pre report.json.
		r.recordUnavailableAttempt(tool)
		// D6: explicitné vymedzenie nasadenia — agent musí odlíšiť
		// "nemal som dáta z tohto zdroja" od "nástroj v tomto nasadení
		// neexistuje" (epistemická chyba absencie). Meno nástroja je PRVÉ
		// (skenovanie errorov podľa toolu).
		return "", fmt.Errorf("%s not available in this deployment (demo env: read-only Loki/Prom/LiteLLM/Orbit/Zabbix)", tool)
	}
	result, cost, err := r.bridge.Call(ctx, tool, args)
	fallbackUsed := strings.HasPrefix(result, mcp.FallbackMarker)
	if r.log != nil {
		r.log.Info("mcp_call", map[string]any{
			"tool":             tool,
			"server":           mcpServerName(tool),
			"cost_usd":         cost,
			"fallback_used":    fallbackUsed,
			"investigation_id": r.investigationID,
		})
	}
	if err != nil {
		return "", err
	}
	return result, nil
}

// recordUnavailableAttempt — requirement: zapíš pokus o unavailable
// nástroj (len unavailable-handler vetva Run — fact (b)); idempotentné (set),
// mutex pre súbežné Run volania. Prázdne meno sa ignoruje (degenerát).
func (r *mcpToolsRunner) recordUnavailableAttempt(tool string) {
	if tool == "" {
		return
	}
	r.unavailableAttemptsMu.Lock()
	defer r.unavailableAttemptsMu.Unlock()
	if r.unavailableAttempts == nil {
		r.unavailableAttempts = make(map[string]struct{})
	}
	r.unavailableAttempts[tool] = struct{}{}
}

// unavailableAttemptSet — requirement: deterministicky zoradená kópia
// zaznamenaných pokusov (nil keď žiadny); zdroj pre reportSinkAdapter
// (data_limited_sources, provenance "attempt").
func (r *mcpToolsRunner) unavailableAttemptSet() []string {
	r.unavailableAttemptsMu.Lock()
	defer r.unavailableAttemptsMu.Unlock()
	if len(r.unavailableAttempts) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.unavailableAttempts))
	for name := range r.unavailableAttempts {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// dispatchIntegrationTool — klientské integračné handlery s vlastnou
// konfiguráciou (harbor/argocd/gitlab/litellm/zabbix — env-gated alebo
// default-backed nil-seam podľa envGatedToolNames) + dns_resolve (bez
// konfigurácie, vždy dostupný). Rovnaký kontrakt ako dispatchObsTool.
func (r *mcpToolsRunner) dispatchIntegrationTool(ctx context.Context, tool string, args map[string]any) (string, error, bool) {
	switch tool {
	case toolHarborApi:
		// S4a: harbor handler (env-gated — bez HARBOR_BASE_URL
		// klient nevznikne a nástroj sa NEinzeruje, envGatedToolNames).
		if r.harborObs == nil {
			return "", fmt.Errorf(errHarborNilClient, tool), true
		}
		out, err := r.runHarbor(ctx, r.harborObs, args)
		return out, err, true
	case toolArgoCDApi:
		// S4a: argocd handler (env-gated — bez ARGOCD_BASE_URL
		// klient nevznikne a nástroj sa NEinzeruje, envGatedToolNames).
		if r.argocdObs == nil {
			return "", fmt.Errorf(errArgoCDNilClient, tool), true
		}
		out, err := r.runArgoCD(ctx, r.argocdObs, args)
		return out, err, true
	case toolGitLabCodeSearch:
		// S4b: gitlab handler (env-gated — bez GITLAB_API_BASE
		// klient nevznikne a nástroj sa NEinzeruje, envGatedToolNames).
		if r.gitlabObs == nil {
			return "", fmt.Errorf(errGitLabNilClient, tool), true
		}
		out, err := r.runGitLab(ctx, r.gitlabObs, args)
		return out, err, true
	case toolGitLabCreateIssue:
		// requirement S3: gitlab create-issue write handler (env-gated —
		// bez GITLAB_API_BASE klient nevznikne a nástroj sa NEinzeruje;
		// advertisement navyše vyžaduje PAT write-ready, envGatedToolNames).
		if r.gitlabObs == nil {
			return "", fmt.Errorf(errGitLabNilClient, tool), true
		}
		out, err := r.runGitLabCreateIssue(ctx, r.gitlabObs, args)
		return out, err, true
	case toolLiteLLMApi:
		// S4b: litellm handler (staticky inzerovaný — LITELLM_BASE_URL
		// má default → klient vzniká defaultne; nil len pri blanknutom env).
		if r.litellmObs == nil {
			return "", fmt.Errorf(errLiteLLMNilClient, tool), true
		}
		out, err := r.runLiteLLM(ctx, r.litellmObs, args)
		return out, err, true
	case toolZabbixApi:
		// S5: zabbix handler (env-gated — bez ZABBIX_BASE_URL
		// klient nevznikne a nástroj sa NEinzeruje, envGatedToolNames).
		if r.zabbixObs == nil {
			return "", fmt.Errorf(errZabbixNilClient, tool), true
		}
		out, err := r.runZabbix(ctx, r.zabbixObs, args)
		return out, err, true
	case toolSonarQubeApi:
		// requirement: sonarqube handler (env-gated — bez SONAR_HOST_URL
		// alebo SONAR_TOKEN klient nevznikne a nástroj sa NEinzeruje,
		// envGatedToolNames). Bearer-only token. Telo vetvy extrahované nižšie
		// (S7 lint: gocyclo 16 > 15) — správanie bez zmeny.
		return r.dispatchSonarQubeTool(ctx, tool)
	case toolDnsResolve:
		// S2: dns_resolve nemá konfiguráciu → vždy dostupný (žiaden
		// nil-seam error; nil resolver → systémový net.DefaultResolver).
		out, err := r.runDNSResolve(ctx, args)
		return out, err, true
	}
	return "", nil, false
}

// dispatchSonarQubeTool — sonarqube_api vetva: env-gated nil-seam + handler
// call. Extrakcia z dispatchIntegrationTool (S7 lint: gocyclo 16 > 15);
// správanie bez zmeny — nil klient → honest nil-seam error, inak runSonarQube.
func (r *mcpToolsRunner) dispatchSonarQubeTool(ctx context.Context, tool string) (string, error, bool) {
	if r.sonarObs == nil {
		return "", fmt.Errorf(errSonarQubeNilClient, tool), true
	}
	out, err := r.runSonarQube(ctx, r.sonarObs)
	return out, err, true
}

// logToolCall — spoločný tool_call záznam observability/Tempo handlerov
// {tool, ok, investigation_id} (rovnaký tvar ako runObsQuery); nil logger
// (testy) → no-op.
func (r *mcpToolsRunner) logToolCall(tool string, ok bool) {
	if r.log == nil {
		return
	}
	r.log.Info("tool_call", map[string]any{
		"tool":             tool,
		"ok":               ok,
		"investigation_id": r.investigationID,
	})
}

// mcpServerName — gateway server_id pre tool (čitateľnosť mcp_call logu;
// neznámy → tool). Volané len pre MCP nástroje (caller overil IsMCPTool).
func mcpServerName(tool string) string {
	switch tool {
	case mcp.ToolWebSearch:
		return mcp.ServerExa
	case mcp.ToolWebFetch:
		return mcp.ServerJina
	case mcp.ToolDocsQuery:
		return mcp.ServerContext7
	default:
		return tool
	}
}

// mcpLoggerAdapter — mcp.Logger adaptér z investigate.Logger (requirement): bridge
// interné fallback warningy. investigate.Logger má tú istú signatúru
// Warn(msg,kv), preto tenký forwarding (nil-safe).
type mcpLoggerAdapter struct{ log investigate.Logger }

func (a mcpLoggerAdapter) Warn(msg string, kv map[string]any) {
	if a.log != nil {
		a.log.Warn(msg, kv)
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
