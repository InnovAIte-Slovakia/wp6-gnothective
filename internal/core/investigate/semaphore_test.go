package investigate

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// acqResult — výsledok jedného Acquire bežiaceho v gorutine.
type acqResult struct {
	release func()
	err     error
}

// startAcquire — spusti Acquire v gorutine (pre blokovacie scenáre); výsledok
// príde kanálom. Veľkosť kanála 1 → gorutina nikdy neostane visieť po odoslaní.
func startAcquire(sa *SlotAllocator, ctx context.Context, p Priority) <-chan acqResult {
	ch := make(chan acqResult, 1)
	go func() {
		rel, err := sa.Acquire(ctx, p)
		ch <- acqResult{release: rel, err: err}
	}()
	return ch
}

// expectBlocked — overí, že acquire sa NEvrátil do okna d (stále čaká).
func expectBlocked(t *testing.T, ch <-chan acqResult, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("očakávané blokovanie, ale acquire vrátil (release=%v err=%v)", r.release != nil, r.err)
	case <-time.After(d):
		// v poriadku: stále blokuje
	}
}

// expectAcquired — overí, že acquire sa vrátil s úspechom; vráti release closure.
func expectAcquired(t *testing.T, ch <-chan acqResult, d time.Duration) func() {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("očakávaný acquire, chyba: %v", r.err)
		}
		return r.release
	case <-time.After(d):
		t.Fatal("očakávaný acquire, ale zablokol (deadlock?)")
		return nil
	}
}

// expectErrResult — overí, že acquire sa vrátil s chybou; vráti ju.
func expectErrResult(t *testing.T, ch <-chan acqResult, d time.Duration) error {
	t.Helper()
	select {
	case r := <-ch:
		if r.err == nil {
			t.Fatalf("očakávaná chyba, ale acquire uspel (release=%v)", r.release != nil)
		}
		return r.err
	case <-time.After(d):
		t.Fatal("očakávaná chyba, ale zablokol (deadlock?)")
		return nil
	}
}

// TestNormalizePriority — zero-value a neznáma → PrioP4; platné 1..4 nezmenené.
func TestNormalizePriority(t *testing.T) {
	cases := []struct {
		in, want Priority
	}{
		{0, PrioP4}, {-1, PrioP4}, {5, PrioP4}, {99, PrioP4},
		{1, PrioP1}, {2, PrioP2}, {3, PrioP3}, {4, PrioP4},
	}
	for _, c := range cases {
		if got := NormalizePriority(c.in); got != c.want {
			t.Errorf("NormalizePriority(%d)=%d, chcem %d", c.in, got, c.want)
		}
	}
}

// TestPriorityString — kanonické mená.
func TestPriorityString(t *testing.T) {
	want := map[Priority]string{PrioP1: "P1", PrioP2: "P2", PrioP3: "P3", PrioP4: "P4", Priority(0): "P?"}
	for p, w := range want {
		if got := p.String(); got != w {
			t.Errorf("Priority(%d).String()=%q, chcem %q", p, got, w)
		}
	}
}

// TestSlotAllocator_SliderRuntimeChangeable — veľkosť sa mení za behu (counter
// seam, config.go:476 MaxConcurrent). Keďže size() je pure func bez notifikácie
// zmeny, semafor ju prečíta znova v každom acquire/release rozhodnutí (D5):
// rast 1→2 pozoruje ĎALŠÍ acquire (fast path busy<size), pokles 2→1 pozoruje
// nový príjem blokovaním (busy>=size) a uvoľňovanie pod novú kapacitu. Bežiace
// sloty sa pri shrink nerušia.
func TestSlotAllocator_SliderRuntimeChangeable(t *testing.T) {
	var size int64 = 1
	sa := NewSlotAllocator(func() int { return int(atomic.LoadInt64(&size)) })

	rel1, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("prvý acquire: %v", err)
	}
	if got := sa.BusySlots(); got != 1 {
		t.Fatalf("busy=%d, chcem 1", got)
	}

	// GROW 1→2: ďalší (nový) acquire pozoruje novú kapacitu — fast path busy<size.
	atomic.StoreInt64(&size, 2)
	rel2, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("acquire po raste: %v", err)
	}
	if got := sa.BusySlots(); got != 2 {
		t.Fatalf("po raste busy=%d, chcem 2", got)
	}

	// Teraz full (busy==2==size). Nový P4 blokuje.
	ch := startAcquire(sa, context.Background(), PrioP4)
	expectBlocked(t, ch, 80*time.Millisecond)

	// SHRINK 2→1: nový príjem pozoruje menšiu kapacitu → blokuje (busy>=size).
	atomic.StoreInt64(&size, 1)
	ch2 := startAcquire(sa, context.Background(), PrioP4)
	expectBlocked(t, ch2, 80*time.Millisecond)

	// Uvoľni na busy==1==size: oba nové stále blokujú (žiadny voľný slot).
	rel2()
	expectBlocked(t, ch, 80*time.Millisecond)
	expectBlocked(t, ch2, 80*time.Millisecond)

	// Uvoľni na busy==0<size: reconcile obslúži najstaršieho čakateľa (ch, FIFO).
	rel1()
	relCh := expectAcquired(t, ch, time.Second)
	expectBlocked(t, ch2, 80*time.Millisecond) // busy==1==size

	relCh()
	relCh2 := expectAcquired(t, ch2, time.Second)
	relCh2()

	if got := sa.BusySlots(); got != 0 {
		t.Fatalf("final busy=%d, chcem 0", got)
	}
}

// TestSlotAllocator_P4NeverBlocksP1 — plné sloty, P4 čaká prvý, potom P1; po
// uvoľnení ide slot P1 (vyššia priorita), nie skoršiemu P4.
func TestSlotAllocator_P4NeverBlocksP1(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 1 })

	rel0, err := sa.Acquire(context.Background(), PrioP4) // bežiaci, full
	if err != nil {
		t.Fatalf("prefill: %v", err)
	}

	p4ch := startAcquire(sa, context.Background(), PrioP4) // čaká prvý
	expectBlocked(t, p4ch, 50*time.Millisecond)
	p1ch := startAcquire(sa, context.Background(), PrioP1) // čaká druhý
	expectBlocked(t, p1ch, 50*time.Millisecond)
	if got := sa.Waiters(); got != 2 {
		t.Fatalf("waiters=%d, chcem 2", got)
	}

	rel0() // uvoľni slot
	rel1 := expectAcquired(t, p1ch, time.Second)
	// P4 stále čaká (neprebil P1).
	expectBlocked(t, p4ch, 100*time.Millisecond)
	if got := sa.Waiters(); got != 1 {
		t.Fatalf("waiters=%d, chcem 1", got)
	}

	rel1()
	rel4 := expectAcquired(t, p4ch, time.Second) // teraz P4
	rel4()
}

// TestSlotAllocator_NewP4DoesNotStealWaitingP1Slot — arrival-race invariant:
// voľný slot (rast) + čakajúci P1 ⇒ nový P4 sa zaradí, slot získa P1.
func TestSlotAllocator_NewP4DoesNotStealWaitingP1Slot(t *testing.T) {
	var size int64 = 1
	sa := NewSlotAllocator(func() int { return int(atomic.LoadInt64(&size)) })

	rel0, err := sa.Acquire(context.Background(), PrioP4) // bežiaci, busy=1
	if err != nil {
		t.Fatalf("prefill: %v", err)
	}

	p1ch := startAcquire(sa, context.Background(), PrioP1) // čaká (full)
	expectBlocked(t, p1ch, 50*time.Millisecond)

	atomic.StoreInt64(&size, 2) // rast → voľný slot, P1 stále čaká

	// Invariant (pure predicate): nový P4 by sa musel zaradiť.
	if !sa.newAcquireWouldQueue(PrioP4) {
		t.Fatalf("invariant porušený: nový P4 by získal slot počas čakania P1")
	}

	p4ch := startAcquire(sa, context.Background(), PrioP4)
	// Príchod P4 spustí reconcile → voľný slot dostane P1 (nie P4).
	rel1 := expectAcquired(t, p1ch, time.Second)
	expectBlocked(t, p4ch, 150*time.Millisecond) // P4 slot NEdostal

	rel1()
	rel4 := expectAcquired(t, p4ch, time.Second) // až teraz P4
	rel4()
	rel0()
}

// TestSlotAllocator_RunningP4FinishesThenP1Served — bežiaci P4 skončí sám (bez
// zrušenia), uvoľnený slot ide P1; žiadna strata slotu.
func TestSlotAllocator_RunningP4FinishesThenP1Served(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 1 })

	rel4, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("P4 acquire: %v", err)
	}

	p1ch := startAcquire(sa, context.Background(), PrioP1)
	expectBlocked(t, p1ch, 50*time.Millisecond)

	rel4() // P4 skončil sám (nie cancel)
	rel1 := expectAcquired(t, p1ch, time.Second)
	if got := sa.BusySlots(); got != 1 {
		t.Fatalf("busy=%d, chcem 1", got)
	}
	rel1()
	if got := sa.BusySlots(); got != 0 {
		t.Fatalf("busy=%d, chcem 0", got)
	}
}

// TestSlotAllocator_P1WaitCeilingTimeout — P1 strop (20 min) vyprší ⇒
// ErrSlotWaitTimeout; stav zostane konzistentný (žiadny stratený slot).
func TestSlotAllocator_P1WaitCeilingTimeout(t *testing.T) {
	// now o 1h v minulosti ⇒ deadline (now+20min) je už v minulosti ⇒ ctx
	// deadline fired takmer okamžite (spec-sanctioned ctx-deadline prístup).
	past := time.Now().Add(-time.Hour)
	sa := NewSlotAllocator(func() int { return 1 }, WithNow(func() time.Time { return past }))

	rel4, err := sa.Acquire(context.Background(), PrioP4) // bežiaci, busy=1
	if err != nil {
		t.Fatalf("prefill: %v", err)
	}

	p1ch := startAcquire(sa, context.Background(), PrioP1)
	err1 := expectErrResult(t, p1ch, 2*time.Second)

	var swe *ErrSlotWaitTimeout
	if !errors.As(err1, &swe) {
		t.Fatalf("chcem *ErrSlotWaitTimeout, dostal %T: %v", err1, err1)
	}
	if swe.Priority != PrioP1 {
		t.Fatalf("priority=%s, chcem P1", swe.Priority)
	}
	if swe.Ceiling != DefaultP1WaitCeiling {
		t.Fatalf("ceiling=%v, chcem %v", swe.Ceiling, DefaultP1WaitCeiling)
	}
	// Error() nesie prioritu aj strop.
	if msg := swe.Error(); !strings.Contains(msg, "P1") || !strings.Contains(msg, DefaultP1WaitCeiling.String()) {
		t.Fatalf("Error()=%q, musí spomínať prioritu aj strop (%v)", msg, DefaultP1WaitCeiling)
	}
	// Stav konzistentný: P1 slot nikdy nezískal; P4 stále beží; P1 už nečaká.
	if got := sa.BusySlots(); got != 1 {
		t.Fatalf("busy=%d, chcem 1 (P4 stále beží)", got)
	}
	if got := sa.Waiters(); got != 0 {
		t.Fatalf("waiters=%d, chcem 0 (P1 odišiel)", got)
	}

	// Žiadny stratený slot: po uvoľnení P4 nový acquire slot dostane.
	rel4()
	relN, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("post-timeout acquire: %v", err)
	}
	relN()
}

// TestSlotAllocator_CtxCancelDuringWait — čakajúci príjem zrušený ⇒ ctx.Err,
// žiadna strata slotu (následný acquire slot dostane).
func TestSlotAllocator_CtxCancelDuringWait(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 1 })

	rel0, err := sa.Acquire(context.Background(), PrioP4) // bežiaci, full
	if err != nil {
		t.Fatalf("prefill: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := startAcquire(sa, ctx, PrioP4)
	expectBlocked(t, ch, 50*time.Millisecond)

	cancel()
	err1 := expectErrResult(t, ch, 2*time.Second)
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("chcem context.Canceled, dostal %v", err1)
	}
	if got := sa.BusySlots(); got != 1 {
		t.Fatalf("busy=%d, chcem 1 (žiadna strata slotu)", got)
	}
	if got := sa.Waiters(); got != 0 {
		t.Fatalf("waiters=%d, chcem 0", got)
	}

	rel0()
	rel1, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("post-cancel acquire: %v", err)
	}
	rel1()
}

// TestSlotAllocator_BusyAndWaiterCounts — BusySlots/Waiters správne počas
// prechodov (acquire/release/queue/wake).
func TestSlotAllocator_BusyAndWaiterCounts(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 2 })
	if sa.BusySlots() != 0 || sa.Waiters() != 0 {
		t.Fatalf("initial busy=%d waiters=%d, chcem 0/0", sa.BusySlots(), sa.Waiters())
	}

	rel1, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	rel2, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if got := sa.BusySlots(); got != 2 {
		t.Fatalf("busy=%d, chcem 2", got)
	}

	ch3 := startAcquire(sa, context.Background(), PrioP4) // full → čaká
	expectBlocked(t, ch3, 80*time.Millisecond)
	if got := sa.Waiters(); got != 1 {
		t.Fatalf("waiters=%d, chcem 1", got)
	}
	if got := sa.BusySlots(); got != 2 {
		t.Fatalf("busy=%d, chcem 2", got)
	}

	rel1()
	rel3 := expectAcquired(t, ch3, time.Second)
	if got := sa.BusySlots(); got != 2 {
		t.Fatalf("po wake busy=%d, chcem 2", got)
	}
	if got := sa.Waiters(); got != 0 {
		t.Fatalf("waiters=%d, chcem 0", got)
	}

	rel2()
	rel3()
	if got := sa.BusySlots(); got != 0 {
		t.Fatalf("final busy=%d, chcem 0", got)
	}
}

// TestSlotAllocator_FIFOWithinPriority — rovnaká priorita: FIFO poradie A,B,C.
func TestSlotAllocator_FIFOWithinPriority(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 1 })

	rel0, err := sa.Acquire(context.Background(), PrioP4) // bežiaci
	if err != nil {
		t.Fatalf("prefill: %v", err)
	}

	aCh := startAcquire(sa, context.Background(), PrioP2)
	expectBlocked(t, aCh, 30*time.Millisecond)
	bCh := startAcquire(sa, context.Background(), PrioP2)
	expectBlocked(t, bCh, 30*time.Millisecond)
	cCh := startAcquire(sa, context.Background(), PrioP2)
	expectBlocked(t, cCh, 30*time.Millisecond)

	rel0()
	relA := expectAcquired(t, aCh, time.Second) // A prvé
	relA()
	relB := expectAcquired(t, bCh, time.Second) // B druhé
	relB()
	relC := expectAcquired(t, cCh, time.Second) // C tretie
	relC()
}

// TestSlotAllocator_DoubleReleaseIdempotent — dvojnásobné uvoľnenie je no-op
// (žiadny záporný busy, žiadna panika); slot ostáva použiteľný.
func TestSlotAllocator_DoubleReleaseIdempotent(t *testing.T) {
	sa := NewSlotAllocator(func() int { return 1 })

	rel, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	rel()
	rel() // no-op
	rel() // no-op
	if got := sa.BusySlots(); got != 0 {
		t.Fatalf("busy=%d, chcem 0", got)
	}
	rel2, err := sa.Acquire(context.Background(), PrioP4)
	if err != nil {
		t.Fatalf("reuse slot: %v", err)
	}
	rel2()
}

// TestSlotAllocator_StressConcurrentPriorities — race stress: 8 workerov × 4
// priority, krátky internal timeout + t.Deadline(); na konci busy==0 a
// waiters==0 (žiadny únik slotu/čakateľa, žiadny deadlock). Behať s -race -count=3.
func TestSlotAllocator_StressConcurrentPriorities(t *testing.T) {
	// Test je časovo viazaný vlastnou deadline (3s) + max 400ms blokovanie na
	// gorutinu; -timeout balíka ho ohraničuje zvonka (t.Deadline() je getter,
	// nie setter — setter v testing neexistuje).
	deadline := time.Now().Add(3 * time.Second)
	var size int64 = 2
	sa := NewSlotAllocator(func() int { return int(atomic.LoadInt64(&size)) })

	const (
		workers  = 32 // 8 × 4 priority
		internal = 400 * time.Millisecond
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(seed) * 7919))
			for time.Now().Before(deadline) {
				p := Priority(1 + rng.Intn(4)) // P1..P4
				ctx, cancel := context.WithTimeout(context.Background(), internal)
				rel, err := sa.Acquire(ctx, p)
				if err == nil {
					if rng.Intn(3) == 0 {
						time.Sleep(time.Millisecond) // krátky hold
					}
					rel() // vždy uvoľniť (aj po spánku)
				}
				cancel()
			}
		}(i)
	}
	wg.Wait()

	if got := sa.BusySlots(); got != 0 {
		t.Fatalf("busy=%d, chcem 0 (únik slotu)", got)
	}
	if got := sa.Waiters(); got != 0 {
		t.Fatalf("waiters=%d, chcem 0 (únik čakateľov)", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
