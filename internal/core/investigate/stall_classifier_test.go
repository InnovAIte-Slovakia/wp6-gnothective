// DefaultStallClassifier + DelayFor testy (requirement). Externý test
// balík (investigate_test) — aby mohol importovať agentloop a testovať mapovanie
// jeho typovaných sentinellov na StallReason (investigate→agentloop by bol cyklus
// v produkčnom kóde; v teste je one-way import agentloop→investigate v poriadku).
package investigate_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestDefaultStallClassifier_Table: každá typovaná sentinela + zabalené varianty
// (fmt.Errorf("%w")) → očakávaný StallReason + recognized. Neznáma/generická
// chyba → ("", false).
func TestDefaultStallClassifier_Table(t *testing.T) {
	agentStep := &investigate.ErrAgentStepLimit{Agent: investigate.LeadAgent, Limit: 30}
	callAgentStep := &investigate.ErrAgentStepLimit{Agent: investigate.LeadAgent, Limit: 10, What: "call_agent"}
	slotErr := &investigate.ErrSlotWaitTimeout{Priority: investigate.PrioP1, Ceiling: 20 * time.Minute}

	cases := []struct {
		name       string
		err        error
		wantReason investigate.StallReason
		wantOK     bool
	}{
		// agentloop sentinelly (StallReasoner).
		{"llm_unavailable", agentloop.ErrLLMUnavailable, investigate.StallReasonLLMUnavailable, true},
		{"protocol_error", agentloop.ErrProtocolError, investigate.StallReasonProtocolError, true},
		{"datasource_unavailable", agentloop.ErrDatasourceUnavailable, investigate.StallReasonDatasourceUnavailable, true},
		{"tool_unknown→datasource", agentloop.ErrToolUnknown, investigate.StallReasonDatasourceUnavailable, true},
		{"tool_failed→datasource", agentloop.ErrToolFailed, investigate.StallReasonDatasourceUnavailable, true},
		{"loop_turn_cap→protocol", agentloop.ErrLoopTurnCap, investigate.StallReasonProtocolError, true},
		{"invalid_envelope→protocol", &agentloop.ErrInvalidEnvelope{Field: "action"}, investigate.StallReasonProtocolError, true},
		// wrapped varianty (errors.As nájde StallReasoner v chain).
		{"wrapped llm %w", fmt.Errorf("complete: %w", agentloop.ErrLLMUnavailable), investigate.StallReasonLLMUnavailable, true},
		{"wrapped protocol context %w", fmt.Errorf("ctx: %w", agentloop.ErrProtocolError), investigate.StallReasonProtocolError, true},
		{"wrapped datasource double %w", fmt.Errorf("a: %w", fmt.Errorf("b: %w", agentloop.ErrToolFailed)), investigate.StallReasonDatasourceUnavailable, true},
		// budget sentinelly (investigate-native).
		{"budget_tokens", investigate.ErrBudgetTokens, investigate.StallReasonBudgetTokens, true},
		{"budget_calls", investigate.ErrBudgetCalls, investigate.StallReasonBudgetCalls, true},
		{"budget_wall", investigate.ErrBudgetWall, investigate.StallReasonBudgetWall, true},
		{"wrapped budget_tokens %w", fmt.Errorf("account: %w", investigate.ErrBudgetTokens), investigate.StallReasonBudgetTokens, true},
		// per-agent step limit → step_limit (review finding AK-1: nie
		// budget_calls — shared pool nebol vyčerpaný); platí aj pre call_agent
		// sub-limit (What sa nerozlišuje).
		{"agent_step_limit→step_limit", agentStep, investigate.StallReasonStepLimit, true},
		{"agent_step_call_agent→step_limit", callAgentStep, investigate.StallReasonStepLimit, true},
		// slot wait ceiling → budget_wall.
		{"slot_wait_timeout→budget_wall", slotErr, investigate.StallReasonBudgetWall, true},
		// neznáma / generická chyba → ("", false).
		{"unknown error", errors.New("nejaký cudzí boom"), "", false},
		{"generic http error", fmt.Errorf("dial tcp: connection refused"), "", false},
		{"nil error", nil, "", false},
	}

	var c investigate.StallClassifier = investigate.DefaultStallClassifier{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, ok := c.Classify(tc.err)
			if ok != tc.wantOK {
				t.Fatalf("recognized=%v, čakám %v (err=%v)", ok, tc.wantOK, tc.err)
			}
			if reason != tc.wantReason {
				t.Fatalf("reason=%q, čakám %q (err=%v)", reason, tc.wantReason, tc.err)
			}
		})
	}
}

// TestDefaultStallClassifier_NilSafe: nil classifier v Options → manager
// classifierOrUnknown vracia ("", false) → neuznaná → priamy failed. Overí že
// DefaultStallClassifier neimploduje na hraničných vstupoch.
func TestDefaultStallClassifier_NilSafe(t *testing.T) {
	c := investigate.DefaultStallClassifier{}
	if r, ok := c.Classify(nil); ok || r != "" {
		t.Fatalf("nil → (%q,%v), čakám (\"\",false)", r, ok)
	}
}

// TestDelayFor_Normative: overenie presných backoffov podľa §2.3:224–225
// (llm 5 min, datasource 15 min, protocol 75 s — #101, parita s llm z #81/A
// zrušená; budget_* → 1 h, step_limit → 15 min (#217 S3); neznámy → 1 h default).
func TestDelayFor_Normative(t *testing.T) {
	cases := []struct {
		reason investigate.StallReason
		want   time.Duration
	}{
		{investigate.StallReasonLLMUnavailable, 5 * time.Minute},
		{investigate.StallReasonDatasourceUnavailable, 15 * time.Minute},
		{investigate.StallReasonBudgetTokens, time.Hour},
		{investigate.StallReasonBudgetWall, time.Hour},
		{investigate.StallReasonBudgetCalls, time.Hour},
		{investigate.StallReasonStepLimit, 15 * time.Minute},
		{investigate.StallReasonProtocolError, 75 * time.Second},
		{investigate.StallReason(""), time.Hour},       // neznámy → konzervatívny default
		{investigate.StallReason("cudzia"), time.Hour}, // cudzia hodnota → default
	}
	for _, tc := range cases {
		if got := investigate.DelayFor(tc.reason); got != tc.want {
			t.Fatalf("DelayFor(%q)=%s, čakám %s", tc.reason, got, tc.want)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
