// Chybová injektáž (fault injection) naprieč všetkými repository (krok S6,
// contingency #2, CT-2).
//
// Jediná zostávajúca medzera k cieľovej hranici pokrytia = chybová vetva
// `if err != nil { return fmt.Errorf("store:…:%w", err) }` v každej repository
// metóde berúcej ctx. Táto vetva je I/O-wrap: nastáva, keď pgx Exec/Query/Scan
// zlyhá. Harness (main_test.go) prepúšťa ctx až do pgx poola, takže ak je ctx
// ZRUŠENÝ ešte pred volaním metódy, pgx vráti context.Canceled ešte pred
// roundtripom na server — a každá taká metóda trafi svoju chybovú vetvu bez
// potreby akýchkoľvek dát v DB.
//
// Overujeme štyri veci naraz (assertCtxFaultInjected):
//
//	(a) chyba NIE JE nil — žiadny tichý úspech (ignorovanie zrušenia = defect),
//	(b) pgx zachová príčinu context.Canceled cez fmt.Errorf %w (errors.Is),
//	(c) hláška má "store:" prefix (žiadny holý wrap),
//	(d) hláška nie je prázdna.
//
// Cieľ = VÝHRADNE metódy, ktoré ešte NIESÚ 100% pokryté (derivované z
// `go tool cover -func`, filter <100%). Jednoriadkové Get/GetBy* čítače sú už
// na 100% a I/O chyby balia inak (wrapNoRows → ErrNotFound, nie "store:" wrap),
// preto do fault-injection nepatria — ich testovanie by bolo falošné zlyhanie.
//
// Nie je to vyčerpávajúca matica chýb (DB boundary pokrýva CHECK/FK/constraint
// faults, krok S1; not-found test overuje ErrNotFound): jeden realistický bod
// na metódu — zrušený kontext — ktorý trafí práve I/O-wrap vetvu.
//
// REJECT-THE-METRIC: metódy, ktoré short-circuitujú pred DB (limit <= 0,
// neplatný enum stav, prázdne okno), voláme s parametrami, ktoré DB cestu
// dosiahnu; ak short-circuit pretrváva, prípad vypustíme (nižšie).
//
// Parallel-safe: každé volanie dostane vlastný zrušený child ctx (žiadny zápis
// do DB, pgx bails pred vykonaním príkazu), takže žiadne zdieľané riadky ani
// bočné efekty — beží vedľa CRUD/not-found/error-injection testov.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// assertCtxFaultInjected — overí fault-injection cez zrušený kontext: existencia
// chyby, zachovaná príčina (context.Canceled prejde cez wrap), "store:" prefix
// a neprázdny text. Štyri tvrdenia naraz; padne, ak by store pridával vlastný
// sentinel tam, kde stačí zabaliť, alebo ak by ctx ignoroval.
func assertCtxFaultInjected(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: nameraná nil — metóda ignorovala zrušený kontext (tichý úspech = defect)", label)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%s: príčina context.Canceled sa nestratila cez wrap: %v", label, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "store:") {
		t.Fatalf("%s: chyba nemá prefix \"store:\": %v", label, err)
	}
	if strings.TrimSpace(err.Error()) == "" {
		t.Fatalf("%s: prázdna hláška chyby", label)
	}
}

// faultCase — jeden prípad fault-injection: meno (pre subtest) a closure, ktorá
// zavolá repository metódu s dodaným ctx. ctx je už zrušený (volajúci ho
// zrušil pred volaním), takže metóda musí trafiť I/O-wrap vetvu.
type faultCase struct {
	name string
	fn   func(ctx context.Context) error
}

// TestFaultInjectionCtxCancelled — zruší ctx pred každou repository metódou
// berúcou ctx, ktorá ešte nie je 100% pokrytá, a overí, že pgx I/O-wrap vetva
// zachová context.Canceled cez "store:" wrap. Parametre sú minimálne, ale
// dosiahnuteľné do DB (limit > 0, prázdne voliteľné filtre, nil kurzor, platný
// enum) — metódy tak nedostanú šancu short-circuitnúť pred pgx.
func TestFaultInjectionCtxCancelled(t *testing.T) {
	pool := requirePool(t)
	r := store.NewRepos(pool)

	cases := []faultCase{
		// --- E-01 orbit_event ---
		{"events.create", func(ctx context.Context) error {
			// DedupHash je NOT NULL + UNIQUE, overený pred DB (hlasná chyba
			// volajúceho, nie tichý kolízny zához) — dáme platný, aby sa
			// prejavil I/O-wrap (REJECT-THE-METRIC).
			_, err := r.Events.Create(ctx, store.OrbitEvent{DedupHash: "fault-" + store.NewID().String()})
			return err
		}},
		{"events.list_recent", func(ctx context.Context) error {
			_, err := r.Events.ListRecent(ctx, 1)
			return err
		}},
		{"events.delete_older_than", func(ctx context.Context) error {
			_, err := r.Events.DeleteOlderThan(ctx, time.Time{}, 1)
			return err
		}},
		{"events.delete", func(ctx context.Context) error {
			return r.Events.Delete(ctx, store.NewID())
		}},
		{"events.fingerprint_stats", func(ctx context.Context) error {
			// FlowFingerprintStatsRepository je samostatné rozhrnie (requirement)
			// nie EventRepository — voláme cez konkrétnu implementáciu.
			_, err := store.NewPgxEventRepository(pool).FingerprintStats(ctx, "flow", time.Time{}, time.Time{})
			return err
		}},

		// --- E-02 problem_instance ---
		{"problems.create", func(ctx context.Context) error {
			return r.Problems.Create(ctx, store.ProblemInstance{})
		}},
		{"problems.update", func(ctx context.Context) error {
			return r.Problems.Update(ctx, store.ProblemInstance{})
		}},
		{"problems.delete", func(ctx context.Context) error {
			return r.Problems.Delete(ctx, store.NewID())
		}},
		{"problems.list_by_state", func(ctx context.Context) error {
			_, err := r.Problems.ListByState(ctx, "active", 1)
			return err
		}},
		{"problems.list_by_states", func(ctx context.Context) error {
			_, err := r.Problems.ListByStates(ctx, []string{"active"}, 1)
			return err
		}},
		{"problems.update_state", func(ctx context.Context) error {
			return r.Problems.UpdateState(ctx, store.NewID(), "active")
		}},
		{"problems.list_lifecycle_sweep_candidates", func(ctx context.Context) error {
			_, err := r.Problems.ListLifecycleSweepCandidates(ctx, time.Now(), 7*24*time.Hour)
			return err
		}},
		{"problems.list_percentile_base", func(ctx context.Context) error {
			_, err := r.Problems.ListPercentileBase(ctx, time.Now())
			return err
		}},
		{"problems.update_priority_score", func(ctx context.Context) error {
			return r.Problems.UpdatePriorityScore(ctx, store.NewID(), 0.5)
		}},
		{"problems.count_queue", func(ctx context.Context) error {
			_, err := r.Problems.CountQueue(ctx)
			return err
		}},
		{"problems.list_queue_oldest", func(ctx context.Context) error {
			_, err := r.Problems.ListQueueOldest(ctx, 1)
			return err
		}},
		{"problems.count_created_between", func(ctx context.Context) error {
			// Polootvorené okno MUSÍ byť nenulové (to.After(from)), inak
			// metóda short-circuitne pred DB (REJECT-THE-METRIC).
			_, err := r.Problems.CountCreatedBetween(ctx, time.Now().Add(-time.Hour), time.Now())
			return err
		}},
		{"problems.list_problems", func(ctx context.Context) error {
			// ListProblems je requirement read rozšírenie, nie ProblemRepository.
			_, err := store.NewPgxProblemRepository(pool).ListProblems(ctx, store.ProblemQuery{Limit: 1})
			return err
		}},

		// --- E-03 problem_cluster ---
		{"clusters.create", func(ctx context.Context) error {
			return r.Clusters.Create(ctx, store.ProblemCluster{})
		}},
		{"clusters.update", func(ctx context.Context) error {
			return r.Clusters.Update(ctx, store.ProblemCluster{})
		}},
		{"clusters.delete", func(ctx context.Context) error {
			return r.Clusters.Delete(ctx, store.NewID())
		}},
		{"clusters.list", func(ctx context.Context) error {
			_, err := r.Clusters.List(ctx, 1)
			return err
		}},
		{"clusters.add_member", func(ctx context.Context) error {
			return r.Clusters.AddMember(ctx, store.ClusterMember{})
		}},
		{"clusters.remove_member", func(ctx context.Context) error {
			return r.Clusters.RemoveMember(ctx, store.NewID(), store.NewID())
		}},
		{"clusters.list_members", func(ctx context.Context) error {
			_, err := r.Clusters.ListMembers(ctx, store.NewID())
			return err
		}},
		{"clusters.list_clusters_for_instance", func(ctx context.Context) error {
			_, err := r.Clusters.ListClustersForInstance(ctx, store.NewID(), 1)
			return err
		}},
		{"clusters.member_count", func(ctx context.Context) error {
			_, err := r.Clusters.MemberCount(ctx, store.NewID())
			return err
		}},

		// --- E-04 investigation ---
		{"investigations.create", func(ctx context.Context) error {
			return r.Investigations.Create(ctx, store.Investigation{})
		}},
		{"investigations.update", func(ctx context.Context) error {
			return r.Investigations.Update(ctx, store.Investigation{})
		}},
		{"investigations.delete", func(ctx context.Context) error {
			return r.Investigations.Delete(ctx, store.NewID())
		}},
		{"investigations.list_by_cluster", func(ctx context.Context) error {
			_, err := r.Investigations.ListByCluster(ctx, store.NewID(), 1)
			return err
		}},
		{"investigations.list_by_state", func(ctx context.Context) error {
			_, err := r.Investigations.ListByState(ctx, "active", 1)
			return err
		}},
		{"investigations.list_investigations", func(ctx context.Context) error {
			// ListInvestigations je requirement read rozšírenie, nie InvestigationRepository.
			_, err := store.NewPgxInvestigationRepository(pool).ListInvestigations(ctx, store.InvestigationQuery{Limit: 1})
			return err
		}},

		// --- E-04 investigation_event ---
		{"inv_events.append", func(ctx context.Context) error {
			return r.InvEvents.Append(ctx, store.InvestigationEvent{})
		}},
		{"inv_events.list_after", func(ctx context.Context) error {
			_, err := r.InvEvents.ListAfter(ctx, store.NewID(), 0, 1)
			return err
		}},
		{"inv_events.last_seq", func(ctx context.Context) error {
			_, err := r.InvEvents.LastSeq(ctx, store.NewID())
			return err
		}},
		{"inv_events.delete_by_investigation", func(ctx context.Context) error {
			_, err := r.InvEvents.DeleteByInvestigation(ctx, store.NewID())
			return err
		}},

		// --- E-05 evidence ---
		{"evidence.create", func(ctx context.Context) error {
			return r.Evidence.Create(ctx, store.Evidence{})
		}},
		{"evidence.list_by_investigation", func(ctx context.Context) error {
			_, err := r.Evidence.ListByInvestigation(ctx, store.NewID())
			return err
		}},
		{"evidence.delete", func(ctx context.Context) error {
			return r.Evidence.Delete(ctx, store.NewID())
		}},
		{"evidence.delete_older_than", func(ctx context.Context) error {
			_, err := r.Evidence.DeleteOlderThan(ctx, time.Time{}, 1)
			return err
		}},
		{"evidence.materialize_excerpts", func(ctx context.Context) error {
			_, err := r.Evidence.MaterializeExcerpts(ctx, store.NewID())
			return err
		}},

		// --- E-06 hypothesis ---
		{"hypotheses.create", func(ctx context.Context) error {
			return r.Hypotheses.Create(ctx, store.Hypothesis{})
		}},
		{"hypotheses.update", func(ctx context.Context) error {
			return r.Hypotheses.Update(ctx, store.Hypothesis{})
		}},
		{"hypotheses.delete", func(ctx context.Context) error {
			return r.Hypotheses.Delete(ctx, store.NewID())
		}},
		{"hypotheses.list_by_investigation", func(ctx context.Context) error {
			_, err := r.Hypotheses.ListByInvestigation(ctx, store.NewID())
			return err
		}},

		// --- E-07 report ---
		{"reports.create", func(ctx context.Context) error {
			return r.Reports.Create(ctx, store.Report{})
		}},
		{"reports.update", func(ctx context.Context) error {
			return r.Reports.Update(ctx, store.Report{})
		}},
		{"reports.delete", func(ctx context.Context) error {
			return r.Reports.Delete(ctx, store.NewID())
		}},
		{"reports.list", func(ctx context.Context) error {
			_, err := r.Reports.List(ctx, 1)
			return err
		}},

		// --- E-08 investigation_feedback ---
		{"feedback.create", func(ctx context.Context) error {
			return r.Feedback.Create(ctx, store.InvestigationFeedback{})
		}},
		{"feedback.update", func(ctx context.Context) error {
			return r.Feedback.Update(ctx, store.InvestigationFeedback{})
		}},
		{"feedback.delete", func(ctx context.Context) error {
			return r.Feedback.Delete(ctx, store.NewID())
		}},
		{"feedback.list_by_investigation", func(ctx context.Context) error {
			_, err := r.Feedback.ListByInvestigation(ctx, store.NewID())
			return err
		}},

		// --- E-09 known_pattern ---
		{"known_patterns.create", func(ctx context.Context) error {
			return r.KnownPatterns.Create(ctx, store.KnownPattern{})
		}},
		{"known_patterns.update", func(ctx context.Context) error {
			return r.KnownPatterns.Update(ctx, store.KnownPattern{})
		}},
		{"known_patterns.activate", func(ctx context.Context) error {
			return r.KnownPatterns.Activate(ctx, store.NewID(), "user")
		}},
		{"known_patterns.deactivate", func(ctx context.Context) error {
			return r.KnownPatterns.Deactivate(ctx, store.NewID())
		}},
		{"known_patterns.delete", func(ctx context.Context) error {
			return r.KnownPatterns.Delete(ctx, store.NewID())
		}},
		{"known_patterns.list", func(ctx context.Context) error {
			_, err := r.KnownPatterns.List(ctx, false, 1)
			return err
		}},

		// --- E-10 acknowledgement ---
		{"acks.create", func(ctx context.Context) error {
			return r.Acks.Create(ctx, store.Acknowledgement{})
		}},
		{"acks.list_active", func(ctx context.Context) error {
			_, err := r.Acks.ListActive(ctx, time.Now(), 1)
			return err
		}},
		{"acks.delete", func(ctx context.Context) error {
			return r.Acks.Delete(ctx, store.NewID())
		}},
		{"acks.delete_expired", func(ctx context.Context) error {
			_, err := r.Acks.DeleteExpired(ctx, time.Now())
			return err
		}},

		// --- E-11 ingest_source ---
		{"ingest.create", func(ctx context.Context) error {
			return r.IngestSources.Create(ctx, store.IngestSource{})
		}},
		{"ingest.update", func(ctx context.Context) error {
			return r.IngestSources.Update(ctx, store.IngestSource{})
		}},
		{"ingest.advance_watermark", func(ctx context.Context) error {
			return r.IngestSources.AdvanceWatermark(ctx, "src-"+store.NewID().String(), time.Now(), time.Now())
		}},
		{"ingest.delete", func(ctx context.Context) error {
			return r.IngestSources.Delete(ctx, "src-"+store.NewID().String())
		}},
		{"ingest.list", func(ctx context.Context) error {
			_, err := r.IngestSources.List(ctx)
			return err
		}},

		// --- E-12 notification_rule / notification_sent ---
		{"notifications.create_rule", func(ctx context.Context) error {
			return r.Notifications.CreateRule(ctx, store.NotificationRule{})
		}},
		{"notifications.update_rule", func(ctx context.Context) error {
			return r.Notifications.UpdateRule(ctx, store.NotificationRule{})
		}},
		{"notifications.delete_rule", func(ctx context.Context) error {
			return r.Notifications.DeleteRule(ctx, store.NewID())
		}},
		{"notifications.list_rules", func(ctx context.Context) error {
			_, err := r.Notifications.ListRules(ctx, 1)
			return err
		}},
		{"notifications.create_sent", func(ctx context.Context) error {
			return r.Notifications.CreateSent(ctx, store.NotificationSent{})
		}},
		{"notifications.update_sent_status", func(ctx context.Context) error {
			return r.Notifications.UpdateSentStatus(ctx, store.NewID(), "sent", pgtype.Timestamptz{})
		}},
		{"notifications.list_sent_by_rule", func(ctx context.Context) error {
			_, err := r.Notifications.ListSentByRule(ctx, store.NewID(), 1)
			return err
		}},
		{"notifications.last_sent_for_rule_cluster", func(ctx context.Context) error {
			_, _, err := r.Notifications.LastSentForRuleCluster(ctx, store.NewID(), store.NewID())
			return err
		}},

		// --- 000023 notification_outbox ---
		{"outbox.insert", func(ctx context.Context) error {
			_, err := r.Outbox.InsertOutbox(ctx, store.OutboxRecord{})
			return err
		}},
		{"outbox.due", func(ctx context.Context) error {
			_, err := r.Outbox.DueOutbox(ctx, time.Now(), 1)
			return err
		}},
		{"outbox.record_attempt", func(ctx context.Context) error {
			return r.Outbox.RecordOutboxAttempt(ctx, store.NewID(), 1, time.Now(), time.Now(), "e")
		}},
		{"outbox.mark_delivered", func(ctx context.Context) error {
			return r.Outbox.MarkOutboxDelivered(ctx, store.NewID(), time.Now())
		}},
		{"outbox.depth", func(ctx context.Context) error {
			_, err := r.Outbox.OutboxDepth(ctx)
			return err
		}},
		{"outbox.oldest_pending", func(ctx context.Context) error {
			_, err := r.Outbox.OldestPendingSeconds(ctx, time.Now())
			return err
		}},

		// --- audit_log ---
		{"audit.create", func(ctx context.Context) error {
			return r.Audit.Create(ctx, store.AuditLog{})
		}},
		{"audit.list_by_subject", func(ctx context.Context) error {
			_, err := r.Audit.ListBySubject(ctx, "subj", 1)
			return err
		}},
		{"audit.list_recent", func(ctx context.Context) error {
			_, err := r.Audit.ListRecent(ctx, 1, nil)
			return err
		}},

		// --- idempotency_key ---
		{"idempotency.claim", func(ctx context.Context) error {
			_, err := r.Idempotency.Claim(ctx, store.IdempotencyKey{})
			return err
		}},
		{"idempotency.try_claim", func(ctx context.Context) error {
			_, err := r.Idempotency.TryClaim(ctx, "k", "s", "e", time.Minute)
			return err
		}},
		{"idempotency.set_response", func(ctx context.Context) error {
			return r.Idempotency.SetResponse(ctx, "k", "s", "h")
		}},
		{"idempotency.delete", func(ctx context.Context) error {
			return r.Idempotency.Delete(ctx, "k", "s")
		}},
		{"idempotency.delete_expired", func(ctx context.Context) error {
			_, err := r.Idempotency.DeleteExpired(ctx, time.Now())
			return err
		}},

		// --- dead_letter ---
		{"dead_letters.create", func(ctx context.Context) error {
			return r.DeadLetters.Create(ctx, store.DeadLetter{})
		}},
		{"dead_letters.update_attempts", func(ctx context.Context) error {
			return r.DeadLetters.UpdateAttempts(ctx, store.NewID(), 1, "r")
		}},
		{"dead_letters.list_recent", func(ctx context.Context) error {
			_, err := r.DeadLetters.ListRecent(ctx, 1)
			return err
		}},
		{"dead_letters.delete", func(ctx context.Context) error {
			return r.DeadLetters.Delete(ctx, store.NewID())
		}},

		// --- 000020 orbit_env_snapshot ---
		{"orbit.upsert_env_snapshot", func(ctx context.Context) error {
			// State je enum NOISY|TROUBLED|SILENT overovaný pred DB — nula by
			// short-circuitla inou chybou; dáme platnú hodnotu, aby sa prejavil
			// práve I/O-wrap (REJECT-THE-METRIC).
			return r.OrbitEnv.UpsertEnvSnapshot(ctx, store.OrbitEnvSnapshot{State: "NOISY", Source: "fault-src-" + store.NewID().String()})
		}},
		{"orbit.list_env_snapshots", func(ctx context.Context) error {
			_, err := r.OrbitEnv.ListEnvSnapshots(ctx)
			return err
		}},

		// --- requirement stats reader ---
		{"stats.verdict_stats_by_day", func(ctx context.Context) error {
			_, err := r.Stats.VerdictStatsByDay(ctx, time.Now().Add(-time.Hour), time.Now())
			return err
		}},
		{"stats.token_cost_by_day", func(ctx context.Context) error {
			_, err := r.Stats.TokenCostByDay(ctx, time.Now().Add(-time.Hour), time.Now())
			return err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // injektáž: ctx zrušený ešte pred volaním → pgx I/O-wrap
			assertCtxFaultInjected(t, tc.name, tc.fn(ctx))
		})
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: problems.list_lifecycle_sweep_candidates fault-injection call — resolveAfter parameter)
// Generated/modified by AI Kilo Agent, used model litellm/ornith-1.5
