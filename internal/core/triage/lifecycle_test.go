// requirement lifecycle — testy čistej logiky bez DB (requirement AK
// "reopen zachová first_seen+recurrence"; F-206 staleness −0,2/deň
// cap −0,6; §2.4b stavový priestor; F-211 mute).
//
// Hranice sa počítajú z pevnej pečiatky lcT0 a z presných dĺžok
// (72 * time.Hour, 7 * 24 * time.Hour) — žiadne násobenie "od oka"
// (pitfall note: unit-doubling v časových helperoch falošne posúva hranice).
package triage

import (
	"math"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// lcT0 — pevný "teraz" pre lifecycle testy (deterministické, bez wall clocku).
var lcT0 = time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

// lcAgo — pečiatka offset dozadu od lcT0 (presná dĺžka, bez násobenia).
func lcAgo(d time.Duration) time.Time { return lcT0.Add(-d) }

// TestLifecycleConstants — konštanty sú viazané dokumentom (§2.4b
// §4.1, F-206/E3). Ich zmena znamená zmenu dokumentu, preto ju chytí test.
func TestLifecycleConstants(t *testing.T) {
	if StaleAfter != 72*time.Hour {
		t.Errorf("StaleAfter = %v, očakávaných 72 h (docs/02 §2.4b)", StaleAfter)
	}
	if ResolveAfter != 7*24*time.Hour {
		t.Errorf("ResolveAfter = %v, očakávaných 7 dní (docs/02 §2.4b)", ResolveAfter)
	}
	if StalenessGrace != 72*time.Hour {
		t.Errorf("StalenessGrace = %v, očakávaných 72 h (F-206)", StalenessGrace)
	}
	if StalenessPerDay != 0.2 {
		t.Errorf("StalenessPerDay = %v, očakávaných 0,2 (F-206)", StalenessPerDay)
	}
	if StalenessCap != 0.6 {
		t.Errorf("StalenessCap = %v, očakávaných 0,6 (F-206/E3)", StalenessCap)
	}
}

// TestNextStateTimeTransitions — časom riadené hrany, hranice (inkluzívne),
// terminalita resolved a "čas nemení muted" (F-211).
func TestNextStateTimeTransitions(t *testing.T) {
	tests := []struct {
		name     string
		state    domain.ProblemState
		lastSeen time.Time
		want     domain.ProblemState
	}{
		{"active 71 h — zostáva active", domain.ProblemActive, lcAgo(71 * time.Hour), domain.ProblemActive},
		{"active tesne pred hranicou (71h59m)", domain.ProblemActive, lcAgo(71*time.Hour + 59*time.Minute), domain.ProblemActive},
		{"active presne 72 h — už stale (hranica inkluzívna)", domain.ProblemActive, lcAgo(72 * time.Hour), domain.ProblemStale},
		{"active 72h+1s — stale", domain.ProblemActive, lcAgo(72*time.Hour + time.Second), domain.ProblemStale},
		// jeden krok na volanie: 8-dňová neaktivita nepreskočí na resolved
		{"active 8 dní — jeden krok = stale (žiadny preskok)", domain.ProblemActive, lcAgo(8 * 24 * time.Hour), domain.ProblemStale},

		{"stale čerstvý (1 h) — zostáva stale", domain.ProblemStale, lcAgo(1 * time.Hour), domain.ProblemStale},
		{"stale 6d23h — ešte stale", domain.ProblemStale, lcAgo(6*24*time.Hour + 23*time.Hour), domain.ProblemStale},
		{"stale presne 7 dní — už resolved (hranica)", domain.ProblemStale, lcAgo(7 * 24 * time.Hour), domain.ProblemResolved},
		{"stale 7 dní+1s — resolved", domain.ProblemStale, lcAgo(7*24*time.Hour + time.Second), domain.ProblemResolved},
		{"stale 30 dní — resolved", domain.ProblemStale, lcAgo(30 * 24 * time.Hour), domain.ProblemResolved},

		// muted mení operátor (ack), nie čas (F-211)
		{"muted 30 dní — bez zmeny (F-211)", domain.ProblemMuted, lcAgo(30 * 24 * time.Hour), domain.ProblemMuted},
		{"muted čerstvý — bez zmeny", domain.ProblemMuted, lcAgo(time.Minute), domain.ProblemMuted},
		// resolved je terminálny — jediná exit cesta je recidíva (OnRecurrence)
		{"resolved 30 dní — terminálny (bez reopen)", domain.ProblemResolved, lcAgo(30 * 24 * time.Hour), domain.ProblemResolved},
		{"resolved čerstvý — terminálny", domain.ProblemResolved, lcAgo(time.Minute), domain.ProblemResolved},

		// neznámy stav: defenzíva, nič neprepisovať
		{"neznámy stav sa nemení", domain.ProblemState("bogus"), lcAgo(30 * 24 * time.Hour), domain.ProblemState("bogus")},

		// budúci lastSeen (hodinový skew) → idle je záporný, žiadny prechod
		{"active s lastSeen v budúcnosti — bez prechodu", domain.ProblemActive, lcT0.Add(time.Hour), domain.ProblemActive},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NextState(tc.state, tc.lastSeen, lcT0); got != tc.want {
				t.Fatalf("NextState(%s, lastSeen=%s, now=%s) = %s, chcelo sa %s",
					tc.state, tc.lastSeen.Format(time.RFC3339), lcT0.Format(time.RFC3339), got, tc.want)
			}
		})
	}
}

// TestNextStateChainReachesResolved — reťazec active→stale→resolved z
// §2.4b: 8-dňový problém je po dvoch tikaniach sweepu (dve volania)
// resolved. Zachytáva, že single-step dizajn nemá slepú uličku — stale nie je
// konečný stav.
func TestNextStateChainReachesResolved(t *testing.T) {
	lastSeen := lcAgo(8 * 24 * time.Hour)
	s := NextState(domain.ProblemActive, lastSeen, lcT0)
	if s != domain.ProblemStale {
		t.Fatalf("1. krok = %s, chcelo sa stale", s)
	}
	if s2 := NextState(s, lastSeen, lcT0.Add(time.Minute)); s2 != domain.ProblemResolved {
		t.Fatalf("2. krok = %s, chcelo sa resolved", s2)
	}
}

// TestNextStateWithinResolveWindow — stale → resolved okno je parameter
// (CR-135-1, GNOT_TRIAGE_RESOLVE_AFTER): kratšie okno (1 h) resolvne
// skôr, dlhšie (168 h) neskôr. active → stale ostáva viazané na StaleAfter (72 h)
// — resolveAfter ho neovplyvňuje (task: "keep active→stale @72h as-is").
func TestNextStateWithinResolveWindow(t *testing.T) {
	now := lcT0
	cases := []struct {
		name         string
		state        domain.ProblemState
		idle         time.Duration
		resolveAfter time.Duration
		want         domain.ProblemState
	}{
		{"stale 2 h / okno 1 h — resolved (okno kratšie)", domain.ProblemStale, 2 * time.Hour, time.Hour, domain.ProblemResolved},
		{"stale 2 h / okno 168 h — stale (okno default)", domain.ProblemStale, 2 * time.Hour, 168 * time.Hour, domain.ProblemStale},
		{"stale 200 h / okno 168 h — resolved (default 7 d)", domain.ProblemStale, 200 * time.Hour, 168 * time.Hour, domain.ProblemResolved},
		{"stale 7 d / okno 168 h — resolved (hranica inkluzívna)", domain.ProblemStale, 7 * 24 * time.Hour, 168 * time.Hour, domain.ProblemResolved},
		// active → stale sa riadi StaleAfter, nie resolveAfter
		{"active 80 h / okno 1 h — stale (nie resolved)", domain.ProblemActive, 80 * time.Hour, time.Hour, domain.ProblemStale},
		{"active 10 h / okno 168 h — active (ešte pod 72 h)", domain.ProblemActive, 10 * time.Hour, 168 * time.Hour, domain.ProblemActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NextStateWithin(tc.state, now.Add(-tc.idle), now, tc.resolveAfter)
			if got != tc.want {
				t.Fatalf("NextStateWithin(%s, idle=%s, resolveAfter=%s) = %s, chcelo sa %s",
					tc.state, tc.idle, tc.resolveAfter, got, tc.want)
			}
		})
	}
}

// TestStalenessPenalty — F-206/E3: nula do 72 h, potom 0,2/deň lineárne,
// aditívne (bez schodov), cap 0,6.
func TestStalenessPenalty(t *testing.T) {
	tests := []struct {
		name       string
		lastChange time.Time
		want       float64
	}{
		{"čerstvá zmena = 0", lcT0, 0},
		{"tesne pred 72 h = 0", lcAgo(71*time.Hour + 59*time.Minute), 0},
		{"presne 72 h = 0 (penalita až PO 72 h)", lcAgo(72 * time.Hour), 0},
		{"72h+1s = 0,2/86400 (lineárny rozbeh)", lcAgo(72*time.Hour + time.Second), 0.2 / 86400.0},
		{"73 h = 0,2·(1/24) (1 h za oknom)", lcAgo(73 * time.Hour), 0.2 * (1.0 / 24.0)},
		{"96 h = 0,2 (1 deň za oknom)", lcAgo(96 * time.Hour), 0.2},
		{"120 h = 0,4 (2 dni za oknom)", lcAgo(120 * time.Hour), 0.4},
		{"144 h = 0,6 (3 dni = presne cap)", lcAgo(144 * time.Hour), 0.6},
		{"72h + 10 dní = cap 0,6", lcAgo(72*time.Hour + 10*24*time.Hour), 0.6},
		{"30 dní = cap 0,6", lcAgo(30 * 24 * time.Hour), 0.6},
		{"lastChange v budúcnosti = 0 (skew)", lcT0.Add(5 * time.Hour), 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StalenessPenalty(tc.lastChange, lcT0)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("StalenessPenalty(lastChange=%s) = %.12f, chcelo sa %.12f",
					tc.lastChange.Format(time.RFC3339), got, tc.want)
			}
			if got < 0 || got > StalenessCap {
				t.Fatalf("penalita %.12f mimo rozsahu 0..%v", got, StalenessCap)
			}
		})
	}
}

// TestOnRecurrenceReopenPreservesHistory — AK requirement
// reopen zachová first_seen a recurrence_count (neresetuje ich), len
// incrementuje; §2.4b resolved→active (regresia) a stale→active
// ("prebudenie").
func TestOnRecurrenceReopenPreservesHistory(t *testing.T) {
	first := lcAgo(30 * 24 * time.Hour)
	change := lcAgo(5 * 24 * time.Hour)

	for _, st := range []domain.ProblemState{domain.ProblemResolved, domain.ProblemStale, domain.ProblemActive} {
		t.Run(string(st)+" — reopen na active", func(t *testing.T) {
			in := ProblemSnapshot{
				State:      st,
				FirstSeen:  first,
				LastSeen:   lcAgo(24 * time.Hour),
				LastChange: change,
				Recurrence: 7,
			}
			got := OnRecurrence(in, false, lcT0)

			if got.State != domain.ProblemActive {
				t.Errorf("state = %s, chcelo sa active", got.State)
			}
			if !got.FirstSeen.Equal(first) {
				t.Errorf("first_seen zmenený (%s → %s) — AK vyžaduje zachovanie",
					first.Format(time.RFC3339), got.FirstSeen.Format(time.RFC3339))
			}
			if got.Recurrence != 8 {
				t.Errorf("recurrence = %d, chcelo sa 8 (increment, nie reset — AK)", got.Recurrence)
			}
			if !got.LastSeen.Equal(lcT0) {
				t.Errorf("last_seen = %s, chcelo sa now", got.LastSeen.Format(time.RFC3339))
			}
			if !got.LastChange.Equal(change) {
				t.Errorf("last_change = %s, pri changed=false malo ostať %s (kotva F-206)",
					got.LastChange.Format(time.RFC3339), change.Format(time.RFC3339))
			}
		})
	}
}

// TestOnRecurrenceChangedMovesAnchor — kotvu staleness posúva len zmena
// severity/anchorov (rozhodnutie volajúceho, F-206); tým je zaručené, že
// rekurentný "bez zmeny" problém penalite neunikne.
func TestOnRecurrenceChangedMovesAnchor(t *testing.T) {
	in := ProblemSnapshot{
		State:      domain.ProblemResolved,
		FirstSeen:  lcAgo(30 * 24 * time.Hour),
		LastSeen:   lcAgo(10 * 24 * time.Hour),
		LastChange: lcAgo(10 * 24 * time.Hour),
		Recurrence: 3,
	}
	got := OnRecurrence(in, true, lcT0)
	if !got.LastChange.Equal(lcT0) {
		t.Fatalf("last_change = %s, pri changed=true malo byť now", got.LastChange.Format(time.RFC3339))
	}
	if !got.FirstSeen.Equal(in.FirstSeen) {
		t.Errorf("first_seen sa nesmie meniť ani pri zmene (AK)")
	}
	if got.Recurrence != 4 {
		t.Errorf("recurrence = %d, chcelo sa 4", got.Recurrence)
	}
	// posunutá kotva = nulová penalita; o 96 h neskôr = 0,2 — overuje, že
	// rovnakú (zdieľanú) funkciu spotrebuje aj requirement S3
	if p := StalenessPenalty(got.LastChange, lcT0); p != 0 {
		t.Errorf("penalita po zmene = %v, chcelo sa 0", p)
	}
	if p := StalenessPenalty(got.LastChange, lcT0.Add(96*time.Hour)); math.Abs(p-0.2) > 1e-9 {
		t.Errorf("penalita 96 h po zmene = %v, chcelo sa 0,2", p)
	}
}

// TestOnRecurrenceMutedStaysMuted — mute je operátorské rozhodnutie (F-211):
// recidíva utíšenie neruší ani problém neotvorí, len posunie históriu.
// Ukončenie mute = expirácia ack / re-arm, čo robí volajúci (§2.4b).
func TestOnRecurrenceMutedStaysMuted(t *testing.T) {
	in := ProblemSnapshot{
		State:      domain.ProblemMuted,
		FirstSeen:  lcAgo(9 * 24 * time.Hour),
		LastSeen:   lcAgo(2 * 24 * time.Hour),
		LastChange: lcAgo(2 * 24 * time.Hour),
		Recurrence: 11,
	}
	got := OnRecurrence(in, true, lcT0)
	if got.State != domain.ProblemMuted {
		t.Fatalf("state = %s, muted sa recidívou nemení (F-211)", got.State)
	}
	if got.Recurrence != 12 {
		t.Errorf("recurrence = %d, chcelo sa 12 (história sa počíta aj pod mute)", got.Recurrence)
	}
	if !got.LastSeen.Equal(lcT0) {
		t.Errorf("last_seen = %s, posúva sa aj pod mute", got.LastSeen.Format(time.RFC3339))
	}
}

// TestOnRecurrencePureFunction — hodnotová semantika: vstup sa nemutuje
// (volajúci drží perzistentný snapshot a porovnáva ho s výsledkom).
func TestOnRecurrencePureFunction(t *testing.T) {
	in := ProblemSnapshot{
		State:      domain.ProblemResolved,
		FirstSeen:  lcAgo(4 * 24 * time.Hour),
		LastSeen:   lcAgo(4 * 24 * time.Hour),
		LastChange: lcAgo(4 * 24 * time.Hour),
		Recurrence: 2,
	}
	before := in
	_ = OnRecurrence(in, true, lcT0)
	if in != before {
		t.Fatalf("OnRecurrence mutuje vstup: %+v vs %+v", in, before)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
