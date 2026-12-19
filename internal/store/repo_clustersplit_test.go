// Atómový split klastra (requirement frozen-spec S4, F-205
// E-03/E-03b). Testy cvičia REPOZITÁRNY recept rozdelenia — presne tú
// sekvenciu Get source → cieľ Get-or-Create → per člen RemoveMember(source) +
// AddMember(target), ktorú robí cmd adaptér (cmd/gnothective/clustersplit.go:Split)
// nad jednou pgx transakciou — ale na úrovni store.DB (pool/tX), nie cmd wrappera
// (internal nesmie importovať cmd). Recept je tu zrekonštruovaný ako splitRecipeDB,
// aby test dokázal AK-1 (atomickosť), AK-2 (FK/PK integrita) proti živému Postgresu
// pomocou house helperov withTx / withTxWantErr / withCommittedTx (main_test.go).
//
// AK-3 (vlákna sa po splite rozdelia) je v internal/core/notify/threading_split_test.go.
//
// DB testy: testcontainers postgres:17.10-alpine (main_test.go), skip bez Dockera;
// -count=1-safe — každý test si sadí UNIQUE klaster/inštancie (store.NewID, unikátne
// fingerprinty), takže behy medzi sebou ani pri -count>1 nekolízu (pitfall note).
// Committed testy riadky SKUTOČNE zapisujú, preto si každý svoj klaster/inštancie
// sám odmaže v t.Cleanup (inak by ostali v zdieľanej DB a rozbili withTx-izoláciu).
package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// splitRecipeDB — recept z cmd/gnothective/clustersplit.go:Split (BEZ api mapovania),
// nad store.DB (pool alebo tx): Get source → cieľ Get-or-Create → per člen
// RemoveMember(source) + AddMember(target). createTarget = VYTVORIŤ nový klaster
// (kopíruje kategóriu + shared_anchors zo zdroja, id-gen store.NewID()); inak použije
// existujúci targetID. dedup členov (poradím zachovaná) pred cyklom — inak by druhý
// RemoveMember toho istého člena vrátil ErrNotFound (falošný member-not-in-source,
// zrkadlo parseAndDedupeMembers v adaptéri). moved = počet skutočne presunutých.
// Návrat: (cieľové ID, moved, prvá store chyba reťaze) — caller ju buď očakáva
// (withTxWantErr), alebo na ňu failne (withTx / withCommittedTx).
func splitRecipeDB(ctx context.Context, db store.DB, sourceID pgtype.UUID, createTarget bool, targetID pgtype.UUID, rawMembers []pgtype.UUID, now time.Time) (pgtype.UUID, int, error) {
	repos := store.NewRepos(db)
	source, err := repos.Clusters.Get(ctx, sourceID)
	if err != nil {
		return targetID, 0, err
	}
	members := dedupeClusterMembers(rawMembers)
	finalTarget := targetID
	if createTarget {
		finalTarget = store.NewID()
		if err = repos.Clusters.Create(ctx, store.ProblemCluster{
			ID:            finalTarget,
			Category:      source.Category,
			SharedAnchors: source.SharedAnchors,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			return targetID, 0, err
		}
	}
	moved := 0
	for _, m := range members {
		if err = repos.Clusters.RemoveMember(ctx, sourceID, m); err != nil {
			return finalTarget, moved, err
		}
		if err = repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID:         finalTarget,
			ProblemInstanceID: m,
			MergedAt:          now,
			MergedBy:          store.Text("split-test"),
		}); err != nil {
			return finalTarget, moved, err
		}
		moved++
	}
	return finalTarget, moved, nil
}

// dedupeClusterMembers — poradím zachovaná deduplikácia UUID (zrkadlo
// parseAndDedupeMembers v cmd adaptéri, clustersplit.go). pgtype.UUID je porovnateľný
// ([16]byte + Valid), takže ide priamo ako map kľúč.
func dedupeClusterMembers(ids []pgtype.UUID) []pgtype.UUID {
	seen := make(map[pgtype.UUID]struct{}, len(ids))
	out := make([]pgtype.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// seedSplitSource — zdrojový (alebo cieľový) klaster + n problémových inštancií +
// členov, priamo nad poolom (commitnuté). Vracia ID klastra + ID inštancií (členov).
// Unique ID-y/fingerprinty (store.NewID) = žiadna kolízia medzi behmi ani pri -count>1.
func seedSplitSource(t *testing.T, n int) (pgtype.UUID, []pgtype.UUID) {
	t.Helper()
	pool := requirePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()
	repos := store.NewRepos(pool)
	src := newCluster(ctx, t, repos)
	insts := make([]pgtype.UUID, 0, n)
	for i := 0; i < n; i++ {
		inst := idemProblemFor("split-"+store.NewID().String(), testTime(-time.Hour))
		if err := repos.Problems.Create(ctx, inst); err != nil {
			t.Fatalf("create problem instance: %v", err)
		}
		if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID:         src.ID,
			ProblemInstanceID: inst.ID,
			MergedAt:          testTime(0),
			MergedBy:          store.Text("seed"),
		}); err != nil {
			t.Fatalf("add member: %v", err)
		}
		insts = append(insts, inst.ID)
	}
	return src.ID, insts
}

// cleanupSplit — odstráni klaster (ON DELETE CASCADE zmaže jeho členov, E-03b) +
// osirelé problem_instance riadky. Volané v t.Cleanup po committed testoch, aby
// riadky nezostali v zdieľanej DB.
func cleanupSplit(ctx context.Context, db store.DB, clusterIDs []pgtype.UUID, instanceIDs []pgtype.UUID) error {
	for _, id := range clusterIDs {
		if _, err := db.Exec(ctx, `DELETE FROM problem_cluster WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete cluster %s: %w", id, err)
		}
	}
	for _, id := range instanceIDs {
		if _, err := db.Exec(ctx, `DELETE FROM problem_instance WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete instance %s: %w", id, err)
		}
	}
	return nil
}

// countMembers — pomocný count členov klastra priamo z db (pool mimo tx).
func countMembers(ctx context.Context, db store.DB, clusterID pgtype.UUID) (int64, error) {
	return store.NewRepos(db).Clusters.MemberCount(ctx, clusterID)
}

// ---- AK-2: happy path, nový cieľový klaster (commit + pool re-read) -----------

// TestClusterSplitHappyPathNewCluster — presun všetkých členov zdroja do NOVÉHO
// klastra: po commite target má presne 3 členov, zdroj 0 (empty-source legal),
// členovia ukazujú do targetu (FK/PK intact), target kopíruje kategóriu + anchors.
func TestClusterSplitHappyPathNewCluster(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 3)
	allInsts := append([]pgtype.UUID{}, srcInsts...)
	var target pgtype.UUID // recept (createTarget) vytvorí nový klaster → očistiť v cleanup
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src, target}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	var moved int
	now := testTime(0)
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			var err error
			target, moved, err = splitRecipeDB(ctx, db, src, true, pgtype.UUID{}, srcInsts, now)
			return err
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			tm, err := repos.Clusters.ListMembers(ctx, target)
			if err != nil {
				return fmt.Errorf("target ListMembers po commite: %w", err)
			}
			eq(t, "target member count", len(tm), 3)
			for _, m := range tm {
				eq(t, "member→target FK (cluster_id)", m.ClusterID, target)
			}
			if !sameUUIDSet(memberIDs(tm), srcInsts) {
				return fmt.Errorf("target members = %v, want %v (všetci presunutí, FK/PK intact)", memberIDs(tm), srcInsts)
			}
			sc, err := countMembers(ctx, db, src)
			if err != nil {
				return fmt.Errorf("source MemberCount: %w", err)
			}
			eq(t, "source remaining (empty-source legal)", sc, int64(0))
			// nový klaster dedí kategóriu + shared_anchors zo zdroja (frozen-spec "copy category")
			tc, err := repos.Clusters.Get(ctx, target)
			if err != nil {
				return fmt.Errorf("target Get: %w", err)
			}
			srcC, err := repos.Clusters.Get(ctx, src)
			if err != nil {
				return fmt.Errorf("source Get: %w", err)
			}
			eq(t, "target category copied from source", tc.Category, srcC.Category)
			jsonEq(t, "target shared_anchors copied from source", tc.SharedAnchors, string(srcC.SharedAnchors))
			return nil
		})
	eq(t, "moved count", moved, 3)
}

// ---- AK-1: atomickosť — zlyhanie v strede tx → FULL rollback (žiadny partial state)

// TestClusterSplitAtomicRollback — recept presunie člen 1 do nového targetu, potom
// FK porušenie (AddMember do neexistujúceho klastra = problem_cluster_member_cluster_fkey)
// → celá tx sa preruší a s withTxWantErr zahodí. Dôkaz pool re-readom: každá inštancia
// patrí EXAKTNE do zdroja (len 1 klaster), nič sa nepresunulo (žiadny polo-rozdelený stav).
func TestClusterSplitAtomicRollback(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 2)
	allInsts := append([]pgtype.UUID{}, srcInsts...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	// recept: presun člen 1 + vytvor target, potom úmyselné FK porušenie na člen 2.
	withTxWantErr(t, "problem_cluster_member_cluster_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		newTarget := store.NewID()
		if err := repos.Clusters.Create(ctx, store.ProblemCluster{
			ID: newTarget, Category: "network", CreatedAt: testTime(0), UpdatedAt: testTime(0),
		}); err != nil {
			return err
		}
		if err := repos.Clusters.RemoveMember(ctx, src, srcInsts[0]); err != nil {
			return err
		}
		if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: newTarget, ProblemInstanceID: srcInsts[0], MergedAt: testTime(0), MergedBy: store.Text("x"),
		}); err != nil {
			return err
		}
		// FK porušenie: člen do neexistujúceho cieľového klastra (celá tx sa tým preruší).
		return repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: store.NewID(), ProblemInstanceID: srcInsts[1], MergedAt: testTime(0), MergedBy: store.Text("x"),
		})
	})

	// pool re-read: každá inštancia patrí práve do jedného klastra = zdroja (full rollback).
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()
	repos := store.NewRepos(pool)
	for _, inst := range srcInsts {
		clusters, err := repos.Clusters.ListClustersForInstance(ctx, inst, 10)
		if err != nil {
			t.Fatalf("ListClustersForInstance %s po rollback: %v", inst, err)
		}
		eq(t, "instance "+inst.String()+" patrí do 1 klastra (nič presunuté)", len(clusters), 1)
		if len(clusters) == 1 {
			eq(t, "instance "+inst.String()+" zostala v zdroji", clusters[0].ID, src)
		}
	}
}

// ---- member-not-in-source: RemoveMember ErrNotFound → nič sa nezapíše

// TestClusterSplitMemberNotInSource — RemoveMember(source, člen-mimo-zdroja) vráti
// ErrNotFound (adaptér → 409). Recept nad withTx chybu akceptuje a tx sa vráti;
// pool re-read potvrdí že pôvodný člen zdroja ostal (žiadny partial state).
func TestClusterSplitMemberNotInSource(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 1)
	allInsts := append([]pgtype.UUID{}, srcInsts...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	notMember := store.NewID() // platný UUID, ale nie je členom zdroja
	var recipeErr error
	withTx(t, func(ctx context.Context, db store.DB) error {
		_, _, err := splitRecipeDB(ctx, db, src, false, pgtype.UUID{}, []pgtype.UUID{notMember}, testTime(0))
		recipeErr = err
		// ErrNotFound = očakávaná cesta (člen nie je v zdroji); iná chyba by bola bug.
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	})
	if !errors.Is(recipeErr, store.ErrNotFound) {
		t.Fatalf("očakávaný store.ErrNotFound (člen nie je v zdroji), got %v", recipeErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()
	remaining, err := store.NewRepos(pool).Clusters.ListMembers(ctx, src)
	if err != nil {
		t.Fatalf("source ListMembers po recepte: %v", err)
	}
	eq(t, "source členov (nezmenený)", len(remaining), 1)
	if len(remaining) == 1 {
		eq(t, "pôvodný člen ostal v zdroji", remaining[0].ProblemInstanceID, srcInsts[0])
	}
}

// ---- dup ids: dedup BEFORE loop → jeden presun bez chyby

// TestClusterSplitDuplicateMembersCollapse — recept s duplicitným zoznamom člena
// (zrkadlo handler/adapter dedup pred cyklom): presunie sa JEDENkrát bez chyby,
// cieľ má 1 člena, zdroj 0. Bez dedupu by druhý RemoveMember = ErrNotFound.
func TestClusterSplitDuplicateMembersCollapse(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 1)
	allInsts := append([]pgtype.UUID{}, srcInsts...)
	dup := []pgtype.UUID{srcInsts[0], srcInsts[0], srcInsts[0]}
	var target pgtype.UUID // recept (createTarget) vytvorí nový klaster → očistiť v cleanup
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src, target}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	var moved int
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			var err error
			target, moved, err = splitRecipeDB(ctx, db, src, true, pgtype.UUID{}, dup, testTime(0))
			return err
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			tm, err := repos.Clusters.ListMembers(ctx, target)
			if err != nil {
				return fmt.Errorf("target ListMembers: %w", err)
			}
			eq(t, "target member count (single move)", len(tm), 1)
			sc, err := countMembers(ctx, db, src)
			if err != nil {
				return fmt.Errorf("source MemberCount: %w", err)
			}
			eq(t, "source remaining", sc, int64(0))
			eq(t, "moved member", tm[0].ProblemInstanceID, srcInsts[0])
			return nil
		})
	eq(t, "moved (dedup collapsed)", moved, 1)
}

// ---- existing-target path: cieľ už existuje s 1 členom, split pridá 2

// TestClusterSplitExistingTarget — cieľový klaster vopred existuje (1 člen); split
// presunie 2 členov zo zdroja → target má 3, zdroj 0.
func TestClusterSplitExistingTarget(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 2)       // zdroj: s1, s2
	target, targetInsts := seedSplitSource(t, 1) // cieľ (existujúci): t0
	allInsts := append(append([]pgtype.UUID{}, srcInsts...), targetInsts...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src, target}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	// pred splitom: zdroj 2, target 1
	ctx0, cancel0 := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel0()
	preSrc, _ := countMembers(ctx0, pool, src)
	preTgt, _ := countMembers(ctx0, pool, target)
	eq(t, "pre-split source members", preSrc, int64(2))
	eq(t, "pre-split target members", preTgt, int64(1))

	var moved int
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			var err error
			_, moved, err = splitRecipeDB(ctx, db, src, false, target, srcInsts, testTime(0))
			return err
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			tm, err := repos.Clusters.ListMembers(ctx, target)
			if err != nil {
				return fmt.Errorf("target ListMembers: %w", err)
			}
			eq(t, "target member count (1 pôvodný + 2 presunuté)", len(tm), 3)
			// presunuté členovia ukazujú do targetu
			for _, m := range tm {
				eq(t, "member→target FK", m.ClusterID, target)
			}
			sc, err := countMembers(ctx, db, src)
			if err != nil {
				return fmt.Errorf("source MemberCount: %w", err)
			}
			eq(t, "source remaining", sc, int64(0))
			return nil
		})
	eq(t, "moved count", moved, 2)
}

// ---- FK cascade sanity: zmazanie targetu kaskádne zmaže jeho členov, zdroj nedotknutý

// TestClusterSplitFKCascadeOnTargetDelete — presuň člen do targetu, potom DELETE
// target klastra → ON DELETE CASCADE (E-03b, migrations 000004) zmaže jeho členské
// riadky; zdroj si podrží svoj zostávajúci člen (nedotknutý). Dokumentuje cascade
// správanie, na ktoré sa split ops spolieha.
func TestClusterSplitFKCascadeOnTargetDelete(t *testing.T) {
	pool := requirePool(t)
	src, srcInsts := seedSplitSource(t, 2)       // zdroj: s1, s2
	target, targetInsts := seedSplitSource(t, 1) // cieľ: t0
	allInsts := append(append([]pgtype.UUID{}, srcInsts...), targetInsts...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cancel()
		// target už bude zmazaný (test), preto len zdroj + inštancie
		if err := cleanupSplit(ctx, pool, []pgtype.UUID{src}, allInsts); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	// presuň s1 do existujúceho targetu
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			_, _, err := splitRecipeDB(ctx, db, src, false, target, []pgtype.UUID{srcInsts[0]}, testTime(0))
			return err
		},
		func(ctx context.Context, db store.DB) error {
			tm, err := countMembers(ctx, db, target)
			if err != nil {
				return fmt.Errorf("target MemberCount: %w", err)
			}
			eq(t, "target po presune (t0 + s1)", tm, int64(2))
			return nil
		})

	// vymaž target klaster → cascade zmaže jeho členov (t0, s1)
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()
	if _, err := pool.Exec(ctx, `DELETE FROM problem_cluster WHERE id = $1`, target); err != nil {
		t.Fatalf("delete target cluster: %v", err)
	}
	// targetové členské riadky zmizli (cascade)
	var targetMembers int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM problem_cluster_member WHERE cluster_id = $1`, target).Scan(&targetMembers); err != nil {
		t.Fatalf("count target members po cascade: %v", err)
	}
	eq(t, "target members po cascade delete", targetMembers, int64(0))
	// zdroj si podržal s2 (nedotknutý)
	remaining, err := store.NewRepos(pool).Clusters.ListMembers(ctx, src)
	if err != nil {
		t.Fatalf("source ListMembers po cascade: %v", err)
	}
	eq(t, "source členov (nezmenený cascade)", len(remaining), 1)
	if len(remaining) == 1 {
		eq(t, "source člen ostal s2", remaining[0].ProblemInstanceID, srcInsts[1])
	}
}

// memberIDs — extrakcia ProblemInstanceID z členov (pomocník pre set porovnanie).
func memberIDs(ms []store.ClusterMember) []pgtype.UUID {
	out := make([]pgtype.UUID, len(ms))
	for i, m := range ms {
		out[i] = m.ProblemInstanceID
	}
	return out
}

// sameUUIDSet — porovnanie dvoch rezov UUID ako množín (poradie z ListMembers je
// ORDER BY merged_at, problem_instance_id, nie vstupné poradie).
func sameUUIDSet(a, b []pgtype.UUID) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[pgtype.UUID]int, len(a))
	for _, id := range a {
		seen[id]++
	}
	for _, id := range b {
		if seen[id] == 0 {
			return false
		}
		seen[id]--
	}
	return true
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
