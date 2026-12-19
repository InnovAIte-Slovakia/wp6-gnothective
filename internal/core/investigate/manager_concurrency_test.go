// manager_concurrency_test.go — AK-1..AK-4 acceptance testy pre review finding
// (súbežný investigation funnel). Synchronizácia je výlučne deterministická:
// kanálové handshaky gatedExecutoru (audit A4), atomické počítadlá a
// state-polling s veľkorysým 5 s rozpočtom (FCT-2026-1021-011). Žiadne
// time.Sleep ako synchronizačný primitív (pitfall note).
package investigate

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// maxConcurrentN — statický MaxConcurrent seam pre testy (Options.MaxConcurrent
// je funkcia kvôli live runtime slideru; test potrebuje pevnú hodnotu).
func maxConcurrentN(n int) func() int { return func() int { return n } }

// waitInvState — čakanie na cieľový stav riadku s veľkorysým 5 s rozpočtom.
// Polling je len rozpočet (contention-sensitive prostredie), nie sync primitív:
// rozhodujúci handshake je vždy kanál/atomic v gatedExecutorovi.
func waitInvState(t *testing.T, store Investigations, id string, want State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last State
	for time.Now().Before(deadline) {
		g, err := store.Get(context.Background(), id)
		if err == nil {
			last = g.State
			if g.State == want {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%s: state=%s po 5s, want %s", id, last, want)
}

// waitInvCount — čakanie kým počet riadkov v stave want dosiahne aspoň n.
func waitInvCount(t *testing.T, store Investigations, want State, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	last := 0
	for time.Now().Before(deadline) {
		rows, err := store.ListByStates(context.Background(), want)
		if err == nil {
			last = len(rows)
			if last >= n {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("počet %s riadkov=%d po 5s, want ≥%d", want, last, n)
}

// waitInflight — čakanie na inflight slot účtovníctvo (atomic.Load) s rozpočtom.
func waitInflight(t *testing.T, m *Manager, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m.inflight.Load() == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("inflight=%d po 5s, want %d", m.inflight.Load(), want)
}

// countState — počet riadkov v stave want (store fake je mutex-safe).
func countState(t *testing.T, store Investigations, want State) int {
	t.Helper()
	rows, err := store.ListByStates(context.Background(), want)
	if err != nil {
		t.Fatalf("ListByStates(%s) = %v", want, err)
	}
	return len(rows)
}

// gatedExecutor — Executor seam s deterministickým riadením chainov (review finding)
// každý Run zapíše ID a ohlási vstup (buffered `entered`), potom sa zablokuje
// do uvoľnenia. Test uvoľní buď jeden beh (`releaseOne` token), alebo všetky
// (`settleAll` broadcast). ctxDone=true navyše ukončí beh pri ctx.Done — presne
// shutdown-abort dráha executingChain (AK-4). Peak concurrency je meraný
// atomicky (AK-2 dôkaz „nikdy 2 súbežne").
type gatedExecutor struct {
	mu         sync.Mutex
	ids        []string
	entered    chan string
	release    chan struct{}
	releaseAll chan struct{}
	releaseO   sync.Once
	target     int
	allEntered chan struct{}
	allOnce    sync.Once
	ctxDone    bool
	cur        atomic.Int64
	peak       atomic.Int64
}

// newGatedExecutor — target > 0: po target vstupoch sa uzavrie allEntered
// (handshake „prvá vlna claimov beží"); ctxDone: beh reaguje na ctx.Done.
func newGatedExecutor(target int, ctxDone bool) *gatedExecutor {
	return &gatedExecutor{
		entered:    make(chan string, 64),
		release:    make(chan struct{}),
		releaseAll: make(chan struct{}),
		target:     target,
		allEntered: make(chan struct{}),
		ctxDone:    ctxDone,
	}
}

func (e *gatedExecutor) Run(ctx context.Context, in ExecutionInput) ExecutionOutcome {
	e.mu.Lock()
	e.ids = append(e.ids, in.InvestigationID)
	n := len(e.ids)
	e.mu.Unlock()
	e.entered <- in.InvestigationID
	cur := e.cur.Add(1)
	for {
		peak := e.peak.Load()
		if cur <= peak || e.peak.CompareAndSwap(peak, cur) {
			break
		}
	}
	if e.target > 0 && n == e.target {
		e.allOnce.Do(func() { close(e.allEntered) })
	}
	defer e.cur.Add(-1)
	if e.ctxDone {
		select {
		case <-e.releaseAll:
			return ExecutionOutcome{}
		case <-e.release:
			return ExecutionOutcome{}
		case <-ctx.Done():
			return ExecutionOutcome{Err: ctx.Err()}
		}
	}
	select {
	case <-e.releaseAll:
	case <-e.release:
	}
	return ExecutionOutcome{}
}

// waitAllEntered — čaká na prvú vlnu target vstupov (handshake, rozpočet 5 s).
func (e *gatedExecutor) waitAllEntered(t *testing.T) {
	t.Helper()
	select {
	case <-e.allEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("do executoru nevstúpilo %d chainov (ids=%v)", e.target, e.enteredIDs())
	}
}

// waitEntered — prijme n ohlásení vstupu (handshake, rozpočet 5 s).
func (e *gatedExecutor) waitEntered(t *testing.T, n int) []string {
	t.Helper()
	got := make([]string, 0, n)
	for len(got) < n {
		select {
		case id := <-e.entered:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("čakanie na %d. vstup chainu vypršalo (mám %v)", n, got)
		}
	}
	return got
}

// enteredIDs — race-safe kópia ID v poradí vstupov do executoru.
func (e *gatedExecutor) enteredIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ids...)
}

// releaseOne — uvoľní práve jeden blokovaný beh (unbuffered token).
func (e *gatedExecutor) releaseOne() { e.release <- struct{}{} }

// settleAll — broadcast: všetky blokované (aj budúce) behy dobehnú úspechom.
func (e *gatedExecutor) settleAll() { e.releaseO.Do(func() { close(e.releaseAll) }) }

// peakConcurrency — najvyšší počet súbežne bežiacich Run volaní.
func (e *gatedExecutor) peakConcurrency() int64 { return e.peak.Load() }

// --- AK-1 ---

// TestProcessDue_ConcurrentClaimsUpToMaxConcurrent — AK-1: 3 queued +
// MaxConcurrent=3 → processDue claimne všetky 3 naraz (chains vstúpia do
// executoru), inflight=3, 3 riadky sú investigating a 4. queued riadok
// NESMIE byť claimnutý (slot budget). Po uvoľnení dobehnú do closed.
func TestProcessDue_ConcurrentClaimsUpToMaxConcurrent(t *testing.T) {
	ctx := context.Background()
	store := orderedWith(
		&Investigation{ID: "a1", ClusterID: "c1", State: StateQueued, Attempt: 1},
		&Investigation{ID: "a2", ClusterID: "c2", State: StateQueued, Attempt: 1},
		&Investigation{ID: "a3", ClusterID: "c3", State: StateQueued, Attempt: 1},
		&Investigation{ID: "a4", ClusterID: "c4", State: StateQueued, Attempt: 1},
	)
	exec := newGatedExecutor(3, false)
	m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxConcurrentN(3)})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	exec.waitAllEntered(t)
	if got := m.inflight.Load(); got != 3 {
		t.Fatalf("inflight = %d, want 3 (MaxConcurrent=3)", got)
	}
	if got := countState(t, store, StateInvestigating); got != 3 {
		t.Fatalf("investigating = %d, want 3 (AK-1)", got)
	}
	if got := countState(t, store, StateQueued); got != 1 {
		t.Fatalf("queued = %d, want 1 (4. riadok sa nesmie claimnúť — slot budget)", got)
	}
	if g, _ := store.Get(ctx, "a4"); g.State != StateQueued {
		t.Fatalf("a4 state=%s, want queued", g.State)
	}
	exec.settleAll()
	m.wg.Wait()
	waitInflight(t, m, 0)
	if got := countState(t, store, StateClosed); got != 3 {
		t.Fatalf("closed = %d, want 3 (AK-1 chains dobehli)", got)
	}
}

// --- AK-2 ---

// TestProcessDue_MaxConcurrentOneSerial — AK-2: MaxConcurrent=1 (aj nil
// default) → vždy práve 1 in-flight; peak concurrency je 1 po celý čas.
func TestProcessDue_MaxConcurrentOneSerial(t *testing.T) {
	t.Run("explicit MaxConcurrent=1", func(t *testing.T) {
		runSerialCase(t, maxConcurrentN(1))
	})
	t.Run("nil default = 1", func(t *testing.T) {
		runSerialCase(t, nil)
	})
}

// runSerialCase — spoločný scenár AK-2: jeden slot, tri sweepy, peak=1.
func runSerialCase(t *testing.T, maxFn func() int) {
	t.Helper()
	ctx := context.Background()
	store := orderedWith(
		&Investigation{ID: "b1", ClusterID: "c1", State: StateQueued, Attempt: 1},
		&Investigation{ID: "b2", ClusterID: "c2", State: StateQueued, Attempt: 1},
		&Investigation{ID: "b3", ClusterID: "c3", State: StateQueued, Attempt: 1},
	)
	exec := newGatedExecutor(1, false)
	m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxFn})

	// Nič nestráca default: nil → presne 1 (sériový beh, AK-2).
	if got := m.maxConcurrent(); got != 1 {
		t.Fatalf("maxConcurrent() = %d, want 1", got)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 1 = %v", err)
	}
	exec.waitAllEntered(t)
	if got := m.inflight.Load(); got != 1 {
		t.Fatalf("inflight = %d, want 1 (MaxConcurrent=1)", got)
	}
	if got := countState(t, store, StateInvestigating); got != 1 {
		t.Fatalf("investigating = %d, want 1", got)
	}
	if got := countState(t, store, StateQueued); got != 2 {
		t.Fatalf("queued = %d, want 2 (ostatné čakajú na slot)", got)
	}
	exec.settleAll()
	m.wg.Wait()

	// Druhý a tretí sweep: vždy ďalší riadok; peak nikdy neprekročí 1.
	for i := 2; i <= 3; i++ {
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("sweep %d = %v", i, err)
		}
		m.wg.Wait()
		if got := countState(t, store, StateClosed); got != i {
			t.Fatalf("po sweep %d: closed=%d, want %d", i, got, i)
		}
	}
	if got := exec.peakConcurrency(); got != 1 {
		t.Fatalf("peak concurrency = %d, want 1 (AK-2: nikdy 2 súbežne)", got)
	}
	if got := m.inflight.Load(); got != 0 {
		t.Fatalf("inflight = %d po dobehnutí, want 0", got)
	}
}

// --- AK-3 ---

// TestProcessDue_SlotReleasedAfterTerminal — AK-3: 4 queued + MaxConcurrent=3
// → sweep 1 claimne 3. Po dokončení PRESNE jedného chainu (slot sa uvoľní)
// sweep 2 bez reštartu claimne 4. riadok → všetky 4 dobehnú, inflight=0
// (žiadny leak slotu).
func TestProcessDue_SlotReleasedAfterTerminal(t *testing.T) {
	ctx := context.Background()
	store := orderedWith(
		&Investigation{ID: "c1", ClusterID: "c1", State: StateQueued, Attempt: 1},
		&Investigation{ID: "c2", ClusterID: "c2", State: StateQueued, Attempt: 1},
		&Investigation{ID: "c3", ClusterID: "c3", State: StateQueued, Attempt: 1},
		&Investigation{ID: "c4", ClusterID: "c4", State: StateQueued, Attempt: 1},
	)
	exec := newGatedExecutor(3, false)
	m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxConcurrentN(3)})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 1 = %v", err)
	}
	exec.waitAllEntered(t)
	if got := countState(t, store, StateInvestigating); got != 3 {
		t.Fatalf("sweep 1: investigating=%d, want 3", got)
	}
	if got := countState(t, store, StateQueued); got != 1 {
		t.Fatalf("sweep 1: queued=%d, want 1", got)
	}

	// Dokonči PRÁVE jeden chain (token pre jeden blokovaný beh) a počkaj na
	// jeho terminál + uvoľnenie slotu (atomic inflight).
	exec.releaseOne()
	waitInvCount(t, store, StateClosed, 1)
	waitInflight(t, m, 2)

	// Sweep 2 bez reštartu: voľný slot musí claimnúť 4. riadok.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 2 = %v", err)
	}
	if got := m.inflight.Load(); got != 3 {
		t.Fatalf("sweep 2: inflight=%d, want 3 (4. claim po uvoľnení slotu)", got)
	}
	if g, _ := store.Get(ctx, "c4"); g.State != StateInvestigating {
		t.Fatalf("c4 state=%s, want investigating (AK-3: claim bez reštartu)", g.State)
	}

	exec.settleAll()
	m.wg.Wait()
	waitInflight(t, m, 0)
	if got := countState(t, store, StateClosed); got != 4 {
		t.Fatalf("closed = %d, want 4 (všetky chains dobehli)", got)
	}
}

// --- AK-4 ---

// TestProcessDue_CtxCancelNoOrphanAfterRecover — AK-4: MaxConcurrent=2, chains
// vstúpia do ctx-bound executoru → cancel ctx → wg.Wait (Run semantika).
// Shutdown-abort guard nesmie zapísať terminálny failed/stalled: riadky
// ostávajú investigating. Čerstvý Manager na TOM ISTOM store + Recover ich
// vráti do queued → 0 orphaned investigating, 0 failed.
func TestProcessDue_CtxCancelNoOrphanAfterRecover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := orderedWith(
		&Investigation{ID: "d1", ClusterID: "c1", State: StateQueued, Attempt: 1},
		&Investigation{ID: "d2", ClusterID: "c2", State: StateQueued, Attempt: 1},
		&Investigation{ID: "d3", ClusterID: "c3", State: StateQueued, Attempt: 1},
	)
	ev := newFakeEvents()
	exec := newGatedExecutor(2, true)
	m := NewManager(Options{Investigations: store, Events: ev, Executor: exec, MaxConcurrent: maxConcurrentN(2)})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	exec.waitAllEntered(t)
	cancel()
	m.wg.Wait() // Run by tu urobil to isté (ctx.Done → wg.Wait).

	// Shutdown-abort: žiadny wrongful failed/stalled z cancelu.
	if got := countState(t, store, StateInvestigating); got != 2 {
		t.Fatalf("po cancele: investigating=%d, want 2 (shutdown-abort necháva riadok)", got)
	}
	if got := countState(t, store, StateQueued); got != 1 {
		t.Fatalf("po cancele: queued=%d, want 1", got)
	}
	if got := countState(t, store, StateFailed); got != 0 {
		t.Fatalf("po cancele: failed=%d, want 0 (cancel nesmie vyrobiť failed)", got)
	}
	if got := countState(t, store, StateStalled); got != 0 {
		t.Fatalf("po cancele: stalled=%d, want 0", got)
	}

	// Recover na čerstvom Manageri (kill -9 pattern) → späť do queued.
	fresh := NewManager(Options{Investigations: store, Events: ev, Executor: exec})
	if err := fresh.Recover(context.Background()); err != nil {
		t.Fatalf("Recover = %v", err)
	}
	if got := countState(t, store, StateInvestigating); got != 0 {
		t.Fatalf("po Recover: investigating=%d, want 0 (žiadny orphan)", got)
	}
	if got := countState(t, store, StateQueued); got != 3 {
		t.Fatalf("po Recover: queued=%d, want 3", got)
	}
	if got := countState(t, store, StateFailed); got != 0 {
		t.Fatalf("po Recover: failed=%d, want 0", got)
	}
}

// --- skipClaimForLLMHealth pod súbežnosťou ---

// TestProcessDue_HealthSkipRowsNeverSpawnUnderConcurrency — health-skip
// (llm_unavailable + probe false) nesmie spawnúť chain ani pod MaxConcurrent>1;
// zdravý riadok za skipnutými sa claimne normálne.
func TestProcessDue_HealthSkipRowsNeverSpawnUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	store := orderedWith(
		&Investigation{ID: "h1", ClusterID: "c1", State: StateQueued, Attempt: 1, StallReason: StallReasonLLMUnavailable, StartedAt: base},
		&Investigation{ID: "h2", ClusterID: "c2", State: StateQueued, Attempt: 1, StallReason: StallReasonLLMUnavailable, StartedAt: base},
		&Investigation{ID: "ok1", ClusterID: "c3", State: StateQueued, Attempt: 1, StartedAt: base.Add(2 * time.Minute)},
	)
	exec := newGatedExecutor(0, false)
	m := NewManager(Options{
		Investigations: store,
		Events:         newFakeEvents(),
		Executor:       exec,
		LLMHealthProbe: func() bool { return false },
		MaxConcurrent:  maxConcurrentN(2),
	})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	exec.waitEntered(t, 1)
	if got := exec.enteredIDs(); !slices.Equal(got, []string{"ok1"}) {
		t.Fatalf("executor vstupy = %v, want [ok1] (health-skip riadky sa nespawnujú)", got)
	}
	if got := countState(t, store, StateQueued); got != 2 {
		t.Fatalf("queued = %d, want 2 (skipnuté riadky bez zmeny)", got)
	}
	if got := m.inflight.Load(); got != 1 {
		t.Fatalf("inflight = %d, want 1", got)
	}
	exec.settleAll()
	m.wg.Wait()
	for _, id := range []string{"h1", "h2"} {
		if g, _ := store.Get(ctx, id); g.State != StateQueued {
			t.Fatalf("%s state=%s, want queued (skip nemení stav)", id, g.State)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
