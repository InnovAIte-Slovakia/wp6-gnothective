// Akceptačný test requirement (AK): „syntetický spike →
// presne 1 alert; žiadne zahadzovanie".
//
// Test nespolieha na mock, ktorý povie to, čo chceme: fronta je tu
// IN-MEMÓRIOVÝ MODEL troch čítacích dopytov (CountQueue / ListQueueOldest /
// CountCreatedBetween) nad časovo usporiadanou množinou príchodov. Exaktnú
// sémantiku tej istej trojice overuje na Postgrese
// internal/store/repo_capacity_test.go — tento súbor teda dokazuje, že
// model aj SQL majú tú istú sémantiku a že supervisor sa k nej správa
// podľa AK:
//
//  1. spike = JEDEN alert (nie alert na kazdy tick),
//  2. žiadne zahodenie príchodu: okná sa dlaždia (from vylúčené, to
//     zaratané), žiadne okno sa nepočíta dvakrát ani nevynechá,
//  3. dohľad je nad frontou len čítať — po behu je množina položiek
//     identická (žiadny zásah; „nič sa nemaže, backlog sa doháňa", F-209),
//  4. zhoršovanie fronty = časom viazaná kadencia alertov, nie mail storm
//     (E9: +30 % hĺbky A ZÁROVEŇ >= 30 min).
//
// Determinizmus: krokový clock, deterministická injekcia (žiadny rand),
// interval 5 min = perióda produkčného wiringu (config.IngestInterval).
package triage

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"
)

// arrivalItem — jedna položka fronty vo fiktívnom Problem Store.
type arrivalItem struct {
	id        string
	firstSeen time.Time
	severity  string
}

// fakeQueue — in-memory fronta s TÍMI ISTÝMI troma dopytmi ako SQL v
// store/repo_problem.go:
//
//	CountQueue          → count(state ∈ {active, stale})   (tu: všetky položky)
//	ListQueueOldest(n)  → ORDER BY first_seen, id LIMIT n
//	CountCreatedBetween → first_seen > from AND first_seen <= to
//
// Stavové pole sa tu nedrží: filtrovanie stavov je vykrýtené DB
// testom, duplikovať ho tu by znamenalo dve miesta na zmenu tej istej
// veci. Depth pridáva `depthAdd` za tick — model rastúcej fronty bez toho,
// aby dohľad sám do fronty zasahoval.
type fakeQueue struct {
	items    []arrivalItem
	windows  []queueCall // úspešné okná (dôkaz dlaždenia)
	calls    int
	failFrom int // -1 = bez výpadku; inak ticky <failFrom..failTo> zlyhajú
	failTo   int
	depthAdd int
}

func (f *fakeQueue) Snapshot(_ context.Context, since, until time.Time, oldest int) (QueueSnapshot, error) {
	i := f.calls
	f.calls++
	if f.failFrom >= 0 && i >= f.failFrom && i <= f.failTo {
		return QueueSnapshot{}, fmt.Errorf("store: queue count: spojení s DB ztrateno (tick %d)", i)
	}
	f.windows = append(f.windows, queueCall{since: since, until: until, oldest: oldest, ok: true})

	arrivals := 0
	for _, it := range f.items {
		if it.firstSeen.After(since) && !it.firstSeen.After(until) {
			arrivals++
		}
	}

	snap := QueueSnapshot{Depth: len(f.items) + f.depthAdd*f.calls, Arrivals: arrivals}
	for _, it := range f.sorted() {
		if len(snap.Oldest) >= oldest {
			break
		}
		snap.Oldest = append(snap.Oldest, QueueItem{
			ID: it.id, Fingerprint: "fp-" + it.id, FirstSeen: it.firstSeen,
			Severity: it.severity, Score: 0.5,
		})
	}
	return snap, nil
}

// sorted — first_seen ASC s tie-breakom id, ako ORDER BY v SQL.
func (f *fakeQueue) sorted() []arrivalItem {
	out := make([]arrivalItem, len(f.items))
	copy(out, f.items)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].firstSeen.Equal(out[j].firstSeen) {
			return out[i].id < out[j].id
		}
		return out[i].firstSeen.Before(out[j].firstSeen)
	})
	return out
}

// countIn — príchody v polootvorenom okne (since, until] — tá istá
// konektivita ako COUNT ... WHERE first_seen > $1 AND first_seen <= $2.
func (f *fakeQueue) countIn(since, until time.Time) int {
	n := 0
	for _, it := range f.items {
		if it.firstSeen.After(since) && !it.firstSeen.After(until) {
			n++
		}
	}
	return n
}

// inject — syntetická injekcia príchodov. Parametre sú SUROVÉ čísla
// (minúty, sekundy) — pitfall note zakazuje posielať už-násobené Duration.
func (f *fakeQueue) inject(count, startMin, everySec int) {
	base := testT0.Add(time.Duration(startMin) * time.Minute)
	for i := 0; i < count; i++ {
		f.items = append(f.items, arrivalItem{
			id:        fmt.Sprintf("inv-%04d", i),
			firstSeen: base.Add(time.Duration(i*everySec) * time.Second),
			severity:  "high",
		})
	}
}

func acceptanceSupervisor(t *testing.T, q *fakeQueue, not *recordingNotifier, interval time.Duration) *supervisor {
	t.Helper()
	s, err := newSupervisor(SupervisorDeps{
		Queue:                 q,
		Concurrency:           constSlider(2), // throughput 6 inv/h (kotva F-209 B-5)
		AvgInvestigationHours: DefaultAvgInvestigationHours,
		Notifier:              not,
		Depth:                 &DepthGauge{},
		Interval:              interval,
		Now:                   stepClock(testT0, interval),
		Logger:                quietLogger(),
	}, nil)
	if err != nil {
		t.Fatalf("montáž zlyhala: %v", err)
	}
	return s
}

// TestAcceptanceSyntheticSpikeExactlyOneAlert — AK requirement.
// 300 príchodov za 10 min (≈1 800/h proti throughput 6/h = brutálny spike),
// potom 6 h už nič. Očakávanie: jeden alert po 30 min súvislého preťaženia
// a už nikdy viac — fronta samovoľne nerastie, takže +30 % podmienka
// nenastane ani raz (žiadny mail storm pri dlhom doznievaní).
func TestAcceptanceSyntheticSpikeExactlyOneAlert(t *testing.T) {
	const interval = 5 * time.Minute
	q := &fakeQueue{}
	q.inject(300, 11, 2) // 300 položiek od 11. minuty po 2 s
	golden := q.sorted()

	not := &recordingNotifier{}
	s := acceptanceSupervisor(t, q, not, interval)

	for i := 0; i < 72; i++ { // 6 h dohľadu po 5 min
		s.tick(context.Background())
	}

	if len(not.alerts) != 1 {
		for i, a := range not.alerts {
			t.Logf("alert %d: at=+%v depth=%d rate=%.1f thr=%.1f", i+1,
				a.At.Sub(testT0), a.QueueDepth, a.ArrivalRatePerHour, a.ThroughputPerHour)
		}
		t.Fatalf("prišlo %d alertov — AK T-206 vyžaduje presne 1", len(not.alerts))
	}
	a := not.alerts[0]

	if a.QueueDepth != 300 {
		t.Errorf("queue depth v alertu = %d, want 300", a.QueueDepth)
	}
	if a.MaxConcurrent != 2 {
		t.Errorf("slider v alertu = %d, want 2 (GNOT_MAX_CONCURRENT patrí do payloadu, docs/02 §2.2)", a.MaxConcurrent)
	}
	if len(a.Oldest) != CapacityTopOldest {
		t.Fatalf("top-3 najstaršie = %d položiek, want %d", len(a.Oldest), CapacityTopOldest)
	}
	for i, it := range a.Oldest {
		if !it.FirstSeen.Equal(golden[i].firstSeen) || it.ID != golden[i].id {
			t.Errorf("oldest[%d] = %s/%v, want %s/%v", i, it.ID, it.FirstSeen, golden[i].id, golden[i].firstSeen)
		}
	}
	if elapsed := a.At.Sub(testT0); elapsed < CapacitySustainWindow || elapsed > 45*time.Minute {
		t.Errorf("alert v čase +%v — má padnúť do 30–45 min od štartu dohľadu", elapsed)
	}
	if a.ArrivalRatePerHour <= a.ThroughputPerHour {
		t.Errorf("alert bez preťaženia: %.2f <= %.2f", a.ArrivalRatePerHour, a.ThroughputPerHour)
	}

	// ÁK „žiadne zahadzovanie": okná dlaždia celú dobu dohľadu bez medzery
	// aj bez prekrytia ⇒ každý príchod je započítaný práve raz.
	if bad := windowGaps(q.windows); len(bad) != 0 {
		t.Errorf("okná sa nedlaždia: %v", bad)
	}
	end := q.windows[len(q.windows)-1].until
	covered := q.countIn(testT0, end)
	summed := 0
	for _, w := range q.windows {
		summed += q.countIn(w.since, w.until)
	}
	if summed != covered {
		t.Errorf("súčet po oknách = %d, pokryté príchody = %d (diera alebo dupla)", summed, covered)
	}
	if covered != len(golden) {
		t.Errorf("pokrytých je %d z %d príchodov — zvyšok by bol zahodený", covered, len(golden))
	}
	if p := s.tracker.PendingArrivals(); p != 0 {
		t.Errorf("nezložené príchody na konci: %d", p)
	}

	// Dohľad NIKDY nezahodil ani nezmenil položku fronty (read-only seam).
	after := q.sorted()
	if len(after) != len(golden) {
		t.Fatalf("fronta sa zmenila: %d položiek po behu, %d pred ním", len(after), len(golden))
	}
	for i := range after {
		if after[i] != golden[i] {
			t.Fatalf("položka %d sa zmenila: %+v vs %+v", i, after[i], golden[i])
		}
	}
}

// TestAcceptanceAlertCadenceStaysBoundedUnderWorsening — E9: aj keď fronta
// dlho a vytrvalo rastú, alerte musia byť viazané 30-min podom. Horná
// medza za 4 h je preto 48 tickov · 5 min / 30 min = 8 alertov; keby
// kadencia bola „jeden alert na tick", bolo by ich 48.
func TestAcceptanceAlertCadenceStaysBoundedUnderWorsening(t *testing.T) {
	const interval = 5 * time.Minute
	q := &fakeQueue{depthAdd: 40} // model: fronta rastie o 40 kusov za tick
	q.inject(50, 1, 30)

	not := &recordingNotifier{}
	s := acceptanceSupervisor(t, q, not, interval)
	for i := 0; i < 48; i++ { // 4 h
		s.tick(context.Background())
	}
	_ = s

	got := len(not.alerts)
	if got == 0 {
		t.Fatal("rastúca fronta nad kapacitu musí alertovať aspoň raz")
	}
	maxByInterval := 48 * int(interval/time.Minute) / int(CapacityReAlertInterval/time.Minute)
	if got > maxByInterval {
		t.Fatalf("%d alertov za 4 h — 30-min kadencia nesmie pripustiť viac než %d", got, maxByInterval)
	}
	for i := 1; i < got; i++ {
		if d := not.alerts[i].At.Sub(not.alerts[i-1].At); d < CapacityReAlertInterval {
			t.Fatalf("re-alert %d v odstupu %v < 30 min", i+1, d)
		}
		if not.alerts[i].QueueDepth*10 < not.alerts[i].DepthAtPrev*13 {
			t.Fatalf("re-alert %d bez zhoršenia o +30 %% (%d -> %d)", i+1,
				not.alerts[i].DepthAtPrev, not.alerts[i].QueueDepth)
		}
	}
	t.Logf("4 h preťaženia s rastúcou frontou: %d alertov (horná medza kadencie = %d)", got, maxByInterval)
}

// TestAcceptanceStoreOutageDoesNotLoseArrivals — výpadok DB v polovici
// dohľadu: chybné tiky neposunú kurzor, ďalší úspešný tik pokryje aj
// zmeškané okno. Súčet príchodov z úspešných okien sa rovná množstvu
// príchodov v pokrytom úseku (žiadna diera, žiadna dupla).
func TestAcceptanceStoreOutageDoesNotLoseArrivals(t *testing.T) {
	const interval = 5 * time.Minute
	q := &fakeQueue{failFrom: 10, failTo: 14} // 25-min výpadok
	q.inject(120, 5, 20)

	not := &recordingNotifier{}
	s := acceptanceSupervisor(t, q, not, interval)
	for i := 0; i < 40; i++ {
		s.tick(context.Background())
	}

	if q.calls != 40 {
		t.Fatalf("počet volaní %d, want 40", q.calls)
	}
	if len(q.windows) != 35 {
		t.Fatalf("úspešných okien %d, want 35 (5 chybných tikov)", len(q.windows))
	}
	if bad := windowGaps(q.windows); len(bad) != 0 {
		t.Fatalf("výpadok vytvoril dieru v oknách: %v", bad)
	}

	end := q.windows[len(q.windows)-1].until
	covered := q.countIn(testT0, end)
	summed := 0
	for _, w := range q.windows {
		summed += q.countIn(w.since, w.until)
	}
	if summed != covered {
		t.Fatalf("súčet po oknách %d != pokryté príchody %d (diera alebo dupla)", summed, covered)
	}
	if covered == 0 {
		t.Fatal("test je prázdny — žiadne príchody v pokrytom úseku")
	}
	if p := s.tracker.PendingArrivals(); p != 0 {
		t.Fatalf("nezložené príchody: %d", p)
	}
	if len(not.alerts) > 1 {
		t.Fatalf("výpadok nesmie spôsobiť duplicitné alerte: %d", len(not.alerts))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
