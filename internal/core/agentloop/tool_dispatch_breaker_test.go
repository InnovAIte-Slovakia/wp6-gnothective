package agentloop

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// requirement circuit breaker integration nad runTool: F-802 per externý
// call (5 po sebe idúcich chýb → open, half-open po 60 s, recovery auto) +
// DEP-02 zabbix scenár (breaker otvorí → agent pokračuje iným zdrojom).
//
// requirement D3 loop guard: v rámci JEDNÉHO behu prehlasuje breaker
// open-at-5 → skip-at-3 na tom istom po-sebe-failujúcom nástroji (skip NEreportuje
// breaker, breaker kód/state-machine nedotknutý; breaker vstupí cez viac-behové
// akumulácie). DEP-02 test (full Run loop) syncnutý na túto mechaniku; priame
// runTool testy (OpensAndFailsFast/RecoveryAuto/SuccessResets/CoreToolNeverGated)
// guard NEnarúša — guard je iba v dispatchToolCall.

// breakerTestThreshold — F-802 threshold (5 po sebe idúcich chýb → open;
// §2.10 matrica Orbit riadok). Parita tools.breakerErrorThreshold (ten je
// neexportovaný, preto lokálna konštanta viazaná na tú istú normu).
const breakerTestThreshold = 5

// breakerTestClock — injectnuteľné hodiny pre breaker integration testy
// (deterministický čas; parity tools.NewBreaker(now) + RateLimiter testy).
type breakerTestClock struct{ t time.Time }

func (c *breakerTestClock) Now() time.Time          { return c.t }
func (c *breakerTestClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// syntheticQueryArg —: syntetické testovacie Spec-y deklarujú
// argument, ktorý ich tool_call skript skutočne posiela ("query"); produkčný
// katalóg má vlastné kontrakty (tools/catalog.go).
func syntheticQueryArg() []tools.ArgSpec {
	return []tools.ArgSpec{{Name: "query", Type: tools.ArgString}}
}

// newBreakerRegistry — registry s externými nástrojmi + breaker s injectnutým
// clockom. RatePerMin=0 (unlimited), aby rate-limit gate neinterferoval s breaker
// testmi. Registry.Breaker je exportované pole → test prepíše defaultný clock.
func newBreakerRegistry(fc *breakerTestClock, specs ...tools.Spec) *tools.Registry {
	reg := tools.New()
	for _, s := range specs {
		if err := reg.Register(s); err != nil {
			panic(err)
		}
	}
	reg.Breaker = tools.NewBreaker(fc.Now)
	return reg
}

func toolCallResp(tool string) LLMResponse {
	return resp(`{"action":"tool_call","tool":"`+tool+`","args":{"query":"q"}}`, 5, 5)
}

// newFailLoop — helper: loop s jedným externým nástrojom, handler vždy vracia
// tool error. Vracia (loop, parsed, *ev).
func newFailLoop(t *testing.T, fc *breakerTestClock, tool, errMsg string) (*AgentLoop, *ModelResponse, *[]string, *fakeToolRunner, *tools.Registry) {
	t.Helper()
	reg := newBreakerRegistry(fc, tools.Spec{Name: tool, Timeout: 30 * time.Second, RatePerMin: 0, ReadOnly: true, Args: syntheticQueryArg()})
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		return "", fmt.Errorf("%s", errMsg)
	}}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}, Tools: reg})
	ev := &[]string{}
	parsed := &ModelResponse{Tool: tool, Args: map[string]any{"query": "q"}}
	return loop, parsed, ev, tr, reg
}

// TestRunTool_CircuitBreakerOpensAndFailsFast — 5 po sebe idúcich tool chýb na
// rovnakom externom nástroji → breaker open; ďalší call zlyhá FAST (handler
// NEvolaný — overené cez hit counter) s honest circuit-open chybou do návratu.
func TestRunTool_CircuitBreakerOpensAndFailsFast(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	loop, parsed, ev, tr, reg := newFailLoop(t, fc, "orbit_api", "orbit API down")

	for i := 0; i < breakerTestThreshold; i++ {
		if _, _, err := loop.runTool(context.Background(), parsed, ev); err == nil {
			t.Fatalf("call %d: čakám tool error (handler zlyhal)", i+1)
		}
	}
	if got := reg.Breaker.State("orbit_api"); got != "open" {
		t.Fatalf("breaker state=%q, čakám open po %d chybách", got, breakerTestThreshold)
	}
	hits := tr.calls
	_, _, err := loop.runTool(context.Background(), parsed, ev)
	if err == nil {
		t.Fatalf("6. call: čakám circuit-open fail-fast error")
	}
	if !strings.Contains(err.Error(), "circuit breaker OPEN") {
		t.Fatalf("6. call error=%q, čakám circuit-open honest error", err.Error())
	}
	if tr.calls != hits {
		t.Fatalf("handler volaný pri OPEN breakri (calls=%d, čakám %d nezmenené = fail-fast bez handlera)", tr.calls, hits)
	}
}

// TestRunTool_CircuitBreakerRecoveryAuto — open breaker, clock advance 60 s →
// half-open sonda; handler teraz úspešný → closed (F-802 recovery auto).
func TestRunTool_CircuitBreakerRecoveryAuto(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	reg := newBreakerRegistry(fc, tools.Spec{Name: "orbit_api", Timeout: 30 * time.Second, RatePerMin: 0, ReadOnly: true, Args: syntheticQueryArg()})
	fail := true
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		if fail {
			return "", fmt.Errorf("orbit API down")
		}
		return "orbit ok", nil
	}}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}, Tools: reg})
	parsed := &ModelResponse{Tool: "orbit_api", Args: map[string]any{"query": "q"}}
	ev := &[]string{}

	for i := 0; i < breakerTestThreshold; i++ {
		_, _, _ = loop.runTool(context.Background(), parsed, ev)
	}
	if got := reg.Breaker.State("orbit_api"); got != "open" {
		t.Fatalf("očakávam open po %d chybách, dostal %q", breakerTestThreshold, got)
	}
	// handler sa „napraví" + cooldown uplynie (polčasová oprava infraštruktúry).
	fail = false
	fc.advance(60 * time.Second) // F-802 half-open cooldown (parity tools.breakerHalfOpenCooldown)
	res, _, err := loop.runTool(context.Background(), parsed, ev)
	if err != nil {
		t.Fatalf("half-open sonda: neočakávaná chyba=%v (recovery auto zlyhalo)", err)
	}
	if !strings.Contains(res, "orbit ok") {
		t.Fatalf("half-open result=%q, čakám úspech handlera", res)
	}
	if got := reg.Breaker.State("orbit_api"); got != "closed" {
		t.Fatalf("po half-open success state=%q, čakám closed (recovery auto)", got)
	}
}

// TestRunTool_CoreToolNeverGated — core evidence nástroj (get_evidence, Core=true)
// NIKDY nepodlieha circuit breakeru: aj po 10 chybách zostáva handler volaný a
// breaker state closed-by-default (Core + call_agent = DegNA, F-802 neaplikovať).
func TestRunTool_CoreToolNeverGated(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	reg := tools.New()
	if err := reg.Register(tools.Spec{Name: "get_evidence", Timeout: 5 * time.Second, RatePerMin: 0, ReadOnly: true, Core: true,
		Args: []tools.ArgSpec{{Name: "evidence_id", Type: tools.ArgString}}}); err != nil {
		t.Fatal(err)
	}
	reg.Breaker = tools.NewBreaker(fc.Now)
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		return "", fmt.Errorf("store error")
	}}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}, Tools: reg})
	parsed := &ModelResponse{Tool: "get_evidence", Args: map[string]any{"evidence_id": "ev-1"}}
	ev := &[]string{}
	for i := 0; i < 10; i++ {
		if _, _, err := loop.runTool(context.Background(), parsed, ev); err == nil {
			t.Fatalf("call %d: core nástroj neočakáva nil (handler zlyhal)", i+1)
		}
	}
	if tr.calls != 10 {
		t.Fatalf("core handler calls=%d, čakám 10 (breaker core nástroj negate)", tr.calls)
	}
	if got := reg.Breaker.State("get_evidence"); got != "closed-by-default" {
		t.Fatalf("core nástroj breaker state=%q, čakám closed-by-default (nikdy negated)", got)
	}
}

// TestRunTool_CircuitBreakerSuccessResets — úspech POD thresholdom resetuje
// počítadlo po sebe idúcich chýb (F-802 closed success → reset consec).
func TestRunTool_CircuitBreakerSuccessResets(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	reg := newBreakerRegistry(fc, tools.Spec{Name: "orbit_api", Timeout: 30 * time.Second, RatePerMin: 0, ReadOnly: true, Args: syntheticQueryArg()})
	fail := true
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		if fail {
			return "", fmt.Errorf("orbit down")
		}
		return "ok", nil
	}}
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{}, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}, Tools: reg})
	parsed := &ModelResponse{Tool: "orbit_api", Args: map[string]any{"query": "q"}}
	ev := &[]string{}

	fail = true
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 1
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 2
	fail = false
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // úspech → reset consec=0
	fail = true
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 1
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 2
	if got := reg.Breaker.State("orbit_api"); got != "closed" {
		t.Fatalf("po 2+reset+2 state=%q, čakám closed (úspech resetoval consec)", got)
	}
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 3
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 4
	_, _, _ = loop.runTool(context.Background(), parsed, ev) // consec 5 → open
	if got := reg.Breaker.State("orbit_api"); got != "open" {
		t.Fatalf("po resetovaných 5 chybách state=%q, čakám open", got)
	}
}

// TestRunTool_Dep02ZabbixBreakerAgentContinues — DEP-02 (update
// requirement #134) scenár cez full Run loop: zabbix_api tool error → loop guard
// (3× po sebe, requirement D3) skipne ďalšie zabbix_api volania (skip NEreportuje
// breaker), zatiaľ čo INÝ externý nástroj (loki_query, handler úspech) beží ďalej
// → agent pokračuje (loop ide do final_report, out.Err=nil). NAMIESTO circuit
// breaker open-at-5 v rámci jedného behu teraz prehlasuje loop guard skip-at-3;
// breaker zostáva closed (skip NEreportuje) a vstupí až cez viac-behové akumulácie.
// Tool error + guard skip idú späť do agent kontextu (tool_error prefix). zabbix_api
// si drží Degraded=INT-09 label (katalóg nedotknutý).
func TestRunTool_Dep02ZabbixBreakerAgentContinues(t *testing.T) {
	fc := &breakerTestClock{t: time.Unix(1_000_000, 0)}
	reg := newBreakerRegistry(fc,
		tools.Spec{Name: "zabbix_api", Timeout: 30 * time.Second, RatePerMin: 0, ReadOnly: true, Degraded: tools.DegInt09, Args: syntheticQueryArg()},
		tools.Spec{Name: "loki_query", Timeout: 60 * time.Second, RatePerMin: 0, ReadOnly: true, Degraded: tools.DegCircuitBreaker, Args: syntheticQueryArg()},
	)
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		if tool == "zabbix_api" {
			return "", fmt.Errorf("zabbix API unavailable")
		}
		return "loki stream ok", nil
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallResp("zabbix_api"), // 1: fail (run, breaker report 1)
		toolCallResp("zabbix_api"), // 2: fail (run, breaker report 2)
		toolCallResp("zabbix_api"), // 3: fail (run, breaker report 3; guard streak=3)
		toolCallResp("zabbix_api"), // 4: skip (loop guard 3×; handler NEvolaný, breaker NEreportovaný)
		toolCallResp("zabbix_api"), // 5: skip (loop guard)
		toolCallResp("zabbix_api"), // 6: skip (loop guard)
		toolCallResp("loki_query"), // 7: agent pokračuje iným zdrojom (úspech)
		finalReportResp(),          // 8: loop terminuje
	}}
	rec := &fakeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: &fakeSink{}, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("DEP-02: Err=%v, čakám nil (agent pokračuje, nie crash investigácie)", out.Err)
	}
	conts := allContents(llm.reqs)
	// message shape: loop guard skip (requirement D3) ide do kontextu v tool_error konvencii.
	if !hasContent(conts, "tool_error: zabbix_api skipped after 3 consecutive failures;") {
		t.Fatalf("transcript neobsahuje loop-guard skip pre zabbix_api (T-134 D3, 3× po sebe): %v", conts)
	}
	if !hasContent(conts, "tool_error:") {
		t.Fatalf("transcript neobsahuje tool_error: prefix (chyba/skip sa nevrátila do kontextu agenta)")
	}
	// raw tool error príčina z prvých 3 spustených volaní sa tiež vracia do kontextu.
	if !hasContent(conts, "zabbix API unavailable") {
		t.Fatalf("transcript neobsahuje raw tool error príčinu (handler error z runs sa nestratil)")
	}
	// agent pokračuje: loki_query úspešný result v kontexte.
	if !hasContent(conts, "loki stream ok") {
		t.Fatalf("transcript neobsahuje loki_query result (agent nepokračoval iným zdrojom)")
	}
	// handler hit counter: zabbix_api práve 3× (guard skipne call 4-6 bez handlera), loki 1×.
	zabbixHits, lokiHits := 0, 0
	for _, tl := range tr.tools {
		switch tl {
		case "zabbix_api":
			zabbixHits++
		case "loki_query":
			lokiHits++
		}
	}
	if zabbixHits != 3 {
		t.Fatalf("zabbix_api handler volaný %d×, čakám 3 (loop guard 3× → call 4-6 skipnuté bez handlera)", zabbixHits)
	}
	if lokiHits != 1 {
		t.Fatalf("loki_query handler volaný %d×, čakám 1 (agent pokračuje iným nástrojom)", lokiHits)
	}
	// review finding (#218 nález 5/AK-5): triedy callov — 3 zlyhané zabbix behy + 1
	// úspešný loki = real, 3 guard skipy = skipped; slot triedy sa musia rovnať
	// budgetu (skip spotreboval slot, ale tool nevykonal).
	if loop.realToolCalls != 4 || loop.skippedToolCalls != 3 {
		t.Fatalf("counters: real=%d skipped=%d, čakám 4/3 (3 fail + 1 loki / 3 guard skipy)", loop.realToolCalls, loop.skippedToolCalls)
	}
	// breaker stav: zabbix_api zostáva CLOSED po behu — skipy NEreportujú breaker,
	// takže 3 reporty < threshold 5 (breaker vstupí až cez viac-behové akumulácie).
	if got := reg.Breaker.State("zabbix_api"); got != "closed" {
		t.Fatalf("zabbix_api breaker state=%q, čakám closed (skipy NEreportujú breaker; guard prehlasuje open-at-5 v rámci behu)", got)
	}
	if got := reg.Breaker.State("loki_query"); got == "open" || got == "half-open" {
		t.Fatalf("loki_query breaker state=%q, čakám negated (agent pokračuje iným zdrojom)", got)
	}
	// zabbix_api si zachoval Degraded=INT-09 (katalóg nedotknutý; breaker je
	// ortogonálna call-level ochrana, nie dátová degradácia).
	if s, _ := reg.Lookup("zabbix_api"); s.Degraded != tools.DegInt09 {
		t.Fatalf("zabbix_api Degraded=%q, čakám %q (katalóg nedotknutý)", s.Degraded, tools.DegInt09)
	}
	// recovery auto: clock advance 60 s → half-open → zabbix handler úspech → closed.
	fc.advance(60 * time.Second) // F-802 half-open cooldown (parity tools.breakerHalfOpenCooldown)
	if ok, _ := reg.Breaker.Allow("zabbix_api"); !ok {
		t.Fatalf("zabbix breaker po cooldowne nepustí sondu (recovery auto zlyhalo)")
	}
	reg.Breaker.Report("zabbix_api", true) // simulácia opraveného handlera
	if got := reg.Breaker.State("zabbix_api"); got != "closed" {
		t.Fatalf("zabbix recovery state=%q, čakám closed (half-open success → auto recovery)", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
