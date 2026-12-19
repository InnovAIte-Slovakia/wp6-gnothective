// Funnel fast-path — requirement S4: okamžitý Tier-1 emit pri zrode
// klastra (emit-at-birth) + TTFA histogram metrika.
//
// Dôkazová úloha:
//   - emit-at-birth ide cez ŠTANDARDNÚ cestu tierInputFor → Gate →
//     applyTierDecision → markTierSent + insertOutbox (nie bypass);
//   - Gate rešpektuje 1h cooldown (druhý emit <1h = suppressed, mail nejde);
//   - fast-path flag OFF → žiadny emit-at-birth (double-gate, podmienené
//     matchom aj flagom);
//   - TTFA metrika (gnothective_fastpath_ttfa_seconds) sa pozoruje pri Tier-1
//     emite v rozsahu sekúnd (bornAt → outbox insert).
package main

import (
	"context"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// fastPathEmitWiring — montáž emit-at-birth nad fake komponentmi (tier state +
// outbox + knownPattern seam z fastPath registra). fastPath = GNOT_NOTIFY-
// FASTPATH_TIER1 flag; now = injektovaný čas pre deterministický cooldown.
func fastPathEmitWiring(repo *fakeTierStateRepo, ob notify.OutboxInserter, reg *fastPathRegistry, fastPath bool, now time.Time) notifyTierWiring {
	return notifyTierWiring{
		state: tierStateAdapter{repo: repo},
		// knownPattern číta ten istý fastPath registrátor ako produkcia
		// (buildInvestigateRunner → fn.fastPath.isKnown): známá kopa = true.
		knownPattern: func(_ context.Context, clusterID string) bool { return reg.isKnown(clusterID) },
		// median = skutočný medián severity kopy z členského seamu (produkcia:
		// systemSeverityMedian). Pri emite sa stáva baseline eskalácie (freshState),
		// preto ho test nesmie nechať prázdny (inak by mark inferoval Tier2 a
		// ďalší emit by falošne eskaloval — bypass cooldownu, requirement L-6).
		median:   func(context.Context, string) (string, error) { return "high", nil },
		fastPath: fastPath,
		outbox:   ob,
		now:      fixedNow(now),
	}
}

// TestEmitAtBirthFastPathCreatesOutbox — jadro S4 Časť A: čerstvo vzniknutá
// known-critical kopa (registry mark + flag ON) → emitNotifyAtBirth prejde
// celou štandardnou cestou: Gate = Tier1 emitted → applyTierDecision zapíše
// stav (markTierSent) + zaradí správu do outboxu (insertOutbox).
func TestEmitAtBirthFastPathCreatesOutbox(t *testing.T) {
	reg := newFastPathRegistry()
	reg.mark("c1") // zrod kopy pri fast-path matchi (bornAt)
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}
	w := fastPathEmitWiring(repo, ob, reg, true, time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC))

	d := emitNotifyAtBirth(context.Background(), w, "c1", invLogger{log: nilLoggerSlog()})

	if d.Tier != notify.Tier1 || d.Result != notify.ResultEmitted {
		t.Fatalf("fast-path emit-at-birth = tier1 emitted, got %+v", d)
	}
	if ob.calls != 1 {
		t.Fatalf("emit: outbox InsertOutbox = %d, očakávam 1 (štandardná cesta)", ob.calls)
	}
	if ob.last.ClusterID != "c1" {
		t.Fatalf("outbox cluster = %q, očakávam c1", ob.last.ClusterID)
	}
	// markTierSent zapísal ČERSTVÝ stav kopy (cooldown kotva = Now).
	got := repo.rows["c1"]
	if got.Tier != notify.Tier1 || got.LastSentAt.IsZero() {
		t.Fatalf("emit nezapísal tier stav kopy: %+v", got)
	}
}

// TestEmitAtBirthCooldownSuppressesSecond — Gate rešpektuje 1h cooldown (requirement
// L-6, žiadny bypass): prvý emit (10:00, žiadna história) = emitted + outbox;
// druhý emit tej istej kopy o 30 min (< 1h, žiadna eskalácia) = suppressed-
// _cooldown, mail NEjde (issue scope 3: recidíva <12h ide cez cooldown pravidlá).
func TestEmitAtBirthCooldownSuppressesSecond(t *testing.T) {
	reg := newFastPathRegistry()
	reg.mark("c1")
	base := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}

	// prvý emit: žiadna história → Tier1 emitted
	d1 := emitNotifyAtBirth(context.Background(),
		fastPathEmitWiring(repo, ob, reg, true, base), "c1", invLogger{log: nilLoggerSlog()})
	if d1.Result != notify.ResultEmitted || d1.Tier != notify.Tier1 {
		t.Fatalf("prvý emit = tier1 emitted, got %+v", d1)
	}
	if ob.calls != 1 {
		t.Fatalf("prvý emit: outbox = %d, očakávam 1", ob.calls)
	}

	// druhý emit o 30 min neskôr (< 1h cooldown, median bez eskalácie)
	d2 := emitNotifyAtBirth(context.Background(),
		fastPathEmitWiring(repo, ob, reg, true, base.Add(30*time.Minute)), "c1", invLogger{log: nilLoggerSlog()})
	if d2.Result != notify.ResultSuppressedCooldown {
		t.Fatalf("druhý emit <1h = suppressed_cooldown, got %+v", d2)
	}
	if ob.calls != 1 {
		t.Fatalf("cooldown potlačil druhý emit: outbox = %d, očakávam stále 1 (mail nešiel)", ob.calls)
	}
}

// TestEmitAtBirthFastPathOffNoEmit — double-gate (Časť A regresia + AK-502-1):
// aj keď registry nesie known-critical mark, flag OFF (FastPathEnabled=false)
// → Gate nedá Tier1 → žiadny outbox (byte-identické so S3, emit-at-birth sa
// nespustí).
func TestEmitAtBirthFastPathOffNoEmit(t *testing.T) {
	reg := newFastPathRegistry()
	reg.mark("c1")
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}
	w := fastPathEmitWiring(repo, ob, reg, false /* flag OFF */, time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC))

	d := emitNotifyAtBirth(context.Background(), w, "c1", invLogger{log: nilLoggerSlog()})

	if d.Tier == notify.Tier1 {
		t.Fatalf("flag OFF nesmie dať tier1 ani pri known-critical matchi, got %+v", d)
	}
	if ob.calls != 0 {
		t.Fatalf("flag OFF: outbox = %d, očakávam 0 (žiadny emit-at-birth)", ob.calls)
	}
}

// TestEmitAtBirthNoMatchNoEmit — žiadny known-critical match (prázdny
// registrátor) → KnownCriticalPattern=false → Gate nedá Tier1 → žiadny outbox.
// Overuje, že emit-at-birth je viazaný na match, nie len na spustenie cesty.
func TestEmitAtBirthNoMatchNoEmit(t *testing.T) {
	reg := newFastPathRegistry() // prázdny = žiadny match
	repo := newFakeTierStateRepo()
	ob := &ct10Outbox{}
	w := fastPathEmitWiring(repo, ob, reg, true, time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC))

	d := emitNotifyAtBirth(context.Background(), w, "c1", invLogger{log: nilLoggerSlog()})

	if d.Tier == notify.Tier1 {
		t.Fatalf("bez known-critical matchu nesmie byť tier1, got %+v", d)
	}
	if ob.calls != 0 {
		t.Fatalf("bez matchu: outbox = %d, očakávam 0", ob.calls)
	}
}

// TestRecordFastPathTTFAOnTier1Emit — Časť B: TTFA metrika sa pozoruje pri
// Tier-1 emite (outbox insert) a je v rozsahu SEKÚND (nie minút, AC1). bornAt
// = zrod kopy vo fastPath registri; TTFA = emit − bornAt.
func TestRecordFastPathTTFAOnTier1Emit(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t207-s4-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	reg := newFastPathRegistry()
	reg.mark("c1") // bornAt = teraz; emit za okamih → TTFA ~0 s (sekundy, nie minúty)

	decision := notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted}
	recordFastPathTTFA(t.Context(), m, reg, "c1", decision)

	sum := fastPathTTFASeconds(t, reader)
	if sum < 0 || sum >= 120 {
		t.Fatalf("TTFA = %v s mimo rozsah sekúnd (bornAt→emit, AC1)", sum)
	}
}

// TestRecordFastPathTTFAOnlyOnTier1Emit — TTFA sa meria LEN pri skutočnom
// Tier-1 emite: Tier-2 emit, potlačené rozhodnutie, chýbajúci bornAt a nil
// metrika žiadny záznam nevyrobia (nikdy fake hodnota, crash-nesmie).
func TestRecordFastPathTTFAOnlyOnTier1Emit(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t207-s4-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	reg := newFastPathRegistry()
	reg.mark("c1")

	// Tier-2 emit (nie Tier-1) → žiadny TTFA záznam
	recordFastPathTTFA(t.Context(), m, reg, "c1",
		notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultEmitted})
	if fastPathTTFASeconds(t, reader) != 0 {
		t.Fatal("Tier-2 emit nesmie zaznamenať fast-path TTFA")
	}

	// cluster bez bornAt (nie je v registri) → žiadny záznam, žiadny pád
	recordFastPathTTFA(t.Context(), m, reg, "c-unknown",
		notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted})
	if fastPathTTFASeconds(t, reader) != 0 {
		t.Fatal("chýbajúci bornAt nesmie zaznamenať TTFA")
	}

	// nil metrika → no-op (crash-nesmie)
	recordFastPathTTFA(t.Context(), nil, reg, "c1",
		notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted})
}

// fastPathTTFASeconds — suma zaznamenaná do histogramu gnothective_fastpath-
// _ttfa_seconds (0 ak metrika v exporte nie je). Pomocník pre asserty vyššie.
func fastPathTTFASeconds(t *testing.T, reader *sdkmetric.ManualReader) float64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != telemetry.MetricFastPathTTFASeconds {
				continue
			}
			h, ok := met.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("fastpath_ttfa dátový typ %T, očakávam histogram", met.Data)
			}
			if len(h.DataPoints) == 0 {
				return 0
			}
			return h.DataPoints[0].Sum
		}
	}
	return 0
}

// recordingEmit — countovací emit seam (mutex = race-safe pre race detector).
type recordingEmit struct {
	mu    sync.Mutex
	calls int
}

func (r *recordingEmit) fn() func(context.Context, string) {
	return func(_ context.Context, _ string) {
		r.mu.Lock()
		r.calls++
		r.mu.Unlock()
	}
}

func (r *recordingEmit) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// -- funnel-level wiring: fastPathLookup → notifyEmitAtBirth (async) ---------

// TestFastPathLookupEmitsAtBirth — montážny koreň S4: fast-path match v
// fastPathLookup spustí async emit-at-birth (injektovaný seam notifyEmitAtBirth)
// pre daný klaster, neblokujúco (go func).
func TestFastPathLookupEmitsAtBirth(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true, humanPattern("fp-known", 0.99))
	rows, group := fastPathRows()
	cid := store.NewID()

	called := make(chan string, 1)
	env.funnel.notifyEmitAtBirth = func(_ context.Context, clusterID string) {
		called <- clusterID
	}

	env.funnel.fastPathLookup(ctx, rows, group, cid)

	select {
	case got := <-called:
		if got != cid.String() {
			t.Fatalf("emit-at-birth cluster = %s, očakávam %s", got, cid.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("emit-at-birth sa nespustil po fast-path matchi (async go func)")
	}
}

// TestFastPathLookupNoEmitWithoutMatchOrFlag — regresia S4: flag OFF alebo
// žiadny match → async emit-at-birth sa NEnespustí (fastPathLookup guard je
// synchronný, early-return pred `if f.notifyEmitAtBirth != nil`).
func TestFastPathLookupNoEmitWithoutMatchOrFlag(t *testing.T) {
	ctx := t.Context()
	rows, group := fastPathRows()

	// flag OFF (default) → fastPathLookup je no-op → žiadny emit-at-birth
	envOff := newFastPathEnv(t, false, humanPattern("fp-known", 0.99))
	recOff := &recordingEmit{}
	envOff.funnel.notifyEmitAtBirth = recOff.fn()
	envOff.funnel.fastPathLookup(ctx, rows, group, store.NewID())
	if recOff.count() != 0 {
		t.Fatalf("flag OFF: emit-at-birth = %d, očakávam 0", recOff.count())
	}

	// flag ON ale žiadny aktivovaný vzor → žiadny match → žiadny emit-at-birth
	envNo := newFastPathEnv(t, true /* žiadne patterny */)
	recNo := &recordingEmit{}
	envNo.funnel.notifyEmitAtBirth = recNo.fn()
	envNo.funnel.fastPathLookup(ctx, rows, group, store.NewID())
	if recNo.count() != 0 {
		t.Fatalf("no match: emit-at-birth = %d, očakávam 0", recNo.count())
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
