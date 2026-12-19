// E-16 → SSE mapper (requirement S3) — unit testy.
//
// Testy v balíku api, takže siahajú priamo na neexportované polia/helper-y.
// import internal/core/investigate je TU (test) zámerne: produkuje SKUTOČNÝ
// JSON payloadov (investigate.TransitionPayload.Marshal / RetryPayload.Marshal),
// čím overujeme, že lokálne zrkadlové štruktúry mappera presne zodpovedajú
// core kontraktu (round-trip). Samotný mapper (stream_mapper.go) investigate
// NEimportuje — api vrstva ostáva bez závislosti na core stave (readapi.go princíp).
package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// decodeData — `data:` JSON telo eventu do mapy (overujeme kľúče ako na drôte).
func decodeData(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("data nie je platný JSON: %v (%s)", err, data)
	}
	return m
}

// transitionRec — zostaví StreamEventRecord pre state_transition z reálneho
// investigate JSON (To je cieľový stav; From/Attempt doplnené).
func transitionRec(to, from investigate.State, attempt int) StreamEventRecord {
	b, _ := investigate.TransitionPayload{From: from, To: to, Attempt: attempt}.Marshal()
	return StreamEventRecord{Seq: 1, Type: investigate.EventTypeStateTransition, Payload: b}
}

// phase mapping všetkých E-04 stavov: happy-path → phase (správná fáza),
// terminály {reported,failed,canceled} → done + IsTerminal; closed/stalled →
// nie terminál (phase).
func TestStreamMapper_PhaseAndTerminalAllStates(t *testing.T) {
	cases := []struct {
		to           investigate.State
		wantEvent    string
		wantPhase    string // "" ak čakáme done (fáza sa v done date nevysiela)
		wantTerminal bool
	}{
		{investigate.StateNew, EventPhase, PhaseIngest, false},
		{investigate.StateQueued, EventPhase, PhaseTriage, false},
		{investigate.StateInvestigating, EventPhase, PhaseAgent, false},
		{investigate.StateVerifying, EventPhase, PhaseVerifier, false},
		{investigate.StateReported, EventDone, "", true},
		{investigate.StateClosed, EventPhase, PhaseReport, false},
		{investigate.StateStalled, EventPhase, "stalled", false},
		{investigate.StateFailed, EventDone, "", true},
		{investigate.StateCanceled, EventDone, "", true},
	}
	m := NewStreamEventMapper()
	for _, c := range cases {
		t.Run(string(c.to), func(t *testing.T) {
			rec := transitionRec(c.to, investigate.StateQueued, 2)
			name, data, ok := m.Map(rec)
			if !ok {
				t.Fatalf("Map ok=false, čakáme true pre stav %s", c.to)
			}
			if name != c.wantEvent {
				t.Errorf("event = %q, chceme %q (stav %s)", name, c.wantEvent, c.to)
			}
			if m.IsTerminal(rec) != c.wantTerminal {
				t.Errorf("IsTerminal = %v, chceme %v (stav %s)", m.IsTerminal(rec), c.wantTerminal, c.to)
			}
			if c.wantEvent == EventPhase {
				d := decodeData(t, data)
				if got, _ := d["phase"].(string); got != c.wantPhase {
					t.Errorf("phase = %q, chceme %q (stav %s)", got, c.wantPhase, c.to)
				}
				// state + attempt prítomné v phase date
				if got, _ := d["state"].(string); got != string(c.to) {
					t.Errorf("state = %q, chceme %q", got, c.to)
				}
				if got, ok := d["attempt"].(float64); !ok || int(got) != 2 {
					t.Errorf("attempt = %v, chceme 2", d["attempt"])
				}
			}
		})
	}
}

// retry_scheduled → error event so správnymi dátami; IsTerminal=false (stream
// ostáva otvorený, recovery možná).
func TestStreamMapper_RetryScheduled(t *testing.T) {
	m := NewStreamEventMapper()
	at := time.Date(2026, 9, 16, 14, 30, 0, 0, time.UTC)
	b, _ := investigate.RetryPayload{NextRetryAt: at, Reason: "budget_tokens", Attempt: 2}.Marshal()
	rec := StreamEventRecord{Seq: 5, Type: investigate.EventTypeRetryScheduled, Payload: b}

	name, data, ok := m.Map(rec)
	if !ok {
		t.Fatalf("Map ok=false, čakáme true pre retry_scheduled")
	}
	if name != EventError {
		t.Errorf("event = %q, chceme %q", name, EventError)
	}
	if m.IsTerminal(rec) {
		t.Errorf("retry_scheduled je terminál; má byť false (stream ostáva)")
	}
	d := decodeData(t, data)
	if got, _ := d["stall_reason"].(string); got != "budget_tokens" {
		t.Errorf("stall_reason = %q, chceme budget_tokens", got)
	}
	if got, _ := d["next_retry_at"].(string); got != "2026-09-16T14:30:00Z" {
		t.Errorf("next_retry_at = %q, chceme 2026-09-16T14:30:00Z (RFC3339 UTC)", got)
	}
	if got, ok := d["attempt"].(float64); !ok || int(got) != 2 {
		t.Errorf("attempt = %v, chceme 2", d["attempt"])
	}
}

// Round-trip: reálny investigate JSON → mapper → dáta; overenie, že lokálne
// štruktúry presne zrkadlia core contract (drift guard).
func TestStreamMapper_RoundTripAgainstCore(t *testing.T) {
	m := NewStreamEventMapper()

	// state_transition: investigating → verifying (netradiálny, non-terminal)
	tp := investigate.TransitionPayload{From: investigate.StateInvestigating, To: investigate.StateVerifying, Attempt: 1, Reason: "executor_success"}
	b, err := tp.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	name, data, ok := m.Map(StreamEventRecord{Type: investigate.EventTypeStateTransition, Payload: b})
	if !ok || name != EventPhase {
		t.Fatalf("Map = (%q, ok=%v), chceme phase/true", name, ok)
	}
	d := decodeData(t, data)
	if d["phase"] != PhaseVerifier || d["state"] != "verifying" {
		t.Errorf("round-trip phase data = %v, chceme phase=verifier state=verifying", d)
	}

	// retry_scheduled round-trip
	rp := investigate.RetryPayload{NextRetryAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Reason: "llm_unavailable", Attempt: 3}
	rb, _ := rp.Marshal()
	name, data, ok = m.Map(StreamEventRecord{Type: investigate.EventTypeRetryScheduled, Payload: rb})
	if !ok || name != EventError {
		t.Fatalf("Map = (%q, ok=%v), chceme error/true", name, ok)
	}
	d = decodeData(t, data)
	if d["stall_reason"] != "llm_unavailable" || d["next_retry_at"] != "2026-01-02T03:04:05Z" {
		t.Errorf("round-trip error data = %v, chceme stall_reason=llm_unavailable next_retry_at=2026-01-02T03:04:05Z", d)
	}
}

// Skip prípady: q203_violation (watch-dog mimo vocab) + neznámy typ → ok=false.
func TestStreamMapper_Skips(t *testing.T) {
	m := NewStreamEventMapper()
	cases := []struct {
		name string
		typ  string
	}{
		{"q203_violation", investigate.EventTypeQ203Violation},
		{"neznámy typ", "inv.neuro_transition"},
		{"holý state_transition bez prefixu", "state_transition"},
		{"prázdny typ", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, ok := m.Map(StreamEventRecord{Seq: 1, Type: c.typ, Payload: []byte(`{}`)})
			if ok {
				t.Errorf("Map ok=true pre typ %q, čakáme false (skip)", c.typ)
			}
			if m.IsTerminal(StreamEventRecord{Type: c.typ, Payload: []byte(`{}`)}) {
				t.Errorf("IsTerminal=true pre skip typ %q, čakáme false", c.typ)
			}
		})
	}
}

// Robustnosť: neplatný JSON payload pre známy typ → ok=false (nie panic).
func TestStreamMapper_InvalidJSON(t *testing.T) {
	m := NewStreamEventMapper()
	garbage := []byte(`{not valid json`)
	if _, _, ok := m.Map(StreamEventRecord{Type: investigate.EventTypeStateTransition, Payload: garbage}); ok {
		t.Errorf("state_transition s neplatným JSON: ok=true, čakáme false")
	}
	if _, _, ok := m.Map(StreamEventRecord{Type: investigate.EventTypeRetryScheduled, Payload: garbage}); ok {
		t.Errorf("retry_scheduled s neplatným JSON: ok=true, čakáme false")
	}
	// neplatný payload → defenzívne „nie terminál" (neuzavrie prúd naslepo)
	if m.IsTerminal(StreamEventRecord{Type: investigate.EventTypeStateTransition, Payload: garbage}) {
		t.Errorf("neplatný payload je terminál; má byť false")
	}
}

// Vocabulár konštanty sú neprázdne a jedinečné (single-source-of-truth guard
// pre S4 OpenAPI description).
func TestStreamMapper_VocabConstants(t *testing.T) {
	names := []string{EventPhase, EventHypothesis, EventEvidence, EventVerdict, EventTokenUsage, EventDone, EventError}
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" {
			t.Errorf("prázdna vocab konštanta")
		}
		if seen[n] {
			t.Errorf("duplicitná vocab konštanta: %q", n)
		}
		seen[n] = true
	}
	// done/error sú terminál-sémantika, ostatné nie
	if EventDone == EventError {
		t.Errorf("done a error sú rovnaká konštanta")
	}
}

// Fázové konštanty reťazca: päť dokumentovaných fáz.
func TestStreamMapper_PhaseConstants(t *testing.T) {
	phases := []string{PhaseIngest, PhaseTriage, PhaseAgent, PhaseVerifier, PhaseReport}
	seen := map[string]bool{}
	for _, p := range phases {
		if p == "" || seen[p] {
			t.Errorf("chybná fázová konštanta: %q", p)
		}
		seen[p] = true
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
