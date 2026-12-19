// DefaultStallClassifier (requirement F-301 retry/stall normatíva, §2.3:224–225).
// Konkrétna implementácia seamu StallClassifier (manager_types.go): mapuje
// typované chyby exekúcie (requirement budget, requirement agentloop, requirement semaphore) na
// StallReason. Neznáma chyba → ("", false) = legacy cesta (manager: priamy
// failed bez retry, aby cudzia chyba neotvorila drahý auto-retry).
//
// Layering bez cyklu: DefaultStallClassifier je v balíku investigate a NEmôže
// importovať agentloop (agentloop už importuje investigate pre
// ExecutionInput/BudgetGuard → bol by cyklus core→core). Rozpoznanie agentloop
// chýb preto ide cez StallReasoner seam (rozhranie deklarované v tomto balíku):
// agentloopové typované sentinelly implementujú StallReason() (one-way import
// agentloop→investigate, stačí im typ StallReason), takže errors.As nájde
// implementora v chain BEZ spätného importu investigate→agentloop.
package investigate

import "errors"

// StallReasoner — jednoúčelový seam pre mapovanie executor chýb na StallReason
// bez cyklu core→core. Implementujú ho typované chyby balíka agentloop
// (ErrProtocolError, ErrLLMUnavailable, ErrDatasourceUnavailable, ErrToolUnknown,
// ErrToolFailed, ErrRefetchUnavailable, ErrLoopTurnCap, ErrInvalidEnvelope):
// každá vie sama povedať svoj normatívny StallReason. DefaultStallClassifier ich
// rozozná cez errors.As (nie cez import agentloop).
type StallReasoner interface {
	StallReason() StallReason
}

// DefaultStallClassifier — konkrétny klasifikátor (requirement). Poradie vetvenia
// (1) StallReasoner (agentloop chyby: llm/protocol/datasource/tool/loopcap),
// (2) investigate-native budget sentinelly (requirement)
// (3) *ErrAgentStepLimit → step_limit,
// (4) *ErrSlotWaitTimeout → budget_wall.
// Inak → ("", false) = neuznaná chyba (priamy failed, nie retryable).
type DefaultStallClassifier struct{}

// Classify — mapuj chybu na StallReason + či je rozpoznaná (retryable stall).
// Nil chyba → neuznaná (obrana).
func (DefaultStallClassifier) Classify(err error) (StallReason, bool) {
	if err == nil {
		return "", false
	}
	// 1. agentloop/executor typované chyby (StallReasoner): llm/protocol/
	// datasource/tool/loopcap. errors.As nájde implementora v chain.
	var sr StallReasoner
	if errors.As(err, &sr) {
		return sr.StallReason(), true
	}
	// 2. investigate-native budget sentinelly (requirement, priama zhoda typu).
	switch {
	case errors.Is(err, ErrBudgetTokens):
		return StallReasonBudgetTokens, true
	case errors.Is(err, ErrBudgetCalls):
		return StallReasonBudgetCalls, true
	case errors.Is(err, ErrBudgetWall):
		return StallReasonBudgetWall, true
	}
	// 3. vyčerpaný per-agent step limit (review finding AK-1): po unifikácii
	// LeadMaxSteps/TurnCap s GNOT_BUDGET_CALLS je to VLASTNÝ dôvod 'step_limit',
	// nie budget_calls — shared pool nebol vyčerpaný, zastavil per-agent guard
	// (vrátane call_agent sub-limitu; What sa nerozlišuje). Retry s čerstvým
	// budgetom resetuje počítadlá → retryable.
	var stepLim *ErrAgentStepLimit
	if errors.As(err, &stepLim) {
		return StallReasonStepLimit, true
	}
	// 4. slot wait ceiling (P1 semaphore): wall-clock čakanie bránilo pokusu →
	// budget_wall (defenzívny 1 h backoff, konzistentný s budget_*).
	var slotErr *ErrSlotWaitTimeout
	if errors.As(err, &slotErr) {
		return StallReasonBudgetWall, true
	}
	// Neuznaná chyba → legacy cesta: manager doStall ide priamo do failed
	// (nie retryable), aby cudzí error neotvoril drahý auto-retry.
	return "", false
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
