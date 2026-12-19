package investigate

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// waitForState — polluj kým inv.id nedosiahne stav want (alebo timeout → fail).
// Režim Run je asynchrónny (ticker gorutina), preto sa stav overuje pollingom
// s rozumným rozpočtom namiesto spájania na konkrétny tick.
func waitForState(t *testing.T, inv *fakeInvestigations, ctx context.Context, id string, want State, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last State
	for time.Now().Before(deadline) {
		g, err := inv.Get(ctx, id)
		if err == nil {
			last = g.State
			if g.State == want {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("state=%s po %v, want %s", last, timeout, want)
}

// staysQueued — overí, že inv.id OSTANE queued počas celej doby dur: ak prejde
// do iného stavu (bol by claimnutý), vráti false. Čisto čítací polling.
func staysQueued(t *testing.T, inv *fakeInvestigations, ctx context.Context, id string, dur time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		g, err := inv.Get(ctx, id)
		if err != nil || g.State != StateQueued {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}

// TestRunClaimGatePause — requirement #47: Options.ClaimGate je per-tick pause seam
// konzultovaný v Manager.Run pred každým claimom (nie len pri vstupe do Run).
// Dôkaz runtime prepínania: gate default OFF → claims bežia; flip ON mid-run →
// queued row sa NEspotrebuje (claim pauznutý); flip OFF → claiming resume.
//
// Reprodukuje pôvodnú chybu (D-V3): cmd wrapper konzultoval gate len pri vstupe
// do blokovacieho Run(ctx) (ktoré beží do ctx.Done), takže runtime toggle ON
// počas behu nevedel claim pauznúť. So seamom v Run to ide — gate sa číta v
// každom ticku. atomic.Bool = race-safe prepínač (pre -race), gate.Load =
// Options.ClaimGate adapter (nil-safe: NewManager garantuje default false).
func TestRunClaimGatePause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	exec := &fakeExecutor{}
	var gate atomic.Bool // default false (OFF) → claim beží (zero behavior change)
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       exec,
		TickerInterval: 5 * time.Millisecond,
		ClaimGate:      gate.Load,
	})

	created, err := m.Trigger(ctx, "c1") // queued, gate OFF
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	// (a) gate OFF → claims run: okamžitý prvý tick + ticky claimnú inv1 → closed.
	waitForState(t, inv, ctx, created.ID, StateClosed, 2*time.Second)
	if n := execCalls(exec); n < 1 {
		t.Fatalf("gate OFF: executor nebol volaný (claim neprebehol), calls=%d", n)
	}

	// (b) flip gate ON mid-run → nové claimy sa pauzujú. Trigger inv2 → queued.
	gate.Store(true)
	created2, err := m.Trigger(ctx, "c2") // queued POD maintenance gate
	if err != nil {
		t.Fatalf("Trigger2 = %v", err)
	}
	// Viac tickov (30×5ms) pod gate ON: queued row sa NESMIE spotrebovať.
	if staysQueued(t, inv, ctx, created2.ID, 150*time.Millisecond) {
		// OK: stále queued → claim bol pauznutý.
	} else {
		t.Fatalf("gate ON: inv2 bol claimnutý počas maintenance pauzy (queued row spotrebovaná)")
	}
	if n := execCalls(exec); n != 1 {
		t.Fatalf("gate ON: executor calls=%d, want 1 (žiaden nový claim kým gate ON)", n)
	}

	// (c) flip gate OFF → claiming resume: ďalší tick claimne inv2 → closed.
	gate.Store(false)
	waitForState(t, inv, ctx, created2.ID, StateClosed, 2*time.Second)
	if n := execCalls(exec); n != 2 {
		t.Fatalf("gate OFF resume: executor calls=%d, want 2 (inv1 + inv2)", n)
	}

	// shutdown: Run skončí po ctx.Done.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil po ctx cancel")
	}
}

// execCalls — race-safe počítadlo volaní Executora (fakeExecutor.calls je
// mutex-guardovaný; helper kvôli čitateľnosti testu).
func execCalls(e *fakeExecutor) int { return e.callCount() }

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
