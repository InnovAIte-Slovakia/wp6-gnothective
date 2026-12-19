// review_sweep_test.go — AK-4 (review finding S3): TTL sweep sporných PROVEN nad
// reálnym Postgresom (testcontainers, house golden harness). Bez sleepu: čas sa
// posúva injektovaným now, nie čakaním.
//
//	AK-4 — disputed_proven s expires_at <= now → queue status='expired',
//	       reason='dispute_expired'; report root_cause_status='UNRESOLVED'
//	       (+ report.json root_cause.status) a verdict_reason obsahuje
//	       dispute_expired. unproven_finding (expires_at NULL) ostáva pending,
//	       PROVEN report bez review bodu ostáva PROVEN (žiadny iný downgrade).
//	       Druhý sweep = no-op (idempotencia, žiadny duplicitný segment).
//	Nil seam — bez store je sweep no-op (nesmie panic ani nič zapísať).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// rswLogBuffer — slog do bufferu: overuje "nikdy tiché zmiznutie" (INFO
// review_dispute_expired s investigation_id) bez parsovania produkčného logu.
func rswLogBuffer() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// rswCreateReport — report riadok s reálnym FinalReport tvarom (PROVEN).
func rswCreateReport(t *testing.T, s hpStack, invID pgtype.UUID, status string) {
	t.Helper()
	doc, err := json.Marshal(agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: status, Statement: "swp koreň"},
	})
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := s.repos.Reports.Create(s.ctx, store.Report{
		ID: store.NewID(), InvestigationID: invID,
		RootCauseStatus: status, Confidence: store.F8(0.9),
		Markdown: "## Verdikt", JSON: doc,
		VerifierVerdict: store.Text("approved"), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create report: %v", err)
	}
}

// rswQueueRow — review bod danej investigácie (test stack je per-test izolovaný).
func rswQueueRow(t *testing.T, s hpStack, invID pgtype.UUID) store.ReviewQueueRow {
	t.Helper()
	rows, err := s.repos.ReviewQueue.List(s.ctx, store.ReviewQueueFilter{Limit: 10})
	if err != nil {
		t.Fatalf("review_queue List: %v", err)
	}
	for _, row := range rows {
		if row.InvestigationID == invID {
			return row
		}
	}
	t.Fatalf("review bod pre investigation %v sa nenašiel", invID)
	return store.ReviewQueueRow{}
}

// TestDisputeExpirySweepAK4 — clock-shift AK-4 (bez sleepu).
func TestDisputeExpirySweepAK4(t *testing.T) {
	s := hpNewStack(t)
	base := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

	dueInv := hpSeedInv(t, s.ctx, s.repos)     // sporné PROVEN — vyprší
	findingInv := hpSeedInv(t, s.ctx, s.repos) // cenný nález — bez TTL
	otherInv := hpSeedInv(t, s.ctx, s.repos)   // PROVEN bez review bodu

	rswCreateReport(t, s, dueInv, "PROVEN")
	rswCreateReport(t, s, otherInv, "PROVEN") // nesmie sa nikdy downgradovať

	if err := s.repos.ReviewQueue.EnqueueReportReview(s.ctx, store.ReviewQueueRow{
		InvestigationID: dueInv, Kind: store.ReviewKindDisputedProven,
		Statement: "sporný PROVEN", VerifierObjection: store.Text("claim bez podloženej citácie"),
		ContradictingEvidenceIDs: []string{"ev-1"}, CreatedAt: base,
	}); err != nil {
		t.Fatalf("enqueue disputed: %v", err)
	}
	if err := s.repos.ReviewQueue.EnqueueReportReview(s.ctx, store.ReviewQueueRow{
		InvestigationID: findingInv, Kind: store.ReviewKindUnprovenFinding,
		Statement: "cenný nález", Survivors: []byte(`[{"id":"h1","evidence_ids":["ev-1"]}]`),
		CreatedAt: base,
	}); err != nil {
		t.Fatalf("enqueue finding: %v", err)
	}

	logger, logBuf := rswLogBuffer()
	now := base
	sweep := disputeExpirySweep{
		queue:   store.NewPgxReviewQueueRepository(s.pool),
		reports: store.NewPgxReportRepository(s.pool),
		log:     logger,
		now:     func() time.Time { return now },
	}

	// Pred TTL: nič nevyprší, report ostáva PROVEN.
	now = base.Add(time.Hour)
	if err := sweep.once(s.ctx); err != nil {
		t.Fatalf("sweep pred TTL: %v", err)
	}
	if row := rswQueueRow(t, s, dueInv); row.Status != store.ReviewStatusPending {
		t.Fatalf("pred TTL status=%q, čakám pending", row.Status)
	}
	if rep, err := s.repos.Reports.GetByInvestigation(s.ctx, dueInv); err != nil || rep.RootCauseStatus != "PROVEN" {
		t.Fatalf("pred TTL report=%v err=%v, čakám PROVEN", rep.RootCauseStatus, err)
	}

	// Po TTL (created_at + 7 dní): sweep downgrade + expirácia v jednom ticku.
	now = base.Add(store.ReviewDisputeTTL + 24*time.Hour)
	if err := sweep.once(s.ctx); err != nil {
		t.Fatalf("sweep po TTL: %v", err)
	}

	// 1) queue riadok: expired + reason dispute_expired (+ resolved_at).
	expired := rswQueueRow(t, s, dueInv)
	if expired.Status != store.ReviewStatusExpired {
		t.Fatalf("status=%q, čakám expired", expired.Status)
	}
	if !expired.Reason.Valid || expired.Reason.String != store.ReviewReasonDisputeExpired {
		t.Fatalf("reason=%v, čakám %q", expired.Reason, store.ReviewReasonDisputeExpired)
	}
	if !expired.ResolvedAt.Valid {
		t.Fatalf("resolved_at nie je vyplnený pri expirácii")
	}

	// 2) report: UNRESOLVED v stĺpci aj v report.json + reason segment.
	rep, err := s.repos.Reports.GetByInvestigation(s.ctx, dueInv)
	if err != nil {
		t.Fatalf("get report: %v", err)
	}
	if rep.RootCauseStatus != "UNRESOLVED" {
		t.Fatalf("root_cause_status=%q, čakám UNRESOLVED", rep.RootCauseStatus)
	}
	parsed := er30LoadReport(t, s.repos.Reports, dueInv)
	if parsed.RootCause.Status != "UNRESOLVED" {
		t.Fatalf("report.json root_cause.status=%q, čakám UNRESOLVED (parita)", parsed.RootCause.Status)
	}
	if !strings.Contains(parsed.VerdictReason, "dispute_expired") {
		t.Fatalf("verdict_reason=%q neobsahuje dispute_expired", parsed.VerdictReason)
	}

	// 3) unproven_finding: bez TTL → ostáva pending, expires_at NULL.
	finding := rswQueueRow(t, s, findingInv)
	if finding.Status != store.ReviewStatusPending {
		t.Fatalf("cenný nález status=%q, čakám pending (bez TTL)", finding.Status)
	}
	if finding.ExpiresAt.Valid {
		t.Fatalf("cenný nález expires_at=%v, čakám NULL", finding.ExpiresAt)
	}

	// 4) PROVEN report bez review bodu sa nesmie downgradovať.
	if other, err := s.repos.Reports.GetByInvestigation(s.ctx, otherInv); err != nil || other.RootCauseStatus != "PROVEN" {
		t.Fatalf("nesúvisiaci report=%v err=%v, čakám PROVEN (žiadny iný downgrade)", other.RootCauseStatus, err)
	}

	// 5) never-silent: INFO log s dôvodom a investigation_id.
	if logged := logBuf.String(); !strings.Contains(logged, "review_dispute_expired") ||
		!strings.Contains(logged, dueInv.String()) {
		t.Fatalf("chýba INFO review_dispute_expired s investigation_id: %s", logged)
	}

	// 6) Idempotencia: druhý sweep nič nemení (žiadny duplicitný reason segment).
	if err := sweep.once(s.ctx); err != nil {
		t.Fatalf("druhý sweep: %v", err)
	}
	again := er30LoadReport(t, s.repos.Reports, dueInv)
	if again.VerdictReason != parsed.VerdictReason {
		t.Fatalf("druhý sweep zmenil verdict_reason: %q → %q", parsed.VerdictReason, again.VerdictReason)
	}
	if n := strings.Count(again.VerdictReason, "dispute_expired"); n != 1 {
		t.Fatalf("dispute_expired v reason %d×, čakám 1 (idempotencia)", n)
	}
	if row := rswQueueRow(t, s, dueInv); row.Status != store.ReviewStatusExpired {
		t.Fatalf("po druhom sweep status=%q, čakám expired", row.Status)
	}
}

// TestDisputeExpirySweepNilSeam — store chýba → no-op (bez panic, bez zápisu).
// Bez dockeru: overuje sa len nil guard, nie DB cesta.
func TestDisputeExpirySweepNilSeam(t *testing.T) {
	logger, _ := rswLogBuffer()
	sweep := disputeExpirySweep{log: logger, now: time.Now}

	if err := sweep.once(context.Background()); err != nil {
		t.Fatalf("once s nil queue: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		sweep.run(context.Background(), 0) // queue nil → okamžitý return
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run s nil queue nevrátil")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
