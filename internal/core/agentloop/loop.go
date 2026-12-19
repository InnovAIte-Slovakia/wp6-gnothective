// Agent loop (requirement F-304:100–102, §2.3:221–262
// §2.4:269–287). Implementuje investigate.Executor (manager_types.go:47–49):
// Run(ctx, ExecutionInput) ExecutionOutcome. Jediná return-hodnota Outcome nesie
// Err (nil = úspech → verifying→reported→closed; non-nil → doStall classify).
//
// Finálny report sa NEdoruča cez ExecutionOutcome (seam má iba Err; manager sa
// v tomto kroku nemení). Report ide cez ReportSink port (Save), ktorý cmd
// adaptér napojí na report store — report je tak uložený aj pri budget stalte
// („report z evidencie", F-303). Golden testy overujú Save call.
//
// Porty (injektované, nil-safe defaulty vracajú typované chyby): LLMClient
// (konkrétny LiteLLM klient = dispatch D/Step 5; tu fake v testoch), ToolRunner
// (read-only whitelist enforcement = requirement), EvidenceRecorder (requirement store
// adapter), EvidenceFetcher (refetch), ReportSink (report store). BudgetGuard a
// SlotAllocator sú core-sibling (investigate) — priame použitie, D5 layering.
//
// ČISTÉ core jadro: stdlib-only + core/investigate. Žiadny config/store/cmd.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// Executor konformita: AgentLoop implementuje investigate.Executor.
var _ investigate.Executor = (*AgentLoop)(nil)

// Default tokenový rozpočet (1M, F-303) a hard strop krokov lead
// (100, LeadMaxSteps). TurnCap je bezpečnosť proti nekonečnej slučke; lead
// tool_call slučku ukončí skôr cez guard AccountCall.
//
// defaultMaxTokens 8192 (10-03, owner decision): glm-5.3 lead final_reporty merané
// 3.7–4.4 kB JSON (≈5–6K tokenov vrátane envelope); 4096 tok rezoval
// dlhé envelope-y → „truncated JSON output po 2 eskaláciách" (llm_fallback_
// exhausted 21:41, 21:49, 22:49) → failed investigácie. 8192 = ~2× meraná
// potreba, bez zmeny token budgetu (600K F-303 pokrýva).
const (
	defaultTokenBudget = 1000000
	defaultLeadSteps   = 100
	defaultMaxTokens   = 8192
	defaultRefetchTool = "refetch_evidence"
	defaultKeepRecent  = 3
)

// DefaultLineTruncate — defaultný strop riadkov tool resultu pre kontext
// agenta (Loki cap). Exportovaný ako JEDNÝ zdroj pravdy (S4)
// applyDefaults ho použije pri nenastavenom Config.LineTruncate a cmd adaptér
// evidenceStoreView pri rekonštrukcii agent view pre citation gate — obe strany
// sa MUSIA zhodnúť, inak gate meria claim proti inému pohľadu, než videl agent
// (RC-C / CR-10(c)).
const DefaultLineTruncate = 50

// ChatMessage — jedna správa v konverzácii (system je oddelený v LLMRequest).
type ChatMessage struct {
	Role    string
	Content string
}

// LLMRequest — požiadavka na completions (system + messages + token cap).
type LLMRequest struct {
	System    string
	Messages  []ChatMessage
	MaxTokens int
	// ReasoningEffort — reasoning_effort knob completions requestu (health sonda
	// per-model override, frozen-spec v1.3). "" = neposielať (omitempty na wire).
	// Bežné Complete volania ho nechávajú prázdny; nastavuje len health Probe.
	ReasoningEffort string
	// Model — per-request názov modelu (sub-agenti: per-type model z F-305).
	// Prázdny → concrete klient použije svoj default (lead model). Žiadny
	// fallback reťazec (requirement: fallback vyriešený cez modelconfig reťazce / CompleteWithFallback).
	Model string
	// Temperature — sampling temperature na wire (S1, AK-85-3). nil =
	// neposielať (omitempty); konkurenčný zdroj je GenerationConfig matica
	// (config wins v completeWithEscalation). Priamy caller (Probe) ho
	// nenastavuje — beží mimo chatWithSlot.
	Temperature *float64
	// Seed — sampling seed na wire (S1, AK-85-3). nil = neposielať.
	// Determinizmus per investigácia (NU-3): chatWithSlot ho plní z
	// DeriveSeed(in.InvestigationID) keď caller nič nenastavil, takže KAŽDÝ
	// request jednej investigácie (lead/sub-agent/repair/verifier) nesie ten
	// istý seed → retried beh je replikovateľný.
	Seed *int64
	// ResponseFormat — structured-outputs obálka na wire (requirement
	// AK-1): celá hodnota response_format json_schema. Callers ho ZÁMERNE
	// neplnia — priraďuje ho výlučne klient na choke pointe
	// (escalateWithConfig, llm_fallback.go) podľa knoba GNOT_SO_ENVELOPE
	// a per-model schopnosti; nil → kľúč absent (omitempty).
	ResponseFormat json.RawMessage
	// soEnvRec — metrický seam potlačenia obálky pre TENTO request (requirement
	// AK-3b): chatWithSlot ho plní z per-run AgentLoop.soEnvRec
	// (rovnaká per-request kópia ako Seed) — rozhodnutie attach/suppress robí
	// klient hlboko pod loopom (per model), takže recorder musí cestovať
	// s requestom. nil → no-op v klientovi (nil-seam kultúra).
	soEnvRec SOEnvelopeDisabledRecorder
	// Role — yet-scoped identita volajúcej roly (review finding, AK-3)
	// modelconfig.Role* (lead/search/analyze/verify) alebo "" (priame volania
	// mimo chatWithSlot). NIE je súčasťou wire requestu — slúži výlučne ako
	// bounded label pre metrický seam llm_empty_output_total{model,role}
	// (recordLLMEmptyOutput normalizuje "" → roleLabelUnknown).
	Role string
	// llmEmptyRec — metrický seam prázdneho LLM výstupu pre TENTO request (issue
	// review finding, AK-3): chatWithSlot ho plní z per-run
	// AgentLoop.llmEmptyRec (rovnaká per-request kópia ako soEnvRec) — empty-stop
	// klasifikácia prebieha hlboko v klientovi (escalateWithConfig), kam sa
	// per-run recorder cez interface nedostane. nil → no-op.
	llmEmptyRec LLMEmptyOutputRecorder
}

// LLMResponse — odpoveď modelu + tokenová spotreba (in/out) pre budget.
type LLMResponse struct {
	Content   string
	TokensIn  int
	TokensOut int
	// CompletionTokens/ReasoningTokens — RAW usage polia (review finding
	// D1/D4): usage.completion_tokens a usage.completion_tokens_details.
	// reasoning_tokens BEZ súčtu. TokensOut ostáva normatívny súčet
	// (completion+reasoning) → budget/spotreba downstream sa NEMENÍ; tieto dve
	// polia sú výlučne diagnostika: E-length signature (reasoning_tokens>0) a
	// log footprint (completion_tokens/reasoning_tokens) pri prázdnych výstupoch.
	CompletionTokens int
	ReasoningTokens  int
	// FinishReason — finish_reason prvej choices (requirement #29, F-307): "length"
	// signalizuje truncate (dôvod na eskaláciu v CompleteWithFallback). Pure z
	// wire chatCompletionResponse, bez transformácie; prázdny keď wire pole chýba.
	FinishReason string
	// ReasoningPrefix/ReasoningBytes — bounded diagnostika reasoning_content
	// (review finding, AK-1: H1 reasoning-budget starvation vs H3 provider
	// quirk). Prefix je zúžený UŽ NA PARSE SITE (llm_client.go,
	// reasoningDiagnosticPrefixChars) + plná dĺžka v bajtoch; plná hodnota
	// (desiatky KB) sa systémom NIKDY neposiela. Prázdny reasoning → ("", 0).
	ReasoningPrefix string
	ReasoningBytes  int
	// Reasoning — PLNÝ reasoning_content z wire (review finding, D4-fix
	// E-stop recovery): keď provider vráti content="" + finish_reason=stop a
	// celú odpoveď (tool_call) emitoval do reasoningu, promotion premietne
	// tento text do Content (llm_fallback.go promoteStopEmptyToolCall — parser
	// reuse). Pole sa NIKDY neloguje: logy nesú výlučne bounded
	// ReasoningPrefix/ReasoningBytes. Existuje len preto, že 200-znakový
	// prefix (reasoningDiagnosticPrefixChars) je na tool_call príliš krátky.
	Reasoning string
}

// LLMClient — port na model. single Complete (jednoduchý klient/test fake) aj
// CompleteWithFallback (reťaz [primary, fallback], requirement); concrete = LiteLLM.
type LLMClient interface {
	Complete(ctx context.Context, req LLMRequest) (LLMResponse, error)
	CompleteWithFallback(ctx context.Context, models []string, req LLMRequest, onSwitch func(from, to, reason string)) (LLMResponse, string, error)
}

// TokenUsageRecorder — zaznamená spotrebu tokenov modelu do metriky
// gen_ai_client_token_usage_total (requirement #53, D4). agentloop NEmá priamy
// prístup do telemetry (vrstvenie §4.5): cmd adaptér (investigate_
// adapters.go) napojí rozhranie na kontraktový counter; agentloop len volá
// RecordTokens (žiadny import telemetry — one-way seam, rovnaká kultúra ako
// FallbackRecorder a VerifierVerdictRecorder). token_type ∈ {input,output}
// (bounded); model je identita modelu reportovaná LLM klientom (bounded
// modelconfig reťazcami, §2.8 kardinalita).
type TokenUsageRecorder interface {
	RecordTokens(ctx context.Context, model string, input, output int64)
}

// ToolRunner — read-only whitelist enforcement point (konkrét = requirement). args sú
// JSON argumenty z tool_call; result je textový výsledok pre model.
type ToolRunner interface {
	Run(ctx context.Context, tool string, args map[string]any) (string, error)
}

// ToolRegistry — single source of truth metadát nástrojov (requirement). Injektované
// z cmd wiring (tools.NewCatalog). nil → behavior-preserving (requirement nekonfiguro-
// vaný: každý tool_call padá na single Complete / ErrToolUnknown). agentloop→tools
// jedno-smerný import (pitfall note: tools neimportuje agentloop/investigate).
type ToolRegistry = tools.Registry

// EvidenceRecorder — uloží tool result verbatim (requirement store adapter v cmd) a
// vráti evidence_id. Record volaný PRED truncation (verbatim uložené).
type EvidenceRecorder interface {
	Record(ctx context.Context, tool string, query string, ts time.Time, rawResult []byte) (evidenceID string, err error)
}

// EvidenceFetcher — refetch staršieho dôkazu z raw storage (pseudo-tool
// refetch_evidence). nil-safe: nil → ErrRefetchUnavailable.
//
// requirement (S2): Fetch nesie AJ zdrojovú identitu dôkazu
// (sourceQuery = F-311 query, ktorou agent dôkaz získal). doRefetch z nej
// počíta key-line entity-view (anchors = anchorextract.Values tej query) —
// ROVNAKÝ zdroj anchorov a tá istá textutil geometria, akú používa citation
// gate (Material.SourceQuery → view v cmd evidenceStoreView); parita
// "gate báza ⊇ agent view" (dizajn (3)) je tak štrukturálna. Prázdna query =
// žiadne anchory = pôvodné head-view správanie (byte-parita truncateLines).
type EvidenceFetcher interface {
	Fetch(ctx context.Context, evidenceID string) (raw []byte, sourceQuery string, err error)
}

// ReportSink — uloží finálny report (report store). nil-safe: nil → skip.
type ReportSink interface {
	Save(ctx context.Context, investigationID string, report FinalReport) error
}

// ReportGate — voliteľný port deterministickej citation gate nad DRAFT reportom
// (S-F, AK-3 fail-fast): gate beží v loop fáze PRED quorum verifierom
// namiesto vnútri ReportSink.Save. Gate vráti gated report (downgrade +
// verdict_reason už aplikované; CitationGateDone=true) a passed flag.
// passed=true → verifier smie bežať (trigger-gate quorum.go rozhodne ďalej);
// passed=false → verifier sa PRESKOČÍ (token saving) a report sa aj tak uloží
// s FAIL verdiktmi (audit trail zachovaný). nil → behavior-preserving staré
// poradie: verifier beží a gate sa vykoná až v ReportSink.Save.
//
// D5 layering: agentloop nesmie importovať citation (citation importuje
// agentloop) — konkrétny adaptér je v cmd wiringu.
type ReportGate interface {
	Gate(ctx context.Context, investigationID string, report FinalReport) (gated FinalReport, passed bool)
}

// ReportSaveFailureRecorder — signál zlyhania perzistencie reportu
// review finding, S-M2, AK-2): saveReport error path ho volá POPRI WARN logu. Dôvod
// existencie: incident buildu 92e1d556 — SQLSTATE 42703 pri Save bol len WARN,
// healthz hlásil ok a 2 behy (≈1,1M tokénov) sa stratili ticho. agentloop NEMÁ
// prístup do telemetry (vrstvenie §4.5): cmd adaptér (compozičný koreň)
// napojí zaznam metriky + healthz dep + audit; core len odovzdá chybu. nil →
// len WARN (behavior-preserving, presne dnešný stav).
type ReportSaveFailureRecorder interface {
	// OnReportSaveFailure — zaznamená jedno zlyhanie; err je PÔVODNÁ chyba
	// sinku (adapter z nej odvodí bounded reason label — SQLSTATE kód alebo
	// pevný token "unknown"; raw error text sa NIKDY nesmie stať labelom,
	// §2.8 kardinalita).
	OnReportSaveFailure(ctx context.Context, err error)
}

// Logger — lokálny alias na investigate.Logger seam (Info/Warn/Error).
type Logger = investigate.Logger

// message — interný riadok transcriptu. toolResult/compressed/evidenceID
// umožňujú truncation + kompresiu starších tool výsledkov.
type message struct {
	role       string
	content    string
	toolResult bool
	evidenceID string
	compressed bool
}

const (
	roleUser      = "user"
	roleAssistant = "assistant"
)

// toolErrorPrefix — prefix obsahu user-správy, ktorou sa modelu vracia chyba
// toolu (lead aj sub-agent vetva). Model ho číta ako signál „toto je chyba
// nástroja, nie výsledok"; zmena prefixu by zmenila prompt na troch miestach
// naraz (sonar S1192, #89).
const toolErrorPrefix = "tool_error: "

// Config — parametre AgentLoop. Väčšina nil-safe (fallback v NewAgentLoop).
type Config struct {
	LLMClient        LLMClient
	ToolRunner       ToolRunner
	EvidenceRecorder EvidenceRecorder
	EvidenceFetcher  EvidenceFetcher
	// ToolResultAuditRecorder —: audit/metric záznam orezu tool
	// výsledku (GNOT_TOOL_RESULT_MAX_BYTES) a chunk refill requestov
	// (get_chunk) → gnothective_tool_result_truncated_total{tool} +
	// gnothective_tool_result_chunk_requests_total{outcome}. nil → audit sa
	// nemeria (behavior-preserving; cap aj chunk odpovede nezmenené).
	ToolResultAuditRecorder ToolResultAuditRecorder
	ReportSink              ReportSink
	// ReportGate — S-F: voliteľná citation gate nad draftom, ktorá
	// beží PRED quorum verifierom (fail-fast; gate-fail → verifier skip).
	// nil → behavior-preserving (gate ostáva v ReportSink.Save).
	ReportGate ReportGate
	Allocator  *investigate.SlotAllocator
	Logger     Logger
	Now        func() time.Time
	// BaseSystemPrompt — systémový prompt; prázdny → BuildSystemPrompt().
	BaseSystemPrompt string
	// MaxLLMTokens — per-request token cap (MaxTokens completions).
	MaxLLMTokens int
	// LineTruncate — max riadkov tool result pre model kontext (Loki cap).
	LineTruncate int
	// TokenBudget — tokenový rozpočet investigácie (0 → 1000000).
	TokenBudget int
	// LimitsOverride — prepíš BudgetLimits (zero → DefaultBudgetLimits).
	LimitsOverride investigate.BudgetLimits
	// RefetchToolName — názov refetch pseudo-nástroja (0 → "refetch_evidence").
	RefetchToolName string
	// TurnCap — hard strop krokov slučky (0 → 50 = lead max steps).
	TurnCap int
	// CompactKeepRecent — koľko najnovších tool výsledkov nechať plných (0→3).
	CompactKeepRecent int
	// MaxSubAgents — hard strop súbežných sub-agentov na investigáciu (0→3,
	// F-305). Enforcement na orchestrator level, nie budget guard.
	MaxSubAgents int
	// ModelChains — per-rola model reťaze [primary, fallback] z modelconfig
	// (requirement, S3 wiring): lead + search/analyze/verify. Prázdna rola/reťaz →
	// single-model Complete (behavior-preserving, requirement nekonfigurovaný).
	ModelChains map[modelconfig.Role]modelconfig.Chain
	// FallbackRecorder — zaznamená fallback prepiny do investigate eventov
	// (S2b: fallback_used + dôvod). nil → len interný c.log.Warn.
	FallbackRecorder FallbackRecorder
	// VerifierVerdictRecorder — metrický záznam kvórum verdiktu (requirement #53
	// D1: gnothective_verifier_verdicts_total{verdict}). nil → verdikty sa nemerajú
	// (behavior-preserving; kvórum rozhodovanie nezmenené).
	VerifierVerdictRecorder VerifierVerdictRecorder
	// VerifierFeedTruncatedRecorder — metrický záznam orezu verifier feedu
	// (review finding, AK-4: gnothective_verifier_feed_truncated_total{reason}).
	// nil → orez sa nemeria (behavior-preserving; feed nezmenený).
	VerifierFeedTruncatedRecorder VerifierFeedTruncatedRecorder
	// ProtocolParseRecorder — metrický záznam protokolovej vrstvy
	// D3: gnothective_protocol_parse_failed_total{model,role,class} +
	// gnothective_protocol_xml_converted_total{model,role}). nil → parse
	// failure ani XML konverzia sa nemerajú (behavior-preserving).
	ProtocolParseRecorder ProtocolParseRecorder
	// EvidenceRenderTruncatedRecorder — metrický záznam orezaného renderu dôkazu
	// do model kontextu (review finding S6
	// gnothective_evidence_truncated_renders_total{surface}; lead + sub-agent
	// tool result + doRefetch). nil → orezané rendery sa nemerajú
	// (behavior-preserving; render ani transcript nezmenené).
	EvidenceRenderTruncatedRecorder EvidenceRenderTruncatedRecorder
	// TokenUsageRecorder — metrický záznam tokenovej spotreby modelu (requirement #53
	// D4: gen_ai_client_token_usage_total{model,token_type}). nil → tokeny sa
	// nemerajú (behavior-preserving; LLM volania a budget accounting nezmenené).
	TokenUsageRecorder TokenUsageRecorder
	// SOEnvelopeDisabledRecorder — metrický záznam potlačenia response_format
	// obálky pre model bez structured outputs (requirement, AK-3b
	// gnothective_so_envelope_disabled_total). nil → potlačenia sa nemerajú
	// (behavior-preserving; rozhodovanie o obálke nezmenené).
	SOEnvelopeDisabledRecorder SOEnvelopeDisabledRecorder
	// ToolEmptyResultRecorder — review finding (AK-4): každý prázdny úspešný
	// tool výsledok → gnothective_tool_empty_results_total{tool} (per-tool
	// empty-rate). nil → prázdne výsledky sa nemerajú (behavior-preserving;
	// guard, skipy a nudge ostávajú nezmenené).
	ToolEmptyResultRecorder ToolEmptyResultRecorder
	// LLMEmptyOutputRecorder — review finding (AK-3): každý prázdny LLM
	// výstup klasifikovaný ako empty-stop → gnothective_llm_empty_output_total
	// {model,role}. nil → empty-stop sa nemeria (behavior-preserving; S1
	// fallback sémantika je na recorderi nezávislá).
	LLMEmptyOutputRecorder LLMEmptyOutputRecorder
	// CitationRepairRecorder — review finding (S5): repair turn outcome
	// {outcome,reason} → gnothective_citation_repair_total a claim drop
	// {reason} → gnothective_citation_claim_dropped_total. nil → repair cesta
	// sa nemeria (behavior-preserving; capy, whitelist aj audit nezmenené).
	CitationRepairRecorder CitationRepairRecorder
	// ClosureRepairRecorder —: closing checklist pred final_report
	// (nerozhodnutí rivali) → closure_repair_rounds_total,
	// closure_repair_success_total a hypotheses_undecided_at_final_total. nil →
	// repair sa nemeria (behavior-preserving; repair sémantika ani cap na
	// recorderi nezávisia — nil-seam kultúra ako CitationRepairRecorder).
	ClosureRepairRecorder ClosureRepairRecorder
	// SubAgentRunRecorder — review finding (§E4.5 + §8 D4): meranie
	// každého sub-agentného behu → gnothective_subagent_calls_total{type,
	// outcome} + subagent_evidence_cited_total + per-run miery
	// gnothective_subagent_steps_used / gnothective_subagent_tokens. nil → behy
	// sa nemerajú (behavior-preserving; rozhodovanie loopu je na recorderi
	// nezávislé — merací záväzok D4 je observačný, nie riadiaci).
	SubAgentRunRecorder SubAgentRunRecorder
	// ReportSaveFailureRecorder — review finding S-M2 (AK-2): zlyhanie
	// uloženia reportu → metrika gnothective_report_save_failures_total +
	// healthz dep report_persistence (cmd adaptér). nil → len WARN
	// (behavior-preserving: dnešné správanie bez signálu).
	ReportSaveFailureRecorder ReportSaveFailureRecorder
	// ToolRegistry — single source of truth metadát nástrojov (requirement): registry
	// lookup (neznámy → error), per-tool rate limit + statement timeout. nil →
	// behavior-preserving (requirement nekonfigurovaný). ToolRunner (handler) zostáva
	// samostatný port (requirement out of scope); registry je enforcement nad ním.
	Tools *ToolRegistry
	// EvidenceHint — voliteľný kontextový blok pre PRVÚ user správu
	// M3 learnings): explicitná inštrukcia, že evidence je pre-loadovaná v
	// evidence store a že ju agent číta cez refetch_evidence s evidence_id.
	// Prázdny reťazec → byte-identický prompt ako dnes (no-op guarantee);
	// produkčne ho plní wiring (investigationExecutor.evidenceHint), e2e-reallm
	// test ho nastavuje per-investigation (seeded golden evidence store).
	// Text sa vkladá VERBATIM (žiadny templating v produkčnom kóde).
	EvidenceHint string
	// CorrectionMemory — voliteľný kontextový blok pre PRVÚ user správu
	// (requirement): korekčná pamäť z "incorrect" feedbacku pre vyšetrovania
	// rovnakého typu (pattern_signature = fingerprint, category fallback).
	// Rovnaký precedens ako EvidenceHint: prázdny reťazec → byte-identický
	// prompt (no-op guarantee); plní ho cmd investigationExecutor.correction-
	// MemoryFor (cluster → members → fingerprints → repos.CorrectionMemory), nie
	// agentloop (core nesmie importovať store, D5). Text sa vkladá VERBATIM
	// (žiadny templating v produkčnom kóde) a renderuje sa po EvidenceHint bloku.
	CorrectionMemory string
	// InvestigationMemory — review finding (P2): port modelom riadenej
	// pamäte behu. NIE je CorrectionMemory (tá je ľudská korekcia pre nové
	// vyšetrovania); tento writer zapisuje fakty modelu počas slučky cez core
	// nástroj memory_write. nil = pamäť vypnutá: nástroj sa NEinzeruje a dispatch
	// vráti honest tool_error (byte-identický prompt aj správanie, rovnaká
	// nil-seam kultúra ako EvidenceHint/CorrectionMemory/EvidenceFetcher).
	// D5: agentloop definuje port, cmd ho implementuje nad store.
	InvestigationMemory InvestigationMemoryWriter
	// MemoryContextFacts — koľko najnovších faktov pamäte ide do per-turn
	// bloku (review finding S3, P2). 0 → default 10 (len keď je
	// InvestigationMemory != nil); záporná hodnota → injekcia vypnutá.
	MemoryContextFacts int
	// MemoryContextMaxBytes — byte strop per-turn bloku pamäte. 0 → default
	// 4096 (len keď je InvestigationMemory != nil); záporná → vypnutá.
	MemoryContextMaxBytes int
	// UnavailableToolsNote — voliteľný kontextový blok pre PRVÚ user správu
	// (D2): zoznam registrovaných nástrojov, ktoré NEMAJÚ pre tento
	// beh implementovaný handler (mcpToolsRunner/loop), aby sa model vyhol ich
	// volaniu (seba-debugging loop cez tool_error → budget waste → UNRESOLVED).
	// Rovnaký precedens ako EvidenceHint/CorrectionMemory: prázdny reťazec →
	// byte-identický prompt (no-op guarantee); plní ho cmd investigationExecutor
	// (registry non-core mená mínus handled), nie agentloop (core nesmie importovať
	// registry-content rozhodnutia). Text sa vkladá VERBATIM, render po AVAILABLE
	// TOOLS bloku.
	UnavailableToolsNote string
	// DataSourceContext — voliteľný kontextový blok pre PRVÚ user správu (issue
	// requirement, F-311): dynamický datasource kontext observability — zoznam
	// dostupných Loki labelov + inventár service_name/namespace hodnôt + 2-3
	// príklady funkčnej LogQL + pravidlo zákazu prázdneho wildcard selektora
	// (model inak vymýšľa neplatné selektory typu {job=~".+"} a pálí budget na
	// dotazy s 0 výsledkami). Rovnaký precedens ako EvidenceHint/CorrectionMemory/
	// UnavailableToolsNote: prázdny reťazec → byte-identický prompt (no-op
	// guarantee); plní ho cmd investigationExecutor.dataSourceContextFor (Loki
	// /labels + /label/<n>/values, best-effort soft-fail), nie agentloop (core
	// nesmie importovať store, D5). Text sa vkladá VERBATIM (žiadny templating
	// v produkčnom kóde) a renderuje sa po UnavailableToolsNote bloku.
	DataSourceContext string
	// GuidanceNote — voliteľný kontextový blok pre PRVÚ user správu (issue
	// requirement S4, P2): dynamické INVESTIGATION GUIDANCE usmernenie —
	// generická empty-result retry politika (neuzatvárať UNRESOLVED po prvom
	// prázdnom výsledku tool query bez ďalšieho pokusu) + category-gated Argo
	// CD hint pre k8s kategóriu (argocd_api). Rovnaký precedens ako
	// EvidenceHint/CorrectionMemory/UnavailableToolsNote/DataSourceContext:
	// prázdny reťazec → byte-identický prompt (no-op guarantee); plní ho cmd
	// investigationExecutor.guidanceNoteFor (kategória klastra cez
	// Clusters.Get), nie agentloop (core nesmie importovať store, D5). Text sa
	// vkladá VERBATIM a renderuje sa po DataSourceContext bloku (posledná
	// sekcia prvej user správy).
	GuidanceNote string
	// ProblemSeed — review finding (#218 nález 3/AK-3): identita vyšetrovaného problému
	// (E-02 reprezentant + E-03 category) pre report.problem. Plní ho cmd
	// adaptér per-run z problem_cluster_member (D5: agentloop nesmie importovať
	// store → agentloop-lokálny ProblemContext). nil → report.problem ostáva
	// prázdny objekt (behavior-preserving pre cesty bez klastra).
	ProblemSeed *ProblemContext
	// HandledTools — mená nástrojov, ktoré MAJÚ pre tento beh reálny handler
	// (run-reality prompt kontrakt). Plní ho volajúci (cmd
	// investigationExecutor = runner-served mená, nil-bridge shrink); buildUserContext
	// podľa nich FILTRUJE RENDER Manifestu do AVAILABLE TOOLS sekcie, aby prompt
	// neinzeroval nástroj, ktorý by v danom behu vrátil "no handler". Manifest()
	// (enforcement) ostáva nefiltrovaný; mená mimo registry sa vynechajú samy
	// (∩ registry implicitné cez render). call_agent + refetch_evidence (len keď
	// EvidenceFetcher != nil) nepatria sem — sú to loop-internal handlery, pripája
	// ich agentloop. Prázdny/nil → žiadny filter → byte-identický prompt ako pred
	// #152 (no-op guarantee, rovnaký princíp ako EvidenceHint/CorrectionMemory).
	HandledTools []string
	// SubAgentOnlyTools — mená nástrojov vyhradených SUB-AGENTOM (write
	// politika §2.3: "write len v analyze fáze, nie v explorácii"
	// requirement S3 — gitlab_create_issue). Lead ich NEinzeruje v
	// AVAILABLE TOOLS (advertisedToolNames filter) a lead tool_call na ne končí
	// honest tool_error v dispatchToolCall (pred runTool; tvar D3 skip guardu:
	// žiadny ToolRunner call, žiadny breaker) — delegácia cez call_agent s
	// typom "analyze". Ktorý sub-agent typ smie nástroj volať, určuje jeho
	// whitelist (SubAgentToolWhitelist/enforcement SubAgentAllows) — sub-agent
	// cesta týmto poľom NEprechádza. Prázdne/nil → byte-identický prompt aj
	// správanie (no-op, I7 kultúra, rovnaký princíp ako HandledTools).
	SubAgentOnlyTools []string
}

// AgentLoop — vyšetrovací lead (single-agent loop; sub-agents = requirement neskôr).
type AgentLoop struct {
	llm                  LLMClient
	tools                ToolRunner
	rec                  EvidenceRecorder
	fetch                EvidenceFetcher
	sink                 ReportSink
	gate                 ReportGate // S-F: draft gate pred verifierom (nil → legacy)
	alloc                slotAllocator
	log                  Logger
	now                  func() time.Time
	basePrompt           string
	maxLLMTokens         int
	evidenceHint         string
	correctionMemory     string
	mem                  InvestigationMemoryWriter // review finding: memory_write port (nil → nástroj off)
	memCtxFacts          int                       // review finding S3: N najnovších faktov v per-turn bloku (0 = off)
	memCtxMaxBytes       int                       // review finding S3: byte strop bloku (0 = off)
	unavailableToolsNote string
	dataSourceContext    string              // requirement: datasource kontext (prázdny → no-op)
	guidanceNote         string              // requirement S4: INVESTIGATION GUIDANCE (prázdny → no-op)
	problemSeed          *ProblemContext     // review finding (#218 nález 3/AK-3): report.problem seed (nil → no-op)
	handledTools         []string            // AVAILABLE TOOLS filter (prázdny → no-op)
	subAgentOnly         map[string]struct{} // S3 #180: lead-excluded tooly (nil → no-op)
	lineTrunc            int
	// toolResultMaxBytes —: byte cap per tool výsledok do model
	// kontextu (0 = bez capu = pôvodné správanie; env GNOT_TOOL_RESULT_MAX_BYTES).
	toolResultMaxBytes int
	payloadAuditRec    ToolResultAuditRecorder // truncation + chunk request audit (nil → nemeria sa)
	tokenBudget        int
	limits             investigate.BudgetLimits
	refetchTool        string
	turnCap            int
	keepRecent         int
	subPool            *subAgentLimiter
	chains             map[modelconfig.Role]modelconfig.Chain
	fbRec              FallbackRecorder
	verdictRec         VerifierVerdictRecorder
	feedTruncRec       VerifierFeedTruncatedRecorder   // review finding #235 AK-4: excerpt-budget orez feedu (nil → nemeria sa)
	renderTruncRec     EvidenceRenderTruncatedRecorder // review finding #254 S6: orezaný render dôkazu do model kontextu (nil → nemeria sa)
	tokenRec           TokenUsageRecorder
	soEnvRec           SOEnvelopeDisabledRecorder
	emptyRec           ToolEmptyResultRecorder   // review finding AK-4: per-tool empty-rate (nil → nemeria sa)
	llmEmptyRec        LLMEmptyOutputRecorder    // review finding AK-3: empty-stop výstup per model+role (nil → nemeria sa)
	saveFailRec        ReportSaveFailureRecorder // review finding S-M2: signál zlyhania Save (nil → len WARN)
	repairRec          CitationRepairRecorder    // review finding S5: repair turn/drop metrika (nil → nemeria sa)
	subAgentRunRec     SubAgentRunRecorder       // review finding #249 E4: per-run sub-agent miery D4 (nil → nemeria sa)
	protocolRec        ProtocolParseRecorder     // #330 D3: parse failed + XML konverzia (nil → nemeria sa)
	// elimFullDataRepairs — review finding S4 P3: počet doplnení plných dát
	// pri final_report (cap maxEliminationFullDataRepairs = 1/beh). Per-run
	// poistka resetovaná v Run (rovnaká kultúra ako citation repair capy).
	elimFullDataRepairs int
	registry            *tools.Registry // requirement enforcement (lookup/rate-limit/timeout)
	// run stats (K5) — per-run counters, reset v Run: refetch-
	// Attempts = počet pokusov o refetch_evidence (úspešných AJ neúspešných);
	// unknownToolAttempts = počet tool_call dispatchov čo skončili ErrToolUnknown
	// (model skúšal neexistujúce nástroje, fenotyp B). Exponované vo FinalReport
	// (report.json); nulové pre staré reporty (behavior-preserving).
	refetchAttempts     int
	unknownToolAttempts int
	// review finding (#218 nález 5/AK-5): per-kind call counters — každý budget slot
	// (AccountCall) padá práve do jednej triedy (viď ToolCallLedger v
	// protocol.go). Životnosť viazaná na Run (reset nižšie, rovnaká poistka
	// ako refetchAttempts). Sub-agent cally bežia synchrónne v rámci lead
	// turnu (dispatchSubAgent je blokujúci), preto plain int counters.
	realToolCalls    int
	skippedToolCalls int
	verifierCalls    int
	agentCalls       int
	// D3 loop guard: per-run streak counter po sebe idúcich tool
	// chýb toho istého nástroja (dispatchToolCall). toolErrCounts[tool] = dĺžka
	// aktuálneho streaku (nie cumulativa — reset pri úspechu, doc v resetToolErr);
	// toolErrLast[tool] = posledná chyba (na skip správu). Životnosť viazaná na
	// Run (reset v Run, rovnaká ako refetchAttempts/unknownToolAttempts); nil-safe
	// guard aj record (lazy init pre priame runTool call v testoch).
	toolErrCounts map[string]int
	toolErrLast   map[string]string
	// requirement no-progress guard: content-stagnation protipól D3 —
	// keys na PRÁZDNE úspešné výsledky (nie chyby): toolEmptyStreak[tool] =
	// počet po sebe idúcich prázdnych výsledkov nástroja (reset pri neprázdnom),
	// toolEmptySame[tool+"|"+query] = počet identických prázdnych výsledkov
	// v behu (bez resetu — dedupe skip po dosiahnutí hranice), toolEmptyNudgeSent
	// = one-shot flag nudge správy. Životnosť viazaná na Run; nil-safe guard aj
	// record (lazy init pre priame volanie v testoch).
	toolEmptyStreak    map[string]int
	toolEmptySame      map[string]int
	toolEmptyNudgeSent bool
	// review finding: one-shot memory nudge — keď beh po ≥
	// memoryNudgeStepThreshold krokoch nazbieral ≥ memoryNudgeMinEvidence
	// dôkazov a nezapísal ani jeden fakt, ďalší request dostane RAZ nudge
	// (memory_write pravidlo+recept). memoryFactsSaved = úspešné zápisy
	// memory_write v tomto behu (lacný counter, žiadny ListFacts dotaz);
	// memoryNudgePending = text čakajúci na najbližší request (transient
	// append v runLeadTurn, *msgs sa nikdy nemení). Životnosť viazaná na Run.
	memoryNudgeSent    bool
	memoryNudgePending string
	memoryFactsSaved   int
	// P-6 anti-echo: per-run streak IDENTICKÝCH úspešných
	// výsledkov PER NÁSTROJ (HashEvidence nad raw obsahom).
	// identicalHashByTool[tool] = {lastHash, streak, nudgeSent}: streak nástroja
	// X sa resetuje LEN keď X vráti iný obsah — výsledky iných nástrojov naň
	// nemajú vplyv; nudgeSent = one-shot flag per nástroj. Prázdne výsledky sem
	// nevstupujú — tie vlastní requirement guard vyššie (druhý nudge by len
	// duplikoval tú istú výzvu). Životnosť viazaná na Run (rovnaká poistka ako
	// toolEmptyStreak).
	identicalHashByTool map[string]identicalHashState
	// review finding: per-tool thrash guard — streak volaní nástroja, ktoré
	// nepriniesli NOVÝ evidencovaný výsledok (prázdny výsledok, alebo
	// HashEvidence už videný v tomto behu pri tom istom nástroji). Pri
	// toolThrashNudgeThreshold sa pripraví one-shot tranzientný nudge
	// (toolThrashNudgePending, vzor review finding memory nudge — *msgs sa nemení); pri
	// toolThrashRefuseThreshold sa ďalšie volania nástroja odmietnu (tool_error
	// EŠTE PRED runTool, slot spotrebovaný — review finding skip sémantika).
	// toolEvidenceSeen drží hashe nových výsledkov per nástroj (cap
	// toolEvidenceSeenCap; plný set sa NErozširuje — fail-open). Životnosť
	// viazaná na Run (rovnaká per-run poistka ako identicalHashByTool vyššie).
	toolThrash             map[string]*toolThrashState
	toolEvidenceSeen       map[string]map[string]struct{}
	toolThrashNudgePending string
	// producerModel — model, ktorým lead vyprodukoval report (requirement S4 quorum
	// producent reportu). verifierModel — model overovacieho sub-agenta. Ak sa
	// rovnajú, kvórum kolíduje (verifikátor na tom istom modeli čo producent) →
	// report quorum:degraded (metadata hook, requirement out of scope).
	producerModel string
	verifierModel string
	// citationRepairUsed — S-D (AK-1): 1 repair pass/report cap
	// (anti-loop). Per-run state (reset v Run), nikdy neperzistované.
	citationRepairUsed bool
	// statementRepairUsed — review finding (S4): 1 statement repair
	// turn/report cap (anti-loop). ODDELENÝ budget od citationRepairUsed:
	// claim repair pass ho nespotrebúva a statement repair pass nespotrebúva
	// claim budget. Per-run state (reset v Run), nikdy neperzistované.
	statementRepairUsed bool
	// claimRepairCounts — S-D: per-claim repair count (cap
	// maxClaimRepairs/claim). Key = index do report.Claims draftu; per-run
	// (reset v Run).
	claimRepairCounts map[int]int
	// maxClaimRepairs —: efektívny per-claim repair cap. Default
	// maxCitationRepairsPerClaim (1) = pôvodné správanie; env
	// GNOT_CLAIM_REPAIR_MAX (valid > 0) ho zvýši. Rešpektovaný apply aj drop
	// vetvou (claimDroppable) — jedna hodnota, žiadny druhý výklad capu.
	maxClaimRepairs int
	// closureState —: per-run stav closing checklistu (rounds/max).
	// Reset v Run (rovnaká per-run poistka ako citationRepairUsed vyššie).
	// Branching (canRepair) žije v closure_repair.go — loop site sa len pýta.
	closureState ClosureRepairState
	// closureMax —: efektívny cap didaktických kôl z env
	// GNOT_CLOSURE_REPAIR_MAX (applyEnvLimits; unset = defaultClosureRepairMax).
	closureMax int
	// closureRec —: closing checklist metrika (nil → nemeria sa).
	closureRec ClosureRepairRecorder
}

// NewAgentLoop — zloží AgentLoop z Config s nil-safe defaultmi.
func NewAgentLoop(cfg Config) *AgentLoop {
	l := &AgentLoop{
		llm:                  cfg.LLMClient,
		tools:                cfg.ToolRunner,
		rec:                  cfg.EvidenceRecorder,
		fetch:                cfg.EvidenceFetcher,
		sink:                 cfg.ReportSink,
		gate:                 cfg.ReportGate,
		log:                  cfg.Logger,
		now:                  cfg.Now,
		basePrompt:           cfg.BaseSystemPrompt,
		evidenceHint:         cfg.EvidenceHint,
		correctionMemory:     cfg.CorrectionMemory,
		mem:                  cfg.InvestigationMemory,
		memCtxFacts:          cfg.MemoryContextFacts,
		memCtxMaxBytes:       cfg.MemoryContextMaxBytes,
		unavailableToolsNote: cfg.UnavailableToolsNote,
		dataSourceContext:    cfg.DataSourceContext,
		guidanceNote:         cfg.GuidanceNote,
		problemSeed:          cfg.ProblemSeed,
		handledTools:         cfg.HandledTools,
		subAgentOnly:         subAgentOnlySet(cfg.SubAgentOnlyTools),
		maxLLMTokens:         cfg.MaxLLMTokens,
		lineTrunc:            cfg.LineTruncate,
		payloadAuditRec:      cfg.ToolResultAuditRecorder,
		tokenBudget:          cfg.TokenBudget,
		refetchTool:          cfg.RefetchToolName,
		turnCap:              cfg.TurnCap,
		keepRecent:           cfg.CompactKeepRecent,
		subPool:              newSubAgentLimiter(cfg.MaxSubAgents),
		chains:               cfg.ModelChains,
		fbRec:                cfg.FallbackRecorder,
		verdictRec:           cfg.VerifierVerdictRecorder,
		feedTruncRec:         cfg.VerifierFeedTruncatedRecorder,
		renderTruncRec:       cfg.EvidenceRenderTruncatedRecorder,
		tokenRec:             cfg.TokenUsageRecorder,
		soEnvRec:             cfg.SOEnvelopeDisabledRecorder,
		emptyRec:             cfg.ToolEmptyResultRecorder,
		llmEmptyRec:          cfg.LLMEmptyOutputRecorder,
		saveFailRec:          cfg.ReportSaveFailureRecorder,
		repairRec:            cfg.CitationRepairRecorder,
		closureRec:           cfg.ClosureRepairRecorder,
		subAgentRunRec:       cfg.SubAgentRunRecorder,
		protocolRec:          cfg.ProtocolParseRecorder,
		registry:             cfg.Tools,
	}
	// alloc: konkrétna *investigate.SlotAllocator spĺňa slotAllocator seam;
	// nil concrete pointer NEnarobí non-nil interface (injected fake v testoch).
	if cfg.Allocator != nil {
		l.alloc = cfg.Allocator
	}
	l.applyDefaults(cfg)
	return l
}

// applyDefaults — nil-safe defaulty + limit rezolúcia (TokenBudget prepíše
// TokenTotal, cmd override GNOT_BUDGET_TOKENS pre tento beh). Extrahované z
// NewAgentLoop (funlen).
func (l *AgentLoop) applyDefaults(cfg Config) {
	if l.now == nil {
		l.now = time.Now
	}
	if l.log == nil {
		l.log = nopLogger{}
	}
	if l.basePrompt == "" {
		l.basePrompt = BuildSystemPrompt()
	}
	if l.maxLLMTokens <= 0 {
		l.maxLLMTokens = defaultMaxTokens
	}
	// Env prepisy limitov (GNOT_MAX_LLM_TOKENS + GNOT_CLAIM_REPAIR_MAX) —
	// extrahované do applyEnvLimits (gocyclo rozklad).
	l.applyEnvLimits()
	if l.lineTrunc <= 0 {
		l.lineTrunc = DefaultLineTruncate
	}
	if l.tokenBudget <= 0 {
		l.tokenBudget = defaultTokenBudget
	}
	if l.refetchTool == "" {
		l.refetchTool = defaultRefetchTool
	}
	if l.turnCap <= 0 {
		l.turnCap = defaultLeadSteps
	}
	if l.keepRecent <= 0 {
		l.keepRecent = defaultKeepRecent
	}
	// review finding S3: per-turn pamäťový blok — defaulty len keď je
	// writer prítomný; záporné hodnoty injekciu vypnú (nil writer = off).
	l.memCtxFacts, l.memCtxMaxBytes = resolveMemoryContextLimits(
		l.mem != nil, l.memCtxFacts, l.memCtxMaxBytes)
	// limity: LimitsOverride (ak nenulové) inak default; TokenBudget prepíše
	// TokenTotal (cmd override GNOT_BUDGET_TOKENS pre tento beh).
	if cfg.LimitsOverride == (investigate.BudgetLimits{}) {
		l.limits = investigate.DefaultBudgetLimits()
	} else {
		l.limits = cfg.LimitsOverride
	}
	if cfg.TokenBudget > 0 {
		l.limits.TokenTotal = cfg.TokenBudget
	}
}

// applyEnvLimits — env prepisy limitov (gocyclo rozklad applyDefaults, issue
// #328): GNOT_MAX_LLM_TOKENS a GNOT_CLAIM_REPAIR_MAX. Oba fail-safe: nevalidná
// hodnota nikdy nepadá štart. Use-case 10-03 (owner decision) pre MAX_LLM_TOKENS:
// reasoning modely (glm-5.3[-flash]) čerpajú reasoning_content Z max_tokens
// budgetu — 8192 default zje dlhé uvažovanie skôr, než sa otvorí content
// (finish=length, content=0) → „truncated JSON output po eskaláciách" →
// llm_unavailable. Pre glm-5.3 + reasoning odporúčané 32768 (overené live
// 10-03: 8766 reasoning + content 6983 zn finish=stop; 8192 = finish=length
// content=0).
func (l *AgentLoop) applyEnvLimits() {
	if raw, ok := maxLLMTokensEnvLookup(EnvMaxLLMTokens); ok {
		if v := parseIntSafe(strings.TrimSpace(raw)); v > 0 {
			l.maxLLMTokens = v
		}
	}
	// Env prepis GNOT_CLAIM_REPAIR_MAX (wave note): UNSET = default
	// maxCitationRepairsPerClaim (1) = pôvodné správanie. Nevalidná hodnota
	// (garbage/prázdny/0/negatívny) → default + WARN (fail-safe, nikdy nepadá
	// štart — rovnaký vzor ako GNOT_MAX_LLM_TOKENS/GNOT_CITATION_THRESHOLD).
	l.maxClaimRepairs = maxCitationRepairsPerClaim
	if v, set := claimRepairMaxFromEnv(); set {
		if v > 0 {
			l.maxClaimRepairs = v
		} else {
			l.log.Warn("claim_repair_max_invalid", map[string]any{
				"default": maxCitationRepairsPerClaim,
			})
		}
	}
	// Issue #329: byte cap tool výsledku (GNOT_TOOL_RESULT_MAX_BYTES). UNSET =
	// 0 = žiadny cap = byte-identické pôvodné správanie; nevalidná hodnota →
	// 0 + WARN (fail-safe parser v tool_payload.go).
	l.toolResultMaxBytes = resolveToolResultMaxBytes(l.log)
	// Issue #334: closing checklist cap (GNOT_CLOSURE_REPAIR_MAX). WARN politika
	// (nevalidná hodnota → default + WARN, nikdy nepadá štart) žije vo
	// resolveClosureRepairMax — applyEnvLimits nemá vlastný výklad defaultu.
	l.closureMax = resolveClosureRepairMax(l.log)
}

// nopLogger — default pre nil Logger (log-only).
type nopLogger struct{}

func (nopLogger) Info(string, map[string]any) {
	// intentionally empty: spĺňa investigate.Logger pri nil loggeri — log-only beh
	// bez sinku; správy sa zámerne zahadzujú (sonar S1186, #89).
}

func (nopLogger) Warn(string, map[string]any) {
	// intentionally empty: warn úroveň tiež no-op (sonar S1186, #89).
}

func (nopLogger) Error(string, map[string]any) {
	// intentionally empty: error úroveň tiež no-op (sonar S1186, #89).
}

// Run — vykonaj jednu investigáciu (investigate.Executor).
//
// Návrat: investigate.ExecutionOutcome. Err == nil → úspech (manager
// investigating→verifying→reported→closed). Err != nil → doStall classify
// (budget_*/protocol_error/llm_unavailable/...). Report je uložený cez ReportSink
// vždy, keď je k dispozícii (úspech AJ syntetizovaný budget stall).
func (l *AgentLoop) Run(ctx context.Context, in investigate.ExecutionInput) investigate.ExecutionOutcome {
	start := l.now()
	// Per-run counters (K5): reset na začiatku behu, aby sa neprenášali
	// medzi opakovanými Run() toho istého agenta (agent je per-investigácia, ale
	// reset je lacná poistka proti znovupoužitiu).
	l.refetchAttempts = 0
	l.unknownToolAttempts = 0
	// review finding (#218 nález 5/AK-5): per-kind call counters — čerstvé každý beh
	// (rovnaká per-run poistka ako refetchAttempts vyššie).
	l.realToolCalls = 0
	l.skippedToolCalls = 0
	l.verifierCalls = 0
	l.agentCalls = 0
	// D3 loop guard: per-run streak mapy — čerstvé každý beh, aby
	// sa neprenášali medzi opakovanými Run() (rovnaká poistka ako refetchAttempts).
	l.toolErrCounts = make(map[string]int)
	l.toolErrLast = make(map[string]string)
	// requirement no-progress guard: per-run state prázdnych výsledkov —
	// čerstvý každý beh (rovnaká poistka ako toolErrCounts vyššie).
	l.toolEmptyStreak = make(map[string]int)
	l.toolEmptySame = make(map[string]int)
	l.toolEmptyNudgeSent = false
	// review finding: one-shot memory nudge — čerstvý každý beh (rovnaká
	// per-run poistka ako toolEmptyNudgeSent vyššie).
	l.memoryNudgeSent = false
	l.memoryNudgePending = ""
	l.memoryFactsSaved = 0
	// P-6 anti-echo: per-run per-tool identical-hash streak —
	// čerstvá mapa každý beh (rovnaká per-run poistka ako toolEmpty* vyššie).
	l.identicalHashByTool = make(map[string]identicalHashState)
	// review finding: per-run thrash state — čerstvý každý beh (rovnaká
	// per-run poistka ako identicalHashByTool vyššie); pending nudge text sa
	// nikdy neprenáša medzi behmi.
	l.toolThrash = make(map[string]*toolThrashState)
	l.toolEvidenceSeen = make(map[string]map[string]struct{})
	l.toolThrashNudgePending = ""
	// S-D: per-run repair caps — 1 pass/report + 1 repair/claim
	// (anti-loop; rovnaká per-run poistka ako toolErrCounts vyššie).
	l.citationRepairUsed = false
	l.statementRepairUsed = false
	l.claimRepairCounts = make(map[int]int)
	// closing checklist — per-run stav (rounds < closureMax = repair
	// povolený). Cap sa čítal v applyEnvLimits (env/default), tu sa len
	// inicializuje stav behu (rovnaká per-run poistka ako repair capy vyššie).
	l.closureState = newClosureRepairState(l.closureMax)
	// review finding S4: P3 doplnenie plných dát pri final_report — cap 1/beh
	// (rovnaká per-run poistka ako elimination repair capy vyššie).
	l.elimFullDataRepairs = 0
	guard := investigate.NewBudgetGuard(l.limits, l.now)
	guard.Begin(start)

	// Wall-clock deadline investigácie (F-303: hard 20 min). Tool call ctx je
	// viazaný touto deadline (min(ctx, wallDeadline)) — read-only ToolRunner
	// nikdy neprekročí investigation wall (requirement ponecháva per-call capy na
	// search/verify; lead per-call cap nemá). LLM client timeoutuje interne
	// (~4 min); wall je krytý tool ctx + per-turn kontrolami.
	wallDeadline := start.Add(l.limits.WallClock)
	toolCtx, cancelTool := context.WithDeadline(ctx, wallDeadline)
	defer cancelTool()

	out := l.runLoop(ctx, toolCtx, guard, in, []message{{role: roleUser, content: l.buildUserContext(in)}})
	// #154/RC-D: JEDINÝ stamping choke point — models + usage sa na outcome
	// prídu po každej return ceste Run (12 internalných konštrukčných miest
	// ExecutionOutcome o tom nevedia a ani nemusieť). platí AJ pre chybové
	// vetvy (budget_*/llm_unavailable): Err je nastavený SPOLU s čiastkovou
	// spotrebou, ktorou manager stampne stalled riadok (doStall perzistuje).
	// guard.BudgetUsed() je autoritatívny zdroj (rovnaký ako report.BudgetUsed
	// na loop.go:1761/1950); producerModel/verifierModel sú per-run stav
	// (verifierModel prázdny = verifikátor nebežal).
	used := guard.BudgetUsed()
	out.AgentModel = l.producerModel
	out.VerifierModel = l.verifierModel
	out.TokenCost = int64(used.Tokens)
	out.BudgetUsed = used
	return out
}

// runLoop — jadro vyšetrovacej slučky: per-turn LLM requesty (acquire+release
// slot, D-A1) + wall pre/post-checky (budget_wall dead-stop) + token accounting
// + parse/repair (V3) + dispatch akcií + turn-cap. Extrahované z Run (funlen).
func (l *AgentLoop) runLoop(ctx, toolCtx context.Context, guard *investigate.BudgetGuard, in investigate.ExecutionInput, msgs []message) investigate.ExecutionOutcome {
	var (
		findings      []string
		evidenceIDs   []string
		emergencySent bool
		turn          int
	)

	for {
		// Jeden lead turn (wall pre-check → LLM request → token account →
		// post-turn wall check → parse/repair → assistant append) je vyčlenený
		// do runLeadTurn: vracia parsed odpoveď + uložené msgs pointer (parse/
		// repair môže appendnúť repair správy). stopped=true = turn terminoval
		// beh (wall/token/parse/chat) → outcome sa vracia priamo. Extract z
		// runLoop (funlen), behavior-preserving.
		parsed, stopped, outcome := l.runLeadTurn(ctx, guard, in, &msgs, findings, evidenceIDs, turn)
		if stopped {
			return outcome
		}

		// Dispatch akcií; toolCtx = tool call boundený investigation wall.
		// Zdieľaný stav turnu putuje v jednej štruktúre (sonar S107).
		_, outcome, done := l.dispatchAction(toolCtx, leadTurnVars{
			guard: guard, in: in, parsed: parsed, msgs: &msgs,
			findings: &findings, evidenceIDs: &evidenceIDs, emergencySent: &emergencySent,
			turn: turn,
		})
		if done {
			return outcome
		}

		// Turn-cap bottom-check (netoolová nekonečná slučka → ErrLoopTurnCap;
		// lead tool_call slučku ukončí skôr cez guard AccountCall, g8).
		turn++
		// review finding: one-shot memory nudge — po dokončení turnu sa
		// vyhodnotí hranica (steps/evidence/fakty) a nudge sa pripraví pre
		// NAJBLIŽŠÍ request (runLeadTurn ho appendne do transient kópie).
		l.armMemoryNudge(turn, len(evidenceIDs))
		if turn > l.turnCap {
			return l.turnCapReport(ctx, in.InvestigationID, guard, findings, evidenceIDs, turn)
		}
	}
}

// withMemoryNudge — review finding: pripraví one-shot nudge do TRANSIENT
// kópie request messages (rovnaký vzor ako pamäťový blok v runLeadTurn); text
// sa po vložení vyčistí, takže sa objaví presne v JEDNOM requeste a *msgs
// ostáva nedotknutý. Extrahované z runLeadTurn (advisory funlen).
func (l *AgentLoop) withMemoryNudge(reqMsgs []ChatMessage) []ChatMessage {
	if l.memoryNudgePending == "" {
		return reqMsgs
	}
	reqMsgs = append(reqMsgs, ChatMessage{Role: roleUser, Content: l.memoryNudgePending})
	l.memoryNudgePending = ""
	return reqMsgs
}

// armMemoryNudge — review finding: one-shot nudge sa pripraví len keď je
// pamäť zapnutá, beh dokončil ≥ memoryNudgeStepThreshold krokov, nazbieral
// ≥ memoryNudgeMinEvidence dôkazov a nezapísal ani jeden fakt. Flag
// memoryNudgeSent zaručí najviac JEDEN nudge za beh; text spotrebuje
// runLeadTurn v transient kópii requestu.
func (l *AgentLoop) armMemoryNudge(steps, evidenceCount int) {
	if l.mem == nil || l.memoryNudgeSent || l.memoryFactsSaved > 0 {
		return
	}
	if steps < memoryNudgeStepThreshold || evidenceCount < memoryNudgeMinEvidence {
		return
	}
	l.memoryNudgeSent = true
	l.memoryNudgePending = memoryNudgeInstruction
}

// withThrashNudge — review finding: per-tool thrash nudge do TRANSIENT kópie
// request messages (rovnaký vzor ako withMemoryNudge vyššie): pending text sa po
// vložení vyčistí, takže sa objaví presne v JEDNOM requeste a perzistentná
// história správ (*msgs) ostáva nedotknutá.
func (l *AgentLoop) withThrashNudge(reqMsgs []ChatMessage) []ChatMessage {
	if l.toolThrashNudgePending == "" {
		return reqMsgs
	}
	reqMsgs = append(reqMsgs, ChatMessage{Role: roleUser, Content: l.toolThrashNudgePending})
	l.toolThrashNudgePending = ""
	return reqMsgs
}

// runLeadTurn — jeden turn lead slučky: (1) per-turn wall pre-check (F-303
// dead-stop so syntetizovaným reportom), (2) LLM request cez chatWithSlot s
// acquire+release slotom per request (D-A1), zaznamenanie
// producerModel (requirement S4), (3) account tokenov do spoločného poolu (token
// exhaust → syntéza reportu + terminálny outcome), (4) post-turn wall check,
// (5) parse + JEDEN repair (parseWithRepair, V3), (6) append assistant raw do
// msgs. Extrahované z runLoop (funlen), behavior-preserving.
//
// Návrat (parsed, stopped, outcome): stopped=true znamená, že turn terminoval
// beh slučky — volajúci vráti outcome. inak parsed = platná odpoveď na dispatch.
func (l *AgentLoop) runLeadTurn(ctx context.Context, guard *investigate.BudgetGuard, in investigate.ExecutionInput, msgs *[]message, findings, evidenceIDs []string, turn int) (*ModelResponse, bool, investigate.ExecutionOutcome) {
	// (1) Per-turn wall pre-check: tool call boundený wall deadline sa
	// vráti po vypršaní wall; deteguj tu pred ďalším LLM requestom →
	// dead-stop so syntetizovaným never-empty reportom (F-303). Tokens/calls
	// dead-stop skôr vo svojom accounting bode, tu reagujeme len na wall.
	if out, stopped := l.wallDeadStopIf(guard, ctx, in.InvestigationID, findings, evidenceIDs); stopped {
		return nil, true, out
	}

	// LLM request: acquire+release slot PER REQUEST (D-A1).
	// Semafor obmedzuje súbežné LLM requesty, NIE paralelné investigácie
	// (E2:880, F-305): tool execution / evidence write /
	// report syntéza slot NEdržia.
	//
	// review finding S3 (P2/AK-2): per-turn pamäťový blok ide do TRANSIENT
	// kópie request messages — toChatMessages vyrába čerstvý slice s cap == len,
	// takže append nemôže zdieľať backing array s transkriptom (*msgs sa nikdy
	// nemení). Prázdna pamäť / nil writer / read error → žiadny blok → request
	// byte-identický s behom bez pamäte. Repair resend (parseWithRepair) a
	// wall/token syntéza blok nenesú — dokumentovaná simplifikácia (spec #254).
	reqMsgs := toChatMessages(*msgs)
	if block := l.memoryContextBlock(ctx, in.InvestigationID); block != "" {
		reqMsgs = append(reqMsgs, ChatMessage{Role: roleUser, Content: block})
	}
	reqMsgs = l.withMemoryNudge(reqMsgs)
	// review finding: per-tool thrash nudge — rovnaký tranzientný mechanizmus
	// ako memory nudge vyššie: text sa spotrebuje raz a *msgs sa nemení.
	reqMsgs = l.withThrashNudge(reqMsgs)
	resp, usedModel, cerr := l.chatWithSlot(ctx, in, LLMRequest{
		System:    l.basePrompt,
		Messages:  reqMsgs,
		MaxTokens: l.maxLLMTokens,
		Role:      string(modelconfig.RoleLead), // review finding AK-3: bounded role label
	}, l.chainFor(modelconfig.RoleLead))
	if usedModel != "" {
		l.producerModel = usedModel // producent reportu (requirement S4 quorum)
	}
	if cerr != nil {
		return nil, true, investigate.ExecutionOutcome{Err: chatErr(cerr)}
	}

	// Account tokens (in+out) do spoločného poolu (S-6a) +
	// terminálna token-denial cesta — vyčlenené do accountLeadTurnTokens
	// (review finding, behavior-preserving).
	if out, stopped := l.accountLeadTurnTokens(ctx, guard, in, findings, evidenceIDs, resp); stopped {
		return nil, true, out
	}

	// (2) Post-turn wall check: wall vypršal mid-turn (tool bound ctx).
	if out, stopped := l.wallDeadStopIf(guard, ctx, in.InvestigationID, findings, evidenceIDs); stopped {
		return nil, true, out
	}

	// Parse + ONE repair (repair resend je tiež LLM request → vlastný slot
	// acquisition + account tokens, V3). requirement AK2: type-error (validný JSON s
	// nezhodou typu, e.g. timeline ako objekt — NIE truncation) rieši až
	// parseWithRepair enrichmentom repair inštrukcie; requirement AK1 truncation je
	// vyriešený skôr (completeWithEscalation re-try s +2048 tok), takže sem sa
	// odrezaný output dostane len po vyčerpaní eskalation budgetu.
	parsed, raw, perr := l.parseWithRepair(ctx, in, guard, msgs, resp.Content, l.chainFor(modelconfig.RoleLead), usedModel)
	if perr != nil {
		// W2 (#79) ZÁBER: terminálny error lead behu (chat/parse ešte
		// neklasifikovaný) — log s err textom + turn pred návratom outage.
		l.log.Warn("lead_run_failed", map[string]any{
			"investigation_id": in.InvestigationID, "err": perr.Error(), "turn": turn,
		})
		return nil, true, investigate.ExecutionOutcome{Err: perr} // protocol error → g3
	}
	*msgs = append(*msgs, message{role: roleAssistant, content: raw})
	return parsed, false, investigate.ExecutionOutcome{}
}

// accountLeadTurnTokens — review finding: account tokenov (in+out) turnu do
// spoločného poolu + terminálna token-denial cesta. Normálna trieda stopne na
// TokenTotal−rezerva (S-6a) — rezerva zostáva pre citation repair
// turn; ak rejection spôsobila práve rezerva (pred rezervou by turn prešiel),
// loguje sa distinktívna auditná línia. Zamietnutá odpoveď je už naúčtovaná
// poskytovateľom → audit línia nesie overshoot (pool ju neobsahuje), report sa
// syntetizuje a uloží. Extrahované z runLeadTurn (advisory funlen),
// behavior-preserving: rovnaké poradie volaní, audit log kľúče aj outcome.
func (l *AgentLoop) accountLeadTurnTokens(ctx context.Context, guard *investigate.BudgetGuard, in investigate.ExecutionInput, findings, evidenceIDs []string, resp LLMResponse) (investigate.ExecutionOutcome, bool) {
	terr := guard.AccountTokens(resp.TokensIn + resp.TokensOut)
	if terr == nil {
		return investigate.ExecutionOutcome{}, false
	}
	used := guard.BudgetUsed()
	turnTokens := resp.TokensIn + resp.TokensOut
	if guard.RepairReserve() > 0 && used.Tokens+turnTokens <= l.limits.TokenTotal {
		l.log.Info("budget_reserve_hold", map[string]any{
			"investigation_id": in.InvestigationID,
			"tokens_used":      used.Tokens,
			"turn_tokens":      turnTokens,
			"normal_limit":     guard.NormalTokenLimit(),
			"token_total":      l.limits.TokenTotal,
			"repair_reserve":   guard.RepairReserve(),
		})
	}
	l.log.Info("budget_token_rejected", map[string]any{
		"investigation_id":   in.InvestigationID,
		"turn_tokens":        turnTokens,
		"tokens_used":        used.Tokens,
		"token_total":        l.limits.TokenTotal,
		"tokens_rejected":    used.TokensRejected,
		"responses_rejected": used.ResponsesRejected,
	})
	report := l.synthesizeReport(guard, findings, evidenceIDs, l.sharedBudgetReason(guard, terr), terr)
	l.saveReport(ctx, in.InvestigationID, report)
	return investigate.ExecutionOutcome{Err: terr}, true
}

// wallDeadStopIf — uniformný budget dead-stop pre wall-clock (F-303 hard 20
// min). Wall nemá vlastný accounting bod (na rozdiel od tokens cez AccountTokens
// a calls cez AccountCall), preto ho stráži táto per-turn kontrola: ak guard
// hlási budget_wall, syntetizuj never-empty report z akumulovanej evidencie,
// ulož cez ReportSink a vráť outcome s typed ErrBudgetWall (budget_used.
// wall_clock_s populované). Pre budget_tokens/budget_calls vracia (zero, false)
// — tie dead-stopujú skôr vo svojom accounting bode (presné chyby + report).
func (l *AgentLoop) wallDeadStopIf(guard *investigate.BudgetGuard, ctx context.Context, investigationID string, findings, evidenceIDs []string) (investigate.ExecutionOutcome, bool) {
	reason, err := guard.Exhausted()
	if err == nil || reason != investigate.StallReasonBudgetWall {
		return investigate.ExecutionOutcome{}, false
	}
	used := guard.BudgetUsed()
	report := l.synthesizeReport(guard, findings, evidenceIDs,
		fmt.Sprintf("wall-clock budget exhausted (%ds/%ds)", used.WallClockS, int64(l.limits.WallClock.Seconds())),
		investigate.ErrBudgetWall)
	l.saveReport(ctx, investigationID, report)
	return investigate.ExecutionOutcome{Err: investigate.ErrBudgetWall}, true
}

// chatWithSlot — jedna LLM požiadavka (jeden turn slučky VRÁTANE repair resendu
// v parseWithRepair) získa a hneď uvoľní concurrency slot. Semafor obmedzuje
// súbežné LLM requesty, NIE paralelné investigácie (D-A1, E2:880
// F-305): slot sa drží len počas Complete (acquire → Complete → release v
// per-request scope). Viac turnov = viac krátkych acquisitions (FIFO priorita
// per request). Release cez defer v per-request scope → panic-safe (slot
// neunikne ani pri chybe Complete). Priorita = NormalizePriority(in.Priority)
// per request. Chyba acquire (ErrSlotWaitTimeout / ctx) sa vracia volajúcemu.
// chainFor — model reťaz pre rolu (prázdna rola/nezkonfigurovaná → nil →
// single-model Complete, behavior-preserving).
func (l *AgentLoop) chainFor(r modelconfig.Role) []string {
	if l.chains == nil {
		return nil
	}
	return l.chains[r]
}

// onFallback — onSwitch closure pre CompleteWithFallback: forward na
// FallbackRecorder (S2b: fallback_used). nil recorder → nil closure (len
// interný c.log.Warn v CompleteWithFallback). review finding (#218 nález 4/AK-4)
// closure nesie agent_role volajúcej roly (req.Role) — perzistentný záznam
// investigation.fallback_used potrebuje rolu, nielen from/to/reason.
func (l *AgentLoop) onFallback(ctx context.Context, role string) func(string, string, string) {
	if l.fbRec == nil {
		return nil
	}
	rec := l.fbRec
	return func(from, to, reason string) {
		rec.RecordFallback(ctx, role, from, to, reason)
	}
}

// QuorumDegraded — true keď producent reportu (lead) a verifikátor (verify
// sub-agent) bežali na tom istom modeli (kvórum kolízia, §2.3b
// verifikátor musí byť na inom modeli než producent). Obe strany musia byť
// neprázdne (inak žiadna detekcia — čistý quorum). Metadata hook pre requirement.
func (l *AgentLoop) QuorumDegraded() bool {
	return l.producerModel != "" && l.verifierModel != "" && l.producerModel == l.verifierModel
}

// chatWithSlot — jedna LLM požiadavka získa a hneď uvoľní concurrency slot
// (D-A1). Ak je pre rolu nakonfigurovaný model reťazec, prejde ho cez
// CompleteWithFallback (requirement: timeout/garbage/HTTP → ďalší model); inak
// single-model cesta s PARITNOU eskaláciou (S2, AK-85-2): klient
// schopný eskalovať (LiteLLMClient → escalatingCompleter) ide priamo cez
// CompleteWithEscalation, klienti bez schopnosti (fakeLLM/m3 stuby) padajú na
// bare Complete.
//
// Návrat (resp, usedModel, err): usedModel = model ktorý požiadavku vyriešil
// (single Complete → c.model; reťaz → úspešný člen). caller zaznamená producer/
// verifier model pre quorum kolíznu detekciu (requirement S4).
func (l *AgentLoop) chatWithSlot(ctx context.Context, in investigate.ExecutionInput, req LLMRequest, chain []string) (resp LLMResponse, usedModel string, err error) {
	// requirement #53 (D4): tokenová spotreba modelu → gen_ai counter (one-way seam
	// nil = no-op). Záznam až po úspešnom LLM volaní (err == nil) s identifi-
	// kovaným modelom; reasoning tokeny už sú vo resp.TokensOut (llm_client.go:
	// 138). Jediný choke point všetkých LLM volaní (lead/sub-agent/repair/
	// verifier) → presne jeden záznam na call, nezávisle od počtu konzumentov.
	defer func() { l.recordTokenUsage(ctx, usedModel, resp, err) }()
	// (NU-3, S1) Seed per investigácia: odvoď z InvestigationID keď
	// caller žiadny nenastavil. Trigger ID je fixné počas celej investigácie
	// (vrátane retried behov), takže requesty lead + sub-agent + repair +
	// verifier nesú rovnaký seed → replikovateľný beh (determinizmus wire).
	// Konkurencia: vlastná lokálna kópia req (žiadny zdieľaný stav).
	if req.Seed == nil {
		seed := DeriveSeed(in.InvestigationID)
		req.Seed = &seed
	}
	// requirement AK-3b: metrický seam potlačenia obálky ide S REQUESTom (rovnaká
	// per-request kópia ako Seed) — rozhodnutie attach/suppress per model robí
	// klient na choke pointe (escalateWithConfig), kam sa per-run recorder
	// inak nedostane (agentloop→client je jednosmerný cez interface). nil →
	// no-op.
	req.soEnvRec = l.soEnvRec
	// review finding (AK-3): rovnaký transport pre empty-output seam — klient
	// klasifikuje empty-stop hlboko pod loopom, recorder musí cestovať s requestom.
	req.llmEmptyRec = l.llmEmptyRec
	release, aerr := l.acquireSlot(ctx, in)
	if aerr != nil {
		return LLMResponse{}, "", aerr
	}
	defer release()
	if len(chain) == 0 {
		if ec, ok := l.llm.(escalatingCompleter); ok {
			usedModel = ec.EscalatingModel(req)
			resp, err = ec.CompleteWithEscalation(ctx, usedModel, req)
			return resp, usedModel, err
		}
		resp, err = l.llm.Complete(ctx, req)
		usedModel = l.llmModel(req)
		return resp, usedModel, err
	}
	var used string
	resp, used, err = l.llm.CompleteWithFallback(ctx, chain, req, l.onFallback(ctx, req.Role))
	usedModel = used
	return resp, usedModel, err
}

// recordTokenUsage — D4: úspešný LLM call → gen_ai counter (dva bounded labely:
// model + token_type ∈ {input,output}). nil seam (requirement #53 nekonfigurovaný)
// alebo neúspešný LLM call (err != nil: transport/garbage/escalation-exhaustion,
// kde sa spotreba nedá spoľahlivo priradiť) = no-op; LLM volanie aj budget
// accounting (guard.AccountTokens) ostávajú byte-identické (nil-seam kultúra,
// rovnaká guard ako recordVerifierVerdict).
func (l *AgentLoop) recordTokenUsage(ctx context.Context, model string, resp LLMResponse, err error) {
	if l.tokenRec == nil || err != nil {
		return
	}
	l.tokenRec.RecordTokens(ctx, model, int64(resp.TokensIn), int64(resp.TokensOut))
}

// DeriveSeed — deterministický sampling seed z InvestigationID (S1
// NU-3: žiadna DB schéma sa nemení, seed sa odvodzuje). FNV-1a 64 → modulo
// (2^31-1) + 1, takže výsledok je VŽDY kladný int64 v [1, 2^31-1] (vhodný pre
// LiteLLM/OpenAI `seed`; rovnaké ID → rovnaký seed, retried beh replikovateľný).
// Exportované (testy overujú determinizmus + rozsah bez nutnosti spustiť loop).
func DeriveSeed(investigationID string) int64 {
	const maxSeed = int64(1)<<31 - 1 // 2^31-1
	h := fnv.New64a()
	_, _ = h.Write([]byte(investigationID))
	return int64(h.Sum64()%uint64(maxSeed)) + 1
}

// llmModel — model single-Complete cesty (bez reťaze): req.Model ak nastavený,
// inak "" (konkrétny model klienta nie je cez LLMClient rozhranie dostupný;
// quorum tracking vyžaduje obe strany neprázdne, takže "" = žiadna kolízna
// detekcia, bezpečný default).
func (l *AgentLoop) llmModel(req LLMRequest) string { return strings.TrimSpace(req.Model) }

// chatErr — klasifikuj chybu z chatWithSlot: slot-wait chyby (typed
// *investigate.ErrSlotWaitTimeout / ctx Canceled|DeadlineExceeded) propagujú
// raw, aby ich StallClassifier (requirement) rozoznal cez errors.As; ostatné je LLM
// transportná chyba (wrapLLM → llm_unavailable).
func chatErr(cerr error) error {
	if isSlotError(cerr) {
		return cerr
	}
	return wrapLLM(cerr)
}

// isSlotError — true pre slot-wait chyby (per-request Acquire zlyhal): typed
// ErrSlotWaitTimeout (P1 čakací strop) alebo čakateľove ctx zrušenie.
func isSlotError(err error) bool {
	if err == nil {
		return false
	}
	var swt *investigate.ErrSlotWaitTimeout
	if errors.As(err, &swt) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// leadTurnVars — zdieľaný stav jedného lead turnu, ktorý si dispatchAction
// a jeho tool_call vetvy (handleToolCall → handleCallAgent) podávajú ako jeden
// celok. findings/evidenceIDs/msgs sú shared state (pointre do runLoop
// akumulátorov), emergencySent je flag jednorazového emergency upozornenia;
// guard + in nesú investigation budget a identitu behu. Zoskupenie je čisto
// signatúrová konsolidácia (sonar S107: >7 parametrov), správanie identické —
// polia sa čítajú a zapisujú na tých istých miestach ako pôvodné parametre.
type leadTurnVars struct {
	guard         *investigate.BudgetGuard
	in            investigate.ExecutionInput
	parsed        *ModelResponse
	msgs          *[]message
	findings      *[]string
	evidenceIDs   *[]string
	emergencySent *bool
	// turn — poradie lead turnu v behu (runLoop counter, 0-based). Nesené kvôli
	// memory_write pečiatke riadku investigation_memory (review finding).
	turn int
}

// dispatchAction — vykoná akciu z parsnutej odpovede (plan/finding/tool_call/
// final_report). Vracia (report, outcome, done): done=true keď akcia terminuje
// beh — tool_call budget/step-exhaust (outcome.Err=terr) alebo final_report
// (outcome.Err=nil, report uložený). Zdieľaný stav turnu (guard, vstup, parsed
// odpoveď, akumulátory, emergency flag) putuje v jednej štruktúre leadTurnVars
// (sonar S107). Extrahované z Run (funlen).
func (l *AgentLoop) dispatchAction(ctx context.Context, t leadTurnVars) (FinalReport, investigate.ExecutionOutcome, bool) {
	switch t.parsed.Action {
	case ActionPlan:
		return FinalReport{}, investigate.ExecutionOutcome{}, false
	case ActionFinding:
		*t.findings = append(*t.findings, t.parsed.Finding)
		l.maybeEmergency(t.guard, t.msgs, t.emergencySent)
		return FinalReport{}, investigate.ExecutionOutcome{}, false
	case ActionToolCall:
		report, terr, done := l.handleToolCall(ctx, t)
		if done {
			l.saveReport(ctx, t.in.InvestigationID, report)
			return report, investigate.ExecutionOutcome{Err: terr}, true
		}
		return FinalReport{}, investigate.ExecutionOutcome{}, false
	case ActionFinalReport:
		// review finding S4 P3 (AK-4): eliminácia, ktorá cituje dôkaz nikdy
		// nevidený v plnej uloženej forme, dostane JEDNU opravnú inštrukciu do
		// transkriptu a slučka pokračuje (model môže reálne refetch_evidence
		// alebo elimináciu upraviť). Cap 1/beh; druhý final_report je prijatý
		// bez podmienok — verdikt sa nemení. Nil writer → žiadny dotaz ani
		// správa (requesty bajtovo identické ako pred S4).
		if l.eliminationFullDataCheck(ctx, t) {
			return FinalReport{}, investigate.ExecutionOutcome{}, false
		}
		// closing checklist — hypotéza so statusom mimo
		// {ACTIVE, PROVEN, ELIMINATED} sa počíta medzi effective survivors, takže
		// poctivo dokázaný záver sa downgraduje. Namiesto akceptácie dostane
		// model JEDEN didaktický repair turn (mená + RAW statusy + legálne
		// pohyby) a slučka pokračuje; po vyčerpaní GNOT_CLOSURE_REPAIR_MAX
		// (default 3) je report prijatý tak ako je — poctivý downgrade, žiadna
		// gumička. Branching (rounds/cap/record) žije v closure_repair.go.
		if l.closureRepairCheck(ctx, t) {
			return FinalReport{}, investigate.ExecutionOutcome{}, false
		}
		report := l.assembleFinalReport(t.guard, t.parsed, *t.evidenceIDs, t.in.InvestigationID)
		// S-F (AK-3 fail-fast): citation gate nad DRAFT claimami PRED
		// quorum verifierom. Gate-FAIL → verifier sa PRESKOČÍ (quorum nespáli
		// tokeny na report, ktorý gate aj tak zamietne), report sa uloží s FAIL
		// verdiktmi (audit trail). Gate-PASS → verifier ako doteraz (requirement
		// assemble → verifier-adjust → save). Port nil → gate beží až v
		// ReportSink.Save (behavior-preserving staré poradie).
		draft := report
		report, gatePassed, hints, statementHint := l.gateDraftReport(ctx, t.in.InvestigationID, report)
		// S-D (step 3): near-miss re-quote repair pass patrí SEM —
		// medzi gate FAIL a rozhodnutie o verifierovi (repair → re-gate cez ten
		// istý port → až potom verifier/skip; cap 1 repair pass/report).
		// Repair sa aplikuje na PÔVODNÝ draft (gate ho už downgradoval —
		// odstránené claims by sa inak nedali re-quotovať).
		// review finding (S4): statement hint ide do toho istého turnu —
		// report-level D13 demotion tak dostane repair cestu (budgety oddelené).
		report, gatePassed = l.runCitationRepairPass(ctx, citationRepairVars{
			in: t.in, guard: t.guard, msgs: t.msgs, draft: draft, gated: report, hints: hints,
			statementHint: statementHint,
		}, gatePassed)
		if gatePassed {
			l.runQuorumVerifier(ctx, t.in, t.guard, &report)
		}
		// review finding (#218 nález 5/AK-5): kvórum verifier spotrebuje budget slot AŽ
		// po assembleFinalReport — bez re-sync by report tvrdil budget bez
		// verifier triedy (kniha by hlásila rezíduum, ktoré nie je chyba).
		// Guard je autoritatívny zdroj; counters sa kopírujú tým istým
		// helperom ako v assemble/synthesize.
		report.BudgetUsed = t.guard.BudgetUsed()
		report.BudgetCallsUsed = report.BudgetUsed.ToolCalls
		l.exportRunCounters(&report)
		l.saveReport(ctx, t.in.InvestigationID, report)
		return report, investigate.ExecutionOutcome{Err: nil}, true
	}
	return FinalReport{}, investigate.ExecutionOutcome{}, false
}

// turnCapReport — syntetizuj report + ulož po prekročení hard stropu krokov
// (netoolová nekonečná slučka) a vráť ErrLoopTurnCap. Extrahované z Run (funlen).
// W2 (#79) ZÁBER: terminal error lead behu → WARN (err text + turn), aby bol
// tichý protocol_error (StallReasoner sentinel) vidno v job logu aj keď m3
// slogger filtruje Info. Klasifikácia stall dôvodu patrí zdieľanému
// synthesizeReport helperu (review finding D2), tu sa err len odovzdá.
func (l *AgentLoop) turnCapReport(ctx context.Context, investigationID string, guard *investigate.BudgetGuard, findings, evidenceIDs []string, turn int) investigate.ExecutionOutcome {
	report := l.synthesizeReport(guard, findings, evidenceIDs,
		"loop turn cap exhausted ("+itoa(turn)+" steps) without final_report", ErrLoopTurnCap)
	l.saveReport(ctx, investigationID, report)
	l.log.Warn("lead_run_failed", map[string]any{
		"investigation_id": investigationID, "err": ErrLoopTurnCap.Error(), "turn": turn,
	})
	return investigate.ExecutionOutcome{Err: ErrLoopTurnCap}
}

// handleToolCall — vykoná tool_call: guard AccountCall (shared budget + per-
// agent step), dispatch nástroja (alebo refetch), evidence record (verbatim,
// pred truncation), truncation result, compact old results, emergency check.
//
// Vracia (report, err, done): done=true keď AccountCall vyčerpal budget
// (graceful budget-calls/step exhaust) → caller uloží report + vráti chybu.
// report je syntetizovaný (nikdy-prázdny); err je typovaný budget/step error.
// Zdieľaný stav turnu putuje v leadTurnVars (sonar S107).
func (l *AgentLoop) handleToolCall(ctx context.Context, t leadTurnVars) (FinalReport, error, bool) {
	kind := investigate.CallTool
	if t.parsed.Tool == l.refetchTool {
		kind = investigate.Refetch
	}

	// call_agent: lead spawnuje sub-agenta (requirement). Ošetrené skôr
	// než bežný tool_call — sub-agent je RESTRICTED loop (whitelist + per-call
	// capy + max 3 concurrent), nie bežný read-only tool leada.
	if strings.TrimSpace(t.parsed.Tool) == CallAgentToolName {
		return l.handleCallAgent(ctx, t)
	}

	if aerr := t.guard.AccountCall(investigate.LeadAgent, kind); aerr != nil {
		// shared budget-calls (ErrBudgetCalls) alebo per-agent step
		// (ErrAgentStepLimit) exhaust → graceful syntéza reportu.
		reason := toolCallBudgetReason(t.guard.BudgetUsed().ToolCalls, l.limits.ToolCallTotal)
		if _, isStep := aerr.(*investigate.ErrAgentStepLimit); isStep {
			reason = "lead agent step limit exhausted (" + itoa(l.turnCap) + " steps)"
		}
		report := l.synthesizeReport(t.guard, *t.findings, *t.evidenceIDs, reason, aerr)
		return report, aerr, true
	}

	l.dispatchToolCall(ctx, t)
	l.maybeEmergency(t.guard, t.msgs, t.emergencySent)
	return FinalReport{}, nil, false
}

// toolErrGuardThreshold — D3 loop guard hranica: 3 po sebe idúce tool_error
// toho istého nástroja (per-run streak) → ďalšie volania sa skipnú (ToolRunner
// aj circuit breaker nezaťažené; failed call nie je evidence, loop.go:804).
// Zámerne menšie než breaker threshold (5) — guard je lacnejšia poistka proti
// modelovej tool-loop-e (budget-slot burn), koexistuje s breakerom.
const toolErrGuardThreshold = 3

// toolErrSkipCap — max dĺžka "last error" textu v D3 skip správe. Chybové hlášky
// bývajú dlhé (registry/timeout detaily); cap drží skip správu kompaktnú (model
// budget) pri zachovaní dostatočného diagnostického kontextu.
const toolErrSkipCap = 300

// toolCallSkipped — D3 guard rozhodnutie: skipnúť volanie nástroja, ak jeho
// streak po sebe idúcich chýb v tomto behu dosiahol hranicu. Volané NAMIESTO
// runTool — tým sa garantuje, že skipované volania NEvykonajú ToolRunner.Run,
// NEreportnú breaker a NEvytvoria evidence record (failed calls nie sú evidence).
func (l *AgentLoop) toolCallSkipped(tool string) bool {
	if l.toolErrCounts == nil {
		return false
	}
	return l.toolErrCounts[tool] >= toolErrGuardThreshold
}

// truncateBytes — oreže s na `max` BAJTOV na rune hranici (rune-safe: nekrojí
// multibajtový znak; zanechá korektný UTF-8 prefix). Kratší vstup alebo max<=0
// vracia nezmenený. Na rozdiel od truncateChars (quorum.go: orez podľa POČTU rune
// + "…[excerpt truncated]" marker) drží BAJTOVÝ limit a NEmá marker — marker by
// prekročil bajtový strop; použité v toolSkipMessage na ≤toolErrSkipCap contract.
// House-style zrkadlo ingest.obsTruncateLine (bez markera, lebo "last:" už kontext
// chyby signalizuje).
func truncateBytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// toolSkipMessage — zostaví skip správu v tool_error konvencii (D3): oznamuje
// modelu skip po 3 po sebe idúcich chybách s poslednou chybou (rune-safe orezanou
// na ≤toolErrSkipCap bajtov). Presný tvar je testovaný (tool_error prefix + streak
// + last).
func (l *AgentLoop) toolSkipMessage(tool string) string {
	last := ""
	if l.toolErrLast != nil {
		last = l.toolErrLast[tool]
	}
	last = truncateBytes(last, toolErrSkipCap)
	return fmt.Sprintf("%s skipped after %d consecutive failures; last: %s",
		tool, toolErrGuardThreshold, last)
}

// recordToolErr — D3: započítaj po sebe idúce zlyhanie nástroja (streak +1) a
// ulož poslednú chybu. Volané IBA po skutočnom runTool so chybou (nie pri skipu),
// čím skip path NEnarobí ďalší záznam (message ostáva stabilná). lazy nil-init
// pre priame runTool call mimo Run (testy).
func (l *AgentLoop) recordToolErr(tool, errText string) {
	if l.toolErrCounts == nil {
		l.toolErrCounts = make(map[string]int)
	}
	if l.toolErrLast == nil {
		l.toolErrLast = make(map[string]string)
	}
	l.toolErrCounts[tool]++
	l.toolErrLast[tool] = errText
}

// resetToolErr — D3 streak semantika: úspešný run nástroja resetne jeho počítadlo
// po sebe idúcich chýb (nie cumulativa). Ďalšia chyba začína streak od nuly —
// overené v TestToolErrGuard_StreakReset.
func (l *AgentLoop) resetToolErr(tool string) {
	if l.toolErrCounts == nil {
		return
	}
	delete(l.toolErrCounts, tool)
	delete(l.toolErrLast, tool)
}

// toolEmptyGuardThreshold — requirement no-progress guard hranica: 3 po
// sebe idúce PRÁZDNE výsledky toho istého nástroja → one-shot nudge; 3
// identické prázdne výsledky (tool+query, per-run) → dedupe skip. Protipól D3
// (toolErrGuardThreshold) — D3 počíta chyby, tento guard prázdne úspechy;
// nezávislé počítadlá, hranice sa náhodou rovnajú (3).
const toolEmptyGuardThreshold = 3

// identicalHashStreakThreshold — P-6 anti-echo hranica: koľkokrát
// po sebe smie ten istý result_hash (HashEvidence) nasledovať V RÁMCI JEDNÉHO
// NÁSTROJA, kým lead dostane nudge "identické výsledky nie sú nezávislé
// potvrdenie". Zámerne ODVODENÁ od toolEmptyGuardThreshold — rovnaká hodnota (3)
// a rovnaká myšlienka "tretí rovnaký výsledok = stagnácia", len meraná na obsahu
// (hash), nie na prázdnote; odvodenie drží obe hranice v kroku bez tichého
// rozejdenia.
const identicalHashStreakThreshold = toolEmptyGuardThreshold

// identicalHashState — P-6 anti-echo stav JEDNÉHO nástroja
// lastHash = hash posledného neprázdneho výsledku nástroja, streak = počet
// zhodných hashov po sebe (reset pri odlišnom obsahu TOHTO nástroja),
// nudgeSent = one-shot flag anti-echo nudge pre tento nástroj. Hodnotový typ
// v mape (čítať → upraviť → zapísať) — žiadne zdieľané pointery.
type identicalHashState struct {
	lastHash  string
	streak    int
	nudgeSent bool
}

// isEmptyToolResult — requirement klasifikácia prázdneho výsledku
// prázdny (whitespace-only) reťazec ALEBO JSON envelope s empty:true (citable
// empty form post-requirement, napr. loki "0 entries"). Nevalidný JSON alebo
// empty:false → false. Klasifikuje sa raw result z runTool (pred truncateLines
// message-kópiou).
func isEmptyToolResult(result string) bool {
	if strings.TrimSpace(result) == "" {
		return true
	}
	var env struct {
		Empty bool `json:"empty"`
	}
	if err := json.Unmarshal([]byte(result), &env); err != nil {
		return false
	}
	return env.Empty
}

// toolEmptyKeyIgnoredArgs — overené time-range kľúče, ktoré sa do dedupe kľúča
// NEzapočítavajú (review finding, AK-4). Zdroj: handler args reálnych
// nástrojov — parseObsQueryArgs (cmd/gnothective/investigate_adapters.go)
// číta pre loki_query/prom_query presne "from"/"to" (RFC3339 alebo relatívne
// trvanie); catalog (internal/core/tools/catalog.go) deklaruje rovnaké dva
// kľúče a žiadny iný registrovaný nástroj time-range argument nemá
// (start/end/since/until sa v handleroch nevyskytujú). Overené grepom, nie
// odhadom.
var toolEmptyKeyIgnoredArgs = [...]string{"from", "to"}

// queryStringOf — query/q string vetva args (zdieľaná queryOf a selectorKey;
// jediný zdroj pravdy pre poradie priorít, sonar S1192).
func queryStringOf(args map[string]any) (string, bool) {
	for _, k := range []string{"query", "q"} {
		if v, ok := args[k]; ok {
			if s, ok := v.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

// selectorKey — normalizovaný kľúč selektora pre dedupe prázdnych výsledkov
// (review finding, AK-4). query/q vetva je zhodná s queryOf: time-range pri
// nich kľúč NEMENÍ (selektor nesie sám query). JSON-fallback vetva stripuje
// overené time-range kľúče (toolEmptyKeyIgnoredArgs) z KÓPIE args — rovnaký
// selektor s iným oknom = ten istý kľúč, takže skip po 3 prázdnych platí pre
// celý selektor a nie len pre jedno okno. Volajúci args sa NIKDY nemutuje
// (kópia; evidence record aj ToolRunner vidia pôvodné argumenty).
func selectorKey(tool string, args map[string]any) string {
	if s, ok := queryStringOf(args); ok {
		return s
	}
	trimmed := args
	if len(args) > 0 {
		trimmed = make(map[string]any, len(args))
		for k, v := range args {
			trimmed[k] = v
		}
		for _, k := range toolEmptyKeyIgnoredArgs {
			delete(trimmed, k)
		}
	}
	b, err := json.Marshal(trimmed)
	if err != nil {
		return tool
	}
	return string(b)
}

// identicalEmptyKey — kľúč dedupe počítadla: tool + "|" +
// selectorKey(tool, args) — selektor normalizovaný na time-range
// AK-4); tools bez query arg padajú na JSON args bez overených time-range
// kľúčov (identický selektor = identický kľúč bez ohľadu na okno).
func identicalEmptyKey(tool string, args map[string]any) string {
	return tool + "|" + selectorKey(tool, args)
}

// identicalEmptySkipped — requirement dedupe rozhodnutie: skipnúť
// volanie, ak tá istá (tool, query) už vrátila prázdny výsledok
// ≥toolEmptyGuardThreshold-krát v tomto behu. Volané v dispatchToolCall PRED
// runTool (tvar D3 guardu): skip NEzaťaží ToolRunner, NEnageneruje evidence
// ani NEnarobí counter záznam (skip nie je nový výsledok).
func (l *AgentLoop) identicalEmptySkipped(tool string, args map[string]any) bool {
	if l.toolEmptySame == nil {
		return false
	}
	return l.toolEmptySame[identicalEmptyKey(tool, args)] >= toolEmptyGuardThreshold
}

// identicalEmptySkipMessage — requirement skip správa v tool_error
// konvencii (tvar toolSkipMessage): menuje nástroj + počet identických
// prázdnych výsledkov + ďalší krok; presný tvar je testovaný.
func (l *AgentLoop) identicalEmptySkipMessage(tool string) string {
	return fmt.Sprintf("%s query skipped after %d identical empty results; change strategy or emit final_report",
		tool, toolEmptyGuardThreshold)
}

// recordToolResultContent — requirement klasifikácia úspešného výsledku (issue
// #188): prázdny výsledok → +1 consecutive-empty streak nástroja a +1
// identické počítadlo (tool+selektor); pri dosiahnutí hranice streaku →
// one-shot nudge (roleUser správa, raz za beh; E7 tvar). Prázdny výsledok
// navyše emituje per-tool empty-rate metriku (review finding, AK-4) —
// menovateľ pre "ktorý nástroj žerie budget". Neprázdny výsledok resetuje
// streak nástroja (identické počítadlo NERESETUJE — dedupe platí celý beh,
// skipy nie sú nové výsledky). lazy nil-init pre priame volanie v testoch.
func (l *AgentLoop) recordToolResultContent(ctx context.Context, tool string, args map[string]any, result string, msgs *[]message) {
	if l.toolEmptyStreak == nil {
		l.toolEmptyStreak = make(map[string]int)
	}
	if l.toolEmptySame == nil {
		l.toolEmptySame = make(map[string]int)
	}
	// review finding: každý úspešný výsledok nástroja napája aj per-tool
	// thrash streak (nový evidencovaný výsledok → reset; prázdny alebo už
	// videný hash → +1, prípadný nudge/refusal).
	l.recordToolThrash(tool, result)
	if !isEmptyToolResult(result) {
		delete(l.toolEmptyStreak, tool)
		l.recordIdenticalResult(tool, result, msgs)
		return
	}
	l.toolEmptyStreak[tool]++
	l.toolEmptySame[identicalEmptyKey(tool, args)]++
	l.recordToolEmptyResult(ctx, tool)
	if l.toolEmptyStreak[tool] >= toolEmptyGuardThreshold && !l.toolEmptyNudgeSent {
		*msgs = append(*msgs, message{role: roleUser, content: noProgressInstruction(tool, l.toolEmptyStreak[tool])})
		l.toolEmptyNudgeSent = true
	}
}

// recordIdenticalResult — P-6 anti-echo: počíta per-run streak
// IDENTICKÝCH neprázdnych výsledkov PER NÁSTROJ cez HashEvidence (evidencia
// v DB nesie ten istý odtlačok — duplicity c2ea63ea 4×, 4c023a38 6×). Streak
// nástroja X sa resetuje LEN keď X vráti iný obsah; výsledky iných nástrojov ho
// neovplyvňujú (predtým globálny skalár miešal nástroje a cross-tool výsledok
// ho ticho resetoval). Pri dosiahnutí identicalHashStreakThreshold pošle RAZ ZA
// NÁSTROJ inštrukciu, že identické výsledky nie sú nezávislé potvrdenie
// (one-shot: nudgnutý nástroj sa viac nenudguje, iný nástroj má vlastný).
// Prázdne výsledky rieši requirement guard v recordToolResultContent (sem nevstupujú).
// lazy nil-init pre priame volanie v testoch.
func (l *AgentLoop) recordIdenticalResult(tool, result string, msgs *[]message) {
	if l.identicalHashByTool == nil {
		l.identicalHashByTool = make(map[string]identicalHashState)
	}
	st := l.identicalHashByTool[tool]
	h := HashEvidence([]byte(result))
	if h == st.lastHash {
		st.streak++
	} else {
		st.lastHash = h
		st.streak = 1
	}
	if st.streak >= identicalHashStreakThreshold && !st.nudgeSent {
		*msgs = append(*msgs, message{role: roleUser, content: identicalResultInstruction(tool, st.streak)})
		st.nudgeSent = true
	}
	l.identicalHashByTool[tool] = st
}

// toolThrashNudgeThreshold / toolThrashRefuseThreshold — review finding
// hranice per-tool thrash guardu: pri N dopytoch bez nového evidencovaného
// výsledku dostane lead one-shot nudge (tranzientný append, vzor review finding); pri R
// sa ďalšie volania toho istého nástroja odmietnu (tool_error pred runTool, slot
// spotrebovaný — review finding skip sémantika). Package vars (nie const), aby testy
// mohli hranice znížiť bez desiatok skriptovaných turnov (vzor
// memoryNudgeStepThreshold); produkčné defaulty 5/10 sa nemenia.
var (
	toolThrashNudgeThreshold  = 5
	toolThrashRefuseThreshold = 10
)

// toolEvidenceSeenCap — strop seen-setu hashov nových výsledkov na jeden nástroj
// a beh (review finding). Po naplnení sa sada NErozširuje — nový hash sa berie ako
// nevidený (fail-open: guard nikdy neblokuje nástroj len pre objem odlišných
// výsledkov).
const toolEvidenceSeenCap = 128

// toolThrashState — review finding stav thrash guardu JEDNÉHO nástroja: streak = počet
// volaní bez nového evidencovaného výsledku; nudged = one-shot flag nudge
// (sticky per beh — nový dôkaz ho NERESETUJE); refused = sticky prepínač
// odmietania ďalších volaní (tiež ho neresetuje — je to poistka proti
// zacykleniu, nie meranie aktuálneho streaku).
type toolThrashState struct {
	streak  int
	nudged  bool
	refused bool
}

// thrashState — lazy per-tool stav thrash guardu (nil-safe pre priame volanie
// v testoch; review finding).
func (l *AgentLoop) thrashState(tool string) *toolThrashState {
	if l.toolThrash == nil {
		l.toolThrash = make(map[string]*toolThrashState)
	}
	st := l.toolThrash[tool]
	if st == nil {
		st = &toolThrashState{}
		l.toolThrash[tool] = st
	}
	return st
}

// recordToolThrash — review finding: započítaj výsledok nástroja do
// per-tool thrash streaku. "Nový evidencovaný výsledok" = neprázdny výsledok s
// HashEvidence, ktorý tento beh pri tomto nástroji ešte nevidel → streak=0;
// prázdny alebo už videný hash → miss (streak+1, prípadný nudge/refusal).
func (l *AgentLoop) recordToolThrash(tool, result string) {
	st := l.thrashState(tool)
	if l.isNewToolEvidence(tool, result) {
		st.streak = 0
		return
	}
	l.recordThrashMiss(tool)
}

// recordThrashMiss — review finding: jedno volanie nástroja bez nového evidencovaného
// výsledku (prázdny výsledok, videný hash, alebo skip vetva dispatchu — skip
// nie je nový výsledok): streak+1 a pri dosiahnutí hraníc one-shot nudge
// a/alebo sticky refusal. Per-tool: cudzie nástroje stav nemenia.
func (l *AgentLoop) recordThrashMiss(tool string) {
	st := l.thrashState(tool)
	st.streak++
	if st.streak >= toolThrashRefuseThreshold {
		st.refused = true
	}
	l.armThrashNudge(tool, st)
}

// armThrashNudge — review finding: one-shot nudge sa pripraví pri dosiahnutí nudge
// hranice (raz za nástroj a beh). Text ide do pending poľa, ktoré najbližší
// lead request spotrebuje v tranzientnej kópii (withThrashNudge); viac
// nástrojov v jednom turne = ich texty sa spoja do jedného appendu.
func (l *AgentLoop) armThrashNudge(tool string, st *toolThrashState) {
	if st.nudged || st.streak < toolThrashNudgeThreshold {
		return
	}
	st.nudged = true
	text := thrashInstruction(tool, st.streak)
	if l.toolThrashNudgePending == "" {
		l.toolThrashNudgePending = text
		return
	}
	l.toolThrashNudgePending += "\n" + text
}

// isNewToolEvidence — review finding: true keď je výsledok neprázdny a jeho HashEvidence
// ešte nebol pri tomto nástroji v tomto behu videný. Nový hash sa zapíše do
// seen-setu, pokiaľ set nie je na toolEvidenceSeenCap (plný set sa NErozširuje
// — fail-open). Prázdny výsledok nie je nový dôkaz (vlastní ho requirement).
func (l *AgentLoop) isNewToolEvidence(tool, result string) bool {
	if isEmptyToolResult(result) {
		return false
	}
	if l.toolEvidenceSeen == nil {
		l.toolEvidenceSeen = make(map[string]map[string]struct{})
	}
	seen := l.toolEvidenceSeen[tool]
	if seen == nil {
		seen = make(map[string]struct{})
		l.toolEvidenceSeen[tool] = seen
	}
	h := HashEvidence([]byte(result))
	if _, ok := seen[h]; ok {
		return false
	}
	if len(seen) < toolEvidenceSeenCap {
		seen[h] = struct{}{}
	}
	return true
}

// toolThrashRefused — review finding: true keď je nástroj v tomto behu odmietnutý
// (streak dosiahol refuse hranicu). nil-safe (mimo Run / bez stavu → false).
func (l *AgentLoop) toolThrashRefused(tool string) bool {
	st := l.toolThrash[tool]
	return st != nil && st.refused
}

// thrashRefusalMessage — review finding honest tool_error text odmietnutého volania
// (prefix toolErrorPrefix pridáva caller, rovnaká konvencia ako D3 skip správy).
func (l *AgentLoop) thrashRefusalMessage(tool string) string {
	return fmt.Sprintf("tool %q blocked: thrash detected (%d consecutive queries without new evidence)",
		tool, toolThrashRefuseThreshold)
}

// skipToolDispatch — review finding: jednotná skip vetva dispatchToolCall
// pre všetky pred-runTool skipy (thrash refusal, D3 streak skip, sub-agent-only
// a requirement dedupe): slot je už spotrebovaný v handleToolCall → skippedToolCalls++
// model dostane honest tool_error (prefix + dodaný text). recordThrashMiss sa
// volá len pre skipy, ktoré nie sú nový evidencovaný výsledok; refusal ho
// NEvolá (streak je už na refuse hranici). Behavior-preserving: poradie
// counter/miss/append je rovnaké ako v pôvodných vetvách.
func (l *AgentLoop) skipToolDispatch(t *leadTurnVars, recordThrashMiss bool, msg string) {
	if recordThrashMiss {
		l.recordThrashMiss(t.parsed.Tool) // review finding: skip nie je nový evidencovaný výsledok
	}
	l.skippedToolCalls++ // review finding AK-5: slot spotrebovaný, tool nevykonaný
	*t.msgs = append(*t.msgs, message{role: roleUser, content: toolErrorPrefix + msg})
}

// skipToolCallBeforeRun — review finding: pred-runTool skip gate
// dispatchToolCall. Poradie predikátov je záväzné (prvý match vyhráva):
// thrash refusal (streak na refuse hranici, vlastná streak sémantika → bez
// recordThrashMiss) → D3 loop guard (3× po sebe zlyhaný nástroj) →
// sub-agent-only write nástroj (requirement S3, §2.3: write len
// v analyze fáze → delegácia cez call_agent type=analyze) → requirement dedupe
// (tá istá (tool, query) už 3× prázdna). Všetky vetvy: žiadny
// ToolRunner/breaker/evidence záznam, slot spotrebovaný v handleToolCall.
// true = volanie bolo preskočené, dispatchToolCall končí.
func (l *AgentLoop) skipToolCallBeforeRun(t *leadTurnVars) bool {
	switch {
	case l.toolThrashRefused(t.parsed.Tool):
		l.skipToolDispatch(t, false, l.thrashRefusalMessage(t.parsed.Tool))
	case l.toolCallSkipped(t.parsed.Tool):
		l.skipToolDispatch(t, true, l.toolSkipMessage(t.parsed.Tool))
	case l.subAgentOnlyTool(t.parsed.Tool):
		l.skipToolDispatch(t, true, subAgentOnlyToolMessage(t.parsed.Tool))
	case l.identicalEmptySkipped(t.parsed.Tool, t.parsed.Args):
		l.skipToolDispatch(t, true, l.identicalEmptySkipMessage(t.parsed.Tool))
	default:
		return false
	}
	return true
}

// subAgentOnlySet — množina mien vyhradených sub-agentom (requirement
// S3): prázdne/nil → nil (guard no-op; byte-identické správanie pred zmenou);
// prázdne položky sa vynechajú (degenerát nevytvára falošný záznam).
func subAgentOnlySet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			set[n] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

// subAgentOnlyTool — true keď je nástroj vyhradený sub-agentom (nil množina →
// false; lead guard je potom no-op, I7 kultúra).
func (l *AgentLoop) subAgentOnlyTool(tool string) bool {
	_, ok := l.subAgentOnly[tool]
	return ok
}

// subAgentOnlyToolMessage — honest tool_error text pre lead pokus o
// sub-agent-only nástroj: menuje nástroj aj jedinú správnu cestu (call_agent
// s typom analyze; write politika §2.3). Deterministický — testy
// pinujú frázy (nástroj + "analyze").
func subAgentOnlyToolMessage(tool string) string {
	return fmt.Sprintf("tool %q je vyhradený pre sub-agentov (write politika: zápisy len v analyze fáze); deleguj cez call_agent s typom \"analyze\"", tool)
}

// dispatchToolCall — jadro tool_call vetvy (extrahované z handleToolCall, nestif
// komplexita): refetch_evidence (kind=refetch) alebo bežný read-only nástroj
// (kind=tool) vrátane evidence record (verbatim pred truncation), truncation
// result, compact starých resultov a K5 counterov (refetch_attempts rastie
// každý pokus, unknownToolAttempts len pri ErrToolUnknown). Behavior-preserving
// — rovnaké poradie volaní, counters, error semantika aj stall reasons;
// ErrToolUnknown string nezmenený (golden stall_taxonomy).
func (l *AgentLoop) dispatchToolCall(ctx context.Context, t leadTurnVars) {
	if t.parsed.Tool == l.refetchTool {
		// K5: každý pokus o refetch_evidence sa ráta (úspešný AJ
		// neúspešný — doRefetch rieši fetch chybu až vo vnútri).
		l.refetchAttempts++
		l.doRefetch(ctx, t.parsed, t.msgs, t.evidenceIDs)
		// Kompaktuj staršie resulty aj po refetch turne (rovnaká politika ako
		// pri bežnom tool result — V2: refetch NEnarobí skip kompresie).
		*t.msgs = l.compactOldResults(*t.msgs)
		return
	}
	// Issue #329: get_chunk — chunkované dočítavanie tool výsledku (loop-
	// internal pseudo-nástroj, rovnaké postavenie ako refetch vyššie: žiadny
	// ToolRunner, žiadny cmd handled záznam, žiadny manifest riadok — inzeruje
	// ho dynamický truncated marker; manifest_bytes Δ0).
	if t.parsed.Tool == getChunkToolName {
		l.doGetChunk(ctx, t.parsed, t.msgs, t.evidenceIDs)
		*t.msgs = l.compactOldResults(*t.msgs)
		return
	}
	// memory_write (review finding): loop-internal core nástroj pamäte —
	// rovnaký precedens ako refetch vyššie (žiadny ToolRunner, žiadny cmd
	// handler). Budget slot už spotreboval handleToolCall (AccountCall CallTool);
	// P3 validácia + zápis + cap-1 supplementation žijú v memoryWriteResult.
	if t.parsed.Tool == memoryWriteToolName {
		l.doMemoryWrite(ctx, t)
		*t.msgs = l.compactOldResults(*t.msgs)
		return
	}
	// Bežný tool_call: run read-only nástroja + evidence record.

	// review finding: pred-runTool skip gate — poradie vetiev je záväzné
	// thrash refusal (streak na refuse hranici) → D3 loop guard (3× po sebe
	// zlyhaný nástroj) → sub-agent-only write nástroj → requirement identický prázdny
	// výsledok. Každá vetva: slot už spotrebovaný v handleToolCall
	// (skippedToolCalls++), honest tool_error text, žiadny ToolRunner/breaker/
	// evidence záznam a skip nie je nový evidencovaný výsledok (recordThrashMiss
	// okrem refusal vetvy, ktorá má vlastnú streak sémantiku). Predikáty a texty
	// žijú v skipToolCallBeforeRun/skipToolDispatch nižšie.
	if l.skipToolCallBeforeRun(&t) {
		return
	}

	result, eid, rerr := l.runTool(ctx, t.parsed, t.evidenceIDs)
	if rerr != nil {
		// K5: tool_call čo skončil ErrToolUnknown (model skúsil
		// neexistujúci nástroj) — rátame pre fenotyp B; iná tool chyba sa
		// nepočíta (nie je to „neznámy nástroj").
		if errors.Is(rerr, ErrToolUnknown) {
			l.unknownToolAttempts++
		} else {
			l.realToolCalls++ // review finding AK-5: vykonaný call (zlyhal, ale bežal)
		}
		// D3: započítaj po sebe idúce zlyhanie do streak countera (guard dosiahne
		// hranicu po 3 chybách; unavailable tools per decision-6 guard tiež
		// tripnú — defense in depth).
		l.recordToolErr(t.parsed.Tool, rerr.Error())
		// E14: zlyhaný lead tool call sa PERSISTUJE ako tool_error
		// evidence obálka (AK-1: model ju môže citovať ako tvrdenie o zlyhaní).
		// Sub-agent cesta sem neprechádza a skip vetvy vyššie tiež nie — záznam
		// vzniká len pre skutočne vykonaný a zlyhaný call.
		l.recordToolErrorEvidence(ctx, t.parsed, rerr, t.evidenceIDs)
		// ToolRunner chyba → feed back ako tool_error (model rozhodne).
		*t.msgs = append(*t.msgs, message{role: roleUser, content: toolErrorPrefix + rerr.Error()})
		return
	}
	// D3: úspešný run resetne streak počítadlo toho istého nástroja (streak
	// semantika, nie cumulativa) — ďalšia chyba začína od nuly.
	l.resetToolErr(t.parsed.Tool)
	l.realToolCalls++ // review finding AK-5: vykonaný call (úspech)
	leadContent := truncateLines(result, l.lineTrunc)
	// review finding #254 S6: orezaný render dôkazu do model kontextu sa meria
	// (surface=lead); kompletný render counter nezvyšuje.
	l.recordEvidenceRenderTruncated(ctx, EvidenceRenderSurfaceLead, leadContent)
	// Issue #329: byte cap nad FINÁLNYM renderom (line-based truncateLines
	// nechá obrí jednoriadkový payload celý). Prefix pochádza z raw (=
	// verbatim evidence, po RedactOutput), takže marker offset sedí na
	// bajtový priestor get_chunk výrezov; UNSET cap = 0 = byte-compat.
	leadContent = l.capToolResultContent(ctx, leadContent, []byte(result), t.parsed.Tool, eid)
	*t.msgs = append(*t.msgs, message{
		role:       roleUser,
		toolResult: true,
		evidenceID: eid,
		content:    leadContent,
	})
	*t.msgs = l.compactOldResults(*t.msgs)
	// requirement content-stagnation klasifikácia: prázdne úspechy
	// napájajú streak/nudge/dedupe počítadlá (D3 resetToolErr vyššie nedotknutý);
	// prázdny výsledok emituje aj per-tool empty-rate metriku (#217 AK-4).
	l.recordToolResultContent(ctx, t.parsed.Tool, t.parsed.Args, result, t.msgs)
}

// isSharedBudgetErr — review finding: chyba, ktorá terminuje CELÝ beh —
// vyčerpanie shared capov ToolCallTotal/TokenTotal. Per-agent step limity,
// per-call capy a whitelist porušenia zámerne NIE sú v tejto množine: tie
// naďalej terminujú len sub-agenta (lead dostane tool_error a pokračuje).
func isSharedBudgetErr(err error) bool {
	return errors.Is(err, investigate.ErrBudgetCalls) || errors.Is(err, investigate.ErrBudgetTokens)
}

// toolCallBudgetReason — jediný zdroj textu dôvodu „tool-call budget
// exhausted (N/M calls)" pre lead rejection (handleToolCall) aj shared-budget
// tripe (sharedBudgetReason). Sonar go:S1192 (review finding c4): pôvodne
// dva identické literály na dvoch miestach; text zostáva bajtovo rovnaký
// (pin TestToolCallBudgetReasonText), formát je súčasť verdict_reason.
func toolCallBudgetReason(used, limit int) string {
	return "tool-call budget exhausted (" + itoa(used) + "/" + itoa(limit) + " calls)"
}

// sharedBudgetReason — text dôvodu syntetizovaného reportu pri shared-budget
// tripe; presne rovnaký tvar ako lead-level rejection sites (jeden zdroj
// textu pre lead aj sub-agent cestu). Used hodnoty čítajú guard (autoritatívny
// zdroj), max limity behu.
func (l *AgentLoop) sharedBudgetReason(guard *investigate.BudgetGuard, err error) string {
	used := guard.BudgetUsed()
	if errors.Is(err, investigate.ErrBudgetTokens) {
		return "token budget exhausted (" + itoa(used.Tokens) + "/" + itoa(l.limits.TokenTotal) + " tokens)"
	}
	return toolCallBudgetReason(used.ToolCalls, l.limits.ToolCallTotal)
}

// handleCallAgent — call_agent vetva z handleToolCall (requirement): lead
// spawnuje sub-agenta. Ošetrené skôr než bežný tool_call — sub-agent je
// RESTRICTED loop (whitelist + per-call capy + max 3 concurrent), nie bežný
// read-only tool leada. Najprv AccountCall(LeadAgent, CallAgent) stráži lead
// cap (LeadMaxCallAgent + per-agent steps + shared budget_calls); pri vyčerpaní
// graceful syntéza reportu (nikdy-prázdny). Inak dispatchSubAgent + result
// formatting (summary + evidence_ids bez raw outputu), compact + emergency.
//
// Vracia (report, err, done) rovnako ako handleToolCall: done=true pri
// vyčerpanom lead budgete AJ pri shared-budget tripe sub-agenta (review finding #252 —
// beh končí, žiadne ďalšie lead turny); inak FinalReport{}, nil, false (lead
// pokračuje, napr. po tool_error sub-agenta).
// Zdieľaný stav turnu putuje v leadTurnVars (sonar S107).
func (l *AgentLoop) handleCallAgent(ctx context.Context, t leadTurnVars) (FinalReport, error, bool) {
	// Lead cap: AccountCall(LeadAgent, CallAgent) stráži LeadMaxCallAgent=10
	// + lead per-agent steps + shared budget_calls. Vyčerpanie = graceful
	// (syntetizovaný report, nikdy-prázdny).
	if aerr := t.guard.AccountCall(investigate.LeadAgent, investigate.CallAgent); aerr != nil {
		reason := "lead tool-call budget exhausted (" + itoa(t.guard.BudgetUsed().ToolCalls) + "/" + itoa(l.limits.ToolCallTotal) + " calls)"
		if _, isStep := aerr.(*investigate.ErrAgentStepLimit); isStep {
			reason = "lead call_agent limit exhausted (" + itoa(l.limits.LeadMaxCallAgent) + " call_agent)"
		}
		report := l.synthesizeReport(t.guard, *t.findings, *t.evidenceIDs, reason, aerr)
		return report, aerr, true
	}
	l.agentCalls++ // review finding AK-5: call_agent slot (sub-agent vnútorné cally majú vlastné sloty)
	// Dispatch sub-agenta (whitelist-enforced RESTRICTED runner, per-call
	// capy, max 3 concurrent). Hard error terminuje sub-agenta; lead dostane
	// tool_error a pokračuje (nikdy nekrachne).
	summary, subEvidence, subErr := l.dispatchSubAgent(ctx, t.guard, t.in, t.parsed)
	if subErr != nil {
		// review finding: vyčerpanie SHARED capu (ToolCallTotal/TokenTotal)
		// sub-agentom je koniec CELÉHO behu — lead nesmie pokračovať ďalšími
		// turnmi ("no further turns"). Rovnaký tvar ako lead-level trip:
		// syntetizovaný report + typovaná chyba hore (dispatchAction ho uloží).
		// Ostatné chyby (whitelist, per-call cap, per-agent step limity) naďalej
		// terminujú len sub-agenta — lead dostane tool_error a pokračuje.
		if isSharedBudgetErr(subErr) {
			report := l.synthesizeReport(t.guard, *t.findings, *t.evidenceIDs,
				l.sharedBudgetReason(t.guard, subErr), subErr)
			return report, subErr, true
		}
		*t.msgs = append(*t.msgs, message{role: roleUser, content: toolErrorPrefix + subErr.Error()})
	} else {
		// Context hygiene: lead dostane summary + evidence_ids (bez raw tool
		// output — prompt-injection izolácia).
		*t.msgs = append(*t.msgs, message{role: roleUser, toolResult: true, content: formatSubAgentResult(summary, subEvidence)})
		*t.evidenceIDs = append(*t.evidenceIDs, subEvidence...)
	}
	*t.msgs = l.compactOldResults(*t.msgs)
	l.maybeEmergency(t.guard, t.msgs, t.emergencySent)
	return FinalReport{}, nil, false
}

// doRefetch — refetch_evidence: získa stored raw z EvidenceFetcher a vráti ho
// modelu ako KEY-LINE ENTITY-VIEW (requirement S2, review finding): head view
// (≤lineTrunc riadkov) ∪ ±DefaultKeyLineWindow okolo riadkov obsahujúcich
// anchory zdrojovej query dôkazu (F-311; tie isté entity, na ktoré sa agent
// pýtal) — agent tak vidí dáta relevantné pre claim aj za hranicou head-50
// (regresná trieda 3fae8f51: entita na riadku 53). Elision markery
// (textutil.KeyLineAgentText) držia anti-halucinačnú poctivosť: agent vidí,
// že obsah bol vynechaný, a cituje len to, čo naozaj videl. Bez anchorov
// (prázdna query / bez matchu) = presná byte-parita s pôvodným
// truncateLines(raw, lineTrunc) — behavior-preserving fallback. Refetch dáva
// CURRENT stored view: ďalší refetch vráti ten istý view (nie nekonečný
// detail). evidence_id zostáva v transcripte viazať result.
//
// #82: úspešný fetch zapisuje evidence_id aj do run accumulátora — čo lead
// čítal, zostáva v jeho vedomí (Rozsah); refetch-only beh tak nestráca
// prístup k evidencii pri skladaní finálneho reportu.
func (l *AgentLoop) doRefetch(ctx context.Context, parsed *ModelResponse, msgs *[]message, evidenceIDs *[]string) {
	eid := argString(parsed.Args, "evidence_id")
	if l.fetch == nil {
		*msgs = append(*msgs, message{role: roleUser, content: "refetch_error: " + ErrRefetchUnavailable.Error()})
		return
	}
	raw, sourceQuery, err := l.fetch.Fetch(ctx, eid)
	if err != nil {
		*msgs = append(*msgs, message{role: roleUser, content: "refetch_error: " + err.Error()})
		return
	}
	*evidenceIDs = append(*evidenceIDs, eid)
	refetchContent := textutil.KeyLineAgentTextFlagged(string(raw), anchorextract.Values(sourceQuery), l.lineTrunc, textutil.DefaultKeyLineWindow)
	// review finding #254 S6: orezaný key-line render refetchnutého dôkazu
	// (surface=refetch); kompletný render counter nezvyšuje.
	l.recordEvidenceRenderTruncated(ctx, EvidenceRenderSurfaceRefetch, refetchContent)
	// Issue #329: refetch vracia ten istý uložený výsledok do toho istého lead
	// kontextu — obrí jednoriadkový payload prejde aj key-line view-om, preto
	// rovnaký byte cap (UNSET = 0 = byte-compat). Chunk zdroj je raw, ktorý
	// Fetch vrátil (verbatim store forma).
	refetchContent = l.capToolResultContent(ctx, refetchContent, raw, l.refetchTool, eid)
	*msgs = append(*msgs, message{
		role:       roleUser,
		toolResult: true,
		evidenceID: eid,
		content:    refetchContent,
	})
	// review finding S4 (P3): úspešný refetch = model dostal plnú uloženú
	// formu → full_loaded_at audit. Nil writer (pamäť vypnutá) = no-op, žiadna
	// zmena renderu ani transkriptu; chyba auditu beh neprerušuje.
	if l.mem != nil {
		if merr := l.mem.MarkEvidenceFullLoaded(ctx, eid); merr != nil {
			l.log.Warn("refetch_full_loaded_failed", map[string]any{
				"evidence_id": eid, "err": merr.Error(),
			})
		}
	}
}

// runTool — vykoná read-only nástroj; record evidence verbatim (pred truncation)
// a pripoj evidence_id. Vracia (result, evidenceID, err).
//
// requirement dispatch enforcement (ak injektovaný ToolRegistry): (1) registry lookup
// — neznámy nástroj → error; (2) per-tool rate limit — prekročenie → HONEST tool
// error do agent kontextu (nie crash, F-309: "timeout → tool error do kontextu
// agenta"); (3) per-tool statement timeout cez ctx deadline (db_select 30 s).
// Následne redaction tool outputu (secrets nikdy v output) ešte PRED record +
// returnom modelu. l.tools (handler) zostáva requirement (out of scope); registry je
// enforcement nad ním, nie implementácia.
func (l *AgentLoop) runTool(ctx context.Context, parsed *ModelResponse, evidenceIDs *[]string) (string, string, error) {
	tool := strings.TrimSpace(parsed.Tool)
	// requirement registry enforcement nad runTool — lookup → rate-limit → circuit
	// breaker → WBTimeout statement timeout (detail v enforceRegistry; vyňaté
	// z runTool — #55 remediation nestif advisory, 09-23).
	tctx, cancel, err := l.enforceRegistry(ctx, tool)
	if err != nil {
		return "", "", err
	}
	if cancel != nil {
		defer cancel()
	}
	ctx = tctx
	if l.tools == nil {
		return "", "", fmt.Errorf("%w: %q (tool handler nie je wirovaný)", ErrToolUnknown, tool)
	}
	// (review finding D1): hard error pre neznámy argument — validácia je
	// PRED ToolRunner.Run, takže chybný kľúč sa nikdy nedostane do handlera a
	// nemôže skončiť ako unavailable pokus (data_limited_sources). Chyba je
	// proto plain bad-request text (nie ErrToolUnknown → žiadna datasource
	// klasifikácia); required/enum kontroly ostávajú v handleroch.
	if verr := l.validateToolArgs(tool, parsed.Args); verr != nil {
		return "", "", verr
	}
	query := queryOf(tool, parsed.Args)
	result, rerr := l.tools.Run(ctx, tool, parsed.Args)
	// Circuit breaker report (F-802): započítaj výsledok ešte PRED skorý return
	// na chybe — single report point pre úspech AJ chybu. ok = rerr == nil.
	// nil registry → no-op (requirement nekonfigurovaný, behavior-preserving).
	if l.registry != nil {
		l.registry.BreakerReport(tool, rerr == nil)
	}
	if rerr != nil {
		return "", "", rerr
	}
	// requirement "secrets nikdy v output": centrálny sanitiser scrubne credential-
	// shaped substrings (glpat-/sk- tokeny, DSN password, Bearer) z tool outputu
	// ešte pred evidence store aj pred returnom modelu.
	result = tools.RedactOutput(result)
	if l.rec == nil {
		return result, "", nil
	}
	id, recErr := l.rec.Record(ctx, tool, query, l.now(), []byte(result))
	if recErr != nil {
		return "", "", recErr
	}
	*evidenceIDs = append(*evidenceIDs, id)
	return result, id, nil
}

// enforceRegistry — requirement registry enforcement nad runTool (extracted pre #55
// remediation: nestif advisory). Vráti (ctx, cancelFunc alebo nil, err).
// Poradie VŽDY: lookup → rate-limit → circuit breaker → WBTimeout statement timeout.
// vyňaté z runTool — #55 remediation nestif advisory, 09-23; správanie identické.
func (l *AgentLoop) enforceRegistry(ctx context.Context, tool string) (context.Context, context.CancelFunc, error) {
	// requirement registry enforcement (single source of truth metadát).
	if l.registry == nil {
		return ctx, nil, nil
	}
	spec, ok := l.registry.Lookup(tool)
	if !ok {
		return ctx, nil, fmt.Errorf("%w: %q", ErrToolUnknown, tool)
	}
	if !l.registry.Allow(tool) {
		// Rate-limit prekročený → honest tool error (model spomalí stratégiu,
		// nie crash vyšetrovania).
		return ctx, nil, fmt.Errorf("rate limit exceeded pre nástroj %q (%d/min); ďalší pokus o %v",
			tool, spec.RatePerMin, l.registry.RetryAfter(tool))
	}
	// Circuit breaker gate (F-802, §2.10 pravidlo 2): otvorený breaker
	// po 5 po sebe idúcich chybách → fail-fast (handler NEvolaný), model dostane
	// honest tool error a pokračuje v investigácii inými zdrojmi (DEP-02: agent
	// pokračuje). Core nástroje + call_agent gate nepodliehajú (Registry vie Spec).
	if bAllow, retry := l.registry.BreakerAllow(tool); !bAllow {
		return ctx, nil, fmt.Errorf("circuit breaker OPEN pre nástroj %q — half-open za %v (F-802)",
			tool, retry)
	}
	// Per-tool statement timeout (pgx/db honorí ctx deadline; db_select 30 s).
	if tctx, cancel, ok := l.registry.WBTimeout(ctx, tool); ok {
		return tctx, cancel, nil
	}
	return ctx, nil, nil
}

// validateToolArgs — (review finding D1) argument kontrakt na runTool
// boundary: neznámy kľúč → hard error MENUJÚCI nástroj + podporované
// argumenty. Registry lookup je tu zámerne znovu (enforceRegistry Spec
// nevracia); neznámy nástroj rieši enforceRegistry skôr (ErrToolUnknown).
// Nil registry → no-op (behavior-preserving, parita s enforceRegistry).
func (l *AgentLoop) validateToolArgs(tool string, args map[string]any) error {
	if l.registry == nil {
		return nil
	}
	spec, ok := l.registry.Lookup(tool)
	if !ok {
		return nil
	}
	return tools.ValidateArgs(spec, args)
}

// dispatchSubAgent — spawn sub-agenta pre call_agent (requirement). Parsne {type
// task, max_tokens} z args, overí známy typ, obsadí per-investigation slot
// (max 3 concurrent) a spustí RESTRICTED loop (runSubAgentLoop). Vracia
// (summary, evidence_ids, error): non-nil error = sub-agent hard error
// (whitelist/call_agent porušenie, per-call cap, neznámy typ) → lead dostane
// tool_error a pokračuje.
func (l *AgentLoop) dispatchSubAgent(ctx context.Context, guard *investigate.BudgetGuard, in investigate.ExecutionInput, parsed *ModelResponse) (string, []string, error) {
	subType := SubAgentType(argString(parsed.Args, "type"))
	// review finding (#249, §E4.3): voliteľný štruktúrovaný rámec úlohy
	// {hypothesis, refute_with, window} — render je single-source a validovaný
	// (bounded hodnoty). Bez použiteľných polí = task BYTE-IDENTICKY (no-op
	// guarantee pre leada, ktorý štruktúru neposiela).
	task := renderSubAgentTask(strings.TrimSpace(argString(parsed.Args, "task")), parsed.Args)
	maxTokens := argInt(parsed.Args, "max_tokens")

	if !IsValidSubAgentType(subType) {
		return "", nil, fmt.Errorf("%w: unknown sub-agent type %q", ErrSubAgentToolForbidden, subType)
	}
	if task == "" {
		task = "Investigate the problem cluster and return your findings."
	}
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}

	// Per-investigation concurrent cap (max 3, F-305): blokuje kým slot voľný
	// (alebo ctx zrušenie = investigation wall). Enforcement na orchestrator
	// level, nie budget guard.
	release, perr := l.subPool.acquire(ctx)
	if perr != nil {
		return "", nil, fmt.Errorf("sub-agent %s: wait for concurrent slot: %w", subType, perr)
	}
	defer release()

	return l.runSubAgentLoop(ctx, guard, in, subType, task, maxTokens)
}

// runSubAgentLoop — RESTRICTED step machinery pre sub-agenta: zdieľa TEN ISTÝ
// guard (shared investigation budget), LLMClient, EvidenceRecorder (ten istý
// investigation_id closure) a SlotAllocator ako lead. Rozdiely: per-type model,
// whitelisted nástroje, per-call capy, vlastný bounded loop (max steps).
func (l *AgentLoop) runSubAgentLoop(ctx context.Context, guard *investigate.BudgetGuard, in investigate.ExecutionInput, subType SubAgentType, task string, maxTokens int) (summary string, evidence []string, err error) {
	// D4 (#249 E4): per-run miery (steps/tokens) + exhausted flag pre bounded
	// outcome. Defer pokrýva VŠETKY tri exity — inak by práve step_cap behy
	// (tie najdrahšie) z merania vypadli.
	stats := &subAgentRunStats{}
	exhausted := false
	defer func() { l.recordSubAgentRun(ctx, subType, evidence, stats, err, exhausted) }()

	model := SubAgentModelFor(subType)
	kind := subAgentKind(subType)
	// handled-set prebieha až do sub-agent promptu — ALLOWED TOOLS
	// render je whitelist ∩ handled (prázdne handled → unchanged rendering, I7).
	// Whitelist array ani SubAgentAllows enforcement (názová kontrola) nedotknuté.
	system := BuildSubAgentPrompt(subType, SubAgentToolWhitelist[subType], l.handledTools)

	subMsgs := []message{{role: roleUser, content: task}}
	var subFindings []string
	var subEvidence []string

	// Per-call deadline = min(per-call cap sub-agenta, investigation wall).
	callDeadline := guard.CallDeadline(kind, investigate.CallTool)
	callCtx, cancelCall := context.WithDeadline(ctx, callDeadline)
	defer cancelCall()

	maxSteps := subAgentMaxSteps(subType)
	for step := 0; step < maxSteps; step++ {
		stats.steps++
		// Jeden RESTRICTED step: LLM request + token accounting + action dispatch.
		// done=true keď sub-agent skončil finálnym reportom; non-nil err keď step
		// terminuje sub-agenta (LLM/parse hard error, token/call cap, whitelist
		// porušenie) — summary/evidence sú vtedy finálne (hot path, caller len
		// returnuje, rovnaké hodnoty ako pôvodný return v tele loopu).
		stepSummary, stepEvidence, done, stepErr := l.runSubAgentStep(callCtx, subAgentStepVars{
			guard: guard, in: in, subType: subType, kind: kind,
			subMsgs: &subMsgs, subFindings: &subFindings, subEvidence: &subEvidence,
			maxTokens: maxTokens, model: model, system: system, stats: stats,
		})
		if stepErr != nil {
			return stepSummary, stepEvidence, stepErr
		}
		if done {
			return stepSummary, stepEvidence, nil
		}
	}
	// Step cap → syntetizovaný summary (sub-agent done bez final_report).
	exhausted = true
	return summarizeSubAgent(subFindings, subEvidence), sortedUnique(subEvidence), nil
}

// subAgentStepVars — zdieľaný stav jedného RESTRICTED sub-agent stepu, ktorý
// si runSubAgentStep a jeho dispatch vetva (dispatchSubAgentAction) podávajú
// ako jeden celok. Sub-agent má VLASTNÉ akumulátory (subMsgs/subFindings/
// subEvidence) oddelené od lead kontextu (prompt-injection izolácia), vlastný
// typ + kind a vlastné per-call capy (maxTokens) aj model/prompt (model,
// system). Zoskupenie je čisto signatúrová konsolidácia (sonar S107), polia sa
// čítajú a zapisujú na tých istých miestach ako pôvodné parametre.
type subAgentStepVars struct {
	guard       *investigate.BudgetGuard
	in          investigate.ExecutionInput
	subType     SubAgentType
	kind        investigate.AgentKind
	subMsgs     *[]message
	subFindings *[]string
	subEvidence *[]string
	maxTokens   int
	model       string
	system      string
	// stats — per-run akumulátor mier (D4, #249 E4); nil = nemeria sa.
	stats *subAgentRunStats
}

// dispatchSubAgentAction — dispatch jednej parsed akcie RESTRICTED sub-agent
// stepu (requirement): final_report / tool_call / finding / plan. Whitelist enforcement
// SKÔR ako call accounting (fork-bomb guard: call_agent alebo non-whitelisted
// nástroj = HARD ERROR terminujúci sub-agenta, nespotrebuje shared budget),
// per-call call cap, následne tool vykonanie + message append (tool_result alebo
// tool_error). Vracia (summary, evidence, done, err) identicky ako pôvodný switch
// v runSubAgentStep: done=true iba pri ActionFinalReport; non-nil err terminuje
// sub-agenta (whitelist / call-cap porušenie). summary/evidence sú pri terminácii
// finálne (caller už len returnuje, behavior-preserving). Zdieľaný stav stepu
// putuje v subAgentStepVars (sonar S107).
func (l *AgentLoop) dispatchSubAgentAction(callCtx context.Context, s subAgentStepVars, parsed *ModelResponse) (string, []string, bool, error) {
	switch parsed.Action {
	case ActionFinalReport:
		summary := ""
		if parsed.FinalReport != nil {
			summary = strings.TrimSpace(parsed.FinalReport.RootCause.Statement)
		}
		if summary == "" {
			summary = summarizeSubAgent(*s.subFindings, *s.subEvidence)
		}
		return summary, sortedUnique(*s.subEvidence), true, nil
	case ActionToolCall:
		// Whitelist enforcement SKÔR ako accounting: call_agent alebo
		// non-whitelisted nástroj = HARD ERROR terminujúci sub-agenta
		// (fork-bomb guard) a nespotrebuje shared budget.
		if !SubAgentAllows(s.subType, parsed.Tool) {
			return "", nil, false, &errSubAgentToolForbidden{Type: string(s.subType), Tool: parsed.Tool}
		}
		if aerr := s.guard.AccountCall(s.kind, investigate.CallTool); aerr != nil {
			return summarizeSubAgent(*s.subFindings, *s.subEvidence), sortedUnique(*s.subEvidence), false, aerr
		}
		// review finding AK-5: vykonaný sub-agent tool call (úspech aj chyba). Unknown
		// trieda je tu štrukturálne nedostupná (whitelist enforcement beží
		// PRED accountingom), preto celá trieda patrí do real_tool_calls.
		l.realToolCalls++
		result, eid, rerr := l.runTool(callCtx, parsed, s.subEvidence)
		if rerr != nil {
			*s.subMsgs = append(*s.subMsgs, message{role: roleUser, content: toolErrorPrefix + rerr.Error()})
		} else {
			subContent := truncateLines(result, l.lineTrunc)
			// review finding #254 S6: orezaný render dôkazu do sub-agent kontextu
			// (surface=subagent); kompletný render counter nezvyšuje.
			l.recordEvidenceRenderTruncated(callCtx, EvidenceRenderSurfaceSubagent, subContent)
			*s.subMsgs = append(*s.subMsgs, message{role: roleUser, toolResult: true, evidenceID: eid, content: subContent})
		}
	case ActionFinding:
		*s.subFindings = append(*s.subFindings, parsed.Finding)
	case ActionPlan, "":
		// continue
	}
	// Po action dispatche (okrem final_report) loop pokračuje ďalším stepom.
	return "", nil, false, nil
}

// runSubAgentStep — jeden krok RESTRICTED sub-agent loopu (requirement): LLM request
// per-type modelom + acquire+release slot (ten istý seam ako lead), token
// accounting do shared poolu (budget_tokens → honest done), per-call token cap,
// parse + action dispatch (final_report/tool_call/finding/plan). Vracia
// (summary, evidence, done, err): done=true iba pri ActionFinalReport; non-nil
// err terminuje sub-agenta (LLM/transport/parse hard error, token/call cap,
// whitelist porušenie — enforcement SKÔR ako accounting, fork-bomb guard).
// summary/evidence sú pri chybe finálne (caller už len returnuje, identické
// hodnoty ako pôvodné returny v tele runSubAgentLoop — behavior-preserving).
// Zdieľaný stav stepu putuje v subAgentStepVars (sonar S107).
func (l *AgentLoop) runSubAgentStep(callCtx context.Context, s subAgentStepVars) (string, []string, bool, error) {
	// LLM request: per-type model reťaz + acquire+release slot (ten istý seam).
	// model (single) ostáva pre single-Complete cestu keď reťaz nie je
	// nakonfigurovaná (behavior-preserving).
	resp, usedModel, cerr := l.chatWithSlot(callCtx, s.in, LLMRequest{
		System: s.system, Messages: toChatMessages(*s.subMsgs), MaxTokens: s.maxTokens, Model: s.model,
		Role: string(subAgentRole(s.subType)), // review finding AK-3: bounded role label
	}, l.chainFor(subAgentRole(s.subType)))
	if s.subType == SubAgentVerify && usedModel != "" {
		l.verifierModel = usedModel // verifikátorov model (requirement S4 quorum)
	}
	if cerr != nil {
		return "", nil, false, cerr // LLM/transport error
	}
	used := resp.TokensIn + resp.TokensOut
	// D4 (#249 E4): per-run tokenová miera pre merací záväzok capu 20 —
	// zapisuje sa aj keď beh neskôr zlyhá (spotreba sa už stala).
	if s.stats != nil {
		s.stats.tokens += used
	}
	// Token accounting do shared poolu (budget_tokens → honest done).
	if terr := s.guard.AccountTokens(used); terr != nil {
		return summarizeSubAgent(*s.subFindings, *s.subEvidence), sortedUnique(*s.subEvidence), false, terr
	}
	// Per-call token cap (search/verify 60K, analyze 16K) → terminate.
	if perr := s.guard.AllowCall(s.kind, investigate.CallTool, used); perr != nil {
		return summarizeSubAgent(*s.subFindings, *s.subEvidence), sortedUnique(*s.subEvidence), false, perr
	}

	parsed, extracted, discarded, perr := parseModelResponseExt(resp.Content)
	if perr != nil {
		// Diagnostika raw sub-agent outputu (trunc 400): inak "sub-agent X"
		// bez vzorky raw je nediagnostikovateľný (m2 ZÁBER kultúra).
		l.log.Warn("protocol_parse_failed", map[string]any{
			"investigation_id": s.in.InvestigationID, "sub_agent": s.subType,
			"err": perr.Error(), "raw_prefix": truncateChars(resp.Content, 400),
		})
		// (D3): parse failure → bounded class counter (guardy
		// v protocol_metrics_recorder.go — žiadny nový decision point tu).
		l.recordProtocolParseFailed(callCtx, usedModel, string(subAgentRole(s.subType)), perr, resp.Content)
		return "", nil, false, fmt.Errorf("%w: sub-agent %s", ErrProtocolError, s.subType)
	}
	// (D3): úspešné spracovanie XML-signature outputu (XML→envelope
	// konverzia na parse ceste) — success counter, nie failure class.
	l.recordProtocolXMLConverted(callCtx, usedModel, string(subAgentRole(s.subType)), resp.Content)
	// (AC2): úspešné spracovanie DSML-signature outputu (DSML→
	// envelope konverzia) — success counter vedľa XML counteru.
	l.recordProtocolDSMLConverted(callCtx, usedModel, string(subAgentRole(s.subType)), resp.Content)
	// (AC3): alias mena akcie (invoke|call|call_tool|tool) bol
	// resolvovaný pred validáciou — success counter s bounded alias labelom.
	l.recordProtocolAliasHit(resp.Content)
	// F3/AK3 (#79) + AK2: extrakcia fenced/próza JSON → štruktúrovaný
	// log príznaku + počet zahodených ďalších objektov (multi-JSON first-object).
	if extracted {
		l.log.Info("protocol_extraction_used", map[string]any{
			"investigation_id": s.in.InvestigationID, "sub_agent": s.subType,
			"protocol_extraction_used": true, "extra_objects_discarded": discarded,
		})
	}

	// Action dispatch (final_report / tool_call / finding / plan) je vyčlenený
	// do dispatchSubAgentAction: whitelist + call-cap enforcement SKÔR ako
	// accounting, tool vykonanie, message append. done=true iba pri final_report,
	// inak loop pokračuje ďalším stepom (behavior-preserving).
	return l.dispatchSubAgentAction(callCtx, s, parsed)
}

// summarizeSubAgent — čiastočný summary sub-agenta z findings + evidence count
// (použitý keď sub-agent neemitne final_report statement).
func summarizeSubAgent(findings []string, evidence []string) string {
	return fmt.Sprintf("%d findings, %d evidence records collected", len(findings), len(evidence))
}

// formatSubAgentResult — správa sub-agent výsledku pre lead kontext: summary +
// evidence_ids (bez raw tool output — prompt-injection izolácia).
func formatSubAgentResult(summary string, evidence []string) string {
	return fmt.Sprintf("sub_agent_result: type_summary=%q evidence_ids=%v", summary, sortedUnique(evidence))
}

// normalizeTimelineShape — deterministická normalizácia známeho fallback-tvaru
// pola history.timeline (F2/ladder-a #109): fallback model vráti timeline ako
// JSON objekt ({"0":"t0","1":"t1"} alebo single-key mapa), ako jeden reťazec,
// alebo ako pole objektov ([{"timestamp":…,"event":…}]) namiesto
// []string. Objekt číselne-alebo-reťazcovo-keyed máp → []string zoradené podľa
// kľúča (číselný vzostup, nečíselné kľúče posledné stabilne); jednotlivý reťazec
// → 1-prvkové pole; pole objektov → []string kompaktných deterministických JSON
// reťazcov. Iné tvary (iný typ, nevalidný JSON) nemení — vracia (content, false),
// aby repair/reject ostal živý. Čistá funkcia,
// testovateľná bez LLM (pitfall note).
func normalizeTimelineShape(content string) (string, bool) {
	var root any
	if json.Unmarshal([]byte(content), &root) != nil {
		return content, false // nevalidný JSON → nemeniť (repair rieši nižšie)
	}
	if normalizeTimelineNode(root) {
		b, err := json.Marshal(root)
		if err != nil {
			return content, false
		}
		return string(b), true
	}
	return content, false
}

// normalizeTimelineNode — rekurzívne hľadanie kľúča "timeline" v JSON uzle a jeho
// normalizácia; vracia či sa niečo zmenilo (pre re-marshal rozhodnutie). Pole
// ostáva pole (arrays stay arrays), mení sa iba objekt/reťazec na "timeline".
func normalizeTimelineNode(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		return normalizeTimelineMapNode(n)
	case []any:
		return normalizeTimelineArrayNode(n)
	}
	return false
}

// normalizeTimelineMapNode — map-uzol: nájdi kľúč "timeline" (normalizuj hodnotu
// cez normalizeTimelineField) a rekurzívne prejdite ostatné hodnoty (S3776:
// extrakcia map-case z normalizeTimelineNode). Map je referenčný
// typ, takže n[k]=norm mení pôvodný uzol (rovnaké správanie ako pred extrakciou).
func normalizeTimelineMapNode(n map[string]any) bool {
	changed := false
	for k, v := range n {
		if k == "timeline" {
			if norm, ok := normalizeTimelineField(v); ok {
				n[k] = norm
				changed = true
				continue
			}
		}
		if normalizeTimelineNode(v) {
			changed = true
		}
	}
	return changed
}

// normalizeTimelineArrayNode — slice-uzol: rekurzívne prejdite prvky (S3776:
// extrakcia slice-case z normalizeTimelineNode).
func normalizeTimelineArrayNode(n []any) bool {
	changed := false
	for i := range n {
		if normalizeTimelineNode(n[i]) {
			changed = true
		}
	}
	return changed
}

// normalizeTimelineField — normalizuj hodnotu timeline poľa: objekt → []string
// (numerický sort kľúčov vzostupne, nečíselné kľúče posledné stabilne; hodnoty
// string, iný skalár fallback na %v); jednotlivý string → [string]; pole so
// string prvkami ([]any z JSON) → false (kanonický []string tvar, nemeniť);
// pole s objektovými/scalar prvkami (#221) → []string kompaktných JSON reťazcov.
// Iný typ → false (nemeniteľný typ sa nemení). Druhý návrat = či sa tvar zmenil
// (objekt/reťazec/pole-objektov → pole stringov).
func normalizeTimelineField(v any) ([]string, bool) {
	switch tv := v.(type) {
	case string:
		return []string{tv}, true
	case map[string]any:
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		sort.SliceStable(keys, func(i, j int) bool {
			ni, ei := strconv.ParseFloat(keys[i], 64)
			nj, ej := strconv.ParseFloat(keys[j], 64)
			switch {
			case ei == nil && ej == nil:
				return ni < nj // obe číselné: vzostupne
			case ei == nil:
				return true // i číselné pred nečíselným j
			case ej == nil:
				return false // j číselné pred nečíselným i
			default:
				return false // obe nečíselné: stabilné (pôvodné) poradie
			}
		})
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			if s, ok := tv[k].(string); ok {
				out = append(out, s)
			} else {
				out = append(out, fmt.Sprintf("%v", tv[k]))
			}
		}
		return out, true
	case []any:
		// (nový variant triedy #109/!67): fallback model vráti timeline
		// ako pole objektov ([{"timestamp":…,"event":…}, …]) namiesto []string.
		// Pole už celé zo stringov = kanonický []string tvar → nemeniť (false).
		return normalizeTimelineElements(tv)
	}
	return nil, false
}

// normalizeTimelineElements — []any tvar timeline poľa: pole, ktorého
// prvky sú celé stringy, je kanonický []string tvar → (nil,false) = žiadna zmena
// (validný vstup sa neoznačí ako normalizovaný). Ak je aspoň jeden prvok
// objekt/scalár, celé pole → []string: string prvky verbatim, ostatné kompaktný
// deterministický JSON (compactTimelineElement).
func normalizeTimelineElements(elems []any) ([]string, bool) {
	out := make([]string, 0, len(elems))
	changed := false
	for _, e := range elems {
		if s, ok := e.(string); ok {
			out = append(out, s)
			continue
		}
		changed = true
		out = append(out, compactTimelineElement(e))
	}
	if !changed {
		return nil, false
	}
	return out, true
}

// compactTimelineElement — deterministická kompaktná reprezentácia jedného
// ne-string prvku timeline poľa: json.Marshal (kľúče objektov radí encoding/json
// lexikograficky — dokumentovaný kontrakt; map-case #109 zámerne nezdieľaný, jeho
// nečíselné kľúče ostávajú v poradí iterácie mapy a nie sú vhodné na čerstvý
// marshal). Marshaling error (pre json.Unmarshal výstup nenastane) → %v fallback.
func compactTimelineElement(v any) string {
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprintf("%v", v)
}

// parseWithRepair — parsuj model output; pri chybe JEDEN repair (append assistant
// raw + user repairInstruction, re-send, re-parse). Druhý invalid → ErrProtocolError.
//
// Repair resend je SAMostatný LLM request (D-A1): vlastná per-request slot
// acquisition (chatWithSlot(ctx, in, ...)) + V3 account tokenov repair odpovede
// do spoločného poolu (parseWithRepair už dostáva guard). model = usedModel
// primárneho pokusu — bounded model label pre #330 metrics (D3); rola je vždy
// RoleLead (jediný volajúci je lead turn).
func (l *AgentLoop) parseWithRepair(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, msgs *[]message, content string, chain []string, model string) (*ModelResponse, string, error) {
	parsed, extracted, discarded, err := parseModelResponseExt(content)
	if err == nil {
		// (D3): XML-signature output parsed successfully (XML→
		// envelope konverzia) — success counter, NIE failure class.
		l.recordProtocolXMLConverted(ctx, model, string(modelconfig.RoleLead), content)
		// (AC2): DSML-signature output spracovaný úspešne
		// (DSML→envelope konverzia) — success counter vedľa XML counteru.
		l.recordProtocolDSMLConverted(ctx, model, string(modelconfig.RoleLead), content)
		// (AC3): alias mena akcie resolvovaný pred validáciou —
		// success counter s bounded alias labelom.
		l.recordProtocolAliasHit(content)
		// F3/AK3 (#79) + AK2: extrakcia fenced/próza JSON →
		// štruktúrovaný log príznaku + počet zahodených ďalších objektov.
		if extracted {
			l.log.Info("protocol_extraction_used", map[string]any{
				"investigation_id": in.InvestigationID, "protocol_extraction_used": true,
				"extra_objects_discarded": discarded,
			})
		}
		return parsed, content, nil
	}
	// F2/ladder-a (#109): známy fallback-tvar history.timeline (JSON objekt
	// {"0":..,"1":..} alebo jeden reťazec namiesto []string) najprv deterministicky
	// normalizuj na []string. Ak payload po normalizácii zoparse, NIE je potrebný
	// repair turn — ušetrený LLM request a žiadny lazy UNRESOLVED claims=0. Iba ak
	// normalizácia nepomôže, spadne na existujúci repair (jedna opravná otáčka
	// nezmenená). Normalizácia NEmaskuje chybu: iné tvary ostávajú fail → repair,
	// garbage (syntax) sa nemení (json.Unmarshal zlyhá → (content,false)).
	if norm, ok := normalizeTimelineShape(content); ok {
		if np, _, _, nerr := parseModelResponseExt(norm); nerr == nil {
			l.log.Warn("protocol_shape_normalized", map[string]any{
				"investigation_id": in.InvestigationID, "field": "history.timeline",
				"expected_type": "array of strings", "protocol_shape_normalized": true,
			})
			return np, norm, nil
		}
	}
	// Diagnostika do job logu: RAW nevalidný model output (trunc — množina
	// chýb "invalid JSON" bez vzorky raw je nediagnostikovateľná; m2/e2e kultúra
	// ZÁBER dôkazu). Trunc 400 znakov, žiadne údaje redakcie nie sú potrebné.
	l.log.Warn("protocol_parse_failed", map[string]any{
		"investigation_id": in.InvestigationID, "err": err.Error(),
		"raw_prefix": truncateChars(content, 400),
	})
	// (D3): parse failure → bounded class counter (guardy
	// v protocol_metrics_recorder.go — žiadny nový decision point tu).
	l.recordProtocolParseFailed(ctx, model, string(modelconfig.RoleLead), err, content)
	// S3 (#166): čistý free-text (ErrFreeTextResponse — unmarshal zlyhal a
	// extrakcia nenašla žiadny JSON kandidát) nemá čo klasicky repair-ovať
	// (žiadny JSON detail) → JEDEN konverzný re-prompt namiesto repair turnu;
	// druhý invalid → ErrProtocolError priamo (pitfall note). Ostatné failure
	// triedy (truncation/type-error/malformed kandidát) → pôvodný repair turn
	// bez zmeny.
	var freeText *ErrFreeTextResponse
	if errors.As(err, &freeText) {
		return l.runConversionTurn(ctx, in, guard, msgs, content, chain)
	}
	// S2/AK2 (#79): repair nesie ŠTRUKTÚROVANÝ detail prvého failureu (Field,
	// pôvodný JSON error text, očakávaný typ poľa + aký tvar model poslal) —
	// bez neho model pri repaire zopakuje ten istý nevalidný tvar (live:
	// timeline objekt namiesto poľa → druhý invalid → ErrProtocolError).
	// Reuse: detail sa číta z existujúceho ErrInvalidEnvelope/json erroru, nie
	// z duplicitného parsovania.
	repair := repairFailureFrom(err, content)
	l.log.Info("protocol_repair_enriched", map[string]any{
		"investigation_id": in.InvestigationID, "field": repair.Field,
		"expected_type": repair.ExpectedType, "actual_shape": repair.ActualShape,
	})
	return l.runRepairTurn(ctx, in, guard, msgs, content, chain, repair)
}

// runRepairTurn — tenký wrapper repair turnu: append pôvodného (assistant) raw
// outputu + enriched repair inštrukcie (user), re-send cez chatWithSlot (vlastný
// slot acquisition, D-A1), V3 account tokenov repair odpovede do spoločného
// poolu a re-parse deleguje na zdieľaný runRecoveryTurn. Signatúra nezmenená,
// správanie byte-identické (behavior-preserving dedup).
//
// Návrat (parsed, raw, err): raw je obsah odpovede, ktorý sa vracia volajúcemu
// (repair content pri úspechu aj terminálnej parse chybe, pôvodný content pri
// transportnej/slot chybe). Druhý nevalidný parse → ErrProtocolError (+ WARN).
func (l *AgentLoop) runRepairTurn(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, msgs *[]message, content string, chain []string, repair repairFailure) (*ModelResponse, string, error) {
	parsed, raw, err := l.runRecoveryTurn(recoveryTurnVars{
		ctx: ctx, in: in, guard: guard, msgs: msgs, content: content, chain: chain,
		instruction: renderRepairInstruction(repair), failedKey: "protocol_repair_failed",
	})
	// (AC2): didaktický repair outcome (neznáma akcia + úspech
	// repaire) — branching drží helper v protocol_metrics_recorder.go, tento
	// site tak nepridáva rozhodovací uzol do decision_points ratchetu.
	l.recordDidacticRepairOutcome(repair, parsed, err)
	return parsed, raw, err
}

// runConversionTurn — S3 (#166): tenký wrapper: konverzný re-prompt pre čistý
// free-text (ErrFreeTextResponse): append pôvodného (assistant) prose outputu
// + konverznej inštrukcie (user), re-send cez chatWithSlot (vlastný slot
// acquisition, D-A1), tokeny do spoločného poolu (V3) a plný re-parse (vrátane
// extrakcie) deleguje na zdieľaný runRecoveryTurn. Signatúra nezmenená.
//
// Neúspech: WARN protocol_conversion_failed + ErrProtocolError PRIAMO
// (pitfall note — bare return, NIE wrapLLM; pitfall note — wrapLLM by
// rozbil errors.Is/As na ErrProtocolError). Celkovo max 2 LLM requesty na
// failure ceste (initial + konverzia) — žiadne slučky, žiadny nový re-run.
// Úspech: Info protocol_conversion_used (action) po návrate runRecoveryTurn.
func (l *AgentLoop) runConversionTurn(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, msgs *[]message, content string, chain []string) (*ModelResponse, string, error) {
	parsed, raw, err := l.runRecoveryTurn(recoveryTurnVars{
		ctx: ctx, in: in, guard: guard, msgs: msgs, content: content, chain: chain,
		instruction: renderConversionInstruction(), failedKey: "protocol_conversion_failed",
	})
	if err != nil {
		return nil, raw, err
	}
	l.log.Info("protocol_conversion_used", map[string]any{
		"investigation_id": in.InvestigationID, "protocol_conversion_used": true,
		"action": string(parsed.Action),
	})
	return parsed, raw, nil
}

// recoveryTurnVars — vstup zdieľaného recovery turnu. Zdieľaný stav turnu
// putuje v jednej štruktúre (sonar S107: >7 parametrov — vzor leadTurnVars/
// subAgentStepVars); polia 1:1 s pôvodnými parametrami, správanie nezmenené.
type recoveryTurnVars struct {
	ctx         context.Context
	in          investigate.ExecutionInput
	guard       *investigate.BudgetGuard
	msgs        *[]message
	content     string
	chain       []string
	instruction string
	failedKey   string
	// bestEffort — S-D: neúspech recovery turnu NIE je terminálny
	// pre beh (citation repair pass je best-effort — report sa uloží s pôvodnými
	// FAIL verdiktmi). true → vynechá sa generický lead_run_failed WARN; špecifický
	// failedKey WARN zostáva. false (default) = pôvodné správanie repair/conversion.
	bestEffort bool
	// repairClass — S-6a: accounting trieda turnu. true = repair
	// (citation repair pass) smie čerpať vyhradenú rezervu (AccountTokensRepair,
	// až po plný TokenTotal); false (default) = normálna hranica
	// TokenTotal−rezerva. Generic recovery turny (protocol repair/conversion)
	// NIE sú repair-class — rezerva patrí len citation repairu.
	repairClass bool
}

// runRecoveryTurn — zdieľaný recovery LLM request oboch recovery turnov
// (runRepairTurn: klasický repair; runConversionTurn: konverzný re-prompt pre
// čistý free-text, S3 #166): append pôvodného (assistant) raw outputu +
// inštrukcie (user), JEDEN chatWithSlot request (vlastný slot acquisition,
// D-A1), V3 account tokenov odpovede do spoločného poolu a plný re-parse
// (vrátane extrakcie). Dedup z runRepairTurn/runConversionTurn: inštrukcia aj
// msg WARN vetvy (failedKey) sú parametre volajúceho; správanie byte-identické.
// ErrProtocolError PRIAMO (bare; pitfall note 0117).
//
// Návrat (parsed, raw, err): raw je obsah odpovede, ktorý sa vracia volajúcemu
// (content odpovede pri úspechu aj terminálnej parse chybe, pôvodný content pri
// transportnej/slot chybe). Druhý nevalidný parse → ErrProtocolError (+ WARN).
func (l *AgentLoop) runRecoveryTurn(v recoveryTurnVars) (*ModelResponse, string, error) {
	*v.msgs = append(*v.msgs,
		message{role: roleAssistant, content: v.content},
		message{role: roleUser, content: v.instruction},
	)
	return l.runRecoveryLLM(recoveryLLMVars{
		ctx: v.ctx, in: v.in, guard: v.guard, msgs: v.msgs, chain: v.chain,
		failedKey: v.failedKey, bestEffort: v.bestEffort, repairClass: v.repairClass,
		// errContent — pôvodná raw návratová hodnota pri transportnej/slot
		// chybe (runRecoveryTurn ju vracal volajúcemu; zachované).
		errContent: v.content,
	})
}

// recoveryLLMVars — vstup jedného recovery LLM requestu (bez appendu
// správ): rovnaké polia ako recoveryTurnVars mínus content/instruction.
type recoveryLLMVars struct {
	ctx         context.Context
	in          investigate.ExecutionInput
	guard       *investigate.BudgetGuard
	msgs        *[]message
	chain       []string
	failedKey   string
	bestEffort  bool
	repairClass bool
	// errContent — raw návrat pri transportnej/slot chybe (pôvodné správanie
	// runRecoveryTurn: volajúci dostal pôvodný content).
	errContent string
}

// runRecoveryLLM — JEDEN recovery/repair LLM request: chatWithSlot request,
// producer-model stopa, V3 token accounting (repair-class rezerva pri
// repairClass) a plný re-parse (vrátane extrakcie). Extrahované z
// runRecoveryTurn (addendum FD-1), aby tool-enabled elimination
// repair turn vedel poslať pokračovanie po tool result bez appendu
// pôvodného content/instruction; správanie pôvodnej cesty je byte-identické.
func (l *AgentLoop) runRecoveryLLM(v recoveryLLMVars) (*ModelResponse, string, error) {
	resp, usedModel, cerr := l.chatWithSlot(v.ctx, v.in, LLMRequest{
		System:    l.basePrompt,
		Messages:  toChatMessages(*v.msgs),
		MaxTokens: l.maxLLMTokens,
		Role:      string(modelconfig.RoleLead), // review finding AK-3: bounded role label
	}, v.chain)
	if usedModel != "" {
		l.producerModel = usedModel // recovery re-prompt = lead produkcia (quorum)
	}
	if cerr != nil {
		return nil, v.errContent, chatErr(cerr)
	}
	// V3: recovery odpoveď accountí tokeny do spoločného poolu (in+out).
	// S-6a: repair-class turn (citation repair) čerpá do vyhradenej
	// rezervy; generic recovery turny zostávajú na normálnej hranici.
	accountTokens := v.guard.AccountTokens
	if v.repairClass {
		accountTokens = v.guard.AccountTokensRepair
	}
	if terr := accountTokens(resp.TokensIn + resp.TokensOut); terr != nil {
		return nil, resp.Content, terr
	}
	parsed, extracted, discarded, err := parseModelResponseExt(resp.Content)
	if err != nil {
		// Diagnostika po NEÚSPEŠNOM recovery (trunc 400) — raw vzorka je jediný
		// spôsob, ako zo job logu vyčísliť, ČO model vrátil (ZÁBER kultúra).
		l.log.Warn(v.failedKey, map[string]any{
			"investigation_id": v.in.InvestigationID,
			"err":              err.Error(), "raw_prefix": truncateChars(resp.Content, 400),
		})
		// W2 (#79) ZÁBER: terminálny error lead behu (ErrProtocolError → stall
		// protocol_error) — bez tohto WARN je cesta vidno len cez Info-level
		// diagnostiku, ktorú m3 e2e slogger filtruje. err text + turn NIE je
		// k dispozícii (turn je v runLoop scope) → len investigation_id + err.
		// S-D: best-effort recovery (citation repair) beh
		// NEterminuje — generický WARN by klamal (lead_run_failed), vynechá sa.
		if !v.bestEffort {
			l.log.Warn("lead_run_failed", map[string]any{
				"investigation_id": v.in.InvestigationID, "err": ErrProtocolError.Error(),
			})
		}
		return nil, resp.Content, ErrProtocolError
	}
	// F3/AK3 (#79) + AK2: extrakcia fenced/próza JSON →
	// štruktúrovaný log príznaku + počet zahodených ďalších objektov.
	if extracted {
		l.log.Info("protocol_extraction_used", map[string]any{
			"investigation_id":         v.in.InvestigationID,
			"protocol_extraction_used": true,
			"extra_objects_discarded":  discarded,
		})
	}
	return parsed, resp.Content, nil
}

// repairFailureFrom — poskladá štruktúrovaný repairFailure z parse chyby
// (S2/AK2). Reuse existujúcej diagnostiky: ErrInvalidEnvelope nesie
// Field/Detail priamo; json.UnmarshalTypeError (type mismatch — live prípad
// timeline ako objekt) nesie Field + Value + očakávaný Go typ; ostatné JSON
// chyby nesú len error text (Field prázdny → instruction explicitne povie, že
// detail nie je k dispozícii).
//
// ExpectedType je Go-facing nápoveda pre model ("array of strings" pre []string).
// ActualShape je hint aký tvar model poslal; pri type mismeatchi ho vieme
// odvodiť z Value ("object"/"string"/"number"/"bool"). raw je prvý nevalidný
// model output (fallback normalizácia tvaru pri absentujúcom Value).
func repairFailureFrom(err error, raw string) repairFailure {
	// S1 parser (parseModelResponseExt) balí KAŽDÚ json chybu do
	// ErrInvalidEnvelope{Field:"action", Detail:"invalid JSON: "+err}. Type-error
	// (live: timeline ako objekt) tak stratí identitu poľa → unwrapneme pôvodnú
	// json.UnmarshalTypeError z Detail textu (reuse, žiadna zmena S1 parsera).
	var env *ErrInvalidEnvelope
	if errors.As(err, &env) {
		field, value, ok := parseLegacyTypeError(env.Detail)
		if ok {
			return repairFailure{
				Field:        field,
				Detail:       env.Detail,
				ExpectedType: expectedTypeHint(field),
				ActualShape:  shapeHint(value, raw),
			}
		}
		f := repairFailure{Field: env.Field, Detail: env.Detail}
		if f.Detail == "" {
			f.Detail = err.Error()
		}
		if f.Field == "timeline" {
			f.ExpectedType = expectedJSONStringArray
		}
		return f
	}
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		return repairFailure{
			Field:        canonicalFieldName(ute.Field),
			Detail:       err.Error(),
			ExpectedType: expectedTypeHint(canonicalFieldName(ute.Field)),
			ActualShape:  shapeHint(ute.Value, raw),
		}
	}
	return repairFailure{Detail: err.Error(), ActualShape: shapeHint("", raw)}
}

// repairLegacyTypePrefix — prefix legacy textu, ktorým encoding/json renderuje
// UnmarshalTypeError ("json: cannot unmarshal <value> into Go struct field
// <path> of type <T>"). Reuse pre rozbalenie S1-obálenej type chyby.
const repairLegacyTypePrefix = "json: cannot unmarshal "

// expectedJSONStringArray — Go-facing typová nápoveda pre repairový turn, keď
// model pošle na pole stringov iný tvar. Vracia ju expectedTypeHint pre päť
// polí (timeline, evidence_ids, steps, verification_plan, open_questions) a
// navyše cesta legacy type-error kompatibility pre timeline — jeden text, aby
// model dostal rovnakú nápovedu z oboch ciest (sonar S1192, #89).
const expectedJSONStringArray = "a JSON array of strings"

// parseLegacyTypeError — rozbalí legacy text UnmarshalTypeError na kanonické
// meno poľa + actual value tvar ("object"/"string"/…). Vracia ok=false, keď text
// nie je type-error (syntax/envelope chyba). NErekonštruuje Go typ — type
// nápovedu pre model renderuje expectedTypeHint z kanonického mena poľa
// (human-readable "array of strings"), čo je presne to, čo LLM potrebuje.
//
// S1 parser balí každú json chybu do ErrInvalidEnvelope{Field:"action", Detail:
// "invalid JSON: "+err} — type-info (ktoré pole) sa tým stráca, preto ju tu
// čítame späť z textu (Go renderuje pole v ceste; rekonštrukcia cez text je
// robustnejšia voči driftu UnmarshalTypeError.Field medzi Go verziami).
func parseLegacyTypeError(detail string) (field, value string, ok bool) {
	i := strings.Index(detail, repairLegacyTypePrefix)
	if i < 0 {
		return "", "", false
	}
	rest := detail[i+len(repairLegacyTypePrefix):]
	sep := strings.Index(rest, " into Go struct field ")
	if sep < 0 {
		return "", "", false
	}
	value = strings.TrimSpace(rest[:sep])
	path := rest[sep+len(" into Go struct field "):]
	if j := strings.LastIndex(path, " of type "); j >= 0 {
		path = path[:j]
	}
	return canonicalFieldName(path), value, true
}

// canonicalFieldName — ponor cesty/segmentu na kanonické schéma meno poľa
// (posledný známy segment), aby type nápoveda prežila Go-version drift v tvare
// cesty ("History.final_report.history.timeline" vs plná cesta) aj priamy
// UnmarshalTypeError.Field.
func canonicalFieldName(path string) string {
	for _, known := range []string{"timeline", "evidence_ids", "verification_plan", "open_questions", "hypotheses", "claims", "steps", "args"} {
		if strings.Contains(path, known) {
			return known
		}
	}
	return strings.TrimSpace(path)
}

// canonicalFieldName — viď nižšie pri parseLegacyTypeError.

// expectedTypeHint — Go-facing typová nápoveda pre repairový turn. Neprázdna len
// tam, kde je očakávaný tvar pre model nejednoznačný (typicky polia: timeline,
// evidence_ids, steps, verification_plan, hypotheses, claims, open_questions).
// Ostatné polia → "" (instruction vynechá type nápovedu, ale nesie Field+Detail).
func expectedTypeHint(field string) string {
	switch field {
	case "timeline":
		return expectedJSONStringArray
	case "evidence_ids":
		return expectedJSONStringArray
	case "steps":
		return expectedJSONStringArray
	case "verification_plan":
		return expectedJSONStringArray
	case "hypotheses":
		return "a JSON array of objects"
	case "claims":
		return "a JSON array of objects"
	case "open_questions":
		return expectedJSONStringArray
	case "args":
		return "a JSON object"
	}
	return ""
}

// shapeHint — hint aký tvar model pre pole poslal. Prednostne z
// json.UnmarshalTypeError.Value ("object"/"string"/"number"/"boolean"); keď
// Value chýba (raw JSON error alebo nil), odvodí tvar z RAW outputu (normalizácia
// na triedu tvaru, nie na konkrétny obsah) — model tak vie, ČO má zmeniť.
func shapeHint(value, raw string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "object", "string", "number", "boolean":
		return "a " + v
	case "array":
		return "an array"
	}
	return shapeHintFromRaw(raw)
}

// shapeHintFromRaw — hrubá klasifikácia prvého top-level JSON value v raw
// outpute na triedu tvaru (object/array/string/other). Normalizované konštanty
// (nikdy raw obsah — žiadny únik citlivého obsahu do promptu).
func shapeHintFromRaw(raw string) string {
	s := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(s, "{"):
		return "a JSON object"
	case strings.HasPrefix(s, "["):
		return "a JSON array"
	case strings.HasPrefix(s, "\""):
		return "a JSON string"
	case s == "":
		return ""
	default:
		return "a value of the wrong shape"
	}
}

// maybeEmergency — ak guard signalizuje 85 % a ešte sme neposlali, append
// emergency instruction (raz).
func (l *AgentLoop) maybeEmergency(guard *investigate.BudgetGuard, msgs *[]message, sent *bool) {
	emergency, remaining := guard.ShouldEmergencySummarize()
	if emergency && !*sent {
		*msgs = append(*msgs, message{role: roleUser, content: emergencyInstruction(remaining, l.limits.TokenTotal)})
		*sent = true
	}
}

// compactOldResults — komprimuj staršie tool-result správy (mimo posledných
// keepRecent) na "evidence_id=..., summary=...". Najnovšie ostávajú intact.
func (l *AgentLoop) compactOldResults(msgs []message) []message {
	if l.keepRecent <= 0 {
		return msgs
	}
	var toolIdx []int
	for i, m := range msgs {
		if m.toolResult {
			toolIdx = append(toolIdx, i)
		}
	}
	if len(toolIdx) <= l.keepRecent {
		return msgs
	}
	for _, idx := range toolIdx[:len(toolIdx)-l.keepRecent] {
		if msgs[idx].compressed {
			continue
		}
		msgs[idx].content = "evidence_id=" + msgs[idx].evidenceID + ", summary=" + summarize(msgs[idx].content)
		msgs[idx].compressed = true
	}
	return msgs
}

// exportRunCounters — review finding (#218 nález 5/AK-5): skopíruj per-run counters do
// reportu na JEDNOM mieste (assemble, synthesize aj post-verifier re-sync) —
// mapovanie counter → surface pole nesmie driftovať medzi cestami.
func (l *AgentLoop) exportRunCounters(report *FinalReport) {
	if report == nil {
		return
	}
	report.RefetchAttempts = l.refetchAttempts
	report.UnknownToolAttempts = l.unknownToolAttempts
	report.RealToolCalls = l.realToolCalls
	report.SkippedToolCalls = l.skippedToolCalls
	report.VerifierCalls = l.verifierCalls
	report.AgentCalls = l.agentCalls
}

// assembleFinalReport — zloží finálny report: BudgetUsed prepísaný z guard
// (autoritatívne), root_cause.evidence_ids = sort+unique zÚNIE modelom
// citovaných a run accumulátora (evidenceIDs), status normalizovaný (soft),
// deterministický PROVEN⇒≥1 citácia downgrade. investigationID je
// len pre WARN atribúty (žiadna mutácia reportu ním).
func (l *AgentLoop) assembleFinalReport(guard *investigate.BudgetGuard, parsed *ModelResponse, evidenceIDs []string, investigationID string) FinalReport {
	report := *parsed.FinalReport
	// review finding (#218 nález 3/AK-3): seed klastra je autoritatívny zdroj
	// report.problem — model pole produkčne neplní (D5 determinizmus).
	applyProblemSeed(&report, l.problemSeed)
	report.BudgetUsed = guard.BudgetUsed()
	// requirement: budget_calls diagnostika pre ZÁBER D (used = ToolCalls z guard
	// max = ToolCallTotal limit behu) — null-initializované polia pre staré
	// reporty (behavior-preserving).
	report.BudgetCallsUsed = report.BudgetUsed.ToolCalls
	report.BudgetCallsMax = l.limits.ToolCallTotal
	// K5 + review finding (#218 nález 5/AK-5): per-run counters do reportu
	// (jediné mapovanie loop counterov na surface polia — exportRunCounters).
	l.exportRunCounters(&report)
	// #82: ZJEDNOTENIE model-cited + run accumulator — model-cited ids prežijú
	// refetch-only behy (doRefetch appenduje do accumulátora, takže únia je
	// idempotentná). Predtým overwrite accumulátorom zničil modelom citované
	// ids, keď v behu nebol žiadny runTool/handleCallAgent zápis.
	cited := report.RootCause.EvidenceIDs
	merged := make([]string, 0, len(cited)+len(evidenceIDs))
	merged = append(merged, cited...)
	merged = append(merged, evidenceIDs...)
	report.RootCause.EvidenceIDs = sortedUnique(merged)
	report.RootCause.Status = normalizeRootCauseStatus(report.RootCause.Status, l.log)
	// #146/L2 — claim-ID kontrakt (deterministický, žiadny LLM, žiadny store):
	// known set = #82 únia (sortedUnique(cited + evidenceIDs)) PRÁVE spočítaná do
	// report.RootCause.EvidenceIDs. Každý claim evidence_id musí byť v known
	// sete; neznámy (phantom) ID sa z claimu ODSTRÁNI. Ak claimu po odstrihnutí
	// nezostane ŽIADNE evidence_id (mal iba phantómy), claim sa DEMUJE na
	// hypothesis s elimination_reason=ReasonPhantomEvidenceIDs. Claimy s ≥1
	// validným ID si ponechajú zvyšok. Root_cause.evidence_ids sú per konštrukcii
	// ⊆ known set (sú jeho zdrojom) → netreba strip; L4 nižšie rieši PROVEN bez
	// zvyšného ID. Hypotheses nesú tiež evidence_ids (model MAY) → Strip neznámych
	// konzistentne, ale hypothesy sa NEdemujú (už sú hypothesy).
	known := make(map[string]bool, len(report.RootCause.EvidenceIDs))
	for _, id := range report.RootCause.EvidenceIDs {
		known[id] = true
	}
	l.enforceClaimIDContract(&report, known, investigationID)
	l.pruneKnownEvidenceIDs(&report, known)
	// #83: deterministické PROVEN⇒≥1 citácia. Beží PO #82 únii, PO normalizácii
	// a PO #146/L2 strippe phantómov, takže hodnotí post-filter ids: PROVEN bez
	// jedinej citácie (root_cause.evidence_ids aj claims[].evidence_ids prázdne)
	// sa downgraduje na UNRESOLVED PRED quorum triggerom (runQuorumVerifier beží
	// len na PROVEN) — probabilistické LLM kvórum sa nedá obísť. ELIMINATED_ALL/
	// UNRESOLVED nedotknuté. #146/L4: tento istý gate pokrýva aj prípad, keď
	// PROVEN citoval IBA phantómy — L2 ich z root_cause NEodstráni (root_cause
	// ids SÚ zdrojom known set), preto L4 priamo vyprázdni root_cause.
	l.enforceProvenCitationGate(&report, investigationID)
	// review finding: verdikt sa počíta RAZ v
	// reportSinkAdapter.applyDerivedSurvivorVerdict nad plnými dátami (D5:
	// agentloop nemôže importovať citation/store — pozri survivor.go:10-16);
	// in-loop okno s neúplnými dátami (absence/seeds/toolErrors = nil, `known`
	// bez gate verifikácie) bolo zrušené.
	// requirement S4 quorum kolízia: producent reportu (lead) a verifikátor
	// (verify sub-agent) bežali na tom istom modeli → kvórum degraduje na
	// citation-gate-only (§2.3b). Metadata hook: report.Degraded =
	// true (surface field). requirement lead-level verifier (runQuorumVerifier) beží
	// AŽ po tomto bode v dispatchAction a môže degraded/verdict upraviť ďalej.
	if l.QuorumDegraded() {
		report.Degraded = true
		// review finding (#218 nález 8): sub-agent kvórum kolízia = jeden z dôvodov
		// degraded=true; lead-level verifier nižšie môže kind prepísať.
		report.DegradedKind = DegradedKindQuorumChainCollision
	}
	if report.Hypotheses == nil {
		report.Hypotheses = []Hypothesis{}
	}
	if report.OpenQuestions == nil {
		report.OpenQuestions = []string{}
	}
	// claims[] je modelom MAY; nikdy-prázdny report musí mať pole (JSON []),
	// nie null. data_coverage/problem/degraded doplní až reportový adaptér
	// (store access, requirement) — tu len garantujeme prázdne pole.
	if report.Claims == nil {
		report.Claims = []Claim{}
	}
	return report
}

// enforceClaimIDContract — #146/L2 claim-ID kontrakt: každý claim evidence_id
// musí byť v known sete; neznáme (phantom) ID sa z claimu odstrihnú. Claim,
// ktorému nezostane ŽIADNE evidence_id (mal iba phantómy), sa demuje na
// REJECTED_CLAIM (review finding #209: rejected_claims[], NIE hypotheses[]) s
// elimination_reason=ReasonPhantomEvidenceIDs; claimy s ≥1 validným ID si
// ponechajú zvyšok. WARN phantom_claims_downgraded per demovaný claim.
// Deterministické, bez I/O.
func (l *AgentLoop) enforceClaimIDContract(report *FinalReport, known map[string]bool, investigationID string) {
	keptClaims := make([]Claim, 0, len(report.Claims))
	// review finding (#218 nález 6/AK-6): phantom demócia je deterministický downgrade —
	// penalizuje sa RAZ za report, nie per claim (N phantómov v jednom behu je
	// jeden downgrade event, nie N-násobné násobenie confidence).
	phantomDemoted := false
	for i := range report.Claims {
		cl := report.Claims[i]
		validIDs, unknownIDs := splitKnownIDs(cl.EvidenceIDs, known)
		switch {
		case len(validIDs) > 0:
			cl.EvidenceIDs = validIDs
			keptClaims = append(keptClaims, cl)
		case len(unknownIDs) > 0:
			// Claim citoval IBA phantom IDs → demuj na REJECTED_CLAIM (review finding #209
			// phantómový claim NIE je hypotéza — rejected_claims[] mimo
			// hypotheses[], N5/N8; forenzná stopa reason ostáva).
			appendVerdictReason(report, fmt.Sprintf("phantom claims downgraded (claim_index=%d, unknown_ids=[%s])", i, strings.Join(unknownIDs, ", ")))
			l.log.Warn("phantom_claims_downgraded", map[string]any{
				"investigation_id": investigationID,
				"claim_index":      i,
				"unknown_ids":      unknownIDs,
			})
			report.RejectedClaims = append(report.RejectedClaims, Hypothesis{
				Text:              cl.Text,
				Status:            StatusRejectedClaim,
				EvidenceIDs:       []string{},
				EliminationReason: ReasonPhantomEvidenceIDs,
			})
			phantomDemoted = true
		default:
			// Claim bez evidence_ids — ponechaj (nie je phantom problém; #83
			// gate ho hodnotí cez hasAnyCitation keď treba).
			cl.EvidenceIDs = []string{}
			keptClaims = append(keptClaims, cl)
		}
	}
	report.Claims = keptClaims
	if phantomDemoted {
		applyConfidencePenalty(report, "downgrade: phantom hypotéza")
	}
}

// pruneKnownEvidenceIDs — #146/L2: hypotheses nesú tiež evidence_ids (model MAY)
// → strip neznámych konzistentne (žiadna demócia, už sú hypothesy). Root_cause
// ids sú per konštrukcii ⊆ known set (sú jeho zdrojom) → netreba strip.
func (l *AgentLoop) pruneKnownEvidenceIDs(report *FinalReport, known map[string]bool) {
	for i := range report.Hypotheses {
		validIDs, _ := splitKnownIDs(report.Hypotheses[i].EvidenceIDs, known)
		report.Hypotheses[i].EvidenceIDs = validIDs
	}
}

// enforceProvenCitationGate — #83 deterministické PROVEN⇒≥1 citácia. Beží PO
// #82 únii, PO normalizácii a PO #146/L2 strippe phantómov, takže hodnotí
// post-filter ids: PROVEN bez jedinej citácie sa downgraduje na UNRESOLVED PRED
// quorum triggerom. #146/L4: pokrýva aj PROVEN s iba phantómami (L2 ich z
// root_cause NEodstráni) → priamo vyprázdni root_cause.
func (l *AgentLoop) enforceProvenCitationGate(report *FinalReport, investigationID string) {
	if report.RootCause.Status != StatusProven || hasAnyCitation(report) {
		return
	}
	report.RootCause.EliminationReason = ReasonProvenWithoutCitations
	report.RootCause.EvidenceIDs = []string{}
	// review finding (#218 nález 6/AK-6): PROVEN bez citácií je deterministický downgrade —
	// modelom pridelená confidence klesá + dôvod sa zapisuje. review finding (#228
	// pravidlo 5): status + penalty + verdict_reason idú cez jediný helper.
	DowngradeRootCause(report, StatusUnresolved, "downgrade: PROVEN bez citácií",
		"PROVEN conclusion downgraded to UNRESOLVED: no evidence citations (reason="+ReasonProvenWithoutCitations+")")
	l.log.Warn("proven_downgraded_no_citations", map[string]any{
		"investigation_id": investigationID,
		"reason":           ReasonProvenWithoutCitations,
	})
}

// splitKnownIDs — rozdelí evidence IDs na (validné ⊆ known, neznáme mimo known).
// Poradie vstupu zachované; prázdne ID sa považuje za neznáme (nikdy nie je
// validná citácia). Vždy vráti ne-nil slice (JSON [] invariant). #146/L2.
func splitKnownIDs(ids []string, known map[string]bool) (valid, unknown []string) {
	valid = []string{}
	unknown = []string{}
	for _, id := range ids {
		if id != "" && known[id] {
			valid = append(valid, id)
		} else {
			unknown = append(unknown, id)
		}
	}
	return valid, unknown
}

// hasAnyCitation — true keď report nesie aspoň jednu citáciu dôkazu: buď
// root_cause.evidence_ids, alebo ktorýkoľvek claim s neprázdnym evidence_ids
// (PROVEN⇒citácia gate). Čisto deterministické, bez I/O.
func hasAnyCitation(report *FinalReport) bool {
	if len(report.RootCause.EvidenceIDs) > 0 {
		return true
	}
	for i := range report.Claims {
		if len(report.Claims[i].EvidenceIDs) > 0 {
			return true
		}
	}
	return false
}

// stalledVerdictPrefix — verdict_reason prefix stall-path reportu (review finding
// D2). Jeden anglický segment, zlučiteľný s ';'-join konvenciou
// appendVerdictReason; dôvod za prefixom je taxonomický StallReason.
const stalledVerdictPrefix = "stalled: "

// synthesizeReport — nikdy-prázdny report po budget/turn exhaust: deterministický
// root_cause.statement + findings + budget_used. stallErr je terminálna chyba
// behu, z ktorej sa klasifikuje verdict_reason (review finding D2).
func (l *AgentLoop) synthesizeReport(guard *investigate.BudgetGuard, findings []string, evidenceIDs []string, reason string, stallErr error) FinalReport {
	stmt := fmt.Sprintf("Report generated from accumulated evidence after %s; %d findings, %d evidence records collected.",
		reason, len(findings), len(evidenceIDs))
	// review finding: JEDEN snapshot spotreby + JEDNA klasifikácia stallu pre
	// budget_used, budget_calls páry aj structured budget_attribution (AK-4).
	used := guard.BudgetUsed()
	stallReason := classifyStallReason(guard, stallErr)
	report := FinalReport{
		RootCause: RootCause{
			Status:      StatusUnresolved,
			Statement:   stmt,
			Confidence:  0.3,
			EvidenceIDs: sortedUnique(evidenceIDs),
		},
		Hypotheses: findingsAsHypotheses(findings, evidenceIDs),
		History:    History{},
		ProposedSolution: ProposedSolution{
			Steps:            []string{"Resume the investigation with a fresh budget to complete the root-cause analysis."},
			Risk:             "Root cause is unconfirmed; analysis is partial.",
			VerificationPlan: []string{"Re-run the investigation after resetting the budget and re-examining collected evidence."},
		},
		OpenQuestions: []string{},
		BudgetUsed:    used,
		// requirement: budget_calls diagnostika aj pre syntetizovaný report (budget/turn/
		// wall exhaust) — used = ToolCalls, max = ToolCallTotal limit behu.
		BudgetCallsUsed: used.ToolCalls,
		BudgetCallsMax:  l.limits.ToolCallTotal,
		// Nikdy-prázdny syntetizovaný report (budget/turn/wall exhaust) je vždy
		// degradovaný: quorum verifikácia sa neuskutočnila (investigácia skončila
		// skôr než na ActionFinalReport PROVEN). requirement: zachováva invariant
		// "budget-exhaust ⇒ degraded" aj po nahradení adapter-heuristiky
		// status==UNRESOLVED za report.Degraded (S10).
		Degraded: true,
		// review finding (#218 nález 8/D2): syntetizovaný report je degraded preto, že
		// budget/turn/wall sa vyčerpal pred kvórom — diskriminátor pre
		// konzumentov report.json (quorum_degraded bool ostáva nezmenený).
		DegradedKind: DegradedKindBudgetExhausted,
		// review finding D2 (finding AK-2): stall-path report nesie
		// viditeľnú anotáciu obmedzených dát + klasifikovaný stall dôvod, aby
		// konzument nespoznal tichý UNRESOLVED conf=0.3 ako plnohodnotný verdikt.
		DataLimited:   true,
		VerdictReason: stalledVerdictPrefix + string(stallReason),
		// review finding (#218 nález 6/AK-6): syntetizovaný report je downgrade cesta
		// (budget/turn/wall exhaust) — confidence 0.3 je už kalibrovaná konštanta
		// engine, takže sa NEnásobí; anotuje sa pôvod, aby konzument vedel, že
		// hodnota nie je modelom pridelená.
		ConfidenceAdjusted: true,
		ConfidenceReason:   "downgrade: budget vyčerpaný (syntetický report)",
	}
	// review finding AK-4: structured atribúcia shared capu — LEN pri
	// budget_tokens/budget_calls stalte (iné stall cesty kľúč nenesú).
	report.BudgetAttribution = l.budgetAttribution(used, stallReason)
	// review finding (#218 nález 3/AK-3): AJ syntetizovaný report (budget/turn/wall
	// exhaust) nesie problem — AK-3 hovorí o KAŽDOM reporte, nielen o
	// modelom vytvorenom. Seed nil → pole ostáva prázdny objekt (no-op).
	// K5 + review finding AK-5: per-run counters aj na stall ceste (rovnaký helper).
	l.exportRunCounters(&report)
	applyProblemSeed(&report, l.problemSeed)
	return report
}

// classifyStallReason — taxonomický StallReason terminálnej chyby cez
// DefaultStallClassifier (rovnaká taxonómia ako stall_reason stĺpec — žiadny
// nový dôvod). Neuznaná chyba padá na guard.Exhausted() dôvod, inak
// protocol_error, aby report nikdy nemal prázdny stall dôvod. Extrahované zo
// stallVerdictReason (review finding) — jeden zdroj klasifikácie pre
// verdict_reason aj budget_attribution.stall_reason.
func classifyStallReason(guard *investigate.BudgetGuard, stallErr error) investigate.StallReason {
	if reason, ok := (investigate.DefaultStallClassifier{}).Classify(stallErr); ok && reason != "" {
		return reason
	}
	if reason, gerr := guard.Exhausted(); gerr != nil && reason != "" {
		return reason
	}
	return investigate.StallReasonProtocolError
}

// budgetAttribution — review finding (AK-4): structured atribúcia shared
// capu do report.json. Plní sa LEN pri budget_calls/budget_tokens stalte
// (wall/turn/step majú vlastné dôvody a cap atribúciu nemajú); inak nil →
// kľúč budget_attribution v reporte chýba (omitempty).
func (l *AgentLoop) budgetAttribution(used investigate.BudgetUsed, stallReason investigate.StallReason) *BudgetAttribution {
	tripped := ""
	switch stallReason {
	case investigate.StallReasonBudgetCalls:
		tripped = TrippedCapToolCalls
	case investigate.StallReasonBudgetTokens:
		tripped = TrippedCapTokens
	default:
		return nil
	}
	return &BudgetAttribution{
		TrippedCap:        tripped,
		ToolCallsUsed:     used.ToolCalls,
		ToolCallsMax:      l.limits.ToolCallTotal,
		TokensUsed:        used.Tokens,
		TokensMax:         l.limits.TokenTotal,
		TokensRejected:    used.TokensRejected,
		ResponsesRejected: used.ResponsesRejected,
		StallReason:       string(stallReason),
	}
}

// findingsAsHypotheses — embedni nashromáždané findings ako UNRESOLVED hypotézy
// (— syntetizovaný report po budget/turn exhauste nesie čiastočné
// hypotézy, nie len count v statemente). id = H1..Hn (podľa poradia findings);
// evidence_ids pripojíme ku každej hypotéze keď sú dostupné (inak prázdne).
func findingsAsHypotheses(findings []string, evidenceIDs []string) []Hypothesis {
	hypotheses := make([]Hypothesis, 0, len(findings))
	for i, f := range findings {
		h := Hypothesis{
			ID:     fmt.Sprintf("H%d", i+1),
			Text:   f,
			Status: StatusUnresolved,
		}
		if len(evidenceIDs) > 0 {
			h.EvidenceIDs = sortedUnique(evidenceIDs)
		}
		hypotheses = append(hypotheses, h)
	}
	return hypotheses
}

// gateDraftReport — S-F: spusti citation gate nad DRAFT reportom v
// loop fáze (pred verifierom). Port nil → report bez zmeny + passed=true
// (behavior-preserving: gate sa vykoná až v ReportSink.Save). Zapojený port
// vráti gated report (downgrade/verdict_reason už aplikované adaptérom,
// CitationGateDone=true) a passed=false pri akomkoľvek FAIL verdikte — volajúci
// potom verifier preskočí. Store nedostupný ≠ tichý pass (#228 fail-closed):
// store error/nil seam ⇒ UnverifiedClaims=true + VerdictReason=
// "gate_unavailable: <gate>", passed=false — neoverené, report ide do review
// queue cez requirement seam (disputed_proven).
func (l *AgentLoop) gateDraftReport(ctx context.Context, investigationID string, report FinalReport) (FinalReport, bool, []GateRepairHint, *GateRepairStatementHint) {
	if l.gate == nil {
		return report, true, nil, nil
	}
	// review finding (S4): statement-aware port (claim hinty + report-level
	// statement hint) má prednosť; staršie implementácie zostávajú platné.
	if sg, ok := l.gate.(ReportStatementRepairGate); ok {
		return sg.GateWithStatementRepair(ctx, investigationID, report)
	}
	// S-D: adaptér, ktorý vie aj stavbu hintov, implementuje
	// voliteľné rozšírenie portu; staré implementácie (a testovacie fake)
	// zostávajú len ReportGate → žiadne hinty, žiadny repair (behavior-preserving).
	if rg, ok := l.gate.(ReportRepairGate); ok {
		gated, passed, hints := rg.GateWithRepair(ctx, investigationID, report)
		return gated, passed, hints, nil
	}
	gated, passed := l.gate.Gate(ctx, investigationID, report)
	return gated, passed, nil, nil
}

// saveReport — ulož report cez ReportSink (nil-safe: nil → skip; chyba → warn).
func (l *AgentLoop) saveReport(ctx context.Context, id string, report FinalReport) {
	if l.sink == nil {
		return
	}
	if err := l.sink.Save(ctx, id, report); err != nil {
		l.log.Warn("report_save_failed", map[string]any{"investigation_id": id, "err": err.Error()})
		// review finding S-M2 (AK-2): WARN sám nestačil (incident 92e1d556 —
		// tichá strata reportov). Recorder nesie signál do metriky + healthz
		// dep; nil = staré správanie (len WARN).
		if l.saveFailRec != nil {
			l.saveFailRec.OnReportSaveFailure(ctx, err)
		}
	}
}

// slotAllocator — seam pre investigate.SlotAllocator (core-sibling, D5). Konkrétna
// implementácia = *investigate.SlotAllocator (spĺňa ho); testy injektujú recording
// fake na overenie priority passthrough. Umožňuje white-box fake bez zmeny public
// Config.Allocator (zostáva konkrétny typ).
type slotAllocator interface {
	Acquire(ctx context.Context, p investigate.Priority) (func(), error)
}

// acquireSlot — získa concurrency slot PRE JEDNU LLM požiadavku (nie na celú
// investigáciu: per-request acquire+release rieši chatWithSlot, D-A1). Priorita
// z ExecutionInput.Priority (reťaz: funnel L4 band → Trigger(WithPriority) →
// Investigation.Priority → claim populate ExecutionInput.Priority → acquireSlot
// → Acquire). Zero-value aj neznáma hodnota → PrioP4 cez NormalizePriority
// (D3: resumed investigations). nil allocator → no-op release. Chyba
// (ErrSlotWaitTimeout / ctx) sa propaguje volajúcemu (chatWithSlot).
func (l *AgentLoop) acquireSlot(ctx context.Context, in investigate.ExecutionInput) (func(), error) {
	if l.alloc == nil {
		return func() {
			// intentionally empty: release bez allokátora je no-op — nil allocator
			// znamená vypnutú concurrency kontrolu (sonar S1186, #89).
		}, nil
	}
	release, err := l.alloc.Acquire(ctx, investigate.NormalizePriority(in.Priority))
	if err != nil {
		return nil, err
	}
	return release, nil
}

// buildUserContext — serializuj ExecutionInput (ID, ClusterID, Attempt, FromSeq)
// do user správy. Payload mapa v ExecutionInput nie je (D3) → normalizovaný
// problém + kontext (dodaný wiringom cez tool kontext).
func (l *AgentLoop) buildUserContext(in investigate.ExecutionInput) string {
	var b strings.Builder
	b.WriteString("INVESTIGATION PROBLEM INSTANCE\n")
	b.WriteString("investigation_id: " + in.InvestigationID + "\n")
	b.WriteString("cluster_id: " + in.ClusterID + "\n")
	b.WriteString("attempt: " + itoa(in.Attempt) + "\n")
	b.WriteString("from_seq: " + itoa64(in.FromSeq) + "\n")
	b.WriteString("\nPROBLEM CONTEXT:\n")
	b.WriteString("Normalized event + problem instance history + relevant flow config + environment ")
	b.WriteString("snapshot are provided via tool context. Investigate the cluster and reach a ")
	b.WriteString("root cause using read-only evidence tools.\n")
	// EvidenceHint — pridané IBA keď non-empty: prázdny hint musí
	// dať byte-identický prompt (no-op guarantee). Render po PROBLEM CONTEXT
	// odseku (za jeho koncovým "\n") a pred prípadné ďalšie sekcie.
	if l.evidenceHint != "" {
		b.WriteString(l.evidenceHint)
	}
	// CorrectionMemory (requirement) — pridané IBA keď non-empty: prázdny
	// reťazec musí dať byte-identický prompt (no-op guarantee, rovnaký princíp
	// ako EvidenceHint vyššie). Render po EvidenceHint bloku (za ním), pred
	// AVAILABLE TOOLS; text je VERBATIM (templating robí cmd investigation-
	// Executor.correctionMemoryFor, nie agentloop — core nesmie importovať store).
	if l.correctionMemory != "" {
		b.WriteString(l.correctionMemory)
	}
	// Tool manifest (K3) — zoznam registrovaných nástrojov z registry
	// (single source of truth) pre model; nil registry alebo prázdny Manifest →
	// žiadna zmena oproti tool-behavior (behavior-preserving, ten istý no-op
	// princíp ako pri EvidenceHint). Composition point = prvá user správa
	// (buildUserContext), ktorou prechádza KAŽDÝ Run() caller, nie len test.
	if manifest := l.availableToolsManifest(); manifest != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("AVAILABLE TOOLS\n")
		b.WriteString(manifest)
	}
	// UnavailableToolsNote (D2) — pridané IBA keď non-empty: prázdny
	// note musí dať byte-identický prompt (no-op guarantee, rovnaký princíp ako
	// EvidenceHint/CorrectionMemory). Render po AVAILABLE TOOLS bloku (za ním);
	// text je VERBATIM (templating robí cmd investigationExecutor, nie agentloop).
	if l.unavailableToolsNote != "" {
		b.WriteString(l.unavailableToolsNote)
	}
	// DataSourceContext (requirement) — pridané IBA keď non-empty: prázdny
	// reťazec musí dať byte-identický prompt (no-op guarantee, rovnaký princíp
	// ako EvidenceHint/CorrectionMemory/UnavailableToolsNote). Render po
	// UnavailableToolsNote bloku (za ním); text je VERBATIM (templating robí cmd
	// investigationExecutor.dataSourceContextFor, nie agentloop — core nesmie
	// importovať store, D5).
	if l.dataSourceContext != "" {
		b.WriteString(l.dataSourceContext)
	}
	// GuidanceNote (requirement S4, P2) — pridané IBA keď non-empty
	// prázdny note musí dať byte-identický prompt (no-op guarantee, rovnaký
	// princíp ako EvidenceHint/CorrectionMemory/UnavailableToolsNote/
	// DataSourceContext). Render po DataSourceContext bloku (posledná sekcia
	// prvej user správy); text je VERBATIM (politiku + category gate počíta
	// cmd investigationExecutor.guidanceNoteFor, nie agentloop — core nesmie
	// importovať store, D5).
	if l.guidanceNote != "" {
		b.WriteString(l.guidanceNote)
	}
	return b.String()
}

// availableToolsManifest — render sekcie AVAILABLE TOOLS pre prvú user správu:
// Manifest() registry (single source of truth) applicovane-filternutý na
// inzerované mená. Run-reality filter: IBA keď wiring podal
// handled-set — prázdny/nil znamená "nezadané" a NESMIE meniť výstup (no-op
// guarantee, I7 byte-identita). Filter sa vzťahuje na RENDER, nikdy nie na
// Manifest() samotný (registry enforcement nedotknutý). nil registry → ""
// (behavior-preserving).
func (l *AgentLoop) availableToolsManifest() string {
	if l.registry == nil {
		return ""
	}
	if len(l.handledTools) > 0 {
		// review finding: cookbook-bearing render sa používa IBA tu — handled
		// set už prešiel handledToolsForRun + env-gated filtrom (cmd) a
		// filterManifestToHandled odoberie cookbook spolu s tool-riadkom, takže
		// cookbook nikdy neodporučí nástroj z UNAVAILABLE TOOLS. Bez handled
		// setu (legacy no-op cesta nižšie) sa cookbook NErenderuje —
		// Manifest() ostáva byte-identický.
		return filterManifestToHandled(l.registry.ManifestWithCookbook(), l.advertisedToolNames())
	}
	manifest := l.registry.Manifest()
	// review finding: memory_write je alive-iff InvestigationMemory != nil.
	// Bez handled-setu sa Manifest renderuje nefiltrovane, preto mŕtvy
	// loop-internal nástroj odoberáme menovite — prompt ostáva byte-identický
	// s pre-#254 stavom (no-op guarantee, rovnaký princíp ako EvidenceHint).
	if l.mem == nil {
		return manifestWithoutTool(manifest, memoryWriteToolName)
	}
	return manifest
}

// manifestWithoutTool — Manifest render bez jedného tool-riadku (hlavička aj
// ostatné riadky ostávajú byte-identické). Prázdny manifest → prázdny výstup
// (no-op). Použité pre loop-internal nástroj bez živého seamu (memory_write
// bez InvestigationMemory).
func manifestWithoutTool(manifest, name string) string {
	if manifest == "" {
		return manifest
	}
	lines := strings.Split(manifest, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if n, isTool := manifestToolLineName(line); isTool && n == name {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// advertisedToolNames — množina nástrojov, ktoré lead prompt smie inzerovať
// cmd-computed handled-set ∪ loop-internal handlery — call_agent
// (handleCallAgent intercept, alive vždy) a refetch_evidence (doRefetch
// intercept, alive IBA keď EvidenceFetcher != nil). Mená mimo registry sa
// vynechajú samy filtrovaním Manifestu renderu (∩ registry implicitné).
// Sub-agent-only nástroje (requirement S3) sa odoberú — lead ich nikdy
// neinzeruje (write politika; enforcement v dispatchToolCall).
func (l *AgentLoop) advertisedToolNames() map[string]struct{} {
	set := make(map[string]struct{}, len(l.handledTools)+3)
	for _, t := range l.handledTools {
		set[t] = struct{}{}
	}
	set[CallAgentToolName] = struct{}{}
	if l.fetch != nil {
		set[l.refetchTool] = struct{}{}
	}
	// review finding: memory_write sa inzeruje IBA s nakonfigurovaným
	// writerom (alive-iff, rovnaký vzor ako refetch_evidence) — bez neho ostáva
	// AVAILABLE TOOLS byte-identický s pre-#254 stavom.
	if l.mem != nil {
		set[memoryWriteToolName] = struct{}{}
	}
	for t := range l.subAgentOnly {
		delete(set, t) // S3 #180: vyhradené sub-agentovi (napr. analyze write)
	}
	return set
}

// filterManifestToHandled — vyfiltruje Manifest() render na inzerované mená
// tool-riadky "- <name>:..." mimo množiny vypadnú; hlavička aj
// zvyšok ostávajú byte-identické (vrátane koncovej "\n"). Deterministické —
// zachová registračné poradie. Prázdny manifest → prázdny výstup (no-op).
func filterManifestToHandled(manifest string, advertised map[string]struct{}) string {
	if manifest == "" {
		return manifest
	}
	lines := strings.Split(manifest, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if name, isTool := manifestToolLineName(line); isTool {
			if _, ok := advertised[name]; !ok {
				continue
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// manifestToolLineName — nástrojové meno z tool-riadku Manifest() formátu
// "- <name>: <target> | ..." (registry.go); iné riadky (hlavička, koncový
// prázdny reťazec) → false (nesmú byť filtrované).
func manifestToolLineName(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "- ")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, ":")
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// --- helpers ---

func toChatMessages(msgs []message) []ChatMessage {
	out := make([]ChatMessage, len(msgs))
	for i, m := range msgs {
		out[i] = ChatMessage{Role: m.role, Content: m.content}
	}
	return out
}

// truncateLines — odrež result na maxLines riadkov pre model kontext (Loki
// per-query cap 50). TENKÝ DELEGÁT na textutil.RenderBoundedHeadFlag
// (S1/: jediný zdroj pravdy pre riadkovú geometriu; review finding
// S8/D3: prompt-side bounded render nesie JSON príznak orezania — príznak je
// PRVÝ riadok, telo ostáva byte-identické textutil.TruncateLines vrátane
// legacy "... [truncated: N more lines]" markera, takže downstream tail-keep
// príznak neo-reže). Všetci volajúci (lead tool result aj sub-agent tool
// result) tak dostanú príznak; kompletný render nesie truncated=false (R2).
func truncateLines(s string, maxLines int) string {
	return textutil.RenderBoundedHeadFlag(s, maxLines)
}

// summarize — first-2-lines-or-300-chars summary pre kompresiu starých result.
func summarize(s string) string {
	lines := strings.SplitN(s, "\n", 3)
	first2 := strings.Join(lines, "\n")
	if len([]rune(first2)) > 300 {
		return string([]rune(first2)[:300])
	}
	return first2
}

// queryOf — derivuj query string z args (pre evidence record). "query"/"q"
// string priorita (queryStringOf, zdieľané so selectorKey), inak JSON
// marshalling args.
func queryOf(tool string, args map[string]any) string {
	if s, ok := queryStringOf(args); ok {
		return s
	}
	b, err := json.Marshal(args)
	if err != nil {
		return tool
	}
	return string(b)
}

func argString(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// argInt — int argument z JSON args (JSON čísla decode → float64).
func argInt(args map[string]any, key string) int {
	v, ok := args[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

func sortedUnique(ids []string) []string {
	if len(ids) == 0 {
		return []string{}
	}
	out := make([]string, len(ids))
	copy(out, ids)
	sort.Strings(out)
	j := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[i-1] {
			out[j] = out[i]
			j++
		}
	}
	return out[:j]
}

func itoa(n int) string     { return strconv.Itoa(n) }
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement AK-3b: Config.SOEnvelopeDisabledRecorder + AgentLoop.soEnvRec plumbing pre so_envelope_disabled_total seam — Step 4 vlastní rozhodovaciu logiku)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4a: LLMResponse.ReasoningPrefix/ReasoningBytes — bounded reasoning_content diagnostika (prefix ≤200 znakov + plná byte dĺžka), plnená na parse site llm_client.go; H1 starvation vs H3 quirk)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: LLMRequest.Role + llmEmptyRec seam, Config.LLMEmptyOutputRecorder, chatWithSlot stamping; role labely na 3 chatWithSlot call sites (lead/sub-agent/recovery) pre gnothective_llm_empty_output_total{model,role})
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (rezíduum 1a: applySurvivorVerdict volá DeriveSurvivorVerdict s absence=nil — in-loop okno nemá citation klasifikátor (agentloop nesmie importovať citation); autoritatívne absence zúženie robí cmd adaptér, zámerný dvojitý beh documented v komentári)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: Config.EvidenceRenderTruncatedRecorder + renderTruncRec seam pole + tri render call-sites (lead tool result, sub-agent tool result, doRefetch key-line) volajú recordEvidenceRenderTruncated — gnothective_evidence_truncated_renders_total{surface} cez cmd adaptér; nil seam = no-op, render/transcript nezmenené)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S1: applySurvivorVerdict volá 6-arg DeriveSurvivorVerdict so seeds=nil — in-loop okno nemá Tool klasifikáciu (D5: agentloop nesmie importovať citation/store); seed-aware autoritatívny recompute robí cmd adaptér, zámerný dvojitý beh note 7342 pt7)
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding D1/D4: LLMResponse.CompletionTokens/ReasoningTokens — raw usage polia pre 3-triednu taxonómiu prázdnych výstupov a log footprint; TokensOut sémantika nezmenená).
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D4-fix: LLMResponse.Reasoning — plný reasoning_content pre E-stop recovery; logy nesú naďalej len bounded ReasoningPrefix/ReasoningBytes).
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding S1: applySurvivorVerdict volá 7-arg DeriveSurvivorVerdict s toolErrors=nil — in-loop okno nemá tool_error klasifikáciu (D5: agentloop nesmie importovať citation/store); tool_error cap vykonáva autoritatívny adaptérsky recompute)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
