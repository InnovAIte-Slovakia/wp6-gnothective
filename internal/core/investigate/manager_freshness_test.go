package investigate

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// --- fakes pre claim-freshness processDue (AK-1..AK-4) ---

// orderedFakeInv — obal okolo fakeInvestigations s deterministickým poradím
// ListByStates podľa SQL kontraktu claim fronty (priority ASC, started_at
// NULLS FIRST, id — repo_investigation.go ListByState) + počítadlom čítaní.
// Základný fake iteruje Go mapu (nedeterministicky), preto AK-1/AK-2
// potrebujú tento obal; sort je zrkadlom dotazu, nie jeho zmenou.
type orderedFakeInv struct {
	*fakeInvestigations
	mu    sync.Mutex
	reads [][]State
}

// orderedWith — ordered store predplnený riadkami (seed = priamy vklad).
func orderedWith(rows ...*Investigation) *orderedFakeInv {
	o := &orderedFakeInv{fakeInvestigations: newFakeInvestigations()}
	for _, r := range rows {
		o.seed(r)
	}
	return o
}

// ListByStates — deterministické poradie (SQL kontrakt) + záznam volania.
func (o *orderedFakeInv) ListByStates(ctx context.Context, states ...State) ([]*Investigation, error) {
	out, err := o.fakeInvestigations.ListByStates(ctx, states...)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.reads = append(o.reads, append([]State(nil), states...))
	o.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		aZero, bZero := a.StartedAt.IsZero(), b.StartedAt.IsZero()
		if aZero != bZero {
			return aZero // NULLS FIRST: nulový čas pred ostatnými.
		}
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.Before(b.StartedAt)
		}
		return a.ID < b.ID
	})
	return out, nil
}

// queuedReads — počet ListByStates(queued) volaní (claim fronta v processDue).
func (o *orderedFakeInv) queuedReads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, r := range o.reads {
		if len(r) == 1 && r[0] == StateQueued {
			n++
		}
	}
	return n
}

// stalledReads — počet ListByStates(stalled) volaní (processStalled).
func (o *orderedFakeInv) stalledReads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, r := range o.reads {
		if len(r) == 1 && r[0] == StateStalled {
			n++
		}
	}
	return n
}

// atomicFakeInv — ordered store + atomický Claim (atomicClaimer kapacita):
// mutex serializuje rozhodnutie AJ preklopenie stavu, takže claimed=false
// znamená presne „riadok už nie je queued" (zrkadlo guardovaného UPDATE
// v InvestigationBridge.Claim). adversarial=true navyše simuluje najhorší
// prípad z MUST-VERIFY: hlási claimed=false, hoci riadok OSTÁVA queued —
// terminácia processDue musí držať aj vtedy (attempted-set).
type atomicFakeInv struct {
	*orderedFakeInv
	ev               *fakeEvents
	mu               sync.Mutex
	claimedTrue      int
	claimedFalse     int // riadok nebol queued (guard rejection).
	adversarialSkips int // claimed=false + riadok ostal queued.
	adversarial      bool
	// onClaim — voliteľný hook po úspešnom claime (mimo mutexu? nie: cancel()
	// je čistá funkcia bez re-entry do faku, preto ho voláme pod mutexom, aby
	// poradie claimov ostalo deterministické). Používa ho ctx-cancel test na
	// zrušenie medzi claimmi (review finding).
	onClaim func(id string)
}

// newAtomicFake — prázdny atomický store s vlastným event logom.
func newAtomicFake() *atomicFakeInv {
	return &atomicFakeInv{orderedFakeInv: orderedWith(), ev: newFakeEvents()}
}

// Claim — zrkadlo InvestigationBridge.Claim (row+event v jednej „tx"):
// claimed=false práve vtedy, keď riadok nie je queued; úspech preklopí stav
// a pripíše state_transition event (návrat = seq PRED claim eventom).
func (a *atomicFakeInv) Claim(ctx context.Context, inv *Investigation, to State, reason string) (*Investigation, int64, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, err := a.Get(ctx, inv.ID)
	if err != nil {
		// Neexistujúci riadok = čistá strata súboja (guard semantika).
		return inv, 0, false, nil
	}
	if a.adversarial {
		a.adversarialSkips++
		return cur, 0, false, nil
	}
	if cur.State != StateQueued {
		a.claimedFalse++
		return cur, 0, false, nil
	}
	seq, err := a.ev.LastSeq(ctx, inv.ID)
	if err != nil {
		return nil, 0, false, err
	}
	cur.State = to
	if err := a.Update(ctx, cur); err != nil {
		return nil, 0, false, err
	}
	payload, err := TransitionPayload{From: StateQueued, To: to, Attempt: cur.Attempt, Reason: reason}.Marshal()
	if err != nil {
		return nil, 0, false, err
	}
	if err := a.ev.Append(ctx, inv.ID, seq+1, EventTypeStateTransition, payload); err != nil {
		return nil, 0, false, err
	}
	a.claimedTrue++
	inv.State = to // zrkadlenie perzistovaného stavu na odovzdanom riadku (ako bridge).
	hook := a.onClaim
	if hook != nil {
		hook(inv.ID)
	}
	return cur, seq, true, nil
}

// counts — snapshot počítadiel claimov (race-safe po wg.Wait v AK-3a).
func (a *atomicFakeInv) counts() (claimedTrue, claimedFalse, adversarialSkips int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.claimedTrue, a.claimedFalse, a.adversarialSkips
}

// orderExecutor — Executor seam pre claim-freshness: zapisuje InvestigationID
// v poradí claimov a umožňuje hook počas behu (napr. seed nového P1 do
// fronty alebo cancel ctx); výsledok je vždy úspech bez chyby.
type orderExecutor struct {
	mu    sync.Mutex
	order []string
	onRun func(id string)
}

func (e *orderExecutor) Run(_ context.Context, in ExecutionInput) ExecutionOutcome {
	e.mu.Lock()
	e.order = append(e.order, in.InvestigationID)
	hook := e.onRun
	e.mu.Unlock()
	if hook != nil {
		hook(in.InvestigationID)
	}
	return ExecutionOutcome{}
}

// claimed — kópia poradia claimov (race-safe).
func (e *orderExecutor) claimed() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.order...)
}

// --- AK-1: čerstvá P1 uprostred sweepu ---

// TestProcessDue_FreshReadClaimsNewP1MidSweep — AK-1 (jadro) v
// asynchrónnej sémantike (review finding): sweep claimne P2-a a jeho chain beží v
// gorutine (slot ostáva obsadený). Počas behu pribudne nová P1; nasledujúci
// sweep musí prečítať frontu ZNOVA a claimnúť P1 skôr než staršiu P2-b.
// Deterministické riadenie: gatedExecutor blokuje chain a test uvoľňuje behy
// po jednom (kanálový handshake, žiadne spánky — audit A4).
func TestProcessDue_FreshReadClaimsNewP1MidSweep(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	store := orderedWith(
		&Investigation{ID: "p2a", ClusterID: "c2a", State: StateQueued, Attempt: 1, Priority: PrioP2, StartedAt: base},
		&Investigation{ID: "p2b", ClusterID: "c2b", State: StateQueued, Attempt: 1, Priority: PrioP2, StartedAt: base.Add(time.Minute)},
	)
	exec := newGatedExecutor(0, false)
	m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxConcurrentN(1)})

	// Sweep 1: claim P2-a, chain sa zablokuje v executorovi (slot zostáva obsadený).
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 1 = %v", err)
	}
	if got := exec.waitEntered(t, 1); got[0] != "p2a" {
		t.Fatalf("sweep 1 claim = %v, want p2a", got)
	}
	// Nová P1 prichádza POČAS behu prvého chainu (mutable fronta).
	store.seed(&Investigation{ID: "p1new", ClusterID: "c1n", State: StateQueued, Attempt: 1, Priority: PrioP1, StartedAt: base.Add(2 * time.Minute)})
	exec.releaseOne()
	m.wg.Wait()

	// Sweep 2: čerstvý ListByStates musí vybrať P1, NIE P2-b zo starého snapshotu.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 2 = %v", err)
	}
	if got := exec.waitEntered(t, 1); got[0] != "p1new" {
		t.Fatalf("sweep 2 claim = %v, want p1new (fresh-read priorita; P2-b sa nesmie predbehnúť)", got)
	}
	exec.releaseOne()
	m.wg.Wait()

	// Sweep 3: zostáva P2-b.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("sweep 3 = %v", err)
	}
	if got := exec.waitEntered(t, 1); got[0] != "p2b" {
		t.Fatalf("sweep 3 claim = %v, want p2b", got)
	}
	exec.releaseOne()
	m.wg.Wait()

	want := []string{"p2a", "p1new", "p2b"}
	if got := exec.enteredIDs(); !slices.Equal(got, want) {
		t.Fatalf("poradie claimov = %v, want %v (AK-1: po P2-a musí prísť čerstvá P1, nie P2-b zo starého snapshotu)", got, want)
	}
	for _, id := range want {
		waitInvState(t, store, id, StateClosed)
	}
}

// --- AK-2: FIFO tiebreak v rámci priority nezmenený ---

// TestProcessDue_FifoWithinPriorityUnchanged — AK-2: poradie claimu drží
// kontrakt ListByState (priority ASC, started_at NULLS FIRST, id): staršia
// P1 pred novšou P1 (FIFO v rámci priority), obe pred P2 napriek tomu, že
// P2 má skorší started_at; test zrkadlí SQL, ordering dotaz sa nemení.
// review finding: jeden slot + gatedExecutor → každý sweep claimne práve jeden
// riadok, takže poradie vstupov do executoru = poradie claimov.
func TestProcessDue_FifoWithinPriorityUnchanged(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	store := orderedWith(
		&Investigation{ID: "p1old", ClusterID: "c1o", State: StateQueued, Attempt: 1, Priority: PrioP1, StartedAt: base},
		&Investigation{ID: "p1new", ClusterID: "c1n", State: StateQueued, Attempt: 1, Priority: PrioP1, StartedAt: base.Add(3 * time.Minute)},
		&Investigation{ID: "p2a", ClusterID: "c2a", State: StateQueued, Attempt: 1, Priority: PrioP2, StartedAt: base.Add(time.Minute)},
	)
	exec := newGatedExecutor(0, false)
	m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxConcurrentN(1)})

	want := []string{"p1old", "p1new", "p2a"}
	for i, id := range want {
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("sweep %d = %v", i+1, err)
		}
		if got := exec.waitEntered(t, 1); got[0] != id {
			t.Fatalf("sweep %d claim = %v, want %s (FIFO v rámci priority: staršia P1 prvá; P2 po P1)", i+1, got, id)
		}
		exec.releaseOne()
		m.wg.Wait()
	}
	if got := exec.enteredIDs(); !slices.Equal(got, want) {
		t.Fatalf("poradie claimov = %v, want %v", got, want)
	}
}

// --- AK-3a: dva behy nikdy nedvojclaimnú ten istý riadok ---

// TestProcessDue_ConcurrentRunsNoDoubleClaim — AK-3a: dva súbežné processDue
// behy nesmú claimnúť ten istý riadok dvakrát (atomický Claim guard — druhý
// dostane claimed=false a preskočí bez chyby). review finding: MaxConcurrent=2 +
// gatedExecutor (chainy blokujú) → obidva behy sa zmestia do slot budgetu,
// každá investigácia sa vykoná práve raz a riadky dobehnú do closed.
func TestProcessDue_ConcurrentRunsNoDoubleClaim(t *testing.T) {
	ctx := context.Background()
	store := newAtomicFake()
	store.seed(&Investigation{ID: "q1", ClusterID: "c1", State: StateQueued, Attempt: 1})
	store.seed(&Investigation{ID: "q2", ClusterID: "c2", State: StateQueued, Attempt: 1})
	exec := newGatedExecutor(0, false)
	m := NewManager(Options{Investigations: store, Events: store.ev, Executor: exec, MaxConcurrent: maxConcurrentN(2)})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = m.processDue(ctx) }()
	go func() { defer wg.Done(); errs[1] = m.processDue(ctx) }()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("súbežné processDue sa neukončili (možný spin) — AK-3")
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("processDue #%d = %v", i+1, err)
		}
	}
	// Oba chainy vstúpili do executoru — slot budget 2 je plne obsadený.
	exec.waitEntered(t, 2)
	order := exec.enteredIDs()
	if len(order) != 2 {
		t.Fatalf("executor volaní = %d (%v), want 2 (každá investigácia práve raz)", len(order), order)
	}
	seen := map[string]int{}
	for _, id := range order {
		seen[id]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%s claimnutá %d×, want 1 (dvojitý claim)", id, n)
		}
	}
	if ct, _, _ := store.counts(); ct != 2 {
		t.Fatalf("claimedTrue = %d, want 2", ct)
	}
	if got := m.inflight.Load(); got != 2 {
		t.Fatalf("inflight = %d, want 2 (oba claimy bežia)", got)
	}
	exec.settleAll()
	m.wg.Wait()
	for _, id := range []string{"q1", "q2"} {
		waitInvState(t, store, id, StateClosed)
	}
	if got := len(exec.enteredIDs()); got != 2 {
		t.Fatalf("po dobehnutí executor volaní = %d, want 2 (žiadny re-claim)", got)
	}
}

// --- AK-3b: protivník claimed=false + riadok ostáva queued ---

// TestProcessDue_AdversarialClaimedFalseTerminates — AK-3b (MUST-VERIFY):
// protivník hlási claimed=false, HOCI riadok OSTÁVA queued (horší prípad než
// reálny guard bridge.Claim, kde false ⇒ riadok už nie je queued). Sweep
// musí aj tak skončiť: attempted-set vyradí ID z ďalšieho výberu → presne
// jeden pokus + jedna záverečná prázdna kontrola čítania, bez chyby.
func TestProcessDue_AdversarialClaimedFalseTerminates(t *testing.T) {
	ctx := context.Background()
	store := newAtomicFake()
	store.adversarial = true
	store.seed(&Investigation{ID: "w1", ClusterID: "c1", State: StateQueued, Attempt: 1})
	exec := &orderExecutor{}
	m := NewManager(Options{Investigations: store, Events: store.ev, Executor: exec})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v (adversarial skip nesmie vrátiť chybu)", err)
	}
	if reads := store.queuedReads(); reads != 2 {
		t.Fatalf("ListByStates(queued) volaní = %d, want 2 (1 pokus + 1 prázdna kontrola; attempted-set drží termináciu)", reads)
	}
	if _, _, skips := store.counts(); skips != 1 {
		t.Fatalf("adversarial skips = %d, want 1", skips)
	}
	if got := exec.claimed(); len(got) != 0 {
		t.Fatalf("executor volaný pri skip-only sweepe: %v", got)
	}
	g, _ := store.Get(ctx, "w1")
	if g.State != StateQueued || g.Attempt != 1 {
		t.Fatalf("riadok zmenený (state=%s attempt=%d), want queued/1", g.State, g.Attempt)
	}
}

// --- AK-3c: skipClaimForLLMHealth — jeden pokus za sweep ---

// TestProcessDue_HealthSkipTerminatesOneAttemptPerSweep — AK-3c:
// skipClaimForLLMHealth (riadok predtým stalli na llm_unavailable a probe
// hlási nedostupnosť) necháva riadok queued — pôvodná snapshot sémantika =
// jeden pokus za sweep. Nový loop ho nesmie vyberať dokola: presne 1 pokus
// + 1 prázdna kontrola, riadok bez zmeny, executor nevolaný.
func TestProcessDue_HealthSkipTerminatesOneAttemptPerSweep(t *testing.T) {
	ctx := context.Background()
	store := orderedWith(&Investigation{ID: "h1", ClusterID: "c1", State: StateQueued, Attempt: 1, StallReason: StallReasonLLMUnavailable})
	exec := &orderExecutor{}
	m := NewManager(Options{
		Investigations: store,
		Events:         newFakeEvents(),
		Executor:       exec,
		LLMHealthProbe: func() bool { return false },
	})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if reads := store.queuedReads(); reads != 2 {
		t.Fatalf("ListByStates(queued) volaní = %d, want 2 (1 pokus + 1 kontrola)", reads)
	}
	if got := exec.claimed(); len(got) != 0 {
		t.Fatalf("executor volaný napriek health skipu: %v", got)
	}
	g, _ := store.Get(ctx, "h1")
	if g.State != StateQueued {
		t.Fatalf("state=%s, want queued (skip nesmie meniť stav)", g.State)
	}
}

// --- AK-4: čítania rastú lineárne s claimmi ---

// TestProcessDue_ListReadsLinearInClaims — AK-4 (review finding slot semantika)
// ListByStates(queued) čítania sú lineárne voči claimom. Presné počty na
// sweep: fronta vyčerpaná so zvyšnými slotmi = spawny + 1 (záverečná prázdna
// kontrola); slot-full exit = spawny (žiadne ďalšie čítanie); prázdna fronta
// = 1 čítanie, 0 spawnov. processStalled prečíta stalled frontu práve raz.
func TestProcessDue_ListReadsLinearInClaims(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		n          int
		max        int
		wantQueued int
		wantSpawns int
	}{
		{name: "rows=3 max=8 (fronta vyčerpaná + prázdna kontrola)", n: 3, max: 8, wantQueued: 4, wantSpawns: 3},
		{name: "rows=5 max=8 (fronta vyčerpaná + prázdna kontrola)", n: 5, max: 8, wantQueued: 6, wantSpawns: 5},
		{name: "rows=0 max=3 (prázdna fronta)", n: 0, max: 3, wantQueued: 1, wantSpawns: 0},
		{name: "rows=5 max=2 (slot-full exit číta 0×)", n: 5, max: 2, wantQueued: 2, wantSpawns: 2},
		{name: "rows=3 max=3 (budget vyčerpaný presne bez prázdnej kontroly)", n: 3, max: 3, wantQueued: 3, wantSpawns: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := make([]*Investigation, 0, tc.n)
			for i := 0; i < tc.n; i++ {
				rows = append(rows, &Investigation{
					ID:        "q" + strconv.Itoa(i),
					ClusterID: "c",
					State:     StateQueued,
					Attempt:   1,
					StartedAt: base.Add(time.Duration(i) * time.Minute),
				})
			}
			store := orderedWith(rows...)
			exec := newGatedExecutor(0, false)
			m := NewManager(Options{Investigations: store, Events: newFakeEvents(), Executor: exec, MaxConcurrent: maxConcurrentN(tc.max)})

			if err := m.processDue(ctx); err != nil {
				t.Fatalf("processDue = %v", err)
			}
			if tc.wantSpawns > 0 {
				// Gated chainy držia sloty → počty čítaní sú deterministické.
				exec.waitEntered(t, tc.wantSpawns)
			}
			if got := store.queuedReads(); got != tc.wantQueued {
				t.Fatalf("ListByStates(queued) volaní = %d, want %d (spawny=%d)", got, tc.wantQueued, tc.wantSpawns)
			}
			if got := len(exec.enteredIDs()); got != tc.wantSpawns {
				t.Fatalf("spawnov = %d, want %d", got, tc.wantSpawns)
			}
			if got := store.stalledReads(); got != 1 {
				t.Fatalf("ListByStates(stalled) volaní = %d, want 1 (processStalled raz za sweep, AK-5)", got)
			}
			exec.settleAll()
			m.wg.Wait()
		})
	}
}

// --- ctx.Done medzi claimmi ---

// TestProcessDue_CtxCancelBetweenClaims — zrušený ctx MEDZI claimmi:
// cancel sa vyvolá po úspešnom claime c1a (hook v atomickom store faku), takže
// loop na ďalšej iterácii vidí ctx.Done a vráti context.Canceled ešte pred
// claimom c2a. Už spawnutý chain c1a môže dobehnúť (fake executor ignoruje
// ctx; produkčný ctx-bound executor by riadok nechal investigating a Recover
// by ho vrátil — pin v AK-4 teste). Deterministické, bez spánkov.
func TestProcessDue_CtxCancelBetweenClaims(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newAtomicFake()
	store.seed(&Investigation{ID: "c1a", ClusterID: "c1", State: StateQueued, Attempt: 1})
	store.seed(&Investigation{ID: "c2a", ClusterID: "c2", State: StateQueued, Attempt: 1})
	store.onClaim = func(id string) {
		if id == "c1a" {
			cancel()
		}
	}
	exec := &orderExecutor{}
	m := NewManager(Options{Investigations: store, Events: store.ev, Executor: exec})

	err := m.processDue(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("processDue = %v, want context.Canceled", err)
	}
	m.wg.Wait()
	if got := exec.claimed(); !slices.Equal(got, []string{"c1a"}) {
		t.Fatalf("poradie = %v, want [c1a] (druhý claim sa nesmie spustiť po cancel)", got)
	}
	g2, _ := store.Get(context.Background(), "c2a")
	if g2.State != StateQueued {
		t.Fatalf("c2a state=%s, want queued (nedotknutý po cancel)", g2.State)
	}
	g1, _ := store.Get(context.Background(), "c1a")
	if g1.State != StateClosed {
		t.Fatalf("c1a state=%s, want closed (spawnutý chain dobehol; fake executor ignoruje ctx)", g1.State)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: claim-freshness testy prepísané na async slot sémantiku — gatedExecutor handshake, presné ListByStates počty per sweep, cancel hook medzi claimmi)
