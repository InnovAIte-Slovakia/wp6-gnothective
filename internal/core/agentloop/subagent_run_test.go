package agentloop

// Sub-agent run meranie + štruktúrovaná úloha — testy (review finding
// §E4.3/§E4.5 + §8 D4). Overujú: bounded outcome slovník (ok/rejected/error/
// step_cap vrátane pravidla „prázdny výsledok = none, NIKDY protidôkaz"),
// per-run miery (steps/tokens/evidence_cited) na recorderi, deterministický
// render štruktúrovanej úlohy {hypothesis, refute_with, window} s validáciou
// a no-op guarantee, a to, že render sa naozaj dostane do sub-agent promptu
// cez call_agent args (nie len do helpera).

import (
	"context"
	"strings"
	"testing"
)

// fakeSubAgentRunRecorder — in-memory recorder pre D4 meranie: jeden záznam
// per beh, drží aj posledné miery pre asserty.
type fakeSubAgentRunRecorder struct {
	calls   int
	typ     string
	outcome string
	steps   int
	tokens  int
	cited   int
}

func (f *fakeSubAgentRunRecorder) RecordSubAgentRun(_ context.Context, taskType, outcome string, steps, tokens, evidenceCited int) {
	f.calls++
	f.typ, f.outcome, f.steps, f.tokens, f.cited = taskType, outcome, steps, tokens, evidenceCited
}

// TestSubAgentRunOutcome — bounded outcome klasifikácia (D4): precedencia
// error > rejected > step_cap > ok. Kľúčové pravidlo §E4 edge cases
// beh bez evidence_ids sa počíta ako „none" (rejected), NIKDY ako protidôkaz.
func TestSubAgentRunOutcome(t *testing.T) {
	ev := []string{"e1"}
	cases := []struct {
		name      string
		evidence  []string
		runErr    error
		exhausted bool
		want      string
	}{
		{"ok", ev, nil, false, SubAgentOutcomeOK},
		{"rejected_empty", nil, nil, false, SubAgentOutcomeRejected},
		{"rejected_beats_step_cap", nil, nil, true, SubAgentOutcomeRejected},
		{"step_cap", ev, nil, true, SubAgentOutcomeStepCap},
		{"error_beats_all", nil, context.DeadlineExceeded, true, SubAgentOutcomeError},
	}
	for _, c := range cases {
		if got := subAgentRunOutcome(c.evidence, c.runErr, c.exhausted); got != c.want {
			t.Fatalf("%s: outcome=%q, čakám %q", c.name, got, c.want)
		}
	}
}

// TestBoundedOutcomeVocabulary — slovník je fixný (kardinalita §2.8): presne
// štyri hodnoty, žiadny free-text.
func TestBoundedOutcomeVocabulary(t *testing.T) {
	want := map[string]bool{
		SubAgentOutcomeOK: true, SubAgentOutcomeRejected: true,
		SubAgentOutcomeError: true, SubAgentOutcomeStepCap: true,
	}
	if len(want) != 4 {
		t.Fatalf("outcome slovník má %d hodnôt, čakám 4", len(want))
	}
	for v := range want {
		if v == "" {
			t.Fatalf("prázdna hodnota v bounded slovníku")
		}
	}
}

// TestRenderSubAgentTask_NoOpGuarantee — bez štruktúrovaných polí musí byť
// task BYTE-IDENTICKÝ (dnešné správanie pre leada, ktorý štruktúru neposiela).
func TestRenderSubAgentTask_NoOpGuarantee(t *testing.T) {
	task := "find X in loki"
	for _, args := range []map[string]any{
		nil,
		{},
		{"task": task},
		{"hypothesis": ""},
		{"hypothesis": "   "},
		{"hypothesis": "multi\nline"},            // riadiaci znak → zahodiť
		{"hypothesis": strings.Repeat("a", 201)}, // nad strop → zahodiť
		{"refute_with": "\x00control"},           // NUL → zahodiť
	} {
		if got := renderSubAgentTask(task, args); got != task {
			t.Fatalf("args=%v: render=%q, čakám byte-identický %q", args, got, task)
		}
	}
}

// TestRenderSubAgentTask_Fields — deterministické poradie hypothesis,
// refute_with, window + voľný task text za blokom.
func TestRenderSubAgentTask_Fields(t *testing.T) {
	got := renderSubAgentTask("verify with loki", map[string]any{
		"hypothesis":  "H1: pod restartuje",
		"refute_with": "restarts==0 pre všetky pody",
		"window":      "15m",
	})
	want := "hypothesis: H1: pod restartuje\n" +
		"refute_with: restarts==0 pre všetky pody\n" +
		"window: 15m\n\nverify with loki"
	if got != want {
		t.Fatalf("render=%q, čakám %q", got, want)
	}
	// Bez voľného tasku ostáva blok (štruktúra JE úloha).
	gotNoTask := renderSubAgentTask("", map[string]any{"hypothesis": "H1"})
	if gotNoTask != "hypothesis: H1\n" {
		t.Fatalf("render bez tasku=%q", gotNoTask)
	}
}

// TestRecordSubAgentRun — D4 merací záväzok: nil seam = no-op, plný seam
// dostane type/outcome/steps/tokens/evidence_cited (dedup evidence ids).
func TestRecordSubAgentRun(t *testing.T) {
	// nil seam → no panic, nič sa nedeje (nil-seam kultúra).
	(&AgentLoop{}).recordSubAgentRun(context.Background(), SubAgentSearch, nil, &subAgentRunStats{}, nil, false)

	rec := &fakeSubAgentRunRecorder{}
	l := &AgentLoop{subAgentRunRec: rec}
	stats := &subAgentRunStats{steps: 7, tokens: 1234}
	l.recordSubAgentRun(context.Background(), SubAgentSearch, []string{"e2", "e1", "e1"}, stats, nil, false)

	if rec.calls != 1 {
		t.Fatalf("calls=%d, čakám 1", rec.calls)
	}
	if rec.typ != string(SubAgentSearch) || rec.outcome != SubAgentOutcomeOK {
		t.Fatalf("type=%q outcome=%q", rec.typ, rec.outcome)
	}
	if rec.steps != 7 || rec.tokens != 1234 {
		t.Fatalf("steps=%d tokens=%d, čakám 7/1234", rec.steps, rec.tokens)
	}
	if rec.cited != 2 {
		t.Fatalf("cited=%d, čakám 2 (dedup e1/e2)", rec.cited)
	}

	// Prázdny výsledok = rejected („none"), nikdy ok.
	l.recordSubAgentRun(context.Background(), SubAgentAnalyze, nil, stats, nil, false)
	if rec.outcome != SubAgentOutcomeRejected {
		t.Fatalf("outcome=%q, čakám %q", rec.outcome, SubAgentOutcomeRejected)
	}
}

// TestCallAgent_StructuredTaskRendered — štruktúrované args leada sa renderujú
// do PRVEJ user správy sub-agenta (render je zapojený v dispatchSubAgent, nie
// len v helpere).
func TestCallAgent_StructuredTaskRendered(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"refute H1","hypothesis":"H1: pod restartuje","refute_with":"restarts==0","window":"15m"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{},
	})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("run zlyhal: %v", out.Err)
	}

	found := false
	for _, r := range llm.reqs {
		if strings.Contains(r.System, "INVESTIGATION LEAD") || len(r.Messages) == 0 {
			continue // len sub-agent requesty
		}
		content := r.Messages[0].Content
		if !strings.Contains(content, "hypothesis: H1: pod restartuje") {
			continue
		}
		for _, want := range []string{"refute_with: restarts==0", "window: 15m", "refute H1"} {
			if !strings.Contains(content, want) {
				t.Fatalf("sub-agent task neobsahuje %q: %q", want, content)
			}
		}
		found = true
	}
	if !found {
		t.Fatalf("žiadny sub-agent request neobsahuje štruktúrovanú úlohu")
	}
}

// TestCallAgent_RunRecordedD4 — každý sub-agentný beh sa zaznamená na recorderi
// (D4: meranie je podmienkou capu 20). Jeden beh = jeden záznam so steps>0.
func TestCallAgent_RunRecordedD4(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"search","task":"find X"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"sub done"}}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"lead done"}}}`, 5, 5),
	}}
	rec := &fakeSubAgentRunRecorder{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{},
		SubAgentRunRecorder: rec,
	})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("run zlyhal: %v", out.Err)
	}
	if rec.calls != 1 {
		t.Fatalf("sub-agent behov=%d, čakám 1", rec.calls)
	}
	if rec.steps < 1 {
		t.Fatalf("steps=%d, čakám ≥1 (D4 meria skutočnú spotrebu)", rec.steps)
	}
	if rec.tokens <= 0 {
		t.Fatalf("tokens=%d, čakám >0 (LLM odpoveď mala spotrebu)", rec.tokens)
	}
	if rec.typ != string(SubAgentSearch) {
		t.Fatalf("type=%q, čakám search", rec.typ)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
