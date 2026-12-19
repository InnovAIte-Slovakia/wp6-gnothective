// Budget guard jednej investigácie (requirement F-303
// §2.3, §2.4:269–287).
//
// BudgetGuard stráži celkový rozpočet vyšetrovania, ktorý je SPOLOČNÝ pre
// lead-a aj všetky sub-agenty (nie per-agent): 600K tokenov (verifier má
// mini-cap 30K), 50 tool callov, 20 min wall-clock. K tomu per-agent maximá
// krokov (lead 50 z toho max 10 call_agent; search/verify 8; analyze 1;
// verifier 1) a per-call capy (search/verify 60K tok + 5 min, analyze 16K
// tok + 10 min, verifier 30K mini-cap). Pri 85 % spotrebe guard iba signalizuje
// núdzový stav (ShouldEmergencySummarize) — samotnú sumarizačnú inštrukciu
// vstrekne až caller (agentloop), guard drží single-responsibility.
//
// S-6a: vyhradená rezerva pre repair-class accounting. Normálne
// účtovanie (lead, sub-agenti, generic recovery) stopne na TokenTotal−rezerva;
// repair-class (citation repair turn) smie čerpať do rezervy až po TokenTotal —
// repair tak nikdy nezlyhá na budget_tokens, kým investigation ešte beží.
// Rezerva = min(50k, TokenTotal/10), odvodená z limitu (žiadny nový env knob).
//
// Čísla sú normatívne konštanty (pravidlo 1): menia sa IBA dve hodnoty
// cez env — TokenTotal cez GNOT_BUDGET_TOKENS a ToolCallTotal cez
// GNOT_BUDGET_CALLS, obe rieši cmd wiring pred konštrukciou (prepisom TokenTotal
// resp. ToolCallTotal v BudgetLimits). GNOT_BUDGET_CALLS je primárne CI e2e
// override (testovacie prostredia); produkčný default (50) zostáva jediným
// zdrojom pravdy a mení sa len kódom. Ostatné limity zostávajú kódové konštanty
// bez nových envov. Vyčerpanie produkuje typované chyby zhodné so StallReason
// hodnotami (stall.go) — tie mapuje až StallClassifier (requirement).
//
// ČISTÉ core jadro (D5 layering): stdlib-only, bez config/store/telemetry.
// now aj startedAt sú injekčné seamy; -race bezpečný cez sync.Mutex (agentloop
// bude guard volať z viacerých gorutín). Determinizmus: žiadny wall-clock ani
// math/rand okrem injekčného now; emergency pomer 85 % je celočíselný (žiadny
// float na hranici, pitfall note).
package investigate

import (
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AgentKind — druh agenta v investigácii. Lead koordinuje a volá sub-agentov
// (call_agent), search/verify hľadajú a overujú dôkazy, analyze syntetizuje
// jeden záver, verifier vydáva finálny verdikt (F-303).
type AgentKind int

const (
	// LeadAgent — koordinujúci agent; max 50 krokov, z toho max 10 call_agent.
	LeadAgent AgentKind = iota
	// SearchAgent — vyhľadávací sub-agent (max 8 krokov).
	SearchAgent
	// VerifyAgent — overovací sub-agent (max 8 krokov).
	VerifyAgent
	// AnalyzeAgent — syntetizačný sub-agent (max 1 krok).
	AnalyzeAgent
	// VerifierAgent — finálny overovateľ (max 1 krok, mini-cap 30K tok/call).
	VerifierAgent
)

// String — kanonické meno agenta (použité v Error() a logoch).
func (a AgentKind) String() string {
	switch a {
	case LeadAgent:
		return "lead"
	case SearchAgent:
		return "search"
	case VerifyAgent:
		return "verify"
	case AnalyzeAgent:
		return "analyze"
	case VerifierAgent:
		return "verifier"
	default:
		return "unknown"
	}
}

// CallKind — druh akcie v rámci kroku agenta. Všetky tri sa počítajú do
// spoločného počtu callov (50) aj do per-agent krokov; call_agent je špecifický
// tým, že leadovi započítava aj do samostatného sub-limitu call_agent (max 10).
type CallKind int

const (
	// CallTool — agent požiadal o nástroj (read-only whitelist, requirement).
	CallTool CallKind = iota
	// CallAgent — lead vyvolal sub-agenta (call_agent sub-limit leada).
	CallAgent
	// Refetch — opätovné načítanie staršieho dôkazu (počítané do shared pool).
	Refetch
)

// String — kanonické meno akcie.
func (c CallKind) String() string {
	switch c {
	case CallTool:
		return "tool"
	case CallAgent:
		return "agent"
	case Refetch:
		return "refetch"
	default:
		return "unknown"
	}
}

// PerCallCap — maximálny tokenový a wall-clock rozpočet pre JEDEN call daného
// druhu. Pre search/verify a analyze majú vlastnú hodnotu; lead a verifier
// nemajú per-call token cap (verifier má namiesto toho mini-cap, nižšie).
type PerCallCap struct {
	// MaxTokens — tokenový strop callu (0 = bez stropu).
	MaxTokens int
	// MaxDuration — wall-clock strop callu (0 = bez per-call stropu).
	MaxDuration time.Duration
}

// BudgetLimits — normatívne limity rozpočtu investigácie. Predvolené hodnoty
// z DefaultBudgetLimits sú záväzné (§2.3/§2.4); cmd
// prepíše iba TokenTotal z GNOT_BUDGET_TOKENS pred konštrukciou guardu.
type BudgetLimits struct {
	// TokenTotal — spoločný tokenový rozpočet investigácie (default 1000000).
	TokenTotal int
	// VerifierMiniCap — per-call token cap pre verifiera (default 30000).
	VerifierMiniCap int
	// ToolCallTotal — spoločný počet callov lead + sub-agenty (default 100).
	ToolCallTotal int
	// WallClock — wall-clock rozpočet celej investigácie (default 20 min).
	WallClock time.Duration
	// LeadMaxSteps — max krokov leada (default 100).
	LeadMaxSteps int
	// LeadMaxCallAgent — max call_agent krokov leada (default 10).
	LeadMaxCallAgent int
	// SubAgentMaxSteps — max krokov search/verify sub-agenta (default
	// DefaultSubAgentMaxSteps = 20; review finding #249, §E4.4, D4 majiteľa —
	// 8 → 20 kvôli hĺbke overovania hypotézy viacerými dopytmi; merací záväzok
	// D4 viď doc DefaultSubAgentMaxSteps).
	SubAgentMaxSteps int
	// AnalyzeMaxSteps — max krokov analyze sub-agenta (default 1).
	AnalyzeMaxSteps int
	// VerifierMaxSteps — max krokov verifiera (default 1).
	VerifierMaxSteps int
	// SearchVerifyCap — per-call cap pre search/verify (60000 tok + 5 min).
	SearchVerifyCap PerCallCap
	// AnalyzeCap — per-call cap pre analyze (16000 tok + 10 min).
	AnalyzeCap PerCallCap
	// EmergencyRatio — pomer (0.85), od ktorého guard signalizuje núdzu.
	EmergencyRatio float64
}

// DefaultToolCallTotal — produkčný single-source-of-truth pre spoločný počet
// tool callov (100). Nemenná kódová konštanta (pravidlo 1); prepisuje ju
// len env GNOT_BUDGET_CALLS (primárne CI e2e) cez ResolveToolCallTotal.
const DefaultToolCallTotal = 100

// DefaultSubAgentMaxSteps — produkčný single-source-of-truth pre max krokov
// search/verify sub-agenta (review finding, §E4.4, rozhodnutie
// majiteľa D4: 8 → 20). Literál existuje LEN tu (vzor DefaultToolCallTotal):
// DefaultBudgetLimits ho číta, budget guard aj sub-agent enforcement idú cez
// DefaultBudgetLimits — žiadny druhý zdroj pravdy (parita
// subagent.go:subAgentMaxSteps, pin v subagent_test.go).
//
// D4 merací záväzok (§8 D4): 20 krokov je 2,5× pôvodných 8 a zvyšuje
// nákladové riziko R-46, preto sa KAŽDÝ sub-agentný beh meria
// (gnothective_subagent_steps_used + gnothective_subagent_tokens, per-run).
// Ak priemerná spotreba presiahne 12 krokov alebo tokeny/investigáciu stúpnu
// o viac než 20 %, cap sa vracia na 12 a prehodnocuje sa až s dátami.
// Reťazenie je vylúčené fork-bomb guardom (call_agent nie je v žiadnom
// sub-agent whiteliste), takže 20 krokov sa nedá premnožiť do vetvenia.
const DefaultSubAgentMaxSteps = 20

// RepairReserveCeiling — strop vyhradenej rezervy pre repair-class accounting
// (S-6a). Rezerva sa ODVODZUJE z TokenTotal
// min(RepairReserveCeiling, TokenTotal/10) — nie je to nový config knob. Pri
// veľmi malom GNOT_BUDGET_TOKENS sa rezerva zmenší úmerne (min klauzula);
// guard nikdy nevyhradí viac ako desatinu rozpočtu.
const RepairReserveCeiling = 50000

// EnvBudgetCalls — env premenná na prepis ToolCallTotal (GNOT_BUDGET_CALLS).
// Jediný prepisovateľný limit okrem GNOT_BUDGET_TOKENS; primárne CI e2e override
// (testovacie prostredia), nie produkčný knob. Produkčný guardrail zostáva
// kódová konštanta DefaultToolCallTotal (100).
const EnvBudgetCalls = "GNOT_BUDGET_CALLS"

// DefaultBudgetLimits — normatívne predvolené limity (F-303).
// Env-prepisovateľné sú TokenTotal (GNOT_BUDGET_TOKENS, rieši cmd wiring) a
// ToolCallTotal (GNOT_BUDGET_CALLS, ResolveToolCallTotal); guard ich ďalej
// nerieši (cmd concern).
func DefaultBudgetLimits() BudgetLimits {
	return BudgetLimits{
		TokenTotal:       1000000,
		VerifierMiniCap:  30000,
		ToolCallTotal:    DefaultToolCallTotal,
		WallClock:        20 * time.Minute,
		LeadMaxSteps:     DefaultToolCallTotal,
		LeadMaxCallAgent: 10,
		SubAgentMaxSteps: DefaultSubAgentMaxSteps,
		AnalyzeMaxSteps:  1,
		VerifierMaxSteps: 1,
		SearchVerifyCap:  PerCallCap{MaxTokens: 60000, MaxDuration: 5 * time.Minute},
		AnalyzeCap:       PerCallCap{MaxTokens: 16000, MaxDuration: 10 * time.Minute},
		EmergencyRatio:   0.85,
	}
}

// ResolveToolCallTotal — ToolCallTotal s env override (GNOT_BUDGET_CALLS).
// Fail-safe: neprítomná/prázdna/nečíselná/nenulová-záporná hodnota →
// DefaultToolCallTotal (50). Produkčný default zostáva jediným zdrojom pravdy;
// prepis je len env (primárne CI e2e testovacie prostredia). Malé int, žiadne
// nebezpečné zúženie (pitfall note).
func ResolveToolCallTotal() int {
	return resolveIntEnvOverride(EnvBudgetCalls, DefaultToolCallTotal)
}

// resolveIntEnvOverride — fail-safe parser budget env override (GNOT_BUDGET_
// CALLS; zrkadlo intVar logiky z config.go pre GNOT_BUDGET_TOKENS, ale fail-safe
// namiesto fail-fast): unset/empty/invalid/nonpositive → default. lookup je
// seam pre testy (produkcia os.LookupEnv). Nulová/nenulová-záporná hodnota sa
// odmieta (nonpositive → default), čím guardrail zostáva zachovaný aj pri
// preklepe v env (pitfall note: žiadne nebezpečné zúženie, malé int).
func resolveIntEnvOverride(name string, def int) int {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// Sentinelly vyčerpania rozpočtu (typované ako bežné error hodnoty). Textové
// tokeny (budget_tokens/budget_calls/budget_wall) sú zhodné so StallReason
// hodnotami v stall.go, aby ich StallClassifier (requirement) rozoznal cez errors.As.
var (
	// ErrBudgetTokens — spoločný tokenový rozpočet je vyčerpaný.
	ErrBudgetTokens = errorString("budget_tokens: token budget exhausted")
	// ErrBudgetCalls — spoločný počet tool callov je vyčerpaný.
	ErrBudgetCalls = errorString("budget_calls: tool-call budget exhausted")
	// ErrBudgetWall — wall-clock rozpočet investigácie je vyčerpaný.
	ErrBudgetWall = errorString("budget_wall: wall-clock budget exhausted")
)

// errorString — jednoduchý nosič chyby bez potreby balíka errors (reťazec).
type errorString string

func (e errorString) Error() string { return string(e) }

// ErrAgentStepLimit — per-agent vnútorný limit krokov je vyčerpaný (F-303:
// „per-agent max steps sú vnútorné limity"). What rozlišuje všeobecný limit
// kroku (prázdne) od call_agent sub-limitu leada („call_agent").
type ErrAgentStepLimit struct {
	Agent AgentKind
	Limit int
	What  string
}

func (e *ErrAgentStepLimit) Error() string {
	if e.What != "" {
		return "agent_step_limit: " + e.Agent.String() + " reached " + e.What +
			" limit " + itoa(e.Limit)
	}
	return "agent_step_limit: " + e.Agent.String() + " reached step limit " +
		itoa(e.Limit)
}

// ErrPerCallCapExceeded — plánovaný call prekračuje per-call token cap daného
// agenta (search/verify 60K, analyze 16K).
type ErrPerCallCapExceeded struct {
	Agent   AgentKind
	Cap     int
	Planned int
}

func (e *ErrPerCallCapExceeded) Error() string {
	return "per_call_cap_exceeded: " + e.Agent.String() + " planned " +
		itoa(e.Planned) + " tokens exceeds cap " + itoa(e.Cap)
}

// ErrVerifierMiniCap — verifierov plán prekračuje mini-cap (30K tok/call).
type ErrVerifierMiniCap struct {
	Cap     int
	Planned int
}

func (e *ErrVerifierMiniCap) Error() string {
	return "verifier_mini_cap: planned " + itoa(e.Planned) +
		" tokens exceeds verifier cap " + itoa(e.Cap)
}

// itoa — kladné int na reťazec bez importu strconv (záporné sa v limitoch
// nevyskytuje; guard pracuje len s nezápornými počtami).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// BudgetUsed — spotreba rozpočtu k danému okamihu; končí v reporte
// §2.4: budget_used {tool_calls, tokens, wall_clock_s}).
type BudgetUsed struct {
	// ToolCalls — počet využítí shared tool-call poolu (lead + sub-agenty).
	ToolCalls int
	// Tokens — počet spotrebovaných tokenov zo spoločného poolu.
	Tokens int
	// WallClockS — uplynutý wall-clock čas investigácie v sekundách.
	WallClockS int64
	// TokensRejected — review finding: tokeny ZAMIETNUTÝCH odpovedí nad cap.
	// Pool ich neprijíma (Tokens ich neobsahuje), ale poskytovateľ ich už
	// naúčtoval — miera skutočného overshootu behu. Additívne pole so
	// snake_case tagom (staršie reporty kľúč nemajú; existujúce polia
	// zostávajú bez tagu — spätná kompatibilita).
	TokensRejected int64 `json:"tokens_rejected,omitempty"`
	// ResponsesRejected — review finding: počet LLM odpovedí zamietnutých
	// prekročením token capu (každá zamietnutá odpoveď = jeden zabuchnutý turn).
	ResponsesRejected int `json:"responses_rejected,omitempty"`
}

// BudgetGuard — strážca rozpočtu jednej investigácie. Nie je viazaný na store/
// config: limity dodá konštruktor (cmd z DefaultBudgetLimits + env override),
// čas cez now seam a začiatok cez Begin. Je race-free pod „go test -race"
// (sync.Mutex), lebo agentloop bude guard zdieľať medzi gorutínami.
//
// Model účtovania turn-class → cap (review finding)
//   - TokenTotal: KAŽDÝ LLM request — lead turn, sub-agent step, quorum
//     verifier aj parse/citation repair — spotrebúva tokeny cez AccountTokens
//     (in+out za odpoveď). Zamietnutá odpoveď (ErrBudgetTokens) pool NEZMENÍ,
//     ale zapíše sa do tokensRejected/responsesRejected — poskytovateľ ju už
//     naúčtoval, takže overshoot je merateľný (BudgetUsed).
//   - ToolCallTotal: tool akcie navyše spotrebúvajú shared call pool cez
//     AccountCall — lead CallTool/Refetch, sub-agent CallTool, verifier
//     CallTool aj call_agent spawn (jeden slot za každý).
//   - Citation repair (AccountTokensRepair) čerpá z vyhradenej rezervy V RÁMCI
//     TokenTotal (repairReserve, S-6a #198) — normálne turny stopnú na
//     TokenTotal−rezerva, repair smie až po TokenTotal.
//   - Quorum verifier má navyše per-call mini-cap 30K (AllowCall) — budgeting
//     hranica callu, nie shared poolu.
//   - Wall clock je SAMOSTATNÝ cap (WallClock), neúčtuje sa cez Add* metódy.
type BudgetGuard struct {
	limits BudgetLimits
	now    func() time.Time

	mu sync.Mutex
	// startedAt/begun — začiatok investigácie (wall-clock dedukcia).
	startedAt time.Time
	begun     bool
	// tokensUsed — spotreba zo spoločného tokenového poolu.
	tokensUsed int
	// toolCallsUsed — spoločný počet callov (lead + sub-agenty, max 50).
	toolCallsUsed int
	// tokensRejected/responsesRejected — review finding: overshoot
	// accounting zamietnutých odpovedí (pool sa nemení — accountTokens).
	tokensRejected    int
	responsesRejected int
	// agentSteps — per-agent počítadlo krokov kľúčované podľa AgentKind.
	agentSteps map[AgentKind]int
	// callAgentSteps — koľko call_agent krokov už lead urobil (max 10).
	callAgentSteps int
	// emergencyTripped — monotónna vlajka: raz true ostane true (85 %).
	emergencyTripped bool
	// repairReserve — vyhradená časť tokenového poolu pre repair-class
	// účtovanie (S-6a): min(RepairReserveCeiling, TokenTotal/10)
	// odvodená pri konštrukcii z limits.TokenTotal (env override už aplikovaný).
	repairReserve int
}

// NewBudgetGuard — konštruktor. now je clock seam pre wall-clock a per-call
// deadline (nil → time.Now). TokenTotal v limits už nesie prípadný env override
// (GNOT_BUDGET_TOKENS) — guard ho ďalej nerieši (cmd concern). Rezerva pre
// repair-class accounting sa odvodí z (už finalného) TokenTotal.
func NewBudgetGuard(limits BudgetLimits, now func() time.Time) *BudgetGuard {
	if now == nil {
		now = time.Now
	}
	return &BudgetGuard{
		limits:        limits,
		now:           now,
		agentSteps:    make(map[AgentKind]int),
		repairReserve: repairReserveFor(limits.TokenTotal),
	}
}

// repairReserveFor — rezerva = min(RepairReserveCeiling, total/10); nekladný
// total → 0 (fail-safe, guard nemá čo vyhradiť).
func repairReserveFor(total int) int {
	if total <= 0 {
		return 0
	}
	if reserve := total / 10; reserve < RepairReserveCeiling {
		return reserve
	}
	return RepairReserveCeiling
}

// RepairReserve — veľkosť vyhradenej rezervy pre repair-class accounting
// (nemenná počas behu guardu). Slúži na audit/debug (loop log pri dosiahnutí
// normálnej hranice) a testom.
func (g *BudgetGuard) RepairReserve() int {
	return g.repairReserve
}

// RepairReserveRemaining — koľko tokenov ešte ostáva do plného TokenTotal
// (t. j. koľko smie repair-class accounting ešte vyčerpať). Používa ho
// elimination repair turn (review finding, §E2.5): ak rezerva
// nestačí, turn sa NEZAČNE a outcome=skipped_budget — rovnaké dnešné správanie
// ako pri vyčerpanom repair budgete (žiadny LLM request navyše).
func (g *BudgetGuard) RepairReserveRemaining() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	remaining := g.limits.TokenTotal - g.tokensUsed
	if remaining < 0 {
		return 0
	}
	return remaining
}

// NormalTokenLimit — hranica normálneho (non-repair) tokenového účtovania =
// TokenTotal − rezerva. Repair-class accounting smie ísť až po TokenTotal.
func (g *BudgetGuard) NormalTokenLimit() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.normalTokenLimitLocked()
}

// normalTokenLimitLocked — normalTokenLimit pod mutexom (fail-safe 0).
func (g *BudgetGuard) normalTokenLimitLocked() int {
	limit := g.limits.TokenTotal - g.repairReserve
	if limit < 0 {
		return 0
	}
	return limit
}

// Begin — začne investigáciu; od tohto času sa meria wall-clock (now − startedAt
// oproti WallClock) a odvodzuje sa investigation wall deadline.
func (g *BudgetGuard) Begin(startedAt time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.startedAt = startedAt
	g.begun = true
}

// AccountTokens — normálne (non-repair) pripočítanie n tokenov do spoločného
// poolu. Prekročenie NORMÁLNEJ hranice TokenTotal−rezerva vracia ErrBudgetTokens
// a pool sa NEmení (zamietnuté) — rezerva zostáva nedotknutá pre repair turn
// (S-6a). Normálny tok tak zastaví skôr (graceful stop), investigation
// sa uzavrie a repair-class accounting môže ešte čerpať rezervu.
func (g *BudgetGuard) AccountTokens(n int) error {
	return g.accountTokens(n, false)
}

// AccountTokensRepair — repair-class pripočítanie tokenov (citation repair
// turn): smie čerpať DO rezervy, teda až po plný TokenTotal (S-6a).
// Prekročenie TokenTotal vracia ErrBudgetTokens (skutočné vyčerpanie — repair
// väčší než zvyšok celkového rozpočtu zlyhá rovnako ako predtým; to je jediná
// prípustná budget_tokens vetva repairu, keď investigation ešte beží).
func (g *BudgetGuard) AccountTokensRepair(n int) error {
	return g.accountTokens(n, true)
}

// accountTokens — spoločná implementácia oboch accounting tried (S107:
// trieda ako bool, nie nové parametre na AccountTokens). repair=true drží plný
// TokenTotal, repair=false normálnu hranicu TokenTotal−rezerva.
func (g *BudgetGuard) accountTokens(n int, repair bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n <= 0 {
		return nil
	}
	limit := g.limits.TokenTotal
	if !repair {
		limit = g.normalTokenLimitLocked()
	}
	if g.tokensUsed+n > limit {
		// review finding: zamietnutá odpoveď je už naúčtovaná
		// poskytovateľom — zapíš overshoot (pool ostáva nezmenený).
		g.tokensRejected += n
		g.responsesRejected++
		return ErrBudgetTokens
	}
	g.tokensUsed += n
	return nil
}

// AccountCall — započíta jeden krok: zvýši spoločný počítadlo callov (50) AJ
// per-agent počítadlo krokov, a pre leadov CallAgent aj call_agent sub-limit
// (10). Poradie kontrol: najprv vnútorné per-agent limity (call_agent sub-limit
// leada, potom všeobecný per-agent limit), až potom spoločný budget — budget je
// vonkajší/vyšetrovací strop (v Exhausted dominuje), per-agent limity sú vnútorné
// tvrdé zarážky ktoré zastavia konkrétného agenta skôr.
//
// Worker-count poznámka (F-303 aritmetika 10 call_agent × 8 krokov): guard
// NEnásobí per-agent limity ako súčin — stráži iba per-agent počítadlá; celkový
// súčin je na orchestrácii (agentloop), nie na guardu.
func (g *BudgetGuard) AccountCall(agent AgentKind, callKind CallKind) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	// Vnútorný per-agent limit: call_agent sub-limit leada (iba pre CallAgent).
	if agent == LeadAgent && callKind == CallAgent &&
		g.callAgentSteps >= g.limits.LeadMaxCallAgent {
		return &ErrAgentStepLimit{Agent: LeadAgent, Limit: g.limits.LeadMaxCallAgent, What: "call_agent"}
	}
	// Vnútorný per-agent limit: všeobecný max krokov agenta.
	if max := g.agentMaxSteps(agent); g.agentSteps[agent] >= max {
		return &ErrAgentStepLimit{Agent: agent, Limit: max}
	}
	// Vonkajší spoločný budget (až po per-agent; budget „prevláda" v reporting).
	if g.toolCallsUsed >= g.limits.ToolCallTotal {
		return ErrBudgetCalls
	}

	// Commit: spoločný pool + per-agent krok + voliteľne call_agent sub-limit.
	g.toolCallsUsed++
	g.agentSteps[agent]++
	if agent == LeadAgent && callKind == CallAgent {
		g.callAgentSteps++
	}
	return nil
}

// agentMaxSteps — normatívny max krokov pre druh agenta (unknown → 0, fail-closed).
func (g *BudgetGuard) agentMaxSteps(agent AgentKind) int {
	switch agent {
	case LeadAgent:
		return g.limits.LeadMaxSteps
	case SearchAgent, VerifyAgent:
		return g.limits.SubAgentMaxSteps
	case AnalyzeAgent:
		return g.limits.AnalyzeMaxSteps
	case VerifierAgent:
		return g.limits.VerifierMaxSteps
	default:
		return 0
	}
}

// AllowCall — per-call token gate: overí, či plánovaných plannedTokens tokenov
// ne prekročí cap daného agenta (search/verify 60K, analyze 16K) ani verifier
// mini-cap (30K). Neaplikuje sa na shared počítadlá — iba brána plánovania callu.
func (g *BudgetGuard) AllowCall(agent AgentKind, _ CallKind, plannedTokens int) error {
	// Verifier: per-call cap = mini-cap (30K).
	if agent == VerifierAgent && plannedTokens > g.limits.VerifierMiniCap {
		return &ErrVerifierMiniCap{Cap: g.limits.VerifierMiniCap, Planned: plannedTokens}
	}
	// search/verify/analyze: per-call token cap; lead/verifier cap nemajú.
	if cap := g.perCallCap(agent); cap.MaxTokens > 0 && plannedTokens > cap.MaxTokens {
		return &ErrPerCallCapExceeded{Agent: agent, Cap: cap.MaxTokens, Planned: plannedTokens}
	}
	return nil
}

// perCallCap — per-call token cap podľa agenta (verifier riešený v AllowCall
// cez mini-cap, nie tu).
func (g *BudgetGuard) perCallCap(agent AgentKind) PerCallCap {
	switch agent {
	case SearchAgent, VerifyAgent:
		return g.limits.SearchVerifyCap
	case AnalyzeAgent:
		return g.limits.AnalyzeCap
	default:
		return PerCallCap{}
	}
}

// perCallDuration — per-call wall-clock cap podľa agenta (0 = lead/verifier
// nemajú per-call strop, platí pre nich investigation wall deadline).
func (g *BudgetGuard) perCallDuration(agent AgentKind) time.Duration {
	switch agent {
	case SearchAgent, VerifyAgent:
		return g.limits.SearchVerifyCap.MaxDuration
	case AnalyzeAgent:
		return g.limits.AnalyzeCap.MaxDuration
	default:
		return 0
	}
}

// CallDeadline — deadline pre call agenta = min(now + per-call cap, investigation
// wall deadline). Caller aplikuje ctx deadline z tohto času. Lead/verifier nemajú
// per-call cap → vrátia investigation wall deadline.
func (g *BudgetGuard) CallDeadline(agent AgentKind, _ CallKind) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	wallDeadline := g.wallDeadlineLocked()
	dur := g.perCallDuration(agent)
	if dur <= 0 {
		return wallDeadline
	}
	perCallDeadline := g.now().Add(dur)
	if perCallDeadline.After(wallDeadline) {
		return wallDeadline
	}
	return perCallDeadline
}

// wallDeadlineLocked — absolútny wall-clock deadline investigácie (startedAt +
// WallClock); ak guard ešte nebeginol, deadline od teraz.
func (g *BudgetGuard) wallDeadlineLocked() time.Time {
	if g.begun {
		return g.startedAt.Add(g.limits.WallClock)
	}
	return g.now().Add(g.limits.WallClock)
}

// ShouldEmergencySummarize — true keď used/total >= EmergencyRatio (85 %); vlajka
// je monotónna (raz true ostane true aj pri 90 %/100 %). Vracia zostávajúci počet
// tokenov (total − used). guard iba signalizuje; sumarizačnú inštrukciu vstrekne
// caller (agentloop) — single-responsibility.
func (g *BudgetGuard) ShouldEmergencySummarize() (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	total := g.limits.TokenTotal
	used := g.tokensUsed
	if used < 0 {
		used = 0
	}
	if total <= 0 {
		return g.emergencyTripped, 0
	}
	// used/total >= ratio bez float zaokrúhľovania na hranici: used*100 >=
	// total*pct, kde pct = round(ratio*100) (0.85 -> 85). Exaktná celočíselná
	// hranica (pitfall note): 510000/600000 -> true, 509900/600000 -> false.
	pct := int64(math.Round(g.limits.EmergencyRatio * 100.0))
	if int64(used)*100 >= int64(total)*pct {
		g.emergencyTripped = true
	}
	return g.emergencyTripped, total - used
}

// Exhausted — prvý zásah normatívneho vyčerpania v poradí tokens → calls → wall,
// spolu s klasifikovateľným StallReason (budget_tokens/budget_calls/budget_wall)
// a typovanou chybou. Žiadne vyčerpanie → ("", nil).
func (g *BudgetGuard) Exhausted() (StallReason, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.exhaustedLocked()
}

func (g *BudgetGuard) exhaustedLocked() (StallReason, error) {
	// S-6a: normálne turny sú vyčerpané už na hranici
	// TokenTotal−rezerva (investigation sa uzavrie; repair ešte môže čerpať
	// rezervu). Repair-class accounting túto hranicu ignoruje, ale Exhausted()
	// je klasifikácia normálneho toku — rezerva sa do „vyčerpania" nepočíta.
	if g.tokensUsed >= g.normalTokenLimitLocked() {
		return StallReasonBudgetTokens, ErrBudgetTokens
	}
	if g.toolCallsUsed >= g.limits.ToolCallTotal {
		return StallReasonBudgetCalls, ErrBudgetCalls
	}
	if g.wallExhaustedLocked() {
		return StallReasonBudgetWall, ErrBudgetWall
	}
	return "", nil
}

// WallExhausted — true keď uplynutý wall-clock (now − startedAt) dosiahol
// WallClock (20 min); hranica je inkluzívna (>=).
func (g *BudgetGuard) WallExhausted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.wallExhaustedLocked()
}

func (g *BudgetGuard) wallExhaustedLocked() bool {
	if !g.begun {
		return false
	}
	return g.now().Sub(g.startedAt) >= g.limits.WallClock
}

// BudgetUsed — aktuálna spotreba (tool_calls, tokens, wall_clock_s) pre report.
func (g *BudgetGuard) BudgetUsed() BudgetUsed {
	g.mu.Lock()
	defer g.mu.Unlock()
	var wallS int64
	if g.begun {
		wallS = int64(g.now().Sub(g.startedAt).Seconds())
	}
	return BudgetUsed{
		ToolCalls:         g.toolCallsUsed,
		Tokens:            g.tokensUsed,
		WallClockS:        wallS,
		TokensRejected:    int64(g.tokensRejected),
		ResponsesRejected: g.responsesRejected,
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
