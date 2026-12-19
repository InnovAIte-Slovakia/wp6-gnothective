package agentloop

// Testy S3 — Config.SubAgentOnlyTools: nástroje vyhradené
// sub-agentom (write politika §2.3: zápisy len v analyze fáze, nie
// v explorácii). Lead ich NEinzeruje v AVAILABLE TOOLS (render filter cez
// advertisedToolNames) a lead tool_call na ne je odmietnutý honest tool_error
// (dispatchToolCall, tvar ako D3 skip guard: žiadny ToolRunner call) —
// delegácia cez call_agent(type=analyze). Prázdne/nil pole → byte-identický
// prompt aj správanie (no-op, I7 kultúra). Čisto in-memory (fake LLM/runner/
// recorder/sink), žiadna DB ani LLM.

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// TestSubAgentOnlyTools_ExcludedFromLeadManifest — handled obsahuje
// gitlab_create_issue, ale SubAgentOnlyTools ho z lead AVAILABLE TOOLS vyradí
// (bez poľa je inzerovaný — control parita pred zmenou); ostatné alive
// nástroje ostávajú (filter je bodový).
func TestSubAgentOnlyTools_ExcludedFromLeadManifest(t *testing.T) {
	handled := append(append([]string{}, handledProdLike...), "gitlab_create_issue")
	base := Config{LLMClient: &fakeLLM{}, Tools: tools.NewCatalog(),
		HandledTools: handled, EvidenceFetcher: &fakeFetcher{raw: []byte("x")}}

	got := NewAgentLoop(base).buildUserContext(baseInput())
	if !strings.Contains(got, manifestLine("gitlab_create_issue")) {
		t.Fatalf("control: bez SubAgentOnlyTools musí byť create_issue inzerovaný:\n%s", got)
	}

	base.SubAgentOnlyTools = []string{"gitlab_create_issue"}
	got = NewAgentLoop(base).buildUserContext(baseInput())
	if strings.Contains(got, manifestLine("gitlab_create_issue")) {
		t.Fatalf("SubAgentOnlyTools nezabránil inzerovaniu v lead prompte:\n%s", got)
	}
	for _, name := range []string{"loki_query", CallAgentToolName, "refetch_evidence"} {
		if !strings.Contains(got, manifestLine(name)) {
			t.Fatalf("alive nástroj %q vypadol z lead promptu (filter musí byť bodový):\n%s", name, got)
		}
	}
}

// TestSubAgentOnlyTools_LeadCallRejected — lead emituje tool_call na
// sub-agent-only nástroj → honest tool_error do kontextu (menuje nástroj aj
// analyze delegáciu), handler NEvolaný, žiadny evidence záznam (guard beží
// pred runTool — tvar D3 skip guardu).
func TestSubAgentOnlyTools_LeadCallRejected(t *testing.T) {
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"gitlab_create_issue","args":{"project":"p","title":"t"}}`, 5, 5),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec,
		ReportSink: &fakeSink{}, Tools: tools.NewCatalog(),
		SubAgentOnlyTools: []string{"gitlab_create_issue"}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (odmietnutie = tool_error, nie crash)", out.Err)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, "gitlab_create_issue") || !hasContent(conts, "analyze") {
		t.Fatalf("transcript neobsahuje honest tool_error (nástroj + analyze delegácia): %v", conts)
	}
	for _, tl := range tr.tools {
		if tl == "gitlab_create_issue" {
			t.Fatalf("sub-agent-only nástroj vykonaný leadom (guard zlyhal)")
		}
	}
	if rec.calls != 0 {
		t.Fatalf("evidence records=%d, čakám 0 (žiadny beh, žiadny záznam)", rec.calls)
	}
}

// TestSubAgentOnlyTools_EmptyIsNoOp — nil/empty SubAgentOnlyTools → lead
// tool_call na rovnaké meno prejde na handler (behavior-preserving: guard je
// aktívny len s nenastaveným poľom, žiadny skrytý blok). Kontrolná polovica
// dvojice s LeadCallRejected.
func TestSubAgentOnlyTools_EmptyIsNoOp(t *testing.T) {
	tr := &fakeToolRunner{}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"gitlab_create_issue","args":{"project":"p","title":"t"}}`, 5, 5),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{},
		ReportSink: &fakeSink{}, Tools: tools.NewCatalog()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 1 {
		t.Fatalf("tool calls=%d, čakám 1 (prázdny SubAgentOnlyTools = no-op)", tr.calls)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
