// DEP-07: poison-JSON dráha do DLQ (requirement DEP-07
// F-310, §2.10). Externý test balík (investigate_test) — aby
// mohol importovať agentloop a použiť jeho typovanú sentinelu ErrProtocolError
// ako chybu exekúcie (investigate→agentloop by bol cyklus: agentloop už
// importuje investigate pre ExecutionInput/BudgetGuard; v internom teste by
// test-binary obsahoval obe → „import cycle not allowed in test". Externý
// investigate_test je one-way import agentloop→investigate, rovnaký pattern
// ako stall_classifier_test.go).
//
// Scenár: model vráti nevalidný JSON ×2 → parseWithRepair vyčerpá repair →
// ErrProtocolError → DefaultStallClassifier zmapuje na protocol_error → stalled;
// po 3 pokusoch (attempt 1→2→3) exhaust → terminálne failed + DLQ zápis s
// dôvodom protocol_error. Overuje celú kompozíciu (executor→DefaultStall-
// Classifier→stall→requeue→exhaust→DLQ), nie len sink-chybu ako
// TestDEP07_DLQ_ErrorSwallowed.
package investigate_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// --- minimal fakes (externý test balík — implementujú exportované rozhrania;
// interné faky z manager_test.go sem nie sú viditeľné) ---

// dlqFakeInv — in-memory Investigations port (kopíruje riadky, race-safe).
type dlqFakeInv struct {
	mu   sync.Mutex
	rows map[string]*investigate.Investigation
}

func newDLQFakeInv() *dlqFakeInv { return &dlqFakeInv{rows: map[string]*investigate.Investigation{}} }

// cloneDLQInv — hodnotová kópia riadku (ako investigate.cloneInv v manager_test):
// aby mutácie cez pointer (applyTransition: inv.State=to) nealiasovali s tým čo
// Get vracia inému gorutine → race-free pri -race.
func cloneDLQInv(inv *investigate.Investigation) *investigate.Investigation {
	if inv == nil {
		return nil
	}
	c := *inv
	return &c
}

func (f *dlqFakeInv) Create(_ context.Context, inv *investigate.Investigation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[inv.ID]; ok {
		return errDLQDuplicate
	}
	f.rows[inv.ID] = cloneDLQInv(inv)
	return nil
}

func (f *dlqFakeInv) Get(_ context.Context, id string) (*investigate.Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	if !ok {
		return nil, errDLQNotFound
	}
	return cloneDLQInv(r), nil
}

func (f *dlqFakeInv) Update(_ context.Context, inv *investigate.Investigation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[inv.ID] = cloneDLQInv(inv)
	return nil
}

func (f *dlqFakeInv) ListByStates(_ context.Context, states ...investigate.State) ([]*investigate.Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := map[investigate.State]bool{}
	for _, s := range states {
		want[s] = true
	}
	var out []*investigate.Investigation
	for _, r := range f.rows {
		if want[r.State] {
			out = append(out, cloneDLQInv(r))
		}
	}
	return out, nil
}

func (f *dlqFakeInv) ListByCluster(_ context.Context, clusterID string) ([]*investigate.Investigation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*investigate.Investigation
	for _, r := range f.rows {
		if r.ClusterID == clusterID {
			out = append(out, cloneDLQInv(r))
		}
	}
	return out, nil
}

// dlqFakeEvents — no-op Events port (LastSeq=0, ListAfter=∅ → due-logika vždy
// „due", content eventov test neoveruje; deterministická exhaust dráha).
type dlqFakeEvents struct{}

func (dlqFakeEvents) Append(context.Context, string, int64, string, []byte) error { return nil }
func (dlqFakeEvents) LastSeq(context.Context, string) (int64, error)              { return 0, nil }
func (dlqFakeEvents) ListAfter(context.Context, string, int64) ([]investigate.EventRecord, error) {
	return nil, nil
}

// protoErrExecutor — Executor, ktorý VRÁTI agentloop.ErrProtocolError (simulácia
// poison-JSON ×2 → parseWithRepair vyčerpá jediný repair → ErrProtocolError).
// Počítadlo volaní overí že sa vykonali práve 3 pokusy (jeden Run na attempt).
type protoErrExecutor struct {
	mu    sync.Mutex
	calls int
}

func (e *protoErrExecutor) Run(context.Context, investigate.ExecutionInput) investigate.ExecutionOutcome {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return investigate.ExecutionOutcome{Err: agentloop.ErrProtocolError}
}

func (e *protoErrExecutor) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// captureDLQ — in-memory DeadLetterSink (zachytí položku; nikdy nechybuje).
type captureDLQ struct {
	mu      sync.Mutex
	entries []investigate.DeadLetterEntry
}

func (s *captureDLQ) WriteDLQ(_ context.Context, e investigate.DeadLetterEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	return nil
}

func (s *captureDLQ) Entries() []investigate.DeadLetterEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]investigate.DeadLetterEntry(nil), s.entries...)
}

var (
	errDLQNotFound  = errors.New("investigate: not found")    // carrier pre Get
	errDLQDuplicate = errors.New("investigate: duplicate id") // carrier pre Create
)

// TestDEP07_DLQ_PoisonJSON3x: poison-JSON → agentloop.ErrProtocolError →
// DefaultStallClassifier(protocol_error) → 3× stalled/requeue → exhaust → DLQ
// s reason=protocol_error, attempts=3, entity_type=investigation. Determinis-
// tické v outcame (jitter=0 → delay presne DelayFor; statické now; ListAfter=∅
// → requeue vždy due). Worker (Run) je jediný exportovaný driver tickov pre
// externý balík (processDue je unexported).
func TestDEP07_DLQ_PoisonJSON3x(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	inv := newDLQFakeInv()
	dlq := &captureDLQ{}
	exec := &protoErrExecutor{}
	m := investigate.NewManager(investigate.Options{
		Investigations:  inv,
		Events:          dlqFakeEvents{},
		Executor:        exec,
		StallClassifier: investigate.DefaultStallClassifier{}, // reálny klasifikátor (kompozícia)
		DLQSink:         dlq,
		Now:             func() time.Time { return base },
		Jitter:          func() float64 { return 0 }, // deterministický: delay = DelayFor(protocol_error) = 75 s (#101)
		TickerInterval:  time.Millisecond,
	})

	created, err := m.Trigger(ctx, "c1")
	if err != nil {
		t.Fatalf("Trigger = %v", err)
	}

	// Worker poháda investigáciu poison-JSON dráhou až do exhaust→failed+DLQ.
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	// Počkaj kým investigácia nedosiahne terminálny failed (outcome je
	// deterministický: ErrProtocolError sa vždy rozozná → protocol_error →
	// stalled → po attempt>2 exhaust). Poll s timeoutom, worker beží na 1 ms.
	var fin *investigate.Investigation
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := inv.Get(ctx, created.ID); got != nil && got.State == investigate.StateFailed {
			fin = got
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Run sa neukončil po cancel")
	}
	if fin == nil {
		t.Fatalf("investigácia nedosiahla failed (poison-JSON sa nevyčerpala do DLQ)")
	}

	// executor sa vykonal práve 3× (jeden Run na každý z 3 pokusov).
	if n := exec.callCount(); n != 3 {
		t.Fatalf("executor calls=%d, čakám 3 (1 initial + 2 auto-retry)", n)
	}

	// práve 1 DLQ položka (E-17 schéma).
	entries := dlq.Entries()
	if len(entries) != 1 {
		t.Fatalf("DLQ entries=%d, čakám práve 1 (na exhaust)", len(entries))
	}
	e := entries[0]
	if e.EntityType != "investigation" {
		t.Fatalf("entity_type=%q, čakám investigation", e.EntityType)
	}
	if e.EntityID != created.ID {
		t.Fatalf("entity_id=%q, čakám %q", e.EntityID, created.ID)
	}
	if e.Reason != investigate.StallReasonProtocolError {
		t.Fatalf("reason=%q, čakám protocol_error (DefaultStallClassifier zmapoval agentloop.ErrProtocolError)", e.Reason)
	}
	if e.Attempts != 3 {
		t.Fatalf("attempts=%d, čakám 3 (1 initial + 2 auto-retry)", e.Attempts)
	}
	if e.FailedAt.IsZero() {
		t.Fatalf("failed_at je nulový čas (exhaust je terminálny prechod)")
	}
	// payload snapshot: stall_reason=protocol_error + attempt=3.
	var snap map[string]any
	if err := json.Unmarshal(e.Payload, &snap); err != nil {
		t.Fatalf("payload nie je JSON: %v (%q)", err, e.Payload)
	}
	if snap["stall_reason"] != string(investigate.StallReasonProtocolError) {
		t.Fatalf("payload stall_reason=%v, čakám protocol_error", snap["stall_reason"])
	}
	if int(snap["attempt"].(float64)) != 3 {
		t.Fatalf("payload attempt=%v, čakám 3", snap["attempt"])
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
