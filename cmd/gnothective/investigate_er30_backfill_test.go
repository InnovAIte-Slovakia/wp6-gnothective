// Testy D4 backfillu (review finding): `backfill-hypotheses`.
//
// Integračné (testcontainers Postgres, hp harness z investigate_hypothesis_persist_test.go):
//
//	Old-format report (historické 23): statusy z report.json (lowercase active/
//	proven/eliminated + case varianty) → E-06; claimy s markerom citation gate
//	/ phantom_evidence_ids → REJECTED_CLAIM; riadok s odlišným textom → SKIP
//	(nikdy slepý update). Druhý beh = 0 zmien (AK-4 idempotencia).
//	--dry-run: plán bez mutácie (transakcia rollback), potom apply prejde.
//	New-format report (rejected_claims[] + správne statusy): no-op (verify-only).
//	Parse chyba: exit-error s investigation_id + rollback (žiadny čiastočný stav).
//
// Unit: marker klasifikácia (citation gate / phantom), reuse produkčnej
// normalizeHypothesisStatus, ord-law (hypotézy 1..H, rejected H+1..H+R).
package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// bfSeedReport — report riadok s explicitným created_at (deterministické
// poradie spracovania: report query ORDER BY created_at, investigation_id).
func bfSeedReport(t *testing.T, s hpStack, invID string, rep agentloop.FinalReport, createdAt time.Time) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	bfSeedReportRaw(t, s, invID, raw, createdAt)
}

// bfSeedReportRaw — report riadok z raw JSON (parse-error fixture).
func bfSeedReportRaw(t *testing.T, s hpStack, invID string, raw []byte, createdAt time.Time) {
	t.Helper()
	if _, err := s.pool.Exec(s.ctx,
		`INSERT INTO report (id, investigation_id, root_cause_status, markdown, "json", created_at) VALUES ($1, $2::uuid, $3, $4, $5, $6)`,
		store.NewID(), invID, agentloop.StatusUnresolved, "markdown", raw, createdAt); err != nil {
		t.Fatalf("seed report: %v", err)
	}
}

// bfSeedRow — E-06 riadok v podobe pred backfillom (typicky UNRESOLVED).
func bfSeedRow(t *testing.T, s hpStack, invID string, ord int32, text, status string) {
	t.Helper()
	if _, err := s.pool.Exec(s.ctx,
		`INSERT INTO hypothesis (id, investigation_id, ord, "text", status) VALUES ($1, $2::uuid, $3, $4, $5)`,
		store.NewID(), invID, ord, text, status); err != nil {
		t.Fatalf("seed hypothesis ord=%d: %v", ord, err)
	}
}

// bfStatuses — ord → status z E-06.
func bfStatuses(t *testing.T, s hpStack, invID string) map[int32]string {
	t.Helper()
	rows, err := s.pool.Query(s.ctx,
		`SELECT ord, status FROM hypothesis WHERE investigation_id = $1::uuid ORDER BY ord`, invID)
	if err != nil {
		t.Fatalf("query statuses: %v", err)
	}
	defer rows.Close()
	out := map[int32]string{}
	for rows.Next() {
		var ord int32
		var status string
		if err := rows.Scan(&ord, &status); err != nil {
			t.Fatalf("scan statuses: %v", err)
		}
		out[ord] = status
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("statuses rows: %v", err)
	}
	return out
}

// bfRun — jeden beh backfillu v transakcii; apply commitne, dry-run rollbackne
// (rovnaká mechanika ako CLI). Chyba → rollback + návrat chyby volajúcemu.
func bfRun(t *testing.T, s hpStack, dryRun bool) (backfillStats, error) {
	t.Helper()
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	stats, rErr := runBackfillHypotheses(s.ctx, tx, dryRun, io.Discard, nilLogger())
	if rErr != nil {
		_ = tx.Rollback(s.ctx)
		return stats, rErr
	}
	if dryRun {
		if err := tx.Rollback(s.ctx); err != nil {
			t.Fatalf("rollback (dry-run): %v", err)
		}
		return stats, nil
	}
	if err := tx.Commit(s.ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return stats, nil
}

// bfOldFormatReport — historický report (pred S2): rejected claimy sú ešte
// v hypotheses[] s markerom elimination_reason, statusy lowercase/case mix.
func bfOldFormatReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "aktívna hypotéza", Status: "active"},
			{ID: "H2", Text: "dokázaná hypotéza", Status: "Proven"},
			{ID: "H3", Text: "vylúčená hypotéza", Status: "eliminated", EliminationReason: "protidôkaz v metrics"},
			{ID: "H4", Text: "claim zamietnutý gate", Status: agentloop.StatusUnresolved,
				EliminationReason: `citation gate: excerpt similarity 0.120 below threshold (evidence_id "abc")`},
			{ID: "H5", Text: "phantómový claim", Status: agentloop.StatusUnresolved,
				EliminationReason: agentloop.ReasonPhantomEvidenceIDs},
			{ID: "H6", Text: "neznámy status z modelu", Status: "weird-status"},
			{ID: "H7", Text: "text v reporte", Status: agentloop.StatusActive},
		},
	}
}

// TestBackfillHypothesesOldFormatApplyAndIdempotent — apply na starý report +
// AK-4: druhý beh nemení nič (0 update, 6 already-correct, 1 skip).
func TestBackfillHypothesesOldFormatApplyAndIdempotent(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos).String()
	rep := bfOldFormatReport()
	bfSeedReport(t, s, invID, rep, time.Now().UTC())

	// Stav pred backfillom = pôvodný defekt: všetko UNRESOLVED; ord 7 má
	// v DB iný text (drift) → musí sa preskočiť, nikdy slepý update.
	for i := 0; i < len(rep.Hypotheses)-1; i++ {
		bfSeedRow(t, s, invID, int32(i+1), rep.Hypotheses[i].Text, agentloop.StatusUnresolved)
	}
	bfSeedRow(t, s, invID, 7, "iný text v DB (drift)", agentloop.StatusUnresolved)

	stats, err := bfRun(t, s, false)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if stats.Investigations != 1 {
		t.Errorf("investigations = %d, očakávam 1", stats.Investigations)
	}
	if stats.Updated != 5 {
		t.Errorf("updated = %d, očakávam 5 (ACTIVE, PROVEN, ELIMINATED, 2× REJECTED_CLAIM)", stats.Updated)
	}
	if stats.Skipped != 1 {
		t.Errorf("skipped = %d, očakávam 1 (text mismatch ord 7)", stats.Skipped)
	}
	if stats.AlreadyCorrect != 1 {
		t.Errorf("already_correct = %d, očakávam 1 (ord 6 weird → UNRESOLVED už sedí)", stats.AlreadyCorrect)
	}
	wantUpd := map[string]int{
		agentloop.StatusActive:        1,
		agentloop.StatusProven:        1,
		"ELIMINATED":                  1,
		agentloop.StatusRejectedClaim: 2,
	}
	for status, n := range wantUpd {
		if stats.UpdatedByStatus[status] != n {
			t.Errorf("updated %s = %d, očakávam %d", status, stats.UpdatedByStatus[status], n)
		}
	}

	// Súhrn before/after (regresia S4a: After musí byť kópia Before + delty,
	// nikdy záporné počty).
	if stats.Before[agentloop.StatusUnresolved] != 7 {
		t.Errorf("before UNRESOLVED = %d, očakávam 7", stats.Before[agentloop.StatusUnresolved])
	}
	if stats.After[agentloop.StatusUnresolved] != 2 {
		t.Errorf("after UNRESOLVED = %d, očakávam 2 (ord 6 + drift ord 7)", stats.After[agentloop.StatusUnresolved])
	}
	if stats.After[agentloop.StatusRejectedClaim] != 2 || stats.After[agentloop.StatusActive] != 1 {
		t.Errorf("after = %+v, očakávam REJECTED_CLAIM=2 ACTIVE=1", stats.After)
	}

	got := bfStatuses(t, s, invID)
	want := map[int32]string{
		1: agentloop.StatusActive,
		2: agentloop.StatusProven,
		3: "ELIMINATED",
		4: agentloop.StatusRejectedClaim,
		5: agentloop.StatusRejectedClaim,
		6: agentloop.StatusUnresolved,
		7: agentloop.StatusUnresolved, // drift riadok nedotknutý
	}
	for ord, ws := range want {
		if got[ord] != ws {
			t.Errorf("ord %d status = %q, očakávam %q", ord, got[ord], ws)
		}
	}

	// AK-4: druhý beh je no-op (idempotentný).
	again, err := bfRun(t, s, false)
	if err != nil {
		t.Fatalf("backfill (rerun): %v", err)
	}
	if again.Updated != 0 || again.Planned != 0 {
		t.Errorf("rerun: updated=%d planned=%d, očakávam 0/0 (idempotencia)", again.Updated, again.Planned)
	}
	if again.AlreadyCorrect != 6 {
		t.Errorf("rerun: already_correct = %d, očakávam 6", again.AlreadyCorrect)
	}
	if again.Skipped != 1 {
		t.Errorf("rerun: skipped = %d, očakávam 1 (drift)", again.Skipped)
	}
	if after := bfStatuses(t, s, invID); len(after) != len(got) {
		t.Errorf("po rerun riadkov = %d, očakávam %d", len(after), len(got))
	}
}

// TestBackfillHypothesesDryRunNoMutation — dry-run vypíše plán (planned>0) a
// nemutuje; následný apply prejde (dry-run neotrávil stav).
func TestBackfillHypothesesDryRunNoMutation(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos).String()
	rep := bfOldFormatReport()
	bfSeedReport(t, s, invID, rep, time.Now().UTC())
	for i := range rep.Hypotheses {
		bfSeedRow(t, s, invID, int32(i+1), rep.Hypotheses[i].Text, agentloop.StatusUnresolved)
	}

	plan, err := bfRun(t, s, true)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if plan.Planned == 0 {
		t.Fatal("dry-run: planned = 0, očakávam plán zmien")
	}
	if plan.Updated != 0 {
		t.Errorf("dry-run: updated = %d, očakávam 0", plan.Updated)
	}
	for ord, status := range bfStatuses(t, s, invID) {
		if status != agentloop.StatusUnresolved {
			t.Fatalf("dry-run mutoval DB: ord %d status = %q", ord, status)
		}
	}

	applied, err := bfRun(t, s, false)
	if err != nil {
		t.Fatalf("apply po dry-run: %v", err)
	}
	if applied.Updated != plan.Planned {
		t.Errorf("apply updated = %d, dry-run planned = %d (majú sedieť)", applied.Updated, plan.Planned)
	}
}

// TestBackfillHypothesesNewFormatNoop — nový formát (rejected_claims[] + už
// správne statusy v E-06 via S2 persist path): verify-only, žiadny UPDATE.
func TestBackfillHypothesesNewFormatNoop(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos).String()
	rep := agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusActive},
		Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "prežívajúca hypotéza", Status: "active"}},
		RejectedClaims: []agentloop.Hypothesis{{
			ID: "claim-1", Text: "claim zamietnutý gate", Status: agentloop.StatusRejectedClaim,
			EliminationReason: "citation gate: no usable evidence — all cited evidence excerpts are empty or below minimal content",
		}},
	}
	bfSeedReport(t, s, invID, rep, time.Now().UTC())
	bfSeedRow(t, s, invID, 1, "prežívajúca hypotéza", agentloop.StatusActive)
	bfSeedRow(t, s, invID, 2, "claim zamietnutý gate", agentloop.StatusRejectedClaim)

	stats, err := bfRun(t, s, false)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if stats.Updated != 0 || stats.Planned != 0 {
		t.Errorf("updated=%d planned=%d, očakávam 0/0 (nový formát je už správny)", stats.Updated, stats.Planned)
	}
	if stats.AlreadyCorrect != 2 {
		t.Errorf("already_correct = %d, očakávam 2", stats.AlreadyCorrect)
	}
}

// TestBackfillHypothesesParseErrorRollsBack — neparsovateľný report: chyba
// nesie investigation_id, celá transakcia sa rollbackne (žiadny čiastočný
// stav — zmeny z predchádzajúceho reportu zmiznú).
func TestBackfillHypothesesParseErrorRollsBack(t *testing.T) {
	s := hpNewStack(t)
	base := time.Now().UTC()
	goodInv := hpSeedInv(t, s.ctx, s.repos).String()
	badInv := hpSeedInv(t, s.ctx, s.repos).String()

	good := agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved},
		Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "hypotéza na zmenu", Status: "active"}},
	}
	bfSeedReport(t, s, goodInv, good, base)
	bfSeedRow(t, s, goodInv, 1, "hypotéza na zmenu", agentloop.StatusUnresolved)
	// Poradie: dobrý report prvý (created_at nižší), rozbitý druhý.
	// JSON musí byť platný pre jsonb stĺpec, ale neparsovateľný do
	// agentloop.FinalReport (root_cause = string namiesto objektu).
	bfSeedReportRaw(t, s, badInv, []byte(`{"root_cause":"nie objekt"}`), base.Add(time.Second))

	_, err := bfRun(t, s, false)
	if err == nil {
		t.Fatal("očakávam chybu pre neparsovateľný report")
	}
	if !strings.Contains(err.Error(), badInv) {
		t.Errorf("chyba %q neobsahuje investigation_id %s", err.Error(), badInv)
	}
	if got := bfStatuses(t, s, goodInv)[1]; got != agentloop.StatusUnresolved {
		t.Errorf("po rollbacku ord 1 status = %q, očakávam UNRESOLVED (žiadny čiastočný stav)", got)
	}
}

// TestBackfillDesiredStatusAndTargets — unit: marker → REJECTED_CLAIM, inak
// produkčná normalizácia (case-insensitive, rovnaké WARN), ord-law 1..H + H+1..H+R.
func TestBackfillDesiredStatusAndTargets(t *testing.T) {
	log := &captureLogger{}
	cases := []struct {
		in   agentloop.Hypothesis
		want string
	}{
		{agentloop.Hypothesis{Status: "active"}, agentloop.StatusActive},
		{agentloop.Hypothesis{Status: " Active "}, agentloop.StatusActive},
		{agentloop.Hypothesis{Status: "proven"}, agentloop.StatusProven},
		{agentloop.Hypothesis{Status: "eliminated_all"}, "ELIMINATED"},
		{agentloop.Hypothesis{Status: "unresolved"}, agentloop.StatusUnresolved},
		{agentloop.Hypothesis{Status: "active", EliminationReason: "citation gate: x"}, agentloop.StatusRejectedClaim},
		{agentloop.Hypothesis{Status: "proven", EliminationReason: agentloop.ReasonPhantomEvidenceIDs}, agentloop.StatusRejectedClaim},
		{agentloop.Hypothesis{Status: "", EliminationReason: "protidôkaz"}, agentloop.StatusUnresolved},
	}
	for _, tc := range cases {
		if got := backfillDesiredStatus(tc.in, nilLogger()); got != tc.want {
			t.Errorf("status %q / reason %q → %q, očakávam %q", tc.in.Status, tc.in.EliminationReason, got, tc.want)
		}
	}
	// Neznámy status → UNRESOLVED + WARN (rovnaká produkčná cesta).
	if got := backfillDesiredStatus(agentloop.Hypothesis{Status: "weird-status"}, log); got != agentloop.StatusUnresolved {
		t.Fatalf("weird-status → %q, očakávam UNRESOLVED", got)
	}
	if got := countWarns(log, "hypothesis_status_normalized"); got != 1 {
		t.Errorf("WARN hypothesis_status_normalized = %d, očakávam 1", got)
	}

	// ord-law: 2 hypotézy + 1 rejected claim → ord 1,2,3; rejected priamo.
	targets := backfillTargets(agentloop.FinalReport{
		Hypotheses:     []agentloop.Hypothesis{{Text: "h1", Status: "active"}, {Text: "h2", Status: "eliminated"}},
		RejectedClaims: []agentloop.Hypothesis{{Text: "r1", Status: agentloop.StatusRejectedClaim}},
	}, nilLogger())
	if len(targets) != 3 {
		t.Fatalf("targets = %d, očakávam 3", len(targets))
	}
	wantTargets := []struct {
		ord    int32
		text   string
		status string
	}{
		{1, "h1", agentloop.StatusActive},
		{2, "h2", "ELIMINATED"},
		{3, "r1", agentloop.StatusRejectedClaim},
	}
	for i, want := range wantTargets {
		if targets[i].ord != want.ord || targets[i].text != want.text || targets[i].status != want.status {
			t.Errorf("target[%d] = (%d, %q, %q), očakávam (%d, %q, %q)",
				i, targets[i].ord, targets[i].text, targets[i].status, want.ord, want.text, want.status)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
