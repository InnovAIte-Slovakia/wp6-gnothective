// manager_faults_test.go — D4 fault-injection plane pre Manager stavový stroj
// (issue test planes 2+3): vstrekne chyby do Investigations/Events/Executor/
// StallClassifier seamov a overí, že processDue/processStalled/Recover/Run a
// ich error-vetvy spracujú poruchu bez paniky (riadox ostáva v konzistentnom
// stave, terminálne hooky a DLQ sa zapíšu, loop pokračuje k ďalšiemu riadku).
// Chybové vetvy týchto funkcií sú reálny AC lever podľa v1.1 amendmentu:
// nopLogger.Info/Warn/Error (manager.go 89/94/98) sú štrukturálne
// nedosiahnuteľné (0 statementov, -func hlási 0.0 % bez ohľadu na beh) a NIE je
// možné ich pokryť bez pridania produkčného call site, čo zakazuje invariant 1
// — preto ich NEnasledujeme, iba dokumentujeme ich nedosiahnuteľný status v
// tomto hlavičkovom komentári (tým je dischargovaný frozen R3). Samotné
// log.Error call site v claim_failed/exhaust_failed/requeue_failed/
// recover_failed/process_failed vetvách sú pokryté týmito testami (volané cez
// nopLogger, ktorý je pri nil Loggeri default v NewManager).
//
// Druhá trieda nedosiahnuteľného kódu (nezamieňať s nopLogger): guard-error
// vetvy Marshal-chyby v resume (manager.go 607-609), appendEvent, applyTransition
// a doStall ostávajú nekryté — TransitionPayload/RetryPayload obsahujú len
// string/int polia, takže json.Marshal nikdy nezlyhá; ich pokrytie by vyžadovalo
// produkčnú zmenu (invariant 1 zakázané). resume tak ostáva na 87.5 % (jediný
// grepovaný manager-func pod 90 %); headline balíka je 93.8 % (≥ cieľ 92 %).
package investigate

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// errUpdateFailed — zdieľaná chyba pre Update-failure injection.
var errUpdateFailed = errors.New("investigate: injected update failure")

// errListFailed — zdieľaná chyba pre ListByStates/ListAfter-failure injection.
var errListFailed = errors.New("investigate: injected list failure")

// errAppendFailed — zdieľaná chyba pre Append-failure injection.
var errAppendFailed = errors.New("investigate: injected append failure")

// fakeInvestigationsErr — obal okolo fakeInvestigations s tromi injekčnými
// bodmi: Update zlyhá pre konkrétny riadok (failUpdateFor), keď splní predicate
// (failUpdateWhen), alebo ListByStates zlyhá globálne (failListStates). Ostatné
// metódy sa dedia z embedded *fakeInvestigations (test-file-only fake).
type fakeInvestigationsErr struct {
	*fakeInvestigations
	failUpdateFor  map[string]error
	failUpdateWhen func(*Investigation) bool
	failListStates bool
	failListQueued bool
}

func (f *fakeInvestigationsErr) Update(ctx context.Context, inv *Investigation) error {
	if f.failUpdateWhen != nil && f.failUpdateWhen(inv) {
		return errUpdateFailed
	}
	if f.failUpdateFor != nil {
		if e, ok := f.failUpdateFor[inv.ID]; ok {
			return e
		}
	}
	return f.fakeInvestigations.Update(ctx, inv)
}

func (f *fakeInvestigationsErr) ListByStates(ctx context.Context, states ...State) ([]*Investigation, error) {
	if f.failListStates {
		return nil, errListFailed
	}
	if f.failListQueued {
		for _, s := range states {
			if s == StateQueued {
				return nil, errListFailed
			}
		}
	}
	return f.fakeInvestigations.ListByStates(ctx, states...)
}

// fakeEventsErr — obal okolo fakeEvents s injekčnými bodmi pre LastSeq a
// Append (Append via eventType predicate, aby sa dal izolovať retry_scheduled
// zápis od state_transition zápisu v rámci jedného prechodu).
type fakeEventsErr struct {
	*fakeEvents
	failLastSeq    bool
	failListAfter  bool
	failAppendWhen func(eventType string) bool
}

func (f *fakeEventsErr) LastSeq(ctx context.Context, id string) (int64, error) {
	if f.failLastSeq {
		return 0, errListFailed
	}
	return f.fakeEvents.LastSeq(ctx, id)
}

func (f *fakeEventsErr) ListAfter(ctx context.Context, id string, afterSeq int64) ([]EventRecord, error) {
	if f.failListAfter {
		return nil, errListFailed
	}
	return f.fakeEvents.ListAfter(ctx, id, afterSeq)
}

func (f *fakeEventsErr) Append(ctx context.Context, id string, seq int64, eventType string, payload []byte) error {
	if f.failAppendWhen != nil && f.failAppendWhen(eventType) {
		return errAppendFailed
	}
	return f.fakeEvents.Append(ctx, id, seq, eventType, payload)
}

// fakeDLQSink je definovaný v dlq_test.go (rovnaký balík): pole entries +
// voliteľná chyba; v týchto testoch čítame len(len(entries)) v single-thread
// kontexte (DLQ zápis beží synchronne v processDue).

// --- scenár 1: claim transition failure (Update error on queued→investigating) ---

// TestClaim_TransitionUpdateError — claim zlyhá na queued→investigating prechode
// (Update chyba); chyba je pohltená v processDue loop (claim_failed log) a
// executor NIE je volaný; riadok ostáva queued.
func TestClaim_TransitionUpdateError(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ier := &fakeInvestigationsErr{fakeInvestigations: inv, failUpdateFor: map[string]error{"q1": errUpdateFailed}}
	ier.seed(&Investigation{ID: "q1", ClusterID: "c1", State: StateQueued, Attempt: 1})
	exec := &fakeExecutor{}
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Executor: exec})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if got, _ := ier.Get(ctx, "q1"); got.State != StateQueued {
		t.Fatalf("state=%s, want queued (claim transition failure, stav nezmenený)", got.State)
	}
	if exec.callCount() != 0 {
		t.Fatalf("executor volaný %d×, want 0 (claim zlyhal pred exekúciou)", exec.callCount())
	}
}

// --- scenár 2: exhaust path (Update error swallowed + success variant) ---

// TestExhaust_UpdateErrorSwallowed — stalled Attempt=3 (> maxAutoRetries) →
// processStalled → exhaust; Update chyba je pohltená (exhaust_failed log path,
// nopLogger bez side-effectu), riadok ostáva stalled, žiadna panika.
func TestExhaust_UpdateErrorSwallowed(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failUpdateFor: map[string]error{"s1": errUpdateFailed}}
	ier.seed(&Investigation{ID: "s1", ClusterID: "c1", State: StateStalled, Attempt: 3})
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents()})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if got, _ := ier.Get(ctx, "s1"); got.State != StateStalled {
		t.Fatalf("state=%s, want stalled (exhaust Update zlyhal, riadok nezmenený)", got.State)
	}
}

// TestExhaust_SuccessDLQAndOnTerminal — exhaust úspech: failed aplikovaný, DLQ
// zapísaný a OnTerminal hook pozorovaný s reason "retry_exhausted" (stalled→
// failed).
func TestExhaust_SuccessDLQAndOnTerminal(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "s2", ClusterID: "c1", State: StateStalled, Attempt: 3, StallReason: StallReasonLLMUnavailable})
	dlq := &fakeDLQSink{}
	rec := &terminalRecorder{}
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents(), DLQSink: dlq, OnTerminal: rec.hook})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if got, _ := inv.Get(ctx, "s2"); got.State != StateFailed {
		t.Fatalf("state=%s, want failed (exhaust success)", got.State)
	}
	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, want 1", len(dlq.entries))
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("%d OnTerminal volaní, want 1", len(calls))
	}
	if calls[0].from != StateStalled || calls[0].to != StateFailed || calls[0].reason != "retry_exhausted" {
		t.Fatalf("OnTerminal = %+v, want stalled→failed / retry_exhausted", calls[0])
	}
}

// --- scenár 3: requeue failure (Update error in requeue) ---

// TestRequeue_UpdateErrorSwallowed — due stalled (Attempt=1, žiadny retry event
// → lastRetry==nil → due) → requeue; Update chyba je pohltená (requeue_failed
// log path), riadok ostáva stalled a Attempt sa nezmení.
func TestRequeue_UpdateErrorSwallowed(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failUpdateFor: map[string]error{"s3": errUpdateFailed}}
	ier.seed(&Investigation{ID: "s3", ClusterID: "c1", State: StateStalled, Attempt: 1})
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Now: func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) }})

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if got, _ := ier.Get(ctx, "s3"); got.State != StateStalled {
		t.Fatalf("state=%s, want stalled (requeue Update zlyhal)", got.State)
	}
	if got, _ := ier.Get(ctx, "s3"); got.Attempt != 1 {
		t.Fatalf("attempt=%d, want 1 (requeue increment sa neaplikoval)", got.Attempt)
	}
}

// --- scenár 4: recover_one failure (resume Update error → loop continues) ---

// TestRecover_ResumeUpdateErrorContinues — Recover s investigating riadkom,
// ktorého resume Update zlyhá (recover_failed log path); loop pokračuje k
// druhému investigating riadku a ten úspešne prejde do queued.
func TestRecover_ResumeUpdateErrorContinues(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failUpdateWhen: func(inv *Investigation) bool { return inv.ID == "i1" }}
	ier.seed(&Investigation{ID: "i1", ClusterID: "c1", State: StateInvestigating, Attempt: 1})
	ier.seed(&Investigation{ID: "i2", ClusterID: "c2", State: StateInvestigating, Attempt: 1})
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents()})

	if err := m.Recover(ctx); err != nil {
		t.Fatalf("Recover = %v", err)
	}
	if got, _ := ier.Get(ctx, "i1"); got.State != StateInvestigating {
		t.Fatalf("i1 state=%s, want investigating (resume Update zlyhal)", got.State)
	}
	if got, _ := ier.Get(ctx, "i2"); got.State != StateQueued {
		t.Fatalf("i2 state=%s, want queued (loop pokračoval po chybe i1)", got.State)
	}
}

// --- scenár 5: Run first-tick error → process_failed path ---

// TestRun_FirstTickErrorProcessFailed — ListByStates zlyhá → processDue vráti
// chybu hneď na prvom ticku aj na tickeroch (process_failed log path, ctx ešte
// nie je Done); Run skončí po ctx.Done bez hang-u (horná hranica 2 s).
func TestRun_FirstTickErrorProcessFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failListStates: true}
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), TickerInterval: time.Millisecond})

	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Run sa neukončil po cancel (hang)")
	}
}

// --- scenár 6: investigating→stalled plane + attempt exhaustion ---

// TestInvestigatingToStalledThenExhaust — celá taxonómia: executor chyba +
// klasifikátor rozpozná → investigating→stalled (OnTerminal to=stalled, Attempt
// nezmenený, RetryScheduled event s NextRetryAt == now + DelayFor(reason) pri
// jitter=0.5 → presne 1.0×base); potom Attempt>2 → processStalled → exhaust
// (failed, OnTerminal retry_exhausted, DLQ zapísaný).
func TestInvestigatingToStalledThenExhaust(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	dlq := &fakeDLQSink{}
	rec := &terminalRecorder{}
	// Jitter fixný na 0.5 → WithJitter(base, 0.5) = lo + span·0.5 = 0.8base +
	// 0.2base = presne 1.0×base (stred okna); NextRetryAt == now + DelayFor.
	jitter := func() float64 { return 0.5 }
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             clock.Now,
		Jitter:          jitter,
		DLQSink:         dlq,
		OnTerminal:      rec.hook,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}

	// Časť A: investigating→stalled (klasifikovaná chyba).
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickA = %v", err)
	}
	// review finding: processDue vracia po spawn chainu — join pred assertom.
	m.wg.Wait()
	a, _ := inv.Get(ctx, created.ID)
	if a.State != StateStalled {
		t.Fatalf("state=%s, want stalled", a.State)
	}
	if a.Attempt != 1 {
		t.Fatalf("attempt=%d, want 1 (nezmenený po stalle)", a.Attempt)
	}
	calls := rec.snapshot()
	if len(calls) != 1 || calls[0].from != StateInvestigating || calls[0].to != StateStalled || calls[0].reason != string(StallReasonLLMUnavailable) {
		t.Fatalf("OnTerminal po stalle = %+v, want investigating→stalled / llm_unavailable", calls)
	}
	// RetryScheduled event: NextRetryAt == now + DelayFor(llm) (5 min, jitter 0.5).
	evs, _ := ev.ListAfter(ctx, created.ID, 0)
	var found bool
	for _, e := range evs {
		if e.EventType != EventTypeRetryScheduled {
			continue
		}
		found = true
		rp, dErr := UnmarshalRetryPayload(e.Payload)
		if dErr != nil {
			t.Fatalf("UnmarshalRetryPayload = %v", dErr)
		}
		want := clock.Now().Add(DelayFor(StallReasonLLMUnavailable))
		if !rp.NextRetryAt.Equal(want) {
			t.Fatalf("NextRetryAt=%v, want presne now+5min=%v (jitter 0.5)", rp.NextRetryAt, want)
		}
		if rp.Attempt != 2 {
			t.Fatalf("retry Attempt=%d, want 2", rp.Attempt)
		}
	}
	if !found {
		t.Fatalf("chýba RetryScheduled event po stalle")
	}

	// Časť B: Attempt>2 → processStalled → exhaust → failed.
	r, _ := inv.Get(ctx, created.ID)
	r.Attempt = 3
	if err := inv.Update(ctx, r); err != nil {
		t.Fatalf("seed attempt=3 = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("tickB = %v", err)
	}
	b, _ := inv.Get(ctx, created.ID)
	if b.State != StateFailed {
		t.Fatalf("state=%s, want failed (exhaust)", b.State)
	}
	calls = rec.snapshot()
	last := calls[len(calls)-1]
	if last.from != StateStalled || last.to != StateFailed || last.reason != "retry_exhausted" {
		t.Fatalf("posledný OnTerminal = %+v, want stalled→failed / retry_exhausted", last)
	}
	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, want 1", len(dlq.entries))
	}
}

// --- scenár 6b: netranzientný budget_tokens → priamy failed + DLQ bez retry ---

// TestBudgetTokens_DirectFailedNoRetry — RC-E (#155/CR-10(e)): budget_tokens
// je netranzientný dôvod (per-attempt fresh guard by na rovnakom workloade
// exhaustol znova → retry = čisté pálenie tokenov). doStall nesmie naplánovať
// retry: priamy investigating→failed (label = stall_reason, platná DB CHECK
// hodnota), attempt zostáva 1, ŽIADNY retry_scheduled event (akceptačné
// kritérium A2), OnTerminal investigating→failed/budget_tokens, práve 1 DLQ
// entry (Reason=budget_tokens, Attempts=1), KindFailed počítadlo +1. Použitý
// REÁLNY DefaultStallClassifier — klasifikácia (sentinel→reason) a politika
// (NonTransient→bez retry) overené naraz. Negatívna kontrola tranziéntnej
// dráhy ostáva TestInvestigatingToStalledThenExhaust (llm_unavailable →
// stalled + retry_scheduled, nedotknutý).
func TestBudgetTokens_DirectFailedNoRetry(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	dlq := &fakeDLQSink{}
	rec := &terminalRecorder{}
	spy := newSpyRecorder()
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: ErrBudgetTokens},
		StallClassifier: DefaultStallClassifier{}, // reálny klasifikátor (budget sentinela)
		Now:             clock.Now,
		DLQSink:         dlq,
		OnTerminal:      rec.hook,
		Metrics:         spy,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: chain beží v gorutine — join pred terminálnymi assertami.
	m.wg.Wait()

	got, _ := inv.Get(ctx, created.ID)
	if got.State != StateFailed {
		t.Fatalf("state=%s, want failed (netranzientný dôvod → priamy terminálny failed, nie stalled)", got.State)
	}
	if got.StallReason != StallReasonBudgetTokens {
		t.Fatalf("stall_reason=%s, want budget_tokens", got.StallReason)
	}
	if got.Attempt != 1 {
		t.Fatalf("attempt=%d, want 1 (žiadny requeue → attempt sa nema dvihnúť)", got.Attempt)
	}
	if got.FinishedAt.IsZero() {
		t.Fatalf("finished_at je nulový (terminálny prechod ho má nastaviť na now)")
	}

	// Žiadny retry_scheduled event — jadro A2 (ani iný ne-transition event).
	evs, _ := ev.ListAfter(ctx, created.ID, 0)
	for _, e := range evs {
		if e.EventType == EventTypeRetryScheduled {
			t.Fatalf("netranzientný dôvod nesmie naplánovať retry: %+v", e)
		}
	}

	calls := rec.snapshot()
	if len(calls) != 1 || calls[0].from != StateInvestigating || calls[0].to != StateFailed || calls[0].reason != string(StallReasonBudgetTokens) {
		t.Fatalf("OnTerminal = %+v, want 1× investigating→failed / budget_tokens", calls)
	}

	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, want 1 (priamy dead_letter zápis, nie až po exhaust)", len(dlq.entries))
	}
	e := dlq.entries[0]
	if e.EntityType != "investigation" || e.EntityID != created.ID || e.Reason != StallReasonBudgetTokens || e.Attempts != 1 || e.FailedAt.IsZero() {
		t.Fatalf("DLQ entry = %+v, want investigation/%s/budget_tokens/attempts=1/failed_at nonzero", e, created.ID)
	}
	if spy.incsFor(KindFailed) != 1 {
		t.Fatalf("KindFailed incs=%d, want 1 (terminálny failed počítadlo)", spy.incsFor(KindFailed))
	}
}

// --- scenár 7: unclassifiable error → failed "unknown_error" (nil classifier) ---

// TestUnclassifiableErrorDirectFailed — nil StallClassifier → classifierOrUnknown
// vráti (="", false) → priamo investigating→failed (unknown_error), OnTerminal
// reason unknown_error, žiadny RetryScheduled event.
func TestUnclassifiableErrorDirectFailed(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	rec := &terminalRecorder{}
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       &fakeExecutor{err: errLlm},
		OnTerminal:     rec.hook,
		// StallClassifier zámerne nil → classifierOrUnknown nil vetva.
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
	if got, _ := inv.Get(ctx, created.ID); got.State != StateFailed {
		t.Fatalf("state=%s, want failed (neklasifikovateľná chyba)", got.State)
	}
	calls := rec.snapshot()
	if len(calls) != 1 || calls[0].from != StateInvestigating || calls[0].to != StateFailed || calls[0].reason != "unknown_error" {
		t.Fatalf("OnTerminal = %+v, want investigating→failed / unknown_error", calls)
	}
	evs, _ := ev.ListAfter(ctx, created.ID, 0)
	for _, e := range evs {
		if e.EventType == EventTypeRetryScheduled {
			t.Fatalf("neklasifikovateľná chyba nesmie naplánovať retry: %+v", e)
		}
	}
}

// --- scenár 8: resumable plane (kill -9) ---

// TestResumablePlaneRecover — čerstvý Manager na rovnakých riadkoch + eventoch
// (kill -9 pattern): investigating a verifying → resume→queued s recovery_resume
// eventom; queued a new → noop (nezmenené, žiadny event).
func TestResumablePlaneRecover(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	inv.seed(&Investigation{ID: "inv-a", ClusterID: "ca", State: StateInvestigating, Attempt: 1})
	inv.seed(&Investigation{ID: "inv-b", ClusterID: "cb", State: StateVerifying, Attempt: 1})
	inv.seed(&Investigation{ID: "inv-c", ClusterID: "cc", State: StateQueued, Attempt: 1})
	inv.seed(&Investigation{ID: "inv-d", ClusterID: "cd", State: StateNew, Attempt: 1})
	m := NewManager(Options{Investigations: inv, Events: ev})

	if err := m.Recover(ctx); err != nil {
		t.Fatalf("Recover = %v", err)
	}
	if got, _ := inv.Get(ctx, "inv-a"); got.State != StateQueued {
		t.Fatalf("inv-a state=%s, want queued (resume)", got.State)
	}
	if ev.countFor("inv-a") != 1 {
		t.Fatalf("inv-a events=%d, want 1 (recovery_resume)", ev.countFor("inv-a"))
	}
	if got, _ := inv.Get(ctx, "inv-b"); got.State != StateQueued {
		t.Fatalf("inv-b state=%s, want queued (resume)", got.State)
	}
	if got, _ := inv.Get(ctx, "inv-c"); got.State != StateQueued {
		t.Fatalf("inv-c state=%s, want queued (noop)", got.State)
	}
	if ev.countFor("inv-c") != 0 {
		t.Fatalf("inv-c events=%d, want 0 (noop)", ev.countFor("inv-c"))
	}
	if got, _ := inv.Get(ctx, "inv-d"); got.State != StateNew {
		t.Fatalf("inv-d state=%s, want new (noop)", got.State)
	}
}

// --- cielené pokrytie error-vetiev (doStall / appendEvent / applyTransition) ---

// TestDoStall_TransitionAndAppendErrors — doStall error-vetvy: stalled
// transition Update chyba (errTr), retry_scheduled Append chyba (errA) a
// unknown_error transition Update chyba (errT); appendEvent Append chyba.
func TestDoStall_TransitionAndAppendErrors(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) }
	matcher := &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}}

	// errTr: investigating→stalled Update zlyhá → doStall vráti chybu.
	t.Run("stalled transition update error", func(t *testing.T) {
		ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failUpdateFor: map[string]error{"d1": errUpdateFailed}}
		ier.seed(&Investigation{ID: "d1", ClusterID: "c1", State: StateInvestigating, Attempt: 1})
		m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), StallClassifier: matcher, Now: now})
		if _, err := m.doStall(ctx, &Investigation{ID: "d1", ClusterID: "c1", State: StateInvestigating, Attempt: 1}, errLlm); err == nil {
			t.Fatalf("doStall mal zlyhať pri stalled transition Update chybe")
		}
	})

	// errA: retry_scheduled Append zlyhá (state_transition Append prežije) →
	// doStall vráti chybu; appendEvent Append chyba pokrytá.
	t.Run("retry_scheduled append error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "d2", ClusterID: "c1", State: StateInvestigating, Attempt: 1})
		eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failAppendWhen: func(et string) bool { return et == EventTypeRetryScheduled }}
		m := NewManager(Options{Investigations: inv, Events: eer, StallClassifier: matcher, Now: now, Jitter: jitterMid})
		if _, err := m.doStall(ctx, &Investigation{ID: "d2", ClusterID: "c1", State: StateInvestigating, Attempt: 1}, errLlm); err == nil {
			t.Fatalf("doStall mal zlyhať pri retry_scheduled Append chybe")
		}
	})

	// errT: nil classifier → unknown_error transition Update zlyhá → doStall
	// vráti chybu.
	t.Run("unknown_error transition update error", func(t *testing.T) {
		ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failUpdateFor: map[string]error{"d3": errUpdateFailed}}
		ier.seed(&Investigation{ID: "d3", ClusterID: "c1", State: StateInvestigating, Attempt: 1})
		m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Now: now})
		if _, err := m.doStall(ctx, &Investigation{ID: "d3", ClusterID: "c1", State: StateInvestigating, Attempt: 1}, errLlm); err == nil {
			t.Fatalf("doStall mal zlyhať pri unknown_error transition Update chybe")
		}
	})
}

// TestApplyTransition_EventErrors — applyTransition error-vetvy: LastSeq chyba a
// state_transition Append chyba; appendEvent LastSeq chyba.
func TestApplyTransition_EventErrors(t *testing.T) {
	ctx := context.Background()

	// applyTransition LastSeq chyba (a appendEvent LastSeq chyba cez doStall).
	t.Run("last seq error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "t1", ClusterID: "c1", State: StateQueued, Attempt: 1})
		eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failLastSeq: true}
		m := NewManager(Options{Investigations: inv, Events: eer})
		if _, err := m.applyTransition(ctx, &Investigation{ID: "t1", ClusterID: "c1", State: StateQueued, Attempt: 1}, StateInvestigating, "x"); err == nil {
			t.Fatalf("applyTransition mal zlyhať pri LastSeq chybe")
		}
	})

	// applyTransition state_transition Append chyba.
	t.Run("state transition append error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "t2", ClusterID: "c1", State: StateQueued, Attempt: 1})
		eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failAppendWhen: func(et string) bool { return et == EventTypeStateTransition }}
		m := NewManager(Options{Investigations: inv, Events: eer})
		if _, err := m.applyTransition(ctx, &Investigation{ID: "t2", ClusterID: "c1", State: StateQueued, Attempt: 1}, StateInvestigating, "x"); err == nil {
			t.Fatalf("applyTransition mal zlyhať pri Append chybe")
		}
	})
}

// --- cielené pokrytie claim transition chain (errV / errR / errC) ---

// TestClaim_TransitionChainErrors — claim error-vetvy po úspešnej exekúcii:
// investigating→verifying (errV), verifying→reported (errR) a reported→closed
// (errC) Update chyba; claim vráti chybu a riadok ostáva v predchádzajúcom stave.
func TestClaim_TransitionChainErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("verifying transition error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "v1", ClusterID: "c1", State: StateQueued, Attempt: 1})
		ier := &fakeInvestigationsErr{fakeInvestigations: inv, failUpdateWhen: func(i *Investigation) bool { return i.State == StateVerifying }}
		m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Executor: &fakeExecutor{}})
		if _, err := m.claim(ctx, &Investigation{ID: "v1", ClusterID: "c1", State: StateQueued, Attempt: 1}); err == nil {
			t.Fatalf("claim mal zlyhať pri verifying transition chybe")
		}
		if got, _ := inv.Get(ctx, "v1"); got.State != StateInvestigating {
			t.Fatalf("state=%s, want investigating (verifying prechod zlyhal)", got.State)
		}
	})

	t.Run("reported transition error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "r1", ClusterID: "c1", State: StateQueued, Attempt: 1})
		ier := &fakeInvestigationsErr{fakeInvestigations: inv, failUpdateWhen: func(i *Investigation) bool { return i.State == StateReported }}
		m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Executor: &fakeExecutor{}})
		if _, err := m.claim(ctx, &Investigation{ID: "r1", ClusterID: "c1", State: StateQueued, Attempt: 1}); err == nil {
			t.Fatalf("claim mal zlyhať pri reported transition chybe")
		}
		if got, _ := inv.Get(ctx, "r1"); got.State != StateVerifying {
			t.Fatalf("state=%s, want verifying (reported prechod zlyhal)", got.State)
		}
	})

	t.Run("closed transition error", func(t *testing.T) {
		inv := newFakeInvestigations()
		inv.seed(&Investigation{ID: "c1x", ClusterID: "c1", State: StateQueued, Attempt: 1})
		ier := &fakeInvestigationsErr{fakeInvestigations: inv, failUpdateWhen: func(i *Investigation) bool { return i.State == StateClosed }}
		m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Executor: &fakeExecutor{}})
		if _, err := m.claim(ctx, &Investigation{ID: "c1x", ClusterID: "c1", State: StateQueued, Attempt: 1}); err == nil {
			t.Fatalf("claim mal zlyhať pri closed transition chybe")
		}
		if got, _ := inv.Get(ctx, "c1x"); got.State != StateReported {
			t.Fatalf("state=%s, want reported (closed prechod zlyhal)", got.State)
		}
	})
}

// --- onClosedHook (non-nil) + processDue nil-executor + stalledReadiness + nowFunc ---

// TestClaim_OnClosedHookFires — onClosedHook non-nil vetva: OnClosed hook sa
// volá po úspešnom reported→closed prechode (housekeeping).
func TestClaim_OnClosedHookFires(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	closedID := make(chan string, 1)
	m := NewManager(Options{
		Investigations: inv,
		Events:         ev,
		Executor:       &fakeExecutor{}, // úspech → closed
		OnClosed:       func(_ context.Context, id string) { closedID <- id },
	})
	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: housekeeping hook beží v chain gorutine — join pred assertom.
	m.wg.Wait()
	if got, _ := inv.Get(ctx, created.ID); got.State != StateClosed {
		t.Fatalf("state=%s, want closed", got.State)
	}
	select {
	case id := <-closedID:
		if id != created.ID {
			t.Fatalf("OnClosed id=%s, want %s", id, created.ID)
		}
	default:
		t.Fatalf("OnClosed hook nebol volaný po closed")
	}
}

// TestProcessDue_NoExecutor — executor nil (inertný mód): due stalled sa
// requeue-ne, claim queued investigácií je vypnutý, processDue vráti nil.
func TestProcessDue_NoExecutor(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "ne1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents()}) // Executor nil

	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	if got, _ := inv.Get(ctx, "ne1"); got.State != StateQueued {
		t.Fatalf("state=%s, want queued (requeue bez exekútora)", got.State)
	}
}

// TestStalledReadiness_CorruptPayload — corrupt retry_scheduled payload je
// tolerovaný (UnmarshalRetryPayload zlyhá → continue) → stalled bez platného
// retry → due.
func TestStalledReadiness_CorruptPayload(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	inv.seed(&Investigation{ID: "cr1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	ev.seedEvent("cr1", EventRecord{Seq: 1, EventType: EventTypeRetryScheduled, Payload: []byte("not-json")})
	m := NewManager(Options{Investigations: inv, Events: ev, Now: func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) }})

	due, exhaust, err := m.stalledReadiness(ctx, &Investigation{ID: "cr1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	if err != nil {
		t.Fatalf("stalledReadiness = %v", err)
	}
	if !due || exhaust {
		t.Fatalf("due=%v exhaust=%v, want due=true exhaust=false (corrupt payload → due)", due, exhaust)
	}
}

// TestStalledReadiness_ListAfterError — ListAfter chyba sa propaguje z
// stalledReadiness (error vetva).
func TestStalledReadiness_ListAfterError(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "la1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failListAfter: true}
	m := NewManager(Options{Investigations: inv, Events: eer})

	if _, _, err := m.stalledReadiness(ctx, &Investigation{ID: "la1", ClusterID: "c1", State: StateStalled, Attempt: 1}); err == nil {
		t.Fatalf("stalledReadiness mal zlyhať pri ListAfter chybe")
	}
}

// --- cielené pokrytie processDue / processStalled / Recover store-error a
// not-due vetiev (loop-pokračovanie bez paniky) ---

// TestProcessDue_ListQueuedError — ListByStates(queued) chyba v processDue sa
// propaguje (processStalled predtým prešiel, lebo nemá stalled riadky).
func TestProcessDue_ListQueuedError(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failListQueued: true}
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents(), Executor: &fakeExecutor{}})
	if err := m.processDue(ctx); err == nil {
		t.Fatalf("processDue mal zlyhať pri ListByStates(queued) chybe")
	}
}

// TestProcessStalled_ListError — ListByStates(stalled) chyba sa propaguje z
// processStalled (volané priamo, nezávisle na processDue).
func TestProcessStalled_ListError(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failListStates: true}
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents()})
	if err := m.processStalled(ctx); err == nil {
		t.Fatalf("processStalled mal zlyhať pri ListByStates(stalled) chybe")
	}
}

// TestProcessStalled_ReadinessError — stalledReadiness chyba (ListAfter) sa
// propaguje z processStalled (rErr vetva: return rErr).
func TestProcessStalled_ReadinessError(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "re1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failListAfter: true}
	m := NewManager(Options{Investigations: inv, Events: eer})
	if err := m.processStalled(ctx); err == nil {
		t.Fatalf("processStalled mal zlyhať pri stalledReadiness chybe (rErr vetva)")
	}
}

// TestProcessStalled_NotDue — due stalled s budúcim NextRetryAt nie je due →
// processStalled ho nechá stáť (nie requeue, nie exhaust).
func TestProcessStalled_NotDue(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	inv := newFakeInvestigations()
	ev := newFakeEvents()
	inv.seed(&Investigation{ID: "nd1", ClusterID: "c1", State: StateStalled, Attempt: 1})
	ev.seedEvent("nd1", EventRecord{Seq: 1, EventType: EventTypeRetryScheduled,
		Payload: mustRetryPayload(t, RetryPayload{NextRetryAt: clock.Now().Add(time.Hour), Attempt: 2})})
	m := NewManager(Options{Investigations: inv, Events: ev, Now: clock.Now})

	if err := m.processStalled(ctx); err != nil {
		t.Fatalf("processStalled = %v", err)
	}
	if got, _ := inv.Get(ctx, "nd1"); got.State != StateStalled {
		t.Fatalf("state=%s, want stalled (nie-due → nechaj stáť)", got.State)
	}
}

// TestProcessStalled_CtxCancelled — zrušený ctx počas loop → processStalled
// vráti ctx.Err() (ctx.Err vetva v for-sluku).
func TestProcessStalled_CtxCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "cx2", ClusterID: "c1", State: StateStalled, Attempt: 1})
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents()})
	cancel()
	if err := m.processStalled(ctx); err == nil {
		t.Fatalf("processStalled mal vrátiť ctx chybu po cancel")
	}
}

// TestRecover_ListError — ListByStates(non-terminal) chyba sa propaguje z
// Recover (volané priamo).
func TestRecover_ListError(t *testing.T) {
	ctx := context.Background()
	ier := &fakeInvestigationsErr{fakeInvestigations: newFakeInvestigations(), failListStates: true}
	m := NewManager(Options{Investigations: ier, Events: newFakeEvents()})
	if err := m.Recover(ctx); err == nil {
		t.Fatalf("Recover mal zlyhať pri ListByStates chybe")
	}
}

// TestRecover_CtxCancelled — zrušený ctx pred Recover → loop vetva ctx.Err()
// vráti chybu (kill-9 bezpečné prerušenie).
func TestRecover_CtxCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "cx1", ClusterID: "c1", State: StateInvestigating, Attempt: 1})
	m := NewManager(Options{Investigations: inv, Events: newFakeEvents()})
	cancel()
	if err := m.Recover(ctx); err == nil {
		t.Fatalf("Recover mal vrátiť ctx chybu po cancel")
	}
}

// jitterMid — deterministický jitter 0.5 → WithJitter vracia presne 1.0×base.
func jitterMid() float64 { return 0.5 }

// TestNowFunc_NilNow — nowFunc nil vetva: Manager bez injikovaného now (NewManager
// garantuje non-nil, preto priama konštrukcia &Manager{}) padne na time.Now.
func TestNowFunc_NilNow(t *testing.T) {
	m := &Manager{}
	if m.now != nil {
		t.Fatalf("predpoklad: now je nil pre túto vetvu")
	}
	got := m.nowFunc()
	if got.After(time.Now().Add(time.Second)) || got.Before(time.Now().Add(-time.Second)) {
		t.Fatalf("nowFunc() mimo tolerancie: %v", got)
	}
}

// --- scenár 9: AK108 — claim failure (append 23505) nesmie zaseknúť investigating ---

// recordingErrLogger — Logger seam pre testy: zaznamená všetky Error(msg) volania,
// aby test overil claim_failed log po neúspešnom claimu (in-memory fake; race-safe
// mutex ako recordingFakeEvents).
type recordingErrLogger struct {
	mu   sync.Mutex
	errs []string
}

func (l *recordingErrLogger) Info(string, map[string]any) {}
func (l *recordingErrLogger) Warn(string, map[string]any) {}
func (l *recordingErrLogger) Error(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, msg)
}

func (l *recordingErrLogger) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.errs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// TestM3NoStuckInvestigatingAfterClaimFailure — AK108 regresia: 23505-class append
// failure v claim path (queued→investigating Update commitne, ale state_transition
// Append zlyhá = duplicate key na (investigation, seq)) dnes znamenala zaseknutý
// investigating (claim_failed bol log-only). Teraz processDue po claim chybe:
// (a) claim_failed zostane zalogovaný, (b) recoverFromClaimFailure preklopí zaseknutý
// investigating do stalled (per prechodová matica; queued|investigating→stalled legálne),
// NIE investigating, (c) nasledujúci tick processDue requeue-ne stalled→queued a claim
// uspeje → executingChain dotiahne riadok do closed. overené na legacy claim dráhe
// (in-memory faky), kde sa rozštiepený row+event pár reprodukuje (reálny pgx bridge
// atomický claim S1 rolle — tam by row ostal queued a next tick by preclaimol priamo).
func TestM3NoStuckInvestigatingAfterClaimFailure(t *testing.T) {
	ctx := context.Background()
	inv := newFakeInvestigations()
	inv.seed(&Investigation{ID: "ak108", ClusterID: "c108", State: StateQueued, Attempt: 1})

	// 23505-class failure: PRVÝ state_transition append (claimov queued→investigating
	// event) zlyhá, ďalšie uspejú — simuluje jednorazový duplicate-key, nie trvalý DB výpadok.
	appendsLeft := 1
	failFirstTransition := func(eventType string) bool {
		if eventType != EventTypeStateTransition {
			return false
		}
		if appendsLeft > 0 {
			appendsLeft--
			return true
		}
		return false
	}
	eer := &fakeEventsErr{fakeEvents: newFakeEvents(), failAppendWhen: failFirstTransition}
	log := &recordingErrLogger{}
	m := NewManager(Options{Investigations: inv, Events: eer, Executor: &fakeExecutor{}, Logger: log})

	// Tick 1: claim zlyhá na append (23505) → claim_failed log + recoverFromClaimFailure.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue tick1 = %v", err)
	}
	// (a) claim_failed zalogovaný (nie tichý swallow).
	if !log.has("claim_failed") {
		t.Fatalf("claim_failed nezalogovaný po append failure (claim error sa stratí)")
	}
	// (b) riadok NIE je zaseknutý investigating.
	got, _ := inv.Get(ctx, "ak108")
	if got.State == StateInvestigating {
		t.Fatalf("state=investigating po claim append-failure = zaseknutý riadok (AK108 reprodukcia)")
	}
	if got.State != StateStalled {
		t.Fatalf("state=%s, want stalled (recoverFromClaimFailure: investigating→stalled)", got.State)
	}

	// Tick 2: processStalled requeue-ne stalled→queued, claim uspeje → executingChain.
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue tick2 = %v", err)
	}
	// review finding: claim je async — join chain gorutiny pred assertom closed.
	m.wg.Wait()
	// (c) nasledujúci tick preclaimne (nie zaseknutý) a dotiahne do closed.
	got2, _ := inv.Get(ctx, "ak108")
	if got2.State != StateClosed {
		t.Fatalf("state=%s, want closed (re-claim po recovery; riadok nie je stratený)", got2.State)
	}
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S3: TestM3NoStuckInvestigatingAfterClaimFailure + recordingErrLogger; injectnutá 23505-class append failure → claim_failed log + row→stalled (nie investigating) + next tick re-claim→closed)

// --- scenár 8: race #138 — doStall now-capture PRED persistovaným stalled zápisom ---

// clockAdvanceInv — obal (wrapper) okolo fakeInvestigations pre #138: keď Update
// zapíše state=stalled, posunie shared fake clock o `by` (simuluje waitForInv
// observer + clock.Advance medzi persistom riadku L484 a now-capture v doStall).
// Deterministická simulácia interleavingu, ktorý v CI otrávil NextRetryAt.
type clockAdvanceInv struct {
	fake  *fakeInvestigations
	clock *fakeClock
	by    time.Duration
}

func (w *clockAdvanceInv) Create(ctx context.Context, inv *Investigation) error {
	return w.fake.Create(ctx, inv)
}

func (w *clockAdvanceInv) Get(ctx context.Context, id string) (*Investigation, error) {
	return w.fake.Get(ctx, id)
}

// Update — kľúčový injektážny bod: persist stalled riadku = moment, keď externý
// pozorovateľ (waitForInv) uvidí committed row a posunie syntetický clock.
func (w *clockAdvanceInv) Update(ctx context.Context, inv *Investigation) error {
	if inv.State == StateStalled {
		w.clock.Advance(w.by)
	}
	return w.fake.Update(ctx, inv)
}

func (w *clockAdvanceInv) ListByStates(ctx context.Context, states ...State) ([]*Investigation, error) {
	return w.fake.ListByStates(ctx, states...)
}

func (w *clockAdvanceInv) ListByCluster(ctx context.Context, clusterID string) ([]*Investigation, error) {
	return w.fake.ListByCluster(ctx, clusterID)
}

// TestDoStall_NextRetryAtAnchoredBeforePersist (#138) — invariant: NextRetryAt
// sa viaže k nowFunc PRED persistovaným stalled zápisom (Update riadku +
// state_transition event). Wrapper posunie clock o 1h v momente persistu
// stalled (ako waitForInv + clock.Advance v m3exit_check_test.go). Ak by sa now
// capture PO commite (pôvodná chyba), NextRetryAt = (now+1h)+jitter → frozen
// clock už nikdy due → riadok navždy stuck stalled. Overenie: retry_scheduled
// payload NextRetryAt == pre-advance now + 5min (NIE +1h+5min).
func TestDoStall_NextRetryAtAnchoredBeforePersist(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	pre := clock.Now() // ukotvenie: očakávaný NextRetryAt = pre + DelayFor
	inv := &clockAdvanceInv{fake: newFakeInvestigations(), clock: clock, by: time.Hour}
	ev := newFakeEvents()
	rec := &terminalRecorder{}
	// Jitter 0.5 → WithJitter(base, 0.5) = 0.8base + 0.2base = 1.0×base = 5 min
	// (presne, precedent manager_faults_test.go:269-317).
	jitter := func() float64 { return 0.5 }
	m := NewManager(Options{
		Investigations:  inv,
		Events:          ev,
		Executor:        &fakeExecutor{err: errLlm},
		StallClassifier: &fakeStallClassifier{match: map[error]StallReason{errLlm: StallReasonLLMUnavailable}},
		Now:             clock.Now,
		Jitter:          jitter,
		OnTerminal:      rec.hook,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}
	if err := m.processDue(ctx); err != nil {
		t.Fatalf("processDue = %v", err)
	}
	// review finding: clockAdvanceInv posúva hodiny z chain gorutiny (Update
	// stalled); join zaručí, že interleaving prebehol PRED assertom — bez
	// spánku, wg.Wait je handshake dokončenia chainu (S2 anomália).
	m.wg.Wait()

	// Po persiste stalled sa clock posunul o 1h (observer sim).
	if got := clock.Now(); !got.Equal(pre.Add(time.Hour)) {
		t.Fatalf("clock.Now()=%v po stalle, want pre+1h=%v (wrapper neadvancol — interleaving sa nenasimuloval)", got, pre.Add(time.Hour))
	}
	// Stav: stalled/attempt=1 (nezmenený po stalle).
	a, _ := inv.Get(ctx, created.ID)
	if a.State != StateStalled || a.Attempt != 1 {
		t.Fatalf("state=%s attempt=%d, want stalled/1", a.State, a.Attempt)
	}

	// retry_scheduled payload: NextRetryAt == pre + 5min (ukotvené PRED advance),
	// NIE now(+1h) + 5min (pôvodná otrávená hodnota z race #138).
	evs, _ := ev.ListAfter(ctx, created.ID, 0)
	var found bool
	for _, e := range evs {
		if e.EventType != EventTypeRetryScheduled {
			continue
		}
		found = true
		rp, dErr := UnmarshalRetryPayload(e.Payload)
		if dErr != nil {
			t.Fatalf("UnmarshalRetryPayload = %v", dErr)
		}
		want := pre.Add(DelayFor(StallReasonLLMUnavailable)) // pre + 5min
		if !rp.NextRetryAt.Equal(want) {
			t.Fatalf("NextRetryAt=%v (now=%v pre=%v), want presne pre+5min=%v — now-capture PO commite otrávil NextRetryAt (race #138)", rp.NextRetryAt, clock.Now(), pre, want)
		}
		if rp.Attempt != 2 {
			t.Fatalf("retry Attempt=%d, want 2", rp.Attempt)
		}
	}
	if !found {
		t.Fatalf("chýba RetryScheduled event po stalle")
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3 (#138 S2: TestDoStall_NextRetryAtAnchoredBeforePersist + clockAdvanceInv wrapper; now-capture PRED persistovaný stalled zápis — invariant race #138)

// Generated/modified by AI Kilo, used model litellm/glm-5.3

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: wg.Wait join chain gorutín po processDue pred terminálnymi/DLQ/clock assertami + spy.incsFor race-safe čítanie)
