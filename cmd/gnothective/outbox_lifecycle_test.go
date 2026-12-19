// CT-1 — životný cyklus outbox drénovacieho workera (default build
// fake repository). outbox_adapters_test.go pokrýva adaptéry a DEP-01 badge;
// tento súbor pridáva chýbajúcu vrstvu — gorutinu samotnú:
//   - start → tick → graceful stop (wg Add/Done párovanie, inak by waitAll v
//     serve blokoval pred pool.Close()),
//   - výrobca gauge gnothective_outbox_depth sa musí napojiť skôr, ako worker
//     začne tikať (D5: gauge nikdy nečíta „0" namiesto skutočnej hĺbky),
//   - výpadok DB na tiku worker nezabije a ďalší tik to skúsi znova
//     (crash-nesmie), hĺbka gaugu ostáva na poslednej hodnote,
//   - injektovaný čas `now` sa skutočne dostane až do DrainOnce (determinizmus
//     plánu pokusov bez systémového času),
//   - nil transport (M4a, D3): riadky sa neoznačia ako doručené ani ako pokus.
package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// lifeOutboxRepo — store.OutboxRepository s počítadlami a voliteľnou chybou
// (simulácia výpadku DB). Rieši len to, čo tik skutočne volá; iné metódy
// dedia z nil-interface, takže nečakané volanie padne hlasno.
type lifeOutboxRepo struct {
	store.OutboxRepository

	mu         sync.Mutex
	dueCalls   int
	depthCalls int
	attempts   int
	delivered  int
	dueErr     error
	depthErr   error
	rows       []store.NotificationOutbox
}

func (f *lifeOutboxRepo) DueOutbox(_ context.Context, now time.Time, limit int32) ([]store.NotificationOutbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueCalls++
	if f.dueErr != nil {
		return nil, f.dueErr
	}
	out := make([]store.NotificationOutbox, 0, len(f.rows))
	for _, r := range f.rows {
		if r.State == "pending" && !r.NextAttemptAt.After(now) && int32(len(out)) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *lifeOutboxRepo) ClaimOutbox(ctx context.Context, now time.Time, _ time.Duration, limit int32) ([]store.NotificationOutbox, error) {
	// Adaptér teraz claimuje namiesto DueOutbox; delegáciou na
	// vlastnú DueOutbox logiku ostávajú počítadlá (dueCalls) aj dueErr správanie
	// platné — životnostný test drží worker slučku, nie claim semantiku, takže
	// nil-embed panic je jediný dôvod tejto metódy navyše.
	return f.DueOutbox(ctx, now, limit)
}

func (f *lifeOutboxRepo) RecordOutboxAttempt(_ context.Context, _ pgtype.UUID, _ int32, _, _ time.Time, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	return nil
}

func (f *lifeOutboxRepo) MarkOutboxDelivered(_ context.Context, _ pgtype.UUID, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered++
	return nil
}

func (f *lifeOutboxRepo) OutboxDepth(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.depthCalls++
	if f.depthErr != nil {
		return 0, f.depthErr
	}
	return 7, nil
}

func (f *lifeOutboxRepo) counts() (due, depth, attempts, delivered int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dueCalls, f.depthCalls, f.attempts, f.delivered
}

func (f *lifeOutboxRepo) setDueErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueErr = err
}

// lifeNow — deterministické hodiny životnostných testov (injekcia do wiringu).
func lifeNow() time.Time { return time.Date(2026, 9, 14, 7, 30, 0, 0, time.UTC) }

// lifeDelivery — notify.DeliverySeam v pamäti (doručenie successes, voliteľne
// zlyhá). S ním DrainOnce SKUTOČNE číta frontu — bez neho je to no-op pred
// čítaním (D3), čo má vlastný test nižšie.
type lifeDelivery struct {
	mu    sync.Mutex
	sent  []notify.OutboxMessage
	fails int
}

func (d *lifeDelivery) Deliver(_ context.Context, msg notify.OutboxMessage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fails > 0 {
		d.fails--
		return errors.New("smtp: doručenie zlyhalo")
	}
	d.sent = append(d.sent, msg)
	return nil
}

// lifeWiring — wiring s krátkym poll intervalom, aby tik stihol nabehnúť.
func lifeWiring(ctx context.Context, wg *sync.WaitGroup, repo store.OutboxRepository,
	depth *outboxDepthProvider, transport notify.DeliverySeam) outboxDrainWiring {
	return outboxDrainWiring{
		ctx: ctx, wg: wg, repos: store.Repos{Outbox: repo}, depth: depth,
		appCfg:    config.Config{NotifyOutboxPoll: 10 * time.Millisecond, NotifyOutboxBatchLimit: 5},
		transport: transport,
		now:       lifeNow,
		logger:    invLogger{log: nilLoggerSlog()},
	}
}

// TestOutboxWorkerStartTickGracefulStop — plný cyklus: worker natiká, doručí
// pending riadok a po zrušení ctx sa odpočíta a ďalšie tiky už neprídu (inak
// by pool.Close() v serve zavrel pool pod aktívnym dopytom).
func TestOutboxWorkerStartTickGracefulStop(t *testing.T) {
	t.Parallel()
	repo := &lifeOutboxRepo{rows: []store.NotificationOutbox{{
		ID: store.NewID(), Tier: notify.Tier1, Priority: notify.OutboxPriority(notify.Tier1),
		State: "pending", NextAttemptAt: lifeNow().Add(-time.Minute),
		Subject: "predmet", Body: "telo", Recipients: []string{"owner@x"},
	}}}
	disp := &lifeDelivery{}
	depth := &outboxDepthProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	startOutboxDrainWorker(lifeWiring(ctx, &wg, repo, depth, disp))
	// Čakáme na SKUTOČNÚ invarianciu doručenia (due>0 && delivered>0), nie na
	// `disp.sentCount()>0`: transportové `Send` (sentCount) beží v notify.DrainOnce
	// pred `MarkOutboxDelivered` (delivered), takže wait na sentCount by za
	// záťaže čítal delivered=0 (pretek s stampom, CI flakiness pipeline #2340).
	// delivered>0 už garantuje, že celý cyklus due→dispatch→stamp prebehol.
	if !eventuallyTrue(5*time.Second, func() bool {
		due, _, _, delivered := repo.counts()
		return due > 0 && delivered > 0
	}) {
		t.Fatal("worker nedoručil pending riadok (tik nenabehol)")
	}
	due, _, _, delivered := repo.counts()
	if due == 0 || delivered == 0 {
		t.Errorf("úspešné doručenie musí stampnúť MarkOutboxDelivered: due=%d delivered=%d", due, delivered)
	}

	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("worker sa musí odpočítať po zrušení ctx")
	}
	dueAtStop, _, _, _ := repo.counts()
	time.Sleep(50 * time.Millisecond)
	dueAfter, _, _, _ := repo.counts()
	if dueAfter != dueAtStop {
		t.Errorf("po ctx cancel už nesmie tiknúť: %d → %d", dueAtStop, dueAfter)
	}
}

// TestOutboxWorkerSetsDepthProducerBeforeFirstTick — D5: producent hĺbky sa
// napojí ešte pred `go w.run()`, takže prvý scrape vidí hĺbku z DB (nie 0).
// Tvrdzenie je synchroné — bez čakania, lebo setProducer beží pred gorutinou.
func TestOutboxWorkerSetsDepthProducerBeforeFirstTick(t *testing.T) {
	t.Parallel()
	repo := &lifeOutboxRepo{}
	depth := &outboxDepthProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	startOutboxDrainWorker(lifeWiring(ctx, &wg, repo, depth, nil))
	if got := depth.sample(t.Context()); got != 7 {
		t.Fatalf("hĺbka gaugu = %v, chcem 7 (producent MUSÍ byť napojený pred tikom)", got)
	}
}

// TestOutboxWorkerSurvivesDBDownAndRetries — výpadok DB na tiku: worker nesmie
// spadnúť, ďalší tik to skúsi znova a hĺbka gaugu ostane na poslednej hodnote
// (nikdy tichá nula, D5).
func TestOutboxWorkerSurvivesDBDownAndRetries(t *testing.T) {
	t.Parallel()
	repo := &lifeOutboxRepo{}
	depth := &outboxDepthProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	startOutboxDrainWorker(lifeWiring(ctx, &wg, repo, depth, &lifeDelivery{}))
	if !eventuallyTrue(5*time.Second, func() bool {
		due, _, _, _ := repo.counts()
		return due > 0
	}) {
		t.Fatal("worker nenatiekal pred vložením chyby")
	}
	if got := depth.sample(t.Context()); got != 7 {
		t.Fatalf("hĺbka = %v, chcem 7", got)
	}

	boom := errors.New("connection refused")
	repo.setDueErr(boom)
	dueBefore, _, _, _ := repo.counts()
	if !eventuallyTrue(5*time.Second, func() bool {
		due, _, _, _ := repo.counts()
		return due >= dueBefore+2
	}) {
		t.Fatalf("worker prežil výpadok a skúša znova (DueOutbox stagnuje na %d)", dueBefore)
	}

	// Výpadok čítania hĺbky: gauge drží poslednú hodnotu, nespadne na nulu.
	repo.mu.Lock()
	repo.depthErr = boom
	repo.mu.Unlock()
	if got := depth.sample(t.Context()); got != 7 {
		t.Errorf("pri výpadku čítania = posledná hodnota 7, dostali sme %v", got)
	}
	repo.mu.Lock()
	repo.depthErr = nil
	repo.mu.Unlock()

	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("po zrušení ctx sa musí worker odpočítať")
	}
}

// TestOutboxWorkerNilTransportCountsFailedAttempt — D1 (review finding)
// mení M4a kontrakt: transport nil UŽ NIE JE no-op pred čítaním fronty, ale
// ZLYHANÝ pokus (ErrOutboxNoTransport). Worker preto frontu číta, zapíše
// pokus a riadok ostáva pending — až po strope pokusov prejde do
// dead-letteru (to pinuje reťazcový test nižšie). Dôvod zmeny: pôvodný no-op
// nechal 7/7 záznamov navždy pending, čo je presne defect z issue.
func TestOutboxWorkerNilTransportCountsFailedAttempt(t *testing.T) {
	t.Parallel()
	repo := &lifeOutboxRepo{rows: []store.NotificationOutbox{{
		ID: store.NewID(), Tier: notify.Tier1, Priority: notify.OutboxPriority(notify.Tier1),
		State: "pending", NextAttemptAt: lifeNow().Add(-time.Minute), Subject: "s", Body: "b",
	}}}
	depth := &outboxDepthProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	startOutboxDrainWorker(lifeWiring(ctx, &wg, repo, depth, nil))
	if !eventuallyTrue(5*time.Second, func() bool {
		_, depthCalls, _, _ := repo.counts()
		return depthCalls >= 2
	}) {
		t.Fatal("worker s nil transportom MUSÍ tikať (osviežovať hĺbku)")
	}
	due, _, attempts, delivered := repo.counts()
	if due == 0 || attempts == 0 {
		t.Errorf("nil transport = zlyhaný pokus, nie no-op: due=%d pokusov=%d", due, attempts)
	}
	if delivered != 0 {
		t.Errorf("doručených = %d, chcem 0 (nil transport nemôže doručiť)", delivered)
	}
	if got := depth.sample(t.Context()); got != 7 {
		t.Errorf("hĺbka gaugu = %v, chcem 7 (pending riadok je stále viditeľný)", got)
	}
}

// TestOutboxWorkerUsesInjectedClock — injektovaný čas sa musí preniesť až do
// DrainOnce (inaq by plán pokusov závisel od systémového času a testy by
// neboli deterministické). ClaimOutbox dostane presne hodnotu wiringu.
func TestOutboxWorkerUsesInjectedClock(t *testing.T) {
	t.Parallel()
	repo := &lifeClockRepo{}
	depth := &outboxDepthProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	// Doprava musí byť neprázdna — od D1 je nil transport
	// ZLYHANÝ pokus (DrainOnce frontu číta aj tak), ale doručenie potrebuje
	// seam, aby riadok skončil delivered a test nemiešal obe vetvy.
	startOutboxDrainWorker(lifeWiring(ctx, &wg, repo, depth, &lifeDelivery{}))
	if !eventuallyTrue(5*time.Second, func() bool { return repo.gotLen() > 0 }) {
		t.Fatal("worker nenatiekal")
	}
	for _, got := range repo.gotAll() {
		if !got.Equal(lifeNow()) {
			t.Fatalf("ClaimOutbox dostal čas %v, chcem injektovaný %v", got, lifeNow())
		}
	}
}

// TestOutboxNowOrNowFallsBackToSystemClock — nil `now` = time.Now (žiadna
// nulová kotva, ktorá by zmrazila plán pokusov na epoce).
func TestOutboxNowOrNowFallsBackToSystemClock(t *testing.T) {
	t.Parallel()
	before := time.Now()
	got := outboxDrainWiring{}.nowOrNow()
	if got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Errorf("nowOrNow bez injekcie = %v, chcem ~time.Now", got)
	}
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := (outboxDrainWiring{now: fixedNow(fixed)}).nowOrNow(); !got.Equal(fixed) {
		t.Errorf("s injekciou = %v, chcem %v", got, fixed)
	}
}

// lifeClockRepo — outbox repository, ktorý si pamätá čas odovzdaný do ClaimOutbox.
type lifeClockRepo struct {
	store.OutboxRepository

	mu    sync.Mutex
	times []time.Time
}

func (f *lifeClockRepo) DueOutbox(_ context.Context, now time.Time, _ int32) ([]store.NotificationOutbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.times = append(f.times, now)
	return nil, nil
}

func (f *lifeClockRepo) ClaimOutbox(_ context.Context, now time.Time, _ time.Duration, _ int32) ([]store.NotificationOutbox, error) {
	// Record čas rovnako ako DueOutbox: adaptér teraz claimuje
	// takže injektovaný čas sa overuje z claim volania, nie z DueOutbox.
	f.mu.Lock()
	defer f.mu.Unlock()
	f.times = append(f.times, now)
	return nil, nil
}

func (f *lifeClockRepo) OutboxDepth(context.Context) (int, error) { return 0, nil }

func (f *lifeClockRepo) gotLen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.times)
}

func (f *lifeClockRepo) gotAll() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.times...)
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: lifeOutboxRepo/lifeClockRepo ClaimOutbox overrides — delegácia na DueOutbox logiku, aby životnostné testy nepanikovali na nil-embed; injektovaný-clock asert presunutý z DueOutbox na ClaimOutbox)

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
