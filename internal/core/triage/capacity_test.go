// Unit testy L5 kapacitnej matematiky (requirement F-209/E9).
//
// Determinizmus: žiadny time.Now, žiadny sleep — každý čas prichádza ako
// vstup z kotvy `testT0`. Asistence Helper `atMin` berie SUROVÝ počet
// minút (pitfall note: at(31) áno, at(31*time.Minute) nie — to je
// unit-doubling, ktorý v requirement zavalil int64 nanosekundy).
package triage

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

var testT0 = time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)

// atMin — kotva + SUROVÝ počet minút. Volajúci posiela čísla, nie Duration.
func atMin(min int) time.Time {
	return testT0.Add(time.Duration(min) * time.Minute)
}

// almost — relatívna tolerancia pre float porovnania (float64 aritmetika).
func almost(t *testing.T, got, want float64, eps float64, what string) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Fatalf("%s: got %.6f, want %.6f (±%.6f)", what, got, want, eps)
	}
}

func TestThroughputPerHour(t *testing.T) {
	tests := []struct {
		name      string
		conc      int
		avgHours  float64
		wantPerHr float64
	}{
		{"F-209 B-5 kotva: slider 2, avg 20 min", 2, DefaultAvgInvestigationHours, 6.0},
		{"slider 4, avg 20 min", 4, DefaultAvgInvestigationHours, 12.0},
		{"slider 2, avg 1 h", 2, 1.0, 2.0},
		{"slider 1, avg 0.5 h", 1, 0.5, 2.0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ThroughputPerHour(tc.conc, tc.avgHours)
			if err != nil {
				t.Fatalf("nečakaná chyba: %v", err)
			}
			almost(t, got, tc.wantPerHr, 1e-9, "throughput [1/h]")
		})
	}
}

func TestThroughputPerHourRejectsInvalid(t *testing.T) {
	t.Run("avg dĺžka mimo domény", func(t *testing.T) {
		for _, avg := range []float64{0, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
			_, err := ThroughputPerHour(2, avg)
			if !errors.Is(err, ErrInvalidAvgInvestigation) {
				t.Fatalf("avg %v: expected ErrInvalidAvgInvestigation, got %v", avg, err)
			}
		}
	})
	t.Run("slider < 1 (config minimum je 1)", func(t *testing.T) {
		for _, conc := range []int{0, -3} {
			if _, err := ThroughputPerHour(conc, 1.0); err == nil {
				t.Fatalf("slider %d: expected chyba, got nil", conc)
			}
		}
	})
}

func TestCapacityParamsWithDefaults(t *testing.T) {
	p := DefaultCapacityParams()
	if p.EWMAWindow != CapacityEWMATau || p.SustainWindow != CapacitySustainWindow ||
		p.ReAlertInterval != CapacityReAlertInterval || p.ReAlertGrowth != CapacityReAlertGrowth {
		t.Fatalf("defaulty nie sú normou: %+v", p)
	}
	// partial override musí ostať, zvyšok sa doplní
	custom := CapacityParams{EWMAWindow: 2 * time.Hour}.WithDefaults()
	if custom.EWMAWindow != 2*time.Hour || custom.SustainWindow != CapacitySustainWindow {
		t.Fatalf("override sa spracoval zle: %+v", custom)
	}
}

func TestEWMARateOneStepExact(t *testing.T) {
	// jeden krok dlhý ako tau: alpha = 1-e^-1 ⇒ rate = 0,632129 · instant
	got := EWMARate(0, time.Hour, time.Hour, 6)
	almost(t, got, 6*(1-math.Exp(-1)), 1e-9, "alpha krok 1h/tau 1h")
}

func TestEWMARateConvergesToConstantLoad(t *testing.T) {
	// skutočná záťaž 6 príchodov/h → presne 1 príchod na 10-min tick
	rate := 0.0
	for i := 0; i < 36; i++ { // 6 h konštantnej záťaže = 6 tau
		prev := rate
		rate = EWMARate(rate, 10*time.Minute, CapacityEWMATau, 1)
		if rate < prev {
			t.Fatalf("tick %d: EWMA klesla pri konštantnej záťaži (%.6f -> %.6f)", i, prev, rate)
		}
	}
	// 6 tau = exponenciálny rozpad dosiahol 1-e^-6 = 99,75 % cieľa
	almost(t, rate, 6.0, 0.02, "konvergovaná EWMA [1/h] po 6 tau")
}

func TestEWMARateDecaysWithoutArrivals(t *testing.T) {
	// jeden tau bez príchodov: rate · e^-1 (rozsah, nie nula — EWMA je pamäť)
	got := EWMARate(6, time.Hour, CapacityEWMATau, 0)
	almost(t, got, 6*math.Exp(-1), 1e-9, "rozpad za 1 tau")
	if got <= 0 {
		t.Fatal("rozpad musí zostať kladný (EWMA nezabudne naraz)")
	}
}

func TestEWMARateBoundaries(t *testing.T) {
	t.Run("dt 0 alebo záporný nemení rate", func(t *testing.T) {
		if got := EWMARate(6, 0, CapacityEWMATau, 1000); got != 6 {
			t.Fatalf("dt=0: got %v, want 6 (nultý dt nemá definovanú rýchlosť)", got)
		}
		if got := EWMARate(6, -time.Minute, CapacityEWMATau, 1000); got != 6 {
			t.Fatalf("dt<0: got %v, want 6 (hodiny sa nevrátia)", got)
		}
	})
	t.Run("tau <= 0 nemení rate", func(t *testing.T) {
		if got := EWMARate(6, time.Minute, 0, 5); got != 6 {
			t.Fatalf("tau=0: got %v, want 6", got)
		}
	})
	t.Run("záporný príchod = 0", func(t *testing.T) {
		neg := EWMARate(6, 10*time.Minute, CapacityEWMATau, -5)
		zero := EWMARate(6, 10*time.Minute, CapacityEWMATau, 0)
		almost(t, neg, zero, 1e-12, "arrivals<0 sa správa ako 0")
	})
}

func TestCapacityTrackerColdStartHasNoAlert(t *testing.T) {
	ctr := NewCapacityTracker(DefaultCapacityParams())

	// prvý tik: príchody sa len nahromadia (okno neexistuje) — EWMA je 0
	obs := ctr.Observe(atMin(0), 6, 1.0)
	if obs.ArrivalRatePerHour != 0 {
		t.Fatalf("cold start: EWMA %.4f != 0 (žiadny falošný seed)", obs.ArrivalRatePerHour)
	}
	if ctr.PendingArrivals() != 6 {
		t.Fatalf("príchody prvého ticku sa neuchnali: pending=%d", ctr.PendingArrivals())
	}
	if obs.Sustained || !obs.OverSince.IsZero() {
		t.Fatalf("cold start nesmie vyhlásiť preťaženie: %+v", obs)
	}

	// druhý tik o 10 min: pending sa zloží do EWMA a pending sa vyprázdni
	obs = ctr.Observe(atMin(10), 0, 1.0)
	if ctr.PendingArrivals() != 0 {
		t.Fatalf("pending sa nezložil: %d", ctr.PendingArrivals())
	}
	if obs.ArrivalRatePerHour <= 0 {
		t.Fatalf("druhý tik má konečne rýchlosť, got %v", obs.ArrivalRatePerHour)
	}
}

func TestCapacityTrackerSustainedExactly30Min(t *testing.T) {
	// spike: 30 príchodov na 5-min tick = 360/h instant, throughput 6/h
	ctr := NewCapacityTracker(DefaultCapacityParams())
	thr := 6.0

	firstOver := -1
	for m := 0; m <= 120; m += 5 {
		obs := ctr.Observe(atMin(m), 30, thr)
		if firstOver < 0 && !obs.OverSince.IsZero() {
			firstOver = m
		}
		if firstOver < 0 {
			continue
		}
		// pred 30 min súvislého preťaženia MUSÍ byť bránená (F-209/E9)
		if m-firstOver < 30 && obs.Sustained {
			t.Fatalf("Sustained príliš skoro pri min %d (preťaženie od %d)", m, firstOver)
		}
		if m-firstOver >= 30 {
			if !obs.Sustained {
				t.Fatalf("pri min %d má byť Sustained (preťaženie od %d, trvá %d min)", m, firstOver, m-firstOver)
			}
			if obs.SustainedFor != time.Duration(m-firstOver)*time.Minute {
				t.Fatalf("SustainedFor %v != %d min", obs.SustainedFor, m-firstOver)
			}
			t.Logf("preťaženie od %d min, Sustained od %d min (spotreba %d tikov)", firstOver, m, m)
			return
		}
	}
	t.Fatalf("test nedošiel do Sustained stavu (firstOver=%d)", firstOver)
}

func TestCapacityTrackerRecoveryResetsSustain(t *testing.T) {
	ctr := NewCapacityTracker(DefaultCapacityParams())
	thr := 6.0

	// 1 h spike ⇒ Sustained
	for m := 0; m <= 60; m += 5 {
		ctr.Observe(atMin(m), 30, thr)
	}
	if ctr.OverSince().IsZero() {
		t.Fatal("spike musí trvať — OverSince je nulový")
	}

	// 4 h nula príchody ⇒ EWMA pod throughput ⇒ preťaženie zrušené a kotva nulová
	for m := 65; m <= 300; m += 5 {
		obs := ctr.Observe(atMin(m), 0, thr)
		if obs.ArrivalRatePerHour < thr && (obs.Sustained || !obs.OverSince.IsZero()) {
			t.Fatalf("po zotavení (min %d) musí byť preťaženie zrušené: %+v", m, obs)
		}
		if obs.OverSince.IsZero() {
			return
		}
	}
	t.Fatal("EW neklesla pod throughput ani po 4 h bez príchodov")
}

func TestCapacityTrackerIgnoresUntrustworthyThroughput(t *testing.T) {
	// throughput <= 0 = meranie bez významu ⇒ ani spike nesmie vyhlásiť preťaženie
	ctr := NewCapacityTracker(DefaultCapacityParams())
	for m := 0; m <= 90; m += 5 {
		obs := ctr.Observe(atMin(m), 1000, 0)
		if obs.Sustained || !obs.OverSince.IsZero() {
			t.Fatalf("throughput 0 nesmie produkovať alert (min %d): %+v", m, obs)
		}
	}
}

func TestCapacityAlertGateKadence(t *testing.T) {
	g := NewCapacityAlertGate(DefaultCapacityParams())

	if !g.Allowed(atMin(0), 10) {
		t.Fatal("prvý alert musí byť povolený (nič sa ešte neposlalo)")
	}
	g.Record(atMin(0), 10)
	if at, d := g.LastSent(); at != atMin(0) || d != 10 {
		t.Fatalf("LastSent %+v %d", at, d)
	}

	t.Run("odstup < 30 min blokuje aj +100 %", func(t *testing.T) {
		if g.Allowed(atMin(29), 1000) {
			t.Fatal("29 min odstup musí blokovať (F-209: min 30 min)")
		}
	})
	t.Run("odstup >= 30 min bez zhoršenia blokuje", func(t *testing.T) {
		if g.Allowed(atMin(30), 12) {
			t.Fatal("+20 % hĺbky nesmie prejsť bránou (+30 % je prah)")
		}
	})
	t.Run("+30 % po 30 min prejde", func(t *testing.T) {
		if !g.Allowed(atMin(30), 13) {
			t.Fatal("presne +30 % (10 -> 13) musí prejsť (hranica je inkluzívna)")
		}
	})
	t.Run("re-alert posunie baseline", func(t *testing.T) {
		g.Record(atMin(30), 13)
		if g.Allowed(atMin(61), 16) {
			t.Fatal("proti baseline 13 je 16 len +23 % — musí blokovať")
		}
		if !g.Allowed(atMin(61), 17) {
			t.Fatal("proti baseline 13 je 17 +30,8 % — musí prejsť")
		}
	})
}

func TestCatchUpETA(t *testing.T) {
	t.Run("klesajúca fronta má konkrétny čas", func(t *testing.T) {
		eta, ok := CatchUpETA(testT0, 12, 2.0, 6.0) // net 4/h ⇒ 3 h
		if !ok {
			t.Fatal("net>0 musí mať ETA")
		}
		if !eta.Equal(testT0.Add(3 * time.Hour)) {
			t.Fatalf("ETA %v, want %v", eta, testT0.Add(3*time.Hour))
		}
	})
	t.Run("rastúca fronta ETA nemá", func(t *testing.T) {
		if _, ok := CatchUpETA(testT0, 12, 8.0, 6.0); ok {
			t.Fatal("arrival > throughput ⇒ žiadne ETA (nefabrikujeme čas)")
		}
		if _, ok := CatchUpETA(testT0, 12, 6.0, 6.0); ok {
			t.Fatal("arrival == throughput ⇒ žiadne ETA")
		}
	})
	t.Run("prázdna fronta", func(t *testing.T) {
		eta, ok := CatchUpETA(testT0, 0, 2.0, 6.0)
		if !ok || !eta.Equal(testT0) {
			t.Fatalf("depth 0 ⇒ (now, true), got %v %v", eta, ok)
		}
	})
}

func TestDepthGaugeIsRaceFree(t *testing.T) {
	g := &DepthGauge{}
	g.Set(42)
	if g.Depth() != 42 {
		t.Fatalf("Depth %d, want 42", g.Depth())
	}

	// -race chytí, ak by supervisor a metric reader zdieľali plain int
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func(n int64) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				g.Set(n)
				_ = g.Depth()
			}
		}(int64(i))
	}
	wg.Wait()
	if d := g.Depth(); d < 1 || d > 8 {
		t.Fatalf("hĺbka mimo zapisovaných hodnôt: %d", d)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
