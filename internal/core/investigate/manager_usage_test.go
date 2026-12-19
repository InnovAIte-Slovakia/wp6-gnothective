// #154/RC-D — perzistencia spotrely na riadku investigácie (core vrstva):
// executingChain kopíruje AgentModel/VerifierModel/TokenCost/BudgetUsed z
// ExecutionOutcome na investigating riadok PRED prvým applyTransition, teda
// Update ich perzistuje v oboch vetvách — úspech (→closed) AJ stall (čiastková
// spotreba na stalled/failed riadku). Faky z manager_test.go (in-memory,
// sémantika Update = prepis celého klonu = reálny bridge).
package investigate

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// usageExecutor — Executor seam vracajúci konfigurovateľný outcome (usage +
// voliteľná chyba).
type usageExecutor struct {
	outc ExecutionOutcome
}

func (e *usageExecutor) Run(_ context.Context, _ ExecutionInput) ExecutionOutcome {
	return e.outc
}

// populatedUsage — naplnený outcome (lead vyprodukoval, verifier bežal).
func populatedUsage() ExecutionOutcome {
	return ExecutionOutcome{
		AgentModel:    "glm-5.3",
		VerifierModel: "mimo-2.6-flash",
		TokenCost:     1234,
		BudgetUsed:    BudgetUsed{ToolCalls: 7, Tokens: 1234, WallClockS: 42},
	}
}

func usageTestNow() func() time.Time {
	return func() time.Time { return time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC) }
}

// TestUsageStampedOnClosed — fake executor s naplneným outcome → run-to-closed
// → Investigation nesie všetkých 6 usage hodnôt (4 polia).
func TestUsageStampedOnClosed(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	m := NewManager(Options{
		Investigations: inv,
		Events:         newFakeEvents(),
		Executor:       &usageExecutor{outc: populatedUsage()},
		Now:            usageTestNow(),
		Jitter:         rand.New(rand.NewSource(1)).Float64,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: usage sa stampuje v chain gorutine — join pred assertom.
	m.wg.Wait()
	final, err := inv.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get = %v", err)
	}
	if final.State != StateClosed {
		t.Fatalf("state=%s, want closed", final.State)
	}
	if final.AgentModel != "glm-5.3" {
		t.Fatalf("AgentModel=%q, want glm-5.3", final.AgentModel)
	}
	if final.VerifierModel != "mimo-2.6-flash" {
		t.Fatalf("VerifierModel=%q, want mimo-2.6-flash", final.VerifierModel)
	}
	if final.TokenCost != 1234 {
		t.Fatalf("TokenCost=%d, want 1234", final.TokenCost)
	}
	if want := (BudgetUsed{ToolCalls: 7, Tokens: 1234, WallClockS: 42}); final.BudgetUsed != want {
		t.Fatalf("BudgetUsed=%+v, want %+v", final.BudgetUsed, want)
	}
}

// TestUsageStampedOnStall — stall vetva: executor vráti CIASTOČNÝ usage +
// klasifikovateľnú chybu → stalled riadok si nesie čiastkovú spotrebu (inak
// by retry/closed cestou o číslo spotreby neúspešných pokusov zmizlo).
func TestUsageStampedOnStall(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	partial := populatedUsage()
	partial.Err = errLlm
	partial.TokenCost = 42
	partial.BudgetUsed = BudgetUsed{ToolCalls: 2, Tokens: 42, WallClockS: 5}
	m := NewManager(Options{
		Investigations:  inv,
		Events:          newFakeEvents(),
		Executor:        &usageExecutor{outc: partial},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             usageTestNow(),
		Jitter:          rand.New(rand.NewSource(2)).Float64,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: čiastkový usage zapisuje chain gorutina — join pred assertom.
	m.wg.Wait()
	stalled, err := inv.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get = %v", err)
	}
	if stalled.State != StateStalled {
		t.Fatalf("state=%s, want stalled", stalled.State)
	}
	if stalled.AgentModel != "glm-5.3" || stalled.TokenCost != 42 {
		t.Fatalf("na stalled riadku chýba čiastkový usage: model=%q token=%d", stalled.AgentModel, stalled.TokenCost)
	}
	if want := (BudgetUsed{ToolCalls: 2, Tokens: 42, WallClockS: 5}); stalled.BudgetUsed != want {
		t.Fatalf("BudgetUsed=%+v, want %+v (čiastková spotreba)", stalled.BudgetUsed, want)
	}
}

// TestUsageZeroOutcomeNoRegression — nulový outcome (žiadne models, žiadna
// spotreba): closed riadok ostáva v nulových hodnotách (žiadny falošný model,
// behavior-preserving oprotiu stavu pred #154).
func TestUsageZeroOutcomeNoRegression(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	m := NewManager(Options{
		Investigations: inv,
		Events:         newFakeEvents(),
		Executor:       &usageExecutor{},
		Now:            usageTestNow(),
		Jitter:         rand.New(rand.NewSource(3)).Float64,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: nulový outcome zapisuje chain gorutina — join pred assertom.
	m.wg.Wait()
	final, err := inv.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get = %v", err)
	}
	if final.State != StateClosed {
		t.Fatalf("state=%s, want closed", final.State)
	}
	if final.AgentModel != "" || final.VerifierModel != "" || final.TokenCost != 0 || final.BudgetUsed != (BudgetUsed{}) {
		t.Fatalf("nulový outcome musí ostať nulový, got model=%q/%q token=%d budget=%+v",
			final.AgentModel, final.VerifierModel, final.TokenCost, final.BudgetUsed)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: wg.Wait join pred usage assertami — async chain)
