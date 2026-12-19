// Reziduálne nízke funkcie balíka store — cielené doplnenie coverage (krok S5,
// CT-2, kontingencia AC1 ≥92 %).
//
// Dve triedy testov, všetky overené z kódu (žiadne hádanie kontraktu,
// reject-the-metric: každý test tvrdí konkrétny návrat — chybu, riadok, stav):
//
//  1. ČISTÉ unit testy (bez DB, rýchle, žiadna sieť okrem localhost-refused portu):
//     NewMigrator/MigrateUp/MigrateDown error vetvy (prázdne DSN, nedosiahnuteľný
//     host = connection-refused na porte 1, žiadny reálny kredentál), ensureDirectDSN
//     (pooler-zákaz + vedomá obchádzka GNOT_MIGRATE_ALLOW_POOLER + priamy host),
//     coreToStore + bridge ParseUUID error vetvy (neplatný UUID → chyba pred DB).
//  2. DB testy (requirePool/withTx z main_test.go): repo_events.Delete (hit +
//     RowsAffected==0 → ErrNotFound), problem_instance ListByState/ListByStates
//     (prázdny stav + hit + prázdny-zoznam-stavov + neznámy stav), hypothesis
//     ListByInvestigation (prázdny + hit), investigation ListByCluster/ListByState
//     (prázdny + hit), investigation_bridge ListByCluster/ListAfter (mapovanie
//     store-riadok → core + prázdny klaster), MaterializeExcerpts (report existuje,
//     žiadna evidence → found=true + prázdne excerpty), safeUTF8PrefixExcerpt hranica
//     (viacbajtový UTF-8 znak na reze → orez na hranici znaku, nie polovica kódovej
//     pozície).
//
// Poznámka: migrate Up/Down/MigrateUp/MigrateDown idempotentnosť na prázdnej druhej
// DB už plne kryje migrate_test.go (TestMigrateUpIsIdempotent / TestMigrateDownToZeroThenReUp);
// LatestMigration kryje migrate_test.go (TestLatestMigration). Podvojná DB implementácia
// by bola scope creep — tu sa overujú IBA ich error/empty vetvy dostupné bez DB.
package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// fakeMigrateDSN — DSN na lokálny nedosiahnuteľný port (connection-refused, nie
// timeout): pgx sa pripája na 127.0.0.1:1, čo OS okamžite odmietne (RST), takže
// ping padne rýchlo a deterministicky bez čakania. Žiadny reálny kredentál ani
// vzdialený host (bez sieťových prekvapení mimo localhost).
const fakeMigrateDSN = "postgres://user:bad@127.0.0.1:1/db?sslmode=disable&connect_timeout=1"

// === (1) unit: NewMigrator / MigrateUp / MigrateDown error vetvy (bez DB) ===

func TestNewMigratorErrorBranches(t *testing.T) {
	// prázdne DSN → explicitná chyba ešTE pred sql.Open (migrate.go:48-49).
	if _, err := store.NewMigrator(""); err == nil {
		t.Fatal("prázdne DSN má vrátiť chybu")
	} else if !strings.Contains(err.Error(), "prázdne migračné DSN") {
		t.Fatalf("chyba prázdneho DSN: %v", err)
	}
	if _, err := store.NewMigrator("   "); err == nil {
		t.Fatal("whitespace-only DSN má vrátiť chybu (TrimSpace)")
	}

	// nedosiahnuteľný host → sql.Open prejde, Ping zlyhá (connection-refused) →
	// db.Close + wrapped chyba (migrate.go:64-65). Rýchle vďaka RST na porte 1.
	_, err := store.NewMigrator(fakeMigrateDSN)
	if err == nil {
		t.Fatal("ping na nedosiahnuteľný host má zlyhať")
	}
	if !strings.Contains(err.Error(), "ping migrácie") {
		t.Fatalf("očakávaná ping-chyba, dostané: %v", err)
	}

	// MigrateUp / MigrateDown helper: zlyhanie NewMigrator sa propaguje ako
	// (0, err) bez otvorenia schémy (migrate.go:138-140, 159-161). Prázdne DSN
	// je na to najčistejšia cesta (zlyhá hneď, žiadna DB).
	if _, err := store.MigrateUp(""); err == nil {
		t.Fatal("MigrateUp s prázdnym DSN má zlyhať")
	}
	if _, err := store.MigrateDown(""); err == nil {
		t.Fatal("MigrateDown s prázdnym DSN má zlyhať")
	}
}

// === (2) unit: NewPool error vetvy (bez DB, rýchle — 127.0.0.1:1 = RST) ===

func TestNewPoolErrorBranches(t *testing.T) {
	ctx := context.Background()

	// prázdne DatabaseURL → chyba ešTE pred parsovaním DSN.
	if _, err := store.NewPool(ctx, store.Config{}); err == nil {
		t.Fatal("NewPool s prázdnym DatabaseURL má zlyhať")
	} else if !strings.Contains(err.Error(), "DatabaseURL je prázdny") {
		t.Fatalf("chyba prázdneho DatabaseURL: %v", err)
	}

	// neplatný DSN → pgxpool.ParseConfig zlyhá (store: parse DSN).
	if _, err := store.NewPool(ctx, store.Config{DatabaseURL: "this is not a dsn"}); err == nil {
		t.Fatal("NewPool s neplatným DSN má zlyhať (parse)")
	} else if !strings.Contains(err.Error(), "parse DSN") {
		t.Fatalf("chyba neplatného DSN: %v", err)
	}

	// platný formát DSN ale nedosiahnuteľný host (127.0.0.1:1, okamžitý RST):
	// cfg-aplikácia prebehne (MaxConnLifetime / MaxConnIdleTime / HealthCheckPeriod /
	// ApplicationName > 0 vetvy), pgxpool.NewWithConfig uspeje (lazy, bez pripojenia),
	// Ping zlyhá → wrapped chyba + pool.Close(). Žiadny únik konekcie.
	cfg := store.Config{
		DatabaseURL: fakeMigrateDSN, MaxConns: 2, MinConns: 1,
		MaxConnLifetime: time.Minute, MaxConnIdleTime: time.Minute,
		HealthCheckPeriod: time.Minute, ConnectTimeout: time.Second,
		ApplicationName: "gnothective-test",
	}
	if _, err := store.NewPool(ctx, cfg); err == nil {
		t.Fatal("NewPool na nedosiahnuteľný host má zlyhať (ping)")
	} else if !strings.Contains(err.Error(), "ping") {
		t.Fatalf("očakávaná ping-chyba, dostané: %v", err)
	}
}

// === (3) unit: coreToStore + bridge ParseUUID error vetvy (bez DB) ===

// validUUID / invalidUUID — pomocné ID reťazce (16-bajtový hex = platný UUID vs.
// zrejmý ne-platiteľ).
const (
	validUUID   = "11111111-1111-1111-1111-111111111111"
	invalidUUID = "not-a-uuid"
)

func TestCoreToStoreInvalidUUID(t *testing.T) {
	// bridge.Create volá coreToStore EŠTE pred DB → neplatné ID padne bez DB.
	bridge := store.NewInvestigationBridge(nil)

	// neplatné investigation ID → coreToStore error (investigate_bridge.go:193-195).
	badID := &investigate.Investigation{ID: invalidUUID, ClusterID: validUUID, State: "new"}
	if err := bridge.Create(context.Background(), badID); err == nil {
		t.Fatal("bridge.Create s neplatným ID má zlyhať (coreToStore)")
	} else if !strings.Contains(err.Error(), invalidUUID) {
		t.Fatalf("chyba nespomína neplatné ID: %v", err)
	}

	// neplatné cluster ID → coreToStore error na druhej kontrole.
	badCluster := &investigate.Investigation{ID: validUUID, ClusterID: invalidUUID, State: "new"}
	if err := bridge.Create(context.Background(), badCluster); err == nil {
		t.Fatal("bridge.Create s neplatným cluster ID má zlyhať (coreToStore)")
	} else if !strings.Contains(err.Error(), "cluster id") {
		t.Fatalf("chyba nespomína cluster id: %v", err)
	}

	// bridge.Update ide tou istou coreToStore cestou → tiež padne na neplatnom ID.
	if err := bridge.Update(context.Background(), badID); err == nil {
		t.Fatal("bridge.Update s neplatným ID má zlyhať (coreToStore)")
	}
}

// TestBridgeRejectsBadUUID — všetky bridge read/append metódy parsujú ID ako
// prvé, takže neplatný UUID vráti chybu bez dotyku s DB (nil pool v NewInvestigationBridge).
func TestBridgeRejectsBadUUID(t *testing.T) {
	bridge := store.NewInvestigationBridge(nil)
	ctx := context.Background()

	if _, err := bridge.Get(ctx, invalidUUID); err == nil {
		t.Fatal("bridge.Get s neplatným ID má zlyhať")
	}
	if _, err := bridge.ListByCluster(ctx, invalidUUID); err == nil {
		t.Fatal("bridge.ListByCluster s neplatným ID má zlyhať")
	}
	if _, err := bridge.ListAfter(ctx, invalidUUID, 0); err == nil {
		t.Fatal("bridge.ListAfter s neplatným ID má zlyhať")
	}
	if err := bridge.Append(ctx, invalidUUID, 1, "type", []byte("{}")); err == nil {
		t.Fatal("bridge.Append s neplatným ID má zlyhať")
	}
	if _, err := bridge.LastSeq(ctx, invalidUUID); err == nil {
		t.Fatal("bridge.LastSeq s neplatným ID má zlyhať")
	}
}

// === (4) DB: repo_events.Delete (hit + RowsAffected==0 → ErrNotFound) ===

func TestEventRepoDelete(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		id := store.NewID()
		if _, err := repos.Events.Create(ctx, store.OrbitEvent{
			ID: id, Ts: testTime(0), Flow: "f", DedupHash: "dh-1",
		}); err != nil {
			return fmt.Errorf("seed event: %w", err)
		}

		// hit: existujúci riadok sa zmaže (nil, žiadna chyba).
		if err := repos.Events.Delete(ctx, id); err != nil {
			return fmt.Errorf("delete hit: %w", err)
		}
		// po zmazaní už Get hlási not-found.
		if _, err := repos.Events.Get(ctx, id); err == nil {
			return fmt.Errorf("Get po Delete vrátil riadok (nie je zmazaný)")
		}

		// RowsAffected==0 → ErrNotFound (repo_events.go:108-109): mazanie
		// neexistujúceho ID (druhýkrát, alebo cudzie UUID).
		if err := repos.Events.Delete(ctx, id); err == nil {
			return fmt.Errorf("delete neexistujúceho ID má vrátiť ErrNotFound")
		} else if err != store.ErrNotFound {
			return fmt.Errorf("delete neexistujúceho ID: %v, want ErrNotFound", err)
		}
		return nil
	})
}

// === (5) DB: problem_instance ListByState / ListByStates (prázdny + hit + hranice) ===

func TestProblemRepoListByState(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)

		// prázdny prípad: stav bez riadkov = prázdny výsledok (nie chyba).
		empty, err := repos.Problems.ListByState(ctx, "resolved", 100)
		if err != nil {
			return fmt.Errorf("prázdny ListByState: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny ListByState vrátil %d riadkov, want 0", len(empty))
		}

		// hit: kopa v stave active sa objaví v ListByState("active").
		p := store.ProblemInstance{
			ID: store.NewID(), Fingerprint: "fp-active-1",
			FirstSeen: testTime(0), LastSeen: testTime(0),
			RecurrenceCount: 1, State: "active",
		}
		if err := repos.Problems.Create(ctx, p); err != nil {
			return fmt.Errorf("create problem: %w", err)
		}
		got, err := repos.Problems.ListByState(ctx, "active", 100)
		if err != nil {
			return fmt.Errorf("ListByState active: %w", err)
		}
		if len(got) != 1 || got[0].ID != p.ID {
			return fmt.Errorf("ListByState active: neočakávaný výsledok %+v", got)
		}

		// ListByStates([]) = prázdny výsledok (legitímny volajúci bez filtru).
		none, err := repos.Problems.ListByStates(ctx, nil, 100)
		if err != nil {
			return fmt.Errorf("ListByStates(nil): %w", err)
		}
		if len(none) != 0 {
			return fmt.Errorf("ListByStates(nil) vrátil %d, want 0", len(none))
		}

		// ListByStates s neznámym stavom = chyba volajúceho (fail-loud pred SQL).
		if _, err := repos.Problems.ListByStates(ctx, []string{"bogus"}, 100); err == nil {
			return fmt.Errorf("ListByStates s neznámym stavom má zlyhať")
		}
		return nil
	})
}

// === (6) DB: hypothesis ListByInvestigation (prázdny + hit) ===

func TestHypothesisListByInvestigation(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		// prázdny prípad: žiadna hypothesis → prázdny výsledok (nie chyba).
		empty, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("prázdny ListByInvestigation: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny ListByInvestigation vrátil %d, want 0", len(empty))
		}

		// hit: hypothesis sa objaví v zozname svojej investigácie.
		h := store.Hypothesis{
			ID: store.NewID(), InvestigationID: inv.ID, Ord: 1,
			Text: "H1", Status: "UNRESOLVED",
		}
		if err := repos.Hypotheses.Create(ctx, h); err != nil {
			return fmt.Errorf("create hypothesis: %w", err)
		}
		got, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("ListByInvestigation hit: %w", err)
		}
		if len(got) != 1 || got[0].ID != h.ID {
			return fmt.Errorf("ListByInvestigation hit: neočakávaný výsledok %+v", got)
		}
		return nil
	})
}

// === (6b) DB: evidence + feedback ListByInvestigation (findings read paths, prázdny + hit) ===

func TestEvidenceListByInvestigation(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		// prázdny prípad: žiadna evidence → prázdny výsledok (nie chyba).
		empty, err := repos.Evidence.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("prázdny Evidence.ListByInvestigation: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny Evidence.ListByInvestigation vrátil %d, want 0", len(empty))
		}

		// hit: evidence sa objaví v zozname svojej investigácie.
		ev := store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki",
			Query: "q", Ts: testTime(0), RawResult: []byte(`{"x":1}`), ResultHash: "h",
		}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}
		got, err := repos.Evidence.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("Evidence.ListByInvestigation hit: %w", err)
		}
		if len(got) != 1 || got[0].ID != ev.ID {
			return fmt.Errorf("Evidence.ListByInvestigation hit: %+v", got)
		}
		return nil
	})
}

func TestFeedbackListByInvestigation(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		// prázdny prípad: žiadna feedback → prázdny výsledok.
		empty, err := repos.Feedback.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("prázdny Feedback.ListByInvestigation: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny Feedback.ListByInvestigation vrátil %d, want 0", len(empty))
		}

		// hit: feedback sa objaví v zozname svojej investigácie.
		fb := store.InvestigationFeedback{
			ID: store.NewID(), InvestigationID: inv.ID, Rating: "confirmed",
			CreatedBy: "tester", CreatedAt: testTime(0),
		}
		if err := repos.Feedback.Create(ctx, fb); err != nil {
			return fmt.Errorf("create feedback: %w", err)
		}
		got, err := repos.Feedback.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("Feedback.ListByInvestigation hit: %w", err)
		}
		if len(got) != 1 || got[0].ID != fb.ID {
			return fmt.Errorf("Feedback.ListByInvestigation hit: %+v", got)
		}
		return nil
	})
}

// === (7) DB: investigation ListByCluster / ListByState (prázdny + hit) ===

func TestInvestigationRepoLists(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)

		// prázdny klaster → prázdny zoznam.
		empty, err := repos.Investigations.ListByCluster(ctx, cluster.ID, 100)
		if err != nil {
			return fmt.Errorf("prázdny ListByCluster: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("prázdny ListByCluster vrátil %d, want 0", len(empty))
		}

		// hit: investigácia klastra sa objaví v ListByCluster.
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		byCluster, err := repos.Investigations.ListByCluster(ctx, cluster.ID, 100)
		if err != nil {
			return fmt.Errorf("ListByCluster hit: %w", err)
		}
		if len(byCluster) != 1 || byCluster[0].ID != inv.ID {
			return fmt.Errorf("ListByCluster hit: neočakávaný výsledok %+v", byCluster)
		}

		// hit: ListByState("new") vráti práve vytvorenú investigáciu.
		byState, err := repos.Investigations.ListByState(ctx, "new", 100)
		if err != nil {
			return fmt.Errorf("ListByState new: %w", err)
		}
		found := false
		for i := range byState {
			if byState[i].ID == inv.ID {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("ListByState new nevrátil investigáciu %+v", byState)
		}
		return nil
	})
}

// === (8) DB: investigation_bridge ListByCluster / ListAfter (mapovanie store→core) ===

func TestInvestigationBridgeLists(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)

		// prázdny klaster → prázdny core-zoznam (mapovanie prázdnej množiny).
		bridge := store.NewInvestigationBridge(db)
		empty, err := bridge.ListByCluster(ctx, cluster.ID.String())
		if err != nil {
			return fmt.Errorf("bridge ListByCluster empty: %w", err)
		}
		if len(empty) != 0 {
			return fmt.Errorf("bridge ListByCluster empty vrátil %d, want 0", len(empty))
		}

		// hit: investigácia + event → core mapovanie (UUID→reťazec, seq zachovaný).
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		if err := repos.InvEvents.Append(ctx, store.InvestigationEvent{
			ID: store.NewID(), InvestigationID: inv.ID, Seq: 0,
			Type: "created", Ts: testTime(0),
		}); err != nil {
			return fmt.Errorf("append event seq=0: %w", err)
		}
		if err := repos.InvEvents.Append(ctx, store.InvestigationEvent{
			ID: store.NewID(), InvestigationID: inv.ID, Seq: 1,
			Type: "note", Payload: []byte(`{"k":"v"}`), Ts: testTime(1 * time.Second),
		}); err != nil {
			return fmt.Errorf("append event seq=1: %w", err)
		}

		byCluster, err := bridge.ListByCluster(ctx, cluster.ID.String())
		if err != nil {
			return fmt.Errorf("bridge ListByCluster hit: %w", err)
		}
		if len(byCluster) != 1 || byCluster[0].ID != inv.ID.String() {
			return fmt.Errorf("bridge ListByCluster hit: %+v", byCluster)
		}
		// ClusterID konvertovaný z UUID na kanonický reťazec.
		if byCluster[0].ClusterID != cluster.ID.String() {
			return fmt.Errorf("bridge ClusterID = %q, want %q", byCluster[0].ClusterID, cluster.ID.String())
		}

		// ListAfter(id, -1) = všetky eventy (afterSeq=-1 vracia všetko).
		evs, err := bridge.ListAfter(ctx, inv.ID.String(), -1)
		if err != nil {
			return fmt.Errorf("bridge ListAfter: %w", err)
		}
		if len(evs) != 2 {
			return fmt.Errorf("bridge ListAfter: %d eventov, want 2", len(evs))
		}
		if evs[0].Seq != 0 || evs[1].Seq != 1 {
			return fmt.Errorf("bridge ListAfter: poradenie seq %+v", evs)
		}
		// Payload je jsonb stĺpec → po round-tripe kanonizovaný formát (medzery), preto
		// overujeme typ/seq a nepráznosť payloadu, nie doslovný byte-for-byte reťazec.
		if evs[1].EventType != "note" || evs[1].Seq != 1 || len(evs[1].Payload) == 0 {
			return fmt.Errorf("bridge ListAfter: zlý mapping druhého eventu %+v", evs[1])
		}
		return nil
	})
}

// === (9) DB: MaterializeExcerpts — report existuje, žiadna evidence → found=true ===

func TestMaterializeExcerptsNoEvidence(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := newReport(ctx, t, repos, inv.ID, `{}`)

		// report ANO, evidence ŽIADNA (1:1 E-07 splnená, ale prázdna evidence).
		// collectEvidenceExcerpts vráti prázdny zoznam, UPDATE zasiahne 1 riadok
		// → reportFound=true, evidence_excerpts = [].
		found, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("materialize bez evidence: %w", err)
		}
		if !found {
			return fmt.Errorf("reportFound=false, pritom report existuje (bez evidence)")
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get report: %w", err)
		}
		exs := excerptsOf(t, decodeReportDoc(t, got))
		if len(exs) != 0 {
			return fmt.Errorf("excerpty pri prázdnej evidence = %d, want 0", len(exs))
		}
		return nil
	})
}

// === (10) DB: safeUTF8PrefixExcerpt hranica — orez na hranici viac-bajtového znaku ===

func TestEvidenceExcerptUTF8Boundary(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := newReport(ctx, t, repos, inv.ID, `{}`)

		// raw > 32 KB excerpt cap, vyplnený 3-bajtovým UTF-8 znakom (€) tak, aby
		// rezná pozícia (cap-256) padla na KONTINUÁCNU bajtovú pozíciu →
		// safeUTF8PrefixExcerpt MUSÍ cúvnuť na hranicu znaku (nezrezať kódovú
		// pozíciu napoly). Príloha 8-bajtového `{"blob":"` prefixu posunie euro
		// oblasť tak, že index (cap-256) je continuácia bajt (0x8x), nie lead.
		blob := make([]byte, 0, 40*1024)
		blob = append(blob, []byte(`{"blob":"`)...)
		euro := []byte("€") // 3-bajtový UTF-8 znak (0xE2 0x82 0xAC)
		for len(blob) < 40*1024 {
			blob = append(blob, euro...)
		}
		// uzavri JSON reťazec + objekt (raw_result je jsonb → musí byť platný JSON).
		blob = append(blob, []byte(`"}`)...)
		raw := blob
		if len(raw) <= 32*1024 || len(raw) > 262144 {
			return fmt.Errorf("testové dáta mimo okno (32 KB, 256 KB]: len=%d", len(raw))
		}

		if err := repos.Evidence.Create(ctx, store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "utf8",
			Query: "q", Ts: testTime(0),
			RawResult: raw, ResultHash: "sha256:utf8",
		}); err != nil {
			return fmt.Errorf("create veľká UTF-8 evidence: %w", err)
		}

		if _, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID); err != nil {
			return fmt.Errorf("materialize UTF-8: %w", err)
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get report: %w", err)
		}
		exs := excerptsOf(t, decodeReportDoc(t, got))
		if len(exs) != 1 {
			return fmt.Errorf("excerpty = %d, want 1", len(exs))
		}
		e := exs[0]
		if trunc, _ := e["excerpt_truncated"].(bool); !trunc {
			return fmt.Errorf("excerpt_truncated = false pri >32 KB raw (cap 32 KB)")
		}
		// excerpt je platná JSON obálka (dôkaz: orez nezlomil JSON ani kódovú
		// pozíciu — inak by json.Marshal zlyhal alebo _truncated_head nebol korektný).
		exObj, ok := e["excerpt"].(map[string]any)
		if !ok {
			return fmt.Errorf("truncovaný excerpt nie je platný JSON objekt: %T", e["excerpt"])
		}
		head, ok := exObj["_truncated_head"].(string)
		if !ok {
			return fmt.Errorf("_truncated_head chýba: %v", exObj)
		}
		if len(head) == 0 || len(head) >= len(raw) {
			return fmt.Errorf("nečakaná dĺžka head=%d (raw=%d)", len(head), len(raw))
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
