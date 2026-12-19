// manager_throughput_test.go — AK-5 surrogate test pre review finding
// (súbežný investigation funnel). POZOR: toto je SURROGÁT, nie live meranie.
//
// Issue #257 AK-5 žiada live meranie 20 min: MaxConcurrent=1 vs 3 na identickom
// fixture → aspoň 2,5× viac dokončených reportov. Live LiteLLM nie je z tejto
// mašiny dostupný (U6), preto test modeluje wall-clock latenciu chainu fixnou
// konštantou a meria priechodnosť funnelu. Live dráha patrí do CI
// m3-exit-check-reallm (schedule job, rozšírenie existujúceho m3 gate) a je
// uvedená v MR description — tento test ju NEHradí, len stráži regresiu
// škálovania slotov.
//
// Meracia metodika: fixná latencia L na chain (time.Sleep v executorskom fake).
// Sleep tu NIE je synchronizačný primitív (pitfall note) — je to
// modelovaná práca systému pod meraním; synchronizácia je výlučne
// processDue + Manager.wg.Wait handshake (deterministický, žiadne polling
// sleepy ako sync). Rovnaký fixture (N=6 identických queued riadkov, rovnaký
// fake store, rovnaký executor typ) v oboch ramenách → meria sa iba šírka
// funnelu, nie obsah práce.
//
// Voľba L = 400 ms: sériová vetva 6×L = 2,4 s (spec rozsah ~2–3 s), súbežná
// 3-slotová vetva ⌈6/3⌉×L = 0,8 s. Per-chain režia (spawn gorutiny, store
// prechody) je rádovo < 1 ms, teda < 0,25 % L; pod -race a co-scheduling
// (contention note FCT-2026-1021-011) ostáva pomer ≈ 3,0 s rezervou nad
// prahom 2,5 (margin ≈ 20 %). Ak by prah začal flakovať, zvyšuje sa L
// (väčší odstup signálu od režie), NIE znižuje prah.
package investigate

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// ak5ChainLatency — modelovaná wall latencia jedného chainu (pozri hlavičku).
const ak5ChainLatency = 400 * time.Millisecond

// ak5N — počet identických queued investigácií v oboch ramenách.
const ak5N = 6

// ak5IDs — stabilné ID fixture (identické v oboch ramenách).
var ak5IDs = []string{"ak5-1", "ak5-2", "ak5-3", "ak5-4", "ak5-5", "ak5-6"}

// fixedLatencyExecutor — Executor seam s fixnou per-chain wall latenciou.
// ctx.Done sa rešpektuje (shutdown-abort dráha), inak beh trvá presne latency.
// Peak concurrency sa meria atomicky (dôkaz, že funnel sa naozaj rozšíril).
type fixedLatencyExecutor struct {
	latency time.Duration
	runs    atomic.Int64
	cur     atomic.Int64
	peak    atomic.Int64
}

func (e *fixedLatencyExecutor) Run(ctx context.Context, _ ExecutionInput) ExecutionOutcome {
	e.runs.Add(1)
	cur := e.cur.Add(1)
	defer e.cur.Add(-1)
	for {
		peak := e.peak.Load()
		if cur <= peak || e.peak.CompareAndSwap(peak, cur) {
			break
		}
	}
	select {
	case <-time.After(e.latency):
		return ExecutionOutcome{}
	case <-ctx.Done():
		return ExecutionOutcome{Err: ctx.Err()}
	}
}

// ak5ArmResult — namerané hodnoty jedného ramena.
type ak5ArmResult struct {
	wall   time.Duration
	closed int
	runs   int64
	peak   int64
	rounds int
}

// runAK5Arm — odmeria jedno rameno: sweep kolo = processDue + wg.Wait, pokiaľ
// nie sú všetky riadky terminálne. Žiadny sleep ako sync; rozpočet 30 s je len
// poistka proti regresii (inak by test visel).
func runAK5Arm(t *testing.T, maxFn func() int) ak5ArmResult {
	t.Helper()
	ctx := context.Background()
	rows := make([]*Investigation, 0, ak5N)
	for _, id := range ak5IDs {
		rows = append(rows, &Investigation{ID: id, ClusterID: "cluster-" + id, State: StateQueued, Attempt: 1})
	}
	store := orderedWith(rows...)
	exec := &fixedLatencyExecutor{latency: ak5ChainLatency}
	m := NewManager(Options{
		Investigations: store,
		Events:         newFakeEvents(),
		Executor:       exec,
		MaxConcurrent:  maxFn,
	})

	start := time.Now()
	rounds := 0
	for countState(t, store, StateClosed) < ak5N {
		if rounds >= 2*ak5N {
			t.Fatalf("po %d sweepoch nie je dokončených %d riadkov (closed=%d) — funnel sa nehýbe",
				rounds, ak5N, countState(t, store, StateClosed))
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("30 s rozpočet vyčerpaný (closed=%d)", countState(t, store, StateClosed))
		}
		if err := m.processDue(ctx); err != nil {
			t.Fatalf("processDue (kolo %d) = %v", rounds+1, err)
		}
		m.wg.Wait() // deterministický koniec kola: všetky chainy daného kola dobehli
		rounds++
	}
	wall := time.Since(start)

	return ak5ArmResult{
		wall:   wall,
		closed: countState(t, store, StateClosed),
		runs:   exec.runs.Load(),
		peak:   exec.peak.Load(),
		rounds: rounds,
	}
}

// TestProcessDue_ThroughputScalingAK5Surrogate — AK-5 SURROGÁT: identický
// fixture (N=6), MaxConcurrent=1 vs 3. Ideálny pomer priechodnosti je
// 3,0× (6L vs 2L); test vyžaduje aspoň 2,5× (issue prah) s ~20 % rezervou.
// Obe ramená musia dokončiť 6/6 (fidelita fixture: rozdiel nesmie byť
// spôsobený stratenou prácou, len šírkou funnelu).
func TestProcessDue_ThroughputScalingAK5Surrogate(t *testing.T) {
	var serial, concurrent ak5ArmResult

	t.Run("MaxConcurrent=1 (serial)", func(t *testing.T) {
		serial = runAK5Arm(t, maxConcurrentN(1))
		if serial.closed != ak5N {
			t.Fatalf("dokončené reporty = %d, want %d (identický fixture)", serial.closed, ak5N)
		}
		if serial.runs != ak5N {
			t.Fatalf("executor behov = %d, want %d", serial.runs, ak5N)
		}
		if serial.peak != 1 {
			t.Fatalf("peak concurrency = %d, want 1 (MaxConcurrent=1)", serial.peak)
		}
	})

	t.Run("MaxConcurrent=3 (concurrent funnel)", func(t *testing.T) {
		concurrent = runAK5Arm(t, maxConcurrentN(3))
		if concurrent.closed != ak5N {
			t.Fatalf("dokončené reporty = %d, want %d (identický fixture)", concurrent.closed, ak5N)
		}
		if concurrent.runs != ak5N {
			t.Fatalf("executor behov = %d, want %d", concurrent.runs, ak5N)
		}
		if concurrent.peak != 3 {
			t.Fatalf("peak concurrency = %d, want 3 (funnel sa musí rozšíriť)", concurrent.peak)
		}
	})

	t.Logf("AK-5 surrogate: T1(serial 1 slot)=%v, T3(3 sloty)=%v, pomer=%.2f×, kolá %d/%d",
		serial.wall.Round(time.Millisecond), concurrent.wall.Round(time.Millisecond),
		float64(serial.wall)/float64(concurrent.wall), serial.rounds, concurrent.rounds)

	// 2×T1 ≥ 5×T3 ⟺ T1 ≥ 2,5×T3 (celočíselná aritmetika, žiadny float prah).
	if 2*serial.wall < 5*concurrent.wall {
		t.Fatalf("AK-5 prah nesplnený: T1=%v < 2,5×T3=%v (T3=%v) — škálovanie funnelu regresovalo",
			serial.wall, time.Duration(float64(concurrent.wall)*2.5), concurrent.wall)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
