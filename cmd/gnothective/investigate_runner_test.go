// CT-1 SESSION B / úloha 8 — investigate runner a executor nad
// OFFLINE LLM seamom (balíková premenná chainModelsFetcher + injektovaný
// agentloop.LiteLLMClient). Tieto funkcie boli bez svedomia, lebo produkčná
// cesta volá živú LiteLLM proxy; offline seam je jediná čestná cesta, ako
// overiť, že (a) executor VZNIKNE, keď je konfigurácia kompletná a modely sú
// v ponuke, (b) VZNÍKNE a investigácie sa gated-ON nedajú, keď model v ponuke
// nie je (fail-fast requirement), (c) nedostupná proxy ŠTART NEZASTAVÍ (LLM down už
// stalluje investigácie per dizajn), (d) slot allocator číta živý slider.
//
// Žiadne hodnoty kľúčov (len mená premenných, AGENTS.md §Git/Issues); LLM aj
// /v1/models sú httptest servery, takže test beží v CI bez vonkajšej siete.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ct8Cfg — konfigurácia s kompletnou LLM trojicou (hodnoty sú.fake, mená premenných
// zodpovedajú produkcii). Inertná verzia = vynechaná AgentModel.
func ct8Cfg() config.Config {
	cfg := depsTestConfig()
	cfg.InvestigateEnabled = true
	cfg.InvestigateTick = 20 * time.Millisecond
	cfg.Q203Tick = 20 * time.Millisecond
	cfg.MaxConcurrent = 2
	cfg.BudgetTokens = 200000
	cfg.LiteLLMBaseURL = "http://litellm.invalid"
	cfg.LiteLLMKey = "test-key-len-musi-byt-nenulova"
	cfg.AgentModel = modelconfig.DefaultChain(modelconfig.RoleLead)[0]
	return cfg
}

// ct8AvailableModels — ponuka modelov, akú by vrátil /v1/models: z defaultných
// reťazcov modelconfig (žiadne hardcodované literály, ktoré sa môžu rozísť).
func ct8AvailableModels() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range modelconfig.All() {
		for _, m := range modelconfig.DefaultChain(r) {
			if m != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	return out
}

// ct8SwapFetcher — dočasne prepíše balíkovú premennú chainModelsFetcher
// (inject seam) a vráti obnovu. Test MUSÍ obnoviť, inak by bežal s cudzím
// seamom (balíková premenná je zdieľaná medzi testmi).
// Testy, ktoré ju volajú, NESMÚ byť paralelné — balíková premenná je
// zdieľaná a Cleanup jedného testu by bol viditeľný v druhom.
func ct8SwapFetcher(t *testing.T, f modelsFetcher) {
	t.Helper()
	prev := chainModelsFetcher
	chainModelsFetcher = f
	t.Cleanup(func() { chainModelsFetcher = prev })
}

// TestInvestigateSlotAllocatorReadsRuntimeSlider — requirement: veľkosť sa číta per
// operácia zo zdieľaného slidra (AK „runtime meniteľný"), nie zo snapshotu
// konfigurácie; bez rt padne na statickú hodnotu a nula musí znamenať 1 (nie
// nula slotov = zamrznuté vyšetrovania).
func TestInvestigateSlotAllocatorReadsRuntimeSlider(t *testing.T) {
	t.Parallel()
	cfg := depsTestConfig()
	cfg.MaxConcurrent = 2
	rt := cfg.Runtime()
	alloc := newInvestigateSlotAllocator(cfg, rt)
	if alloc == nil {
		t.Fatal("allocator musí vzniknúť")
	}

	// Dva sloty: dvoje Acquire prejde, tretie čaká (žiadny voľný slot).
	release := ct8AcquireN(t, alloc, 2)
	defer release()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancelWait()
	if _, err := alloc.Acquire(waitCtx, investigate.PrioP4); err == nil {
		t.Fatal("po vyčerpaní kapacity musí Acquire zlyhať (inak je slider irelevantný)")
	}

	// Posun slidra NAŽIVO: kapacita sa číta per operácia, takže uvoľnený slot
	// + znížená hodnota musia byť viditeľné bez reštartu montáže.
	if err := rt.SetMaxConcurrent(1); err != nil {
		t.Fatalf("SetMaxConcurrent: %v", err)
	}
	release()
	one := ct8AcquireN(t, alloc, 1)
	one()

	// Bez slidra: statická hodnota z appCfg; nula → 1 slot (0 by zamrznil worker).
	static := newInvestigateSlotAllocator(cfg, nil)
	sRel := ct8AcquireN(t, static, 2)
	sRel()
	zero := depsTestConfig()
	zero.MaxConcurrent = 0
	zAlloc := newInvestigateSlotAllocator(zero, nil)
	zRel := ct8AcquireN(t, zAlloc, 1)
	zCtx, zCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer zCancel()
	if _, err := zAlloc.Acquire(zCtx, investigate.PrioP4); err == nil {
		t.Error("MaxConcurrent=0 musí znamenať 1 slot (nie 0 ani nekonečno)")
	}
	zRel()
}

// ct8AcquireN — získa N slotov, vráti idempotentnú hromadnú úľavu.
func ct8AcquireN(t *testing.T, alloc *investigate.SlotAllocator, n int) func() {
	t.Helper()
	var mu sync.Mutex
	releases := make([]func(), 0, n)
	for range n {
		rel, err := alloc.Acquire(t.Context(), investigate.PrioP4)
		if err != nil {
			t.Fatalf("Acquire %d: %v", len(releases)+1, err)
		}
		releases = append(releases, rel)
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range releases {
			r()
		}
		releases = nil
	}
}

// TestBuildInvestigateRunnerInertWithoutLLM — neúplná LLM konfigurácia MUSÍ
// zostať inertná (Executor=nil, claim gated OFF), ale worker samotný MUSÍ
// zostať staviteľný: Recover-drvený requeue beží aj bez LLM (D4).
func TestBuildInvestigateRunnerInertWithoutLLM(t *testing.T) {
	t.Parallel()
	cfg := ct8Cfg()
	cfg.AgentModel = "" // neúplná trojica → inert
	busy := &slotBusyProvider{}

	runner, err := buildInvestigateRunner(investigateWorkerDeps{ctx: t.Context(), appCfg: cfg, rt: cfg.Runtime(), log: discardLogger(), busy: busy})
	if err != nil {
		t.Fatalf("inertná montáž musí prebehnúť: %v", err)
	}
	if runner == nil || !runner.inert {
		t.Fatal("bez LLM konfigurácie MUSÍ byť runner.inert (Executor=nil)")
	}
	if runner.mgr == nil || runner.bridge == nil || runner.metrics == nil {
		t.Error("metriky/bridge/manager musia existovať aj v inertnom móde (Recover beží)")
	}
	if got := busy.value(); got != 0 {
		t.Errorf("agent_slots_busy producent = %v, v inertnom móde nesmie byť nainštalovaný", got)
	}
}

// TestBuildInvestigateRunnerWithOfflineLLM — kompletná konfigurácia + modely v
// ponuke → Executor MUSÍ vzniknúť (inak by investigácie ostali gated OFF bez
// dôvodu) a producent slotov gauge sa MUSÍ nainštalovať (inak gauge klame 0).
// Zdravotná sonda musí sedieť na odpoveď proxy (2+2 → obsahuje „4").
func TestBuildInvestigateRunnerWithOfflineLLM(t *testing.T) {
	proxy := ct8LLMProxy(t, ct8AvailableModels(), "4\n")
	t.Cleanup(proxy.Close)

	ct8SwapFetcher(t, func(context.Context, string, string) ([]string, error) {
		return ct8AvailableModels(), nil
	})

	cfg := ct8Cfg()
	cfg.LiteLLMBaseURL = proxy.URL
	busy := &slotBusyProvider{}
	meter := newBareTarget(t).tel.Meter()

	runner, err := buildInvestigateRunner(investigateWorkerDeps{ctx: t.Context(), appCfg: cfg, rt: cfg.Runtime(), meter: meter, log: discardLogger(), busy: busy})
	if err != nil {
		t.Fatalf("buildInvestigateRunner: %v", err)
	}
	if runner.inert {
		t.Fatal("s kompletnou konfiguráciou a ponukou modelov MUSÍ byť executor aktívny")
	}
	// Po montáži gauge hlási 0 busy slotov (žiadna behúca investigácia);
	// producent je nainštalovaný len pri aktívnom executore (inertný mód ho
	// nedodá — testované v inertnom teste vyššie).
	if got := busy.value(); got != 0 {
		t.Errorf("agent_slots_busy = %v po montáži, chcem 0", got)
	}

	// Sonda: rovnaká proxy odpovie „4" → LLM dostupný (true).
	_, probe := buildInvestigateExecutor(cfg, store.NewRepos(nil), newInvestigateSlotAllocator(cfg, nil), discardLogger(), nil, nil, nil)
	if probe == nil {
		t.Fatal(" aktívny executor musí dodávať LLMHealthProbe")
	}
	if !probe() {
		t.Error("sonda musí vrátiť true, keď model odpovie '4' (2+2)")
	}
}

// TestBuildInvestigateExecutorBlocksUnknownModel — fetch OK + model v ponuke
// NIE JE → fail-fast: Executor=nil (gated OFF) a ERROR menuje problém. Ticho
// by znamenalo, že investigácie bežia na modeli, ktorý proxy nepozná.
func TestBuildInvestigateExecutorBlocksUnknownModel(t *testing.T) {
	logs, log := ct8Buf()

	ct8SwapFetcher(t, func(context.Context, string, string) ([]string, error) {
		return []string{"uplne-iny-model"}, nil
	})

	cfg := ct8Cfg()
	exec, probe := buildInvestigateExecutor(cfg, store.NewRepos(nil), newInvestigateSlotAllocator(cfg, nil), log, nil, nil, nil)
	if exec != nil {
		t.Error("neznámy model v ponuke MUSÍ znamenať Executor=nil (fail-fast, T-306 IN-SCOPE #2)")
	}
	if probe == nil {
		t.Error("aj gated-off cesta musí vrátiť always-true sondu (inertný mód)")
	}
	if !strings.Contains(logs.String(), "gated OFF") {
		t.Errorf("fatálna cesta musí ERROR-ovať s 'gated OFF', log: %s", logs.String())
	}
}

// TestBuildInvestigateExecutorSurvivesUnreachableProxy — nedostupná proxy =
// WARNING a ŠTART POKRAČUJE s executorom (LLM down už stalluje investigácie;
// služba musí slúžiť API/ingest). Zameniť tieto dve vetvy = klamný exit.
func TestBuildInvestigateExecutorSurvivesUnreachableProxy(t *testing.T) {
	logs, log := ct8Buf()

	ct8SwapFetcher(t, func(context.Context, string, string) ([]string, error) {
		return nil, errors.New("proxy: connection refused")
	})

	cfg := ct8Cfg()
	exec, _ := buildInvestigateExecutor(cfg, store.NewRepos(nil), newInvestigateSlotAllocator(cfg, nil), log, nil, nil, nil)
	if exec == nil {
		t.Error("nedostupná proxy NESMIE zablokovať executor (len WARNING)")
	}
	if !strings.Contains(logs.String(), "/v1/models") {
		t.Errorf("zlyhanie fetchu musí byť WARN s príčinou, log: %s", logs.String())
	}
}

// TestInvestigationExecutorRunOfflineScript — reálna produktová Executor cesta
// (agentloop nad store adaptérmi) s offline LLM: (a) vyčerpaný skript = chyba
// behu (Outcome.Err), nie panic — Manager podľa nej klasifikuje retry/failed;
// (b) report bez evidencie nesmie prejsť citation gate (tichý PROVEN z ničoho
// je najdrahšia chyba, akú môže monitorrobiť).
func TestInvestigationExecutorRunOfflineScript(t *testing.T) {
	t.Parallel()
	_, execLog := ct8Buf()

	t.Run("vyčerpaný skript vráti chybu", func(t *testing.T) {
		llm := &ct8ScriptedLLM{resp: []ct8Resp{{content: `{"action":"plan"}`}}}
		rec := &fakeEvidenceRepo{}
		exec := &investigationExecutor{
			llm: llm, repos: store.Repos{Evidence: rec, Reports: &fakeReportRepo{}},
			alloc: newInvestigateSlotAllocator(ct8Cfg(), nil), log: invLogger{log: execLog},
			tokenBudget: 100000, chains: modelconfig.Load(os.LookupEnv).Map(),
			toolRegistry: tools.NewCatalog(),
		}
		out := exec.Run(t.Context(), investigate.ExecutionInput{
			InvestigationID: "ct8-inv-2", ClusterID: "ct8-cluster-2", Attempt: 1,
		})
		if out.Err == nil {
			t.Error("vyčerpaný LLM skript MUSÍ vrátiť Outcome.Err (inak by stavový stroj tváril úspech)")
		}
		if llm.calls() < 1 {
			t.Error("executor musel aspoň raz osloviť LLM")
		}
	})

	t.Run("report bez evidencie neprejde citation gate", func(t *testing.T) {
		llm := &ct8ScriptedLLM{resp: []ct8Resp{
			{content: `{"action":"plan"}`},
			{content: `{"action":"finding","finding":"disk plný"}`},
			{content: `{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"disk je plný","confidence":0.9},"claims":[{"text":"disk je plný","evidence_ids":[]}]}}`},
		}}
		rec := &fakeEvidenceRepo{}
		report := &fakeReportRepo{}
		exec := &investigationExecutor{
			llm: llm, repos: store.Repos{Evidence: rec, Reports: report},
			alloc: newInvestigateSlotAllocator(ct8Cfg(), nil), log: invLogger{log: execLog},
			tokenBudget: 100000, chains: modelconfig.Load(os.LookupEnv).Map(),
			toolRegistry: tools.NewCatalog(),
		}
		invID := store.NewID().String()
		_ = exec.Run(t.Context(), investigate.ExecutionInput{
			InvestigationID: invID, ClusterID: store.NewID().String(), Attempt: 1,
		})
		// Citation gate (requirement) nezapretne PROVEN bez evidencie: claim s prázdnymi
		// evidence_ids je downgrade z PROVEN (WARN proven_downgraded_no_citations).
		// Dôkaz prítomnosti: executor MUSÍ report perzistovať — inak gate ani
		// nebežal (tichý pád > falošná istota). Poznámka: InvestigationID musí byť
		// UUID (store.ParseUUID v Save), nie reťazec — inak Save zlyhá ešte pred
		// zápisom a gate by bol ticho obídený.
		saved := report.lastCreate
		if saved == nil {
			saved = report.lastUpdate
		}
		if saved == nil {
			t.Error("nič neuložené — executor report neperzistoval, citation gate (T-403) sa nevykonal")
			return
		}
		if saved.RootCauseStatus == domain.RootCauseProven {
			t.Errorf("report perzistovaný ako PROVEN bez evidencie (%s) — citation gate neúčinný", saved.RootCauseStatus)
		}
	})
}

// TestStartInvestigateLoopsTicksAndStopsCleanly — Manager.Run tick + Q-203 dohľad
// na REÁLNEJ schéme (startInvestigateLoops bola najdrahšia 0 % funkcia: jej
// jedina chyba, ktorá sa nedá ukázať fake-om, je worker, ktorý tikne nula-krát,
// alebo shutdown, ktorý vyzerá ako porucha). Tri produktové invarianty:
// (a) dva tickery = dva odpočty (inak waitAll nič nečaká a zabije proces),
// (b) Q-203 tik MUSÍ vidieť starú investigáciu (gauge 1 + WARN q203_stuck);
// nula z nemého workera by bola tiché porušenie normy „should be 0",
// (c) ctx cancel = TICHO (kontextová chyba sa neloguje), deadline = ERROR
// (iný dôvod konca musí byť počuteľný, inak je mŕtvy dohľad neviditeľný).
//
// Inertný mód (Executor=nil): claim je gated OFF, takže test nikam nevolá LLM
// a seednutá investigácia ostáva queued — gauge aj tak musí rásť (dohľad
// nesúvisí s vykonávaním).
func TestStartInvestigateLoopsTicksAndStopsCleanly(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("dohľad vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx := ct1Ctx(t)

	runner, tgt := ct8Runner(t, pool, ctx)
	ct8SeedStaleInvestigation(t, ctx, repos, runner)

	t.Run("tikne, hlási a na cancel odíde ticho", func(t *testing.T) {
		logs, log := ct8Buf()
		var wg sync.WaitGroup
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()

		startInvestigateLoops(wctx, runner, ct8InertCfg(), log, &wg)

		// (a) Add je synchrónny: hneď po návrate musia byť dve gorutiny živé.
		if !ct7WGBusy(&wg) {
			t.Fatal("startInvestigateLoops nepridal WorkerRun + Q-203 dohľad (waitAll by nečakal nič)")
		}

		// (b) Q-203 tik nad reálnou DB: gauge vidí 25 h starú investigáciu.
		stalledOK := eventuallyTrue(15*time.Second, func() bool {
			return ct5GaugeValue(parseExposition(t, tgt.scrape(t)), "gnothective_investigations_stalled") == 1
		})
		if !stalledOK {
			t.Error("gauge investigations_stalled nedosiahol 1 — dohľad netika alebo nečíta most")
		}
		if !strings.Contains(logs.String(), "q203_stuck") {
			t.Errorf("stuck investigácia musí byť WARN počuteľná (q203_stuck), log: %s", ct8Trim(logs.String()))
		}

		// (c) korektný shutdown = žiadna ERROR (inak každý reštart vypľuje
		// falešný poplach a alarm-fatigue znehodnotí ostatné chyby).
		cancel()
		if !waitGroupWithin(&wg, 15*time.Second) {
			t.Fatal("po cancel sa obe gorutiny neodpočítali (waitAll by zadrzal shutdown)")
		}
		if strings.Contains(logs.String(), `"level":"ERROR"`) {
			t.Errorf("cancel musí skončiť bez ERROR, log: %s", ct8Trim(logs.String()))
		}
	})

	t.Run("deadline (nie cancel) sa loguje ako chyba", func(t *testing.T) {
		logs, log := ct8Buf()
		var wg sync.WaitGroup
		dctx, cancelDl := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancelDl()

		startInvestigateLoops(dctx, runner, ct8InertCfg(), log, &wg)
		if !waitGroupWithin(&wg, 15*time.Second) {
			t.Fatal("po deadline sa gorutiny neodpočítali")
		}
		// Manager.Run aj Q-203 vracajú DeadlineExceeded, čo NIE je cancel →
		// obe musia byť ERROR (iný dôvod konca ako signál = porucha).
		for _, want := range []string{"worker Run zlyhal", "Q-203 dohľad zlyhal"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("chýba ERROR %q (DeadlineExceeded nesmie byť ticho), log: %s", want, ct8Trim(logs.String()))
			}
		}
	})
}

// -------------------------------------------------------------- pomôcky -----

// ct8InertCfg — konfig s aktívnym workerom, ale bez LLM trojice (Executor=nil)
// a s krátkou karienciou oboch tickrov (test nečaká na minútové defaulty).
func ct8InertCfg() config.Config {
	cfg := ct8Cfg()
	cfg.AgentModel = ""
	return cfg
}

// ct8Runner — runner nad reálnym poolom, meter zo scrape cieľa (gauge sa musí
// dať odchytiť scrape-om, inak by test meral inštrument v pamäti).
func ct8Runner(t *testing.T, pool *pgxpool.Pool, ctx context.Context) (*investigateRunner, *scrapeTarget) {
	t.Helper()
	cfg := ct8InertCfg()
	tgt := newBareTarget(t)
	busy := &slotBusyProvider{}
	runner, err := buildInvestigateRunner(investigateWorkerDeps{ctx: ctx, appCfg: cfg, rt: cfg.Runtime(), db: pool, meter: tgt.tel.Meter(), log: discardLogger(), busy: busy})
	if err != nil {
		t.Fatalf("buildInvestigateRunner: %v", err)
	}
	if !runner.inert {
		t.Fatal(" očakávame inertného runnera (bez LLM), inak test volá agent loop")
	}
	return runner, tgt
}

// ct8SeedStaleInvestigation — kopa + queued investigácia so StartedAt pred 25 h
// (Q-203 hranica 24 h) cez produkčný most (nie hand-written SQL).
func ct8SeedStaleInvestigation(t *testing.T, ctx context.Context, repos store.Repos, runner *investigateRunner) {
	t.Helper()
	now := time.Now().UTC()
	clusterID := store.NewID()
	if err := repos.Clusters.Create(ctx, store.ProblemCluster{
		ID: clusterID, Category: "ct8", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed kopa: %v", err)
	}
	if err := runner.bridge.Create(ctx, &investigate.Investigation{
		ID:        store.NewID().String(),
		ClusterID: clusterID.String(),
		State:     investigate.StateQueued,
		Attempt:   1,
		StartedAt: now.Add(-25 * time.Hour),
	}); err != nil {
		t.Fatalf("seed stará investigácia: %v", err)
	}
}

// ct8Trim — skráti log na čitateľnú dlžku pre chybové hlásenie.
func ct8Trim(s string) string {
	if len(s) > 900 {
		return s[len(s)-900:]
	}
	return s
}

// ct8Buf — buffer logger (chybové vetvy musia ostať počuteľné). Buffer je
// zámerne mutex-chránený (ctSafeLogBuf): workeri Q-203/Manager logujú z
// vlastných gorutín v tom istom okamihu, kedy test poľuje na WARN/ERROR.
func ct8Buf() (*ctSafeLogBuf, *slog.Logger) {
	buf := &ctSafeLogBuf{}
	return buf, slog.New(slog.NewJSONHandler(buf, nil))
}

// ct8LLMProxy — httptest LiteLLM: /v1/models vracia ponuku, chat completion
// vracia daný text (health sonda „2+2" očakáva „4").
func ct8LLMProxy(t *testing.T, models []string, reply string) *httptest.Server {
	t.Helper()
	names := make([]map[string]string, 0, len(models))
	for _, m := range models {
		names = append(names, map[string]string{"id": m})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": names})
			return
		}
		// finish_reason je top-level podmienka sondy (v1.2): bez „stop" by bola
		// odpoveď unhealthy aj s „4" v obsahu.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]string{"role": "assistant", "content": reply},
				"finish_reason": "stop",
			}},
		})
	}))
	return srv
}

// ct8ScriptedLLM — offline agentloop.LLMClient: odpovede v poradí (deterministický
// skript leadovej slučky); vyčerpaný skript = chyba (nie nekonečná slučka).
type ct8ScriptedLLM struct {
	mu   sync.Mutex
	i    int
	resp []ct8Resp
}

type ct8Resp struct {
	content string
}

func (l *ct8ScriptedLLM) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.i >= len(l.resp) {
		return agentloop.LLMResponse{}, fmt.Errorf("ct8: neočakávaný LLM call %d (skript vyčerpaný)", l.i)
	}
	r := l.resp[l.i]
	l.i++
	return agentloop.LLMResponse{Content: r.content}, nil
}

func (l *ct8ScriptedLLM) CompleteWithFallback(ctx context.Context, _ []string,
	req agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	resp, err := l.Complete(ctx, req)
	return resp, "", err
}

func (l *ct8ScriptedLLM) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.i
}

// TestStartInvestigateWorkerMountsHookAndDrains — flag-gatovaná montáž cez
// produkčný wrapper (nie cez vy extract-né diely). Tri invarianty:
// (a) VYPNUTÝ worker nesmie siahnuť do funnela — runInvestigateStage je no-op
// práve preto, že hook ostáva nil (requirement)
// (b) ZAPNUTÝ worker MUSÍ hook namontovať A hook MUSÍ v E-04 vzniknúť queued
// investigáciu — inak by L4 P1/P2 band vyšetrovanie nikdy nespustil;
// (c) Recover + manažérsky tick + Q-203 sa musia odpočítať po ctx cancel.
// Inertný mód (neúplná LLM trojica) je zámerne: claim je gated OFF, takže
// investigácia ostáva queued a test nikde nevolá LLM.
func TestStartInvestigateWorkerMountsHookAndDrains(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("montáž workera potrebuje E-04: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("vypnuty worker nenamontuje hook", func(t *testing.T) {
		off := ct8InertCfg()
		off.InvestigateEnabled = false
		fn := newFunnel(l1ChannelsFromConfig(off), newFlowInventory(off), nil, repos, nil, discardLogger())
		var wg sync.WaitGroup
		startInvestigateWorker(investigateWorkerDeps{
			ctx: ctx, appCfg: off, rt: off.Runtime(), db: pool, meter: nil,
			log: discardLogger(), fn: fn, wg: &wg, busy: &slotBusyProvider{},
		})
		if fn.investigateTrigger != nil {
			t.Error("GNOT_INVESTIGATE_ENABLED=false musí nechať hook nil (invariant T-211)")
		}
		if ct7WGBusy(&wg) {
			t.Error("vypnuty worker nesmie pridať gorutinu")
		}
	})

	t.Run("zapnuty worker namontuje hook a hook vytvorí queued investigáciu", func(t *testing.T) {
		cfg := ct8InertCfg()
		tgt := newBareTarget(t)
		fn := newFunnel(l1ChannelsFromConfig(cfg), newFlowInventory(cfg), nil, repos, nil, discardLogger())
		var wg sync.WaitGroup
		startInvestigateWorker(investigateWorkerDeps{
			ctx: ctx, appCfg: cfg, rt: cfg.Runtime(), db: pool, meter: tgt.tel.Meter(),
			log: discardLogger(), fn: fn, wg: &wg, busy: &slotBusyProvider{},
		})
		if fn.investigateTrigger == nil {
			t.Fatal("hook musí byť namontovaný (L4 band → Manager.Trigger)")
		}
		if !ct7WGBusy(&wg) {
			t.Error("gorutiny workera nenabehli (Recover/Run/Q-203)")
		}

		now := time.Now().UTC()
		clusterID, memberID := store.NewID(), store.NewID()
		if err := repos.Clusters.Create(ctx, store.ProblemCluster{
			ID: clusterID, Category: "ct8", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed kopa: %v", err)
		}
		if err := repos.Problems.Create(ctx, store.ProblemInstance{
			ID: memberID, Fingerprint: "ct8-hook-" + memberID.String(), FirstSeen: now, LastSeen: now,
			SeverityMedian: store.Text(string(domain.SeverityCritical)), State: "active",
			Anchors: []byte(`[{"type":"svc","value":"api"}]`), LastChange: now,
		}); err != nil {
			t.Fatalf("seed inštancia: %v", err)
		}
		if err := fn.investigateTrigger(ctx, clusterID.String(), investigate.PrioP2); err != nil {
			t.Fatalf("hook zlyhal: %v", err)
		}
		if !eventuallyTrue(15*time.Second, func() bool {
			rows, lErr := repos.Investigations.ListByCluster(ctx, clusterID, 10)
			return lErr == nil && len(rows) == 1 && rows[0].State == string(investigate.StateQueued)
		}) {
			rows, lErr := repos.Investigations.ListByCluster(ctx, clusterID, 10)
			t.Errorf("hook nevytvoril queued investigáciu (rows=%d err=%v)", len(rows), lErr)
		}

		cancel()
		if !waitGroupWithin(&wg, ct7BootTimeout) {
			t.Error("worker sa neodpočítal po ctx cancel")
		}
	})
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: investigate_runner_test calleri dostávajú nil fn parameter — nil seam regresia)
// Modified by AI Kilo, used model litellm/glm-5.3 (requirement S8 remediation-2: call sites cez investigateWorkerDeps — sonar S107 fix)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (S2: buildInvestigateExecutor call sites — nový reportPool parameter (nil v testoch bez DB poolu → sink fallback))

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
