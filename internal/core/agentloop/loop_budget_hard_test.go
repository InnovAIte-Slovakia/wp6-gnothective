// Testy review finding: tvrdé graceful zastavenie runu pri vyčerpaní shared
// budget capov (ToolCallTotal/TokenTotal), meranie token overshootu zamietnutých
// odpovedí a structured atribúcia capu v reporte (AK-4). Čisto in-memory (fake
// LLM/ToolRunner/Recorder/Sink), rovnaký scripted precedens ako loop_test.go,
// loop_thrash_test.go a subagent_dispatch_test.go.
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// freshToolCall — tool_call s čerstvým query; fakeToolRunner vracia nový
// výsledok, takže thrash guard sa nespustí (validuje sa budget backstop).
func freshToolCall(i int) LLMResponse {
	return thrashToolCall("loki_query", fmt.Sprintf("q-%d", i))
}

// freshRunner — fakeToolRunner s unikátnym výsledkom na každé volanie (thrash
// guard sa nespustí; každý výsledok je nový dôkaz).
func freshRunner() *fakeToolRunner {
	n := 0
	return &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		n++
		return fmt.Sprintf("fresh payload %d from %s", n, tool), nil
	}}
}

// leadRequestCount — počet LEAD requestov (system prompt "INVESTIGATION LEAD");
// sub-agent requesty zdieľajú ten istý fakeLLM.
func leadRequestCount(reqs []LLMRequest) int {
	n := 0
	for _, r := range reqs {
		if strings.Contains(r.System, "INVESTIGATION LEAD") {
			n++
		}
	}
	return n
}

// assertBudgetAttribution — AK-4 konzistencia: structured blok sedí s
// budget_used snapshotom, limitmi behu aj verdict_reason, a je prítomný v
// serializovanom report.json.
func assertBudgetAttribution(t *testing.T, rep FinalReport, lim investigate.BudgetLimits, wantCap, wantReason string) {
	t.Helper()
	att := rep.BudgetAttribution
	if att == nil {
		t.Fatalf("budget_attribution chýba (cap=%s)", wantCap)
	}
	if att.TrippedCap != wantCap || att.StallReason != wantReason {
		t.Fatalf("tripped_cap=%q stall_reason=%q, čakám %q/%q", att.TrippedCap, att.StallReason, wantCap, wantReason)
	}
	if att.ToolCallsUsed != rep.BudgetUsed.ToolCalls || att.ToolCallsMax != lim.ToolCallTotal {
		t.Fatalf("tool_calls used/max=%d/%d, čakám %d/%d", att.ToolCallsUsed, att.ToolCallsMax, rep.BudgetUsed.ToolCalls, lim.ToolCallTotal)
	}
	if att.TokensUsed != rep.BudgetUsed.Tokens || att.TokensMax != lim.TokenTotal {
		t.Fatalf("tokens used/max=%d/%d, čakám %d/%d", att.TokensUsed, att.TokensMax, rep.BudgetUsed.Tokens, lim.TokenTotal)
	}
	if att.TokensRejected != rep.BudgetUsed.TokensRejected || att.ResponsesRejected != rep.BudgetUsed.ResponsesRejected {
		t.Fatalf("rejected tokens/responses=%d/%d, čakám %d/%d", att.TokensRejected, att.ResponsesRejected, rep.BudgetUsed.TokensRejected, rep.BudgetUsed.ResponsesRejected)
	}
	if want := stalledVerdictPrefix + wantReason; rep.VerdictReason != want {
		t.Fatalf("verdict_reason=%q, čakám %q", rep.VerdictReason, want)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal(report): %v", err)
	}
	for _, key := range []string{`"tripped_cap":"` + wantCap + `"`, `"stall_reason":"` + wantReason + `"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("report.json neobsahuje %s: %.400s", key, raw)
		}
	}
}

// TestAgentLoop_BudgetCallsGracefulStopAK1 — AK-1: 60 zdravých tool callov (bez
// thrashu) → graceful stop shared poolom pri 50: ErrBudgetCalls, použité calls
// presne 50 (nikdy viac), syntetizovaný UNRESOLVED/degraded report s
// budget_calls atribúciou (tripped_cap=tool_calls). LeadMaxSteps=60 izoluje
// pool trip (default parita LeadMaxSteps==ToolCallTotal by vrátila step limit).
func TestAgentLoop_BudgetCallsGracefulStopAK1(t *testing.T) {
	lim := investigate.DefaultBudgetLimits()
	lim.ToolCallTotal = 50
	lim.LeadMaxSteps = 60
	tr := freshRunner()
	resps := make([]LLMResponse, 0, 60)
	for i := 0; i < 60; i++ {
		resps = append(resps, freshToolCall(i))
	}
	llm := &fakeLLM{responses: resps}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetCalls) {
		t.Fatalf("Err=%v, čakám ErrBudgetCalls (graceful pool stop)", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 50 || rep.BudgetCallsUsed != 50 {
		t.Fatalf("tool_calls used=%d (calls_used=%d), čakám presne 50 (nikdy viac)",
			rep.BudgetUsed.ToolCalls, rep.BudgetCallsUsed)
	}
	if tr.calls != 50 {
		t.Fatalf("ToolRunner runs=%d, čakám 50 (odmietnutý call nesmie prejsť k handleru)", tr.calls)
	}
	if rep.RootCause.Status != StatusUnresolved || !rep.Degraded || rep.DegradedKind != DegradedKindBudgetExhausted {
		t.Fatalf("report status=%q degraded=%v kind=%q, čakám UNRESOLVED/degraded/budget_exhausted",
			rep.RootCause.Status, rep.Degraded, rep.DegradedKind)
	}
	assertBudgetAttribution(t, rep, lim, TrippedCapToolCalls, string(investigate.StallReasonBudgetCalls))
}

// TestAgentLoop_BudgetTokensOvershootAK2 — AK-2: prvý turn presne na normálnej
// hranici (550k z 600k, rezerva 50k), druhý turn ju prekročí → graceful stop.
// Zamietnutá odpoveď (1k) je už naúčtovaná poskytovateľom: BudgetUsed ju meria
// v tokens_rejected/responses_rejected, pool ostáva ≤ TokenTotal.
func TestAgentLoop_BudgetTokensOvershootAK2(t *testing.T) {
	lim := investigate.DefaultBudgetLimits()
	llm := &fakeLLM{responses: []LLMResponse{
		// 950k = normal limit (1000k − 50k rezerva): akceptované.
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q-1"}}`, 950000, 0),
		// +1k nad normal limit → ErrBudgetTokens; odpoveď už naúčtovaná.
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q-2"}}`, 1000, 0),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetTokens) {
		t.Fatalf("Err=%v, čakám ErrBudgetTokens", out.Err)
	}
	if len(llm.reqs) != 2 {
		t.Fatalf("requesty=%d, čakám 2 (žiadny turn po rejection)", len(llm.reqs))
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.Tokens > lim.TokenTotal {
		t.Fatalf("BudgetUsed.Tokens=%d > cap %d (pool nesmie rásť nad cap)", rep.BudgetUsed.Tokens, lim.TokenTotal)
	}
	if rep.BudgetUsed.Tokens != 950000 {
		t.Fatalf("BudgetUsed.Tokens=%d, čakám 950000 (kreditovaná spotreba)", rep.BudgetUsed.Tokens)
	}
	if rep.BudgetUsed.ResponsesRejected != 1 || rep.BudgetUsed.TokensRejected != 1000 {
		t.Fatalf("overshoot rejected tokens/responses=%d/%d, čakám 1000/1",
			rep.BudgetUsed.TokensRejected, rep.BudgetUsed.ResponsesRejected)
	}
	assertBudgetAttribution(t, rep, lim, TrippedCapTokens, string(investigate.StallReasonBudgetTokens))
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal(report): %v", err)
	}
	if !strings.Contains(string(raw), `"tokens_rejected":1000`) {
		t.Fatalf("report.json budget_used bez tokens_rejected=1000: %.400s", raw)
	}
}

// TestAgentLoop_StallReasonCapAttributionAK4 — AK-4: dve vetvy tripu (calls /
// tokens) → stall_reason + tripped_cap + used/max hodnoty v report.json sú
// vzájomne konzistentné (jeden snapshot guardu, jeden classifier).
func TestAgentLoop_StallReasonCapAttributionAK4(t *testing.T) {
	t.Run("calls", func(t *testing.T) {
		lim := investigate.DefaultBudgetLimits()
		lim.ToolCallTotal = 2
		lim.LeadMaxSteps = 10
		tr := freshRunner()
		llm := &fakeLLM{responses: []LLMResponse{
			freshToolCall(0), freshToolCall(1), freshToolCall(2),
		}}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
			EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})
		out := loop.Run(context.Background(), baseInput())
		if !errors.Is(out.Err, investigate.ErrBudgetCalls) {
			t.Fatalf("Err=%v, čakám ErrBudgetCalls", out.Err)
		}
		rep := sink.reports[0]
		assertBudgetAttribution(t, rep, lim, TrippedCapToolCalls, string(investigate.StallReasonBudgetCalls))
		if rep.BudgetAttribution.ToolCallsUsed != 2 || rep.BudgetAttribution.ToolCallsMax != 2 {
			t.Fatalf("calls used/max=%d/%d, čakám 2/2",
				rep.BudgetAttribution.ToolCallsUsed, rep.BudgetAttribution.ToolCallsMax)
		}
	})
	t.Run("tokens", func(t *testing.T) {
		lim := investigate.DefaultBudgetLimits()
		lim.TokenTotal = 1000 // rezerva 100 → normal limit 900
		llm := &fakeLLM{responses: []LLMResponse{
			resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q-1"}}`, 900, 0),
			resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q-2"}}`, 10, 0),
		}}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{},
			EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})
		out := loop.Run(context.Background(), baseInput())
		if !errors.Is(out.Err, investigate.ErrBudgetTokens) {
			t.Fatalf("Err=%v, čakám ErrBudgetTokens", out.Err)
		}
		rep := sink.reports[0]
		assertBudgetAttribution(t, rep, lim, TrippedCapTokens, string(investigate.StallReasonBudgetTokens))
		if rep.BudgetAttribution.TokensUsed != 900 || rep.BudgetAttribution.TokensMax != 1000 {
			t.Fatalf("tokens used/max=%d/%d, čakám 900/1000",
				rep.BudgetAttribution.TokensUsed, rep.BudgetAttribution.TokensMax)
		}
		if rep.BudgetAttribution.TokensRejected != 10 || rep.BudgetAttribution.ResponsesRejected != 1 {
			t.Fatalf("rejected=%d/%d, čakám 10/1",
				rep.BudgetAttribution.TokensRejected, rep.BudgetAttribution.ResponsesRejected)
		}
	})
}

// TestAgentLoop_SubBudgetTripEndsRun — propagácia: sub-agent
// vyčerpá shared ToolCallTotal → CELÝ run končí graceful (žiadny ďalší lead
// turn po tool_error), report je syntetizovaný so stall_reason vyčerpaného capu
// a BudgetUsed.ToolCalls == cap. Lead final_report v skripte zostáva
// nespotrebovaný — jeho konzumácia by znamenala pokračovanie leada.
func TestAgentLoop_SubBudgetTripEndsRun(t *testing.T) {
	lim := investigate.DefaultBudgetLimits()
	lim.ToolCallTotal = 5
	lim.LeadMaxSteps = 20
	tr := freshRunner()
	resps := []LLMResponse{
		// lead: call_agent spotrebuje 1. slot shared poolu.
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"dig"}}`, 5, 5),
	}
	for i := 0; i < 5; i++ {
		resps = append(resps, resp(fmt.Sprintf(`{"action":"tool_call","tool":"loki_query","args":{"query":"sq-%d"}}`, i), 5, 5))
	}
	resps = append(resps, finalReportResp()) // NESMIE sa spotrebovať
	llm := &fakeLLM{responses: resps}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetCalls) {
		t.Fatalf("Err=%v, čakám ErrBudgetCalls (sub-agent trip = koniec runu)", out.Err)
	}
	if got := leadRequestCount(llm.reqs); got != 1 {
		t.Fatalf("lead requesty=%d, čakám 1 (po sub-agent tripe žiadny ďalší lead turn)", got)
	}
	if len(llm.reqs) != 6 {
		t.Fatalf("requesty=%d, čakám 6 (1 lead + 5 sub-agent; posledný call odmietnutý poolom)", len(llm.reqs))
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 5 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 5 (cap, nikdy viac)", rep.BudgetUsed.ToolCalls)
	}
	if rep.RootCause.Status != StatusUnresolved || !rep.Degraded {
		t.Fatalf("status=%q degraded=%v, čakám UNRESOLVED/degraded (graceful stall report)",
			rep.RootCause.Status, rep.Degraded)
	}
	assertBudgetAttribution(t, rep, lim, TrippedCapToolCalls, string(investigate.StallReasonBudgetCalls))
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
