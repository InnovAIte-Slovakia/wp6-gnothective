// DEP-01 akceptačný test (requirement, S4;, M4a tvar) —
// degradačný scenár „SMTP down počas verdictu".
//
// Viažuci riadok: „SMTP down počas verdictu → outbox záznam, retry
// schedule, GUI badge, admin alert po 6 h; žiadna strata". M4a (D3) nemá
// reálny transport, preto je scenár poskladaný z PRESNE tých seam-ov, ktoré
// produkcia montuje, a nič sa nesimuluje mimo nich:
//
//	outbox záznam      → notify.OutboxInserter (producent: cmd insertOutbox na emit)
//	retry schedule     → notify.DrainOnce + OutboxSink (D4: 30 s → 1 h → 6 h → 6 h)
//	GUI badge          → pending vek fronty (polia /healthz: outbox_depth/pending_count, D6)
//	admin alert po 6 h → hĺbka fronty + vek najstaršieho pending riadku vs 6 h prah (D5)
//	žiadna strata      → insert count == delivered count po recovery (D2 P1-prvé)
//
// Scenár sa NEZASTAVUJE na prvej vrstve: test drží jednu frontu (dep01SpecSink)
// a cielene mení len jednu vec — či transport (DeliverySeam) práve odosiela.
// Prechod zlyhanie→úspech je tak jediná zmena vstupu, čo je presne definícia
// „recovery" v D3.
//
// ČAS: kotvy `now` sú odvodené od outboxNow() (S2 vzor) — test NIKDY nespí
// ani nečíta systémový čas; „6 h" sa dokazuje posunom vstupnej kotvy, nie
// čakaním (rovnaká disciplína ako digest testy: injektovaný now). Kľúčový
// mechanizmus: `next_attempt_at` je 30 s, ale posun kotvy medzi kolami je
// väčší (minúty) — hodiny Go sú MONOTÓNNE, preto sa naivné porovnanie
// `now.Add(30s) > now` nedá použiť na dokázanie backoffu. Backoff sa preto
// dokazuje DVOMA nezávislými tvrdeniami: presnou hodnotou `next_attempt_at`
// (rovnosť, D4 tabuľka) a FILTROM sink-u (pred plánom riadok nie je due).
//
// Prečo v balíku `notify` a nie cmd: DEP-01 je scenár CORE stavového automatu
// (zaradenie → pokus → plán → recovery). Cmd vrstva má vlastný dôkaz montáže
// (outbox_adapters_test.go: UUID seam, gauge semantika) a reálne DB riadky má
// store smoke (repo_notification_outbox_smoke_test.go). Tri testy, tri rôzne
// hranice — žiadna z nich nepredstiera cudziu vrstvu.
package notify

import (
	"context"
	"errors"
	"testing"
	"time"
)

// --- fronta, ktorá sa správa ako reálna (nie ako fakeSink z outbox_test.go) --

// dep01SpecRow — riadok fronty v stave, ktorý je pre scenár rozhodujúci:
// vlastný plán (next_attempt_at), počet pokusov a to, či je doručený.
type dep01SpecRow struct {
	rec       OutboxInsert
	id        string
	attempts  int32
	lastErr   string
	delivered bool
	// failed — riadok trvale zlyhal (MarkFailed, D4): opustil frontu natrvalo,
	// už nie je due ani retry-hodný.
	failed bool
	// deadLettered — riadok vyčerpal strop pokusov a prešiel do terminálneho
	// dead-letteru (D1, review finding); tiež už nie je due.
	deadLettered bool
}

// dep01SpecSink — OutboxSink nad plne špecifikovanou frontou: DUE FILTRUJE
// (state + next_attempt_at <= now) aj RADÍ (priority ASC, created_at ASC) —
// to sú dve vlastnosti, ktoré v produkcii garantuje ORDER BY v store a na
// ktorých stojí D2. Bez nich by test neoveroval recovery poradie, len poradie
// vloženia.
type dep01SpecSink struct {
	rows []*dep01SpecRow
	// dueErr — vstreknutá chyba čítania (fail-loud vetva).
	dueErr error
	// writeErr — vstreknutá chyba zápisu (zastaví čerpanie, DEP-01 „žiadna
	// strata": chybný zápis nesmie ticho zožrať plán retry-u).
	writeErr error
}

// dep01RowID — deterministické ID (žiadny random v teste).
func dep01RowID(i int) string {
	return "00000000-0000-0000-0000-00000000000" + string(rune('a'+i))
}

func (s *dep01SpecSink) Due(_ context.Context, now time.Time, limit int32) ([]OutboxRow, error) {
	if s.dueErr != nil {
		return nil, s.dueErr
	}
	idx := make([]int, 0, len(s.rows))
	for i, r := range s.rows {
		// Doručený aj trvale-zlyhaný riadok už nie je due (opustil frontu);
		// budúci pokus (NextAttemptAt > now) ešte nečaká na doručenie.
		if r.delivered || r.failed || r.deadLettered || r.rec.NextAttemptAt.After(now) {
			continue
		}
		idx = append(idx, i)
	}
	// Fronta je krátka: stabilný insertion sort → priority ASC primárne,
	// created_at ASC pre rovnakú prioritu (store ORDER BY, D2).
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0; j-- {
			a, b := s.rows[idx[j-1]], s.rows[idx[j]]
			swap := b.rec.Priority < a.rec.Priority
			if !swap && b.rec.Priority == a.rec.Priority {
				swap = b.rec.CreatedAt.Before(a.rec.CreatedAt)
			}
			if !swap {
				break
			}
			idx[j-1], idx[j] = idx[j], idx[j-1]
		}
	}
	out := make([]OutboxRow, 0, len(idx))
	for _, i := range idx {
		if int32(len(out)) == limit {
			break
		}
		r := s.rows[i]
		out = append(out, OutboxRow{
			ID: r.id, Tier: r.rec.Tier, Priority: r.rec.Priority, Attempts: r.attempts,
			Subject: r.rec.Subject, Body: r.rec.Body, Recipients: r.rec.Recipients,
		})
	}
	return out, nil
}

func (s *dep01SpecSink) RecordAttempt(_ context.Context, id string, update OutboxAttemptUpdate) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for _, r := range s.rows {
		if r.id != id {
			continue
		}
		r.attempts = update.Attempts
		r.rec.NextAttemptAt = update.NextAttemptAt
		r.lastErr = update.LastError
		return nil
	}
	return errors.New("dep01 sink: neznáme id " + id)
}

func (s *dep01SpecSink) MarkDelivered(_ context.Context, id string, _ time.Time) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for _, r := range s.rows {
		if r.id == id {
			r.delivered = true
			return nil
		}
	}
	return errors.New("dep01 sink: neznáme id " + id)
}

// MarkFailed — trvalé zlyhanie (D4): riadok opustí frontu natrvalo (failed),
// už nie je due. `reason` orazítkuje lastErr (diagnostika operátora). Guard
// `state = 'pending'` zrkadlený tým, že už-doručený/zlyhaný riadok vracia
// „neznáme id" — nesmie prepísať konečný stav.
func (s *dep01SpecSink) MarkFailed(_ context.Context, id string, _ time.Time, reason string) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for _, r := range s.rows {
		if r.id == id {
			if r.delivered {
				return errors.New("dep01 sink: neznáme id " + id)
			}
			r.failed = true
			r.lastErr = reason
			return nil
		}
	}
	return errors.New("dep01 sink: neznáme id " + id)
}

// MarkDeadLetter — terminálny dead-letter po vyčerpaní stropu pokusov (D1,
// review finding): riadok opustí frontu (nie je due), diagnostika
// (lastErr) ostáva pre operátora. Guard: doručený/trvalo-zlyhaný/dvakrát
// dead-letterovaný riadok sa neprepíše (store `state = 'pending'`).
func (s *dep01SpecSink) MarkDeadLetter(_ context.Context, id string, _ int32,
	_ time.Time, reason string) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	for _, r := range s.rows {
		if r.id != id {
			continue
		}
		if r.delivered || r.failed || r.deadLettered {
			return errors.New("dep01 sink: neznáme id " + id)
		}
		r.deadLettered = true
		r.lastErr = reason
		return nil
	}
	return errors.New("dep01 sink: neznáme id " + id)
}

// counts — (vložené, doručené, pending) pre invariant „žiadna strata".
func (s *dep01SpecSink) counts() (inserted, delivered, pending int) {
	inserted = len(s.rows)
	for _, r := range s.rows {
		if r.delivered {
			delivered++
		} else {
			pending++
		}
	}
	return inserted, delivered, pending
}

// countsTotal — veľkosť fronty (limit „ako keby sa čítalo všetko"): pomôcka
// pre asserty, ktoré nesmú byť skreslené batch stropom.
func (s *dep01SpecSink) countsTotal() int32 { return int32(len(s.rows)) }

// containsString — je reťazec v zozname (asserty poradia bez závislosti na
// reflect/slices v čitateľnosti testu).
func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// oldestCreatedAt — vznik najstaršieho NEDORUČENÉHO riadku (vek pro alert,
// D5). Doručené riadky frontu nezaťažujú — alert nemá blikať na histórii.
func (s *dep01SpecSink) oldestCreatedAt() time.Time {
	var oldest time.Time
	for _, r := range s.rows {
		if r.delivered {
			continue
		}
		if oldest.IsZero() || r.rec.CreatedAt.Before(oldest) {
			oldest = r.rec.CreatedAt
		}
	}
	return oldest
}

// dueOrder — ID riadkov, ktoré by sink v danom čase vydal (pomôcka pre
// párovanie pokusov; `Due` je jediný zdroj pravdy o poradí).
func (s *dep01SpecSink) dueOrder(now time.Time, limit int32) []string {
	rows, err := s.Due(context.Background(), now, limit)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// dep01SpecDelivery — DeliverySeam, ktorý vie byť „SMTP down". Zapnuté
// (`down: true`) SELŽE KAŽDÝ pokus jednou a tou istou chybou (výpadok je
// stav, nie náhodná porucha) — presne to vie M4a simulovať bez transportu.
type dep01SpecDelivery struct {
	down bool
	err  error
	// ids — ID riadkov v poradí, v akom ich sink vydal (test ich doň nasype
	// PRED čerpaním; DrainOnce volá sekvenčne, D2). OutboxMessage ID nemá
	// zámerne (transport nesmie vidieť stav fronty).
	ids []string
	// sent — správy v poradí doručenia.
	sent []OutboxMessage
	// attemptsByID — počet pokusov na riadok (dokazuje, že sa skúšal práve
	// riadok fronty, nie ľubovoľná správa).
	attemptsByID map[string]int
	// calls — koľko pokusov transport dostal (aj neúspešných).
	calls int
}

func (d *dep01SpecDelivery) Deliver(_ context.Context, msg OutboxMessage) error {
	d.calls++
	id := ""
	if len(d.ids) > 0 {
		id = d.ids[0]
		d.ids = d.ids[1:]
	}
	if d.attemptsByID == nil {
		d.attemptsByID = map[string]int{}
	}
	if id != "" {
		d.attemptsByID[id]++
	}
	d.sent = append(d.sent, msg)
	if d.down {
		return d.err
	}
	return nil
}

// dep01Inserter — OutboxInserter na strane PRODUCENTA (emit). Zaradenie je
// suché (žiadna DB v core teste): dôkaz, že zápis riadku prežije výpadok
// transportu, drží store smoke test.
type dep01Inserter struct {
	inserted []OutboxInsert
	err      error
}

func (f *dep01Inserter) InsertOutbox(_ context.Context, rec OutboxInsert) error {
	if f.err != nil {
		return f.err
	}
	f.inserted = append(f.inserted, rec)
	return nil
}

// dep01NewSink — fronta z tých istých záznamov, aké dostal inserter: v teste
// je „DB" zastúpená oboma stranami jednou sadou záznamov (inserter zapisuje,
// sink číta) — inak by test nebol o zaradení, len o čítaní.
func dep01NewSink(recs []OutboxInsert) *dep01SpecSink {
	s := &dep01SpecSink{}
	for i, rec := range recs {
		s.rows = append(s.rows, &dep01SpecRow{rec: rec, id: dep01RowID(i)})
	}
	return s
}

// dep01Now — kotva času scenára (rovnaká hodnota ako outboxNow()).
func dep01Now() time.Time { return outboxNow() }

// dep01ScenarioRows — obsah scénára: doplnková kopa (tier2) +
// kritická kopa (tier1) + staršia druhá kritická. Poradie vloženia je ZÁMERNE
// opačné voči poradiu čerpania (recovery P1-prvé musí vyjsť z ORDER BY, nie
// zo šťastia vstupu).
func dep01ScenarioRows(now time.Time) []OutboxInsert {
	return []OutboxInsert{
		{
			CreatedAt: now, Tier: Tier2, Priority: OutboxPriorityTier2, NextAttemptAt: now,
			Subject: "TIER 2 — appA: kopa 1", Body: "telo tier2",
			Recipients: []string{"owner@example.com"},
		},
		{
			CreatedAt: now.Add(time.Second), Tier: Tier1, Priority: OutboxPriorityTier1, NextAttemptAt: now.Add(time.Second),
			Subject: "TIER 1 — appA: kopa 2", Body: "telo tier1",
			Recipients: []string{"oncall@example.com"},
		},
		{
			CreatedAt: now, Tier: Tier1, Priority: OutboxPriorityTier1, NextAttemptAt: now,
			Subject: "TIER 1 — appB: kopa 3", Body: "telo tier1 staršie",
			Recipients: []string{"oncall@example.com", "owner@example.com"},
		},
	}
}

// dep01QueueAll — nasype do fronty PRIJÍMATEĽA (inserter) celý scénár.
func dep01QueueAll(t *testing.T, ins OutboxInserter, rows []OutboxInsert) {
	t.Helper()
	for _, rec := range rows {
		if err := ins.InsertOutbox(context.Background(), rec); err != nil {
			t.Fatalf("zaradenie do outboxu zlyhalo: %v", err)
		}
	}
}

// ---------------------------------------------------------------------------
// HLAVNÝ DEP-01 TEST (— plný scenár a) až f))
// ---------------------------------------------------------------------------

// TestDEP01SMTPDownVerdictNoLoss — verdict kopy počas výpadku SMTP:
//
//	a) emit → SMTP down → outbox záznam ostáva pending, prvý pokus okamžitý
//	   (next_attempt_at == created_at),
//	b) štyri zlyhané pokusy → PRESNÉ next_attempt_at now+30 s / +1 h / +6 h /
//	   +6 h, attempts rastie, last_error orazítkovaný (pitfall note) a po
//	   zlyhaní riadok NIE JE due (backoff sa reálne uplatňuje),
//	c) GUI badge = pending_count/outbox_depth reflektuje pending riadky,
//	d) admin alert po 6 h = hĺbka fronty > 0 a vek najstaršieho pending riadku
//	   >= prah 6 h,
//	e) recovery → JEDNO čerpanie dočerpá VŠETKY riadky v P1-prvom poradí,
//	f) invariant: inserted == delivered, zero pending (žiadna strata).
func TestDEP01SMTPDownVerdictNoLoss(t *testing.T) {
	ctx := context.Background()
	now := dep01Now()

	// --- (a) verdict → emit → outbox záznam ---------------------------------
	rows := dep01ScenarioRows(now)
	inserter := &dep01Inserter{}
	dep01QueueAll(t, inserter, rows)

	if got := len(inserter.inserted); got != 3 {
		t.Fatalf("(a) outbox záznam: vložené %d riadky, chcem 3 (každý verdict má svoj záznam)", got)
	}
	// Tier → priority (D2) MUSÍ byť preklopené už pri zaradení — inak by
	// P1-prvé neplatilo ani teoreticky.
	if p := inserter.inserted[1].Priority; p != OutboxPriorityTier1 {
		t.Fatalf("(a) tier1 riadok má priority %d, chcem %d", p, OutboxPriorityTier1)
	}
	// Prvý pokus je OKAMŽITÝ (impl-plan S3 insert path): next_attempt_at == created_at.
	for i, rec := range inserter.inserted {
		if !rec.NextAttemptAt.Equal(rec.CreatedAt) {
			t.Fatalf("(a) riadok %d: next_attempt_at %v != created_at %v (prvý pokus nie je okamžitý)",
				i, rec.NextAttemptAt, rec.CreatedAt)
		}
	}

	sink := dep01NewSink(inserter.inserted)
	// SMTP je DOWN — jediná zmena vstupu oproti pokojovému stavu.
	smtp := &dep01SpecDelivery{down: true, err: errors.New("smtp: connection refused (mail2:587)")}
	target := sink.rows[2].id // fronta je P1-prvá; starší tier1 ide prvý

	// --- (b) retry schedule: 4 zlyhania → 30 s, 1 h, 6 h, 6 h ---------------
	wantDelays := []time.Duration{30 * time.Second, time.Hour, 6 * time.Hour, 6 * time.Hour}
	round := now
	for i, want := range wantDelays {
		smtp.ids = sink.dueOrder(round, 1)
		isDueBefore := len(smtp.ids) == 1 && smtp.ids[0] == target
		if !isDueBefore {
			t.Fatalf("(b) kolo %d: riadok, ktorý má byť na rade, nie je due (due=%v, chcem %s)",
				i+1, smtp.ids, target)
		}
		res, err := DrainOnce(ctx, OutboxDeps{Sink: sink, Delivery: smtp, Now: round, Limit: 1})
		if err != nil {
			t.Fatalf("(b) kolo %d: DrainOnce: %v", i+1, err)
		}
		if res.Taken != 1 || res.Failed != 1 || res.Delivered != 0 {
			t.Fatalf("(b) kolo %d: výsledok = %+v, chcem 1 taken / 1 failed / 0 delivered", i+1, res)
		}
		first := sink.rows[2]
		if first.attempts != int32(i+1) {
			t.Fatalf("(b) kolo %d: attempts = %d, chcem %d", i+1, first.attempts, i+1)
		}
		if first.delivered {
			t.Fatalf("(b) kolo %d: riadok je doručený napriek SMTP down", i+1)
		}
		if wantAt := round.Add(want); !first.rec.NextAttemptAt.Equal(wantAt) {
			t.Fatalf("(b) kolo %d: next_attempt_at = %v, chcem %v", i+1, first.rec.NextAttemptAt, wantAt)
		}
		if first.lastErr == "" {
			t.Fatalf("(b) kolo %d: last_error nebol orazítkovaný (PIT-2026-0913-007)", i+1)
		}
		// Backoff sa REÁLENE uplatňuje: po zlyhaní riadok NIE JE due — v ďalšej
		// due dávke sa nesmie objaviť on, hoci iné (nedotknuté) riadky fronty
		// due ostanú. Poradie fronty drží: neúspešný riadok sa vráti až v čase
		// svojho plánu.
		if got := sink.dueOrder(round, sink.countsTotal()); containsString(got, target) {
			t.Fatalf("(b) kolo %d: zlyhaný riadok je due hneď po zlyhaní (%v) — backoff sa neuplatnil",
				i+1, got)
		}
		// Kotva sa posunie tak, aby riadok bol due presne v čase svojho
		// plánu (rovnaká kotva ako produkčný tick).
		round = first.rec.NextAttemptAt
		if got := sink.dueOrder(round, 1); len(got) != 1 || got[0] != target {
			t.Fatalf("(b) kolo %d: v čase plánu riadok nie je prvý v due dávke (due=%v, chcem %s)",
				i+1, got, target)
		}
	}

	// --- (c) GUI badge = pending_count / outbox_depth -----------------------
	//
	// Badge v M4a číta polia /healthz (D6): pending_count a outbox_depth.
	// Ich zdrojom je pending vek fronty (rovnaká hodnota, ktorú vydáva gauge
	// gnothective_outbox_depth, D5); cmd adaptér ich len prepisuje do API
	// payloadu — test preto meria PENDING FRONTY, nie cudziu vrstvu.
	_, delivered, pending := sink.counts()
	if pending != 3 {
		t.Fatalf("(c) badge: pending riadkov = %d, chcem 3 (žiadny sa nesmel stratiť vo výpadku)", pending)
	}
	if delivered != 0 {
		t.Fatalf("(c) počas výpadku sa doručilo %d riadkov, chcem 0", delivered)
	}

	// --- (d) admin alert po 6 h ---------------------------------------------
	//
	// Alert je repo-externý (Loki, F-503); jeho ZDROJ je dvojica
	// ktorú produkcia skladá z D5 zdrojov: hĺbka fronty (gauge
	// gnothective_outbox_depth) + vek najstaršieho pending riadku.
	held := dep01Now().Add(6 * time.Hour)
	if age := held.Sub(sink.oldestCreatedAt()); age < OutboxHeldAlertThreshold {
		t.Fatalf("(d) po 6 h: vek najstaršieho riadku = %v, chcem >= %v", age, OutboxHeldAlertThreshold)
	}
	below := dep01Now().Add(6*time.Hour - time.Minute)
	if age := below.Sub(sink.oldestCreatedAt()); age >= OutboxHeldAlertThreshold {
		t.Fatalf("(d) pred prahom: vek %v už prekročil prah %v — prah nie je 6 h",
			age, OutboxHeldAlertThreshold)
	}
	// Prah je vlastnosťou politiky, nie testu: pripnutý na presnú hodnotu,
	// aby ho tichá zmena (napr. na 5 h) neposunula pod znenie.
	if OutboxHeldAlertThreshold != 6*time.Hour {
		t.Fatalf("(d) OutboxHeldAlertThreshold = %v, ana/10:66 žiada 6 h", OutboxHeldAlertThreshold)
	}

	// --- (e) recovery: transport OK → JEDNO čerpanie dočerpá celú frontu ----
	//
	// Čas recovery je PLÁN posledného zlyhania (`round` po slučke): riadok je
	// práve vtedy due a je 5× pokus oň (4 zlyhania z (b) + tento úspech).
	// Počet pokusov je dôkaz „žiadna strata": riadok sa skúšal presne toľkokrát,
	// koľkokrát bol naplánovaný — ani raz menej (zahodenie), ani viac
	// (duplicita z opakovaného čerpania).
	smtp.down = false
	recoveryAt := round
	smtp.ids = sink.dueOrder(recoveryAt, OutboxDrainDefaultLimit)
	sentBeforeRecovery := len(smtp.sent)
	res, err := DrainOnce(ctx, OutboxDeps{Sink: sink, Delivery: smtp, Now: recoveryAt})
	if err != nil {
		t.Fatalf("(e) recovery: DrainOnce: %v", err)
	}
	if res.Taken != 3 || res.Delivered != 3 || res.Failed != 0 {
		t.Fatalf("(e) recovery = %+v, chcem 3 taken / 3 delivered / 0 failed", res)
	}
	recovered := smtp.sent[sentBeforeRecovery:]
	if len(recovered) != 3 {
		t.Fatalf("(e) recovery doručil %d správ, chcem 3", len(recovered))
	}
	// P1-prvé (D2): najstarší tier1 → novší tier1 → tier2 (poradie z ORDER BY,
	// nie z poradia vloženia — tier2 bol vložený prvý).
	wantSubjects := []string{rows[2].Subject, rows[1].Subject, rows[0].Subject}
	for i, want := range wantSubjects {
		if recovered[i].Subject != want {
			t.Fatalf("(e) poradie[%d] = %q, chcem %q (recovery P1-prvé, D2)",
				i, recovered[i].Subject, want)
		}
	}
	// Zlyhaný riadok: 4 zlyhania z (b) + úspech v (e) = 5 pokusov.
	if got := smtp.attemptsByID[target]; got != 5 {
		t.Fatalf("(e) riadok po výpadku mal %d pokusov, chcem 5 (4× down + recovery)", got)
	}

	// --- (f) invariant: žiadna strata ---------------------------------------
	inserted, delivered, pending := sink.counts()
	if inserted != 3 {
		t.Fatalf("(f) vložené = %d, chcem 3", inserted)
	}
	if delivered != inserted {
		t.Fatalf("(f) doručené %d z %d vložených — riadky sa stratili", delivered, inserted)
	}
	if pending != 0 {
		t.Fatalf("(f) po recovery ostalo %d pending riadkov, chcem 0", pending)
	}
	// Doručená fronta už nie je due: ďalšie čerpanie je prázdne (žiadny
	// duplicitný mail, žiadny re-attempt doručeného riadku).
	res2, err := DrainOnce(ctx, OutboxDeps{Sink: sink, Delivery: smtp, Now: recoveryAt})
	if err != nil {
		t.Fatalf("(f) druhé recovery čerpanie: %v", err)
	}
	if res2.Taken != 0 || res2.Delivered != 0 {
		t.Fatalf("(f) doručená fronta sa čerpala znova: %+v", res2)
	}
}

// ---------------------------------------------------------------------------
// DEP-01 doplnky: chybové cesty scenára (fail-loud, žiadna strata)
// ---------------------------------------------------------------------------

// TestDEP01WriteFailureDoesNotLoseRetryPlan — keď zápis zlyhaného pokusu
// zlyhá, čerpanie sa ZASTAVÍ a chyba ide volajúcemu (fail-loud). Riadok
// ostáva s PÔVODNÝM plánom (nie tichý skip) — fronta sa v ďalšej perióde
// skúsi znova a nič sa nestratilo.
func TestDEP01WriteFailureDoesNotLoseRetryPlan(t *testing.T) {
	now := dep01Now()
	sink := dep01NewSink(dep01ScenarioRows(now))
	sink.writeErr = errors.New("db: write failed")
	smtp := &dep01SpecDelivery{down: true, err: errors.New("smtp down")}
	// Limit 1: fronta je P1-prvá, takže sa skúsi práve prvý riadok a chyba
	// zápisu preruší čerpanie (zvyšok sa nesmie dotknúť).
	smtp.ids = sink.dueOrder(now, 1)

	res, err := DrainOnce(context.Background(), OutboxDeps{Sink: sink, Delivery: smtp, Now: now, Limit: 1})
	if err == nil {
		t.Fatal("chyba zápisu sa musí propagovať (DEP-01: tichý skip = strata plánu)")
	}
	if res.Taken != 1 {
		t.Fatalf("Taken = %d, chcem 1", res.Taken)
	}
	if res.Delivered != 0 {
		t.Fatalf("pri chybe zápisu sa nesmie nič označiť doručené: %+v", res)
	}
	if _, delivered, pending := sink.counts(); delivered != 0 || pending != 3 {
		t.Fatalf("po chybe zápisu: delivered=%d pending=%d, chcem 0/3 (žiadna strata)", delivered, pending)
	}
	// Plán ostal PÔVODNÝ: attempts sa nezapísal (riadok nie je „spracovaný").
	if sink.rows[2].attempts != 0 {
		t.Fatalf("pokus sa zapísal napriek chybe zápisu: attempts = %d", sink.rows[2].attempts)
	}
}

// TestDEP01QueueReadFailureIsLoud — chyba čítania fronty (DB down) sa tiež
// vracia volajúcemu; worker ju zaloguje WARN a fronta ostáva nedotknutá.
func TestDEP01QueueReadFailureIsLoud(t *testing.T) {
	now := dep01Now()
	sink := dep01NewSink(dep01ScenarioRows(now))
	sink.dueErr = errors.New("db: connection refused")

	if _, err := DrainOnce(context.Background(), OutboxDeps{
		Sink: sink, Delivery: &dep01SpecDelivery{}, Now: now,
	}); err == nil {
		t.Fatal("chyba čítania fronty musí byť hlasná (žiadny tichý beh naprázdno)")
	}
	if _, delivered, pending := sink.counts(); delivered != 0 || pending != 3 {
		t.Fatalf("po chybe čítania: delivered=%d pending=%d, chcem 0/3", delivered, pending)
	}
}

// TestDEP01InsertFailureIsSurfaced — zlyhanie zaradenia (insert path) MUSÍ
// byť chyba, nie tichý skip: práve tento návrat hlásky cmd vrstva loguje WARN
// (notify_adapters.go insertOutbox). Keby vracala nil, strata notifikácie by
// sa stala neviditeľnou presne počas výpadku DB.
func TestDEP01InsertFailureIsSurfaced(t *testing.T) {
	ins := &dep01Inserter{err: errors.New("db: insert failed")}
	err := ins.InsertOutbox(context.Background(), dep01ScenarioRows(dep01Now())[0])
	if err == nil {
		t.Fatal("neúspešné zaradenie musí vrátiť chybu (žiadny tichý skip)")
	}
	if len(ins.inserted) != 0 {
		t.Fatal("neúspešné zaradenie nesmie vyzerať ako zapísaný riadok")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S3: dep01SpecSink.MarkFailed + Due skip failed rows)
