// requirement L5 perzistencia — DB testy troch čítacích dopytov nad
// problem_instance, ktoré potrebuje kapacitný dohľad (F-209)
// hĺbka fronty (gauge gnothective_queue_depth), top-N najstarších a príchody
// za okno (vstup EWMA arrival rate).
//
// Hĺbka sa MERIA NA DELTE (count pred/po), nie absolútne: pool je zdieľaný a
// iné testy môžu mať v schéme vlastné riadky — delta je to jediné, čo o
// našich riadkoch tvrdí niečo určité.
//
// Poradie sa overuje na VEĽMI STARÝCH first_seen (testTime(-365 dni)), aby
// naše riadky boli garantovane najstaršie bez ohľadu na ostatné testy.
// Utíšený a uzavretý problém sú ZÁMERNE najstaršie z celej skupiny — ak by
// filter stavov odpadol, imediatamente by sa objavili na prvých pozíciách.
// Rovní first_seen by poradie rozkladali na náhode (pitfall note), preto
// majú všetky riadky rôzne časové hodnoty.
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// capCreate — vloží problém s daným stavom a first_seen (helper tohto súboru;
// lcFp/lcCreate sú z repo_lifecycle_test.go).
func capCreate(ctx context.Context, t *testing.T, repos store.Repos, state string, firstSeen time.Time) store.ProblemInstance {
	t.Helper()
	return lcCreate(ctx, t, repos, store.ProblemInstance{
		ID: store.NewID(), Fingerprint: lcFp("cap-" + state),
		FirstSeen: firstSeen, LastSeen: firstSeen, RecurrenceCount: 1, State: state,
	})
}

func TestProblemQueueCountAndOldest(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		base := testTime(-365 * 24 * time.Hour)

		before, err := repos.Problems.CountQueue(ctx)
		if err != nil {
			return err
		}

		// Fronta = active + stale. muted je operátorské utíšenie (F-211),
		// resolved je terminálny (§2.4b) — oba MUST NOT zvyšovať
		// hĺbku ani sa objaviť v top-N. Sú úmyselne časovo najstaršie.
		capCreate(ctx, t, repos, "muted", base)
		capCreate(ctx, t, repos, "active", base.Add(1*time.Minute))
		capCreate(ctx, t, repos, "stale", base.Add(2*time.Minute))
		capCreate(ctx, t, repos, "active", base.Add(3*time.Minute))
		capCreate(ctx, t, repos, "resolved", base.Add(4*time.Minute))

		after, err := repos.Problems.CountQueue(ctx)
		if err != nil {
			return err
		}
		if got := after - before; got != 3 {
			return fmt.Errorf("CountQueue delta = %d, want 3 (active+stale; muted a resolved nie sú vo fronte)", got)
		}

		oldest, err := repos.Problems.ListQueueOldest(ctx, 3)
		if err != nil {
			return err
		}
		if len(oldest) == 0 || len(oldest) > 3 {
			return fmt.Errorf("ListQueueOldest(3) vrátil %d riadkov, want 1..3", len(oldest))
		}
		// F-209 „top-3 najstaršie nespracované": prvé dvaja sú naši, vekom vzostupne.
		if !oldest[0].FirstSeen.Equal(base.Add(1 * time.Minute)) {
			return fmt.Errorf("najstarší vo fronte = %v, want %v (muted pred ňou musel byť filtrovaný)",
				oldest[0].FirstSeen, base.Add(1*time.Minute))
		}
		if len(oldest) < 2 || !oldest[1].FirstSeen.Equal(base.Add(2*time.Minute)) {
			return fmt.Errorf("druhý najstarší = %v, want %v", oldest[1].FirstSeen, base.Add(2*time.Minute))
		}
		for i := 1; i < len(oldest); i++ {
			if oldest[i].FirstSeen.Before(oldest[i-1].FirstSeen) {
				return fmt.Errorf("poradie nie je first_seen ASC: %v po %v", oldest[i].FirstSeen, oldest[i-1].FirstSeen)
			}
		}
		for _, p := range oldest {
			if p.State == "muted" || p.State == "resolved" {
				return fmt.Errorf("fronta obsahuje %q — utíšený/uzavretý problém nečaká na investigáciu", p.State)
			}
		}

		// limit <= 0 = žiadne riadky (volajúci bez požiadavky, nie „všetko")
		none, err := repos.Problems.ListQueueOldest(ctx, 0)
		if err != nil {
			return err
		}
		if len(none) != 0 {
			return fmt.Errorf("limit 0 vrátil %d riadkov, want 0", len(none))
		}
		return nil
	})
}

func TestProblemQueueCreatedBetween(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		from := testTime(2 * time.Hour)
		to := testTime(3 * time.Hour)

		// Dopyt pred vsadením (doposiaľ nič v tomto okne nemáme).
		before, err := repos.Problems.CountCreatedBetween(ctx, from, to)
		if err != nil {
			return err
		}

		seed := []time.Time{
			from.Add(-time.Minute), // mimo (pred oknom)
			from,                   // hranica from = VYLÚČENÁ (už započítaná minule)
			from.Add(time.Second),  // vnútri
			to,                     // hranica to = INKLUZÍVNA
			to.Add(time.Minute),    // mimo (po okne)
		}
		for _, ts := range seed {
			capCreate(ctx, t, repos, "active", ts)
		}

		// Polootvorené okno (from, to]: z našich 5 riadkov práve 2 — žiadna
		// položka nepočítaná dvakrát na hranici a žiadna diera (pre EWMA sa
		// okná musia dlaždiť presne za sebou).
		after, err := repos.Problems.CountCreatedBetween(ctx, from, to)
		if err != nil {
			return err
		}
		if got := after - before; got != 2 {
			return fmt.Errorf("CountCreatedBetween delta = %d, want 2 (z piatich vsadených riadkov)", got)
		}

		// Prázdne a invertované okno nie je chyba — prvý tik dohľadu merie
		// (now, now] a musí dostať nulu, nie výnimku.
		empty, err := repos.Problems.CountCreatedBetween(ctx, to, to)
		if err != nil {
			return err
		}
		if empty != 0 {
			return fmt.Errorf("prázdne okno = %d, want 0", empty)
		}
		inverted, err := repos.Problems.CountCreatedBetween(ctx, to, from)
		if err != nil {
			return err
		}
		if inverted != 0 {
			return fmt.Errorf("invertované okno = %d, want 0", inverted)
		}

		// Široké okno spočíta všetky naše riadky bez ohľadu na stav: príchod
		// je udalosť vzniku, neskorší muted/resolved z neho nesmie ubrať.
		all, err := repos.Problems.CountCreatedBetween(ctx, testTime(-366*24*time.Hour), testTime(24*time.Hour))
		if err != nil {
			return err
		}
		if all < int64(len(seed)) {
			return fmt.Errorf("široké okno = %d, want >= %d", all, len(seed))
		}
		return nil
	})
}

// TestProblemQueueExactWindowBoundaries — presné hraničné správanie
// (from, to] na delte: riadok presne na `from` sa NEZAPOČÍTAVA, riadok
// presne na `to` ANO. To je kontrakt, na ktorom stojí bezstratové dlaždenie
// okien v L5 dohľade (requirement).
func TestProblemQueueExactWindowBoundaries(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		from := testTime(10 * time.Hour)
		to := testTime(11 * time.Hour)

		b0, err := repos.Problems.CountCreatedBetween(ctx, from, to)
		if err != nil {
			return err
		}
		capCreate(ctx, t, repos, "active", from)
		b1, err := repos.Problems.CountCreatedBetween(ctx, from, to)
		if err != nil {
			return err
		}
		if b1 != b0 {
			return fmt.Errorf("riadok na hranici from sa započítal (delta %d), want 0", b1-b0)
		}

		capCreate(ctx, t, repos, "active", to)
		b2, err := repos.Problems.CountCreatedBetween(ctx, from, to)
		if err != nil {
			return err
		}
		if b2-b1 != 1 {
			return fmt.Errorf("riadok na hranici to sa nezapočítal (delta %d), want 1", b2-b1)
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
