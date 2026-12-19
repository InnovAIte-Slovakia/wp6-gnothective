package telemetry

// Shutdown kontrakt (CT-3, T2, §2.8).
//
// `Shutdown(ctx)` (telemetry.go:228-233) musí na KAŽDOM exit pointe vyprázdniť
// batcher a zavrieť providery, inak batcher zahodí nezapsané spany. Overovaný
// kontrakt:
//   1. flush na Shutdown s timeoutom (caller ctx deadline honorovaný) — spany sa
//      po Shutdown naozaj exportujú (BatchSpanProcessor = oneskorený export, takže
//      flush urobí až Shutdown, nie časovač ani End);
//   2. druhý Shutdown = no-op/idempotentný v EFEKTE: žiadny panic, stav nezmenený
//      (žiadny double-flush);
//   3. nil-ctx guard: Shutdown(nil) NIE je chyba — ctx sa substituuje za
//      context.Background() (posledná uncovered vetva, telemetry.go:216-219);
//   4. súbežný Shutdown je bezpečný (thread-safe, žiadny panic ani race);
//   5. izolácia: každý subtest stavia čerstvú telemetriu s WithoutGlobalRegistration
//      ⇒ žiadny globálny singleton, žiadne zdieľanie stavu medzi testami.
//
// KOREKCIA vs. stav S5 (dôležité): v S4 bol `Shutdown` = errors.Join(tp, mp)
// BEZ vlastného guardu, takže SDK `sdkmetric.MeterProvider` vracal na 2./súbežnom
// volaní `metric.ErrReaderShutdown` (sdk/metric@v1.46.0 config.go:63-71,
// `unifyShutdown` sync.Once sentinel) — test preto akceptoval "nil ALEBO
// already-shutdown signál". V S5 (AC: "druhý Shutdown = no-op/
// idempotentné") má produkčný `Shutdown` minimálny `sync.Once` guard
// (telemetry.go:228+): 2./súbežný call je no-op a vracia priamo nil. Prvý call
// zostáva čistý flush+uzavretie (nil). Test teraz overuje doslovné "druhý = nil"
// + nezmenený flush na prvom callu.
//
// Beží pod `-race` (AGENTS.md Testing) — súbežný Shutdown aj captureExporter sú
// mutex-guardené; batcher/handoff pracujú s kontextom.

import (
	"context"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// shutdownFlushTimeout — rezerva pre Shutdown(ctx) s timeoutom. Flush batchera je
// synchronný a rýchly, timeout len honoruje caller deadline (nie skutočné čakanie).
const shutdownFlushTimeout = 5 * time.Second

// TestShutdownContract — T2: flush-on-shutdown, idempotencia (efekt), nil-ctx
// guard, súbežná bezpečnosť a per-inštancia izolácia.
func TestShutdownContract(t *testing.T) {
	// --- 1) flush on shutdown s timeoutom -----------------------------------
	t.Run("flush on shutdown s timeoutom", func(t *testing.T) {
		cap := &captureExporter{}
		reader := sdkmetric.NewManualReader()
		// BatchSpanProcessor (nie SimpleSpanProcessor): spany čakajú v batchi až do
		// flush/Shutdown. To izoluje flush od End() — dôkaz, že export urobil až
		// Shutdown, nie okamžitý export po End.
		bp := sdktrace.NewBatchSpanProcessor(cap)
		tel, err := Init(t.Context(), testConfig(),
			WithSpanProcessor(bp),
			WithMetricReader(reader),
			WithoutGlobalRegistration(),
		)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = tel.Shutdown(context.Background()) }()

		// emit 3 spanov (End, ale v batchi ešte neexportnuté) + 1 metrika.
		const emitted = 3
		for i := 0; i < emitted; i++ {
			_, span := tel.Start(t.Context(), SpanInvestigationRun)
			span.End()
		}
		m, err := NewMetrics(tel.Meter())
		if err != nil {
			t.Fatalf("NewMetrics: %v", err)
		}
		m.InvestigationsTotal.Add(t.Context(), 1)

		// metrika emitnutá pred Shutdown: ManualReader ju ukáže pri Collect (po
		// Shutdown by reader už bol zastavený). Dôkaz, že meter pipeline bežala.
		if !hasMetric(flatten(t, collect(t, reader)), MetricInvestigationsTotal) {
			t.Errorf("metrika %s sa neemitla pred Shutdown (meter pipeline nefungovala)", MetricInvestigationsTotal)
		}

		// Shutdown s timeoutom (caller ctx deadline, ktorý Shutdown honoruje). Prvý
		// call = čistý shutdown ⇒ nil (flush batchera + uzavretie providerov).
		shutCtx, cancel := context.WithTimeout(t.Context(), shutdownFlushTimeout)
		defer cancel()
		if err := tel.Shutdown(shutCtx); err != nil {
			t.Fatalf("prvý Shutdown s timeoutom: %v", err)
		}

		// po Shutdown: captureExporter drží VŠETKY emitnuté spany ⇒ flush prebehol.
		// Assertujeme iba koncový stav (nie pred-flush count) ⇒ žiadna time-dependent flaky.
		if got := cap.count(); got != emitted {
			t.Fatalf("po Shutdown captureExporter má %d spanov, očakávam %d (flush na Shutdown neprebehol)", got, emitted)
		}
	})

	// --- 2) druhý Shutdown je no-op v efekte (idempotentný) -----------------
	t.Run("druhý Shutdown je no-op v efekte (idempotentný)", func(t *testing.T) {
		cap := &captureExporter{}
		tel, err := Init(t.Context(), testConfig(),
			WithSpanProcessor(sdktrace.NewBatchSpanProcessor(cap)),
			WithoutGlobalRegistration(),
		)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
		defer func() { _ = tel.Shutdown(context.Background()) }()

		_, span := tel.Start(t.Context(), SpanInvestigationRun)
		span.End()

		// prvý Shutdown: čistý shutdown ⇒ nil (flush + uzavretie).
		if err := tel.Shutdown(context.Background()); err != nil {
			t.Fatalf("prvý Shutdown: %v", err)
		}
		afterFirst := cap.count()

		// druhý Shutdown: po idempotent-guardu (S5, AC) doslovný no-op —
		// žiadny panic, stav nezmenený (žiadny double-flush) a nil chyba.
		secondErr := tel.Shutdown(context.Background())
		if secondErr != nil {
			t.Errorf("druhý Shutdown musí byť no-op s nil chybou (idempotent-guard, issue #94), got %v", secondErr)
		}
		if got := cap.count(); got != afterFirst {
			t.Errorf("druhý Shutdown zmenil stav exportéra: %d -> %d (musí byť no-op, žiadny double-flush)", afterFirst, got)
		}
	})

	// --- 3) nil-ctx guard ---------------------------------------------------
	t.Run("nil kontext guard (substitúcia Background)", func(t *testing.T) {
		cap := &captureExporter{}
		tel, err := Init(t.Context(), testConfig(),
			WithSpanProcessor(newSimpleProcessor(cap)),
			WithoutGlobalRegistration(),
		)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}

		// Súčasný dizajn (telemetry.go:216-221): nil ctx NIE je guard-chyba.
		// Shutdown ho substituuje za context.Background(), lebo SDK providery
		// vyžadujú platný ctx ( Shutdown(nil) by inak panicol na nil ctx). Toto je
		// NAVRHNUTÉ správanie, nie chyba: overujeme, že Shutdown(nil) = nil error
		// a žiadny panic (posledná doteraz netestovaná vetva guardu).
		if err := tel.Shutdown(nil); err != nil { //nolint:staticcheck // zámerné: pinuje nil-ctx guard Shutdownu (T2 degradation test)
			t.Fatalf("Shutdown(nil) musí substituovať Background a vrátiť nil error, got %v", err)
		}
	})

	// --- 4) súbežný Shutdown je bezpečný (race-safe) ------------------------
	t.Run("súbežný Shutdown je bezpečný", func(t *testing.T) {
		cap := &captureExporter{}
		tel, err := Init(t.Context(), testConfig(),
			WithSpanProcessor(newSimpleProcessor(cap)),
			WithoutGlobalRegistration(),
		)
		if err != nil {
			t.Fatalf("Init: %v", err)
		}

		_, span := tel.Start(t.Context(), SpanInvestigationRun)
		span.End()
		want := cap.count()

		// 2 gorutiny racing Shutdown na tom istom provideri. SDK TracerProvider/
		// MeterProvider.Shutdown sú thread-safe (sync.Once) ⇒ súbežný beh nesmie
		// panicnúť (test dobehne) ani vrátiť neočakávanú chybu (overené pod -race).
		const goroutines = 2
		errs := make([]error, goroutines)
		var wg sync.WaitGroup
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = tel.Shutdown(context.Background())
			}(i)
		}
		wg.Wait()

		// Súbežný Shutdown: sync.Once guard (S5) ⇒ všetky volania
		// no-op s nil chybou a práve jedno vykoná skutočný shutdown (flush raz).
		for i, err := range errs {
			if err != nil {
				t.Errorf("goroutine %d: súbežný Shutdown musí vrátiť nil (idempotent-guard, issue #94), got %v", i, err)
			}
		}
		// flush sa udeje práve raz (jedna z gorutín vyhrá sync.Once) ⇒ všetky spany
		// exportované, žiadna strata ani duplikácia.
		if got := cap.count(); got != want {
			t.Errorf("po súbežnom Shutdown count = %d, očakávam %d (flush práve raz)", got, want)
		}
	})

	// --- 5) izolácia: čerstvá telemetria bez globálnej registrácie ----------
	t.Run("izolácia inštancií bez globálnej registrácie", func(t *testing.T) {
		// Každý subtest si stavia ČERSTVÚ telemetriu (fresh Init) s
		// WithoutGlobalRegistration ⇒ žiadny globálny singleton, žiadne zdieľanie
		// stavu medzi testami (žiadny global-otel leakage; usage nemeníme).
		a, err := Init(t.Context(), testConfig(), WithoutGlobalRegistration())
		if err != nil {
			t.Fatalf("Init a: %v", err)
		}
		b, err := Init(t.Context(), testConfig(), WithoutGlobalRegistration())
		if err != nil {
			t.Fatalf("Init b: %v", err)
		}
		t.Cleanup(func() { _ = a.Shutdown(context.Background()) })
		t.Cleanup(func() { _ = b.Shutdown(context.Background()) })

		// Dve nezávislé inštancie majú VLASTNÉ providery (rôzne pointre) — dôkaz,
		// že Init nevracia zdieľaný globálny singleton.
		if a.TracerProvider() == b.TracerProvider() {
			t.Errorf("inštancie zdieľajú TracerProvider ⇒ globálny singleton (nie izolované per Init)")
		}
		if a.MeterProvider() == b.MeterProvider() {
			t.Errorf("inštancie zdieľajú MeterProvider ⇒ globálny singleton (nie izolované per Init)")
		}
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
