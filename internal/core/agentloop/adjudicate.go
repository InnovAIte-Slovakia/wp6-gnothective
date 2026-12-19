package agentloop

// review finding — ADJUDIKÁTOR nad rolami (roles-as-data, D5: agentloop
// nesmie importovať citation/store). Adjudicate je jediná autorita nad
// statusom root_cause odvodeným z hypotéz; survivor aritmetika (tally +
// resolveSurvivorStatus) ostáva ako legacy "no-support" rodina a diagnostika.
//
// Tabuľka pravidiel (poradie je záväzné):
//
//	R0  lifecycle override (applyNonLifecycleOverride) — vykonaný PRED
//	    adjudikáciou v DeriveSurvivorVerdict; sem vstupuje už len verdikt.
//	R2  všetky hypotézy vyvrátené (COUNTER/ABSENCE_STRONG alebo eliminované)
//	    → ELIMINATED_ALL + ReasonEliminatedAllBacked.
//	R1  nikde ani jeden SUPPORT držiteľ → LEGACY rodina
//	    (resolveSurvivorStatus vetvy 1/2/4/5/6) VERBATIM — žiadna nová
//	    sémantika pre reporty bez roly SUPPORT.
//	R3  práve 1 SUPPORT držiteľ ∧ všetci rivali vyvrátení ∧ 0 UNVERIFIED
//	    (u držiteľa) → PROVEN + decisive IDs.
//	R4  práve 1 SUPPORT držiteľ ∧ ≥1 rival bez COUNTER/ABSENCE_STRONG
//	    → POTENTIAL_CANDIDATE + rivals payload.
//	R5  ≥2 SUPPORT držitelia → UNPROVEN + ReasonMultipleSupported.
//	R6  jediný SUPPORT držiteľ s UNVERIFIED citáciou (všetci rivali vyvrátení,
//	    R3/R4/R5 neplatia) → UNRESOLVED + ReasonUnverifiedClaim.
//
// Roly sa počítajú z TÝCH ISTÝCH projekcií, ktoré dostáva survivor aritmetika
// (#264: absence.all/conclusive/seeds/toolErrors + gate-verified os), takže
// agentloop nepotrebuje nový import ani nový vstupný typ z cmd vrstvy.
// SUPPORT = verified ∧ pozitívny payload (∉absence, ∉seeds, ∉toolErrors) ∧
// ID nie je v eliminated_by ŽIADNEJ hypotézy (globálna COUNTER pozícia,
// zhodné s citation.ResolveRole). COUNTER = verified pozitívny payload v
// eliminated_by; ABSENCE_STRONG = verified konkluzívna absencia v eliminated_by.

// ReasonEliminatedAllBacked — R2: všetky hypotézy vyvrátené podloženým
// protidôkazom (COUNTER/ABSENCE_STRONG) → ELIMINATED_ALL (nie „nemáme
// survivorov": máme dôkaz, že žiadna hypotéza neplatí).
const ReasonEliminatedAllBacked = "eliminated_all_backed"

// ReasonMultipleSupported — R5: ≥2 SUPPORT držitelia (dve podložené
// hypotézy) → UNPROVEN. Nahrádza legacy multiple_effective_survivors v
// rolovom svete; legacy marker ostáva pre R1 rodinu.
const ReasonMultipleSupported = "multiple_supported"

// ReasonPotentialCandidate — R4: práve jeden SUPPORT držiteľ s aspoň jedným
// nevyvráteným rivalom → POTENTIAL_CANDIDATE (rozpoznaný kandidát, ktorý
// potrebuje kontrastný/enumeratívny dôkaz proti rivalovi).
const ReasonPotentialCandidate = "potential_candidate"

// ReasonUnverifiedClaim — R6: jediný SUPPORT držiteľ má neverifikovanú
// citáciu a všetci rivali sú vyvrátení → UNRESOLVED (nález nie je podložený
// gate-verifikovaným dôkazom).
const ReasonUnverifiedClaim = "unverified_claim"

// ReasonUnverifiedRivalCounter —: jediný SUPPORT držiteľ, všetci
// rivali vyvrátení PODLOŽENÝM protidôkazom, ale aspoň jedna eliminácia má
// neverifikovaný counter-claim (failures na claim citovaný na eliminated_by
// dôkaz) → UNPROVEN (podložený, ale neverifikovaný rival je druhý kandidát;
// NIE UNRESOLVED — držiteľ je overený, NIE PROVEN — rival nie je vyvrátený
// overene). Marker je stabilný strojový kód verdict_reason segmentu.
const ReasonUnverifiedRivalCounter = "unverified_rival_counter"

// AdjudicationInput — D5-safe vstup adjudikátora: presne tie isté množiny,
// ktoré konzumuje survivor aritmetika (projekcie rolí z #264) + tally
// diagnostika pre R3 decisive množinu.
type AdjudicationInput struct {
	Hypotheses         []Hypothesis
	Verified           map[string]bool
	Absence            map[string]struct{}
	ConclusiveAbsence  map[string]struct{}
	Seeds              map[string]struct{}
	ToolErrors         map[string]struct{}
	CitationFailures   []string
	SurvivorEvidence   []string
	BackedEliminations []Hypothesis
	// VerifierFailures — review finding: citačné zlyhania kvórum
	// verifikátora (mirror typu report.CitationFailures — agentloop ho už
	// vlastní, D5-safe). Verifier verdikt je VSTUP adjudikátora: failure,
	// ktorý sa dotkne dôkazov SUPPORT držiteľa, robí držiteľa neverifikovaným
	// a blokuje R3.
	VerifierFailures []VerifierCitationFailure
	// QuoteSupportFailures — review finding: deterministické
	// quote_does_not_support flagy (review finding) premietnuté na claim-scoped
	// failures s indexom do FINÁLNYCH claims[] (mapovanie robí cmd adaptér cez
	// citation identity hash). Claim s flagom = UNVERIFIED rola: failure, ktorý
	// sa dotkne dôkazov SUPPORT držiteľa, blokuje R3 rovnako ako verifier
	// failure (#267), ale verdict_reason pomenúva deterministický check.
	QuoteSupportFailures []VerifierCitationFailure
	// Claims — review finding: claimy reportu pre claim-scoped mapovanie failure →
	// touch-set (claims[claim_index].evidence_ids ∪ derived_from). Verifier
	// videl PRESNE tieto claimy (post-gate stav, na ktorom bežal).
	Claims []Claim
	// RootCauseEvidenceIDs — review finding: báza statement-level failures
	// (kind statement_fact_not_in_evidence alebo prázdne evidence_id) —
	// touch-set je root_cause.evidence_ids.
	RootCauseEvidenceIDs []string
	// UngroundedEliminations — review finding: indexy eliminated hypotéz
	// ktorých elimination_reason NIE JE grounded v ich eliminated_by dôkaze
	// (klasifikáciu robí cmd adaptér cez citation, D5). Taká eliminácia nesmie
	// byť COUNTER: jej eliminated_by ID nepodložia protidôkaz ani globálnu
	// COUNTER pozíciu a hypotéza padá na UNVERIFIED rivala — verdikt sa
	// prepočíta a PROVEN je nemožné.
	UngroundedEliminations []int
	// UnverifiedEliminations —: indexy eliminated hypotéz, ktorých
	// counter-claim (claim citovaný na eliminated_by dôkaz) nesie
	// verifier/quote-support failure. Eliminácia MÁ backing (eliminated_by je
	// gate-verified), ale jej protidôkaz nie je overený: taký rival nesmie
	// držať PROVEN, ale nesmie zhodiť ani UNRESOLVED (držiteľ je overený) —
	// jediný SUPPORT držiteľ + taký rival = UNPROVEN
	// (ReasonUnverifiedRivalCounter). Zero value = pôvodné správanie.
	UnverifiedEliminations []int
	// WeakAbsenceEliminations — #274 (review finding): indexy eliminated hypotéz, ktorých
	// eliminácia stojí VÝHRADNE na slabej absencii (prázdny/jednobodový výsledok
	// bez meraného porovnania — klasifikáciu robí cmd adaptér cez citation, D5).
	// Taká eliminácia nesmie byť COUNTER: jej eliminated_by ID nepodložia
	// protidôkaz, hypotéza ostáva nevyvráteným rivalom s kill-krokom
	// (POTENTIAL_CANDIDATE, missing_role=absence_strong). Zero value = pôvodné
	// správanie (#265/#267/#270).
	WeakAbsenceEliminations []int
}

// AdjudicationResult — výsledok adjudikácie: status, strojový reason marker,
// decisive evidence IDs (len PROVEN) a rivals payload (len POTENTIAL_CANDIDATE;
// inak nil).
type AdjudicationResult struct {
	Status              string
	Reason              string
	DecisiveEvidenceIDs []string
	Rivals              []PotentialRival
	// VerifierDowngrade — review finding: výsledok (ne-PROVEN) bol
	// spôsobený verifier failure, ktorý zasiahol SUPPORT držiteľa; volajúci
	// podľa toho skladá verdict_reason segment pomenúvajúci verifikátora.
	VerifierDowngrade bool
	// QuoteSupportDowngrade — review finding: zúženie spôsobil
	// quote_does_not_support flag (deterministický review finding check) na claime
	// držiteľa; volajúci podľa toho skladá segment pomenúvajúci quote-support
	// (nie LLM verifikátora).
	QuoteSupportDowngrade bool
	// UnverifiedRivalDowngrade —: zúženie PROVEN→UNPROVEN spôsobil
	// backed-but-unverified counter-claim eliminovaného rivala (držiteľ aj
	// ostatní rivali sú v poriadku). Volajúci podľa toho skladá segment
	// pomenúvajúci neverifikovaný protidôkaz.
	UnverifiedRivalDowngrade bool
}

// adjudicationRow — per-hypotéza rolový pohľad (počítadlá ID, nie množiny).
type adjudicationRow struct {
	id               string
	eliminated       bool
	ungrounded       bool
	weakAbsence      bool
	supportIDs       int
	counterIDs       int
	absenceStrongIDs int
	unverifiedIDs    int
}

// refuted — hypotéza je vyvrátená PODLOŽENÝM protidôkazom (COUNTER alebo
// ABSENCE_STRONG v eliminated_by). Eliminácia BEZ takéhoto dôkazu nie je
// vyvrátenie — Q7 repair pass ju demuje na survivora (#204), takže R2 by inak
// zrušil opravu nepodložených eliminácií. review finding: eliminácia
// ktorej elimination_reason nie je grounded v eliminated_by dôkaze, nemá
// COUNTER rolu vôbec — hypotéza ostáva nevyvráteným (UNVERIFIED) rivalom.
// #274 (review finding): eliminácia, ktorá stojí VÝHRADNE na slabej absencii (prázdny
// alebo jednobodový výsledok bez meraného porovnania), nemá protidôkaz —
// štrukturálne nesmie vyradiť rivala pre PROVEN (counter evidence alebo
// ABSENCE_STRONG je nutná).
func (r adjudicationRow) refuted() bool {
	if r.ungrounded || r.weakAbsence {
		return false
	}
	return r.counterIDs > 0 || r.absenceStrongIDs > 0
}

// Adjudicate — čistá rozhodovacia tabuľka (bez I/O, deterministická; poradie
// hypotéz sa zachováva). legacy je výsledok survivor aritmetiky (R1 fallback +
// decisive IDs pre prípady, ktoré rolové pravidlá nemenia).
func Adjudicate(in AdjudicationInput, legacy SurvivorVerdict) AdjudicationResult {
	res := AdjudicationResult{
		Status:              legacy.Status,
		Reason:              legacy.Reason,
		DecisiveEvidenceIDs: legacy.DecisiveEvidenceIDs,
	}
	if len(in.Hypotheses) == 0 || legacy.Status == "" {
		return res
	}
	rows := buildAdjudicationRows(in)
	if allRefuted(rows) {
		// R2 — všetko vyvrátené podloženým protidôkazom.
		res.Status = StatusEliminatedAll
		res.Reason = ReasonEliminatedAllBacked
		res.DecisiveEvidenceIDs = []string{}
		return res
	}
	holders := supportHolders(rows)
	if len(holders) == 0 {
		// R1 — nikde SUPPORT: legacy no-support rodina ostáva VERBATIM.
		// review finding: výnimka — ne-groundovaný elimination_reason nikdy
		// nesmie vygenerovať PROVEN (ani z legacy vetvy).
		return guardUngroundedEliminationProven(in, res)
	}
	if len(holders) == 1 {
		return adjudicateSingleHolder(in, rows, holders[0], res)
	}
	// R5 — dve a viac podložených hypotéz.
	res.Status = StatusUnproven
	res.Reason = ReasonMultipleSupported
	res.DecisiveEvidenceIDs = []string{}
	return res
}

// adjudicateSingleHolder — R3/R4/R6 vetvy pre práve jedného SUPPORT držiteľa
// (R5 neplatí, R1 neplatí).
func adjudicateSingleHolder(in AdjudicationInput, rows []adjudicationRow, holder int, res AdjudicationResult) AdjudicationResult {
	allRivalsRefuted := true
	for i := range rows {
		if i == holder {
			continue
		}
		if !rows[i].refuted() {
			allRivalsRefuted = false
			break
		}
	}
	// review finding: verifier failure, ktorý sa dotkne držiteľových
	// dôkazov, je rovnocenný dôkaz neverifikovanosti ako gate-unverified ID —
	// R3 sa nesmie rozhodnúť PROVEN nad claimom, ktorý verifikátor označil.
	verifierTouched := failuresTouchHolder(in.VerifierFailures, in, in.Hypotheses[holder].EvidenceIDs)
	// review finding: deterministický quote_does_not_support flag je ten
	// istý UNVERIFIED vstup (paralela #267) — claim s flagom nemôže držať R3.
	quoteTouched := failuresTouchHolder(in.QuoteSupportFailures, in, in.Hypotheses[holder].EvidenceIDs)
	// Issue #328: backed-but-unverified counter-claim eliminovaného rivala —
	// držiteľ je overený, rival má podložený protidôkaz, ale protidôkaz nie je
	// verifikovaný → UNPROVEN (druhý kandidát), NIE UNRESOLVED (držiteľ nie je
	// problém) a NIE PROVEN (rival nie je overene vyvrátený).
	if allRivalsRefuted && countUnverifiedRivals(in.UnverifiedEliminations, holder, len(rows)) > 0 &&
		!holderUnverified(in, rows, holder) && !verifierTouched && !quoteTouched {
		res.Status = StatusUnproven
		res.Reason = ReasonUnverifiedRivalCounter
		res.DecisiveEvidenceIDs = []string{}
		res.Rivals = nil
		res.UnverifiedRivalDowngrade = true
		return res
	}
	if allRivalsRefuted && !holderUnverified(in, rows, holder) && !verifierTouched && !quoteTouched {
		// R3 — jediný podložený kandidát, žiadny nevyvrátiteľný rival a žiadna
		// neoverená citácia (UNVERIFIED ID, citation failure, verifier failure
		// ani quote-support flag na dôkazoch držiteľa).
		res.Status = StatusProven
		res.Reason = ReasonSurvivorArithmeticProven
		res.DecisiveEvidenceIDs = decisiveEvidenceIDs(in.SurvivorEvidence, in.BackedEliminations, in.Verified, in.Absence, in.Seeds)
		res.Rivals = nil
		return res
	}
	if !allRivalsRefuted {
		// R4 — kandidát s nevyvráteným rivalom.
		res.Status = StatusPotentialCandidate
		res.Reason = ReasonPotentialCandidate
		res.DecisiveEvidenceIDs = []string{}
		res.Rivals = unrefutedRivals(rows, holder)
		res.VerifierDowngrade = verifierTouched
		res.QuoteSupportDowngrade = quoteTouched
		return res
	}
	// R6 — jediný SUPPORT držiteľ, všetci rivali vyvrátení, ale citácia
	// držiteľa nie je gate-verifikovaná.
	res.Status = StatusUnresolved
	res.Reason = ReasonUnverifiedClaim
	res.DecisiveEvidenceIDs = []string{}
	res.Rivals = nil
	res.VerifierDowngrade = verifierTouched
	res.QuoteSupportDowngrade = quoteTouched
	return res
}

// guardUngroundedEliminationProven — review finding: R1 legacy fallback
// nesmie vrátiť PROVEN, keď report nesie elimináciu, ktorej elimination_reason
// nie je grounded v eliminated_by dôkaze. Taká eliminácia nie je protidôkaz —
// jej hypotéza je UNVERIFIED rival, takže PROVEN by nemal oporu v rolovej
// tabuľke. Zúženie ide na UNRESOLVED + unverified_claim (rovnaký smer ako
// verifier/quote-support binding; žiadny nový stav ani marker).
func guardUngroundedEliminationProven(in AdjudicationInput, res AdjudicationResult) AdjudicationResult {
	if len(in.UngroundedEliminations) == 0 || res.Status != StatusProven {
		return res
	}
	res.Status = StatusUnresolved
	res.Reason = ReasonUnverifiedClaim
	res.DecisiveEvidenceIDs = []string{}
	return res
}

// holderUnverified — R3 blokátor: držiteľ má neverifikovanú citáciu (cited ID
// mimo gate-verified) alebo beh nesie citation failures.
func holderUnverified(in AdjudicationInput, rows []adjudicationRow, holder int) bool {
	return rows[holder].unverifiedIDs > 0 || len(in.CitationFailures) > 0
}

// verifierKindStatementFactNotInEvidence — review finding: jediný kind bez
// claim scope (fakt statementu bez dôkazu) — touch-set je báza root_cause.
const verifierKindStatementFactNotInEvidence = "statement_fact_not_in_evidence"

// failuresTouchHolder — claim-scoped mapovanie citačných failures (verifier
// #267 aj quote-support #270) na dôkazy SUPPORT držiteľa. Držiteľ je
// zasiahnutý, keď touch-set ĽUBOVOĽNÉHO holder-side failure pretne
// holder.EvidenceIDs. Cudzí failure (rival-only, iný claim, mimo root_cause)
// verdikt nemení — #265 sémantika ostáva.
//
// Issue #328 (RCA 2026-11-26): failure na claime, ktorého primárny dôkaz je v
// globálnej COUNTER pozícii (eliminated_by niektorej hypotézy), je RIVAL-side
// counter-claim failure — aj keď je totožný evidence_id zdieľaný s držiteľom
// (živý prípad 57a0d43b: rivalov counter-claim citoval ten istý DNS dôkaz ako
// držiteľ). Taký failure NIKDY neunverifikuje držiteľa; jeho dopad rieši
// UnverifiedEliminations (backed-but-unverified rival → UNPROVEN). Genuine
// holder-side failure (dôkaz mimo COUNTER pozície) drží R6 fail-closed.
func failuresTouchHolder(failures []VerifierCitationFailure, in AdjudicationInput, holderEvidenceIDs []string) bool {
	if len(failures) == 0 || len(holderEvidenceIDs) == 0 {
		return false
	}
	holderSet := make(map[string]struct{}, len(holderEvidenceIDs))
	for _, id := range holderEvidenceIDs {
		if id != "" {
			holderSet[id] = struct{}{}
		}
	}
	counterSet := globalCounterEvidenceIDs(in, ungroundedEliminationSet(in.UngroundedEliminations))
	for i := range failures {
		if _, rivalSide := counterSet[failures[i].EvidenceID]; rivalSide {
			continue // #328: rival counter-claim failure (zdieľaný dôkaz nevadí)
		}
		for id := range failureTouchSet(failures[i], in.Claims, in.RootCauseEvidenceIDs) {
			if _, ok := holderSet[id]; ok {
				return true
			}
		}
	}
	return false
}

// countUnverifiedRivals — počet RIVALOV (nie držiteľ) s backed-but-unverified
// counter-claimom. Indexy mimo rozsahu sa ignorujú (deterministická ochrana).
func countUnverifiedRivals(indexes []int, holder, hypothesisCount int) int {
	count := 0
	for _, idx := range indexes {
		if idx < 0 || idx >= hypothesisCount || idx == holder {
			continue
		}
		count++
	}
	return count
}

// UnverifiedEliminationIndexes —: eliminované hypotézy, ktorých
// eliminated_by dôkaz je zasiahnutý claim-scoped failure (verifier alebo
// quote-support). Čistá deterministická funkcia (D5 bez I/O): cmd adaptér
// zlúči obe failure množiny a výsledok odovzdá adjudikátoru ako DÁTA cez
// AdjudicationVerifierInput.UnverifiedEliminations. Eliminácia bez
// eliminated_by sa neriadi týmto checkom (nemá counter-claim — rieši ju
// existujúci unbacked repair).
func UnverifiedEliminationIndexes(hypotheses []Hypothesis, failures []VerifierCitationFailure, claims []Claim, rootCauseIDs []string) []int {
	var out []int
	for i := range hypotheses {
		h := &hypotheses[i]
		if !IsEliminatedHypothesisStatus(h.Status) || len(h.EliminatedBy) == 0 {
			continue
		}
		if failuresTouchEvidence(failures, claims, rootCauseIDs, h.EliminatedBy) {
			out = append(out, i)
		}
	}
	return out
}

// failuresTouchEvidence — true keď touch-set ktoréhokoľvek failure pretne
// zadané evidence ID (eliminated_by báza). Rovnaký touch-set výklad ako
// failureTouchSet (žiadny druhý výklad).
func failuresTouchEvidence(failures []VerifierCitationFailure, claims []Claim, rootCauseIDs, evidenceIDs []string) bool {
	if len(failures) == 0 || len(evidenceIDs) == 0 {
		return false
	}
	wanted := make(map[string]struct{}, len(evidenceIDs))
	for _, id := range evidenceIDs {
		if id != "" {
			wanted[id] = struct{}{}
		}
	}
	for i := range failures {
		for id := range failureTouchSet(failures[i], claims, rootCauseIDs) {
			if _, ok := wanted[id]; ok {
				return true
			}
		}
	}
	return false
}

// failureTouchSet — review finding: evidence ID dotknuté jedným failure.
//   - statement_fact_not_in_evidence alebo prázdne evidence_id → báza
//     root_cause.evidence_ids (statement-level failure nemá claim scope),
//   - inak {failure.evidence_id} ∪ claims[claim_index].evidence_ids ∪
//     derived_from; claim_index mimo claims → len {failure.evidence_id}.
func failureTouchSet(f VerifierCitationFailure, claims []Claim, rootCauseIDs []string) map[string]struct{} {
	set := make(map[string]struct{})
	if f.Kind == verifierKindStatementFactNotInEvidence || f.EvidenceID == "" {
		addEvidenceIDs(set, rootCauseIDs)
		return set
	}
	set[f.EvidenceID] = struct{}{}
	if f.ClaimIndex >= 0 && f.ClaimIndex < len(claims) {
		addEvidenceIDs(set, claims[f.ClaimIndex].EvidenceIDs)
		addEvidenceIDs(set, claims[f.ClaimIndex].DerivedFrom)
	}
	return set
}

// addEvidenceIDs — množinový zápis neprázdnych ID (poradie nerozhoduje).
func addEvidenceIDs(set map[string]struct{}, ids []string) {
	for _, id := range ids {
		if id != "" {
			set[id] = struct{}{}
		}
	}
}

// buildAdjudicationRows — jeden priechod nad hypotézami; počíta per-hypotéza
// roly z projekcií #264 (bez nových vstupov). review finding: eliminated
// hypotéza s ne-groundovaný elimination_reason nevstupuje do globálnej COUNTER
// pozície — jej eliminated_by ID nie sú protidôkaz, takže nesmú vylúčiť
// pozitívny dôkaz z roly SUPPORT.
func buildAdjudicationRows(in AdjudicationInput) []adjudicationRow {
	ungrounded := ungroundedEliminationSet(in.UngroundedEliminations)
	weakAbsence := ungroundedEliminationSet(in.WeakAbsenceEliminations)
	globalCounter := globalCounterEvidenceIDs(in, ungrounded)
	rows := make([]adjudicationRow, len(in.Hypotheses))
	for i := range in.Hypotheses {
		rows[i] = adjudicationRowOf(i, &in.Hypotheses[i], in, globalCounter, ungrounded, weakAbsence)
	}
	return rows
}

// globalCounterEvidenceIDs — globálna COUNTER pozícia: eliminated_by ID
// všetkých eliminácií okrem ne-groundovaných (review finding: ne-groundovaná
// eliminácia nemá COUNTER rolu, takže jej ID nesmie vylúčiť SUPPORT).
// Issue #328: rovnakú množinu používa failuresTouchHolder na odlíšenie
// rival-side failure (counter-claim) od holder-side failure.
func globalCounterEvidenceIDs(in AdjudicationInput, ungrounded map[int]struct{}) map[string]struct{} {
	globalCounter := make(map[string]struct{})
	for i := range in.Hypotheses {
		if _, isUngrounded := ungrounded[i]; isUngrounded {
			continue
		}
		for _, id := range in.Hypotheses[i].EliminatedBy {
			if id != "" {
				globalCounter[id] = struct{}{}
			}
		}
	}
	return globalCounter
}

// ungroundedEliminationSet — indexy ne-groundovaný eliminácií ako množina
// (prázdny vstup = nil, žiadny alokovaný set; deterministické členstvo).
// #274 (review finding): rovnaký tvar používa aj množina weak-absence eliminácií —
// menovite ide o množinu INDEXOV hypotéz, nie o špecifickú rolu.
func ungroundedEliminationSet(indexes []int) map[int]struct{} {
	if len(indexes) == 0 {
		return nil
	}
	set := make(map[int]struct{}, len(indexes))
	for _, idx := range indexes {
		set[idx] = struct{}{}
	}
	return set
}

// adjudicationRowOf — rolové počítadlá jednej hypotézy (pod 13 kognitívnej
// komplexity: tri nezávislé priechody, každý v samostatnom helperi). review finding
// ne-groundovaná eliminácia nemá COUNTER ani ABSENCE_STRONG rolu —
// rola jej eliminated_by dôkazu padá na UNVERIFIED (rival bez protidôkazu).
// #274 (review finding): eliminácia na slabej absencii nesie weakAbsence flag (platí len
// pre ELIMINOVANÚ hypotézu — survivor nie je rival s elimináciou).
func adjudicationRowOf(index int, h *Hypothesis, in AdjudicationInput, globalCounter map[string]struct{}, ungrounded, weakAbsence map[int]struct{}) adjudicationRow {
	row := adjudicationRow{
		id:            h.ID,
		eliminated:    IsEliminatedHypothesisStatus(h.Status),
		unverifiedIDs: countUnverifiedCited(h, in.Verified),
		supportIDs:    countSupportIDs(h.EvidenceIDs, in, globalCounter),
	}
	if _, weakOnly := weakAbsence[index]; weakOnly {
		// #274 (review finding): flag sa NEviaže na eliminated status — Q7 repair pass
		// môže slabú absenciu demovať na survivora ešte pred adjudikáciou a
		// rival tak musí dostať absence_strong kill-krok, nie generický counter.
		row.weakAbsence = true
	}
	if _, isUngrounded := ungrounded[index]; isUngrounded {
		row.ungrounded = true
		return row
	}
	row.counterIDs = countCounterIDs(h.EliminatedBy, in)
	row.absenceStrongIDs = countStrongAbsenceIDs(h.EliminatedBy, in)
	return row
}

// countSupportIDs — SUPPORT rola: verified ∧ pozitívny payload ∧ ID nie je
// v eliminated_by žiadnej hypotézy (globálna COUNTER pozícia).
func countSupportIDs(ids []string, in AdjudicationInput, globalCounter map[string]struct{}) int {
	count := 0
	for _, id := range ids {
		if id == "" || !in.Verified[id] {
			continue
		}
		if _, isCounter := globalCounter[id]; isCounter {
			continue
		}
		if positivePayloadID(id, in) {
			count++
		}
	}
	return count
}

// countCounterIDs — COUNTER rola: verified pozitívny payload v eliminated_by.
func countCounterIDs(ids []string, in AdjudicationInput) int {
	count := 0
	for _, id := range ids {
		if id == "" || !in.Verified[id] {
			continue
		}
		if _, isSeed := in.Seeds[id]; isSeed {
			continue
		}
		if positivePayloadID(id, in) {
			count++
		}
	}
	return count
}

// countStrongAbsenceIDs — ABSENCE_STRONG rola: verified konkluzívna absencia
// v eliminated_by (seed má prednosť pred absenciou — zhodné s PayloadRoleOf).
func countStrongAbsenceIDs(ids []string, in AdjudicationInput) int {
	count := 0
	for _, id := range ids {
		if id == "" || !in.Verified[id] {
			continue
		}
		if _, isSeed := in.Seeds[id]; isSeed {
			continue
		}
		if _, isStrong := in.ConclusiveAbsence[id]; isStrong {
			count++
		}
	}
	return count
}

// positivePayloadID — ID nesie pozitívny payload (nie seed/meta, nie
// tool_error obálka, nie absencia) — zhodné s PayloadRoleOf POSITIVE.
func positivePayloadID(id string, in AdjudicationInput) bool {
	if _, ok := in.Seeds[id]; ok {
		return false
	}
	if _, ok := in.ToolErrors[id]; ok {
		return false
	}
	if _, ok := in.Absence[id]; ok {
		return false
	}
	return true
}

// countUnverifiedCited — počet unikátnych citovaných ID (evidence_ids ∪
// eliminated_by), ktoré nie sú gate-verifikované.
func countUnverifiedCited(h *Hypothesis, verified map[string]bool) int {
	seen := make(map[string]struct{}, len(h.EvidenceIDs)+len(h.EliminatedBy))
	count := 0
	for _, id := range append(append([]string{}, h.EvidenceIDs...), h.EliminatedBy...) {
		if id == "" || verified[id] {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		count++
	}
	return count
}

// allRefuted — R2 predpoklad: každá hypotéza má podložený protidôkaz alebo je
// eliminovaná.
func allRefuted(rows []adjudicationRow) bool {
	if len(rows) == 0 {
		return false
	}
	for i := range rows {
		if !rows[i].refuted() {
			return false
		}
	}
	return true
}

// supportHolders — indexy NEeliminovaných hypotéz s ≥1 SUPPORT ID (rola
// SUPPORT: verified pozitívny payload, ktorý nie je v eliminated_by žiadnej
// hypotézy).
func supportHolders(rows []adjudicationRow) []int {
	holders := make([]int, 0, len(rows))
	for i := range rows {
		if rows[i].eliminated || rows[i].supportIDs == 0 {
			continue
		}
		holders = append(holders, i)
	}
	return holders
}

// unrefutedRivals — R4 rivals payload: nevyvrátení rivali v poradí hypotéz.
// MissingRole = prvý chýbajúci protidôkaz (COUNTER → ABSENCE_STRONG).
// #274 (review finding): rival, ktorého eliminácia stojí len na SLABEJ absencii, nemá
// protidôkaz — chýba mu ABSENCE_STRONG (merané porovnanie alebo enumerácia),
// preto nesie kill-krok absence_strong. Vetva counterIDs > 0 je obranná:
// refuted() by taký rival inak vyradil, takže dnes ju dosiahne len kombinácia
// s weakAbsence.
func unrefutedRivals(rows []adjudicationRow, holder int) []PotentialRival {
	rivals := make([]PotentialRival, 0, len(rows))
	for i := range rows {
		if i == holder || rows[i].refuted() {
			continue
		}
		missing := PotentialRivalMissingCounter
		if rows[i].counterIDs > 0 || rows[i].weakAbsence {
			missing = PotentialRivalMissingAbsenceStrong
		}
		rivals = append(rivals, PotentialRival{
			HypothesisID: rows[i].id,
			MissingRole:  missing,
			NextStep:     PotentialRivalNextStep(missing),
		})
	}
	return rivals
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
