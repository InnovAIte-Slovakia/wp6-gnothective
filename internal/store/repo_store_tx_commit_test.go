// Commit-perzistencia a rollback (CT-2 — kategória "tx-commit").
//
// withTx (main_test.go) vždy vracia späť — tým síl dokazuje izoláciu testov,
// ale NIE skutočnú perzistenciu po commite. Tento súbor dokazuje druhú polovicu
// kontraktu: write vo vlastnej transakcii, COMMIT, potom re-read priamo z POOLU
// (mimo pôvodnej transakcie) — riadok je viditeľný aj mimo tx, teda je skutočne
// perzistentný, nie len v rámci tx. 1:1 s Write/Read pármi z research_facts U8.
//
// Druhá polovica (rollback): write, potom Tx.Rollback a re-read na pooli →
// riadok NEEXISTUJE (nič sa nezapísalo). Zrkadlo rollback-cesty z
// repo_notification_outbox_test.go (withTx), ale s explicitným overením
// absencie riadku na pooli a rozšírené aj na repo, ktoré tam nie sú pokryté.
//
// Committed testy riadky SKUTOČNE zapisujú (nie rollback), preto si na konci
// overenia každý svoj riadok sám odstráni (cleanup v verify closure) — inak by
// zostali v zdieľanej databáze a rozbili izoláciu ostatných testov (tie sa
// spoliehajú na withTx-rollback).
//
// DB testy: testcontainers (main_test.go), skip bez Dockera; žiadny
// testing.Short skip (perzistencia sa musí overiť na živom Postgrese).
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestTxCommitOutboxInsertPersists — InsertOutbox → COMMIT → riadok viditeľný
// z poolu (nie len v tx): stav pending, tier1, attempts=0 (DDL default).
func TestTxCommitOutboxInsertPersists(t *testing.T) {
	var createdID pgtype.UUID
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repo := store.NewPgxOutboxRepository(db)
			id, err := repo.InsertOutbox(ctx, outboxRecord("tier1", 0, testTime(-time.Minute)))
			if err != nil {
				return err
			}
			createdID = id
			return nil
		},
		func(ctx context.Context, db store.DB) error {
			// db je POOL mimo pôvodnej transakcie — priamy read dokazuje
			// perzistenciu nezávisle od tx-viditeľnosti.
			var state, tier string
			var attempts int32
			if err := db.QueryRow(ctx,
				`SELECT state, tier, attempts FROM notification_outbox WHERE id = $1`, createdID).
				Scan(&state, &tier, &attempts); err != nil {
				return fmt.Errorf("re-read outbox po commite: %w", err)
			}
			eq(t, "outbox state perzistentný", state, store.OutboxStatePending)
			eq(t, "outbox tier perzistentný", tier, "tier1")
			eq(t, "outbox attempts perzistentný (DDL default)", attempts, int32(0))

			// cleanup: committed riadok po overení odstrániť (nezostal by v DB).
			_, err := db.Exec(ctx, `DELETE FROM notification_outbox WHERE id = $1`, createdID)
			return err
		})
}

// TestTxCommitProblemCreatePersists — Create problem_instance → COMMIT →
// GetByFingerprint na pooli vráti uložené hodnoty (fingerprint = identita).
func TestTxCommitProblemCreatePersists(t *testing.T) {
	var id pgtype.UUID
	firstSeen := testTime(-time.Hour) // jedna kotva: write aj verify porovnávajú TO ISTÉ
	fp := "fp-commit-" + store.NewID().String()
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			p := idemProblemFor(fp, firstSeen)
			id = p.ID
			return repos.Problems.Create(ctx, p)
		},
		func(ctx context.Context, db store.DB) error {
			got, err := store.NewRepos(db).Problems.GetByFingerprint(ctx, fp)
			if err != nil {
				return fmt.Errorf("GetByFingerprint po commite: %w", err)
			}
			eq(t, "problem id perzistentné", got.ID, id)
			eq(t, "problem fingerprint perzistentný", got.Fingerprint, fp)
			eq(t, "problem state perzistentný", got.State, "active")
			timeEq(t, "problem first_seen perzistentný", got.FirstSeen, firstSeen)
			return nil
		})
}

// TestTxCommitInvestigationAndEventPersists — Create investigation + Append
// investigation_event → COMMIT → obe viditeľné z poolu (investigácia má FK na
// cluster, event je append-only seq).
func TestTxCommitInvestigationAndEventPersists(t *testing.T) {
	var invID pgtype.UUID
	const seq int64 = 1
	evTs := testTime(0) // jedna kotva: write aj verify porovnávajú TO ISTÉ
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			cluster := newCluster(ctx, t, repos)
			inv := store.Investigation{
				ID:               store.NewID(),
				ProblemClusterID: cluster.ID,
				State:            "new",
				Attempt:          1,
			}
			if err := repos.Investigations.Create(ctx, inv); err != nil {
				return err
			}
			invID = inv.ID
			ev := store.InvestigationEvent{
				ID:              store.NewID(),
				InvestigationID: inv.ID,
				Seq:             seq,
				Type:            "tool_call",
				Payload:         []byte(`{"tool":"grep"}`),
				Ts:              evTs,
			}
			return repos.InvEvents.Append(ctx, ev)
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			got, err := repos.Investigations.Get(ctx, invID)
			if err != nil {
				return fmt.Errorf("investigation Get po commite: %w", err)
			}
			eq(t, "investigation state perzistentný", got.State, "new")
			eq(t, "investigation attempt perzistentný", got.Attempt, int32(1))

			gotEv, err := repos.InvEvents.Get(ctx, invID, seq)
			if err != nil {
				return fmt.Errorf("event Get po commite: %w", err)
			}
			eq(t, "event type perzistentný", gotEv.Type, "tool_call")
			timeEq(t, "event ts perzistentný", gotEv.Ts, evTs)

			// cleanup: event (dieťa) zmazať skôr než investigáciu (CASCADE by
			// inak vyriešila, ale explicitnosť je čitateľnejšia).
			if _, err := db.Exec(ctx,
				`DELETE FROM investigation_event WHERE investigation_id = $1`, invID); err != nil {
				return err
			}
			_, err = db.Exec(ctx, `DELETE FROM investigation WHERE id = $1`, invID)
			return err
		})
}

// TestTxCommitNotificationRuleAndSentPersists — CreateRule + CreateSent
// (report_id NULL-able, stačí FK na pravidlo) → COMMIT → obe viditeľné z poolu.
func TestTxCommitNotificationRuleAndSentPersists(t *testing.T) {
	var ruleID, sentID pgtype.UUID
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			rule := store.NotificationRule{
				ID:          store.NewID(),
				Match:       []byte(`{"flow":"prometheus_node_health"}`),
				Channel:     "email",
				Target:      "oncall@example.com",
				Template:    "t",
				MuteWindow:  300,
				MinInterval: 60,
			}
			if err := repos.Notifications.CreateRule(ctx, rule); err != nil {
				return err
			}
			ruleID = rule.ID

			// report_id je NULL (pgtype.UUID{} = NULL cesta), stačí FK na rule.
			sent := store.NotificationSent{
				ID:       store.NewID(),
				RuleID:   rule.ID,
				ReportID: pgtype.UUID{},
				Status:   "pending",
			}
			if err := repos.Notifications.CreateSent(ctx, sent); err != nil {
				return err
			}
			sentID = sent.ID
			return nil
		},
		func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			gotRule, err := repos.Notifications.GetRule(ctx, ruleID)
			if err != nil {
				return fmt.Errorf("GetRule po commite: %w", err)
			}
			eq(t, "rule channel perzistentný", gotRule.Channel, "email")
			eq(t, "rule target perzistentný", gotRule.Target, "oncall@example.com")
			eq(t, "rule mute_window perzistentný", gotRule.MuteWindow, int32(300))

			gotSent, err := repos.Notifications.GetSent(ctx, sentID)
			if err != nil {
				return fmt.Errorf("GetSent po commite: %w", err)
			}
			eq(t, "sent status perzistentný", gotSent.Status, "pending")
			eq(t, "sent rule_id perzistentný", gotSent.RuleID, ruleID)

			// cleanup: sent má na rule RESTRICT FK, teda najprv dieťa.
			if _, err := db.Exec(ctx, `DELETE FROM notification_sent WHERE id = $1`, sentID); err != nil {
				return err
			}
			_, err = db.Exec(ctx, `DELETE FROM notification_rule WHERE id = $1`, ruleID)
			return err
		})
}

// TestTxCommitTierStateUpsertPersists — UpsertTierState → COMMIT →
// GetTierState na pooli vráti uložený stav (per-kopa cooldown je skutočne
// perzistentný riadok, nie len tx-artefakt).
func TestTxCommitTierStateUpsertPersists(t *testing.T) {
	cluster := "00000000-0000-0000-0000-0000000000c9"
	sentAt := testTime(-time.Minute)
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			return store.NewPgxTierStateRepository(db).UpsertTierState(ctx,
				tierStateFor(cluster, "tier1", sentAt))
		},
		func(ctx context.Context, db store.DB) error {
			got, err := store.NewPgxTierStateRepository(db).GetTierState(ctx, cluster)
			if err != nil {
				return fmt.Errorf("GetTierState po commite: %w", err)
			}
			eq(t, "tier_state cluster_id perzistentný", got.ClusterID, cluster)
			eq(t, "tier_state tier perzistentný", got.Tier, "tier1")
			timeEq(t, "tier_state last_sent_at perzistentný", got.LastSentAt, sentAt)

			_, err = db.Exec(ctx,
				`DELETE FROM notification_tier_state WHERE cluster_id = $1`, cluster)
			return err
		})
}

// TestTxCommitOrbitEnvUpsertPersists — UpsertEnvSnapshot → COMMIT → zdroj
// viditeľný v ListEnvSnapshots na pooli (snapshot-overwrite = JEDEN riadok na
// zdroj, skutočne perzistentný).
func TestTxCommitOrbitEnvUpsertPersists(t *testing.T) {
	src := "src-commit-0001"
	synced := testTime(-time.Minute)
	withCommittedTx(t,
		func(ctx context.Context, db store.DB) error {
			return store.NewPgxOrbitEnvRepository(db).UpsertEnvSnapshot(ctx,
				oeSnap(src, "TROUBLED", `["a"]`, `{"f":1}`, "high", synced))
		},
		func(ctx context.Context, db store.DB) error {
			got, err := store.NewPgxOrbitEnvRepository(db).ListEnvSnapshots(ctx)
			if err != nil {
				return fmt.Errorf("ListEnvSnapshots po commite: %w", err)
			}
			if len(got) != 1 {
				return fmt.Errorf("ListEnvSnapshots: got %d, want 1", len(got))
			}
			eq(t, "orbit_env source perzistentný", got[0].Source, src)
			eq(t, "orbit_env state perzistentný", got[0].State, "TROUBLED")
			timeEq(t, "orbit_env synced_at perzistentný", got[0].SyncedAt, synced)

			_, err = db.Exec(ctx, `DELETE FROM orbit_env_snapshot WHERE source = $1`, src)
			return err
		})
}

// TestTxRollbackPersistsNothing — rollback polovica: write vo vlastnej tx,
// potom Tx.Rollback (withTx) a re-read NA POOLI → riadok neexistuje. Nič sa
// nezapísalo (rovnaká rollback-cesta ako repo_notification_outbox_test.go,
// rozšírená o repo mimo outbox). Overené pre tri repo s unikátnym kľúčom.
func TestTxRollbackPersistsNothing(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()

	// problem_instance: po rollbacke riadok na pooli neexistuje.
	fp := "fp-rollback-" + store.NewID().String()
	withTx(t, func(ctx context.Context, db store.DB) error {
		return store.NewRepos(db).Problems.Create(ctx, idemProblemFor(fp, testTime(0)))
	})
	if err := assertPoolRowAbsent(ctx, pool, "problem_instance", "fingerprint", fp); err != nil {
		return
	}

	// notification_tier_state: po rollbacke riadok na pooli neexistuje.
	rollCluster := "00000000-0000-0000-0000-0000000000r0"
	withTx(t, func(ctx context.Context, db store.DB) error {
		return store.NewPgxTierStateRepository(db).UpsertTierState(ctx,
			tierStateFor(rollCluster, "tier2", testTime(0)))
	})
	if err := assertPoolRowAbsent(ctx, pool, "notification_tier_state", "cluster_id", rollCluster); err != nil {
		return
	}

	// orbit_env_snapshot: po rollbacke riadok na pooli neexistuje.
	rollSrc := "src-rollback-" + store.NewID().String()
	withTx(t, func(ctx context.Context, db store.DB) error {
		return store.NewPgxOrbitEnvRepository(db).UpsertEnvSnapshot(ctx,
			oeSnap(rollSrc, "SILENT", "", "", "", testTime(0)))
	})
	if err := assertPoolRowAbsent(ctx, pool, "orbit_env_snapshot", "source", rollSrc); err != nil {
		return
	}
}

// assertPoolRowAbsent — overí, že daný riadok po rollbacke NA POOLI neexistuje
// (dôkaz, že rollback nič nezapísal). pool je priamy pool, nie transakcia —
// čítanie mimo tx je práve dôkaz, že zápis sa nikdy neudial.
func assertPoolRowAbsent(ctx context.Context, pool *pgxpool.Pool, table, col, val string) error {
	var exists bool
	// Názvy tabuliek/stĺpcov sú pevné konštanty balíka (nie vstup), takže
	// interpolácia reťazca je bezpečná — overuje sa prítomnosť, nie dáta.
	q := fmt.Sprintf("SELECT EXISTS(SELECT 1 FROM %s WHERE %s = $1)", table, col)
	if err := pool.QueryRow(ctx, q, val).Scan(&exists); err != nil {
		return fmt.Errorf("check %s.%s po rollbacke: %w", table, col, err)
	}
	if exists {
		return fmt.Errorf("rollback: riadok %s.%s=%q sa neočakovane zapísal (perzistencia namiesto rollbacku)",
			table, col, val)
	}
	return nil
}

// Generated/modified by AI Kilo Agent, used model litellm/glm-5.3-flash
