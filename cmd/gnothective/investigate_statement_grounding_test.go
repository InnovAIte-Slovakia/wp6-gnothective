package main

// D13 (review finding phase-1) — wiring testy statement groundingu v
// reportSinkAdapter: flag-first mód (statementGroundingEnforce=false) nemení
// status, enforce mód (explicitný parameter) flipuje IBA PROVEN. Čisté (bez
// DB), store = fakeEvidenceRepo s jedným dôkazom.

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// statementGroundingFixture — sink + evidence id + logger nad jedným MinIO
// dôkazom (rovnaký text ako 814e83c8 fixture: čísla 9000/37120, IP:port,
// minio stack stopa pre svc kotvu).
func statementGroundingFixture(t *testing.T) (*reportSinkAdapter, *captureLogger, string) {
	t.Helper()
	evidID := store.NewID().String()
	raw := `2026-10-21T12:55:19Z | msg="Unable to write to client." cause="write tcp 203.0.113.183:9000->203.0.113.139:37120: write: connection reset by peer" ` +
		`stack="/q/.q/sources/gopath/src/github.com/minio/minio/cmd/fs-v1.go:450"`
	evRepo := &fakeEvidenceRepo{last: &store.Evidence{
		ID:        mustUUID(t, evidID),
		RawResult: []byte(raw),
	}}
	log := &captureLogger{}
	sink := newReportSink(&fakeReportRepo{}, evRepo, nil, nil, log)
	sink.threshold = 0.95
	return sink, log, evidID
}

// groundedStatement — statement podložený dôkazom (žiadny flag ani v enforce
// móde).
const groundedStatement = "MinIO at 203.0.113.183:9000 resets reads from 203.0.113.139:37120 with 'connection reset by peer'."

// fabricatedStatement — statement s vymysleným číslom (93.7%), ktoré dôkaz
// nemá (obsahuje len porty/IP).
const fabricatedStatement = "MinIO at 203.0.113.183:9000 aborted 93.7% of reads from 203.0.113.139:37120."

// TestApplyStatementGroundingFlagFirstToggleOff — vypnutý toggle (explicitné
// false, pôvodný S1 flag-first mód): WARN statement_grounding_would_flip,
// status PROVEN ostáva, verdict_reason nemá downgrade segment. Po S1b
// kalibrácii je live default true (enforce), preto sa flag-first cesta testuje
// explicitným parametrom.
func TestApplyStatementGroundingFlagFirstToggleOff(t *testing.T) {
	sink, log, evidID := statementGroundingFixture(t)
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
		Status: agentloop.StatusProven, Statement: fabricatedStatement, EvidenceIDs: []string{evidID},
	}}
	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, false)
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (flag-first nemení status)", out.RootCause.Status)
	}
	if out.RootCause.EliminationReason != "" || out.VerdictReason != "" {
		t.Fatalf("reason=%q verdict_reason=%q, čakám prázdne", out.RootCause.EliminationReason, out.VerdictReason)
	}
	warns := 0
	for _, e := range log.warns {
		if e.msg == "statement_grounding_would_flip" {
			warns++
			if _, ok := e.kv["tokens"]; !ok {
				t.Fatal("would_flip WARN nemá tokens")
			}
		}
	}
	if warns != 1 {
		t.Fatalf("statement_grounding_would_flip WARN=%d, čakám 1", warns)
	}
}

// TestApplyStatementGroundingLiveDefaultEnforces — S1b: LIVE default
// (statementGroundingEnforce = true) musí flipnúť fabricovaný statement.
// Pin rozhodnutia: kalibrácia dala FP 0/52 ∧ TP 4/4 → phase-0 gate splnený.
func TestApplyStatementGroundingLiveDefaultEnforces(t *testing.T) {
	if !statementGroundingEnforce {
		t.Fatal("statementGroundingEnforce=false — S1b kalibrácia mala zapnúť enforce (FP 0/52, TP 4/4)")
	}
	sink, log, evidID := statementGroundingFixture(t)
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
		Status: agentloop.StatusProven, Statement: fabricatedStatement, EvidenceIDs: []string{evidID},
	}}
	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (live default = enforce)", out.RootCause.Status)
	}
	warns := 0
	for _, e := range log.warns {
		if e.msg == "statement_not_grounded" {
			warns++
		}
	}
	if warns != 1 {
		t.Fatalf("statement_not_grounded WARN=%d, čakám 1", warns)
	}
}

// TestApplyStatementGroundingEnforceFlips — enforce mód: PROVEN →
// UNRESOLVED + elimination_reason=statement_not_grounded + verdict_reason
// segment + WARN statement_not_grounded; evidence_ids zostávajú.
func TestApplyStatementGroundingEnforceFlips(t *testing.T) {
	sink, log, evidID := statementGroundingFixture(t)
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
		Status: agentloop.StatusProven, Statement: fabricatedStatement, EvidenceIDs: []string{evidID},
	}}
	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, true)
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (enforce flip)", out.RootCause.Status)
	}
	if out.RootCause.EliminationReason != "statement_not_grounded" {
		t.Fatalf("elimination_reason=%q, čakám statement_not_grounded", out.RootCause.EliminationReason)
	}
	if !strings.Contains(out.VerdictReason, "statement not grounded") {
		t.Fatalf("verdict_reason=%q, čakám downgrade segment", out.VerdictReason)
	}
	if len(out.RootCause.EvidenceIDs) != 1 {
		t.Fatalf("evidence_ids=%v, čakám zachované", out.RootCause.EvidenceIDs)
	}
	warns := 0
	for _, e := range log.warns {
		if e.msg == "statement_not_grounded" {
			warns++
		}
	}
	if warns != 1 {
		t.Fatalf("statement_not_grounded WARN=%d, čakám 1", warns)
	}
}

// TestApplyStatementGroundingNoopMatrix — grounded statement a ne-PROVEN
// statusy: enforce mód nesmie nič zmeniť (žiadny WARN, žiadny flip).
func TestApplyStatementGroundingNoopMatrix(t *testing.T) {
	cases := []struct {
		name      string
		status    string
		statement string
	}{
		{"grounded proven", agentloop.StatusProven, groundedStatement},
		{"fabricated unresolved", agentloop.StatusUnresolved, fabricatedStatement},
		{"fabricated eliminated_all", agentloop.StatusEliminatedAll, fabricatedStatement},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink, log, evidID := statementGroundingFixture(t)
			rep := agentloop.FinalReport{RootCause: agentloop.RootCause{
				Status: tc.status, Statement: tc.statement, EvidenceIDs: []string{evidID},
			}}
			out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)
			if out.RootCause.Status != tc.status {
				t.Fatalf("status=%q, čakám %q (no-op)", out.RootCause.Status, tc.status)
			}
			if out.RootCause.EliminationReason != "" || out.VerdictReason != "" {
				t.Fatalf("reason=%q vr=%q, čakám prázdne", out.RootCause.EliminationReason, out.VerdictReason)
			}
			if len(log.warns) != 0 {
				t.Fatalf("warns=%d, čakám 0", len(log.warns))
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
