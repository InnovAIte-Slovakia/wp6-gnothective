package deps

// Testy ping loopu (requirement): per-dependency periody, okamžitý
// prvý pokus, okamžité ukončenie po zrušení kontextu, aplikácia probe
// timeoutu. Časy sú SUROVÉ Duration (pitfall note); deadlines sú generous
// (2 s), aby synchronizačné čakanie neprepadlo pod -race schedulerom.
// Intervalový test je deterministický (#169): tiky riadi injektovaný zdroj
// a porovnávajú sa PRESNÉ počty — žiadny wall-clock pomer.

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// waitUntil — čakanie na podmienku s časovým stropom (žiadny sleep-and-pray).
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("waitUntil (%v): %s", timeout, msg)
}

// runInBackground — Run v gorutine; vráti kanál dokončenia + stop.
func runInBackground(t *testing.T, reg *Registry) (done <-chan struct{}, stop context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		Run(ctx, reg, testLogger())
	}()
	return ch, cancel
}

// Prvý pokus MUSÍ prísť hneď (precedent RunOrbitSync): štart bez stavu by
// nechal healthz/GUI v hmle celé prvé intervaly.
func TestRunFirstPingImmediate(t *testing.T) {
	p := &fakePinger{}
	reg, err := NewRegistry([]Unit{unit("loki", TypeLoki, "http://loki.local:3100", time.Hour, CriticalityHigh, p)})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	done, stop := runInBackground(t, reg)
	defer stop()

	waitUntil(t, 2*time.Second, func() bool { return p.calls.Load() >= 1 },
		"prvý pokus neprišiel hneď (interval je 1 h — čakanie na tik by bol deadlock testu)")
	waitUntil(t, 2*time.Second, func() bool {
		st := reg.Snapshot()
		return len(st) == 1 && st[0].State == StateOK
	}, "po úspešnom prvom pokusu musí byť stav ok")

	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil po zrušení kontextu")
	}
}

// Per-dependency periody: deterministický dôkaz nezávislosti intervalov
// (#169): tiky riadi injektovaný zdroj a tvrdenia sú PRESNÉ počty pingov —
// spoločný ticker by dal obom jednotkám rovnaké d; žiadny wall-clock pomer
// (margin relaxácia zamietnutá, §14.7 GAP-6).
func TestRunPerDependencyIntervals(t *testing.T) {
	fast, slow := &fakePinger{}, &fakePinger{}
	reg, err := NewRegistry([]Unit{
		unit("loki", TypeLoki, "http://l:1", 10*time.Millisecond, CriticalityHigh, fast),
		unit("keycloak", TypeKeycloak, "http://k:1/realms/ashlin", 100*time.Millisecond, CriticalityHigh, slow),
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	// Poradie montáže = poradie vstupu (konštruktor appenduje platné unity
	// v poradí); guard, aby indexy nižšie nemohli potichu klamať.
	if reg.units[0].spec.Name != "loki" || reg.units[1].spec.Name != "keycloak" {
		t.Fatalf("poradie montáže: %s, %s — očakávam loki, keycloak",
			reg.units[0].spec.Name, reg.units[1].spec.Name)
	}

	// Fake tick zdroje: tickSource{C: kanál} — tiky riadi test, nie wall-clock.
	// Nominál: fast 10 ms, slow 100 ms (pomer 10:1, zmenšený tvar F-801).
	// Meraný: presné počty pingov pri asymetrickom riadení tikov —
	// deterministické, nezávislé od scheduleru (-race + -coverprofile OK).
	fastC, slowC := make(chan time.Time, 16), make(chan time.Time, 16)
	var fastReq, slowReq atomic.Int64
	ready := make(chan string, 2)
	reg.units[0].tick = func(d time.Duration) tickSource {
		fastReq.Store(int64(d / time.Millisecond))
		ready <- "fast"
		return tickSource{C: fastC}
	}
	reg.units[1].tick = func(d time.Duration) tickSource {
		slowReq.Store(int64(d / time.Millisecond))
		ready <- "slow"
		return tickSource{C: slowC}
	}

	done, stop := runInBackground(t, reg)
	defer stop()

	// Obe slučky bežia: factory beží v gorutine slučky (po prvom pingu),
	// ready kanál dáva happens-before hranu pre čítanie fastReq/slowReq.
	<-ready
	<-ready

	// Konfiguračná nezávislosť: každý unit dostal VLASTNÚ periódu (exaktne,
	// nie wall-clock svedok). Spoločný ticker by tu dal rovnaké d.
	if got := fastReq.Load(); got != 10 {
		t.Errorf("fast interval: chcem 10 ms, dostal %d ms", got)
	}
	if got := slowReq.Load(); got != 100 {
		t.Errorf("slow interval: chcem 100 ms, dostal %d ms", got)
	}

	// Dispečerská nezávislosť: 1:1 tick→ping, asymetricky riadené.
	// Prvý ping bežal pred registráciou tikera (run.go precedent S2/S3),
	// takže 9 fast tikov + 1 slow tik → fast=10, slow=2 — presne.
	for i := 0; i < 9; i++ {
		fastC <- time.Time{}
	}
	slowC <- time.Time{}
	waitUntil(t, 2*time.Second, func() bool {
		return fast.calls.Load() == 10 && slow.calls.Load() == 2
	}, "presné počty pingov po asymetrických tikoch")

	// Obrátená asymetria: pomalá dostane 8 tikov, rýchla žiadny —
	// rýchla NESMIE tiknúť (žiadny skrytý zdieľaný zdroj).
	for i := 0; i < 8; i++ {
		slowC <- time.Time{}
	}
	waitUntil(t, 2*time.Second, func() bool {
		return slow.calls.Load() == 10 && fast.calls.Load() == 10
	}, "obrátená asymetria: fast nesmie tiknúť")

	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil po zrušení kontextu")
	}
}

// Shutdown: interval 1 h + zrušenie kontextu → Run sa MUSÍ vrátiť hneď
// (graceful shutdown 10 s, K8s grace 30 s — worker, čo čaká na tik,
// blokuje exitovú vetvu main a tým aj pool.Close).
func TestRunStopsPromptlyOnCancel(t *testing.T) {
	p := &fakePinger{}
	reg, err := NewRegistry([]Unit{
		unit("db", TypeDB, "", time.Hour, CriticalityFatal, p),
		unit("llm", TypeLLM, "http://llm:1", time.Hour, CriticalityHigh, &fakePinger{}),
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	done, stop := runInBackground(t, reg)

	waitUntil(t, 2*time.Second, func() bool { return p.calls.Load() >= 1 }, "prvý pokus chýba")
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run čaká na ticker namiesto ctx.Done (shutdown by viazlo)")
	}
}

// Plný cyklus degradácie a zotavenia cez loop (nie priamo na record):
// zlyhanie → degraded → down (readiness padá), obnova → ok (readiness
// stúpa). Toto je stav, ktorý spotrebuje healthz/GUI/metrica.
func TestRunFailureAndRecoveryCycle(t *testing.T) {
	p := &fakePinger{}
	reg, err := NewRegistry([]Unit{unit("db", TypeDB, "", 10*time.Millisecond, CriticalityFatal, p)})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	done, stop := runInBackground(t, reg)
	defer stop()

	p.setFail(true)
	waitUntil(t, 3*time.Second, func() bool {
		st := reg.Snapshot()
		return len(st) == 1 && st[0].State == StateDown && st[0].FailStreak >= ConsecutiveFailuresForDown
	}, "2 zlyhania musia potvrdit down")
	if reg.Ready() {
		t.Error("fatal down musí zlyhať readiness (F-803: readiness padá len pri DB down)")
	}
	if got := reg.Snapshot()[0].Failures; got < ConsecutiveFailuresForDown {
		t.Errorf("Failures = %d, očakávam aspoň %d", got, ConsecutiveFailuresForDown)
	}

	p.setFail(false)
	waitUntil(t, 3*time.Second, func() bool {
		st := reg.Snapshot()
		return len(st) == 1 && st[0].State == StateOK && st[0].FailStreak == 0
	}, "zotavenie musí byť okamžité")
	if !reg.Ready() {
		t.Error("po obnove musí byť readiness true")
	}

	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil po zrušení kontextu")
	}
}

// Každý pokus dostane deadline kontext (ProbeTimeout, §2.10 pravidlo 2) —
// ping bez stropu by visel do shutdown a klamal by o degradácii.
func TestRunAppliesProbeDeadline(t *testing.T) {
	var mu sync.Mutex
	var seen []time.Duration
	hook := func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		dl, ok := ctx.Deadline()
		if !ok {
			seen = append(seen, -1)
		} else {
			seen = append(seen, time.Until(dl))
		}
		return nil
	}
	p := &fakePinger{hook: hook}
	reg, err := NewRegistry([]Unit{unit("loki", TypeLoki, "http://l:1", 10*time.Millisecond, CriticalityHigh, p)})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	done, stop := runInBackground(t, reg)
	defer stop()

	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) >= 2
	}, "pokusy bez deadline záznamu")

	mu.Lock()
	defer mu.Unlock()
	for i, d := range seen {
		switch {
		case d < 0:
			t.Errorf("pokus %d bez deadline kontextu", i)
		case d > ProbeTimeout:
			t.Errorf("pokus %d: deadline %v > ProbeTimeout %v", i, d, ProbeTimeout)
		}
	}

	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil po zrušení kontextu")
	}
}

// nil registry = wiring chyba, nie panic: Run musí odísť hneď a
// zalogovať ERROR (monitor bez závislostí by klamal health).
func TestRunNilRegistryReturns(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(context.Background(), nil, testLogger())
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run s nil registry nevrátil okamžite")
	}
}

// Nil logger je platný (default), Run nesmie paniknúť.
func TestRunNilLoggerDefaults(t *testing.T) {
	p := &fakePinger{}
	reg, err := NewRegistry([]Unit{unit("loki", TypeLoki, "http://l:1", time.Hour, CriticalityHigh, p)})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, reg, nil) // logger nil → slog.Default
	}()
	waitUntil(t, 2*time.Second, func() bool { return p.calls.Load() >= 1 }, "prvý pokus s implicitným loggerom")
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run sa neukončil")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
