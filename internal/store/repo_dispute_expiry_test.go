// repo_dispute_expiry_test.go — S3 TTL downgrade store opu (review finding
// S-R3/AK-4). Overuje nad reálnou schémou (withTx): UNRESOLVED + root_cause.status
// v report.json, deterministický verdict_reason append ("; " konvencia), bounded
// prefix, idempotenciu cez status check a to, že chýbajúci report je no-op.
package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// disputeReportDoc — minimálny report.json tvar, ktorý op mení
// (root_cause.status + verdict_reason); zvyšok protokolu test nepotrebuje.
func disputeReportDoc(status, reason string) string {
	doc := map[string]any{
		"root_cause":     map[string]any{"status": status, "statement": "sporný koreň"},
		"verdict_reason": reason,
	}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err) // statický fixture; marshal nemá čo zlyhať
	}
	return string(b)
}

// decodeDisputeDoc — report."json" → map pre čítanie vnorených kľúčov
// (jsonb vracia kanonický tvar — porovnávame štruktúru, nie string).
func decodeDisputeDoc(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("report.json parse: %v (%s)", err, raw)
	}
	return doc
}

// disputeRootStatus — root_cause.status z report.json ("" ak chýba).
func disputeRootStatus(t *testing.T, raw []byte) string {
	t.Helper()
	rc, ok := decodeDisputeDoc(t, raw)["root_cause"].(map[string]any)
	if !ok {
		t.Fatalf("report.json bez root_cause: %s", raw)
	}
	status, _ := rc["status"].(string)
	return status
}

// disputeVerdictReason — verdict_reason z report.json ("" ak chýba).
func disputeVerdictReason(t *testing.T, raw []byte) string {
	t.Helper()
	reason, _ := decodeDisputeDoc(t, raw)["verdict_reason"].(string)
	return reason
}

// TestDisputeExpiryDowngradeReport — PROVEN + existujúci reason → UNRESOLVED,
// JSON root_cause.status UNRESOLVED, reason = starý + "; " + dispute_expired
// segment; druhý beh je no-op (žiadny duplicitný segment).
func TestDisputeExpiryDowngradeReport(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reports := store.NewPgxReportRepository(db)
		invID := newReviewInvestigation(ctx, t, repos)
		rep := newReport(ctx, t, repos, invID, disputeReportDoc("PROVEN", "layers conflict (claim 0)"))

		if err := reports.DowngradeDisputeExpiredReport(ctx, invID); err != nil {
			return err
		}

		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return err
		}
		if got.RootCauseStatus != "UNRESOLVED" {
			t.Fatalf("root_cause_status=%q, čakám UNRESOLVED", got.RootCauseStatus)
		}
		if status := disputeRootStatus(t, got.JSON); status != "UNRESOLVED" {
			t.Fatalf("report.json root_cause.status=%q, čakám UNRESOLVED (parita tabuľka↔JSON)", status)
		}
		want := "layers conflict (claim 0); " + store.DisputeExpiredReasonSegment
		if reason := disputeVerdictReason(t, got.JSON); reason != want {
			t.Fatalf("verdict_reason=%q, čakám %q", reason, want)
		}

		// Idempotencia: druhý beh už UNRESOLVED report nemení (no-op, nil).
		if err := reports.DowngradeDisputeExpiredReport(ctx, invID); err != nil {
			return err
		}
		again, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return err
		}
		if reason := disputeVerdictReason(t, again.JSON); reason != want {
			t.Fatalf("druhý beh verdict_reason=%q, čakám bez zmeny %q", reason, want)
		}
		return nil
	})
}

// TestDisputeExpiryDowngradeReportAlreadyUnresolved — už UNRESOLVED report je
// no-op (reason ostáva prázdny) a operácia vracia úspech.
func TestDisputeExpiryDowngradeReportAlreadyUnresolved(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reports := store.NewPgxReportRepository(db)
		invID := newReviewInvestigation(ctx, t, repos)
		rep := store.Report{
			ID: store.NewID(), InvestigationID: invID,
			RootCauseStatus: "UNRESOLVED", Confidence: store.F8(0.5),
			Markdown: "## Verdikt", JSON: []byte(disputeReportDoc("UNRESOLVED", "")),
			CreatedAt: testTime(0),
		}
		if err := repos.Reports.Create(ctx, rep); err != nil {
			t.Fatalf("create report: %v", err)
		}

		if err := reports.DowngradeDisputeExpiredReport(ctx, invID); err != nil {
			return err
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return err
		}
		if got.RootCauseStatus != "UNRESOLVED" {
			t.Fatalf("root_cause_status=%q, čakám UNRESOLVED (bez zmeny)", got.RootCauseStatus)
		}
		if reason := disputeVerdictReason(t, got.JSON); reason != "" {
			t.Fatalf("verdict_reason=%q, čakám prázdny (no-op na už UNRESOLVED)", reason)
		}
		return nil
	})
}

// TestDisputeExpiryDowngradeReportMissing — neexistujúci report = no-op
// (0 riadkov), žiadna chyba: sweep nesmie padať na chýbajúcom reporte.
func TestDisputeExpiryDowngradeReportMissing(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		reports := store.NewPgxReportRepository(db)
		err := reports.DowngradeDisputeExpiredReport(ctx, store.NewID())
		if err != nil {
			return err
		}
		return nil
	})
}

// TestDisputeExpiryDowngradeReportBounded — dlhý existujúci reason sa skráti
// (prefix), ale nový segment ostáva celý: bounded dĺžka nikdy neodreže dôvod
// downgradu (EU AI Act stopa).
func TestDisputeExpiryDowngradeReportBounded(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		reports := store.NewPgxReportRepository(db)
		invID := newReviewInvestigation(ctx, t, repos)
		long := strings.Repeat("engine-downgrade ", 200) // ~3.4k znakov
		rep := newReport(ctx, t, repos, invID, disputeReportDoc("PROVEN", long))

		if err := reports.DowngradeDisputeExpiredReport(ctx, invID); err != nil {
			return err
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return err
		}
		reason := disputeVerdictReason(t, got.JSON)
		if len(reason) > 512 {
			t.Fatalf("verdict_reason dĺžka=%d, čakám <= 512", len(reason))
		}
		if !strings.HasSuffix(reason, store.DisputeExpiredReasonSegment) {
			t.Fatalf("verdict_reason nekončí segmentom downgradu: %q", reason)
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
