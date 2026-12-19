package store

// Compile-time kontroly: každá pgx implementácia splňuje svoj kontrakt
// (chýbajúca metóda = chyba kompilácie, nie prekvapenie v behu).
var (
	_ EventRepository = (*PgxEventRepository)(nil)
	// FlowFingerprintStatsRepository je DRUHÝ kontrakt tej istej implementácie
	// (requirement): zámorne samostatné rozhranie, nie rozšírenie EventRepository —
	// to by prinútilo každého konzumenta agregáciu implementovať.
	_ FlowFingerprintStatsRepository = (*PgxEventRepository)(nil)
	_ ProblemRepository              = (*PgxProblemRepository)(nil)
	_ ClusterRepository              = (*PgxClusterRepository)(nil)
	_ InvestigationRepository        = (*PgxInvestigationRepository)(nil)
	_ InvestigationEventRepository   = (*PgxInvestigationEventRepository)(nil)
	_ EvidenceRepository             = (*PgxEvidenceRepository)(nil)
	// EvidenceStatus — P3 stavy + retenčný downsizing (000044, review finding)
	// samostatný kontrakt TEJ ISTEJ implementácie (D1 precedens
	// RetentionRepository nižšie — rozšírenie EvidenceRepository by nútilo
	// testovacie dvojníky v cmd implementovať štyri metódy, ktoré nepoužívajú).
	_ EvidenceStatusRepository = (*PgxEvidenceRepository)(nil)
	// EvidenceExcerpt — item-bound excerpt dôkazu (UI-11): samostatný
	// kontrakt TEJ ISTEJ implementácie (rovnaký precedens ako EvidenceStatus
	// vyššie — čítanie popovera nepatrí do pisárskeho EvidenceRepository).
	_ EvidenceExcerptRepository = (*PgxEvidenceRepository)(nil)
	// Retention — DS-02 retention cleanup (000006 evidence + 000005 state guard):
	// samostatné rozhranie, NIE rozšírenie EvidenceRepository (D1: mazanie evidence
	// je viazané invarianciou poradia — report closed + excerpt materializovaný —
	// ktorú garantuje externý CronJob, nie táto vrstva; rovnaká úvaha ako
	// FlowFingerprintStatsRepository).
	_ RetentionRepository    = (*PgxRetentionRepository)(nil)
	_ HypothesisRepository   = (*PgxHypothesisRepository)(nil)
	_ ReportRepository       = (*PgxReportRepository)(nil)
	_ FeedbackRepository     = (*PgxFeedbackRepository)(nil)
	_ KnownPatternRepository = (*PgxKnownPatternRepository)(nil)
	// CorrectionMemory — correction_memory (000029, requirement): korekčná
	// pamäť z "incorrect" feedbacku; samostatný repo, nie súčasť KnownPattern
	// (D1: known_pattern = potvrdené vzory, correction_memory = korekcie z feedbacku).
	_ CorrectionMemoryRepository = (*PgxCorrectionMemoryRepository)(nil)
	// InvestigationMemory — investigation_memory (000044, review finding)
	// modelom riadená pamäť behu; samostatný repo, NIE CorrectionMemory
	// (D1: correction_memory = ľudská korekcia pre nové vyšetrovania,
	// investigation_memory = fakt zapísaný modelom počas behu — dva životné cykly,
	// nikdy nealiasovať).
	_ InvestigationMemoryRepository = (*PgxInvestigationMemoryRepository)(nil)
	_ AcknowledgementRepository     = (*PgxAcknowledgementRepository)(nil)
	_ IngestSourceRepository        = (*PgxIngestSourceRepository)(nil)
	_ NotificationRepository        = (*PgxNotificationRepository)(nil)
	// TierState — notification_tier_state (000022, requirement decision record D2)
	// research-born tabuľa mimo E-xx (precedens OrbitEnv nižšie).
	_ TierStateRepository = (*PgxTierStateRepository)(nil)
	// Outbox — notification_outbox (000023, requirement): fronta doručenia
	// samostatné rozhranie, NIE súčasť NotificationRepository (D1: outbox a
	// E-13 história odoslaní sú dva životné cykly).
	_ OutboxRepository = (*PgxOutboxRepository)(nil)
	// MuteRule — mute_rule (000024, requirement, decision record): config-layer
	// utíšenie; samostatné rozhranie, NIE súčasť NotificationRepository (D1:
	// mute rule a notification_rule sú dva nezávislé objekty).
	// Config — service_config (000026, requirement, F-601 scope item 5)
	// GET/PUT (upsert) konfiguračných sekcií; samostatné rozhranie, NIE súčasť
	// MuteRules (D4: service_config a mute_rule sú dva nezávislé config objekty).
	_ ConfigRepository      = (*PgxConfigRepository)(nil)
	_ MuteRuleRepository    = (*PgxMuteRuleRepository)(nil)
	_ AuditRepository       = (*PgxAuditRepository)(nil)
	_ IdempotencyRepository = (*PgxIdempotencyRepository)(nil)
	_ DeadLetterRepository  = (*PgxDeadLetterRepository)(nil)
	_ OrbitEnvRepository    = (*PgxOrbitEnvRepository)(nil)
	// requirement read prístupy (D12): StatsReader je samostatné rozhranie
	// (predchodca FlowFingerprintStatsRepository) — agregáciu číta len api.
	// ReviewQueue — review_queue (000036, review finding S-R2/S-R3): review
	// stopa sporných PROVEN a cenných nálezov UNPROVEN; samostatné rozhranie,
	// NIE súčasť ReportRepository (D1: report je verdikt behu, review_queue je
	// rozhodnutie človeka nad ním — väzba investigation_id).
	_ ReviewQueueRepository = (*PgxReviewQueueRepository)(nil)
	// Arbitration — arbitration (000037, review finding S-M2 item 4): DB
	// stopa behu slepej arbitráže; samostatné rozhranie, NIE súčasť
	// ReportRepository (D1: report je verdikt jednej investigácie, arbitration
	// je meranie kvality nad celým korpusom — väzba corpus_digest).
	_ ArbitrationRepository = (*PgxArbitrationRepository)(nil)
	_ StatsReader           = (*PgxStatsReader)(nil)
	// Usage — investigation token_cost agregáty (00000…/requirement
	// F-601 scope item 9, E-04): GET /api/v1/admin/usage. Samostatné rozhranie,
	// NIE súčasť StatsReader (D12 precedens: read-model agregáty sú vlastné
	// rozhrania; usage je iná tabuľková os — investigation token_cost, nie
	// report verdicty).
	_ UsageReader = (*PgxUsageReader)(nil)
)

// Repos — montáž všetkých repository (§4.5: store vrstva = repository
// pattern nad E-01..E-17 + E-03b). V štádiu wiringu (cmd/gnothective) sa
// predáva core vrstve ako celok; core si drží len konkrétne rozhrania.
type Repos struct {
	Events         EventRepository
	Problems       ProblemRepository
	Clusters       ClusterRepository
	Investigations InvestigationRepository
	InvEvents      InvestigationEventRepository
	Evidence       EvidenceRepository
	// EvidenceStatus — P3 stavy dôkazu (complete/full_loaded_at) + downsizing
	// plných payloadov pri close (000044, review finding). Tá istá
	// implementácia ako Evidence, samostatný kontrakt (prečo: viď assertion hore).
	EvidenceStatus EvidenceStatusRepository
	// EvidenceExcerpt — item-bound excerpt dôkazu pre GUI popover (issue
	// #296/UI-11). Tá istá implementácia ako Evidence, samostatný kontrakt
	// (dôvod: viď assertion hore).
	EvidenceExcerpt EvidenceExcerptRepository
	// Retention — DS-02 retention cleanup (CronJob gnot-retention): zoznam
	// closed-with-old-evidence + per-investigation batched delete. Viaže sa na
	// ten istý DB ako Evidence (DS-02 ordering garantuje cmd, nie store).
	Retention     RetentionRepository
	Hypotheses    HypothesisRepository
	Reports       ReportRepository
	Feedback      FeedbackRepository
	KnownPatterns KnownPatternRepository
	// CorrectionMemory — korekčná pamäť z "incorrect" feedbacku (000029, requirement #37).
	CorrectionMemory CorrectionMemoryRepository
	// InvestigationMemory — modelom riadená pamäť behu (000044, review finding)
	// append-only fakty s evidence_ids, čítané per-turn do kontextu. NIE
	// CorrectionMemory (iný koncept, iný životný cyklus).
	InvestigationMemory InvestigationMemoryRepository
	Acks                AcknowledgementRepository
	IngestSources       IngestSourceRepository
	Notifications       NotificationRepository
	// TierState — perzistovaný stav tier enginu requirement (000022, decision record
	// D2): cooldown/digest stav; NIE outbox (requirement).
	TierState TierStateRepository
	// Outbox — fronta doručenia requirement (000023): riadky čakajúce na
	// doručenie + retry plán. NIE história odoslaní (to je Notifications/E-13).
	Outbox      OutboxRepository
	Audit       AuditRepository
	Idempotency IdempotencyRepository
	DeadLetters DeadLetterRepository
	// OrbitEnv — orbit_env_snapshot (000020, F-104/requirement): snapshot prostredia
	// nie E-entita — pridaný requirement.
	OrbitEnv OrbitEnvRepository
	// MuteRules — mute_rule (000024, requirement): config-layer pravidlá
	// utíšenia (api/v1/config/mute-rules). Samostatný repo, nie
	// NotificationRepository (D1: E-12 schéma zamrznutá, mute je separátny objekt).
	// Config — service_config (000026, requirement): perzistencia
	// konfiguračných sekcií (GET/PUT upsert), research-born config objekt.
	Config    ConfigRepository
	MuteRules MuteRuleRepository
	// ReviewQueue — fronta revízie sporných verdiktov (000036, review finding)
	// sporné PROVEN (S-R3) + cenné nálezy UNPROVEN (S-R2), audit rozhodnutí.
	ReviewQueue ReviewQueueRepository
	// Arbitration — DB stopa behu slepej arbitráže (000037, review finding)
	// aggregate {m1a,m1b,m8,false_proven_ids[],missed_proven_ids[]} + provenance
	// (kedy/kým/akým modelom), aby ďalší cyklus porovnal beh proti behu.
	Arbitration ArbitrationRepository
	// Stats — agregáty E-07/E-04 pre GET /api/v1/stats (requirement D12, repo_stats.go)
	// read-only čítací model, inštalluje sa na tom istom DB.
	Stats StatsReader
	// Usage — token_cost agregáty pre GET /api/v1/admin/usage (requirement
	// E-04, repo_usage.go): read-only čítací model na tom istom DB.
	Usage UsageReader
}

// ReposOption — voliteľné nastavenia montáže repository (D2).
type ReposOption func(*reposOptions)

// reposOptions — akumulátor voliteľných nastavení NewRepos.
type reposOptions struct {
	// dayZone — IANA zóna kalendárneho dňa pre okno "dnes"; prázdne = UTC.
	dayZone string
}

// WithDayZone — nastaví IANA zónu hranice dňa pre okno "dnes"
// D2). Hodnota chodí z GNOT_TIMEZONE; store ju normalizuje, neplatné meno
// padá na UTC namiesto tichej chyby dotazu.
func WithDayZone(name string) ReposOption {
	return func(o *reposOptions) { o.dayZone = name }
}

// NewRepos — postavia všetky repository na jednom DB (pool alebo tx).
func NewRepos(db DB, opts ...ReposOption) Repos {
	var o reposOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return Repos{
		Events:              NewPgxEventRepository(db),
		Problems:            newPgxProblemRepository(db, o.dayZone),
		Clusters:            NewPgxClusterRepository(db),
		Investigations:      NewPgxInvestigationRepository(db),
		InvEvents:           NewPgxInvestigationEventRepository(db),
		Evidence:            NewPgxEvidenceRepository(db),
		EvidenceStatus:      NewPgxEvidenceRepository(db),
		EvidenceExcerpt:     NewPgxEvidenceRepository(db),
		Retention:           NewPgxRetentionRepository(db),
		Hypotheses:          NewPgxHypothesisRepository(db),
		Reports:             NewPgxReportRepository(db),
		Feedback:            NewPgxFeedbackRepository(db),
		KnownPatterns:       NewPgxKnownPatternRepository(db),
		CorrectionMemory:    NewPgxCorrectionMemoryRepository(db),
		InvestigationMemory: NewPgxInvestigationMemoryRepository(db),
		Acks:                NewPgxAcknowledgementRepository(db),
		IngestSources:       NewPgxIngestSourceRepository(db),
		Notifications:       NewPgxNotificationRepository(db),
		TierState:           NewPgxTierStateRepository(db),
		Outbox:              NewPgxOutboxRepository(db),
		Audit:               NewPgxAuditRepository(db),
		Idempotency:         NewPgxIdempotencyRepository(db),
		DeadLetters:         NewPgxDeadLetterRepository(db),
		OrbitEnv:            NewPgxOrbitEnvRepository(db),
		MuteRules:           NewPgxMuteRuleRepository(db),
		Config:              NewPgxConfigRepository(db),
		ReviewQueue:         NewPgxReviewQueueRepository(db),
		Arbitration:         NewPgxArbitrationRepository(db),
		Stats:               NewPgxStatsReader(db),
		Usage:               NewPgxUsageReader(db),
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L4b: spätná úprava unrelated comment churn `inštalluje`; MuteRule registrácia + compile-time assertion ponechané)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
