package qualityreplay

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// Metrický kontrakt (review finding S-M1). Každá metrika nesie name, value
// (null = nepočítané/N-A), numerator/denominator (surové počty — nikdy len
// zaokrúhlený pomer) a status:
//
//	ok                   — hodnota je mechanicky spočítaná nad korpusom
//	awaiting_arbitration — potrebuje ground truth z S-M2 (blind arbitráž, AK-3)
//	awaiting_data        — potrebuje dáta, ktoré korpus v1 neobsahuje (#204 shape)
//
// Precision-first: N/A je explicitný stav, nie nula. Nula by tvrdila "merané a
// nulové", čo pri chýbajúcej ground truth klame.
const (
	StatusOK                  = "ok"
	StatusAwaitingArbitration = "awaiting_arbitration"
	StatusAwaitingData        = "awaiting_data"
)

// Kanonické verdicty reportu (E-07: PROVEN|UNPROVEN|ELIMINATED_ALL|
// UNRESOLVED) a statusy hypotéz (E-06). Konštanty držia jediný zdroj pravdy pri
// nových metrikách a bránia opakovaniu literálov (S1192).
const (
	verdictProven   = "PROVEN"
	verdictUnproven = "UNPROVEN"
	// verdictPotentialCandidate — review finding: rozpoznaný kandidát
	// (jediný SUPPORT držiteľ + nevyvrátený rival). Mimo justified_unresolved
	// menovateľa (rovnaká kultúra ako UNPROVEN — cenný nález, nie zlyhanie).
	verdictPotentialCandidate = "POTENTIAL_CANDIDATE"
	verdictEliminatedAll      = "ELIMINATED_ALL"
	verdictUnresolved         = "UNRESOLVED"

	hypothesisActive     = "ACTIVE"
	hypothesisEliminated = "ELIMINATED"
)

// citationFailureKinds — 5-kind SUPERSET verifier objections (INV-03,
// +). POZOR: (F-702) uvádza len 4 kindy (bez
// statement_fact_not_in_evidence) — superset vyhráva, 5. kind je súčasťou
// INV-03 a M10 ho musí reportovať, inak by distribúcia ticho gubila dáta.
var citationFailureKinds = []string{
	citationKindMissingQuote,
	citationKindQuoteDoesNotSupport,
	citationKindNumberNotInQuote,
	citationKindUnknownEvidence,
	citationKindStatementFactNotInEvidence,
}

const (
	citationKindMissingQuote               = "missing_quote"
	citationKindQuoteDoesNotSupport        = "quote_does_not_support"
	citationKindNumberNotInQuote           = "number_not_in_quote"
	citationKindUnknownEvidence            = "unknown_evidence"
	citationKindStatementFactNotInEvidence = "statement_fact_not_in_evidence"
)

// verdictOrder — kanonické verdicty E-07; seed pre stabilnú distribúciu M9
// (nulové počty sa reportujú explicitne, výstup sa zoraďuje abecedne).
var verdictOrder = []string{verdictEliminatedAll, verdictProven, verdictPotentialCandidate, verdictUnproven, verdictUnresolved}

// CountEntry — položka distribúcie (name→count) v zoradenom výstupe.
type CountEntry struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// EliminationViolation — ELIMINATED hypotéza bez overeného eliminated_by
// (porušenie INV-02, M8). Poradie v metrics.json je zoradené podľa
// (investigation_id, hypothesis_id), aby bol výstup bajtovo stabilný.
type EliminationViolation struct {
	InvestigationID string `json:"investigation_id"`
	HypothesisID    string `json:"hypothesis_id"`
}

// Metric — jedna metrika. Detailové polia (violations, root_cause_status_counts,
// kind_counts) sú aditívne a omitempty: nesie ich len metrika, ktorá ich
// naozaj meria. Sú to slices zoradené pri vzniku — žiadna iterácia mapy do
// výstupu, takže metrics.json zostáva bajtovo stabilný.
type Metric struct {
	Name        string   `json:"name"`
	Value       *float64 `json:"value"`
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	Status      string   `json:"status"`
	Note        string   `json:"note"`

	Violations            []EliminationViolation `json:"violations,omitempty"`
	RootCauseStatusCounts []CountEntry           `json:"root_cause_status_counts,omitempty"`
	KindCounts            []CountEntry           `json:"kind_counts,omitempty"`
}

// Metrics — fixný set M1a–M10 (struct, nie mapa: poriadok kľúčov v JSON je
// súčasťou deterministického výstupu).
type Metrics struct {
	M1a Metric `json:"m1a"`
	M1b Metric `json:"m1b"`
	M2  Metric `json:"m2"`
	M3  Metric `json:"m3"`
	M4  Metric `json:"m4"`
	M5  Metric `json:"m5"`
	M6  Metric `json:"m6"`
	M7  Metric `json:"m7"`
	M8  Metric `json:"m8"`
	M9  Metric `json:"m9"`
	M10 Metric `json:"m10"`
}

// MetricsFile — výstup `replay-quality --out` (metrics.json). Žiadny čas behu:
// výstup je pre rovnaký korpus a rovnaký kód bajtovo stabilný.
type MetricsFile struct {
	SchemaVersion int    `json:"schema_version"`
	CorpusDigest  string `json:"corpus_digest"`
	FreezeTS      string `json:"freeze_ts"`
	// SemanticsVersion — voliteľná deklarácia semantiky korpusu prenesená z
	// manifestu (review finding, AK-3): baseline tak nesie, pod akou
	// interpretáciou verdiktov vznikla (pre-#204 bez poľa, po #204
	// `absence-not-proof/v1`). omitempty = korpusy bez deklarácie (v2/v3)
	// generujú bajtovo rovnaký výstup ako predtým (zero-drift zachovaný), preto
	// MetricsSchemaVersion ostáva 1 (aditívne pole s toleranciou neprítomnosti,
	// dokumentované v zero-drift-protokol §2 ako „aspoň zdokumentované v commit
	// message obnovy artefaktu").
	SemanticsVersion string  `json:"semantics_version,omitempty"`
	Metrics          Metrics `json:"metrics"`
}

// MetricsSchemaVersion — verzia formátu metrics.json.
const MetricsSchemaVersion = 1

// Ordered — metriky v kanonickom poradí m1a..m10 (tabuľky, delta).
func (m Metrics) Ordered() []Metric {
	return []Metric{m.M1a, m.M1b, m.M2, m.M3, m.M4, m.M5, m.M6, m.M7, m.M8, m.M9, m.M10}
}

// ComputeMetrics — spočíta M1a–M10 nad korpusom a jeho replayom. Čistá funkcia
// (žiadny čas, žiadna náhoda, žiadna iterácia máp ovplyvňujúca výstup).
func ComputeMetrics(c *Corpus, replay *ReplayResult) Metrics {
	return Metrics{
		M1a: metricM1a(replay),
		M1b: metricM1b(c, replay),
		M2:  metricM2(c),
		M3:  metricM3(c),
		M4:  metricM4(c),
		M5:  metricM5(c),
		M6:  metricM6(c),
		M7:  metricM7(c, replay),
		M8:  metricM8(c),
		M9:  metricM9(c),
		M10: metricM10(c),
	}
}

// Attributes metrics to the frozen corpus + the gate code that replayed it.
func (c *Corpus) MetricsFile(replay *ReplayResult) MetricsFile {
	return MetricsFile{
		SchemaVersion: MetricsSchemaVersion,
		CorpusDigest:  c.Digest(),
		FreezeTS:      c.Manifest.FreezeTS,
		// SemanticsVersion sa NEPOČÍTA — prenáša sa z manifestu (provenance),
		// aby baseline nesie semantiku, pod ktorou vznikla (review finding).
		SemanticsVersion: c.Manifest.SemanticsVersion,
		Metrics:          ComputeMetrics(c, replay),
	}
}

// metricM1a — citation_integrity: podiel claimov, ktorých citát existuje
// verbatim a naozaj tvrdí to, čo claim tvrdí (citačné kritériá #204 A), meraný
// nad populáciou PRED citation gate.
//
// PREČO pre-gate (note 7345 finding 1): ApplyDowngrade odstráni
// zlyhané claimy z claims[] ešte pred perzistenciou reportu, takže replay
// post-gate populácie je tautológia (nameral 1.0000 na oboch korpusoch bez
// ohľadu na reálnu kvalitu citácií). Menovateľ preto zahŕňa AJ odmietnuté
// claimy (rejected_claims[] / pre-#209 E-06 riadky REJECTED_CLAIM) a každý z
// nich sa prežehná tou istou gate geometriou (viď replayPreGate).
//
// Kritérium PASS = negácia všetkých gate dôvodov (#204 A): missing_quote/
// no_usable_evidence (no_usable_evidence, excerpt_mismatch),
// quote_does_not_support (excerpt_mismatch), number_not_in_quote
// (number_mismatch), unknown_evidence (evidence_not_found),
// statement_fact_not_in_evidence (entity_mismatch). Gate error = FAIL pre
// všetky claimy reportu (konzervatívne, nikdy falošný PASS) — AŽ NA typ
// "report_missing" (review finding AK-4): report bez reportu nemá žiadne
// pre-gate claimy, takže do M1a populácie neprispieva ničím a NIE je zlyhanie.
func metricM1a(replay *ReplayResult) Metric {
	m := Metric{
		Name:        "citation_integrity",
		Numerator:   replay.PreGateClaimsPass,
		Denominator: replay.PreGateClaimsTotal,
		Status:      StatusOK,
		Note:        "pre-gate claim population (claims[] + rejected_claims[]/REJECTED_CLAIM rows); claims without citation failure (evidence_not_found|no_usable_evidence|excerpt_mismatch|entity_mismatch|number_mismatch = failure)",
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	if replay.GateErrorCount > 0 {
		m.Note += replay.gateErrorNoteSuffix()
	}
	return m
}

// gateErrorNoteSuffix — suffix M1a noty pre gate chyby (review finding AK-4)
// per-typ rozpad, kde "report_missing" (0 pre-gate claimov) je vyslovene mimo
// M1a populácie a neráta sa ako zlyhanie, kým každý iný typ áno. Výstup je
// identický s pôvodným vnoreným vetvením — kód je len zploštený (advisory
// nestif), nie zmenený.
func (r *ReplayResult) gateErrorNoteSuffix() string {
	reportMissing, countedAsFailures := r.gateErrorBreakdown()
	if reportMissing == 0 {
		return fmt.Sprintf("; gate_errors=%d counted as failures", r.GateErrorCount)
	}
	suffix := fmt.Sprintf("; gate_errors=%d (%d report_missing: 0 pre-gate claims, outside M1a population, not counted as failures", r.GateErrorCount, reportMissing)
	if countedAsFailures > 0 {
		return suffix + fmt.Sprintf("; %d counted as failures)", countedAsFailures)
	}
	return suffix + ")"
}

// gateErrorBreakdown — rozpad gate chýb replayu podľa typu (review finding
// AK-4). "report_missing" (replay.go, investigácia bez reportu) má nulovú
// pre-gate populáciu → do M1a menovateľa nič nepridá, preto ho nemožno nazvať
// zlyhaním. Každá iná chyba (store chyba hlavného gate, "pre_gate: " prefix)
// nastaví všetky pre-gate claimy na FAIL → reálne sa počíta ako zlyhanie.
// Nerozpoznaný zvyšok GateErrorCount (syntetický vstup / budúci typ) sa
// počíta ako zlyhanie — konzervatívny smer, nikdy netvrdiť "mimo M1a" bez
// dôkazu. Počítanie je deterministické (žiadne poradie v outpute).
func (r *ReplayResult) gateErrorBreakdown() (reportMissing, countedAsFailures int) {
	for _, ir := range r.Investigations {
		if ir.GateError == "" {
			continue
		}
		if ir.GateError == "report_missing" {
			reportMissing++
			continue
		}
		countedAsFailures++
	}
	if rest := r.GateErrorCount - reportMissing - countedAsFailures; rest > 0 {
		countedAsFailures += rest
	}
	if reportMissing > r.GateErrorCount {
		reportMissing = r.GateErrorCount
	}
	return reportMissing, countedAsFailures
}

// metricM1b — proven_validity: z reportov s root_cause_status PROVEN tie, ktoré
// majú práve 1 survivora (ACTIVE alebo PROVEN — review finding), každú
// ELIMINATED s ≥1 evidence_id a všetky claimy prejdú gate replayom. Arbitrážna
// časť (true-PROVEN) príde v S-M2 — hodnota je mechanická, nie arbitržná.
func metricM1b(c *Corpus, replay *ReplayResult) Metric {
	m := Metric{
		Name:   "proven_validity",
		Status: StatusOK,
		Note:   "arbitration_pending: S-M2 blind arbitration refines citation-verified part",
	}
	for _, inv := range c.Investigations {
		if inv.Report == nil || inv.Report.RootCauseStatus != verdictProven {
			continue
		}
		m.Denominator++
		survivors, eliminationsBacked, eliminated := survivorStats(inv)
		ir, _ := replay.InvestigationReplay(inv.InvestigationID)
		if survivors == 1 && eliminationsBacked == eliminated && ir.ClaimsFailed == 0 && ir.GateError == "" {
			m.Numerator++
		}
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	return m
}

// investigationByID — lineárny lookup (korpus je malý a zoradený; mapa by do
// metrickej štruktúry vniesla nedeterministické poradie).
func (c *Corpus) investigationByID(id string) (Investigation, bool) {
	for _, inv := range c.Investigations {
		if inv.InvestigationID == id {
			return inv, true
		}
	}
	return Investigation{}, false
}

// arbitrationMatrix — klasifikácia arbitration entries (S-M2 ground truth)
// voči corpus verdiktom:
//   - true_proven   = label true  ∧ corpus PROVEN      (správne označený PROVEN)
//   - missed_proven = label true  ∧ corpus NOT PROVEN  (M2 false-negative, M6 count)
//   - false_proven  = label false ∧ corpus PROVEN      (diagnostika)
//   - nonProvenCovered = entries, ktorých corpus verdict NIE JE PROVEN
//
// nonProvenCovered == 0 znamená, že korpus je pokrytý len PROVEN prípadmi —
// z takých entries sa recall ani missed_proven počet nedá dokázať (chýba
// menovateľová trieda), preto M2/M6 ostávajú awaiting_arbitration.
type arbitrationMatrix struct {
	known            int
	unknown          int
	nonProvenCovered int
	trueProven       int
	missedProven     int
	falseProven      int
}

func buildArbitrationMatrix(c *Corpus) arbitrationMatrix {
	var m arbitrationMatrix
	for _, e := range c.Arbitration.Entries {
		inv, ok := c.investigationByID(e.InvestigationID)
		if !ok {
			m.unknown++
			continue
		}
		m.known++
		proven := inv.Report != nil && inv.Report.RootCauseStatus == verdictProven
		if !proven {
			m.nonProvenCovered++
		}
		// review finding: komisné rozhodnutie (contested_resolution) je
		// efektívna ground truth; bez záznamu sa používa surová odpoveď
		// slepého arbitra (back-compat).
		trueProven := c.Arbitration.resolveTrueProven(e)
		switch {
		case trueProven && proven:
			m.trueProven++
		case trueProven:
			m.missedProven++
		case proven:
			m.falseProven++
		}
	}
	return m
}

// metricM2 — recall_provable z blind arbitráže (S-M2): podiel true-PROVEN
// labelov, ktoré korpus naozaj uzavrel ako PROVEN. Bez entries pokrývajúcich
// non-PROVEN investigácie je hodnota nedokázateľná → awaiting_arbitration,
// nikdy vyfabrikované číslo.
func metricM2(c *Corpus) Metric {
	m := Metric{Name: "recall_provable", Status: StatusOK}
	am := buildArbitrationMatrix(c)
	if am.nonProvenCovered == 0 {
		m.Status = StatusAwaitingArbitration
		m.Note = fmt.Sprintf("requires arbitration entries covering non-PROVEN investigations (S-M2); entries=%d cannot prove recall", am.known)
		return m
	}
	m.Numerator = am.trueProven
	m.Denominator = am.trueProven + am.missedProven
	if m.Denominator == 0 {
		m.Status = StatusAwaitingArbitration
		m.Note = "arbitration covers non-PROVEN investigations but carries no true-PROVEN label; M2 denominator empty"
		return m
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	m.Note = fmt.Sprintf("true-PROVEN labels confirmed by corpus / all true-PROVEN labels; missed_proven=%d, non-PROVEN entries=%d", am.missedProven, am.nonProvenCovered)
	return m
}

// metricM3 — completion: investigácie s reportom / všetky investigácie
// (menovateľ z manifestu — zahŕňa investigácie bez reportu).
func metricM3(c *Corpus) Metric {
	den := c.Manifest.Metrics.M3Denominator
	if den == 0 {
		den = c.Manifest.Counts.InvestigationsTotal
	}
	m := Metric{
		Name:        "completion",
		Numerator:   c.Manifest.Counts.WithReport,
		Denominator: den,
		Status:      StatusOK,
		Note:        "reports / all investigations (manifest counts; corpus files carry only investigations with report)",
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	return m
}

// metricM4 — justified_unresolved: UNRESOLVED reporty, ktorých dôvod sa dá
// zaradiť do taxonómie. Pravidlá sú ORDERED (prvé zhoda vyhráva), aby bol
// výstup deterministický:
//  1. data_limited      — report.data_limited stĺpec alebo report.json data_limited
//  2. multi_hypothesis  — >1 survivor (ACTIVE alebo PROVEN; viac konkurenčných hypotéz)
//  3. budget            — budget_calls_max > 0 && budget_calls_used >= budget_calls_max
//     (vyčerpaný call rozpočet; WallClock/token stropy sa v reporte nedajú
//     spoľahlivo rekonštruovať, preto sa nekódujú)
//  4. no_evidence       — investigácia nemá ani jeden evidence riadok
//  5. dispute_expired   — REZERVOVANÉ (očakávané 0; proces dispute expiry je #208)
//
// Nezaradené (unclassified) sa NEPOČÍTAJÚ do numeratora — nie sú "justified".
// review finding: POTENTIAL_CANDIDATE je mimo menovateľa (filter je
// rovnosť na UNRESOLVED) — rozpoznaný kandidát nie je nedoriešený verdikt,
// rovnako ako UNPROVEN.
func metricM4(c *Corpus) Metric {
	m := Metric{
		Name:   "justified_unresolved",
		Status: StatusOK,
		Note:   "ordered rules: data_limited > multi_hypothesis > budget (calls used>=max) > no_evidence; dispute_expired reserved (#208)",
	}
	for _, inv := range c.Investigations {
		if inv.Report == nil || inv.Report.RootCauseStatus != verdictUnresolved {
			continue
		}
		m.Denominator++
		if unresolvedCategory(inv) != "" {
			m.Numerator++
		}
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	return m
}

func unresolvedCategory(inv Investigation) string {
	survivors, _, _ := survivorStats(inv)
	if inv.Report.DataLimited || inv.Report.Final.DataLimited {
		return "data_limited"
	}
	if survivors > 1 {
		return "multi_hypothesis"
	}
	if mx := inv.Report.Final.BudgetCallsMax; mx > 0 && inv.Report.Final.BudgetCallsUsed >= mx {
		return "budget"
	}
	if len(inv.Evidence) == 0 {
		return "no_evidence"
	}
	return ""
}

// metricM5 — degraded_share: podiel reportov degradovaných kvôli quorumu.
// Test: quorum_degraded stĺpec == true ALEBO verifier_verdict stĺpec ==
// "degraded" (v korpuse v1 sú obe hodnoty prítomné a líšia sa o 1 záznam, preto
// union — degradácia je pravdivá, ak ju hlási ktorýkoľvek z nich).
func metricM5(c *Corpus) Metric {
	m := Metric{
		Name:   "degraded_share",
		Status: StatusOK,
		Note:   "quorum_degraded column == true OR verifier_verdict column == degraded",
	}
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			continue
		}
		m.Denominator++
		if inv.Report.QuorumDegraded || strings.EqualFold(inv.Report.VerifierVerdict, "degraded") {
			m.Numerator++
		}
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	return m
}

// metricM6 — false_veto: počet missed_proven prípadov z blind arbitráže (S-M2;
// issue tabuľka: cieľ ≤1/cycle). Rovnaké pravidlo absencie ako M2 — bez entries
// pokrývajúcich non-PROVEN investigácie sa počet nedá dokázať, preto
// awaiting_arbitration namiesto falošnej nuly.
func metricM6(c *Corpus) Metric {
	m := Metric{Name: "false_veto", Status: StatusOK}
	am := buildArbitrationMatrix(c)
	if am.nonProvenCovered == 0 {
		m.Status = StatusAwaitingArbitration
		m.Note = fmt.Sprintf("requires arbitration entries covering non-PROVEN investigations (S-M2); entries=%d cannot yield missed_proven", am.known)
		return m
	}
	m.Numerator = am.missedProven
	m.Denominator = am.known
	missed := float64(am.missedProven)
	m.Value = &missed
	m.Note = fmt.Sprintf("count of missed_proven over %d arbitrated entries (target <=1/cycle); false_proven=%d diagnostic, unknown entries=%d", am.known, am.falseProven, am.unknown)
	return m
}

// metricM7 — golden_false_flip: z arbitration.json entries (S-M2 plní) sa berú
// golden investigácie s efektívnou true_proven=true (komisné contested_resolution
// vyhráva pred surovou odpoveďou arbitra, review finding); numerator = tie
// ktoré gate replay odmieta (aspoň jeden claim FAIL alebo gate error). Prázdne
// entries = awaiting_arbitration (S-M2 populuje; cieľ 0/5).
func metricM7(c *Corpus, replay *ReplayResult) Metric {
	m := Metric{Name: "golden_false_flip", Status: StatusOK}
	for _, e := range c.Arbitration.Entries {
		if !c.Arbitration.resolveTrueProven(e) {
			continue
		}
		m.Denominator++
		ir, ok := replay.InvestigationReplay(e.InvestigationID)
		if !ok || ir.ClaimsFailed > 0 || ir.GateError != "" {
			m.Numerator++
		}
	}
	if m.Denominator == 0 {
		m.Status = StatusAwaitingArbitration
		m.Note = "golden set populated by S-M2; target 0/5"
		return m
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	m.Note = "golden true-PROVEN rejected by gate replay / golden true-PROVEN"
	return m
}

// metricM8 — elimination_integrity: podiel ELIMINATED hypotéz s ≥1 evidence_id
// (eliminácia bez dôkazu je neoveriteľné tvrdenie). Variant proven_subset
// (rovnaký výpočet len nad PROVEN reportmi) je v note — cieľ issue je 100 %
// práve v PROVEN reportoch. violations[] nesie konkrétne porušenia INV-02
// ({investigation_id, hypothesis_id}), zoradené pre bajtovú stabilitu.
func metricM8(c *Corpus) Metric {
	m := Metric{Name: "elimination_integrity", Status: StatusOK}
	var subNum, subDen int
	for _, inv := range c.Investigations {
		proven := inv.Report != nil && inv.Report.RootCauseStatus == verdictProven
		backed, eliminated, violations := eliminationStats(inv)
		m.Numerator += backed
		m.Denominator += eliminated
		m.Violations = append(m.Violations, violations...)
		if proven {
			subNum += backed
			subDen += eliminated
		}
	}
	sort.Slice(m.Violations, func(i, j int) bool {
		if m.Violations[i].InvestigationID != m.Violations[j].InvestigationID {
			return m.Violations[i].InvestigationID < m.Violations[j].InvestigationID
		}
		return m.Violations[i].HypothesisID < m.Violations[j].HypothesisID
	})
	m.Value = ratio(m.Numerator, m.Denominator)
	m.Note = fmt.Sprintf("ELIMINATED rows with >=1 evidence_id; proven_subset=%d/%d; INV-02 violations=%d (violations[] sorted)", subNum, subDen, len(m.Violations))
	return m
}

// eliminationStats — (ELIMINATED s ≥1 evidence_id, všetky ELIMINATED, porušenia
// INV-02) jednej investigácie; vyčlenené z metricM8 (kognitívna komplexita,
// S3776).
func eliminationStats(inv Investigation) (backed int, eliminated int, violations []EliminationViolation) {
	for _, h := range inv.Hypotheses {
		if h.Status != hypothesisEliminated {
			continue
		}
		eliminated++
		if len(h.EvidenceIDs) > 0 {
			backed++
			continue
		}
		violations = append(violations, EliminationViolation{
			InvestigationID: inv.InvestigationID,
			HypothesisID:    h.ID,
		})
	}
	return backed, eliminated, violations
}

// metricM9 — multi_survivor_share: podiel reportov s >1 "backed" ACTIVE
// survivorom. Backed = status ACTIVE ∧ ≥1 evidence_id (hypotéza bez dôkazu
// nie je survivor, ktorý by blokoval jednoznačný záver). Pomer ostáva
// definíciou M9; root_cause_status_counts je ADITÍVNA doplnková
// distribúcia verdiktov E-07 pre requirement AK-3 ("verdict distribúcia"), nie
// zmena hodnoty metriky.
func metricM9(c *Corpus) Metric {
	m := Metric{
		Name:   "multi_survivor_share",
		Status: StatusOK,
		Note:   "reports with >1 ACTIVE hypothesis having >=1 evidence_id; root_cause_status_counts = E-07 verdict distribution",
	}
	verdicts := make(map[string]int)
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			continue
		}
		m.Denominator++
		verdicts[inv.Report.RootCauseStatus]++
		if backedSurvivors(inv) > 1 {
			m.Numerator++
		}
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	if len(verdicts) > 0 {
		m.RootCauseStatusCounts = sortedCountEntries(verdicts, verdictOrder)
	}
	return m
}

// backedSurvivors — počet ACTIVE hypotéz s ≥1 evidence_id (M9 definícia).
func backedSurvivors(inv Investigation) int {
	backed := 0
	for _, h := range inv.Hypotheses {
		if h.Status == hypothesisActive && len(h.EvidenceIDs) > 0 {
			backed++
		}
	}
	return backed
}

// sortedCountEntries — deterministická distribúcia name→count: kanonické kľúče
// sa reportujú aj s nulou (fixný tvar), neznáme kľúče z dát sa pridajú (nič sa
// ticho nestratí), výstup je abecedne zoradený. Mapa sa nikdy neiteruje priamo
// do výstupu.
func sortedCountEntries(counts map[string]int, canonical []string) []CountEntry {
	keys := make([]string, 0, len(counts)+len(canonical))
	seen := make(map[string]struct{}, len(canonical))
	for _, k := range canonical {
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	for k := range counts {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]CountEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, CountEntry{Name: k, Count: counts[k]})
	}
	return out
}

// verifierCitationFailures — štruktúrované verifier objectiony (#204 shape).
// `kind` sa dekóduje ako 5-kind superset (viď citationFailureKinds); neznámy
// kind sa v distribúcii objaví pod vlastným menom, nikdy sa nezahodí.
type verifierCitationFailures struct {
	CitationFailures []struct {
		EvidenceID string `json:"evidence_id"`
		Kind       string `json:"kind"`
	} `json:"citation_failures"`
}

// metricM10 — verifier_citation_compliance: ŠTRUKTÚROVANÁ cesta ONLY. Ak report
// nesie citation_failures[] (post-#204), numerator = objectiony s evidence_id
// prítomným v korpuse, denominator = všetky. Legacy reporty (korpus v1) pole
// nemajú → awaiting_data; žiadne parsovanie free-textu (heuristic by vytvoril
// meranie, ktoré sa nedá reprodukovať). kind_counts je distribúcia kindov
// (zoradená; kanonických 5 aj s nulou) — denominator > 0 je podmienkou.
func metricM10(c *Corpus) Metric {
	m := Metric{Name: "verifier_citation_compliance", Status: StatusOK}
	kinds := make(map[string]int)
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			continue
		}
		var vf verifierCitationFailures
		if err := json.Unmarshal(inv.Report.JSON, &vf); err != nil {
			continue
		}
		for _, f := range vf.CitationFailures {
			m.Denominator++
			kinds[f.Kind]++
			if f.EvidenceID != "" && c.HasEvidence(f.EvidenceID) {
				m.Numerator++
			}
		}
	}
	if m.Denominator == 0 {
		m.Status = StatusAwaitingData
		m.Note = "legacy reports lack structured verifier objections; fills on post-#204 runs"
		return m
	}
	m.Value = ratio(m.Numerator, m.Denominator)
	m.KindCounts = sortedCountEntries(kinds, citationFailureKinds)
	m.Note = "structured citation_failures[] with evidence_id present in corpus / all failures; kind_counts = 5-kind superset (ana/10:199; ana/04 F-702 lists 4)"
	return m
}

// survivorStats — (number of SURVIVORS, ELIMINATED with evidence, all
// ELIMINATED) pre jednu investigáciu.
//
// Survivor = ACTIVE alebo PROVEN (review finding): od review finding #209 nesú uzavreté
// hypotézy status PROVEN, takže počítanie výhradne ACTIVE robilo M1b
// štrukturálnou nulou (active == 0 na korpuse v3). Definícia survivora sa
// NEduplikuje — používa sa agentloop.IsSurvivingHypothesisStatus (jediný zdroj
// survivor slovníka, pattern; design intent tam explicitne menuje
// quality-replay ako konzumenta). POZOR: helper zahŕňa aj SURVIVED, teda je
// širší než doslovné ACTIVE∨PROVEN — v korpusoch v1/v2/v3/mini je 0 SURVIVED
// riadkov (merané), takže správanie je identické; nové dáta so SURVIVED by sa
// počítali ako survivori zámerne (rovnaký slovník ako Q7 aritmetika).
func survivorStats(inv Investigation) (survivors int, eliminationsBacked int, eliminated int) {
	for _, h := range inv.Hypotheses {
		if h.Status == hypothesisEliminated {
			eliminated++
			if len(h.EvidenceIDs) > 0 {
				eliminationsBacked++
			}
			continue
		}
		if agentloop.IsSurvivingHypothesisStatus(h.Status) {
			survivors++
		}
	}
	return survivors, eliminationsBacked, eliminated
}

// ratio — pomer ako *float64; prázdny menovateľ = nil (N/A, nikdy 0).
func ratio(num, den int) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) / float64(den)
	return &v
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P3: buildArbitrationMatrix + metricM7 čítajú efektívnu ground truth cez Arbitration.resolveTrueProven — contested_resolution komisie vyhráva pred surovou odpoveďou slepého arbitra; bez záznamu pôvodné správanie)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
