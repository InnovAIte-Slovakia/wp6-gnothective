// Seam-y stavového stroja requirement: Executor, StallClassifier, TriggerPolicy +
// ich hodnoty (manager_types). Samotná logika Managera (Trigger/Recover/Run)
// patrí do kroku Step 3 — tento súbor definuje IBA rozhrania a dátové typy,
// aby Step 2 zostal bez store/config/cmd wiring a bez cyklu na triage.
//
// Vrstvenie (§4.5): všetky rozhrania sú deklarácie minimálneho
// povrchu („declaring only what is used", ako ConcurrencySlider/QueueView v
// supervisor.go). Adaptéry nasadzuje cmd/gnothective:
//   - Executor ← agent loop (requirement, fake v testoch Step 3/4)
//   - StallClassifier ← klasifikátor chyby exekúcie (requirement spresní)
//   - TriggerPolicy  ← port, do ktorého adapter prilepí triage.AntiRedundancyGate.
package investigate

import (
	"context"
	"time"
)

// ExecutionInput — vstup exekúcie jednej investigácie cez Executor seam.
// Všetky polia hodnotové; Manager (Step 3) ich naplní z investigation riadku.
type ExecutionInput struct {
	// InvestigationID — uuid investigácie (na link/report/seq dedukciu).
	InvestigationID string
	// ClusterID — problémový klaster, ktorý sa vyšetrová (unit of work).
	ClusterID string
	// Attempt — číslo pokusu (1 = prvý beh; auto-retry incrementujú — max 2,
	// teda attempt ≤ 3 pred forced failed).
	Attempt int
	// FromSeq — posledné spracované investigation_event seq; Executor/manager
	// z neho odvodí ďalšie seq = FromSeq+1 (repo_investigation.go:201).
	FromSeq int64
	// Priority — priorita behu (R1b, D3). Populate z Investigation.Priority v
	// claim; zero/neznáma → PrioP4 cez NormalizePriority (agentloop už
	// normalizuje v acquireSlot). Funnel-derived P1/P2 band → PrioP1/PrioP2.
	Priority Priority
}

// ExecutionOutcome — výsledok jedného_executor behu. Minimalistický (Step 2):
// nesie iba Err (nil = úspech → prechod investigating→verifying→reported).
// Detailné výsledky (hypotheses/evidence/final_report) doplní requirement; manager
// ich bude čítať ako rozšírenie tejto štruktúry bez zmeny seamu.
//
// Rozšírenie o usage polia (AgentModel/VerifierModel/TokenCost/BudgetUsed) je
// presne navrhnuté requirement rozšírenie — seam signature (Executor.Run) ostáva
// nezmenená, pridávajú sa len polia outcome (RC-D; pôvodný
// zámer „rozšírenie tejto štruktúry bez zmeny seamu" z requirement).
type ExecutionOutcome struct {
	// Err — chyba behu (agent loop / datasource / budget). nil = úspech.
	// Non-nil spustí Classify → StallReason → retry/failed termináciu.
	Err error
	// AgentModel — model, ktorým lead reťaze produkoval report (usedModel z
	// agentloop). Prázdny = model nezistený/neskonfigurovaný (perzistuje sa
	// ako SQL NULL, UsageByModel ho NEzapočítava).
	AgentModel string
	// VerifierModel — model nezávislého quorum verifikátora (prázdny =
	// verifikátor nebežal: non-PROVEN report, kolízny skip alebo výpadok).
	VerifierModel string
	// TokenCost — celkové spotrebované tokeny behu (guard totals, agentloop).
	TokenCost int64
	// BudgetUsed — spotreba rozpočtu na konci behu (tool calls / tokens /
	// wall). Vynulovaná pri bezchybovom behu s nulovým budgetom.
	BudgetUsed BudgetUsed
	// FallbackUsed — review finding (#218 nález 4/AK-4): per-run fallback záznamy
	// {agent_role,from,to,reason,ts}[] z executorského behu.
	// Executor ho plní na konci Run z per-run kolektora; Manager ho skopíruje
	// na Investigation PRED prechodmi (rovnaký vzor ako usage polia #154),
	// takže prechodový Update ho perzistuje do investigation.fallback_used.
	// Prázdne pole = explicitné `[]` (nikdy `{}` — JSON pole, nie objekt).
	FallbackUsed []byte
}

// Executor — seam vykonania investigácie. Implementuje ho agent loop (requirement
// v testoch Step 3/4 fake). Manager volá Run pre pridelené investigácie a
// podľa Outcome (err) klasifikuje ďalší krok.
type Executor interface {
	Run(ctx context.Context, in ExecutionInput) ExecutionOutcome
}

// StallClassifier — seam mapovania executor chyby na reason. Bool = či je
// chyba klasifikovateľná ako jedna zo StallReason (true) alebo neznáma chyba
// (false → defenzívne všeobecný fallback, nie retryable stall).
// Hook pre requirement (kde sa klasifikácia spresní) a requirement (reason→retry politiku).
type StallClassifier interface {
	Classify(err error) (reason StallReason, recognized bool)
}

// ErrInvestigationInProgress — 429-semantika carrier: nosí ID bežiacej
// investigácie + RetryAfter (kedy skúsiť Trigger znova). Rovnaká úloha ako
// triage.ErrInvestigationInProgress (frozen spec requirement); táto lokálna verzia
// drží investigate balík import-free — cmd adapter mapuje triage.Decision na
// túto hodnotu na rozhraní TriggerPolicy (side-effect: žiadny cyklus na
// triage z core balíka investigate).
type ErrInvestigationInProgress struct {
	// InvestigationID — id bežiacej investigácie (link-to-running, requirement M5).
	InvestigationID string
	// RetryAfter — čas do ďalšieho povoleného Trigger pokusu (zvyšok 12 h
	// okna F-208; 0 = možno skúsiť hneď pri stale ne-terminálnej investigácii).
	RetryAfter time.Duration
}

// Error — error interface reprezentácia (reťazec bez fmt importu).
func (e *ErrInvestigationInProgress) Error() string {
	return "investigation in progress: investigationID=" + e.InvestigationID +
		", retry_after=" + e.RetryAfter.String()
}

// TriggerDecision — výsledok TriggerPolicy.Allow: povoliť vytvorenie novej
// investigácie, alebo zamietnuť s carrierom prebiehajúcej práce.
type TriggerDecision struct {
	// Allow — true = Manager smie vytvoriť investigáciu (state=new→queued).
	Allow bool
	// InProgress — carrier zamietnutia (non-nil práve keď Allow=false).
	InProgress *ErrInvestigationInProgress
}

// TriggerPolicy — brána pred Trigger (frozen spec „TriggerPolicy seam,
// nil → allow"). Implementáciu dodá cmd adapter obalením triage.
// AntiRedundancyGate; v Balíku investigate je to IBA rozhranie + default
// AllowPolicy. Nil rozhranie je platný vstup = vždy povoľ (Manager
// fallbackne na AllowEveryPolicy).
type TriggerPolicy interface {
	// Allow rozhodne pre cluster, či je nová investigácia povolená.
	// allow=false + InProgress=carrier → už beží ekvivalent (429-semantika).
	Allow(ctx context.Context, clusterID string) TriggerDecision
}

// allowEveryPolicy — nil-fallback: TriggerPolicy, ktoré vždy povoľí.
// (AllowEveryPolicy je exportovaný singleton — Manager ho použije, keď caller
// nepošle politiku.)
type allowEveryPolicy struct{}

// AllowEveryPolicy — default politika „vždy povoľ" (nil TriggerPolicy ekvivalent).
// Exportovaná pre testy Step 3/4 a explicitný wiring (nil == táto hodnota).
var AllowEveryPolicy TriggerPolicy = allowEveryPolicy{}

// TriggerFunc — funkcia spustenia vyšetrovania pre klaster (adaptér z
// cmd/gnothective, obaľuje Manager.Trigger). Hodí sa do funnela ako
// `investigateTrigger` hook (frozen spec requirement): runInvestigateStage nad
// P1/P2 klastrami volá túto funkciu, nie Manager priamo (R1b: nesie band-
// derivovanú prioritu). Nil = investigate vypnuté (worker nebeží → hook sa
// neinjektuje). Vrátená chyba je len na log (duplicate guard je vo vnútri
// Triggera, nie v type):
//
//	už beží — Manager.ListByCluster guard
//	iné DB → zápis zlyhal
type TriggerFunc func(ctx context.Context, clusterID string, priority Priority) error

// Allow — always-allow implementácia seamu.
func (allowEveryPolicy) Allow(context.Context, string) TriggerDecision {
	return TriggerDecision{Allow: true}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
