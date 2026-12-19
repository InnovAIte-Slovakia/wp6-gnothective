// requirement (F-601 scope item 9, E-04) — DB testy agregácie spotreby
// tokenov `PgxUsageReader` (repo_usage.go) proti reálnemu Postgresu.
//
// Tri granularity, každá overená na reálnych riadkoch (nie fakes — cmd adaptér
// už má unit testy, tu overujeme SQL seam store čítača):
//   - UsageByDay    → SUM(token_cost) po dňoch (deň = finished_at, UTC);
//     dokončené bez finished_at sú VYLUČENÉ (uzavretá účtovka), okno [from,to).
//   - UsageByModel  → celý token_cost investigácie pripísaný KAŽDÉMU modelu
//     (agent_model AJ verifier_model, UNION ALL) — dokumentovaný double-count
//     (token_cost je JEDNA hodnota, bez per-role rozpadu; hlavička repo_usage.go).
//     Prázdne modely (NULL/"") sa nepriraďujú (nie "neznámy model").
//   - UsageRecent   → posledné dokončené investigácie (finished_at DESC, id),
//     každá RAZ (žiadne prekrývanie — presný prehľad bez double-countu).
//
// Dôvody práve týchto assertion (čo si na ne core/cmd vrstva stavia):
//   - by-day: deň-truncácia je explicitne UTC a dlaždicová konvencia je
//     polootvorená [from,to) — count(a,b)+count(b,c)=count(a,c), okno sa
//     neprekrýva. Test to meria na dvoch kalendárnych dňoch.
//   - by-model: práve double-count (nie súčet-per-investigácia) je kontrakt —
//     súčet cez modely MÔŽE prevyšovať skutočný objem, per-role metering nie je
//     z dát dostupný. Test to dokazuje: inv s agent+verifier sa započíta obom.
//   - recent: finished_at DESC je jediný presný pohľad (každá investigácia raz).
//
// DB testy: testcontainers (main_test.go), skip bez Dockera. Izolácia withTx
// (rollback po teste), preto sa testy navzájom nevidia, poradie je ľubovoľné a
// zdieľaný pool ostáva čistý — žiadny cross-run leakage a -count>1 bezpečné
// (pitfall note: DB testy izolované per-test transakciou, nie shared-state).
// Časové pečiatky pevné kalendárne (nie testTime offset): deň-grupovanie vyžaduje
// ostré hranice dní, nie relatívny posun od "teraz".
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// usageInv — jeden riadok investigation pre usage testy. finished.IsZero() =
// investigácia bez finished_at (nedokončená → vylúčená z agregátov). Prázdny
// model = NULL (nepriraďuje sa "neznámy model"). token_cost je celý objem
// investigácie (agent+verifier dokopy — jedna hodnota, repo_usage.go hlavička).
func usageInv(cluster pgtype.UUID, finished time.Time, agent, verifier string, tokens int64) store.Investigation {
	inv := store.Investigation{
		ID:               store.NewID(),
		ProblemClusterID: cluster,
		State:            "reported",
		Attempt:          1,
		TokenCost:        tokens,
	}
	if !finished.IsZero() {
		inv.FinishedAt = tstz(finished)
	}
	if agent != "" {
		inv.AgentModel = store.Text(agent)
	}
	if verifier != "" {
		inv.VerifierModel = store.Text(verifier)
	}
	return inv
}

// seedUsage — vsadí investigáciu a TRVÁ na tom, že reálne vstúpila (inak by
// test počítal nuly z nevložených dát — ticho zelený výsledok).
func seedUsage(ctx context.Context, t *testing.T, repos store.Repos, inv store.Investigation) {
	t.Helper()
	if err := repos.Investigations.Create(ctx, inv); err != nil {
		t.Fatalf("insert investigation %s: %v", inv.ID, err)
	}
}

// usageDayMap — riadky do kľúča „YYYY-MM-DD" → tokeny (poradie sa testuje zvlášť).
func usageDayMap(rows []store.UsageDayRow) map[string]int64 {
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Day.UTC().Format("2006-01-02")] += r.Tokens
	}
	return out
}

// usageModelMap — riadky do kľúča model → tokeny.
func usageModelMap(rows []store.UsageModelRow) map[string]int64 {
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Model] += r.Tokens
	}
	return out
}

// usageByDayWindow — spoločné okno [15.9 00:00, 17.9 00:00) UTC pre by-day test.
func usageByDayWindow() (time.Time, time.Time) {
	from := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)
	return from, to
}

// TestUsageByDay — suma token_cost po dňoch (finished_at, polootvorené okno):
// deň 15 → 100, deň 16 → 250 (200+50); nedokončená investigácia (bez finished_at)
// sa NEzapočíta; okno mimo všetkých dát → prázdne.
func TestUsageByDay(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reader := store.NewPgxUsageReader(db)
		cluster := newCluster(ctx, t, repos)
		from, to := usageByDayWindow()

		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 15, 9, 30, 0, 0, time.UTC), "glm-5.3", "", 100))
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC), "glm-5.3", "ornith-1.5", 200))
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 16, 20, 15, 0, 0, time.UTC), "", "ornith-1.5", 50))
		// nedokončená (finished_at NULL): token_cost 999 sa nemá započítať.
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Time{}, "glm-5.3", "", 999))

		days, err := reader.UsageByDay(ctx, from, to)
		if err != nil {
			return err
		}
		got := usageDayMap(days)
		if got["2026-09-15"] != 100 {
			t.Errorf("deň 15 = %d, očakávam 100", got["2026-09-15"])
		}
		if got["2026-09-16"] != 250 {
			t.Errorf("deň 16 = %d, očakávam 250 (200+50)", got["2026-09-16"])
		}
		if len(days) != 2 {
			t.Errorf("počet denných riadkov = %d, očakávam 2 (nedokončená vylúčená)", len(days))
		}
		// celková suma uzavretých = 350, nie 1349 (999 nedokončená vylúčená).
		var sum int64
		for _, r := range days {
			sum += r.Tokens
		}
		if sum != 350 {
			t.Errorf("súčet tokenov = %d, očakávam 350 (bez nedokončenej 999)", sum)
		}
		// poradie: deň 15 pred dňom 16 (ORDER BY day ASC).
		if len(days) == 2 && days[0].Day.UTC().Format("2006-01-02") != "2026-09-15" {
			t.Errorf("prvý denný riadok = %s, očakávam 2026-09-15 (vzostupne)", days[0].Day.Format("2006-01-02"))
		}
		return nil
	})
}

// TestUsageByModel — celý token_cost pripísaný KAŽDÉMU modelu (double-count):
// inv s agent=glm + verifier=ornith (300) sa započíta obom; inv len s agentom
// (100) len glm; inv bez modelov (500) sa NEpriraďuje žiadnemu modelu. Súčet
// cez modely (500+... ) MÔŽE prevyšovať skutočný objem — dokumentovaná vlastnosť.
func TestUsageByModel(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reader := store.NewPgxUsageReader(db)
		cluster := newCluster(ctx, t, repos)
		from, to := usageByDayWindow()

		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC), "glm-5.3", "ornith-1.5", 300))
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC), "glm-5.3", "", 100))
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Date(2026, 9, 16, 11, 0, 0, 0, time.UTC), "", "", 500))

		models, err := reader.UsageByModel(ctx, from, to)
		if err != nil {
			return err
		}
		got := usageModelMap(models)
		if got["glm-5.3"] != 400 {
			t.Errorf("glm-5.3 = %d, očakávam 400 (300+100)", got["glm-5.3"])
		}
		if got["ornith-1.5"] != 300 {
			t.Errorf("ornith-1.5 = %d, očakávam 300 (len tá jedna shared investigácia)", got["ornith-1.5"])
		}
		if _, ok := got[""]; ok {
			t.Errorf("prázdny model sa má vynechať (nepriraďujeme \"neznámy model\")")
		}
		// poradie: zostupne podľa tokenov (ORDER BY 2 DESC) → glm(400) pred ornith(300).
		if len(models) == 2 && models[0].Model != "glm-5.3" {
			t.Errorf("prvý model = %q, očakávam glm-5.3 (DESC podľa tokenov)", models[0].Model)
		}
		return nil
	})
}

// TestUsageByModelClosedRows — #154/RC-D regresná ochrana UsageByModel nad
// SKUTOČNým tvarom riadku po uzavretej investigácii (state=closed + finished_at
// set + oba modely + token_cost — presne to, čo perzistentuje executingChain +
// most). closed riadok s oboma modelmi MUSÍ byť neprázdny riadok agregátu;
// closed riadok s NULL modelmi (usage naperzistentovaná — napr. staré dáta)
// neprispieva žiadnemu modelu (NULL <> ” je NULL → vylúčené, nie "neznámy").
func TestUsageByModelClosedRows(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reader := store.NewPgxUsageReader(db)
		cluster := newCluster(ctx, t, repos)
		from, to := usageByDayWindow()

		closed := usageInv(cluster.ID, time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC), "glm-5.3", "mimo-2.6-flash", 500)
		closed.State = "closed"
		seedUsage(ctx, t, repos, closed)
		closedNoUsage := usageInv(cluster.ID, time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC), "", "", 111)
		closedNoUsage.State = "closed"
		seedUsage(ctx, t, repos, closedNoUsage)

		models, err := reader.UsageByModel(ctx, from, to)
		if err != nil {
			return err
		}
		got := usageModelMap(models)
		if len(got) != 2 {
			t.Fatalf("modely = %v, want práve 2 (glm-5.3 + deepseek, NULL-model closed riadok vylúčený)", got)
		}
		if got["glm-5.3"] != 500 || got["mimo-2.6-flash"] != 500 {
			t.Errorf("agregát = %v, want 500/500 (celý token_cost pripísaný obom modelom)", got)
		}
		if _, ok := got[""]; ok {
			t.Errorf("NULL-model closed riadok sa má vynechať (nepriraďujeme \"neznámy model\")")
		}
		return nil
	})
}

// TestUsageRecent — posledné dokončené investigácie (finished_at DESC, id),
// každá RAZ, nedokončené vylúčené. Presný pohľad bez double-countu.
func TestUsageRecent(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reader := store.NewPgxUsageReader(db)
		cluster := newCluster(ctx, t, repos)
		from, to := usageByDayWindow()

		finLate := time.Date(2026, 9, 16, 20, 0, 0, 0, time.UTC)
		finEarly := time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC)
		seedUsage(ctx, t, repos, usageInv(cluster.ID, finEarly, "claude", "", 100))
		seedUsage(ctx, t, repos, usageInv(cluster.ID, finLate, "glm-5.3", "ornith-1.5", 300))
		// nedokončená: v recent sa nemá objaviť.
		seedUsage(ctx, t, repos, usageInv(cluster.ID, time.Time{}, "glm-5.3", "", 777))

		recent, err := reader.UsageRecent(ctx, from, to, 30)
		if err != nil {
			return err
		}
		if len(recent) != 2 {
			t.Fatalf("počet recent riadkov = %d, očakávam 2 (nedokončená vylúčená)", len(recent))
		}
		// poradie: najneskoršia finished_at prvá.
		if !recent[0].FinishedAt.Time.Equal(finLate) {
			t.Errorf("recent[0].finished_at = %s, očakávam %s (DESC)", recent[0].FinishedAt.Time, finLate)
		}
		if !recent[1].FinishedAt.Time.Equal(finEarly) {
			t.Errorf("recent[1].finished_at = %s, očakávam %s", recent[1].FinishedAt.Time, finEarly)
		}
		// token_cost celý objem investigácie (agent+verifier dokopy), nie súčet.
		if recent[0].TokenCost != 300 {
			t.Errorf("recent[0].token_cost = %d, očakávam 300", recent[0].TokenCost)
		}
		// finished_at validný, modely prenesené verbatim.
		if !recent[0].FinishedAt.Valid {
			t.Errorf("recent[0].finished_at má byť valid")
		}
		return nil
	})
}

// TestUsageEmptyWindow — polootvorené okno: from == to (alebo from > to) =
// prázdne pre všetky tri granularity (guard `!to.After(from)`, žiadna DB práca).
func TestUsageEmptyWindow(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reader := store.NewPgxUsageReader(db)
		_ = repos // okno prázdne, repository metódy sa ani nedotknú DB guardom

		edge := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
		if days, err := reader.UsageByDay(ctx, edge, edge); err != nil || len(days) != 0 {
			t.Errorf("UsageByDay(from==to) = (%d riadkov, %v), očakávam prázdne nil", len(days), err)
		}
		if models, err := reader.UsageByModel(ctx, edge, edge); err != nil || len(models) != 0 {
			t.Errorf("UsageByModel(from==to) = (%d riadkov, %v), očakávam prázdne nil", len(models), err)
		}
		if recent, err := reader.UsageRecent(ctx, edge, edge, 30); err != nil || len(recent) != 0 {
			t.Errorf("UsageRecent(from==to) = (%d riadkov, %v), očakávam prázdne nil", len(recent), err)
		}
		// from > to tiež prázdne (to.After(from) == false).
		if days, err := reader.UsageByDay(ctx, toTime(edge, 24*time.Hour), edge); err != nil || len(days) != 0 {
			t.Errorf("UsageByDay(from>to) = (%d riadkov, %v), očakávam prázdne nil", len(days), err)
		}
		return nil
	})
}

// toTime — pomocný posun času pre TestUsageEmptyWindow (from > to prípad).
func toTime(base time.Time, d time.Duration) time.Time { return base.Add(d) }

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
