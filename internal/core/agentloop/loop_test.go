// GOLDEN testy agentovej slučky (requirement F-304:100–102).
// Čisto in-memory: fake LLM (skriptované odpovede), fake ToolRunner, fake
// EvidenceRecorder/Fetcher, fake ReportSink. Žiadne I/O, žiadny reálny model.
// Deterministické (injektný now nie je potrebný; guard používa time.Now default,
// wall-clock sa v testoch nevyčerpá).
package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// --- fakes ---

// fakeLLM — skriptované LLM odpovede (queue). tracks calls + všetky requesty.
type fakeLLM struct {
	responses []LLMResponse
	calls     int
	reqs      []LLMRequest
}

func (f *fakeLLM) Complete(_ context.Context, req LLMRequest) (LLMResponse, error) {
	f.reqs = append(f.reqs, req)
	if f.calls < len(f.responses) {
		r := f.responses[f.calls]
		f.calls++
		return r, nil
	}
	return LLMResponse{}, fmt.Errorf("fakeLLM: no more scripted responses (call %d)", f.calls)
}

// CompleteWithFallback — fake fallback walk (pre reťaz [primary, fallback],
// requirement): prejde modely po jednom, každý volá Complete; vráti prvý úspech
// inak poslednú chybu. loop_testy bez ModelChains túto cestu NEpoužívajú
// (chatWithSlot padá na single Complete).
func (f *fakeLLM) CompleteWithFallback(_ context.Context, models []string, req LLMRequest, onSwitch func(string, string, string)) (LLMResponse, string, error) {
	var lastErr error
	for _, model := range models {
		perReq := req
		perReq.Model = model
		resp, err := f.Complete(context.Background(), perReq)
		if err == nil {
			return resp, model, nil
		}
		if onSwitch != nil {
			onSwitch(model, "", err.Error())
		}
		lastErr = err
	}
	return LLMResponse{}, "", lastErr
}

// fakeToolRunner — echo result; ak resultFn nastavená, použije sa.
type fakeToolRunner struct {
	calls    int
	tools    []string
	resultFn func(tool string, args map[string]any) (string, error)
}

func (f *fakeToolRunner) Run(_ context.Context, tool string, _ map[string]any) (string, error) {
	f.calls++
	f.tools = append(f.tools, tool)
	if f.resultFn != nil {
		return f.resultFn(tool, nil)
	}
	return "result for " + tool, nil
}

// fakeRecorder — record verbatim, ids ev-1..; tracks raw (pre truncation check).
type fakeRecorder struct {
	calls   int
	tools   []string
	queries []string
	raw     [][]byte
	nextID  int
}

func (f *fakeRecorder) Record(_ context.Context, tool, query string, _ time.Time, raw []byte) (string, error) {
	f.calls++
	f.tools = append(f.tools, tool)
	f.queries = append(f.queries, query)
	f.raw = append(f.raw, append([]byte(nil), raw...))
	f.nextID++
	return fmt.Sprintf("ev-%d", f.nextID), nil
}

// fakeFetcher — refetch raw; tracks calls + ids.
type fakeFetcher struct {
	calls int
	ids   []string
	raw   []byte
	// query — zdrojová identita dôkazu (F-311; requirement): key-line
	// entity-view geometria; "" = head-view fallback (pôvodné správanie).
	query string
}

func (f *fakeFetcher) Fetch(_ context.Context, id string) ([]byte, string, error) {
	f.calls++
	f.ids = append(f.ids, id)
	return f.raw, f.query, nil
}

// fakeSink — capture Save calls.
type fakeSink struct {
	calls   int
	reports []FinalReport
	ids     []string
}

func (f *fakeSink) Save(_ context.Context, id string, report FinalReport) error {
	f.calls++
	f.reports = append(f.reports, report)
	f.ids = append(f.ids, id)
	return nil
}

// recordingAllocator — fake slot allocator; recordí KAŽDÝ Acquire argument
// (prioritu) do poradia. Overuje D-A1: slot sa acquire per LLM request, priorita
// NormalizePriority(in.Priority) na KAŽDÝ request. Implementuje slotAllocator
// seam (loop.go), injektuje sa white-box cez loop.alloc.
type recordingAllocator struct {
	priorities []investigate.Priority
}

func (f *recordingAllocator) Acquire(_ context.Context, p investigate.Priority) (func(), error) {
	f.priorities = append(f.priorities, p)
	return func() {}, nil
}

func (f *recordingAllocator) count() int { return len(f.priorities) }
func (f *recordingAllocator) allMatch(want investigate.Priority) bool {
	for _, p := range f.priorities {
		if p != want {
			return false
		}
	}
	return len(f.priorities) > 0
}

// --- helpers ---

func resp(s string, in, out int) LLMResponse {
	return LLMResponse{Content: s, TokensIn: in, TokensOut: out}
}

func linesN(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "line-%03d\n", i)
	}
	return strings.TrimRight(b.String(), "\n")
}

// allContents — flatten všetky message contenty cez všetky requesty.
func allContents(reqs []LLMRequest) []string {
	var out []string
	for _, r := range reqs {
		for _, m := range r.Messages {
			out = append(out, m.Content)
		}
	}
	return out
}

func hasContent(conts []string, substr string) bool {
	for _, c := range conts {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

// repairInstructionPrefix — pevná úvodná veta repair inštrukcie, spoločná pre
// statický fallback (bez detailu) aj enrichment (S2/AK2 #79: dynamický render).
// Testy overujú ňu namiesto presnej rovnosti s repairInstruction (tá platí len
// pre fallback cestu bez štruktúrovaného detailu).
const repairInstructionPrefix = "Your previous response was not valid JSON matching the required schema"

func countContent(conts []string, substr string) int {
	n := 0
	for _, c := range conts {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// baseInput — štandardný ExecutionInput pre testy.
func baseInput() investigate.ExecutionInput {
	return investigate.ExecutionInput{InvestigationID: "inv-1", ClusterID: "cluster-1", Attempt: 1, FromSeq: 0}
}

// TestAgentLoop_HappyPath (g1): plan→tool_call→finding→tool_call→final_report
// (2 tool calls) → success, budget_used, evidence_ids sorted, transcript má
// tool results.
func TestAgentLoop_HappyPath(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q1"}}`, 5, 5),
		resp(`{"action":"finding","finding":"found X"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"k8s","args":{"query":"q2"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"root cause R","confidence":0.9,"evidence_ids":[]}}}`, 5, 5),
	}}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("happy path: Err=%v, čakal nil", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (final_report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.BudgetUsed.ToolCalls != 2 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 2", rep.BudgetUsed.ToolCalls)
	}
	if got := rep.RootCause.EvidenceIDs; len(got) != 2 || got[0] != "ev-1" || got[1] != "ev-2" {
		t.Fatalf("evidence_ids=%v, čakám [ev-1 ev-2] sorted", got)
	}
	if rep.RootCause.Status != "PROVEN" || rep.RootCause.Statement != "root cause R" {
		t.Fatalf("root_cause status/statement=%q/%q", rep.RootCause.Status, rep.RootCause.Statement)
	}
	if tr.calls != 2 {
		t.Fatalf("tool calls=%d, čakám 2", tr.calls)
	}
	if rec.calls != 2 {
		t.Fatalf("evidence records=%d, čakám 2", rec.calls)
	}
	// transcript (posledný request pred final_report) obsahuje tool results.
	conts := allContents(llm.reqs)
	if !hasContent(conts, "result for loki") || !hasContent(conts, "result for k8s") {
		t.Fatalf("transcript neobsahuje tool results: %v", conts)
	}
}

// TestAgentLoop_InvalidJSONRepaired (g2): nevalidný JSON raz → repair inštrukcia
// poslaná, druhá odpoveď validná → success.
func TestAgentLoop_InvalidJSONRepaired(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		// turn1 nevalidný (7 in + 3 out = 10 tok); repair odpoveď (11 in +
		// 4 out = 15 tok). Spolu 25 tok (V3: repair tokeny sa accountia).
		resp(`{not json`, 7, 3),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 11, 4),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("repaired path: Err=%v, čakal nil", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám 2 (1× repair)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	rep := sink.reports[0]
	// V3: celkové tokeny = turn1 (7+3) + repair (11+4) = 25.
	if want := 7 + 3 + 11 + 4; rep.BudgetUsed.Tokens != want {
		t.Fatalf("BudgetUsed.Tokens=%d, čakám %d (turn1 tokeny + repair tokeny)", rep.BudgetUsed.Tokens, want)
	}
	if rep.RootCause.Statement != "done" {
		t.Fatalf("statement=%q, čakám done", rep.RootCause.Statement)
	}
	// empty status → UNRESOLVED (soft normalizácia).
	if rep.RootCause.Status != "UNRESOLVED" {
		t.Fatalf("status=%q, čakám UNRESOLVED", rep.RootCause.Status)
	}
	// S2/AK2 (#79): repair inštrukcia je teraz dynamická (enrichment) — zdieľa
	// pevnú kostru statického repairInstruction, preto overujeme jej spoločnú
	// vetu (nie presnú rovnosť fallbacku).
	if !hasContent(allContents(llm.reqs), repairInstructionPrefix) {
		t.Fatalf("repair inštrukcia nebola poslaná modelu")
	}
}

// TestAgentLoop_InvalidJSONRepairedFallbackInstruction (S2/AK2 #79): keď parse
// failure nesie štruktúrovaný detail, repair inštrukcia je obohatená (Base
// fallback sa NEposiela); obsahuje pôvodný JSON error text prvého failureu.
func TestAgentLoop_InvalidJSONRepairedFallbackInstruction(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{not json`, 7, 3),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 11, 4),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("repaired path: Err=%v, čakal nil", out.Err)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, `"action"`) {
		t.Fatalf("enriched repair nemá field detail: %v", conts)
	}
	if !hasContent(conts, "invalid character") {
		t.Fatalf("enriched repair nemá pôvodný JSON error text")
	}
}

// TestAgentLoop_InvalidJSONTwice (g3): nevalidný dvakrát → ErrProtocolError,
// žiadny report, práve 2 Complete calls.
func TestAgentLoop_InvalidJSONTwice(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{not json`, 5, 5),
		resp(`still {bad`, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, ErrProtocolError) {
		t.Fatalf("Err=%v, čakám ErrProtocolError", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám presne 2", llm.calls)
	}
	if sink.calls != 0 {
		t.Fatalf("Save calls=%d, čakám 0 (žiadny report pri protocol error)", sink.calls)
	}
}

// TestAgentLoop_TruncateCompressRefetch (g4): 80-line result → recorder verbatim,
// model context 50 lines + marker; starší result komprimovaný; refetch vráti
// stored head truncovaný per context policy (≤50 riadkov + marker) a po refetch
// turne beží kompaktácia starších resultov (V2).
func TestAgentLoop_TruncateCompressRefetch(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q1"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"k8s","args":{"query":"q2"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"ev-1"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		if tool == "loki" {
			return linesN(80), nil
		}
		return "result for " + tool, nil
	}}
	rec := &fakeRecorder{}
	fetch := &fakeFetcher{raw: []byte(linesN(80))}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec,
		EvidenceFetcher: fetch, ReportSink: sink, CompactKeepRecent: 1,
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("g4: Err=%v, čakal nil", out.Err)
	}
	// recorder dostal full verbatim (80 lines) pre loki.
	if rec.calls != 2 {
		t.Fatalf("recorder calls=%d, čakám 2 (loki+k8s)", rec.calls)
	}
	if !strings.Contains(string(rec.raw[0]), "line-079") {
		t.Fatalf("recorder nedostal verbatim 80-line result: %q", string(rec.raw[0]))
	}
	// truncation: reqs[1] (iter2) má 50-line content + marker, žiadny line-050.
	c1 := allContents(llm.reqs[1:2])
	if !hasContent(c1, "[truncated: 30 more lines]") {
		t.Fatalf("truncation marker chýba v iter2 requeste")
	}
	if hasContent(c1, "line-050") {
		t.Fatalf("truncation prekročil 50 riadkov (line-050 prítomný)")
	}
	// kompresia: reqs[2] (iter3) obsahuje komprimovaný ev-1 summary.
	c2 := allContents(llm.reqs[2:])
	if !hasContent(c2, "evidence_id=ev-1, summary=") {
		t.Fatalf("kompresia staršieho result chýba (evidence_id+summary)")
	}
	// refetch: fetcher hit + stored head truncovaný na ≤50 riadkov + marker
	// vrátený modelu (NIE full raw).
	if fetch.calls < 1 {
		t.Fatalf("fetcher nebol hitnutý pre refetch")
	}
	cLast := allContents(llm.reqs[len(llm.reqs)-1:])
	if !hasContent(cLast, "line-049") {
		t.Fatalf("refetch nevrátil truncated head (line-049) modelu")
	}
	if hasContent(cLast, "line-050") {
		t.Fatalf("refetch prekročil 50 riadkov (line-050 prítomný)")
	}
	if hasContent(cLast, "line-079") {
		t.Fatalf("refetch neaplikoval truncation (full raw line-079 prítomný)")
	}
	if !hasContent(cLast, "[truncated: 30 more lines]") {
		t.Fatalf("refetch marker chýba")
	}
	// kompaktácia beží aj po refetch turne: k8s (ev-2) starší result komprimovaný.
	if !hasContent(cLast, "evidence_id=ev-2, summary=") {
		t.Fatalf("kompresia po refetch turne chýba (ev-2 k8s)")
	}
}

// TestAgentLoop_BudgetCallsExhaustion (g5): tool calls > ToolCallTotal(3) →
// non-empty report + typed budget error + budget_used.
func TestAgentLoop_BudgetCallsExhaustion(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
	}}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	limits := investigate.DefaultBudgetLimits()
	limits.ToolCallTotal = 3
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: rec,
		ReportSink: sink, LimitsOverride: limits,
	})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetCalls) {
		t.Fatalf("Err=%v, čakám ErrBudgetCalls", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Statement == "" {
		t.Fatalf("syntetizovaný report má prázdny statement (never-empty invariant)")
	}
	if rep.BudgetUsed.ToolCalls != 3 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 3", rep.BudgetUsed.ToolCalls)
	}
	// review finding D2 (#217): spoločný call budget stall → budget_calls dôvod.
	assertStallReportSurfaced(t, rep, string(investigate.StallReasonBudgetCalls))
}

// TestAgentLoop_EmergencySummarize (g6): token accounting dosiahne 85 % →
// emergency inštrukcia v transcripte práve raz.
func TestAgentLoop_EmergencySummarize(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		// 850 tok z 1000 = 85 % → emergency tripped po AccountTokens.
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 425, 425),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: &fakeRecorder{},
		ReportSink: sink, TokenBudget: 1000,
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("g6: Err=%v, čakal nil", out.Err)
	}
	emerg := emergencyInstruction(150, 1000)
	if n := countContent(allContents(llm.reqs), emerg); n != 1 {
		t.Fatalf("emergency inštrukcia sa objavila %d×, čakám presne 1", n)
	}
}

// TestAgentLoop_NoProgressNudge (requirement): ten istý nástroj vráti 3×
// po sebe prázdny výsledok → no-progress nudge v transcripte PRÁVE RAZ; ďalšie
// prázdne výsledky nudge NEopakujú (one-shot, E7 tvar). Query sú jedinečné, aby
// dedupe skip neinterferoval so streak scenárom.
func TestAgentLoop_NoProgressNudge(t *testing.T) {
	tr := &scriptedToolRunner{resultFn: func(string, map[string]any) (string, error) { return "", nil }}
	llm := &fakeLLM{responses: []LLMResponse{
		toolCallRespQuery("loki", "q1"),
		toolCallRespQuery("loki", "q2"),
		toolCallRespQuery("loki", "q3"),
		toolCallRespQuery("loki", "q4"),
		toolCallRespQuery("loki", "q5"),
		finalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{}, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("T-939: Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 5 {
		t.Fatalf("ToolRunner.Run volaný %d×, čakám 5 (jedinečné query → žiadny dedupe skip)", tr.calls)
	}
	// Nudge sa posiela raz za beh; v poslednom requeste (= celá história) sa
	// musí objaviť práve 1×, hoci prázdnych výsledkov bolo 5.
	lastReq := llm.reqs[len(llm.reqs)-1]
	n := 0
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "NO PROGRESS") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("no-progress nudge v poslednom requeste=%d, čakám presne 1 (one-shot po 3 po sebe prázdnych)", n)
	}
	// Presný text nudge (streak=3 v momente fóre): menuje nástroj + počet.
	if !hasContent(allContents(llm.reqs), noProgressInstruction("loki", 3)) {
		t.Fatalf("chýba noProgressInstruction(loki, 3) text v transcripte")
	}
}

// TestAgentLoop_SlotWaitTimeout (g7): allocator capacity 1 obsadená → Run
// vráti typed chybu (ctx DeadlineExceeded pre P4 bez stropu).
func TestAgentLoop_SlotWaitTimeout(t *testing.T) {
	alloc := investigate.NewSlotAllocator(func() int { return 1 })
	holder, err := alloc.Acquire(context.Background(), investigate.PrioP4)
	if err != nil {
		t.Fatalf("obsadenie slotu zlyhalo: %v", err)
	}
	defer holder()

	llm := &fakeLLM{}
	loop := NewAgentLoop(Config{LLMClient: llm, Allocator: alloc})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out := loop.Run(ctx, baseInput())
	if out.Err == nil {
		t.Fatalf("očakávam chybu slot wait, Err=nil")
	}
	if !errors.Is(out.Err, context.DeadlineExceeded) {
		t.Fatalf("Err=%v, čakám context.DeadlineExceeded (typed slot wait)", out.Err)
	}
	if llm.calls != 0 {
		t.Fatalf("LLM nemal byť volaný pri slot wait: calls=%d", llm.calls)
	}
}

// TestAgentLoop_PriorityPassthrough (R1b, D3): ExecutionInput.Priority sa prepíše
// do acquireSlot → alloc.Acquire (NormalizePriority: platné 1..4 nezmenené,
// zero aj neznáma → P4). Overuje posledný hop reťaze funnel→WithPriority→
// Investigation.Priority→claim→ExecutionInput.Priority→acquireSlot→Acquire.
func TestAgentLoop_PriorityPassthrough(t *testing.T) {
	cases := []struct {
		name     string
		priority investigate.Priority
		want     investigate.Priority
	}{
		{"P1 passthrough", investigate.PrioP1, investigate.PrioP1},
		{"zero → P4 default", 0, investigate.PrioP4},
		{"neznáma (mimo 1..4) → P4", 7, investigate.PrioP4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := &recordingAllocator{}
			// 2-turn run (tool_call → final_report) = 2 LLM requesty →
			// 2 per-request acquire (D-A1); každá musí dostať normalizovanú
			// prioritu.
			llm := &fakeLLM{responses: []LLMResponse{
				resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 1, 1),
				resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"ok"}}}`, 1, 1),
			}}
			loop := NewAgentLoop(Config{
				LLMClient:        llm,
				ToolRunner:       &fakeToolRunner{},
				EvidenceRecorder: &fakeRecorder{},
			})
			loop.alloc = alloc // white-box: injektuj recording fake do seamu
			in := baseInput()
			in.Priority = tc.priority
			out := loop.Run(context.Background(), in)
			if out.Err != nil {
				t.Fatalf("Err=%v, čakám nil (slot aj LLM v poriadku)", out.Err)
			}
			if alloc.count() != 2 {
				t.Fatalf("Acquire calls=%d, čakám 2 (per-request: tool_call + final_report turn)", alloc.count())
			}
			if !alloc.allMatch(tc.want) {
				t.Fatalf("recorded priorities=%v, čakám každú == %s", alloc.priorities, tc.want)
			}
		})
	}
}

// TestAgentLoop_SlotReleasedBetweenLLMTurns (D-A1): slot sa drží len
// počas LLM requestu, NIE počas tool execution / evidence write. Capacity 1:
// počas scripted tool call musí byť BusySlots()==0 a súbežný druhý Acquire
// (ekvivalent inej investigácie) VIE vziať uvoľnený slot. Deterministické
// (tool beží synchronne v loop gorutíne), -race bezpečné.
func TestAgentLoop_SlotReleasedBetweenLLMTurns(t *testing.T) {
	alloc := investigate.NewSlotAllocator(func() int { return 1 })

	var slotHeldDuringTool, secondAcquireFailed bool
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		// Slot MUST byť uvoľnený počas tool execution (iný LLM request by inak
		// nemohol vziať slot — dôkaz že slot nie je per-investigácia).
		if alloc.BusySlots() != 0 {
			slotHeldDuringTool = true
		}
		// Druhý acquirer berie uvoľnený slot počas nášho tool call.
		rel2, aerr := alloc.Acquire(context.Background(), investigate.PrioP4)
		if aerr != nil {
			secondAcquireFailed = true
		} else {
			rel2()
		}
		return "result for " + tool, nil
	}}

	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, Allocator: alloc})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if slotHeldDuringTool {
		t.Fatalf("slot bol držaný počas tool execution (BusySlots != 0) — slot nie je per-request")
	}
	if secondAcquireFailed {
		t.Fatalf("súbežný druhý acquirer nevedel vziať uvoľnený slot počas tool execution")
	}
}

// TestAgentLoop_WallClockExhaustion (V1): F-303 hard wall-clock (20
// min). Injektný now guardu advance beyond wall po prvom tool calle → ďalšia
// per-turn wall pre-check dead-stopne investigáciu: syntetizovaný never-empty
// report + typed ErrBudgetWall (errors.Is) + sink Save + budget_used.wall_clock_s
// > 0.
func TestAgentLoop_WallClockExhaustion(t *testing.T) {
	var mu sync.Mutex
	cur := time.Now()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return cur }
	advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); cur = cur.Add(d) }

	// Prvý tool call "spotrebuje" viac než wall (21 min > 20 min); ďalšia
	// per-turn wall pre-check dead-stopne beh pred druhým tool callom.
	var toolCalls int
	tr := &fakeToolRunner{resultFn: func(tool string, _ map[string]any) (string, error) {
		toolCalls++
		advance(21 * time.Minute)
		return "result for " + tool, nil
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"unreachable"}}}`, 5, 5),
	}}
	sink := &fakeSink{}
	limits := investigate.DefaultBudgetLimits() // WallClock = 20 min
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: tr, EvidenceRecorder: &fakeRecorder{},
		ReportSink: sink, LimitsOverride: limits, Now: now,
	})

	out := loop.Run(context.Background(), baseInput())
	if !errors.Is(out.Err, investigate.ErrBudgetWall) {
		t.Fatalf("Err=%v, čakám investigate.ErrBudgetWall (hard wall-clock)", out.Err)
	}
	if toolCalls != 1 {
		t.Fatalf("tool volaný %d×, čakám 1 (wall dead-stop pred 2. tool callom)", toolCalls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report po wall exhauste)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Statement == "" {
		t.Fatalf("syntetizovaný report má prázdny statement (never-empty invariant)")
	}
	if rep.BudgetUsed.WallClockS <= 0 {
		t.Fatalf("budget_used.wall_clock_s=%d, čakám > 0 (wall exhaust)", rep.BudgetUsed.WallClockS)
	}
}

// assertStallReportSurfaced — review finding D2: stall-path report musí byť
// viditeľne obmedzený (data_limited=true) a niesť klasifikovaný stall dôvod vo
// verdict_reason ("stalled: <taxonomický StallReason>"), inak konzument nevie
// odlíšiť stall od plnohodnotného UNRESOLVED verdiktu.
func assertStallReportSurfaced(t *testing.T, rep FinalReport, wantReason string) {
	t.Helper()
	if !rep.DataLimited {
		t.Fatalf("stall report.DataLimited=false, čakám true")
	}
	if want := stalledVerdictPrefix + wantReason; rep.VerdictReason != want {
		t.Fatalf("stall report.VerdictReason=%q, čakám %q", rep.VerdictReason, want)
	}
}

// TestAgentLoop_TurnCap (g8): model loopuje tool_call donekonečna (~105) →
// syntetizovaný report + ErrAgentStepLimit (lead per-agent step limit).
func TestAgentLoop_TurnCap(t *testing.T) {
	resps := make([]LLMResponse, 0, 105)
	for i := 0; i < 105; i++ {
		resps = append(resps, resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5))
	}
	llm := &fakeLLM{responses: resps}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: rec, ReportSink: sink,
	})

	out := loop.Run(context.Background(), baseInput())
	var stepLimit *investigate.ErrAgentStepLimit
	if !errors.As(out.Err, &stepLimit) {
		t.Fatalf("Err=%v, čakám *investigate.ErrAgentStepLimit", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (syntetizovaný report)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Statement == "" {
		t.Fatalf("syntetizovaný report má prázdny statement")
	}
	if rep.BudgetUsed.ToolCalls != 100 {
		t.Fatalf("BudgetUsed.ToolCalls=%d, čakám 100 (lead max steps)", rep.BudgetUsed.ToolCalls)
	}
	// review finding D2 (#217): step-limit stall je v reporte viditeľný.
	assertStallReportSurfaced(t, rep, string(investigate.StallReasonStepLimit))
}

// TestBudgetDefaultsParityAgentloop — #185 cross-package paritný guard:
// agentloop defaulty (defaultLeadSteps/defaultTokenBudget) musia zrkadliť
// investigate.DefaultBudgetLimits(); LeadMaxSteps == DefaultToolCallTotal
// drží jedno číslo pre shared pool aj per-agent step hranicu. Residual:
// config.DefaultBudgetTokens (cmd vrstva) sa tu nedá pokryť — config nesmie
// importovať core balíky (D5 layering), kryje ho config_test + S4 docs.
func TestBudgetDefaultsParityAgentloop(t *testing.T) {
	limits := investigate.DefaultBudgetLimits()
	if defaultLeadSteps != limits.LeadMaxSteps {
		t.Fatalf("defaultLeadSteps=%d, limits.LeadMaxSteps=%d — parita!",
			defaultLeadSteps, limits.LeadMaxSteps)
	}
	if defaultLeadSteps != investigate.DefaultToolCallTotal {
		t.Fatalf("defaultLeadSteps=%d, DefaultToolCallTotal=%d — parita!",
			defaultLeadSteps, investigate.DefaultToolCallTotal)
	}
	if defaultTokenBudget != limits.TokenTotal {
		t.Fatalf("defaultTokenBudget=%d, limits.TokenTotal=%d — parita!",
			defaultTokenBudget, limits.TokenTotal)
	}
}

// TestAgentLoop_ExecutorConformance: AgentLoop spĺňa investigate.Executor.
func TestAgentLoop_ExecutorConformance(t *testing.T) {
	var _ investigate.Executor = (*AgentLoop)(nil)
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"x"}}}`, 1, 1),
	}}})
	_ = loop.Run(context.Background(), baseInput())
}

// TestAgentLoop_NilSafeDefaults: všetky porty nil → loop stále beží (no-op).
func TestAgentLoop_NilSafeDefaults(t *testing.T) {
	loop := NewAgentLoop(Config{LLMClient: &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"nil-ok"}}}`, 1, 1),
	}}})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("nil-safe: Err=%v", out.Err)
	}
}

// --- protocol + prompt testy ---

func TestModelResponse_Validate(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		wantErr bool
	}{
		{"plan ok", `{"action":"plan"}`, false},
		{"tool_call ok", `{"action":"tool_call","tool":"loki","args":{"q":"x"}}`, false},
		{"tool_call no tool", `{"action":"tool_call"}`, true},
		{"finding ok", `{"action":"finding","finding":"f"}`, false},
		{"finding empty", `{"action":"finding","finding":"  "}`, true},
		{"final_report ok", `{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`, false},
		{"final_report no statement", `{"action":"final_report","final_report":{"root_cause":{}}}`, true},
		{"unknown action", `{"action":"frobnicate"}`, true},
		{"legacy tool alias", `{"action":"tool","tool":"loki"}`, false},
		{"missing action", `{"tool":"loki"}`, true},
		{"malformed json", `{not json`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := parseModelResponse(tc.json)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("čakám chybu pre %q", tc.json)
				}
				return
			}
			if err != nil {
				t.Fatalf("neočakávaná chyba: %v", err)
			}
			if parsed == nil {
				t.Fatalf("parsed=nil pre validný vstup")
			}
		})
	}
}

// TestModelAction_LegacyAliasOverJSON: "tool" sa mapne na tool_call pri plnom
// Unmarshal modelu.
func TestModelAction_LegacyAliasOverJSON(t *testing.T) {
	var r ModelResponse
	if err := json.Unmarshal([]byte(`{"action":"tool","tool":"loki","args":{"q":"x"}}`), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Action != ActionToolCall {
		t.Fatalf("action=%q, čakám tool_call (legacy alias)", r.Action)
	}
	if r.Tool != "loki" {
		t.Fatalf("tool=%q, čakám loki", r.Tool)
	}
}

func TestNormalizeRootCauseStatus(t *testing.T) {
	log := nopLogger{}
	if got := normalizeRootCauseStatus("PROVEN", log); got != "PROVEN" {
		t.Fatalf("PROVEN → %q", got)
	}
	if got := normalizeRootCauseStatus("ELIMINATED_ALL", log); got != "ELIMINATED_ALL" {
		t.Fatalf("ELIMINATED_ALL → %q", got)
	}
	if got := normalizeRootCauseStatus("WEIRD", log); got != "UNRESOLVED" {
		t.Fatalf("WEIRD → %q, čakám UNRESOLVED", got)
	}
	if got := normalizeRootCauseStatus("", log); got != "UNRESOLVED" {
		t.Fatalf("empty → %q, čakám UNRESOLVED", got)
	}
	// Q8/#204 C10 — UNPROVEN v ľubovoľnej case (model vracia "unproven"),
	// #209 pattern: case-insensitive + TrimSpace, kanonická hodnota na výstupe.
	for _, in := range []string{"UNPROVEN", "unproven", "Unproven", " unproven "} {
		if got := normalizeRootCauseStatus(in, log); got != StatusUnproven {
			t.Fatalf("%q → %q, čakám UNPROVEN", in, got)
		}
	}
	if got := normalizeRootCauseStatus("proven", log); got != "PROVEN" {
		t.Fatalf("proven → %q, čakám PROVEN (case-insensitive)", got)
	}
}

func TestBuildSystemPrompt_Size(t *testing.T) {
	p := BuildSystemPrompt()
	if len(p) == 0 {
		t.Fatalf("prázdny prompt")
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
	// #333 S5: presná veľkosť promptu (ratchet) — každá zmena musí vedome
	// aktualizovať toto číslo AJ prompt_bytes v ci/invariants/baseline.json
	// (pattern: baseline bump v tom istom commite).
	const wantBytes = 11146
	if len(p) != wantBytes {
		t.Fatalf("prompt má %d B, čakám presne %d B (#333 S5; pri zmene aktualizuj aj ci/invariants/baseline.json)", len(p), wantBytes)
	}
	// obsahuje kľúčové sekcie metodiky.
	for _, want := range []string{"INVESTIGATION LEAD", "HYPOTHESIS", "EVIDENCE", "final_report", "refetch_evidence", "claims",
		// requirement S4: nové claimsSection odrážky (absence-claim + EXACT-copy) — pinned.
		"Absence claims: when the tool output is the citable empty-result form",
		"quoted_evidence is an EXACT 3-8 token copy from the tool output",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje %q", want)
		}
	}
}

// TestBuildSystemPrompt_ActionDictionaryPin — požiadavka 1 / AC1
// RESPONSE PROTOCOL nesie action slovník, kde každá akcia vysvetľuje, ČO
// znamená (affordance — model nevidí len mená), a pravidlo, že action mená
// NIE sú tool mená (konflácia memory_write-as-action z #333). Pin je scoped
// na protokolovú sekciu (hlavička → "Schema:"); memory_write v legálnom
// tool_call tvare nesie memorySection, didaktický repair ho menuje mimo
// bazálneho promptu.
func TestBuildSystemPrompt_ActionDictionaryPin(t *testing.T) {
	p := BuildSystemPrompt()
	start := strings.Index(p, "RESPONSE PROTOCOL (JSON, NOT function calling)\n")
	end := strings.Index(p, "\nSchema:\n")
	if start < 0 || end <= start {
		t.Fatalf("RESPONSE PROTOCOL sekcia alebo schema marker chýba (start=%d end=%d)", start, end)
	}
	section := p[start:end]
	for _, want := range []string{
		// jedna línia na akciu: meno + sémantika (čo akcia znamená).
		"- plan: propose the next step / reason before acting (no side effect).\n",
		"- tool_call: execute a read-only tool; set tool + args; the result returns as a new message.\n",
		"- finding: state a concrete claim or observation in the finding field.\n",
		"- final_report: close the investigation with the verdict and full report in final_report.\n",
		// action ≠ tool: tool meno patrí do tool_call.tool, nikdy do action.
		"- action names are NOT tool names: a tool name goes in tool_call's tool field, never in action.\n",
		// legacy alias ostáva prijatý (parser #136 defense in depth).
		"- the legacy alias \"tool\" is accepted as a synonym for tool_call.\n",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("RESPONSE PROTOCOL slovník neobsahuje %q VERBATIM:\n%s", want, section)
		}
	}
	// Uzavretá množina action mien: "- <name>:" bullet smie byť len niektorá
	// z 4 kanonických akcií (ValidActions = jediný zdroj pravdy). Tool mená
	// (memory_write/remember/note) sa ako action v slovníku nesmú objaviť.
	legal := make(map[string]struct{}, len(ValidActions()))
	for _, action := range ValidActions() {
		legal[string(action)] = struct{}{}
	}
	seen := make(map[string]struct{}, len(legal))
	for _, line := range strings.Split(section, "\n") {
		name, ok := strings.CutPrefix(line, "- ")
		if !ok {
			continue
		}
		name, _, ok = strings.Cut(name, ":")
		if !ok || name == "" {
			continue
		}
		actionName := true
		for _, r := range name {
			if (r < 'a' || r > 'z') && r != '_' {
				actionName = false
				break
			}
		}
		if !actionName {
			continue // prózový bullet (napr. "- action names are NOT tool names: …")
		}
		if _, allowed := legal[name]; !allowed {
			t.Fatalf("slovník uvádza nekanonické action meno %q — tool meno (napr. memory_write) patrí len do tool_call.tool", name)
		}
		seen[name] = struct{}{}
	}
	for _, action := range ValidActions() {
		if _, ok := seen[string(action)]; !ok {
			t.Fatalf("slovník nemá riadok \"- %s:\" pre kanonickú akciu", action)
		}
	}
	// #333 konflácia: memory_write sa v protokolovej sekcii nesmie spomenúť
	// vôbec — legálny tool_call tvar nesie memorySection.
	if strings.Contains(section, "memory_write") {
		t.Fatalf("RESPONSE PROTOCOL slovník menuje memory_write — memory_write je TOOL, nie action (patrí do memorySection)")
	}
}

// TestBuildSystemPromptRefutationProtocolPins — review finding #249 E1 (§E1)
// prompt nesie novú sekciu REFUTATION PROTOCOL za HYPOTHESIS DISCIPLINE a pred
// EVIDENCE RULES, s tromi receptami konkrétneho protidôkazu (closed-world
// metrika, plná enumerácia, run-history) a pravidlom, že log-absencia bez
// dôkazu živého streamu je weak → elimination_reason, nikdy eliminated_by.
// Staré znenie „Prefer eliminating hypotheses over confirming them." (RC-D:
// eliminuj bez návodu ako) je nahradené formuláciou s closed-world dôkazom.
func TestBuildSystemPromptRefutationProtocolPins(t *testing.T) {
	p := BuildSystemPrompt()
	hypIdx := strings.Index(p, "HYPOTHESIS DISCIPLINE\n")
	refIdx := strings.Index(p, "REFUTATION PROTOCOL\n")
	evIdx := strings.Index(p, "EVIDENCE RULES\n")
	if hypIdx < 0 || refIdx < 0 || evIdx < 0 {
		t.Fatalf("prompt nemá HYPOTHESIS DISCIPLINE / REFUTATION PROTOCOL / EVIDENCE RULES sekciu (hyp=%d ref=%d ev=%d)", hypIdx, refIdx, evIdx)
	}
	if hypIdx >= refIdx || refIdx >= evIdx {
		t.Fatalf("REFUTATION PROTOCOL nie je za HYPOTHESIS DISCIPLINE a pred EVIDENCE RULES (hyp=%d ref=%d ev=%d)", hypIdx, refIdx, evIdx)
	}
	section := p[refIdx:evIdx]
	for _, want := range []string{
		// recept 1: closed-world metrika (konkluzívne).
		`up{job="X"}==1`,
		`rate(http_requests_total{job="X",code=~"5.."}[5m])==0`,
		// recept 2: plná enumerácia (0 riadkov pri živom selectore = uzavretý svet).
		"count by (pod) (restarts)",
		"is a closed world, not silence",
		// recept 3: run-history (prázdna história behov flowu).
		"orbit_executions",
		// pravidlo weak absencie: elimination_reason áno, eliminated_by nie.
		"is WEAK, not counter-evidence",
		"record it in elimination_reason, never in eliminated_by",
		// preformulované „Prefer eliminating" (RC-D).
		"Prefer eliminating with closed-world evidence; a hypothesis you cannot refute stays active.",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("REFUTATION PROTOCOL neobsahuje %q VERBATIM:\n%s", want, section)
		}
	}
	if old := "Prefer eliminating hypotheses over confirming them."; strings.Contains(p, old) {
		t.Fatalf("prompt stále obsahuje staré zavádzajúce znenie %q", old)
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding: liveness recept v prompte — absencia ako protidôkaz až po dôkaze živosti streamu)
// TestBuildSystemPromptLivenessRecipePin — review finding #250 D2 (AK-5): prompt nesie
// liveness recept za pinovaným weak pravidlom — absencia sa smie použiť ako
// protidôkaz len po dôkaze živosti streamu (tá istá query bez filtra v tom
// istom okne vráti ≥1 záznam); inak je to len slabý dôkaz. Bez receptu lead
// nemá postup, ako weak pravidlo splniť (review finding: falsifies_observable_behavior
// v reálnych behoch nikdy nepadol).
func TestBuildSystemPromptLivenessRecipePin(t *testing.T) {
	p := BuildSystemPrompt()
	recipeIdx := strings.Index(p, "Liveness recipe: before using an absence as counter-evidence")
	if recipeIdx < 0 {
		t.Fatalf("prompt neobsahuje liveness recept (ER-66/#250 D2)")
	}
	// Recept stojí ZA weak pravidlom; pôvodná pinovaná veta ostáva verbatim.
	weakIdx := strings.Index(p, "Log-absence without proof that the stream is live is WEAK")
	if weakIdx < 0 {
		t.Fatalf("prompt stratil pinovanú vetu weak pravidla")
	}
	if recipeIdx < weakIdx {
		t.Fatalf("liveness recept nie je za weak pravidlom (recipe=%d weak=%d)", recipeIdx, weakIdx)
	}
	// AK-5: rozhodujúca časť postupu — filter až po dôkaze živosti streamu.
	for _, want := range []string{
		"only then repeat the query with the filter",
		"and use the filtered absence as refuting evidence",
		"If the unfiltered query also returns no records, the absence is weak evidence only.",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("liveness recept neobsahuje %q VERBATIM", want)
		}
	}
	// AK-5: veľkosť promptu pod capom — recept nesmie prekročiť rozpočet.
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("liveness recept prekročil cap: prompt %d B > %d B", len(p), MaxSystemPromptBytes)
	}
	t.Logf("BuildSystemPrompt: %d B / cap %d B (rezerva %d B)", len(p), MaxSystemPromptBytes, MaxSystemPromptBytes-len(p))
}

// TestBuildSystemPromptDelegationPins — review finding #249 E4 (§E4.1): prompt
// nesie klauzulu o delegácii falsifikácie (≤2 paralelné search sub-agenti pri
// 2+ súťažných hypotézach) a štruktúrovaný rámec úlohy {hypothesis,
// refute_with, window}. Bez nej bola delegácia mŕtvy kód (0/12 investigácií,
// RC-E): lead nemal dôvod — ani slovník — call_agent vôbec použiť. Zároveň
// pinuje, že sub-agent prompt naďalej ZAKAZUJE call_agent (fork-bomb guard
// ostáva v prompte aj v kóde; D4 explicitne vylučuje reťazenie).
// review finding #251 AK-1: klauzula je imperatív (MUST), nie „MAY" — 2+ konkurenčné
// hypotézy s ≥1 nevyvrátenou → delegácia aspoň jednej, alebo explicitné
// zdôvodnenie vo findingu; staré „MAY" znenie je pinom zakázané.
func TestBuildSystemPromptDelegationPins(t *testing.T) {
	p := BuildSystemPrompt()
	refIdx := strings.Index(p, "REFUTATION PROTOCOL\n")
	evIdx := strings.Index(p, "EVIDENCE RULES\n")
	if refIdx < 0 || evIdx < 0 || refIdx >= evIdx {
		t.Fatalf("REFUTATION PROTOCOL sekcia chýba alebo je mimo poradia (ref=%d ev=%d)", refIdx, evIdx)
	}
	section := p[refIdx:evIdx]
	for _, want := range []string{
		// AK-1: podmienka delegácie je MUST (≤2 paralelné search sub-agenti, jedna hypotéza/agent).
		"Delegation: with 2+ competing hypotheses and at least one unrefuted, you MUST delegate the",
		// AK-1: jediná úniková cesta = explicitné zdôvodnenie vo findingu.
		"If you do not delegate, you MUST justify it in a finding",
		// presný tvar volania, ktorý lead pozná (inak volanie vymyslí zle).
		`call_agent(type="search"`,
		// štruktúrovaný rámec úlohy (§E4.3).
		"{hypothesis, refute_with, window}",
		// výsledok musí byť citovateľný (evidence_ids).
		"you cite the evidence_ids it returns",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("REFUTATION PROTOCOL neobsahuje %q VERBATIM:\n%s", want, section)
		}
	}
	// AK-1: staré slabé znenie („MAY") sa nesmie vrátiť — inak je delegácia
	// opäť voliteľná a 0/10 behov sa zopakuje.
	for _, old := range []string{
		"competing hypotheses you MAY spawn",
		"you MAY spawn up to 2 search sub-agents",
	} {
		if strings.Contains(p, old) {
			t.Fatalf("prompt stále obsahuje slabé znenie delegácie %q (AK-1 regresia)", old)
		}
	}
	// Bezpečnostné pravidlá ostávajú (klauzula ich nesmie vytlačiť).
	for _, safety := range []string{
		"Log-absence without proof that the stream is live is WEAK",
		"Prefer eliminating with closed-world evidence; a hypothesis you cannot refute stays active.",
	} {
		if !strings.Contains(section, safety) {
			t.Fatalf("REFUTATION PROTOCOL stratil bezpečnostné pravidlo %q", safety)
		}
	}
	if len(p) > MaxSystemPromptBytes {
		t.Fatalf("prompt %d bytov > %d (MaxSystemPromptBytes)", len(p), MaxSystemPromptBytes)
	}
	// Fork-bomb guard v SUB-AGENT prompte: sub-agent nikdy nesmie volať call_agent.
	sub := BuildSubAgentPrompt(SubAgentSearch, SubAgentToolWhitelist[SubAgentSearch], nil)
	if !strings.Contains(sub, "You MUST NEVER emit the call_agent tool") {
		t.Fatalf("sub-agent prompt stratil fork-bomb zákaz call_agent:\n%s", sub)
	}
}

// TestBuildSystemPromptCitationDisciplinePins — S-E (requirements
// trieda IV+VI reziduál): tri nové claimsSection odrážky prompt-disciplíny —
// ranges/kardinalita summary v quotes zakázané, one-claim-one-evidence bez
// zlučovania časových okien, evidence_id = doslovný pôvod quote. Pinované,
// aby disciplína nezmizla z promptu tichým regresom (pattern #186/#191 pinov
// v TestBuildSystemPrompt_Size).
func TestBuildSystemPromptCitationDisciplinePins(t *testing.T) {
	p := BuildSystemPrompt()
	for _, want := range []string{
		// S-E 1: v quotes žiadne ranges/kardinality — cituj konkrétny riadok.
		"Ranges and cardinality summaries are forbidden inside quoted_evidence",
		`"findings=2..4"`,
		// S-E 2: jeden claim = jedna evidence, bez zlučovania časových okien.
		"One claim draws on exactly one evidence",
		"never merge time windows from multiple query results into one citation",
		// S-E 3: evidence_id = doslovný pôvod quoted_evidence.
		"must name the evidence its quoted_evidence was verbatim",
		"not the id of another, last-cited evidence",
		// S-P1 (requirement review finding): inventory/set claims — per-row alebo
		// contiguous blok, zakázané comma-joined/«»/ellipsis summary.
		"Inventory/set claims (lists, label sets, inventories) MUST cite individual rows",
		"NEVER collapse a set into a comma-joined summary",
		`"… «gitaly», «harbor», …"`,
		// S-P2 (requirement review finding): chýbajúce few-shot formy explicitnej
		// negácie ("zero entries for…", "0 entries for X"); slovník B7 ostáva.
		`Good (empty envelope): "0 entries for selector app=gitaly"`,
		`"zero entries for pods matching the anchor IP"`,
		// S-P3 (requirement review finding): evidence_id copy WHOLE, žiadny
		// construct/pad/shorten/PLACEHOLDER.
		"Copy the evidence_id WHOLE",
		"never emit PLACEHOLDER tokens",
		`["01a15041-php-PLACEHOLDER"]`,
		// S-P4 (requirement review finding): kauzalita len v okne incidentu
		// po last_seen iba post-incident observation.
		"Causal claims MUST cite evidence inside the incident window",
		"NEVER as causal evidence",
		`bad: "cause X because logs at 18:47 (last_seen 18:37)"`,
		// S-P5 (requirement review finding): derived claims majú explicitný marker
		// + aspoň jeden source row; derived_from ostáva provenance pole.
		"Every claim carrying a derived number, aggregate, range, or state transition",
		`derived from evidence [id] lines N–M`,
		"derived_from declares the machine-checked provenance",
		// S-4 (requirement H3b): explicitná negácia POVINNÁ, nominálna fráza
		// sama nestačí + good/bad few-shot (dvojitý fail-safe k lexikónu).
		`A nominal phrase alone ("the absence of X") is NOT an explicit negation`,
		`Good: "No pod holds the anchor IP; the address is absent from every Loki entry for the selector."`,
		`bad: "The anchor IP situation is specific to the ingress namespace."`,
		// S-5 (requirement H4): numeric grounding — čísla musia byť v cited
		// evidence; odvodené čísla deklarujú provenance v derived_from.
		"Numeric grounding: every number in a claim text",
		"never invent a timestamp or count",
		"derived_from",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt neobsahuje %q (S-E #192/T-943)", want)
		}
	}
}

func TestTruncateLines(t *testing.T) {
	s := linesN(80)
	got := truncateLines(s, 50)
	lines := strings.Split(got, "\n")
	// 1 JSON príznak (S8) + 50 content lines + 1 legacy marker.
	if len(lines) != 52 {
		t.Fatalf("lines=%d, čakám 52 (príznak + 50 + marker)", len(lines))
	}
	if !strings.HasPrefix(lines[0], textutil.TruncationFlagLinePrefix) {
		t.Fatalf("prvý riadok musí byť JSON príznak orezania: %q", lines[0])
	}
	if want := textutil.TruncationFlagLine(true, 80, 50, textutil.LinesOmittedHint(80, 50)); lines[0] != want {
		t.Fatalf("príznak = %q, chcem %q", lines[0], want)
	}
	if !strings.Contains(got, "[truncated: 30 more lines]") {
		t.Fatalf("chýba truncation marker")
	}
	if strings.Contains(got, "line-050") {
		t.Fatalf("truncation prepustil line-050")
	}
	// kompletný render: príznak truncated=false (R2), telo byte-identické.
	wantShort := textutil.TruncationFlagLine(false, 2, 2, "") + "\na\nb"
	if g2 := truncateLines("a\nb", 50); g2 != wantShort {
		t.Fatalf("krátky reťazec: %q, chcem %q", g2, wantShort)
	}
	// maxLines <= 0 = žiadny strop → žiadny príznak (hranica TruncateLines).
	if g3 := truncateLines("a\nb", 0); g3 != "a\nb" {
		t.Fatalf("maxLines<=0 nemá pridávať príznak: %q", g3)
	}
}

func TestSortedUnique(t *testing.T) {
	got := sortedUnique([]string{"ev-2", "ev-1", "ev-2", "ev-3"})
	want := []string{"ev-1", "ev-2", "ev-3"}
	if len(got) != len(want) {
		t.Fatalf("len=%d, čakám %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
	if len(sortedUnique(nil)) != 0 {
		t.Fatalf("nil → neprázdne")
	}
}

// --- requirement S4 quorum kolízia (producent reportu vs verifikátor) ------------

// TestQuorumDegraded — QuorumDegraded true len keď producent == verifikátor
// (obe neprázdne); rôzne modely alebo prázdna strana → false (metadata hook,
// requirement out of scope).
func TestQuorumDegraded(t *testing.T) {
	cases := []struct {
		producer, verifier, note string
		want                     bool
	}{
		{"glm-5.3", "glm-5.3", "kolízia (verify fallback == lead primár)", true},
		{"glm-5.3", "mimo-2.6-flash", "rôzne modely", false},
		{"", "glm-5.3", "producent neznámy", false},
		{"glm-5.3", "", "verifikátor neznámy", false},
		{"", "", "obe neznáme", false},
	}
	for i, tc := range cases {
		l := &AgentLoop{producerModel: tc.producer, verifierModel: tc.verifier}
		if got := l.QuorumDegraded(); got != tc.want {
			t.Fatalf("case %d (%s): QuorumDegraded()=%v, čakám %v (producer=%q verifier=%q)",
				i, tc.note, got, tc.want, tc.producer, tc.verifier)
		}
	}
}

// TestAssembleFinalReport_QuorumDegraded — producent == verifikátor → report
// degraded=true (quorum:degraded hook, citation-gate-only; requirement out of scope).
func TestAssembleFinalReport_QuorumDegraded(t *testing.T) {
	loop := &AgentLoop{producerModel: "glm-5.3", verifierModel: "glm-5.3", log: nopLogger{}}
	guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
	guard.Begin(time.Now())
	rep := loop.assembleFinalReport(guard, &ModelResponse{FinalReport: &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
	}}, []string{"ev-1"}, "inv-1")
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (quorum kolízia producent==verifikátor)")
	}
}

// TestAssembleFinalReport_NoQuorumDegraded — rôzne modely → degraded neznačené
// (PROVEN report bez kolízie ostáva false). Fixtúra nesie citovaný claim, aby
// test ostal o KVÓRUM degrade a nie o #83 PROVEN⇒citácia downgrade (bez citácie
// by report skončil UNRESOLVED a test by meral inú vec). #146/L2: claim ID musí
// byť v known sete → ev-1 dodaný cez run accumulátor (inak by bol phantom a
// report by degradoval na UNRESOLVED z iného dôvodu).
func TestAssembleFinalReport_NoQuorumDegraded(t *testing.T) {
	loop := &AgentLoop{producerModel: "glm-5.3", verifierModel: "mimo-2.6-flash", log: nopLogger{}}
	guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
	guard.Begin(time.Now())
	rep := loop.assembleFinalReport(guard, &ModelResponse{FinalReport: &FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
		Claims:    []Claim{{Text: "citovaný fakt", EvidenceIDs: []string{"ev-1"}}},
	}}, []string{"ev-1"}, "inv-2")
	if rep.Degraded {
		t.Fatalf("report.Degraded=true, čakám false (rôzne modely, žiadna kolízia)")
	}
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("root_cause.status=%q, čakám %q (citovaný claim drží PROVEN)", rep.RootCause.Status, StatusProven)
	}
}

// TestAssembleFinalReport_ProvenWithoutCitationsDowngraded
// deterministické PROVEN⇒≥1 citácia. PROVEN bez jedinej citácie (root_cause ids
// aj claims prázdne) → UNRESOLVED + EliminationReason=proven_without_citations;
// citovaný claim ALEBO root_cause id PROVEN udrží; ELIMINATED_ALL nedotknuté.
func TestAssembleFinalReport_ProvenWithoutCitationsDowngraded(t *testing.T) {
	cases := []struct {
		name       string
		status     string
		cited      []string
		acc        []string
		claims     []Claim
		wantStatus string
		wantReason string
	}{
		{
			name:       "PROVEN bez citácií → UNRESOLVED + reason",
			status:     StatusProven,
			cited:      nil,
			claims:     nil,
			wantStatus: StatusUnresolved,
			wantReason: ReasonProvenWithoutCitations,
		},
		{
			name:       "PROVEN s prázdnym claims[] → UNRESOLVED + reason",
			status:     StatusProven,
			claims:     []Claim{{Text: "bez dôkazu", EvidenceIDs: []string{}}},
			wantStatus: StatusUnresolved,
			wantReason: ReasonProvenWithoutCitations,
		},
		{
			// #146/L2: claim ID musí byť v known sete — ev-1 dodaný cez run
			// accumulátor (inak phantom → claim demota → UNRESOLVED).
			name:       "PROVEN + citovaný claim → zostáva PROVEN",
			status:     StatusProven,
			acc:        []string{"ev-1"},
			claims:     []Claim{{Text: "citovaný fakt", EvidenceIDs: []string{"ev-1"}}},
			wantStatus: StatusProven,
			wantReason: "",
		},
		{
			name:       "PROVEN + root_cause.evidence_ids → zostáva PROVEN",
			status:     StatusProven,
			cited:      []string{"ev-7"},
			wantStatus: StatusProven,
			wantReason: "",
		},
		{
			// L3: gate-ordering — downgrade musí čítať POST-union ids. Model
			// necituje (root_cause ids ani claims prázdne), ale run accumulátor
			// nesie ev-1 → po #82 únii má report citáciu → PROVEN zostáva.
			// Padne, ak by #83 gate bežal PRED #82 úniou.
			name:       "PROVEN + iba accumulator citácia (gate po únii) → zostáva PROVEN",
			status:     StatusProven,
			acc:        []string{"ev-1"},
			wantStatus: StatusProven,
			wantReason: "",
		},
		{
			name:       "ELIMINATED_ALL bez citácií → nedotknuté",
			status:     StatusEliminatedAll,
			wantStatus: StatusEliminatedAll,
			wantReason: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := &AgentLoop{log: nopLogger{}}
			guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
			guard.Begin(time.Now())
			rep := loop.assembleFinalReport(guard, &ModelResponse{FinalReport: &FinalReport{
				RootCause: RootCause{Status: tc.status, Statement: "r", Confidence: 0.9, EvidenceIDs: tc.cited},
				Claims:    tc.claims,
			}}, tc.acc, "inv-3")
			if rep.RootCause.Status != tc.wantStatus {
				t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, tc.wantStatus)
			}
			if rep.RootCause.EliminationReason != tc.wantReason {
				t.Fatalf("elimination_reason=%q, čakám %q", rep.RootCause.EliminationReason, tc.wantReason)
			}
		})
	}
}

// TestAssembleFinalReport_PhantomClaimIDs (L2+L4): claim-ID
// kontrakt — evidence_id mimo behu známych ID (known set = #82 únia) je
// phantom; strip z claimu; claim s IBA phantómami → hypothesis +
// elimination_reason=phantom_evidence_ids + WARN phantom_claims_downgraded;
// claim s ≥1 validným ID si zvyšok ponechá (phantóm stripped).
//
// Pozn. (L3 honesty): root_cause.evidence_ids NEMOŽU byť
// phantom-detekované in-loop — sú ZDROJOM known setu (#82 únia), takže sú ⊆
// known per konštrukcii. Residual: PROVEN s IBA phantom root_cause citáciami
// a claims==[] prežije in-loop (hasAnyCitation ich vidí ako citácie);
// downstream ho rieši ApplyDowngrade cez claims. Pre-existing
// follow-up — zámerne ŽIADNA nová logika tu.
func TestAssembleFinalReport_PhantomClaimIDs(t *testing.T) {
	cases := []struct {
		name           string
		acc            []string
		cited          []string
		claims         []Claim
		wantStatus     string
		wantReason     string
		wantClaimCount int
		wantClaimIDs   []string
		wantHypoCount  int
		// wantRejectedCount — review finding #209 D3: phantómový claim sa demuje do
		// rejected_claims[] (NIE do hypotheses[]).
		wantRejectedCount int
		wantPhantomWarn   bool
		wantNoCiteWarn    bool
		// wantVerdictReason — podmnožiny, ktoré MUSÍ FinalReport.VerdictReason
		// obsahovať; prázdne → VerdictReason musí byť prázdny.
		wantVerdictReason []string
	}{
		{
			name:              "phantom-only claim → demoted to rejected claim + WARN (a PROVEN bez validnej citácie → UNRESOLVED cez #83/L4)",
			claims:            []Claim{{Text: "vymyslený fakt", EvidenceIDs: []string{"E1"}}},
			wantStatus:        StatusUnresolved,
			wantReason:        ReasonProvenWithoutCitations,
			wantClaimCount:    0,
			wantRejectedCount: 1,
			wantPhantomWarn:   true,
			wantNoCiteWarn:    true,
			// obe downgrade cesty akumulujú segmenty joinom "; ".
			wantVerdictReason: []string{"phantom claims downgraded (claim_index=0, unknown_ids=[E1])", "no evidence citations", "; "},
		},
		{
			name:           "mixed valid+phantom claim → phantoms stripped, claim kept",
			cited:          []string{"ev-1"},
			claims:         []Claim{{Text: "čiastočne podložený", EvidenceIDs: []string{"ev-1", "E2"}}},
			wantStatus:     StatusProven,
			wantClaimCount: 1,
			wantClaimIDs:   []string{"ev-1"},
			wantHypoCount:  0,
		},
		{
			name:              "proven_no_citations_after_claims_demoted",
			cited:             nil,
			acc:               nil,
			claims:            []Claim{{Text: "E-čka", EvidenceIDs: []string{"E1", "E2"}}},
			wantStatus:        StatusUnresolved,
			wantReason:        ReasonProvenWithoutCitations,
			wantClaimCount:    0,
			wantRejectedCount: 1,
			// phantom warn + no-citation warn obe zafírujú v jednom reporte.
			wantPhantomWarn:   true,
			wantNoCiteWarn:    true,
			wantVerdictReason: []string{"phantom claims downgraded (claim_index=0, unknown_ids=[E1, E2])", "no evidence citations", "; "},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureLogger{}
			loop := &AgentLoop{log: cap}
			guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
			guard.Begin(time.Now())
			rep := loop.assembleFinalReport(guard, &ModelResponse{FinalReport: &FinalReport{
				RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9, EvidenceIDs: tc.cited},
				Claims:    tc.claims,
			}}, tc.acc, "inv-phantom")
			if rep.RootCause.Status != tc.wantStatus {
				t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, tc.wantStatus)
			}
			if rep.RootCause.EliminationReason != tc.wantReason {
				t.Fatalf("elimination_reason=%q, čakám %q", rep.RootCause.EliminationReason, tc.wantReason)
			}
			if len(rep.Claims) != tc.wantClaimCount {
				t.Fatalf("claims=%d, čakám %d (%+v)", len(rep.Claims), tc.wantClaimCount, rep.Claims)
			}
			if len(tc.wantClaimIDs) > 0 {
				got := rep.Claims[0].EvidenceIDs
				if len(got) != len(tc.wantClaimIDs) {
					t.Fatalf("claim evidence_ids=%v, čakám %v", got, tc.wantClaimIDs)
				}
				for i := range tc.wantClaimIDs {
					if got[i] != tc.wantClaimIDs[i] {
						t.Fatalf("claim evidence_ids=%v, čakám %v", got, tc.wantClaimIDs)
					}
				}
			}
			if len(rep.Hypotheses) != tc.wantHypoCount {
				t.Fatalf("hypotheses=%d, čakám %d (%+v)", len(rep.Hypotheses), tc.wantHypoCount, rep.Hypotheses)
			}
			// review finding #209 D3: phantómový claim → rejected_claims[], NIE hypotheses[].
			if len(rep.RejectedClaims) != tc.wantRejectedCount {
				t.Fatalf("rejected_claims=%d, čakám %d (%+v)", len(rep.RejectedClaims), tc.wantRejectedCount, rep.RejectedClaims)
			}
			if tc.wantRejectedCount > 0 {
				h := rep.RejectedClaims[0]
				if h.EliminationReason != ReasonPhantomEvidenceIDs {
					t.Fatalf("rejected claim elimination_reason=%q, čakám %q", h.EliminationReason, ReasonPhantomEvidenceIDs)
				}
				if h.Status != StatusRejectedClaim {
					t.Fatalf("rejected claim status=%q, čakám %q", h.Status, StatusRejectedClaim)
				}
			}
			gotWarn := cap.findWarn("phantom_claims_downgraded") != nil
			if gotWarn != tc.wantPhantomWarn {
				t.Fatalf("WARN phantom_claims_downgraded=%v, čakám %v", gotWarn, tc.wantPhantomWarn)
			}
			gotNoCite := cap.findWarn("proven_downgraded_no_citations") != nil
			if gotNoCite != tc.wantNoCiteWarn {
				t.Fatalf("WARN proven_downgraded_no_citations=%v, čakám %v", gotNoCite, tc.wantNoCiteWarn)
			}
			// VerdictReason je surface toho istého dôvodu do reportu.
			if len(tc.wantVerdictReason) == 0 {
				if rep.VerdictReason != "" {
					t.Fatalf("VerdictReason=%q, čakám prázdny (žiadny downgrade site)", rep.VerdictReason)
				}
			} else {
				for _, want := range tc.wantVerdictReason {
					if !strings.Contains(rep.VerdictReason, want) {
						t.Fatalf("VerdictReason=%q neobsahuje %q", rep.VerdictReason, want)
					}
				}
			}
		})
	}
}

// TestAssembleFinalReport_ModelCitedSurviveRefetchOnly: modelom
// citované root_cause.evidence_ids prežijú assembly — assembly ich ZJEDNOTÍ s
// run accumulátorom (predtým overwrite accumulátorom zničil citácie v
// refetch-only behoch, kde do accumulátora nikto nezapisuje).
func TestAssembleFinalReport_ModelCitedSurviveRefetchOnly(t *testing.T) {
	cases := []struct {
		name  string
		cited []string
		acc   []string
		want  []string
	}{
		{"refetch-only: model cituje, accumulator prázdny", []string{"ev-9"}, []string{}, []string{"ev-9"}},
		{"union + dedup + sort", []string{"ev-1", "ev-2"}, []string{"ev-2", "ev-3"}, []string{"ev-1", "ev-2", "ev-3"}},
		{"union nesortovaný accumulator → výsledok sorted (L2)", []string{"ev-2"}, []string{"ev-3", "ev-2"}, []string{"ev-2", "ev-3"}},
		{"model necituje, accumulator nesie", []string{}, []string{"ev-4"}, []string{"ev-4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := &AgentLoop{log: nopLogger{}}
			guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
			guard.Begin(time.Now())
			rep := loop.assembleFinalReport(guard, &ModelResponse{FinalReport: &FinalReport{
				RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9, EvidenceIDs: tc.cited},
			}}, tc.acc, "inv-4")
			got := rep.RootCause.EvidenceIDs
			if len(got) != len(tc.want) {
				t.Fatalf("evidence_ids=%v, čakám %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("evidence_ids=%v, čakám %v", got, tc.want)
				}
			}
		})
	}
}

// TestAgentLoop_RefetchOnlyEvidenceSurvival: e2e — agent číta
// evidenciu IBA cez refetch_evidence (žiadny ToolRunner beh, do accumulátora
// predtým nič nezapisovalo) a cituje jej id v root_cause; po assembly report
// musí citované evidence_id obsahovať (CI #1967: refetch-only beh → prázdne
// evidence_ids → verifier rejected → UNRESOLVED).
func TestAgentLoop_RefetchOnlyEvidenceSurvival(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"ev-1"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"r","confidence":0.9,"evidence_ids":["ev-1"]}}}`, 5, 5),
	}}
	// Refetch obchádza ToolRunner → stačí fakeFetcher + fakeSink.
	fetch := &fakeFetcher{raw: []byte("stored evidence head")}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, EvidenceFetcher: fetch, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("refetch-only: Err=%v, čakal nil", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if fetch.calls != 1 {
		t.Fatalf("fetcher calls=%d, čakám 1 (refetch-only beh)", fetch.calls)
	}
	got := sink.reports[0].RootCause.EvidenceIDs
	if len(got) != 1 || got[0] != "ev-1" {
		t.Fatalf("root_cause.evidence_ids=%v, čakám [ev-1] po assembly", got)
	}
}

// TestAgentLoop_RefetchOnlyAccumulatorAloneCarriesEvidence (L1)
// pin doRefetch accumulator append v izolácii — model v final_report NECITUJE
// žiadne evidence_id (root_cause.evidence_ids prázdne, žiadne claims) a jediný
// zdroj citácie je doRefetch append do run accumulátora po úspešnom fetchi.
// Po assembly musí root_cause.evidence_ids obsahovať [ev-1]. Test padne, ak sa
// append v doRefetch odstráni (únia v assembleFinalReport sama nestačí).
func TestAgentLoop_RefetchOnlyAccumulatorAloneCarriesEvidence(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"ev-1"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"UNRESOLVED","statement":"r","confidence":0.4}}}`, 5, 5),
	}}
	fetch := &fakeFetcher{raw: []byte("stored evidence head")}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, EvidenceFetcher: fetch, ReportSink: sink})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("refetch-only (model necituje): Err=%v, čakal nil", out.Err)
	}
	if fetch.calls != 1 {
		t.Fatalf("fetcher calls=%d, čakám 1 (refetch-only beh)", fetch.calls)
	}
	got := sink.reports[0].RootCause.EvidenceIDs
	if len(got) != 1 || got[0] != "ev-1" {
		t.Fatalf("root_cause.evidence_ids=%v, čakám [ev-1] z run accumulátora (doRefetch append)", got)
	}
}

// TestRunOutcomeUsageStamp (#154/RC-D): Run je jediny stamping choke point —
// outcome nesie models + usage na VSETKY return cestach (12 internalnych
// konstrukcnych miest ExecutionOutcome o tom nevedia).
//   - a) bezny beh s ModelChains: AgentModel = skutocny clen lead retaze,
//     VerifierModel = model kvoroveho verifikatora (verifikator bezal),
//     TokenCost/BudgetUsed.Tokens = guard totals (lead 100 + verifier 80).
//   - b) budget-wall path (token exhaust): Err nastavena A ZAROVEN spotreba
//     stampnuta (manager perzistuje ciastocnu spotrebu na stalled riadku).
//   - c) nil/unconfigured chains + nulove tokeny: models "" (ziadny usedModel),
//     usage nulova — zadne farse pozitivne modely.
func TestRunOutcomeUsageStamp(t *testing.T) {
	t.Run("models+usage", func(t *testing.T) {
		llm := &fakeLLM{responses: []LLMResponse{
			provenFinalReportResp(), // lead 50+50 tok (glm-5.3 = clen lead retaze)
			verifierApproved(),      // verifier 40+40 tok (mimo-2.6-flash)
		}}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{
			LLMClient:       llm,
			EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
			ReportSink:      sink,
			ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
		})

		out := loop.Run(context.Background(), baseInput())
		if out.Err != nil {
			t.Fatalf("Err=%v, cakam nil", out.Err)
		}
		if out.AgentModel != "glm-5.3" {
			t.Fatalf("AgentModel=%q, cakam glm-5.3 (lead retaz)", out.AgentModel)
		}
		if out.VerifierModel != "mimo-2.6-flash" {
			t.Fatalf("VerifierModel=%q, cakam mimo-2.6-flash (kvorum bezalo)", out.VerifierModel)
		}
		if want := int64(50 + 50 + 40 + 40); out.TokenCost != want {
			t.Fatalf("TokenCost=%d, cakam %d (guard totals lead+verifier)", out.TokenCost, want)
		}
		if int64(out.BudgetUsed.Tokens) != out.TokenCost {
			t.Fatalf("BudgetUsed.Tokens=%d != TokenCost=%d (zsuladu s guardom)", out.BudgetUsed.Tokens, out.TokenCost)
		}
		// prave verifier accountuje jeden call (final_report/plan nie — pozri
		// TestAgentLoop_HappyPath: 2 tool_calls → ToolCalls=2).
		if out.BudgetUsed.ToolCalls != 1 {
			t.Fatalf("BudgetUsed.ToolCalls=%d, cakam 1 (verifier AccountCall)", out.BudgetUsed.ToolCalls)
		}
	})

	t.Run("budget-exhaust-err-plus-usage", func(t *testing.T) {
		// S-6a: normálna hranica = TokenTotal−rezerva. TokenTotal=20
		// → rezerva 2, hranica 18: turn 1 (plan, 10 tok) prejde, turn 2 (10 tok,
		// spolu 20 > 18) AccountTokens odmietne → ErrBudgetTokens. guard pool sa
		// pri zamietnuti NEmeni → stampnuta spotreba = 10 (ciastocna, po prvom turne).
		limits := investigate.DefaultBudgetLimits()
		limits.TokenTotal = 20
		llm := &fakeLLM{responses: []LLMResponse{
			resp(`{"action":"plan"}`, 5, 5),
			resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"x"}}}`, 5, 5),
		}}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{
			LLMClient:      llm,
			ReportSink:     sink,
			ModelChains:    map[modelconfig.Role]modelconfig.Chain{modelconfig.RoleLead: {"glm-5.3"}},
			LimitsOverride: limits,
		})

		out := loop.Run(context.Background(), baseInput())
		if !errors.Is(out.Err, investigate.ErrBudgetTokens) {
			t.Fatalf("Err=%v, cakam ErrBudgetTokens", out.Err)
		}
		// KLUCIOVE (#154): Err nastavena A ZAROVEN usage stampnuta.
		if out.TokenCost != 10 || out.BudgetUsed.Tokens != 10 {
			t.Fatalf("TokenCost=%d BudgetUsed.Tokens=%d, cakam 10/10 (ciastocna spotreba pre stalling row)", out.TokenCost, out.BudgetUsed.Tokens)
		}
		if out.AgentModel != "glm-5.3" {
			t.Fatalf("AgentModel=%q, cakam glm-5.3 (producent z turnu 1)", out.AgentModel)
		}
	})

	t.Run("no-chains-zero-usage", func(t *testing.T) {
		// Ziadne ModelChains (fakeLLM jednorazovy Complete) + nulove tokeny:
		// ziadny identifikovatelny model, ziadna spotreba — vsetko zero.
		llm := &fakeLLM{responses: []LLMResponse{
			resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 0, 0),
		}}
		sink := &fakeSink{}
		loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink})

		out := loop.Run(context.Background(), baseInput())
		if out.Err != nil {
			t.Fatalf("Err=%v, cakam nil", out.Err)
		}
		if out.AgentModel != "" || out.VerifierModel != "" {
			t.Fatalf("models=%q/%q, cakam prazdne (bez retazcov ziadny usedModel)", out.AgentModel, out.VerifierModel)
		}
		if out.TokenCost != 0 || out.BudgetUsed != (investigate.BudgetUsed{}) {
			t.Fatalf("usage=%d/%+v, cakam nula", out.TokenCost, out.BudgetUsed)
		}
	})
}

// TestToolCallBudgetReasonText — review finding c4 (S1192 dedup proof)
// toolCallBudgetReason musí produkovať BAJTOVO identický text ako pôvodné
// literály na oboch miestach (handleToolCall rejection aj sharedBudgetReason);
// formát je súčasť report.verdict_reason, nesmie sa zmeniť.
func TestToolCallBudgetReasonText(t *testing.T) {
	got := toolCallBudgetReason(3, 20)
	want := "tool-call budget exhausted (3/20 calls)"
	if got != want {
		t.Fatalf("toolCallBudgetReason=%q, čakám %q (S1192 dedup nesmie zmeniť text)", got, want)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
