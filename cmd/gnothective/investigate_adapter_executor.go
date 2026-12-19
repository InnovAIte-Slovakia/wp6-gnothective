package main

// Per-run executor seams of the investigation adapter: AgentLoop composition in
// Run, per-run sink/tool-runner/memory wiring, correction memory and the small
// shared helpers used across the thematic adapter files.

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
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// investigationExecutor — Executor, ktorý zloží AgentLoop pre JEDNU
// investigáciu (viazanie EvidenceRecorder na investigation_id). Priorita ide z
// ExecutionInput.Priority (claim ← Investigation.Priority ← funnel L4 band) →
// agentloop.Run → acquireSlot → alloc.Acquire(NormalizePriority(p)): zero aj
// neznáma → P4 default, funnel-derived P1/P2 band → PrioP1/PrioP2.
type investigationExecutor struct {
	llm   agentloop.LLMClient
	repos store.Repos
	// reportPool — S2: tx-kapacita pre report sink (report riadok +
	// E-06 hypotézy v jednej tx, AK-4). Konkrétny *pgxpool.Pool (store.DB je
	// interface a store txBeginner neexportuje); nil (test wiring bez poolu) →
	// sink zapíše report ako doteraz a hypotézy netransakčne cez repos.
	reportPool  *pgxpool.Pool
	alloc       *investigate.SlotAllocator
	log         investigate.Logger
	tokenBudget int // GNOT_BUDGET_TOKENS (env-prepisovateľný limit, F-303)
	// callsBudget — ToolCallTotal pre tento beh (GNOT_BUDGET_CALLS override,
	// default 50 nezmenený). Nulový rozdiel oproti defaultu = žiadny override
	// (LimitsOverride ostáva zero → behavior-preserving); kladný rozdiel prepíše
	// ToolCallTotal cez LimitsOverride (requirement, primárne CI e2e).
	callsBudget int
	// chains — per-rola model reťaze [primary, fallback] (requirement, z config env).
	// lead/sub-agent/verifier volania idú cez CompleteWithFallback s reťazou
	// svojej roly; prázdna rola → single Complete (behavior-preserving).
	chains map[modelconfig.Role]modelconfig.Chain
	// metrics — business metriky (telemetry.NewMetrics, kompozičný koreň,
	// requirement #53): zdroj pre verdictMetricsRecorder (kvórum verdikty →
	// gnothective_verifier_verdicts_total). Rovnaký meter, samostatná
	// inštancia Metrics — inštrumenty sú idempotentné per meno/kind (§2.8),
	// nil v testoch → no-op recorder.
	metrics *telemetry.Metrics
	// report — review finding S-M2 (AK-2): signál perzistencie reportov
	// (metrika gnothective_report_save_failures_total + healthz dep
	// report_persistence). ZHODNÁ inštancia ako v healthStatusAdapteri
	// (serve ju raz postaví a odovzdá obom) — inak by healthz nikdy nevidel
	// zlyhania workera. nil (testovacie wiringy) → Recorder seam nil → len WARN.
	report *reportPersistenceSignal
	// toolRegistry — requirement registry nástrojov (single source of truth metadát).
	// Injektovaná do agentloop.Config.Tools v Run → registry-backed dispatch
	// (lookup/rate-limit/WBTimeout/redaction) je ACTIVE v produkčnom Executorem
	// (nie dormant). ToolRunner handler (skutočné MCP volania) zostáva requirement
	// neznámy MCP handler → honest tool_error, nie panic (loop.go runTool nil-safe).
	toolRegistry *tools.Registry
	// mcpBridge — requirement MCP bridge (web_search/web_fetch/docs_query cez LiteLLM
	// mcp-rest/tools/call). Zdieľaný (built once v
	// buildInvestigateExecutor z appCfg); per-run runner (mcpToolsRunner) sa
	// stavia z neho v Run. nil keď MCP nie je nakonfigurovaný → MCP nástroje
	// vracajú honest error (behavior-preserving, loop pokračuje).
	mcpBridge *mcp.Bridge
	// evidenceHint — voliteľný kontextový blok prvej user správy AgentLoopu
	// (agentloop.Config.EvidenceHint). Prázdny = no-op (produkčný
	// default: dnes nikto nenastavuje). e2e-reallm golden prípad ho plní cez
	// typovú aserciu na *investigationExecutor (package main) — bez zmeny
	// signatúry buildInvestigateExecutor (0 ripple).
	evidenceHint string
	// lokiObs/promObs/tempoObs — raw-query klienty pre observability tool
	// handlery (requirement S2, S2, D1): loki_query/prom_query/
	// tempo_trace/tempo_search read-only handlery (mcpToolsRunner) pod registry
	// enforcement. Zdieľané (built once v buildInvestigateExecutor z
	// appCfg.LokiBaseURL/PromBaseURL/TempoBaseURL); do mcpToolsRunner idú
	// per-run. Prázdna baseURL → nil klient → handler vráti honest error
	// ("observability source not configured (nil client); <tool>", nil-seam
	// parita, symetrické pre Loki, Prom aj Tempo).
	lokiObs  *ingest.LokiQueryClient
	promObs  *ingest.PromQueryClient
	tempoObs *ingest.TempoClient
	// orbitObs — Orbit REST klient pre orbit_executions/orbit_env_summary
	// handlery (S3, D1). Zdieľaný (built once v
	// buildInvestigateExecutor z appCfg.OrbitAPIBase — config default
	// DefaultOrbitAPIBase, §4.3; NO auth, §3.5); do
	// mcpToolsRunner ide per-run. Vlastná inštancia (ingest sync v main.go má
	// svoj klient — žiadne zdieľanie so sync lifecycle). Prázdna baseURL →
	// nil klient → handler vráti honest error ("orbit source not configured
	// (nil client); <tool>", samostatný nil-seam text).
	orbitObs *ingest.OrbitClient
	// harborObs — Harbor API klient pre harbor_api handler (S4a
	// env-gated: bez HARBOR_BASE_URL klient nevznikne → nástroj sa
	// NEinzeruje (envGatedToolNames) a handler vráti honest error). Zdieľaný
	// (built once v buildInvestigateExecutor z appCfg.HarborBaseURL/
	// HarborToken); do mcpToolsRunner ide per-run. Token sa nikdy neloguje.
	harborObs *ingest.HarborClient
	// argocdObs — ArgoCD REST klient pre argocd_api handler (S4a
	// env-gated: bez ARGOCD_BASE_URL klient nevznikne → nástroj sa
	// NEinzeruje (envGatedToolNames) a handler vráti honest error). Zdieľaný
	// (built once v buildInvestigateExecutor z appCfg.ArgoCDBaseURL/
	// ArgoCDAuthToken); do mcpToolsRunner ide per-run. Direct Bearer token na
	// GEToch (frozen-spec v2 #6 — žiadny session POST); token sa nikdy neloguje.
	argocdObs *ingest.ArgoCDClient
	// gitlabObs — GitLab REST klient pre gitlab_code_search handler (issue
	// #174 S4b; env-gated: bez GITLAB_API_BASE klient nevznikne → nástroj sa
	// NEinzeruje (envGatedToolNames) a handler vráti honest error). Zdieľaný
	// (built once v buildInvestigateExecutor z appCfg.GitLabAPIBase/
	// GitLabPAT); do mcpToolsRunner ide per-run. PRIVATE-TOKEN header (PAT
	// nepovinný — anonymný read verejných repá); PAT sa nikdy neloguje.
	gitlabObs *ingest.GitLabSearchClient
	// gitlabWriteReady — GITLAB_PAT nakonfigurovaný (write cesta, issue
	// requirement S3): read gitlab_code_search funguje anonymne, ale write
	// gitlab_create_issue sa inzeruje LEN s PAT (env-gated GITLAB_API_BASE
	// [klient] + GITLAB_PAT [write-ready]). PAT hodnota sa nikdy neloguje.
	gitlabWriteReady bool
	// litellmObs — LiteLLM proxy klient pre litellm_api handler
	// S4b; STATICKY inzerovaný — LITELLM_BASE_URL má default → klient vzniká
	// defaultne, parita s tempo/orbit; NIE env-gated; nil len pri explicitne
	// blanknutom env). Zdieľaný (built once v buildInvestigateExecutor z
	// appCfg.LiteLLMBaseURL/LiteLLMKey); do mcpToolsRunner ide per-run. Bez
	// kľúča žiadny Authorization header (401 → honest error s hintom na
	// GNOT_LITELLM_KEY); kľúč sa nikdy neloguje.
	litellmObs *ingest.LiteLLMClient
	// zabbixObs — Zabbix JSON-RPC klient pre zabbix_api handler
	// S5; env-gated: bez ZABBIX_BASE_URL klient nevznikne → nástroj sa
	// NEinzeruje (envGatedToolNames) a handler vráti honest error). Zdieľaný
	// (built once v buildInvestigateExecutor z appCfg.ZabbixBaseURL/User/Pass);
	// do mcpToolsRunner ide per-run. user.login → Bearer token cache (mutex);
	// token aj heslo sa nikdy nelogujú.
	zabbixObs *ingest.ZabbixClient
	// sonarObs — SonarQube quality gate klient pre sonarqube_api handler (issue
	// requirement; env-gated: bez SONAR_HOST_URL alebo SONAR_TOKEN klient
	// nevznikne → nástroj sa NEinzeruje (envGatedToolNames) a handler vráti
	// honest error). Zdieľaný (built once v buildInvestigateExecutor z
	// appCfg.SonarHostURL/SonarToken); do mcpToolsRunner ide per-run.
	// Bearer-only token sa nikdy neloguje.
	sonarObs *ingest.SonarClient
	// dsCache — in-memory TTL cache datasource inventára labelov (F-311
	// „cache s TTL", requirement v1.1). Executor je singleton (buildInvestigateExecutor
	// pri štarte) → cache sa zdieľa naprieč všetkými behmi; mutex vnútri.
	dsCache dataSourceCache
}

var _ investigate.Executor = (*investigationExecutor)(nil)

// Run — zlož per-run AgentLoop a spusti ho. Registry nástrojov (requirement) je
// injektovaná (Config.Tools = e.toolRegistry = tools.NewCatalog()) → dispatch
// enforcement (lookup/rate-limit/per-tool timeout/redaction) je ACTIVE. Handler
// nástrojov: MCP nástroje (web_search/web_fetch/docs_query) obsluhuje
// mcpToolsRunner (requirement) cez mcp.Bridge; ostatné nástroje → honest tool_error
// (loop pokračuje, nie panic), model je o stave informovaný a konečný report
// vznikne z dostupnej evidencie.
func (e *investigationExecutor) Run(ctx context.Context, in investigate.ExecutionInput) investigate.ExecutionOutcome {
	seams := e.runSeamsForRun(ctx, in)
	cfg := e.agentLoopConfigForRun(ctx, in, seams)
	applyCallsBudgetOverride(&cfg, e.callsBudget)
	loop := agentloop.NewAgentLoop(cfg)
	out := loop.Run(ctx, in)
	// review finding (#218 nález 4/AK-4): per-run fallback_used snapshot do outcome.
	// Route deviation (dôvod): dedikovaný UpdateFallbackUsed writer v kóde
	// NEEXISTOVAL; priamy Update na konci Run by okamžite prepísal nasledujúci
	// manažérsky prechod (coreToStore posielal `{}`). Preto outcome seam podľa
	// precedensu #154 — Manager skopíruje pole na Investigation pred prechodmi
	// a prechodový Update ho perzistuje. Prázdny beh nesie explicitné `[]`.
	out.FallbackUsed = seams.fallback.usedJSON()
	return out
}

// invRunSeams — per-run seam wiring assembled once by Run and consumed by the
// AgentLoop config builder. Explicit fields replace closure captures, so the
// extracted helpers observe exactly the values the former inline block used
// (same statements, same order, same nil-seam semantics).
type invRunSeams struct {
	hint        string
	problemSeed *agentloop.ProblemContext
	fallback    *fallbackCollector
	envGated    map[string]bool
	toolRunner  agentloop.ToolRunner
	sink        *reportSinkAdapter
	evidenceRec *evidenceRecorderAdapter
	memAdapter  *investigationMemoryAdapter
}

func (e *investigationExecutor) runSeamsForRun(ctx context.Context, in investigate.ExecutionInput) invRunSeams {
	// (RC-A): EvidenceHint = first-non-empty. Explicit override
	// e.evidenceHint (test seam, — m3exit e2e-reallm viaže AK na
	// m3EvidenceHint) vyhráva; inak per-run seed kontextu kopy do E-05
	// (soft-fail → "" → byte-identický prompt, rovnaká no-op kultúra ako
	// CorrectionMemory/UnavailableToolsNote). seedClusterContext je per-run
	// čítacia cesta z `in` — žiadny per-investigačný stav v štruktúre.
	hint := e.resolveEvidenceHint(ctx, in)
	// review finding (#218 nález 3/AK-3): identita problému pre report.problem — per-run
	// čítanie E-02/E-03 (D5: store číta cmd adaptér, nie agentloop). Soft-fail
	// nil → report.problem ostáva prázdny objekt (behavior-preserving).
	problemSeed := e.problemContextFor(ctx, in.ClusterID)
	// review finding (#218 nález 4/AK-4): per-run fallback akumulátor — recorder doň
	// zapisuje {agent_role,from,to,reason,ts}; na konci Run ide snapshot do
	// ExecutionOutcome.FallbackUsed (Manager ho perzistuje prechodovým
	// Update-om, precedens #154 usage polí).
	fallback := newFallbackCollector()
	// AK-7 (S4a): env-gated nástroje s nakonfigurovaným klientom
	// pre tento beh — jedna množina pre handled filter AJ unavailable note
	// (druhá deklarácia nemôže driftovať).
	envGated := e.envGatedToolClientsConfigured()
	// requirement: per-run runner sa stavia raz — nesie aj akumulátor
	// pokusov o unavailable tool, ktorý report sink číta pri Save
	// (data_limited, fact (b)); sink dostáva aj mennú množinu unavailable
	// nástrojov pre heuristický sken (unavailableToolSetForRun — zdieľaný
	// výpočet s UnavailableToolsNote nižšie, set⇄note bez driftu).
	toolRunner := e.mcpToolRunnerFor(in.InvestigationID)
	sink := e.reportSinkForRun(toolRunner, envGated)
	// review finding S6: metrické zdroje adaptérov sa nastavujú po konštrukcii
	// (rovnaký vzor ako sink.metrics = e.metrics nižšie) — nil metrics v testoch =
	// no-op, konštruktory ostávajú bez zmeny signatúry.
	evidenceRec, memAdapter := e.memorySeamsForRun(in)
	return invRunSeams{
		hint:        hint,
		problemSeed: problemSeed,
		fallback:    fallback,
		envGated:    envGated,
		toolRunner:  toolRunner,
		sink:        sink,
		evidenceRec: evidenceRec,
		memAdapter:  memAdapter,
	}
}

func (e *investigationExecutor) agentLoopConfigForRun(ctx context.Context, in investigate.ExecutionInput, seams invRunSeams) agentloop.Config {
	return agentloop.Config{
		LLMClient:        e.llm,
		EvidenceRecorder: seams.evidenceRec,
		EvidenceFetcher:  newEvidenceFetcher(e.repos.Evidence),
		// S2: report sink zapisuje finálne hypotézy do E-06
		// (zrkadlo report.Hypotheses po citation gate); pool → jedna tx s reportom.
		// requirement: sink nesie aj data_limited zdroje (viď nad cfg).
		ReportSink: seams.sink,
		// S-F (AK-3 fail-fast): ten istý adaptér je aj ReportGate —
		// citation gate beží nad draftom PRED quorum verifierom; gate-fail →
		// verifier skip (token saving), report sa uloží s FAIL verdiktmi.
		ReportGate:  seams.sink,
		Allocator:   e.alloc,
		Logger:      e.log,
		TokenBudget: e.tokenBudget,
		// requirement: lead + sub-agent reťaze; complete-with-fallback walk.
		ModelChains: e.chains,
		// requirement: registry-backed dispatch enforcement (ACTIVE, nie dormant).
		Tools: e.toolRegistry,
		// requirement: MCP nástroje (web_search/web_fetch/docs_query) cez mcp.Bridge
		// per-run closure viaa investigationID (mcp_call event + fallback marker).
		// nil bridge → nil runner (loop.go runTool nil-safe → honest tool_error).
		ToolRunner: seams.toolRunner,
		// S2b: fallback prepiny → investigate logger (fallback_used + dôvod +
		// investigation_id väzba). review finding (#218 nález 4/AK-4): ten istý recorder
		// plní per-run collector → investigation.fallback_used (metrika aj WARN
		// ostávajú nezmenené).
		FallbackRecorder: fallbackEventRecorder{log: e.log, investigationID: in.InvestigationID, m: e.metrics, collector: seams.fallback},
		// requirement #53 (D1): kvórum verdikty {approved,rejected,degraded} →
		// gnothective_verifier_verdicts_total{verdict}. nil metrics → no-op recorder.
		VerifierVerdictRecorder: newVerifierVerdictMetric(e.metrics),
		// review finding (#235, AK-4): orez verifier feedu excerpt budgetom →
		// gnothective_verifier_feed_truncated_total{reason}. nil metrics → no-op.
		VerifierFeedTruncatedRecorder: newVerifierFeedTruncatedMetric(e.metrics),
		ProtocolParseRecorder:         newProtocolParseMetric(e.metrics),
		// review finding (S6): orezaný render dôkazu do model kontextu
		// (lead/subagent/refetch) → gnothective_evidence_truncated_renders_total
		// {surface}. nil metrics → no-op.
		EvidenceRenderTruncatedRecorder: newEvidenceRenderTruncatedMetric(e.metrics),
		// (IA audit 2026-11-26): cap tool výsledku + chunk refill →
		// gnothective_tool_result_truncated_total{tool} +
		// gnothective_tool_result_chunk_requests_total{outcome}. nil metrics →
		// no-op, nil logger → len metriky bez Info logu.
		ToolResultAuditRecorder: newToolResultAuditMetric(e.metrics, e.log),
		// requirement #53 (D4): tokenová spotreba modelu → gen_ai_client_token_
		// usage_total{model,token_type}. nil metrics → no-op recorder.
		TokenUsageRecorder: newTokenUsageMetric(e.metrics),
		// requirement (AK-3b): potlačenie response_format obálky (model
		// bez structured outputs) → gnothective_so_envelope_disabled_total.
		// nil metrics → no-op recorder.
		SOEnvelopeDisabledRecorder: newSOEnvelopeMetric(e.metrics),
		// review finding (AK-4): prázdny úspešný tool výsledok →
		// gnothective_tool_empty_results_total{tool} (per-tool empty-rate).
		// nil metrics → no-op recorder.
		ToolEmptyResultRecorder: newToolEmptyMetric(e.metrics),
		// review finding (AK-3): prázdny LLM výstup (empty-stop) →
		// gnothective_llm_empty_output_total{model,role}. nil metrics → no-op.
		LLMEmptyOutputRecorder: newLLMEmptyOutputMetric(e.metrics),
		// review finding (S5): repair turny {outcome,reason} →
		// gnothective_citation_repair_total a zahodené claimy {reason} →
		// gnothective_citation_claim_dropped_total. nil metrics → no-op.
		CitationRepairRecorder: newCitationRepairMetric(e.metrics),
		// S3 (AC5): closure repair slučka closing checklistu — repair kolá
		// nerozhodnuté hypotézy a úspech korekcie → gnothective_closure_repair_*.
		ClosureRepairRecorder: newClosureRepairMetric(e.metrics),
		// review finding (E4, §E4.5 + D4): per-beh meranie delegácie →
		// gnothective_subagent_calls_total{type,outcome} +
		// subagent_evidence_cited_total + per-beh histrogramy
		// subagent_steps_used/subagent_tokens. nil metrics → no-op.
		SubAgentRunRecorder: newSubAgentRunMetric(e.metrics),
		// review finding S-M2 (AK-2): zlyhanie uloženia reportu → counter
		// gnothective_report_save_failures_total{reason} + healthz dep
		// report_persistence. ZHODNÁ inštancia ako healthStatusAdapter (serve
		// ju raz postaví); nil → core len WARN (behavior-preserving).
		ReportSaveFailureRecorder: e.report,
		// #151: kontextová inštrukcia pre agenta (pre-loaded evidence +
		// refetch_evidence). Prázdna → byte-identický prompt (no-op). Prvá
		// nenulová hodnota = explicit override (test) alebo seednutý kontext.
		EvidenceHint: seams.hint,
		// requirement: korekčná pamäť z "incorrect" feedbacku pre vyšetrovania
		// rovnakého typu (pattern_signature = fingerprint, category fallback).
		// Rezolúcia per-run z ClusterID (correctionMemoryFor): best-effort, prázdna
		// → byte-identický prompt (no-op, rovnaký princíp ako EvidenceHint).
		CorrectionMemory: e.correctionMemoryFor(ctx, in.ClusterID),
		// review finding (P2): modelom riadená pamäť behu — memory_write
		// zapisuje fakty počas slučky; nil repo (test wiring) → adaptér vráti
		// chybu pri zápise, prompt bez writer-a nástroj neinzeruje.
		InvestigationMemory: seams.memAdapter,
		// S3 (D2): run-level deklarácia nástrojov bez handlera —
		// registry non-core mená mínus handled (mcpToolsRunner + loop call_agent
		// + env-gated s nakonfigurovaným klientom); prázdna → byte-identický
		// prompt (no-op, rovnaký princíp ako vyššie). AK-7 (S4a)
		// obe deklarácie dostávajú TÚ ISTÚ množinu env-gated klientov.
		UnavailableToolsNote: unavailableToolsNote(e.toolRegistry, seams.envGated),
		// requirement: dynamický datasource kontext (Loki labely + inventár
		// hodnôt service_name/namespace + príklady LogQL) pre prvú user správu;
		// best-effort soft-fail → "" (no-op: agentloop garantuje byte-identický
		// prompt, rovnaký princíp ako CorrectionMemory). Gating: plní sa len tu
		// v Run (investigačný beh) — ostatní calleri Config.DataSourceContext
		// nenastavujú.
		// requirement S2: in.ClusterID → per-run anchor ranking service_name
		// hodnôt (rovnaký seam ako correctionMemoryFor; ExecutionInput nesie len
		// ClusterID — manager_types.go:21-36).
		DataSourceContext: e.dataSourceContextFor(ctx, in.ClusterID),
		// requirement S4 (P2): dynamický INVESTIGATION GUIDANCE blok
		// (empty-result retry politika + category-gated argocd hint) do prvej
		// user správy. Generická časť sa renderuje v KAŽDOM investigačnom
		// behu; argocd časť len keď je kategória klastra k8s A argocd klient
		// je nakonfigurovaný (inak by hint ukazoval na nástroj, ktorý
		// unavailable note zakazuje). Soft-fail čítania kategórie →
		// generic-only (agentloop garantuje byte-identický prompt pre
		// prázdny GuidanceNote — iní calleri Config neplnia).
		GuidanceNote: e.guidanceNoteFor(ctx, in.ClusterID),
		// review finding (#218 nález 3/AK-3): report.problem seed (E-02 reprezentant +
		// E-03 category); nil → prázdny objekt (soft-fail). Deterministicky
		// komponované summary robí agentloop (D5 — žiadny LLM call).
		ProblemSeed: seams.problemSeed,
		// run-reality AVAILABLE TOOLS filter — runner-served mená
		// s handlerom tento beh (call_agent + refetch_evidence pripája agentloop
		// sám). Prázdne (nil registry) → byte-identický prompt (no-op, I7).
		// AK-7 (S4a): env-gated shrink — tá istá množina ako note.
		HandledTools: handledToolsForRun(e.toolRegistry, e.mcpBridge, seams.envGated),
		// requirement S3 (write politika §2.3): write nástroje
		// (gitlab_create_issue) sú vyhradené analyze sub-agentovi — lead ich
		// neinzeruje ani nevykoná; delegácia cez call_agent(type=analyze).
		// Bez nakonfigurovaného write klienta → nil (no-op: prompt aj
		// správanie byte-identické, I7 kultúra).
		SubAgentOnlyTools: subAgentOnlyToolsForRun(seams.envGated),
	}
}

// resolveEvidenceHint — first-non-empty EvidenceHint (RC-A), vyčlenené
// z Run kvôli funlen advisory limitu (rovnaký precedens ako memorySeamsForRun).
// Explicit override e.evidenceHint (test seam) vyhráva, inak per-run seed kontextu.
func (e *investigationExecutor) resolveEvidenceHint(ctx context.Context, in investigate.ExecutionInput) string {
	if e.evidenceHint != "" {
		return e.evidenceHint
	}
	return e.seedClusterContext(ctx, in)
}

// reportSinkForRun — per-run report sink so všetkými voliteľnými seam-mi
// (unavailable tool set, datasource slovník, E-14 audit, review_queue, metrics).
// Vyčlenené z Run, aby držalo funlen limit; stavba je bezzmenová — rovnaké
// zdroje aj poradie priradení, nil repo/seam → nil pole (rovnaká nil-kultúra).
// memorySeamsForRun — per-run evidence recorder + pamäťový adaptér s metrickými
// zdrojmi (vydelené z Run kvôli funlen advisory limitu, S8).
// Nil metrics v testoch = no-op; konštruktory ostávajú bez zmeny signatúry.
func (e *investigationExecutor) memorySeamsForRun(in investigate.ExecutionInput) (*evidenceRecorderAdapter, *investigationMemoryAdapter) {
	evidenceRec := newEvidenceRecorder(e.repos.Evidence, e.repos.EvidenceStatus, in.InvestigationID, e.log)
	evidenceRec.metrics = e.metrics
	memAdapter := newInvestigationMemoryAdapter(e.repos)
	memAdapter.metrics = e.metrics
	return evidenceRec, memAdapter
}

func (e *investigationExecutor) reportSinkForRun(toolRunner agentloop.ToolRunner, envGated map[string]bool) *reportSinkAdapter {
	sink := newReportSink(e.repos.Reports, e.repos.Evidence, e.repos.Hypotheses, e.reportPool, e.log)
	if rr, ok := toolRunner.(*mcpToolsRunner); ok {
		sink.unavailableAttempts = rr.unavailableAttemptSet
	}
	sink.unavailableTools = unavailableToolSetForRun(e.toolRegistry, envGated)
	// review finding (#218 nález 1/AK-1(c)): ohraničený slovník datasource mien pre
	// matching eliminačných dôvodov — deployment source registry (katalóg),
	// nie druhý zoznam.
	sink.datasourceVocabulary = toolDatasourceVocabulary(e.toolRegistry)
	// review finding S-M2 (AK-2): investigation kontext pre E-14 audit
	// chybovej vetvy Save (report sa neuložil → audit trail nesmie mlčať).
	sink.audit = e.repos.Audit
	// review finding S2: review_queue seam — Save zakladá review bod pre
	// UNPROVEN cenný nález / degraded PROVEN v tej istej tx ako report.
	sink.reviewQueue = e.repos.ReviewQueue
	// review finding (AK-2): D13 statement grounding skip → kontraktový
	// counter gnothective_statement_grounding_skipped_total{reason}. nil
	// metrics → no-op (rovnaká nil-seam kultúra ako pri verdict recordu).
	sink.metrics = e.metrics
	// review finding S4 (AK-7): investigation_memory read pre additive
	// memory_summary v report.json. nil repo → kľúč sa neplní (omitempty),
	// rovnaký nil-seam vzor ako audit/reviewQueue.
	sink.memory = e.repos.InvestigationMemory
	return sink
}

// applyCallsBudgetOverride — GNOT_BUDGET_CALLS (e.callsBudget =
// investigate.ResolveToolCallTotal) premietnutý do VŠETKÝCH troch stropov,
// ktoré musia držať jedno číslo (review finding D1: cyklus 6 zastal po 50
// krokoch pri deklarovanom budgete 60 — override sýtil len shared
// ToolCallTotal, kým per-agent LeadMaxSteps a slučkový TurnCap ostali na
// defaultLeadSteps). Len keď sa hodnota líši od defaultu (50), inak
// LimitsOverride ostáva zero a applyDefaults použije DefaultBudgetLimits
// (behavior-preserving pre produkčný aj scripted beh; requirement).
func applyCallsBudgetOverride(cfg *agentloop.Config, callsBudget int) {
	if callsBudget == 0 || callsBudget == investigate.DefaultToolCallTotal {
		return
	}
	cfg.LimitsOverride = investigate.DefaultBudgetLimits()
	cfg.LimitsOverride.ToolCallTotal = callsBudget
	cfg.LimitsOverride.LeadMaxSteps = callsBudget
	cfg.TurnCap = callsBudget
}

// envGatedToolClientsConfigured — AK-7 (S4a): mená env-gated
// nástrojov, ktorých klient je pre tento beh nakonfigurovaný (non-nil). Táto
// množina ide do handledToolsForRun AJ unavailableToolsNote — env-gated
// nástroj sa s klientom inzeruje a z unavailable note vypadne; bez klienta
// (nevyplnené env) ostáva v note a NEinzeruje sa (prompt parita s pre-change
// stavom). Nové env-gated klienty (zabbix S5) pribudnú sem —
// jediné miesto, kde sa nil-ness klientskych polí prekladá na advertisement.
// Množina je build-all-present: KAŽDÝ nakonfigurovaný klientský field prispeje
// svoje meno (harbor aj argocd — nikdy single-entry).
func (e *investigationExecutor) envGatedToolClientsConfigured() map[string]bool {
	configured := map[string]bool{}
	if e.harborObs != nil {
		configured[toolHarborApi] = true
	}
	if e.argocdObs != nil {
		configured[toolArgoCDApi] = true
	}
	if e.gitlabObs != nil {
		configured[toolGitLabCodeSearch] = true
		// S3 (#180): create-issue je write nástroj — inzeruje sa len keď je
		// PAT nakonfigurovaný (write vyžaduje auth; read funguje anonymne).
		if e.gitlabWriteReady {
			configured[toolGitLabCreateIssue] = true
		}
	}
	if e.zabbixObs != nil {
		configured[toolZabbixApi] = true
	}
	// requirement: sonarqube_api — SONAR_HOST_URL+SONAR_TOKEN (Bearer-only).
	if e.sonarObs != nil {
		configured[toolSonarQubeApi] = true
	}
	if len(configured) == 0 {
		return nil
	}
	return configured
}

// maxCorrectionMemoryRows — strop renderovaných korekcií v bloku (ADR: "most
// recent N, dedup by correction text"; ≤5 rešpektuje prompt disciplínu
// §2.3b thin prompts).
const maxCorrectionMemoryRows = 5

// correctionMemoryFor — rezolúcia korekčnej pamäte pre vyšetrovanie klastra
// (requirement). Reťazec (best-effort, rovnaký soft-fail princíp ako
// resolveFeedbackContext, feedbackadapter.go): clusterID → category
// (repos.Clusters.Get) + fingerprinty členov (repos.Clusters.ListMembers →
// repos.Problems.Get, distinct) → repos.CorrectionMemory.ListForSignatures
// (exaktná pattern_signature = fingerprint, recent-first, requirement semantika)
// žiadny signature riadok → fallback repos.CorrectionMemory.ListForCategory
// (category). Výsledné riadky: dedup podľa correction textu + bounded na
// maxCorrectionMemoryRows → renderCorrectionMemoryBlock (EN header +
// investigation ref + original/corrected verdict + correction + created_by/
// date). Ktorákoľvek repo chyba / neplatný clusterID / chýbajúci Correction-
// Memory repo → "" (no-op: neprekáža vyšetrovaciemu behu, agentloop garantuje
// byte-identický prompt pre prázdny návrat).
//
// Žiadne cache-opakovanie: executor nenačítava cluster/členov per-run
// (ExecutionInput nesie len ClusterID — manager_types.go:21-36; struct drží len
// stateless závislosti, riadky 53-92) a Manager túto rezolúciu pred Run tiež
// nerobí → correctionMemoryFor je nová mäkká čítacia cesta (nie duplikácia
// existujúceho per-run dopytu).
func (e *investigationExecutor) correctionMemoryFor(ctx context.Context, clusterID string) string {
	if e.repos.CorrectionMemory == nil || strings.TrimSpace(clusterID) == "" {
		return ""
	}
	invID, err := store.ParseUUID(clusterID)
	if err != nil {
		return "" // neplatný cluster id → no-op (soft)
	}
	// category (fallback matching) + fingerprinty (signature matching).
	category := ""
	if cl, cerr := e.repos.Clusters.Get(ctx, invID); cerr == nil {
		category = strings.TrimSpace(cl.Category)
	}
	var sigs []string
	if members, merr := e.repos.Clusters.ListMembers(ctx, invID); merr == nil {
		sigs = distinctMemberFingerprints(ctx, e.repos.Problems, members)
	}
	// Primár: exaktná signature membership (recent-first).
	rows, rerr := e.repos.CorrectionMemory.ListForSignatures(ctx, sigs)
	if rerr != nil {
		return ""
	}
	// Fallback: category, keď signature matching nič nedal a category je známa.
	if len(rows) == 0 && category != "" {
		rows, rerr = e.repos.CorrectionMemory.ListForCategory(ctx, category)
		if rerr != nil {
			return ""
		}
	}
	return renderCorrectionMemoryBlock(rows, maxCorrectionMemoryRows)
}

// distinctMemberFingerprints — distinktné neprázdne fingerprinty členov kopy
// (v poradí prvého výskytu). Get jednotlivého člena je best-effort: neúspešný
// člen sa preskočí (rovnaká logika ako distinctFingerprints v feedbackadapter.go,
// ale lokálna — feedbackadapter zostáva mimo S5 scope). Fingerprint = fingerprint
// instance = pattern_signature korekčnej pamäte (requirement semantika).
func distinctMemberFingerprints(ctx context.Context, problems store.ProblemRepository, members []store.ClusterMember) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range members {
		p, err := problems.Get(ctx, m.ProblemInstanceID)
		if err != nil {
			continue
		}
		fp := strings.TrimSpace(p.Fingerprint)
		if fp == "" || seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, fp)
	}
	return out
}

// renderCorrectionMemoryBlock — rows (recent-first z repo) → EN-labeled blok pre
// prvú user správu agentloopu (verbatim injection, agentloop templating nerobí).
// Dedup podľa correction textu (ADR: história korekcií, nie duplikáty) + bounded
// na maxRows (prompt disciplína). Prázdne rows → "" (no-op). original/corrected
// verdict a created_by/date = priame polia correction_memory riadku; investigation
// ref = investigation_id korekcie (pôvodné vyšetrovanie, nie aktuálny cluster).
func renderCorrectionMemoryBlock(rows []store.CorrectionMemory, maxRows int) string {
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("CORRECTION MEMORY (past investigations of this type)\n")
	seen := map[string]bool{}
	n := 0
	for _, r := range rows {
		ct := strings.TrimSpace(r.CorrectionText.String)
		if !r.CorrectionText.Valid || ct == "" || seen[ct] {
			continue // prázdne/duplicitné correction text → skip (dedup)
		}
		seen[ct] = true
		if n >= maxRows {
			break // bounded N
		}
		n++
		b.WriteString("investigation: " + r.InvestigationID.String() + "\n")
		b.WriteString("original verdict: " + nullTextOr(r.OriginalVerdict, "unknown") + "\n")
		b.WriteString("corrected verdict: " + nullTextOr(r.CorrectedVerdict, "unknown") + "\n")
		b.WriteString("correction: " + ct + "\n")
		b.WriteString("by: " + r.CreatedBy + " at " + r.CreatedAt.UTC().Format(time.RFC3339) + "\n")
	}
	// Ak dedup/bounded vyhodil všetky riadky (všetky prázdne correction texty) →
	// vrátime prázdny reťazec (no-op), nie holý header.
	if n == 0 {
		return ""
	}
	return b.String()
}

// nullTextOr — pgtype.Text → jeho hodnota, alebo fallback keď NULL/neplatný
// (original_verdict/corrected_verdict correction_memory sú nullable).
func nullTextOr(t pgtype.Text, fallback string) string {
	if t.Valid && strings.TrimSpace(t.String) != "" {
		return t.String
	}
	return fallback
}

// --- dataSourceContextFor: dynamický datasource kontext do promptu (requirement) ---

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
