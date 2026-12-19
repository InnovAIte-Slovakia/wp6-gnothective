// Idempotencia a dedup perzistencie (CT-2 — kategória "idempotency").
//
// Overuje sa, že operácie s jedinečným kľúčom sú stabilné pri opakovanom
// zásahu — druhý pokus NEMÁ dvojitý vedľajší účinok (žiadny druhý riadok,
// žiadna zmena pôvodného riadku). Štyri mechanizmy, ktoré nad schémou
// existujú:
//   - orbit_event.dedup_hash: ON CONFLICT (dedup_hash) DO NOTHING
//     (repo_events.go:53, migrácia 000021) → druhý vpis = (false, nil);
//   - idempotency_key: ON CONFLICT (key, subject) DO NOTHING (Claim,
//     repo_ops.go:149) a DO UPDATE … WHERE expires_at<=now() (TryClaim,
//     repo_ops.go:193) → druhý claim = žiadny nový riadok;
//   - upsert (notification_tier_state ON CONFLICT (cluster_id),
//     orbit_env_snapshot ON CONFLICT (source)) → 2× ten istý vstup = JEDEN
//     riadok s totožnými hodnotami;
//   - problem_instance.fingerprint: HOLÝ unique index
//     (problem_instance_fingerprint_key, 00002:19) BEZ ON CONFLICT → druhý
//     vpis toho isté fingerprintu je konflikt (chyba, nie tichý no-op).
//
// DB testy: testcontainers (main_test.go), skip bez Dockera. Každý test beží
// vo vlastnej transakcii s rollbackom (withTx), takže kľúče sa medzi testami
// nemusia ladiť a zdieľaný pool ostáva čistý.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// idemKeyEndpoint — endpoint pre idempotency kľúče (rovnaký účel ako
// idemAckEndpoint v repo_idempotency_test.go; vlastný literal, aby bol súbor
// nezávislý od iného testovacieho súboru).
const idemKeyEndpoint = "POST /api/v1/flows/prometheus_node_health/acknowledge"

// countEventsByDedup — počet riadkov orbit_event s daným dedup_hash (dôkaz,
// že dedup nepridal druhý riadok).
func countEventsByDedup(ctx context.Context, db store.DB, dedupHash string) (int, error) {
	var n int
	if err := db.QueryRow(ctx,
		`SELECT count(*) FROM orbit_event WHERE dedup_hash = $1`, dedupHash).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// countTierStateRows — počet riadkov notification_tier_state pre kopu (dôkaz,
// že upsert nevytvoril druhý riadok na kopu).
func countTierStateRows(ctx context.Context, db store.DB, clusterID string) (int, error) {
	var n int
	if err := db.QueryRow(ctx,
		`SELECT count(*) FROM notification_tier_state WHERE cluster_id = $1`, clusterID).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// countOrbitEnvRows — počet riadkov orbit_env_snapshot pre zdroj (dôkaz, že
// snapshot-overwrite upsert drží JEDEN riadok na zdroj).
func countOrbitEnvRows(ctx context.Context, db store.DB, source string) (int, error) {
	var n int
	if err := db.QueryRow(ctx,
		`SELECT count(*) FROM orbit_env_snapshot WHERE source = $1`, source).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// idemProblemFor — pevný problem_instance pre idempotency/fingerprint test
// (všetky NOT NULL stĺpce vyplnené; severity_median nenulový, state platný).
func idemProblemFor(fingerprint string, firstSeen time.Time) store.ProblemInstance {
	return store.ProblemInstance{
		ID:              store.NewID(),
		Fingerprint:     fingerprint,
		FirstSeen:       firstSeen,
		LastSeen:        firstSeen,
		RecurrenceCount: 1,
		SeverityMedian:  store.Text("high"),
		State:           "active",
		Anchors:         []byte("[]"),
		PriorityScore:   nil,
		LastChange:      firstSeen,
	}
}

// TestIdempotencyEventDedupDoubleInsertStable — druhý vpis toho istého
// (ts, raw) = ten istý dedup_hash: Create vráti (false, nil) a pôvodný riadok
// ostane NEZMENENÝ (ON CONFLICT DO NOTHING — replay okna nepridá event,
// AC requirement). Overuje sa aj to, že pôvodný riadok si podrží svoj fingerprint
// (nie že by druhý vpis niečo prepísal).
func TestIdempotencyEventDedupDoubleInsertStable(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(-time.Hour)
		dh := dedupHex(ts, []byte(`{"a":1}`))

		// prvý vpis: vznikne riadok.
		orig := store.OrbitEvent{
			ID:          store.NewID(),
			Ts:          ts,
			Flow:        "prometheus_node_health",
			FlowType:    "CONDITION",
			Source:      "loki",
			Raw:         []byte(`{"a":1}`),
			Fingerprint: "fp-idem-orig",
			Severity:    store.NullText(),
			DedupHash:   dh,
			Truncated:   false,
		}
		inserted, err := repos.Events.Create(ctx, orig)
		if err != nil {
			return err
		}
		if !inserted {
			return errors.New("prvý vpis dedup: očakávané inserted=true")
		}

		// druhý vpis: NOVÉ id, iný fingerprint, TEN ISTÝ dedup_hash.
		dup := orig
		dup.ID = store.NewID()
		dup.Fingerprint = "fp-idem-dup"
		inserted2, err2 := repos.Events.Create(ctx, dup)
		if err2 != nil {
			return err2
		}
		if inserted2 {
			return errors.New("druhý vpis dedup: očakávané inserted=false (konflikt)")
		}

		// pôvodný riadok nezmenený: fingerprint ostal „fp-idem-orig".
		got, err := repos.Events.Get(ctx, orig.ID)
		if err != nil {
			return err
		}
		eq(t, "pôvodný fingerprint po dedupe", got.Fingerprint, "fp-idem-orig")

		// nad dedup_hash je práve JEDEN riadok (žiadne hromadenie).
		n, err := countEventsByDedup(ctx, db, dh)
		if err != nil {
			return err
		}
		eq(t, "počet riadkov s dedup_hash", n, 1)
		return nil
	})
}

// TestIdempotencyClaimTwiceStable — Claim toho istého kľúča dvakrát: prvý
// získava (true), druhý je (false, nil) cez ON CONFLICT DO NOTHING. Žiadny
// druhý riadok (PK (key, subject)).
func TestIdempotencyClaimTwiceStable(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency
		key := store.IdempotencyKey{
			Key:          "idem-claim-once",
			Subject:      "subj-claim",
			Endpoint:     idemKeyEndpoint,
			ResponseHash: store.NullText(),
			CreatedAt:    testTime(0),
			ExpiresAt:    testTime(time.Hour),
		}

		claimed, err := repo.Claim(ctx, key)
		if err != nil {
			return err
		}
		if !claimed {
			return errors.New("prvý Claim: očakávané claimed=true")
		}

		claimed2, err2 := repo.Claim(ctx, key)
		if err2 != nil {
			return err2
		}
		if claimed2 {
			return errors.New("druhý Claim: očakávané claimed=false (už existuje)")
		}

		n, err := countIdemRows(ctx, db, key.Key)
		if err != nil {
			return err
		}
		eq(t, "počet riadkov nad kľúčom", n, 1)
		return nil
	})
}

// TestIdempotencyTryClaimTwiceStable — TryClaim toho istého kľúča dvakrát
// v okne: prvý = Claimed (in-flight, response_hash prázdny), druhý = InFlight
// (žiadny dvojitý vedľajší účinok, response_hash sa neobjaví znikadia). Žiadny
// druhý riadok; endpoint ani expirácia sa pri druhom pokuse neprepíšu.
func TestIdempotencyTryClaimTwiceStable(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewRepos(db).Idempotency

		first, err := repo.TryClaim(ctx, "idem-tryclaim-once", "subj-try", idemKeyEndpoint, time.Hour)
		if err != nil {
			return err
		}
		if err := wantState(first, store.IdempotencyClaimed); err != nil {
			return err
		}
		if first.ResponseHash != "" {
			return errors.New("prvý TryClaim: ResponseHash nenulový pred spracovaním")
		}

		second, err := repo.TryClaim(ctx, "idem-tryclaim-once", "subj-try", idemKeyEndpoint, time.Hour)
		if err != nil {
			return err
		}
		if err := wantState(second, store.IdempotencyInFlight); err != nil {
			return err
		}

		// druhý pokus nevytvoril druhý riadok ani neukradol endpoint.
		n, err := countIdemRows(ctx, db, "idem-tryclaim-once")
		if err != nil {
			return err
		}
		eq(t, "počet riadkov nad kľúčom", n, 1)
		row, err := repo.Get(ctx, "idem-tryclaim-once", "subj-try")
		if err != nil {
			return err
		}
		eq(t, "endpoint ostal prvého claimu", row.Endpoint, idemKeyEndpoint)
		return nil
	})
}

// TestIdempotencyUpsertTierStateTwiceIdentical — UpsertTierState 2× s tým
// istým vstupom: výsledok je JEDEN riadok (ON CONFLICT (cluster_id) DO UPDATE),
// hodnoty totožné, žiadna chyba.
func TestIdempotencyUpsertTierStateTwiceIdentical(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxTierStateRepository(db)
		cluster := "00000000-0000-0000-0000-0000000000e1"
		st := tierStateFor(cluster, "tier1", testTime(-time.Minute))

		if err := repo.UpsertTierState(ctx, st); err != nil {
			return err
		}
		if err := repo.UpsertTierState(ctx, st); err != nil {
			return err
		}

		n, err := countTierStateRows(ctx, db, cluster)
		if err != nil {
			return err
		}
		eq(t, "počet riadkov tier_state (jeden na kopu)", n, 1)

		got, err := repo.GetTierState(ctx, cluster)
		if err != nil {
			return err
		}
		eq(t, "cluster_id", got.ClusterID, cluster)
		eq(t, "tier (identický po 2. upserte)", got.Tier, "tier1")
		eq(t, "last_verdict (identický)", got.LastVerdict, st.LastVerdict)
		eq(t, "last_digest_day (identický)", got.LastDigestDay, st.LastDigestDay)
		timeEq(t, "last_sent_at (identický)", got.LastSentAt, st.LastSentAt)
		return nil
	})
}

// TestIdempotencyUpsertEnvSnapshotTwiceIdentical — UpsertEnvSnapshot 2× s tým
// istým vstupom: snapshot-overwrite (ON CONFLICT (source) DO UPDATE), JEDEN
// riadok na zdroj, hodnoty totožné, žiadna chyba.
func TestIdempotencyUpsertEnvSnapshotTwiceIdentical(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxOrbitEnvRepository(db)
		src := "src-idem-0001"
		synced := testTime(-time.Minute)
		snap := oeSnap(src, "TROUBLED", `["a"]`, `{"f":1}`, "high", synced)

		if err := repo.UpsertEnvSnapshot(ctx, snap); err != nil {
			return err
		}
		if err := repo.UpsertEnvSnapshot(ctx, snap); err != nil {
			return err
		}

		n, err := countOrbitEnvRows(ctx, db, src)
		if err != nil {
			return err
		}
		eq(t, "počet riadkov orbit_env (jeden na zdroj)", n, 1)

		got, err := repo.ListEnvSnapshots(ctx)
		if err != nil {
			return err
		}
		if len(got) != 1 {
			return fmt.Errorf("orbit_env zoznam: got %d, want 1", len(got))
		}
		eq(t, "source", got[0].Source, src)
		eq(t, "state (identický po 2. upserte)", got[0].State, "TROUBLED")
		timeEq(t, "synced_at (identický)", got[0].SyncedAt, synced)
		return nil
	})
}

// TestIdempotencyProblemFingerprintConflict — problem_instance.fingerprint je
// HOLÝ unique index (problem_instance_fingerprint_key, 000002:19) bez
// ON CONFLICT: druhý vpis toho istého fingerprintu NIE JE tichý no-op, je to
// konflikt, ktorý padne hlasno (wrap s „store:" prefixom a menom obmedzenia).
// store túto kolíziu nevie vrátiť ako ErrNotFound — zmluva je „unique index =
// chyba volajúceho", nie dedup.
func TestIdempotencyProblemFingerprintConflict(t *testing.T) {
	withTxWantErr(t, "problem_instance_fingerprint_key", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		fp := "fp-idem-conflict-" + store.NewID().String()
		if err := repos.Problems.Create(ctx, idemProblemFor(fp, testTime(-time.Hour))); err != nil {
			return err
		}
		// druhý vpis s tým istým fingerprintom (iný primárny kľúč, aby sa
		// zrážka objavila až na unique indexe fingerprintu, nie na PK).
		return repos.Problems.Create(ctx, idemProblemFor(fp, testTime(-time.Hour)))
	})
}

// Generated/modified by AI Kilo Agent, used model litellm/glm-5.3-flash
