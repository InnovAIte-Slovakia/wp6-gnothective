// Testy L5 supervisora (requirement): brána alertu, kadencia
// re-alertu a správanie pri chybe dopytu (AK requirement: „syntetický
// spike → presne 1 alert; žiadne zahadzovanie").
//
// Determinizmus: supervisor staví novSupervisor (rovnaká montáž ako
// produkčný run-loop) a tiká ručne — žiadny time.Sleep, žiadny ticker.
// Clock je krokový: jeden tick = jedno zavolanie now(), takže časová os je
// presne start + n·interval (pitfall note: surové hodnoty, žiadne dvojité
// násobenie jednotkami — atMin berie čisté minúty).
package triage

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// queueCall — jedno odčítanie fronty (okno príchodov + požadované top-N).
type queueCall struct {
	since, until time.Time
	oldest       int
	ok           bool // Snapshot vrátil data (nie chybu)
}

// scriptedQueue — fake QueueView: scenár per volanie + voliteľné zlyhanie.
//
// Dva zoznamy: calls sú VŠETKY pokusy (dôkaz, že supervisor tiká), windows
// sú len úspešné — dlaždenie okná bez medzery sa vyžaduje práve na tých,
// lebo pri zlyhaní sa kurzor neposúva a ďalší úspešný tik okno zopakuje
// (to je vlastnosť, nie medzera).
type scriptedQueue struct {
	calls   []queueCall
	windows []queueCall
	snap    func(callIndex int) (QueueSnapshot, error)
	failAt  map[int]bool
	callIdx int
}

func (q *scriptedQueue) Snapshot(_ context.Context, since, until time.Time, oldest int) (QueueSnapshot, error) {
	i := q.callIdx
	q.callIdx++
	call := queueCall{since: since, until: until, oldest: oldest}
	q.calls = append(q.calls, call)
	if q.failAt[i] {
		return QueueSnapshot{}, errors.New("store: spojení s DB ztrateno")
	}
	call.ok = true
	q.windows = append(q.windows, call)
	snap, err := q.snap(i)
	return snap, err
}

// windowGaps — medzery/prekrytia medzi úspešnými oknami; prázdne = dlaždice.
func windowGaps(windows []queueCall) []string {
	var bad []string
	for i := 1; i < len(windows); i++ {
		if !windows[i].since.Equal(windows[i-1].until) {
			bad = append(bad, windows[i-1].until.UTC().Format(time.RFC3339)+" -> "+
				windows[i].since.UTC().Format(time.RFC3339))
		}
	}
	return bad
}

// stepClock — hodiny postupujúce o step pri každom zavolaní.
// Supervisor volá now() presne raz za tick ⇒ časová os je deterministická.
func stepClock(start time.Time, step time.Duration) func() time.Time {
	i := -1
	return func() time.Time {
		i++
		return start.Add(time.Duration(i) * step)
	}
}

// recordingNotifier — odberateľ alertov pre testy.
type recordingNotifier struct {
	alerts []CapacityAlert
}

func (n *recordingNotifier) NotifyCapacity(_ context.Context, a CapacityAlert) {
	n.alerts = append(n.alerts, a)
}

// constSlider — konštantný GNOT_MAX_CONCURRENT (testový ConcurrencySlider).
type constSlider int

func (c constSlider) MaxConcurrent() int { return int(c) }

// quietLogger — tichý logger: testy kontrolujú alert cez notifier a stav,
// nie výstup logu ( WARN cestu kryje akceptačný test nepriamo).
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestSupervisor — supervisor s normovanými parametrami: slider 2 a
// avg dĺžkou 20 min ⇒ throughput 6 inv/h (kotva F-209 B-5).
func newTestSupervisor(t *testing.T, q QueueView, n *recordingNotifier, interval time.Duration) (*supervisor, *DepthGauge) {
	t.Helper()
	gauge := &DepthGauge{}
	s, err := newSupervisor(SupervisorDeps{
		Queue:                 q,
		Concurrency:           constSlider(2),
		AvgInvestigationHours: DefaultAvgInvestigationHours,
		Notifier:              n,
		Depth:                 gauge,
		Interval:              interval,
		Now:                   stepClock(testT0, interval),
		Logger:                quietLogger(),
	}, nil)
	if err != nil {
		t.Fatalf("montáž supervisora zlyhala: %v", err)
	}
	return s, gauge
}

// testQueueItem — položka fronty; vek ako SUROVÝ počet minút od testT0.
func testQueueItem(min int) QueueItem {
	return QueueItem{
		ID:          "019f0000-0000-7000-8000-000000000001",
		Fingerprint: "fp-oldest",
		FirstSeen:   atMin(min),
		Severity:    "critical",
		Score:       0.91,
	}
}

func TestSupervisorAlertsExactlyOnceOnSustainedSpike(t *testing.T) {
	const interval = 5 * time.Minute
	q := &scriptedQueue{snap: func(int) (QueueSnapshot, error) {
		return QueueSnapshot{Depth: 50, Arrivals: 20, Oldest: []QueueItem{
			testQueueItem(-600), testQueueItem(-540), testQueueItem(-480),
		}}, nil
	}}
	not := &recordingNotifier{}
	s, gauge := newTestSupervisor(t, q, not, interval)

	// 2 h preťaženia: instant 240 príchodov/h proti throughput 6 inv/h
	for i := 0; i < 24; i++ {
		if _, _, ok := s.tick(context.Background()); !ok {
			t.Fatalf("tick %d nečakane zlyhal", i)
		}
	}

	if len(not.alerts) != 1 {
		t.Fatalf("AK T-206 vyžaduje presne 1 alert, prišlo %d (F-209: žiadny mail storm)", len(not.alerts))
	}
	a := not.alerts[0]
	if a.AlertNo != 1 {
		t.Fatalf("AlertNo %d, want 1", a.AlertNo)
	}
	if a.QueueDepth != 50 {
		t.Fatalf("queue depth v alertu %d, want 50", a.QueueDepth)
	}
	if len(a.Oldest) != CapacityTopOldest {
		t.Fatalf("top-3 najstaršie: %d položiek", len(a.Oldest))
	}
	if a.MaxConcurrent != 2 {
		t.Fatalf("slider v alertu %d, want 2", a.MaxConcurrent)
	}
	if a.SustainedFor < CapacitySustainWindow {
		t.Fatalf("alert pred 30 min súvislého preťaženia: %v", a.SustainedFor)
	}
	if a.ArrivalRatePerHour <= a.ThroughputPerHour {
		t.Fatalf("alert bez preťaženia: arrival %.3f <= throughput %.3f",
			a.ArrivalRatePerHour, a.ThroughputPerHour)
	}
	// Fronta rastie rýchlejšie, než ju zvládame ⇒ žiadne fabrikované ETA
	if a.HasETA {
		t.Fatalf("pri arrival > throughput nesmie existovať ETA, got %v", a.ETA)
	}
	if gauge.Depth() != 50 {
		t.Fatalf("gauge hĺbky %d, want 50", gauge.Depth())
	}
	if bad := windowGaps(q.windows); len(bad) != 0 {
		t.Fatalf("okná príchodov sa nedlaždia presne: %v", bad)
	}
}

func TestSupervisorAlertTimingIs30MinSustain(t *testing.T) {
	const interval = 5 * time.Minute
	q := &scriptedQueue{snap: func(int) (QueueSnapshot, error) {
		return QueueSnapshot{Depth: 50, Arrivals: 20}, nil
	}}
	not := &recordingNotifier{}
	s, _ := newTestSupervisor(t, q, not, interval)

	for i := 0; i < 24; i++ {
		s.tick(context.Background())
		if len(not.alerts) == 0 {
			continue
		}
		elapsed := not.alerts[0].At.Sub(testT0)
		// F-209: až po 30 min súvislého preťaženia (skôr byť nesmie)
		if elapsed < CapacitySustainWindow {
			t.Fatalf("alert po %v od štartu — čakali sme >= 30 min preťaženia", elapsed)
		}
		// a zároveň zbytočne neskorý: pri tomto spike musí padnúť do 45 min
		if elapsed > 45*time.Minute {
			t.Fatalf("alert mešká (%v) — EWMA so sustain oknom má reagovať do 45 min", elapsed)
		}
		return
	}
	t.Fatal("spike nevyprodukoval žiadny alert")
}

func TestSupervisorStaysSilentBelowThroughput(t *testing.T) {
	// 1 príchod za 15 min = 4 príchody/h < throughput 6/h ⇒ nikdy preťaženie
	// (dimenzionálna kontrola F-209 B-5: alert je na ~7× bežnej záťaže)
	q := &scriptedQueue{snap: func(int) (QueueSnapshot, error) {
		return QueueSnapshot{Depth: 3, Arrivals: 1}, nil
	}}
	not := &recordingNotifier{}
	s, gauge := newTestSupervisor(t, q, not, 15*time.Minute)

	for i := 0; i < 12; i++ { // 3 h bežnej prevádzky
		s.tick(context.Background())
	}
	if len(not.alerts) != 0 {
		t.Fatalf("bežná prevádzka musí byť ticho, prišlo %d alertov", len(not.alerts))
	}
	if r := s.tracker.ArrivalRatePerHour(); r > 6.0 {
		t.Fatalf("EWMA %.3f presiahla throughput pri 4 príchodoch/h", r)
	}
	if gauge.Depth() != 3 {
		t.Fatalf("gauge %d, want 3", gauge.Depth())
	}
}

func TestSupervisorReAlertNeedsGrowthAndInterval(t *testing.T) {
	const interval = 5 * time.Minute
	depth := 50
	q := &scriptedQueue{snap: func(int) (QueueSnapshot, error) {
		return QueueSnapshot{Depth: depth, Arrivals: 20}, nil
	}}
	not := &recordingNotifier{}
	s, _ := newTestSupervisor(t, q, not, interval)

	// fáza 1: spike do prvého alertu (hĺbka drží na 50)
	firstAt := time.Time{}
	for i := 0; i < 24 && firstAt.IsZero(); i++ {
		s.tick(context.Background())
		if len(not.alerts) == 1 {
			firstAt = not.alerts[0].At
		}
	}
	if firstAt.IsZero() {
		t.Fatal("fáza 1: prvý alert neprišiel")
	}

	// fáza 2: +50 % hĺbka, ale len 10 min po prvom alertu — druhý mail
	// byť nesmie (F-209/E9: +30 % A ZÁROVEŇ >= 30 min, nie jedno z toho)
	depth = 75
	for i := 0; i < 2; i++ {
		s.tick(context.Background())
	}
	if len(not.alerts) != 1 {
		t.Fatalf("re-alert po 10 min s +50 %% hĺbkou musí byť zamietnutý, prišlo %d", len(not.alerts))
	}

	// fáza 3: odstup >= 30 min a hĺbka stále +50 % ⇒ druhý alert
	for i := 0; i < 8 && len(not.alerts) < 2; i++ {
		s.tick(context.Background())
	}
	if len(not.alerts) != 2 {
		t.Fatalf("po 30 min a +50 %% hĺbke musí prísť re-alert, prišlo %d", len(not.alerts))
	}
	second := not.alerts[1]
	if second.AlertNo != 2 || second.DepthAtPrev != 50 {
		t.Fatalf("re-alert payload: AlertNo=%d DepthAtPrev=%d", second.AlertNo, second.DepthAtPrev)
	}
	if second.At.Sub(firstAt) < CapacityReAlertInterval {
		t.Fatalf("re-alert v odstupu %v < 30 min", second.At.Sub(firstAt))
	}

	// fáza 4: hĺbka stagnuje (baseline 75) ⇒ žiadny tretí alert, ani
	// keby preťaženie trvalo ďalej 2 h — mail storm je presne to, čo E9 zakazuje
	for i := 0; i < 24; i++ {
		s.tick(context.Background())
	}
	if len(not.alerts) != 2 {
		t.Fatalf("stagnujúca hĺbka musí ostať pri 2 alertoch, prišlo %d", len(not.alerts))
	}
}

func TestSupervisorQueueErrorKeepsCursorNoArrivalLoss(t *testing.T) {
	// Chyba dopytu tik preskočí a KURZOR NEPOSÚVA: ďalší úspešný tik
	// pokryje aj zmeškané okno ⇒ príchody sa stratia nikdy
	// (AK requirement „žiadne zahadzovanie", tá istá filozofia ako watermark requirement).
	const interval = 5 * time.Minute
	q := &scriptedQueue{
		failAt: map[int]bool{2: true, 3: true},
		snap: func(int) (QueueSnapshot, error) {
			return QueueSnapshot{Depth: 10, Arrivals: 4}, nil
		},
	}
	not := &recordingNotifier{}
	s, _ := newTestSupervisor(t, q, not, interval)

	failed := 0
	for i := 0; i < 8; i++ {
		if _, _, ok := s.tick(context.Background()); !ok {
			failed++
		}
	}
	if failed != 2 {
		t.Fatalf("chceli sme 2 zlyhané tiky, máme %d", failed)
	}
	if len(q.calls) != 8 {
		t.Fatalf("počet volaní na store %d, want 8", len(q.calls))
	}
	if len(q.windows) != 6 {
		t.Fatalf("počet úspešných okien %d, want 6", len(q.windows))
	}
	if bad := windowGaps(q.windows); len(bad) != 0 {
		t.Fatalf("po zlyhaní musia úspešné okná nadväzovať bez medzery: %v", bad)
	}
	if p := s.tracker.PendingArrivals(); p != 0 {
		t.Fatalf("posledný tik nechal nezložené príchody: %d", p)
	}
	// 8 tickov stačí na prvé 30-min preťaženie; najviac jeden alert a
	// ani jeden nesmie byť následkom zlyhaných tickov (tie okno zopakujú)
	if len(not.alerts) > 1 {
		t.Fatalf("zlyhané tiky nesmú vyprodukovať duplicitné alerte: %d", len(not.alerts))
	}
}

func TestSupervisorFirstTickDoesNotCreditHistory(t *testing.T) {
	q := &scriptedQueue{snap: func(int) (QueueSnapshot, error) {
		return QueueSnapshot{Depth: 100, Arrivals: 999}, nil
	}}
	not := &recordingNotifier{}
	s, _ := newTestSupervisor(t, q, not, 5*time.Minute)

	s.tick(context.Background())
	c := q.calls[0]
	if !c.since.Equal(c.until) {
		t.Fatalf("prvý tik musí merať prázdne okno (since==until), got %v .. %v", c.since, c.until)
	}
	if c.oldest != CapacityTopOldest {
		t.Fatalf("top-N pre alert %d, want %d", c.oldest, CapacityTopOldest)
	}
	if len(not.alerts) != 0 {
		t.Fatal("prvý tik nesmie alertovať (EWMA bez okna nie je definovaná)")
	}
	if s.tracker.ArrivalRatePerHour() != 0 {
		t.Fatalf("cold-start EWMA %v != 0", s.tracker.ArrivalRatePerHour())
	}
}

func TestNewSupervisorRejectsBadWiring(t *testing.T) {
	ok := SupervisorDeps{
		Queue:                 &scriptedQueue{snap: func(int) (QueueSnapshot, error) { return QueueSnapshot{}, nil }},
		Concurrency:           constSlider(2),
		AvgInvestigationHours: DefaultAvgInvestigationHours,
		Logger:                quietLogger(),
	}
	if _, err := newSupervisor(ok, nil); err != nil {
		t.Fatalf("platná montáž vrátila chybu: %v", err)
	}

	noQueue := ok
	noQueue.Queue = nil
	if _, err := newSupervisor(noQueue, nil); err == nil {
		t.Fatal("chýbajúca fronta musí byť chyba")
	}
	noSlider := ok
	noSlider.Concurrency = nil
	if _, err := newSupervisor(noSlider, nil); err == nil {
		t.Fatal("chýbajúci slider musí byť chyba")
	}
	badAvg := ok
	badAvg.AvgInvestigationHours = 0
	if _, err := newSupervisor(badAvg, nil); !errors.Is(err, ErrInvalidAvgInvestigation) {
		t.Fatalf("avg dĺžka 0 musí byť ErrInvalidAvgInvestigation, got %v", err)
	}

	// RunCapacitySupervisor s neplatnou montážou sa MUSÍ vrátiť hneď:
	// worker, ktorý nikam nepozerá, nesmie naprázdno tikat (klamal by health).
	RunCapacitySupervisor(context.Background(), SupervisorDeps{})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
