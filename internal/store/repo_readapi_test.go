// requirement S1 — DB testy nových read accessors (D1/D3/D5/D6/D12).
//
// Harness: testcontainers (main_test.go), skip bez Dockera; izolácia withTx
// (rollback), pečiatky testTime (mikrosekundová presnosť). Pokrývané kontrakt
// body kroku S1:
//   - kombinácie filtrov + prázdny výsledok (platný stav, nie chyba),
//   - keyset roundtrip: strana 1 + strana 2 = žiadne duplikáty, žiadne medzery,
//     poradie zhodné s plným listom (pitfall note — vázane poradie s tie-break id)
//   - determinizmus verdict joinu (LEFT JOIN report 1:1 nesmie prehodiť keyset),
//   - pitfall note: nulové/defaultové parametre (nil kurzor, vypnuté filtre
//     Limit<=0 = žiadne riadky, Now nulový = band populácia prázdna),
//   - P-band derivácia = ekvivalent triage.AssignBands/Band (internal/core/
//     triage/l4.go): očakávania derivované ručne z definície l4.go:250-356,
//     nie z importu core (store nesmie importovať core, §4.5 —
//     tá istá konvencia ako TestProblemLifecycleSweepCandidates).
//
// Filtre `service`/`entity` z tu vedome testované nie sú —
// nemajú stĺpec v E-01 (hlavička repo_readapi.go; STOP nahlásený orchestratorovi).
package store_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

var (
	_ store.EventReadRepository         = (*store.PgxEventRepository)(nil)
	_ store.ProblemReadRepository       = (*store.PgxProblemRepository)(nil)
	_ store.InvestigationReadRepository = (*store.PgxInvestigationRepository)(nil)
	_ store.StatsReader                 = (*store.PgxStatsReader)(nil)
)

// raEvent — jeden E-01 riadok s vlastným raw (dedupHex nad raw = dedup kľúč;
// duplicitný raw by sa ON CONFLICT ticho zhltol — fsEvent v repo_flowstats_test).
func raEvent(flow, fingerprint, severity string, ts time.Time, line string) store.OrbitEvent {
	raw := []byte(`{"line":"` + line + `"}`)
	return store.OrbitEvent{
		ID: store.NewID(), Ts: ts, Flow: flow, FlowType: "CONDITION", Source: "loki",
		Raw: raw, Fingerprint: fingerprint, Severity: fsSeverity(severity),
		DedupHash: dedupHex(ts, raw),
	}
}

func raSeedEvents(ctx context.Context, t *testing.T, repos store.Repos, events ...store.OrbitEvent) {
	t.Helper()
	for _, ev := range events {
		inserted, err := repos.Events.Create(ctx, ev)
		if err != nil || !inserted {
			t.Fatalf("insert event %s/%s: inserted=%v err=%v", ev.Flow, ev.Fingerprint, inserted, err)
		}
	}
}

// raProblem — E-02 riadok; skóre nil = NULL (neposkórovaný).
func raProblem(fingerprint, state, severityMedian, anchorsJSON string, firstSeen, lastSeen time.Time, score *float64) store.ProblemInstance {
	return store.ProblemInstance{
		ID: store.NewID(), Fingerprint: fingerprint, State: state,
		SeverityMedian: fsSeverity(severityMedian), Anchors: []byte(anchorsJSON),
		FirstSeen: firstSeen, LastSeen: lastSeen, LastChange: firstSeen,
		PriorityScore: score,
	}
}

func raSeedProblems(ctx context.Context, t *testing.T, repos store.Repos, ps ...store.ProblemInstance) {
	t.Helper()
	for _, p := range ps {
		if err := repos.Problems.Create(ctx, p); err != nil {
			t.Fatalf("insert problem %s: %v", p.Fingerprint, err)
		}
	}
}

func f64(v float64) *float64 { return &v }

// raUUIDLess — lexikografické porovnanie uuid (rovnaké ako PG uuid ordering);
// UUIDv7 je časovo usporiadateľné, teda aj kronologické.
func raUUIDLess(a, b pgtype.UUID) bool { return bytes.Compare(a.Bytes[:], b.Bytes[:]) < 0 }

// raAssertNoDupesGaps — úplná kontrola: union strán = množina all (žiadny navyše,
// žiadna duplikácia) a poradie strán korešponduje s očakávaným poradím all.
func raAssertNoDupesGaps(t *testing.T, all, paged []pgtype.UUID) {
	t.Helper()
	seen := make(map[[16]byte]int, len(paged))
	for i, id := range paged {
		if prev, dup := seen[id.Bytes]; dup {
			t.Fatalf("duplikovaný riadok na pozíciách %d a %d (keyset koliduje)", prev, i)
		}
		seen[id.Bytes] = i
	}
	if len(paged) != len(all) {
		t.Fatalf("stránky dokopy %d riadkov, v tabuľke %d (medzera alebo riadok navyše)", len(paged), len(all))
	}
	for i := range all {
		if all[i] != paged[i] {
			t.Fatalf("pozícia %d: stránkované poradie sa nezhoduje s plným listom (nestabilné triedenie)", i)
		}
	}
}

// raWalk — stránkovaně vyberie všetky riadky funkciou page(cur *KeysetCursor).
func raWalk(t *testing.T, page func(cursor *store.KeysetCursor) ([]pgtype.UUID, error)) []pgtype.UUID {
	t.Helper()
	var out []pgtype.UUID
	var cur *store.KeysetCursor
	for i := 0; ; i++ {
		if i > 50 {
			t.Fatal("walk nekončí (kurzor sa neposúva?)")
		}
		ids, err := page(cur)
		if err != nil {
			t.Fatalf("strana %d: %v", i, err)
		}
		if len(ids) == 0 {
			return out
		}
		out = append(out, ids...)
		last := ids[len(ids)-1]
		cur = &store.KeysetCursor{ID: last}
	}
}

// raTsKeysetWalk — stránkovaní s (ts,id) kľúčenom: ts sa prenáša z posledného
// riadku (stránkovacia funkcia ho musí vrátiť spolu s id).
func raTsKeysetWalk(t *testing.T, page func(cursor *store.KeysetCursor) ([]store.KeysetCursor, error)) []pgtype.UUID {
	t.Helper()
	var out []pgtype.UUID
	var cur *store.KeysetCursor
	for i := 0; ; i++ {
		if i > 50 {
			t.Fatal("walk nekončí (kurzor sa neposúva?)")
		}
		keys, err := page(cur)
		if err != nil {
			t.Fatalf("strana %d: %v", i, err)
		}
		if len(keys) == 0 {
			return out
		}
		for _, k := range keys {
			out = append(out, k.ID)
		}
		cur = &keys[len(keys)-1]
	}
}

// -- D1: anomalies ------------------------------------------------------------

func TestAnomaliesListFiltersAndKeyset(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxEventRepository(db)

		t1 := testTime(-6 * time.Hour)
		t3 := testTime(-4 * time.Hour)
		t5 := testTime(-2 * time.Hour)
		seed := []store.OrbitEvent{
			raEvent("raA_flow", "fpA", "high", t1, "a1"),
			// Dva eventy s ROVNAKOU pečiatkou: kľúčen (ts,id) musí aj tak
			// stránkovať bez duplikátov a medzier (tie-break id).
			raEvent("raA_flow", "fpB", "high", t3, "a2"),
			raEvent("raA_flow", "fpC", "high", t3, "a3"),
			raEvent("raB_flow", "fpD", "low", t3.Add(time.Hour), "b1"),
			raEvent("raB_flow", "fpE", "low", t5, "b2"),
			// Event bez nálezu (severity NULL): pri nastavenom Level filtri
			// nesmie prejsť, pri vypnutom áno.
			raEvent("raA_flow", "fpF", "", t5.Add(time.Hour), "a4"),
		}
		raSeedEvents(ctx, t, repos, seed...)

		// pitfall note nulová cesta: vypnutý Limit = žiadne riadky
		// (default 50/200 je kontrakt api vrstvy, nie store).
		none, err := read.ListAnomalies(ctx, store.AnomalyQuery{})
		if err != nil || len(none) != 0 {
			return fmt.Errorf("nulový query: got %d/%v, want 0/nil", len(none), err)
		}

		ids := func(rows []store.OrbitEvent) []pgtype.UUID {
			out := make([]pgtype.UUID, len(rows))
			for i, e := range rows {
				out[i] = e.ID
			}
			return out
		}

		// Plný list bez filtrov (ts DESC, id DESC).
		all, err := read.ListAnomalies(ctx, store.AnomalyQuery{Limit: 100})
		if err != nil {
			return fmt.Errorf("ListAnomalies all: %w", err)
		}
		if len(all) != 6 {
			return fmt.Errorf("plný list = %d riadkov, want 6", len(all))
		}
		for i := 1; i < len(all); i++ {
			if all[i-1].Ts.Before(all[i].Ts) {
				return fmt.Errorf("poradie %d..%d nie je ts DESC", i-1, i)
			}
		}

		// Filtre: flow case-insensitive, level=severity, okno [since, until).
		if n, err := read.ListAnomalies(ctx, store.AnomalyQuery{Flow: "RAA_FLOW", Limit: 100}); err != nil || len(n) != 4 {
			return fmt.Errorf("flow=RAA_FLOW (case-insensitive): %d/%v, want 4/nil", len(n), err)
		}
		if n, err := read.ListAnomalies(ctx, store.AnomalyQuery{Level: "high", Limit: 100}); err != nil || len(n) != 3 {
			return fmt.Errorf("level=high: %d/%v, want 3/nil (NULL severity nesmie prejsť)", len(n), err)
		}
		if n, err := read.ListAnomalies(ctx, store.AnomalyQuery{Level: "high", Flow: "raB_flow", Limit: 100}); err != nil || len(n) != 0 {
			return fmt.Errorf("kombinácia level=high+flow=raB_flow: %d/%v, want 0/nil", len(n), err)
		}
		// Horná hranica VYLÚČENÁ (t3 a t3+1h patria do okna, t5 už nie).
		if n, err := read.ListAnomalies(ctx, store.AnomalyQuery{Since: t3, Until: t5, Limit: 100}); err != nil || len(n) != 3 {
			return fmt.Errorf("okno [t3,t5): %d/%v, want 3/nil", len(n), err)
		}
		// Prázdny výsledok = platný stav.
		if n, err := read.ListAnomalies(ctx, store.AnomalyQuery{Flow: "ra_neexistuje", Limit: 100}); err != nil || len(n) != 0 {
			return fmt.Errorf("neexistujúci flow: %d/%v, want 0/nil", len(n), err)
		}

		// Keyset roundtrip po 2: no dupes, no gaps, poradie = plný list.
		paged := raTsKeysetWalk(t, func(cur *store.KeysetCursor) ([]store.KeysetCursor, error) {
			rows, err := read.ListAnomalies(ctx, store.AnomalyQuery{Limit: 2, Cursor: cur})
			out := make([]store.KeysetCursor, len(rows))
			for i, e := range rows {
				out[i] = store.KeysetCursor{Ts: e.Ts, ID: e.ID}
			}
			return out, err
		})
		raAssertNoDupesGaps(t, ids(all), paged)

		// Polovičný kurzor = hlasná chyba (nie tichá prázdna strana).
		if _, err := read.ListAnomalies(ctx, store.AnomalyQuery{
			Limit: 2, Cursor: &store.KeysetCursor{Ts: t3},
		}); err == nil {
			return fmt.Errorf("kurzor bez ID: want chyba, got nil")
		}
		return nil
	})
}

// -- D5: occurrences ----------------------------------------------------------

func TestAnomaliesListOccurrences(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxEventRepository(db)
		t0 := testTime(-5 * time.Hour)
		seed := []store.OrbitEvent{
			raEvent("ra_occ_flow", "fpOcc", "high", t0, "o1"),
			raEvent("ra_occ_flow", "fpOcc", "high", t0.Add(2*time.Hour), "o2"),
			// ts tie v rámci jedného fingerprintu (realisticke: dávkový ingest).
			raEvent("ra_occ_flow", "fpOcc", "high", t0.Add(2*time.Hour), "o3"),
			raEvent("ra_occ_flow", "fpOcc", "high", t0.Add(4*time.Hour), "o4"),
			raEvent("ra_other_flow", "fpOther", "low", t0.Add(time.Hour), "x1"),
			raEvent("ra_other_flow", "fpOther", "low", t0.Add(3*time.Hour), "x2"),
		}
		raSeedEvents(ctx, t, repos, seed...)

		occIDs := func(rows []store.OrbitEvent) []pgtype.UUID {
			out := make([]pgtype.UUID, len(rows))
			for i, e := range rows {
				out[i] = e.ID
			}
			return out
		}

		all, err := read.ListOccurrences(ctx, "fpOcc", store.OccurrenceQuery{Limit: 100})
		if err != nil || len(all) != 4 {
			return fmt.Errorf("occurrences fpOcc: %d/%v, want 4/nil", len(all), err)
		}
		for i := 1; i < len(all); i++ {
			if all[i-1].Ts.After(all[i].Ts) {
				return fmt.Errorf("poradie %d..%d nie je ts ASC", i-1, i)
			}
		}
		if n, err := read.ListOccurrences(ctx, "fp_ziadny", store.OccurrenceQuery{Limit: 100}); err != nil || len(n) != 0 {
			return fmt.Errorf("neexistujúci fingerprint: %d/%v, want 0/nil", len(n), err)
		}
		if n, err := read.ListOccurrences(ctx, "fpOcc", store.OccurrenceQuery{}); err != nil || len(n) != 0 {
			return fmt.Errorf("nulový query (Limit=0): %d/%v, want 0/nil", len(n), err)
		}

		paged := raTsKeysetWalk(t, func(cur *store.KeysetCursor) ([]store.KeysetCursor, error) {
			rows, err := read.ListOccurrences(ctx, "fpOcc", store.OccurrenceQuery{Limit: 3, Cursor: cur})
			out := make([]store.KeysetCursor, len(rows))
			for i, e := range rows {
				out[i] = store.KeysetCursor{Ts: e.Ts, ID: e.ID}
			}
			return out, err
		})
		raAssertNoDupesGaps(t, occIDs(all), paged)

		// S3 doplnok (D4): DESC režim = najnovších N
		// klesajúca kronológia, ten istý deterministický kľúčen (ts,id).
		desc, err := read.ListOccurrences(ctx, "fpOcc", store.OccurrenceQuery{Limit: 2, Descending: true})
		if err != nil || len(desc) != 2 {
			return fmt.Errorf("DESC najnovsie 2: %d/%v, want 2/nil", len(desc), err)
		}
		if !desc[0].Ts.Equal(t0.Add(4 * time.Hour)) {
			return fmt.Errorf("DESC first riadok nie je najnovsi (ts=%v)", desc[0].Ts)
		}
		for i := 1; i < len(desc); i++ {
			if desc[i-1].Ts.Before(desc[i].Ts) {
				return fmt.Errorf("DESC poradie %d..%d nie je ts DESC", i-1, i)
			}
		}
		// DESC keyset roundtrip: union strán = plný list v obrátenom
		// poradí (ASC list obrátený = ts DESC, id DESC — tie-break id
		// sedí obojsmerne).
		allDesc := make([]pgtype.UUID, len(all))
		for i := range all {
			allDesc[i] = all[len(all)-1-i].ID
		}
		pagedDesc := raTsKeysetWalk(t, func(cur *store.KeysetCursor) ([]store.KeysetCursor, error) {
			rows, err := read.ListOccurrences(ctx, "fpOcc", store.OccurrenceQuery{Limit: 3, Cursor: cur, Descending: true})
			out := make([]store.KeysetCursor, len(rows))
			for i, e := range rows {
				out[i] = store.KeysetCursor{Ts: e.Ts, ID: e.ID}
			}
			return out, err
		})
		raAssertNoDupesGaps(t, allDesc, pagedDesc)
		return nil
	})
}

// -- D3: problems --------------------------------------------------------------

func TestProblemsListFilters(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxProblemRepository(db)
		t1 := testTime(-5 * time.Hour)
		t2 := testTime(-3 * time.Hour)
		t3 := testTime(-1 * time.Hour)

		pA := raProblem("raP_A", "active", "high",
			`[{"type":"host","value":"web01"},{"type":"ip","value":"10.0.0.1"}]`, t1, t1, f64(0.5))
		pB := raProblem("raP_B", "stale", "low",
			`[{"type":"host","value":"db01"}]`, t2, t2, nil)
		pC := raProblem("raP_C", "resolved", "critical",
			`[{"type":"host","value":"web01"}]`, t2, t3, nil)
		pD := raProblem("raP_D", "active", "medium", `[]`, t3, t3, nil)
		raSeedProblems(ctx, t, repos, pA, pB, pC, pD)
		// flow filtrovanie cez fingerprint→E-01 (žiadny flow stĺpec v E-02).
		raSeedEvents(ctx, t, repos,
			raEvent("raFlowX", pA.Fingerprint, "high", t1, "pf1"),
			raEvent("raFlowY", pB.Fingerprint, "low", t2, "pf2"))

		ids := func(rows []store.ProblemInstance) []pgtype.UUID {
			out := make([]pgtype.UUID, len(rows))
			for i, p := range rows {
				out[i] = p.ID
			}
			return out
		}

		if n, err := read.ListProblems(ctx, store.ProblemQuery{}); err != nil || len(n) != 0 {
			return fmt.Errorf("nulový query: %d/%v, want 0/nil", len(n), err)
		}

		all, err := read.ListProblems(ctx, store.ProblemQuery{Limit: 100})
		if err != nil || len(all) != 4 {
			return fmt.Errorf("plný list: %d/%v, want 4/nil", len(all), err)
		}
		// Default sort = first_seen DESC (sort=-first_seen_at).
		if all[0].ID != pD.ID {
			return fmt.Errorf("default DESC: prvý riadok %s, want %s", all[0].Fingerprint, pD.Fingerprint)
		}

		if n, _ := read.ListProblems(ctx, store.ProblemQuery{State: "active", Limit: 100}); len(n) != 2 {
			return fmt.Errorf("state=active: %d, want 2", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{EntityHost: "web01", Limit: 100}); len(n) != 2 {
			return fmt.Errorf("entity_host=web01: %d, want 2", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{EntityIP: "10.0.0.1", Limit: 100}); len(n) != 1 {
			return fmt.Errorf("entity_ip=10.0.0.1: %d, want 1", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{EntityHost: `we"b01`, Limit: 100}); len(n) != 0 {
			return fmt.Errorf("entity_host s úvodzovkou (json injection cesta): %d, want 0 a nie chyba", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{Flow: "raflowx", Limit: 100}); len(n) != 1 || n[0].ID != pA.ID {
			return fmt.Errorf("flow=raflowx: %d, want len 1 s pA", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{Since: t3, Limit: 100}); len(n) != 1 {
			return fmt.Errorf("since=t3 (first_seen >= t3): %d, want 1", len(n))
		}
		if n, _ := read.ListProblems(ctx, store.ProblemQuery{State: "active", EntityHost: "web01", Limit: 100}); len(n) != 1 || n[0].ID != pA.ID {
			return fmt.Errorf("kombinácia active+host web01: %d, want 1 s pA", len(n))
		}
		if n, err := read.ListProblems(ctx, store.ProblemQuery{State: "resolved", EntityHost: "db01", Limit: 100}); err != nil || len(n) != 0 {
			return fmt.Errorf("prázdna kombinácia: %d/%v, want 0/nil", len(n), err)
		}
		if _, err := read.ListProblems(ctx, store.ProblemQuery{Band: "P9", Limit: 10}); err == nil {
			return fmt.Errorf("band=P9: want chyba volajúceho, got nil")
		}

		// Keyset DESC + ASC roundtrip.
		for _, asc := range []bool{false, true} {
			paged := raTsKeysetWalk(t, func(cur *store.KeysetCursor) ([]store.KeysetCursor, error) {
				rows, err := read.ListProblems(ctx, store.ProblemQuery{Limit: 2, Cursor: cur, Ascending: asc})
				out := make([]store.KeysetCursor, len(rows))
				for i, p := range rows {
					out[i] = store.KeysetCursor{Ts: p.FirstSeen, ID: p.ID}
				}
				return out, err
			})
			want := ids(all)
			if asc {
				want = make([]pgtype.UUID, len(all))
				for i := range all {
					want[i] = all[len(all)-1-i].ID
				}
			}
			raAssertNoDupesGaps(t, want, paged)
		}
		return nil
	})
}

// TestProblemsListPriorityBands — P-band filter = SQL ekvivalent
// triage.AssignBands/Band (l4.go:250-356). Očakávania vyšlenené ručne z
// definície (N=13 v populácii, rank=(rn-1)/13):
//
//	rn1  A 1.00  → rank 0        → P1
//	rn2  B 0.90  → rank .0769    → P1 (top-10 %)
//	rn3  C 0.80  → rank .1538    → P2
//	rn4  D 0.70  → rank .2308    → P2 (top-25 %)
//	rn5..E,F             → P4 (low, mimo pásiem)
//	rn7  O 0.45 sev medium → P3  (medium váha vyhráva nad P4 bez ohľadu na rank)
//	rn8..G,H,I,J         → P4
//	rn12 K 0.05 sev critical → P1 (záchranná váha severity, l4.go:251)
//	rn13 L NULL skóre      → P4 (NULLS LAST — keby NULLS FIRST, L by bol P1:
//	                            práve toto rozlišuje aproximáciu od prieniku)
//	mimo populácie: M starý (last_seen >7d) low → P4 (ExcludedRank, len severity)
//	              N resolved critical → P1 (mimo percentílov, len záchranná váha)
func TestProblemsListPriorityBands(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxProblemRepository(db)
		now := testTime(0)
		inWindow := now.Add(-time.Hour)
		outWindow := now.Add(-8 * 24 * time.Hour)

		type row struct {
			fp    string
			score *float64
			sev   string
		}
		lows := []row{
			{"raB_A", f64(1.0), "low"}, {"raB_B", f64(0.9), "low"}, {"raB_C", f64(0.8), "low"},
			{"raB_D", f64(0.7), "low"}, {"raB_E", f64(0.6), "low"}, {"raB_F", f64(0.5), "low"},
			{"raB_G", f64(0.4), "low"}, {"raB_H", f64(0.3), "low"}, {"raB_I", f64(0.2), "low"},
			{"raB_J", f64(0.1), "low"},
		}
		ps := make([]store.ProblemInstance, 0, 15)
		for _, r := range lows {
			ps = append(ps, raProblem(r.fp, "active", r.sev, `[]`, inWindow, inWindow, r.score))
		}
		ps = append(ps,
			raProblem("raB_K", "active", "critical", `[]`, inWindow, inWindow, f64(0.05)),
			raProblem("raB_L", "active", "low", `[]`, inWindow, inWindow, nil),
			raProblem("raB_O", "active", "medium", `[]`, inWindow, inWindow, f64(0.45)),
			raProblem("raB_M", "active", "low", `[]`, outWindow, outWindow, f64(0.0)),
			raProblem("raB_N", "resolved", "critical", `[]`, outWindow, outWindow, f64(0.5)),
		)
		raSeedProblems(ctx, t, repos, ps...)

		byFP := make(map[string]bool, len(ps))
		for _, p := range ps {
			byFP[p.Fingerprint] = true
		}
		bandQuery := func(band string, now time.Time) (map[string]bool, error) {
			rows, err := read.ListProblems(ctx, store.ProblemQuery{Band: band, Now: now, Limit: 100})
			if err != nil {
				return nil, err
			}
			got := make(map[string]bool, len(rows))
			for _, p := range rows {
				got[p.Fingerprint] = true
			}
			return got, nil
		}
		wantSet := func(t *testing.T, got map[string]bool, want ...string) {
			t.Helper()
			if len(got) != len(want) {
				t.Errorf("band množina = %v, want %v", keysOf(got), want)
				return
			}
			for _, w := range want {
				if !got[w] {
					t.Errorf("chýba %s (got %v)", w, keysOf(got))
				}
			}
		}

		got, err := bandQuery("P1", now)
		if err != nil {
			return fmt.Errorf("band P1: %w", err)
		}
		wantSet(t, got, "raB_A", "raB_B", "raB_K", "raB_N")

		gotP2v, err := bandQuery("P2", now)
		if err != nil {
			return fmt.Errorf("band P2: %w", err)
		}
		wantSet(t, gotP2v, "raB_C", "raB_D")

		gotP3v, err := bandQuery("P3", now)
		if err != nil {
			return fmt.Errorf("band P3: %w", err)
		}
		wantSet(t, gotP3v, "raB_O")

		gotP4v, err := bandQuery("P4", now)
		if err != nil {
			return fmt.Errorf("band P4: %w", err)
		}
		wantSet(t, gotP4v, "raB_E", "raB_F", "raB_G", "raB_H", "raB_I", "raB_J", "raB_L", "raB_M")

		// Nulový Now = populácia prázdna (ExcludedRank everywhere): o bandoch
		// rozhoduje iba záchranná váha severity — P1 len critical.
		gotZero, err := bandQuery("P1", time.Time{})
		if err != nil {
			return fmt.Errorf("band P1 bez Now: %w", err)
		}
		wantSet(t, gotZero, "raB_K", "raB_N")

		// Uististenie, že derivácia je TOTAL PARTITION: zjednotenie bandov =
		// presne fixture množina (žiadny fp nesmie zostať bez bandu ani sa
		// objaviť v dvoch bandoch — CASE v SQL je total, ale test to viaže).
		merged := map[string]int{}
		for _, set := range []map[string]bool{got, gotP2v, gotP3v, gotP4v} {
			for fp := range set {
				merged[fp]++
			}
		}
		if len(merged) != len(byFP) {
			return fmt.Errorf("zjednotenie bandov = %d fp, fixture = %d", len(merged), len(byFP))
		}
		for fp := range byFP {
			if merged[fp] != 1 {
				return fmt.Errorf("fp %s v %d bandoch, want 1 (bandy sa prekrývajú?)", fp, merged[fp])
			}
		}
		return nil
	})
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// -- D6: investigations + verdict join ----------------------------------------

func raInvestigation(state string, startedAt time.Time, clusterID pgtype.UUID) store.Investigation {
	inv := store.Investigation{
		ID: store.NewID(), ProblemClusterID: clusterID, State: state, Attempt: 1,
	}
	if !startedAt.IsZero() {
		inv.StartedAt = tstz(startedAt)
	}
	return inv
}

func TestInvestigationsListJoinDeterminism(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxInvestigationRepository(db)
		clusterA := newCluster(ctx, t, repos)
		clusterB := newCluster(ctx, t, repos)

		base := testTime(-10 * time.Hour)
		verdicts := []string{"PROVEN", "ELIMINATED_ALL", "UNRESOLVED"}
		invs := make([]store.Investigation, 0, 12)
		for i := 0; i < 12; i++ {
			cluster := clusterA.ID
			if i%3 == 0 {
				cluster = clusterB.ID
			}
			state := "reported"
			if i%4 == 0 {
				state = "queued"
			}
			started := base.Add(time.Duration(i) * time.Hour)
			if state == "queued" {
				started = time.Time{} // nezačatá: started_at NULL
			}
			inv := raInvestigation(state, started, cluster)
			if err := repos.Investigations.Create(ctx, inv); err != nil {
				return fmt.Errorf("create investigation %d: %w", i, err)
			}
			invs = append(invs, inv)
			// Report len ku polovine — LEFT JOIN musí zniesť aj bez-report.
			if i%2 == 1 {
				rep := store.Report{
					ID: store.NewID(), InvestigationID: inv.ID,
					RootCauseStatus: verdicts[i%3], Markdown: "x",
					CreatedAt: base.Add(time.Duration(i)*time.Hour + time.Minute),
				}
				if i%3 == 0 {
					rep.VerifierVerdict = store.Text("confirmed")
				}
				// 000031 data_limited (requirement #177): jediný označený report —
				// očakávanie nižšie (ostatné riadky false vrátane bez-report).
				if i == 7 {
					rep.DataLimited = true
					rep.DataLimitedSources = []byte(`[{"name":"k8s_read","provenance":"attempt"}]`)
				}
				if err := repos.Reports.Create(ctx, rep); err != nil {
					return fmt.Errorf("create report %d: %w", i, err)
				}
			}
		}

		if n, err := read.ListInvestigations(ctx, store.InvestigationQuery{}); err != nil || len(n) != 0 {
			return fmt.Errorf("nulový query: %d/%v, want 0/nil", len(n), err)
		}

		// Plný list: 12 riadkov — join nezvyšuje riadky (1:1 UNIQUE viazba).
		all, err := read.ListInvestigations(ctx, store.InvestigationQuery{Limit: 100})
		if err != nil || len(all) != 12 {
			return fmt.Errorf("plný list: %d/%v, want 12/nil", len(all), err)
		}
		// Očakávané poradie: id DESC (UUIDv7 = chronologické).
		wantOrder := make([]store.Investigation, len(invs))
		copy(wantOrder, invs)
		for i := 1; i < len(wantOrder); i++ {
			for j := i; j > 0 && raUUIDLess(wantOrder[j].ID, wantOrder[j-1].ID); j-- {
				wantOrder[j], wantOrder[j-1] = wantOrder[j-1], wantOrder[j]
			}
		}
		// Očakávané ID vzostupne → revers pre DESC.
		wantDesc := make([]pgtype.UUID, len(wantOrder))
		for i := range wantOrder {
			wantDesc[i] = wantOrder[len(wantOrder)-1-i].ID
		}
		gotIDs := make([]pgtype.UUID, len(all))
		for i, row := range all {
			gotIDs[i] = row.ID
		}
		raAssertNoDupesGaps(t, wantDesc, gotIDs)

		// data_limited (000031, requirement #177): COALESCE joinu — označený report
		// (i=7) → true, všetky ostatné riadky (vrátane bez-report LEFT JOIN
		// NULy) → false, žiadny scan error na NULL.
		for _, row := range all {
			if want := row.ID == invs[7].ID; row.DataLimited != want {
				return fmt.Errorf("data_limited riadku %s = %v, want %v", row.ID, row.DataLimited, want)
			}
		}

		// Determinizmus joinu: druhý rovnaký dopyt = identické poradie.
		all2, err := read.ListInvestigations(ctx, store.InvestigationQuery{Limit: 100})
		if err != nil {
			return fmt.Errorf("druhý plný list: %w", err)
		}
		for i := range all {
			if all[i].ID != all2[i].ID {
				return fmt.Errorf("poradie sa medzi dvoma rovnakými dopytmi zmenilo (join nedeterministický)")
			}
		}

		// Keyset po 5 cez join: no dupes, no gaps, poradie = plný list
		// (verdict join nesmie prehodiť keyset — Požiadavka S1).
		paged := raWalk(t, func(cur *store.KeysetCursor) ([]pgtype.UUID, error) {
			q := store.InvestigationQuery{Limit: 5}
			if cur != nil {
				q.CursorID = cur.ID
			}
			rows, err := read.ListInvestigations(ctx, q)
			out := make([]pgtype.UUID, len(rows))
			for i, r := range rows {
				out[i] = r.ID
			}
			return out, err
		})
		raAssertNoDupesGaps(t, wantDesc, paged)

		// Verdict filter: PROVEN je podmnožina plného poradia; bez-report
		// riadky vylúčené (LEFT JOIN semanticky INNER pri nastavenom filtri).
		proven, err := read.ListInvestigations(ctx, store.InvestigationQuery{Verdict: "PROVEN", Limit: 100})
		if err != nil || len(proven) == 0 || len(proven) >= 12 {
			return fmt.Errorf("verdict=PROVEN: %d/%v, want (0,12)", len(proven), err)
		}
		for _, row := range proven {
			if row.RootCauseStatus.String != "PROVEN" {
				return fmt.Errorf("verdict filter prepustil %q", row.RootCauseStatus.String)
			}
		}
		// Podmnožinová kontrola voči plnému poradiu.
		pos := 0
		for _, row := range proven {
			found := false
			for pos < len(gotIDs) {
				if gotIDs[pos] == row.ID {
					pos++
					found = true
					break
				}
				pos++
			}
			if !found {
				return fmt.Errorf("verdict list nie je podmnožina/plné poradie (id %s)", row.ID)
			}
		}

		// Ďalšie filtre + kombinácie.
		if n, _ := read.ListInvestigations(ctx, store.InvestigationQuery{State: "queued", Limit: 100}); len(n) != 3 {
			return fmt.Errorf("state=queued: %d, want 3", len(n))
		}
		if n, _ := read.ListInvestigations(ctx, store.InvestigationQuery{ProblemClusterID: clusterB.ID, Limit: 100}); len(n) != 4 {
			return fmt.Errorf("problem_id=clusterB: %d, want 4", len(n))
		}
		// since vylúči nezačaté (started_at NULL) + staršie začiatky:
		// začatí s i ∈ {1,2,3,5,6,7,9,10,11}; started ≥ base+6h ⇒ i ∈ {6,7,9,10,11}.
		if n, _ := read.ListInvestigations(ctx, store.InvestigationQuery{Since: base.Add(6 * time.Hour), Limit: 100}); len(n) != 5 {
			return fmt.Errorf("since=base+6h: %d, want 5", len(n))
		}
		return nil
	})
}

// -- D12: stats ---------------------------------------------------------------

func TestStatsVerdictAndTokenCostByDay(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		stats := store.NewPgxStatsReader(db)
		cluster := newCluster(ctx, t, repos)

		day1 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		day2 := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
		day3 := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)

		mk := func(state string, finished, created time.Time, cost int64, status string, withReport bool, verdict pgtype.Text) {
			inv := store.Investigation{
				ID: store.NewID(), ProblemClusterID: cluster.ID, State: state, Attempt: 1, TokenCost: cost,
			}
			if !finished.IsZero() {
				inv.FinishedAt = tstz(finished)
			}
			if err := repos.Investigations.Create(ctx, inv); err != nil {
				t.Fatalf("create investigation: %v", err)
			}
			if withReport {
				rep := store.Report{
					ID: store.NewID(), InvestigationID: inv.ID,
					RootCauseStatus: status, Markdown: "x", CreatedAt: created,
					VerifierVerdict: verdict,
				}
				if err := repos.Reports.Create(ctx, rep); err != nil {
					t.Fatalf("create report: %v", err)
				}
			}
		}

		mk("reported", day1.Add(2*time.Hour), day1.Add(3*time.Hour), 100, "PROVEN", true, store.Text("confirmed"))
		mk("reported", day1.Add(5*time.Hour), day1.Add(5*time.Hour+time.Minute), 50, "ELIMINATED_ALL", true, store.NullText())
		mk("reported", day2.Add(1*time.Hour), day2.Add(1*time.Hour), 200, "PROVEN", true, store.Text("rejected"))
		// Bez finished_at: TokenCostByDay ho MUSÍ vylúčiť (bez uzavretej účtovky).
		mk("stalled", time.Time{}, day2.Add(4*time.Hour), 999, "UNRESOLVED", true, store.NullText())
		// Report mimo okna (day3) — dlaždice ho nesmie zachytiť.
		mk("reported", day3.Add(time.Hour), day3.Add(time.Hour), 10, "UNRESOLVED", true, store.NullText())

		// [from, to) dlaždice: menšie okná súčet = veľké okno.
		sumReports := func(from, to time.Time) int64 {
			rows, err := stats.VerdictStatsByDay(ctx, from, to)
			if err != nil {
				t.Fatalf("VerdictStatsByDay: %v", err)
			}
			var n int64
			for _, r := range rows {
				n += r.Reports
			}
			return n
		}
		if got := sumReports(day1, day2); got != 2 {
			t.Errorf("deň1 reporty = %d, want 2", got)
		}
		if got := sumReports(day2, day3); got != 2 {
			t.Errorf("deň2 reporty = %d, want 2 (stalled s finished NULL má report — report counted, cost nie)", got)
		}
		if big, tiled := sumReports(day1, day3), sumReports(day1, day2)+sumReports(day2, day3); big != tiled {
			t.Errorf("dlaždice: veľké okno %d ≠ súčet %d", big, tiled)
		}

		// Pass-rate podklad: deň1 = confirmed 1 + NULL 1 → volajúci deriuje 1/2.
		rows, err := stats.VerdictStatsByDay(ctx, day1, day2)
		if err != nil {
			return fmt.Errorf("VerdictStatsByDay deň1: %w", err)
		}
		var pass, total int64
		for _, r := range rows {
			total += r.Reports
			if r.VerifierVerdict == "confirmed" {
				pass += r.Reports
			}
		}
		if total != 2 || pass != 1 {
			t.Errorf("deň1 pass-podklad = %d/%d, want 1/2", pass, total)
		}
		for _, r := range rows {
			if !r.Day.Equal(day1) {
				t.Errorf("deň riadku = %s, want %s (date_trunc UTC)", r.Day, day1)
			}
		}

		// Token cost: deň1 150, deň2 200 (999 bez finished_vylúčený).
		costs, err := stats.TokenCostByDay(ctx, day1, day3)
		if err != nil {
			return fmt.Errorf("TokenCostByDay: %w", err)
		}
		if len(costs) != 2 {
			t.Fatalf("dnov token cost = %d, want 2", len(costs))
		}
		if !costs[0].Day.Equal(day1) || costs[0].TokenCost != 150 {
			t.Errorf("deň1 = %s/%d, want %s/150", costs[0].Day, costs[0].TokenCost, day1)
		}
		if !costs[1].Day.Equal(day2) || costs[1].TokenCost != 200 {
			t.Errorf("deň2 = %s/%d, want %s/200 (stalled 999 bez finished_at musel byť vylúčený)", costs[1].Day, costs[1].TokenCost, day2)
		}

		// Invertované/prázdne okno = nil, nie chyba (konvencia CountCreatedBetween).
		if r, err := stats.VerdictStatsByDay(ctx, day3, day1); err != nil || r != nil {
			t.Errorf("invertované okno verdict: %v/%v, want nil/nil", r, err)
		}
		if r, err := stats.TokenCostByDay(ctx, day1, day1); err != nil || r != nil {
			t.Errorf("prázdne okno cost: %v/%v, want nil/nil", r, err)
		}
		return nil
	})
}

// TestProblemBandCountsTruthful — (UI-6, D1/D3): BandCounts vracia
// COUNT(*) nad TOU ISTOU D1 klasifikáciou ako ListProblems(Band) — bez LIMITu;
// súčet P1..P4 == Total == počet state='active'; D2 24h okná P1 sú dve po sebe
// idúce okná nad last_seen. Dôkaz AK „kpi.P1 == počet P1 z percentileBandWindow".
func TestProblemBandCountsTruthful(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		read := store.NewPgxProblemRepository(db)
		now := testTime(0)
		inWindow := now.Add(-time.Hour)
		prevWindow := now.Add(-30 * time.Hour)
		oldWindow := now.Add(-8 * 24 * time.Hour)

		ps := make([]store.ProblemInstance, 0, 17)
		// 12 aktívnych critical = P1 bez ohľadu na rank: 5 nových (24h), 3 v
		// predchádzajúcom 24h okne, 2 staršie než 48h (ešte v 7d populácii) a
		// 2 mimo 7d populácie (band padá na záchrannú váhu severity).
		seen := []time.Time{
			inWindow, inWindow, inWindow, inWindow, inWindow,
			prevWindow, prevWindow, prevWindow,
			now.Add(-70 * time.Hour), now.Add(-80 * time.Hour),
			oldWindow, oldWindow,
		}
		for i, last := range seen {
			ps = append(ps, raProblem(fmt.Sprintf("raC_crit_%02d", i), "active", "critical",
				`[]`, last, last, f64(0.9-float64(i)/100)))
		}
		// 3 aktívne low v 7d okne (o ich bandoch rozhoduje rank) + 1 aktívny low
		// mimo okna (P4 záchrannou váhou). Resolved critical nesmie vstúpiť do
		// počtu aktívnych (D3: počet nad predikátom zoznamu).
		for i := 0; i < 3; i++ {
			ps = append(ps, raProblem(fmt.Sprintf("raC_low_%02d", i), "active", "low",
				`[]`, inWindow, inWindow, f64(0.5-float64(i)/100)))
		}
		ps = append(ps,
			raProblem("raC_old", "active", "low", `[]`, oldWindow, oldWindow, f64(0.01)),
			raProblem("raC_res", "resolved", "critical", `[]`, oldWindow, oldWindow, f64(0.5)))
		raSeedProblems(ctx, t, repos, ps...)

		counts, err := read.BandCounts(ctx, now)
		if err != nil {
			return fmt.Errorf("BandCounts: %w", err)
		}
		if counts.P1 != 12 {
			t.Errorf("BandCounts.P1 = %d, očakávame 12 (critical = P1 vždy, D1)", counts.P1)
		}
		if counts.Total != 16 {
			t.Errorf("BandCounts.Total = %d, očakávame 16 aktívnych", counts.Total)
		}
		if sum := counts.P1 + counts.P2 + counts.P3 + counts.P4; sum != counts.Total {
			t.Errorf("P1..P4 súčet = %d != Total = %d (D1 musí pokryť každý riadok)", sum, counts.Total)
		}
		if counts.P1New24h != 5 || counts.P1Prev24h != 3 {
			t.Errorf("D2 okná: new24h=%d prev24h=%d, očakávame 5/3", counts.P1New24h, counts.P1Prev24h)
		}
		// AK: kpi.P1 == počet P1 z percentileBandWindow (ten istý zoznam ako UI).
		rows, err := read.ListProblems(ctx, store.ProblemQuery{Band: "P1", State: "active", Now: now, Limit: 200})
		if err != nil {
			return fmt.Errorf("ListProblems P1: %w", err)
		}
		if len(rows) != int(counts.P1) {
			t.Errorf("ListProblems(P1, active) = %d, BandCounts.P1 = %d (musia sa rovnať — D1/D3)", len(rows), counts.P1)
		}
		if counts.P1 <= 10 {
			t.Errorf("BandCounts.P1 = %d, AK #291 žiada > 10 (cap sa do počtu nesmie premietať)", counts.P1)
		}
		return nil
	})
}

// raUUIDv7At — UUIDv7 s explicitným časom (48-bit ms prefix) a pevným tailom.
// Test potrebuje „posledná investigácia" (ORDER BY i.id DESC) bez závislosti
// na hodinách stroja: store.NewID berie ms z time.Now, takže dve volania v tej
// istej milisekunde majú náhodný tail a poradie by bolo nedeterministické.
func raUUIDv7At(ms int64) pgtype.UUID {
	var b [16]byte
	b[0] = byte((ms >> 40) & 0xff)
	b[1] = byte((ms >> 32) & 0xff)
	b[2] = byte((ms >> 24) & 0xff)
	b[3] = byte((ms >> 16) & 0xff)
	b[4] = byte((ms >> 8) & 0xff)
	b[5] = byte(ms & 0xff)
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // variant RFC 4122/9562
	for i := 9; i < 16; i++ {
		b[i] = 0xa5 // pevný tail: rovnaké ms + rovnaký tail = rovnaké UUID
	}
	return pgtype.UUID{Bytes: b, Valid: true}
}

// raCountingDB — obal store.DB počítajúci dotazy. Dôkaz anti-N+1 pre zoznam
// problémov (UI-7): verdict-first polia musia prísť z JEDNÉHO
// statementu, nie z dotazu na každý riadok.
type raCountingDB struct {
	store.DB
	query    int
	queryRow int
}

func (c *raCountingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.query++
	return c.DB.Query(ctx, sql, args...)
}

func (c *raCountingDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.queryRow++
	return c.DB.QueryRow(ctx, sql, args...)
}

// TestProblemsListVerdictAnchorsByInstanceId — SQL parita verdict-first riadkov
// zoznamu (UI-7) pre známe seed riadky
//
//   - verdict + inv stav = POSLEDNÁ investigácia klastra (LATERAL ORDER BY i.id
//     DESC), verdict z jej reportu (report je 1:1 — unique index),
//   - has_pending_review = EXISTS pending review_queue bod nad investigáciami
//     klastra,
//   - occ_24h/occ_prev = výskyty presnej zhody fingerprintu v 24 h / pred. 24 h,
//   - K-12: väzba ide cez problem_instance.id, NIE cez prefix fingerprintu —
//     druhý problém so zhodným 8-znakovým prefixom musí ostať bez verdictu,
//   - anti-N+1: celý zoznam = jeden dotaz (raCountingDB).
func TestProblemsListVerdictAnchorsByInstanceId(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0).UTC()
		inWindow := now.Add(-time.Hour)

		// K-12 nástraha: spoločný 8-znakový prefix, rôzna identita problému.
		const sharedPrefix = "k12uipfx"
		fpMember := sharedPrefix + "-member-10009"
		fpStranger := sharedPrefix + "-stranger-10007"
		member := raProblem(fpMember, "active", "high",
			`[{"type":"ip","value":"192.0.2.9"},{"type":"service","value":"api-gw"}]`,
			inWindow, inWindow, f64(0.8))
		stranger := raProblem(fpStranger, "active", "high",
			`[{"type":"ip","value":"10.0.0.7"}]`, inWindow, inWindow, f64(0.7))
		raSeedProblems(ctx, t, repos, member, stranger)

		// Klaster obsahuje VÝHRADNE member; stranger zdieľa len prefix.
		cluster := store.ProblemCluster{
			ID: raUUIDv7At(now.Add(-5 * time.Hour).UnixMilli()), Category: "network",
			SharedAnchors: []byte(`[]`), CreatedAt: now, UpdatedAt: now,
		}
		if err := repos.Clusters.Create(ctx, cluster); err != nil {
			return fmt.Errorf("create cluster: %w", err)
		}
		if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: cluster.ID, ProblemInstanceID: member.ID,
			MergedAt: now, MergedBy: store.Text("ui7-test"),
		}); err != nil {
			return fmt.Errorf("add member: %w", err)
		}

		// Dve investigácie klastra: staršia 'reported' BEZ reportu, novšia
		// 'investigating' s reportom PROVEN. LATERAL musí vziať novšiu — inak by
		// inv stav bol 'reported' a verdict prázdny (join by nesedel na li.id).
		olderInv := raUUIDv7At(now.Add(-2 * time.Hour).UnixMilli())
		newerInv := raUUIDv7At(now.Add(-time.Hour).UnixMilli())
		for _, inv := range []struct {
			id    pgtype.UUID
			state string
		}{{olderInv, "reported"}, {newerInv, "investigating"}} {
			if _, err := db.Exec(ctx,
				`INSERT INTO investigation (id, problem_cluster_id, state) VALUES ($1, $2, $3)`,
				inv.id, cluster.ID, inv.state); err != nil {
				return fmt.Errorf("insert investigation %s: %w", inv.state, err)
			}
		}
		if _, err := db.Exec(ctx,
			`INSERT INTO report (id, investigation_id, root_cause_status, confidence, markdown, "json")
			 VALUES ($1, $2, 'PROVEN', 0.9, '# report', '{}'::jsonb)`,
			raUUIDv7At(now.Add(-time.Hour).Add(time.Millisecond).UnixMilli()), newerInv); err != nil {
			return fmt.Errorf("insert report: %w", err)
		}
		// Pending review bod nad NOVŠOU investigáciou → ⚑ pre member riadok.
		if _, err := db.Exec(ctx,
			`INSERT INTO review_queue (investigation_id, kind, statement) VALUES ($1, 'disputed_proven', 'nález')`,
			newerInv); err != nil {
			return fmt.Errorf("insert review_queue: %w", err)
		}

		// Trend okná: member 3× za 24 h + 2× za pred. 24 h; event starší ako
		// 48 h a event cudzieho fingerprintu (rovnaký prefix!) sa nesmú počítať.
		raSeedEvents(ctx, t, repos,
			raEvent("logs", fpMember, "high", now.Add(-time.Hour), "m1"),
			raEvent("logs", fpMember, "high", now.Add(-2*time.Hour), "m2"),
			raEvent("logs", fpMember, "high", now.Add(-3*time.Hour), "m3"),
			raEvent("logs", fpMember, "high", now.Add(-25*time.Hour), "m4"),
			raEvent("logs", fpMember, "high", now.Add(-30*time.Hour), "m5"),
			raEvent("logs", fpMember, "high", now.Add(-72*time.Hour), "m6"),
			raEvent("logs", fpStranger, "high", now.Add(-time.Hour), "s1"),
		)

		cdb := &raCountingDB{DB: db}
		read := store.NewPgxProblemRepository(cdb)
		rows, err := read.ListProblems(ctx, store.ProblemQuery{Now: now, Limit: 100})
		if err != nil {
			return fmt.Errorf("ListProblems: %w", err)
		}
		if len(rows) != 2 {
			return fmt.Errorf("ListProblems = %d riadkov, want 2", len(rows))
		}

		// Anti-N+1: jeden list statement, žiadny per-riadok dotaz.
		if cdb.query != 1 || cdb.queryRow != 0 {
			return fmt.Errorf("dotazy zoznamu = Query %d / QueryRow %d, want 1/0 (N+1 na verdict je zakázané)",
				cdb.query, cdb.queryRow)
		}

		byFP := make(map[string]store.ProblemInstance, len(rows))
		for _, p := range rows {
			byFP[p.Fingerprint] = p
			if p.Band != "P1" && p.Band != "P2" && p.Band != "P3" && p.Band != "P4" {
				t.Errorf("band %q pre %s, want P1..P4 (D1 je total partition)", p.Band, p.Fingerprint)
			}
		}

		got := byFP[fpMember]
		if !got.Verdict.Valid || got.Verdict.String != "PROVEN" {
			t.Errorf("member verdict = %+v, want PROVEN (report novej investigácie)", got.Verdict)
		}
		if !got.InvestigationState.Valid || got.InvestigationState.String != "investigating" {
			t.Errorf("member inv_state = %+v, want investigating (POSLEDNÁ investigácia, nie staršia 'reported')",
				got.InvestigationState)
		}
		if !got.HasPendingReview {
			t.Errorf("member has_pending_review = false, want true (pending review_queue nad novšou investigáciou)")
		}
		if got.Occ24h != 3 || got.OccPrev24h != 2 {
			t.Errorf("member occ = %d/%d, want 3/2 (presná zhoda fingerprintu, okná 24 h/48 h)",
				got.Occ24h, got.OccPrev24h)
		}

		other := byFP[fpStranger]
		if other.InvestigationState.Valid || other.Verdict.Valid || other.HasPendingReview {
			t.Errorf("stranger (zhodný 8-znakový prefix) dostal verdict/inv/pending: %+v / %+v / %v — K-12 väzba musí ísť cez problem_instance.id",
				other.InvestigationState, other.Verdict, other.HasPendingReview)
		}
		if other.Occ24h != 1 || other.OccPrev24h != 0 {
			t.Errorf("stranger occ = %d/%d, want 1/0 (vlastný fingerprint, nie prefix membera)",
				other.Occ24h, other.OccPrev24h)
		}
		return nil
	})
}

// TestProblemsListD2TimeWindows — D2 časové okná na hraniciach
// DNES je kalendárny deň Europe/Bratislava (NIE 24 h), 24H je POSUVNÉ okno
// (NIE od polnoci). Štyri riadky okolo hraníc preto musia v každom okne
// vypadnúť inak — zámena dvoch definícií zhody (kalendárny deň vs 24 h)
// zhodí počty 1/3 na 3/1. Parita D3: ChipCounts.Total == len(ListProblems)
// v tom istom okne — číslo chipu nesmie závisieť od LIMIT stránky (K-8).
func TestProblemsListD2TimeWindows(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		// Issue #386/D2: produkcia defaultuje UTC, tento test drží PARITU
		// s pôvodnou zapečenou zónou — deň sa pinuje na Europe/Bratislava.
		repos := store.NewRepos(db, store.WithDayZone("Europe/Bratislava"))
		read := store.NewPgxProblemRepository(db, "Europe/Bratislava")

		// Pevné „teraz" = 2026-11-16 12:00 UTC (13:00 Europe/Bratislava).
		// November je zimný čas (CET = UTC+1), takže offset je jednoznačný aj
		// bez tzdata v obraze (rovnaký fallback ako gui_problems_filters_gui_test.go:559).
		// Rovnaké „teraz" ide do ListProblems aj ChipCounts — spoločná hranica.
		now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
		loc, err := time.LoadLocation("Europe/Bratislava")
		if err != nil {
			loc = time.FixedZone("CET", 3600)
		}
		dayStart := time.Date(2026, 11, 16, 0, 0, 0, 0, loc) // = 2026-11-15 23:00 UTC

		inToday := raProblem("raD2_today", "active", "high", `[]`,
			dayStart.Add(time.Minute), dayStart.Add(time.Minute), nil)
		outToday := raProblem("raD2_yesterday", "active", "high", `[]`,
			dayStart.Add(-time.Minute), dayStart.Add(-time.Minute), nil)
		back23h := raProblem("raD2_23h", "active", "medium", `[]`,
			now.Add(-23*time.Hour), now.Add(-23*time.Hour), nil)
		back25h := raProblem("raD2_25h", "active", "low", `[]`,
			now.Add(-25*time.Hour), now.Add(-25*time.Hour), nil)
		raSeedProblems(ctx, t, repos, inToday, outToday, back23h, back25h)

		all := map[string]bool{"raD2_today": true, "raD2_yesterday": true, "raD2_23h": true, "raD2_25h": true}
		cases := []struct {
			window string
			want   map[string]bool
		}{
			// dayStart+1min áno; dayStart−1min ani −23h (pred polnocou) nie.
			{"dnes", map[string]bool{"raD2_today": true}},
			// posuvné okno od now−24h: −23h áno, −25h nie; oba okolo polnoci áno.
			{"24h", map[string]bool{"raD2_today": true, "raD2_yesterday": true, "raD2_23h": true}},
			{"7d", all}, // default zoznamu
			{"all", all},
		}
		for _, c := range cases {
			rows, err := read.ListProblems(ctx, store.ProblemQuery{
				Now: now, TimeWindow: c.window, Limit: 100,
			})
			if err != nil {
				return fmt.Errorf("okno %q: ListProblems: %w", c.window, err)
			}
			if len(rows) != len(c.want) {
				return fmt.Errorf("okno %q: %d riadkov, want %d", c.window, len(rows), len(c.want))
			}
			for _, p := range rows {
				if !c.want[p.Fingerprint] {
					return fmt.Errorf("okno %q: neočakávaný riadok %s (last_seen=%s, now=%s, dayStart=%s)",
						c.window, p.Fingerprint, p.LastSeen.UTC().Format(time.RFC3339),
						now.Format(time.RFC3339), dayStart.UTC().Format(time.RFC3339))
				}
			}
			counts, err := read.ChipCounts(ctx, now, c.window, false)
			if err != nil {
				return fmt.Errorf("okno %q: ChipCounts: %w", c.window, err)
			}
			if counts.Total != int64(len(rows)) {
				return fmt.Errorf("okno %q: ChipCounts.Total=%d, len(list)=%d — D3 parita (LIMIT nesmie vstúpiť do počtu)",
					c.window, counts.Total, len(rows))
			}
			if counts.Review != 0 {
				return fmt.Errorf("okno %q: ChipCounts.Review=%d, want 0 (žiadny pending review bod)", c.window, counts.Review)
			}
		}
		return nil
	})
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-8: TestProblemsListD2TimeWindows — DNES kalendárny deň Europe/Bratislava vs posuvné 24h okno na hraniciach dayStart±1min a now−23h/−25h; ChipCounts.Total == len(ListProblems) parita pre každé okno)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-7: TestProblemsListVerdictAnchorsByInstanceId — SQL parita verdict/inv_state/pending/occ okien, K-12 väzba cez problem_instance.id, anti-N+1 1 statement)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-6: TestProblemBandCountsTruthful — BandCounts == ListProblems(Band) parity, P1..P4 == Total == aktívne, D2 okná 5/3, P1 > 10)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
