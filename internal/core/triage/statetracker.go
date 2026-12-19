// requirement — pasívny StateTracker: ON/OFF inventár CONDITION flowov (GitLab
// F-202, §2.2 "StateTracker — presný v1 scope").
//
// Čo je: per-flow stav (ON = CONDITION events prichádzajú, OFF = ticho),
// last_seen, počet eventov a trend z Orbit environment-summary. Exponuje ho
// `GET /api/v1/flows` + `GET /api/v1/flows/{name}`.
//
// Čo NEROBÍ — záväzné vymedzenie v1 (rozhodnutie 09-04, B3)
//   - NEtvorí problem_instance, nespúšta investigácie ani notifikácie
//   - negeneruje prechodové udalosti (OFF→ON recovery / dlhodobý DOWN): tie
//     vstupujú do kanála anomálií až vo v2
//   - nedotýka sa Problem Store (ani seam na neho nemá — jediná write cesta
//     sem je L1 kanál L1StateTrack, l1.go:66)
//
// Dôvod pasivity: týmto kanálom ide 68 % denného objemu; keby
// prechod vytvoril problém, rozhodli by sme funnel (~20/deň) aj dátový model
// mimo normy. Preto inventár iba registruje stav — dôchodok je čítať, nie reagovať.
//
// Vrstvenie (§4.5): core balík — importuje len stdlib + domain. Žiadny
// HTTP, žiadny store. Zápisy prichádzajú z ingest loopu po L1 routingu, číta
// HTTP vrstva cez `domain.FlowRecord` (api nesmie importovať triage).
// Perzistencia inventára NIE JE súčasť F-202: v1 je read-model žijúci v procese
// (zdroj pravdy ostáva orbit_event + orbit_env_snapshot).
//
// Thread-safe: RWMutex. Write volá ingest loop, read volá každá HTTP request
// gorotina — zdieľaný plain map by bol data race (-race by ho chytil;
// precedent DepthGauge v capacity.go:313). Snapshot vracia kópie, preto
// maršalovanie JSON-u beží nad súkromným rezom dát a nikdy neudrie do
// práve prepisovaného trendu.
//
// Hodnoty viazané na normu (pravidlo 1 — nič „z hlavy")
//   - tichý prah = jeden ingest tick 5 min (F-104/requirement, §4.3)
//   - CONDITION flowy bežia každú minútu
//   - trend = []json.RawMessage verbatim, tvar prvkov Unknown (ingest/orbit.go:111)
//   - envelope + filtre + limit inventára (§2.7.2:426)
package triage

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// DefaultFlowSilenceAfter — po akom dlhom tichu sa flow považuje za OFF.
//
// Nie je to ladenie: je to jeden ingest tick (config.DefaultIngestInterval =
// 5 min, F-104/requirement — perióda, s ktorou Orbit dáta vôbec vidíme). CONDITION
// flowy majú normovanú kadenciu raz za minútu (— node_health
// "každú minútu"), teda jeden celý tick bez eventu znamená, že flow meškal
// ~5 očakávaných výskytov. Práve táto miera je dôvod, prečo sa OFF nedodáva
// v polovici ticku: pred uplynutím ticku by išlo o neprítomnosť dát (ingest
// ich ešte nedoniesol), nie o ticho zdroja.
const DefaultFlowSilenceAfter = 5 * time.Minute

// FlowTrendMaxPoints — obranný strop dĺžky trendu. NIE je to normovaná
// hodnota: trend posielaný Orbitom má neznámu dĺžku (prvky Unknown U1),
// preto inventár potrebuje strop pamäte — rovnakú úlohu ako orbitMaxBody
// (orbit.go:62) pre telá odpovedí. Krátenie zahodí NAJSTARŠIE body, necháva
// najmladšie (trend má vypovedať o súčasnom stave, nie o historically
// vzdialených tikoch).
const FlowTrendMaxPoints = 64

// EnvStateSilent — stav zdroja "zdroj mlčí" z Orbit environment-summary
// (množina NOISY|TROUBLED|SILENT). Jediný stav, ktorý sám o sebe
// rozhoduje OFF; NOISY/TROUBLED hovoria o hluku, nie o prítomnosti tohto
// flowu, preto OFF nevynucujú.
const EnvStateSilent = "SILENT"

// StateTrackerConfig — parametre inventára. Nulové pole = normovaná defaulta.
type StateTrackerConfig struct {
	// SilenceAfter — prah ticha → OFF (0 → DefaultFlowSilenceAfter).
	SilenceAfter time.Duration
	// TrendKeep — kolko najmladších trendových bodov sa drží
	// (0 → FlowTrendMaxPoints; záporná hodnota = bez stropu).
	TrendKeep int
	// Now — hodiny (nil → time.Now). Vstup, nie globálny stav:
	// deterministické testy OFF hraničieb bez spánkov (precedent
	// SupervisorDeps.Now, pitfall note).
	Now func() time.Time
}

// withDefaults — kópia s normovanými defaultami.
func (c StateTrackerConfig) withDefaults() StateTrackerConfig {
	if c.SilenceAfter <= 0 {
		c.SilenceAfter = DefaultFlowSilenceAfter
	}
	if c.TrendKeep == 0 {
		c.TrendKeep = FlowTrendMaxPoints
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// FlowEvent — pozorovanie jedného CONDITION eventu (DTO zápisu). Obsahuje len
// polia, ktoré pasívny inventár skutočne spotrebuje — presne E-01 orbit_event
// vý rez (flow, source, ts, fingerprint; migrácia 000001): nič navyše,
// lebo findings/severity/skóre patria do anomálneho kanála, nie sem.
type FlowEvent struct {
	Flow        string
	Source      string // → category filter
	FlowType    domain.FlowType
	At          time.Time
	Fingerprint string // L2 výstup; tu sa len uschováva
}

// FlowEventFromOrbit — mapping domain.OrbitEvent → FlowEvent (wiring pomôcka,
// aby ingest loop nemusel opakovať mapping; triage nepozná store).
// Fingerprint je explicitný parameter: fingerprinting je výhradne doména
// fingerprint.go (F-204), inventár si ho nevynucuje ani nevypočítava.
func FlowEventFromOrbit(ev domain.OrbitEvent, fingerprint string) FlowEvent {
	return FlowEvent{
		Flow:        ev.Flow,
		Source:      ev.Source,
		FlowType:    ev.FlowType,
		At:          ev.Timestamp,
		Fingerprint: fingerprint,
	}
}

// EnvTrend — trend jedného zdroja z Orbit environment-summary (DTO).
// Tvar prvkov je vedome []json.RawMessage: prvky majú nedefinovaný tvar
// (Unknown U1, ingest/orbit.go:111) → držia sa verbatim, nič sa nestratí.
type EnvTrend struct {
	Source string // kľúč zdroja (orbit_env_snapshot.source, migrácia 000020)
	State  string // NOISY|TROUBLED|SILENT
	Trend  []json.RawMessage
	At     time.Time // čas synca (0 → hodiny trackeru)
}

// flowEntry — vnútorný stav jedného flowu. Drží sa pod zámkom trackeru,
// preto sama zámok nemá; von sa dostáva výhradne hodnotový snapshot.
type flowEntry struct {
	name      string // kanonické (normalizované) meno — kľúč mapy
	flowType  domain.FlowType
	category  string // source family; prázdne = source ešte nebol videný
	firstSeen time.Time
	lastSeen  time.Time
	// silentAt — posledný EXPLICITNÝ verdikt ticha (env-summary SILENT alebo
	// Silence()). Zmysluplný len ak je NOVEJŠÍ ako lastSeen: event po tichom
	// verdikte automaticky vyhráva (flow opäť prispieva → ON).
	silentAt time.Time
	events   int
	lastFP   string
	trend    []json.RawMessage
}

// StateTracker — pasívny inventár CONDITION flowov (requirement).
//
// Write strana: Observe (event), Silence (explicitné ticho), SetTrend /
// ApplyEnvTrend (trend z env-summary). Read strana: ListFlows / FlowByName.
//
// Volajúci volá Observe IBA pre eventy s route == domain.L1StateTrack —
// routing rozhoduje L1 (l1.go), tracker je od rozhodovacej logiky oddelený a
// preto aj testovateľný samostatne.
type StateTracker struct {
	mu           sync.RWMutex
	now          func() time.Time
	silenceAfter time.Duration
	trendKeep    int
	flows        map[string]*flowEntry
}

// NewStateTracker — inventár s normovanými parametrami.
func NewStateTracker(cfg StateTrackerConfig) *StateTracker {
	c := cfg.withDefaults()
	return &StateTracker{
		now:          c.Now,
		silenceAfter: c.SilenceAfter,
		trendKeep:    c.TrendKeep,
		flows:        make(map[string]*flowEntry),
	}
}

// SilenceWindow — efektívny tichý prah (testy a wiring kotva).
func (t *StateTracker) SilenceWindow() time.Duration { return t.silenceAfter }

// Observe — zaznamenaj CONDITION event: počítadlo, last_seen, fingerprint.
//
// Pravidlá (žiadna tichá strata, kultúra repozitára):
//   - prázdne meno flowu = wiring chyba volajúceho, záznam sa NEZALOŽÍ
//     (inventár bez kľúča neexistuje). Strážca je testovaný, nie ide o
//     tichý drop: volajúci to chytá v teste composition rootu.
//   - nulová pečiatka = nahradí sa hodinami trackeru (nulový last_seen by sa
//     odvodil ako OFF a tváril by sa ako ticho)
//   - neskorý event s STARŠOU pečiatkou (mimo poradia) zvýši počítadlo, ale
//     NEPOTLACÍ last_seen: last_seen je čas najnovšieho výskytu, nie čas
//     posledného dočítania
//   - ŽIADNY problém, ŽIADNA notifikácia: jediná vedľajšia akcia je zápis do
//     mapy
func (t *StateTracker) Observe(e FlowEvent) {
	key := normalizeFlowName(e.Flow)
	if key == "" {
		return
	}
	at := e.At
	if at.IsZero() {
		at = t.now()
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	// Kľúč je normalizovaný; zobrazované meno = meno pri prvom pozorovaní
	// (operátor vidí kanonické meno z parsera, nie hodnotu z env).
	// Porovnávanie aj lookup normalizujú obe strany (precedent containsFlowName).
	fe := t.flows[key]
	if fe == nil {
		fe = &flowEntry{name: e.Flow, category: e.Source}
		t.flows[key] = fe
	}
	fe.events++
	if e.Source != "" {
		fe.category = e.Source
	}
	if e.FlowType != "" {
		fe.flowType = e.FlowType
	}
	if e.Fingerprint != "" {
		fe.lastFP = e.Fingerprint
	}
	if fe.firstSeen.IsZero() || at.Before(fe.firstSeen) {
		fe.firstSeen = at
	}
	if at.After(fe.lastSeen) {
		fe.lastSeen = at
	}
}

// Silence — explicitný verdikt „flow mlčí" (volá ho Orbit env-summary so
// SILENT, resp. budúci tick). Neznámy flow založí so stavom OFF a nulovým
// počtom eventov: „zdroj mlčí" je informácia, nie dôvod niečo zahodiť.
func (t *StateTracker) Silence(flow string, at time.Time) {
	key := normalizeFlowName(flow)
	if key == "" {
		return
	}
	if at.IsZero() {
		at = t.now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	fe := t.flows[key]
	if fe == nil {
		fe = &flowEntry{name: flow}
		t.flows[key] = fe
	}
	if at.After(fe.silentAt) {
		fe.silentAt = at
	}
}

// SetTrend — trend pre jeden flow verbatim (snapshot, nie akumulácia —
// rovnaká sémantika ako orbit_env_snapshot.trend: „trend pole je trend
// z Orbitu, nie naša kronika", migrácia 000020). Prázdny vstup trend
// VYMAŽE (zdroj už trend neposiela → nematie je pravdivejšie než držať
// starý). Neznámy flow nezakladá — trend bez flowu nemá kam prirásť.
func (t *StateTracker) SetTrend(flow string, trend []json.RawMessage) {
	key := normalizeFlowName(flow)
	t.mu.Lock()
	defer t.mu.Unlock()
	fe := t.flows[key]
	if fe == nil {
		return
	}
	fe.trend = t.clipTrend(trend)
}

// ApplyEnvTrend — trend + stav jedného zdroja aplikuj na všetky flowy tohto
// zdroja (kľúč = category, t.j. E-01 orbit_event.source; env-summary
// resumuje po zdrojoch, inventár po flowoch — jediná cesta, ktorou sa
// k sebe dostanú). Stav SILENT navyše značí OFF.
// Vráti počet flowov, ktoré trend dostali — 0 znamená, že o zdroji nič
// nevieme (inventár neinventuje flowy z env-summary).
func (t *StateTracker) ApplyEnvTrend(e EnvTrend) int {
	src := normalizeFlowName(e.Source)
	if src == "" {
		return 0
	}
	at := e.At
	if at.IsZero() {
		at = t.now()
	}
	silent := strings.EqualFold(strings.TrimSpace(e.State), EnvStateSilent)

	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, fe := range t.flows {
		if normalizeFlowName(fe.category) != src {
			continue
		}
		fe.trend = t.clipTrend(e.Trend)
		if silent && at.After(fe.silentAt) {
			fe.silentAt = at
		}
		n++
	}
	return n
}

// clipTrend — súkromná kópia trendu oříznutá na najmladšie body.
// Dublovanie prebieha AJ po prvkoch: inak by volajúci mohol meniť bajty,
// ktoré už inventár drží (a čitateľ by ich maršaloval).
func (t *StateTracker) clipTrend(in []json.RawMessage) []json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	src := in
	if t.trendKeep > 0 && len(src) > t.trendKeep {
		src = src[len(src)-t.trendKeep:]
	}
	return cloneTrend(src)
}

// cloneTrend — hlboká kopia trendu (rezne pole AJ bajty prvkov).
// Dôvod: snapshot je verejná hodnota (api ju maršaluje), ktorá nesmie
// zdielať pamäť s vnútorným stavom — inak by jeden konzument mohol
// prepísať to, čo číta iný (a -race by mal pravdu).
func cloneTrend(in []json.RawMessage) []json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	out := make([]json.RawMessage, len(in))
	for i, p := range in {
		if p == nil {
			continue
		}
		b := make([]byte, len(p))
		copy(b, p)
		out[i] = b
	}
	return out
}

// ListFlows — celý inventár utriedený podľa mena (name ASC). Utriedenie je
// súčasť kontraktu: kľúčová (keyset) paginácia API je nad ním stabilná.
func (t *StateTracker) ListFlows() []domain.FlowRecord {
	now := t.now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]domain.FlowRecord, 0, len(t.flows))
	for _, fe := range t.flows {
		out = append(out, fe.record(now, t.silenceAfter))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FlowByName — profil jedného flowu; false = inventár ho nepozná (API → 404).
func (t *StateTracker) FlowByName(name string) (domain.FlowRecord, bool) {
	key := normalizeFlowName(name)
	if key == "" {
		return domain.FlowRecord{}, false
	}
	now := t.now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	fe, ok := t.flows[key]
	if !ok {
		return domain.FlowRecord{}, false
	}
	return fe.record(now, t.silenceAfter), true
}

// record — hodnotový snímok pod zámkom (volané výhradne s držaným zámkom).
func (fe *flowEntry) record(now time.Time, silenceAfter time.Duration) domain.FlowRecord {
	return domain.FlowRecord{
		Name:            fe.name,
		FlowType:        fe.flowType,
		Category:        fe.category,
		State:           fe.stateAt(now, silenceAfter),
		FirstSeen:       fe.firstSeen,
		LastSeen:        fe.lastSeen,
		Events:          fe.events,
		LastFingerprint: fe.lastFP,
		// Muted: v requirement vždy false — pole je pre stabilitu kontraktu
		// vyplňuje ho FlowAcknowledgement (requirement).
		Muted: false,
		// cloneTrend: snapshot nesmie zdieľať bajty s vnútorným stavom
		// (maršaluje ho konkurenčná HTTP gorotina).
		Trend: cloneTrend(fe.trend),
	}
}

// stateAt — odvodenie ON/OFF v čase now (lenivý verdikt: nikto nebeží na
// ticku, aby preklápal flagy; čitateľ dostane stav podľa hodinových ručičiek).
//
//	Dlhy: (1) explicitný verdikt ticha novší než posledný event → OFF,
//	    (2) žiadne pozorovanie → OFF, (3) ticho >= prah → OFF (hranica
//	    inkluzívne, rovnaká konvencia ako NextState v lifecycle.go),
//	    inak ON.
func (fe *flowEntry) stateAt(now time.Time, silenceAfter time.Duration) domain.FlowState {
	if fe.lastSeen.IsZero() {
		return domain.FlowOff
	}
	if !fe.silentAt.IsZero() && !fe.lastSeen.After(fe.silentAt) {
		return domain.FlowOff
	}
	if now.Sub(fe.lastSeen) >= silenceAfter {
		return domain.FlowOff
	}
	return domain.FlowOn
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
