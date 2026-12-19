// requirement L4 perzistencia — DB testy percentilovej populácie a
// zápisu priority_score nad problem_instance (stĺpce migrácie 000019).
//
// Čistá logika (Score / AssignBands / Band) je testovaná bez DB v
// internal/core/triage/l4_test.go + l4_golden_test.go — tu sa overuje len to,
// čo vie len Postgres: hranica dopytu last_seen ≥ since, vylúčenie resolved
// STAVOM (AK requirement "percentily čisté", §2.2 E3), deterministické
// poradie výstupu a to, že UpdatePriorityScore prepíše iba jeden stĺpec.
//
// Vrstvenie (§4.5): store_test neimportuje core, preto výška okna sa
// tu počítá z konštanty tohto súboru (rovnaká hodnota ako
// triage.PercentileWindow = 7 dní) — obe strany držia na rovnakej hodnote
// testy hraníc v oboch balíkoch.
//
// Hraničné časy sú odvodené od jedného `now` a z presných dĺžok
// (7 * 24 * time.Hour); testTime() krája na mikrosekundy, takže porovnanie >=
// na hranici je exaktne rozhodnuteľné (pitfall note).
package store_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// percentileWindow — zrkadlo triage.PercentileWindow (store nesmie importovať
// core, §4.5). Zmena na jednej strane bez druhej rozbije
// TestProblemPercentileBase na hranici.
const percentileWindow = 7 * 24 * time.Hour

// TestProblemPercentileBase — hranice a stavy percentilovej populácie
// (F-206, §2.2 E3): state ∈ {active, stale, muted} AND
// last_seen ≥ since. resolved je mimo VOLBY STAVOM (nikdy nie časom),
// muted ani utíšenie prah pre ostatných nemení (F-211). Hranica je INKLUZÍVNA — inak by sa
// rozšla s triage.AssignBands (last_seen ≥ now−7 d).
func TestProblemPercentileBase(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		since := now.Add(-percentileWindow)

		type tc struct {
			state string
			idle  time.Duration
			want  bool
			why   string
		}
		cases := []tc{
			{"active", 0, true, "čerstvý active"},
			{"active", 6*24*time.Hour + 23*time.Hour, true, "tesne pred hranicou"},
			{"active", 7 * 24 * time.Hour, true, "presne na hranici (≥)"},
			{"active", 7*24*time.Hour + time.Second, false, "o 1 s starší ako okno"},
			{"active", 10 * 24 * time.Hour, false, "trvalý stav mimo okna"},
			{"stale", 4 * 24 * time.Hour, true, "stale je v populácii (F-206)"},
			{"muted", 3 * 24 * time.Hour, true, "muted je v populácii (F-211)"},
			{"muted", 8 * 24 * time.Hour, false, "muted mimo okna"},
			{"resolved", 0, false, "resolved je mimo ALWAYS (AK percentily čisté)"},
			{"resolved", 8 * 24 * time.Hour, false, "resolved mimo okna"},
		}

		type member struct {
			id   string
			idle time.Duration
		}
		want := make([]member, 0, len(cases))
		for i, c := range cases {
			ts := now.Add(-c.idle)
			p := lcCreate(ctx, t, repos, store.ProblemInstance{
				ID: store.NewID(), Fingerprint: fmt.Sprintf("fp-l4-base-%d-%s", i, store.NewID().String()),
				FirstSeen: ts, LastSeen: ts, RecurrenceCount: 1, State: c.state,
			})
			if c.want {
				want = append(want, member{id: p.ID.String(), idle: c.idle})
			}
		}

		got, err := repos.Problems.ListPercentileBase(ctx, since)
		if err != nil {
			return fmt.Errorf("list percentile base: %w", err)
		}
		if len(got) != len(want) {
			return fmt.Errorf("percentilová populácia = %d, chcelo sa %d", len(got), len(want))
		}
		// ORDER BY last_seen ASC → najstarší videný prvý; poradie je dané
		// last_seen, nie stavom (muted 4 d predíde active 0 d).
		sort.Slice(want, func(i, j int) bool { return want[i].idle > want[j].idle })
		for i, w := range want {
			if got[i].ID.String() != w.id {
				return fmt.Errorf("percentilový člen [%d] = %s, chcelo sa %s (poradie podľa last_seen)",
					i, got[i].ID.String(), w.id)
			}
			if got[i].State == "resolved" {
				return fmt.Errorf("percentilová populácia obsahuje resolved (%s) — AK \"percentily čisté\" porušený",
					got[i].ID.String())
			}
		}

		// resolved inštancia MUSÍ zostať viditeľná iným dopytom — vylúčená je
		// len z percentilovej voľby, nie z dát (sweep ju nevyberá tiež, ale
		// ListByState áno)
		res, err := repos.Problems.ListByState(ctx, "resolved", 100)
		if err != nil {
			return fmt.Errorf("list resolved: %w", err)
		}
		if len(res) == 0 {
			return errors.New("žiadny resolved riadok — fixtúra sa nevložila")
		}
		return nil
	})
}

// TestProblemPercentileBaseEmpty — prázdna populácia je prázdny výstup, nie
// chyba (wiring ju dostane napr. po auto-resolve vĺne).
func TestProblemPercentileBaseEmpty(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		old := now.Add(-30 * 24 * time.Hour)

		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("l4-empty-resolved"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "resolved",
		})
		lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("l4-empty-old"),
			FirstSeen: old, LastSeen: old, RecurrenceCount: 1, State: "active",
		})

		got, err := repos.Problems.ListPercentileBase(ctx, now.Add(-percentileWindow))
		if err != nil {
			return fmt.Errorf("list percentile base: %w", err)
		}
		if len(got) != 0 {
			return fmt.Errorf("percentilová populácia = %d, chcelo sa 0 (resolved + starý active)", len(got))
		}
		return nil
	})
}

// TestProblemUpdatePriorityScore — priority_score round-trip a prepísanie;
// UpdatePriorityScore mení IBA tento stĺpec (kotvu last_change nemeň — skóre
// nie je zmena severity/anchorov, F-206). Neznámy id = ErrNotFound.
func TestProblemUpdatePriorityScore(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		change := testTime(2 * time.Hour)

		p := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("l4-score"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 3, State: "active",
			SeverityMedian: store.Text("high"), LastChange: change,
		})
		before, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get pred zápisom: %w", err)
		}
		if before.PriorityScore != nil {
			return fmt.Errorf("priority_score = %v, na vstupe mal byť NULL", *before.PriorityScore)
		}

		// (a) prvý zápis L4 skóre
		if err := repos.Problems.UpdatePriorityScore(ctx, p.ID, 0.42); err != nil {
			return fmt.Errorf("update priority_score: %w", err)
		}
		after, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po (a): %w", err)
		}
		if after.PriorityScore == nil || *after.PriorityScore != 0.42 {
			return fmt.Errorf("priority_score = %v, chcelo sa 0.42", after.PriorityScore)
		}

		// (b) prepísanie ďalším prepočtom (L4 prepočítava periodicky)
		if err := repos.Problems.UpdatePriorityScore(ctx, p.ID, 0.9); err != nil {
			return fmt.Errorf("update priority_score (prepísanie): %w", err)
		}
		again, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po (b): %w", err)
		}
		if again.PriorityScore == nil || *again.PriorityScore != 0.9 {
			return fmt.Errorf("priority_score = %v, po prepísaní chcelo sa 0.9", again.PriorityScore)
		}

		// (c) zápis skóre nesmie siahnuť na iné stĺpce — kotva staleness,
		// stav, recidíva ani fingerprint zostávajú (F-206, §2.2 E3)
		timeEq(t, "problem.last_change po zápise skóre", again.LastChange, change)
		timeEq(t, "problem.last_seen po zápise skóre", again.LastSeen, now)
		timeEq(t, "problem.first_seen po zápise skóre", again.FirstSeen, now)
		eq(t, "problem.state po zápise skóre", again.State, "active")
		eq(t, "problem.recurrence_count po zápise skóre", again.RecurrenceCount, int32(3))
		eq(t, "problem.fingerprint sa nemení", again.Fingerprint, p.Fingerprint)
		eq(t, "problem.severity_median sa nemení", again.SeverityMedian, store.Text("high"))

		// (d) skóre je viditeľné aj cestou percentilovej populácie (wiring
		// číta tú istú stĺpcovú sadu)
		base, err := repos.Problems.ListPercentileBase(ctx, now.Add(-percentileWindow))
		if err != nil {
			return fmt.Errorf("list percentile base: %w", err)
		}
		var found bool
		for _, m := range base {
			if m.ID == p.ID {
				found = true
				if m.PriorityScore == nil || *m.PriorityScore != 0.9 {
					return fmt.Errorf("skóre v percentilovej populácii = %v, chcelo sa 0.9", m.PriorityScore)
				}
			}
		}
		if !found {
			return errors.New("problém nie je v percentilovej populácii po zápise skóre")
		}

		// (e) neznámy id = ErrNotFound (jediný not-found jazyk naprieč repozitárom)
		notFound(t, "update priority_score neznámy id",
			repos.Problems.UpdatePriorityScore(ctx, store.NewID(), 0.5))
		return nil
	})
}

// TestProblemUpdatePriorityScoreOverwritesFullUpdate — Update (cesta recidívy)
// prepíše skóre hodnotou modelu (nil = NULL), teda rovnaká sémantika ako
// severity_median: skóre sa nerestartuje ticho, ale explicitne vstupom
// volajúceho (L4 stĺpec ho prepíše znova).
func TestProblemUpdatePriorityScoreOverwritesFullUpdate(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		score := 0.66

		p := lcCreate(ctx, t, repos, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: lcFp("l4-score-reset"),
			FirstSeen: now, LastSeen: now, RecurrenceCount: 1, State: "active",
			PriorityScore: &score,
		})
		got, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		if got.PriorityScore == nil || *got.PriorityScore != 0.66 {
			return fmt.Errorf("priority_score = %v, chcelo sa 0.66", got.PriorityScore)
		}

		// recidíva bez skóre v modeli → NULL (volajúci vie, že skóre platí len
		// pre starý stav); L4 kolom ho potom prepíše novou hodnotou
		rec := got
		rec.PriorityScore = nil
		rec.LastSeen = testTime(time.Hour)
		rec.RecurrenceCount = got.RecurrenceCount + 1
		if err := repos.Problems.Update(ctx, rec); err != nil {
			return fmt.Errorf("update recidíva: %w", err)
		}
		after, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po recidíve: %w", err)
		}
		if after.PriorityScore != nil {
			return fmt.Errorf("priority_score = %v, po prepísaní nil malo byť NULL", *after.PriorityScore)
		}
		if err := repos.Problems.UpdatePriorityScore(ctx, p.ID, 0.11); err != nil {
			return fmt.Errorf("update priority_score po recidíve: %w", err)
		}
		final, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po zápise: %w", err)
		}
		if final.PriorityScore == nil || *final.PriorityScore != 0.11 {
			return fmt.Errorf("priority_score = %v, chcelo sa 0.11", final.PriorityScore)
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
