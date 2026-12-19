// budget_errors_test.go — D1: String/Error/itoa pure-function contract tests
// pre budget.go. Overuje kanonické mená agentov/akcií (vrátane neznámych
// fallback hodnôt), exaktné texty sentinel chýb (contract pre requirement classifier
// prefix budget_tokens/budget_calls/budget_wall == StallReason hodnota), obe
// vetvy ErrAgentStepLimit.Error (What="call_agent" aj What="") a čisté itoa
// výstupy (záporné sa v limitoch nevyskytujú, testované ako pure-function
// contract). Komentáre končia bodkou (godot).
package investigate

import "testing"

// TestAgentKindString — kanonické mená všetkých piatich druhov agenta plus
// neznáma hodnota cez AgentKind(99) (default vetva).
func TestAgentKindString(t *testing.T) {
	cases := []struct {
		kind AgentKind
		want string
	}{
		{LeadAgent, "lead"},
		{SearchAgent, "search"},
		{VerifyAgent, "verify"},
		{AnalyzeAgent, "analyze"},
		{VerifierAgent, "verifier"},
		{AgentKind(99), "unknown"},
	}
	for _, c := range cases {
		if got := c.kind.String(); got != c.want {
			t.Errorf("AgentKind(%d).String() = %q, want %q", int(c.kind), got, c.want)
		}
	}
}

// TestCallKindString — kanonické mená troch druhov akcie plus neznáma hodnota
// cez CallKind(99) (default vetva).
func TestCallKindString(t *testing.T) {
	cases := []struct {
		kind CallKind
		want string
	}{
		{CallTool, "tool"},
		{CallAgent, "agent"},
		{Refetch, "refetch"},
		{CallKind(99), "unknown"},
	}
	for _, c := range cases {
		if got := c.kind.String(); got != c.want {
			t.Errorf("CallKind(%d).String() = %q, want %q", int(c.kind), got, c.want)
		}
	}
}

// TestBudgetSentinelStrings — exaktné Error() texty vyčerpania; prefix každej
// sentinel hodnoty sa zhoduje so zodpovedajúcou StallReason hodnotou (contract
// pre errors.As resolution v requirement).
func TestBudgetSentinelStrings(t *testing.T) {
	cases := []struct {
		err    error
		want   string
		reason StallReason
	}{
		{ErrBudgetTokens, "budget_tokens: token budget exhausted", StallReasonBudgetTokens},
		{ErrBudgetCalls, "budget_calls: tool-call budget exhausted", StallReasonBudgetCalls},
		{ErrBudgetWall, "budget_wall: wall-clock budget exhausted", StallReasonBudgetWall},
	}
	for _, c := range cases {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
		// Prefix chybovej správy == StallReason hodnota (contract alignment).
		if got := c.err.Error()[:len(c.reason)]; got != string(c.reason) {
			t.Errorf("prefix %q != StallReason %q", got, c.reason)
		}
	}
}

// TestErrAgentStepLimitError — obe vetvy: call_agent sub-limit leada (What != "")
// a všeobecný limit kroku (What == "").
func TestErrAgentStepLimitError(t *testing.T) {
	e1 := &ErrAgentStepLimit{Agent: LeadAgent, Limit: 10, What: "call_agent"}
	if got, want := e1.Error(), "agent_step_limit: lead reached call_agent limit 10"; got != want {
		t.Errorf("call_agent vetva = %q, want %q", got, want)
	}
	e2 := &ErrAgentStepLimit{Agent: LeadAgent, Limit: 30}
	if got, want := e2.Error(), "agent_step_limit: lead reached step limit 30"; got != want {
		t.Errorf("prázdne What = %q, want %q", got, want)
	}
}

// TestErrPerCallCapExceededError — exaktný text pre search/verify per-call cap.
func TestErrPerCallCapExceededError(t *testing.T) {
	e := &ErrPerCallCapExceeded{Agent: SearchAgent, Cap: 60000, Planned: 61000}
	if got, want := e.Error(), "per_call_cap_exceeded: search planned 61000 tokens exceeds cap 60000"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestErrVerifierMiniCapError — exaktný text pre verifier mini-cap.
func TestErrVerifierMiniCapError(t *testing.T) {
	e := &ErrVerifierMiniCap{Cap: 30000, Planned: 30001}
	if got, want := e.Error(), "verifier_mini_cap: planned 30001 tokens exceeds verifier cap 30000"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestItoa — kladné (jednociferné, viacciferné, nula) aj záporné vstupy.
// Záporné hodnoty sa v produkčných limitoch nevyskytujú (guard pracuje len s
// nezápornými počtami), testované ako pure-function contract.
func TestItoa(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, "0"},
		{1, "1"},
		{9, "9"},
		{10, "10"},
		{400000, "400000"},
		{-5, "-5"},
	}
	for _, c := range cases {
		if got := itoa(c.n); got != c.want {
			t.Errorf("itoa(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
