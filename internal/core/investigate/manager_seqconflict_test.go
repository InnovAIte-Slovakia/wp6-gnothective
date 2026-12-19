// manager_seqconflict_test.go — (M2): 23505 na
// investigation_event_investigation_seq_key reprodukovateľne a DETERMINISTICKY
// bez DB.
//
// Produkčná dráha: applyTransition (aj appendEvent) robí LastSeq → Append bez
// transakcie cez port Events — read-then-write TOCTOU na COALESCE(MAX(seq)).
// Súbežný writer tej istej investigácie (typicky retry_scheduled z doStall
// proti exhaust prechodu) spôsobí unique violation. Exhaust potom zlyhá PO
// commite riadku state=failed → state_transition event aj dead_letter chýbajú
// a m3-exit-check/llm-down čaká do timeoutu (job trace 49638: exhaust_failed
// 23505 + dead_letter rows=0).
//
// Synchronizácia je výlučne deterministická (pitfall note): LastSeq
// prvých gateN volaní sa zablokuje na bariére, kým sa nezídu obaja čitatelia
// (TOCTOU okno), potom obaja čítajú ten istý MAX(seq) → druhý Append koliduje.
// Žiadny time.Sleep, žiadny wall-clock.
package investigate

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// seqConflictEvents — in-memory event log s UNIQUE (investigation_id, seq)
// semantikou (migrácia 000017) a bariérou na LastSeq (deterministické TOCTOU
// prekrytie čitateľov).
type seqConflictEvents struct {
	mu      sync.Mutex
	byInv   map[string][]EventRecord
	gateN   int
	gated   int
	arrived chan struct{}
	release chan struct{}
}

func newSeqConflictEvents(gateN int) *seqConflictEvents {
	f := &seqConflictEvents{
		byInv:   map[string][]EventRecord{},
		gateN:   gateN,
		arrived: make(chan struct{}, gateN),
		release: make(chan struct{}),
	}
	go func() {
		for i := 0; i < gateN; i++ {
			<-f.arrived
		}
		close(f.release)
	}()
	return f
}

// seedEvent — vloženie existujúceho eventu (monotónna história pred testom).
func (f *seqConflictEvents) seedEvent(id string, seq int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byInv[id] = append(f.byInv[id], EventRecord{Seq: seq, EventType: EventTypeStateTransition, Payload: []byte(`{}`)})
}

// LastSeq — prvých gateN volaní si zapamätá MAX(seq) a zablokuje sa, kým sa
// nezídu všetci čitatelia (presne produkčné okno medzi SELECT MAX(seq) a
// INSERT); snapshot sa číta PRED bariérou, takže obaja čitatelia vidia ten
// istý MAX a druhý Append musí kolidovať.
func (f *seqConflictEvents) LastSeq(_ context.Context, id string) (int64, error) {
	f.mu.Lock()
	evs := f.byInv[id]
	var max int64
	if len(evs) > 0 {
		max = evs[len(evs)-1].Seq
	}
	gated := f.gated < f.gateN
	if gated {
		f.gated++
	}
	f.mu.Unlock()
	if gated {
		f.arrived <- struct{}{}
		<-f.release
	}
	return max, nil
}

// Append — modeluje UNIQUE (investigation_id, seq): kolízny seq vráti presne
// chybu, ktorú vidí produkcia (SQLSTATE 23505 na
// investigation_event_investigation_seq_key).
func (f *seqConflictEvents) Append(_ context.Context, id string, seq int64, eventType string, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.byInv[id] {
		if e.Seq == seq {
			// Presne kontrakt store.Append po fixe: 23505 na unique
			// (investigation_id, seq) je zabalená do ErrEventSeqConflict.
			return fmt.Errorf("store: investigation_event append: %w: duplicate key value violates unique constraint "+
				"\"investigation_event_investigation_seq_key\" (SQLSTATE 23505)", ErrEventSeqConflict)
		}
	}
	f.byInv[id] = append(f.byInv[id], EventRecord{Seq: seq, EventType: eventType, Payload: payload})
	return nil
}

func (f *seqConflictEvents) ListAfter(_ context.Context, id string, afterSeq int64) ([]EventRecord, error) {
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

// seqsFor — zoznam seq v poradí zápisu (monotónnosť + unikátnosť asercie).
func (f *seqConflictEvents) seqsFor(id string) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int64, 0, len(f.byInv[id]))
	for _, e := range f.byInv[id] {
		out = append(out, e.Seq)
	}
	return out
}

// TestExhaust_SeqConflict_ReallocatesSeq — M2: exhaust prechod
// (stalled(3)→failed) a súbežný retry_scheduled zápis čítajú rovnaký MAX(seq)
// → druhý Append dostane 23505. Po fixe bounded re-alokácia (LastSeq → Append
// retry) oba zápisy uspejú, seq ostáva monotónny a DLQ sa zapíše (dead_letter
// rows=0 z jobu 49638 sa nesmie opakovať).
func TestExhaust_SeqConflict_ReallocatesSeq(t *testing.T) {
	const invID = "inv-278-seq-conflict"
	ctx := context.Background()

	initial := newFakeInvestigations()
	initial.seed(&Investigation{
		ID:          invID,
		State:       StateStalled,
		Attempt:     3,
		StallReason: StallReasonLLMUnavailable,
	})
	ev := newSeqConflictEvents(2) // bariéra: obaja čitatelia naraz
	ev.seedEvent(invID, 1)
	ev.seedEvent(invID, 2)
	ev.seedEvent(invID, 3)
	dlq := &fakeDLQSink{}

	m := NewManager(Options{
		Investigations: initial,
		Events:         ev,
		DLQSink:        dlq,
		Now:            newTestClock().Now,
		Jitter:         func() float64 { return 0 },
	})

	retryPayload, errP := RetryPayload{
		NextRetryAt: time.Date(2026, 9, 6, 13, 0, 0, 0, time.UTC),
		Reason:      string(StallReasonLLMUnavailable),
		Attempt:     4,
	}.Marshal()
	if errP != nil {
		t.Fatalf("RetryPayload.Marshal: %v", errP)
	}
	exhaustInv, errG := initial.Get(ctx, invID)
	if errG != nil {
		t.Fatalf("seed Get: %v", errG)
	}
	retryInv, errG := initial.Get(ctx, invID)
	if errG != nil {
		t.Fatalf("seed Get (retry): %v", errG)
	}

	// Súbežný zápis dvoch writerov tej istej investigácie (obidve cesty idú
	// cez LastSeq → Append v netransakčnom TOCTOU okne).
	var wg sync.WaitGroup
	var exhaustErr, retryErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		exhaustErr = m.exhaust(ctx, exhaustInv)
	}()
	go func() {
		defer wg.Done()
		retryErr = m.appendEvent(ctx, retryInv, EventTypeRetryScheduled, retryPayload)
	}()
	wg.Wait()

	if exhaustErr != nil {
		t.Fatalf("exhaust po súbežnom zápise zlyhal — 23505 na event append nechá riadok failed bez eventu a bez DLQ (m3-exit-check timeout): %v", exhaustErr)
	}
	if retryErr != nil {
		t.Fatalf("retry_scheduled zápis po súbežnom zápise zlyhal — bounded re-alokácia seq musí pokryť oboch writerov: %v", retryErr)
	}

	// DLQ: exhaust pokračuje až po úspešnom prechode — entry musí existovať.
	if len(dlq.entries) != 1 {
		t.Fatalf("DLQ entries=%d, čakám 1 (exhaust musí po re-alokácii seq dopísať dead_letter)", len(dlq.entries))
	}
	if dlq.entries[0].EntityID != invID || dlq.entries[0].Reason != StallReasonLLMUnavailable {
		t.Fatalf("DLQ entry=%+v, čakám entity_id=%s reason=%s", dlq.entries[0], invID, StallReasonLLMUnavailable)
	}

	// Monotónna a unikátna seq história: pôvodné 1..3 + 2 nové zápisy = 1..5.
	got := ev.seqsFor(invID)
	want := []int64{1, 2, 3, 4, 5}
	if len(got) != len(want) {
		t.Fatalf("seq história=%v, čakám %v (oba zápisy musia ostať v logu)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("seq história=%v, čakám %v (monotónnosť + unikátnosť (investigation_id, seq))", got, want)
		}
	}

	// Riadok je failed (projekcia eventu) — event log je autorita prechodu.
	fin, errF := initial.Get(ctx, invID)
	if errF != nil {
		t.Fatalf("Get po exhaust: %v", errF)
	}
	if fin.State != StateFailed || fin.Attempt != 3 {
		t.Fatalf("po exhaust: state=%s attempt=%d, čakám failed/3", fin.State, fin.Attempt)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
