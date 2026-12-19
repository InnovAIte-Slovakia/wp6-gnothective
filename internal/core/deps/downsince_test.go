package deps

// D4 (review finding): down-since tracking + dôvod eskalácie trvajúceho
// výpadku. Testy držia tri hrany, ktoré issue menuje:
//   - pod prahom sa dôvod NEUVÁDZA (blip nie je eskalácia),
//   - nad prahom dôvod nesie meno závislosti, prah a čas začiatku výpadku
//     (a down-since sa pri ďalších zlyhaniach NEPOSÚVA),
//   - zotavenie dôvod aj down-since RUŠÍ (zelený dep nesmie hlásiť výpadok).

import (
	"strings"
	"testing"
	"time"
)

// sustainedEntry — entry so smtp prahom 5 min a injektovaným časom.
func sustainedEntry(t *testing.T, threshold time.Duration) (*entry, *time.Time) {
	t.Helper()
	e := entryTweaked(t, Unit{
		Spec: Spec{
			Name: "smtp", Type: TypeSMTP, Endpoint: "", Interval: time.Minute,
			Criticality: CriticalityMedium, DegradedAfter: threshold,
		},
		Pinger: &fakePinger{},
	})
	clock := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return clock }
	return e, &clock
}

// statusOf — Snapshot jednej závislosti (rovnaká cesta, akú číta /healthz).
func statusOf(t *testing.T, e *entry) Status {
	t.Helper()
	r := &Registry{units: []*entry{e}}
	return r.Snapshot()[0]
}

func TestDegradationReasonBelowThresholdIsSilent(t *testing.T) {
	e, clock := sustainedEntry(t, 5*time.Minute)
	e.record(false)

	st := statusOf(t, e)
	if st.State != StateDegraded {
		t.Fatalf("prvé zlyhanie = %q, chcem degraded (blip)", st.State)
	}
	if !st.DownSince.Equal(*clock) {
		t.Fatalf("down_since = %v, chcem začiatok série %v", st.DownSince, *clock)
	}
	if got := st.DegradationReason(clock.Add(4 * time.Minute)); got != "" {
		t.Errorf("pod prahom sa dôvod neuvádza, dostal som %q", got)
	}
	// Presne na prahu už eskalovať MUSÍ — hrana je vrátane (>=).
	if got := st.DegradationReason(clock.Add(5 * time.Minute)); got == "" {
		t.Error("na prahu 5m musí byť dôvod uvedený")
	}
}

func TestDegradationReasonSustainedCarriesDownSince(t *testing.T) {
	e, clock := sustainedEntry(t, 5*time.Minute)
	start := *clock
	e.record(false)

	// Druhé zlyhanie posúva stav na down, ale down-since ostáva PRVÉ zlyhanie
	// série — inak by výpadok nikdy nepresiahol prah.
	*clock = start.Add(time.Minute)
	e.record(false)

	st := statusOf(t, e)
	if st.State != StateDown {
		t.Fatalf("druhé zlyhanie = %q, chcem down", st.State)
	}
	if !st.DownSince.Equal(start) {
		t.Fatalf("down_since = %v, chcem prvý pokus série %v", st.DownSince, start)
	}

	got := st.DegradationReason(start.Add(6 * time.Minute))
	want := "smtp unreachable >5m (since 2026-10-27T20:00:00Z)"
	if got != want {
		t.Errorf("dôvod = %q, chcem %q", got, want)
	}
	if !strings.Contains(got, "smtp") {
		t.Errorf("dôvod musí menovať závislosť (banner číta operátor): %q", got)
	}
}

func TestDegradationReasonClearedOnRecovery(t *testing.T) {
	e, clock := sustainedEntry(t, 5*time.Minute)
	e.record(false)
	e.record(false)
	if statusOf(t, e).DegradationReason(clock.Add(time.Hour)) == "" {
		t.Fatal("pred zotavením musí dôvod existovať")
	}

	*clock = clock.Add(10 * time.Minute)
	e.record(true)
	st := statusOf(t, e)
	if st.State != StateOK {
		t.Fatalf("po úspechu = %q, chcem ok", st.State)
	}
	if !st.DownSince.IsZero() {
		t.Errorf("down_since po zotavení = %v, chcem nulový", st.DownSince)
	}
	if got := st.DegradationReason(clock.Add(time.Hour)); got != "" {
		t.Errorf("zotavený dep nesmie hlásiť výpadok, dostal som %q", got)
	}
}

func TestDegradationReasonDisabledWithoutThreshold(t *testing.T) {
	e, clock := sustainedEntry(t, 0) // 0 = prah sa nesleduje
	e.record(false)
	e.record(false)
	if got := statusOf(t, e).DegradationReason(clock.Add(24 * time.Hour)); got != "" {
		t.Errorf("bez prahu sa dôvod neuvádza, dostal som %q", got)
	}
}

func TestSpecRejectsNegativeDegradedAfter(t *testing.T) {
	u := okUnit("smtp", TypeSMTP)
	u.Spec.DegradedAfter = -time.Minute
	u.Spec.Interval = time.Minute
	if _, err := NewRegistry([]Unit{u}); err == nil {
		t.Fatal("záporný degraded_after musí byť chyba montáže")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
