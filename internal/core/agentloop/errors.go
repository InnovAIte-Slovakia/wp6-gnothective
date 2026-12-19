// Typované sentinely balíka agentloop (requirement F-304:100–102
// §2.3:229–241). Umožňujú StallClassifier (requirement) rozpoznať dôvod
// stallu cez errors.As (StallReasoner seam) a zároveň držia agentloop balík
// import-free voči store/config/cmd (D5 layering).
//
// ČISTÉ core jadro: stdlib-only. Jediný core-sibling import je investigate
// (pre typy ExecutionInput/ExecutionOutcome/BudgetGuard — seam, ktorý tento
// balík implementuje) a StallReason (pre StallReasoner metódu — one-way import,
// žiadny cyklus: investigate NEimportuje agentloop, len deklaruje rozhranie).
package agentloop

import (
	"fmt"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// Sentinelly chýb exekučnej slučky. Exportované, aby ich requirement (StallClassifier)
// a cmd wiring mohli mapovať na StallReason. Každý sentinel je typizovaná
// štruktúra implementujúca investigate.StallReasoner (metóda StallReason()) —
// to umožní DefaultStallClassifier (investigate) rozpoznať dôvod cez errors.As
// BEZ toho, aby investigate importoval agentloop (inak by bol cyklus core→core,
// keďže agentloop už importuje investigate pre ExecutionInput/BudgetGuard).
var (
	// ErrProtocolError — model dodal nevalidný JSON aj po jednom repaire
	// (→ StallReason protocol_error).
	ErrProtocolError = errProtocolError{}
	// ErrLLMUnavailable — transportová chyba LLM klientu (sieť/timeout/5xx).
	ErrLLMUnavailable = errLLMUnavailable{}
	// ErrDatasourceUnavailable — datasource (nástroj) neodpovedal.
	ErrDatasourceUnavailable = errDatasourceUnavailable{}
	// ErrToolUnknown — ToolRunner nepozná nástroj z tool_call (read-only whitelist).
	ErrToolUnknown = errToolUnknown{}
	// ErrToolFailed — nástroj zlyhal (read-only whitelist execution error).
	ErrToolFailed = errToolFailed{}
	// ErrRefetchUnavailable — refetch_evidence nástroj nie je dostupný
	// (EvidenceFetcher port je nil).
	ErrRefetchUnavailable = errRefetchUnavailable{}
	// ErrLoopTurnCap — lead prekročil hard strop krokov slučky bez final_report
	// (bezpečnosť proti nekonečnej slučke netoolových akcií; lead tool_call
	// slučku ukončí skôr cez guard AccountCall → *investigate.ErrAgentStepLimit).
	ErrLoopTurnCap = errLoopTurnCap{}
	// ErrSubAgentToolForbidden — sub-agent emitujúci call_agent alebo iný
	// non-whitelisted nástroj = HARD ERROR terminujúci sub-agenta (lead dostane
	// tool_error a pokračuje; fork-bomb guard, F-305).
	ErrSubAgentToolForbidden = errSubAgentToolForbidden{}
)

// errProtocolError — StallReasoner: protocol_error.
type errProtocolError struct{}

func (errProtocolError) Error() string {
	return "agentloop: protocol error: model returned invalid JSON after one repair"
}

func (errProtocolError) StallReason() investigate.StallReason {
	return investigate.StallReasonProtocolError
}

// errLLMUnavailable — StallReasoner: llm_unavailable.
type errLLMUnavailable struct{}

func (errLLMUnavailable) Error() string { return "agentloop: LLM unavailable" }

func (errLLMUnavailable) StallReason() investigate.StallReason {
	return investigate.StallReasonLLMUnavailable
}

// errDatasourceUnavailable — StallReasoner: datasource_unavailable.
type errDatasourceUnavailable struct{}

func (errDatasourceUnavailable) Error() string { return "agentloop: datasource unavailable" }

func (errDatasourceUnavailable) StallReason() investigate.StallReason {
	return investigate.StallReasonDatasourceUnavailable
}

// errToolUnknown — StallReasoner: datasource_unavailable (nástroj neznámy).
type errToolUnknown struct{}

func (errToolUnknown) Error() string { return "agentloop: unknown tool" }

func (errToolUnknown) StallReason() investigate.StallReason {
	return investigate.StallReasonDatasourceUnavailable
}

// errToolFailed — StallReasoner: datasource_unavailable (nástroj zlyhal).
type errToolFailed struct{}

func (errToolFailed) Error() string { return "agentloop: tool failed" }

func (errToolFailed) StallReason() investigate.StallReason {
	return investigate.StallReasonDatasourceUnavailable
}

// errRefetchUnavailable — StallReasoner: datasource_unavailable (refetch nil).
type errRefetchUnavailable struct{}

func (errRefetchUnavailable) Error() string {
	return "agentloop: refetch unavailable: no EvidenceFetcher"
}

func (errRefetchUnavailable) StallReason() investigate.StallReason {
	return investigate.StallReasonDatasourceUnavailable
}

// errLoopTurnCap — StallReasoner: protocol_error (lead neskončil final_report).
type errLoopTurnCap struct{}

func (errLoopTurnCap) Error() string {
	return "agentloop: loop turn cap reached without final_report"
}

func (errLoopTurnCap) StallReason() investigate.StallReason {
	return investigate.StallReasonProtocolError
}

// errSubAgentToolForbidden — StallReasoner: protocol_error (sub-agent porušil
// whitelist; hard error terminuje sub-agenta, lead pokračuje — do investigation
// outcome sa NEdostane, takže reason je len pre konzistentnosť taxonómie).
type errSubAgentToolForbidden struct {
	Type string
	Tool string
}

func (e errSubAgentToolForbidden) Error() string {
	return "agentloop: sub-agent " + e.Type + " attempted forbidden tool " + e.Tool
}

func (e errSubAgentToolForbidden) StallReason() investigate.StallReason {
	return investigate.StallReasonProtocolError
}

// ErrInvalidEnvelope — nevalidná modelová odpoveď: porušená JSON schéma,
// neznáma akcia, alebo chýbajúce povinné pole (tool_call bez tool, finding
// bez textu, final_report bez root_cause.statement). Nesie názov porušeného
// poľa pre diagnostiku; používa sa aj ako príčina repairu (jedna oprava).
//
// StallReason: nevalidná obálka je protocol_error (po druhom invalidnom JSON
// vracia slučka priamo ErrProtocolError; táto štruktúra je stav po prvom).
type ErrInvalidEnvelope struct {
	Field  string
	Detail string
}

// Error — reťaz chyby (Field + voliteľný Detail).
func (e *ErrInvalidEnvelope) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("agentloop: invalid envelope field %q: %s", e.Field, e.Detail)
	}
	return fmt.Sprintf("agentloop: invalid envelope field %q", e.Field)
}

// StallReason — nevalidná obálka = protocol_error (klasifikovateľné requirement).
func (e *ErrInvalidEnvelope) StallReason() investigate.StallReason {
	return investigate.StallReasonProtocolError
}

// wrapLLM — transportovú chybu LLM klientu zabalí pod ErrLLMUnavailable
// (klasifikovateľné llm_unavailable). Zachováva príčinu (%w).
func wrapLLM(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %v", ErrLLMUnavailable, err)
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
