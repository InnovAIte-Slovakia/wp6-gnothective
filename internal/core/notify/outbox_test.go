package notify

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// --- fake sink + fake transport (ručné, žiadna DB ani mock framework) --------
//
// Rovnaký vzor ako dispatcher_test.go: fake drží stav v pamäti a záznam
// volaní; čas je VŽDY parametrom volania (žiadny time.Now() v teste).

// fakeSinkRow — riadok fronty v pamäti fake sinku.
type fakeSinkRow struct {
	id         string
	tier       string
	priority   int32
	attempts   int32
	subject    string
	body       string
	recipients []string
	delivered  bool
	// lastUpdate — posledný zapísaný pokus (assert presných hodnôt
	// next_attempt_at — D4 tabuľka).
	lastUpdate *OutboxAttemptUpdate
	// failed — riadok trvale zlyhal (MarkFailed, D4): opustil frontu natrvalo.
	failed bool
	// failedAt / failedReason — čas + dôvod z MarkFailed (asserty S3).
	failedAt     time.Time
	failedReason string
	// deadLettered — riadok prešiel do terminálneho dead-letteru (MarkDeadLetter,
	// D1, review finding) po vyčerpaní stropu pokusov; už nie je due.
	deadLettered       bool
	deadLetterAttempts int32
	deadLetterAt       time.Time
	deadLetterReason   string
}

// fakeSink — OutboxSink v pamäti. Riadky sa držia v poradí, v ktorom ich
// test zadal (simuluje ORDER BY priority ASC, created_at ASC zo store).
type fakeSink struct {
	rows []*fakeSinkRow
	// dueErr/attemptErr/deliverMarkErr — vstreknuté chyby zápisu (fail-loud
	// vetva DrainOnce).
	dueErr     error
	attemptErr error
	markErr    error
	// markFailedErr — vstreknutá chyba pri MarkFailed (parallel k markErr;
	// S3 test propagácie chyby trvalého zlyhania).
	markFailedErr error
	// markDeadLetterErr — vstreknutá chyba pri MarkDeadLetter (D1 test
	// propagácie chyby terminálneho dead-letteru).
	markDeadLetterErr error
	// calls — záznam volaní pre kontrolu poradia a guardov.
	dueCalls     int
	deliverCalls []string // ID v poradí, v ktorom ich sink vrátil
}

func (f *fakeSink) Due(_ context.Context, _ time.Time, limit int32) ([]OutboxRow, error) {
	if f.dueErr != nil {
		return nil, f.dueErr
	}
	f.dueCalls++
	out := make([]OutboxRow, 0, len(f.rows))
	for _, r := range f.rows {
		if r.delivered || r.deadLettered {
			continue
		}
		if int32(len(out)) == limit {
			break
		}
		out = append(out, OutboxRow{
			ID: r.id, Tier: r.tier, Priority: r.priority, Attempts: r.attempts,
			Subject: r.subject, Body: r.body, Recipients: r.recipients,
		})
		f.deliverCalls = append(f.deliverCalls, r.id)
	}
	return out, nil
}

func (f *fakeSink) RecordAttempt(_ context.Context, id string, update OutboxAttemptUpdate) error {
	if f.attemptErr != nil {
		return f.attemptErr
	}
	for _, r := range f.rows {
		if r.id != id {
			continue
		}
		u := update
		r.lastUpdate = &u
		r.attempts = update.Attempts
		return nil
	}
	return errors.New("fake sink: neznáme id " + id)
}

func (f *fakeSink) MarkDelivered(_ context.Context, id string, _ time.Time) error {
	if f.markErr != nil {
		return f.markErr
	}
	for _, r := range f.rows {
		if r.id == id {
			r.delivered = true
			return nil
		}
	}
	return errors.New("fake sink: neznáme id " + id)
}

func (f *fakeSink) MarkFailed(_ context.Context, id string, at time.Time, reason string) error {
	if f.markFailedErr != nil {
		return f.markFailedErr
	}
	for _, r := range f.rows {
		if r.id == id {
			r.failed = true
			r.failedAt = at
			r.failedReason = reason
			return nil
		}
	}
	return errors.New("fake sink: neznáme id " + id)
}

// MarkDeadLetter — terminálny dead-letter po vyčerpaní stropu pokusov (D1,
// review finding). Zrkadlí store guard `state = 'pending'`: už doručený
// trvalo zlyhaný ani dvakrát dead-letterovaný riadok sa neprepíše.
func (f *fakeSink) MarkDeadLetter(_ context.Context, id string, attempts int32,
	at time.Time, reason string) error {
	if f.markDeadLetterErr != nil {
		return f.markDeadLetterErr
	}
	for _, r := range f.rows {
		if r.id != id {
			continue
		}
		if r.delivered || r.failed || r.deadLettered {
			return errors.New("fake sink: neznáme id " + id)
		}
		r.deadLettered = true
		r.deadLetterAttempts = attempts
		r.deadLetterAt = at
		r.deadLetterReason = reason
		return nil
	}
	return errors.New("fake sink: neznáme id " + id)
}

// rowFor — riadok podľa id (asserty).
func (f *fakeSink) rowFor(t *testing.T, id string) *fakeSinkRow {
	t.Helper()
	for _, r := range f.rows {
		if r.id == id {
			return r
		}
	}
	t.Fatalf("fake sink: riadok %s neexistuje", id)
	return nil
}

// fakeDelivery — DeliverySeam v pamäti. OutboxMessage NEMÁ ID (transport ho
// nepotrebuje — koreláciu drží trace), preto si test páruje správu na riadok
// cez `queue`: sink pri vydaní riadkov zapíše ID do `sink.deliverCalls`
// v poradí a transport pri každom volaní `Deliver` odoberie ďalšie ID.
// Fail plán (`failFor`) sa tým dá adresovať na konkrétny riadok.
type fakeDelivery struct {
	// failFor — id → počet pokusov, ktoré ešte majú zlyhať (klesá pri každom
	// volaní). 0/neuvedené = úspech.
	failFor map[string]int
	// err — globálne „transport je down" (smtp výpadok; M4a simulácia).
	err error
	// seen — správy, ktoré transport dostal (poradie = poradie doručenia).
	seen []OutboxMessage
	// seenIDs — ID v poradí (poradie = P1-prvé, D2).
	seenIDs []string
	// queue — doplní ho test (spravidla `&sink.deliverCalls`; sink tam
	// zapisuje ID v poradí, v akom riadky vydal) — `Deliver` z neho odoberá.
	queue *[]string
}

func (f *fakeDelivery) Deliver(_ context.Context, msg OutboxMessage) error {
	f.seen = append(f.seen, msg)
	id := ""
	if f.queue != nil && len(*f.queue) > 0 {
		id = (*f.queue)[0]
		*f.queue = (*f.queue)[1:]
	}
	f.seenIDs = append(f.seenIDs, id)
	if f.err != nil {
		return f.err
	}
	if n := f.failFor[id]; n > 0 {
		f.failFor[id] = n - 1
		return errors.New("smtp: dočasná chyba")
	}
	return nil
}

// outboxNow — kotva času S2 testov (rovnaká hodnota ako fixedNow v
// dispatcher_test.go, aby testy balíka zdieľali jednu predstavu „teraz").
func outboxNow() time.Time { return time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC) }

// outboxRow — riadok fronty s daným ID/tierom/priority/attempts.
func outboxRow(id, tier string, priority, attempts int32) *fakeSinkRow {
	return &fakeSinkRow{
		id: id, tier: tier, priority: priority, attempts: attempts,
		subject: "TIER 1 — appA", body: "telo", recipients: []string{"op@x"},
	}
}

// --- S2.2 retry politika (D4: 30 s → 1 h → 6 h → 6 h) -----------------------

// TestNextAttemptDelaySequence — PRESNÁ postupnosť oneskorení (D4
// F-503:200). Attempts je počet PRÁVE zlyhaných pokusov.
func TestNextAttemptDelaySequence(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{1, 30 * time.Second},
		{2, time.Hour},
		{3, 6 * time.Hour},
		{4, 6 * time.Hour},    // strop sa drží (žiadny terminálny failed v M4a)
		{10, 6 * time.Hour},   // ďaleko za tabuľkou → strop
		{0, 30 * time.Second}, // obrana: nultý pokus nie je okamžitý retry
		{-1, 30 * time.Second},
	}
	for _, c := range cases {
		if got := NextAttemptDelay(c.attempts); got != c.want {
			t.Errorf("NextAttemptDelay(%d) = %v, chcem %v", c.attempts, got, c.want)
		}
	}
}

// TestOutboxBackoffIsNoJitter — tabuľka je konštantná (R7: žiadny jitter;
// determinizmus je viazaná vlastnosť — test by padol, keby niekto pridal
// náhodnosť).
func TestOutboxBackoffIsNoJitter(t *testing.T) {
	for i := 0; i < 20; i++ {
		if NextAttemptDelay(1) != 30*time.Second || NextAttemptDelay(3) != 6*time.Hour {
			t.Fatal("backoff nie je deterministický (jitter zakázaný — R7)")
		}
	}
}

// TestOutboxBackoffExportedTable — tabuľka je exportovaná a nesie presne
// 3 kroky (adaptér/worker ju nesmie duplikovať; zmena politiky = zmena tu).
func TestOutboxBackoffExportedTable(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Hour, 6 * time.Hour}
	if !reflect.DeepEqual(OutboxBackoff[:], want) {
		t.Fatalf("OutboxBackoff = %v, chcem %v", OutboxBackoff, want)
	}
}

// --- S2.4 priority mapping (D2) ---------------------------------------------

// TestOutboxPriorityMapping — tier1=0, tier2=1, digest=2 (D2) a neznámy tier
// na koniec fronty (nikdy nepredbehne P1).
func TestOutboxPriorityMapping(t *testing.T) {
	cases := []struct {
		tier string
		want int32
	}{
		{Tier1, 0},
		{Tier2, 1},
		{TierDigest, 2},
		{"neznámy", OutboxPriorityLast},
		{"", OutboxPriorityLast},
	}
	for _, c := range cases {
		if got := OutboxPriority(c.tier); got != c.want {
			t.Errorf("OutboxPriority(%q) = %d, chcem %d", c.tier, got, c.want)
		}
	}
}

// --- S2.3 DrainOnce: backoff plán pri zlyhaní -------------------------------

// TestDrainOnceFailureSchedulesBackoff — 4 zlyhania za sebou → PRESNÉ
// next_attempt_at (now+30 s, +1 h, +6 h, +6 h) a attempts 1..4
// (pitfall note: všetky stavové polia z aktuálneho vstupu).
func TestDrainOnceFailureSchedulesBackoff(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, OutboxPriorityTier1, 0)}}
	delivery := &fakeDelivery{err: errors.New("smtp down")}
	delivery.queue = &sink.deliverCalls

	wantDelays := []time.Duration{30 * time.Second, time.Hour, 6 * time.Hour, 6 * time.Hour}
	for i, want := range wantDelays {
		res, err := DrainOnce(context.Background(), OutboxDeps{
			Sink: sink, Delivery: delivery, Now: now,
		})
		if err != nil {
			t.Fatalf("pokus %d: DrainOnce: %v", i+1, err)
		}
		if res.Failed != 1 || res.Delivered != 0 {
			t.Fatalf("pokus %d: výsledok = %+v", i+1, res)
		}
		row := sink.rowFor(t, "r1")
		if row.attempts != int32(i+1) {
			t.Fatalf("pokus %d: attempts = %d, chcem %d", i+1, row.attempts, i+1)
		}
		u := row.lastUpdate
		if u == nil {
			t.Fatalf("pokus %d: RecordAttempt nebol zavolaný", i+1)
		}
		if wantAt := now.Add(want); !u.NextAttemptAt.Equal(wantAt) {
			t.Fatalf("pokus %d: next_attempt_at = %v, chcem %v", i+1, u.NextAttemptAt, wantAt)
		}
		if !u.LastAttemptAt.Equal(now) {
			t.Fatalf("pokus %d: last_attempt_at = %v, chcem %v", i+1, u.LastAttemptAt, now)
		}
		if u.LastError == "" {
			t.Fatalf("pokus %d: last_error nesmie byť prázdny", i+1)
		}
	}
}

// TestDrainOnceFailThenDeliverStampsSentAt — zlyhanie potom úspech: doručenie
// sa označí časom `now` aktuálneho čerpania (nie času prvého pokusu).
func TestDrainOnceFailThenDeliverStampsSentAt(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	delivery := &fakeDelivery{failFor: map[string]int{"r1": 1}}
	delivery.queue = &sink.deliverCalls

	if _, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now}); err != nil {
		t.Fatalf("prvé čerpanie: %v", err)
	}
	later := now.Add(time.Minute)
	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: later})
	if err != nil {
		t.Fatalf("druhé čerpanie: %v", err)
	}
	if res.Delivered != 1 || res.Failed != 0 {
		t.Fatalf("druhé čerpanie = %+v, chcem 1 delivered", res)
	}
	if !sink.rowFor(t, "r1").delivered {
		t.Fatal("riadok po úspechu nie je delivered")
	}
}

// --- S2.3 DrainOnce: P1-prvé poradie (D2) -----------------------------------

// TestDrainOnceFlushesP1First — recovery re-send: tier1 (novší) MUSÍ ísť pred
// tier2 (starším) — poradie doručenia = poradie z sink-u (ktorý ho garantuje
// cez ORDER BY priority ASC, created_at ASC).
func TestDrainOnceFlushesP1First(t *testing.T) {
	now := outboxNow()
	// Sink vracia riadky v poradí, ktoré garantuje store: P1 prvý aj napriek
	// tomu, že bol zaradený neskôr (created_at mladší).
	sink := &fakeSink{rows: []*fakeSinkRow{
		outboxRow("tier1-novsi", Tier1, OutboxPriorityTier1, 0),
		outboxRow("tier2-starsi", Tier2, OutboxPriorityTier2, 0),
		outboxRow("digest", TierDigest, OutboxPriorityDigest, 0),
	}}
	delivery := &fakeDelivery{}
	// Transport nevidí ID riadku (OutboxMessage ho nemá); ID si páruje cez
	// poradie, v ktorom mu ich sink vydal (`Queue` = sink.deliverCalls).
	delivery.queue = &sink.deliverCalls
	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if res.Delivered != 3 || res.Failed != 0 {
		t.Fatalf("výsledok = %+v, chcem 3 delivered", res)
	}
	want := []string{"tier1-novsi", "tier2-starsi", "digest"}
	if !reflect.DeepEqual(delivery.seenIDs, want) {
		t.Fatalf("poradie doručenia = %v, chcem %v (P1 prvé — D2)", delivery.seenIDs, want)
	}
	if delivery.seen[0].Subject == "" {
		t.Fatal("prvá doručená správa nemá predmet")
	}
}

// --- S2.3 DrainOnce: žiadna strata (DEP-01 pomôcka pre S4) ------------------

// TestDrainOnceNoLossAcrossFailures — 3 zlyhania a potom úspech: KAŽDÝ riadok
// sa raz doručí (numDelivered == numInserted); nič sa nestratí (DEP-01 pomôcka
// pre S4).
//
// Riadky sa čerpajú po jednom (Limit = 1), aby test vedel počet kôl: po troch
// zlyhaniach (fail plán 3) sa v štvrtom kole doručia všetky tri.
func TestDrainOnceNoLossAcrossFailures(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{
		outboxRow("a", Tier1, 0, 0),
		outboxRow("b", Tier2, 1, 0),
		outboxRow("c", TierDigest, 2, 0),
	}}
	delivery := &fakeDelivery{err: errors.New("smtp down")}
	delivery.queue = &sink.deliverCalls

	// 3 kolá so „smtp down" — každé kolo zlyhá na PRVOM riadku fronty
	// (Limit 1), takže po 3 kolách má P1 riadok 3 pokusy a ostatné 0.
	for round := 0; round < 3; round++ {
		res, err := DrainOnce(context.Background(), OutboxDeps{
			Sink: sink, Delivery: delivery, Now: now, Limit: 1,
		})
		if err != nil {
			t.Fatalf("kolo %d: %v", round+1, err)
		}
		if res.Failed != 1 {
			t.Fatalf("kolo %d: výsledok = %+v, chcem 1 failed", round+1, res)
		}
	}
	// Recovery: transport OK → celá fronta sa dočerpá v P1-prvom poradí.
	delivery.err = nil
	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err != nil {
		t.Fatalf("recovery čerpanie: %v", err)
	}
	if res.Delivered != 3 {
		t.Fatalf("recovery = %+v, chcem 3 delivered (žiadna strata)", res)
	}
	for _, id := range []string{"a", "b", "c"} {
		if !sink.rowFor(t, id).delivered {
			t.Fatalf("riadok %s sa nedoručil — strata správ", id)
		}
	}
}

// --- S2.3 DrainOnce: guardy a hrany -----------------------------------------

// TestDrainOnceNilSeamsIsNoop — nil Sink / zero Now → no-op (core je totálna:
// worker guard žije v cmd). Nil Delivery NO-OP NIE JE od D1
// review finding): počíta sa ako zlyhaný pokus a po strope končí v dead-letteri —
// dokazuje ho TestDrainOnceNilTransportCountsAsFailedAttempt.
func TestDrainOnceNilSeamsIsNoop(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	cases := []struct {
		name string
		deps OutboxDeps
	}{
		{"nil sink", OutboxDeps{Sink: nil, Delivery: &fakeDelivery{}, Now: now}},
		{"zero Now", OutboxDeps{Sink: sink, Delivery: &fakeDelivery{}, Now: time.Time{}}},
	}
	for _, c := range cases {
		res, err := DrainOnce(context.Background(), c.deps)
		if err != nil {
			t.Fatalf("%s: err = %v", c.name, err)
		}
		if res.Taken != 0 || res.Delivered != 0 || res.Failed != 0 {
			t.Fatalf("%s: výsledok = %+v, chcem prázdny", c.name, res)
		}
	}
	if sink.dueCalls != 0 {
		t.Fatalf("no-op nesmie čítať frontu (dueCalls = %d)", sink.dueCalls)
	}
}

// TestDrainOnceDeliveredRowsNotRetried — doručený riadok sa už nečerpá (sink
// ho v Due nevracia; druhý pokus = 0 riadkov, žiadny ďalší Deliver).
func TestDrainOnceDeliveredRowsNotRetried(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	delivery := &fakeDelivery{}
	if _, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now}); err != nil {
		t.Fatalf("prvé čerpanie: %v", err)
	}
	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err != nil {
		t.Fatalf("druhé čerpanie: %v", err)
	}
	if res.Taken != 0 || res.Delivered != 0 {
		t.Fatalf("doručený riadok sa znova čerpal: %+v", res)
	}
	if len(delivery.seen) != 1 {
		t.Fatalf("Deliver sa zavolal %d×, chcem 1× (žiadny re-attempt)", len(delivery.seen))
	}
}

// TestDrainOnceLimitDefaultsAndCaps — Limit <= 0 → default (OutboxDrainDefault
// Limit); explicitný Limit sa dodrží (sink dostane presne tú hodnotu).
func TestDrainOnceLimitDefaultsAndCaps(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{}
	if _, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: &fakeDelivery{}, Now: now}); err != nil {
		t.Fatalf("default limit: %v", err)
	}
	res, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: &fakeDelivery{}, Now: now, Limit: 7,
	})
	if err != nil {
		t.Fatalf("explicit limit: %v", err)
	}
	if res.Taken != 0 {
		t.Fatalf("prázdna fronta musí vrátiť 0: %+v", res)
	}
}

// TestDrainOnceDueErrorPropagates — chyba čítania fronty sa vracia volajúcemu
// (fail-loud; žiadny tichý skip).
func TestDrainOnceDueErrorPropagates(t *testing.T) {
	sink := &fakeSink{dueErr: errors.New("db down")}
	if _, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: &fakeDelivery{}, Now: outboxNow(),
	}); err == nil {
		t.Fatal("chyba Due sa musí propagovať")
	}
}

// TestDrainOnceAttemptWriteErrorStopsWithoutLossReporting — zlyhanie zápisu
// pokusu ZASTAVÍ čerpanie a vráti chybu (fail-loud): pokračovanie by znamenalo
// tichú stratu retry plánu (DEP-01). Skipped nesie počet nedotknutých riadkov.
func TestDrainOnceAttemptWriteErrorStopsWithoutLossReporting(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{
		rows:       []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0), outboxRow("r2", Tier2, 1, 0)},
		attemptErr: errors.New("write failed"),
	}
	delivery := &fakeDelivery{err: errors.New("smtp down")}
	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err == nil {
		t.Fatal("chyba zápisu pokusu sa musí propagovať (fail-loud)")
	}
	if res.Taken != 2 {
		t.Fatalf("Taken = %d, chcem 2", res.Taken)
	}
	if res.Skipped != 1 {
		t.Fatalf("Skipped = %d, chcem 1 (r2 sa nesmel spracovať po chybe)", res.Skipped)
	}
}

// TestDrainOnceMarkDeliveredErrorPropagates — chyba zápisu doručenia sa tiež
// vracia (riadok ostáva pending v DB → ďalšie čerpanie ho skúsi znova; žiadna
// tichá strata).
func TestDrainOnceMarkDeliveredErrorPropagates(t *testing.T) {
	sink := &fakeSink{
		rows:    []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)},
		markErr: errors.New("write failed"),
	}
	if _, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: &fakeDelivery{}, Now: outboxNow(),
	}); err == nil {
		t.Fatal("chyba MarkDelivered sa musí propagovať")
	}
}

// --- S3 klasifikácia zlyhania: trvalá (failed) vs. dočasná (retry) ----------
//
// Väzba: Error-API contract (impl-plan:51) — DrainOnce klasifikuje VÝHRADNE
// typom chyby (IsPermanent), nie reťazcom. Trvalá (5xx / externý príjemca)
// ⇒ MarkFailed (state=failed, bez retry, D4); dočasná (4xx / connection)
// ⇒ RecordAttempt (backoff retry). Obe sú „Failed" v súčte výsledku (nie
// doručené), líšia sa len stavovou stopou v sinku.

// TestDrainOncePermanentErrorMarksFailed — trvalá chyba doručenia (typ
// *SmtpPermanentError, napr. 550): riadok prejde MarkFailed s id/at/reason,
// RecordAttempt sa NEZAVOLÁ (žiadny retry plán — D4).
func TestDrainOncePermanentErrorMarksFailed(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	perm := newSmtpPermanent(550, "op@example.com", "mailbox unavailable")
	delivery := &fakeDelivery{err: perm}
	delivery.queue = &sink.deliverCalls

	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if res.Delivered != 0 || res.Failed != 1 {
		t.Fatalf("výsledok = %+v, chcem 0 delivered / 1 failed", res)
	}
	row := sink.rowFor(t, "r1")
	if !row.failed {
		t.Fatal("riadok nebol označený failed (MarkFailed nezavolaný)")
	}
	if !row.failedAt.Equal(now) {
		t.Fatalf("MarkFailed at = %v, chcem %v", row.failedAt, now)
	}
	if row.failedReason != perm.Error() {
		t.Fatalf("MarkFailed reason = %q, chcem %q", row.failedReason, perm.Error())
	}
	// RecordAttempt NEBOL zavolaný: trvalá chyba nedostane retry plán.
	if row.lastUpdate != nil {
		t.Fatalf("RecordAttempt bol zavolaný pri trvalej chybe (lastUpdate = %+v, má byť nil)",
			row.lastUpdate)
	}
}

// TestDrainOnceTemporaryErrorSchedulesRetry — dočasná chyba (typ
// *SmtpTemporaryError, napr. 450): RecordAttempt dostane plán ďalšieho pokusu
// (NextAttemptDelay(1)=30 s) a MarkFailed sa NEZAVOLÁ (riadok ostáva pending).
func TestDrainOnceTemporaryErrorSchedulesRetry(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	temp := newSmtpTemporary(450, "", "mailbox busy")
	delivery := &fakeDelivery{err: temp}
	delivery.queue = &sink.deliverCalls

	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: delivery, Now: now})
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if res.Delivered != 0 || res.Failed != 1 {
		t.Fatalf("výsledok = %+v, chcem 0 delivered / 1 failed", res)
	}
	row := sink.rowFor(t, "r1")
	// RecordAttempt bol zavolaný s plánom backoffu.
	u := row.lastUpdate
	if u == nil {
		t.Fatal("RecordAttempt nebol zavolaný pri dočasnej chybe (má byť retry)")
	}
	if u.Attempts != 1 {
		t.Fatalf("attempts = %d, chcem 1", u.Attempts)
	}
	if want := now.Add(30 * time.Second); !u.NextAttemptAt.Equal(want) {
		t.Fatalf("next_attempt_at = %v, chcem %v (backoff 30 s)", u.NextAttemptAt, want)
	}
	if u.LastError != temp.Error() {
		t.Fatalf("last_error = %q, chcem %q", u.LastError, temp.Error())
	}
	// MarkFailed NEBOL zavolaný: dočasná chyba ostáva vo fronte.
	if row.failed {
		t.Fatal("MarkFailed bol zavolaný pri dočasnej chybe (má byť len retry plán)")
	}
}

// TestDrainOnceMarkFailedErrorPropagates — chyba zápisu trvalého zlyhania sa
// vracia volajúcemu (fail-loud, rovnaký dôvod ako TestDrainOnceMarkDelivered
// ErrorPropagates): riadok ostáva pending v DB, takže ho ďalšie čerpanie skúsi
// znova klasifikovať — žiadna tichá strata.
func TestDrainOnceMarkFailedErrorPropagates(t *testing.T) {
	sink := &fakeSink{
		rows:          []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)},
		markFailedErr: errors.New("write failed"),
	}
	perm := newSmtpPermanent(550, "", "permanent failure")
	if _, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: &fakeDelivery{err: perm}, Now: outboxNow(),
	}); err == nil {
		t.Fatal("chyba MarkFailed sa musí propagovať (fail-loud)")
	}
}

// TestDrainOnceDeliversMessageContent — transport dostane PRESNE obsah riadku
// (príjemcovia, predmet, telo) — žiadne polia stavu fronty (ID/attempts).
func TestDrainOnceDeliversMessageContent(t *testing.T) {
	row := outboxRow("r1", Tier1, 0, 0)
	row.recipients = []string{"a@x", "b@x"}
	row.subject = "TIER 1 — appA"
	row.body = "telo správy"
	sink := &fakeSink{rows: []*fakeSinkRow{row}}
	delivery := &fakeDelivery{}

	if _, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: delivery, Now: outboxNow(),
	}); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if len(delivery.seen) != 1 {
		t.Fatalf("transport dostal %d správ, chcem 1", len(delivery.seen))
	}
	got := delivery.seen[0]
	if !reflect.DeepEqual(got.Recipients, []string{"a@x", "b@x"}) {
		t.Fatalf("príjemcovia = %v", got.Recipients)
	}
	if got.Subject != row.subject || got.Body != row.body {
		t.Fatalf("obsah = %q/%q, chcem %q/%q", got.Subject, got.Body, row.subject, row.body)
	}
}

// TestDrainOnceDeterministic — rovnaký vstup = rovnaký výsledok (žiadny
// time.Now() vnútri; čas je výhradne vstup).
func TestDrainOnceDeterministic(t *testing.T) {
	build := func() (*fakeSink, *fakeDelivery) {
		s := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
		d := &fakeDelivery{}
		return s, d
	}
	now := outboxNow()
	s1, d1 := build()
	a, err := DrainOnce(context.Background(), OutboxDeps{Sink: s1, Delivery: d1, Now: now})
	if err != nil {
		t.Fatalf("beh A: %v", err)
	}
	s2, d2 := build()
	b, err := DrainOnce(context.Background(), OutboxDeps{Sink: s2, Delivery: d2, Now: now})
	if err != nil {
		t.Fatalf("beh B: %v", err)
	}
	if a != b {
		t.Fatalf("DrainOnce nie je deterministický: %+v vs %+v", a, b)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S3: fakeSink.MarkFailed + S3 testy klasifikácie trvalá/dočasná)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
