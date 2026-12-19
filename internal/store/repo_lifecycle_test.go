// requirement lifecycle perzistencia — DB testy nad problem_instance a
// stĺpcami migrácie 000019: kotva last_change, doména UpdateState, výber
// sweep kandidátov na hraniciach a reopen perzistencia
// (AK requirement: "reopen zachová first_seen+recurrence").
//
// Čistá logika (NextState / StalenessPenalty / OnRecurrence) je testovaná bez
// DB v internal/core/triage/lifecycle_test.go — tu sa overuje len to, čo vie
// len Postgres: COALESCE sémantika, doména stavu, hranice dopytu a to, že
// Update cestou reopen nestráca históriu. Vrstvenie (§4.5): store_test
// neimportuje core, preto reopen zostavujeme ručne z tých istých pravidiel.
//
// Hraničné časy sú odvodené od jedného `now` a z presných dĺžok
// (72 * time.Hour, 7 * 24 * time.Hour) — testTime() krája na mikrosekundy,
// takže porovnanie <= na hranici je exaktne rozhodnuteľné (pitfall note).
package store_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// lcFp — unikátny fingerprint (každý test vlastné riadky, listy sú potom
// deterministické aj pri zdieľanom pooli).
func lcFp(label string) string { return "fp-" + label + "-" + store.NewID().String() }

// lcCreate — vloží problem_instance a zlyhá test pri chybe (helper testu).
func lcCreate(ctx context.Context, t *testing.T, repos store.Repos, p store.ProblemInstance) store.ProblemInstance {
	t.Helper()
	if err := repos.Problems.Create(ctx, p); err != nil {
		t.Fatalf("create problem_instance: %v", err)
	}
	return p
}

// TestProblemLifecycleColumns — stĺpce 000019: last_change kotva (NULL cesta =
// first_seen, rovnako ako backfill migrácie), priority_score NULL-able.
func TestProblemLifecycleColumns(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		t0 := testTime(0)
		change := testTime(2 * time.Hour)
		score := 0.77

		// (a) bez LastChange a bez skóre: kotva := first_seen, skóre NULL.
		a := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("lc-a"),
			FirstSeen: t0, LastSeen: t0, RecurrenceCount: 1, State: "active",
		})
		gotA, err := repos.Problems.Get(ctx, a.ID)
		if err != nil {
			return fmt.Errorf("get (a): %w", err)
		}
		timeEq(t, "problem.last_change default = first_seen", gotA.LastChange, t0)
		if gotA.PriorityScore != nil {
			return fmt.Errorf("problem.priority_score = %v, pri nevyplnenom skóre mal byť NULL", *gotA.PriorityScore)
		}

		// (b) s kotvou aj skóre: round-trip oboch stĺpcov.
		b := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("lc-b"),
			FirstSeen: t0, LastSeen: t0, RecurrenceCount: 1, State: "active",
			LastChange: change, PriorityScore: &score,
		})
		gotB, err := repos.Problems.Get(ctx, b.ID)
		if err != nil {
			return fmt.Errorf("get (b): %w", err)
		}
		timeEq(t, "problem.last_change (vstup)", gotB.LastChange, change)
		if gotB.PriorityScore == nil || *gotB.PriorityScore != 0.77 {
			return fmt.Errorf("problem.priority_score = %v, chcelo sa 0.77", gotB.PriorityScore)
		}

		// (c) Update s nulovým LastChange kotvu NEMAZI a nezmladi (COALESCE).
		upd := gotB
		upd.LastSeen = testTime(time.Hour)
		upd.RecurrenceCount = 2
		upd.LastChange = time.Time{}
		if err := repos.Problems.Update(ctx, upd); err != nil {
			return fmt.Errorf("update bez last_change: %w", err)
		}
		after, err := repos.Problems.Get(ctx, b.ID)
		if err != nil {
			return fmt.Errorf("get po (c): %w", err)
		}
		timeEq(t, "problem.last_change po Update bez kotvy", after.LastChange, change)
		timeEq(t, "problem.last_seen po (c)", after.LastSeen, upd.LastSeen)

		// (d) Update s kotvou ju posunie; skóre sa prepíše hodnotou modelu
		// (nil = NULL, rovnaká sémantika ako severity_median).
		esc := after
		esc.PriorityScore = nil
		esc.LastChange = testTime(3 * time.Hour)
		if err := repos.Problems.Update(ctx, esc); err != nil {
			return fmt.Errorf("update s kotvou: %w", err)
		}
		moved, err := repos.Problems.Get(ctx, b.ID)
		if err != nil {
			return fmt.Errorf("get po (d): %w", err)
		}
		timeEq(t, "problem.last_change po posunutí", moved.LastChange, esc.LastChange)
		if moved.PriorityScore != nil {
			return fmt.Errorf("problem.priority_score = %v, po prepísaní nil mal byť NULL", *moved.PriorityScore)
		}
		return nil
	})
}

// TestProblemLifecycleUpdateState — UpdateState prepíše iba state, platná
// doména aktívna (zrkadlo CHECK z 000002 + domain.ProblemState), neplatný
// reťazec = chyba volajúceho pred SQL (nie ErrNotFound, tx zostáva platná).
func TestProblemLifecycleUpdateState(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		p := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("lc-state"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "active",
		})

		for _, want := range []string{"stale", "resolved", "muted", "active"} {
			if err := repos.Problems.UpdateState(ctx, p.ID, want); err != nil {
				return fmt.Errorf("update state %s: %w", want, err)
			}
			got, err := repos.Problems.Get(ctx, p.ID)
			if err != nil {
				return fmt.Errorf("get po state %s: %w", want, err)
			}
			eq(t, "problem.state po UpdateState", got.State, want)
		}

		// UpdateState mení iba state: žiadny iný stĺpec sa nepohol — kotvu
		// last_change menuje len zmena obsahu, nie zmena stavu (F-206).
		got, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get (kontrola): %w", err)
		}
		timeEq(t, "problem.last_seen sa nepohol", got.LastSeen, now)
		timeEq(t, "problem.last_change sa nepohol", got.LastChange, now)
		eq(t, "problem.recurrence_count sa nepohol", got.RecurrenceCount, int32(1))

		// neplatný stav: chyba volajúceho, nie not-found; transakcia žije ďalej
		badErr := repos.Problems.UpdateState(ctx, p.ID, "bogus")
		if badErr == nil {
			return errors.New("update state na neplatný reťazec mal zlyhať")
		}
		if !strings.Contains(badErr.Error(), "invalid state") {
			return fmt.Errorf("chyba neobsahuje 'invalid state': %v", badErr)
		}
		if errors.Is(badErr, store.ErrNotFound) {
			return fmt.Errorf("neplatný stav nie je not-found: %v", badErr)
		}
		// tx je po odmietnutom pokuse stále použiteľná (validácia prebehla pred SQL)
		if err := repos.Problems.UpdateState(ctx, p.ID, "stale"); err != nil {
			return fmt.Errorf("update state po odmietnutom pokuse: %w", err)
		}

		// neznámy id = ErrNotFound (jediný not-found jazyk naprieč repository)
		notFound(t, "update state neznámy id", repos.Problems.UpdateState(ctx, store.NewID(), "stale"))
		return nil
	})
}

// TestProblemLifecycleUpdateStateGuarded — chránený (CAS) zápis state pre
// lifecycle sweep (TOCTOU): UPDATE... WHERE id AND state =
// expected. mismatch (recidíva medzi listingom a zápisom) aj neznáme ID znamenajú
// "prechod sa nekonal" → (false, nil), NIE ErrNotFound; neplatný stav je chyba
// volajúceho PRED SQL (rovnaká sémantika ako UpdateState, tx zostáva platná).
// Subtesty majú vlastnú withTx (izolácia + rollback, precedens main_test.go:348).
func TestProblemLifecycleUpdateStateGuarded(t *testing.T) {
	// (a) match: DB stav = expected → zápis prebehne, stav v DB sa zmení.
	t.Run("match", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			now := testTime(0)
			p := lcCreate(ctx, t, repos, store.ProblemInstance{
				ID: store.NewID(), Fingerprint: lcFp("lc-guard-match"),
				FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "stale",
			})
			updated, err := repos.Problems.UpdateStateGuarded(ctx, p.ID, "stale", "resolved")
			if err != nil {
				return fmt.Errorf("guarded update (match): %w", err)
			}
			eq(t, "guarded (match) updated", updated, true)
			got, err := repos.Problems.Get(ctx, p.ID)
			if err != nil {
				return fmt.Errorf("get po guarded match: %w", err)
			}
			eq(t, "problem.state po guarded match", got.State, "resolved")
			return nil
		})
	})

	// (b) mismatch: DB má active (reaktivácia), sweep čakal stale → (false, nil)
	// bez chyby a stav ostáva NEDOTKNUTÝ — čerstvá recidíva sa nesmie prepísať.
	t.Run("mismatch", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			now := testTime(0)
			p := lcCreate(ctx, t, repos, store.ProblemInstance{
				ID: store.NewID(), Fingerprint: lcFp("lc-guard-mismatch"),
				FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "active",
			})
			updated, err := repos.Problems.UpdateStateGuarded(ctx, p.ID, "stale", "resolved")
			if err != nil {
				return fmt.Errorf("guarded update (mismatch) musí byť bez chyby: %w", err)
			}
			eq(t, "guarded (mismatch) updated", updated, false)
			got, err := repos.Problems.Get(ctx, p.ID)
			if err != nil {
				return fmt.Errorf("get po guarded mismatch: %w", err)
			}
			eq(t, "problem.state po guarded mismatch (nedotknutý)", got.State, "active")
			return nil
		})
	})

	// (c) neznáme ID: RowsAffected 0 má rovnaký význam ako mismatch → (false,
	// nil), nie ErrNotFound (jediný not-found jazyk tu vedome neplatí — spec #139).
	t.Run("unknown id", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			updated, err := repos.Problems.UpdateStateGuarded(ctx, store.NewID(), "stale", "resolved")
			if err != nil {
				// akákoľvek chyba (ErrNotFound nevynímajúc) je porušenie kontraktu
				return fmt.Errorf("neznáme ID musí byť (false, nil) nie chyba: %w", err)
			}
			eq(t, "guarded (unknown id) updated", updated, false)
			return nil
		})
	})

	// (d) neplatný stav: chyba volajúceho pred SQL (obe strany — expected aj
	// cieľový); tx po odmietnutom pokuse žije ďalej (rovnako ako UpdateState test).
	t.Run("invalid state", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			now := testTime(0)
			p := lcCreate(ctx, t, repos, store.ProblemInstance{
				ID: store.NewID(), Fingerprint: lcFp("lc-guard-bogus"),
				FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "stale",
			})
			badExpected, err := repos.Problems.UpdateStateGuarded(ctx, p.ID, "bogus", "resolved")
			if badExpected || err == nil {
				return fmt.Errorf("neplatný expected musí byť chyba (false, err), got (%v, %v)", badExpected, err)
			}
			if !strings.Contains(err.Error(), "invalid expected state") {
				return fmt.Errorf("chyba expected neobsahuje 'invalid expected state': %v", err)
			}
			badTarget, err := repos.Problems.UpdateStateGuarded(ctx, p.ID, "stale", "bogus")
			if badTarget || err == nil {
				return fmt.Errorf("neplatný cieľový stav musí byť chyba (false, err), got (%v, %v)", badTarget, err)
			}
			if !strings.Contains(err.Error(), "invalid state") {
				return fmt.Errorf("chyba cieľového stavu neobsahuje 'invalid state': %v", err)
			}
			// validácia prebehla pred SQL → tx je po odmietnutých pokusoch platná
			updated, err := repos.Problems.UpdateStateGuarded(ctx, p.ID, "stale", "resolved")
			if err != nil || !updated {
				return fmt.Errorf("guarded update po odmietnutom pokuse musí prejsť, got (%v, %v)", updated, err)
			}
			return nil
		})
	})
}

// TestProblemLifecycleSweepCandidates — hranice výberu (§2.4b)
// active + last_seen <= now−72 h, stale + last_seen <= now−7 dní. Hranica je
// inkluzívna — inak by sa s triage.NextState o jedno tikanie nezhodovala.
// Muted a resolved nie sú kandidátmi nikdy (F-211, terminalita resolved).
func TestProblemLifecycleSweepCandidates(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		type tc struct {
			state string
			idle  time.Duration
			want  bool
		}
		cases := []tc{
			{"active", 0, false},
			{"active", 71 * time.Hour, false},
			{"active", 72 * time.Hour, true},
			{"active", 72*time.Hour + time.Second, true},
			{"active", 8 * 24 * time.Hour, true},
			{"stale", 1 * time.Hour, false},
			{"stale", 6*24*time.Hour + 23*time.Hour, false},
			{"stale", 7 * 24 * time.Hour, true},
			{"stale", 30 * 24 * time.Hour, true},
			{"muted", 30 * 24 * time.Hour, false},
			{"resolved", 30 * 24 * time.Hour, false},
		}

		type candidate struct {
			id   string
			idle time.Duration
		}
		want := make([]candidate, 0, len(cases))
		for i, c := range cases {
			ts := now.Add(-c.idle)
			p := lcCreate(ctx, t, repos, store.ProblemInstance{
				ID: store.NewID(), Fingerprint: fmt.Sprintf("fp-lc-sweep-%d-%s", i, store.NewID().String()),
				FirstSeen: ts, LastSeen: ts, RecurrenceCount: 1, State: c.state,
			})
			if c.want {
				want = append(want, candidate{id: p.ID.String(), idle: c.idle})
			}
		}

		got, err := repos.Problems.ListLifecycleSweepCandidates(ctx, now, 7*24*time.Hour)
		if err != nil {
			return fmt.Errorf("list sweep candidates: %w", err)
		}
		if len(got) != len(want) {
			return fmt.Errorf("sweep kandidáti = %d, chcelo sa %d", len(got), len(want))
		}
		// ORDER BY last_seen ASC → najdlhšia nečinnosť prvá; poradie je dané
		// last_seen, nie stavom (stale 30 dní predíde active 8 dní).
		sort.Slice(want, func(i, j int) bool { return want[i].idle > want[j].idle })
		for i, w := range want {
			if got[i].ID.String() != w.id {
				return fmt.Errorf("sweep kandidát [%d] = %s, chcelo sa %s (poradie podľa last_seen)", i, got[i].ID.String(), w.id)
			}
		}
		return nil
	})
}

// TestProblemReopenPersistence — reopen (recidíva) perzistenciou cez
// existujúce Update: state → active, recurrence_count + 1, last_seen = now,
// ZACHOVANÉ first_seen aj last_change (changed=false). AK requirement
// + §2.4b (regresia, história sa nemaže).
//
// Zostavenie polí je tu ručná kópia pravidiel triage.OnRecurrence — store_test
// nesmie importovať core (§4.5); identitu pravidiel držia konštanty a
// testy oboch vrstiev na rovnakých hraniciach.
func TestProblemReopenPersistence(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		firstSeen := now.Add(-30 * 24 * time.Hour)
		lastChange := now.Add(-5 * 24 * time.Hour)

		p := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("lc-reopen"),
			FirstSeen: firstSeen, LastSeen: firstSeen, LastChange: lastChange,
			RecurrenceCount: 7, SeverityMedian: store.Text("high"),
			State:   "resolved",
			Anchors: []byte(`[{"type":"host","value":"gw-1"}]`),
		})
		before, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get pred reopen: %w", err)
		}
		timeEq(t, "problem.last_change pred reopen", before.LastChange, lastChange)

		reopened := before
		reopened.State = "active"
		reopened.RecurrenceCount = before.RecurrenceCount + 1
		reopened.LastSeen = now
		// FirstSeen a LastChange sa nemenili (recidíva bez zmeny severity/anchorov)
		if err := repos.Problems.Update(ctx, reopened); err != nil {
			return fmt.Errorf("update reopen: %w", err)
		}

		after, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po reopen: %w", err)
		}
		timeEq(t, "problem.first_seen po reopen (AK: zachovaný)", after.FirstSeen, firstSeen)
		eq(t, "problem.recurrence_count po reopen (AK: +1)", after.RecurrenceCount, int32(8))
		eq(t, "problem.state po reopen", after.State, "active")
		timeEq(t, "problem.last_seen po reopen", after.LastSeen, now)
		timeEq(t, "problem.last_change po reopen (bez zmeny obsahu)", after.LastChange, lastChange)
		eq(t, "problem.fingerprint sa nemení", after.Fingerprint, p.Fingerprint)

		// reopen + ZMENA severity/anchorov (changed=true): kotva ide za now,
		// inak by F-206 penalita pri eskalácii nikdy nenabehla.
		esc := after
		esc.SeverityMedian = store.Text("critical")
		esc.Anchors = []byte(`[{"type":"host","value":"gw-1"},{"type":"ip","value":"10.0.0.1"}]`)
		esc.LastChange = now
		esc.RecurrenceCount = after.RecurrenceCount + 1
		esc.LastSeen = now
		if err := repos.Problems.Update(ctx, esc); err != nil {
			return fmt.Errorf("update eskalácia: %w", err)
		}
		moved, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po eskalácii: %w", err)
		}
		timeEq(t, "problem.last_change po zmene severity", moved.LastChange, now)
		timeEq(t, "problem.first_seen po eskalácii (AK: stále zachovaný)", moved.FirstSeen, firstSeen)
		eq(t, "problem.recurrence_count po eskalácii", moved.RecurrenceCount, int32(9))
		return nil
	})
}

// TestProblemListByStates — viacstavový výber pre digest agregát (requirement S6).
// Overuje TRI veci, ktoré vie len Postgres: (a) `resolved` sa do výberu
// NEDOSTANE (E3 — vylúčený z digestu), (b) viac stavov naraz
// funguje jedným dopytom, (c) neznámy stav je fail-loud chyba, nie prázdny
// výsledok (ticho by v digeste chýbala kopa).
func TestProblemListByStates(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		open := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("digest-active"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "active",
		})
		stale := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("digest-stale"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 2, State: "stale",
		})
		muted := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("digest-muted"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 3, State: "muted",
		})
		resolved := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("digest-resolved"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 4, State: "resolved",
		})

		got, err := repos.Problems.ListByStates(ctx, []string{"active", "stale", "muted"}, 100)
		if err != nil {
			return fmt.Errorf("list by states: %w", err)
		}
		seen := make(map[string]bool, len(got))
		for _, p := range got {
			seen[p.ID.String()] = true
		}
		for label, id := range map[string]string{
			"active": open.ID.String(), "stale": stale.ID.String(), "muted": muted.ID.String(),
		} {
			if !seen[id] {
				return fmt.Errorf("stav %s chýba vo výbere digestu", label)
			}
		}
		if seen[resolved.ID.String()] {
			return fmt.Errorf("resolved musí byť z výberu VYLÚČENÝ (docs/02:316 E3)")
		}

		// Neznámy stav = fail-loud (žiadny tichý prázdny výsledok).
		if _, err := repos.Problems.ListByStates(ctx, []string{"bogus"}, 10); err == nil {
			return fmt.Errorf("neznámy stav musí byť chyba")
		}
		// Prázdny zoznam stavov = prázdny výsledok, žiadny dopyt do DB.
		empty, err := repos.Problems.ListByStates(ctx, nil, 10)
		if err != nil {
			return fmt.Errorf("prázdny zoznam stavov: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny zoznam stavov musí dať prázdny výsledok, got %d", len(empty))
		}
		return nil
	})
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S6: ListByStates — resolved vylúčené z digestu, fail-loud neznámy stav)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: TestProblemLifecycleSweepCandidates — resolve vetva cez resolveAfter parameter; hranica 7 dní zachovaná explicitným resolveAfter=7*24h)
// Generated/modified by AI Kilo, used model litellm/glm-5.3
