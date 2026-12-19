// CRUD round-tripy 16 repository nad reálnym Postgresom (AK requirement, —
// "repo CRUD testy (testcontainers)").
//
// Každý test beží vo vlastnej transakcii s rollbackom (withTx), preto sa
// testy navzájom nevidia, ich poradie je ľubovoľné a obsah List operácií je
// deterministický. Zároveň tým každý test preukazuje, že repository fungujú
// nad pgx.Tx — nie iba nad poolom (kontrakt store.DB; §DS-05 vyžaduje
// watermark + insert eventov v tej istej transakcii).
//
// Zámerne coverované rizikové miesta SQL (typy boli odvodzované, nie kópované
// z — decision record): dedup cez stĺpec dedup_hash (unique index, 000021)
// CHECK octet_length(raw::text) <= 262144, double-quoted identifikátory
// ("text", "json", "match", "key", "type"), WHERE NOT $1::boolean OR
// activated, ORDER BY ... NULLS FIRST, parameter uuid[], $n::jsonb s []byte
// a NULL timestamptz (nie nulový time.Time do NOT NULL stĺpca).
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ---------------------------------------------------------------- pomôcky --

// testTime — čas posunutý o offset od teraz, UTC a s mikrosekundovou
// presnosťou: Postgres má timestamptz s mikrosekundovým rozlíšením, takže bez
// truncation by round-trip porovnanie nesedelo v nižších rádoch.
func testTime(offset time.Duration) time.Time {
	return time.Now().UTC().Add(offset).Truncate(time.Microsecond)
}

// tstz — pevný (nie nekonečný) timestamptz s hodnotou.
func tstz(ts time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: ts, Valid: true}
}

// nullTstz — explicitný NULL do NULL-able timestamptz. Nulový time.Time by
// namiesto toho vložil rok 1, preto sa všade používa tento tvar.
func nullTstz() pgtype.Timestamptz { return pgtype.Timestamptz{} }

// eq — porovnanie porovnateľných hodnôt (reťazce, čísla, pgtype.*, bool).
func eq[T comparable](t *testing.T, label string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %#v, want %#v", label, got, want)
	}
}

// jsonEq — jsonb sa pri uložení normalizuje (medzery), preto sa porovnáva
// dekódovaná hodnota, nie surové bájty.
func jsonEq(t *testing.T, label string, got []byte, want string) {
	t.Helper()
	var g any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: got nie je jsonb (%s): %v", label, got, err)
	}
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: want nie je platný JSON (%s): %v", label, want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("%s: jsonb got %s, want %s", label, got, want)
	}
}

// timeEq — porovnanie časových pečiatok bez ohľadu na lokáciu (DB vracia UTC;
// .Equal porovnáva časové okamihy).
func timeEq(t *testing.T, label string, got, want time.Time) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s: got %s, want %s", label, got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

// notFound — jednotný jazyk "záznam neexistuje" naprieč repository.
func notFound(t *testing.T, label string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s: got %v, want store.ErrNotFound", label, err)
	}
}

// getErr — prispôsobí Get dvojjazyčného návratu, aby sa dal dať na notFound.
func getErr[T any](v T, err error) error { return err }

// newCluster — pomocný klaster (FK rodič investigácií).
func newCluster(ctx context.Context, t *testing.T, repos store.Repos) store.ProblemCluster {
	t.Helper()
	c := store.ProblemCluster{
		ID:            store.NewID(),
		Category:      "network",
		CreatedAt:     testTime(0),
		UpdatedAt:     testTime(0),
		SharedAnchors: []byte(`[{"type":"host","value":"gw-1"}]`),
	}
	if err := repos.Clusters.Create(ctx, c); err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	return c
}

// newInvestigation — pomocná investigácia (FK rodič evidence / hypothesis /
// report / feedback / investigation_event).
func newInvestigation(ctx context.Context, t *testing.T, repos store.Repos, clusterID pgtype.UUID) store.Investigation {
	t.Helper()
	inv := store.Investigation{
		ID:               store.NewID(),
		ProblemClusterID: clusterID,
		State:            "new",
		Attempt:          1,
	}
	if err := repos.Investigations.Create(ctx, inv); err != nil {
		t.Fatalf("create investigation: %v", err)
	}
	return inv
}

// ------------------------------------------------------------- E-01 events --

func TestEventsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(0)

		base := store.OrbitEvent{
			ID:          store.NewID(),
			Ts:          ts,
			Flow:        "kube-api-gateway",
			FlowType:    "http",
			Source:      "loki",
			Raw:         []byte(`{"line":"upstream 502"}`),
			Fingerprint: "fp-event-1",
			Severity:    store.NullText(),
			DedupHash:   dedupHex(ts, []byte(`{"line":"upstream 502"}`)),
			Truncated:   true,
		}

		inserted, err := repos.Events.Create(ctx, base)
		if err != nil {
			return fmt.Errorf("create: %w", err)
		}
		if !inserted {
			return errors.New("prvý insert nevrátil inserted=true")
		}

		// dedup_hash (requirement) — iné ID, ten istý (ts, raw) = kolízia
		// ON CONFLICT (dedup_hash) DO NOTHING → false, NIE chyba (DS-05).
		dup := base
		dup.ID = store.NewID()
		dup.Fingerprint = "fp-event-dup"
		dupInserted, err := repos.Events.Create(ctx, dup)
		if err != nil {
			return fmt.Errorf("duplikát: %w", err)
		}
		if dupInserted {
			return errors.New("dedup kolízia vrátila inserted=true")
		}

		// ten istý ts, iný raw = iný dedup kľúč → musí byť vložený
		other := base
		other.ID = store.NewID()
		other.Raw = []byte(`{"line":"upstream 504"}`)
		other.DedupHash = dedupHex(ts, other.Raw)
		otherInserted, err := repos.Events.Create(ctx, other)
		if err != nil {
			return fmt.Errorf("iný raw: %w", err)
		}
		if !otherInserted {
			return errors.New("iný raw s rovnakým ts mal byť vložený")
		}

		got, err := repos.Events.Get(ctx, base.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "events.id", got.ID, base.ID)
		timeEq(t, "events.ts", got.Ts, ts)
		eq(t, "events.flow", got.Flow, "kube-api-gateway")
		eq(t, "events.flow_type", got.FlowType, "http")
		eq(t, "events.source", got.Source, "loki")
		eq(t, "events.fingerprint", got.Fingerprint, "fp-event-1")
		eq(t, "events.severity (NULL)", got.Severity, store.NullText())
		eq(t, "events.dedup_hash", got.DedupHash, base.DedupHash)
		eq(t, "events.truncated", got.Truncated, true)
		jsonEq(t, "events.raw", got.Raw, `{"line":"upstream 502"}`)

		list, err := repos.Events.ListRecent(ctx, 10)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "events.list count", len(list), 2)

		_, err = repos.Events.Get(ctx, store.NewID())
		notFound(t, "events.get neznámy id", err)

		deleted, err := repos.Events.DeleteOlderThan(ctx, testTime(time.Hour), 10)
		if err != nil {
			return fmt.Errorf("retencia: %w", err)
		}
		eq(t, "events.retencia count", deleted, int64(2))

		if err := repos.Events.Delete(ctx, base.ID); !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("delete po retencii mal vrátiť ErrNotFound, got %v", err)
		}
		return nil
	})
}

// TestEventsLatestByFingerprint — LatestByFingerprint (requirement
// CR-187-1 P0): seed kontextu kopy číta najnovší orbit event fingerprintu.
// Overuje: (a) najnovší podľa ts vyhráva bez ohľadu na poradie INSERTu,
// (b) pri zhode ts rozhoduje id DESC (deterministický kľúčen, konvencia
// ListAnomalies), (c) neznámy fingerprint → store.ErrNotFound. Hermeticky:
// vlastná tx, rollback na konci.
func TestEventsLatestByFingerprint(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		fp := "fp-latest-" + store.NewID().String()
		t0 := testTime(0)

		mk := func(ts time.Time, line string) store.OrbitEvent {
			raw := []byte(line)
			return store.OrbitEvent{
				ID: store.NewID(), Ts: ts, Flow: "loki_app_logs", FlowType: "llm",
				Source: "loki", Raw: raw, Fingerprint: fp, Severity: store.Text("high"),
				DedupHash: dedupHex(ts, raw),
			}
		}
		old := mk(t0, `{"line":"old"}`)
		newer := mk(t0.Add(time.Minute), `{"line":"newer"}`)

		// INSERT v opačnom poradí (newer prvý): najnovší musí vyhrať podľa ts,
		// nie podľa fyzického poradia riadkov.
		if _, err := repos.Events.Create(ctx, newer); err != nil {
			return fmt.Errorf("create newer: %w", err)
		}
		if _, err := repos.Events.Create(ctx, old); err != nil {
			return fmt.Errorf("create old: %w", err)
		}

		got, err := repos.Events.LatestByFingerprint(ctx, fp)
		if err != nil {
			return fmt.Errorf("latest: %w", err)
		}
		eq(t, "latest.id", got.ID, newer.ID)
		timeEq(t, "latest.ts", got.Ts, newer.Ts)
		jsonEq(t, "latest.raw", got.Raw, `{"line":"newer"}`)

		// Zhoda ts: ORDER BY ts DESC, id DESC → väčšie id vyhráva.
		tieA := mk(t0.Add(2*time.Minute), `{"line":"tie-a"}`)
		tieB := mk(t0.Add(2*time.Minute), `{"line":"tie-b"}`)
		if _, err := repos.Events.Create(ctx, tieA); err != nil {
			return fmt.Errorf("create tieA: %w", err)
		}
		if _, err := repos.Events.Create(ctx, tieB); err != nil {
			return fmt.Errorf("create tieB: %w", err)
		}
		wantID := tieA.ID
		if tieB.ID.String() > tieA.ID.String() {
			wantID = tieB.ID
		}
		got, err = repos.Events.LatestByFingerprint(ctx, fp)
		if err != nil {
			return fmt.Errorf("latest tie: %w", err)
		}
		eq(t, "latest tie-break id DESC", got.ID, wantID)

		_, err = repos.Events.LatestByFingerprint(ctx, fp+"-missing")
		notFound(t, "latest neznámy fingerprint", err)
		return nil
	})
}

// ------------------------------------------------- E-02 problem_instance --

func TestProblemInstancesCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		t0 := testTime(0)
		fp := "fp-problem-" + store.NewID().String()

		p := store.ProblemInstance{
			ID:              store.NewID(),
			Fingerprint:     fp,
			FirstSeen:       t0,
			LastSeen:        t0,
			RecurrenceCount: 1,
			SeverityMedian:  store.Text("high"),
			State:           "active",
			Anchors:         []byte(`[{"type":"host","value":"h1"}]`),
		}
		if err := repos.Problems.Create(ctx, p); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "problem.fingerprint", got.Fingerprint, fp)
		timeEq(t, "problem.first_seen", got.FirstSeen, t0)
		eq(t, "problem.recurrence_count", got.RecurrenceCount, int32(1))
		eq(t, "problem.severity_median", got.SeverityMedian, store.Text("high"))
		eq(t, "problem.state", got.State, "active")
		jsonEq(t, "problem.anchors", got.Anchors, `[{"type":"host","value":"h1"}]`)

		byFP, err := repos.Problems.GetByFingerprint(ctx, fp)
		if err != nil {
			return fmt.Errorf("get by fingerprint: %w", err)
		}
		eq(t, "problem.get_by_fingerprint id", byFP.ID, p.ID)

		upd := p
		upd.LastSeen = testTime(time.Hour)
		upd.RecurrenceCount = 3
		upd.SeverityMedian = store.Text("critical")
		upd.State = "stale"
		upd.Anchors = []byte(`[{"type":"ip","value":"10.0.0.1"}]`)
		if err := repos.Problems.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}

		after, err := repos.Problems.Get(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		timeEq(t, "problem.last_seen", after.LastSeen, upd.LastSeen)
		eq(t, "problem.recurrence_count po update", after.RecurrenceCount, int32(3))
		eq(t, "problem.state po update", after.State, "stale")
		jsonEq(t, "problem.anchors po update", after.Anchors, `[{"type":"ip","value":"10.0.0.1"}]`)
		eq(t, "problem.fingerprint sa nemení", after.Fingerprint, fp)

		stale, err := repos.Problems.ListByState(ctx, "stale", 10)
		if err != nil {
			return fmt.Errorf("list by state: %w", err)
		}
		eq(t, "problem.list count", len(stale), 1)

		missing := p
		missing.ID = store.NewID()
		notFound(t, "problem.update neznámy id", repos.Problems.Update(ctx, missing))

		if err := repos.Problems.Delete(ctx, p.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		_, err = repos.Problems.Get(ctx, p.ID)
		notFound(t, "problem.get po delete", err)
		return nil
	})

	withTxWantErr(t, "problem_instance_state_check", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Problems.Create(ctx, store.ProblemInstance{
			ID: store.NewID(), Fingerprint: "fp-bad-" + store.NewID().String(),
			FirstSeen: testTime(0), LastSeen: testTime(0), State: "bogus",
		})
	})
}

// ------------------------------------- E-03 problem_cluster + E-03b členy --

func TestClustersAndMembersCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		p1 := store.ProblemInstance{ID: store.NewID(), Fingerprint: "fp-c-" + store.NewID().String(),
			FirstSeen: now, LastSeen: now, State: "active"}
		p2 := store.ProblemInstance{ID: store.NewID(), Fingerprint: "fp-c-" + store.NewID().String(),
			FirstSeen: now, LastSeen: now, State: "active"}
		for _, p := range []store.ProblemInstance{p1, p2} {
			if err := repos.Problems.Create(ctx, p); err != nil {
				return fmt.Errorf("create problem: %w", err)
			}
		}

		c1 := newCluster(ctx, t, repos)
		c2 := newCluster(ctx, t, repos)

		m := store.ClusterMember{ClusterID: c1.ID, ProblemInstanceID: p1.ID, MergedAt: now, MergedBy: store.Text("operator-1")}
		if err := repos.Clusters.AddMember(ctx, m); err != nil {
			return fmt.Errorf("add member: %w", err)
		}
		// idempotentný merge krok (ON CONFLICT DO NOTHING — §2 E-03b)
		if err := repos.Clusters.AddMember(ctx, m); err != nil {
			return fmt.Errorf("add member opakovaný: %w", err)
		}
		count, err := repos.Clusters.MemberCount(ctx, c1.ID)
		if err != nil {
			return fmt.Errorf("member count: %w", err)
		}
		eq(t, "cluster.member count po opakovaní", count, int64(1))

		if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: c1.ID, ProblemInstanceID: p2.ID, MergedAt: testTime(time.Minute), MergedBy: store.NullText(),
		}); err != nil {
			return fmt.Errorf("add member 2: %w", err)
		}
		if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: c2.ID, ProblemInstanceID: p1.ID, MergedAt: now,
		}); err != nil {
			return fmt.Errorf("add member do c2: %w", err)
		}

		members, err := repos.Clusters.ListMembers(ctx, c1.ID)
		if err != nil {
			return fmt.Errorf("list members: %w", err)
		}
		eq(t, "cluster.members count", len(members), 2)
		eq(t, "cluster.members poradie (merged_at)", members[0].ProblemInstanceID, p1.ID)
		eq(t, "cluster.members merged_by", members[0].MergedBy, store.Text("operator-1"))
		eq(t, "cluster.members merged_by (NULL)", members[1].MergedBy, store.NullText())

		clusters, err := repos.Clusters.ListClustersForInstance(ctx, p1.ID, 10)
		if err != nil {
			return fmt.Errorf("reverse lookup: %w", err)
		}
		eq(t, "cluster.reverse count", len(clusters), 2)

		got, err := repos.Clusters.Get(ctx, c1.ID)
		if err != nil {
			return fmt.Errorf("get cluster: %w", err)
		}
		eq(t, "cluster.category", got.Category, "network")
		jsonEq(t, "cluster.shared_anchors", got.SharedAnchors, `[{"type":"host","value":"gw-1"}]`)
		timeEq(t, "cluster.created_at", got.CreatedAt, c1.CreatedAt)

		upd := c1
		upd.Category = "dns"
		upd.SharedAnchors = []byte(`[{"type":"service","value":"coredns"}]`)
		upd.UpdatedAt = testTime(time.Hour)
		if err := repos.Clusters.Update(ctx, upd); err != nil {
			return fmt.Errorf("update cluster: %w", err)
		}
		after, err := repos.Clusters.Get(ctx, c1.ID)
		if err != nil {
			return fmt.Errorf("get cluster po update: %w", err)
		}
		eq(t, "cluster.category po update", after.Category, "dns")
		jsonEq(t, "cluster.shared_anchors po update", after.SharedAnchors, `[{"type":"service","value":"coredns"}]`)

		all, err := repos.Clusters.List(ctx, 10)
		if err != nil {
			return fmt.Errorf("list clusters: %w", err)
		}
		eq(t, "cluster.list count", len(all), 2)

		if err := repos.Clusters.RemoveMember(ctx, c1.ID, p2.ID); err != nil {
			return fmt.Errorf("remove member: %w", err)
		}
		notFound(t, "cluster.remove member opakovaný", repos.Clusters.RemoveMember(ctx, c1.ID, p2.ID))

		if err := repos.Clusters.Delete(ctx, c1.ID); err != nil {
			return fmt.Errorf("delete cluster: %w", err)
		}
		// ON DELETE CASCADE uvoľní členstvo (§2 E-03b)
		count, err = repos.Clusters.MemberCount(ctx, c1.ID)
		if err != nil {
			return fmt.Errorf("member count po cascade: %w", err)
		}
		eq(t, "cluster.members po cascade", count, int64(0))

		if err := repos.Clusters.Delete(ctx, c2.ID); err != nil {
			return fmt.Errorf("delete c2: %w", err)
		}
		_, err = repos.Clusters.Get(ctx, c2.ID)
		notFound(t, "cluster.get po delete", err)
		return nil
	})

	withTxWantErr(t, "problem_cluster_member_cluster_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: store.NewID(), ProblemInstanceID: store.NewID(), MergedAt: testTime(0),
		})
	})

	withTxWantErr(t, "problem_cluster_member_instance_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		return repos.Clusters.AddMember(ctx, store.ClusterMember{
			ClusterID: cluster.ID, ProblemInstanceID: store.NewID(), MergedAt: testTime(0),
		})
	})
}

// --------------------------------------------------- E-04 investigation --

func TestInvestigationsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		started := testTime(0)

		// started_at = NULL musí ostať NULL — nulový time.Time by do stĺpca
		// vložil rok 1 a ORDER BY started_at NULLS FIRST by bol klamlivý.
		notStarted := store.Investigation{
			ID: store.NewID(), ProblemClusterID: cluster.ID, State: "new", Attempt: 1,
			StartedAt: nullTstz(), FinishedAt: nullTstz(),
			AgentModel: store.NullText(), VerifierModel: store.NullText(),
			StallReason: store.NullText(),
		}
		if err := repos.Investigations.Create(ctx, notStarted); err != nil {
			return fmt.Errorf("create (NULL started_at): %w", err)
		}

		startedInv := store.Investigation{
			ID: store.NewID(), ProblemClusterID: cluster.ID, State: "investigating", Attempt: 2,
			StartedAt: tstz(started), FinishedAt: nullTstz(),
			AgentModel: store.Text("glm-5.3"), VerifierModel: store.Text("ornith-1.5"),
			FallbackUsed: []byte(`["glm-4.7"]`),
			Budget:       []byte(`{"max_tool_calls":30,"max_wall_seconds":600}`),
			BudgetUsed:   []byte(`{"tool_calls":7,"wall_seconds":90,"tokens":41234}`),
			TokenCost:    41234,
		}
		if err := repos.Investigations.Create(ctx, startedInv); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.Investigations.Get(ctx, startedInv.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "inv.problem_cluster_id", got.ProblemClusterID, cluster.ID)
		eq(t, "inv.state", got.State, "investigating")
		eq(t, "inv.attempt", got.Attempt, int32(2))
		eq(t, "inv.started_at Valid", got.StartedAt.Valid, true)
		timeEq(t, "inv.started_at", got.StartedAt.Time, started)
		eq(t, "inv.finished_at NULL", got.FinishedAt.Valid, false)
		eq(t, "inv.agent_model", got.AgentModel, store.Text("glm-5.3"))
		eq(t, "inv.stall_reason NULL", got.StallReason, store.NullText())
		jsonEq(t, "inv.fallback_used", got.FallbackUsed, `["glm-4.7"]`)
		jsonEq(t, "inv.budget", got.Budget, `{"max_tool_calls":30,"max_wall_seconds":600}`)
		eq(t, "inv.token_cost", got.TokenCost, int64(41234))

		ns, err := repos.Investigations.Get(ctx, notStarted.ID)
		if err != nil {
			return fmt.Errorf("get (NULL started_at): %w", err)
		}
		eq(t, "inv.started_at je NULL", ns.StartedAt.Valid, false)

		byCluster, err := repos.Investigations.ListByCluster(ctx, cluster.ID, 10)
		if err != nil {
			return fmt.Errorf("list by cluster: %w", err)
		}
		eq(t, "inv.list count", len(byCluster), 2)
		// ORDER BY started_at NULLS FIRST — investigácia bez začiatku ide prvá
		eq(t, "inv.list NULLS FIRST", byCluster[0].ID, notStarted.ID)

		upd := startedInv
		upd.State = "verifying"
		upd.Attempt = 3
		upd.FinishedAt = tstz(testTime(time.Minute))
		upd.TokenCost = 90000
		upd.BudgetUsed = []byte(`{"tool_calls":12,"tokens":90000}`)
		if err := repos.Investigations.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		after, err := repos.Investigations.Get(ctx, startedInv.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "inv.state po update", after.State, "verifying")
		eq(t, "inv.attempt po update", after.Attempt, int32(3))
		eq(t, "inv.token_cost po update", after.TokenCost, int64(90000))
		eq(t, "inv.finished_at po update Valid", after.FinishedAt.Valid, true)
		jsonEq(t, "inv.budget_used po update", after.BudgetUsed, `{"tool_calls":12,"tokens":90000}`)

		verifying, err := repos.Investigations.ListByState(ctx, "verifying", 10)
		if err != nil {
			return fmt.Errorf("list by state: %w", err)
		}
		eq(t, "inv.list by state count", len(verifying), 1)

		// deti idú ON DELETE CASCADE (evidence/hypothesis/report/feedback/events)
		ev := store.Evidence{ID: store.NewID(), InvestigationID: startedInv.ID, Tool: "loki_query",
			Query: `{app="orders"}`, Ts: testTime(0), RawResult: []byte(`{"lines":[]}`), ResultHash: "sha256:abc"}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			return fmt.Errorf("create evidence (dieťa): %w", err)
		}
		if err := repos.Investigations.Delete(ctx, startedInv.ID); err != nil {
			return fmt.Errorf("delete investigation: %w", err)
		}
		_, err = repos.Evidence.Get(ctx, ev.ID)
		notFound(t, "evidence po cascade delete", err)

		if err := repos.Investigations.Delete(ctx, notStarted.ID); err != nil {
			return fmt.Errorf("delete notStarted: %w", err)
		}
		notFound(t, "inv.delete neznámy id", repos.Investigations.Delete(ctx, store.NewID()))
		return nil
	})

	withTxWantErr(t, "investigation_state_check", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		return repos.Investigations.Create(ctx, store.Investigation{
			ID: store.NewID(), ProblemClusterID: cluster.ID, State: "nope", Attempt: 1,
		})
	})

	withTxWantErr(t, "investigation_cluster_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Investigations.Create(ctx, store.Investigation{
			ID: store.NewID(), ProblemClusterID: store.NewID(), State: "new", Attempt: 1,
		})
	})
}

// TestInvestigationFallbackUsedBridgeRoundTrip — review finding (#218 nález 4/AK-4)
// investigation.fallback_used cez bridge (core → jsonb → core). Prázdny beh
// MUSÍ zapísať `[]` (nie `{}`) a plný záznam {agent_role,from,to,reason,ts}[]
// musí prežiť Update/Get round-trip (claim/Update nesmie stopu vymazať).
func TestInvestigationFallbackUsedBridgeRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		bridge := store.NewInvestigationBridge(db)
		inv := &investigate.Investigation{
			ID: store.NewID().String(), ClusterID: cluster.ID.String(),
			State: investigate.StateQueued, Attempt: 1,
			StartedAt: testTime(0), CreatedAt: testTime(0),
		}
		if err := bridge.Create(ctx, inv); err != nil {
			return fmt.Errorf("bridge create: %w", err)
		}
		got, err := bridge.Get(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("bridge get (empty): %w", err)
		}
		jsonEq(t, "fallback_used prázdny beh", got.FallbackUsed, `[]`)

		const array = `[{"agent_role":"lead","from":"m1","to":"m2","reason":"timeout","ts":"2026-10-27T12:00:00Z"}]`
		got.FallbackUsed = []byte(array)
		got.State = investigate.StateInvestigating
		if err := bridge.Update(ctx, got); err != nil {
			return fmt.Errorf("bridge update: %w", err)
		}
		back, err := bridge.Get(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("bridge get (array): %w", err)
		}
		jsonEq(t, "fallback_used round-trip", back.FallbackUsed, array)
		return nil
	})
}

// ---------------------------------------------- E-16 investigation_event --

func TestInvestigationEventsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ts := testTime(0)

		for seq, payload := range []string{`{"state":"queued"}`, `{"step":"tool.loki_query"}`, `{"state":"reported"}`} {
			if err := repos.InvEvents.Append(ctx, store.InvestigationEvent{
				ID: store.NewID(), InvestigationID: inv.ID, Seq: int64(seq + 1),
				Type: "state.change", Payload: []byte(payload), Ts: ts,
			}); err != nil {
				return fmt.Errorf("append seq %d: %w", seq+1, err)
			}
		}

		got, err := repos.InvEvents.Get(ctx, inv.ID, 2)
		if err != nil {
			return fmt.Errorf("get seq 2: %w", err)
		}
		eq(t, "inv_event.seq", got.Seq, int64(2))
		eq(t, `inv_event."type"`, got.Type, "state.change")
		jsonEq(t, "inv_event.payload", got.Payload, `{"step":"tool.loki_query"}`)
		timeEq(t, "inv_event.ts", got.Ts, ts)

		last, err := repos.InvEvents.LastSeq(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("last seq: %w", err)
		}
		eq(t, "inv_event.last_seq", last, int64(3))

		replay, err := repos.InvEvents.ListAfter(ctx, inv.ID, 1, 10)
		if err != nil {
			return fmt.Errorf("list after 1: %w", err)
		}
		eq(t, "inv_event.replay count", len(replay), 2)
		eq(t, "inv_event.replay poradie", replay[0].Seq, int64(2))

		all, err := repos.InvEvents.ListAfter(ctx, inv.ID, -1, 10)
		if err != nil {
			return fmt.Errorf("list after -1: %w", err)
		}
		eq(t, "inv_event.all count", len(all), 3)

		_, err = repos.InvEvents.Get(ctx, inv.ID, 99)
		notFound(t, "inv_event.get neznáma seq", err)

		empty, err := repos.InvEvents.LastSeq(ctx, store.NewID())
		if err != nil {
			return fmt.Errorf("last seq prázdnej investigácie: %w", err)
		}
		eq(t, "inv_event.last_seq prázdna", empty, int64(-1))

		n, err := repos.InvEvents.DeleteByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("delete by investigation: %w", err)
		}
		eq(t, "inv_event.delete count", n, int64(3))
		return nil
	})

	// monotónna sekvencia je kontrakt, nie default → duplikát seq = chyba
	withTxWantErr(t, "investigation_event_investigation_seq_key", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ts := testTime(0)
		if err := repos.InvEvents.Append(ctx, store.InvestigationEvent{
			ID: store.NewID(), InvestigationID: inv.ID, Seq: 1, Type: "x", Payload: []byte(`{}`), Ts: ts,
		}); err != nil {
			return err
		}
		return repos.InvEvents.Append(ctx, store.InvestigationEvent{
			ID: store.NewID(), InvestigationID: inv.ID, Seq: 1, Type: "y", Payload: []byte(`{}`), Ts: ts,
		})
	})
}

// -------------------------------------------------------- E-05 evidence --

func TestEvidenceCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		ts := testTime(0)

		ev := store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
			Query: `{namespace="orders"} | json`, Ts: ts,
			RawResult:  []byte(`{"data":[{"ts":"1","line":"ok"}]}`),
			ResultHash: "sha256:deadbeef",
		}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.Evidence.Get(ctx, ev.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "evidence.investigation_id", got.InvestigationID, inv.ID)
		eq(t, "evidence.tool", got.Tool, "loki_query")
		eq(t, "evidence.query", got.Query, `{namespace="orders"} | json`)
		eq(t, "evidence.result_hash", got.ResultHash, "sha256:deadbeef")
		timeEq(t, "evidence.ts", got.Ts, ts)
		jsonEq(t, "evidence.raw_result", got.RawResult, `{"data":[{"ts":"1","line":"ok"}]}`)

		old := ev
		old.ID = store.NewID()
		old.Ts = testTime(-24 * time.Hour)
		old.RawResult = []byte(`{"lines":1}`)
		if err := repos.Evidence.Create(ctx, old); err != nil {
			return fmt.Errorf("create starý: %w", err)
		}

		list, err := repos.Evidence.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "evidence.list count", len(list), 2)
		eq(t, "evidence.list poradie (ts)", list[0].ID, old.ID)

		deleted, err := repos.Evidence.DeleteOlderThan(ctx, testTime(-time.Hour), 10)
		if err != nil {
			return fmt.Errorf("retencia: %w", err)
		}
		eq(t, "evidence.retencia count", deleted, int64(1))

		if err := repos.Evidence.Delete(ctx, ev.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "evidence.get po delete", getErr(repos.Evidence.Get(ctx, ev.ID)))
		return nil
	})

	// DS-08 guardrail je poistka v schéme (truncate robí koreľovník); po
	// migrácii 000043 je strop 16777216 B (review finding D1).
	withTxWantErr(t, "evidence_raw_result_limit", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		blob := make([]byte, 16*1024*1024+1)
		for i := range blob {
			blob[i] = 'x'
		}
		return repos.Evidence.Create(ctx, store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query", Query: "q",
			Ts: testTime(0), RawResult: []byte(`{"blob":"` + string(blob) + `"}`), ResultHash: "sha256:big",
		})
	})
}

// ----------------------------------------------------- E-06 hypothesis --

func TestHypothesesCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		evID := store.NewID()
		if err := repos.Evidence.Create(ctx, store.Evidence{
			ID: evID, InvestigationID: inv.ID, Tool: "zabbix_query", Query: "host=gw-1",
			Ts: testTime(0), RawResult: []byte(`{"state":"PROBLEM"}`), ResultHash: "sha256:z1",
		}); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}

		h1 := store.Hypothesis{
			ID: store.NewID(), InvestigationID: inv.ID, Ord: 1,
			Text: "DNS server nedostupný", Status: "UNRESOLVED",
			EvidenceIDs: []pgtype.UUID{evID}, Reason: store.NullText(),
		}
		if err := repos.Hypotheses.Create(ctx, h1); err != nil {
			return fmt.Errorf("create H1: %w", err)
		}

		h3 := store.Hypothesis{
			ID: store.NewID(), InvestigationID: inv.ID, Ord: 3,
			Text: "preload gateway", Status: "ELIMINATED",
			EvidenceIDs: nil, Reason: store.Text("evidence nesedí s časom"),
		}
		if err := repos.Hypotheses.Create(ctx, h3); err != nil {
			return fmt.Errorf("create H3: %w", err)
		}

		got, err := repos.Hypotheses.Get(ctx, h1.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "hypothesis.ord", got.Ord, int32(1))
		eq(t, `hypothesis."text"`, got.Text, "DNS server nedostupný")
		eq(t, "hypothesis.status default", got.Status, "UNRESOLVED")
		eq(t, "hypothesis.reason NULL", got.Reason, store.NullText())
		// parameter uuid[]: jedno pole sa vráti ako 1-prvkový rez
		eq(t, "hypothesis.evidence_ids count", len(got.EvidenceIDs), 1)
		eq(t, "hypothesis.evidence_ids[0]", got.EvidenceIDs[0], evID)

		empty, err := repos.Hypotheses.Get(ctx, h3.ID)
		if err != nil {
			return fmt.Errorf("get H3: %w", err)
		}
		eq(t, "hypothesis.evidence_ids NULL→prázdne pole", len(empty.EvidenceIDs), 0)

		upd := h1
		upd.Status = "PROVEN"
		upd.Text = "DNS server nedostupný (potvrdené)"
		upd.EvidenceIDs = []pgtype.UUID{evID, evID}
		upd.Reason = store.Text("zhoda s Zabbix PROBLEM")
		if err := repos.Hypotheses.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		after, err := repos.Hypotheses.Get(ctx, h1.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "hypothesis.status po update", after.Status, "PROVEN")
		eq(t, "hypothesis.evidence_ids po update", len(after.EvidenceIDs), 2)
		eq(t, "hypothesis.reason po update", after.Reason, store.Text("zhoda s Zabbix PROBLEM"))

		list, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "hypothesis.list count", len(list), 2)
		eq(t, "hypothesis.list poradie (ord)", list[0].ID, h1.ID)

		if err := repos.Hypotheses.Delete(ctx, h1.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "hypothesis.get po delete", getErr(repos.Hypotheses.Get(ctx, h1.ID)))
		return nil
	})

	// jedinečný index (investigation_id, ord) drží poradie H1..Hn
	withTxWantErr(t, "hypothesis_investigation_ord_key", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		if err := repos.Hypotheses.Create(ctx, store.Hypothesis{
			ID: store.NewID(), InvestigationID: inv.ID, Ord: 1, Text: "H1", Status: "UNRESOLVED",
		}); err != nil {
			return err
		}
		return repos.Hypotheses.Create(ctx, store.Hypothesis{
			ID: store.NewID(), InvestigationID: inv.ID, Ord: 1, Text: "H1 duplikát", Status: "UNRESOLVED",
		})
	})
}

// ---------------------------------------------------------- E-07 report --

func TestReportsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		created := testTime(0)

		rep := store.Report{
			ID: store.NewID(), InvestigationID: inv.ID,
			RootCauseStatus: "PROVEN", Confidence: store.F8(0.91),
			Markdown:        "## Verdikt\nDNS outage",
			JSON:            []byte(`{"hypothesis":"H1","evidence":["sha256:z1"]}`),
			VerifierVerdict: store.Text("approved"), QuorumDegraded: false,
			DataLimited:        true,
			DataLimitedSources: []byte(`[{"name":"k8s_read","provenance":"attempt"}]`),
			CreatedAt:          created,
		}
		if err := repos.Reports.Create(ctx, rep); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "report.root_cause_status", got.RootCauseStatus, "PROVEN")
		eq(t, "report.confidence", got.Confidence, store.F8(0.91))
		eq(t, "report.markdown", got.Markdown, "## Verdikt\nDNS outage")
		eq(t, "report.verifier_verdict", got.VerifierVerdict, store.Text("approved"))
		eq(t, "report.quorum_degraded", got.QuorumDegraded, false)
		timeEq(t, "report.created_at", got.CreatedAt, created)
		jsonEq(t, `report."json"`, got.JSON, `{"hypothesis":"H1","evidence":["sha256:z1"]}`)
		eq(t, "report.data_limited", got.DataLimited, true)
		jsonEq(t, `report.data_limited_sources`, got.DataLimitedSources, `[{"name":"k8s_read","provenance":"attempt"}]`)

		byInv, err := repos.Reports.GetByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("get by investigation: %w", err)
		}
		eq(t, "report.get_by_investigation id", byInv.ID, rep.ID)

		upd := rep
		upd.RootCauseStatus = "UNRESOLVED"
		upd.Confidence = store.NullF8()
		upd.Markdown = "## Verdikt\nDNS outage (excerpt)"
		upd.JSON = []byte(`{"excerpt":"materializovaný"}`)
		upd.VerifierVerdict = store.Text("rejected")
		upd.QuorumDegraded = true
		upd.DataLimited = false
		upd.DataLimitedSources = []byte(`[]`)
		if err := repos.Reports.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		after, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "report.root_cause_status po update", after.RootCauseStatus, "UNRESOLVED")
		eq(t, "report.confidence NULL", after.Confidence, store.NullF8())
		eq(t, "report.quorum_degraded po update", after.QuorumDegraded, true)
		eq(t, "report.verifier_verdict po update", after.VerifierVerdict, store.Text("rejected"))
		jsonEq(t, `report."json" po update`, after.JSON, `{"excerpt":"materializovaný"}`)
		eq(t, "report.data_limited po update", after.DataLimited, false)
		jsonEq(t, `report.data_limited_sources po update`, after.DataLimitedSources, `[]`)

		list, err := repos.Reports.List(ctx, 10)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "report.list count", len(list), 1)

		if err := repos.Reports.Delete(ctx, rep.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "report.get po delete", getErr(repos.Reports.Get(ctx, rep.ID)))
		return nil
	})

	// ERD INVESTIGATION ||--|| REPORT: jedinečný index investigation_id
	withTxWantErr(t, "report_investigation_key", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		if err := repos.Reports.Create(ctx, store.Report{
			ID: store.NewID(), InvestigationID: inv.ID, RootCauseStatus: "PROVEN",
			Markdown: "x", CreatedAt: testTime(0),
		}); err != nil {
			return err
		}
		return repos.Reports.Create(ctx, store.Report{
			ID: store.NewID(), InvestigationID: inv.ID, RootCauseStatus: "PROVEN",
			Markdown: "y", CreatedAt: testTime(0),
		})
	})

	// 000031 default (requirement #177): Create s nulovými data_limited hodnotami →
	// false / '[]' (aditívne stĺpce; prázdny zoznam, nie NULL).
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := store.Report{
			ID: store.NewID(), InvestigationID: inv.ID, RootCauseStatus: "PROVEN",
			Markdown: "x", CreatedAt: testTime(0),
		}
		if err := repos.Reports.Create(ctx, rep); err != nil {
			return fmt.Errorf("create (data_limited default): %w", err)
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get (data_limited default): %w", err)
		}
		eq(t, "report.data_limited default", got.DataLimited, false)
		jsonEq(t, `report.data_limited_sources default`, got.DataLimitedSources, `[]`)
		return nil
	})
}

// ----------------------------------------- E-08 investigation_feedback --

func TestFeedbackCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		created := testTime(0)

		fb := store.InvestigationFeedback{
			ID: store.NewID(), InvestigationID: inv.ID, Rating: "confirmed",
			CorrectedRootCause: store.NullText(), Note: store.Text("sedí s incidentom INC-42"),
			Evidence: []byte(`{"incident":"INC-42"}`), CreatedBy: "operator-1", CreatedAt: created,
		}
		if err := repos.Feedback.Create(ctx, fb); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.Feedback.Get(ctx, fb.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "feedback.rating", got.Rating, "confirmed")
		eq(t, "feedback.corrected_root_cause NULL", got.CorrectedRootCause, store.NullText())
		eq(t, "feedback.note", got.Note, store.Text("sedí s incidentom INC-42"))
		eq(t, "feedback.created_by", got.CreatedBy, "operator-1")
		jsonEq(t, "feedback.evidence", got.Evidence, `{"incident":"INC-42"}`)
		timeEq(t, "feedback.created_at", got.CreatedAt, created)

		upd := fb
		upd.Rating = "partial"
		upd.CorrectedRootCause = store.Text("správna je H2")
		upd.Note = store.NullText()
		upd.Evidence = []byte(`{"corrected":"H2"}`)
		if err := repos.Feedback.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		after, err := repos.Feedback.Get(ctx, fb.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "feedback.rating po update", after.Rating, "partial")
		eq(t, "feedback.corrected po update", after.CorrectedRootCause, store.Text("správna je H2"))
		eq(t, "feedback.note po update (NULL)", after.Note, store.NullText())
		jsonEq(t, "feedback.evidence po update", after.Evidence, `{"corrected":"H2"}`)

		list, err := repos.Feedback.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "feedback.list count", len(list), 1)

		if err := repos.Feedback.Delete(ctx, fb.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "feedback.delete neznámy id", repos.Feedback.Delete(ctx, store.NewID()))
		return nil
	})

	withTxWantErr(t, "investigation_feedback_rating_check", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		return repos.Feedback.Create(ctx, store.InvestigationFeedback{
			ID: store.NewID(), InvestigationID: inv.ID, Rating: "awesome",
			CreatedBy: "operator-1", CreatedAt: testTime(0),
		})
	})
}

// ------------------------------------------------- E-09 known_pattern --

func TestKnownPatternsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		sig := "sig-" + store.NewID().String()

		// Activate/Deactivate round-trip testuje activatable zdroj: fast-path
		// aktivuje VÝHRADNE source=human_confirmed (S-07 gate, requirement S2)
		// preto round-trip pattern nemôže byť llm_candidate (to kryje
		// TestKnownPatternActivateSourceGate).
		pat := store.KnownPattern{
			ID: store.NewID(), PatternSignature: sig, Category: "dns",
			Resolution: "restart coredns", Confidence: store.F8(0.6),
			Source: "human_confirmed", CreatedAt: now, UpdatedAt: now,
			Activated: false, ConfirmedBy: store.NullText(),
		}
		if err := repos.KnownPatterns.Create(ctx, pat); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "pattern.pattern_signature", got.PatternSignature, sig)
		eq(t, "pattern.source", got.Source, "human_confirmed")
		eq(t, "pattern.confidence", got.Confidence, store.F8(0.6))
		eq(t, "pattern.activated default false", got.Activated, false)
		eq(t, "pattern.confirmed_by NULL", got.ConfirmedBy, store.NullText())

		bySig, err := repos.KnownPatterns.GetBySignature(ctx, sig)
		if err != nil {
			return fmt.Errorf("get by signature: %w", err)
		}
		eq(t, "pattern.get_by_signature id", bySig.ID, pat.ID)

		upd := pat
		upd.Category = "network"
		upd.Resolution = "restart coredns + flush cache"
		upd.Confidence = store.NullF8()
		upd.UpdatedAt = testTime(time.Hour)
		if err := repos.KnownPatterns.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		updGot, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "pattern.category po update", updGot.Category, "network")
		eq(t, "pattern.confidence NULL", updGot.Confidence, store.NullF8())

		// jediná povolená cesta k fast-path (activation gate, §2 E-09)
		if err := repos.KnownPatterns.Activate(ctx, pat.ID, "editor-1"); err != nil {
			return fmt.Errorf("activate: %w", err)
		}
		active, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get po activate: %w", err)
		}
		eq(t, "pattern.activated po activate", active.Activated, true)
		eq(t, "pattern.confirmed_by po activate", active.ConfirmedBy, store.Text("editor-1"))

		// WHERE NOT $1::boolean OR activated — obe vetve musia vrátiť záznam
		onlyActive, err := repos.KnownPatterns.List(ctx, true, 10)
		if err != nil {
			return fmt.Errorf("list activatedOnly: %w", err)
		}
		eq(t, "pattern.list(activated=true) count", len(onlyActive), 1)
		all, err := repos.KnownPatterns.List(ctx, false, 10)
		if err != nil {
			return fmt.Errorf("list all: %w", err)
		}
		eq(t, "pattern.list(activated=false → všetko) count", len(all), 1)

		if err := repos.KnownPatterns.Deactivate(ctx, pat.ID); err != nil {
			return fmt.Errorf("deactivate: %w", err)
		}
		off, err := repos.KnownPatterns.Get(ctx, pat.ID)
		if err != nil {
			return fmt.Errorf("get po deactivate: %w", err)
		}
		eq(t, "pattern.activated po deactivate", off.Activated, false)
		// confirmed_by ostáva (história), fast-path je vypnutý
		noneActive, err := repos.KnownPatterns.List(ctx, true, 10)
		if err != nil {
			return fmt.Errorf("list po deactivate: %w", err)
		}
		eq(t, "pattern.list(activated=true) po deactivate", len(noneActive), 0)

		notFound(t, "pattern.activate neznámy id", repos.KnownPatterns.Activate(ctx, store.NewID(), "editor-1"))
		notFound(t, "pattern.update neznámy id", repos.KnownPatterns.Update(ctx, store.KnownPattern{
			ID: store.NewID(), Category: "dns", Resolution: "x", UpdatedAt: testTime(0),
		}))

		if err := repos.KnownPatterns.Delete(ctx, pat.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		return nil
	})

	// activation gate: activated ⇒ confirmed_by NOT NULL (žiadna self-confirm)
	withTxWantErr(t, "known_pattern_activation_gate", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		return repos.KnownPatterns.Create(ctx, store.KnownPattern{
			ID: store.NewID(), PatternSignature: "sig-" + store.NewID().String(),
			Category: "dns", Resolution: "r", Source: "llm_candidate",
			CreatedAt: now, UpdatedAt: now, Activated: true, ConfirmedBy: store.NullText(),
		})
	})
}

// --------------------------------------------- E-10 acknowledgement --

func TestAcknowledgementsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		live := store.Acknowledgement{
			ID: store.NewID(), Kind: "flow", Target: "kube-api-gateway", TTLHours: 4,
			Note: store.Text("known maintenance"), CreatedBy: "operator-1",
			ExpiresAt: now.Add(4 * time.Hour),
		}
		if err := repos.Acks.Create(ctx, live); err != nil {
			return fmt.Errorf("create live ack: %w", err)
		}

		expired := store.Acknowledgement{
			ID: store.NewID(), Kind: "problem", Target: "problem-" + store.NewID().String(),
			TTLHours: 1, Note: store.NullText(), CreatedBy: "operator-2",
			ExpiresAt: now.Add(-time.Hour),
		}
		if err := repos.Acks.Create(ctx, expired); err != nil {
			return fmt.Errorf("create expired ack: %w", err)
		}

		got, err := repos.Acks.Get(ctx, live.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "ack.kind", got.Kind, "flow")
		eq(t, "ack.target", got.Target, "kube-api-gateway")
		eq(t, "ack.ttl_hours", got.TTLHours, int32(4))
		eq(t, "ack.note", got.Note, store.Text("known maintenance"))
		eq(t, "ack.created_by", got.CreatedBy, "operator-1")
		timeEq(t, "ack.expires_at", got.ExpiresAt, live.ExpiresAt)

		active, err := repos.Acks.ListActive(ctx, now, 10)
		if err != nil {
			return fmt.Errorf("list active: %w", err)
		}
		eq(t, "ack.list active count", len(active), 1)
		eq(t, "ack.list active id", active[0].ID, live.ID)

		removed, err := repos.Acks.DeleteExpired(ctx, now)
		if err != nil {
			return fmt.Errorf("delete expired: %w", err)
		}
		eq(t, "ack.delete expired count", removed, int64(1))

		if err := repos.Acks.Delete(ctx, live.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "ack.get po delete", getErr(repos.Acks.Get(ctx, live.ID)))
		return nil
	})

	withTxWantErr(t, "acknowledgement_ttl_positive", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Acks.Create(ctx, store.Acknowledgement{
			ID: store.NewID(), Kind: "flow", Target: "t", TTLHours: 0,
			CreatedBy: "operator-1", ExpiresAt: testTime(time.Hour),
		})
	})
}

// ------------------------------------------------- E-11 ingest_source --

func TestIngestSourcesCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		name := "loki-orders-" + store.NewID().String()
		now := testTime(0)

		src := store.IngestSource{
			Name: name, Enabled: true, LokiLabelFilter: `{app="orders"}`,
			Watermark: nullTstz(), LastPollAt: nullTstz(),
		}
		if err := repos.IngestSources.Create(ctx, src); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.IngestSources.Get(ctx, name)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "source.enabled", got.Enabled, true)
		eq(t, "source.loki_label_filter", got.LokiLabelFilter, `{app="orders"}`)
		eq(t, "source.watermark NULL", got.Watermark.Valid, false)

		upd := src
		upd.Enabled = false
		upd.LokiLabelFilter = ""
		if err := repos.IngestSources.Update(ctx, upd); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		after, err := repos.IngestSources.Get(ctx, name)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "source.enabled po update", after.Enabled, false)
		eq(t, "source.loki_label_filter po update", after.LokiLabelFilter, "")

		// watermark sa posúva len dopredu (§5, DS-05)
		w1 := now.Add(-time.Minute)
		if err := repos.IngestSources.AdvanceWatermark(ctx, name, w1, now); err != nil {
			return fmt.Errorf("advance watermark: %w", err)
		}
		withWM, err := repos.IngestSources.Get(ctx, name)
		if err != nil {
			return fmt.Errorf("get s watermarkom: %w", err)
		}
		timeEq(t, "source.watermark", withWM.Watermark.Time, w1)
		timeEq(t, "source.last_poll_at", withWM.LastPollAt.Time, now)
		notFound(t, "source.watermark späť v čase",
			repos.IngestSources.AdvanceWatermark(ctx, name, w1.Add(-time.Hour), now))

		list, err := repos.IngestSources.List(ctx)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		eq(t, "source.list count", len(list), 1)

		notFound(t, "source.update neznámy", repos.IngestSources.Update(ctx, store.IngestSource{
			Name: "neexistujem-" + store.NewID().String(), Enabled: true,
		}))

		if err := repos.IngestSources.Delete(ctx, name); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "source.get po delete", getErr(repos.IngestSources.Get(ctx, name)))
		return nil
	})
}

// ----------------- E-12 notification_rule + E-13 notification_sent --

func TestNotificationsCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)

		rule := store.NotificationRule{
			ID: store.NewID(), Match: []byte(`{"category":"dns","severity":["critical"]}`),
			Channel: "slack", Target: "#ops", Template: "report.v1",
			MuteWindow: 3600, MinInterval: 900,
		}
		if err := repos.Notifications.CreateRule(ctx, rule); err != nil {
			return fmt.Errorf("create rule: %w", err)
		}

		got, err := repos.Notifications.GetRule(ctx, rule.ID)
		if err != nil {
			return fmt.Errorf("get rule: %w", err)
		}
		jsonEq(t, `rule."match"`, got.Match, `{"category":"dns","severity":["critical"]}`)
		eq(t, "rule.channel", got.Channel, "slack")
		eq(t, "rule.target", got.Target, "#ops")
		eq(t, "rule.template", got.Template, "report.v1")
		eq(t, "rule.mute_window (sekundy)", got.MuteWindow, int32(3600))
		eq(t, "rule.min_interval (sekundy)", got.MinInterval, int32(900))

		updRule := rule
		updRule.Match = []byte(`{"category":"network"}`)
		updRule.Channel = "pagerduty"
		updRule.Target = "ops-oncall"
		updRule.Template = ""
		updRule.MuteWindow = 0
		updRule.MinInterval = 60
		if err := repos.Notifications.UpdateRule(ctx, updRule); err != nil {
			return fmt.Errorf("update rule: %w", err)
		}
		afterRule, err := repos.Notifications.GetRule(ctx, rule.ID)
		if err != nil {
			return fmt.Errorf("get rule po update: %w", err)
		}
		jsonEq(t, `rule."match" po update`, afterRule.Match, `{"category":"network"}`)
		eq(t, "rule.channel po update", afterRule.Channel, "pagerduty")
		eq(t, "rule.template po update", afterRule.Template, "")
		eq(t, "rule.mute_window po update", afterRule.MuteWindow, int32(0))

		rules, err := repos.Notifications.ListRules(ctx, 10)
		if err != nil {
			return fmt.Errorf("list rules: %w", err)
		}
		eq(t, "rule.list count", len(rules), 1)

		// report pre FK na outbox
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := store.Report{ID: store.NewID(), InvestigationID: inv.ID,
			RootCauseStatus: "PROVEN", Markdown: "m", CreatedAt: now}
		if err := repos.Reports.Create(ctx, rep); err != nil {
			return fmt.Errorf("create report: %w", err)
		}

		// outbox: report_id NULL-able, sent_at NULL pred odoslaním
		sent := store.NotificationSent{
			ID: store.NewID(), RuleID: rule.ID, ReportID: rep.ID,
			SentAt: nullTstz(), Status: "pending",
		}
		if err := repos.Notifications.CreateSent(ctx, sent); err != nil {
			return fmt.Errorf("create sent: %w", err)
		}
		noReport := store.NotificationSent{
			ID: store.NewID(), RuleID: rule.ID, ReportID: pgtype.UUID{},
			SentAt: nullTstz(), Status: "retry",
		}
		if err := repos.Notifications.CreateSent(ctx, noReport); err != nil {
			return fmt.Errorf("create sent bez reportu: %w", err)
		}

		gotSent, err := repos.Notifications.GetSent(ctx, sent.ID)
		if err != nil {
			return fmt.Errorf("get sent: %w", err)
		}
		eq(t, "sent.status default", gotSent.Status, "pending")
		eq(t, "sent.sent_at NULL", gotSent.SentAt.Valid, false)
		eq(t, "sent.report_id", gotSent.ReportID, rep.ID)

		nilReport, err := repos.Notifications.GetSent(ctx, noReport.ID)
		if err != nil {
			return fmt.Errorf("get sent bez reportu: %w", err)
		}
		eq(t, "sent.report_id NULL", nilReport.ReportID.Valid, false)

		if err := repos.Notifications.UpdateSentStatus(ctx, sent.ID, "sent", tstz(now)); err != nil {
			return fmt.Errorf("update sent status: %w", err)
		}
		sentAfter, err := repos.Notifications.GetSent(ctx, sent.ID)
		if err != nil {
			return fmt.Errorf("get sent po update: %w", err)
		}
		eq(t, "sent.status po update", sentAfter.Status, "sent")
		eq(t, "sent.sent_at po update Valid", sentAfter.SentAt.Valid, true)
		timeEq(t, "sent.sent_at po update", sentAfter.SentAt.Time, now)

		notFound(t, "sent.update neznámy id",
			repos.Notifications.UpdateSentStatus(ctx, store.NewID(), "sent", tstz(now)))

		// ORDER BY sent_at NULLS FIRST — záznam bez času ide prvý
		history, err := repos.Notifications.ListSentByRule(ctx, rule.ID, 10)
		if err != nil {
			return fmt.Errorf("list sent: %w", err)
		}
		eq(t, "sent.list count", len(history), 2)
		eq(t, "sent.list NULLS FIRST", history[0].ID, noReport.ID)

		// história je viazaná (FK RESTRICT) → pravidlo s outbox sa nemaže
		delErr := repos.Notifications.DeleteRule(ctx, rule.ID)
		if delErr == nil {
			return errors.New("delete rule s históriou mal zlyhať (FK RESTRICT)")
		}
		if errors.Is(delErr, store.ErrNotFound) {
			return fmt.Errorf("delete rule mal zlyhať na FK, nie na ErrNotFound: %v", delErr)
		}
		return nil
	})

	withTxWantErr(t, "notification_sent_rule_fkey", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Notifications.CreateSent(ctx, store.NotificationSent{
			ID: store.NewID(), RuleID: store.NewID(), Status: "pending",
		})
	})

	withTxWantErr(t, "notification_rule_mute_window_nonnegative", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		return repos.Notifications.CreateRule(ctx, store.NotificationRule{
			ID: store.NewID(), Match: []byte(`{}`), Channel: "slack", Target: "#ops",
			MuteWindow: -1,
		})
	})
}

// ------------------------------------------------------ E-14 audit_log --

func TestAuditLogCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		subject := "operator-" + store.NewID().String()
		t1 := testTime(0)
		t2 := testTime(time.Minute)

		first := store.AuditLog{ID: store.NewID(), Ts: t1, Subject: subject, Role: "editor",
			Endpoint: "POST /api/v1/acks", PayloadHash: "sha256:aaa", Mutation: "ack.create",
			Email: "editor@example.com"}
		if err := repos.Audit.Create(ctx, first); err != nil {
			return fmt.Errorf("create: %w", err)
		}
		second := store.AuditLog{ID: store.NewID(), Ts: t2, Subject: subject, Role: "admin",
			Endpoint: "DELETE /api/v1/clusters/id", PayloadHash: "sha256:bbb", Mutation: "cluster.delete",
			Email: "admin@example.com"}
		if err := repos.Audit.Create(ctx, second); err != nil {
			return fmt.Errorf("create 2: %w", err)
		}
		other := store.AuditLog{ID: store.NewID(), Ts: t2, Subject: "operator-other", Role: "viewer",
			Endpoint: "GET /api/v1/reports", PayloadHash: "sha256:ccc", Mutation: "report.read",
			Email: "viewer@example.com"}
		if err := repos.Audit.Create(ctx, other); err != nil {
			return fmt.Errorf("create iného subjektu: %w", err)
		}
		// Anonymný záznam: žiadny autentikátor → subject "anonymous", email prázdny
		// (D5 frozen-spec v2; NOT NULL DEFAULT '' precedent).
		anon := store.AuditLog{ID: store.NewID(), Ts: t2, Subject: "anonymous", Role: "guest",
			Endpoint: "POST /api/v1/acks", PayloadHash: "sha256:ddd", Mutation: "ack.anon"}
		if err := repos.Audit.Create(ctx, anon); err != nil {
			return fmt.Errorf("create anonym: %w", err)
		}

		got, err := repos.Audit.Get(ctx, first.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "audit.subject", got.Subject, subject)
		eq(t, "audit.email", got.Email, "editor@example.com")
		eq(t, "audit.role", got.Role, "editor")
		eq(t, "audit.endpoint", got.Endpoint, "POST /api/v1/acks")
		eq(t, "audit.payload_hash", got.PayloadHash, "sha256:aaa")
		eq(t, "audit.mutation (text, nie bool)", got.Mutation, "ack.create")
		timeEq(t, "audit.ts", got.Ts, t1)

		bySubject, err := repos.Audit.ListBySubject(ctx, subject, 10)
		if err != nil {
			return fmt.Errorf("list by subject: %w", err)
		}
		eq(t, "audit.list by subject count", len(bySubject), 2)
		eq(t, "audit.list by subject (ts DESC)", bySubject[0].ID, second.ID)

		recent, err := repos.Audit.ListRecent(ctx, 10, nil)
		if err != nil {
			return fmt.Errorf("list recent: %w", err)
		}
		eq(t, "audit.list recent count", len(recent), 4)

		// Anonymný záznam: email prázdny (empty-email round-trip, nie NULL).
		gotAnon, err := repos.Audit.Get(ctx, anon.ID)
		if err != nil {
			return fmt.Errorf("get anonym: %w", err)
		}
		eq(t, "audit.anonymous subject", gotAnon.Subject, "anonymous")
		eq(t, "audit.anonymous email (prázdne)", gotAnon.Email, "")

		_, err = repos.Audit.Get(ctx, store.NewID())
		notFound(t, "audit.get neznámy id", err)
		return nil
	})
}

// -------------------------------------------------- E-15 idempotency_key --

func TestIdempotencyCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		now := testTime(0)
		key := "key-" + store.NewID().String()
		subject := "operator-1"

		k := store.IdempotencyKey{Key: key, Subject: subject, Endpoint: "POST /api/v1/acks",
			CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}

		claimed, err := repos.Idempotency.Claim(ctx, k)
		if err != nil {
			return fmt.Errorf("claim: %w", err)
		}
		if !claimed {
			return errors.New("prvý claim nevrátil claimed=true")
		}

		// duplicitný claim = replay, nie chyba (ON CONFLICT ("key", subject))
		again, err := repos.Idempotency.Claim(ctx, k)
		if err != nil {
			return fmt.Errorf("druhý claim: %w", err)
		}
		if again {
			return errors.New("druhý claim vrátil claimed=true")
		}

		got, err := repos.Idempotency.Get(ctx, key, subject)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, `idem."key"`, got.Key, key)
		eq(t, "idem.endpoint", got.Endpoint, "POST /api/v1/acks")
		eq(t, "idem.response_hash NULL", got.ResponseHash, store.NullText())
		timeEq(t, "idem.created_at", got.CreatedAt, now)
		timeEq(t, "idem.expires_at", got.ExpiresAt, k.ExpiresAt)

		if err := repos.Idempotency.SetResponse(ctx, key, subject, "sha256:response"); err != nil {
			return fmt.Errorf("set response: %w", err)
		}
		withResp, err := repos.Idempotency.Get(ctx, key, subject)
		if err != nil {
			return fmt.Errorf("get s odpoveďou: %w", err)
		}
		eq(t, "idem.response_hash", withResp.ResponseHash, store.Text("sha256:response"))

		notFound(t, "idem.set response neznámy kľúč",
			repos.Idempotency.SetResponse(ctx, "neexistujem-"+store.NewID().String(), subject, "sha256:x"))

		// iný subject = iný kľúč (subject je súčasť PK)
		_, err = repos.Idempotency.Get(ctx, key, "operator-2")
		notFound(t, "idem.get iný subject", err)

		expiredKey := "expired-" + store.NewID().String()
		if _, err := repos.Idempotency.Claim(ctx, store.IdempotencyKey{
			Key: expiredKey, Subject: subject, Endpoint: "POST /api/v1/acks",
			CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(-time.Hour),
		}); err != nil {
			return fmt.Errorf("claim expirovaného: %w", err)
		}
		purged, err := repos.Idempotency.DeleteExpired(ctx, now)
		if err != nil {
			return fmt.Errorf("delete expired: %w", err)
		}
		eq(t, "idem.purge count", purged, int64(1))

		if err := repos.Idempotency.Delete(ctx, key, subject); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "idem.delete opakovaný", repos.Idempotency.Delete(ctx, key, subject))
		return nil
	})
}

// ----------------------------------------------------- E-17 dead_letter --

func TestDeadLettersCRUD(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		failed := testTime(0)

		dl := store.DeadLetter{
			ID: store.NewID(), EntityType: "finding", EntityID: "sha256:" + store.NewID().String(),
			Reason: "parser: truncation salvage zlyhal 3×", Payload: []byte(`{"raw_line":"...","attempt":3}`),
			FailedAt: failed, Attempts: 3,
		}
		if err := repos.DeadLetters.Create(ctx, dl); err != nil {
			return fmt.Errorf("create: %w", err)
		}

		got, err := repos.DeadLetters.Get(ctx, dl.ID)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		eq(t, "dlq.entity_type", got.EntityType, "finding")
		eq(t, "dlq.entity_id (text, polymorfný)", got.EntityID, dl.EntityID)
		eq(t, "dlq.reason", got.Reason, "parser: truncation salvage zlyhal 3×")
		eq(t, "dlq.attempts", got.Attempts, int32(3))
		timeEq(t, "dlq.failed_at", got.FailedAt, failed)
		jsonEq(t, "dlq.payload", got.Payload, `{"raw_line":"...","attempt":3}`)

		if err := repos.DeadLetters.UpdateAttempts(ctx, dl.ID, 5, "replay: datasource unavailable"); err != nil {
			return fmt.Errorf("update attempts: %w", err)
		}
		after, err := repos.DeadLetters.Get(ctx, dl.ID)
		if err != nil {
			return fmt.Errorf("get po update: %w", err)
		}
		eq(t, "dlq.attempts po update", after.Attempts, int32(5))
		eq(t, "dlq.reason po update", after.Reason, "replay: datasource unavailable")

		notFound(t, "dlq.update neznámy id", repos.DeadLetters.UpdateAttempts(ctx, store.NewID(), 1, "x"))

		recent, err := repos.DeadLetters.ListRecent(ctx, 10)
		if err != nil {
			return fmt.Errorf("list recent: %w", err)
		}
		eq(t, "dlq.list count", len(recent), 1)

		if err := repos.DeadLetters.Delete(ctx, dl.ID); err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		notFound(t, "dlq.delete opakovaný", repos.DeadLetters.Delete(ctx, dl.ID))
		return nil
	})
}

// ------------------------------------------- montáž NewRepos (16 kusov) --

// TestNewReposWiresAllSixteen — NewRepos nasadí všetkých 16 repository a
// každý z nich reálne odpovie na dotaz (nil repository = panic, neoverená
// montáž = tichá chýbajúca funkcionalita). Slúpi aj ako čierna skrinka
// kontraktu store.DB nad pgx.Tx.
func TestNewReposWiresAllSixteen(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		now := testTime(0)

		checks := []struct {
			name string
			fn   func() error
		}{
			{"Events", func() error { _, err := repos.Events.ListRecent(ctx, 1); return err }},
			{"Problems", func() error { _, err := repos.Problems.ListByState(ctx, "active", 1); return err }},
			{"Clusters", func() error { _, err := repos.Clusters.List(ctx, 1); return err }},
			{"Investigations", func() error { _, err := repos.Investigations.ListByState(ctx, "new", 1); return err }},
			{"InvEvents", func() error { _, err := repos.InvEvents.LastSeq(ctx, inv.ID); return err }},
			{"Evidence", func() error { _, err := repos.Evidence.ListByInvestigation(ctx, inv.ID); return err }},
			{"Hypotheses", func() error { _, err := repos.Hypotheses.ListByInvestigation(ctx, inv.ID); return err }},
			{"Reports", func() error { _, err := repos.Reports.List(ctx, 1); return err }},
			{"Feedback", func() error { _, err := repos.Feedback.ListByInvestigation(ctx, inv.ID); return err }},
			{"KnownPatterns", func() error { _, err := repos.KnownPatterns.List(ctx, false, 1); return err }},
			{"Acks", func() error { _, err := repos.Acks.ListActive(ctx, now, 1); return err }},
			{"IngestSources", func() error { _, err := repos.IngestSources.List(ctx); return err }},
			{"Notifications", func() error { _, err := repos.Notifications.ListRules(ctx, 1); return err }},
			{"Audit", func() error { _, err := repos.Audit.ListRecent(ctx, 1, nil); return err }},
			{"Idempotency", func() error { _, err := repos.Idempotency.DeleteExpired(ctx, now); return err }},
			{"DeadLetters", func() error { _, err := repos.DeadLetters.ListRecent(ctx, 1); return err }},
		}
		if len(checks) != 16 {
			return fmt.Errorf("test nepokrýva 16 repository, len %d", len(checks))
		}
		for _, c := range checks {
			if err := c.fn(); err != nil {
				return fmt.Errorf("repository %s: %w", c.name, err)
			}
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
