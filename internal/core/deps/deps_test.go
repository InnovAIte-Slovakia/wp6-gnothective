package deps

// Testy registry a stavového automatu (requirement). Deterministické
// automat sa testuje priamo na record() bez časovačov; loop má vlastné
// testy (run_test.go). pitfall note: testovací helperi berú SUROVÉ
// hodnoty (interval = Duration, žiadne dvojité násobenie jednotkami).

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakePinger — riaditeľný pinger: fail prepína výsledok, calls dokazuje
// počet pokusov (atomic — run loop beží vo viacerých gorutinách pod -race).
type fakePinger struct {
	fail  atomic.Bool
	calls atomic.Int64
	hook  func(ctx context.Context) error // voliteľný override (timeout testy)
}

func (f *fakePinger) Ping(ctx context.Context) error {
	f.calls.Add(1)
	if f.hook != nil {
		return f.hook(ctx)
	}
	if f.fail.Load() {
		return errors.New("fake: ping zlyhal")
	}
	return nil
}

func (f *fakePinger) setFail(v bool) { f.fail.Store(v) }

// unit — testový Unit so surovými hodnotami (interval Duration priamo).
func unit(name string, typ Type, endpoint string, interval time.Duration,
	crit Criticality, p Pinger,
) Unit {
	return Unit{
		Spec:   Spec{Name: name, Type: typ, Endpoint: endpoint, Interval: interval, Criticality: crit},
		Pinger: p,
	}
}

// okUnit — platný HTTP unit s rozumnou defaultou (testy menia, čo potrebujú).
func okUnit(name string, typ Type) Unit {
	return unit(name, typ, "http://dep.local:8080", time.Minute, CriticalityHigh, &fakePinger{})
}

func entryTweaked(t *testing.T, u Unit) *entry {
	t.Helper()
	r, err := NewRegistry([]Unit{u})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return r.units[0]
}

// Bounded slovná zásoba: stavové kódy aj mená labelov sú viazané (§2.8
// deps_state labely, F-803 agregát). Kód ok<degraded<down<unknown —
// unknown nad down zámerne (žiadny dôkaz > zlý dôkaz, deps.go Code()).
func TestStateCodesAndLabels(t *testing.T) {
	cases := []struct {
		s    State
		want string
		code float64
	}{
		{StateOK, "ok", 0},
		{StateDegraded, "degraded", 1},
		{StateDown, "down", 2},
		{StateUnknown, "unknown", 3},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		if got := tc.s.String(); got != tc.want {
			t.Errorf("State(%d).String() = %q, očakávam %q", tc.s, got, tc.want)
		}
		if got := tc.s.Code(); got != tc.code {
			t.Errorf("%s.Code() = %v, očakávam %v", tc.want, got, tc.code)
		}
		if seen[tc.want] {
			t.Errorf("duplicitná slovná zásoba stavu %q", tc.want)
		}
		seen[tc.want] = true
	}
	// unknown je nad down (pesimistické triedenie pre dashboard agregácie)
	if !(StateUnknown.Code() > StateDown.Code()) {
		t.Error("unknown musí byť kódovo nad down")
	}
	for _, c := range AllCriticalities() {
		if !c.valid() {
			t.Errorf("criticality %q nie je platná", c)
		}
	}
	for _, tp := range AllTypes() {
		if !tp.valid() {
			t.Errorf("type %q nie je platný", tp)
		}
	}
	if !tpNeedsEndpointNoHTTP() {
		t.Error("iba typ db a smtp nesmú vyžadovať endpoint (db: DSN sekret; smtp: transport-backed probe, T-503)")
	}
}

// tpNeedsEndpointNoHTTP — endpoint vyžadujú LEN HTTP typy; db (sekret DSN)
// a smtp (transport-backed seam, D3, requirement) ho nemajú.
func tpNeedsEndpointNoHTTP() bool {
	return !TypeDB.needsEndpoint() && !TypeSMTP.needsEndpoint() &&
		TypeLoki.needsEndpoint() && TypeLLM.needsEndpoint() && TypeKeycloak.needsEndpoint()
}

// Fail-fast montáže: každá chybná položka musí byť pomenovaná (jednotný
// AC ako config §4.3 — chyba nesie MENO, operátor opraví na jeden pass).
func TestNewRegistryRejectsDefectiveWiring(t *testing.T) {
	cases := []struct {
		name    string
		units   []Unit
		wantSub string // podstring chyby
	}{
		{"prázdny register", nil, "prázdny"},
		{"bez mena", []Unit{unit("", TypeLoki, "http://x:1", time.Minute, CriticalityHigh, &fakePinger{})}, "meno"},
		{"neznámy typ", []Unit{unit("x", Type("etcd"), "http://x:1", time.Minute, CriticalityHigh, &fakePinger{})}, "etcd"},
		{"neznáma kritickosť", []Unit{unit("x", TypeLoki, "http://x:1", time.Minute, Criticality("must-have"), &fakePinger{})}, "must-have"},
		{"nulový interval", []Unit{unit("x", TypeLoki, "http://x:1", 0, CriticalityHigh, &fakePinger{})}, "interval"},
		{"záporný interval", []Unit{unit("x", TypeLoki, "http://x:1", -time.Second, CriticalityHigh, &fakePinger{})}, "interval"},
		{"http bez endpointu", []Unit{unit("x", TypeLoki, "", time.Minute, CriticalityHigh, &fakePinger{})}, "endpoint"},
		{"endpoint bez hosta", []Unit{unit("x", TypeLoki, "loki:3100", time.Minute, CriticalityHigh, &fakePinger{})}, "endpoint"},
		{"endpoint nie je URL", []Unit{unit("x", TypeLoki, "http://%zz", time.Minute, CriticalityHigh, &fakePinger{})}, "endpoint"},
		{"duplicitné mená", []Unit{okUnit("loki", TypeLoki), okUnit("loki", TypeLLM)}, "duplicitné"},
		{"bez pingera", []Unit{unit("x", TypeLoki, "http://x:1", time.Minute, CriticalityHigh, nil)}, "pinger"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRegistry(tc.units)
			if err == nil {
				t.Fatalf("defektná montáž %q musela zlyhať", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("chyba neobsahuje %q: %v", tc.wantSub, err)
			}
		})
	}
}

// Collect-all: viac defektov naraz → všetky mená v jednom returni.
func TestNewRegistryCollectsAllErrors(t *testing.T) {
	_, err := NewRegistry([]Unit{
		unit("", TypeLoki, "http://x:1", time.Minute, CriticalityHigh, &fakePinger{}),
		unit("zly-typ", Type("etcd"), "http://x:1", time.Minute, CriticalityHigh, &fakePinger{}),
		unit("bez-endpointu", TypeLoki, "", time.Minute, CriticalityHigh, &fakePinger{}),
		unit("zla-kritickost", TypeLoki, "http://x:1", time.Minute, Criticality("must-have"), &fakePinger{}),
	})
	if err == nil {
		t.Fatal("4 defekty musia zlyhať kolektne")
	}
	msg := err.Error()
	for _, want := range []string{"meno", "etcd", "must-have", "endpoint"} {
		if !strings.Contains(msg, want) {
			t.Errorf("collect-all nehlási %q: %v", want, msg)
		}
	}
}

// db typ bez endpointu je platná montáž (DSN zostáva v pooli — pravidlo
// sekretov); HTTP typ bez endpointu nie (kryté vyššie).
func TestDBUnitWithoutEndpointIsValid(t *testing.T) {
	r, err := NewRegistry([]Unit{unit("db", TypeDB, "", 30*time.Second, CriticalityFatal, &fakePinger{})})
	if err != nil {
		t.Fatalf("db unit bez endpointu musí byť platný: %v", err)
	}
	if got := r.Specs()[0].Endpoint; got != "" {
		t.Errorf("db endpoint = %q, očakávam prázdny (DSN nikdy do registry)", got)
	}
}

// Počiatočný stav = unknown (ešte nič nemerané); Snapshot drží poradie
// montáže a konfiguračné polia.
func TestRegistryStartsUnknown(t *testing.T) {
	r, err := NewRegistry([]Unit{
		unit("db", TypeDB, "", 30*time.Second, CriticalityFatal, &fakePinger{}),
		okUnit("loki", TypeLoki),
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	snap := r.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("Snapshot dĺžka = %d, očakávam 2", len(snap))
	}
	if snap[0].Name != "db" || snap[1].Name != "loki" {
		t.Errorf("poradie Snapshotu = %s,%s, očakávam db,loki (montáž)", snap[0].Name, snap[1].Name)
	}
	for _, st := range snap {
		if st.State != StateUnknown {
			t.Errorf("%s: počiatočný stav = %s, očakávam unknown", st.Name, st.State)
		}
		if !st.CheckedAt.IsZero() {
			t.Errorf("%s: CheckedAt nastavený pred prvým pingom: %v", st.Name, st.CheckedAt)
		}
		if st.FailStreak != 0 || st.Failures != 0 {
			t.Errorf("%s: čítadlá nenulové: %+v", st.Name, st)
		}
	}
	if !r.Ready() {
		t.Error("unknown stav nesmie zahodiť readiness (štart ešte nemeral)")
	}
}

// Stavový automat (jadro requirement): 1 zlyhanie = degraded, 2. = down
// úspech = okamžité ok + reset streaku (blip sa nezapočítava do budúceho
// outage — inak by každý ďalší outage bol hneď down).
func TestStateMachineTransitions(t *testing.T) {
	e := entryTweaked(t, okUnit("loki", TypeLoki))

	seq := []struct {
		ok   bool
		want State
	}{
		{false, StateDegraded}, // 1. zlyhanie = blip → degraded
		{false, StateDown},     // 2. = potvrdený outage
		{false, StateDown},     // 3. zotrva v down
		{true, StateOK},        // zotavenie okamžité, streak reset
		{false, StateDegraded}, // nový outage začíná od blipu (nie hneď down)
	}
	for i, tc := range seq {
		old, next := e.record(tc.ok)
		if next != tc.want {
			t.Fatalf("krok %d: record(%t): %s→%s, očakávam %s", i, tc.ok, old, next, tc.want)
		}
		if got := State(e.state.Load()); got != tc.want {
			t.Errorf("krok %d: stav registra = %s, očakávam %s", i, got, tc.want)
		}
	}
	if e.streak.Load() != 1 {
		t.Errorf("streak = %d, očakávam 1 (posledný blip)", e.streak.Load())
	}
	if e.fails.Load() != 4 {
		t.Errorf("failures = %d, očakávam 4 (súčet zlyhaní, nie streak)", e.fails.Load())
	}
	if e.checked.Load() == 0 {
		t.Error("CheckedAt musí byť nastavený po prvom pokuse")
	}
}

// F-803: readiness padá LEN pri fatal down. high/medium/low outage sa
// reportuje, služba žije (princip §2.10 — degradácia nezastavuje službu).
func TestReadyOnlyFatalDown(t *testing.T) {
	cases := []struct {
		crit Criticality
		st   State
		want bool
		why  string
	}{
		{CriticalityFatal, StateDown, false, "fatal down"},
		{CriticalityFatal, StateDegraded, true, "fatal degraded"},
		{CriticalityFatal, StateOK, true, "fatal ok"},
		{CriticalityFatal, StateUnknown, true, "fatal unknown (štart)"},
		{CriticalityHigh, StateDown, true, "high down"},
		{CriticalityMedium, StateDown, true, "medium down"},
		{CriticalityLow, StateDown, true, "low down"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			u := unit("d", TypeLoki, "http://x:1", time.Minute, tc.crit, &fakePinger{})
			r, err := NewRegistry([]Unit{u})
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			e := r.units[0]
			e.state.Store(uint32(tc.st))
			if got := r.Ready(); got != tc.want {
				t.Errorf("Ready() = %t, očakávam %t (%s)", got, tc.want, tc.why)
			}
		})
	}
}

// Snapshot konsistentný so stavovým automatom (hodnoty, ktoré spotrebuje cmd gauge
// adaptér a budúcí healthz).
func TestSnapshotReflectsAutomat(t *testing.T) {
	p := &fakePinger{}
	r, err := NewRegistry([]Unit{unit("db", TypeDB, "", 30*time.Second, CriticalityFatal, p)})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	e := r.units[0]
	e.record(false)
	e.record(false)

	st := r.Snapshot()[0]
	if st.State != StateDown {
		t.Errorf("Snapshot.state = %s, očakávam down", st.State)
	}
	if st.FailStreak != 2 {
		t.Errorf("FailStreak = %d, očakávam 2", st.FailStreak)
	}
	if st.Failures != 2 {
		t.Errorf("Failures = %d, očakávam 2", st.Failures)
	}
	if st.Interval != 30*time.Second {
		t.Errorf("Interval = %v, očakávam 30s (F-801 DB)", st.Interval)
	}
	if st.Criticality != CriticalityFatal {
		t.Errorf("Criticality = %s, očakávam fatal (§2.10: DB jediná FATAL)", st.Criticality)
	}
	if st.CheckedAt.IsZero() || st.CheckedAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Errorf("CheckedAt = %v, očakávam nedávny UTC čas", st.CheckedAt)
	}
}

// now seam: nil → time.Now (produkčná defaulta); injektovaný clock sa
// prejaví v CheckedAt (pitfall note: vstup, nie globálny stav).
func TestRecordCheckedAtInjectedNow(t *testing.T) {
	fixed := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	e := entryTweaked(t, okUnit("loki", TypeLoki))
	e.now = func() time.Time { return fixed }
	e.record(true)
	if got := e.checked.Load(); got != fixed.UnixNano() {
		t.Errorf("CheckedAt: chcem %v, dostal %v", fixed, time.Unix(0, got).UTC())
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
