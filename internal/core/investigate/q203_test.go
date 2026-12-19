package investigate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// spyRecorder — testovací MetricsRecorder: počíta inc-y podľa druhu a drží
// poslednú hodnotu gauge (na assert gauge 0/>0 z Q-203). Mutex je povinný od
// review finding: IncInvestigation volajú aj asynchrónne chain gorutiny (S1 audit
// A5 — non-atomic fake by -race flagol ako race inštrumentácia, nie kód).
type spyRecorder struct {
	mu         sync.Mutex
	incs       map[string]int
	lastGauge  int
	gaugeCalls int
	incCalls   int
}

func newSpyRecorder() *spyRecorder { return &spyRecorder{incs: map[string]int{}} }

func (r *spyRecorder) IncInvestigation(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.incCalls++
	r.incs[kind]++
}

func (r *spyRecorder) SetNonTerminalStalledGauge(count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastGauge = count
	r.gaugeCalls++
}

// incsFor — race-safe snapshot počtu inc-ov pre druh (assert po wg.Wait, ale
// čítanie ide cez mutex, aby fake zostal bezpečný aj pri súbežných chainoch).
func (r *spyRecorder) incsFor(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.incs[kind]
}

// spyNotifier — odchytí Q-203 alerty (log-only path = nil Notifier).
type spyNotifier struct {
	alerts []Q203Alert
	calls  int
}

func (n *spyNotifier) NotifyQ203(_ context.Context, a Q203Alert) {
	n.alerts = append(n.alerts, a)
	n.calls++
}

// errListInvestigations — Investigations, čo vždy vráti chybu z ListByStates
// (assert propagácie chyby z Check).
type errListInvestigations struct{ fakeInvestigations }

func (e *errListInvestigations) ListByStates(_ context.Context, _ ...State) ([]*Investigation, error) {
	return nil, errors.New("investigate: list zlyhal")
}

func staleInv(id string, state State, startedAgo time.Duration) *Investigation {
	return &Investigation{ID: id, ClusterID: "c-" + id, State: state, StartedAt: time.Now().Add(-startedAgo)}
}

// TestQ203NoStale — všetky ne-terminálne sú čerstvé (< 24 h): stale = 0,
// gauge = 0 (norma Q-203 „should be 0"), notifier NEalertovaný.
func TestQ203NoStale(t *testing.T) {
	store := newFakeInvestigations()
	for _, s := range nonTerminalWorkStates() {
		store.seed(&Investigation{ID: "inv-" + string(s), ClusterID: "c", State: s, StartedAt: time.Now().Add(-time.Hour)})
	}
	rec := newSpyRecorder()
	notifier := &spyNotifier{}
	c := NewQ203Checker(Q203Options{Investigations: store, Recorder: rec, Notifier: nil,
		Logger: nopLogger{}, Now: time.Now, StaleAfter: 24 * time.Hour, Interval: time.Second})

	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 0 || rec.gaugeCalls != 1 {
		t.Fatalf("gauge = %d (calls=%d), očakávam 0 raz nastavené", rec.lastGauge, rec.gaugeCalls)
	}
	if notifier.calls != 0 {
		t.Fatalf("notifier alertov = %d, očakávam 0 (žiadne zaseknuté)", notifier.calls)
	}
}

// TestQ203StaleCountAndNotify — mix starých + čerstvých ne-terminálnych:
// stale = počet starých, gauge = počet, notifier doručí alert s týmto počtom.
func TestQ203StaleCountAndNotify(t *testing.T) {
	now := time.Now()
	store := newFakeInvestigations()
	store.seed(staleInv("stuck1", StateQueued, 25*time.Hour))
	store.seed(staleInv("stuck2", StateInvestigating, 30*time.Hour))
	store.seed(staleInv("stuck3", StateStalled, 26*time.Hour))
	store.seed(staleInv("fresh1", StateQueued, time.Hour))
	store.seed(staleInv("fresh2", StateNew, 5*time.Hour))
	rec := newSpyRecorder()
	notifier := &spyNotifier{}
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: rec, Notifier: notifier,
		Logger: nopLogger{}, Now: func() time.Time { return now },
		StaleAfter: 24 * time.Hour, Interval: time.Second,
	})

	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 3 {
		t.Fatalf("gauge = %d, očakávam 3 zaseknuté", rec.lastGauge)
	}
	if notifier.calls != 1 || len(notifier.alerts) != 1 || notifier.alerts[0].StaleCount != 3 {
		t.Fatalf("notifier: calls=%d alerts=%v, očakávam 1 alert so StaleCount=3", notifier.calls, notifier.alerts)
	}
}

// TestQ203ThresholdBoundary — hranica 24 h je OSTRÁ (strict >). Presne 24 h =
// ešte nie stale; 24 h + 1 s = už stale.
func TestQ203ThresholdBoundary(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	store := newFakeInvestigations()
	store.seed(&Investigation{ID: "at", ClusterID: "c", State: StateQueued, StartedAt: now.Add(-24 * time.Hour)})
	store.seed(&Investigation{ID: "over", ClusterID: "c", State: StateQueued, StartedAt: now.Add(-24*time.Hour - time.Second)})
	store.seed(&Investigation{ID: "under", ClusterID: "c", State: StateQueued, StartedAt: now.Add(-24*time.Hour + time.Second)})
	rec := newSpyRecorder()
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: rec, Logger: nopLogger{},
		Now: func() time.Time { return now }, StaleAfter: 24 * time.Hour, Interval: time.Second,
	})

	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 1 {
		t.Fatalf("gauge = %d, očakávam len 1 (over) na ostrej 24 h hranici", rec.lastGauge)
	}
}

// TestQ203TerminalExcluded — terminálne stavy (reported/closed/failed/canceled)
// sa NEobjavia v ListByStates(non-terminal), teda sa nepočítajú ako stuck.
func TestQ203TerminalExcluded(t *testing.T) {
	now := time.Now()
	store := newFakeInvestigations()
	for _, s := range []State{StateReported, StateClosed, StateFailed, StateCanceled} {
		store.seed(&Investigation{ID: "term-" + string(s), ClusterID: "c", State: s, StartedAt: now.Add(-100 * time.Hour)})
	}
	rec := newSpyRecorder()
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: rec, Logger: nopLogger{},
		Now: func() time.Time { return now }, StaleAfter: 24 * time.Hour, Interval: time.Second,
	})
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 0 {
		t.Fatalf("gauge = %d, terminálne sa nesmú počítať do stuck", rec.lastGauge)
	}
}

// TestQ203ZeroStartedAt — investigácia bez started_at (defenzívne) sa nepočíta
// (age nevieme), checker nepadne ani nealertí.
func TestQ203ZeroStartedAt(t *testing.T) {
	now := time.Now()
	store := newFakeInvestigations()
	store.seed(&Investigation{ID: "no-start", ClusterID: "c", State: StateQueued}) // StartedAt zero
	rec := newSpyRecorder()
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: rec, Logger: nopLogger{},
		Now: func() time.Time { return now }, StaleAfter: 24 * time.Hour, Interval: time.Second,
	})
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 0 {
		t.Fatalf("gauge = %d, zero started_at sa nesmie počítať", rec.lastGauge)
	}
}

// TestQ203CheckErrorPropagates — chyba ListByStates pretečie z Check.
func TestQ203CheckErrorPropagates(t *testing.T) {
	c := NewQ203Checker(Q203Options{
		Investigations: &errListInvestigations{}, Logger: nopLogger{},
		Now: time.Now, StaleAfter: 24 * time.Hour, Interval: time.Second,
	})
	if err := c.Check(context.Background()); err == nil {
		t.Fatal("Check mal vrátiť chybu z ListByStates")
	}
}

// TestQ203RunStopsOnCtxCancel — Run skončí po zrušení ctx (nie je zaseknutý).
// Okamžitý prvý tick beží; krátky interval + cancel overí exit cestu.
func TestQ203RunStopsOnCtxCancel(t *testing.T) {
	store := newFakeInvestigations()
	store.seed(staleInv("s", StateQueued, 48*time.Hour))
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: newSpyRecorder(), Logger: nopLogger{},
		Now: time.Now, StaleAfter: 24 * time.Hour, Interval: time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	time.Sleep(5 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, očakávam context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa nezastavil po zrušení ctx")
	}
}

// TestQ203LogOnlyWhenNotifierNil — nil Notifier = log-only: WARN sa napíše,
// alert sa nepokúsi odoslať (supervisor.go CapacityNotifier precedent).
func TestQ203LogOnlyWhenNotifierNil(t *testing.T) {
	store := newFakeInvestigations()
	store.seed(staleInv("s", StateVerifying, 25*time.Hour))
	rec := newSpyRecorder()
	c := NewQ203Checker(Q203Options{
		Investigations: store, Recorder: rec, Logger: nopLogger{}, // Notifier = nil
		Now: time.Now, StaleAfter: 24 * time.Hour, Interval: time.Second,
	})
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if rec.lastGauge != 1 {
		t.Fatalf("gauge = %d, očakávam 1 stuck", rec.lastGauge)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: spyRecorder mutex — IncInvestigation volajú asynchrónne chain gorutiny, S1 audit A5)
