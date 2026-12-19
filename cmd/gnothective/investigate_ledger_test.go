package main

// review finding (nález 5/AK-5): kniha tool callov — per-kind counters
// (agentloop) vs autoritatívny budget_used.tool_calls (guard) vs evidence
// riadky (store). Testy: identity s nulovým rezíduom, rezíduové cesty
// s const dôvodmi, perzistencia v report.json (riadok aj dokument) a
// validácia report.json schémou. Bez DB a LLM (in-memory fakey z
// investigate_adapters_test.go).

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/reportgen"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ledgerRows — evidence snapshot pre test: seed riadky + reálne tool výsledky
// + jedna E14 tool_error obálka.
func ledgerRows() []store.Evidence {
	return []store.Evidence{
		{Tool: clusterContextSeedTool, RawResult: []byte(`{"source":"problem_cluster"}`)},
		{Tool: clusterContextSeedTool, RawResult: []byte(`{"source":"problem_instance"}`)},
		{Tool: "loki_query", RawResult: []byte("log line")},
		{Tool: "prom_query", RawResult: []byte("metric value")},
		{Tool: "loki_query", RawResult: []byte("log line 2")},
		{Tool: "tempo_trace", RawResult: []byte("trace span")},
		{Tool: "db_select", RawResult: []byte(`{"type":"tool_error","tool":"db_select","query":"q","class":"error","ts":"2026-10-27T00:00:00Z","error":"boom"}`)},
	}
}

// TestToolCallLedger_IdentityZeroDifference — kniha sa vyrovná na ±0:
// budget_total == real + skipped + refetch + unknown + verifier + agent a
// evidence_rows == real + unknown + seed_rows. difference = 0, žiadne dôvody.
func TestToolCallLedger_IdentityZeroDifference(t *testing.T) {
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{rows: ledgerRows()}, nil, nil, nilLogger())
	rep := dataLimitedReport()
	rep.BudgetUsed = investigate.BudgetUsed{ToolCalls: 10}
	rep.RealToolCalls = 4
	rep.SkippedToolCalls = 1
	rep.RefetchAttempts = 2
	rep.UnknownToolAttempts = 1
	rep.VerifierCalls = 1
	rep.AgentCalls = 1
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Save nezapísal report (lastCreate nil)")
	}
	var doc struct {
		Ledger *agentloop.ToolCallLedger `json:"tool_call_ledger"`
	}
	if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if doc.Ledger == nil {
		t.Fatalf("report.json nemá tool_call_ledger (riadok aj dokument majú niesť knihu): %s", repo.lastCreate.JSON)
	}
	l := doc.Ledger
	want := agentloop.ToolCallLedger{
		BudgetTotal: 10, RealToolCalls: 4, SkippedCalls: 1, RefetchCalls: 2,
		UnknownToolAttempts: 1, VerifierCalls: 1, AgentCalls: 1,
		EvidenceRows: 7, SeedRows: 2, Difference: 0,
	}
	if l.BudgetTotal != want.BudgetTotal || l.RealToolCalls != want.RealToolCalls ||
		l.SkippedCalls != want.SkippedCalls || l.RefetchCalls != want.RefetchCalls ||
		l.UnknownToolAttempts != want.UnknownToolAttempts || l.VerifierCalls != want.VerifierCalls ||
		l.AgentCalls != want.AgentCalls || l.EvidenceRows != want.EvidenceRows ||
		l.SeedRows != want.SeedRows || l.Difference != want.Difference {
		t.Fatalf("ledger = %+v, čakám %+v", *l, want)
	}
	if len(l.DifferenceReasons) != 0 {
		t.Fatalf("difference=0 → žiadne reasons, got %v", l.DifferenceReasons)
	}
	if err := reportgen.ValidateReport(repo.lastCreate.JSON); err != nil {
		t.Fatalf("report.json s knihou musí validovať: %v", err)
	}
}

// TestToolCallLedger_DifferenceReasons — rezíduá sa nikdy nezamlčia:
// chýbajúci budget slot (counter neexistuje) a chýbajúci evidence riadok
// (sub-agent zlyhanie bez E14 zápisu) menujú const triedy, difference je
// súčet absolútnych rezíduí.
func TestToolCallLedger_DifferenceReasons(t *testing.T) {
	repo := &fakeReportRepo{}
	rows := []store.Evidence{
		{Tool: "loki_query", RawResult: []byte("log line")},
		{Tool: "prom_query", RawResult: []byte("metric value")},
	}
	sink := newReportSink(repo, &fakeEvidenceRepo{rows: rows[:1]}, nil, nil, nilLogger())
	rep := dataLimitedReport()
	// tally = real 2 + skip 1 = 3, budget 4 → +1 untraced slot.
	rep.BudgetUsed = investigate.BudgetUsed{ToolCalls: 4}
	rep.RealToolCalls = 2
	rep.SkippedToolCalls = 1
	// expected evidence = real 2 + unknown 0 + seed 0 = 2, rows 1 → -1.
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var doc struct {
		Ledger *agentloop.ToolCallLedger `json:"tool_call_ledger"`
	}
	if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if doc.Ledger == nil {
		t.Fatalf("report.json nemá tool_call_ledger: %s", repo.lastCreate.JSON)
	}
	if doc.Ledger.Difference != 2 {
		t.Fatalf("difference=%d, čakám 2 (|budget +1| + |evidence -1|)", doc.Ledger.Difference)
	}
	got := doc.Ledger.DifferenceReasons
	want := []string{
		agentloop.LedgerReasonUnaccountedBudgetCalls,
		agentloop.LedgerReasonSubagentToolErrorNoEvidence,
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("difference_reasons=%v, čakám %v", got, want)
	}
	if err := reportgen.ValidateReport(repo.lastCreate.JSON); err != nil {
		t.Fatalf("report.json s rezíduom musí validovať (schéma je tolerantná): %v", err)
	}
}

// TestToolCallLedger_UpdatePathCarriesLedger — Update vetva nesie knihu tiež
// (rovnaká write-through cesta ako Create).
func TestToolCallLedger_UpdatePathCarriesLedger(t *testing.T) {
	repo := &fakeReportRepo{existing: &store.Report{
		ID: store.NewID(), InvestigationID: store.NewID(),
		RootCauseStatus: agentloop.StatusUnresolved, Markdown: "x",
	}}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sink.Save(context.Background(), store.NewID().String(), dataLimitedReport()); err != nil {
		t.Fatalf("Save (update): %v", err)
	}
	if repo.lastUpdate == nil {
		t.Fatal("Save nezapísal report (lastUpdate nil)")
	}
	var doc struct {
		Ledger *agentloop.ToolCallLedger `json:"tool_call_ledger"`
	}
	if err := json.Unmarshal(repo.lastUpdate.JSON, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if doc.Ledger == nil {
		t.Fatalf("update vetva nemá tool_call_ledger: %s", repo.lastUpdate.JSON)
	}
	if doc.Ledger.Difference != 0 {
		t.Fatalf("prázdny beh: difference=%d, čakám 0 (0 budget, 0 riadkov)", doc.Ledger.Difference)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
