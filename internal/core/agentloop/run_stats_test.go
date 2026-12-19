package agentloop

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// K5: per-run tool-discovery counters (refetch_attempts +
// unknown_tool_attempts) sledované agentloopom a exponované vo FinalReport
// (report.json). Fenotyp B (model skúša neexistujúce nástroje → unknown_
// tool_attempts) + fenotyp D (lazy UNRESOLVED → refetch_attempts gate).

// TestRunStats_UnknownToolIncrementsCounter — neznámy nástroj (mimo registra)
// → tool_error do kontextu (loop pokračuje, handler NEvolaný) + unknown_tool_
// attempts = 1. Counter sa prepíše aj do uloženého reportu (report.json → m3
// brána ho číta v subRealLLM).
func TestRunStats_UnknownToolIncrementsCounter(t *testing.T) {
	reg := tools.NewCatalog()
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"backdoor_tool","args":{"query":"x"}}`, 5, 5),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (neznámy tool → tool_error, nie crash investigácie)", out.Err)
	}
	if loop.unknownToolAttempts != 1 {
		t.Fatalf("unknownToolAttempts=%d, čakám 1 (jeden neznámy nástroj backdoor_tool)", loop.unknownToolAttempts)
	}
	if len(sink.reports) != 1 || sink.reports[0].UnknownToolAttempts != 1 {
		t.Fatalf("report.UnknownToolAttempts nekopíruje loop counter (reports=%d)", len(sink.reports))
	}
	// Handler NEvolaný pre neznámy nástroj (registry lookup zlyhal skôr).
	if tr, ok := loop.tools.(*fakeToolRunner); ok {
		for _, tl := range tr.tools {
			if tl == "backdoor_tool" {
				t.Fatalf("backdoor_tool vykonaný napriek neznámemu názvu (registry lookup zlyhal)")
			}
		}
	}
}

// TestRunStats_RefetchIncrementsCounter — refetch_evidence volanie → refetch_
// attempts = 1 (počíta sa pokus, nie až úspešný fetch). Counter sa prepíše do
// reportu.
func TestRunStats_RefetchIncrementsCounter(t *testing.T) {
	reg := tools.NewCatalog()
	fetch := &fakeFetcher{raw: []byte("evidence raw text")}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"ev-xyz"}}`, 5, 5),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceFetcher: fetch, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if loop.refetchAttempts != 1 {
		t.Fatalf("refetchAttempts=%d, čakám 1 (jeden refetch_evidence pokus)", loop.refetchAttempts)
	}
	if len(sink.reports) != 1 || sink.reports[0].RefetchAttempts != 1 {
		t.Fatalf("report.RefetchAttempts nekopíruje loop counter (reports=%d)", len(sink.reports))
	}
}

// TestRunStats_CountersResetPerRun — counters sa resetujú na začiatku každého
// Run() (behavior-preserving: druhý beh toho istého agenta nezačína s hodnotami
// prvého behu).
func TestRunStats_CountersResetPerRun(t *testing.T) {
	reg := tools.NewCatalog()
	fetch := &fakeFetcher{raw: []byte("raw")}

	// Beh 1: jeden refetch → refetchAttempts = 1.
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"a"}}`, 5, 5),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceFetcher: fetch, ReportSink: &fakeSink{}, Tools: reg})
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("beh 1: Err=%v", out.Err)
	}
	if loop.refetchAttempts != 1 {
		t.Fatalf("beh 1 refetchAttempts=%d, čakám 1", loop.refetchAttempts)
	}

	// Beh 2: ten istý agent, pre-scriptuj llm na finálny report bez refetchu a
	// bez unknown nástroja (in-place reset faku, keďže llm je viazaný v konštrukcii)
	// → counters sa musia resetovať na 0.
	llm.calls = 0
	llm.responses = []LLMResponse{finalReportResp()}
	llm.reqs = nil
	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("beh 2: Err=%v", out.Err)
	}
	if loop.refetchAttempts != 0 || loop.unknownToolAttempts != 0 {
		t.Fatalf("beh 2 reset zlyhal: refetch=%d unknown=%d, čakám 0/0", loop.refetchAttempts, loop.unknownToolAttempts)
	}
	// review finding (#218 nález 5/AK-5): per-kind counters majú rovnakú per-run
	// životnosť — druhý beh nesmie dediť triedy callov prvého.
	if loop.realToolCalls != 0 || loop.skippedToolCalls != 0 || loop.verifierCalls != 0 || loop.agentCalls != 0 {
		t.Fatalf("beh 2 reset tried zlyhal: real=%d skipped=%d verifier=%d agent=%d, čakám 0/0/0/0",
			loop.realToolCalls, loop.skippedToolCalls, loop.verifierCalls, loop.agentCalls)
	}
}

// TestRunStats_PerKindCallCounters — review finding (#218 nález 5/AK-5): každý budget
// slot padá do PRÁVE jednej triedy — refetch / vykonaný tool (real) / unknown
// nástroj. Súčet tried sa musí rovnať autoritatívnemu BudgetUsed.ToolCalls
// (identita, ktorú v report.json skladá adaptérový ledger); loop ledger
// NESTAVIA (D5: store prístup má adaptér).
func TestRunStats_PerKindCallCounters(t *testing.T) {
	reg := tools.NewCatalog()
	fetch := &fakeFetcher{raw: []byte("evidence raw text")}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"ev-xyz"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q1"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"backdoor_tool","args":{"query":"x"}}`, 5, 5),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceFetcher: fetch,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, Tools: reg,
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if loop.refetchAttempts != 1 || loop.realToolCalls != 1 || loop.unknownToolAttempts != 1 || loop.skippedToolCalls != 0 {
		t.Fatalf("loop counters: refetch=%d real=%d unknown=%d skipped=%d, čakám 1/1/1/0",
			loop.refetchAttempts, loop.realToolCalls, loop.unknownToolAttempts, loop.skippedToolCalls)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 3 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 3 (refetch + real + unknown)", rep.BudgetUsed.ToolCalls)
	}
	if rep.RealToolCalls != 1 || rep.SkippedToolCalls != 0 || rep.RefetchAttempts != 1 ||
		rep.UnknownToolAttempts != 1 || rep.VerifierCalls != 0 || rep.AgentCalls != 0 {
		t.Fatalf("report counters: real=%d skipped=%d refetch=%d unknown=%d verifier=%d agent=%d, čakám 1/0/1/1/0/0",
			rep.RealToolCalls, rep.SkippedToolCalls, rep.RefetchAttempts,
			rep.UnknownToolAttempts, rep.VerifierCalls, rep.AgentCalls)
	}
	if got := reportCallTally(rep); got != rep.BudgetUsed.ToolCalls {
		t.Fatalf("identita tried: súčet=%d != budget_used.tool_calls=%d (call bez triedy)", got, rep.BudgetUsed.ToolCalls)
	}
	if rep.ToolCallLedger != nil {
		t.Fatal("loop nesmie stavať ToolCallLedger (skladá ho prepareReport z counters + store riadkov)")
	}
}

// TestRunStats_SkipAndAgentCallClasses — review finding (#218 nález 5/AK-5): skip vetvy
// (sub-agent-only guard, requirement identický prázdny výsledok) a call_agent slot
// majú vlastné triedy. Skip = slot spotrebovaný bez vykonania toolu; call_agent
// slot je oddelený od sub-agentových vnútorných tool callov (tie sú real).
func TestRunStats_SkipAndAgentCallClasses(t *testing.T) {
	reg := tools.NewCatalog()
	emptyResult := func(string, map[string]any) (string, error) { return `{"empty":true}`, nil }
	tr := &fakeToolRunner{resultFn: emptyResult}
	sameCall := resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q"}}`, 5, 5)
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"gitlab_create_issue","args":{"query":"x"}}`, 5, 5), // sub-agent-only skip
		sameCall, // 3× identický prázdny výsledok → real
		sameCall,
		sameCall,
		sameCall, // 4. identický prázdny → requirement skip
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"find X"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"sub"}}`, 5, 5), // sub-agent real
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink,
		Tools: reg, SubAgentOnlyTools: []string{"gitlab_create_issue"},
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if loop.skippedToolCalls != 2 {
		t.Fatalf("skippedToolCalls=%d, čakám 2 (sub-agent-only skip + T-939 empty dedupe skip)", loop.skippedToolCalls)
	}
	if loop.realToolCalls != 4 {
		t.Fatalf("realToolCalls=%d, čakám 4 (3× prázdny lead výsledok + 1 sub-agent tool)", loop.realToolCalls)
	}
	if loop.agentCalls != 1 {
		t.Fatalf("agentCalls=%d, čakám 1 (jeden call_agent slot)", loop.agentCalls)
	}
	rep := sink.reports[0]
	if got := reportCallTally(rep); got != rep.BudgetUsed.ToolCalls {
		t.Fatalf("identita tried: súčet=%d != budget_used.tool_calls=%d (slot bez triedy)", got, rep.BudgetUsed.ToolCalls)
	}
	if got, want := rep.BudgetUsed.ToolCalls, 7; got != want {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám %d (2 skip + 4 real + 1 call_agent)", got, want)
	}
}

// TestRunStats_VerifierCallCounted — review finding (#218 nález 5/AK-5): kvórum
// verifier spotrebuje budget slot, ktorý patrí do vlastnej triedy
// verifier_calls (nie real_tool_calls — verifier nie je tool call leada).
func TestRunStats_VerifierCallCounted(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{provenFinalReportResp(), verifierApproved()}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ReportSink: sink, ModelChains: quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if loop.verifierCalls != 1 || loop.realToolCalls != 0 {
		t.Fatalf("counters: verifier=%d real=%d, čakám 1/0 (verifier slot nie je tool call)", loop.verifierCalls, loop.realToolCalls)
	}
	rep := sink.reports[0]
	if rep.VerifierCalls != 1 || rep.BudgetUsed.ToolCalls != 1 {
		t.Fatalf("report: verifier=%d budget=%d, čakám 1/1", rep.VerifierCalls, rep.BudgetUsed.ToolCalls)
	}
	if got := reportCallTally(rep); got != rep.BudgetUsed.ToolCalls {
		t.Fatalf("identita tried: súčet=%d != budget_used.tool_calls=%d", got, rep.BudgetUsed.ToolCalls)
	}
}

// reportCallTally — súčet per-kind tried reportu (identita voči
// budget_used.tool_calls; rovnaký vzorec ako adaptérový ledger).
func reportCallTally(rep FinalReport) int {
	return rep.RealToolCalls + rep.SkippedToolCalls + rep.RefetchAttempts +
		rep.UnknownToolAttempts + rep.VerifierCalls + rep.AgentCalls
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
