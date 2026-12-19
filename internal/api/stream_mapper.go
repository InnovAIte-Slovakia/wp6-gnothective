// E-16 → SSE mapper (requirement S3, implementation_plan.md).
// Implementuje StreamEventMapper (S2 seam) pre skutočné E-16 typy investigácie:
// transformuje surové investigation_event záznamy (Seq/Type/Payload) na SSE
// `event:` mená + `data:` payload podľa vocabuláru F-602.
//
// VRSTVENIE (§4.5): api NEimportuje internal/core/investigate — rovnaký
// režim ako readapi.go, kde InvestigationRow.State je kanonický lowercase REŤAZEC
// (nie investigate.State) a žiadny api súbor (ani test) neimportuje investigate.
// Preto tu core/investigate NEdovádzame: payload-štruktúry definujeme LOKÁLNE ako
// presný zrkadlový obraz dokumentovaného JSON. Zdroj pravdy (na ktorý sa viažeme
// komentárom, nie importom): internal/core/investigate/event.go (JSON tagy + typy),
// (event types), (vocabulár + fázový reťazec)
// + §3 (matica stavov), frozen spec v2 l.50 +
// (terminálne stavy). JSON tagy lokálnych štruktúr sú zhodné so zdrojovými typmi,
// takže stream_mapper_test.go overuje round-trip proti reálnym investigate.*.Marshal()
// — ak by core zmenil tvar JSON, test drift odhalí bez toho, aby api na core závisela.
//
// REDUKCIA (frozen_spec_v2 D1): SSE vocabulár deklaruje phase/hypothesis/evidence/
// verdict/token_usage/done/error, no dnešný jediný producer (investigate.Manager)
// vysiela len inv.state_transition / inv.retry_scheduled / inv.q203_violation.
// hypothesis/evidence/verdict/token_usage = forward-compat konštanty (S4 ich
// spomenie v OpenAPI), dnes sa nevyskytujú (žiadny producer) → mapper ich
// neprodukuje; ok=false pre ne by bol mŕtvy kód, takže ich coveruje len slovník.
package api

import (
	"encoding/json"
	"time"
)

// SSE event vocabulár — jedno miesto; referuje ho S4 OpenAPI description.
const (
	// EventPhase — bežný prechod fázy (state→phase), dáta {phase,state,attempt}.
	EventPhase = "phase"
	// EventHypothesis — forward-compat: nová/aktualizovaná hypotéza (dnes bez producera).
	EventHypothesis = "hypothesis"
	// EventEvidence — forward-compat: dôkaz + excerpt + zdroj (dnes bez producera).
	EventEvidence = "evidence"
	// EventVerdict — forward-compat: PROVEN/ELIMINATED/UNRESOLVED (dnes bez producera;
	// terminál sa vysiela ako done, nie verdict — zdokumentované nižšie).
	EventVerdict = "verdict"
	// EventTokenUsage — forward-compat: spotreba tokenov (dnes bez producera).
	EventTokenUsage = "token_usage"
	// EventDone — terminál investigácie (reported/failed/canceled); po ňom S2
	// uzavrie prúd. dáta {state,attempt}.
	EventDone = "done"
	// EventError — stall/retry (inv.retry_scheduled); NIE je terminál (Recover →
	// queued retry), stream ostáva otvorený. dáta {stall_reason,next_retry_at,attempt}.
	EventError = "error"
)

// Fázový reťazec (ingest → triage → agent → verifier → report).
const (
	PhaseIngest   = "ingest"
	PhaseTriage   = "triage"
	PhaseAgent    = "agent"
	PhaseVerifier = "verifier"
	PhaseReport   = "report"
)

// E-16 typy eventov (zdroj pravdy: internal/core/investigate/event.go, prefix "inv.").
// Lokálne reťazcové konštanty (nie import enumov): api nepozná investigate, berie
// typ ako kanonický reťazec — rovnaký princíp ako raw string State v readapi.go.
const (
	eventTypeStateTransition = "inv.state_transition"
	eventTypeRetryScheduled  = "inv.retry_scheduled"
	eventTypeQ203Violation   = "inv.q203_violation"
)

// streamTransitionPayload — lokálny zrkadlový obraz investigate.TransitionPayload
// (investigate/event.go). JSON tagy zhodné so zdrojom (from/to/attempt/reason),
// aby round-trip test odhalil drift; From/To ako reťazec (nie investigate.State),
// lebo api berie stav ako kanonický text.
type streamTransitionPayload struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Attempt int    `json:"attempt"`
	Reason  string `json:"reason,omitempty"`
}

// streamRetryPayload — lokálny zrkadlový obraz investigate.RetryPayload
// (investigate/event.go): crash-safe plán ďalšieho pokusu (next_retry_at).
type streamRetryPayload struct {
	NextRetryAt time.Time `json:"next_retry_at"`
	Reason      string    `json:"reason"`
	Attempt     int       `json:"attempt"`
}

// stateTerminal — množina terminálnych stavov {reported, failed, canceled}
// (frozen spec v2 l.50 +; zodpovedá investigate.State.Terminal).
// closed je housekeeping po reported (FALSE, nie terminál) a stalled je
// retryable (FALSE) — zámerne NIE podľa chybného 000005:5 SQL komentára.
var stateTerminal = map[string]bool{
	"reported": true,
	"failed":   true,
	"canceled": true,
}

// statePhase — E-04 stav → fáza reťazca. Päť happy-path stavov
// mapuje na päť fáz; reported+closed → report (report je cieľ reťazca).
// stalled/failed/canceled NIE sú súčasťou lineárneho reťazca → fáza = názov
// stavu (dokumentovaný fallback: divákovi sa zobrazia pod vlastným menom, nie
// ako jedna z piatich fáz). Neznámy stav (cudzia hodnota z DB) → tiež názov stavu.
var statePhase = map[string]string{
	"new":           PhaseIngest,
	"queued":        PhaseTriage,
	"investigating": PhaseAgent,
	"verifying":     PhaseVerifier,
	"reported":      PhaseReport,
	"closed":        PhaseReport,
	"stalled":       "stalled",  // fallback: mimo reťazca (retryable)
	"failed":        "failed",   // fallback: terminál; phase sa už nevysiela (ide ako done)
	"canceled":      "canceled", // fallback: terminál; phase sa už nevysiela (ide ako done)
}

// statePhaseOf — stav na fázu; neznámy stav vráti jeho vlastný názov (defenzívny
// default, nie panic — cudzia hodnota z event logu).
func statePhaseOf(state string) string {
	if p, ok := statePhase[state]; ok {
		return p
	}
	return state
}

// streamEventMapper — S3 skutočný mapper (E-16 → SSE vocabulár). Neprenáša stav,
// len transformuje typ+payload na SSE meno/dáta a určuje terminál.
type streamEventMapper struct{}

// NewStreamEventMapper — zostaví skutočný E-16→SSE mapper (S3).
func NewStreamEventMapper() StreamEventMapper { return streamEventMapper{} }

// Map — record → (SSE meno, data, ok). ok=false = event sa dnes nemapuje
// (forward-compat typ alebo watch-dog alert) a S2 ho PRESKOČÍ (heartbeat drží
// liveness). Poradie: najprv JSON rozbalenie (neplatné = preskoč, robustnosť),
// potom klasifikácia podľa typu.
func (streamEventMapper) Map(rec StreamEventRecord) (string, []byte, bool) {
	switch rec.Type {
	case eventTypeStateTransition:
		p, err := unmarshalTransition(rec.Payload)
		if err != nil {
			return "", nil, false // robustnosť: neplatný JSON payload → preskoč
		}
		if stateTerminal[p.To] {
			// Terminál → done. dáta {state, attempt}. Verdict (PROVEN/…) zostáva
			// forward-compat: jeho lookup by vyžadoval investigation report detail
			// ( InvestigationReadProvider.GetReport ), čo je iný seam než tento
			// eventový prúd; dnes ho sem mapper NEdopája (zdokumentované v result).
			data, _ := json.Marshal(doneData{State: p.To, Attempt: p.Attempt})
			return EventDone, data, true
		}
		// Netradičný prechod → phase (stav → fáza reťazca).
		data, _ := json.Marshal(phaseData{Phase: statePhaseOf(p.To), State: p.To, Attempt: p.Attempt})
		return EventPhase, data, true
	case eventTypeRetryScheduled:
		p, err := unmarshalRetry(rec.Payload)
		if err != nil {
			return "", nil, false // robustnosť: neplatný JSON payload → preskoč
		}
		// Stall/retry → error, ale NIE terminál: Recover z neho derivuje wakeup a
		// investigácia pokračuje (queued retry), takže stream ostáva otvorený.
		data, _ := json.Marshal(errorData{
			StallReason: p.Reason,
			NextRetryAt: p.NextRetryAt.UTC().Format(time.RFC3339),
			Attempt:     p.Attempt,
		})
		return EventError, data, true
	case eventTypeQ203Violation:
		// Q-203 watch-dog alert (neterminálny stav > 24 h) je mimo SSE vocabulára
		// F-602 (frozen_spec_v2 D1): nemá konzumenta v SSE, takže ok=false (skip).
		return "", nil, false
	default:
		// Neznámy typ eventu (cudzia hodnota / budúci forward-compat typ) → skip.
		return "", nil, false
	}
}

// IsTerminal — true IBA pre terminálny state_transition (To ∈ {reported,failed,
// canceled} → done event), po ktorom S2 uzavrie prúd. error (retry_scheduled)
// NIE je terminál (stream ostáva, recovery možná) a phase NIE je terminál —
// toto je korekcia voči S2 identity defaultu (kde done/error = terminál).
func (streamEventMapper) IsTerminal(rec StreamEventRecord) bool {
	if rec.Type != eventTypeStateTransition {
		return false
	}
	p, err := unmarshalTransition(rec.Payload)
	if err != nil {
		return false // neplatný payload → defenzívne „nie terminál" (neuzavrie prúd)
	}
	return stateTerminal[p.To]
}

// phaseData — telo `phase` eventu: {phase, state, attempt}.
type phaseData struct {
	Phase   string `json:"phase"`
	State   string `json:"state"`
	Attempt int    `json:"attempt"`
}

// doneData — telo `done` eventu: {state, attempt} (verdict forward-compat).
type doneData struct {
	State   string `json:"state"`
	Attempt int    `json:"attempt"`
}

// errorData — telo `error` eventu: {stall_reason, next_retry_at, attempt}.
type errorData struct {
	StallReason string `json:"stall_reason"`
	NextRetryAt string `json:"next_retry_at"`
	Attempt     int    `json:"attempt"`
}

func unmarshalTransition(b []byte) (streamTransitionPayload, error) {
	var p streamTransitionPayload
	err := json.Unmarshal(b, &p)
	return p, err
}

func unmarshalRetry(b []byte) (streamRetryPayload, error) {
	var p streamRetryPayload
	err := json.Unmarshal(b, &p)
	return p, err
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
