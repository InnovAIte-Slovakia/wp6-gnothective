package store

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// Perzistenčné modely = 1:1 mapping na stĺpce §2 (E-01..E-17 + E-03b).
// NULL-able stĺpce majú pgtype.* (nie sql.Null*: pgx natívne codec, obidva
// smery bez dohady). jsonb polia sú []byte — volajúci (core) drží marshalling
// na domain typ; store nedecoduje obsah dokumentov.
// Výnimka: ProblemInstance.PriorityScore je *float64 (requirements) — scalar
// ktorý core spotrebúva ako normálnu hodnotu; scan/insert je cez pgtype.Float8.

// OrbitEvent — E-01 orbit_event: normalizovaný nález z Orbits/Loki.
// Stĺpce dedup_hash/truncated pridala migrácia 000021 (requirements, #10)
// dedup_hash je kanonický kľúč sha256(loki_ts + raw_line) (F-102, plan D1
// — forma je JEDNA a píše ju core pomôcka ingest.DedupHash, store ju len uloží) a
// truncated nesie príznak neúplného riadka po 256 KB strope Loki (F-103).
type OrbitEvent struct {
	ID          pgtype.UUID
	Ts          time.Time
	Flow        string
	FlowType    string
	Source      string
	Raw         []byte
	Fingerprint string
	Severity    pgtype.Text // NULL = event bez nálezu
	DedupHash   string      // NOT NULL, UNIQUE — ON CONFLICT cieľ (ingest.DedupHash)
	Truncated   bool        // neúplný riadok zachránený salvage cestou (F-103)
}

// ProblemInstance — E-02 problem_instance: agregát podľa fingerprintu.
// Stĺpce priority_score/last_change pribudli v migrácii 000019 (requirements)
// last_change je kotva staleness "72 h bez zmeny severity/anchorov" (F-206),
// priority_score je L4 skóre (NULL = doposiaľ neposkórované).
type ProblemInstance struct {
	ID              pgtype.UUID
	Fingerprint     string
	FirstSeen       time.Time
	LastSeen        time.Time
	RecurrenceCount int32
	SeverityMedian  pgtype.Text
	State           string // active|stale|muted|resolved
	Anchors         []byte
	PriorityScore   *float64  // NULL = neposkórované (L4 skóre 0–1, F-206)
	LastChange      time.Time // kotva staleness; nulová hodnota = "neposunulo sa" (COALESCE)

	// Polia riadku zoznamu (UI-7). Plní ich VÝHRADNE problemListSQL
	// (repo_readapi.go) — ostatné cesty (Get/ListQueue*/Count*) ich nevyberajú,
	// takže tam ostávajú nulové. Nulová hodnota = „neznáme" (pitfall note
	// konvencia), nie chyba: zoznam sa renderuje aj pri chýbajúcom investigačnom
	// alebo výskytovom joine (LEFT JOIN).
	Band               string      // P1..P4 podľa D1 (pBandCaseSQL, jediná definícia)
	Verdict            pgtype.Text // root_cause_status poslednej investigácie (NULL = bez reportu)
	InvestigationState pgtype.Text // state poslednej investigácie (NULL = žiadna)
	HasPendingReview   bool        // EXISTS pending review_queue nad investigation klastra
	Occ24h             int32       // orbit_event výskyty za posledných 24 h
	OccPrev24h         int32       // orbit_event výskyty za predchádzajúcich 24 h
}

// ProblemCluster — E-03 problem_cluster: unit of investigation (F-406).
type ProblemCluster struct {
	ID            pgtype.UUID
	Category      string
	SharedAnchors []byte
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ClusterMember — E-03b problem_cluster_member: členstvo kopy (DS-01).
type ClusterMember struct {
	ClusterID         pgtype.UUID
	ProblemInstanceID pgtype.UUID
	MergedAt          time.Time
	MergedBy          pgtype.Text
}

// Investigation — E-04 investigation: stavový stroj vyšetrovania kopy.
// Priority (migrácia 000030, requirement) = perzistovaná priorita P1..P4
// (R1b/D3; 1 = najvyššia). Riadi poradie claimu (ListByState ORDER BY priority);
// Update ju zámerne nemení (sticky medzi pokusmi — issue „Zavrzané/odkladné").
type Investigation struct {
	ID               pgtype.UUID
	ProblemClusterID pgtype.UUID
	State            string // new|queued|investigating|verifying|reported|closed|stalled|failed|canceled
	Attempt          int32
	Priority         int16 // 1..4 (P1..P4), CHECK 000030; INSERT normalizuje mimo rozsah na 4
	StartedAt        pgtype.Timestamptz
	FinishedAt       pgtype.Timestamptz
	AgentModel       pgtype.Text
	VerifierModel    pgtype.Text
	FallbackUsed     []byte
	StallReason      pgtype.Text
	Budget           []byte
	BudgetUsed       []byte
	TokenCost        int64
}

// Evidence — E-05 evidence: verbatim výsledok nástroja (DS-08; strop 16 MiB
// od 000043, review finding). Complete/FullLoadedAt pribudli v migrácii 000044
// (review finding, P3 stavy dôkazu): Complete=false znamená, že uložená
// forma je po retenčnom downsizingu orezaný bounded render — nie plný payload;
// FullLoadedAt = čas posledného plného uloženého čítania modelom (NULL = nikdy),
// auditný fakt, ktorý downsizing zámerne NEMAŽE.
type Evidence struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	Tool            string
	Query           string
	Ts              time.Time
	RawResult       []byte
	ResultHash      string
	Complete        bool               // false = uložená forma je bounded render (000044)
	FullLoadedAt    pgtype.Timestamptz // NULL = model nikdy nedostal plnú uloženú formu
}

// Hypothesis — E-06 hypothesis: H1..Hn vyšetrovania.
type Hypothesis struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	Ord             int32
	Text            string
	Status          string // PROVEN|ELIMINATED|UNRESOLVED
	EvidenceIDs     []pgtype.UUID
	// EliminatedBy — Q7 (R1/B7): evidence IDs, ktoré elimináciu
	// PODOPIERAJÚ (gate-verified v čase Q7 kontroly); nil → '{}'
	// (uuidArrayParam), migrácia 000038, NOT NULL DEFAULT '{}'.
	EliminatedBy []pgtype.UUID
	// QuotedEvidence — S-7 (requirement): jsonb dokument so snipetmi
	// ktoré gate odmietol (forenzná stopa po ApplyDowngrade). nil → '[]'
	// (jsonbArrayParam); migrácia 000032, DEFAULT '[]'.
	QuotedEvidence []byte
	Reason         pgtype.Text
}

// Report — E-07 report: verdict vyšetrovania (1:1, ERD).
//
// DataLimited/DataLimitedSources pribudli v migrácii 000031 (requirement)
// honest verdict anotácia — UNRESOLVED kvôli chýbajúcim dátovým zdrojom
// rozlíšiteľný od iného UNRESOLVED (data_limited = ≥1 pokus o unavailable tool
// počas behu; sources = pokusy ∪ heuristické citácie, provenance
// attempt|heuristic) + zrkadlo report.json polí. DataLimitedSources je jsonb
// dokument verbatim ([]byte — konvencia hlavičky súboru), prázdne → '[]'
// (jsonbArrayParam).
type Report struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	RootCauseStatus string
	Confidence      pgtype.Float8
	Markdown        string
	JSON            []byte
	VerifierVerdict pgtype.Text
	QuorumDegraded  bool
	DataLimited     bool
	// DataLimitedSources — jsonb NOT NULL DEFAULT '[]'::jsonb (000031).
	DataLimitedSources []byte
	CreatedAt          time.Time
}

// InvestigationFeedback — E-08 investigation_feedback: spätná väzba operátora.
type InvestigationFeedback struct {
	ID                 pgtype.UUID
	InvestigationID    pgtype.UUID
	Rating             string // confirmed|incorrect|partial
	CorrectedRootCause pgtype.Text
	Note               pgtype.Text
	Evidence           []byte
	CreatedBy          string
	CreatedAt          time.Time
}

// KnownPattern — E-09 known_pattern: pamäť + fast-path (activation gate S-07).
type KnownPattern struct {
	ID               pgtype.UUID
	PatternSignature string
	Category         string
	Resolution       string
	Confidence       pgtype.Float8
	Source           string // human_confirmed|llm_candidate
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Activated        bool
	ConfirmedBy      pgtype.Text
}

// CorrectionMemory — correction_memory (000029, requirement): korekčná
// pamäť vznikajúca pri "incorrect" feedbacku. NIE je E-entita §2
// (research-born tabuľa, derivát E-08) — rovnaký precedens ako NotificationTierState/
// MuteRule/ConfigSection. Injectuje sa do LLM kontextu NOVÝCH vyšetrovaní
// rovnakého typu: matching = exaktná pattern_signature = fingerprint zhoda
// (requirement semantika), category ako fallback. pattern_signature/category/
// original_verdict/corrected_verdict/correction_text sú NULL-able cez pgtype.Text
// (rovnako E-08 note/corrected_root_cause); original_verdict = root_cause_status
// v čase feedbacku, corrected_verdict = corrected_root_cause, correction_text =
// note. evidence jsonb NOT NULL DEFAULT '{}' (jsonbParam, helpers.go:23; DS-08
// 256KB cap viaže len evidence.raw_result, nie toto). created_by = OIDC subject
// (E-08 konvencia), investigation_id FK CASCADE. Žiadny unique constraint
// (viac korekcií za signature = história).
type CorrectionMemory struct {
	ID               pgtype.UUID
	InvestigationID  pgtype.UUID
	PatternSignature pgtype.Text // NULL = cluster bez resolvable člena → category matching
	Category         pgtype.Text // NULL-able fallback matching
	OriginalVerdict  pgtype.Text
	CorrectedVerdict pgtype.Text
	CorrectionText   pgtype.Text
	Evidence         []byte    // jsonb NOT NULL DEFAULT '{}'
	CreatedBy        string    // NOT NULL
	CreatedAt        time.Time // NOT NULL DEFAULT now()
}

// InvestigationMemory — investigation_memory (000044, review finding)
// modelom riadená pamäť JEDNÉHO behu. NIE JE correction_memory (000029):
// correction_memory je ľudská korekcia pre NOVÉ vyšetrovania, toto je fakt,
// ktorý si model zapísal počas behu (tool memory_write) a ktorý sa vkladá do
// per-turn kontextu. Append-only — riadok nemá edit/delete cestu. Turn = poradie
// kroku behu (ORDER BY turn, created_at), Fact ≤500 znakov (validácia v
// agentloop), EvidenceIDs ≥1 (P3 kontrakt; DB CHECK investigation_memory_
// evidence_ids_nonempty je poistka). Žiadny FK na evidence — retention môže
// dôkaz zmazať skôr, pamäť zostáva (ID sú forenzná stopa, nie join kľúč).
type InvestigationMemory struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	Turn            int32
	Fact            string
	EvidenceIDs     []pgtype.UUID // uuid[] NOT NULL, cardinality ≥ 1 (CHECK)
	CreatedAt       time.Time     // NOT NULL DEFAULT now()
}

// Acknowledgement — E-10 acknowledgement: flow-ack aj problem-ack (E10).
type Acknowledgement struct {
	ID        pgtype.UUID
	Kind      string // flow|problem
	Target    string
	TTLHours  int32
	Note      pgtype.Text
	CreatedBy string
	ExpiresAt time.Time
}

// IngestSource — E-11 ingest_source: whitelist zdroj + per-source watermark.
type IngestSource struct {
	Name            string
	Enabled         bool
	LokiLabelFilter string
	Watermark       pgtype.Timestamptz
	LastPollAt      pgtype.Timestamptz
}

// NotificationRule — E-12 notification_rule: pravidlá notifikácií.
// MuteWindow/MinInterval v SEKUNDÁCH (COMMENT ON v migrácii 000013).
type NotificationRule struct {
	ID          pgtype.UUID
	Match       []byte
	Channel     string
	Target      string
	Template    string
	MuteWindow  int32
	MinInterval int32
}

// NotificationSent — E-13 notification_sent: outbox.
type NotificationSent struct {
	ID       pgtype.UUID
	RuleID   pgtype.UUID
	ReportID pgtype.UUID
	SentAt   pgtype.Timestamptz
	Status   string // pending|retry|sent|failed
}

// NotificationTierState — notification_tier_state (000022, requirement decision record
// D2): perzistovaný stav tier enginu pre jednu kopu. NIE je E-entita §2
// (research-born tabuľa, precedens 000020 orbit_env_snapshot) — E-12/E-13
// schéma zostáva nezmenená.
//
// ClusterID = kanonické UUID kopy; PRÁZDNY reťazec je vyhradený globálny
// digest riadok (digest je jeden za deň pre celý systém, ADR D2). Tier je
// posledné zatriedenie (tier1|tier2|digest), LastSentAt = posledné tier-1
// odoslanie (cooldown 1 h/kopa), LastVerdict = verdict posledného tier-2
// rozhodnutia (raz-per-verdict gate) a LastDigestDay = YYYY-MM-DD v zóne
// GNOT_TIMEZONE (D2; core porovnáva reťazce, ADR rev. 1 D10).
type NotificationTierState struct {
	ClusterID          string
	Tier               string
	LastSentAt         time.Time
	LastVerdict        string
	LastSeverityMedian string
	LastStallReason    string
	LastDigestDay      string
}

// NotificationOutbox — notification_outbox (000023, requirement): fronta
// doručenia notifikácií. NIE je E-entita §2 (research-born tabuľa
// precedens 000020/000022) a NIE je E-13: E-13 = história odoslaní viazaná na
// pravidlo, outbox = riadok, ktorý na doručenie ešte len čaká (D1).
// Nemá RuleID ani ClusterID — doručenie je od rozhodnutia oddelené
// (rule 3), rada je fronta doručenia bez FK na rozhodovaciu cestu.
//
// Recipients = text[] (správa má VIAC príjemcov — notify.FinalRecipients
// vracia union multi-service kopy, authority.go:106-115), NIE NULL: prázdne
// pole znamená „bez príjemcu" (dokumentovaný stav, nie chýbajúca hodnota).
// Priority = poradie čerpania (D2: tier1=0, tier2=1, digest=2 — nižšie prvé,
// takže recovery re-send je P1-prvé). Attempts/State/NextAttemptAt/
// LastAttemptAt/LastError sa menia IBA jedným UPDATE (RecordOutboxAttempt) —
// žiadny stale read-modify-write (pitfall note).
type NotificationOutbox struct {
	ID            pgtype.UUID
	CreatedAt     time.Time
	Tier          string // tier1|tier2|digest (CHECK v 000023)
	Priority      int32  // tier1=0, tier2=1, digest=2
	State         string // pending|delivered|failed (CHECK v 000023)
	Attempts      int32
	NextAttemptAt time.Time
	LastAttemptAt pgtype.Timestamptz // NULL = pokus ešte nebol
	SentAt        pgtype.Timestamptz // NULL = ešte nebolo doručené
	LastError     string
	Subject       string
	Body          string
	Recipients    []string // text[] NOT NULL DEFAULT '{}'
	ClusterID     string   // text NOT NULL DEFAULT '' (requirement #41, 000027)
	Members       []string // text[] NOT NULL DEFAULT '{}' (requirement #41, 000027)
}

// AuditLog — E-14 audit_log: audit každej mutácie (append-only).
type AuditLog struct {
	ID          pgtype.UUID
	Ts          time.Time
	Subject     string
	Email       string // NOT NULL DEFAULT '' (prázdne = anonym/žiadny autentikátor; F-607/requirement)
	Role        string
	Endpoint    string
	PayloadHash string
	Mutation    string
}

// IdempotencyKey — E-15 idempotency_key: claim + uložená odpoveď (TTL 24 h).
type IdempotencyKey struct {
	Key          string
	Subject      string
	Endpoint     string
	ResponseHash pgtype.Text
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// InvestigationEvent — E-16 investigation_event: SSE replay (seq per investigácia).
type InvestigationEvent struct {
	ID              pgtype.UUID
	InvestigationID pgtype.UUID
	Seq             int64
	Type            string
	Payload         []byte
	Ts              time.Time
}

// DeadLetter — E-17 dead_letter: DLQ po vyčerpaných pokusoch.
type DeadLetter struct {
	ID         pgtype.UUID
	EntityType string
	EntityID   string
	Reason     string
	Payload    []byte
	FailedAt   time.Time
	Attempts   int32
}

// OrbitEnvSnapshot — snapshot stavu zdroja prostredia z Orbit environment-summary
// (tabuľa orbit_env_snapshot, migrácia 000020; F-104, §2.1
// requirement). Nie E-entita §2 — vznikla rozhodnutím v requirement.
// Trend/LastFinding sú []byte s jsonb dokumentom verbatim (store dekóduje
// obsah dokumentov — konvencia hlavičky tohto súboru); MaxSeverityRecent a
// LastFinding NULL-able cez pgtype.Text, resp. nil []byte.
type OrbitEnvSnapshot struct {
	Source            string // PK — meno zdroja z odpovede API
	State             string // NOISY|TROUBLED|SILENT (CHECK v 000020)
	Trend             []byte // jsonb pole; prázdne → default '[]'
	LastFinding       []byte // jsonb dokument; nil = NULL (zdroj bez nálezu)
	MaxSeverityRecent pgtype.Text
	SyncedAt          time.Time // čas posledného úspešného snapshotu
}

// MuteRule — mute_rule (000024, requirement, decision record): pravidlo
// utíšenia triedy alertov. NIE je E-entita §2 (research-born tabuľa
// precedens 000020/000022/000023) a NIE je E-12 notification_rule (D1: schéma
// notification_rule je zamrznutá) — separátny config objekt
// (api/v1/config/mute-rules).
//
// Service/Flow/Severity sú match dimenzie s WILDCARD semantikou: NULL (pgtype
// nevalid) = platí pre ľubovoľnú hodnotu, valid = rovnosť (D6). TTLHours viaže
// DB CHECK (permanent = true OR ttl_hours BETWEEN 1 AND 168, E6). ExpiresAt je
// NULL (nevalid) pre permanent pravidlá — tie platia do explicitného DELETE.
type MuteRule struct {
	ID        pgtype.UUID
	CreatedAt time.Time
	Service   pgtype.Text        // NULL = wildcard (ľubovoľná služba)
	Flow      pgtype.Text        // NULL = wildcard
	Severity  pgtype.Text        // NULL = wildcard
	StartsAt  pgtype.Timestamptz // NULL = okno od vytvorenia
	EndsAt    pgtype.Timestamptz // NULL = okno do TTL expirácie
	TTLHours  int32              // 1..168 (CHECK pri permanent=false)
	Permanent bool
	CreatedBy string             // NOT NULL DEFAULT '' (systémový záznam, nie chýbajúca hodnota)
	ExpiresAt pgtype.Timestamptz // NULL = permanent (bez expirácie)
}

// ConfigSection — service_config (000026, requirement, F-601 scope item 5)
// jedna konfiguračná sekcia (section PRIMARY KEY, enumerácia viazaná CHECK).
// Config je surový jsonb dokument verbatim — rovnaká konvencia ako ostatné
// jsonb stĺpce (models.go:11 "volajúci drží marshalling"), prázdne []byte sa
// posiela ako '{}' cez jsonbParam. UpdatedBy nesie identitu autora mutácie
// (parallela k 000024:26 created_by / 000025 audit_log.email: prázdne =
// anonymný subjekt / žiadny autentikátor).
type ConfigSection struct {
	Section   string    // PRIMARY KEY; enum triage|models|notifications|runtime
	Config    []byte    // jsonb dokument verbatim
	UpdatedBy string    // NOT NULL DEFAULT '' (systémový záznam, nie chýbajúca hodnota)
	UpdatedAt time.Time // now() pri zápise (Get vracia uložený čas)
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
