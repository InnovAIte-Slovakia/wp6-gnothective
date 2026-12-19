// Testy review finding: per-tool thrash guard — streak volaní nástroja bez
// NOVÉHO evidencovaného výsledku, one-shot nudge (tranzientný append, žiadna
// mutácia perzistentného transkriptu) a sticky refusal po refuse hranici.
// Čisto in-memory (fake LLM/ToolRunner/Recorder/Sink), rovnaký scripted
// precedens ako loop_test.go a memory_nudge_test.go.
package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// withThrashThresholds — dočasne zníži thrash hranice (package vars), aby test
// nemusel skriptovať 10+ turnov; cleanup vráti produkčné defaulty 5/10.
func withThrashThresholds(t *testing.T, nudge, refuse int) {
	t.Helper()
	oldNudge, oldRefuse := toolThrashNudgeThreshold, toolThrashRefuseThreshold
	toolThrashNudgeThreshold, toolThrashRefuseThreshold = nudge, refuse
	t.Cleanup(func() {
		toolThrashNudgeThreshold, toolThrashRefuseThreshold = oldNudge, oldRefuse
	})
}

// thrashNudgeMarker — stabilný prefix nudge textu (thrashInstructionTemplate).
const thrashNudgeMarker = "NO NEW EVIDENCE:"

// thrashRequestIndexes — indexy requestov, ktoré nesú thrash nudge (transient
// append; jeden záznam na request).
func thrashRequestIndexes(reqs []LLMRequest) []int {
	var out []int
	for i, r := range reqs {
		for _, m := range r.Messages {
			if strings.Contains(m.Content, thrashNudgeMarker) {
				out = append(out, i)
				break
			}
		}
	}
	return out
}

// thrashToolCall — tool_call JSON pre daný nástroj + query.
func thrashToolCall(tool, query string) LLMResponse {
	return resp(`{"action":"tool_call","tool":"`+tool+`","args":{"query":"`+query+`"}}`, 5, 5)
}

// TestAgentLoop_ThrashNudgeOnce — AK: nudge sa pošle PRÁVE RAZ (one-shot per
// nástroj) a v tranzientnej kópii requestu (neskoršie requesty ho nemajú).
// 8 volaní prom_query s rovnakým obsahom: prvý je nový dôkaz (streak 0), každý
// ďalší je videný hash (streak +1). Nudge hranica 3 → nudge sa armuje po 4.
// výsledku a spotrebuje ho request turnu 5 (index 4).
func TestAgentLoop_ThrashNudgeOnce(t *testing.T) {
	withThrashThresholds(t, 3, 10)
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		return `{"entries":["same payload"]}`, nil
	}}
	responses := make([]LLMResponse, 0, 9)
	for i := 0; i < 8; i++ {
		responses = append(responses, thrashToolCall("prom_query", fmt.Sprintf("q-%d", i)))
	}
	responses = append(responses, finalReportResp())
	llm := &fakeLLM{responses: responses}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(llm.reqs) != 9 {
		t.Fatalf("requesty=%d, čakám 9 (8 tool turnov + final_report)", len(llm.reqs))
	}
	got := thrashRequestIndexes(llm.reqs)
	if len(got) != 1 || got[0] != 4 {
		t.Fatalf("thrash nudge requesty=%v, čakám práve [4] (one-shot)", got)
	}
	if !strings.Contains(requestNudgeText(llm.reqs[4]), thrashInstruction("prom_query", 3)) {
		t.Fatalf("request 4 nemá presný nudge text %q", thrashInstruction("prom_query", 3))
	}
	// Transient append: nasledujúci request nudge neobsahuje (história správ sa nemutovala).
	if thrash := thrashRequestIndexes(llm.reqs[5:]); len(thrash) != 0 {
		t.Fatalf("nudge sa objavil v neskorších requestoch %v (mutácia transkriptu)", thrash)
	}
	st := loop.toolThrash["prom_query"]
	if st == nil || !st.nudged || st.refused {
		t.Fatalf("stav prom_query=%+v, čakám nudged=true refused=false", st)
	}
	if st.streak != 7 {
		t.Fatalf("streak=%d, čakám 7 (8 výsledkov: 1 nový + 7 miss)", st.streak)
	}
}

// TestAgentLoop_ThrashRefusal — eskalácia: nudge hranica 3, refuse hranica 5.
// Striedavé volania thrashujúceho prom_query a zdravého loki_query (čerstvý
// obsah každý call) — interleaving NERESETUJE prom_query streak (per-tool
// stav). Po 6. prom_query výsledku (streak 5) je nástroj odmietnutý: 7. volanie
// vráti tool_error, nástroj sa NEvykoná, slot sa spotrebuje.
func TestAgentLoop_ThrashRefusal(t *testing.T) {
	withThrashThresholds(t, 3, 5)
	lokiCalls := 0
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		if tool == "loki_query" {
			lokiCalls++
			return fmt.Sprintf("loki fresh payload %d", lokiCalls), nil
		}
		return `{"entries":["prom same payload"]}`, nil
	}}
	resps := make([]LLMResponse, 0, 13)
	for i := 1; i <= 5; i++ {
		resps = append(resps, thrashToolCall("prom_query", fmt.Sprintf("p-%d", i)))
		resps = append(resps, thrashToolCall("loki_query", fmt.Sprintf("l-%d", i)))
	}
	resps = append(resps, thrashToolCall("prom_query", "p-6")) // streak 5 → refused
	resps = append(resps, thrashToolCall("prom_query", "p-7")) // odmietnuté, bez runTool
	resps = append(resps, finalReportResp())
	llm := &fakeLLM{responses: resps}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	promRuns, lokiRuns := 0, 0
	for _, tool := range tr.tools {
		switch tool {
		case "prom_query":
			promRuns++
		case "loki_query":
			lokiRuns++
		}
	}
	if promRuns != 6 || lokiRuns != 5 {
		t.Fatalf("handler runs: prom=%d loki=%d, čakám 6/5 (7. prom odmietnutý bez runTool)", promRuns, lokiRuns)
	}
	refusal := `tool_error: tool "prom_query" blocked: thrash detected (5 consecutive queries without new evidence)`
	if !hasContent(allContents(llm.reqs), refusal) {
		t.Fatalf("transcript neobsahuje refusal %q", refusal)
	}
	if got := thrashRequestIndexes(llm.reqs); len(got) != 1 || got[0] != 7 {
		t.Fatalf("thrash nudge requesty=%v, čakám práve [7] (interleaving ho neposunul)", got)
	}
	prom := loop.toolThrash["prom_query"]
	if prom == nil || !prom.refused || !prom.nudged || prom.streak != 5 {
		t.Fatalf("stav prom_query=%+v, čakám refused=true nudged=true streak=5", prom)
	}
	loki := loop.toolThrash["loki_query"]
	if loki == nil || loki.refused || loki.nudged || loki.streak != 0 {
		t.Fatalf("stav loki_query=%+v, čakám nedotknutý (streak 0)", loki)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 12 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 12 (7 prom + 5 loki vrátane odmietnutého slotu)", rep.BudgetUsed.ToolCalls)
	}
	if rep.SkippedToolCalls != 1 {
		t.Fatalf("SkippedToolCalls=%d, čakám 1 (refusal = skip trieda)", rep.SkippedToolCalls)
	}
}

// TestAgentLoop_ThrashNewEvidenceResets — rovnaký nástroj vracia každým callom
// NOVÝ obsah → žiadny nudge nikdy nevyjde a streak ostáva 0.
func TestAgentLoop_ThrashNewEvidenceResets(t *testing.T) {
	withThrashThresholds(t, 2, 4)
	n := 0
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		n++
		return fmt.Sprintf("fresh payload %d from %s", n, tool), nil
	}}
	resps := make([]LLMResponse, 0, 7)
	for i := 0; i < 6; i++ {
		resps = append(resps, thrashToolCall("prom_query", fmt.Sprintf("q-%d", i)))
	}
	resps = append(resps, finalReportResp())
	llm := &fakeLLM{responses: resps}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if got := thrashRequestIndexes(llm.reqs); len(got) != 0 {
		t.Fatalf("thrash nudge requesty=%v, čakám žiadny (každý výsledok je nový)", got)
	}
	st := loop.toolThrash["prom_query"]
	if st == nil || st.streak != 0 || st.nudged || st.refused {
		t.Fatalf("stav prom_query=%+v, čakám streak=0 nudged=false refused=false", st)
	}
}

// TestAgentLoop_ThrashAK3_PoolStopsBy50 — AK-3: 60 zamýšľaných volaní s rôznymi
// args AJ čerstvým obsahom (thrash sa NEspustí — validuje sa pool backstop, nie
// thrash guard). Run musí zastaviť graceful do 50 volaní: ErrBudgetCalls,
// syntetizovaný report (UNRESOLVED, degraded, data_limited), ToolCalls == 50
// presne (nikdy viac). Mix nástrojov podľa incidentu (35 prom_query + loki +
// zabbix). LeadMaxSteps je v tomto teste vyšší než pool cap, aby sa povrchová
// chyba dalo overiť ako ErrBudgetCalls (defaultná parita LeadMaxSteps ==
// ToolCallTotal by inak vrátila ErrAgentStepLimit — existujúci pin
// TestAgentLoop_TurnCap).
func TestAgentLoop_ThrashAK3_PoolStopsBy50(t *testing.T) {
	lim := investigate.DefaultBudgetLimits()
	lim.LeadMaxSteps = 60
	lim.ToolCallTotal = 50
	n := 0
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		n++
		return fmt.Sprintf("fresh payload %d from %s", n, tool), nil
	}}
	resps := make([]LLMResponse, 0, 60)
	for i := 0; i < 60; i++ {
		tool := "prom_query"
		if i >= 35 {
			if i%2 == 0 {
				tool = "loki_query"
			} else {
				tool = "zabbix_api"
			}
		}
		resps = append(resps, thrashToolCall(tool, fmt.Sprintf("q-%d", i)))
	}
	llm := &fakeLLM{responses: resps}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr,
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, LimitsOverride: lim})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetCalls) {
		t.Fatalf("Err=%v, čakám ErrBudgetCalls (pool backstop)", out.Err)
	}
	if len(llm.reqs) != 51 {
		t.Fatalf("requesty=%d, čakám 51 (50 vykonaných + 1 odmietnutý poolom)", len(llm.reqs))
	}
	if tr.calls != 50 {
		t.Fatalf("ToolRunner runs=%d, čakám 50 (51. call nesmie prejsť k handleru)", tr.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 50 || rep.BudgetCallsUsed != 50 {
		t.Fatalf("budget tool_calls used=%d (calls_used=%d), čakám presne 50 (nikdy viac)",
			rep.BudgetUsed.ToolCalls, rep.BudgetCallsUsed)
	}
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("status=%q, čakám %q (syntetizovaný stall report)", rep.RootCause.Status, StatusUnresolved)
	}
	if !rep.Degraded || !rep.DataLimited {
		t.Fatalf("degraded=%v data_limited=%v, čakám obe true", rep.Degraded, rep.DataLimited)
	}
	if got := thrashRequestIndexes(llm.reqs); len(got) != 0 {
		t.Fatalf("thrash nudge requesty=%v, čakám žiadny (každý výsledok nový)", got)
	}
	for tool, st := range loop.toolThrash {
		if st.streak != 0 || st.refused {
			t.Fatalf("nástroj %q: stav=%+v, čakám nedotknutý thrash guard", tool, st)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
