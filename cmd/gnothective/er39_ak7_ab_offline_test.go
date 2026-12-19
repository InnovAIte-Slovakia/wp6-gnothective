// review finding S4 — AK-7 A/B harness, OFFLINE half (no build tag).
//
// Tento súbor nesie ČISTÚ logiku harnessu (per-investigation záznam, agregácia,
// podiel llm_unavailable, tool-call parita, verdikt) + fake-LLM httptest testy.
// Beží v default `go test ./cmd/gnothective/`, takže verifier má runtime dôkaz
// BEZ GNOT_LITELLM_KEY. Živý beh je v er39_ak7_ab_test.go (build tag ak1repro,
// env-gated) a používa tie isté funkcie — žiadna duplicitná matematika.
//
// Prečo je logika v _test.go a nie v produkčnom súbore: harness je manuálny
// dôkazný nástroj, nie runtime feature; nič z tohto sa nesmie dostať do
// produkčného binára. Produkčná zmena pre A/B je výlučne test knob
// agentloop.WithEStopPromotionDisabled (default = promotion aktívna).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

const (
	// ak7MaxLLMUnavailableSharePct — AK-7 kritérium pre rameno fix: podiel
	// llm_unavailable investigácií MUSÍ byť PRÍSNE menší než 5 %.
	ak7MaxLLMUnavailableSharePct = 5.0

	// ak7MaxToolCallDeltaPct — AK-7 parita: relatívna odchýlka priemerného
	// počtu tool callov medzi ramenami nesmie prekročiť 10 %.
	ak7MaxToolCallDeltaPct = 10.0

	// ak7OfflineTurnCap/ak7OfflineTokenBudget/ak7OfflineTimeout — offline testy
	// bežia proti fake serveru: malý turn cap drží test rýchly, token budget
	// zabraňuje nekonečnému loopu pri regresii.
	ak7OfflineTurnCap     = 4
	ak7OfflineTokenBudget = 50000
	ak7OfflineTimeout     = 60 * time.Second
)

// ak7ToolCallReasoning — fixture tvaru, ktorý parsuje EXISTUJÚCI parser
// (rovnaký kontrakt ako agentloop testy D4-fix): validný tool_call, ktorý
// promotion povýši z reasoning_content do Content.
const ak7ToolCallReasoning = `{"action":"tool_call","tool":"loki_query","args":{"query":"up"}}`

// ak7FinalReportJSON — validný final_report pre druhý turn offline scenára.
// Bez ReportGate/ReportSink (nil-seam) ho loop prijme ako úspech.
const ak7FinalReportJSON = `{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"database connection pool exhausted during the incident window","confidence":0.9},"claims":[{"text":"database connection pool exhausted","evidence_ids":["11111111-1111-4111-8111-111111111111"],"quoted_evidence":["database connection pool exhausted"]}]}}`

// ak7InvestigationRecord — jeden JSONL riadok = jedna investigácia ramena.
// Field set je záväzný pre (AK-7 evidence): identita ramena/behu
// výsledok (ok alebo classify-ovaný stall_reason), spotreba a empty-output
// udalosti po triedach + počet povýšení.
type ak7InvestigationRecord struct {
	Arm             string `json:"arm"`
	Index           int    `json:"index"`
	InvestigationID string `json:"investigation_id"`
	OK              bool   `json:"ok"`
	StallReason     string `json:"stall_reason"`
	ToolCalls       int    `json:"tool_calls"`
	Tokens          int    `json:"tokens"`
	EmptyStop       int    `json:"empty_stop"`
	EmptyLength     int    `json:"empty_length"`
	EmptyTransport  int    `json:"empty_transport"`
	Promotions      int    `json:"promotions"`
	DurationMS      int64  `json:"duration_ms"`
	Error           string `json:"error,omitempty"`
}

// ak7ArmSummary — agregát jedného ramena. Share = llm_unavailable/N × 100;
// priemer/medián tool callov je podklad pre paritu.
type ak7ArmSummary struct {
	Arm                    string  `json:"arm"`
	N                      int     `json:"n"`
	OK                     int     `json:"ok"`
	LLMUnavailable         int     `json:"llm_unavailable"`
	StalledOther           int     `json:"stalled_other"`
	LLMUnavailableSharePct float64 `json:"llm_unavailable_share_pct"`
	MeanToolCalls          float64 `json:"mean_tool_calls"`
	MedianToolCalls        float64 `json:"median_tool_calls"`
	MeanTokens             float64 `json:"mean_tokens"`
	EmptyStop              int     `json:"empty_stop"`
	EmptyLength            int     `json:"empty_length"`
	EmptyTransport         int     `json:"empty_transport"`
	Promotions             int     `json:"promotions"`
}

// ak7Comparison — porovnanie ramien + vytýčené AK-7 kritériá. Verdict je
// jednoznačný PASS/FAIL riadok pre.
type ak7Comparison struct {
	FixLLMUnavailableSharePct      float64 `json:"fix_llm_unavailable_share_pct"`
	BaselineLLMUnavailableSharePct float64 `json:"baseline_llm_unavailable_share_pct"`
	ShareDeltaPP                   float64 `json:"share_delta_pp"`
	ToolCallParityDeltaPct         float64 `json:"tool_call_parity_delta_pct"`
	SharePass                      bool    `json:"share_pass"`
	ToolCallParityOK               bool    `json:"tool_call_parity_ok"`
	Pass                           bool    `json:"pass"`
	Verdict                        string  `json:"verdict"`
}

// ak7ClassCounts — snapshot počítadla empty-output tried.
type ak7ClassCounts struct {
	Stop      int
	Length    int
	Transport int
}

// ak7CountingEmptyRecorder — counting fake metrického seamu
// agentloop.LLMEmptyOutputRecorder (review finding AK-3): počíta empty-output
// eventy podľa triedy pre JEDEN beh. Mutex kvôli paralelným sub-agentom.
type ak7CountingEmptyRecorder struct {
	mu      sync.Mutex
	byClass map[string]int
}

// RecordLLMEmptyOutput implementuje agentloop.LLMEmptyOutputRecorder.
func (r *ak7CountingEmptyRecorder) RecordLLMEmptyOutput(_ context.Context, _, _, class string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byClass == nil {
		r.byClass = make(map[string]int, 3)
	}
	r.byClass[class]++
}

// snapshot — kópia počítadiel tried (bez mutexu po návrate).
func (r *ak7CountingEmptyRecorder) snapshot() ak7ClassCounts {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ak7ClassCounts{
		Stop:      r.byClass[agentloop.EmptyOutputClassStop],
		Length:    r.byClass[agentloop.EmptyOutputClassLength],
		Transport: r.byClass[agentloop.EmptyOutputClassTransport],
	}
}

// ak7CountingLogger — counting fake investigate.Logger: jediné dve WARN rodiny,
// ktoré AK-7 potrebuje, sú llm_empty_output_promoted (počet povýšení) a
// llm_fallback_exhausted (diagnostika vyčerpania reťaze). Ostatné správy
// zahadzuje — harness nesmie zaplaviť job log.
type ak7CountingLogger struct {
	mu        sync.Mutex
	promoted  int
	exhausted int
}

// Info implementuje investigate.Logger (no-op).
func (*ak7CountingLogger) Info(string, map[string]any) {}

// Warn implementuje investigate.Logger (počíta dve relevantné rodiny).
func (l *ak7CountingLogger) Warn(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch msg {
	case "llm_empty_output_promoted":
		l.promoted++
	case "llm_fallback_exhausted":
		l.exhausted++
	}
}

// Error implementuje investigate.Logger (no-op).
func (*ak7CountingLogger) Error(string, map[string]any) {}

// snapshot — (promoted, exhausted).
func (l *ak7CountingLogger) snapshot() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.promoted, l.exhausted
}

// ak7FakeToolRunner — deterministický ToolRunner pre OBE ramená: rovnaký
// výsledok pre rovnaký nástroj, žiadne externé datasourcy. Tool-call parita sa
// tak meria na slučke, nie na flaku Loki/Prom.
type ak7FakeToolRunner struct{}

// Run implementuje agentloop.ToolRunner.
func (ak7FakeToolRunner) Run(_ context.Context, tool string, _ map[string]any) (string, error) {
	return fmt.Sprintf(`{"status":"ok","tool":%q,"rows":[{"level":"ERROR","message":"synthetic AK-7 evidence: connection pool exhausted","signal_value":97}]}`, tool), nil
}

// ak7FakeServerMode — skript fake LLM servera.
type ak7FakeServerMode int

const (
	// ak7FakePromoteThenFinal — prvý request = E-stop s tool_callom v
	// reasoning_content; ďalšie requesty = validný final_report. Fix rameno
	// (promotion ON) prejde na prvý pokus; baseline (promotion OFF) walkne.
	ak7FakePromoteThenFinal ak7FakeServerMode = iota
	// ak7FakeAlwaysEmptyStop — KAŽDÝ request je E-stop; baseline tak vyčerpá
	// CELÚ reťaz → ErrLLMUnavailable (presne meraný jav).
	ak7FakeAlwaysEmptyStop
)

// ak7NewFakeEStopServer — fake LiteLLM completions endpoint pre offline A/B.
// Formát odpovede je identický s produkčným wire kontraktom (choices[0].
// message.content + reasoning_content, usage.completion_tokens_details).
func ak7NewFakeEStopServer(mode ak7FakeServerMode) *httptest.Server {
	var mu sync.Mutex
	calls := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()

		if mode == ak7FakeAlwaysEmptyStop || n == 1 {
			_, _ = io.WriteString(w, ak7WireEmptyStop())
			return
		}
		_, _ = io.WriteString(w, ak7WireFinalReport())
	}))
}

// ak7WireEmptyStop — E-stop wire odpoveď s tool_callom v reasoning_content.
func ak7WireEmptyStop() string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":40,"completion_tokens_details":{"reasoning_tokens":30}}}`,
		ak7ToolCallReasoning)
}

// ak7WireFinalReport — úspešná wire odpoveď s final_report obsahom.
func ak7WireFinalReport() string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":200,"completion_tokens":80,"completion_tokens_details":{"reasoning_tokens":10}}}`,
		ak7FinalReportJSON)
}

// ak7OfflineChains — reťaze pre offline scenár: LEN lead (žiadny verifier →
// žiadne ďalšie LLM volania, ktoré by znepriehľadnili meranie). Živý harness
// používa všetky produkčné roly.
func ak7OfflineChains() map[modelconfig.Role]modelconfig.Chain {
	return map[modelconfig.Role]modelconfig.Chain{
		modelconfig.RoleLead: modelconfig.DefaultChain(modelconfig.RoleLead),
	}
}

// ak7RunOfflineInvestigation — spustí REÁLNY agentloop (produkčná slučka) proti
// fake LLM serveru; jediné fake komponenty sú HTTP model a ToolRunner.
// promotionDisabled=true = baseline rameno (pre-fix správanie).
func ak7RunOfflineInvestigation(t *testing.T, serverURL string, promotionDisabled bool) ak7InvestigationRecord {
	t.Helper()

	rec := &ak7CountingEmptyRecorder{}
	log := &ak7CountingLogger{}
	opts := []agentloop.LLMClientOption{agentloop.WithLogger(log)}
	if promotionDisabled {
		opts = append(opts, agentloop.WithEStopPromotionDisabled())
	}

	lead := modelconfig.DefaultChain(modelconfig.RoleLead).Primary()
	client := agentloop.NewLiteLLMClient(serverURL, lead, "ak7-offline-key", opts...)
	loop := agentloop.NewAgentLoop(agentloop.Config{
		LLMClient:              client,
		ToolRunner:             ak7FakeToolRunner{},
		ModelChains:            ak7OfflineChains(),
		TurnCap:                ak7OfflineTurnCap,
		TokenBudget:            ak7OfflineTokenBudget,
		LLMEmptyOutputRecorder: rec,
		Logger:                 log,
	})

	ctx, cancel := context.WithTimeout(context.Background(), ak7OfflineTimeout)
	defer cancel()

	started := time.Now()
	out := loop.Run(ctx, investigate.ExecutionInput{
		InvestigationID: "er39-ak7-offline",
		ClusterID:       "er39-ak7-offline",
		Attempt:         1,
	})
	record := ak7RecordFromOutcome("offline", 1, "er39-ak7-offline", out, rec, log)
	record.DurationMS = time.Since(started).Milliseconds()
	return record
}

// ak7RecordFromOutcome — prevedie ExecutionOutcome na JSONL záznam. StallReason
// ide cez PRODUKČNÝ DefaultStallClassifier (rovnaká klasifikácia ako manager),
// takže llm_unavailable share je meraný presne tam, kde ho vidí produkcia.
func ak7RecordFromOutcome(arm string, index int, investigationID string, out investigate.ExecutionOutcome, rec *ak7CountingEmptyRecorder, log *ak7CountingLogger) ak7InvestigationRecord {
	reason := ""
	if out.Err != nil {
		if sr, recognized := (investigate.DefaultStallClassifier{}).Classify(out.Err); recognized {
			reason = string(sr)
		} else {
			reason = "unclassified"
		}
	}
	classes := rec.snapshot()
	promoted, _ := log.snapshot()

	return ak7InvestigationRecord{
		Arm:             arm,
		Index:           index,
		InvestigationID: investigationID,
		OK:              out.Err == nil,
		StallReason:     reason,
		ToolCalls:       out.BudgetUsed.ToolCalls,
		Tokens:          out.BudgetUsed.Tokens,
		EmptyStop:       classes.Stop,
		EmptyLength:     classes.Length,
		EmptyTransport:  classes.Transport,
		Promotions:      promoted,
		Error:           ak7BoundedError(out.Err),
	}
}

// ak7BoundedError — najviac 200 znakov error textu do JSONL (job log aj issue
// ostávajú čitateľné; kľúč sa v error texte nikdy nevyskytuje — Authorization
// hlavička sa neloguje).
func ak7BoundedError(err error) string {
	if err == nil {
		return ""
	}
	const cap = 200
	msg := err.Error()
	if len(msg) > cap {
		return msg[:cap] + "…"
	}
	return msg
}

// ak7SummarizeArm — agregácia jedného ramena. Čistá funkcia (bez I/O).
func ak7SummarizeArm(arm string, records []ak7InvestigationRecord) ak7ArmSummary {
	sum := ak7ArmSummary{Arm: arm, N: len(records)}
	if len(records) == 0 {
		return sum
	}

	var toolCalls []int
	var tokenSum int
	for _, r := range records {
		toolCalls = append(toolCalls, r.ToolCalls)
		tokenSum += r.Tokens
		switch {
		case r.OK:
			sum.OK++
		case r.StallReason == string(investigate.StallReasonLLMUnavailable):
			sum.LLMUnavailable++
		default:
			sum.StalledOther++
		}
		sum.EmptyStop += r.EmptyStop
		sum.EmptyLength += r.EmptyLength
		sum.EmptyTransport += r.EmptyTransport
		sum.Promotions += r.Promotions
	}
	sum.LLMUnavailableSharePct = ak7SharePct(sum.LLMUnavailable, sum.N)
	sum.MeanToolCalls = ak7Mean(toolCalls)
	sum.MedianToolCalls = ak7Median(toolCalls)
	sum.MeanTokens = float64(tokenSum) / float64(len(records))
	return sum
}

// ak7SharePct — percentuálny podiel (N=0 → 0; harness nikdy nemá prázdne rameno
// bez explicitného zlyhania, ale čistá funkcia nesmie deliť nulou).
func ak7SharePct(count, n int) float64 {
	if n <= 0 {
		return 0
	}
	return float64(count) / float64(n) * 100
}

// ak7Mean — aritmetický priemer (prázdny vstup → 0).
func ak7Mean(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum int
	for _, v := range values {
		sum += v
	}
	return float64(sum) / float64(len(values))
}

// ak7Median — medián (prázdny vstup → 0; párny počet = priemer dvoch stredov).
func ak7Median(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]int, len(values))
	copy(sorted, values)
	sort.Ints(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return float64(sorted[mid])
	}
	return float64(sorted[mid-1]+sorted[mid]) / 2
}

// ak7CompareArms — kritériá AK-7:
//  1. fix rameno: podiel llm_unavailable < 5 %,
//  2. tool-call parita: |Δ priemerov| / fix priemer ≤ 10 %.
//
// Baseline share sa REPORTUJE (očakávaný ~15 %), ale nie je pass kritérium —
// baseline je referenčný pre-fix stav.
func ak7CompareArms(fix, baseline ak7ArmSummary) ak7Comparison {
	cmp := ak7Comparison{
		FixLLMUnavailableSharePct:      fix.LLMUnavailableSharePct,
		BaselineLLMUnavailableSharePct: baseline.LLMUnavailableSharePct,
		ShareDeltaPP:                   baseline.LLMUnavailableSharePct - fix.LLMUnavailableSharePct,
	}
	cmp.SharePass = fix.N > 0 && fix.LLMUnavailableSharePct < ak7MaxLLMUnavailableSharePct

	if fix.MeanToolCalls == 0 {
		if baseline.MeanToolCalls == 0 {
			cmp.ToolCallParityDeltaPct = 0
			cmp.ToolCallParityOK = true
		} else {
			cmp.ToolCallParityDeltaPct = 100
			cmp.ToolCallParityOK = false
		}
	} else {
		cmp.ToolCallParityDeltaPct = math.Abs(baseline.MeanToolCalls-fix.MeanToolCalls) / fix.MeanToolCalls * 100
		cmp.ToolCallParityOK = cmp.ToolCallParityDeltaPct <= ak7MaxToolCallDeltaPct
	}
	cmp.Pass = cmp.SharePass && cmp.ToolCallParityOK
	cmp.Verdict = ak7Verdict(cmp, fix, baseline)
	return cmp
}

// ak7Verdict — jednoznačný AK-7 verdikt riadok (PASS/FAIL + namerané hodnoty
// + ktoré kritérium zlyhalo). Formát je stabilný pre copy-paste do.
func ak7Verdict(cmp ak7Comparison, fix, baseline ak7ArmSummary) string {
	verdict := "AK-7 PASS"
	var failures []string
	if !cmp.SharePass {
		failures = append(failures, fmt.Sprintf("fix llm_unavailable share %.1f%% (n=%d) NIE < %.0f%%",
			cmp.FixLLMUnavailableSharePct, fix.N, ak7MaxLLMUnavailableSharePct))
	}
	if !cmp.ToolCallParityOK {
		failures = append(failures, fmt.Sprintf("tool-call parita Δ=%.1f%% > %.0f%%",
			cmp.ToolCallParityDeltaPct, ak7MaxToolCallDeltaPct))
	}
	if len(failures) > 0 {
		verdict = "AK-7 FAIL"
	}
	return fmt.Sprintf("%s: fix llm_unavailable=%.1f%% baseline=%.1f%% (Δ=%.1f pp); tool_calls mean fix=%.2f baseline=%.2f (Δ=%.1f%%); %s",
		verdict, cmp.FixLLMUnavailableSharePct, cmp.BaselineLLMUnavailableSharePct, cmp.ShareDeltaPP,
		fix.MeanToolCalls, baseline.MeanToolCalls, cmp.ToolCallParityDeltaPct,
		strings.Join(failures, "; "))
}

// ak7SyntheticRecords — helper pre čisté testy agregácie: n záznamov, z toho
// llmUnavailable stallov, každý s rovnakým počtom tool callov.
func ak7SyntheticRecords(arm string, n, llmUnavailable, toolCalls int) []ak7InvestigationRecord {
	records := make([]ak7InvestigationRecord, 0, n)
	for i := 0; i < n; i++ {
		r := ak7InvestigationRecord{Arm: arm, Index: i + 1, OK: true, ToolCalls: toolCalls, Tokens: 1000}
		if i < llmUnavailable {
			r.OK = false
			r.StallReason = string(investigate.StallReasonLLMUnavailable)
		}
		records = append(records, r)
	}
	return records
}

// TestAK7Offline_PromotionArms — runtime dôkaz A/B mechaniky bez živého LLM:
// fix rameno povýši E-stop tool_call (1 promotion, 0 empty eventov, úspech),
// baseline rameno promotion nemá (E-stop eventy, žiadna promotion) a vyčerpaná
// reťaz končí llm_unavailable.
func TestAK7Offline_PromotionArms(t *testing.T) {
	fixSrv := ak7NewFakeEStopServer(ak7FakePromoteThenFinal)
	defer fixSrv.Close()
	fix := ak7RunOfflineInvestigation(t, fixSrv.URL, false)

	if !fix.OK {
		t.Fatalf("fix rameno MUSÍ uspieť (promotion povýši tool_call): stall=%q err=%q", fix.StallReason, fix.Error)
	}
	if fix.Promotions != 1 {
		t.Fatalf("fix promotions=%d, čakám 1", fix.Promotions)
	}
	if fix.EmptyStop != 0 {
		t.Fatalf("fix empty_stop=%d, čakám 0 (povýšenie NIE je empty-output event)", fix.EmptyStop)
	}
	if fix.ToolCalls < 1 {
		t.Fatalf("fix tool_calls=%d, čakám aspoň 1 (povýšený tool_call sa vykonal)", fix.ToolCalls)
	}

	baselineSrv := ak7NewFakeEStopServer(ak7FakeAlwaysEmptyStop)
	defer baselineSrv.Close()
	baseline := ak7RunOfflineInvestigation(t, baselineSrv.URL, true)

	if baseline.OK {
		t.Fatal("baseline rameno NESMIE uspieť (promotion vypnutá, reťaz vyčerpaná)")
	}
	if baseline.StallReason != string(investigate.StallReasonLLMUnavailable) {
		t.Fatalf("baseline stall_reason=%q, čakám %q", baseline.StallReason, investigate.StallReasonLLMUnavailable)
	}
	if baseline.Promotions != 0 {
		t.Fatalf("baseline promotions=%d, čakám 0", baseline.Promotions)
	}
	if baseline.EmptyStop < 1 {
		t.Fatalf("baseline empty_stop=%d, čakám aspoň 1 E-stop event", baseline.EmptyStop)
	}

	// Share kritérium na REÁLNYCH záznamoch: fix 0/1 < 5 %. Tool-call parita sa
	// tu ZÁMERNE netvrdí — baseline v tomto scenári stallne pred prvým tool
	// callom (0 vs 1), takže 1-vs-1 nie je meranie parity; tú pokrýva
	// TestAK7Offline_SummaryMath so syntetickými 15+ záznamami.
	cmp := ak7CompareArms(ak7SummarizeArm("fix", []ak7InvestigationRecord{fix}),
		ak7SummarizeArm("baseline", []ak7InvestigationRecord{baseline}))
	if !cmp.SharePass {
		t.Fatalf("fix share %.1f%% musí byť < %.0f%%: %+v",
			cmp.FixLLMUnavailableSharePct, ak7MaxLLMUnavailableSharePct, cmp)
	}
}

// TestAK7Offline_SummaryMath — čistá matematika harnessu: podiel, triedy,
// promotions, priemer/medián a obe hranice kritérií (share < 5 %, parita ≤ 10 %).
func TestAK7Offline_SummaryMath(t *testing.T) {
	fixRecords := ak7SyntheticRecords("fix", 20, 0, 5)
	baseRecords := ak7SyntheticRecords("baseline", 20, 3, 5)
	fixRecords[0].EmptyStop = 2
	fixRecords[0].Promotions = 1

	fix := ak7SummarizeArm("fix", fixRecords)
	base := ak7SummarizeArm("baseline", baseRecords)

	if fix.N != 20 || fix.OK != 20 || fix.LLMUnavailable != 0 {
		t.Fatalf("fix summary=%+v", fix)
	}
	if fix.LLMUnavailableSharePct != 0 || fix.MeanToolCalls != 5 || fix.MedianToolCalls != 5 {
		t.Fatalf("fix summary=%+v, čakám share 0 / mean 5 / median 5", fix)
	}
	if fix.EmptyStop != 2 || fix.Promotions != 1 {
		t.Fatalf("fix empty/promo=%+v, čakám EmptyStop=2 Promotions=1", fix)
	}
	if base.LLMUnavailable != 3 || math.Abs(base.LLMUnavailableSharePct-15) > 1e-9 {
		t.Fatalf("baseline summary=%+v, čakám 3/20 = 15%%", base)
	}

	cmp := ak7CompareArms(fix, base)
	if !cmp.SharePass || !cmp.ToolCallParityOK || !cmp.Pass {
		t.Fatalf("comparison=%+v, čakám PASS (share 0 < 5, parita 0 ≤ 10)", cmp)
	}
	if math.Abs(cmp.ShareDeltaPP-15) > 1e-9 {
		t.Fatalf("share delta=%.3f pp, čakám 15", cmp.ShareDeltaPP)
	}

	// Hranica share: presne 5 % (1/20) NIE je < 5 % → FAIL.
	boundaryFix := ak7SummarizeArm("fix", ak7SyntheticRecords("fix", 20, 1, 5))
	if ak7CompareArms(boundaryFix, base).SharePass {
		t.Fatal("share presne 5 % musí zlyhať (kritérium je PRÍSNE < 5 %)")
	}

	// Hranica parity: baseline 6 vs fix 5 = 20 % > 10 % → FAIL.
	parityFix := ak7SummarizeArm("fix", ak7SyntheticRecords("fix", 20, 0, 5))
	parityBase := ak7SummarizeArm("baseline", ak7SyntheticRecords("baseline", 20, 3, 6))
	cmpParity := ak7CompareArms(parityFix, parityBase)
	if cmpParity.ToolCallParityOK {
		t.Fatalf("parita Δ=%.1f%% musí zlyhať (> 10 %%)", cmpParity.ToolCallParityDeltaPct)
	}
	if !strings.HasPrefix(cmpParity.Verdict, "AK-7 FAIL") {
		t.Fatalf("verdict=%q, čakám AK-7 FAIL", cmpParity.Verdict)
	}

	// Prázdne rameno nesmie deliť nulou ani prejsť.
	empty := ak7CompareArms(ak7SummarizeArm("fix", nil), ak7SummarizeArm("baseline", nil))
	if empty.Pass {
		t.Fatalf("prázdne rameno nesmie PASS: %+v", empty)
	}
}

// TestAK7Offline_RecordJSONL — JSONL kontrakt záznamu: všetky polia, ktoré ide
// do, musia byť serializované (verifier číta strojovo).
func TestAK7Offline_RecordJSONL(t *testing.T) {
	record := ak7InvestigationRecord{
		Arm: "fix", Index: 3, InvestigationID: "er39-ak7-fix-03",
		OK: false, StallReason: string(investigate.StallReasonLLMUnavailable),
		ToolCalls: 7, Tokens: 12000,
		EmptyStop: 2, EmptyLength: 1, EmptyTransport: 0, Promotions: 4,
		DurationMS: 1234, Error: "bounded",
	}
	line, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{
		"arm", "index", "investigation_id", "ok", "stall_reason", "tool_calls",
		"tokens", "empty_stop", "empty_length", "empty_transport", "promotions",
		"duration_ms", "error",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("JSONL záznam nemá pole %q: %s", key, line)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
