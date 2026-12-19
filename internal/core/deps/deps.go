// Package deps — dependency registry + health ping (F-801, requirement
// §2.10 „Dependency Health & Graceful Degradation").
//
// Čo balík JE: stavový model závislostí (ok | degraded | down), ktorý
// konzumujú budúci odberatelia (healthz) — /healthz dependency-aware agregát (F-803,
// samostatný task), GUI badge (requirementx, web/ ešte nevzniklo) a metrika
// gnothective_deps_state (§2.8). Registry je KONFIGURAČNÝ útvar: F-801
// neukladá perzistenciu → žiadna DB tabuľa, žiadna migrácia (voľné číslo
// 000021 ostáva pre budúce potreby).
//
// Rozsah requirement a vedomé MIMO (§8)
//   - F-802 circuit breakery (error-rate threshold, half-open 60 s) MIMO:
//     „degraded" v tomto balíku NIE JE half-open — je to prechodový stav
//     po prvom zlyhaní, kým nie je potvrdený setrvávajúci outage. Circuit
//     breaker je per-call ochrana tool vrstvy, nie health registry.
//   - F-803 formát agregátu „db:ok, loki:degraded, smtp:down" + HTTP
//     readiness endpoint = samostatný task; tento balík dodáva rozhodnutie
//     (Ready — readiness zlyhá LEN pri down závislosti s kritickosťou
//     fatal) a stav (Snapshot), nie HTTP vrstvu.
//
// Slovná zásoba viazaná normou (nie ladením):
//   - kritickosti fatal|high|medium|low = stĺpec „Kritickosť" matice
//     §2.10 (570–582); DB je jediná FATAL (hard dependency)
//     kľúče matice sú mená závislostí (db, loki, llm, keycloak, ...).
//   - ping metódy a periódy = stĺpec „Metóda detekcie" tej istej matice:
//     DB pgx health ping 30 s, Loki /ready 60 s, LiteLLM /health/liveliness
//     60 s, Keycloak /realms/ashlin 120 s (F-801 znie to isté).
//   - kritickosť nie je env-prepisovateľná: je prísľubom matice degradácie
//     (kto/čo reaguje pri výpadku), nie operátorským parametrom. Konfig
//     (GNOT_DEPS_*) mení zoznam (GNOT_DEPS_DISABLED) a periody; meno a
//     kritickosť mení len zmena dokumentu.
//
// Layering (§4.5): core balík — importuje LEN stdlib. Telemetria
// sem nevstupuje žiadnym typom: metrické labely si stavia kompozičný koreň
// (cmd/gnothective) z Snapshotu, presne ako triage.DepthGauge (requirement).
// Store sa importovať nesmie a ani nemusí: DB probe je seam (Pinger),
// implementáciou je pgxpool.Pool z cmd — DSN teda NIKDY nevstúpi do
// registry (Spec.Endpoint pre typ db je zámerne prázdny).
package deps

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Type — trieda závislosti; určuje health-check metódu (§2.10
// stĺpec „Metóda detekcie"). Nie je to voľný reťazec: hodnota vstupuje do
// logov a future /healthz agregátu, t. j. musí byť bounded.
type Type string

const (
	TypeDB       Type = "db"       // pgx health ping (pool.Ping) — reuse existujúceho poolu
	TypeLoki     Type = "loki"     // GET {endpoint}/ready
	TypeLLM      Type = "llm"      // GET {endpoint}/health/liveliness (LiteLLM proxy)
	TypeKeycloak Type = "keycloak" // GET {endpoint} — realm root (issuer URL)
	// TypeSMTP — notifikačný transport (SMTP/outbox, §2.10 „smtp"
	// requirement, D3). NEMÁ HTTP endpoint: probe je transport-backed
	// (vlastný Pinger, nie HTTPPinger) — preto aj needsEndpoint výnimka.
	TypeSMTP Type = "smtp"
)

// AllTypes — bounded množina typov (chybové texty + test kompletnosti).
func AllTypes() []Type { return []Type{TypeDB, TypeLoki, TypeLLM, TypeKeycloak, TypeSMTP} }

func (t Type) valid() bool {
	switch t {
	case TypeDB, TypeLoki, TypeLLM, TypeKeycloak, TypeSMTP:
		return true
	}
	return false
}

// needsEndpoint — HTTP typy vyžadujú endpoint; db a smtp NIE.
//   - db: sekret (DSN zostáva v pooli, registry nesmie niesť pripúšťacie
//     údaje — AGENTS.md §Git/Issues),
//   - smtp: probe NIE JE HTTP GET (transport-backed seam, D3) — endpoint by
//     tu bol vymyslená URL, ktorú by HTTPPinger pingoval na nesprávny cieľ.
func (t Type) needsEndpoint() bool { return t != TypeDB && t != TypeSMTP }

// Criticality — kritickosť závislosti podľa matice §2.10.
// fatal = jediná tvrdá dependency (readiness padá len pri jej down, F-803).
type Criticality string

const (
	CriticalityFatal  Criticality = "fatal"
	CriticalityHigh   Criticality = "high"
	CriticalityMedium Criticality = "medium"
	CriticalityLow    Criticality = "low"
)

// AllCriticalities — bounded množina (chybové texty).
func AllCriticalities() []Criticality {
	return []Criticality{CriticalityFatal, CriticalityHigh, CriticalityMedium, CriticalityLow}
}

func (c Criticality) valid() bool {
	switch c {
	case CriticalityFatal, CriticalityHigh, CriticalityMedium, CriticalityLow:
		return true
	}
	return false
}

// State — výsledok health checku. ok|degraded|down sú hodnoty normy
// (F-803 agregát); unknown je implementačný stav „ešte nebolo merané" —
// príde do reči len v okne medzi štartom workera a prvým pingom, lebo
// ani optimistické ok, ani pesimistické down nie sú dôkaz. Odberateľ
// (healthz/GUI/metrica) si unknown mapuje sám; do F-803 reťazca sa
// povinne premietnuť nesmie (nie je to hodnota normy).
type State uint32

const (
	StateOK State = iota
	StateDegraded
	StateDown
	StateUnknown
)

// String — CANONICKÁ hodnota labelu `state` metriky deps_state (§2.8:
// labely bounded) aj budúcich healthz výstupov.
func (s State) String() string {
	switch s {
	case StateOK:
		return "ok"
	case StateDegraded:
		return "degraded"
	case StateDown:
		return "down"
	case StateUnknown:
		return "unknown"
	}
	return "unknown"
}

// Code — číselné kódovanie stavu na gauge gnothective_deps_state.
//
// Mapping (zdokumentovaný zámer, stav=ok je najtichší); hodnota rastie s
// závažnosťou, takže PromQL agregácie nad radiou bez rozlišovania labelu
// dávajú zmysel (max by(dep)(deps_state) = najhorší odhad stavu):
//
//	ok=0, degraded=1, down=2, unknown=3
//
// unknown je ÚMYSELNE nad down: „žiadny dôkaz" je na dashboardu horšia
// správa než zlý dôkaz — pesimistické triedenie zabráni tichej slepote,
// keď loop nenabehne. Alertovanie má ísť podľa presného labelu
// state="down" (analgia: pravidlo pre smtp), číslo je sekundárny
// signál pre agregácie a GUI badge (farba = severity prah).
func (s State) Code() float64 { return float64(s) }

// Pinger — health-check seam jedného ticku: nil = ok, chyba = zlyhanie.
// *pgxpool.Pool ju splňuje prirodzene (Ping(ctx)); HTTP pinger stavia
// HTTPPinger v probe.go. Vykonať sa MUSÍ s vlastným deadline kontextom
// (Run ho viaže cez ProbeTimeout) a správať sa korektne k zrušeniu.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Spec — konfiguračný záznam závislosti (polia F-801: typ, endpoint,
// check, interval, kritickosť; „check" je odvodený z typu podľa matice,
// preto nie je samostatným polom).
type Spec struct {
	Name        string        // label `dep` metriky + meno v agregátoch; unikatne v Registry
	Type        Type          // trieda check metódy
	Endpoint    string        // absolútna http/https URL; PRE TYPEDB PRÁZDNY (sekret rules)
	Interval    time.Duration // perióda pingu (F-801 defaulty; env-prepisovateľné)
	Criticality Criticality   // stĺpec matice §2.10

	// DegradedAfter — prah TRVANIA výpadku, po ktorom sa k stavu pridáva
	// dôvod s časom začiatku (D4, review finding: „notifikácie
	// nedoručované" musí byť pomenované, nie len stav degraded). 0 = prah
	// sa nesleduje (default pre všetky závislosti okrem smtp — issue
	// menuje práve smtp, ostatné dostanú prah až keď ho norma určí).
	// Hodnota je OPERÁTORSKÉ rozhodnutie (GNOT_SMTP_DEGRADED_AFTER), preto
	// prichádza z configu kompozičného koreňa — core nesmie importovať
	// config (vrstvenie §4.5).
	DegradedAfter time.Duration
}

// validate — kontrola wiringu (nie prevádzkového stavu): chybná montáž je
// fatálna pri štarte, ticho ignorovať sa nedá (fail-fast kultúra
// requirements: worker, ktorý ticho nepingá, by klamal health).
func (s Spec) validate() error {
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("deps: Dependency musí mať meno (label dep)")
	}
	if !s.Type.valid() {
		return fmt.Errorf("deps: %s: neznámy typ závislosti %q (povolené: %s)",
			s.Name, s.Type, joinTypes(AllTypes()))
	}
	if !s.Criticality.valid() {
		return fmt.Errorf("deps: %s: neznáma kritickosť %q (povolené: %s)",
			s.Name, s.Criticality, joinCriticalities(AllCriticalities()))
	}
	if s.Interval <= 0 {
		return fmt.Errorf("deps: %s: interval musí byť kladný, got %v", s.Name, s.Interval)
	}
	// Záporný prah by znamenal „dôvod hneď pri prvom zlyhaní" v tichom
	// obale — to je operátorská chyba, nie voľba (0 = vypnuté, kladná
	// hodnota = trvanie výpadku).
	if s.DegradedAfter < 0 {
		return fmt.Errorf("deps: %s: degraded_after nesmie byť záporný, got %v", s.Name, s.DegradedAfter)
	}
	if s.Type.needsEndpoint() {
		u, err := url.Parse(s.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("deps: %s: endpoint musí byť absolútna http/https URL s hostom, got %q",
				s.Name, s.Endpoint)
		}
	}
	return nil
}

// Unit — pár Spec + Pinger (montáž drží pokus aj periódiku pri sebe —
// ping bez periódy ani perióda bez pingeru nedávajú zmysel).
type Unit struct {
	Spec   Spec
	Pinger Pinger
}

// Status — jeden odčítaný stav závislosti (položka Snapshotu). Chybový text
// ZÁMERNE nie je jeho súčasťou: chybou sa smeruje do /healthz a breakdownu, kým
// zlyhanie má svoje miesto v logu (chyba DB pingu môže niesť hostiteľa —
// do health odpovede patrí rozhodnutie, nie forenzná stopa).
type Status struct {
	Name        string
	Type        Type
	State       State
	Criticality Criticality
	Interval    time.Duration
	CheckedAt   time.Time // nulový = ešte nebolo merané (StateUnknown)
	FailStreak  int       // aktuálne spojitých zlyhaní (0 = ok)
	Failures    int64     // súčet zlyhaní od štartu (monotónny, debug)
	// DownSince — začiatok AKTUÁLNEJ série zlyhaní (nulový = žiadne
	// zlyhanie v sérii / zotavené). Je to kotva pre dôvod eskalácie
	// (DegradationReason) — bez nej by odpoveď vedela len „down", nie
	// „down OD KEDY" (operátor musí vidieť trvanie výpadku).
	DownSince time.Time
	// DegradedAfter — prah trvania z Spec (0 = nesleduje sa); nesie sa v
	// snapshotе, aby odberateľ (cmd adaptér → /healthz) nemusel poznať
	// konfiguráciu závislosti.
	DegradedAfter time.Duration
}

// DegradationReason — dôvod eskalácie trvajúceho výpadku v tvare
// „<dep> unreachable ><prah> (od <RFC3339>)" (D4, review finding AK-2).
//
// Vráti "" kým:
//   - prah nie je nastavený (DegradedAfter == 0 → závislosť sa nesleduje),
//   - závislosť je ok/unknown (zotavenie dôvod ruší — stav nesie pravdu),
//   - výpadok netrvá aspoň prah (pod prahom je to blip, nie eskalácia).
//
// `now` je VSTUP (rovnaká kotva ako CheckedAt — žiadne time.Now() v knižnici
// stavu; pitfall note), aby bol dôvod deterministický v testoch aj v
// adaptéri, ktorý ho skladá.
func (s Status) DegradationReason(now time.Time) string {
	if s.DegradedAfter <= 0 || s.DownSince.IsZero() {
		return ""
	}
	if s.State != StateDegraded && s.State != StateDown {
		return ""
	}
	if now.Before(s.DownSince.Add(s.DegradedAfter)) {
		return ""
	}
	return fmt.Sprintf("%s unreachable >%s (since %s)",
		s.Name, formatOutage(s.DegradedAfter), s.DownSince.UTC().Format(time.RFC3339))
}

// formatOutage — prah v podobe, akú unesie veta v banneri: celé hodiny/minúty
// bez „0s" zvyšku (5m → „5m", nie „5m0s"), zlomkové hodnoty v tvare
// time.Duration. Dôvod: text číta operátor, nie parser — presnosť pod minútu
// nemá prevádzkový význam a „>5m0s" je šum v UI.
func formatOutage(d time.Duration) string {
	switch {
	case d > 0 && d%time.Hour == 0:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d > 0 && d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return d.String()
	}
}

// tickSource — minimálny tvar tickeru, ktorý ping loop potrebuje.
// Struct, nie interface: *time.Ticker.C je pole (nie metóda), takže obal
// zachováva tvar produkčného kódu (<-ticker.C, ticker.Stop()) nezmenený.
type tickSource struct {
	C    <-chan time.Time
	stop func()
}

func (t tickSource) Stop() {
	if t.stop != nil {
		t.stop()
	}
}

// realTick — produkčná defaulta: obalí stdlib ticker do tickSource.
func realTick(d time.Duration) tickSource {
	t := time.NewTicker(d)
	return tickSource{C: t.C, stop: t.Stop}
}

// entry — vnútorný stav jednej závislosti. Všetok zdieľaný stav je atomický:
// loop píše zo svojho goroutine, gauge callback a Snapshot čítajú z
// gorutiny metrického readera (rovnaké odôvodnenie ako triage.DepthGauge,
// inak by -race chytal data race).
type entry struct {
	spec   Spec
	pinger Pinger

	state   atomic.Uint32 // State
	streak  atomic.Int32  // spojité zlyhania
	fails   atomic.Int64  // súčet zlyhaní
	checked atomic.Int64  // unix nano posledného merania (0 = nikdy)
	// downSince — unix nano PRVÉHO zlyhania aktuálnej série (0 = žiadna
	// séria). Atomicky, lebo ho píše ping loop a čítajú Snapshot/gauge
	// z iných gorutín (rovnaké odôvodnenie ako state/checked; -race).
	downSince atomic.Int64

	// tick/now — injektovateľný zdroj času pre testy (nil → stdlib default:
	// time.NewTicker / time.Now). Vstup, nie globálny stav (pitfall note
	// precedent SupervisorDeps.Now). Produkcia ich nenasadí — behavior-neutral.
	tick func(time.Duration) tickSource
	now  func() time.Time
}

// Registry — konfiguračný zoznam závislostí + ich aktuálne stavy.
// Netransparentný typ: jednotky sú po NewRegistry nemenné (menia sa len
// stavy), preto Snapshot môže volať ktorákokoľvek gorutina bez zámku.
type Registry struct {
	units []*entry
}

// NewRegistry — overí montáž a postavi registry. Validuje KOLEKTNE (ako
// config.Load): operátor vidí všetky chyby naraz. Počiatočný stav každej
// jednotky je StateUnknown (prvý ping príde hneď v Run).
//
// Prázdny zoznam nie je platná montáž — worker na prázdnom registri by
// klamal, že degradácia sa sleduje (jednotlivé závislosti vypína
// GNOT_DEPS_DISABLED, nie táto funkcia).
func NewRegistry(units []Unit) (*Registry, error) {
	if len(units) == 0 {
		return nil, errors.New("deps: registry je prázdny — žiadna sledovaná závislosť")
	}
	unitsCopy := make([]*entry, 0, len(units))
	seen := make(map[string]bool, len(units))
	var errs []error
	for i, u := range units {
		if err := u.Spec.validate(); err != nil {
			errs = append(errs, fmt.Errorf("unit %d: %w", i, err))
			continue
		}
		if seen[u.Spec.Name] {
			errs = append(errs, fmt.Errorf("unit %d: %s: duplicitné meno závislosti", i, u.Spec.Name))
			continue
		}
		if u.Pinger == nil {
			errs = append(errs, fmt.Errorf("unit %d: %s: chýba pinger (unit bez pingeru ticho nepingá)", i, u.Spec.Name))
			continue
		}
		seen[u.Spec.Name] = true
		e := &entry{spec: u.Spec, pinger: u.Pinger}
		e.state.Store(uint32(StateUnknown))
		unitsCopy = append(unitsCopy, e)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return &Registry{units: unitsCopy}, nil
}

// Specs — konfiguračná časť registry v poradí montáže (statické info:
// meno, typ, interval, kritickosť).
func (r *Registry) Specs() []Spec {
	out := make([]Spec, 0, len(r.units))
	for _, e := range r.units {
		out = append(out, e.spec)
	}
	return out
}

// record — aplikuje výsledok jedného pokusu do stavového automatu a vráti
// starý a nový stav (volajúci loguje PRECHOD, nie každý tik — šum v Loki
// by znehodnotil jediný dôkaz o degradácii).
//
// Automat:
//   - úspech           → ok, streak=0 (zotavenie je okamžité: ping je
//     levný a falošná opatrnosť by meškala signál obnovy)
//   - prvé zlyhanie    → degraded (prechodový stav: jednotlivé zlyhanie
//     môže byť sieťový blip; maturita stavu predchádza flappingu a
//     falošnej readiness)
//   - druhé a ďalšie   → down (setrvávajúci outage; threshold je JEDINÁ
//     politika, ktorú requirement pridáva nad normou — zdokumentovaná tu
//     nie v kóde rozsypaná; F-802 half-open sem nepatrí)
func (e *entry) record(ok bool) (State, State) {
	old := State(e.state.Load())
	// now sa počíta PRVÝ (D4, review finding): down-since aj CheckedAt
	// musia niesť ten istý časový bod — dva rôzne time.Now() by v odpovedi
	// /healthz vyrobili „down od <neskôr než meranie>".
	now := e.now
	if now == nil {
		now = time.Now
	}
	nowTS := now().UTC()
	next := e.applyOutcome(ok, nowTS)
	e.state.Store(uint32(next))
	e.checked.Store(nowTS.UnixNano())
	return old, next
}

// applyOutcome — zapíše výsledok pokusu do počítadiel a vráti nový stav.
// Vyňaté z record (nestif): vetvy úspechu a zlyhania nesú
// vlastnú dokumentáciu automatu, record drží len spoločnú kotvu času —
// down-since aj checked musia ostať z JEDNÉHO time.Now.
func (e *entry) applyOutcome(ok bool, at time.Time) State {
	if ok {
		// Zotavenie ruší trvanie výpadku: dôvod eskalácie zaniká spolu so
		// stavom (inak by /healthz niesol „unreachable" pri zelenom depe).
		e.streak.Store(0)
		e.downSince.Store(0)
		return StateOK
	}
	n := e.streak.Add(1)
	e.fails.Add(1)
	// Prvé zlyhanie série = kotva down-since. Ďalšie zlyhania ju
	// NEPOSÚVAJÚ — inak by výpadok nikdy „nenarástol" na prah.
	if n == 1 {
		e.downSince.Store(at.UnixNano())
	}
	if n >= ConsecutiveFailuresForDown {
		return StateDown
	}
	return StateDegraded
}

// ConsecutiveFailuresForDown — koľko spojitých zlyhaní za sebou mení
// degraded na down. ROZHODNUTIE, NIE NORMA: F-801/F-803 definujú slovnú
// zásobu, nie počet zlyhaní. Hodnota 2 = „druhý po sebe idúci pokus je
// dôkaz" (jedno zlyhanie = blip → degraded). Zmena mení správanie
// readiness aj alertov, preto je konštantou s odkazom, nie parametrom.
const ConsecutiveFailuresForDown = 2

// Snapshot — aktuálny stav každej závislosti (poradie montáže). Určené
// pre: gauge callback (cmd), budúcí /healthz (F-803), GUI badge (requirementx).
func (r *Registry) Snapshot() []Status {
	out := make([]Status, 0, len(r.units))
	for _, e := range r.units {
		st := Status{
			Name:          e.spec.Name,
			Type:          e.spec.Type,
			State:         State(e.state.Load()),
			Criticality:   e.spec.Criticality,
			Interval:      e.spec.Interval,
			FailStreak:    int(e.streak.Load()),
			Failures:      e.fails.Load(),
			DegradedAfter: e.spec.DegradedAfter,
		}
		if ns := e.checked.Load(); ns > 0 {
			st.CheckedAt = time.Unix(0, ns).UTC()
		}
		if ns := e.downSince.Load(); ns > 0 {
			st.DownSince = time.Unix(0, ns).UTC()
		}
		out = append(out, st)
	}
	return out
}

// Ready — readiness rozhodnutie (F-803): zlyhá LEN pri
// závislosti s kritickosťou fatal v stave down. Unknown sa nepovažuje za
// down (štart služby ešte nič nezmeral); degradácia fatal dependency
// readiness nepadá — degradácia sa reportuje, služba žije (princip §2.10:
// „výpadok degraduje kvalitu, nikdy nezastaví službu“).
//
// samotný /healthz endpoint sem nepatrí (samostatný task) — toto je
// rozhodnutie, ktoré ten task spotrebuje.
func (r *Registry) Ready() bool {
	for _, e := range r.units {
		if e.spec.Criticality == CriticalityFatal && State(e.state.Load()) == StateDown {
			return false
		}
	}
	return true
}

func joinTypes(ts []Type) string {
	parts := make([]string, 0, len(ts))
	for _, t := range ts {
		parts = append(parts, string(t))
	}
	return strings.Join(parts, "|")
}

func joinCriticalities(cs []Criticality) string {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		parts = append(parts, string(c))
	}
	return strings.Join(parts, "|")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S8: record flatten — vetvy úspechu/zlyhania vyňaté do applyOutcome, nestif advisory; správanie nezmenené)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (EN baseline — degradation reason preložený do angličtiny („since"); prah a formát nezmenené)
