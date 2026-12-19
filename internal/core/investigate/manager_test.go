package investigate

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// --- fakes (impl advokátov rozhraní; faky len v testoch, Step 3) ---

// fakeInvestigations — in-memory úložisko (kopíruje riadky, aby mutácie cez
// pointer nealiasovali; race-safe cez mutex).
type fakeInvestigations struct {
	mu   sync.Mutex
	rows map[string]*Investigation
}

func newFakeInvestigations() *fakeInvestigations {
	return &fakeInvestigations{rows: map[string]*Investigation{}}
}

// seed — priame vloženie riadku pre Recover/recovery testy.
func (f *fakeInvestigations) seed(inv *Investigation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[inv.ID] = inv
}

func cloneInv(inv *Investigation) *Investigation {
	if inv == nil {
		return nil
	}
	c := *inv
	return &c
}

func (f *fakeInvestigations) Create(_ context.Context, inv *Investigation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[inv.ID]; ok {
		return errors.New("investigate: duplicate id")
	}
	f.rows[inv.ID] = cloneInv(inv)
	return nil
}

func (f *fakeInvestigations) Get(_ context.Context, id string) (*Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[id]
	if !ok {
		return nil, &ErrNotFound{ID: id}
	}
	return cloneInv(row), nil
}

func (f *fakeInvestigations) Update(_ context.Context, inv *Investigation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[inv.ID] = cloneInv(inv)
	return nil
}

func (f *fakeInvestigations) ListByStates(_ context.Context, states ...State) ([]*Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := map[State]bool{}
	for _, s := range states {
		want[s] = true
	}
	var out []*Investigation
	for _, row := range f.rows {
		if want[row.State] {
			out = append(out, cloneInv(row))
		}
	}
	return out, nil
}

func (f *fakeInvestigations) ListByCluster(_ context.Context, clusterID string) ([]*Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*Investigation
	for _, row := range f.rows {
		if row.ClusterID == clusterID {
			out = append(out, cloneInv(row))
		}
	}
	return out, nil
}

func (f *fakeInvestigations) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

// fakeEvents — in-memory event log + záznam sekvencií pre monotónnosť.
type fakeEvents struct {
	mu    sync.Mutex
	byInv map[string][]EventRecord
	seqs  []int64
}

func newFakeEvents() *fakeEvents { return &fakeEvents{byInv: map[string][]EventRecord{}} }

func (f *fakeEvents) seedEvent(id string, rec EventRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byInv[id] = append(f.byInv[id], rec)
}

func (f *fakeEvents) LastSeq(_ context.Context, id string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	evs := f.byInv[id]
	if len(evs) == 0 {
		return 0, nil
	}
	return evs[len(evs)-1].Seq, nil
}

func (f *fakeEvents) Append(_ context.Context, id string, seq int64, eventType string, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byInv[id] = append(f.byInv[id], EventRecord{Seq: seq, EventType: eventType, Payload: payload})
	f.seqs = append(f.seqs, seq)
	return nil
}

func (f *fakeEvents) ListAfter(_ context.Context, id string, afterSeq int64) ([]EventRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []EventRecord
	for _, e := range f.byInv[id] {
		if e.Seq > afterSeq {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeEvents) countFor(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.byInv[id])
}

// recordingFakeEvents — obal okolo fakeEvents: pri každom Append zaznamená
// ctx.Err() v čase volania, aby test overil, že persistCtx (WithoutCancel +
// 10s timeout) nebol zrušený callerom, ani keď caller ctx už je Done.
type recordingFakeEvents struct {
	*fakeEvents
	mu         sync.Mutex
	appendErrs []error
}

func (f *recordingFakeEvents) Append(ctx context.Context, id string, seq int64, eventType string, payload []byte) error {
	f.mu.Lock()
	f.appendErrs = append(f.appendErrs, ctx.Err())
	f.mu.Unlock()
	return f.fakeEvents.Append(ctx, id, seq, eventType, payload)
}

// fakeExecutor — Executor seam: pevná chyba + počítadlo volaní (race-safe).
type fakeExecutor struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (e *fakeExecutor) Run(_ context.Context, _ ExecutionInput) ExecutionOutcome {
	e.mu.Lock()
	e.calls++
	err := e.err
	e.mu.Unlock()
	return ExecutionOutcome{Err: err}
}

func (e *fakeExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// recordingExecutor — Executor fake na overenie priority passthrough (R1b):
// zaznamená posledný ExecutionInput (hlavne Priority) + počíta volania.
type recordingExecutor struct {
	mu   sync.Mutex
	last ExecutionInput
	got  bool
	err  error
}

func (e *recordingExecutor) Run(_ context.Context, in ExecutionInput) ExecutionOutcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.last = in
	e.got = true
	return ExecutionOutcome{Err: e.err}
}

// lastInput — race-safe snapshot posledného ExecutionInput + príznak volania
// (chain gorutina ho plní asynchrónne, review finding).
func (e *recordingExecutor) lastInput() (ExecutionInput, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.last, e.got
}

// fakeStallClassifier — klasifikuje chyby podľa mapy (identita error).
type fakeStallClassifier struct{ match map[error]StallReason }

func (c *fakeStallClassifier) Classify(err error) (StallReason, bool) {
	if c == nil {
		return "", false
	}
	if r, ok := c.match[err]; ok {
		return r, true
	}
	return "", false
}

// fakePolicy — TriggerPolicy seam: allow/deny s carrierom.
type fakePolicy struct {
	allow  bool
	inprog *ErrInvestigationInProgress
}

func (p *fakePolicy) Allow(context.Context, string) TriggerDecision {
	if p == nil || p.allow {
		return TriggerDecision{Allow: true}
	}
	return TriggerDecision{Allow: false, InProgress: p.inprog}
}

const (
	errLlmStr  = "llm_unavailable_error"
	errBoomStr = "unknown_error"
)

// errLlm — zdieľaná inštancia chyby pre executor aj klasifikátor (map lookup
// porovnáva *errorString pointerom, takže instance MUSÍ byť tá istá).
var errLlm = errors.New(errLlmStr)

// --- testy ---

// TestTriggerHappyPathAndClosed — Trigger→queued, processDue→claim→executor→
// verifying→reported→closed; seq monotónne 1..5.
func TestTriggerHappyPathAndClosed(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       &fakeExecutor{},
		Now:            func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) },
		Jitter:         rand.New(rand.NewSource(1)).Float64,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	got, _ := inv.Get(ctx, created.ID)
	if got.State != StateQueued || got.Attempt != 1 {
		t.Fatalf("po Trigger: state=%s attempt=%d, want queued/1", got.State, got.Attempt)
	}
	if ev.countFor(created.ID) != 1 {
		t.Fatalf("po Trigger: %d eventov, want 1", ev.countFor(created.ID))
	}

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: chain beží v gorutine — join pred assertom closed aj seq.
	m.wg.Wait()
	final, _ := inv.Get(ctx, created.ID)
	if final.State != StateClosed {
		t.Fatalf("po processDue: state=%s, want closed", final.State)
	}
	if final.FinishedAt.IsZero() {
		t.Fatalf("closed investigácia má mať FinishedAt (reported→closed terminálny chain)")
	}
	want := []int64{1, 2, 3, 4, 5}
	if len(ev.seqs) != len(want) {
		t.Fatalf("seqs = %v, want %v", ev.seqs, want)
	}
	for i, s := range want {
		if ev.seqs[i] != s {
			t.Fatalf("seq[%d] = %d, want %d (monotónnosť)", i, ev.seqs[i], s)
		}
	}
}

// TestTriggerDuplicateGuard — existujúca ne-terminálna blokuje nový Trigger
// (ErrInvestigationInProgress carrier, žiadny nový riadok). Stalled riadok
// nesie deklarovaný re-queue backoff DelayFor(stall_reason) namiesto 0
// (review finding AK-3); queued/investigating (skutočne bežiaca práca) ostávajú 0.
func TestTriggerDuplicateGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("bežiaca investigácia blokuje nový Trigger", func(t *testing.T) {
		inv := newFakeInvestigations()
		m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Executor: &fakeExecutor{}})

		first, err := m.Trigger(ctx, "c1")
		if err != nil {
			t.Fatalf("prvý Trigger = %v", err)
		}
		_, err = m.Trigger(ctx, "c1")
		if err == nil {
			t.Fatalf("druhý Trigger mal vrátiť ErrInvestigationInProgress")
		}
		var ip *ErrInvestigationInProgress
		if !errors.As(err, &ip) {
			t.Fatalf("druhý Trigger: chyba %T, want *ErrInvestigationInProgress", err)
		}
		if ip.InvestigationID != first.ID {
			t.Fatalf("carrier ID = %s, want %s", ip.InvestigationID, first.ID)
		}
		if inv.count() != 1 {
			t.Fatalf("po druhom Trigger: %d riadkov, want 1 (žiadny nový)", inv.count())
		}
	})

	t.Run("stalled riadok nesie RetryAfter z DelayFor(stall_reason)", func(t *testing.T) {
		inv := newFakeInvestigations()
		m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Executor: &fakeExecutor{}})
		now := time.Now().UTC()
		inv.seed(&Investigation{
			ID: "inv-stalled", ClusterID: "c-stall", State: StateStalled,
			StallReason: StallReasonStepLimit, Attempt: 1,
			StartedAt: now, CreatedAt: now,
		})

		_, err := m.Trigger(ctx, "c-stall")
		if err == nil {
			t.Fatal("Trigger na stalled klaster mal vrátiť ErrInvestigationInProgress")
		}
		var ip *ErrInvestigationInProgress
		if !errors.As(err, &ip) {
			t.Fatalf("chyba %T, want *ErrInvestigationInProgress", err)
		}
		if want := DelayFor(StallReasonStepLimit); ip.RetryAfter != want {
			t.Fatalf("RetryAfter = %v, want %v (DelayFor(step_limit), nie 0)", ip.RetryAfter, want)
		}
	})

	t.Run("queued riadok ostáva RetryAfter 0", func(t *testing.T) {
		inv := newFakeInvestigations()
		m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), Executor: &fakeExecutor{}})
		now := time.Now().UTC()
		// StallReason ostáva z predošlého stallu (requeue ho nemaže) — backoff
		// sa nesmie deklarovať, riadok je claimovateľný hneď.
		inv.seed(&Investigation{
			ID: "inv-queued", ClusterID: "c-queued", State: StateQueued,
			StallReason: StallReasonStepLimit, Attempt: 1,
			StartedAt: now, CreatedAt: now,
		})

		_, err := m.Trigger(ctx, "c-queued")
		var ip *ErrInvestigationInProgress
		if !errors.As(err, &ip) {
			t.Fatalf("chyba %T, want *ErrInvestigationInProgress", err)
		}
		if ip.RetryAfter != 0 {
			t.Fatalf("RetryAfter = %v, want 0 (queued = bežiaca práca, žiadny stall backoff)", ip.RetryAfter)
		}
	})
}

// TestClaim_PassesPriorityIntoExecutionInput — R1b: claim prepíše ExecutionInput
// .Priority z Investigation.Priority (NormalizePriority). S WithPriority(PrioP1)
// (funnel P1 band) → PrioP1; bez optiony → zero → downstream PrioP4.
func TestClaim_PassesPriorityIntoExecutionInput(t *testing.T) {
	ctx := context.Background()

	t.Run("P1 band-derived priority preserved do ExecutionInput", func(t *testing.T) {
		inv := newFakeInvestigations()
		ev := newFakeEvents()
		exec := &recordingExecutor{}
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: exec})

		created, err := m.Trigger(ctx, "c1", WithPriority(PrioP1))
		if err != nil {
			t.Fatalf("Trigger = %v", err)
		}
		if got, _ := inv.Get(ctx, created.ID); got.Priority != PrioP1 {
			t.Fatalf("investigation.Priority = %v, want P1", got.Priority)
		}

		if err := m.processDue(ctx); err != nil {
			t.Fatalf("processDue = %v", err)
		}
		// review finding: ExecutionInput plní chain gorutina — join pred assertom.
		m.wg.Wait()
		last, got := exec.lastInput()
		if !got {
			t.Fatalf("executor nebol volaný (claim)")
		}
		if last.Priority != PrioP1 {
			t.Fatalf("ExecutionInput.Priority = %v, want P1 (passthrough z Investigation)", last.Priority)
		}
	})

	t.Run("zero priority → PrioP4 normalizované v ExecutionInput", func(t *testing.T) {
		inv := newFakeInvestigations()
		ev := newFakeEvents()
		exec := &recordingExecutor{}
		m := NewManager(Options{Investigations: inv, Events: ev, Executor: exec})

		_, err := m.Trigger(ctx, "c2") // bez WithPriority → zero
		if err != nil {
			t.Fatalf("Trigger = %v", err)
		}
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("processDue = %v", err)
		}
		// review finding: ExecutionInput plní chain gorutina — join pred assertom.
		m.wg.Wait()
		last, got := exec.lastInput()
		if !got || last.Priority != PrioP4 {
			t.Fatalf("ExecutionInput.Priority = %v (exec.got=%v), want P4 (NormalizePriority zo zero)", last.Priority, got)
		}
	})
}

// TestTriggerPolicyDeny — politika zamietne → carrier, žiadny riadok.
func TestTriggerPolicyDeny(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	carrier := &ErrInvestigationInProgress{InvestigationID: "RUN-1", RetryAfter: 5 * time.Minute}
	m := NewManager(Options{
		Investigations: inv,
		Events:         newFakeEvents(),
		Executor:       &fakeExecutor{},
		TriggerPolicy:  &fakePolicy{allow: false, inprog: carrier},
	})

	_, err := m.Trigger(ctx, "c1")
	if err == nil {
		t.Fatalf("deny politika: Trigger mal vrátiť chybu")
	}
	var ip *ErrInvestigationInProgress
	if !errors.As(err, &ip) || ip.InvestigationID != "RUN-1" {
		t.Fatalf("deny: chyba %v, want carrier RUN-1", err)
	}
	if inv.count() != 0 {
		t.Fatalf("deny: vytvorený riadok (%d), want 0", inv.count())
	}
}

// TestStallRetryExhaustion — llm_unavailable ×retry: attempt 1→2→3, potom
// exhaustion → failed (max 2 auto-retry). 4 ticky, medzi nimi posun hodín.
func TestStallRetryExhaustion(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             clock.Now,
		Jitter:          rand.New(rand.NewSource(seedFor("llm"))).Float64,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	// tick A: claim→investigating→fail→stalled(a1).
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickA = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	s1, _ := inv.Get(ctx, created.ID)
	if s1.State != StateStalled || s1.Attempt != 1 {
		t.Fatalf("tickA: state=%s attempt=%d, want stalled/1", s1.State, s1.Attempt)
	}
	if ev.countFor(created.ID) != 4 { // Trigger(new→queued) + investigating + stalled + retry_scheduled
		t.Fatalf("tickA: %d eventov, want 4", ev.countFor(created.ID))
	}

	// tick B: due → requeue(a2) → claim → fail → stalled(a2).
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickB = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	s2, _ := inv.Get(ctx, created.ID)
	if s2.State != StateStalled || s2.Attempt != 2 {
		t.Fatalf("tickB: state=%s attempt=%d, want stalled/2", s2.State, s2.Attempt)
	}

	// tick C: due → requeue(a3) → claim → fail → stalled(a3).
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickC = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	s3, _ := inv.Get(ctx, created.ID)
	if s3.State != StateStalled || s3.Attempt != 3 {
		t.Fatalf("tickC: state=%s attempt=%d, want stalled/3", s3.State, s3.Attempt)
	}

	// tick D: exhausted (attempt 3 > 2) → failed.
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickD = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	fin, _ := inv.Get(ctx, created.ID)
	if fin.State != StateFailed {
		t.Fatalf("tickD: state=%s, want failed (exhaustion po 2 retry)", fin.State)
	}
	if fin.Attempt != 3 {
		t.Fatalf("tickD: attempt=%d, want 3", fin.Attempt)
	}
	if fin.FinishedAt.IsZero() {
		t.Fatalf("failed nemá FinishedAt")
	}
	// monotónnosť sekvencií naprieč celou dráhou.
	for i := 1; i < len(ev.seqs); i++ {
		if ev.seqs[i] <= ev.seqs[i-1] {
			t.Fatalf("seq nie je rastúci: %v", ev.seqs)
		}
	}
	// attempt ≤ 3 (max 2 auto-retry): počet retry_scheduled eventov = 3.
	retries := 0
	for _, e := range ev.byInv[created.ID] {
		if e.EventType == EventTypeRetryScheduled {
			retries++
		}
	}
	if retries != 3 {
		t.Fatalf("retry_scheduled eventov = %d, want 3 (1 + 2 auto-retry)", retries)
	}
}

// TestUnrecognizedErrorFails — neklasifikovateľná chyba → priamo failed (nie
// retryable stall), žiadny retry_scheduled.
func TestUnrecognizedErrorFails(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errors.New(errBoomStr)},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{}}, // nič nerozpozná
	})
	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: chain gorutina — join pred assertom terminálneho stavu.
	m.wg.Wait()
	fin, _ := inv.Get(ctx, created.ID)
	if fin.State != StateFailed {
		t.Fatalf("state=%s, want failed (neuznaná chyba)", fin.State)
	}
	for _, e := range ev.byInv[created.ID] {
		if e.EventType == EventTypeRetryScheduled {
			t.Fatalf("neuznaná chyba nemala naplánovať retry: %+v", e)
		}
	}
}

// TestRecoverBranches — 4 vetvy Recover z eventov: (a) stalled future → keep,
// (b) stalled due → requeue, (c) stalled exhausted → failed,
// (d) investigating → resume→queued.
func TestRecoverBranches(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	base := clock.Now()

	// (a) stalled s budúcim NextRetryAt → keep (žiadna zmena).
	keepStore := seeded(&Investigation{ID: "a", ClusterID: "ca", State: StateStalled, Attempt: 1, StartedAt: base})
	evA := newFakeEvents()
	evA.seedEvent("a", EventRecord{Seq: 1, EventType: EventTypeRetryScheduled,
		Payload: mustRetryPayload(t, RetryPayload{NextRetryAt: base.Add(time.Hour), Attempt: 2})})
	mA := NewManager(Options{Investigations: keepStore, Events: evA, Now: clock.Now})
	beforeA := evA.countFor("a")
	if err := mA.Recover(ctx); err != nil {
		t.Fatalf("Recover(a) = %v", err)
	}
	if g, _ := keepStore.Get(ctx, "a"); g.State != StateStalled {
		t.Fatalf("(a) keep: state=%s, want stalled", g.State)
	}
	if evA.countFor("a") != beforeA {
		t.Fatalf("(a) keep: pridaný event (%d→%d), want nezmenené", beforeA, evA.countFor("a"))
	}

	// (b) stalled due → requeue (attempt++).
	dueStore := seeded(&Investigation{ID: "b", ClusterID: "cb", State: StateStalled, Attempt: 1, StartedAt: base})
	evB := newFakeEvents()
	evB.seedEvent("b", EventRecord{Seq: 1, EventType: EventTypeRetryScheduled,
		Payload: mustRetryPayload(t, RetryPayload{NextRetryAt: base.Add(-time.Minute), Attempt: 2})})
	mB := NewManager(Options{Investigations: dueStore, Events: evB, Now: clock.Now})
	if err := mB.Recover(ctx); err != nil {
		t.Fatalf("Recover(b) = %v", err)
	}
	gb, _ := dueStore.Get(ctx, "b")
	if gb.State != StateQueued || gb.Attempt != 2 {
		t.Fatalf("(b) requeue: state=%s attempt=%d, want queued/2", gb.State, gb.Attempt)
	}

	// (c) stalled exhausted (attempt 3) → failed.
	exhStore := seeded(&Investigation{ID: "c", ClusterID: "cc", State: StateStalled, Attempt: 3, StartedAt: base})
	mc := NewManager(Options{Investigations: exhStore, Events: newFakeEvents(), Now: clock.Now})
	if err := mc.Recover(ctx); err != nil {
		t.Fatalf("Recover(c) = %v", err)
	}
	gc, _ := exhStore.Get(ctx, "c")
	if gc.State != StateFailed {
		t.Fatalf("(c) exhaust: state=%s, want failed", gc.State)
	}

	// (d) investigating bez pending retry → resume→queued.
	midStore := seeded(&Investigation{ID: "d", ClusterID: "cd", State: StateInvestigating, Attempt: 1, StartedAt: base})
	evD := newFakeEvents()
	md := NewManager(Options{Investigations: midStore, Events: evD, Now: clock.Now})
	if err := md.Recover(ctx); err != nil {
		t.Fatalf("Recover(d) = %v", err)
	}
	gd, _ := midStore.Get(ctx, "d")
	if gd.State != StateQueued {
		t.Fatalf("(d) resume: state=%s, want queued", gd.State)
	}
	if evD.countFor("d") != 1 { // jeden recovery_resume event
		t.Fatalf("(d) resume: %d eventov, want 1", evD.countFor("d"))
	}
}

// TestManagerIllegalTransitionRejected — applyTransition zamietne nelegálny
// prechod a nepridá event.
func TestManagerIllegalTransitionRejected(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{Investigations: inv, Events: ev, Executor: &fakeExecutor{}})
	created, _ := m.Trigger(ctx, "c1") // queued (1 event: new→queued)
	cur, _ := inv.Get(ctx, created.ID)
	before := ev.countFor(created.ID)
	// queued → verifying je nelegálne (matica).
	_, err := m.applyTransition(ctx, cur, StateVerifying, "x")
	if err == nil {
		t.Fatalf("applyTransition(queued→verifying) mal zlyhať")
	}
	var ie *ErrIllegalTransition
	if !errors.As(err, &ie) {
		t.Fatalf("chyba %T, want *ErrIllegalTransition", err)
	}
	if ev.countFor(created.ID) != before {
		t.Fatalf("nelegálny prechod pridal event (%d), want nezmenené (%d)", ev.countFor(created.ID), before)
	}
	if g, _ := inv.Get(ctx, created.ID); g.State != StateQueued {
		t.Fatalf("riadok zmenený na %s, want queued (nelegálny prechod sa neaplikoval)", g.State)
	}
}

// TestTransitionPairSurvivesCallerCancel — caller zrušenie nesmie rozštiepiť
// prechod (row+event dvojica): persistCtx = WithoutCancel + 10s timeout odvodený
// od caller ctx. recordingFakeEvents zaznamená ctx.Err() v čase Appendu; test
// zruší caller ctx PRED prechodom a overí, že (a) Append dostal NEZRUŠENÝ ctx
// (err == nil) a (b) obe zápisy — riadok (Update) aj event (Append) — prebehli.
// Deterministické, bez spánkov — priamy dôkaz proti racing-cancel splitu.
func TestTransitionPairSurvivesCallerCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inv := newFakeInvestigations()
	ev := &recordingFakeEvents{fakeEvents: newFakeEvents()}
	m := NewManager(Options{Investigations: inv, Events: ev})

	created, err := m.Trigger(context.Background(), "c1") // new→queued: row+event
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	base, _ := inv.Get(context.Background(), created.ID)
	before := ev.countFor(created.ID)

	// caller ctx zrušený PRED prechodom — simuluje mid-transition racing cancel.
	cancel()
	if ctx.Err() == nil { // sanity: test musí mať čo overovať
		t.Fatalf("caller ctx nie je zrušený — test nemá čo overovať")
	}

	updated, err := m.applyTransition(ctx, base, StateInvestigating, "test")
	if err != nil {
		t.Fatalf("applyTransition po caller cancel = %v; dvojica sa rozštiepila", err)
	}
	// (b1) riadkový zápis úspešný: state prešiel na cieľový.
	if updated.State != StateInvestigating {
		t.Fatalf("riadok: state=%s, want investigating (Update sa nezapísal)", updated.State)
	}
	// (b2) event zápis úspešný: práve jeden nový event navyše.
	if got := ev.countFor(created.ID); got != before+1 {
		t.Fatalf("eventy: %d → %d, want práve +1 (Append sa nezapísal)", before, got)
	}
	if before+1 > len(ev.appendErrs) {
		t.Fatalf("zaznamenaných %d Append volaní, want ≥ %d", len(ev.appendErrs), before+1)
	}
	// (a) posledný Append dostal NEZRUŠENÝ persistCtx (WithoutCancel odpojil caller).
	if last := ev.appendErrs[len(ev.appendErrs)-1]; last != nil {
		t.Fatalf("Append dostal zrušený persistCtx (err=%v); WithoutCancel neodpojil caller cancel", last)
	}
}

// TestRunImmediateFirstTickAndCancel — Run spustí okamžitý prvý tick (spracuje
// queued) a skončí po ctx.Done.
func TestRunImmediateFirstTickAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	exec := &fakeExecutor{}
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       exec,
		TickerInterval: 2 * time.Millisecond,
	})
	created, _ := m.Trigger(ctx, "c1")

	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	time.Sleep(40 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Run sa neukončil po cancel")
	}
	if exec.callCount() < 1 {
		t.Fatalf("executor nebol volaný (immediate tick), calls=%d", exec.callCount())
	}
	fin, _ := inv.Get(ctx, created.ID)
	if fin.State != StateClosed {
		t.Fatalf("po Run: state=%s, want closed", fin.State)
	}
}

// --- helpers ---

// terminalRecorder — OnTerminal hook záznamník (requirement D6): zachytí každé
// volanie hooku (race-safe; hook môže byť volaný z ticku pracovníka).
type terminalRecorder struct {
	mu    sync.Mutex
	calls []terminalCall
}

// terminalCall — jeden záznam volania OnTerminal (from/to/reason).
type terminalCall struct {
	investigationID string
	from            State
	to              State
	reason          string
}

func (r *terminalRecorder) hook(_ context.Context, investigationID, fromState, toState, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, terminalCall{
		investigationID: investigationID,
		from:            State(fromState),
		to:              State(toState),
		reason:          reason,
	})
}

func (r *terminalRecorder) snapshot() []terminalCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]terminalCall, len(r.calls))
	copy(out, r.calls)
	return out
}

// TestOnTerminalHookStalledAndExhaustFailed — requirement S4 (ADR D6): OnTerminal
// hook sa volá po ÚSPEŠNOM terminálnom prechode — (a) investigating→stalled
// pri klasifikovanej chybe, (b) stalled→failed pri vyčerpaní retry politiky;
// nesie from/to/reason. Retry logika sa NEMENÍ (attempt dráha 1→2→3 ostáva).
func TestOnTerminalHookStalledAndExhaustFailed(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	rec := &terminalRecorder{}
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             clock.Now,
		Jitter:          rand.New(rand.NewSource(seedFor("llm"))).Float64,
		OnTerminal:      rec.hook,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	// tick A: claim → fail → stalled (attempt 1). Hook: investigating→stalled.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickA = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	first := rec.snapshot()
	if len(first) != 1 {
		t.Fatalf("po tickA: %d hook volaní, chcem 1 (%+v)", len(first), first)
	}
	if first[0].to != StateStalled || first[0].from != StateInvestigating {
		t.Fatalf("tickA hook: %s→%s, chcem investigating→stalled", first[0].from, first[0].to)
	}
	if first[0].reason != string(StallReasonLLMUnavailable) {
		t.Fatalf("tickA hook reason = %q, chcem %q", first[0].reason, StallReasonLLMUnavailable)
	}

	// tick B, C: retry 2, 3 → ďalšie 2 stalled hooky.
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickB = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickC = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	if got := len(rec.snapshot()); got != 3 {
		t.Fatalf("po 3 stall cykloch: %d hook volaní, chcem 3", got)
	}

	// tick D: exhausted (attempt 3 > 2) → stalled→failed. Hook: retry_exhausted.
	clock.Advance(time.Hour)
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickD = %v", err)
	}
	// review finding: chain gorutina — join pred čítaním stavu/eventov.
	m.wg.Wait()
	calls := rec.snapshot()
	if len(calls) != 4 {
		t.Fatalf("po tickD: %d hook volaní, chcem 4 (%+v)", len(calls), calls)
	}
	last := calls[len(calls)-1]
	if last.to != StateFailed || last.from != StateStalled {
		t.Fatalf("tickD hook: %s→%s, chcem stalled→failed", last.from, last.to)
	}
	if last.reason != "retry_exhausted" {
		t.Fatalf("tickD hook reason = %q, chcem retry_exhausted", last.reason)
	}
	if last.investigationID != created.ID {
		t.Fatalf("tickD hook ID = %q, chcem %q", last.investigationID, created.ID)
	}
}

// TestOnTerminalHookDirectFailed — requirement S4: neklasifikovateľná chyba (direct
// investigating→failed) tiež musí vyvolať OnTerminal (reason unknown_error).
func TestOnTerminalHookDirectFailed(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	rec := &terminalRecorder{}
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errors.New(errBoomStr)},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{}}, // nič nerozpozná
		OnTerminal:      rec.hook,
	})
	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: chain gorutina — join pred assertom terminálneho stavu.
	m.wg.Wait()
	if fin, _ := inv.Get(ctx, created.ID); fin.State != StateFailed {
		t.Fatalf("state=%s, want failed", fin.State)
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("%d hook volaní, chcem 1 (%+v)", len(calls), calls)
	}
	if calls[0].to != StateFailed || calls[0].from != StateInvestigating || calls[0].reason != "unknown_error" {
		t.Fatalf("hook = %+v, chcem investigating→failed / unknown_error", calls[0])
	}
}

// TestOnTerminalHookNilIsNoop — requirement S4: nil OnTerminal = no-op (vzor OnClosed)
// terminálna dráha musí prebehnúť bez hooku a bez paniky.
func TestOnTerminalHookNilIsNoop(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errors.New(errBoomStr)},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{}}, // nil hook
	})
	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: chain gorutina — join pred assertom terminálneho stavu.
	m.wg.Wait()
	if fin, _ := inv.Get(ctx, created.ID); fin.State != StateFailed {
		t.Fatalf("state=%s, want failed (nil hook nesmie blokovať prechod)", fin.State)
	}
}

func seeded(inv *Investigation) *fakeInvestigations {
	f := newFakeInvestigations()
	f.seed(inv)
	return f
}

func mustRetryPayload(t *testing.T, p RetryPayload) []byte {
	t.Helper()
	b, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal(RetryPayload) = %v", err)
	}
	return b
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: recordingExecutor.lastInput accessor + wg.Wait joins; priority/terminal/hook asserty po async chaine)
