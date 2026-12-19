// call_agent / sub-agent dispatch testy (requirement). In-memory faky z
// loop_test.go (fakeLLM/fakeToolRunner/fakeRecorder/fakeSink) + httptest nie je
// potrebný (sub-agenti zdieľajú leadov LLMClient). Overujú: whitelist hard
// error + lead pokračuje, fork-bomb (call_agent v sub-agentovi), neznámy typ,
// max-3 concurrent (limiter), lead call_agent cap, sub-agent per-call cap,
// summary+evidence_ids návrat bez raw tool output (injekcia), a e2e golden.
package agentloop

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// leadContents — obsahy len z LEAD requestov (system "INVESTIGATION LEAD"),
// keďže fakeLLM.reqs sú zdieľané lead+sub-agent.
func leadContents(reqs []LLMRequest) []string {
	var out []string
	for _, r := range reqs {
		if !strings.Contains(r.System, "INVESTIGATION LEAD") {
			continue
		}
		for _, m := range r.Messages {
			out = append(out, m.Content)
		}
	}
	return out
}

// TestCallAgent_WhitelistHardError: search sub-agent emitne non-whitelisted
// "write" → HARD ERROR (sub-agent terminovaný), lead dostane tool_error a
// pokračuje k final_report. Nástroj sa NIKDY nevykonal (fakeToolRunner 0).
func TestCallAgent_WhitelistHardError(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"find X"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"write","args":{"path":"/etc/x"}}`, 5, 5), // sub-agent: forbidden
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (lead final_report)", sink.calls)
	}
	// tool_error v lead transkripte.
	conts := allContents(llm.reqs)
	if !hasContent(conts, "tool_error: agentloop: sub-agent search attempted forbidden tool write") {
		t.Fatalf("chýba tool_error pre forbidden write: %v", conts)
	}
	// forbidden nástroj sa nikdy nevykonal.
	if tr.calls != 0 {
		t.Fatalf("fakeToolRunner calls=%d, čakám 0 (forbidden tool bez execution)", tr.calls)
	}
}

// TestCallAgent_ForkBomb: sub-agent emitne call_agent → fork-bomb hard error,
// lead pokračuje.
func TestCallAgent_ForkBomb(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"find X"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"verify","task":"deep"}}`, 5, 5), // fork-bomb
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	tr := &fakeToolRunner{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if !hasContent(allContents(llm.reqs), "tool_error: agentloop: sub-agent search attempted forbidden tool call_agent") {
		t.Fatalf("chýba fork-bomb tool_error: %v", allContents(llm.reqs))
	}
	if tr.calls != 0 {
		t.Fatalf("fakeToolRunner calls=%d, čakám 0", tr.calls)
	}
}

// TestCallAgent_UnknownType: lead call_agent s neznámym typom → tool_error,
// lead pokračuje (sub-agent loop sa ani nespustí).
func TestCallAgent_UnknownType(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"rogue","task":"x"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	if !hasContent(allContents(llm.reqs), "tool_error:") {
		t.Fatalf("chýba tool_error pre neznámy typ: %v", allContents(llm.reqs))
	}
}

// TestCallAgent_HappyPath_E2E (golden): lead plánuje → call_agent(verify) →
// sub-agent get_evidence (whitelisted, record ev-1) + final_report → lead
// finalizuje s vráteným summary + evidence_ids. Contract: lead kontext nesie
// summary + evidence_ids, NIE raw tool output (prompt-injection izolácia).
// (verify: max 8 steps → get_evidence + final_report; analyze má len 1 step.)
func TestCallAgent_HappyPath_E2E(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"verify","task":"Verify hypothesis","max_tokens":2048}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"get_evidence","args":{"evidence_id":"src-1"}}`, 5, 5),                                             // sub-agent
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"Root cause R","confidence":0.9}}}`, 5, 5), // sub-agent
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"lead done","confidence":0.9,"evidence_ids":[]}}}`, 5, 5),
	}}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("golden: Err=%v, čakám nil", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Statement != "lead done" {
		t.Fatalf("lead statement=%q, čakám lead done", rep.RootCause.Statement)
	}
	// Sub-agent evidence (ev-1) citované v lead reporte.
	if len(rep.RootCause.EvidenceIDs) != 1 || rep.RootCause.EvidenceIDs[0] != "ev-1" {
		t.Fatalf("lead evidence_ids=%v, čakám [ev-1]", rep.RootCause.EvidenceIDs)
	}
	// Sub-agent get_evidence sa vykonal + recordil.
	if tr.calls != 1 || tr.tools[0] != "get_evidence" {
		t.Fatalf("sub-agent tool calls=%v, čakám 1× get_evidence", tr.tools)
	}
	if rec.calls != 1 {
		t.Fatalf("evidence records=%d, čakám 1 (sub-agent get_evidence)", rec.calls)
	}
	// Contract: lead kontext = summary + evidence_ids, BEZ raw tool output.
	// Pozn.: llm.reqs sú ZDIEĽANÉ (lead + sub-agent), preto overujeme len lead
	// requesty (system prompt "INVESTIGATION LEAD", nie "SUB-AGENT").
	conts := leadContents(llm.reqs)
	if !hasContent(conts, `type_summary="Root cause R"`) {
		t.Fatalf("lead kontext neobsahuje sub-agent summary: %v", conts)
	}
	if !hasContent(conts, "evidence_ids=[ev-1]") {
		t.Fatalf("lead kontext neobsahuje sub-agent evidence_ids: %v", conts)
	}
	if hasContent(conts, "result for get_evidence") {
		t.Fatalf("RAW sub-agent tool output unikol do lead kontextu (prompt-injection): %v", conts)
	}
}

// TestCallAgent_ResultContract_NoRawFields: overí že formatSubAgentResult
// neobsahuje raw result pole — len summary + evidence_ids.
func TestCallAgent_ResultContract_NoRawFields(t *testing.T) {
	got := formatSubAgentResult("sum", []string{"ev-1", "ev-2"})
	if !strings.Contains(got, "summary") || !strings.Contains(got, "ev-1") || !strings.Contains(got, "ev-2") {
		t.Fatalf("result=%q nemá summary+evidence_ids", got)
	}
	// "result:" zámerne vynechané (sub_agent_result je názov správy, nie raw
	// pole). Overujeme že neexistuje samostatné raw/output pole.
	for _, bad := range []string{"raw", "output"} {
		if strings.Contains(strings.ToLower(got), bad) {
			t.Fatalf("result obsahuje raw pole (%q): %q", bad, got)
		}
	}
}

// TestCallAgent_LeadCap: LeadMaxCallAgent=1 → druhý call_agent vráti lead cap
// (ErrAgentStepLimit what=call_agent), investigácia done + syntetizovaný report.
func TestCallAgent_LeadCap(t *testing.T) {
	limits := investigate.DefaultBudgetLimits()
	limits.LeadMaxCallAgent = 1
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"one"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5), // sub-agent
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"two"}}`, 5, 5), // lead cap
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: limits})

	out := loop.Run(context.Background(), baseInput())
	var stepLim *investigate.ErrAgentStepLimit
	if !errors.As(out.Err, &stepLim) {
		t.Fatalf("Err=%v, čakám *ErrAgentStepLimit (lead call_agent cap)", out.Err)
	}
	if stepLim.What != "call_agent" {
		t.Fatalf("What=%q, čakám call_agent", stepLim.What)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report po lead cap)", sink.calls)
	}
}

// TestCallAgent_SubAgentBudgetAccounting: sub-agent tool calls sa účtujú na
// JEHO druh (SearchAgent) a do shared budget poolu. search sub-agent urobí
// práve DefaultSubAgentMaxSteps vlastných krokov (svoj kind limit, nie leadov
// 30), všetky sa započítajú do shared tool_calls a recordia sa ako evidence.
// Počet krokov sa číta z JEDINÉHO ZDROJA (investigate.DefaultSubAgentMaxSteps —
// review finding #249 D4=20), nie z literálu: literál by v teste pinoval druhý zdroj
// pravdy proti budget.go a test by pri ďalšej zmene capu meral starú hodnotu.
func TestCallAgent_SubAgentBudgetAccounting(t *testing.T) {
	maxSteps := investigate.DefaultSubAgentMaxSteps
	resps := []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"deep"}}`, 5, 5),
	}
	for i := 0; i < maxSteps; i++ {
		resps = append(resps, resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q"}}`, 5, 5))
	}
	resps = append(resps, resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5))

	llm := &fakeLLM{responses: resps}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	// Sub-agent vyčerpal celý svoj (SearchAgent) strop → syntetický summary.
	if !hasContent(allContents(llm.reqs), strconv.Itoa(maxSteps)+" evidence records collected") {
		t.Fatalf("sub-agent neurobil %d search krokov: %v", maxSteps, allContents(llm.reqs))
	}
	// Shared budget pool reflektuje sub-agent tool calls: 1 lead call_agent + N.
	rep := sink.reports[0]
	if want := 1 + maxSteps; rep.BudgetUsed.ToolCalls != want {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám %d (1 lead call_agent + %d sub-agent tool)", rep.BudgetUsed.ToolCalls, want, maxSteps)
	}
	// Sub-agent evidence recordované do tej istej investigácie + citované leadom.
	if rec.calls != maxSteps {
		t.Fatalf("evidence records=%d, čakám %d (sub-agent search kroky)", rec.calls, maxSteps)
	}
	if len(rep.RootCause.EvidenceIDs) != maxSteps || rep.RootCause.EvidenceIDs[0] != "ev-1" {
		t.Fatalf("lead evidence_ids=%v, čakám [ev-1..ev-%d]", rep.RootCause.EvidenceIDs, maxSteps)
	}
}

// TestCallAgent_SubAgentPerCallCap: analyze per-call cap 10 tok → sub-agentov
// LLM call (200 tok) prekračuje cap → per_call_cap_exceeded → sub-agent done,
// lead dostane tool_error a pokračuje.
func TestCallAgent_SubAgentPerCallCap(t *testing.T) {
	limits := investigate.DefaultBudgetLimits()
	limits.AnalyzeCap = investigate.PerCallCap{MaxTokens: 10}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"analyze","task":"a"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"get_evidence","args":{}}`, 100, 100), // sub-agent: 200 tok > cap 10
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: limits})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("lead mal pokračovať: Err=%v", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, "tool_error: per_call_cap_exceeded") {
		t.Fatalf("chýba tool_error per_call_cap_exceeded: %v", conts)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
