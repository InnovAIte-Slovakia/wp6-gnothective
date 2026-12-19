package agentloop

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// D3 loop guard (decision 5): per-run streak counter po sebe idúcich
// tool_error toho istého nástroja v dispatchToolCall. Po 3 po sebe chybách sa
// ďalšie volania skipnú (ToolRunner aj breaker nezaťažené, failed call nie je
// evidence) — model dostane skip správu v tool_error konvencii a pokračuje inak.

// scriptedToolRunner — fake handler s prednastaveným scenárom zlyhaní (per-tool
// vždy-fail, alebo per-call číslo), s čitateľným počtom volaní. Umožňuje testovať
// D3 streak semantiku (reset pri úspechu, per-tool neagregácia).
type scriptedToolRunner struct {
	calls    int
	tools    []string
	failTool map[string]bool // nástroj → vždy zlyhaj
	failCall map[int]bool    // 1-indexed call number → zlyhaj
	// requirement: custom result override pre empty-result scenáre —
	// nil = pôvodné "ok:"+tool (D3 testy nezmenené); volaný LEN po fail-checku
	// (fail scenáre vždy vrátia error).
	resultFn func(tool string, args map[string]any) (string, error)
}

func (s *scriptedToolRunner) Run(_ context.Context, tool string, args map[string]any) (string, error) {
	s.calls++
	s.tools = append(s.tools, tool)
	if s.failTool[tool] || s.failCall[s.calls] {
		return "", fmt.Errorf("%s failure (call %d)", tool, s.calls)
	}
	if s.resultFn != nil {
		return s.resultFn(tool, args)
	}
	return "ok:" + tool, nil
}

// TestToolErrGuard_SkipsAfterThreeConsecutiveFailures — model emitne 5 identických
// tool_call pre ten istý nástroj, handler vždy zlyhá → ToolRunner.Run vykonaný
// presne 3× (1.-3. call), 4. a 5. call skipnutý (skip správa v tool_error konvencii
// od 4. callu), loop dokončí final_report (turn cap NEtriggerovaný, status nie je
// stalled týmto mechanizmom).
func TestToolErrGuard_SkipsAfterThreeConsecutiveFailures(t *testing.T) {
	tr := &scriptedToolRunner{failTool: map[string]bool{"loki_query": true}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("loki_query"),
		toolCallResp("loki_query"),
		toolCallResp("loki_query"),
		toolCallResp("loki_query"),
		toolCallResp("loki_query"),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (guard skipne 4./5. call → loop dokončí final_report, turn cap NEtriggerovaný)", out.Err)
	}
	if tr.calls != 3 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám presne 3 (3 po sebe chyby → 4. a 5. call skipnuté, handler NEvolaný)", tr.calls)
	}
	conts := allContents(llm.reqs)
	// Posledný request (final_report turn) obsahuje CELOU históriu turnu →
	// počet skip správ v ňom = skutočný počet skip udalostí (2: call #4 a #5).
	// allContents flattenuje históriu, preto počítame v poslednom requeste, nie
	// naprieč všetkými requestami (tam by sa skip správa echovala viackrát).
	lastReq := llm.reqs[len(llm.reqs)-1]
	skipInLast := 0
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "skipped after 3 consecutive failures") {
			skipInLast++
		}
	}
	if skipInLast != 2 {
		t.Fatalf("skip správ (v poslednom requeste)=%d, čakám 2 (call #4 a #5 skipnuté): %v", skipInLast, conts)
	}
	// skip správa je v tool_error konvencii + obsahuje nástroj + last chybu.
	if !hasContent(conts, "tool_error: loki_query skipped after 3 consecutive failures; last:") {
		t.Fatalf("skip správa nezodpovedá tool_error konvencii: %v", conts)
	}
	// 3 skutočne vykonané a zlyhané cally majú od E14 tool_error
	// záznam; 2 skipnuté volania (runTool sa nevykonal) záznam NEROBIA.
	if rec.calls != 3 {
		t.Fatalf("evidence records=%d, čakám 3 (3 zlyhané cally = tool_error obálky; skipy bez záznamu)", rec.calls)
	}
}

// TestToolErrGuard_StreakResetOnSuccess — streak semantika (nie cumulativa):
// 2 chyby → úspech (reset) → 2 chyby. Druhý streak beží znovu (Run vykonaný aj na
// 4. calle), žiadny skip — overenie že úspešný run resetne počítadlo.
func TestToolErrGuard_StreakResetOnSuccess(t *testing.T) {
	// failCall {1,2,4,5}: call 1,2 zlyhajú; call 3 úspech (reset); call 4,5 zlyhajú.
	tr := &scriptedToolRunner{failCall: map[int]bool{1: true, 2: true, 4: true, 5: true}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("loki"), // 1: fail
		toolCallResp("loki"), // 2: fail
		toolCallResp("loki"), // 3: success (reset streak)
		toolCallResp("loki"), // 4: fail (druhý streak, RUN vykonaný)
		toolCallResp("loki"), // 5: fail
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 5 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 5 (streak reset pri úspechu → žiadny skip; bez resetu by 5. call skipol)", tr.calls)
	}
	if got := countContent(allContents(llm.reqs), "skipped after"); got != 0 {
		t.Fatalf("neočakávaná skip správa=%d (streak sa resetol pri úspechu, 2+2 < 3)", got)
	}
}

// TestToolErrGuard_DifferentToolsNotAggregated — per-tool počítanie: 2 chyby
// nástroj A + 2 chyby nástroj B → žiadny skip (každý nástroj má vlastný streak).
func TestToolErrGuard_DifferentToolsNotAggregated(t *testing.T) {
	tr := &scriptedToolRunner{failTool: map[string]bool{"alpha": true, "beta": true}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("alpha"),
		toolCallResp("alpha"),
		toolCallResp("beta"),
		toolCallResp("beta"),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 4 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 4 (A a B sa neagregujú, každý streak=2 < 3)", tr.calls)
	}
	if got := countContent(allContents(llm.reqs), "skipped after"); got != 0 {
		t.Fatalf("neočakávaná skip správa=%d (rôzne nástroje sa neagregujú)", got)
	}
	if len(tr.tools) != 4 || tr.tools[0] != "alpha" || tr.tools[3] != "beta" {
		t.Fatalf("spustené nástroje=%v, čakám [alpha alpha beta beta]", tr.tools)
	}
}

// TestToolErrGuard_BreakerUntouchedBySkips — skipnuté volania NEreportnú circuit
// breaker: 3 skutočné chyby (breaker threshold=5 → closed) + 2 skipy → breaker
// ostáva closed. Keby skipy reportovali, 3+2=5 by breaker otvorilo — overenie že
// skip path nezaťažuje breaker (failed calls nie sú breaker vstup).
func TestToolErrGuard_BreakerUntouchedBySkips(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	reg := newBreakerRegistry(fc, tools.Spec{Name: "orbit_api", Timeout: 30 * time.Second, RatePerMin: 0, ReadOnly: true, Args: syntheticQueryArg()})
	tr := &scriptedToolRunner{failTool: map[string]bool{"orbit_api": true}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("orbit_api"),
		toolCallResp("orbit_api"),
		toolCallResp("orbit_api"),
		toolCallResp("orbit_api"),
		toolCallResp("orbit_api"),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 3 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 3 (4. a 5. call skipnutý)", tr.calls)
	}
	if got := reg.Breaker.State("orbit_api"); got != "closed" {
		t.Fatalf("breaker state=%q po 3 chybách + 2 skipoch, čakám closed (skipy NEreportujú breaker; inak 3+2=5 → open)", got)
	}
	if !strings.Contains(strings.Join(allContents(llm.reqs), "\n"), "skipped after 3 consecutive failures") {
		t.Fatalf("chýba skip správa pre orbit_api po 3 chybách")
	}
}

// requirement no-progress guard: prázdne ÚSPECHY (nie chyby) — per-tool
// consecutive-empty streak → one-shot nudge; identické (tool, query) prázdne
// výsledky ≥3 → dedupe skip PRED runTool (D3 tvar). Testy nižšie: reset
// semantika, per-tool keying, dedupe skip + runner call count, envelope tvar,
// non-empty negatív, klasifikačná tabuľka isEmptyToolResult.

// toolCallRespQuery — varianta toolCallResp s vlastnou query (requirement testy
// potrebujú odlíšiť dedupe kľúč tool+query).
func toolCallRespQuery(tool, query string) LLMResponse {
	return resp(`{"action":"tool_call","tool":"`+tool+`","args":{"query":"`+query+`"}}`, 5, 5)
}

// TestToolEmptyGuard_StreakResetOnNonEmpty — streak semantika: 2 prázdne →
// neprázdny (reset) → 2 prázdne = žiadny nudge (2+2 < 3, streak sa resetol).
func TestToolEmptyGuard_StreakResetOnNonEmpty(t *testing.T) {
	tr := &scriptedToolRunner{}
	tr.resultFn = func(string, map[string]any) (string, error) {
		if tr.calls <= 2 || tr.calls >= 4 {
			return "", nil // calls 1,2,4,5 prázdne
		}
		return "hit data", nil // call 3 neprázdny → reset streaku
	}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("loki", "q1"),
		toolCallRespQuery("loki", "q2"),
		toolCallRespQuery("loki", "q3"),
		toolCallRespQuery("loki", "q4"),
		toolCallRespQuery("loki", "q5"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 5 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 5 (žiadny skip — query jedinečné)", tr.calls)
	}
	if got := countContent(allContents(llm.reqs), "NO PROGRESS"); got != 0 {
		t.Fatalf("nudge=%d, čakám 0 (2+2 prázdne s resetom medzi < hranica 3)", got)
	}
}

// TestToolEmptyGuard_DifferentToolsNotAggregated — per-tool keying: alpha a
// beta striedavo prázdne (2+2) → žiadny nudge (každý nástroj vlastný streak).
func TestToolEmptyGuard_DifferentToolsNotAggregated(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("alpha", "qa1"),
		toolCallRespQuery("beta", "qb1"),
		toolCallRespQuery("alpha", "qa2"),
		toolCallRespQuery("beta", "qb2"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 4 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 4", tr.calls)
	}
	if got := countContent(allContents(llm.reqs), "NO PROGRESS"); got != 0 {
		t.Fatalf("nudge=%d, čakám 0 (per-tool keying: alpha aj beta majú streak 2)", got)
	}
}

// TestToolEmptyGuard_DedupeSkipsIdenticalEmpty — tá istá (tool, query) prázdna
// 3× → 4. identické volanie sa preskočí PRED runTool (runner call count sa
// nezvýši, žiadna nová evidence, skip správa v tool_error konvencii); loop
// pokračuje na final_report.
func TestToolEmptyGuard_DedupeSkipsIdenticalEmpty(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("loki"), // identická query "q" (toolCallResp default)
		toolCallResp("loki"),
		toolCallResp("loki"),
		toolCallResp("loki"), // 4. identické prázdne → skip
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (skip → loop pokračuje, turn cap NEtriggerovaný)", out.Err)
	}
	if tr.calls != 3 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám presne 3 (4. identické prázdne volanie skipnuté, handler NEvolaný)", tr.calls)
	}
	if rec.calls != 3 {
		t.Fatalf("evidence records=%d, čakám 3 (skip NEnarobí evidence záznam)", rec.calls)
	}
	lastReq := llm.reqs[len(llm.reqs)-1]
	skipped := 0
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "skipped after 3 identical empty results") {
			skipped++
		}
	}
	if skipped != 1 {
		t.Fatalf("skip správ (v poslednom requeste)=%d, čakám 1 (4. call skipnutý)", skipped)
	}
	if !hasContent(allContents(llm.reqs), "tool_error: loki query skipped after 3 identical empty results; change strategy or emit final_report") {
		t.Fatalf("skip správa nezodpovedá tool_error konvencii")
	}
}

// TestToolEmptyGuard_EnvelopeCountsAsEmpty — citable empty envelope (post-requirement
// {"text":"0 entries ...","empty":true}) sa klasifikuje ako prázdny výsledok →
// 3× po sebe = nudge (rovnaká cesta ako whitespace-only prázdny string).
func TestToolEmptyGuard_EnvelopeCountsAsEmpty(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) {
		return `{"text":"0 entries for foo","empty":true}`, nil
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("loki", "q1"),
		toolCallRespQuery("loki", "q2"),
		toolCallRespQuery("loki", "q3"),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	lastReq := llm.reqs[len(llm.reqs)-1]
	n := 0
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "NO PROGRESS") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("nudge=%d, čakám 1 (envelope empty:true sa počíta ako prázdny výsledok)", n)
	}
}

// TestToolEmptyGuard_NonEmptyNeverNudgesOrSkips — negatív: 5× IDENTICKÝCH
// neprázdnych výsledkov (rovnaká tool+query) → žiadny nudge ani dedupe skip
// (guard keyuje výlučne na prázdne výsledky).
func TestToolEmptyGuard_NonEmptyNeverNudgesOrSkips(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "data", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("loki"),
		toolCallResp("loki"),
		toolCallResp("loki"),
		toolCallResp("loki"),
		toolCallResp("loki"),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 5 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 5 (neprázdne výsledky sa nikdy neskipujú)", tr.calls)
	}
	if rec.calls != 5 {
		t.Fatalf("evidence records=%d, čakám 5", rec.calls)
	}
	conts := allContents(llm.reqs)
	if got := countContent(conts, "NO PROGRESS"); got != 0 {
		t.Fatalf("nudge=%d, čakám 0 (neprázdne výsledky)", got)
	}
	if got := countContent(conts, "identical empty results"); got != 0 {
		t.Fatalf("skip=%d, čakám 0 (neprázdne výsledky)", got)
	}
}

// TestIsEmptyToolResult — klasifikačná tabuľka: prázdny/whitespace
// string aj JSON envelope empty:true = prázdne; všetko ostatné (vrátane
// empty:false, nevalidného JSON a JSON skaláru) = neprázdne.
func TestIsEmptyToolResult(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"prázdny string", "", true},
		{"whitespace", " \n\t ", true},
		{"envelope empty:true", `{"text":"0 entries for foo","empty":true}`, true},
		{"envelope empty:false", `{"text":"1 entry","empty":false}`, false},
		{"envelope bez empty", `{"text":"data"}`, false},
		{"envelope prázdny objekt", `{}`, false},
		{"nevalidný JSON", "not json{", false},
		{"JSON skalár", `"scalar"`, false},
		{"bežný text", "ok:loki", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEmptyToolResult(tc.in); got != tc.want {
				t.Fatalf("isEmptyToolResult(%q)=%v, čakám %v", tc.in, got, tc.want)
			}
		})
	}
}

// toolCallRespArgs — varianta toolCallResp s RAW args JSON (review finding
// AK-4 testy: JSON-fallback nástroje bez query/q nesú time-range kľúče from/to).
func toolCallRespArgs(tool, argsJSON string) LLMResponse {
	return resp(`{"action":"tool_call","tool":"`+tool+`","args":`+argsJSON+`}`, 5, 5)
}

// TestToolEmptyGuard_DedupeBySelectorAcrossTimeRange — review finding AK-4
// rovnaký selektor v JSON-fallback nástroji (bez query/q) s INÝM časovým
// oknom 3× prázdny → 4. volanie (opäť iné okno) sa preskočí PRED runTool.
// Pred normalizáciou kľúča (from/to v kľúči) by každé okno bolo nový kľúč =
// žiadny skip a budget by sa pálil ďalej (cyklus 6: 46,7 % prázdnych evidencií).
func TestToolEmptyGuard_DedupeBySelectorAcrossTimeRange(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("zabbix_api", `{"method":"event.get","selector":"s1","from":"1h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"method":"event.get","selector":"s1","from":"6h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"method":"event.get","selector":"s1","from":"24h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"method":"event.get","selector":"s1","from":"12h","to":"now"}`), // 4. → skip
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (skip → loop pokračuje)", out.Err)
	}
	if tr.calls != 3 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 3 (rovnaký selektor + iné okno = ten istý kľúč → 4. skipnuté)", tr.calls)
	}
	if rec.calls != 3 {
		t.Fatalf("evidence records=%d, čakám 3 (skip NEnarobí evidence záznam)", rec.calls)
	}
	if !hasContent(allContents(llm.reqs), "tool_error: zabbix_api query skipped after 3 identical empty results") {
		t.Fatalf("skip správa nezodpovedá tool_error konvencii")
	}
}

// TestToolEmptyGuard_DifferentSelectorNoSkip — negatív k normalizácii: INÝ
// selektor v tom istom okne nesmie byť skipnutý (dedupe nesmie zliať
// nezávislé selektory).
func TestToolEmptyGuard_DifferentSelectorNoSkip(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("zabbix_api", `{"selector":"s1","from":"1h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"selector":"s1","from":"6h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"selector":"s1","from":"24h","to":"now"}`),
		toolCallRespArgs("zabbix_api", `{"selector":"s2","from":"24h","to":"now"}`), // iný selektor → beh
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 4 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 4 (iný selektor sa neskipuje)", tr.calls)
	}
}

// TestToolEmptyGuard_QueryToolsUnaffectedByTimeRange — regresia: query/q
// nástroje (loki_query/prom_query) nesú selektor v query — kľúč je samotná
// query, takže rovnaká query s iným oknom je ten istý kľúč ako pred zmenou
// (skip po 3 prázdnych ostáva; normalizácia sa ich nedotkla).
func TestToolEmptyGuard_QueryToolsUnaffectedByTimeRange(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespArgs("loki_query", `{"query":"{app=\"x\"}","from":"1h","to":"now"}`),
		toolCallRespArgs("loki_query", `{"query":"{app=\"x\"}","from":"6h","to":"now"}`),
		toolCallRespArgs("loki_query", `{"query":"{app=\"x\"}","from":"24h"}`),
		toolCallRespArgs("loki_query", `{"query":"{app=\"x\"}","from":"12h","to":"now"}`), // 4. → skip
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 3 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 3 (query vetva: rovnaká query + iné okno = skip)", tr.calls)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
