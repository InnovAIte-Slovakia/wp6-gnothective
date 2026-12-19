// lifecycle_sweep_test.go — sweep lifecycle prechodov (CR-135-1)
// active→stale→resolved per okno, konfigurovateľnosť okna, audit_log.mutation
// reason carrier, muted sticky, terminalita resolved. Používa fakeProblems
// (rovnaký fake ako funnel testy) + recordingAudit.
package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// recordingAudit — fake auditSweepStore: zbiera Create volania sweepu.
type recordingAudit struct {
	mu      sync.Mutex
	entries []store.AuditLog
}

func (a *recordingAudit) Create(_ context.Context, e store.AuditLog) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *recordingAudit) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.entries)
}

// sweepT0 — pevný "teraz" pre sweep testy (deterministické, bez spánkov —
// now je injektované, rovnaký precedent ako FlowAckConfig.Now).
var sweepT0 = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

// sweepProblem — kandidát s last_seen = sweepT0−idle.
func sweepProblem(fp string, state domain.ProblemState, idle time.Duration) store.ProblemInstance {
	ts := sweepT0.Add(-idle)
	return store.ProblemInstance{
		ID:          store.NewID(),
		Fingerprint: fp,
		FirstSeen:   ts,
		LastSeen:    ts,
		State:       string(state),
	}
}

func newTestSweep(f *fakeProblems, audit *recordingAudit, resolveAfter time.Duration) lifecycleSweep {
	return lifecycleSweep{
		problems:     f,
		audit:        audit,
		log:          discardLogger(),
		now:          func() time.Time { return sweepT0 },
		resolveAfter: resolveAfter,
	}
}

func sweepState(t *testing.T, f *fakeProblems, id pgtype.UUID) domain.ProblemState {
	t.Helper()
	p, err := f.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get problem %s: %v", id, err)
	}
	return domain.ProblemState(p.State)
}

// TestLifecycleSweepActiveToStaleAndStaleToResolved — (a) per-window prechody
// s defaultným oknom (168 h): active idle 80 h (>= 72 h) → stale, stale idle
// 200 h (>= 168 h) → resolved; čerstvý active (10 h) nie je kandidát → zostane.
func TestLifecycleSweepActiveToStaleAndStaleToResolved(t *testing.T) {
	pActive := sweepProblem("fp-active-80h", domain.ProblemActive, 80*time.Hour)
	pStale := sweepProblem("fp-stale-200h", domain.ProblemStale, 200*time.Hour)
	pFresh := sweepProblem("fp-fresh-10h", domain.ProblemActive, 10*time.Hour)

	f := newFakeProblems()
	for _, p := range []store.ProblemInstance{pActive, pStale, pFresh} {
		if err := f.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	// kandidáti prichádzajú z store dotazu (active idle>=72h + stale idle>=okno);
	// pFresh (10 h) medzi nimi nie je.
	f.sweepCandidates = []store.ProblemInstance{pActive, pStale}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)

	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}

	if got := sweepState(t, f, pActive.ID); got != domain.ProblemStale {
		t.Errorf("active 80 h → %s, chcelo sa stale", got)
	}
	if got := sweepState(t, f, pStale.ID); got != domain.ProblemResolved {
		t.Errorf("stale 200 h → %s, chcelo sa resolved", got)
	}
	if got := sweepState(t, f, pFresh.ID); got != domain.ProblemActive {
		t.Errorf("čerstvý active 10 h → %s, chcelo sa active (nebol kandidát)", got)
	}
	// audit: auto_stale (active→stale) + auto_no_recurrence (stale→resolved)
	if got := audit.count(); got != 2 {
		t.Fatalf("audit záznamov = %d, chcelo sa 2", got)
	}
}

// TestLifecycleSweepResolveWindowConfigurable — (b) knob mení okno: stale idle
// 2 h sa s oknom 1 h resolvne, s defaultom 168 h ostane stale (bez auditu).
func TestLifecycleSweepResolveWindowConfigurable(t *testing.T) {
	run := func(resolveAfter time.Duration) (domain.ProblemState, int) {
		p := sweepProblem("fp-stale-2h", domain.ProblemStale, 2*time.Hour)
		f := newFakeProblems()
		if err := f.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		f.sweepCandidates = []store.ProblemInstance{p}
		audit := &recordingAudit{}
		s := newTestSweep(f, audit, resolveAfter)
		if err := s.once(context.Background()); err != nil {
			t.Fatalf("once: %v", err)
		}
		return sweepState(t, f, p.ID), audit.count()
	}

	if st, n := run(time.Hour); st != domain.ProblemResolved || n != 1 {
		t.Errorf("okno 1 h: state=%s audit=%d, chcelo sa resolved/1", st, n)
	}
	if st, n := run(168 * time.Hour); st != domain.ProblemStale || n != 0 {
		t.Errorf("okno 168 h: state=%s audit=%d, chcelo sa stale/0 (2 h < okno)", st, n)
	}
}

// TestLifecycleSweepWritesAutoNoRecurrenceAudit — (c) sweep-resolve zapíše
// audit_log.mutation = auto_no_recurrence s formom systémového zápisu.
func TestLifecycleSweepWritesAutoNoRecurrenceAudit(t *testing.T) {
	p := sweepProblem("fp-stale-200h", domain.ProblemStale, 200*time.Hour)
	f := newFakeProblems()
	if err := f.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.sweepCandidates = []store.ProblemInstance{p}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)
	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}

	if audit.count() != 1 {
		t.Fatalf("audit záznamov = %d, chcelo sa 1", audit.count())
	}
	e := audit.entries[0]
	if e.Mutation != "auto_no_recurrence" {
		t.Errorf("mutation = %q, chcelo sa auto_no_recurrence", e.Mutation)
	}
	if e.Subject != "gnothective" {
		t.Errorf("subject = %q, chcelo sa gnothective (background worker)", e.Subject)
	}
	if e.Role != "system" {
		t.Errorf("role = %q, chcelo sa system", e.Role)
	}
	if e.Endpoint != "lifecycle-sweep" {
		t.Errorf("endpoint = %q, chcelo sa lifecycle-sweep", e.Endpoint)
	}
	if e.ID == (pgtype.UUID{}) {
		t.Errorf("audit ID nie je vyplnené (UUIDv7)")
	}
	if !e.Ts.Equal(sweepT0) {
		t.Errorf("audit ts = %s, chcelo sa %s", e.Ts, sweepT0)
	}
}

// TestLifecycleSweepMutedSticky — (d) muted je sticky: sweep ho neposunie ani
// keby bol medzi kandidátmi (NextStateWithin default vetva), žiadny UpdateState,
// žiadny audit.
func TestLifecycleSweepMutedSticky(t *testing.T) {
	p := sweepProblem("fp-muted", domain.ProblemMuted, 300*time.Hour)
	f := newFakeProblems()
	if err := f.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.sweepCandidates = []store.ProblemInstance{p}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)
	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}

	if got := sweepState(t, f, p.ID); got != domain.ProblemMuted {
		t.Errorf("muted → %s, chcelo sa muted (sticky, F-211)", got)
	}
	if audit.count() != 0 {
		t.Errorf("audit záznamov pre muted = %d, chcelo sa 0", audit.count())
	}
	if f.updates != 0 {
		t.Errorf("UpdateState volaní pre muted = %d, chcelo sa 0", f.updates)
	}
}

// TestLifecycleSweepResolvedTerminal — resolved je terminálny: sweep ho neposunie
// (OnRecurrence je jediná exit cesta, sweep ju nevolá) — žiadna regresia reopenu.
func TestLifecycleSweepResolvedTerminal(t *testing.T) {
	p := sweepProblem("fp-resolved", domain.ProblemResolved, 400*time.Hour)
	f := newFakeProblems()
	if err := f.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.sweepCandidates = []store.ProblemInstance{p}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)
	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}

	if got := sweepState(t, f, p.ID); got != domain.ProblemResolved {
		t.Errorf("resolved → %s, chcelo sa resolved (terminálny, sweep neotvára)", got)
	}
	if audit.count() != 0 {
		t.Errorf("audit záznamov pre resolved = %d, chcelo sa 0", audit.count())
	}
}

// TestLifecycleSweepMaintenanceGate — (g) maintenance gate (requirement #47): gate
// closed → sweep tick no-op (žiadny UpdateState, žiadny audit; stav ostane ako
// bol), rovnaký early-return ako recomputeTick (funnel_l4.go:184). gate open →
// sweep posunie stav + napíše audit (regresná istota, že gate bežný chod
// nezablokuje — nezostane uviaznutý).
func TestLifecycleSweepMaintenanceGate(t *testing.T) {
	// gate closed: kandidát, ktorý by sa inak posunul (active idle 80 h >= 72 h
	// → stale), ostane active; žiadny audit.
	t.Run("closed no-ops", func(t *testing.T) {
		p := sweepProblem("fp-80h-gate", domain.ProblemActive, 80*time.Hour)
		f := newFakeProblems()
		if err := f.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		f.sweepCandidates = []store.ProblemInstance{p}
		audit := &recordingAudit{}
		gate := newMaintenanceGate()
		gate.Set(true) // maintenance freeze
		s := newTestSweep(f, audit, 168*time.Hour)
		s.gate = gate

		if err := s.once(context.Background()); err != nil {
			t.Fatalf("once: %v", err)
		}
		if got := sweepState(t, f, p.ID); got != domain.ProblemActive {
			t.Errorf("gate closed: state=%s, chcelo sa active (no-op, bez UpdateState)", got)
		}
		if n := audit.count(); n != 0 {
			t.Errorf("gate closed: audit=%d, chcelo sa 0 (no-op)", n)
		}
	})

	// gate open (explicitne disabled): ten istý kandidát sa posunie (active 80 h
	// → stale) + napíše sa audit — gate nesmie bežný chod blokovať.
	t.Run("open proceeds", func(t *testing.T) {
		p := sweepProblem("fp-80h-run", domain.ProblemActive, 80*time.Hour)
		f := newFakeProblems()
		if err := f.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		f.sweepCandidates = []store.ProblemInstance{p}
		audit := &recordingAudit{}
		gate := newMaintenanceGate() // disabled = open
		s := newTestSweep(f, audit, 168*time.Hour)
		s.gate = gate

		if err := s.once(context.Background()); err != nil {
			t.Fatalf("once: %v", err)
		}
		if got := sweepState(t, f, p.ID); got != domain.ProblemStale {
			t.Errorf("gate open: state=%s, chcelo sa stale (sweep posunul)", got)
		}
		if n := audit.count(); n != 1 {
			t.Errorf("gate open: audit=%d, chcelo sa 1 (sweep posunul)", n)
		}
	})
}

// TestLifecycleSweepReactivationRace — TOCTOU race: kandidát je pri
// výbere `stale`, ale funnel OnRecurrence ho reaktivuje (→ active) SKÔR, ako
// sweep stihne písať. Guarded zápis podmieňuje stavom pozorovaným pri
// výbere kandidátov (WHERE state = expected) → prechod sa nekonal (RowsAffected 0),
// sweep (a) Neprepíše čerstvú reaktiváciu, (b) nenapíše falošný audit_log,
// (c) nevráti chybu. Interleaving simuloval deterministicky flipom fake stavu
// medzi listingom a once() — bez spánkov (rovnaký precedent ako sweepT0).
func TestLifecycleSweepReactivationRace(t *testing.T) {
	p := sweepProblem("fp-race", domain.ProblemStale, 200*time.Hour)
	f := newFakeProblems()
	if err := f.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// Listing je SNAPSHOT pred reaktiváciou: kandidát prichádza so State=stale
	// (sweep nad ním rozhoduje NextStateWithin → resolved).
	f.sweepCandidates = []store.ProblemInstance{p}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)

	// Interleaving (simulácia OnRecurrence): po vytvoreni sweepu, PRED guarded
	// zápisom sa inštancia v store reaktivuje na active.
	if err := f.UpdateState(context.Background(), p.ID, string(domain.ProblemActive)); err != nil {
		t.Fatalf("simulácia reaktivácie (OnRecurrence): %v", err)
	}

	// Guard mismatch → skip: žiadna chyba (sweep crash-nesmie, info log o
	// preskočení ide do discardLogger — úspech=nevybuchne).
	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}
	if got := sweepState(t, f, p.ID); got != domain.ProblemActive {
		t.Errorf("reaktivovaný kandidát → %s, chcelo sa active (guard nesmie prepísať recidívu)", got)
	}
	if n := audit.count(); n != 0 {
		t.Errorf("audit záznamov = %d, chcelo sa 0 (prechod sa nekonal → žiadny falošný audit)", n)
	}
}

// TestLifecycleSweepReactivationRaceGuardStillWrites — kontrol-verzia (istota
// proti regresii #139): guard presakuje IBA pri skutočnej zmene stavu. Ten istý
// setup BEZ reaktivácie (žiadny flip) → guard sa zhoduje a sweep zápis vykoná
// ako predtým: stav resolved + 1 audit záznam. Bráni regresii
// "guard preskočí vždy" (chránený zápis by bol na nič).
func TestLifecycleSweepReactivationRaceGuardStillWrites(t *testing.T) {
	p := sweepProblem("fp-race-ok", domain.ProblemStale, 200*time.Hour)
	f := newFakeProblems()
	if err := f.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	f.sweepCandidates = []store.ProblemInstance{p}
	audit := &recordingAudit{}
	s := newTestSweep(f, audit, 168*time.Hour)
	// ŽIADNY flip — stav v store sa nezmienil → guard (expected=stale) sedí.

	if err := s.once(context.Background()); err != nil {
		t.Fatalf("once: %v", err)
	}
	if got := sweepState(t, f, p.ID); got != domain.ProblemResolved {
		t.Errorf("stale 200 h bez zásahu → %s, chcelo sa resolved (guard match musí písať)", got)
	}
	if n := audit.count(); n != 1 {
		t.Errorf("audit záznamov = %d, chcelo sa 1 (prechod sa konal → audit musí byť)", n)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
