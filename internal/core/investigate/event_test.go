package investigate

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestEventTypesNamespacedUnique — tri typy sú navzájom rozdielne, neprázdne
// a nesú dokumentovaný „inv." namespace prefix (ochrana pred kolíziami).
func TestEventTypesNamespacedUnique(t *testing.T) {
	types := []string{EventTypeStateTransition, EventTypeRetryScheduled, EventTypeQ203Violation}
	seen := map[string]bool{}
	for _, ty := range types {
		if ty == "" {
			t.Errorf("typ eventu je prázdny reťazec")
		}
		if !strings.HasPrefix(ty, "inv.") {
			t.Errorf("typ %q nemá namespace prefix inv.", ty)
		}
		if seen[ty] {
			t.Errorf("duplicitný typ eventu: %q", ty)
		}
		seen[ty] = true
	}
	if len(types) != 3 {
		t.Errorf("celkový počet typov = %d, want 3", len(types))
	}
}

// TestKnownEventType — KnownEventType rozpozná vlastné typy a odmietne cudzie.
func TestKnownEventType(t *testing.T) {
	for _, ty := range []string{EventTypeStateTransition, EventTypeRetryScheduled, EventTypeQ203Violation} {
		if !KnownEventType(ty) {
			t.Errorf("KnownEventType(%q) = false, want true", ty)
		}
	}
	for _, bad := range []string{"", "state_transition", "retry", "inv.unknown", "ev_1"} {
		if KnownEventType(bad) {
			t.Errorf("KnownEventType(%q) = true, want false", bad)
		}
	}
}

// TestTransitionPayloadRoundTrip — JSON encode→decode vráti rovnakú hodnotu
// (payload je nosič dát pre state_transition event, crash-safe).
func TestTransitionPayloadRoundTrip(t *testing.T) {
	p := TransitionPayload{From: StateQueued, To: StateInvestigating, Attempt: 2, Reason: "stall_recovery"}
	b, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	got, err := UnmarshalTransitionPayload(b)
	if err != nil {
		t.Fatalf("UnmarshalTransitionPayload() = %v", err)
	}
	if got.From != p.From || got.To != p.To || got.Attempt != p.Attempt || got.Reason != p.Reason {
		t.Errorf("round-trip rozdiel: got %+v, want %+v", got, p)
	}
	// JSON kľúče podľa dohody: from,to,attempt,reason (snake/camel rešpektované).
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	for _, k := range []string{"from", "to", "attempt", "reason"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("JSON payload chýba kľúč %q: %s", k, string(b))
		}
	}
}

// TestTransitionPayloadOmitsEmptyReason — omitempty vynechá prázdny reason a
// dekódovanie ho vráti ako „". From/To/Attempt ostanú prítomné.
func TestTransitionPayloadOmitsEmptyReason(t *testing.T) {
	p := TransitionPayload{From: StateReported, To: StateClosed, Attempt: 1}
	b, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	if strings.Contains(string(b), `"reason"`) {
		t.Errorf("prázdny Reason mal byť vynechaný (omitempty), payload: %s", string(b))
	}
	got, err := UnmarshalTransitionPayload(b)
	if err != nil {
		t.Fatalf("Unmarshal() = %v", err)
	}
	if got.Reason != "" {
		t.Errorf("Reason po dekódovaní = %q, want prázdne", got.Reason)
	}
	if !strings.Contains(string(b), `"from"`) || !strings.Contains(string(b), `"attempt"`) {
		t.Errorf("payload prišiel o from/attempt: %s", string(b))
	}
}

// TestRetryPayloadRoundTrip — RetryPayload: next_retry_at prechádza round-trip
// (time.Time porovnanie cez Equal), reason + attempt tiež.
func TestRetryPayloadRoundTrip(t *testing.T) {
	ts := time.Date(2026, 9, 6, 12, 30, 15, 123456789, time.UTC)
	p := RetryPayload{NextRetryAt: ts, Reason: "llm_unavailable", Attempt: 2}
	b, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	if !strings.Contains(string(b), `"next_retry_at"`) {
		t.Errorf("retry payload chýba next_retry_at: %s", string(b))
	}
	got, err := UnmarshalRetryPayload(b)
	if err != nil {
		t.Fatalf("UnmarshalRetryPayload() = %v", err)
	}
	if !got.NextRetryAt.Equal(ts) {
		t.Errorf("NextRetryAt = %v, want %v", got.NextRetryAt, ts)
	}
	if got.Reason != p.Reason || got.Attempt != p.Attempt {
		t.Errorf("round-trip rozdiel: got %+v, want %+v", got, p)
	}
}

// TestTransitionPayloadJSONKeys — aserzia presných JSON kľúčov pre obe payload
// štruktúry (dokumentovaný kontrakt carry: snake_case next_retry_at).
func TestTransitionPayloadJSONKeys(t *testing.T) {
	tb, _ := TransitionPayload{From: StateNew, To: StateQueued, Attempt: 1, Reason: "trigger"}.Marshal()
	rb, _ := RetryPayload{NextRetryAt: time.Unix(0, 0), Reason: "x", Attempt: 1}.Marshal()
	var tm, rm map[string]any
	_ = json.Unmarshal(tb, &tm)
	_ = json.Unmarshal(rb, &rm)
	wantT := map[string]bool{"from": true, "to": true, "attempt": true}
	for k := range wantT {
		if _, ok := tm[k]; !ok {
			t.Errorf("TransitionPayload JSON nemá kľúč %q (mal by mať)", k)
		}
	}
	if _, ok := rm["next_retry_at"]; !ok {
		t.Errorf("RetryPayload JSON nemá kľúč next_retry_at (mal by mať)")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
