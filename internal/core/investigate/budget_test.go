package investigate

import (
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

// fixedClock — deterministický now seam (testy); čas posúvame ručne.
type fixedClock struct{ t time.Time }

func (c *fixedClock) now() time.Time { return c.t }

func newGuard() *BudgetGuard {
	return NewBudgetGuard(DefaultBudgetLimits(), nil)
}

// asStepLimit — errors.As helper pre *ErrAgentStepLimit (vráti typovaný error).
func asStepLimit(t *testing.T, err error) *ErrAgentStepLimit {
	t.Helper()
	var e *ErrAgentStepLimit
	if !errors.As(err, &e) {
		t.Fatalf("chcem *ErrAgentStepLimit, dostal %T: %v", err, err)
	}
	return e
}

// TestBudgetGuard_TokenAccounting — spoločný token pool s rezervou (S-6a,
// normálna trieda prejde presne po TokenTotal−rezerva
// (600K−50K = 550K), ďalší token vracia ErrBudgetTokens a pool sa NEmení
// (rezerva zostáva nedotknutá). Repair-class (AccountTokensRepair) smie čerpať
// do rezervy až po plný TokenTotal; delenie na časti dáva ten istý strop.
func TestBudgetGuard_TokenAccounting(t *testing.T) {
	g := newGuard()
	if err := g.AccountTokens(950000); err != nil {
		t.Fatalf("presne 950K (total−rezerva) musí prejsť: %v", err)
	}
	if err := g.AccountTokens(1); !errors.Is(err, ErrBudgetTokens) {
		t.Fatalf("950001 (normal): chcem ErrBudgetTokens, dostal %T: %v", err, err)
	}
	if got := g.BudgetUsed().Tokens; got != 950000 {
		t.Fatalf("tokens=%d, chcem 950000 (zamietnutý overflow — rezerva intact)", got)
	}
	// repair-class do rezervy: 950K + 50K = 1000K presne prejde.
	if err := g.AccountTokensRepair(50000); err != nil {
		t.Fatalf("repair do rezervy (600K) musí prejsť: %v", err)
	}
	if err := g.AccountTokensRepair(1); !errors.Is(err, ErrBudgetTokens) {
		t.Fatalf("600001 (repair): chcem ErrBudgetTokens, dostal %v", err)
	}

	g2 := newGuard()
	for _, n := range []int{500000, 449999} { // 949999 = hranica − 1
		if err := g2.AccountTokens(n); err != nil {
			t.Fatalf("%d: %v", n, err)
		}
	}
	if got := g2.BudgetUsed().Tokens; got != 949999 {
		t.Fatalf("tokens=%d, chcem 949999", got)
	}
	if err := g2.AccountTokens(2); !errors.Is(err, ErrBudgetTokens) { // 950001
		t.Fatalf("949999+2: chcem ErrBudgetTokens, dostal %v", err)
	}

	// záporné/nulové prírastky sú no-op v oboch triedach.
	if err := g2.AccountTokens(-5); err != nil {
		t.Fatalf("záporné tokens: %v", err)
	}
	if err := g2.AccountTokensRepair(-5); err != nil {
		t.Fatalf("záporné repair tokens: %v", err)
	}
}

// TestBudgetGuard_RepairReserve — S-6a rezerva repair-class
// accounting: odvodenie min(50k, total/10), normálna hranica total−rezerva,
// repair smie čerpať presne rezervu; repair nad zvyšok celkového rozpočtu
// zlyhá ErrBudgetTokens (skutočné vyčerpanie — očakávané správanie), a
// Exhausted klasifikuje normálnu hranicu ako budget_tokens.
func TestBudgetGuard_RepairReserve(t *testing.T) {
	// odvodenie rezervy z TokenTotal (žiadny nový knob).
	cases := []struct {
		total, want int
	}{
		{1000000, 50000}, // min(50k, 100k) = 50k
		{600000, 50000},  // min(50k, 60k) = 50k
		{300000, 30000},  // min(50k, 30k) = 30k
		{10000, 1000},    // min(50k, 1k) = 1k
		{5, 0},           // total/10 = 0 → rezerva 0 (fail-safe)
		{0, 0},
	}
	for _, tc := range cases {
		g := NewBudgetGuard(BudgetLimits{TokenTotal: tc.total}, nil)
		if got := g.RepairReserve(); got != tc.want {
			t.Fatalf("total=%d: RepairReserve=%d, chcem %d", tc.total, got, tc.want)
		}
		if got, want := g.NormalTokenLimit(), tc.total-tc.want; got != want {
			t.Fatalf("total=%d: NormalTokenLimit=%d, chcem %d", tc.total, got, want)
		}
	}

	// malý syntetický rozpočet: 1000 tokenov, rezerva 100, normálna hranica 900.
	g := NewBudgetGuard(BudgetLimits{TokenTotal: 1000}, nil)
	if err := g.AccountTokens(899); err != nil {
		t.Fatalf("899 (pod hranicou): %v", err)
	}
	// normálny turn tesne pod hranicou prejde, jeden token nad ňu už nie.
	if err := g.AccountTokens(1); err != nil {
		t.Fatalf("900 (presne hranica): %v", err)
	}
	if err := g.AccountTokens(1); !errors.Is(err, ErrBudgetTokens) {
		t.Fatalf("901 (normal past boundary): chcem ErrBudgetTokens, dostal %v", err)
	}
	if got := g.BudgetUsed().Tokens; got != 900 {
		t.Fatalf("tokens=%d, chcem 900 (rezerva 100 zostáva nedotknutá)", got)
	}
	if reason, err := g.Exhausted(); reason != StallReasonBudgetTokens || !errors.Is(err, ErrBudgetTokens) {
		t.Fatalf("Exhausted na normálnej hranici: chcem budget_tokens, dostal %q %v", reason, err)
	}
	// repair-class smie minúť PRESNE rezervu (900 → 1000).
	if err := g.AccountTokensRepair(100); err != nil {
		t.Fatalf("repair presne rezervu (1000): %v", err)
	}
	// repair nad zvyšok celkového rozpočtu → skutočné vyčerpanie (očakávané:
	// jediná budget_tokens vetva repairu, keď investigation ešte beží).
	if err := g.AccountTokensRepair(1); !errors.Is(err, ErrBudgetTokens) {
		t.Fatalf("repair 1001: chcem ErrBudgetTokens (true exhaustion), dostal %v", err)
	}
}

// TestBudgetGuard_SharedCalls — spoločný pool 100 callov naprieč lead + sub:
// 101. call z agenta, ktorý má ešte per-agent rezervu (lead 82/100), vracia
// ErrBudgetCalls — shared limit je viazaný bez ohľadu na rozdelenie agentov.
func TestBudgetGuard_SharedCalls(t *testing.T) {
	g := newGuard()
	// rozdelenie, ktoré nedosiahne žiadny per-agent limit: 8+8+82+1+1 = 100.
	dist := []struct {
		a AgentKind
		k CallKind
		n int
	}{
		{SearchAgent, CallTool, 8},
		{VerifyAgent, CallTool, 8},
		{LeadAgent, CallTool, 82},
		{VerifierAgent, CallTool, 1},
		{AnalyzeAgent, CallTool, 1},
	}
	for _, d := range dist {
		for i := 0; i < d.n; i++ {
			if err := g.AccountCall(d.a, d.k); err != nil {
				t.Fatalf("%v/%v #%d: %v", d.a, d.k, i, err)
			}
		}
	}
	if got := g.BudgetUsed().ToolCalls; got != 100 {
		t.Fatalf("tool_calls=%d, chcem 100", got)
	}
	// 101. z leada (82/100 per-agent rezerva) → shared ErrBudgetCalls.
	if err := g.AccountCall(LeadAgent, CallTool); !errors.Is(err, ErrBudgetCalls) {
		t.Fatalf("101st (lead): chcem ErrBudgetCalls, dostal %T: %v", err, err)
	}
	// Exhausted po vyčerpaní callov → budget_calls.
	if reason, err := g.Exhausted(); reason != StallReasonBudgetCalls || !errors.Is(err, ErrBudgetCalls) {
		t.Fatalf("Exhausted: chcem budget_calls, dostal %q %v", reason, err)
	}

	// Ak by 51. prišiel z agenta NA jeho vlastnom limite, per-agent (vnútorný)
	// limit vyhrá pred shared: overenie, že search@DefaultSubAgentMaxSteps vracia
	// ErrAgentStepLimit. Cap sa číta z JEDINÉHO ZDROJA (review finding #249 D4: 8 → 20)
	// nie z literálu — inak by test pinoval druhý zdroj pravdy proti budget.go.
	gx := newGuard()
	for i := 0; i < DefaultSubAgentMaxSteps; i++ {
		if err := gx.AccountCall(SearchAgent, CallTool); err != nil {
			t.Fatalf("search #%d: %v", i, err)
		}
	}
	e := asStepLimit(t, gx.AccountCall(SearchAgent, CallTool))
	if e.Agent != SearchAgent || e.Limit != DefaultSubAgentMaxSteps {
		t.Fatalf("search %d.: chcem {Search,%d}, dostal %+v", DefaultSubAgentMaxSteps+1, DefaultSubAgentMaxSteps, e)
	}
}

// TestBudgetGuard_PerAgentSteps — každý per-agent limit zvlášť: lead 50,
// call_agent 10, sub(search/verify) 8, analyze 1, verifier 1.
func TestBudgetGuard_PerAgentSteps(t *testing.T) {
	// lead: 100 OK, 101. → ErrAgentStepLimit{Lead, 100}.
	gl := newGuard()
	for i := 0; i < 100; i++ {
		if err := gl.AccountCall(LeadAgent, CallTool); err != nil {
			t.Fatalf("lead #%d: %v", i, err)
		}
	}
	e := asStepLimit(t, gl.AccountCall(LeadAgent, CallTool))
	if e.Agent != LeadAgent || e.Limit != 100 || e.What != "" {
		t.Fatalf("lead 101st: chcem {Lead,100,\"\"}, dostal %+v", e)
	}

	// call_agent: 10 OK, 11. → ErrAgentStepLimit{Lead, 10, call_agent}.
	gc := newGuard()
	for i := 0; i < 10; i++ {
		if err := gc.AccountCall(LeadAgent, CallAgent); err != nil {
			t.Fatalf("call_agent #%d: %v", i, err)
		}
	}
	e = asStepLimit(t, gc.AccountCall(LeadAgent, CallAgent))
	if e.Agent != LeadAgent || e.Limit != 10 || e.What != "call_agent" {
		t.Fatalf("call_agent 11th: chcem {Lead,10,call_agent}, dostal %+v", e)
	}
	// call_agent sub-limit sa netýka CallTool: lead môže mať CallTool nad 10.
	if err := gc.AccountCall(LeadAgent, CallTool); err != nil {
		t.Fatalf("lead CallTool po 10 call_agent musí prejsť: %v", err)
	}

	// verify sub-agent: DefaultSubAgentMaxSteps OK, ďalší → {Verify,cap}
	// (review finding #249 D4: 8 → 20; hodnota z jediného zdroja, nie literál).
	gv := newGuard()
	for i := 0; i < DefaultSubAgentMaxSteps; i++ {
		if err := gv.AccountCall(VerifyAgent, CallTool); err != nil {
			t.Fatalf("verify #%d: %v", i, err)
		}
	}
	e = asStepLimit(t, gv.AccountCall(VerifyAgent, CallTool))
	if e.Agent != VerifyAgent || e.Limit != DefaultSubAgentMaxSteps {
		t.Fatalf("verify %d.: chcem {Verify,%d}, dostal %+v", DefaultSubAgentMaxSteps+1, DefaultSubAgentMaxSteps, e)
	}

	// analyze: 1 OK, 2. → {Analyze,1}.
	ga := newGuard()
	if err := ga.AccountCall(AnalyzeAgent, CallTool); err != nil {
		t.Fatalf("analyze #1: %v", err)
	}
	e = asStepLimit(t, ga.AccountCall(AnalyzeAgent, CallTool))
	if e.Agent != AnalyzeAgent || e.Limit != 1 {
		t.Fatalf("analyze 2nd: chcem {Analyze,1}, dostal %+v", e)
	}

	// verifier: 1 OK, 2. → {Verifier,1}.
	gvf := newGuard()
	if err := gvf.AccountCall(VerifierAgent, CallTool); err != nil {
		t.Fatalf("verifier #1: %v", err)
	}
	e = asStepLimit(t, gvf.AccountCall(VerifierAgent, CallTool))
	if e.Agent != VerifierAgent || e.Limit != 1 {
		t.Fatalf("verifier 2nd: chcem {Verifier,1}, dostal %+v", e)
	}
}

// TestBudgetGuard_PerCallCaps — per-call token capy: verify 60K, analyze 16K,
// verifier mini-cap 30K; lead cap nemá; refetch sa počíta do shared poolu.
func TestBudgetGuard_PerCallCaps(t *testing.T) {
	g := newGuard()

	// verify 60001 → ErrPerCallCapExceeded{Cap:60000}.
	var pce *ErrPerCallCapExceeded
	if !errors.As(g.AllowCall(VerifyAgent, CallTool, 60001), &pce) || pce.Cap != 60000 {
		t.Fatalf("verify 60001: chcem ErrPerCallCapExceeded{60000}, dostal %v", g.AllowCall(VerifyAgent, CallTool, 60001))
	}
	if err := g.AllowCall(VerifyAgent, CallTool, 60000); err != nil { // hrnica OK
		t.Fatalf("verify 60000 musí prejsť: %v", err)
	}

	// analyze 16000 OK, 16001 → {16000}.
	if err := g.AllowCall(AnalyzeAgent, CallTool, 16000); err != nil {
		t.Fatalf("analyze 16000 musí prejsť: %v", err)
	}
	pce = nil
	if !errors.As(g.AllowCall(AnalyzeAgent, CallTool, 16001), &pce) || pce.Cap != 16000 {
		t.Fatalf("analyze 16001: chcem ErrPerCallCapExceeded{16000}, dostal %v", g.AllowCall(AnalyzeAgent, CallTool, 16001))
	}

	// verifier 30000 OK, 30001 → ErrVerifierMiniCap{30000}.
	if err := g.AllowCall(VerifierAgent, CallTool, 30000); err != nil {
		t.Fatalf("verifier 30000 musí prejsť: %v", err)
	}
	var vmc *ErrVerifierMiniCap
	if !errors.As(g.AllowCall(VerifierAgent, CallTool, 30001), &vmc) || vmc.Cap != 30000 {
		t.Fatalf("verifier 30001: chcem ErrVerifierMiniCap{30000}, dostal %v", g.AllowCall(VerifierAgent, CallTool, 30001))
	}

	// lead nemá per-call token cap.
	if err := g.AllowCall(LeadAgent, CallTool, 1000000); err != nil {
		t.Fatalf("lead nemá per-call cap: %v", err)
	}

	// refetch sa počíta do shared poolu (rovnako ako CallTool/CallAgent).
	gr := newGuard()
	for i := 0; i < 5; i++ {
		if err := gr.AccountCall(LeadAgent, Refetch); err != nil {
			t.Fatalf("refetch #%d: %v", i, err)
		}
	}
	if got := gr.BudgetUsed().ToolCalls; got != 5 {
		t.Fatalf("refetch tool_calls=%d, chcem 5", got)
	}
}

// TestBudgetGuard_Emergency — 85 % hranica: 84 % false, presne 85 % true s
// remaining=15 %, monotónne ostáva true pri 90 % aj 100 %.
func TestBudgetGuard_Emergency(t *testing.T) {
	g := newGuard()
	if err := g.AccountTokens(840000); err != nil { // 84 %
		t.Fatalf("840000: %v", err)
	}
	tripped, remaining := g.ShouldEmergencySummarize()
	if tripped {
		t.Fatalf("84 %% nemá byť emergency")
	}
	if remaining != 1000000-840000 {
		t.Fatalf("remaining=%d, chcem 160000", remaining)
	}

	if err := g.AccountTokens(10000); err != nil { // presne 850000 = 85 %
		t.Fatalf("10000: %v", err)
	}
	tripped, remaining = g.ShouldEmergencySummarize()
	if !tripped {
		t.Fatalf("85 %% má byť emergency")
	}
	if remaining != 150000 {
		t.Fatalf("remaining=%d, chcem 150000 (15 pct)", remaining)
	}

	if err := g.AccountTokens(50000); err != nil { // 900000 = 90 %
		t.Fatalf("50000: %v", err)
	}
	tripped, _ = g.ShouldEmergencySummarize()
	if !tripped {
		t.Fatalf("90 %% má ostať emergency (monotónne)")
	}

	// S-6a: 900000+100000 = 1000000 presahuje normálnu hranicu 950K —
	// posledný krok preto ide repair-class (rezerva), aby emergency videl 100 %.
	if err := g.AccountTokensRepair(100000); err != nil { // 1000000 = 100 %
		t.Fatalf("100000 repair: %v", err)
	}
	tripped, remaining = g.ShouldEmergencySummarize()
	if !tripped {
		t.Fatalf("100 %% má ostať emergency (monotónne)")
	}
	if remaining != 0 {
		t.Fatalf("remaining=%d, chcem 0", remaining)
	}
}

// TestBudgetGuard_WallClock — injected now: WallExhausted inkluzívne na 1200 s
// (20 min), pod hranicou false; Exhausted vracia budget_wall (tokens/calls nie
// sú vyčerpané).
func TestBudgetGuard_WallClock(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &fixedClock{t: start}
	g := NewBudgetGuard(DefaultBudgetLimits(), c.now)
	g.Begin(start)

	c.t = start.Add(1199 * time.Second)
	if g.WallExhausted() {
		t.Fatalf("1199 s nemá byť wall-exhausted")
	}

	c.t = start.Add(1200 * time.Second) // presne 20 min
	if !g.WallExhausted() {
		t.Fatalf("1200 s má byť wall-exhausted (inkluzívna hranica)")
	}

	reason, err := g.Exhausted()
	if reason != StallReasonBudgetWall || !errors.Is(err, ErrBudgetWall) {
		t.Fatalf("Exhausted: chcem budget_wall, dostal %q %v", reason, err)
	}

	c.t = start.Add(1201 * time.Second)
	if !g.WallExhausted() {
		t.Fatalf("1201 s má byť wall-exhausted")
	}

	// pred Begin wall-exhaust never (guard nepozná začiatok).
	gn := NewBudgetGuard(DefaultBudgetLimits(), c.now)
	if gn.WallExhausted() {
		t.Fatalf("pred Begin nemá byť wall-exhausted")
	}
}

// TestBudgetGuard_CallDeadline — CallDeadline = min(now+per-call, wall deadline).
func TestBudgetGuard_CallDeadline(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &fixedClock{t: start}
	g := NewBudgetGuard(DefaultBudgetLimits(), c.now)
	g.Begin(start) // wall deadline = start + 20 min

	// search: now+5 min, skôr ako wall → vracia now+5min.
	want := start.Add(5 * time.Minute)
	if got := g.CallDeadline(SearchAgent, CallTool); !got.Equal(want) {
		t.Fatalf("search deadline=%v, chcem %v", got, want)
	}
	// analyze: now+10 min.
	if got := g.CallDeadline(AnalyzeAgent, CallTool); !got.Equal(start.Add(10 * time.Minute)) {
		t.Fatalf("analyze deadline=%v, chcem +10min", got)
	}
	// lead: žiadny per-call cap → investigation wall deadline.
	if got := g.CallDeadline(LeadAgent, CallTool); !got.Equal(start.Add(20 * time.Minute)) {
		t.Fatalf("lead deadline=%v, chcem wall deadline +20min", got)
	}
	// posun now tak, že now+5min > wall → search vráti wall deadline (min).
	c.t = start.Add(16 * time.Minute)
	if got := g.CallDeadline(SearchAgent, CallTool); !got.Equal(start.Add(20 * time.Minute)) {
		t.Fatalf("search deadline=%v, chcem wall deadline (min)", got)
	}
}

// TestBudgetGuard_BudgetUsed — ToolCalls/Tokens/WallClockS sa reportujú korektne.
func TestBudgetGuard_BudgetUsed(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &fixedClock{t: start}
	g := NewBudgetGuard(DefaultBudgetLimits(), c.now)

	bu := g.BudgetUsed()
	if bu.ToolCalls != 0 || bu.Tokens != 0 || bu.WallClockS != 0 {
		t.Fatalf("pred Begin: %+v, chcem všetko 0", bu)
	}

	g.Begin(start)
	c.t = start.Add(90 * time.Second)
	if err := g.AccountTokens(12345); err != nil {
		t.Fatalf("tokens: %v", err)
	}
	if err := g.AccountCall(LeadAgent, CallTool); err != nil {
		t.Fatalf("call: %v", err)
	}
	if err := g.AccountCall(SearchAgent, Refetch); err != nil {
		t.Fatalf("refetch: %v", err)
	}
	bu = g.BudgetUsed()
	if bu.ToolCalls != 2 || bu.Tokens != 12345 || bu.WallClockS != 90 {
		t.Fatalf("BudgetUsed=%+v, chcem {ToolCalls:2 Tokens:12345 WallClockS:90}", bu)
	}
}

// TestBudgetGuard_RaceAccountCall — race stress: veľa gorutín súťaží o shared
// pool 50; pod mutexom sa započíta presne 50 úspešných (deterministický overflow
// na 50), zvyšok zamietnutý. Bežať s -race -count=3.
func TestBudgetGuard_RaceAccountCall(t *testing.T) {
	g := newGuard()
	var wg sync.WaitGroup
	const workers, per = 32, 500
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_ = g.AccountCall(AgentKind((id+i)%5), CallTool)
			}
		}(w)
	}
	wg.Wait()
	if got := g.BudgetUsed().ToolCalls; got != 100 {
		t.Fatalf("shared tool_calls=%d, chcem 100 (deterministický overflow)", got)
	}
}

// TestBudgetGuard_RaceAccountTokens — race stress na token pool: 960K pokusov o
// +1, pod mutexom sa započíta presne 950000 (normálna hranica total−rezerva,
// S-6a — deterministický overflow), zvyšok ErrBudgetTokens.
// Bežať s -race -count=3.
func TestBudgetGuard_RaceAccountTokens(t *testing.T) {
	g := newGuard()
	var wg sync.WaitGroup
	const workers, per = 32, 30000 // 960000 > 950000
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_ = g.AccountTokens(1)
			}
		}()
	}
	wg.Wait()
	if got := g.BudgetUsed().Tokens; got != 950000 {
		t.Fatalf("tokens=%d, chcem 950000 (deterministický overflow normálnej hranice)", got)
	}
}

// TestResolveToolCallTotal — GNOT_BUDGET_CALLS env override pre ToolCallTotal
// (requirement, #103). Fail-safe mriežka: nezistená/prázdna/nečíselná/nenulová-
// záporná → DefaultToolCallTotal (50); kladná hodnota sa použije (vrátane trimu
// a malých/veľkých int). t.Setenv (in-process env, produkcia os.LookupEnv) —
// rovnaký pattern ako config testy; true-unset vetva cez os.Unsetenv+restore,
// keďže t.Setenv nevie premennú odobrať.
func TestResolveToolCallTotal(t *testing.T) {
	t.Run("nezistená → default", func(t *testing.T) {
		prev, had := os.LookupEnv(EnvBudgetCalls)
		if uerr := os.Unsetenv(EnvBudgetCalls); uerr != nil {
			t.Fatalf("os.Unsetenv(%s): %v", EnvBudgetCalls, uerr)
		}
		defer func() {
			if had {
				_ = os.Setenv(EnvBudgetCalls, prev)
			}
		}()
		if got := ResolveToolCallTotal(); got != DefaultToolCallTotal {
			t.Fatalf("nezistená %s: ResolveToolCallTotal() = %d, čakám %d", EnvBudgetCalls, got, DefaultToolCallTotal)
		}
	})

	cases := []struct {
		name string
		val  string
		want int
	}{
		{"prázdna → default", "", DefaultToolCallTotal},
		{"nečíselná → default", "abc", DefaultToolCallTotal},
		{"záporná → default", "-1", DefaultToolCallTotal},
		{"nulová → default", "0", DefaultToolCallTotal},
		{"samé medzery → default", "   ", DefaultToolCallTotal},
		{"override 45 (CI e2e)", "45", 45},
		{"override s okrajovým trimom", "  45  ", 45},
		{"min kladná 1", "1", 1},
		{"veľká hodnota", "100000", 100000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvBudgetCalls, tc.val)
			if got := ResolveToolCallTotal(); got != tc.want {
				t.Fatalf("%s=%q: ResolveToolCallTotal() = %d, čakám %d", EnvBudgetCalls, tc.val, got, tc.want)
			}
		})
	}
}

// TestDefaultToolCallTotalConstant — produkčný single-source-of-truth pre
// ToolCallTotal zostáva 100 (nezávislý od env; DefaultBudgetLimits je čistá
// konštanta, env override rieši až ResolveToolCallTotal v cmd wiring).
func TestDefaultToolCallTotalConstant(t *testing.T) {
	if got := DefaultToolCallTotal; got != 100 {
		t.Fatalf("DefaultToolCallTotal = %d, čakám 100 (produkčný guardrail nezmenený)", got)
	}
	if got := DefaultBudgetLimits().ToolCallTotal; got != 100 {
		t.Fatalf("DefaultBudgetLimits().ToolCallTotal = %d, čakám 100", got)
	}
}

// TestBudgetDefaultsParity — #185 paritný guard v rámci investigate balíka:
// LeadMaxSteps musí zostať sviazaný s ToolCallTotal (jedno číslo pre obe
// hranice, aby 30→50 bump nemohol rozísť per-agent a shared vrstvu).
func TestBudgetDefaultsParity(t *testing.T) {
	limits := DefaultBudgetLimits()
	if limits.LeadMaxSteps != DefaultToolCallTotal {
		t.Fatalf("LeadMaxSteps=%d, DefaultToolCallTotal=%d — parita!",
			limits.LeadMaxSteps, DefaultToolCallTotal)
	}
	if limits.ToolCallTotal != DefaultToolCallTotal {
		t.Fatalf("ToolCallTotal=%d, DefaultToolCallTotal=%d — parita!",
			limits.ToolCallTotal, DefaultToolCallTotal)
	}
	// Rozhodnutie majiteľa 2026-11-12 (A/B modelov): 100 callov / 1M tokenov
	// sú produkčné defaulty — pin, aby ich ďalšia zmena bola vedomá.
	if limits.TokenTotal != 1000000 {
		t.Fatalf("TokenTotal=%d, čakám 1000000 (rozhodnutie 2026-11-12)", limits.TokenTotal)
	}
	if DefaultToolCallTotal != 100 {
		t.Fatalf("DefaultToolCallTotal=%d, čakám 100 (rozhodnutie 2026-11-12)", DefaultToolCallTotal)
	}
}

// TestRepairReserveRemaining — review finding (§E2.5): repair turn
// smie čerpať len do plného TokenTotal; remaining = TokenTotal − tokensUsed
// (0 = turn sa nezačne, outcome skipped_budget). Rezerva samotná je
// min(RepairReserveCeiling, TokenTotal/10) — bez zmeny (repairReserveFor).
func TestRepairReserveRemaining(t *testing.T) {
	cases := []struct {
		name       string
		total      int
		wantReserv int
	}{
		{name: "malý pool → total/10", total: 1000, wantReserv: 100},
		{name: "ceiling platí", total: 600000, wantReserv: RepairReserveCeiling},
		{name: "nekladný total → 0 (fail-safe)", total: 0, wantReserv: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := repairReserveFor(tc.total); got != tc.wantReserv {
				t.Fatalf("repairReserveFor(%d)=%d, čakám %d", tc.total, got, tc.wantReserv)
			}
			guard := NewBudgetGuard(BudgetLimits{TokenTotal: tc.total, WallClock: time.Minute}, time.Now)
			guard.Begin(time.Now())
			if got := guard.RepairReserveRemaining(); got != tc.total {
				t.Fatalf("remaining pred spotrebou=%d, čakám %d", got, tc.total)
			}
			if tc.total <= 0 {
				return
			}
			// Spotrebuj celý pool repair-class accountingom → remaining 0.
			if err := guard.AccountTokensRepair(tc.total); err != nil {
				t.Fatalf("AccountTokensRepair(%d): %v", tc.total, err)
			}
			if got := guard.RepairReserveRemaining(); got != 0 {
				t.Fatalf("remaining po vyčerpaní=%d, čakám 0", got)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
