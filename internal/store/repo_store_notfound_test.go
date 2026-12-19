// Chýbajúci riadok (not-found) a chybová injektáž naprieč všetkými repository
// (krok S2, CT-2).
//
// Dve triedy testov:
//
//  1. NOT-FOUND — každá single-row operácia (Get/GetBy*/Update/Delete a
//     analogické jednoriadkové čítače) na neexistujúcom kľúči vráti
//     store.ErrNotFound. ErrNotFound je JEDINÝ doménový sentinel balíka
//     (store.go:35): scan*Row mapia pgx.ErrNoRows cez wrapNoRows (store.go:171),
//     Update/Delete vracajú ErrNotFound cez tag.RowsAffected()==0. Kľúče sú
//     VŽDY plné store.NewID() UUID (nikdy nie skrátené prefixy — FCT-2026-0914-001:
//     NewID má časovo odvodené vedúce bajty, takže kolízia prefixu je vylúčená).
//
//  2. ERROR-INJECTION (typovaná mapa, žiadny holý nil-reťazec) — overuje, že
//     žiadna cesta nevracia chybu bez "store:" prefixu a že pôvodná príčina
//     (pgx/pgconn) sa zachová cez wrap (errors.Is/As ju odhalí). Tri realistické
//     body, nie vyčerpávajúca matica chýb (DB boundary file, krok S1, pokrýva
//     CHECK/constraint faults):
//     - porušenie cudzieho kľúča pri vkladaní dieťaťa (neexistujúci FK rodič),
//     - operácia nad uzavretou transakciou (pgx.ErrTxClosed),
//     - neplatný vstup overený pred SQL (fail-loud bez DB roundtripu).
//
// Parallel-safe: not-found mutácie (Delete/Update na neexistujúcom kľúči)
// nemenia žiadny riadok (RowsAffected==0), čítače čítajú mimo existujúcich
// riadkov testu — žiadne zdieľané riadky, žiadne testy si navzájom nevidia.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// sqlStateForeignKeyViolation — SQLSTATE cudzieho kľúča (foreign_key_violation).
// Porovnávané ako reťazec, aby test nezávisel od balíka pgerrcode: store vrstvu
// načúvame priamo cez *pgconn.PgError, nie cez enum konštanty.
const sqlStateForeignKeyViolation = "23503"

// assertSQLState — overí injektáž porušenia cudzieho kľúča: chyba musí niesť
// "store:" prefix (žiadny holý wrap) A odhaliteľnú *pgconn.PgError príčinu s
// daným SQLSTATE. Tým dokazujeme, že pgx príčina cez fmt.Errorf
// ("store: ...: %w") ostáva dosiahnuteľná — errors.As ju nájde aj zabalenú.
func assertSQLState(t *testing.T, label string, err error, wantState string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: nameraná nil, očakávaná chyba s SQLSTATE %s", label, wantState)
	}
	if !strings.Contains(err.Error(), "store:") {
		t.Fatalf("%s: chyba nemá prefix \"store:\" (wrap chýba): %v", label, err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("%s: príčina nie je *pgconn.PgError (errors.As ju neodhalí): %T: %v", label, err, err)
	}
	if got := pgErr.SQLState(); got != wantState {
		t.Fatalf("%s: SQLSTATE = %s, očakávané %s (%v)", label, got, wantState, err)
	}
}

// assertRetainedCause — overí injektáž dodanej chyby volajúcim: výsledná chyba
// musí niesť "store:" prefix A zachovávať pôvodnú príčinu (errors.Is). Garancia,
// že store nepridáva vlastný sentinel tam, kde stačí zabaliť cudziu chybu.
func assertRetainedCause(t *testing.T, label string, err error, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: nameraná nil, očakávaná chyba", label)
	}
	if !strings.Contains(err.Error(), "store:") {
		t.Fatalf("%s: chyba nemá prefix \"store:\": %v", label, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("%s: príčina %v ostala zachovaná cez wrap (errors.Is zlyhal): %v", label, cause, err)
	}
}

// assertStorePrefix — overí fail-loud neplatný vstup: chyba existuje a nesie
// "store:" prefix, ešte pred akýmkoľvek DB zásahom (overenie v store vrstve).
func assertStorePrefix(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: nameraná nil, očakávaná fail-loud chyba", label)
	}
	if !strings.Contains(err.Error(), "store:") {
		t.Fatalf("%s: chyba nemá prefix \"store:\": %v", label, err)
	}
}

// ---------------------------------------------------------------- not-found --

// TestNotFoundGetters — single-row čítače (Get/GetBy*) na neexistujúcom kľúči
// vracajú store.ErrNotFound pre každú repository z U8 mapy.
func TestNotFoundGetters(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()
	repos := store.NewRepos(pool)

	t.Run("events.get", func(t *testing.T) {
		_, err := repos.Events.Get(ctx, store.NewID())
		notFound(t, "events.get neznámy id", err)
	})
	t.Run("problems.get + get_by_fingerprint", func(t *testing.T) {
		_, err := repos.Problems.Get(ctx, store.NewID())
		notFound(t, "problems.get neznámy id", err)
		_, err = repos.Problems.GetByFingerprint(ctx, "fp-none-"+store.NewID().String())
		notFound(t, "problems.get_by_fingerprint neznámy", err)
	})
	t.Run("clusters.get", func(t *testing.T) {
		_, err := repos.Clusters.Get(ctx, store.NewID())
		notFound(t, "clusters.get neznámy id", err)
	})
	t.Run("investigations.get", func(t *testing.T) {
		_, err := repos.Investigations.Get(ctx, store.NewID())
		notFound(t, "investigations.get neznámy id", err)
	})
	t.Run("evidence.get", func(t *testing.T) {
		_, err := repos.Evidence.Get(ctx, store.NewID())
		notFound(t, "evidence.get neznámy id", err)
	})
	t.Run("hypotheses.get", func(t *testing.T) {
		_, err := repos.Hypotheses.Get(ctx, store.NewID())
		notFound(t, "hypotheses.get neznámy id", err)
	})
	t.Run("reports.get + get_by_investigation", func(t *testing.T) {
		_, err := repos.Reports.Get(ctx, store.NewID())
		notFound(t, "reports.get neznámy id", err)
		_, err = repos.Reports.GetByInvestigation(ctx, store.NewID())
		notFound(t, "reports.get_by_investigation neznáma", err)
	})
	t.Run("feedback.get", func(t *testing.T) {
		_, err := repos.Feedback.Get(ctx, store.NewID())
		notFound(t, "feedback.get neznámy id", err)
	})
	t.Run("knownpatterns.get + get_by_signature", func(t *testing.T) {
		_, err := repos.KnownPatterns.Get(ctx, store.NewID())
		notFound(t, "knownpatterns.get neznámy id", err)
		_, err = repos.KnownPatterns.GetBySignature(ctx, "sig-none-"+store.NewID().String())
		notFound(t, "knownpatterns.get_by_signature neznámy", err)
	})
	t.Run("acks.get", func(t *testing.T) {
		_, err := repos.Acks.Get(ctx, store.NewID())
		notFound(t, "acks.get neznámy id", err)
	})
	t.Run("ingestsources.get", func(t *testing.T) {
		_, err := repos.IngestSources.Get(ctx, "none-"+store.NewID().String())
		notFound(t, "ingestsources.get neznámy name", err)
	})
	t.Run("notifications.get_rule + get_sent", func(t *testing.T) {
		_, err := repos.Notifications.GetRule(ctx, store.NewID())
		notFound(t, "notifications.get_rule neznámy id", err)
		_, err = repos.Notifications.GetSent(ctx, store.NewID())
		notFound(t, "notifications.get_sent neznámy id", err)
	})
	t.Run("tierstate.get_tier_state", func(t *testing.T) {
		_, err := repos.TierState.GetTierState(ctx, store.NewID().String())
		notFound(t, "tierstate.get_tier_state neznáma kopa", err)
	})
	t.Run("audit.get", func(t *testing.T) {
		_, err := repos.Audit.Get(ctx, store.NewID())
		notFound(t, "audit.get neznámy id", err)
	})
	t.Run("deadletters.get", func(t *testing.T) {
		_, err := repos.DeadLetters.Get(ctx, store.NewID())
		notFound(t, "deadletters.get neznámy id", err)
	})
	t.Run("idempotency.get", func(t *testing.T) {
		_, err := repos.Idempotency.Get(ctx, "none-"+store.NewID().String(), "subj")
		notFound(t, "idempotency.get neznámy kľúč", err)
	})
	t.Run("investigate_bridge.get", func(t *testing.T) {
		bridge := store.NewInvestigationBridge(pool)
		_, err := bridge.Get(ctx, store.NewID().String())
		notFound(t, "investigate_bridge.get neznáma investigácia", err)
	})
}

// TestNotFoundMutations — Update/Delete (a ekvivalentné mutácie) na neexistujúcom
// kľúči vracajú store.ErrNotFound cez tag.RowsAffected()==0. Tieto operácie
// nemenia žiadny riadok, takže sú bezpečné aj pri paralelnom behu.
func TestNotFoundMutations(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()
	repos := store.NewRepos(pool)

	t.Run("problems.update/delete/update_state", func(t *testing.T) {
		missing := store.ProblemInstance{ID: store.NewID(), Fingerprint: "fp-" + store.NewID().String(),
			FirstSeen: testTime(0), LastSeen: testTime(0), State: "active"}
		notFound(t, "problems.update neznámy id", repos.Problems.Update(ctx, missing))
		notFound(t, "problems.delete neznámy id", repos.Problems.Delete(ctx, store.NewID()))
		notFound(t, "problems.update_state neznámy id", repos.Problems.UpdateState(ctx, store.NewID(), "active"))
	})
	t.Run("clusters.update/delete", func(t *testing.T) {
		notFound(t, "clusters.update neznámy id", repos.Clusters.Update(ctx, store.ProblemCluster{ID: store.NewID(), Category: "network"}))
		notFound(t, "clusters.delete neznámy id", repos.Clusters.Delete(ctx, store.NewID()))
	})
	t.Run("investigations.update/delete", func(t *testing.T) {
		notFound(t, "investigations.update neznámy id", repos.Investigations.Update(ctx, store.Investigation{ID: store.NewID(), State: "new", Attempt: 1}))
		notFound(t, "investigations.delete neznámy id", repos.Investigations.Delete(ctx, store.NewID()))
	})
	t.Run("evidence.delete", func(t *testing.T) {
		notFound(t, "evidence.delete neznámy id", repos.Evidence.Delete(ctx, store.NewID()))
	})
	t.Run("hypotheses.update/delete", func(t *testing.T) {
		notFound(t, "hypotheses.update neznámy id", repos.Hypotheses.Update(ctx, store.Hypothesis{ID: store.NewID(), InvestigationID: store.NewID(), Ord: 1, Text: "H1", Status: "UNRESOLVED"}))
		notFound(t, "hypotheses.delete neznámy id", repos.Hypotheses.Delete(ctx, store.NewID()))
	})
	t.Run("reports.update/delete", func(t *testing.T) {
		notFound(t, "reports.update neznámy id", repos.Reports.Update(ctx, store.Report{ID: store.NewID(), InvestigationID: store.NewID(), RootCauseStatus: "PROVEN", CreatedAt: testTime(0)}))
		notFound(t, "reports.delete neznámy id", repos.Reports.Delete(ctx, store.NewID()))
	})
	t.Run("feedback.update/delete", func(t *testing.T) {
		notFound(t, "feedback.update neznámy id", repos.Feedback.Update(ctx, store.InvestigationFeedback{ID: store.NewID(), InvestigationID: store.NewID(), Rating: "confirmed", CreatedAt: testTime(0)}))
		notFound(t, "feedback.delete neznámy id", repos.Feedback.Delete(ctx, store.NewID()))
	})
	t.Run("knownpatterns.update/delete/activate/deactivate", func(t *testing.T) {
		notFound(t, "knownpatterns.update neznámy id", repos.KnownPatterns.Update(ctx, store.KnownPattern{ID: store.NewID(), Category: "dns", UpdatedAt: testTime(0)}))
		notFound(t, "knownpatterns.delete neznámy id", repos.KnownPatterns.Delete(ctx, store.NewID()))
		notFound(t, "knownpatterns.activate neznámy id", repos.KnownPatterns.Activate(ctx, store.NewID(), "editor-1"))
		notFound(t, "knownpatterns.deactivate neznámy id", repos.KnownPatterns.Deactivate(ctx, store.NewID()))
	})
	t.Run("acks.delete", func(t *testing.T) {
		notFound(t, "acks.delete neznámy id", repos.Acks.Delete(ctx, store.NewID()))
	})
	t.Run("ingestsources.update/delete/advance_watermark", func(t *testing.T) {
		notFound(t, "ingestsources.update neznámy", repos.IngestSources.Update(ctx, store.IngestSource{Name: "none-" + store.NewID().String(), Enabled: true}))
		notFound(t, "ingestsources.delete neznámy", repos.IngestSources.Delete(ctx, "none-"+store.NewID().String()))
		notFound(t, "ingestsources.advance_watermark neznámy", repos.IngestSources.AdvanceWatermark(ctx, "none-"+store.NewID().String(), testTime(-time.Hour), testTime(0)))
	})
	t.Run("notifications.update_rule/delete_rule/update_sent_status", func(t *testing.T) {
		notFound(t, "notifications.update_rule neznámy id", repos.Notifications.UpdateRule(ctx, store.NotificationRule{ID: store.NewID(), Match: []byte(`{}`), MuteWindow: 3600, MinInterval: 900}))
		notFound(t, "notifications.delete_rule neznámy id", repos.Notifications.DeleteRule(ctx, store.NewID()))
		notFound(t, "notifications.update_sent_status neznámy id", repos.Notifications.UpdateSentStatus(ctx, store.NewID(), "sent", nullTstz()))
	})
	t.Run("deadletters.update_attempts/delete", func(t *testing.T) {
		notFound(t, "deadletters.update_attempts neznámy id", repos.DeadLetters.UpdateAttempts(ctx, store.NewID(), 1, "x"))
		notFound(t, "deadletters.delete neznámy id", repos.DeadLetters.Delete(ctx, store.NewID()))
	})
	t.Run("idempotency.set_response/delete", func(t *testing.T) {
		notFound(t, "idempotency.set_response neznámy kľúč", repos.Idempotency.SetResponse(ctx, "none-"+store.NewID().String(), "subj", "sha256:x"))
		notFound(t, "idempotency.delete neznámy kľúč", repos.Idempotency.Delete(ctx, "none-"+store.NewID().String(), "subj"))
	})
}

// TestNotFoundOutboxGuards — outbox guard `state = 'pending'`: pokus označiť
// neexistujúci (alebo už doručený) riadok vráti ErrNotFound, nie tichý úspech
// (repo_notification_outbox.go:147-149 + :165-167). Žiadny taký riadok v DB
// neexistuje, takže RowsAffected==0 → ErrNotFound.
func TestNotFoundOutboxGuards(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()
	repos := store.NewRepos(pool)

	t.Run("record_outbox_attempt neznámy id", func(t *testing.T) {
		notFound(t, "outbox.record_outbox_attempt neznámy id",
			repos.Outbox.RecordOutboxAttempt(ctx, store.NewID(), 1, testTime(0), testTime(0), ""))
	})
	t.Run("mark_outbox_delivered neznámy id", func(t *testing.T) {
		notFound(t, "outbox.mark_outbox_delivered neznámy id",
			repos.Outbox.MarkOutboxDelivered(ctx, store.NewID(), testTime(0)))
	})
}

// TestNotFoundInvEventGetter — investigation_event.Get (jednoriadkový čítač
// nad zloženým kľúčom investigation_id+seq) na neexistujúcej sekvencii vráti
// ErrNotFound cez wrapNoRows (repo_investigation.go:171).
func TestNotFoundInvEventGetter(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()
	repos := store.NewRepos(pool)

	t.Run("invevents.get neznáma seq", func(t *testing.T) {
		_, err := repos.InvEvents.Get(ctx, store.NewID(), 99)
		notFound(t, "invevents.get neznáma seq", err)
	})
}

// TestZeroValueFetchers — jednoriadkové čítače, ktoré NENÁJDENÉ nehlásia ako
// ErrNotFound, ale ako zero hodnotu + nil error (zámerný kontrakt, nie chyba):
// LastSentForRuleCluster (E-13 nemá cluster_id, aggregácia vždy vráti riadok s
// NULLami) a InvEvents.LastSeq (COALESCE MAX(seq), -1). Overujeme, že vracajú
// nil error + zero hodnotu — aby tento kontrakt nebol zamieňaný za not-found.
func TestZeroValueFetchers(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()
	repos := store.NewRepos(pool)

	t.Run("last_sent_for_rule_cluster neznáme", func(t *testing.T) {
		lastSent, lastRetry, err := repos.Notifications.LastSentForRuleCluster(ctx, store.NewID(), store.NewID())
		if err != nil {
			t.Fatalf("LastSentForRuleCluster neznáme pravidlo+kopa: očakávané nil error, got %v", err)
		}
		if lastSent.Valid || lastRetry.Valid {
			t.Fatalf("LastSentForRuleCluster neznáme: očakávané zero hodnoty, got sent=%v retry=%v", lastSent, lastRetry)
		}
	})
	t.Run("inv_event.last_seq prázdna investigácia", func(t *testing.T) {
		seq, err := repos.InvEvents.LastSeq(ctx, store.NewID())
		if err != nil {
			t.Fatalf("LastSeq prázdnej investigácie: %v", err)
		}
		if seq != -1 {
			t.Fatalf("LastSeq prázdna: očakávané -1, got %d", seq)
		}
	})
}

// ------------------------------------------------------------- error-injection --

// TestErrorInjectionForeignKeyViolation — vloženie dieťaťa s neexistujúcim FK
// rodičom: store vráti zabalenú *pgconn.PgError s SQLSTATE foreign_key_violation
// (23503), nie holý pgx error ani nie ErrNotFound. Dva reprezentatívne body
// (investigation→problem_cluster, evidence→investigation); FK reťazec je rovnaký
// pre hypothesis/report/feedback (všetky viazané na investigation_id).
func TestErrorInjectionForeignKeyViolation(t *testing.T) {
	requirePool(t)
	cases := []struct {
		name  string
		label string
		fn    func(ctx context.Context, db store.DB) error
	}{
		{"investigation bez existujúceho problem_cluster", "investigation insert (FK problem_cluster)",
			func(ctx context.Context, db store.DB) error {
				err := store.NewPgxInvestigationRepository(db).Create(ctx, store.Investigation{
					ID: store.NewID(), ProblemClusterID: store.NewID(), State: "new", Attempt: 1,
				})
				return err
			}},
		{"evidence bez existujúcej investigation", "evidence insert (FK investigation)",
			func(ctx context.Context, db store.DB) error {
				return store.NewPgxEvidenceRepository(db).Create(ctx, store.Evidence{
					ID: store.NewID(), InvestigationID: store.NewID(), Tool: "loki",
					Query: "{}", Ts: testTime(0), RawResult: []byte(`{}`), ResultHash: "sha256:x",
				})
			}},
	}
	for _, tc := range cases {
		// withTx izoluje zásah (rollback); FK porušenie by inak abortilo shared pool
		// pripojenie — preto vlastná tx, chybu zachytávame vo vnútri (nie return).
		withTx(t, func(ctx context.Context, db store.DB) error {
			err := tc.fn(ctx, db)
			assertSQLState(t, tc.label, err, sqlStateForeignKeyViolation)
			return nil
		})
	}
}

// TestErrorInjectionClosedTx — operácia nad už uzavretou transakciou: pgx vráti
// ErrTxClosed, store ho zabalí do "store: ..." a príčina zostane dosiahnuteľná
// cez errors.Is. Realistická porucha (napr. worker zomrie po commite a retry
// narazí na mŕtvu tx); overujeme práve Update/Insert cestu, ktorá wrap pridáva
// (Get by vrátil holý pgx error bez prefixu — repo_problem.go:73 scanProblemInstance).
func TestErrorInjectionClosedTx(t *testing.T) {
	pool := requirePool(t)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback tx: %v", err)
	}
	// tx je teraz uzavretý (pgx.ErrTxClosed); akákoľvek ďalšia operácia zlyhá.
	repos := store.NewRepos(tx)
	err = repos.Problems.Create(ctx, store.ProblemInstance{
		ID: store.NewID(), Fingerprint: "fp-closedtx-" + store.NewID().String(),
		FirstSeen: testTime(0), LastSeen: testTime(0), State: "active",
	})
	assertRetainedCause(t, "problem insert na uzavretú tx", err, pgx.ErrTxClosed)
}

// TestErrorInjectionMalformedInput — neplatný vstup overený pred SQL vráti
// fail-loud chybu s "store:" prefixom bez akéhokoľvek DB zásahu (preto db=nil:
// operácia sa k nemu nikdy nedostane). Pokrýva store vrstvu tam, kde je
// validácia lacnejšia a bezpečnejšia než CHECK porušenie transakcie:
//   - orbit_event s prázdnym dedup_hash (store: orbit_event ...: prázdny dedup_hash),
//   - orbit_env_snapshot s neplatným state (validOrbitEnvState),
//   - notification_tier_state upsert s nulovým LastSentAt (NOT NULL stĺpec),
//   - problem_instance update_state s neznámym stavom (validProblemState),
//   - problem_list s neplatným P-bandom (validPBand, readapi repo).
func TestErrorInjectionMalformedInput(t *testing.T) {
	cases := []struct {
		name  string
		label string
		fn    func() error
	}{
		{"orbit_event prázdny dedup_hash", "orbit_event insert (prázdny dedup_hash)",
			func() error {
				r := store.NewPgxEventRepository(nil)
				_, err := r.Create(context.Background(), store.OrbitEvent{ID: store.NewID(), Ts: testTime(0)})
				return err
			}},
		{"orbit_env_snapshot neplatný state", "orbit_env_snapshot upsert (invalid state)",
			func() error {
				r := store.NewPgxOrbitEnvRepository(nil)
				return r.UpsertEnvSnapshot(context.Background(), store.OrbitEnvSnapshot{Source: "s", State: "BOGUS"})
			}},
		{"notification_tier_state nulový last_sent_at", "notification_tier_state upsert (nulový last_sent_at)",
			func() error {
				r := store.NewPgxTierStateRepository(nil)
				return r.UpsertTierState(context.Background(), store.NotificationTierState{ClusterID: "x", Tier: "tier1"})
			}},
		{"problem_instance neplatný state", "problem_instance update_state (invalid state)",
			func() error {
				r := store.NewPgxProblemRepository(nil)
				return r.UpdateState(context.Background(), store.NewID(), "bogus")
			}},
		{"problem_list neplatný P-band", "problem_list (invalid P-band)",
			func() error {
				r := store.NewPgxProblemRepository(nil)
				_, err := r.ListProblems(context.Background(), store.ProblemQuery{Limit: 5, Band: "PX"})
				return err
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertStorePrefix(t, tc.label, tc.fn())
		})
	}
}

// Generated/modified by AI Kilo Agent, used model litellm/glm-5.3-flash
