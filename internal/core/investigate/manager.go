// Package investigate — riadiaci Manager stavového stroja vyšetrovacieho
// orchestratora (requirement F-301, §2.3).
//
// Manager je ČISTÉ core jadro: nepozná store/DB/config ani cmd wiring.
// Proti úložisku a event logu vystupuje iba cez úzke rozhrania
// Investigations / Events (deklarované v tomto súbore); ich adaptéry na
// reálne repo Repos nasadzuje cmd/gnothective (Step 5). applyTransition,
// Trigger, Recover a Run pracujú výlučne s týmito rozhraniami + seam-mi
// Executor / StallClassifier / TriggerPolicy.
package investigate

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// maxAutoRetries — maximálny počet automatických retry po stalle.
// Celkovo sa teda vykoná najviac 1 + maxAutoRetries = 3 pokusov (attempt 1..3);
// pri zlyhaní 3. pokusu (attempt > maxAutoRetries) nasleduje terminálny failed.
const maxAutoRetries = 2

// defaultTickerInterval — predvolená perióda pracovníka Run.
const defaultTickerInterval = 30 * time.Second

// errTriggerDenied — carrier keď TriggerPolicy zamietne vytvorenie a neposkytne
// carrier prebiehajúcej investigácie (obrana: politika vráti Allow=false bez
// InProgress). Nie je to 429-carrier, len interný signál zamietnutia.
var errTriggerDenied = errors.New("investigate: trigger denied by policy")

// IsTriggerDenied — predicate prístup k errTriggerDenied pre volajúcich z
// cmd vrstvy (funnel): AntiRedundancy Suppress (recidíva <12 h bez eskalácie,
// F-208) je by-design zamietnutie, nie chyba — volajúci podľa toho volí
// log-level (INFO) a počítadlo namiesto ERRO (#136 CR-136-2). Rovnaký vzor
// ako ErrInvestigationInProgress (exportovaný carrier + read-only použitie).
func IsTriggerDenied(err error) bool {
	return errors.Is(err, errTriggerDenied)
}

// Investigation — riadok vyšetrovania (jednotka práce viazaná na klaster).
// Všetky polia hodnotové; Manager ich číta/pridáva podľa stavového stroja.
// FinishedAt je nulový čas kým investigácia nie je terminálna.
type Investigation struct {
	ID          string
	ClusterID   string
	State       State
	Attempt     int
	StallReason StallReason
	// Priority — priorita vyšetrovania (R1b, D3). Zero → PrioP4 downstream
	// (claim → NormalizePriority). Funnel derivuje z L4 bandu (P1→PrioP1,
	// P2→PrioP2); inak default zero.
	Priority   Priority
	StartedAt  time.Time
	FinishedAt time.Time
	CreatedAt  time.Time
	// Usage polia #154/RC-D (additívne, perzistencia spotreby do E-04): plní ich
	// Manager z ExecutionOutcome v executingChain pred prvym prechodom (úspech
	// AJ stall — čiastková spotreba pretrváva na stalled riadku). Most
	// (store.InvestigationBridge) mapuje na stĺpce agent_model/verifier_model/
	// token_cost/budget_used a späť (round-trip — retry/claim nesmie vymazať
	// už perzistentovanú spotrebu). Sémantika: prepísanie po dokončenom behu
	// (posledný pokus vyhráva), akumulácia je mimo rozsahu (#155/RC-E).
	AgentModel    string
	VerifierModel string
	TokenCost     int64
	BudgetUsed    BudgetUsed
	// FallbackUsed — review finding (#218 nález 4/AK-4): perzistentný JSON záznam
	// fallback prepinov behu {agent_role,from,to,reason,ts}[].
	// Plní ho Manager z ExecutionOutcome.FallbackUsed pred prechodmi;
	// coreToStore ho mapuje na stĺpec investigation.fallback_used s `[]`
	// defaultom (nikdy `{}`). Additívne pole (staré faky ho neplnia).
	FallbackUsed []byte
}

// EventRecord — riadok investigation_event (nosný pre Recover obnovu: z
// posledného Payload „next_retry_at" sa odvodí pokračovanie po reštarte).
type EventRecord struct {
	Seq       int64
	EventType string
	Payload   []byte
	CreatedAt time.Time
}

// Investigations — úzky port voči úložisku investigácií (deklarovaný len
// povrch, ktorý Manager skutočne používa; core neimportuje store balík).
type Investigations interface {
	Create(ctx context.Context, inv *Investigation) error
	Get(ctx context.Context, id string) (*Investigation, error)
	Update(ctx context.Context, inv *Investigation) error
	ListByStates(ctx context.Context, states ...State) ([]*Investigation, error)
	ListByCluster(ctx context.Context, clusterID string) ([]*Investigation, error)
}

// atomicClaimer — voliteľná kapacita portu Investigations: atomický claim
// (queued→investigating row+event v JEDNEJ pgx transakcii, pitfall note
// Implementuje store.InvestigationBridge (reálny pgx pool)
// in-memory testovacie faky kapacitu NEmajú, preto manager pre ne použije legacy
// ne-atomickú dráhu. Guardovaný UPDATE ... WHERE state='queued' garantuje čistý
// claim-konflikt (nie 23505-hang) a append-konflikt celú tx vráti späť → riadok
// neuviazne v investigating (AK108). Rozhranie je zámerne voliteľné (type-assert)
// — port Investigations ostáva nezmenený (additívna zmena).
type atomicClaimer interface {
	Claim(ctx context.Context, inv *Investigation, to State, reason string) (*Investigation, int64, bool, error)
}

// createWithEventer — voliteľná kapacita portu Investigations: atomické
// vytvorenie investigácie spolu s jej prvým eventom (producent-side
// twin claim race). Implementuje store.InvestigationBridge (reálny pgx pool);
// in-memory faky kapacitu NEmajú, preto Trigger pre ne použije legacy dráhu.
// Create+prvý-Append v jednej tx garantuje, že súbežný worker-tick nikdy nevidí
// riadok bez jeho prvej udalosti (inak claim číta LastSeq=-1 medzi commitom
// riadku a commitom Appendu → 23505 na (investigation, seq=1)). Rozhranie je
// zámerne voliteľné (type-assert) — port Investigations ostáva nezmenený.
type createWithEventer interface {
	CreateWithEvent(ctx context.Context, inv *Investigation, eventType string, payload []byte) error
}

// failedRequeuer — voliteľná kapacita portu Investigations: atomický admin
// requeue failed→queued (requirement S3): guardovaný UPDATE … WHERE
// state='failed' + state_transition event v JEDNEJ pgx tx (vzor atomicClaimer,
// Implementuje store.InvestigationBridge (reálny pgx pool)
// in-memory testovacie faky kapacitu NEmajú → Manager použije legacy dráhu
// (Get → Update → appendEvent). Rozhranie je zámerne voliteľné (type-assert);
// port Investigations ostáva nezmenený (additívna zmena).
type failedRequeuer interface {
	RequeueFailed(ctx context.Context, id string, attempt int, reason string) (bool, error)
}

// Events — úzky port voči event logu investigation_event. seq = LastSeq+1
// (repo_investigation.go:201). ListAfter(id, 0) vráti všetky eventy (seqs ≥ 1).
type Events interface {
	Append(ctx context.Context, investigationID string, seq int64, eventType string, payload []byte) error
	LastSeq(ctx context.Context, investigationID string) (int64, error)
	ListAfter(ctx context.Context, investigationID string, afterSeq int64) ([]EventRecord, error)
}

// ErrEventSeqConflict — unique violation (investigation_id, seq) v event logu
// (SQLSTATE 23505 na investigation_event_investigation_seq_key).
// Store ho vracia z Append; applyTransition a appendEvent ho nesmú propagovať
// ako fatálnu chybu — reagujú bounded re-alokáciou seq (appendNextEvent).
// Rovnaká TOCTOU trieda ako #108 (COALESCE(MAX(seq)) + INSERT), iná dráha:
// exhaust/prechod namiesto claim/trigger (inak exhaust zlyhá PO commite
// failed riadku → žiadny state_transition event, žiadny DLQ, m3 timeout).
var ErrEventSeqConflict = errors.New("investigate: event seq conflict")

// maxSeqAllocAttempts — bounded počet pokusov alokácie seq (#278). Súbežní
// pisatelia eventov jednej investigácie sú max. dvaja (prechod + retry_scheduled
// z doStall); 3 pokusy dávajú rezervu a zároveň garantujú termináciu (žiadny
// unbounded loop nad zlyhávajúcou DB).
const maxSeqAllocAttempts = 3

// Logger — štruktúrovaný logovací seam (ashlin JSON stdout, §2.8).
// „declaring only what is used": tri úrovne s atribútmi; nil → nopLogger.
type Logger interface {
	Info(msg string, kv map[string]any)
	Warn(msg string, kv map[string]any)
	Error(msg string, kv map[string]any)
}

// nopLogger — default pre nil Logger (log-only, supervisor.go precedent).
type nopLogger struct{}

func (nopLogger) Info(string, map[string]any) {
	// intentionally empty: spĺňa Logger pri nil loggeri — log-only beh, správy
	// sa zámerne zahadzujú (sonar S1186, #89).
}

func (nopLogger) Warn(string, map[string]any) {
	// intentionally empty: warn úroveň tiež no-op (sonar S1186, #89).
}

func (nopLogger) Error(string, map[string]any) {
	// intentionally empty: error úroveň tiež no-op (sonar S1186, #89).
}

// Options — parametre konštrukcie Managera (väčšina voliteľná s default).
// Investigations, Events a Executor sú povinné; ostatné fallbackujú.
type Options struct {
	Investigations  Investigations
	Events          Events
	Executor        Executor
	StallClassifier StallClassifier
	TriggerPolicy   TriggerPolicy
	Metrics         MetricsRecorder
	Now             func() time.Time
	Jitter          func() float64
	Logger          Logger
	TickerInterval  time.Duration
	// DLQSink — zápis dead_letter položky po vyčerpaní auto-retry (requirement, E-17).
	// nil → no-op (žiadny DLQ zápis); konkrétny adaptér nasadzuje cmd wiring.
	DLQSink DeadLetterSink
	// DeadLetters — čítací + mutačný port DLQ pre admin requeue (requirement S3
	// RequeueDeadLetter cezeň načíta riadok a po úspešnom
	// prechode resetuje attempts. nil → RequeueDeadLetter vráti chybu
	// (requeue nemá koho obslúžiť; cmd wiring ho nasadzuje spolu s DLQSink).
	DeadLetters DeadLetterStore
	// LLMHealthProbe — gate pred claimom investigácie, ktorá predtým stalla na
	// llm_unavailable (requirement): false → LLM nedostupný → skip claim tento tick
	// (bez zmeny stavu, kill-9 bezpečné). nil → vždy true (LLM považovaný za
	// dostupný; probe injektuje cmd z health-checku LiteLLM/panoptus).
	LLMHealthProbe func() bool
	// OnClosed — housekeeping hook po ÚSPEŠNOM prechode do closed (verifying→
	// reported→closed, claim success path). Volaný až keď closed prebehol; cmd
	// adaptér tu materializuje evidence excerpty do report.json (requirement F-401
	// self-contained report po expirácii evidence). nil → no-op.
	// Best-effort: chyba hooku sa nerieši späť do stavového stroja (report je už
	// closed; materializácia je idempotentná, re-run ju dokonverguje).
	OnClosed func(ctx context.Context, investigationID string)
	// OnTerminal — hook po ÚSPEŠNOM prechode do terminálneho neúspechu:
	// stalled (retry naplánovaný) a failed (unknown_error / retry_exhausted),
	// requirement decision record D6. Volaný až keď applyTransition uspel; cmd adaptér
	// tu pošle tier engine rozhodnutie (stalled → deferred_retry bez odoslania;
	// failed → Tier-2-štýl alert so stall_reason, „alert, nie
	// digest"). Fire-and-record: hook NEMENÍ stavový stroj ani retry logiku a
	// jeho chyba sa späť nešíri (stav je už zapísaný; alert je best-effort).
	// nil → no-op (vzor OnClosed / DLQSink).
	OnTerminal func(ctx context.Context, investigationID, fromState, toState, reason string)
	// ClaimGate — maintenance gate pred claimom investigácie (requirement #47)
	// true = maintenance pauza → preskoč claim/processDue tento tick (bez zmeny
	// stavu, kill-9 bezpečné). False = claim beží normálne.
	// Nil → vždy false (claim beží; zero behavior change, vzor LLMHealthProbe).
	// Na rozdiel od LLMHealthProbe (per-investigácia) je tento gate per-tick
	// (celý processDue), konzultovaný v Run slučke pred každým claimom; cmd
	// adaptér injikuje z maintenanceGate (runner.gate).
	ClaimGate func() bool
	// MaxConcurrent — strop súbežných investigácií (review finding): processDue
	// claimne najviac toľko behov, koľko je voľných slotov; každý claim beží vo
	// vlastnej gorutine a loop sa hneď vracia k claimovaniu. nil → 1 (NewManager
	// default) = presne dnešné sériové správanie (AK-2); nezapojený volajúci
	// teda nemení semantiku. Funkcia (nie int) = live runtime slider
	// (RuntimeConfig.MaxConcurrent), rovnaký vzor ako SlotAllocator size func() int.
	MaxConcurrent func() int
}

// Manager — dishwasher stavového stroja: Trigger (nová práca), Recover (obnova
// po reštarte z eventov = kill -9 bezpečné), Run (tickovací pracovník).
type Manager struct {
	investigations Investigations
	events         Events
	executor       Executor
	stall          StallClassifier
	policy         TriggerPolicy
	recorder       MetricsRecorder
	now            func() time.Time
	jitter         func() float64
	log            Logger
	interval       time.Duration
	// dlq — zápis DLQ po exhaust (nil → no-op, E-17 paralelná kópia).
	dlq DeadLetterSink
	// deadLetters — čítanie/UpdateAttempts DLQ pri admin requeue (requirement S3
	// NewManager ho kopíruje z Options.DeadLetters, nil → RequeueDeadLetter
	// vráti chybu — voliteľná kapacita).
	deadLetters DeadLetterStore
	// healthProbe — LLM health-probe gate pre claim (nil → vždy true).
	healthProbe func() bool
	// onClosed — housekeeping hook po úspešnom closed prechode (nil → no-op).
	onClosed func(ctx context.Context, investigationID string)
	// onTerminal — alert hook po terminálnom neúspechu stalled/failed
	// (requirement D6; nil → no-op).
	onTerminal func(ctx context.Context, investigationID, fromState, toState, reason string)
	// claimGate — maintenance gate pre claim (requirement #47); nil → vždy false
	// (NewManager garantuje default, claim beží = zero behavior change).
	claimGate func() bool
	// maxConcurrent — strop súbežných investigácií (review finding); NewManager
	// garantuje non-nil default (1 = sériový beh, AK-2).
	maxConcurrent func() int
	// wg — join bežiacich chain gorutín pri graceful shutdown (Run ctx.Done →
	// wg.Wait): rozbehnuté behy sa dobehnú/prerušia skôr, než Run vráti.
	wg sync.WaitGroup
	// inflight — počet bežiacich chain gorutín. Iba IN-MEMORY účtovníctvo pre
	// slot math + graceful join; DB stav ostáva jediná pravda (kill -9
	// bezpečné — Recover po štarte obnoví zvyšky z eventov).
	inflight atomic.Int64
}

// NewManager — zloží Managera z Options; chýbajúce seam-y doplní default-mi
// (nil TriggerPolicy → AllowEveryPolicy, nil Now → time.Now, nil Jitter →
// crypto/rand, nil Logger → nopLogger, nekladný interval → 30 s).
func NewManager(opts Options) *Manager {
	policy := opts.TriggerPolicy
	if policy == nil {
		policy = AllowEveryPolicy
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	jitter := opts.Jitter
	if jitter == nil {
		jitter = cryptoFloat64
	}
	interval := opts.TickerInterval
	if interval <= 0 {
		interval = defaultTickerInterval
	}
	log := opts.Logger
	if log == nil {
		log = nopLogger{}
	}
	recorder := opts.Metrics
	if recorder == nil {
		recorder = nopMetricsRecorder{}
	}
	return &Manager{
		investigations: opts.Investigations,
		events:         opts.Events,
		executor:       opts.Executor,
		stall:          opts.StallClassifier,
		policy:         policy,
		recorder:       recorder,
		now:            now,
		jitter:         jitter,
		log:            log,
		interval:       interval,
		dlq:            opts.DLQSink,
		deadLetters:    opts.DeadLetters,
		healthProbe:    orHealthyProbe(opts.LLMHealthProbe),
		onClosed:       opts.OnClosed,
		onTerminal:     opts.OnTerminal,
		claimGate:      orClaimGate(opts.ClaimGate),
		maxConcurrent:  orMaxConcurrent(opts.MaxConcurrent),
	}
}

// orHealthyProbe — nil → vždy true (LLM považovaný za dostupný, gate otvorený).
func orHealthyProbe(fn func() bool) func() bool {
	if fn == nil {
		return func() bool { return true }
	}
	return fn
}

// orClaimGate — nil → vždy false (claim beží, maintenance gate otvorený).
func orClaimGate(fn func() bool) func() bool {
	if fn == nil {
		return func() bool { return false }
	}
	return fn
}

// orMaxConcurrent — nil → 1 = sériový beh (dnešná semantika, AK-2; unwired
// volajúci nemení správanie). Neplatné hodnoty normalizuje až freeSlots.
func orMaxConcurrent(fn func() int) func() int {
	if fn == nil {
		return func() int { return 1 }
	}
	return fn
}

// nowFunc — aktuálny čas (odolný voči nenastavenému now; NewManager ho garantuje).
func (m *Manager) nowFunc() time.Time {
	if m.now == nil {
		return time.Now()
	}
	return m.now()
}

// blocksNewTrigger — true pre stavy, v ktorých už beží ekvivalentná práca
// (anti-redundancia, frozen spec requirement). Blocking = ne-terminálne a nie
// „closed": {new, queued, investigating, verifying, stalled} — presne tá istá
// množina ako Recover port (non-terminal pracovné stavy).
func blocksNewTrigger(s State) bool {
	return !s.Terminal() && s != StateClosed
}

// TriggerOption — funkcionálna voľba pre Trigger (R1b: priorita investigácie).
// Nepovinná: existujúce call sites (cmd + testy) volajú Trigger(ctx, clusterID)
// aj naďalej bez zmien (variadic), stará arita ostáva kompilovať.
type TriggerOption func(*triggerConfig)

// triggerConfig — súkromný súbor option hodnôt pre Trigger.
type triggerConfig struct {
	priority Priority
}

// WithPriority — nastav prioritu novovytvorenej investigácie (R1b). Zero/
// neznáma hodnota sa downstream normalizuje na PrioP4 (claim → NormalizePriority
// → agentloop.acquireSlot). Funnel volá s P1/P2 band-derived prioritou.
func WithPriority(p Priority) TriggerOption {
	return func(c *triggerConfig) { c.priority = p }
}

// buildTriggerInvestigation — zloží novú investigáciu (state=new, attempt=1,
// started_at/created_at=now) a jej prvý new→queued transition payload (From je
// vždy StateNew). Vlastná metóda, aby Trigger ostal pod limitom funlen (R2
// stylistika); DB sa nedotýka, len skladá dáta pre obe dráhy nižšie.
func (m *Manager) buildTriggerInvestigation(clusterID string, cfg triggerConfig) (*Investigation, []byte, error) {
	now := m.nowFunc()
	inv := &Investigation{
		ID:        mustID(),
		ClusterID: clusterID,
		State:     StateNew,
		Attempt:   1,
		Priority:  cfg.priority,
		StartedAt: now,
		CreatedAt: now,
	}
	firstPayload, err := TransitionPayload{From: StateNew, To: StateQueued, Attempt: inv.Attempt, Reason: "trigger"}.Marshal()
	if err != nil {
		return nil, nil, err
	}
	return inv, firstPayload, nil
}

// Trigger — vytvorí novú investigáciu pre klaster (frozen spec l.62).
// 1) duplicate guard (bežiaca ne-terminálna → ErrInvestigationInProgress),
// 2) policy gate (nil → allow), 3) riadok state=new attempt=1 started_at=Now,
// new→queued + event seq=1 inv.state_transition. Vráti vytvorenú investigáciu
// alebo typed carrier chyby. Priorita voliteľná cez WithPriority (R1b).
func (m *Manager) Trigger(ctx context.Context, clusterID string, opts ...TriggerOption) (*Investigation, error) {
	var cfg triggerConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	if err := m.preflightTrigger(ctx, clusterID); err != nil {
		return nil, err
	}
	inv, firstPayload, err := m.buildTriggerInvestigation(clusterID, cfg)
	if err != nil {
		return nil, err
	}
	return m.persistTriggeredInvestigation(ctx, inv, firstPayload)
}

// preflightTrigger — guardy pred vytvorením investigácie (S3776: extrakcia
// duplicate-guardu + policy-gate z Trigger): (1) duplicate guard
// (bežiaca ne-terminálna → ErrInvestigationInProgress), (2) policy gate
// (nil → allow; denied → carrier chyba). Poradie guardov ostáva identické.
func (m *Manager) preflightTrigger(ctx context.Context, clusterID string) error {
	existing, err := m.investigations.ListByCluster(ctx, clusterID)
	if err != nil {
		return err
	}
	for _, inv := range existing {
		if inv != nil && blocksNewTrigger(inv.State) {
			return &ErrInvestigationInProgress{InvestigationID: inv.ID, RetryAfter: duplicateGuardRetryAfter(inv)}
		}
	}
	if m.policy != nil {
		dec := m.policy.Allow(ctx, clusterID)
		if !dec.Allow {
			if dec.InProgress != nil {
				return dec.InProgress
			}
			return errTriggerDenied
		}
	}
	return nil
}

// duplicateGuardRetryAfter — deklarovaný backoff pre blokujúci ne-terminálny
// riadok (review finding AK-3). Stalled riadok má reálny re-queue rozvrh
// DelayFor(stall_reason) — doteraz carrier hlásil RetryAfter=0, hoci klaster
// bol blokovaný zvyškom okna (cyklus 6: 69 min, retry_after=0s zavádzal).
// Queued/investigating/verifying sú skutočne bežiaca práca bez stall
// backoffu → 0 (možno skúsiť hneď, ako doteraz). StallReason sa na queued
// riadku zámerne drží (requeue ho nemaže, claim gate ho číta), preto sa
// rozhoduje podľa stavu, nie podľa neprázdneho dôvodu.
func duplicateGuardRetryAfter(inv *Investigation) time.Duration {
	if inv.State != StateStalled || inv.StallReason == "" {
		return 0
	}
	return DelayFor(inv.StallReason)
}

// persistTriggeredInvestigation — vytvorí investigáciu + prvý new→queued event:
// atomická cesta (createWithEventer, jedna pgx tx) alebo legacy ne-atomická
// (Create + applyTransition). Obe vetvy inkrementujú recorder KindCreated.
// Samostatná metóda (S3776: extrakcia create-vetiev z Trigger).
func (m *Manager) persistTriggeredInvestigation(ctx context.Context, inv *Investigation, firstPayload []byte) (*Investigation, error) {
	if cwe, ok := m.investigations.(createWithEventer); ok {
		inv.State = StateQueued
		if err := cwe.CreateWithEvent(ctx, inv, EventTypeStateTransition, firstPayload); err != nil {
			return nil, err
		}
		m.recorder.IncInvestigation(KindCreated)
		return inv, nil
	}
	// Legacy ne-atomická dráha (in-memory faky bez tx-kapacity): Create(new) +
	// applyTransition(new→queued) po autocommitoch. Produkcia (store bridge) ide
	// atomickou cestou vyššie; táto vetva ostáva len pre testovacie faky.
	if err := m.investigations.Create(ctx, inv); err != nil {
		return nil, err
	}
	if _, err := m.applyTransition(ctx, inv, StateQueued, "trigger"); err != nil {
		// remove created row? store-level; keep row, surface error.
		return nil, err
	}
	m.recorder.IncInvestigation(KindCreated)
	return inv, nil
}

// ErrNotFound — investigácia s daným ID neexistuje (404-semantika, D1). Struct-
// style carrier ako ErrIllegalTransition/ErrInvestigationInProgress (core je
// bez fmt; reťazec skladaný ručne). Port Investigations.Get vracia túto hodnotu
// pre chýbajúci riadok (store bridge mapuje store.ErrNotFound → túto, Step 4);
// handler (S2) overuje errors.As pre 404 mapping.
type ErrNotFound struct {
	// ID — požadované ID investigácie, ktorá neexistuje.
	ID string
}

// Error — reťazcová reprezentácia (bez balíka fmt, čisté core).
func (e *ErrNotFound) Error() string {
	return "investigate: investigation not found: id=" + e.ID
}

// ErrTerminalState — Cancel cieľ je už v inom terminálnom stave {reported,
// failed} (409-semantika, D1). Nesie aktuálny stav pre HTTP mapping; zrušenie
// by porušilo invariant „každá investigácia skončí v jednom terminálnom stave".
type ErrTerminalState struct {
	// ID — ID investigácie v terminálnom stave.
	ID string
	// State — aktuálny (terminálny) stav, ktorý blokuje cancel.
	State State
}

// Error — reťazcová reprezentácia (bez balíka fmt, čisté core).
func (e *ErrTerminalState) Error() string {
	return "investigate: cannot cancel investigation id=" + e.ID +
		": terminal state=" + string(e.State)
}

// Cancel — operátorské zrušenie investigácie (requirement D1, frozen spec l.8,61).
// Semantika:
//   - chýbajúce ID → *ErrNotFound (404); iná DB chyba sa šíri ďalej;
//   - state == StateCanceled → vráti riadok NEZMENENÝ a BEZ chyby (idempotentné,
//     200-ekvivalent): matica nemá canceled→canceled (state_test.go:69), preto
//     sa vracia EARLY pred CheckTransition — žiadny applyTransition, žiadny
//     duplicitný event;
//   - iný terminál {reported, failed} → *ErrTerminalState (409), bez prechodu;
//   - ne-terminálny {new,queued,investigating,verifying,stalled} → CheckTransition
//   - applyTransition(StateCanceled, "operator_cancel") — CheckTransition je
//     súčasť applyTransition, takže prechod je row+event dvojica (FinishedAt=Now
//     keďže canceled je terminálny). Dôvod „operator_cancel" padá do payloadu
//     inv.state_transition.reason.
//
// Mid-claim tolerancia (D1): ak row medzitým prešiel na canceled, claimov
// následný applyTransition zlyhá na CheckTransition → tolerated no-op error
// (caller ju zloguje); Q-203 vylučuje terminály z re-claimu, takže zombie
// re-claim nevznikne.
func (m *Manager) Cancel(ctx context.Context, id string) (Investigation, error) {
	inv, err := m.investigations.Get(ctx, id)
	if err != nil {
		// Chýbajúci riadok → 404 sentinel; akákoľvek iná chyba sa šíri ďalej.
		var nf *ErrNotFound
		if errors.As(err, &nf) {
			return Investigation{}, &ErrNotFound{ID: id}
		}
		return Investigation{}, err
	}
	// Idempotencia: už zrušené → nič nerob (canceled→canceled je nelegálny).
	if inv.State == StateCanceled {
		return *inv, nil
	}
	// Iný terminál (reported|failed) → konflikt, nie prechod.
	if inv.State.Terminal() {
		return *inv, &ErrTerminalState{ID: inv.ID, State: inv.State}
	}
	// Ne-terminálny → legálny prechod do canceled (CheckTransition je vnútri
	// applyTransition; terminálny cieľ nastaví FinishedAt a pripíše event).
	canceled, err := m.applyTransition(ctx, inv, StateCanceled, "operator_cancel")
	if err != nil {
		return Investigation{}, err
	}
	return *canceled, nil
}

// applyTransition — univerzálny prechod: CanTransition assert → Update riadku
// → Append event seq=LastSeq+1 typu inv.state_transition. Pri terminálnom
// cieli nastaví FinishedAt=Now (frozen spec l.66). Vráti mutovanú investigáciu.
func (m *Manager) applyTransition(ctx context.Context, inv *Investigation, to State, reason string) (*Investigation, error) {
	if err := CheckTransition(inv.State, to); err != nil {
		return nil, err
	}
	// Prechod je riadok+event dvojica (Update → Append), ktoré musia padnúť
	// spolu: ak caller ctx zruší mid-transition, riadok by už bol v novom stave
	// bez eventu a Recover by po reštarte nesprávne derivoval (event je autorita,
	// riadok je projekcia). Preto obe zápisy na odpojený ohraničený kontext:
	// WithoutCancel odreže vplyv caller zrušenia a 10s timeout dáva konečný
	// rozpočet (reálna chyba/timeout dvojicu stále preruší, ale caller racing
	// cancel už nie). Poradie row→event zostáva zachované.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	from := inv.State
	inv.State = to
	if to.Terminal() {
		inv.FinishedAt = m.nowFunc()
	}
	if err := m.investigations.Update(persistCtx, inv); err != nil {
		return nil, err
	}
	payload, err := TransitionPayload{From: from, To: to, Attempt: inv.Attempt, Reason: reason}.Marshal()
	if err != nil {
		return nil, err
	}
	// #278: seq sa alokuje s bounded re-alokáciou — súbežný writer medzi
	// LastSeq a Append (23505) nesmie nechať riadok v novom stave bez eventu.
	if err := m.appendNextEvent(persistCtx, inv.ID, EventTypeStateTransition, payload); err != nil {
		return nil, err
	}
	return inv, nil
}

// appendEvent — pomocník pre ne-transition eventy (retry_scheduled): seq=LastSeq+1.
func (m *Manager) appendEvent(ctx context.Context, inv *Investigation, eventType string, payload []byte) error {
	// Ne-transition eventy (retry_scheduled v doStall, recovery_resume v resume):
	// single event zápis párovaný s už zapísaným riadkom. Rovnaký detach ako
	// applyTransition — caller cancel medzi riadkom a eventom by rozštiepol pár.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return m.appendNextEvent(persistCtx, inv.ID, eventType, payload)
}

// appendNextEvent — alokácia seq = LastSeq+1 a Append s bounded re-alokáciou
// pri ErrEventSeqConflict (#278, trieda #108): keď sa medzi čítaním MAX(seq)
// a INSERTom zapíše iný event tej istej investigácie, re-čítanie čerstvého
// MAX(seq) v ďalšom pokuse zachová monotónnosť aj unikátnosť (investigation_id,
// seq) a event sa zapíše — exhaust tak dokončí prechod aj DLQ zápis namiesto
// zlyhania po commite riadku. Iné chyby sa vracajú bez retry (žiadny skrytý
// retry na nedostupnej DB).
func (m *Manager) appendNextEvent(ctx context.Context, id string, eventType string, payload []byte) error {
	var err error
	for attempt := 0; attempt < maxSeqAllocAttempts; attempt++ {
		var seq int64
		if seq, err = m.events.LastSeq(ctx, id); err != nil {
			return err
		}
		if err = m.events.Append(ctx, id, seq+1, eventType, payload); err == nil {
			return nil
		}
		if !errors.Is(err, ErrEventSeqConflict) {
			return err
		}
	}
	return err
}

// doStall — klasifikuj chybu exekúcie → stall dráha (frozen spec l.65).
// investig→stalled + inv.retry_scheduled{NextRetryAt=Now+jitter, Attempt=next};
// neklasifikovateľná chyba → priamo investigating→failed (nie je retryable);
// netranzientný uznaný dôvod (NonTransient, RC-E #155) → priamo
// investigating→failed + DLQ bez retry_scheduled (retry by deterministicky
// opakoval ten istý osud — viz vetva nižšie).
//
// Invariant (race #138): delay/nextRetry sa viažu k nowFunc PRED akýmkoľvek
// persistovaným zápisom (Update riadku L484 + state_transition event L495).
// Externý pozorovateľ (test/CI waitForInv) vidí commitnutý stalled riadok a
// môže posunúť syntetický clock ešte pred dobehom zvyšku doStall; now captured
// PO commite by otrávil NextRetryAt nad pozorovaný now (next_retry_at = T0 +
// advance + jitter) a frozen clock by už nikdy nebol due → riadok navždy stuck.
func (m *Manager) doStall(ctx context.Context, inv *Investigation, err error) (*Investigation, error) {
	reason, recognized := m.classifierOrUnknown(err)
	if !recognized {
		inv.StallReason = reason
		from := inv.State
		terminal, errT := m.applyTransition(ctx, inv, StateFailed, "unknown_error")
		if errT != nil {
			return nil, errT
		}
		m.recorder.IncInvestigation(KindFailed)
		// Terminálny alert hook (requirement D6): neklasifikovateľná chyba = failed.
		m.onTerminalHook(ctx, terminal.ID, from, StateFailed, "unknown_error")
		return terminal, nil
	}
	if reason.NonTransient() {
		// RC-E (#155/CR-10(e)): netranzientný dôvod — retry deterministicky
		// opakuje rovnaký osud (fresh per-attempt budget, rovnaký workload)
		// → priamy terminálny failed + DLQ (akceptačné kritérium A2),
		// žiadny retry_scheduled event. Label = stall_reason (platná DB
		// CHECK hodnota, na rozdiel od unknown_error labelu neuznanej
		// vetvy). Hook PRED DLQ — poradie podľa konvencie exhaust.
		inv.StallReason = reason
		from := inv.State
		failed, errF := m.applyTransition(ctx, inv, StateFailed, string(reason))
		if errF != nil {
			return nil, errF
		}
		m.recorder.IncInvestigation(KindFailed)
		m.onTerminalHook(ctx, failed.ID, from, StateFailed, string(reason))
		m.writeDLQ(ctx, failed)
		return failed, nil
	}
	// Invariant #138: NextRetryAt ukotvené k okamihu PRED persistovaným
	// stalled zápisom. Externý pozorovateľ (test/CI) vidí commitnutý riadok a
	// môže posunúť syntetický clock; now captured po commite by otrávil
	// NextRetryAt nad pozorovaný now (next_retry_at = T0 + advance + jitter) a
	// frozen clock by už nikdy nebol due → riadok navždy stuck stalled.
	delay := WithJitter(DelayFor(reason), m.jitter)
	nextRetry := m.nowFunc().Add(delay)
	inv.StallReason = reason
	from := inv.State
	stalled, errTr := m.applyTransition(ctx, inv, StateStalled, string(reason))
	if errTr != nil {
		return nil, errTr
	}
	// Terminálny (transientný) hook (requirement D6): stalled → deferred_retry
	// rozhodnutie v tier engine; retry je naplánovaný nižšie.
	m.onTerminalHook(ctx, stalled.ID, from, StateStalled, string(reason))
	payload, errM := RetryPayload{NextRetryAt: nextRetry, Reason: string(reason), Attempt: inv.Attempt + 1}.Marshal()
	if errM != nil {
		return nil, errM
	}
	if errA := m.appendEvent(ctx, stalled, EventTypeRetryScheduled, payload); errA != nil {
		return nil, errA
	}
	return stalled, nil
}

// classifierOrUnknown — Classify s obranou: nil classifier alebo neuznaná
// chyba → („", false). Dôvod pre neuznanú chybu zostáva prázdny (fail bez
// retry_reason enum hodnoty, ktorá by porušila CHECK constraint).
func (m *Manager) classifierOrUnknown(err error) (StallReason, bool) {
	if m.stall == nil {
		return "", false
	}
	return m.stall.Classify(err)
}

// requeue — retry requeue: stalled→queued s increment attempt (execution
// start, frozen spec „attempt increments at execution start"). Ďalšia execution
// beží pod novým attempt.
func (m *Manager) requeue(ctx context.Context, inv *Investigation) (*Investigation, error) {
	inv.Attempt++
	return m.applyTransition(ctx, inv, StateQueued, "retry_requeue")
}

// exhaust — terminačné exhausted failed (stalled→failed, frozen spec „when
// attempt > 2 → stalled→failed finished_at=Now"). Po terminálnom failed
// ADDITIONALLY zapíše dead_letter (E-17, D1 paralelná kópia — investigácia
// ostáva failed; writeDLQ je best-effort, chybu neloguje do queue blokovania).
func (m *Manager) exhaust(ctx context.Context, inv *Investigation) error {
	failed, err := m.applyTransition(ctx, inv, StateFailed, "retry_exhausted")
	if err != nil {
		return err
	}
	m.recorder.IncInvestigation(KindFailed)
	// Terminálny alert hook (requirement D6): vyčerpaná retry politika = failed
	// alert so stall_reason. Volaný pred DLQ zápisom — oba
	// efekty sú best-effort a na sebe nezávislé.
	m.onTerminalHook(ctx, failed.ID, StateStalled, StateFailed, "retry_exhausted")
	m.writeDLQ(ctx, failed)
	return nil
}

// skipClaimForLLMHealth — health-probe gate (requirement): true práve vtedy, keď
// investigácia predtým stalla na llm_unavailable A injikovaný LLMHealthProbe
// hlási LLM nedostupné (false). Iné stall_reasony sa claimnú normálne —
// datasource gate je requirement deps, zatiaľ zostáva negateovaný (komentár v Options).
// Normatívny min 5 min backoff pre llm_unavailable zabezpečuje DefaultDelay +
// stalledReadiness (due check), tento gate je až nad ním (claim-time).
func (m *Manager) skipClaimForLLMHealth(inv *Investigation) bool {
	if inv.StallReason != StallReasonLLMUnavailable {
		return false
	}
	// probe nil → NewManager garantuje always-true default (gate otvorený).
	return !m.healthProbe()
}

// stalledReadiness — z posledného inv.retry_scheduled payloadu odvodí či je
// stalled investigácia due (Now ≥ NextRetryAt) a či je už vyčerpaná
// (attempt > maxAutoRetries → exhaust). Čistá derivácia z eventov = kill -9
// bezpečná (žiadny in-memory stav).
func (m *Manager) stalledReadiness(ctx context.Context, inv *Investigation) (due bool, exhaust bool, err error) {
	if inv.Attempt > maxAutoRetries {
		return false, true, nil
	}
	evs, err := m.events.ListAfter(ctx, inv.ID, 0)
	if err != nil {
		return false, false, err
	}
	var lastRetry *RetryPayload
	for i := range evs {
		if evs[i].EventType != EventTypeRetryScheduled {
			continue
		}
		rp, decErr := UnmarshalRetryPayload(evs[i].Payload)
		if decErr != nil {
			continue
		}
		lastRetry = &rp
	}
	if lastRetry == nil {
		// stalled bez naplánovaného retry (obrana): považuj za due.
		return true, false, nil
	}
	return !m.nowFunc().Before(lastRetry.NextRetryAt), false, nil
}

// claim — synchronná compatibility obálka claim fázy + chainu pre existujúce
// claim call-sites v rámci balíka (dlq_test.go, manager_faults_test.go).
// Produkčný processDue ju NEPOUŽÍVA — tam claim beží asynchrónne
// (claimAndSpawn + spawnChain, review finding). Správanie obálky je identické s
// pôvodným claimom: health-skip aj čistý claim-konflikt vrátia riadok bez
// zmeny, úspešný claim spustí chain v TOM ISTOM gorutine.
func (m *Manager) claim(ctx context.Context, inv *Investigation) (*Investigation, error) {
	investigating, fromSeq, claimed, err := m.claimOnly(ctx, inv)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return inv, nil
	}
	return m.executingChain(ctx, investigating, fromSeq)
}

// claimOnly — claim fáza bez chainu (review finding): health-probe gate +
// queued→investigating cez Executor.
//
// Health-probe gate (requirement): ak investigácia predtým stalla na llm_unavailable
// a LLM health-probe hlási nedostupnosť, claim sa tento tick preskočí bez zmeny
// stavu (kill-9 bezpečné: gate je vyhodnotený zakaždým z persisted StallReason,
// nie z in-memory stavu; po reštarte Recover derivuje queued → claim znova).
//
// Vráti claimed=false pre skip/konflikt (bez chyby) a claimed=true + claimed
// riadok + fromSeq pre úspešný claim; samotný beh (executingChain) je
// zodpovednosť volajúceho (spawnChain / claim obálka).
func (m *Manager) claimOnly(ctx context.Context, inv *Investigation) (investigating *Investigation, fromSeq int64, claimed bool, err error) {
	if m.skipClaimForLLMHealth(inv) {
		return nil, 0, false, nil
	}
	// Atomická cesta: ak port podporuje tx-claim (reálny store
	// bridge), queued→investigating + event padnú v jednej transakcii — žiadny
	// rozštiepený row+event pár ani 23505-hang.
	if ac, ok := m.investigations.(atomicClaimer); ok {
		got, seq, okClaim, errC := ac.Claim(ctx, inv, StateInvestigating, "claim")
		if errC != nil {
			return nil, 0, false, errC
		}
		if !okClaim {
			// iný worker už claimol (alebo riadok nie je queued): čistý konflikt,
			// tento tick preskoč bez chyby (žiadny zaseknutý riadok; next tick
			// re-claim). Žiadny claim_failed-hang (porovnaj s legacy path nižšie).
			return nil, 0, false, nil
		}
		return got, seq, true, nil
	}
	// Legacy ne-atomická dráha (in-memory faky bez tx-kapacity): LastSeq →
	// applyTransition → Append po autocommitoch. Produkcia (store bridge) ide
	// atomickou cestou vyššie; táto vetva ostáva len pre testovacie faky.
	seq, errL := m.events.LastSeq(ctx, inv.ID)
	if errL != nil {
		return nil, 0, false, errL
	}
	got, errA := m.applyTransition(ctx, inv, StateInvestigating, "claim")
	if errA != nil {
		return nil, 0, false, errA
	}
	return got, seq, true, nil
}

// claimAndSpawn — claim + asynchrónne spustenie chainu (review finding); používa
// ho processDue. Chyby claim fázy sa vracajú volajúcemu (processDue ich loguje
// a volá recoverFromClaimFailure, presne ako predtým); chyby chain fázy rieši
// spawnChain vo vlastnej gorutine.
func (m *Manager) claimAndSpawn(ctx context.Context, inv *Investigation) error {
	investigating, fromSeq, claimed, err := m.claimOnly(ctx, inv)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	m.spawnChain(ctx, investigating, fromSeq)
	return nil
}

// spawnChain — spustí chain claimed investigácie v samostatnej gorutine
// (review finding). Slot sa uvoľní v deferoch ako prvých príkazoch gorutiny, takže
// ani panic v chaine nezanechá leaknutý slot. Chain chyby (Update/Append
// zlyhalo pri verifying/reported/closed alebo v doStall) sa logujú tu — v
// asynchrónnom režime ich processDue už nevidí — a routujú sa do rovnakej
// belt-and-braces obnovy ako claim-phase chyby (#108/AK108): zaseknutý
// investigating riadok → stalled, ďalší tick ho requeue-ne.
func (m *Manager) spawnChain(ctx context.Context, inv *Investigation, fromSeq int64) {
	m.wg.Add(1)
	m.inflight.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.inflight.Add(-1)
		if _, err := m.executingChain(ctx, inv, fromSeq); err != nil {
			m.log.Error("chain_failed", map[string]any{"id": inv.ID, "err": err.Error()})
			// Odpojený ohraničený ctx (vzor applyTransition): caller cancel
			// nesmie zablokovať best-effort obnovu zaseknutého riadku.
			recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			m.recoverFromClaimFailure(recoverCtx, inv)
		}
	}()
}

// freeSlots — voľné sloty pre claim (review finding): MaxConcurrent - inflight.
// Nekladný/neplatný slider (0, záporný) sa normalizuje na 1 — rovnaký
// zero-guard ako newInvestigateSlotAllocator, manager nikdy neostane bez slotu.
func (m *Manager) freeSlots() int {
	limit := m.maxConcurrent()
	if limit < 1 {
		limit = 1
	}
	return limit - int(m.inflight.Load())
}

// executingChain — spoločná časť claimu po úspešnom queued→investigating:
// Executor.Run → (úspech) verifying→reported→closed + housekeeping; (chyba)
// → stall. Jeden Executor.Run call = jeden beh (agent loop je opaque, requirement).
func (m *Manager) executingChain(ctx context.Context, investigating *Investigation, fromSeq int64) (*Investigation, error) {
	outcome := m.executor.Run(ctx, ExecutionInput{
		InvestigationID: investigating.ID,
		ClusterID:       investigating.ClusterID,
		Attempt:         investigating.Attempt,
		FromSeq:         fromSeq,
		Priority:        NormalizePriority(investigating.Priority),
	})
	// #154/RC-D: kopíruj usage z behu na riadok SKÔR, než začnú prechody —
	// applying-transition Update perzistuje celý struct. Jedno miesto pokrýva
	// obe vetvy: úspech (verifying→...→closed) AJ stall/doStall (čiastková
	// spotreba neúspešného pokusu pretrvá na stalled/failed riadku).
	investigating.AgentModel = outcome.AgentModel
	investigating.VerifierModel = outcome.VerifierModel
	investigating.TokenCost = outcome.TokenCost
	investigating.BudgetUsed = outcome.BudgetUsed
	// review finding (#218 nález 4/AK-4): fallback_used sa kopíruje na riadok PRED
	// prechodmi presne ako usage polia #154 — prechodový Update perzistuje
	// celý struct, takže neskorší copy by bol prepísaný `{}`. Prázdny beh
	// nesie `[]` (executor compactuje explicitne, nie nil).
	investigating.FallbackUsed = outcome.FallbackUsed
	if outcome.Err != nil {
		if m.abortChainOnShutdown(ctx, investigating, outcome.Err) {
			return investigating, nil
		}
		return m.doStall(ctx, investigating, outcome.Err)
	}
	verifying, errV := m.applyTransition(ctx, investigating, StateVerifying, "executor_success")
	if errV != nil {
		return nil, errV
	}
	reported, errR := m.applyTransition(ctx, verifying, StateReported, "report_delivered")
	if errR != nil {
		return nil, errR
	}
	closed, errC := m.applyTransition(ctx, reported, StateClosed, "housekeeping")
	if errC != nil {
		return nil, errC
	}
	m.recorder.IncInvestigation(KindTerminal)
	// Housekeeping close hook (requirement): excerpt materializácia do report.json.
	// Volané až po úspešnom closed prechode; best-effort (report už je closed).
	m.onClosedHook(ctx, closed.ID)
	return closed, nil
}

// abortChainOnShutdown — AK-4 (review finding) guard chain fázy: keď chain zlyhal
// preto, že manager ctx je zrušený (shutdown), NEZAPISUJ terminálny stav.
// Riadok ostáva investigating a Recover ho pri ďalšom štarte vráti do queued
// (resume) — 0 orphaned investigating po Recover. Bez guardu by slot-wait
// cancel (alebo ctx-bound LLM abort) skončil ako wrongful failed. doStall,
// klasifikátor a #219 llm_unavailable sa nemenia: pri reálnych chybách je ctx
// živý, takže vetva sa neuplatní.
func (m *Manager) abortChainOnShutdown(ctx context.Context, inv *Investigation, chainErr error) bool {
	if ctx.Err() == nil {
		return false
	}
	m.log.Warn("chain_abort_shutdown", map[string]any{"id": inv.ID, "err": chainErr.Error()})
	return true
}

// onClosedHook — nil-safe obal nad OnClosed hookom (nil → no-op, ako DLQSink).
func (m *Manager) onClosedHook(ctx context.Context, investigationID string) {
	if m.onClosed == nil {
		return
	}
	m.onClosed(ctx, investigationID)
}

// onTerminalHook — nil-safe obal nad OnTerminal hookom (requirement D6; nil →
// no-op, rovnaký vzor ako onClosedHook / DLQSink). Volá sa VÝHRADNE po
// úspešnom applyTransition do terminálneho neúspechu (stalled|failed) —
// hook je fire-and-record, stavový stroj ním nie je ovplyvnený.
func (m *Manager) onTerminalHook(ctx context.Context, investigationID string, from, to State, reason string) {
	if m.onTerminal == nil {
		return
	}
	m.onTerminal(ctx, investigationID, string(from), string(to), reason)
}

// processDue — jeden tick práce (frozen spec l.64): (1) requeue due stalled
// (v TOMTO gorutine, sériovo — maintenance sweep), (2) claimni queued až do
// vyčerpania voľných slotov (review finding). Po každom claime sa fronta queued
// prečíta ZNOVA (ListByStates) a claimuje sa jej hlava — nová práca vytvorená
// počas sweepu (napr. P1) sa tak dostane na rad hneď, nie až v ďalšom ticku za
// starým snapshotom (claim freshness).
//
// Asynchrónne claimy (review finding): claimAndSpawn vráti hneď po prechode
// queued→investigating; samotný chain beží v gorutine, takže sweep nemôže
// čakať na terminálny stav. Terminácia sweepu preto nie je „fronta vyčerpaná",
// ale „žiadny ďalší kandidát" ALEBO „voľné sloty = 0" (ďalší tick pokračuje).
// Rešpektuje ctx.Done.
func (m *Manager) processDue(ctx context.Context) error {
	if err := m.processStalled(ctx); err != nil {
		return err
	}
	if m.executor == nil {
		// execution claims gated OFF: inert worker bez agent loop (requirement).
		// Recover-drvený requeue due stalled ostáva aktívny, len claim
		// queued investigácií je vypnutý (žiadaný inertný mód).
		return nil
	}
	// attempted — ID, ktoré tento sweep už skúsil claimnúť (úspech aj skip).
	// Riadok, ktorý po claime ostal queued (skipClaimForLLMHealth, chyba
	// claimu s rollbackom), sa tak vyberie najviac raz za sweep a cyklus
	// nemôže bežať donekonečna (terminačný dôkaz, AK-3).
	attempted := make(map[string]struct{})
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if m.freeSlots() <= 0 {
			// Slot budget vyčerpaný — sweep končí, bežiace chainy držia sloty;
			// ďalší tick claimuje zvyšok, keď sa slot uvoľní (AK-3).
			return nil
		}
		queued, err := m.investigations.ListByStates(ctx, StateQueued)
		if err != nil {
			return err
		}
		head := firstUnattempted(queued, attempted)
		if head == nil {
			// Celá fronta je v tomto sweepu pokusená → sweep končí.
			return nil
		}
		attempted[head.ID] = struct{}{}
		if err := m.claimAndSpawn(ctx, head); err != nil {
			m.log.Error("claim_failed", map[string]any{"id": head.ID, "err": err.Error()})
			// Belt-and-braces obnova (#108): ak riadok uviazol v investigating
			// (Update commit + Append zlyhal), preklop ho do stalled → ďalší tick
			// ho requeue-ne a claim sa opakuje (nie zaseknutý investigating = AK108).
			m.recoverFromClaimFailure(ctx, head)
		}
	}
}

// firstUnattempted — hlava čerstvej queued fronty: prvý riadok v poradí
// ListByStates (priority ASC, started_at NULLS FIRST, id — claim kontrakt,
// requirement), ktorý ešte nebol v tomto sweepu pokusený. Drží
// termináciu loopu v processDue: každý ďalší cyklus vyberá len nové ID.
func firstUnattempted(queued []*Investigation, attempted map[string]struct{}) *Investigation {
	for _, inv := range queued {
		if _, ok := attempted[inv.ID]; !ok {
			return inv
		}
	}
	return nil
}

// recoverFromClaimFailure — best-effort obnova po neúspešnom claimu.
// Číta persistovaný stav (Get), nie snapshot inv (ten je po failed claim už
// mutantovaný na investigating): ak riadok uviazol v investigating (queued→
// investigating Update commitol ale state_transition Append zlyhal — legacy path
// / rozštiepený row+event pár), preklopí ho do stalled. queued→stalled aj
// investigating→stalled sú legálne per prechodovú maticu; stalled je ne-terminálny
// retryable stav, takže ho processStalled ďalším tickom requeue-ne späť do queued a
// claim sa zopakuje. Ak riadok NIE je zaseknutý investigating (queued = re-claimov
// ateľný priamo; terminálny = niet prechodu), nechá ho tak. Neinventujú sa nové
// stavy. Best-effort: Get alebo prechod zlyhá → skip (claim_failed už zalogovaný).
// S1/S2 (atomický claim) 23505 okno zatvárajú; toto je obrana do hĺbky.
func (m *Manager) recoverFromClaimFailure(ctx context.Context, inv *Investigation) {
	got, err := m.investigations.Get(ctx, inv.ID)
	if err != nil {
		return
	}
	if got.State != StateInvestigating || !CanTransition(got.State, StateStalled) {
		return
	}
	if _, err := m.applyTransition(ctx, got, StateStalled, "claim_failed"); err != nil {
		return
	}
}

// processStalled — due stalled → queued (requeue); vyčerpané → failed;
// nie-due → nechaj stáť.
func (m *Manager) processStalled(ctx context.Context) error {
	stalled, err := m.investigations.ListByStates(ctx, StateStalled)
	if err != nil {
		return err
	}
	for _, inv := range stalled {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		due, exhaust, rErr := m.stalledReadiness(ctx, inv)
		if rErr != nil {
			return rErr
		}
		if exhaust {
			if e := m.exhaust(ctx, inv); e != nil {
				m.log.Error("exhaust_failed", map[string]any{"id": inv.ID, "err": e.Error()})
			}
			continue
		}
		if !due {
			continue
		}
		if _, e := m.requeue(ctx, inv); e != nil {
			m.log.Error("requeue_failed", map[string]any{"id": inv.ID, "err": e.Error()})
		}
	}
	return nil
}

// resume — obnova mid-flight investigácie (investigating/verifying) späť do
// queued s inv.state_transition „recovery_resume" eventom; reštart re-exekuuje
// (evidence persistuje, konverguje neskôr). Recovery je OPRAVA stavu po reštarte
// (nie runtime prechod), preto obchádza CanTransition maticu — investig→queued
// nie je legálna runtime hrana, ale je potrebná na kill -9 resume.
func (m *Manager) resume(ctx context.Context, inv *Investigation) (*Investigation, error) {
	from := inv.State
	inv.State = StateQueued
	if err := m.investigations.Update(ctx, inv); err != nil {
		return nil, err
	}
	payload, err := TransitionPayload{From: from, To: StateQueued, Attempt: inv.Attempt, Reason: "recovery_resume"}.Marshal()
	if err != nil {
		return nil, err
	}
	return inv, m.appendEvent(ctx, inv, EventTypeStateTransition, payload)
}

// RequeueDeadLetter — manuálny admin requeue zahodenej investigácie (requirement S3
// AK-3): DLQ riadok (E-17) → jeho investigation z failed späť do
// queued + attempt reset na 1. Prechod je MIMO CanTransition matice (failed je
// terminálny sink; admin requeue je OPRAVA stavu, nie runtime hrana — rovnaký
// precedens ako resume()): matica ostáva nedotknutá (state_test frozen).
// DLQ riadok po requeue OSTÁVA — UpdateAttempts(id, 1, reason nezmenený)
// zrkadlí resetovaný pokus; žiadny auto-Delete, žiadna auto-requeue slučka,
// žiadny SMTP (NON-goals). Requeue NIE je agent tool — volá ho
// výhradne admin API/GUI akcia.
//
// Chyby: neznámy DLQ riadok, cudzí entity_type, investigation mimo failed /
// neexistujúca ⇒ ErrNotRequeueable (API 409); iná chyba sa šíri (500).
func (m *Manager) RequeueDeadLetter(ctx context.Context, id string) error {
	if m.deadLetters == nil {
		return errors.New("investigate: dead letter store not wired")
	}
	dl, err := m.deadLetters.Get(ctx, id)
	if err != nil {
		var nf *ErrNotFound
		if errors.As(err, &nf) {
			return ErrNotRequeueable
		}
		return err
	}
	if dl.EntityType != "investigation" {
		return ErrNotRequeueable
	}
	if err := m.requeueFailed(ctx, dl.EntityID); err != nil {
		return err
	}
	// UpdateAttempts až PO úspešnom prechode: neúspešný requeue nesmie
	// prepísať forenzný stav DLQ riadku (reason ostáva verbatim).
	return m.deadLetters.UpdateAttempts(ctx, id, 1, dl.Reason)
}

// requeueFailed — failed→queued + attempt=1 (mimo matice, precedens resume()).
// Atomická cesta (vzor): port podporuje guarded UPDATE + event
// v jednej tx → žiadny rozštiepený row+event pár; changed=false = riadok nie
// je failed alebo neexistuje (čistý konflikt → ErrNotRequeueable). Legacy
// dráha pre in-memory faky: Get (guard stavu) → Update → appendEvent.
func (m *Manager) requeueFailed(ctx context.Context, id string) error {
	if fr, ok := m.investigations.(failedRequeuer); ok {
		changed, err := fr.RequeueFailed(ctx, id, 1, "admin_requeue")
		if err != nil {
			return err
		}
		if !changed {
			return ErrNotRequeueable
		}
		return nil
	}
	inv, err := m.investigations.Get(ctx, id)
	if err != nil {
		var nf *ErrNotFound
		if errors.As(err, &nf) {
			return ErrNotRequeueable
		}
		return err
	}
	if inv.State != StateFailed {
		return ErrNotRequeueable
	}
	inv.State = StateQueued
	inv.Attempt = 1
	// finished_at sa čistí (queued nie je terminálny stav; TstzOr nulový čas
	// mapuje na SQL NULL). StallReason zámerne ostáva — zrkadlí requeue()
	// (stalled→queued takisto nemaže posledný dôvod; claim gate ho potrebuje).
	inv.FinishedAt = time.Time{}
	if err := m.investigations.Update(ctx, inv); err != nil {
		return err
	}
	payload, err := TransitionPayload{From: StateFailed, To: StateQueued, Attempt: inv.Attempt, Reason: "admin_requeue"}.Marshal()
	if err != nil {
		return err
	}
	return m.appendEvent(ctx, inv, EventTypeStateTransition, payload)
}

// Recover — obnova po (re)štarte pracovníka z eventov, bez in-memory stavu
// (frozen spec l.63): pre každý non-terminal odvodi pokračovanie z posledného
// eventu. stalled: future NextRetryAt → keep; due → requeue; exhausted → failed.
// investigating/verifying bez pending retry → resume→queued. new/queued → nechaj
// (spracuje Run).
func (m *Manager) Recover(ctx context.Context) error {
	invs, err := m.investigations.ListByStates(ctx, nonTerminalWorkStates()...)
	if err != nil {
		return err
	}
	for _, inv := range invs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := m.recoverOne(ctx, inv); e != nil {
			m.log.Error("recover_failed", map[string]any{"id": inv.ID, "state": inv.State, "err": e.Error()})
		}
	}
	return nil
}

// recoverOne — jednonávrhová akcia Recover per investigácia (stalled→
// readiness vetvy, mid-flight→resume, new/queued→noop). Extrahovaná kvôli
// gocognit limitu; logovanie chyby ostáva na volajúcom loop.
func (m *Manager) recoverOne(ctx context.Context, inv *Investigation) error {
	switch inv.State {
	case StateStalled:
		due, exhaust, rErr := m.stalledReadiness(ctx, inv)
		if rErr != nil {
			return rErr
		}
		switch {
		case exhaust:
			return m.exhaust(ctx, inv)
		case due:
			_, e := m.requeue(ctx, inv)
			return e
		default:
			// future NextRetryAt → keep stalled.
		}
	case StateInvestigating, StateVerifying:
		_, e := m.resume(ctx, inv)
		return e
	default:
		// StateNew, StateQueued: already runnable; Run() ich claimne.
	}
	return nil
}

// Run — tickovací pracovník (frozen spec l.64): okamžitý prvý tick, potom každý
// interval. Pri ctx.Done skončí. Chyba v ticku je logovaná, pracovník beží ďalej.
func (m *Manager) Run(ctx context.Context) error {
	if err := m.processDue(ctx); err != nil {
		if ctx.Err() == nil {
			m.log.Error("process_failed", map[string]any{"err": err.Error()})
		}
	}
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Graceful join (review finding, issue req 4): prestaň claimovať a počkaj
			// na bežiace chainy — LLM volania sú ctx-bound (rýchly abort) a zápisy
			// prechodov bežia na odpojenom 10 s rozpočte, takže po návrate Run
			// nemá živú gorutinu. Recover ostáva mimo wg (samostatný startup path).
			m.wg.Wait()
			return ctx.Err()
		case <-ticker.C:
			// requirement #47 maintenance gate — pauza agentov
			if m.claimGate != nil && m.claimGate() {
				continue // maintenance pauza: tento tick neclaimuj (queued čaká)
			}
			if err := m.processDue(ctx); err != nil && ctx.Err() == nil {
				m.log.Error("process_failed", map[string]any{"err": err.Error()})
			}
		}
	}
}

// nonTerminalWorkStates — stavy, ktoré Recover.enumeruje (non-terminal pracovné
// stavy = blocking set).
func nonTerminalWorkStates() []State {
	return []State{StateNew, StateQueued, StateInvestigating, StateVerifying, StateStalled}
}

// mustID — 16-bajtový hex ID z crypto/rand; pri zriedkavej chybe padni na
// časovú pečiatku (vždy nenulová, unique-dostatočná pre faky aj produkciu).
func mustID() string {
	b := make([]byte, 16)
	if _, err := crand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format("20060102150405.000")))
	}
	return hex.EncodeToString(b)
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4: OnTerminal nil-safe hook — stalled/failed bez zmeny stavového stroja, ADR D6)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement remediation-2: ClaimGate per-tick pause seam — Options.ClaimGate + Manager.claimGate + NewManager nil-safe default; Run konzultuje gate pred každým claimom)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S1: atomicky claim — atomicClaimer port + claim prepaja queued→investigating row+event v jednej pgx tx cez executingChain; legacy draha pre in-memory faky)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S2: atomicky Trigger — createWithEventer port + Trigger prepaja Create + prvý new→queued event v jednej pgx tx (CreateWithEvent); legacy Create+applyTransition draha pre in-memory faky)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S3: processDue recovery po claim failure — recoverFromClaimFailure (Get persist stavu; zaseknutý investigating→stalled per matica; queued/terminálny noop, žiadne nové stavy) aby processStalled requeueol späť do queued)

// Generated/modified by AI Kilo, used model litellm/glm-5.3
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: Options.DeadLetters + Manager.deadLetters + failedRequeuer kapacita (atomic vzor #108) + RequeueDeadLetter/requeueFailed — failed→queued mimo matice per resume precedens, attempt reset 1, UpdateAttempts(1, reason nezmenený), DLQ riadok ostáva)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S2: Options.MaxConcurrent + Manager.maxConcurrent/wg/inflight; processDue claimuje do voľných slotov a každý chain beží v gorutine (claimOnly/claimAndSpawn/spawnChain/freeSlots); executingChain shutdown-abort guard (chain_abort_shutdown, AK-4) + Run ctx.Done → wg.Wait graceful join; claim obálka ostáva pre existujúce call-sites, processStalled/maintenance gate/#219 bez zmeny)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (M2: applyTransition + appendEvent idú cez appendNextEvent — bounded re-alokácia seq pri ErrEventSeqConflict, aby exhaust nezlyhal po commite failed riadku bez state_transition eventu a bez DLQ)
