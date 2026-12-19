// Package domain definuje jadrové entity gnothective (§3 dátový model).
// Závislosti smerujú dovnútra: ingest/triage/investigate závisia od domain,
// domain nezavisí od ničoho.
package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// FlowType — typ orbit flowu; určuje L1 routing (03-triage-analyza.md §3).
type FlowType string

const (
	FlowTypeLLM       FlowType = "LLM"       // agent flowy → L1 dedup kanál
	FlowTypeCondition FlowType = "CONDITION" // node_health, litellm_failed → StateTracker
	FlowTypeTest      FlowType = "TEST"      // test flowy → blacklist (24h re-validácia)
	FlowTypeJS        FlowType = "JS"        // tempo-sydafa-generator-test → ako TEST
	FlowTypeOther     FlowType = "OTHER"     // regex_error_scanner, loki_app_logs → plná triage
)

// FlowState — ON/OFF stav CONDITION flowu v pasívnom inventári (requirement
// F-202, §2.2 "StateTracker — presný v1 scope"). Menný typ je
// v domain (rovnaká úvaha ako ProblemState): hodnoty sú väzbové pre API
// kontrakt (GET /api/v1/flows) aj pre core logiku (triage/
// statetracker.go); api nesmie importovať triage a triage nesmie importovať
// api (§4.5), preto sa kontrakt stretáva tu.
//
//	ON  = za posledné ticho-okno (StateTracker silence window) flow niečím
//	      prispel (CONDITION events prichádzajú)
//	OFF = ticho: žiadny event za okno ALEBO Orbit env-summary hlási SILENT
type FlowState string

const (
	FlowOn  FlowState = "on"  // CONDITION events prichádzajú
	FlowOff FlowState = "off" // flow ticho (nie event za okno, resp. SILENT)
)

// FlowRecord — jeden riadok pasívneho inventára flowov (read-model pre
// GET /api/v1/flows, requirement). Vzniká v triage.StateTracker, číta ho
// api vrstva — preto je v domain (žiaden priamy import triage z api).
//
// Inventár JE pasívny: tento záznam NIE JE problem_instance, nema za sebou
// investigáciu ani notifikáciu (— "NEtvorí problémy, investigácie
// ani notifikácie"; prechody do anomálií sú v2).
type FlowRecord struct {
	Name     string    // kanonické meno flowu (normalizované, l1.go)
	FlowType FlowType  // deklarovaný typ flowu (parser best-effort, L1 to isté)
	Category string    // filter — source family z E-01 orbit_event.source
	State    FlowState // ON/OFF podľa tichého okna + env-summary
	// FirstSeen/LastSeen — prvé/posledné pozorovanie eventu. Nulový čas =
	// flow bol založený iba implicitne (env-summary SILENT), ešte nič neprispel.
	FirstSeen time.Time
	LastSeen  time.Time
	Events    int // počet CONDITION eventov od štartu procesu (in-memory)
	// LastFingerprint — fingerprint posledného eventu (L2 výstup, len úschova;
	// fingerprinting robí fingerprint.go, tu sa iba zaznamenáva).
	LastFingerprint string
	// Muted — ack stav flowu. StateTracker ho NEVYPLŇUJE (vždy false): mute
	// rozhoduje FlowAck (requirement), nie inventár. api vrstva hodnotu
	// zlúči z domain.FlowAckRecord pred serializáciou (merged view), takže
	// na drôte je pravdivá — inventár sám o sebe o mute nevie nič.
	Muted bool
	// Trend — trendové body z Orbit environment-summary verbatim (prvky majú
	// nedefinovaný tvar, Unknown U1 — ingest/orbit.go:111). Snapshot prepisovaný
	// ďalším syncom, nie naša kronika (rovnaká sémantika ako
	// orbit_env_snapshot.trend, migrácia 000020).
	Trend []json.RawMessage
}

// FlowAckState — stav flowu v FlowAcknowledgement (requirement
// F-203, §4.3). Menný typ je v domain z toho istého dôvodu ako
// FlowState/ProblemState: hodnoty viažu API kontrakt (GET /api/v1/flows,
// POST acknowledge/rearm) AJ core logiku (triage/flowack.go), a api nesmie
// importovať triage (§4.5) — kontrakt sa stretáva tu.
//
// Stavový stroj (§4.3, doslovné meny uzlov)
//
//	ACTIVE ──acknowledge──▶ ACKNOWLEDGED_NOISE ──re-arm──▶ ACTIVE (re-armed)
//
// Re-arm spušta expirácia TTL, nová signatúra (≥5 % eventov alebo severity
// ≥ high) alebo zmena flow config-hashu.
type FlowAckState string

const (
	// FlowAckActive — flow nie je utlmený: jeho eventy idú štandardnou
	// pipeline (problem instances, investigácie, notifikácie).
	FlowAckActive FlowAckState = "active"
	// FlowAckNoise — flow je vedome acknowledged ako známy false-positive:
	// eventy sa naďalej COUNTUJÚ + FINGERPRINTUJÚ + UKLADAJÚ (nič sa
	// nestráca), ale netvoria problem instances ani notifikácie.
	FlowAckNoise FlowAckState = "acknowledged_noise"
)

// FlowAckRecord — read-model ack stavu jedného flowu (requirement). Vzniká v
// triage.FlowAck, číta ho api vrstva (GET /api/v1/flows + odpovede POST
// acknowledge/rearm) — preto je v domain, rovnako ako FlowRecord.
//
// Nie je to perzistenčný model: ten je store.Acknowledgement (E-10,
// kind='flow'). Rozdiel je vedomý — tento typ nesie aj odvodené výpočtové
// pole (LastRecheck, reason, počet eventov za mute), ktoré v E-10 nie sú.
type FlowAckRecord struct {
	Flow  string       // kanonické meno flowu (normalizované, l1.go)
	State FlowAckState // active | acknowledged_noise (§4.3)
	// TTLHours/ExpiresAt — serverom vynútený TTL (default 24 h, max 168 h;
	// UC-11, GNOT_ACK_TTL_MAX). Po ExpiresAt je stav ACTIVE bez
	// akéhokoľvek reaperu (lenivé odvodenie, precedent FlowState).
	TTLHours  int
	ExpiresAt time.Time
	// AckedAt — čas posledného acknowledge rozhodnutia.
	AckedAt time.Time
	// Note/CreatedBy — prečo a kto (auditovateľnosť).
	Note      string
	CreatedBy string
	// LastRecheck — čas poslednej re-validácie (24 h perióda).
	// Nulový čas = mute ešte nebol re-validovaný (čerstvo acknutý flow).
	LastRecheck time.Time
	// LastReason — prečo je flow v aktuálnom stave (acknowledged|recheck_ok|
	// new_signature_share|new_signature_severity|ttl_expired|manual_rearm|
	// config_hash_changed). Voľný text konzumentu, nie enum.
	LastReason string
	// EventsWhileMuted — koľko eventov flowu spočítali od acknowledge
	// (dokazovateľ „mute nič nestráca").
	EventsWhileMuted int64
}

// Ack error identity (requirement, FlowAcknowledgement).
//
// Sídlia v domain z toho istého dôvodu ako hodnoty FlowAckState: api vrstva
// podľa nich mapuje HTTP stav (UC-11), triage ich vrstvia — a api
// nesmie importovať triage (§4.5). Zdieľané identity teda musia
// byť v vrstve, ktorú poznajú obe.
//
// errors je stdlib, preto to nevadí doméne „nezávisí od ničoho": závislosť
// je na štandarde, nie na susednej vrstve (rovnako ako encoding/json/time).
var (
	// ErrAckFlowName — prázdne meno flowu (kľúč ack neexistuje) → 400.
	ErrAckFlowName = errors.New("acknowledge: flow name must not be empty")
	// ErrAckTTLNonPositive — TTL ≤ 0 → 400 (explicitnú nulu nespravíme
	// tichou defaultou, fail-fast kultúra requirement).
	ErrAckTTLNonPositive = errors.New("ack TTL must be positive")
	// ErrAckTTLTooLong — TTL nad GNOT_ACK_TTL_MAX (serverom vynútená
	// hranica, UC-11 „422 ak TTL > 168") → 422.
	ErrAckTTLTooLong = errors.New("ack TTL exceeds the maximum limit")
	// ErrAckNoStore — chýba perzistenčné seam: mutáciu nemožno sľúbiť
	// („perzistentný v DB") → 503 / fatálna wiring chyba.
	ErrAckNoStore = errors.New("flow acknowledgement requires persistent storage")
)

// Severity — nálezy z Orbits.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

func (s Severity) Weight() int {
	switch s {
	case SeverityCritical:
		return 4
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	}
	return 0
}

// ProblemState — stav problem_instance (§2.4b lifecycle, requirement).
// Menný typ je v domain (nie v triage/store): values sú väzbové pre DDL CHECK
// (migrácia 000002), pre core logiku (triage/lifecycle.go) aj pre API výstupy;
// store nesmie importovať core (§4.5), preto store drží zrkadlový
// zoznam reťazcov (repo_problem.go problemStates).
type ProblemState string

const (
	ProblemActive   ProblemState = "active"   // aktívny problém (fronta, digest, percentily)
	ProblemStale    ProblemState = "stale"    // 72 h bez výskytu — staleness downgrad
	ProblemMuted    ProblemState = "muted"    // acknowledge/ack (F-211), do expirácie
	ProblemResolved ProblemState = "resolved" // 7 dní bez výskytu — mimo fronty/digestu/percentilov
)

// OrbitEvent — jeden log riadok z orbit-agenta (Loki), normalizovaný parserom.
type OrbitEvent struct {
	Timestamp        time.Time
	Flow             string // napr. "loki_app_logs"
	FlowType         FlowType
	Source           string // loki / prometheus / tempo
	Status           string // anomalies_found / ...
	Level            string
	WindowFrom       time.Time
	WindowTo         time.Time
	LogLinesAnalyzed int
	MaxSeverity      Severity
	Summary          string
	Findings         []Finding
	TraceIDs         []string
	Raw              []byte // pôvodný riadok (retencia 30 dní)
	// Truncated — riadok bol neúplný (256 KB strop Loki na jeden riadok) a
	// uchoval sa salvage cestou: predná časť polí + príznak, NIKDY tichý drop
	// (F-103, requirement, plan D2). Perzistuje do
	// orbit_event.truncated (migrácia 000021); počet takýchto riadkov (po
	// riadku, nie po okne) kŕmi gnothective_ingest_truncated_lines_total.
	Truncated bool
}

// Finding — jeden nález v context.findings[]. Tagy zrkadlia LIVE Orbit tvar
// (severity/description/evidence — probe 2026-10-21, requirement): dekód
// je explicitný, nestojí na case-insensitive zhode mien polí.
type Finding struct {
	Severity    Severity `json:"severity"`
	Description string   `json:"description"`
	Evidence    string   `json:"evidence"`
}

// Anchor — stabilná entita extrahovaná z description+evidence (03-triage-analyza.md §2.1).
type Anchor struct {
	Type  string // host / ip / err / svc / k8s
	Value string
}

// Problem — agregovaný problém (fingerprint), vzniká v triage.
type Problem struct {
	Fingerprint     string
	Flow            string
	Category        string
	FirstSeen       time.Time
	LastSeen        time.Time
	RecurrenceCount int
	LastSeverity    Severity
	MaxSeverity     Severity
	NoisePenalty    float64
	PriorityScore   float64
	Anchors         []Anchor
}

// L1Route — výstup L1 routingu (kam event pôjde).
type L1Route string

const (
	L1FullTriage L1Route = "full_triage" // plná L2–L5 pipeline
	L1StateTrack L1Route = "state_track" // CONDITION → StateTracker kanál
	L1Blacklist  L1Route = "blacklist"   // TEST → blacklist, 24h re-validácia
	L1Drop       L1Route = "drop"        // noise
)

// Config — runtime konfigurácia služby (env §4.3, Phase 0: len flagy + verzia).
type Config struct {
	Version        string
	IngestInterval time.Duration
	MaxConcurrent  int
}

// Basic version metadata.
const (
	ServiceName = "gnothective"
)

// ServiceVersion — var (nie const), lebo ju prepisuje CI build cez
// -ldflags "-X ...domain.ServiceVersion=<verzia>"; default = dev build.
var ServiceVersion = "1.0.0-dev"

// UnknownBuildValue — jediný zdroj pravdy pre neinjektované build polia
// (review finding D-1). "unknown" je merateľný stav (build bez ldflags)
// nie chýbajúca hodnota — preto sa pole v odpovedi nikdy nevynecháva.
// Konštanta drží literál na jednom mieste (Sonar go:S1192).
const UnknownBuildValue = "unknown"

// ServiceBuildSHA / ServiceBuildTime — identita bežiaceho image pre /healthz
// a /version (review finding D-1). Prepisuje ich CI build cez -ldflags
// "-X ...domain.ServiceBuildSHA=${CI_COMMIT_SHA}" a
// "-X ...domain.ServiceBuildTime=${CI_COMMIT_TIMESTAMP}" (plné SHA + RFC 3339
// čas, porovnateľné s docker labelmi image a `git rev-parse HEAD`). Default =
// lokálny build bez injekcie.
var (
	ServiceBuildSHA  = UnknownBuildValue
	ServiceBuildTime = UnknownBuildValue
)

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D-1: UnknownBuildValue + ServiceBuildSHA/ServiceBuildTime — ldflag ciele pre build identitu v /healthz a /version)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: ack sentinel texts translated — they reach the client verbatim through the 400/503 bodies of writeAckError, and ErrAckNoStore carried an internal document reference; errors.Is identities unchanged).
