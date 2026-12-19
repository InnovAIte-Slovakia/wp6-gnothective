// DashboardSignals + InvestigationBands contract (#302, D1/R6).
//
// The signals read the package-shared DB, so seeded rows are COMMITTED (the
// repository insists on a tx-capable pool and would not see an enclosing test
// transaction) and removed again in t.Cleanup in FK-safe order. Assertions are
// therefore "at least" bounds plus our own identity (band of our investigation),
// never absolute table-wide counts, so other committed fixtures cannot make the
// test flaky.
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// uuidText renders a pgtype.UUID in the canonical 8-4-4-4-12 text form.
func uuidText(u pgtype.UUID) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, v := range u.Bytes {
		switch i {
		case 4, 6, 8, 10:
			out = append(out, '-')
		}
		out = append(out, hexDigits[v>>4], hexDigits[v&0x0f])
	}
	return string(out)
}

// dashboardFixture holds the ids of the committed rows seeded below.
type dashboardFixture struct {
	problemWithInvestigation pgtype.UUID
	problemWithoutInvest     pgtype.UUID
	cluster                  pgtype.UUID
	investigation            pgtype.UUID
	report                   pgtype.UUID
	review                   pgtype.UUID
	event                    pgtype.UUID
}

// seedDashboardFixture commits a minimal but complete signal chain: an active
// P1 problem with a cluster + reported investigation + verdict, a second P1
// problem without any investigation, a pending review with TTL, and one orbit
// event in today's window. Cleanup removes everything in FK-safe order.
func seedDashboardFixture(t *testing.T, now time.Time) dashboardFixture {
	t.Helper()
	pool := requirePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	fx := dashboardFixture{
		problemWithInvestigation: store.NewID(),
		problemWithoutInvest:     store.NewID(),
		cluster:                  store.NewID(),
		investigation:            store.NewID(),
		report:                   store.NewID(),
		review:                   store.NewID(),
		event:                    store.NewID(),
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed exec: %v\nSQL: %s", err, q)
		}
	}

	anchors := `[{"type":"svc","value":"svc-cov349"}]`
	exec(`INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, last_change, severity_median, state, anchors)
	      VALUES ($1, $2, $3, $4, $4, 'critical', 'active', $5::jsonb)`,
		fx.problemWithInvestigation, "cov349-dashboard-"+uuidText(fx.problemWithInvestigation),
		now.Add(-time.Minute), now, anchors)
	exec(`INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, last_change, severity_median, state, anchors)
	      VALUES ($1, $2, $3, $4, $4, 'critical', 'active', $5::jsonb)`,
		fx.problemWithoutInvest, "cov349-dashboard-"+uuidText(fx.problemWithoutInvest),
		now.Add(-time.Minute), now, anchors)
	exec(`INSERT INTO problem_cluster (id, category, created_at) VALUES ($1, 'generic', $2)`,
		fx.cluster, now)
	exec(`INSERT INTO problem_cluster_member (cluster_id, problem_instance_id) VALUES ($1, $2)`,
		fx.cluster, fx.problemWithInvestigation)
	exec(`INSERT INTO investigation (id, problem_cluster_id, state, finished_at) VALUES ($1, $2, 'reported', $3)`,
		fx.investigation, fx.cluster, now)
	exec(`INSERT INTO report (id, investigation_id, root_cause_status, markdown, created_at)
	      VALUES ($1, $2, 'PROVEN', 'seed', $3)`,
		fx.report, fx.investigation, now)
	exec(`INSERT INTO review_queue (id, investigation_id, kind, statement, status, expires_at)
	      VALUES ($1, $2, 'disputed_proven', 'sporné tvrdenie', 'pending', $3)`,
		fx.review, fx.investigation, now.Add(time.Hour))
	exec(`INSERT INTO orbit_event (id, ts, flow, flow_type, source, fingerprint, dedup_hash)
	      VALUES ($1, $2, 'cov349', 'OTHER', 'loki', $3, $4)`,
		fx.event, now, "cov349-event-"+uuidText(fx.event), "cov349-dedup-"+uuidText(fx.event))

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), testTxTimeout)
		defer cleanupCancel()
		deletes := []struct {
			query string
			args  []any
		}{
			{`DELETE FROM review_queue WHERE id = $1`, []any{fx.review}},
			{`DELETE FROM report WHERE id = $1`, []any{fx.report}},
			{`DELETE FROM investigation WHERE id = $1`, []any{fx.investigation}},
			{`DELETE FROM problem_cluster_member WHERE cluster_id = $1`, []any{fx.cluster}},
			{`DELETE FROM problem_cluster WHERE id = $1`, []any{fx.cluster}},
			{`DELETE FROM problem_instance WHERE id = ANY($1::uuid[])`, []any{[]string{uuidText(fx.problemWithInvestigation), uuidText(fx.problemWithoutInvest)}}},
			{`DELETE FROM orbit_event WHERE id = $1`, []any{fx.event}},
		}
		for _, d := range deletes {
			if _, err := pool.Exec(cleanupCtx, d.query, d.args...); err != nil {
				t.Logf("cleanup %q: %v", d.query, err)
			}
		}
	})
	return fx
}

// TestDashboardSignalsFromDatabase proves the R6 snapshot seam over real rows:
// verdicts and funnel stages come from one repeatable-read transaction, the P1
// orphan is counted, the review TTL is surfaced and the top service is ranked.
func TestDashboardSignalsFromDatabase(t *testing.T) {
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	now := time.Now().UTC()
	fx := seedDashboardFixture(t, now)

	repo := store.NewPgxProblemRepository(requirePool(t))
	sig, err := repo.DashboardSignals(context.Background(), now)
	if err != nil {
		t.Fatalf("DashboardSignals: %v", err)
	}

	if !sig.HasProblems {
		t.Fatal("HasProblems=false with seeded problem rows")
	}
	if sig.NewestLastSeen.Before(now.Add(-time.Minute)) {
		t.Fatalf("NewestLastSeen=%v is older than the seeded row (%v)", sig.NewestLastSeen, now)
	}
	if sig.P1WithoutInvestigation < 1 {
		t.Fatalf("P1WithoutInvestigation=%d, seeded one P1 problem without investigation", sig.P1WithoutInvestigation)
	}
	if sig.TopServiceCount < 2 || sig.TopServiceCount24h < 2 {
		t.Fatalf("top service counts = %d/%d, want both >=2 for the two seeded svc-anchored P1 problems",
			sig.TopServiceCount, sig.TopServiceCount24h)
	}
	if sig.VerdictMix["PROVEN"] < 1 || sig.VerdictsToday < 1 {
		t.Fatalf("verdict signals = %+v / %d, want the seeded PROVEN report counted today", sig.VerdictMix, sig.VerdictsToday)
	}
	if sig.InvestigationStates["reported"] < 1 {
		t.Fatalf("InvestigationStates=%v, want the seeded reported investigation", sig.InvestigationStates)
	}
	if sig.OrbitToday < 1 || sig.ClustersToday < 1 || sig.ProblemsToday < 1 || sig.FinishedToday < 1 {
		t.Fatalf("funnel stages = orbit:%d clusters:%d problems:%d finished:%d, want all >=1",
			sig.OrbitToday, sig.ClustersToday, sig.ProblemsToday, sig.FinishedToday)
	}
	if sig.NearestReviewExpiry.IsZero() {
		t.Fatal("NearestReviewExpiry is zero although a pending review with TTL was seeded")
	}
	if !sig.NearestReviewExpiry.Before(now.Add(2 * time.Hour)) {
		t.Fatalf("NearestReviewExpiry=%v is later than the seeded TTL (%v)", sig.NearestReviewExpiry, now.Add(time.Hour))
	}
	if !fx.investigation.Valid {
		t.Fatal("fixture investigation id is invalid") // guards the seed itself
	}
}

// TestDashboardSignalsZeroNow proves the documented zero-time convention: an
// empty now window yields an empty verdict mix and zero funnel stages (never a
// fabricated "today"), while the static problem signals stay truthful.
func TestDashboardSignalsZeroNow(t *testing.T) {
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	seedDashboardFixture(t, time.Now().UTC())

	repo := store.NewPgxProblemRepository(requirePool(t))
	sig, err := repo.DashboardSignals(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("DashboardSignals(zero now): %v", err)
	}
	if len(sig.VerdictMix) != 0 || sig.VerdictsToday != 0 {
		t.Fatalf("zero-now verdict signals = %v / %d, want empty", sig.VerdictMix, sig.VerdictsToday)
	}
	if sig.OrbitToday != 0 || sig.ClustersToday != 0 || sig.ProblemsToday != 0 || sig.FinishedToday != 0 {
		t.Fatalf("zero-now funnel = %d/%d/%d/%d, want zeros",
			sig.OrbitToday, sig.ClustersToday, sig.ProblemsToday, sig.FinishedToday)
	}
	if !sig.HasProblems {
		t.Fatal("HasProblems lost the static problem signal in the zero-now window")
	}
}

// TestDashboardSignalsRequiresTxCapableDB proves the R6 guard: a plain pgx.Tx
// (no nested transaction) is rejected loudly instead of silently degrading to
// two non-snapshot reads.
func TestDashboardSignalsRequiresTxCapableDB(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxProblemRepository(db)
		if _, err := repo.DashboardSignals(ctx, time.Now().UTC()); err == nil {
			return fmt.Errorf("dashboard signals accepted a non-tx DB")
		}
		return nil
	})
}

// TestInvestigationBands proves the D1 band lookup: an investigation hanging on
// a critical problem reports P1; unknown/empty inputs never invent a band.
func TestInvestigationBands(t *testing.T) {
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	now := time.Now().UTC()
	fx := seedDashboardFixture(t, now)

	repo := store.NewPgxProblemRepository(requirePool(t))

	bands, err := repo.InvestigationBands(context.Background(), now, []string{uuidText(fx.investigation)})
	if err != nil {
		t.Fatalf("InvestigationBands: %v", err)
	}
	if bands[uuidText(fx.investigation)] != "P1" {
		t.Fatalf("band = %q, want P1 for a critical problem", bands[uuidText(fx.investigation)])
	}

	empty, err := repo.InvestigationBands(context.Background(), now, nil)
	if err != nil || len(empty) != 0 || empty == nil {
		t.Fatalf("InvestigationBands(nil) = (%v, %v), want empty non-nil map", empty, err)
	}

	unknown, err := repo.InvestigationBands(context.Background(), now, []string{uuidText(store.NewID())})
	if err != nil || len(unknown) != 0 {
		t.Fatalf("InvestigationBands(unknown id) = (%v, %v), want empty map", unknown, err)
	}

	// A zero band window falls back to the severity shortcut (critical => P1).
	bandsZero, err := repo.InvestigationBands(context.Background(), time.Time{}, []string{uuidText(fx.investigation)})
	if err != nil || bandsZero[uuidText(fx.investigation)] != "P1" {
		t.Fatalf("InvestigationBands(zero now) = (%v, %v), want P1", bandsZero, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
