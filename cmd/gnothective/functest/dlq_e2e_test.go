//go:build e2e

// DLQ requeue e2e (requirement S4/4 AK-3 end-to-end dôkaz)
// reálny binárny proces nad testcontainers Postgresom + MONTOVANOU OIDC auth
// (admin Bearer token z replay fixtúry). Seed: failed investigation +
// dead_letter riadok → GET /api/v1/admin/dead-letters (admin) riadok vidí →
// POST requeue 2× s tým istým Idempotency-Key ⇒ práve JEDEN vykonaný requeue
// (druhá požiadavka 409 pred mutáciou) → DB assert: investigation queued,
// attempt=1, finished_at NULL; DLQ riadok OSTÁVA (attempts=1, reason nezmenený
// — žiadny auto-Delete); audit_log + admin_requeue event existujú → ďalšie
// pokusy (iný kľúč na už-queued investigation; neznáme DLQ id) ⇒ 409 (issue
// kontrakt „409 non-existent").
//
// Env: GNOT_INVESTIGATE_ENABLED=true (requeuer seam sa montuje len s bežiacim
// Managerom — worker disabled bydal route 404) a ŽIADNY GNOT_AGENT_MODEL ⇒
// inert executor (claim OFF) ⇒ requeue-nutá investigation deterministicky
// ostáva queued (žiadny beh, žiadna ďalšia mutácia).
//
// Binárka viaže :8080 ⇒ test je SERIÁLOVÝ (rovnaký dôvod ako e2e_test.go).
// Bez dockera: CI FATÁLNY, lokálny dev SKIP (dockerGate).
package functest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// startReplayDLQ — replay server pre DLQ scenár (Loki/Orbit/deps pingy/OIDC
// replay — rovnaké handlery ako startReplay) navyše s ADMIN Bearer tokenom:
// startReplay vydáva len viewer token (sondy smoke sú layer 1), requeue je
// admin-only (AK-3), preto si test podpíše vlastný token tou istou fixtúrou.
func startReplayDLQ(t *testing.T) (base, adminToken string) {
	t.Helper()
	lr := &lokiReplay{lines: []string{conditionRawLine}} // non-empty: buildValues delí počtom riadkov
	key := newFixtureRSAKey(t, "e2e-kid-1")
	mux := http.NewServeMux()
	mux.HandleFunc("/loki/api/v1/query_range", lr.handle)
	mux.HandleFunc("/api/agents/environment-summary", handleEnvSummary)
	mountOIDCReplay(mux, key)
	mux.HandleFunc("/", handlePlainOK)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	admin := signFixtureToken(t, key, fixtureOIDCIssuer(srv.URL), "gnothective-api", "e2e-admin", []string{"gnothective:admin"})
	return srv.URL, admin
}

// seedFailedInvestigation — E-17 scénar: klaster + failed investigation
// (attempt=3, protocol_error) + dead_letter riadok s forenzným snapshotom
// (tvar investigate.deadLetterPayload). Vracia (invID, dlqID).
func seedFailedInvestigation(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (pgtype.UUID, pgtype.UUID) {
	t.Helper()
	repos := store.NewRepos(pool)
	now := time.Now().UTC()

	cluster := store.ProblemCluster{
		ID: store.NewID(), Category: "network", CreatedAt: now, UpdatedAt: now,
		SharedAnchors: []byte(`[{"type":"host","value":"dlq-e2e"}]`),
	}
	if err := repos.Clusters.Create(ctx, cluster); err != nil {
		t.Fatalf("seed klaster: %v", err)
	}
	inv := store.Investigation{
		ID: store.NewID(), ProblemClusterID: cluster.ID,
		State: "failed", Attempt: 3,
		StartedAt:   store.TstzOr(now.Add(-time.Hour)),
		FinishedAt:  store.TstzOr(now),
		StallReason: store.Text("protocol_error"),
	}
	if err := repos.Investigations.Create(ctx, inv); err != nil {
		t.Fatalf("seed investigation: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"investigation_id": inv.ID.String(), "cluster_id": cluster.ID.String(),
		"stall_reason": "protocol_error", "attempt": 3, "started_at": inv.StartedAt.Time,
	})
	if err != nil {
		t.Fatalf("seed payload: %v", err)
	}
	dl := store.DeadLetter{
		ID: store.NewID(), EntityType: "investigation", EntityID: inv.ID.String(),
		Reason: "protocol_error", Payload: payload, FailedAt: now, Attempts: 3,
	}
	if err := repos.DeadLetters.Create(ctx, dl); err != nil {
		t.Fatalf("seed dead_letter: %v", err)
	}
	return inv.ID, dl.ID
}

// postDLQRequeue — POST requeue s admin Bearer tokenom + voliteľným
// Idempotency-Key (httpGet je GET-only).
func postDLQRequeue(ctx context.Context, url, adminToken, idemKey string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := e2eHTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(body), resp.StatusCode, nil
}

// TestDLQRequeueE2E — sekvencia: health → seed → GET zoznam → requeue 2×
// (jeden kľúč) → DB asserty → 409 vetvy → graceful shutdown.
func TestDLQRequeueE2E(t *testing.T) {
	dockerGate(t)
	ctx := t.Context()

	pool, dsn := startReplayPostgres(t)
	base, adminToken := startReplayDLQ(t)
	bin := buildServiceBinary(t)
	svc := startService(t, bin, dsn, base, "GNOT_INVESTIGATE_ENABLED=true")

	awaitHealthy(t, ctx, svc)
	invID, dlqID := seedFailedInvestigation(t, ctx, pool)

	// (1) GET zoznam: admin vidí seeded DLQ riadok s pravdivými poľami —
	// doklad, že reader seam (S1) je v binárke namontovaný.
	pollUntil(t, ctx, e2eDBTimeout, e2ePollEvery,
		"GET /api/v1/admin/dead-letters obsahuje seeded riadok",
		func(ctx context.Context) (bool, bool, error) {
			body, status, err := httpGet(ctx, e2eListenBase+"/api/v1/admin/dead-letters", adminToken)
			if err != nil {
				return false, false, err
			}
			if status != http.StatusOK {
				return false, false, fmt.Errorf("GET dead-letters: HTTP %d (%s)", status, body)
			}
			var doc struct {
				Items []struct {
					ID       string `json:"id"`
					EntityID string `json:"entity_id"`
					Reason   string `json:"reason"`
					Attempts int32  `json:"attempts"`
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(body), &doc); err != nil {
				return false, false, fmt.Errorf("dead-letters decode: %w", err)
			}
			for _, it := range doc.Items {
				if it.ID == dlqID.String() {
					ok := it.EntityID == invID.String() && it.Reason == "protocol_error" && it.Attempts == 3
					if !ok {
						return false, false, fmt.Errorf("seeded riadok s nesprávnymi poľami: %+v", it)
					}
					return true, true, nil
				}
			}
			return false, false, nil
		})

	// (2) requeue 2× ten istý Idempotency-Key (AK-3: 2× ⇒ 1 vykonaný requeue;
	// druhá požiadavka padá v idempotency middlewari 409 PRED mutáciou).
	requeueURL := e2eListenBase + "/api/v1/admin/dead-letters/" + dlqID.String() + "/requeue"
	body1, st1, err := postDLQRequeue(ctx, requeueURL, adminToken, "e2e-dlq-requeue-176")
	if err != nil {
		t.Fatalf("prvý requeue: %v", err)
	}
	if st1 != http.StatusOK {
		t.Fatalf("prvý requeue = %d, očakávame 200; telo=%s", st1, body1)
	}
	var ok200 struct {
		ID       string `json:"id"`
		Requeued bool   `json:"requeued"`
	}
	if err := json.Unmarshal([]byte(body1), &ok200); err != nil {
		t.Fatalf("200 telo nie je JSON: %v (%s)", err, body1)
	}
	if ok200.ID != dlqID.String() || !ok200.Requeued {
		t.Errorf("200 telo = %+v, chceme id=%s requeued=true", ok200, dlqID.String())
	}
	body2, st2, err := postDLQRequeue(ctx, requeueURL, adminToken, "e2e-dlq-requeue-176")
	if err != nil {
		t.Fatalf("druhý requeue: %v", err)
	}
	if st2 != http.StatusConflict {
		t.Fatalf("druhý request s tým istým kľúčom = %d, očakávame 409 (idempotencia pred mutáciou); telo=%s", st2, body2)
	}

	// (3) DB stav po PRÁVE jednom requeue: investigation queued + attempt=1 +
	// finished_at NULL; DLQ riadok OSTÁVA s attempts=1 a pôvodným reasonom
	// (žiadny auto-Delete); audit_log + admin_requeue event existujú.
	var (
		state       string
		attempt     int32
		finishedSet bool
	)
	if err := pool.QueryRow(ctx,
		`SELECT state, attempt, (finished_at IS NOT NULL) FROM investigation WHERE id = $1`, invID).
		Scan(&state, &attempt, &finishedSet); err != nil {
		t.Fatalf("DB investigation: %v", err)
	}
	if state != "queued" || attempt != 1 || finishedSet {
		t.Errorf("investigation = (%s, attempt=%d, finished=%v), chceme (queued, 1, false)", state, attempt, finishedSet)
	}

	var dlAttempts int32
	var dlReason string
	if err := pool.QueryRow(ctx,
		`SELECT attempts, reason FROM dead_letter WHERE id = $1`, dlqID).Scan(&dlAttempts, &dlReason); err != nil {
		t.Fatalf("DLQ riadok po requeue neexistuje — nesmie sa mazať (auto-Delete je NON-goal): %v", err)
	}
	if dlAttempts != 1 || dlReason != "protocol_error" {
		t.Errorf("DLQ riadok = (attempts=%d, reason=%q), chceme (1, protocol_error — reason sa nemení)", dlAttempts, dlReason)
	}

	var auditRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_log WHERE endpoint = $1`,
		"POST /api/v1/admin/dead-letters/{id}/requeue").Scan(&auditRows); err != nil {
		t.Fatalf("audit_log count: %v", err)
	}
	if auditRows < 1 {
		t.Errorf("audit_log riadkov = %d, očakávame ≥ 1 (mutácia musí byť auditovaná)", auditRows)
	}

	var requeueEvents int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM investigation_event WHERE investigation_id = $1
		   AND type = 'inv.state_transition' AND payload->>'reason' = 'admin_requeue'`, invID).
		Scan(&requeueEvents); err != nil {
		t.Fatalf("investigation_event count: %v", err)
	}
	if requeueEvents != 1 {
		t.Errorf("admin_requeue eventov = %d, očakávame 1 (práve jeden vykonaný requeue)", requeueEvents)
	}

	// (4) ďalšie dve 409 vetvy: (a) nový kľúč na už-queued investigation
	// (not failed ⇒ nerequeueovateľné), (b) neznáme DLQ id (non-existent).
	body3, st3, err := postDLQRequeue(ctx, requeueURL, adminToken, "e2e-dlq-requeue-176-b")
	if err != nil {
		t.Fatalf("tretí requeue: %v", err)
	}
	if st3 != http.StatusConflict {
		t.Errorf("requeue na queued investigation = %d, očakávame 409; telo=%s", st3, body3)
	}
	unknownURL := e2eListenBase + "/api/v1/admin/dead-letters/" + store.NewID().String() + "/requeue"
	body4, st4, err := postDLQRequeue(ctx, unknownURL, adminToken, "")
	if err != nil {
		t.Fatalf("neznáme id: %v", err)
	}
	if st4 != http.StatusConflict {
		t.Errorf("neznáme DLQ id = %d, očakávame 409 (issue kontrakt); telo=%s", st4, body4)
	}

	// Známy designed ERROR: hermetic prostredie bez /v1/models ⇒ requirement
	// fail-fast (investigate.go:641, buildInvestigateExecutor) zapíše práve
	// túto jednu ERROR líniu; executor=nil ⇒ requeue-nutá investigation
	// ostáva inert (deterministický queued stav — presne to, čo test meria).
	// Všetky ostatné ERROR riadky kontrakt stále pália (requirement S5).
	assertGracefulShutdown(t, svc,
		"investigate: konfigurácia modelu neplatná — investigácie gated OFF (fail-fast, T-306 IN-SCOPE #2)")
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S5: assertGracefulShutdown +známy requirement fail-fast ERROR podreťazec (investigate.go:641) — e2e-smoke zelený bez oslabenia kontraktu pre iné scenáre)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
