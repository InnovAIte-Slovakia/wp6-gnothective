package main

// Investigate worker — kompozičný koreň stavového stroja requirement nad
// reálnym Postgres. Only wiring + adaptéry: Manager/TriggerPolicy/Metrics/
// Q203 sú ČISTÉ core/telemetry seam-y, tu sa skladajú nad store bridge.
//
// Vrstvenie §4.5: cmd/gnothective je jediné miesto, kde core
// investigate (bez store) stretne store bridge a otel meter — rovnaký vzor
// ako funnel (core/triage ↔ store) a newBusinessMetrics (telemetry ↔ meter).
//
// Inertný mód (frozen spec): worker je VYPNUTÝ defaultom (GNOT_INVESTIGATE_-
// ENABLED=false). Keď je povolený (dispatch F, requirement wiring): Executor =
// agent loop (agentloop), pokiaľ je LLM konfigurácia kompletná (meno
// premenných LITELLM_BASE_URL / GNOT_LITELLM_KEY / GNOT_AGENT_MODEL — hodnoty
// sa nikdy nevypisujú). Pri neúplnej LLM konfigurácii ostáva Executor=nil →
// claim queued gated OFF (Manager.processDue), Recover-drvený requeue a Q-203
// bežia ďalej — inertné a stall-safe (D4), žiadne plané pokusy.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// errFmtTelemetryCounter — fmt vzor chyby registrácie lokálneho počítadla
// investigate workera. Zrkadlí telemetry.errFmtCounter (package telemetry ju
// nemôže vyexportovať bez rozšírenia API; ten istý text je tu preto zámerne
// zopakovaný ako jedna konštanta namiesto dvoch literálov) — sonar S1192, #89.
const errFmtTelemetryCounter = "telemetry: counter %s: %w"

// investigateMetrics — adaptér investigate.MetricsRecorder na reálne otel
// inštrumenty (frozen spec requirement „reuse gnothective_investigations_total/
// failed_total"). created→Traffic, failed→Errors; terminal je no-op (§2.8
// nemá dedikovaný counter pre úspešnú termináciu — dokumentovaný gap, requirement).
// Stalled gauge je atomic Int64 + async observable gauge (rovnaký režim ako
// deps_state/queue_depth: telemetry.RegisterGauge callback, nie priama
// observácia).
type investigateMetrics struct {
	total   metric.Int64Counter
	failed  metric.Int64Counter
	stalled atomic.Int64
}

// newInvestigateMetrics —_counter-y created/failed; stalled gauge sa
// nessleduje cez registerStalledGauge (async observable). meter nil → no-op
// adaptér bez counterov (IncInvestigation guarduje nil inštrument).
func newInvestigateMetrics(meter metric.Meter) (*investigateMetrics, error) {
	m := &investigateMetrics{}
	if meter == nil {
		return m, nil
	}
	cnt := func(name, desc string) (metric.Int64Counter, error) {
		return meter.Int64Counter(name, metric.WithDescription(desc))
	}
	var err error
	if m.total, err = cnt(telemetry.MetricInvestigationsTotal,
		"Number of started investigations (workers traffic golden signal)"); err != nil {
		return nil, fmt.Errorf(errFmtTelemetryCounter, telemetry.MetricInvestigationsTotal, err)
	}
	if m.failed, err = cnt(telemetry.MetricInvestigationsFailedTotal,
		"Number of failed investigations (workers errors golden signal)"); err != nil {
		return nil, fmt.Errorf(errFmtTelemetryCounter, telemetry.MetricInvestigationsFailedTotal, err)
	}
	return m, nil
}

// IncInvestigation — created→investigations_total, failed→investigations_
// failed_total, terminal→no-op (frozen: reuse dvoch counterov). fire-and-
// forget bez ctx (seam IncInvestigation ctx nemá → background).
func (m *investigateMetrics) IncInvestigation(kind string) {
	if m == nil {
		return
	}
	switch kind {
	case investigate.KindCreated:
		if m.total != nil {
			m.total.Add(context.Background(), 1)
		}
	case investigate.KindFailed:
		if m.failed != nil {
			m.failed.Add(context.Background(), 1)
		}
	case investigate.KindTerminal:
		// §2.8 nemá dedikovaný counter pre úspešnú termináciu (frozen spec:
		// reuse iba dvoch vyššie) → no-op. requirement doplní obsah (reportowanej
		// investigácie), bez zmeny tohto seamu.
	}
}

// SetNonTerminalStalledGauge — uloží aktuálny počet zaseknutých (>24 h) do
// atomiku; async observable gauge callback ju načíta (thread-safe, callback
// beží v metric-čítacom vlákne, nie v workeri).
func (m *investigateMetrics) SetNonTerminalStalledGauge(count int) {
	if m == nil {
		return
	}
	m.stalled.Store(int64(count))
}

// registerStalledGauge — async observable gauge gnothective_investigations_
// stalled (Q-203: norma „should be 0"). meter nil → nil, nil (worker default
// OFF, gauge sa montuje len keď beží).
func (m *investigateMetrics) registerStalledGauge(meter metric.Meter) (metric.Registration, error) {
	if meter == nil {
		return nil, nil
	}
	return telemetry.RegisterGauge(meter, telemetry.MetricInvestigationsStalled,
		"Number of non-terminal investigations older than 24 h (the norm is should-be-0)",
		func(context.Context) ([]telemetry.GaugeSample, error) {
			return []telemetry.GaugeSample{{Value: float64(m.stalled.Load())}}, nil
		})
}

// antiRedundancyPolicy — TriggerPolicy adaptér obaľujúci triage.AntiRedundancyGate
// (frozen spec requirement „TriggerPolicy seam, adapter prilepí triage.AntiRedundancyGate").
// Hist číta z investigate.Investigations.ListByCluster (údaj, nie balík —
// triage neimportuje investigate).
//
// GAP (dokumentovaný, decision record pending): CurrentSeverityState NIE je v
// tomto kroku dostupný — dáta pre esc(a)/(b) (Median24hDelta, InstanceSeverity,
// SeverityMedian, TopSeverity1h, HasObsLast1h) sa ešte neskladajú, preto cur
// zostáva PRÁZDNY a escalated(cur) === FALSE: mediána-delta = 0 + neznáme
// severita → (a) aj (b) vyhodnotené false. Gate teda redukuje na (1) InProgress
// ak beží ne-terminálna práca, (2) Suppress (recidíva <12 h bez eskalácie),
// (4) AllowNew. InProgress/Suppress semantika zostáva zachovaná; duplicate guard
// v Manager.Trigger (ListByCluster non-terminal → *ErrInvestigationInProgress)
// je vždy aktívny, takže politika je doplnková, nie redundantná.
type antiRedundancyPolicy struct {
	now  func() time.Time
	invs investigate.Investigations
}

// newAntiRedundancyPolicy — now nil → time.Now (obrana, nie wall-clock-fix).
func newAntiRedundancyPolicy(invs investigate.Investigations, now func() time.Time) *antiRedundancyPolicy {
	if now == nil {
		now = time.Now
	}
	return &antiRedundancyPolicy{invs: invs, now: now}
}

// Allow — TriggerPolicy.Allow: (a)/(b) sú false (GAP vyššie), preto gate =
// pure hist-driven (InProgress/Suppress/AllowNew). Chyba čítania hist →
// AllowNew (Manager duplicate guard je authoritatívny a pri skutočnej
// duplicitProduci vráti ErrInvestigationInProgress), nie tiché blokovanie.
func (p *antiRedundancyPolicy) Allow(_ context.Context, clusterID string) investigate.TriggerDecision {
	cur := triage.CurrentSeverityState{} // (a)/(b) false — viď GAP vyššie
	hist := coreInvestigationsToRefs(p.investigationHistory(clusterID))
	dec := triage.AntiRedundancyGate(p.now(), cur, hist)
	switch {
	case dec.IsInProgress():
		e := dec.InProgressError()
		return investigate.TriggerDecision{
			Allow: false,
			InProgress: &investigate.ErrInvestigationInProgress{
				InvestigationID: e.InvestigationID,
				RetryAfter:      e.RetryAfter,
			},
		}
	case dec.IsSuppress():
		return investigate.TriggerDecision{Allow: false}
	default: // AllowNew (vrátane prázdnej hist)
		return investigate.TriggerDecision{Allow: true}
	}
}

// investigationHistory — investigácie klastra pre gate (ListByCluster). Nil
// vstup (nil Investigations) → prázdna hist; chyba čítania → prázdna hist
// (AllowNew, pozri Allow).
func (p *antiRedundancyPolicy) investigationHistory(clusterID string) []*investigate.Investigation {
	if p == nil || p.invs == nil {
		return nil
	}
	invs, err := p.invs.ListByCluster(context.Background(), clusterID)
	if err != nil {
		return nil
	}
	return invs
}

// coreInvestigationsToRefs — core investigate.Investigation row → triage
// InvestigationRef (hodnotový údaj, nie balík). State conversion je priama:
// oba typy sú DB CHECK 000005 lowercase reťazce.
func coreInvestigationsToRefs(invs []*investigate.Investigation) []triage.InvestigationRef {
	out := make([]triage.InvestigationRef, 0, len(invs))
	for _, inv := range invs {
		if inv == nil {
			continue
		}
		out = append(out, triage.InvestigationRef{
			ID:         inv.ID,
			State:      triage.InvestigationState(inv.State),
			StartedAt:  inv.StartedAt,
			FinishedAt: inv.FinishedAt,
			// LastActivity zámerne zero: core Investigation row ho nenesie
			// (len StartedAt/FinishedAt). retryAfterFor potom kotví na
			// StartedAt (konzervatívne — nepodceňuje 12 h okno).
		})
	}
	return out
}

// invLogger — adaptér slog.Logger → investigate.Logger (map[string]any kv).
// Manager/Q203 volajú Info/Warn/Error(msg, kv); tu sa kv rozbalí do slog args.
type invLogger struct{ log *slog.Logger }

func (l invLogger) Info(msg string, kv map[string]any)  { l.log.Info(msg, kvToArgs(kv)...) }
func (l invLogger) Warn(msg string, kv map[string]any)  { l.log.Warn(msg, kvToArgs(kv)...) }
func (l invLogger) Error(msg string, kv map[string]any) { l.log.Error(msg, kvToArgs(kv)...) }

func kvToArgs(kv map[string]any) []any {
	args := make([]any, 0, len(kv)*2)
	for k, v := range kv {
		args = append(args, k, v)
	}
	return args
}

// startInvestigateWorker — naštartuje stavový stroj requirement nad reálnym Postgres
// (store bridge) a vkladá funnel.investigateTrigger hook. FLAG-GATED:
// GNOT_INVESTIGATE_ENABLED default false → worker NIE je spustený (inertný mód:
// neinjektuje hook, nepridá gorutinu; frozen spec execution claims gated OFF).
//
// Keď je worker povolený:
//   - zloží investigate.Manager (bridge = Investigations+Events; Executor =
//     agent loop keď je LLM konfigurácia kompletná, inak nil → claim queued
//     gated OFF, Recover-drvený requeue ostáva aktívny),
//     TriggerPolicy = antiRedundancyPolicy (requirement), Metrics = investigateMetrics
//     SlotAllocator veľkosť = rt.MaxConcurrent (requirement slider), gauge
//     agent_slots_busy, StallClassifier = DefaultStallClassifier (requirement)
//     DLQSink = store adapter (requirement), OnClosed = excerpt materializácia (requirement)
//   - WARN-uje raz keď je Executor=nil (LLM konfigurácia neúplná, D4);
//   - injektuje funnel.investigateTrigger (= Manager.Trigger wrapper);
//   - spustí tri gorutiny odpočítané wg: Recover (obnova po restarte),
//     Manager.Run (30 s tick), Q203.Run (60 s dohľad zaseknutých >24 h).
//
// investigateWorkerDeps — vstupy investigate workera (requirement) v jednom celku
// konfigurácia behu (appCfg + runtime slider rt), perzistencia (db), metriky
// (meter), logger a dve väzby na kompozičný koreň (fn = funnel pre
// investigateTrigger hook, wg = odpočet gorutín, busy = producent
// agent_slots_busy gauge). Zoskupenie je čisto signatúrová konsolidácia
// (sonar S107: >7 parametrov) — tie isté hodnoty, tie isté zdroje, poradie
// vedľajších efektov nezmenené.
type investigateWorkerDeps struct {
	ctx    context.Context
	appCfg config.Config
	rt     *config.RuntimeConfig
	db     store.DB
	meter  metric.Meter
	// metrics — ZDIEĽANÉ business inštrumenty z newBusinessMetrics (serve);
	// notify adaptéry ich len konzumujú (review finding F3, #230: jediný registračný
	// bod notify metrík je telemetry.newNotifyInstruments). nil (testy) =
	// no-op metriky, worker beží ďalej.
	metrics *telemetry.Metrics
	log     *slog.Logger
	fn      *funnel
	wg      *sync.WaitGroup
	busy    *slotBusyProvider
	// gate — maintenance prepínač (requirement #47): keď enabled, investigateTrigger
	// hook je no-op (pauza agentov). inv — zdieľaný nosič Managera pre API seam.
	gate *maintenanceGate
	inv  *investigateHolder
	// report — review finding S-M2 (AK-2): ZHODNÁ inštancia signálu
	// perzistencie reportov ako v healthStatusAdapteri (serve ju raz postaví) —
	// worker zapisuje zlyhania, healthz ich číta. nil (testy) → len WARN.
	report *reportPersistenceSignal
}

func startInvestigateWorker(d investigateWorkerDeps) {
	ctx, appCfg, log := d.ctx, d.appCfg, d.log
	fn, wg := d.fn, d.wg
	gate, invHolder := d.gate, d.inv
	if log == nil {
		log = slog.Default()
	}
	if !appCfg.InvestigateEnabled {
		// default: worker vypnutý. Žiadna gorutina, žiadny hook —
		// funnel.investigateTrigger ostáva nil ⇒ runInvestigateStage no-op.
		// Holder ostáva prázdny ⇒ InvestigationActions seam bude nil (404).
		log.Info("investigate worker disabled (GNOT_INVESTIGATE_ENABLED=false); inertný mód")
		return
	}
	runner, err := buildInvestigateRunner(d)
	if err != nil {
		return // chyba už zalogovaná v buildInvestigateRunner
	}
	// Zdieľaj zostaveného Managera s kompozičným koreňom (API seam, requirement #47).
	if invHolder != nil {
		invHolder.set(runner.mgr, runner.bridge)
	}
	// WARN-uje raz keď Executor=nil: LLM konfigurácia neúplná (D4 inertný mód,
	// requirement 309 doplní model config) → claim queued gated OFF, Recover beží.
	if runner.inert {
		log.Warn("investigate: LLM konfigurácia neúplná → Executor=nil, execution claims inertné; Recover-drvený requeue beží")
	}

	// hook: funnel spustí vyšetrovanie cez Manager.Trigger (duplicate guard
	// vo vnútri, preto wrapper vracia len chybu na log).
	fn.investigateTrigger = func(tctx context.Context, clusterID string, priority investigate.Priority) error {
		if gate != nil && gate.Enabled() {
			return nil // requirement #47 maintenance gate: pauza — nové clustre sa neodôvodňujú
		}
		_, err := runner.mgr.Trigger(tctx, clusterID, investigate.WithPriority(priority))
		return err
	}

	// Recover — obnova po (re)štarte z eventov (kill-9 bezpečné).
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := runner.mgr.Recover(ctx); err != nil && ctx.Err() == nil {
			telemetry.LogError(ctx, log, "investigate: obnova Recover zlyhala", err)
		}
	}()

	// requirement #47: zdieľaný maintenance gate (ten istý prepínač čo ingest/funnel)
	// pre claim-loop pauzu agentov — nastavený SKÔR než startInvestigateLoops
	// nabehne worker gorutinu (rovnaký dôvod ako main.go:660 funnel assignment).
	runner.gate = gate

	startInvestigateLoops(ctx, runner, appCfg, log, wg)
}

// investigateRunner — spojené závislosti pre worker gorutiny (Manager Run +
// Q-203 dohľad zdieľajú bridge a recorder; extrahované kvôli funlen limitu).
type investigateRunner struct {
	mgr     *investigate.Manager
	bridge  *store.InvestigationBridge
	metrics *investigateMetrics
	inert   bool // Executor=nil: LLM konfigurácia neúplná (D4), claim gated OFF
	// gate — maintenance prepínač (requirement #47): nastaví ho startInvestigateWorker
	// pred štartom gorutín a číta ho Options.ClaimGate closure (per-tick pause
	// seam priamo v Manager.Run), aby queued investigácie neboli claimnuté/
	// vykonané kým trvá maintenance pauza (frozen-spec D5).
	gate *maintenanceGate
}

// investigateHolder — zdieľaný nosič investigate.Manager + jeho Investigations
// portu (bridge). Worker ho naplní po zostavení Managera (startInvestigateWorker),
// kompozičný koreň ho číta pri montáži API servera (newReadAPIServer) pre
// InvestigationActions seam (requirement #47). Pointer = tá istá inštancia pre writera
// aj čitateľa; mutex = bezpečný proti budúcemu paralelnému čítaniu.
type investigateHolder struct {
	mu   sync.Mutex
	mgr  *investigate.Manager
	invs investigate.Investigations
}

func newInvestigateHolder() *investigateHolder { return &investigateHolder{} }

// set — naplní držiac lock (worker → kompozičný koreň, single writer).
func (h *investigateHolder) set(mgr *investigate.Manager, invs investigate.Investigations) {
	h.mu.Lock()
	h.mgr, h.invs = mgr, invs
	h.mu.Unlock()
}

// manager — čítaj Manager pre API seam (nil keď worker nenabehol: env vypnutý).
func (h *investigateHolder) manager() *investigate.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mgr
}

// investigations — čítaj Investigations port (bridge) pre anti-redundancy históriu.
func (h *investigateHolder) investigations() investigate.Investigations {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.invs
}

// buildInvestigateRunner — metriky + bridge + Manager (chyby zaloguje a
// vráti, worker sa nespustí). busy je provider pre gauge agent_slots_busy
// (requirement): keď Executor = agent loop, dodá producenta (alloc.BusySlots)
// meter nil (test) → provider ostáva prázdny (gauge číta 0).
// buildInvestigateRunner — metriky + bridge + Manager (chyby zaloguje a
// vráti, worker sa nespustí). busy je provider pre gauge agent_slots_busy
// (requirement): keď Executor = agent loop, dodá producenta (alloc.BusySlots)
// meter nil (test) → provider ostáva prázdny → gauge číta 0 (kontrakt).
//
// fn — kompozičný koreň (funnel), z ktorého sa číta fast-path registrátor
// (requirement S3): known-critical klastre z funnel fast-path lookupu sa predajú do
// notify tier wiring (knownPattern seam → tierInputFor.KnownCriticalPattern).
// nil fn (testy) → knownPattern nil → byte-identické správanie s hardcoded
// false. Rozsah: investigateWorkerDeps (S107 fix — 8. parameter fn balený
// do structu, rovnaký vzor ako #89 pre startInvestigateWorker; sondy fn.
// investigateTrigger hook).
// newVerdictMetrics — requirement #53 (D1): business metriky pre kvórum verdikty
// z toho istého metra ako newBusinessMetrics (shared inštrumenty, §2.8
// idempotencia). meter nil (test) → nil metriky → no-op recorder; chyba
// metrík worker neblokuje (verdikty sú nekritická observabilita, len
// meranie vypne). Extrahované z buildInvestigateRunner (funlen, requirement S6).
func newVerdictMetrics(ctx context.Context, meter metric.Meter, log *slog.Logger) *telemetry.Metrics {
	if meter == nil {
		return nil
	}
	vm, err := telemetry.NewMetrics(meter)
	if err != nil {
		telemetry.LogError(ctx, log, "investigate: business metriky pre verdikty zlyhali — meranie vypnuté", err)
		return nil
	}
	return vm
}

func buildInvestigateRunner(d investigateWorkerDeps) (*investigateRunner, error) {
	metrics, err := newInvestigateMetrics(d.meter)
	if err != nil {
		telemetry.LogError(d.ctx, d.log, "investigate: metriky zlyhali — worker nespustený", err)
		return nil, err
	}
	if _, err := metrics.registerStalledGauge(d.meter); err != nil {
		telemetry.LogError(d.ctx, d.log, "investigate: gauge investigations_stalled zlyhala", err)
		return nil, err
	}
	bridge := store.NewInvestigationBridge(d.db)
	repos := store.NewRepos(d.db)
	alloc := newInvestigateSlotAllocator(d.appCfg, d.rt)
	// S2: report sink potrebuje tx-kapacitu (report riadok + E-06
	// hypotézy v jednej tx). store.DB je interface a store txBeginner
	// neexportuje — berieme konkrétny *pgxpool.Pool (produkčná hodnota d.db =
	// env.pool, main.go:443); testovacie wiringy bez poolu → nil → sink
	// fallback (report + hypotézy netransakčne, WARN raz).
	reportPool, _ := d.db.(*pgxpool.Pool)
	// agent_slots_busy gauge (requirement): jediný registračný bod je
	// registerSaturationGauges (saturation.go, serve fáza); tu len dodáme
	// producenta (alloc.BusySlots) do providera, ktorý gauge číta. d.meter
	// nil (test) → provider ostáva prázdny → gauge číta 0 (kontrakt).
	// requirement #53 (D1): business metriky pre kvórum verdikty z toho istého metra
	// ako newBusinessMetrics (shared inštrumenty, §2.8 idempotencia). d.meter nil
	// (test) → nil metriky → no-op recorder; chyba metrík worker neblokuje
	// (verdikty sú nekritická observabilita, len meranie vypne).
	verdictMetrics := newVerdictMetrics(d.ctx, d.meter, d.log)
	exec, healthProbe := buildInvestigateExecutor(d.appCfg, repos, alloc, d.log, verdictMetrics, reportPool, d.report)
	if exec != nil {
		d.busy.set(alloc.BusySlots)
	}
	// requirement: notifikačný routing na close hooku. Dispatcher je
	// nil-safe — config chyba (zlý CSV vlastníkov) sa reportuje pri štarte,
	// nie ticho zahodí; nil dispatcher = WARN v hooku, nič nepadne.
	notifyDisp, err := buildNotifyDispatcher(d.appCfg, repos, d.metrics, invLogger{d.log})
	if err != nil {
		telemetry.LogError(d.ctx, d.log, "notify: dispatcher sa nepodarilo zostaviť — routing vypnutý", err)
		notifyDisp = nil
	}
	// requirement OnClosed hook reťazenie: materializácia excerptov (requirement) +
	// notifikačný routing (requirement). Obe best-effort, poradie materializácia →
	// notify (report.json musí byť self-contained pred routingom).
	// requirement: tier engine beží v tom istom hooku PARALELNE s routingom (ADR D1)
	// a terminálne stavy dostávajú vlastný OnTerminal hook (ADR D6).
	tier := buildTierWiring(d.appCfg, repos, d.metrics, nil, invLogger{d.log})
	// requirement S3/S4: fast-path seams (knownPattern + emit-at-birth/TTFA) —
	// extrahované do fastpath.go (funlen); nil d.fn → seams nil → regresia nula.
	wireFastPathSeams(tier, d.fn, verdictMetrics, invLogger{d.log})
	// review finding S5: selektívna retencia plných payloadov beží ZA
	// materializáciou (excerpts musia vidieť plné raw_result) a PRED notify
	// (routing nepotrebuje plné payloady). Best-effort — stavový stroj sa
	// downsizeom nemení.
	onClosed := chainOnClosed(
		onClosedMaterialize(repos, invLogger{d.log}),                            // requirement
		onClosedMemoryRetention(repos, d.metrics, invLogger{d.log}),             // #254 S5/S6
		notifyOnClosed(notifyLoader(repos), notifyDisp, tier, invLogger{d.log}), // requirements
	)
	onTerminal := chainOnTerminal(
		notifyOnTerminal(notifyLoader(repos), tier, invLogger{d.log}), // requirement D6
	)
	// runner sa vytvorí SKÔR než Manager, aby ClaimGate closure mohla čítať
	// runner.gate (startInvestigateWorker ho nastaví pred štartom Run gorutiny —
	// write-before-goroutine = race-safe; requirement #47).
	runner := &investigateRunner{bridge: bridge, metrics: metrics, inert: exec == nil}
	mgr := investigate.NewManager(investigate.Options{
		Investigations:  bridge,
		Events:          bridge,
		Executor:        exec,
		StallClassifier: investigate.DefaultStallClassifier{}, // requirement
		// requirement S3: 2+2 health-probe gate pre claim llm_unavailable investigácií
		// (§2.3b 3c, requirement skipClaimForLLMHealth). nil/inert → always-true default.
		LLMHealthProbe: healthProbe,
		TriggerPolicy:  newAntiRedundancyPolicy(bridge, time.Now),
		Metrics:        metrics,
		TickerInterval: d.appCfg.InvestigateTick,
		Logger:         invLogger{d.log},
		// review finding: strop súbežných investigácií = ten istý runtime slider ako
		// SlotAllocator (requirement). rt nil (test/inert) → statický appCfg.MaxConcurrent
		// hodnota < 1 → 1; nezapojené (nil) by nechalo Manager sériový (AK-2).
		MaxConcurrent: newInvestigateMaxConcurrent(d.appCfg, d.rt),
		DLQSink:       &dlqSinkAdapter{repo: repos.DeadLetters}, // requirement
		// requirement (#176): admin requeue DLQ — čítanie riadku + UpdateAttempts
		// (riadok po requeue ostáva; issue NON-goal auto-Delete).
		DeadLetters: &deadLetterStoreAdapter{repo: repos.DeadLetters},
		OnClosed:    onClosed,   // requirement materializácia + requirement notify
		OnTerminal:  onTerminal, // requirement D6: failed alert / stalled deferred
		// requirement #47: maintenance gate (pauza agentov) — per-tick claim-seam
		// konzultovaný v Manager.Run pred každým tickom (nie len pri vstupe do
		// Run ako pôvodný cmd wrapper: ten bežal do d.ctx.Done a runtime prepínač
		// pauzu nevedel aplikovať, D-V3). Nil gate → vždy false (claim beží;
		// zero behavior change, kill-9 bezpečné).
		ClaimGate: func() bool { return runner.gate != nil && runner.gate.Enabled() },
	})
	runner.mgr = mgr
	return runner, nil
}

// startInvestigateLoops — manažérsky tick + Q-203 dohľad (extrahované kvôli
// funlen limitu).
func startInvestigateLoops(ctx context.Context, runner *investigateRunner,
	appCfg config.Config, log *slog.Logger, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Manager.Run je blokovací core-tick; claim-pauza (maintenance gate) je
		// teraz per-tick seam priamo v Run (Options.ClaimGate, requirement #47), takže
		// runtime prepínač pauzu aplikuje v každom ticku — pôvodný wrapper tu
		// gate konzultoval len pri vstupe a bežal do ctx.Done, preto runtime
		// toggling pauzu nevedel nasadiť (D-V3). processDue: requeue due stalled,
		// claim queued = inertný kým Executor=nil (D4); keď Executor = agent loop,
		// claim aktívny (gate otvorený).
		if err := runner.mgr.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			telemetry.LogError(ctx, log, "investigate: worker Run zlyhal", err)
		}
	}()
	q203 := investigate.NewQ203Checker(investigate.Q203Options{
		Investigations: runner.bridge,
		Recorder:       runner.metrics,
		Logger:         invLogger{log},
		Now:            time.Now,
		StaleAfter:     investigate.DefaultQ203StaleAfter,
		Interval:       appCfg.Q203Tick,
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := q203.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			telemetry.LogError(ctx, log, "investigate: Q-203 dohľad zlyhal", err)
		}
	}()
}

// newInvestigateSlotAllocator — SlotAllocator (requirement): veľkosť číta per
// operáciu z rt.MaxConcurrent() (zdieľaný slider, AK „runtime meniteľný");
// keď rt je nil (test/inert), padne na statický appCfg.MaxConcurrent.
func newInvestigateSlotAllocator(appCfg config.Config, rt *config.RuntimeConfig) *investigate.SlotAllocator {
	if rt != nil {
		return investigate.NewSlotAllocator(rt.MaxConcurrent)
	}
	return investigate.NewSlotAllocator(func() int {
		if appCfg.MaxConcurrent <= 0 {
			return 1
		}
		return appCfg.MaxConcurrent
	})
}

// newInvestigateMaxConcurrent — review finding: strop súbežných investigácií z
// toho istého slidera ako SlotAllocator (requirement). rt != nil → live
// rt.MaxConcurrent (runtime meniteľný); rt nil (test/inert) → statický
// appCfg.MaxConcurrent; hodnota < 1 → 1 (rovnaký zero-guard ako
// newInvestigateSlotAllocator — Manager nikdy neostane bez slotu).
func newInvestigateMaxConcurrent(appCfg config.Config, rt *config.RuntimeConfig) func() int {
	if rt != nil {
		return rt.MaxConcurrent
	}
	return func() int {
		if appCfg.MaxConcurrent <= 0 {
			return 1
		}
		return appCfg.MaxConcurrent
	}
}

// llmHealthProbeBudget — horná hranica health-probe gate cyklu (lead reťaz) AJ
// v1/models fetchu (requirement IN-SCOPE #2). Nie je normatívna konštanta (frozen
// spec špecifikuje len tvar sondy, nie jej celkový čas); rezerva pre sequential
// fetch + probe oboch členov lead reťaze.
const llmHealthProbeBudget = 45 * time.Second

// modelsFetcher — fetch dostupných model-id z LiteLLM /v1/models. Injectable
// seam (default = modelconfig.FetchAvailableModels): unit testy ho prepíšu
// httptest mockom proxy, aby bežali OFFLINE bez živého LLM (env mená, žiadne
// hodnoty kľúčov).
type modelsFetcher func(ctx context.Context, baseURL, apiKey string) ([]string, error)

// chainModelsFetcher — defaultný fetcher pre /v1/models validáciu (requirement
// IN-SCOPE #2). Balík-level premenná = inject seam pre unit testy (offline
// httptest mock). Produkcia používa modelconfig.FetchAvailableModels (reálny
// GET s configured kľúčom).
var chainModelsFetcher modelsFetcher = modelconfig.FetchAvailableModels

// validateChainModelsAgainstProxy — requirement IN-SCOPE #2: fetch /v1/models ONCE s
// configured kľúčom + validácia VŠETKÝCH členov reťazí prítomných v ponuke.
// Presný split per frozen spec:
//   - fetch ZLYHÁ (proxy nedostupná/401/timeout) → (blocked=false, fetchFailed=
//     true): NEblokuj štart, caller zaloguje WARNING (LLM down už stalluje
//     investigácie per dizajn; služba musí bežať pre API/ingest).
//   - fetch USPEJE + neznámy model → (blocked=true, fetchFailed=false): fail-
//     fast startup ERROR (chyba menuje rolu+model+env premennú, requirement collect-
//     all štýl), caller gated OFF Executor.
//   - fetch USPEJE + všetky modely prítomné → (false, false, nil).
func validateChainModelsAgainstProxy(ctx context.Context, chains modelconfig.Chains, baseURL, apiKey string, fetch modelsFetcher) (blocked, fetchFailed bool, err error) {
	available, ferr := fetch(ctx, baseURL, apiKey)
	if ferr != nil {
		return false, true, ferr // fetch zlyhal → neblokovať, caller warnuje
	}
	verr := chains.Validate(available)
	if verr != nil {
		return true, false, verr // fetch OK + neznámy model → fail-fast
	}
	return false, false, nil
}

// buildInvestigateExecutor — Executor = agent loop keď je LLM konfigurácia
// kompletná, inak nil (inert, D4). Rozhoduje podľa troch env premenných
// (MENÁ, nie hodnoty: LITELLM_BASE_URL / GNOT_LITELLM_KEY / GNOT_AGENT_MODEL);
// GNOT_LITELLM_KEY je v config.Load() required (secret()), takže v reálnom
// procese je vždy nenulová — guard je tu pre struct-built configy (testy) a
// budúce zriedenie validácie. TokenBudget = GNOT_BUDGET_TOKENS (jediný
// env-prepisovateľný limit, F-303).
//
// requirement: vracia aj health-probe func bool (Options.LLMHealthProbe) a per-rola
// model reťaze (modelconfig) pre CompleteWithFallback walk; overuje dostupnosť
// nakonfigurovaných modelov proti /v1/models (IN-SCOPE #2, vyššie). Nástrojový
// dispatch je requirement-hot (registry-backed, investigationExecutor.Run injektuje
// tools.NewCatalog); MCP ToolRunner handler (requirement) obsluhuje 3 MCP nástroje
// cez mcp.Bridge (buildMCPBridge) + 2 observability raw-query nástroje
// (loki_query/prom_query, S2) cez ingest klientov (lokiQueryClientFor/
// promQueryClientFor, nil-seam), ostatné registrované → honest tool_error.
// S2: reportPool (môže byť nil — testovacie wiringy) je tx-kapacita
// pre report sink: report riadok + E-06 hypotézy v jednej tx; nil → fallback
// (report + hypotézy netransakčne, WARN raz).
// report — review finding S-M2 (AK-2): signál perzistencie reportov
// (metrika + healthz dep); nil → Executor len WARN (testovacie wiringy).
func buildInvestigateExecutor(appCfg config.Config, repos store.Repos, alloc *investigate.SlotAllocator, log *slog.Logger, metrics *telemetry.Metrics, reportPool *pgxpool.Pool, report *reportPersistenceSignal) (investigate.Executor, func() bool) {
	if appCfg.LiteLLMKey == "" || appCfg.LiteLLMBaseURL == "" || appCfg.AgentModel == "" {
		log.Warn("investigate: LLM konfigurácia neúplná (LITELLM_BASE_URL/GNOT_LITELLM_KEY/GNOT_AGENT_MODEL) → Executor=nil, claim gated OFF (inert, D4); dopĺňa T-306/309")
		// inert: gate otvorený (always-true), claim-behavior nezmenený.
		return nil, func() bool { return true }
	}
	// requirement: per-rola model reťaze [primary, fallback] z env (single source =
	// modelconfig, §2.3b:153 defaulty). verify dedí search (žiadna nová env).
	chains := modelconfig.Load(os.LookupEnv)
	warnOnQuorumCollision(chains, log)
	if !validateInvestigateModels(appCfg, chains, log) {
		return nil, func() bool { return true }
	}
	llm := agentloop.NewLiteLLMClient(appCfg.LiteLLMBaseURL, appCfg.AgentModel, appCfg.LiteLLMKey,
		agentloop.WithLogger(invLogger{log}))
	exec := newInvestigateExecutor(investigateExecutorWiring{
		appCfg: appCfg, repos: repos, alloc: alloc, log: log, metrics: metrics,
		reportPool: reportPool, report: report, chains: chains, llm: llm,
	})
	// health-probe gate: prvý člen lead reťaze passing 2+2 sondu = LLM dostupný.
	return exec, leadLLMHealthProbe(llm, chains.Chain(modelconfig.RoleLead))
}

// investigateExecutorWiring - constructor inputs of newInvestigateExecutor
// (sonar S107: the executor literal needs eight wiring values plus the LLM).
type investigateExecutorWiring struct {
	appCfg     config.Config
	repos      store.Repos
	alloc      *investigate.SlotAllocator
	log        *slog.Logger
	metrics    *telemetry.Metrics
	reportPool *pgxpool.Pool
	report     *reportPersistenceSignal
	chains     modelconfig.Chains
	llm        *agentloop.LiteLLMClient
}

// newInvestigateExecutor - builds the executor with every optional client
// exactly as the former inline literal did (same constructors, same order;
// nil base URLs still produce nil clients).
func newInvestigateExecutor(deps investigateExecutorWiring) *investigationExecutor {
	return &investigationExecutor{
		llm:         deps.llm,
		repos:       deps.repos,
		alloc:       deps.alloc,
		log:         invLogger{deps.log},
		tokenBudget: deps.appCfg.BudgetTokens,
		// requirement: ToolCallTotal override z GNOT_BUDGET_CALLS (default 50; rozdiel
		// oproti defaultu = override, inak zero → LimitsOverride sa nepoužije).
		callsBudget: investigate.ResolveToolCallTotal(),
		chains:      deps.chains.Map(),
		// requirement: registry-backed dispatch (lookup/rate-limit/WBTimeout/redaction)
		// ACTIVE v produkčnom Executorem; ToolRunner handler zostáva requirement stub.
		toolRegistry: tools.NewCatalog(),
		// requirement: MCP bridge z appCfg (LiteLLM base+key + GNOT_MCP_SERVERS whitelist).
		// nil bridge → MCP nástroje vracajú honest error (loop pokračuje).
		mcpBridge: buildMCPBridge(deps.appCfg, invLogger{deps.log}),
		// requirement #53 (D1): business metriky pre kvórum verdikty (nil → no-op).
		metrics: deps.metrics,
		// review finding S-M2 (AK-2): signál perzistencie reportov (metrika
		// + healthz dep); zhodná inštancia ako healthStatusAdapter.
		report: deps.report,
		// S2 (D1): raw-query klienty pre loki_query/prom_query
		// handlery; z appCfg.LokiBaseURL/PromBaseURL, prázdna → nil (honest
		// nil-seam error, loop pokračuje).
		lokiObs: lokiQueryClientFor(deps.appCfg.LokiBaseURL),
		promObs: promQueryClientFor(deps.appCfg.PromBaseURL),
		// S2: Tempo klient pre tempo_trace/tempo_search handlery
		// TEMPO_BASE_URL má in-cluster default → klient vzniká defaultne
		// (loki/prom precedent), prázdna → nil (honest nil-seam error).
		tempoObs: tempoQueryClientFor(deps.appCfg.TempoBaseURL),
		// S3: Orbit klient pre orbit_executions/orbit_env_summary
		// handlery; ORBIT_API_BASE má default (DefaultOrbitAPIBase) → klient
		// vzniká defaultne, prázdna → nil (honest nil-seam error). Vlastná
		// inštancia — ingest sync (main.go) má svoj klient (žiadne zdieľanie
		// mutable stavu so sync lifecycle).
		orbitObs: orbitQueryClientFor(deps.appCfg.OrbitAPIBase),
		// S4a: Harbor klient pre harbor_api handler; env-gated
		// (HARBOR_BASE_URL bez defaultu) — prázdna → nil klient (honest
		// nil-seam error + nástroj sa NEinzeruje, AK-7). HARBOR_TOKEN je
		// nepovinný (anonymný read verejných projektov).
		harborObs: harborFor(deps.appCfg.HarborBaseURL, deps.appCfg.HarborToken),
		// S4a: ArgoCD klient pre argocd_api handler; env-gated
		// (ARGOCD_BASE_URL bez defaultu) — prázdna → nil klient (honest
		// nil-seam error + nástroj sa NEinzeruje, AK-7). ARGOCD_AUTH_TOKEN =
		// direct Bearer na GEToch (frozen-spec v2 #6; žiadny session POST).
		argocdObs: argocdFor(deps.appCfg.ArgoCDBaseURL, deps.appCfg.ArgoCDAuthToken),
		// S4b: GitLab klient pre gitlab_code_search handler
		// env-gated (GITLAB_API_BASE bez defaultu) — prázdna → nil klient
		// (honest nil-seam error + nástroj sa NEinzeruje, AK-7). GITLAB_PAT je
		// nepovinný (anonymný read verejných repá; PAT → PRIVATE-TOKEN header).
		gitlabObs: gitlabFor(deps.appCfg.GitLabAPIBase, deps.appCfg.GitLabPAT),
		// requirement S3: PAT write-ready gate pre gitlab_create_issue —
		// write nástroj sa inzeruje len s nakonfigurovaným GITLAB_PAT (read
		// code_search funguje anonymne); hodnota PAT sa nikdy neloguje.
		gitlabWriteReady: strings.TrimSpace(deps.appCfg.GitLabPAT) != "",
		// S4b: LiteLLM klient pre litellm_api handler; STATICKY
		// inzerovaný (LITELLM_BASE_URL má default → klient vzniká defaultne,
		// parita s tempo/orbit), NIE env-gated — nil len pri explicitne
		// blanknutom env (honest nil-seam error). GNOT_LITELLM_KEY nepovinný
		// (prázdny → anonymný read; 401 → hint na kľúč; kľúč sa nikdy
		// neloguje).
		litellmObs: litellmFor(deps.appCfg.LiteLLMBaseURL, deps.appCfg.LiteLLMKey),
		// S5; key auth requirement: Zabbix JSON-RPC klient pre
		// zabbix_api handler; env-gated (ZABBIX_BASE_URL bez defaultu) —
		// prázdna → nil klient (honest nil-seam error + nástroj sa NEinzeruje,
		// AK-7). Credentials: ZABBIX_API_KEY (Bearer na každé volanie,
		// priorita) alebo ZABBIX_USER/ZABBIX_PASS (user.login → token cache;
		// AK-2 wire fix `username`); bez akýchkoľvek credentials sa klient
		// NEVYRÁBA (AK-3). Kľúč/token/heslo sa nikdy nelogujú; auth zlyhanie
		// → honest error s hintom na env.
		zabbixObs: zabbixFor(deps.appCfg.ZabbixBaseURL, deps.appCfg.ZabbixUser, deps.appCfg.ZabbixPass, deps.appCfg.ZabbixAPIKey),
		// requirement: SonarQube quality gate klient pre sonarqube_api
		// handler; env-gated (SONAR_HOST_URL bez defaultu) — prázdny host
		// ALEBO token → nil klient (honest nil-seam error + nástroj sa
		// NEinzeruje, AK-7). Bearer-only auth (basic = 403); token sa nikdy
		// neloguje.
		sonarObs: sonarFor(deps.appCfg.SonarHostURL, deps.appCfg.SonarToken),
		// S2: tx-kapacita pre report sink (report + hypotézy jedna tx).
		reportPool: deps.reportPool,
	}
}

// warnOnQuorumCollision - requirement S4 quorum collision warning: when every
// verify chain member equals the lead primary, quorum is deterministically
// degraded to citation-gate-only, so the admin gets one WARN.
func warnOnQuorumCollision(chains modelconfig.Chains, log *slog.Logger) {
	// requirement S4 quorum kolízia: ak KAŽDÝ člen verify reťaze == lead primár
	// konfigurácia deterministicky garantuje kolíziu verifikátora s producentom
	// reportu (§2.3b:344, #204 note 8341 item 3) → admin warning (kvórum
	// degraduje na citation-gate-only; runtime requirement verifikácia zostáva out of
	// scope). Jeden nekolízny člen = kvórum beží → žiadny warning.
	if collides, model := chains.QuorumCollisionGuaranteed(); collides {
		log.Warn("quorum: kolízia deterministicky garantovaná — verify reťaz (všetci členovia) == lead primár " +
			"(" + model + "); verifikátor by pristál na producentskom modeli → " +
			"quorum degraded (citation-gate-only); ak je kvórum požadované, nastav verify reťaz " +
			"na model odlišný od lead primára (T-306/S4)")
	}
}

// validateInvestigateModels - requirement IN-SCOPE #2: fetch /v1/models once with
// the configured key and validate every chain member. A failed fetch is a
// WARN (startup continues); an unknown model is a fail-fast ERROR (false).
func validateInvestigateModels(appCfg config.Config, chains modelconfig.Chains, log *slog.Logger) bool {
	// requirement IN-SCOPE #2: /v1/models validácia configured modelov. Fetch ONCE s
	// configured kľúčom; fetch OK + neznámy model → fail-fast ERROR (Executor=
	// nil, investigácie gated OFF); fetch zlyhá (nedostupná/401) → WARNING,
	// štart pokračuje (LLM down už stalluje per dizajn; služba beží pre API/ingest).
	fetchCtx, cancelFetch := context.WithTimeout(context.Background(), llmHealthProbeBudget)
	defer cancelFetch()
	if blocked, fetchFailed, verr := validateChainModelsAgainstProxy(fetchCtx, chains, appCfg.LiteLLMBaseURL, appCfg.LiteLLMKey, chainModelsFetcher); fetchFailed {
		log.Warn("investigate: /v1/models nedostupný — validácia modelov preskočená (LLM down už stalluje investigácie; služba štartuje pre API/ingest)", "err", verr.Error())
	} else if blocked {
		log.Error("investigate: konfigurácia modelu neplatná — investigácie gated OFF (fail-fast, T-306 IN-SCOPE #2): model nie je v /v1/models", "err", verr.Error())
		return false
	}
	return true
}

// buildMCPBridge — requirement MCP bridge z appCfg: LiteLLM base URL + key (GNOT_
// LITELLM_KEY, hodnota sa nikdy nevypisuje) + GNOT_MCP_SERVERS whitelist
// (alias→gateway server_id cez mcp.AliasMap: exa→Exa.ai, jina→jina.ai,
// context7→context7). Bridge interné warningy idú cez investigate.Logger
// adaptér. MCP servery sú voliteľné: prázdna/žiadna GNOT_MCP_SERVERS → žiadny
// povolený server → MCP nástroje vracajú ErrServerNotAllowed (honest error,
// nie panic).
func buildMCPBridge(appCfg config.Config, log investigate.Logger) *mcp.Bridge {
	allowed := mcp.AliasMap(appCfg.MCPServers)
	return mcp.NewBridge(appCfg.LiteLLMBaseURL, appCfg.LiteLLMKey, allowed,
		mcp.NewHTTPClient(), mcpLoggerAdapter{log})
}

// lokiQueryClientFor/promQueryClientFor — raw-query klient pre loki_query/
// prom_query handler (S2, D1) z konfiguráčnej baseURL. Prázdna
// baseURL → nil klient → handler vráti honest nil-seam error ("observability
// source not configured (nil client); <tool>", symetrické pre Loki aj Prom,
// parita s MCP nil-bridge seamom). Loki je primárny dátový zdroj (LOKI_BASE_URL
// vždy v deployoch) ale pravidlo aplikované symetricky.
func lokiQueryClientFor(baseURL string) *ingest.LokiQueryClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewLokiQueryClient(baseURL, nil)
}

func promQueryClientFor(baseURL string) *ingest.PromQueryClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewPromQueryClient(baseURL, nil)
}

// tempoQueryClientFor — raw-query klient pre tempo_trace/tempo_search handlery
// (S2, D1) z konfiguračnej baseURL. Prázdna baseURL → nil klient →
// handler vráti honest nil-seam error ("observability source not configured
// (nil client); <tool>", parita s loki/prom). TEMPO_BASE_URL má in-cluster
// default → v produkcii klient vzniká defaultne (intended, viď Frozen Spec v2
// bod 10).
func tempoQueryClientFor(baseURL string) *ingest.TempoClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewTempoClient(baseURL, nil)
}

// orbitQueryClientFor — Orbit REST klient pre orbit_executions/
// orbit_env_summary handlery (S3, D1) z konfiguračnej baseURL.
// Prázdna baseURL → nil klient → handler vráti honest nil-seam error ("orbit
// source not configured (nil client); <tool>", parita s loki/prom/tempo, ale
// samostatný text — orbit nie je observability vrstva). ORBIT_API_BASE má
// default (DefaultOrbitAPIBase, §4.3) → v produkcii klient vzniká
// defaultne. NO auth (§3.5 — Orbit API je bez autentifikácie; klient
// vedome neposiela žiadny credential header). Vlastná inštancia: ingest sync
// (startOrbitSync, main.go) má svoj klient — žiadne zdieľanie mutable stavu
// medzi sync lifecycle a investigačnými behmi.
func orbitQueryClientFor(baseURL string) *ingest.OrbitClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewOrbitClient(baseURL, nil)
}

// harborFor — Harbor API klient pre harbor_api handler (S4a) z
// konfiguračnej baseURL + voliteľného tokenu. Prázdna baseURL → nil klient
// (nil-seam aj env-gated advertisement: bez env sa nástroj neinzeruje);
// token prázdny → anonymný read (verejné projekty — live overené 200),
// token nastavený → HTTP Basic (Harbor robot auth; issue body formát
// nepinnuje, overené v oficiálnych zdrojoch goharbor/harbor — robot
// middleware + swagger securityDefinitions.basic). Token sa nikdy neloguje.
func harborFor(baseURL, token string) *ingest.HarborClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewHarborClient(baseURL, token, nil)
}

// argocdFor — ArgoCD REST klient pre argocd_api handler (S4a) z
// konfiguračnej baseURL + tokenu. Prázdna baseURL → nil klient (nil-seam aj
// env-gated advertisement: bez env sa nástroj neinzeruje); token prázdny →
// žiadny Authorization header (transport), nastavený → direct Bearer na
// GEToch (frozen-spec v2 #6 — token pre-generovaný v demu, žiadny session
// POST). Token sa nikdy neloguje.
func argocdFor(baseURL, token string) *ingest.ArgoCDClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewArgoCDClient(baseURL, token, nil)
}

// gitlabFor — GitLab REST klient pre gitlab_code_search handler
// S4b) z konfiguračnej baseURL + voliteľného PAT. Prázdna baseURL → nil klient
// (nil-seam aj env-gated advertisement: bez env sa nástroj neinzeruje); PAT
// prázdny → anonymný prístup bez PRIVATE-TOKEN headeru (verejné repá — live
// sonda vracia prázdne pole), nastavený → PRIVATE-TOKEN header. PAT sa nikdy
// neloguje.
func gitlabFor(baseURL, pat string) *ingest.GitLabSearchClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewGitLabSearchClient(baseURL, pat, nil)
}

// litellmFor — LiteLLM proxy klient pre litellm_api handler (S4b) z
// konfiguračnej baseURL + voliteľného kľúča. Prázdna baseURL → nil klient
// (nil-seam honest error); NIE env-gated — LITELLM_BASE_URL má default →
// klient vzniká defaultne (statická advertisement, parita s tempo/orbit).
// Kľúč prázdny → žiadny Authorization header (anonymný read), nastavený →
// Bearer (GNOT_LITELLM_KEY; 401 → honest error s hintom v klientovi). Kľúč sa
// nikdy neloguje.
func litellmFor(baseURL, key string) *ingest.LiteLLMClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	return ingest.NewLiteLLMClient(baseURL, key, nil)
}

// zabbixFor — Zabbix JSON-RPC klient pre zabbix_api handler (S5
// key auth requirement) z konfiguračnej baseURL + credentials. Prázdna
// baseURL → nil klient; prázdne credentials (ani key, ani user+pass) → nil
// klient (nil-seam aj env-gated advertisement: bez env sa nástroj
// NEinzeruje — AK-3). Key má prioritu pred user/pass (rozhoduje klient +
// jednorazový WARN). Kľúč/token/heslo sa nikdy nelogujú.
func zabbixFor(baseURL, user, pass, apiKey string) *ingest.ZabbixClient {
	if strings.TrimSpace(baseURL) == "" {
		return nil
	}
	if apiKey == "" && (user == "" || pass == "") {
		return nil
	}
	return ingest.NewZabbixClient(baseURL, user, pass, apiKey, nil)
}

// sonarFor — SonarQube quality gate klient pre sonarqube_api handler (issue
// requirement) z konfiguračného hostu + tokenu. Prázdny/blank host ALEBO token →
// nil klient (nil-seam aj env-gated advertisement: bez env sa nástroj
// NEinzeruje). Token je povinný — SonarQube prijíma výhradne Bearer auth
// (basic = 403), takže bez tokenu by handler vždy zlyhal; preto nil-seam drží
// obe premenné. Token sa nikdy neloguje.
func sonarFor(hostURL, token string) *ingest.SonarClient {
	if strings.TrimSpace(hostURL) == "" || strings.TrimSpace(token) == "" {
		return nil
	}
	return ingest.NewSonarClient(hostURL, token, nil)
}

// leadLLMHealthProbe — Options.LLMHealthProbe realizácia (requirement S3, §2.3b 3c)
// prvý člen lead reťaze [primary, fallback], ktorý prejde Probe (raw "2+2",
// max_tokens=8, obsahuje "4") = LLM dostupný (true); všetky zlyhajú → false →
// skipClaimForLLMHealth preskočí claim (llm_unavailable investigácia čaká na
// obnovu, DEP-04 auto-restart cez requirement backoff; all-fail = ErrLLMUnavailable
// ekvivalent na gate level).
func leadLLMHealthProbe(llm *agentloop.LiteLLMClient, lead modelconfig.Chain) func() bool {
	return func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), llmHealthProbeBudget)
		defer cancel()
		for _, m := range lead {
			if strings.TrimSpace(m) == "" {
				continue
			}
			if llm.Probe(ctx, m) == nil {
				return true
			}
		}
		return false
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: buildTierWiring dostáva meter — tier rozhodnutia sa počítajú do notify_tier_total)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement: investigationExecutor.callsBudget z investigate.ResolveToolCallTotal — GNOT_BUDGET_CALLS override pre agentloop ToolCallTotal)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement remediation-2: ClaimGate closure wiring z runner.gate do investigate.Options; odstránený redundantný claim-loop wrapper v startInvestigateLoops — per-tick pause teraz v Manager.Run)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: funnel fast-path wiring — buildInvestigateRunner dostáva fn *funnel, tier.knownPattern = fn.fastPath.isKnown; nil fn (testy) → nil seam → regresia nula)
// Modified by AI Kilo, used model litellm/glm-5.3 (requirement S6: funlen remediation — extrakcia wireFastPathSeams volania + newVerdictMetrics helpera z buildInvestigateRunner)
// Modified by AI Kilo, used model litellm/glm-5.3 (requirement S8 remediation-2: sonar S107 — buildInvestigateRunner zbalený do investigateWorkerDeps, rovnaký vzor #89)
// Modified by AI Kilo, used model litellm/ornith-1.5 (S2: loki_query/prom_query raw-query klienty (lokiQueryClientFor/promQueryClientFor, nil-seam) z appCfg.LokiBaseURL/PromBaseURL + wiring do investigationExecutor v buildInvestigateExecutor)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (S2: reportPool — d.db → *pgxpool.Pool v buildInvestigateRunner, nový parameter buildInvestigateExecutor (tx-kapacita report sinku: report + E-06 hypotézy jedna tx); testovacie wiringy bez poolu → nil → fallback)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: Options.DeadLetters = deadLetterStoreAdapter nad repos.DeadLetters (admin requeue))

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: startup quorum WARN text na all-members kolíziu — verify reťaz (všetci členovia) == lead primár)
// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S5: OnClosed chain — onClosedMemoryRetention vložený medzi onClosedMaterialize a notifyOnClosed (poradie load-bearing: excerpty z plných payloadov))
// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S6: onClosedMemoryRetention volaný s d.metrics — evidence_downsized_bytes_total z close hooku; nil metrics v testovacích wiringoch = meranie vypnuté)
// Modified by AI Kilo (CSA implementor), used model gti-litellm/ornith-1.5 (review finding S2: Options.MaxConcurrent = newInvestigateMaxConcurrent(d.appCfg, d.rt) — ten istý live slider ako SlotAllocator, statický fallback + zero-guard; Manager tak claimuje súbežne do GNOT_MAX_CONCURRENT)
// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
