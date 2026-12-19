// investigation_event typy a JSON payload-y (requirement
// F-301, §2.3).
//
// Účel: definovať hodnoty stĺpca „type" a nosné JSON štruktúry pre
// investigation_event riadky, ktoré manager (Step 3) appends pri každom
// prechode. Payload ridge (next_retry_at, retry stratégia) sa ukladá do
// jsonb payload stĺpca — to robí plán retry crash-safe BEZ novej migrácie
// (frozen spec l.48,64,66): po reštarte Recover() derivationuje wakeup z
// posledného eventu, nie z pamäte (= kill -9 bezpečné).
//
// Mená typov nesú prefix „inv." zámerne: eliminuje kolízie s ostatnými
// tabuľkami eventual routing (§2.8 telemetria: gnothective_ prefix
// tu analogický namespace prefix pre typy eventov). Rozhodnutie (vybrať
// raz, dokumentovať): typy sú inv.state_transition, inv.retry_scheduled,
// inv.q203_violation — nie holé „state_transition" atď.
package investigate

import (
	"encoding/json"
	"time"
)

// Typy investigation_event pre stĺpec „type" (namespace „inv." prefix).
const (
	// EventTypeStateTransition — každý prechod stavu v matici (seq = LastSeq+1,
	// payload = TransitionPayload).
	EventTypeStateTransition = "inv.state_transition"
	// EventTypeRetryScheduled — naplánovanie retry po stall (payload =
	// RetryPayload s next_retry_at + zjitrovaným oneskorením).
	EventTypeRetryScheduled = "inv.retry_scheduled"
	// EventTypeQ203Violation — Q-203 alert: neterminálny stav > 24 h
	// (frozen spec l.67); payload voľný (detaily alertu), zatiaľ len typ.
	EventTypeQ203Violation = "inv.q203_violation"
)

// TransitionPayload — carrier pre EventTypeStateTransition. Umožňuje
// auditovať kto/kam/prečo prešiel aj bezJOIN-u na investigation riadok.
type TransitionPayload struct {
	From    State `json:"from"`
	To      State `json:"to"`
	Attempt int   `json:"attempt"`
	// Reason — ľudský dôvod prechodu (napr. „executor_success",
	// „stall_recovery", „operator_cancel"); voliteľný pre housekeeping.
	Reason string `json:"reason,omitempty"`
}

// RetryPayload — carrier pre EventTypeRetryScheduled: crash-safe plán ďalšieho
// pokusu. next_retry_at = teraz + WithJitter(DelayFor(reason)); attempt =
// číslo ďalšieho pokusu (1-indexované, max 2 auto-retry → attempt ≤ 3).
type RetryPayload struct {
	NextRetryAt time.Time `json:"next_retry_at"`
	Reason      string    `json:"reason"`
	Attempt     int       `json:"attempt"`
}

// Marshal — Encode TransitionPayload do JSON (payload jsonb carrier;
// chyba = len neplatná štruktúra, nie prevádzkový stav).
func (p TransitionPayload) Marshal() ([]byte, error) {
	return json.Marshal(p)
}

// Marshal — Encode RetryPayload do JSON.
func (p RetryPayload) Marshal() ([]byte, error) {
	return json.Marshal(p)
}

// UnmarshalTransitionPayload — dekódovanie payloadu späť (Round-trip +
// crash-recovery: Recover číta next_retry_at z tohto JSON).
func UnmarshalTransitionPayload(b []byte) (TransitionPayload, error) {
	var p TransitionPayload
	err := json.Unmarshal(b, &p)
	return p, err
}

// UnmarshalRetryPayload — dekódovanie retry payloadu späť.
func UnmarshalRetryPayload(b []byte) (RetryPayload, error) {
	var p RetryPayload
	err := json.Unmarshal(b, &p)
	return p, err
}

// KnownEventType — či je reťazec známym typom eventu (obrana: cudzia
// hodnota z event logu). Používa sa pri Recover validácii.
func KnownEventType(t string) bool {
	switch t {
	case EventTypeStateTransition, EventTypeRetryScheduled, EventTypeQ203Violation:
		return true
	default:
		return false
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
