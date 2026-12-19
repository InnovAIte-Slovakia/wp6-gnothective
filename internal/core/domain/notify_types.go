package domain

// NotificationContext — agregovaný problém v podobe, ktorú vidí rules engine
// (F-501, §2.6 riadok 349). Je to ČISTÝ údaj bez väzby na
// store/DB: drží sa v core/domain, aby notify aj cmd wiring videli ten istý
// typ bez cyklickej závislosti (domain nesmie importovať core balíky; notify
// naopak domain importovať smie).
//
// Jednotka notifikácie = problem_cluster (E1, §2.6), preto kontext
// nesie agregáty CELEJ kopy (max severity, zjednotené služby/flowy), nie
// jednotlivé member instances — tie sú metadáta vlákna (Zhrnutie členov).
type NotificationContext struct {
	// ClusterID — E-03 problem_cluster.ID (notifikačná jednotka E1). Prázdne
	// len v testoch/ručných volaniach bez kopy.
	ClusterID string
	// MemberFingerprints — fingerprinty členov kopy (16-hex sha256,
	// store/models.go:40, triage/fingerprint.go:166), zdedené z rovnakej root
	// cause. Metadáta vlákna: v hlavičke X-Gnothective-Members
	// ako "fp-...", NIE content správy (frozen-spec: žiadne raw dáta v hlavičke).
	MemberFingerprints []string
	// Services — zjednotené mená služieb z anchorov členov kopy (`svc`
	// anchor, rovnaká sémantika ako funnel.go `ExtractAnchors`). Slúžia
	// authority matrix na mapovanie služba → vlastník (AK-501-2).
	Services []string
	// Flows — zjednotené flowy členov kopy (match dimenzia `flow`, F-501).
	Flows []string
	// MaxSeverity — najvyššia severity trieda spomedzi členov kopy
	// (critical|high|medium|low, domain/types.go:155). Match dimenzia
	// `severity` sa porovnáva voči tomuto maximu.
	MaxSeverity Severity
	// FlowSeverities — severity per flow (max za flow) — pre dimenziu
	// `severity` nevyhnutná len keď pravidlo matchuje konkrétny flow; vo v1
	// matcher porovnáva severity voči MaxSeverity (dokumentované v).
	FlowSeverities map[string]Severity
	// RootCauseStatus — PROVEN|ELIMINATED_ALL|UNRESOLVED (agentloop
	// protocol.go:310). Prázdne = bez verdiktu (match `root_cause_status`
	// potom nematchuje).
	RootCauseStatus string
	// QuorumDegraded — FinalReport.Degraded; match dimenzia `quorum_status`
	// je `degraded` ak true, inak `full` (E8, §2.6).
	QuorumDegraded bool
	// RecurrenceCount — najvyšší E-02 RecurrenceCount spomedzi členov kopy;
	// match dimenzia `problem_recurrence` je prah (RecurrenceCount >= N),
	// NIE 12 h okno (to je investigate gate F-208, antiredundancy.go:33).
	RecurrenceCount int
	// MemberCategories — kategórie členov kopy (triage.Category; dns|conn|
	// auth|certs|http5xx|k8s|net|generic). Authority matrix ich používa na
	// rozlíšenie AI vs infra vs aplikácia.
	MemberCategories []string
	// Target — v1 fallback príjemcov NIE JE cez toto pole: dispatcher berie
	// cieľ z `rule.Target` (notification_rule.target), nie z kontextu (viď
	// notify.FinalRecipients). Toto pole je v v1 len pre testy a doprednú
	// kompatibilitu; v produkcii sa neplní.
	Target string
	// UnprovenSurvivors — survivors reportu pri UNPROVEN verdikte
	// C11 „cenný nález"): zoznam preživších hypotéz s ich citáciami, ktorý
	// notifikácia nesie príjemcovi a ktorý je zároveň payload seam pre #208
	// review queue (queue samotná = #208, tu sa NEBUDUJE). Plní cmd adaptér
	// pri načítaní reportu; prázdne pre každý iný stav (PROVEN/UNRESOLVED/
	// ELIMINATED_ALL nemajú viac survivorov). Payload-only pole — rules engine
	// ho nečíta (routing atribút pre #208 je dimenzia `root_cause_status`).
	UnprovenSurvivors []Survivor
}

// QuorumStatus — kanonické hodnoty match dimenzie `quorum_status` (E8).
const (
	QuorumFull     = "full"
	QuorumDegraded = "degraded"
)

// RootCauseStatus — zrkadlí agentloop.Status* hodnoty (protocol.go:310) ako
// stabilné konštanty domény, aby notify nemusel importovať agentloop.
const (
	RootCauseProven        = "PROVEN"
	RootCauseEliminatedAll = "ELIMINATED_ALL"
	RootCauseUnresolved    = "UNRESOLVED"
	// RootCauseUnproven — Q8 (C10): ≥2 survivors s podloženými
	// citáciami. Ani úspech, ani zlyhanie — „cenný nález", ktorý gnothective
	// nevie rozhodnúť (hlbší prieskum = #208). Zrkadlí agentloop.StatusUnproven
	// (notify nesmie importovať agentloop — vrstvenie §4.5).
	RootCauseUnproven = "UNPROVEN"
	// RootCausePotentialCandidate — review finding: jediný SUPPORT držiteľ
	// s nevyvráteným rivalom. Zrkadlí agentloop.StatusPotentialCandidate
	// (notify nesmie importovať agentloop — vrstvenie §4.5); doprava
	// tier2 s vlastnou sémantickou triedou (rozpoznaný kandidát, nie success).
	RootCausePotentialCandidate = "POTENTIAL_CANDIDATE"
)

// Survivor — preživšia hypotéza v notifikačnom payloade (C11
// „cenný nález"). NESIE LEN ŠTRUKTÚROVANÉ hodnoty: ID hypotézy + gate-verified
// evidence ID (citácie ako referencie), NIE text hypotézy — ten je modelový
// voľný text a do notifikácie nesmie (AK-502-6: žiadny raw LLM text; obsah sa
// skladá z ohraničených polí). Plní cmd adaptér z report.json pri UNPROVEN
// (survivor slovník = agentloop.IsSurvivingHypothesisStatus, žiadna druhá
// definícia); notify ho len zobrazí.
type Survivor struct {
	// ID — hypothesis.id z report.json (E-06 kľúč pre dohľadanie v GUI).
	ID string
	// EvidenceIDs — evidence_ids survivora (jeho citácie; gate-verified pool).
	EvidenceIDs []string
}

// QuorumStatus — vráti match hodnotu `quorum_status` (full|degraded).
func (c NotificationContext) QuorumStatus() string {
	if c.QuorumDegraded {
		return QuorumDegraded
	}
	return QuorumFull
}

// NotificationRuleView — projekcia E-12 naháč (notification_rule) do tvaru,
// ktorý vidí core/notify bez importu store (vrstvenie §4.5). Jsonb
// `match` ostáva []byte — parsuje ho až rules engine (fail-loud na neznámy
// kľúč je jeho zodpovednosť, nie store).
type NotificationRuleView struct {
	ID          string
	Match       []byte
	Channel     string
	Target      string
	Template    string
	MuteWindow  int
	MinInterval int
}

// InvestigationFeedbackView — projekcia E-08 investigation_feedback do tvaru,
// ktorý vidí core/notify bez importu store (vrstvenie §4.5; requirement
// decision record D4). Polia zrkadlia store.InvestigationFeedback
// (models.go:121-130), ale s UUID ako stringom — core neimportuje pgtype.
// Je to READ-ONLY view: requirement feedback nikdy nezapisuje (writer E-08 nie je
// v rozsahu; seam FeedbackReader je čítací).
//
// Rating nesie hodnoty `confirmed|incorrect|partial` (E-08 rating enum,
// migration 000009). Pre false-positive klasifikáciu je rozhodujúci
// `incorrect` (F-502:196).
type InvestigationFeedbackView struct {
	// ID — E-08 PK (UUID ako text, kanonická UUIDv7 reprezentácia).
	ID string
	// InvestigationID — E-08 FK na investigated beh.
	InvestigationID string
	// Rating — confirmed|incorrect|partial (E-08 rating enum).
	Rating string
	// CorrectedRootCause — operátorom korigovaný root cause; NEPRÁZDNE
	// znamená korekciu existuje, takže ELIMINATED_ALL NIE JE kandidát FP
	// (ADR D4: kandidát FP = ELIMINATED_ALL ∧ žiadny riadok s neprázdnym
	// corrected_root_cause).
	CorrectedRootCause string
	// Note — voľná poznámka operátora (len diagnostika, nikdy do mailu).
	Note string
	// CreatedBy — identita autora feedbacku.
	CreatedBy string
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
