// requirement — DB testy agregácie `FingerprintStats` (E-01 distribúcia fingerprintov
// jedného flowu v okne;, F-203).
//
// Dopyt je vstup re-validácie utlmeného flowu: prahy 95 % / 5 % a severity
// ≥ high sa počítajú z jeho riadkov, takže kontrakt tohto dopytu JE kontrakt
// FlowAcknowledgementu. Testy preto merajú veci, na ktoré si core stavia
// rozhodnutie:
//   - GROUP BY je nad (fingerprint, severity) a NIE nad max(severity):
//     max() na texte triedi lexikograficky („low" > „high" = klam), rebríček
//     severít pozná len domain → store vráti riadky neagregované a váži ich
//     volajúci (cmd/gnothective/flowack.go). Test to dokazuje na fpA, ktorý
//     má high aj súčasne medium.
//   - okno je [since, until) a dlaždice sa neprekrývajú ani nestrácajú
//     (count(a,b) + count(b,c) = count(a,c)) — bez tohto by revalidácia buď
//     počítala ten istý šum dvakrát, alebo oslepla.
//   - flow sa porovnáva case-insensitive (inventár ukazuje meno ako prišiel,
//     kľúč ack je normalizovaný).
//
// DB testy: testcontainers (main_test.go), skip bez Dockera. Izolácia withTx
// (rollback po teste), časové pečiatky testTime (mikrosekundová presnosť).
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrola: agregáciu prináleží typu, ktoré ju montuje cmd.
var _ store.FlowFingerprintStatsRepository = (*store.PgxEventRepository)(nil)

// fsEvent — jeden E-01 riadok. Dedup kľúč počítava dedupHex (helper
// repo_dedup_test.go) nad RAW, preto každá udalosť potrebuje vlastný raw
// reťazec — inak by sa ON CONFLICT ticho zhltol.
func fsEvent(flow, fingerprint, severity string, ts time.Time, line string) store.OrbitEvent {
	raw := []byte(`{"line":"` + line + `"}`)
	return store.OrbitEvent{
		ID: store.NewID(), Ts: ts, Flow: flow, FlowType: "CONDITION", Source: "prometheus",
		Raw: raw, Fingerprint: fingerprint, Severity: fsSeverity(severity),
		DedupHash: dedupHex(ts, raw),
	}
}

// fsSeverity — "" = NULL (event bez nálezu, orbit_event.severity NULL-able).
func fsSeverity(severity string) pgtype.Text {
	if severity == "" {
		return store.NullText()
	}
	return store.Text(severity)
}

// fsSeed — vsadí udalosti a TRVÁ na tom, že všetky reálne vstúpili: test by
// inak počítal nuly z nevložených dát (tichý zelený výsledok).
func fsSeed(ctx context.Context, t *testing.T, repos store.Repos, events ...store.OrbitEvent) {
	t.Helper()
	for _, ev := range events {
		inserted, err := repos.Events.Create(ctx, ev)
		if err != nil {
			t.Fatalf("insert %s/%s: %v", ev.Flow, ev.Fingerprint, err)
		}
		if !inserted {
			t.Fatalf("insert %s/%s vrátil inserted=false (dedup kolízia fixtúry)", ev.Flow, ev.Fingerprint)
		}
	}
}

// fsIndex — riadky do kľúča „fingerprint|severity" (poradie sa testuje samostatne).
func fsIndex(rows []store.FlowFingerprintRow) map[string]int64 {
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Fingerprint+"|"+r.Severity] += r.Events
	}
	return out
}

// fsWant — očakávaná distribúcia (map na map), s čitateľným rozdielom.
func fsWant(t *testing.T, got map[string]int64, want map[string]int64) {
	t.Helper()
	for k, w := range want {
		if got[k] != w {
			t.Errorf("riadok %s = %d, očakávam %d", k, got[k], w)
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("navyše riadok %s = %d (dopyt vrátil niečo mimo filtrácie)", k, v)
		}
	}
}

func TestFlowFingerprintStatsGrouping(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		stats := store.NewPgxEventRepository(db)
		t0 := testTime(-24 * time.Hour)

		fsSeed(ctx, t, repos,
			// fpA: tri udalosti high + jedna medium → DVA riadky (GROUP BY
			// nad dvojicou). Práve tu sa rozhoduje, či agregátor použil
			// max() na texte (one riadok, lexikograficky „low" > „high").
			fsEvent("fs_group_flow", "fpA", "high", t0, "g1"),
			fsEvent("fs_group_flow", "fpA", "high", t0.Add(time.Second), "g2"),
			fsEvent("fs_group_flow", "fpA", "high", t0.Add(2*time.Second), "g3"),
			fsEvent("fs_group_flow", "fpA", "medium", t0.Add(3*time.Second), "g4"),
			// fpB bez nálezu (NULL severity).
			fsEvent("fs_group_flow", "fpB", "", t0.Add(4*time.Second), "g5"),
			fsEvent("fs_group_flow", "fpB", "", t0.Add(5*time.Second), "g6"),
			// fpC jedna udalosť — najmenší podiel, musí byť posledný.
			fsEvent("fs_group_flow", "fpC", "low", t0.Add(6*time.Second), "g7"),
			// cudzí flow: nesmie sa objaviť ani raz (flow je filter dopytu).
			fsEvent("fs_other_flow", "fpZ", "critical", t0, "x1"),
			fsEvent("fs_other_flow", "fpZ", "critical", t0.Add(time.Second), "x2"),
			fsEvent("fs_other_flow", "fpZ", "critical", t0.Add(2*time.Second), "x3"),
			fsEvent("fs_other_flow", "fpZ", "critical", t0.Add(3*time.Second), "x4"),
			fsEvent("fs_other_flow", "fpZ", "critical", t0.Add(4*time.Second), "x5"),
		)

		rows, err := stats.FingerprintStats(ctx, "fs_group_flow", time.Time{}, time.Time{})
		if err != nil {
			return fmt.Errorf("FingerprintStats: %w", err)
		}
		got := fsIndex(rows)
		want := map[string]int64{
			"fpA|high": 3, "fpA|medium": 1, "fpB|": 2, "fpC|low": 1,
		}
		fsWant(t, got, want)
		if len(rows) != 4 {
			t.Errorf("riadkov = %d, očakávam 4 — fp MUSÍ ostať rozdelený per severity\n\t(volajúci váži Weight(), nie SQL max() na texte)", len(rows))
		}

		// Poradie podľa počtu eventov klesajúco, pri rovnakom počte podľa
		// fingerprintu: notifikácia re-armu musí ukázať najväčší nový signál
		// ako prvý (deterministické aj pri rovnakej veľkosti).
		type pair struct {
			fp  string
			sev string
			n   int64
		}
		wantOrder := []pair{{"fpA", "high", 3}, {"fpB", "", 2}, {"fpA", "medium", 1}, {"fpC", "low", 1}}
		if len(rows) != len(wantOrder) {
			return fmt.Errorf("poradie sa nedá overiť nad %d riadkami", len(rows))
		}
		for i, w := range wantOrder {
			if rows[i].Fingerprint != w.fp || rows[i].Severity != w.sev || rows[i].Events != w.n {
				t.Errorf("riadok %d = %s/%s/%d, očakávam %s/%s/%d (ORDER BY events DESC, fingerprint)",
					i, rows[i].Fingerprint, rows[i].Severity, rows[i].Events, w.fp, w.sev, w.n)
			}
		}

		// Otvorené hranice (nulový since/until) = bez hranice, NIE rok 1:
		// baseline sa pýta „všetko pred ack" a musí dostať celú históriu.
		all, err := stats.FingerprintStats(ctx, "fs_group_flow", time.Time{}, time.Time{})
		if err != nil {
			return fmt.Errorf("FingerprintStats open: %w", err)
		}
		var total int64
		for _, r := range all {
			total += r.Events
		}
		if total != 7 {
			t.Errorf("súčet eventov = %d, očakávam 7 (všetko v flowu, žiadny filter okna)", total)
		}

		// Prázdny výsledok je platný stav (flow bez histórie = bootstrap
		// vetva core), nie chyba.
		none, err := stats.FingerprintStats(ctx, "fs_neexistujuci_flow", time.Time{}, time.Time{})
		if err != nil {
			return fmt.Errorf("FingerprintStats neznámy flow: %w", err)
		}
		if len(none) != 0 {
			t.Errorf("neznámy flow vrátil %d riadkov, očakávam 0", len(none))
		}
		return nil
	})
}

func TestFlowFingerprintStatsWindowTiles(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		stats := store.NewPgxEventRepository(db)

		// Päť udalostí jedného fingerprintu po hodinách: requirements, T
		// T+1h, T+2h. Hranice okna sú presne na nich.
		t0 := testTime(time.Hour)
		steps := []time.Duration{-2 * time.Hour, -time.Hour, 0, time.Hour, 2 * time.Hour}
		events := make([]store.OrbitEvent, 0, len(steps))
		for i, s := range steps {
			events = append(events, fsEvent("fs_window_flow", "fpW", "low", t0.Add(s), fmt.Sprintf("w%d", i)))
		}
		fsSeed(ctx, t, repos, events...)

		count := func(since, until time.Time) int64 {
			rows, err := stats.FingerprintStats(ctx, "fs_window_flow", since, until)
			if err != nil {
				t.Fatalf("FingerprintStats(%v,%v): %v", since, until, err)
			}
			var n int64
			for _, r := range rows {
				n += r.Events
			}
			return n
		}

		from := t0.Add(-time.Hour)
		mid := t0
		to := t0.Add(time.Hour)
		far := t0.Add(2 * time.Hour)

		// [since, until): dolná hranica PATRÍ do okna (ts >= since), horná už
		// NIE (ts < until) — patrí ďalšiemu oknu. Inak by sa dlaždice
		// prekrývali a ten istý šum sa počítal donekonečna.
		if got := count(from, mid); got != 1 {
			t.Errorf("okno [T-1h, T) = %d, očakávam 1 (udalosť presne na T patrí až ďalšiemu oknu)", got)
		}
		if got := count(mid, to); got != 1 {
			t.Errorf("okno [T, T+1h) = %d, očakávam 1 (dolná hranica patrí do okna)", got)
		}
		// Dlaždenie bez strát a bez duplikátov: súčet čiastkových okien =
		// jedno veľké okno. Práve touto vlastnosťou je revalidácia bezstratová.
		big := count(from, far)
		sum := count(from, mid) + count(mid, to) + count(to, far)
		if big != sum {
			t.Errorf("dlaždice: [%v,%v) = %d, súčet čiastkových = %d (musia byť rovnaké)",
				from.UTC().Format(time.RFC3339Nano), far.UTC().Format(time.RFC3339Nano), big, sum)
		}
		if big != 3 {
			t.Errorf("[T-1h, T+2h) = %d, očakávam 3", big)
		}

		// Otvorené hranice samostatne.
		if got := count(time.Time{}, mid); got != 2 {
			t.Errorf("(-∞, T) = %d, očakávam 2", got)
		}
		if got := count(mid, time.Time{}); got != 3 {
			t.Errorf("[T, +∞) = %d, očakávam 3", got)
		}
		if got := count(time.Time{}, time.Time{}); got != 5 {
			t.Errorf("bez hraníc = %d, očakávam 5", got)
		}

		// Prázdne a invertované okno nie je chyba — core volá aj `(now, now]`
		// (dva tiky po sebe) a musí dostať nulu, nie výnimku.
		if got := count(mid, mid); got != 0 {
			t.Errorf("prázdne okno = %d, očakávam 0", got)
		}
		if got := count(far, from); got != 0 {
			t.Errorf("invertované okno = %d, očakávam 0", got)
		}
		return nil
	})
}

func TestFlowFingerprintStatsFlowNameIsCaseInsensitive(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		stats := store.NewPgxEventRepository(db)
		t0 := testTime(-3 * time.Hour)

		// E-01 drží meno flowu tak, ako prišlo z parsera; kľúč ack je
		// normalizovaný (lowercase, l1.go). lower() na oboch stranách je
		// jediná cesta, ktorá nezávisí od toho, ktorú formu zapísal ingest.
		fsSeed(ctx, t, repos,
			fsEvent("FS_Mixed_Flow", "fpM", "high", t0, "m1"),
			fsEvent("fs_mixed_flow", "fpM", "high", t0.Add(time.Second), "m2"),
			fsEvent("FS_MIXED_FLOW", "fpN", "low", t0.Add(2*time.Second), "m3"),
			fsEvent("fs_iny_flow", "fpM", "high", t0, "i1"),
		)

		for _, q := range []string{"fs_mixed_flow", "FS_MIXED_FLOW", "Fs_Mixed_Flow"} {
			rows, err := stats.FingerprintStats(ctx, q, time.Time{}, time.Time{})
			if err != nil {
				return fmt.Errorf("FingerprintStats(%q): %w", q, err)
			}
			got := fsIndex(rows)
			want := map[string]int64{"fpM|high": 2, "fpN|low": 1}
			fsWant(t, got, want)
		}

		// Trim sa nerobí: `lower(flow) = lower($1)` porovnáva presne, takže
		// medzery navyše musia znamenať prázdný výsledok (nie tichý zásah
		// do iného flowu). Kľúče ack aj inventára idú cez normalizeFlowName.
		rows, err := stats.FingerprintStats(ctx, "fs_mixed_flow ", time.Time{}, time.Time{})
		if err != nil {
			return fmt.Errorf("FingerprintStats s medzerou: %w", err)
		}
		if len(rows) != 0 {
			t.Errorf("meno s medzerou navyše vrátilo %d riadkov, očakávam 0", len(rows))
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
