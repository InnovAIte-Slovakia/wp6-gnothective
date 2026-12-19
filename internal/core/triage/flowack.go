// requirement — FlowAcknowledgement: INTELIGENTNÝ MUTE rozsypaných flowov (GitLab
// F-203, §4.3).
//
// Čo to je: rozsypaný flow nesmieme len ignorovať — treba
// ho vedome ACKNOWLEDGE (uznať za známy false-positive) a raz za čas
// skontrolovať, či to platí stále. Stavový stroj per flow
//
//	ACTIVE ──acknowledge──▶ ACKNOWLEDGED_NOISE ──re-arm──▶ ACTIVE (re-armed)
//	                         (operátor cez API, alebo    ▲
//	                          auto-po observe perióde)   │
//	              periodická re-validácia 24 h ──────────┤
//	              zmena flow config-hashu → okamžitá ────┘
//	                         ak nová signatúra ≥ threshold
//
// Kľúčová vlastnosť, ktorá to odlišuje od blacklistu: mute NIČ
// nestráca. Eventy utlmeného flowu sa naďalej COUNTUJÚ + FINGERPRINTUJÚ +
// UKLADAJÚ (E-01 orbit_event; lokipull.go:103 zapisuje VŠETKY eventy pred L1
// routingom, preto mute nemôže nič zahodiť). Nevznikajú len problem instances,
// investigácie a notifikácie. Vzór: Sentry „resolved until regression" —
// aplikované na úrovni flowu, nie eventu.
//
// Re-validácia počíta distribúciu fingerprintov cez VŠETKY
// muted eventy od posledného rechecku (žiadne vzorkovanie — eventy sú už
// fingerprintované, takže je to lacné):
//   - ≥ 95 % eventov stále patrí acknowledged signatúram → mute zostáva (`recheck_ok`)
//   - nová signatúra ≥ 5 % eventov                       → AUTO RE-ARM
//   - akákoľvek nová signatúra so severity ≥ high         → AUTO RE-ARM + notifikácia
//   - zmena flow config-hashu (5-min Orbit sync)          → okamžitá revalidácia
//
// Hranica 95 %/5 % nie je voľba: pravidlá sú navzájom doplnkové, takže sa
// dotýkajú presne v bode 95/5 (95 % známich = 5 % nových) a tam si protirečia
// („mute zostáva" aj „re-arm"). Rozhodli sme ten jeden bod v prospech
// RE-ARMu: omyl tam je lacný (eventy sa počítajú ďalej, len sa na chvíľu
// otvoria), zatiaľ čo falošný mute signál skutočne stratí. Testované na
// presnej hranici (TestFlowAckRevalidateExactBoundaryPrefersRearm).
//
// Vrstvenie (§4.5): core balík — importuje len stdlib + domain.
// Perzistencia, agregácia eventov, notifikácie aj metrika prichádzajú cez
// seam-y; adaptéry nasadzuje kompozičný koreň cmd/gnothective (rovnaký režim
// ako supervisor.go a ingest workeri).
//
// Perzistencia („Stav per flow (perzistentný v DB)"): E-10
// acknowledgement (migrácia 000011, kind='flow') cez existujúci store.Acks
// repo. ŽIADNA nová tabuľa ani stĺpec:
//   - ACK stav = prítomnosť neprekročeného riadku (expires_at > now);
//   - createdBy/note = auditovateľnosť „kedy, kým a prečo"
//   - CreatedAt sa NEDRŽÍ — E-10 ho nemá a pridávať ho by bola klamba:
//     odvodzuje sa exaktne ako expires_at − ttl_hours;
//   - baseline signatúr (to, čo operátor acknowledged) sa perzistovať
//     nemôže, ale ani nemusí: je to DEFINÍCIA známeho šumu v čase ack, teda
//     dotaz na fingerprinty pred created_at → po reštarte dostaneme tú istú
//     množinu (E-01 je append-only, retencia 30 dní, §DS-02).
//     Účinok retencie: po 30 dňoch stará signatúra z baseline zmizne a jej
//     návrat vyzerá ako „nová" → re-arm. Smer omylu je fail-safe (otvorí
//     mute, nikdy nezavrie signál), preto je prijateľný a nie tichý.
//   - last_recheck sa drží v procese: po reštarte je prvá revalidácia
//     okamžitá, čo je opäť fail-safe (skontroluje skôr, nie neskôr).
//
// Hodnoty viazané na normu (pravidlo 1 — nič „z hlavy")
//   - TTL default 24 h, max 168 h (UC-11,880, E6)
//   - revalidačná perióda 24 h + okamžitá pri config-hash (263)
//   - prahy 95 % zostáva / 5 % nová signatúra
//   - re-arm pri novej signatúre so severity ≥ high
//
// „72 h" z F-203 nie je normovaný druhý interval: §4.3 pozná
// len 24 h periódu (72 h je okno staleness). Frozen-spec
// predpoklad 1 zamrzol 24 h; perióda je prepínateľná GNOT_TRIAGE_ACK_REVALIDATE.
package triage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Normované konštanty FlowAcku (zdroj menovaný pri každej).
const (
	// DefaultAckTTLHours — výchozí TTL ack (UC-11 „TTL server vynúti
	// (default 24, max 168)").
	DefaultAckTTLHours = 24
	// MaxAckTTLHours — horná hranica TTL (UC-11, E6: 7 dní).
	// Prevádzkovo ju mení GNOT_ACK_TTL_MAX (config.go:62), preto je hranica
	// v konfigurácii a toto je len normovaný strop.
	MaxAckTTLHours = 168
	// DefaultAckRevalidateEvery — perióda re-validácie
	// „Re-validácia (default každých 24 h)").
	DefaultAckRevalidateEvery = 24 * time.Hour
	// AckKnownShareStay — podiel eventov na acknowledged signatúrach, pri
	// ktorom mute zostáva („≥ 95 % … mute zostáva").
	AckKnownShareStay = 0.95
	// AckNewSignatureShare — podiel NOVEJ signatúry spúšťajúci re-arm
	// („Nová signatúra ≥ 5 % eventov"). Je doplnkom k
	// AckKnownShareStay; konflikt na bode 95/5 rozhoduje re-arm
	// (odôvodnenie v hlavičke súboru).
	AckNewSignatureShare = 0.05
	// AckReArmSeverity — nová signatúra s touto severitou re-arme flow bez
	// ohľadu na podiel („akákoľvek nová signatúra so severity
	// ≥ high"). Porovnáva sa cez domain.Severity.Weight(), nie reťazcom —
	// lexikografické porovnanie by „low" považovalo za vyššie než „high".
	AckReArmSeverity = domain.SeverityHigh
)

// Dôvody prechodu (LastReason vo výstupe; konzument podľa nich rozlíši
// ručný zásah od automatického a recheck od expirácie).
const (
	AckReasonAcknowledged      = "acknowledged"           // operátor acknul
	AckReasonRecheckOK         = "recheck_ok"             // revalidácia: mute zostáva
	AckReasonNewSignatureShare = "new_signature_share"    // ≥ 5 % nových eventov
	AckReasonNewSignatureSev   = "new_signature_severity" // nová signatúra ≥ high
	AckReasonTTLExpired        = "ttl_expired"            // TTL vypršala (UC-11 „expirácia → active")
	AckReasonManualRearm       = "manual_rearm"           // POST /rearm
	AckReasonConfigHashChanged = "config_hash_changed"    // Orbit sync hlásí zmenu konfigurácie
	AckReasonNotMuted          = "not_muted"              // revalidácia nebola potrebná
	AckReasonStatsUnavailable  = "stats_unavailable"      // agregácia nedostupná → mute nebol posúdený
	AckReasonBaselineBootstrap = "baseline_bootstrap"     // mute bez histórie: prvé okno ustanoví baseline
)

// Chybové identity preberáme z domain (a JEDNOTLIVO aliasujeme): api vrstva
// podľa nich mapuje HTTP stav (UC-11: TTL mimo rozsahu = 422, neplatný tvar
// = 400), ale api nesmie importovať triage (§4.5) — identita teda
// nemôže sídliť tu. Alias je tu pre čitateľnosť core kódu a pre to, aby
// volajúci v core zostal pri jednom mene.
var (
	// ErrAckFlowName — prázdne meno flowu (kľúč ack neexistuje) → 400.
	ErrAckFlowName = domain.ErrAckFlowName
	// ErrAckTTLNonPositive — TTL ≤ 0: explicitný zámer mimo platných hodnôt
	// sa NERATIFIKUJE tichou defaultou (fail-fast kultúra requirement) → 400.
	ErrAckTTLNonPositive = domain.ErrAckTTLNonPositive
	// ErrAckTTLTooLong — TTL nad GNOT_ACK_TTL_MAX (serverom vynútená
	// hranica; UC-11 „422 ak TTL > 168") → 422.
	ErrAckTTLTooLong = domain.ErrAckTTLTooLong
	// ErrAckNoStore — chýbajúce perzistenčné seam: mute by bol len v pamäti,
	// čo zakazuje („perzistentný v DB") → wiring chyba.
	ErrAckNoStore = domain.ErrAckNoStore
)

// AckRecord — perzistenčný zápis ack rozhodnutia (E-10 acknowledgement,
// kind='flow', migrácia 000011). DTO seamu: core nepozná pgtype, store
// nepozná domain → stretávajú sa tu a adapter v cmd/gnothective preskladá.
//
// CreatedAt NIE JE pole: E-10 created_at NEMÁ a inventovať ho by bola
// klamba. Vzniká exaktne ako ExpiresAt − ttl_hours (pozri createdAt()).
type AckRecord struct {
	// ID — opaque rukoväť na riadok (store: text UUIDv7). Pri Create prázdny
	// → adapter vygeneruje a vráti; core ju drží preto, aby pri re-arme
	// zmazal presne ten riadok, bez toho aby poznal pgtype.UUID.
	ID        string
	Flow      string
	TTLHours  int
	Note      string
	CreatedBy string
	ExpiresAt time.Time
}

// createdAt — čas vzniku ack odvodený z TTL (exaktná aritmetika, jediná
// konverzia hodín; pitfall note: jednotka sa násobí práve raz).
func (r AckRecord) createdAt() time.Time {
	return r.ExpiresAt.Add(-time.Duration(r.TTLHours) * time.Hour)
}

// AckStore — perzistencia ack rozhodnutia (E-10). Plní ju adapter nad
// store.AcknowledgementRepository (PgxAcknowledgementRepository existuje,
// repo_memory.go:150-229); adapter filtruje kind='flow' — problem-ack
// (F-211, lifecycle.go) zdieľa tú istú tabuľu, ale nie je naša zodpovednosť.
type AckStore interface {
	// Create vloží riadok a vráti jeho ID (core potrebuje ID na neskoršie
	// zmazanie pri re-arme).
	Create(ctx context.Context, rec AckRecord) (string, error)
	// ListActive — neprekročené ack (expires_at > now).
	ListActive(ctx context.Context, now time.Time) ([]AckRecord, error)
	// Delete — re-arm: ack riadok už neplatí (históriu driftu drží E-01,
	// audit muteácií E-14 je requirement).
	Delete(ctx context.Context, id string) error
}

// FingerprintSample — jeden riadok distribúcie: koľko eventov jedného
// fingerprintu padlo do okna a aká najvyššia severita sa na ňom videla
// (E-01 má fingerprint aj severity per event, repo_events.go:13).
type FingerprintSample struct {
	Fingerprint string
	Events      int64
	// Severity — MAXIMUM za okno (prázdna = žiadny nález). Agreguje ju
	// adapter cez domain.Severity.Weight(): rebríček severít pozná domain,
	// store by si ho nemohol vyžiadať (§4.5), a SQL max na texte
	// by triedil lexikograficky (low > high) = klam.
	Severity domain.Severity
}

// FlowEventStats — agregácia E-01 nad jedným flowom v okne
// „distribúcia fingerprintov cez všetky muted eventy od posledného rechecku").
// EventRepository (repo_events.go:17-31) žiadnu per-flow agregáciu nemá a
// rozširovať jeho kontrakt by narúšalo súčasných konzumentov (ingest loop),
// preto je to vlastné seam rozhranie + nový dopyt na PgxEventRepository.
//
// Nulový `since` = žiadna dolná hranica (baseline sa pýta „všetko pred ack").
type FlowEventStats interface {
	FlowFingerprintStats(ctx context.Context, flow string, since, until time.Time) ([]FingerprintSample, error)
}

// NewSignature — nová (v baseline neznáma) signatúra zistená pri revalidácii.
type NewSignature struct {
	Fingerprint string
	Events      int64
	Severity    domain.Severity
	Share       float64 // podiel na okne (0..1)
}

// ReArmNotice — oznámenie o AUTOMATICKOM re-arme („notifikácia
// acknowledged flow produkuje nový signál"). Frozen-spec predpoklad 4:
// transport (e-mail) NIE je súčasť requirement — tu je len seam, SMTP/SSE doplní
// nadväzujúca úloha. Ručný re-arm sa neoznamuje (operátor ho spôsobil sám,
// notifikovať mu vlastný zásah by bol šum).
type ReArmNotice struct {
	Flow          string
	Reason        string
	NewSignatures []NewSignature
	NewShare      float64
	At            time.Time
}

// AckNotifier — seam oznamovania automatického re-armu (nil = potichu).
type AckNotifier interface {
	NotifyFlowReArmed(ReArmNotice)
}

// AckEventCounter — seam pre gnothective_flow_ack_events_total{flow}
// (prefix gnothective_ viaže §2.8). Vrstva api ani
// core nepoznajú registry (§4.5) — core volá toto a inštrument
// nasadí kompozičný koreň (precedens requirement deps gauge, requirement business metriky).
type AckEventCounter interface {
	AddMutedFlowEvents(flow string, n int64)
}

// FlowAckConfig — parametre. Nulové pole = normovaná defaulta.
type FlowAckConfig struct {
	// TTLMaxHours — serverom vynútená horná hranica TTL (0 → MaxAckTTLHours;
	// wiring podáva config.AckTTLMaxHours = GNOT_ACK_TTL_MAX).
	TTLMaxHours int
	// DefaultTTLHours — TTL, ak klient nežiadali iný (0 → DefaultAckTTLHours).
	DefaultTTLHours int
	// RevalidateEvery — perióda re-validácie (0 → DefaultAckRevalidateEvery;
	// GNOT_TRIAGE_ACK_REVALIDATE).
	RevalidateEvery time.Duration
	// Now — hodiny (nil → time.Now). Vstup, nie globálny stav: revalidačné
	// okná aj expirácie sa testujú deterministicky bez spánkov
	// (pitfall note, precedent StateTrackerConfig.Now / SupervisorDeps.Now).
	Now func() time.Time
}

// withDefaults — kópia s normovanými defaultami.
func (c FlowAckConfig) withDefaults() FlowAckConfig {
	if c.TTLMaxHours <= 0 {
		c.TTLMaxHours = MaxAckTTLHours
	}
	if c.DefaultTTLHours <= 0 {
		c.DefaultTTLHours = DefaultAckTTLHours
	}
	if c.RevalidateEvery <= 0 {
		c.RevalidateEvery = DefaultAckRevalidateEvery
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// FlowAckDeps — montážne dependency (seam-y + logger).
type FlowAckDeps struct {
	Acks     AckStore // povinné
	Stats    FlowEventStats
	Notifier AckNotifier
	Counter  AckEventCounter
	Logger   *slog.Logger
}

// ackEntry — vnútorný stav jedného flowu. Žije pod FlowAck.mu, preto sama
// zámok nemá; von ide výhradne hodnotový recordLocked.
type ackEntry struct {
	flow string // zobrazované (kanonické) meno; kľúč mapy je normalizovaný
	// ids — všetky E-10 riadky tohto flowu (re-acknowledge pridáva riadok a
	// starý necháva na audit; re-arm mažú všetky).
	ids       []string
	ttlHours  int
	note      string
	createdBy string
	// expiresAt — deadline mute. Vypršanie je LENIVÉ: Muted() aj read-model
	// počítajú stav od hodinových ručičiek, žiadny reaper (precedent
	// flowEntry.stateAt v statetracker.go, lifecycle.NextState).
	expiresAt time.Time
	// lastRecheck — posledná revalidácia; nulový = mute zatiaľ nebol skúmaný
	// (prvé okno siaha po created_at).
	lastRecheck time.Time
	// baseline — ACKNOWLEDGED signatúry: fingerprinty, ktoré flow produkoval
	// PRED ack rozhodnutím. Prázdna = mute bez histórie → prvé okno ju
	// ustanoví (AckReasonBaselineBootstrap, odôvodnenie pri revalidate).
	baseline map[string]bool
	// events — eventy spočítané počas mute (dokaz „nič sa nestráca").
	events int64
	state  domain.FlowAckState
	reason string
	// cfgHash — posledný videný flow config hash (trigger).
	cfgHash string
}

// live — či mute stále platí (stav AND TTL).
func (e *ackEntry) live(now time.Time) bool {
	return e.state == domain.FlowAckNoise && now.Before(e.expiresAt)
}

// FlowAck — stavový stroj ACTIVE ↔ ACKNOWLEDGED_NOISE per flow (requirement).
//
// Write strana: Acknowledge/Rearm (API), Observe (ingest funnel), Revalidate
// (engine + config-hash hook), Restore (štart). Read strana: Muted (hot path
// funnela), FlowAckByName/ListFlowAcks (API).
//
// Thread-safe: RWMutex. Zámok sa NEDRŽIY cez DB round-trip — revalidácia
// snapshotne stav, potom volá dotaz a výsledok aplikuje druhým záberom.
// Inak by pomalý dopyt blokoval hot path Muted() na každom evente.
type FlowAck struct {
	mu       sync.RWMutex
	entries  map[string]*ackEntry
	cfg      FlowAckConfig
	now      func() time.Time
	acks     AckStore
	stats    FlowEventStats
	notifier AckNotifier
	counter  AckEventCounter
	log      *slog.Logger
}

// NewFlowAck — stroj s normovanými parametrami. Acks je povinný (bez
// perzistencie by mute prežil len proces); Stats/Notifier/Counter
// sú voliteľné degradácie, ktoré stroj HLÁSI logom — tichá degradácia je
// zakázaná (F-101 DS-04 kultúra).
func NewFlowAck(cfg FlowAckConfig, deps FlowAckDeps) *FlowAck {
	c := cfg.withDefaults()
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	a := &FlowAck{
		entries:  make(map[string]*ackEntry),
		cfg:      c,
		now:      c.Now,
		acks:     deps.Acks,
		stats:    deps.Stats,
		notifier: deps.Notifier,
		counter:  deps.Counter,
		log:      log,
	}
	if deps.Stats == nil {
		log.Warn("flowack: FlowEventStats nenasadený — revalidácia sa preskakuje (mute bez kontroly)",
			"reason", AckReasonStatsUnavailable)
	}
	return a
}

// DefaultTTLHours/TTLMaxHours — efektívne hodnoty (wiring + API hinty).
func (a *FlowAck) DefaultTTLHours() int { return a.cfg.DefaultTTLHours }
func (a *FlowAck) TTLMaxHours() int     { return a.cfg.TTLMaxHours }

// RevalidateEvery — efektívna perióda enginu (kotva testu aj wiringu).
func (a *FlowAck) RevalidateEvery() time.Duration { return a.cfg.RevalidateEvery }

// ackAgg — zoskupenie aktívnych E-10 riadkov jedného flowu pri Obnove: víťazí
// najneskorší expires_at, všetky ID (víťazný aj staršie) idú na budúce mazanie.
type ackAgg struct {
	rec AckRecord
	ids []string
}

// groupActiveByFlow — zoskupí aktívne E-10 riadky podľa normalizovaného mena
// flowu. Víťazí najneskorší expires_at, ostatné IDs sa pripoja na mazanie pri
// re-arme. Prázdne normalizované meno sa preskočí. Čistý prezor po rows —
// samostatne testovateľný, žiadny prístup do pamäte ani do DB.
func groupActiveByFlow(rows []AckRecord) map[string]*ackAgg {
	byFlow := make(map[string]*ackAgg, len(rows))
	for _, r := range rows {
		key := normalizeFlowName(r.Flow)
		if key == "" {
			continue
		}
		cur := byFlow[key]
		if cur == nil {
			byFlow[key] = &ackAgg{rec: r, ids: []string{r.ID}}
			continue
		}
		cur.ids = append(cur.ids, r.ID)
		if r.ExpiresAt.After(cur.rec.ExpiresAt) {
			cur.rec = r
		}
	}
	return byFlow
}

// Restore — obnoví ack stav z E-10 po reštarte. Kompozičný
// koreň ju volá PRED tým, než funnel začne čítať Muted(); inak by prvé okno
// po reštarte tieklo neutlmené.
//
// Záznam, ktorý už v pamäti je, NEPREPÍŠE (ochrana voči pretekárskemu
// Acknowledge). Ak je pre flow viac riadkov (re-acknowledge), žije ten
// najneskorší expires_at a mazajú sa všetky.
func (a *FlowAck) Restore(ctx context.Context) error {
	if a.acks == nil {
		return ErrAckNoStore
	}
	now := a.now()
	rows, err := a.acks.ListActive(ctx, now)
	if err != nil {
		return fmt.Errorf("triage: flowack restore: %w", err)
	}

	// Zoskupenie po flow: víťazí najneskorší expires_at, ostatné IDs idú na
	// mazanie pri re-arme (groupActiveByFlow — čistý, testovateľný prezor).
	byFlow := groupActiveByFlow(rows)

	for key, g := range byFlow {
		baseline, bErr := a.baselineFor(ctx, g.rec.Flow, g.rec.createdAt())
		if bErr != nil {
			// Baseline nie je rozhodnutie — je to meranie. Nedostupný dotaz
			// mute nezruší (rozhodnutie operátora sedí v DB), len ustanoví
			// bootstrap cestu: prvé okno baseline vytvorí. Práve preto je
			// baseline derivovaná a nie perzistentná.
			a.log.Warn("flowack: baseline nedostupná, prvé okno ju ustanoví",
				"flow", g.rec.Flow, "error", bErr)
			baseline = nil
		}
		a.mu.Lock()
		if _, exists := a.entries[key]; !exists {
			a.entries[key] = &ackEntry{
				flow:      g.rec.Flow,
				ids:       g.ids,
				ttlHours:  g.rec.TTLHours,
				note:      g.rec.Note,
				createdBy: g.rec.CreatedBy,
				expiresAt: g.rec.ExpiresAt,
				baseline:  baseline,
				state:     domain.FlowAckNoise,
				reason:    AckReasonAcknowledged,
			}
		}
		a.mu.Unlock()
	}
	if len(byFlow) > 0 {
		a.log.Info("flowack: ack stav obnovený z E-10", "flows", len(byFlow))
	}
	return nil
}

// validateAckArgs — pred-bežná validácia vstupu Acknowledge: store musí byť
// prítomný, normalizované meno flowu nesmie byť prázdne, TTL musí spadať do
// povoleného rozsahu. Vráti normalizovaný kľúč alebo prvú chybu. Bez vedľajších
// účinkov — žiadny DB zápis, žiadna zmena pamäte.
func (a *FlowAck) validateAckArgs(flow string, ttlHours int) (string, error) {
	if a.acks == nil {
		return "", ErrAckNoStore
	}
	key := normalizeFlowName(flow)
	if key == "" {
		return "", ErrAckFlowName
	}
	if err := a.checkTTL(ttlHours); err != nil {
		return "", err
	}
	return key, nil
}

// Acknowledge — ACTIVE → ACKNOWLEDGED_NOISE („operátor cez API").
//
// ttlHours ≤ 0 → ErrAckTTLNonPositive (explicitnú nulu nespravíme na
// defaultu za klienta); ttlHours > max → ErrAckTTLTooLong (UC-11: 422).
// Klient, ktorý TTL nechal na systéme, dostane a.DefaultTTLHours() —
// rozhoduje API vrstva, nie core (core nevie rozlíšiť 0 od „neprítomné").
//
// Poradie je zámerné: DB zápis PRVÝ, pamäť až potom. Chyba DB = žiadny mute
// v procese (žiadny klamlivý stav, žiadna tichá strata rozhodnutia).
//
// Baseline = distribúcia fingerprintov PRED created_at — presne to, čo
// operátor uznal za šum. Prázdna = mute bez histórie → bootstrap (viď Revalidate).
func (a *FlowAck) Acknowledge(ctx context.Context, flow string, ttlHours int, note, createdBy string) (domain.FlowAckRecord, error) {
	key, err := a.validateAckArgs(flow, ttlHours)
	if err != nil {
		return domain.FlowAckRecord{}, err
	}

	now := a.now()
	rec := AckRecord{
		Flow:      key,
		TTLHours:  ttlHours,
		Note:      note,
		CreatedBy: createdBy,
		ExpiresAt: now.Add(time.Duration(ttlHours) * time.Hour),
	}
	baseline, bErr := a.baselineFor(ctx, key, now)
	if bErr != nil {
		// Acknowledge nie je na dotaze podmienené: pokračujeme s bootstrapom.
		// Mute je platný, len prvá revalidácia nemá s čím porovnávať.
		a.log.Warn("flowack: baseline pri acknowledge nedostupná",
			"flow", key, "error", bErr)
		baseline = nil
	}

	id, err := a.acks.Create(ctx, rec)
	if err != nil {
		return domain.FlowAckRecord{}, fmt.Errorf("triage: flowack acknowledge %s: %w", key, err)
	}

	a.mu.Lock()
	e := a.entries[key]
	if e == nil {
		// ID prvého riadku MUSÍ sem: bez neho by re-arm (auto aj ručný)
		// nemal čo mazať → E-10 riadok by prežil, vypršel až v TTL a Restore
		// by po reštarte mut OŽIVIL (re-arm by nebol trvalý).
		e = &ackEntry{flow: key, ids: []string{id}}
		a.entries[key] = e
	} else {
		// Re-acknowledge: staré riadky ostávajú v DB (audit „kedy/kým/prečo",
		// a mažú sa spoločne pri re-arme; počítadlá sa resetujú.
		e.ids = append(e.ids, id)
		e.events = 0
		e.lastRecheck = time.Time{}
	}
	e.ttlHours = ttlHours
	e.note = note
	e.createdBy = createdBy
	e.expiresAt = rec.ExpiresAt
	e.baseline = baseline
	e.state = domain.FlowAckNoise
	e.reason = AckReasonAcknowledged
	out := e.recordLocked(now)
	a.mu.Unlock()

	a.log.Info("flowack: flow acknowledged (mute)",
		"flow", key, "ttl_hours", ttlHours, "expires_at", rec.ExpiresAt.UTC().Format(time.RFC3339),
		"baseline_signatures", len(baseline), "created_by", createdBy)
	return out, nil
}

// Rearm — ACKNOWLEDGED_NOISE → ACTIVE rukou (POST …/rearm).
// Idempotentný: aktívny flow je v cieľovom stave už, vráti sa bez chyby
// (404/409 by trestalo korektný cieľový stav ako chybu). E-10 riadky sa mažú,
// lebo mute neplatí; notifikácia pri ručnom zásahu NEBEŽÍ (odôvodnenie pri
// ReArmNotice).
func (a *FlowAck) Rearm(ctx context.Context, flow, by string) (domain.FlowAckRecord, error) {
	if a.acks == nil {
		return domain.FlowAckRecord{}, ErrAckNoStore
	}
	key := normalizeFlowName(flow)
	if key == "" {
		return domain.FlowAckRecord{}, ErrAckFlowName
	}

	a.mu.Lock()
	e := a.entries[key]
	if e == nil {
		a.mu.Unlock()
		// Flow nikdy nebol utlmený — aspoň DB overíme a vyčistíme (inak by
		// osamotený riadok z iného procesu prežil re-arm donekonečna).
		if err := a.deleteStoredFor(ctx, key); err != nil {
			return domain.FlowAckRecord{}, err
		}
		return domain.FlowAckRecord{Flow: key, State: domain.FlowAckActive, LastReason: AckReasonManualRearm}, nil
	}
	ids := append([]string(nil), e.ids...)
	wasMuted := e.state == domain.FlowAckNoise
	e.state = domain.FlowAckActive
	e.reason = AckReasonManualRearm
	e.baseline = nil
	out := e.recordLocked(a.now())
	a.mu.Unlock()

	for _, id := range ids {
		if err := a.acks.Delete(ctx, id); err != nil {
			return domain.FlowAckRecord{}, fmt.Errorf("triage: flowack rearm %s: %w", key, err)
		}
	}
	// Riadky zmizané → rukoväť vymazať: inak by ĎALŠÍ re-arm (ručný po
	// auto re-arme, alebo dvojitý klik) mazal ten istý ID znova a store na to
	// odpovie ErrNotFound — čo by trestalo korektný cieľový stav ako 500,
	// presne proti idempotencii deklaranej vyššie. Pri chybe vyššie sa ids
	// NEVYMÁŽE (riadok je živý a mazanie patrí na ďalší re-arm, nie do TTL).
	a.mu.Lock()
	if cur, ok := a.entries[key]; ok {
		cur.ids = nil
	}
	a.mu.Unlock()
	if wasMuted {
		a.log.Info("flowack: flow re-armed ručne", "flow", key, "created_by", by)
	}
	return out, nil
}

// deleteStoredFor — zmazanie ack riadkov flowu, ktoré stroj nemá v pamäti
// (re-arm pred Restore, alebo riadok od iného procesu).
func (a *FlowAck) deleteStoredFor(ctx context.Context, key string) error {
	rows, err := a.acks.ListActive(ctx, a.now())
	if err != nil {
		return fmt.Errorf("triage: flowack rearm lookup %s: %w", key, err)
	}
	for _, r := range rows {
		if normalizeFlowName(r.Flow) != key {
			continue
		}
		if err := a.acks.Delete(ctx, r.ID); err != nil {
			return fmt.Errorf("triage: flowack rearm delete %s: %w", key, err)
		}
	}
	return nil
}

// checkTTL — rozsah TTL. Dolná hranica je ochrana proti tichú defaultu,
// horná je serverom vynútená hranica UC-11.
func (a *FlowAck) checkTTL(ttlHours int) error {
	if ttlHours <= 0 {
		return fmt.Errorf("%w: %d", ErrAckTTLNonPositive, ttlHours)
	}
	if ttlHours > a.cfg.TTLMaxHours {
		return fmt.Errorf("%w: %d h, max %d h", ErrAckTTLTooLong, ttlHours, a.cfg.TTLMaxHours)
	}
	return nil
}

// baselineFor — ACKNOWLEDGED signatúry: fingerprinty flowu pred časom until
// (bez dolnej hranice). Prázdny výsledok NIE je chyba — je to „flow nemal
// históriu".
func (a *FlowAck) baselineFor(ctx context.Context, flow string, until time.Time) (map[string]bool, error) {
	if a.stats == nil {
		return nil, nil
	}
	samples, err := a.stats.FlowFingerprintStats(ctx, flow, time.Time{}, until)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(samples))
	for _, s := range samples {
		if s.Fingerprint != "" {
			out[s.Fingerprint] = true
		}
	}
	return out, nil
}

// Muted — hot-path otázka funnela: „potlačiť pre tento flow problem
// instances / investigácie / notifikácie?". Iba číta; expiráciu
// hodnotí lenivo, preto mute končí presne na expires_at bez reaperu.
func (a *FlowAck) Muted(flow string) bool {
	key := normalizeFlowName(flow)
	if key == "" {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	e, ok := a.entries[key]
	if !ok {
		return false
	}
	return e.live(a.now())
}

// Observe — započítaj event utlmeného flowu (ingest funnel volá pre KAŽDÝ
// event, utlmený aj neútlmený). Vráti true, ak bol event utlmený — volajúci
// podľa toho NEVYTVORÍ problem instance, pričom počítadlo aj fingerprint
// ostali zachované (E-01 zápis beží pred routingom, lokipull.go:103).
//
// Počítadlo + meter seam: to je dokazovateľné „count + fingerprint zachovaný"
// z F-203, nie len tvrdenie v dokumente.
func (a *FlowAck) Observe(e FlowEvent) bool {
	key := normalizeFlowName(e.Flow)
	if key == "" {
		return false
	}
	now := a.now()
	a.mu.Lock()
	entry, ok := a.entries[key]
	if !ok {
		a.mu.Unlock()
		return false
	}
	if !entry.live(now) {
		// Vypršaný mute: prechod na ACTIVE tu (a v RevalidateAll sweepe), nie
		// na hodinách — event je najlacnejší dôvod si toho všimnúť.
		if entry.state == domain.FlowAckNoise {
			entry.state = domain.FlowAckActive
			entry.reason = AckReasonTTLExpired
		}
		a.mu.Unlock()
		return false
	}
	entry.events++
	display := entry.flow
	a.mu.Unlock()

	// Meter až mimo zámok: adapter by inak držal OTel volanie pod zámkom.
	if a.counter != nil {
		a.counter.AddMutedFlowEvents(display, 1)
	}
	return true
}

// Revalidation — výsledok jednej revalidácie (loguje sa, testuje,
// neperzistuje: perzistentný je len stav a dôvod).
type Revalidation struct {
	Flow                 string
	At                   time.Time
	Skipped              bool
	Reason               string
	Total                int64
	NewEvents            int64
	NewShare             float64
	NewSignatures        []NewSignature
	Stays                bool
	ReArmed              bool
	BaselineBootstrapped bool
}

// ackDecision — výsledok čistého re-arm rozhodnutia nad distribúciou
// fingerprintov (rozhodnutie bez vedľajších účinkov, testovateľné samostatne).
type ackDecision struct {
	ReArmed              bool
	Stays                bool
	Reason               string
	BaselineBootstrapped bool
	NewShare             float64
}

// decideRevalidation — ČISTÉ re-arm rozhodnutie: žiadny
// zámok, DB, log ani čas — iba signatúry, ich podiely a prahy. Pravidlá,
// prvé splnené vyhráva (poradie = priorita):
//  1. high-severity nová signatúra → re-arm (absolútna podmienka
//     „akákoľvek", platí aj pri bootstrap baseline — kritický signál je
//     presne to, čoho sa mute môže stať slepým);
//  2. prázdna baseline → bootstrap: bez známej množiny nemôže existovať
//     „nová" signatúra v zmysle prahu, mute zostáva a baseline sa ustanoví
//     (inak by sa čerstvý mute sám re-armol po 24 h — dokumentovaná
//     interpretácia, pravidlo 3)
//  3. share ≥ AckNewSignatureShare alebo known < AckKnownShareStay → re-arm
//     (doplnkové pravidlá ≥5 % nová / ≥95 % zostáva, obe s ≥
//     v bode 95/5 vyhráva re-arm);
//  4. inak mute zostáva (recheck OK).
//
// known = podiel eventov na acknowledged signatúrach; total = 0 ⇒ known = 1:
// mut bez prevádzky sa re-checkuje ako v poriadku (nič nedokazuje regresiu).
func decideRevalidation(baselineLen int, news []NewSignature, total, newTotal int64) ackDecision {
	share := 0.0
	if total > 0 {
		share = float64(newTotal) / float64(total)
	}
	known := 1.0
	if total > 0 {
		known = float64(total-newTotal) / float64(total)
	}
	highSeverity := false
	for _, n := range news {
		if n.Severity.Weight() >= AckReArmSeverity.Weight() {
			highSeverity = true
			break
		}
	}
	switch {
	case highSeverity:
		return ackDecision{ReArmed: true, Reason: AckReasonNewSignatureSev, NewShare: share}
	case baselineLen == 0:
		return ackDecision{Stays: true, Reason: AckReasonBaselineBootstrap, BaselineBootstrapped: true, NewShare: share}
	case share >= AckNewSignatureShare || known < AckKnownShareStay:
		return ackDecision{ReArmed: true, Reason: AckReasonNewSignatureShare, NewShare: share}
	default:
		return ackDecision{Stays: true, Reason: AckReasonRecheckOK, NewShare: share}
	}
}

// observedFingerprints — množina neprázdnych fingerprintov zo vzoriek (baseline
// bootstrap: čo stroj v okne skutočne videl). Čistá funkcia po samples —
// samostatne testovateľná, žiadny zámok ani DB.
func observedFingerprints(samples []FingerprintSample) map[string]bool {
	obs := make(map[string]bool, len(samples))
	for _, s := range samples {
		if s.Fingerprint != "" {
			obs[s.Fingerprint] = true
		}
	}
	return obs
}

// purgeAckRows — zmaže E-10 rukoväte utlmenia po re-arme. Re-arm je už
// rozhodnutý a aplikovaný v pamäti; riadok, ktorý sa nepodarilo zmazať, vyprší
// v TTL — mute sa preto nevráti (dokumentovaný fail-safe, logovaný Error).
func (a *FlowAck) purgeAckRows(ctx context.Context, display string, ids []string) {
	for _, id := range ids {
		if err := a.acks.Delete(ctx, id); err != nil {
			a.log.Error("flowack: re-arm prebehol, ack riadok ostal (vyprší v TTL)",
				"flow", display, "id", id, "error", err)
		}
	}
}

// ackSnapshot — konzistentný odčítací odraz entry pre jednu revalidáciu,
// obstaraný pod RLock. Drží len hodnoty (žiadny ukazovateľ na entry), takže sa
// s ním pracuje mimo zámku bez preteku.
type ackSnapshot struct {
	display   string
	baseline  map[string]bool
	ids       []string
	expiresAt time.Time
	ttl       int
	since     time.Time
}

// snapshotForRevalidation — krok (1) revalidácie: pod RLock urobí konzistentné
// odčítanie entry. ok=false, ak entry nechýba alebo už nie je live — volajúci
// then vráti NotMuted. Zámok sa nedrží cez následný dotaz (dokumentovaný
// vzor snapshot → dotaz → aplikovanie).
func (a *FlowAck) snapshotForRevalidation(key string, now time.Time) (ackSnapshot, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	e, ok := a.entries[key]
	if !ok || !e.live(now) {
		return ackSnapshot{}, false
	}
	since := e.lastRecheck
	if since.IsZero() {
		since = e.expiresAt.Add(-time.Duration(e.ttlHours) * time.Hour)
	}
	baseline := make(map[string]bool, len(e.baseline))
	for fp := range e.baseline {
		baseline[fp] = true
	}
	return ackSnapshot{
		display:   e.flow,
		baseline:  baseline,
		ids:       append([]string(nil), e.ids...),
		expiresAt: e.expiresAt,
		ttl:       e.ttlHours,
		since:     since,
	}, true
}

// applyRevalidationLocked — krok (4) revalidácie: druhý záber zápisovým zámkom
// s kontrolou, že sa mute medzitým nezmenil (iný expiresAt/ttl ⇒ výsledok
// patrí inému muteu, vracia false). Pri bootstrap baseline nastaví pozorované
// fingerprinty; pri re-arme prehodí na ACTIVE a vyprázdni rukoväte (neskorší
// ručný re-arm nesmie mazaný ID opakovať — idempotencia). Vracia true, ak bola
// zmena aplikovaná na ten istý mute.
func (a *FlowAck) applyRevalidationLocked(key string, now, expiresAt time.Time, ttl int, dec ackDecision, samples []FingerprintSample) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, stillThere := a.entries[key]
	if !stillThere || cur.expiresAt != expiresAt || cur.ttlHours != ttl {
		return false
	}
	if dec.BaselineBootstrapped {
		cur.baseline = observedFingerprints(samples)
	}
	if dec.ReArmed {
		cur.state = domain.FlowAckActive
		cur.reason = dec.Reason
		cur.baseline = nil
		// Rukoväť mažeme už tu (ak DELETE neskôr zlyhá, riadok vyprší v TTL
		// a mut sa nevráti — dokumentovaný fail-safe smer).
		cur.ids = nil
	} else {
		cur.lastRecheck = now
		cur.reason = dec.Reason
	}
	return true
}

// Revalidate — re-validácia jedného flowu. Volá ju engine
// na 24-h tick, config-hash hook aj testy.
//
// Okno = (lastRecheck, now], prvé okno siaha po created_at (= expires_at −
// ttl), takže sa nestratí ani jeden event od ack („všetky muted eventy od
// posledného rechecku"). Dolná hranica je otvorená len v prvom
// okne — potom ju posúva lastRecheck, inak by sa mute hodnotil čoraz drahšie
// a stále o tom istom šume.
//
// Zámok sa nedrží cez dotaz: snapshot → dotaz → aplikovanie s kontrolou, že
// rozhodnutie medzitým niekto nezmenil (inak by sme aplikovali výsledok na
// iný mute).
func (a *FlowAck) Revalidate(ctx context.Context, flow string) (Revalidation, error) {
	key := normalizeFlowName(flow)
	if key == "" {
		return Revalidation{Flow: flow, Skipped: true, Reason: AckReasonNotMuted, Stays: true}, nil
	}
	now := a.now()
	if a.stats == nil {
		return Revalidation{Flow: key, At: now, Skipped: true, Reason: AckReasonStatsUnavailable, Stays: true}, nil
	}

	// (1) snapshot — konzistentné odčítanie entry pod RLock, potom von zo
	// zámku (snapshotForRevalidation).
	snap, ok := a.snapshotForRevalidation(key, now)
	if !ok {
		return Revalidation{Flow: key, At: now, Skipped: true, Reason: AckReasonNotMuted, Stays: true}, nil
	}

	// (2) dotaz — agregácia fingerprintov v okne, mimo zámku.
	samples, err := a.stats.FlowFingerprintStats(ctx, snap.display, snap.since, now)
	if err != nil {
		// Chyba agregácie NESMIE byť tichý re-arm ani tichý mute: mute
		// zostáva (rozhodnutie operátora), len nie je zdôvodnené. Log +
		// chyba von (F-101 DS-04: žiadna tichá degradácia).
		return Revalidation{Flow: snap.display, At: now, Skipped: true, Reason: AckReasonStatsUnavailable, Stays: true},
			fmt.Errorf("triage: flowack revalidácia %s: %w", snap.display, err)
	}

	// (3) rozhodnutie — čistá funkcia nad distribúciou (decideRevalidation).
	total, newTotal, news := classifySignatures(snap.baseline, samples)
	dec := decideRevalidation(len(snap.baseline), news, total, newTotal)
	res := Revalidation{
		Flow: snap.display, At: now, Total: total, NewEvents: newTotal,
		NewShare: dec.NewShare, NewSignatures: news,
		ReArmed: dec.ReArmed, Stays: dec.Stays, Reason: dec.Reason,
		BaselineBootstrapped: dec.BaselineBootstrapped,
	}

	// (4) aplikovanie — druhý záber zámkom s kontrolou, že rozhodnutie
	// medzitým nikto nezmenil (applyRevalidationLocked).
	if !a.applyRevalidationLocked(key, now, snap.expiresAt, snap.ttl, dec, samples) {
		return Revalidation{Flow: snap.display, At: now, Skipped: true, Reason: AckReasonNotMuted, Stays: true}, nil
	}

	if !res.ReArmed {
		a.log.Debug("flowack: revalidácia — mute zostáva",
			"flow", snap.display, "reason", res.Reason, "total", res.Total, "new_share", res.NewShare)
		return res, nil
	}

	// (5) re-arm trvá: zmaž E-10 rukoväte, loguj a notifikuj mimo zámku.
	a.purgeAckRows(ctx, snap.display, snap.ids)
	a.log.Info("flowack: AUTO RE-ARM — acknowledged flow produkuje nový signál",
		"flow", snap.display, "reason", res.Reason, "new_share", res.NewShare,
		"total", res.Total, "new_signatures", len(res.NewSignatures))
	// Notifikácia mimo zámok aj mimo DB slučku (seam môže byť pomalý).
	if a.notifier != nil {
		a.notifier.NotifyFlowReArmed(ReArmNotice{
			Flow: snap.display, Reason: res.Reason, NewSignatures: res.NewSignatures,
			NewShare: res.NewShare, At: now,
		})
	}
	return res, nil
}

// RevalidateAll — revalidácia všetkých utlmených flowov + sweep expirácií.
// Volá ju engine; chyba jedného flowu nezastaví ostatných (crash-nesmie,
// kultúra ingest workerov). Vracia výsledky v poradí podľa mena.
func (a *FlowAck) RevalidateAll(ctx context.Context) ([]Revalidation, error) {
	now := a.now()
	a.mu.Lock()
	expired := make([]string, 0, 4)
	flows := make([]string, 0, len(a.entries))
	for key, e := range a.entries {
		if e.state != domain.FlowAckNoise {
			continue
		}
		if !now.Before(e.expiresAt) {
			e.state = domain.FlowAckActive
			e.reason = AckReasonTTLExpired
			expired = append(expired, e.flow)
			continue
		}
		flows = append(flows, key)
	}
	a.mu.Unlock()

	for _, f := range expired {
		a.log.Info("flowack: TTL vypršal, flow je aktívny", "flow", f, "reason", AckReasonTTLExpired)
	}

	sort.Strings(flows)
	out := make([]Revalidation, 0, len(flows))
	var errs []error
	for _, key := range flows {
		res, err := a.Revalidate(ctx, key)
		out = append(out, res)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// ConfigHashChanged — hook na zmenu konfigurácie flowu v Orbits
// „zmena flow konfigurácie v Orbits (5-min API sync) → okamžitá
// re-validácia"). Volajúcim je budúcí Orbit sync — dnes je hook pripravený,
// napojený na test a pripravený na produkčný volací bod.
//
// Prvý videný hash sa LEN zapamätá: „zmena" nemožno tvrdiť bez predchádzajúcej
// hodnoty — klamať by znamenalo revalidovať pri každom štarte.
// Zmena pri utlmenom flowu spúšťa revalidáciu IHNEĎ, bez čakania na tick.
func (a *FlowAck) ConfigHashChanged(ctx context.Context, flow, hash string) (bool, error) {
	key := normalizeFlowName(flow)
	if key == "" {
		return false, ErrAckFlowName
	}
	a.mu.Lock()
	e, ok := a.entries[key]
	if !ok {
		e = &ackEntry{flow: key, state: domain.FlowAckActive}
		a.entries[key] = e
	}
	first := e.cfgHash == ""
	changed := !first && e.cfgHash != hash
	e.cfgHash = hash
	muted := e.live(a.now())
	a.mu.Unlock()

	if !changed {
		if first {
			a.log.Debug("flowack: flow config hash zaznamenaný (prvýkrát)", "flow", key)
		}
		return false, nil
	}
	a.log.Info("flowack: flow config hash sa zmenil → okamžitá revalidácia",
		"flow", key, "muted", muted, "reason", AckReasonConfigHashChanged)
	if !muted {
		return true, nil
	}
	res, err := a.Revalidate(ctx, key)
	if err != nil || res.ReArmed || res.Skipped {
		return true, err
	}
	// Mut zostal, ale bol preskúmaný kvôli config-hashu — dôvod stavu
	// vypovedá o spúšťačovi, nie o periodicite (konzument vidí, prečo).
	a.mu.Lock()
	if cur, ok := a.entries[key]; ok {
		cur.reason = AckReasonConfigHashChanged
	}
	a.mu.Unlock()
	return true, nil
}

// recordLocked — hodnotový snímok pod zámkom. Lenivá expirácia: vypršaný mute
// sa navonok javí ako ACTIVE, záznam v mape prepíše až sweep/Observe.
func (e *ackEntry) recordLocked(now time.Time) domain.FlowAckRecord {
	state, reason := e.state, e.reason
	if e.state == domain.FlowAckNoise && !now.Before(e.expiresAt) {
		state, reason = domain.FlowAckActive, AckReasonTTLExpired
	}
	return domain.FlowAckRecord{
		Flow:      e.flow,
		State:     state,
		TTLHours:  e.ttlHours,
		ExpiresAt: e.expiresAt,
		AckedAt:   e.expiresAt.Add(-time.Duration(e.ttlHours) * time.Hour),
		Note:      e.note,
		CreatedBy: e.createdBy,
		// LastRecheck: nulový = mute ešte nebol re-validovaný (vylúčené
		// serializovať rok 1 — konzument rozlíši „nikdy" podľa nuly).
		LastRecheck:      e.lastRecheck,
		LastReason:       reason,
		EventsWhileMuted: e.events,
	}
}

// FlowAckByName — ack stav jedného flowu; false = stroj o ňom nevie nič.
// API z toho NEROBÍ 404: neznámy ack nie je neznámy flow ( odpovedá ACTIVE).
func (a *FlowAck) FlowAckByName(name string) (domain.FlowAckRecord, bool) {
	key := normalizeFlowName(name)
	if key == "" {
		return domain.FlowAckRecord{}, false
	}
	now := a.now()
	a.mu.RLock()
	defer a.mu.RUnlock()
	e, ok := a.entries[key]
	if !ok {
		return domain.FlowAckRecord{}, false
	}
	return e.recordLocked(now), true
}

// ListFlowAcks — všetky ack stavy utriedené podľa mena (rovnaká konvencia
// ako StateTracker.ListFlows — API na nej stabilne paginuje).
func (a *FlowAck) ListFlowAcks() []domain.FlowAckRecord {
	now := a.now()
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]domain.FlowAckRecord, 0, len(a.entries))
	for _, e := range a.entries {
		out = append(out, e.recordLocked(now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Flow < out[j].Flow })
	return out
}

// classifySignatures — rozdelí distribúciu okna na známé (baseline) a nové
// signatúry. Prachy počíta až volajúci, tu sa iba meria.
//
// Utriedenie podľa počtu eventov zostupne: log aj notifikácia musia ukázať
// najväčší nový signál ako prvý (operátor podľa toho usúdi, či ide o šum).
func classifySignatures(baseline map[string]bool, samples []FingerprintSample) (total, newTotal int64, news []NewSignature) {
	for _, s := range samples {
		if s.Events <= 0 {
			continue
		}
		total += s.Events
		if baseline[s.Fingerprint] {
			continue
		}
		newTotal += s.Events
		news = append(news, NewSignature{Fingerprint: s.Fingerprint, Events: s.Events, Severity: s.Severity})
	}
	if total > 0 {
		for i := range news {
			news[i].Share = float64(news[i].Events) / float64(total)
		}
	}
	sort.Slice(news, func(i, j int) bool {
		if news[i].Events != news[j].Events {
			return news[i].Events > news[j].Events
		}
		return news[i].Fingerprint < news[j].Fingerprint
	})
	return total, newTotal, news
}

// RunFlowAck — re-validačný engine (dodávka 2): ticker s okamžitým prvým
// tickom (tvar RunCapacitySupervisor / RunOrbitSync), perióda z
// GNOT_TRIAGE_ACK_REVALIDATE (default 24 h). Vracia sa po
// zrušení ctx.
//
// Okamžitá revalidácia pri zmene config-hashu NIE JE súčasť ticku — volá ju
// ConfigHashChanged hook priamo, takže meškanie tickeru nie je
// meškaním kontraktu.
//
// Chýbajúce povinné dependency = wiring chyba: worker sa nespustí a zaloguje
// ERROR (mute bez revalidácie by klamal, že sa kontroluje).
func RunFlowAck(ctx context.Context, a *FlowAck, interval time.Duration) {
	if a == nil {
		slog.Default().Error("flowack: nil FlowAck — re-validačný engine NEBEŽÍ")
		return
	}
	if a.acks == nil {
		a.log.Error("flowack: AckStore chýba — re-validačný engine NEBEŽÍ", "error", ErrAckNoStore)
		return
	}
	if interval <= 0 {
		interval = a.cfg.RevalidateEvery
	}
	tick := func() {
		results, err := a.RevalidateAll(ctx)
		if err != nil {
			a.log.Warn("flowack: revalidačný tick mal chyby (mute zostáva, skúsime ďalší tick)", "error", err)
		}
		for _, r := range results {
			if r.ReArmed {
				a.log.Info("flowack: tick re-armol flow", "flow", r.Flow, "reason", r.Reason, "new_share", r.NewShare)
			}
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick() // okamžitý prvý tick: reštart nesmie čakať deň, kým sa na mute prvý raz pozrie
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
