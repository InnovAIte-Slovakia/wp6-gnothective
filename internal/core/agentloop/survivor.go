// Q7/B8 — deterministická survivor aritmetika hypotéz.
//
// PREČO: eliminácia bez overeného protidôkazu nie je eliminácia, je to tvrdenie.
// Model dnes smie označiť hypotézu ELIMINATED a súčasne nechať vedľa nej iné
// podložené hypotézy a napriek tomu vydať PROVEN. Tento súbor je čistá funkcia
// (žiadny LLM, žiadne I/O, žiadny store): z hypotheses[] + množiny overených
// evidence ID + citation_failures odvodí verdikt, ktorý assembleFinalReport
// aplikuje na root_cause.status.
//
// pattern (D5): funkcia je EXPORTOVANÁ, aby ju cmd adaptér mohol
// znovu zavolať PO gate-backed repair passe (S3, gateDraftVerdicts). Závislosť
// medzi balíkmi je JEDNOSMERNÁ: citation importuje agentloop (citation.go —
// gate konzumuje agentloop.Claim/Verdict), produkčný kód agentloop NESMIE
// importovať citation (inak cyklus; externý agentloop_test balík smie).
// Preto sem nepatrí žiadna znalosť overovania citácií: overenú množinu dodáva
// volajúci (v AFR je to in-loop `known` set, v adaptéri D12-gate výsledok).
package agentloop

import (
	"fmt"
	"strings"
)

// Hypothesis statusy, ktoré Q7 aritmetika pozná NAD rámec perzistovaných
// kanonických hodnôt (protocol.go StatusActive/StatusProven + migrácia 000034).
// B7 definuje modelový slovník survived|eliminated|proven, kým
// E-06 perzistuje survived ako ACTIVE (#209) — aritmetika musí rozumieť obom
// (porovnanie case-insensitive, viď normalizedHypothesisStatus).
const (
	hypothesisStatusSurvived   = "SURVIVED"
	hypothesisStatusEliminated = "ELIMINATED"
)

// ReasonNoPositiveSurvivorSupport — review finding: stabilný reason marker
// verdiktu UNPROVEN, keď jediný efektívny survivor nemá ani jeden POZITÍVNY
// (non-absence) overený dôkaz — jeho podloženie stojí výlučne na absencii
// („absencia je legitimný dôkaz o stave sveta, ale sama neunesie záver").
// Verejný kontrakt report.verdict_reason (diagnostika/review queue).
const ReasonNoPositiveSurvivorSupport = "no_positive_survivor_support"

// ReasonUnknownHypothesisStatus — review finding: stabilný reason marker
// verdiktu UNRESOLVED, keď report nesie hypotézu so statusom MIMO lifecycle
// slovníka ({survived, active, proven} ∪ {eliminated}) — vrátane prázdneho.
// Fail-closed: taký status sa nesmie ticho ignorovať (pred review finding obišiel obe
// lifecycle vetvy → verdikt ostal prázdny → root_cause.status ostal modelom
// deklarovaný PROVEN). Verejný kontrakt report.verdict_reason (rovnaké pole ako
// ReasonNoPositiveSurvivorSupport).
const ReasonUnknownHypothesisStatus = "unknown_hypothesis_status"

// ReasonNonSurvivorHypothesisStatus — review finding: stabilný reason marker
// verdiktu UNRESOLVED, keď report nesie hypotézu so statusom, ktorý je ZNÁMY
// perzistenčnému slovníku (normalizeHypothesisStatusCore known=true), ale NIE je
// survivor ani eliminated lifecycle status — ABANDONED (review finding #218)
// REJECTED_CLAIM (review finding #209), UNRESOLVED. Fail-closed override je rovnaký ako
// pri ReasonUnknownHypothesisStatus; marker ich odlíši od skutočne neznámeho
// textu (known=false → unknown_hypothesis_status), aby operátor nevidel
// „unknown status" pri vedome opustenej hypotéze. Verejný kontrakt
// report.verdict_reason (rovnaké pole ako ReasonUnknownHypothesisStatus).
const ReasonNonSurvivorHypothesisStatus = "non_survivor_hypothesis_status"

// ReasonEvidenceIsToolError — review finding (rozhodnutie B): stabilný
// reason marker verdiktu UNPROVEN, keď jediný efektívny survivor má
// POZITÍVNU podporu VÝHRADNE z tool_error obálok (E14 záznam zlyhaného tool
// callu). Chyba nástroja nehovorí o stave sveta — „nepodarilo sa pripojiť"
// je dôkaz, že sme sa nepozerali, nie dôkaz o pravdivosti tvrdenia. Zmes
// tool_error s reálnym pozitívnym dôkazom PROVEN dosiahnuť smie; tool_error
// sám ostáva podloženie survivora (strict vetva unbacked sa nemení).
// Verejný kontrakt report.verdict_reason (rovnaké pole ako
// ReasonNoPositiveSurvivorSupport).
const ReasonEvidenceIsToolError = "evidence_is_tool_error"

// ReasonNoEffectiveSurvivors — review finding: stabilný reason marker
// verdiktu UNRESOLVED, keď po repair passe nezostal ani jeden efektívny
// survivor (0 kandidátov na záver). Pred #263 bola vetva bez markeru; marker
// uzatvára kontrakt „každá vetva resolveSurvivorStatus nesie strojový reason"
// (AK enumeruje všetkých 7 statusových + 2 override vetvy). Verejný kontrakt
// report.verdict_reason (rovnaké pole ako ReasonNoPositiveSurvivorSupport).
const ReasonNoEffectiveSurvivors = "no_effective_survivors"

// ReasonUnbackedSurvivor — review finding: stabilný reason marker verdiktu
// UNRESOLVED, keď aspoň jeden efektívny survivor nemá overený dôkaz (#204-r2:
// survivor bez overeného dôkazu nie je survivor). Marker odlíši túto vetvu od
// ReasonNoEffectiveSurvivors — kandidát existoval, ale nemal podloženie.
// Verejný kontrakt report.verdict_reason.
const ReasonUnbackedSurvivor = "unbacked_survivor"

// ReasonMultipleEffectiveSurvivors — review finding: stabilný reason marker
// verdiktu UNPROVEN pri ≥2 efektívnych survivoroch (cenný nález pre review
// queue, #208). Pred #263 bola vetva bez markeru; review-queue kalibrácia sa
// NEMENÍ (marker je diagnostika, nie filtrovací vstup). Verejný kontrakt
// report.verdict_reason.
const ReasonMultipleEffectiveSurvivors = "multiple_effective_survivors"

// ReasonCitationFailuresBlockProven — review finding: stabilný reason
// marker verdiktu UNRESOLVED, keď PROVEN blokuje neoverená citácia (rovnaký
// smer downgradu ako #83 enforceProvenCitationGate). Pred #263 bola vetva bez
// markeru. Verejný kontrakt report.verdict_reason.
const ReasonCitationFailuresBlockProven = "citation_failures_block_proven"

// ReasonSurvivorArithmeticProven — review finding: stabilný reason marker
// vetvy PROVEN (survivor aritmetika nenašla dôvod na zúženie). Do
// report.verdict_reason sa nedostane (PROVEN nemá downgrade segment) —
// existuje pre enumerovateľný kontrakt „každá vetva nesie reason" (AK test) a
// pre diagnostiku volajúcich.
const ReasonSurvivorArithmeticProven = "survivor_arithmetic_proven"

// SurvivorVerdict — výsledok survivor aritmetiky (B8) pre jeden report.
// HasLifecycle=false znamená „report nemá hypotézy" (len(hypotheses) == 0):
// Status je prázdny a volajúci NESMIE meniť root_cause.status (zero-diff pre
// reporty pred #204). review finding: pre len(hypotheses) > 0 Status nikdy
// nie je prázdny — hypotéza s nekanonickým statusom (draft/abandoned/
// candidate/prázdny/…) dáva UNRESOLVED + ReasonUnknownHypothesisStatus
// (fail-closed) namiesto tichého obídenia lifecycle vetiev.
type SurvivorVerdict struct {
	// Status — odvodený root_cause status: PROVEN | UNPROVEN | UNRESOLVED.
	Status string
	// Survivors — hypotézy, ktoré prežili bez repairu (ACTIVE/SURVIVED/PROVEN).
	Survivors int
	// RepairedEliminations — nepodložené eliminácie demované na survivorov
	// (Q7 repair pass, nie terminálny fail).
	RepairedEliminations int
	// EffectiveSurvivors — Survivors + RepairedEliminations (vstup aritmetiky).
	EffectiveSurvivors int
	// HasLifecycle — report niesol aspoň jednu hypotézu, teda volajúci smie
	// aplikovať verdikt (review finding: aj fail-closed UNRESOLVED pri nekanonickom
	// hypothesis status). false = 0 hypotéz → Status prázdny, zero-diff.
	HasLifecycle bool
	// DecisiveEvidenceIDs — B9: plní sa IBA pri verdikte PROVEN (jediný
	// survivor): evidence_ids survivora ∪ gate-verified eliminated_by ID
	// podložených eliminácií. Inak prázdne (flag-only, bez vplyvu na status).
	DecisiveEvidenceIDs []string
	// Reason — stabilný reason marker verdiktu (review finding: každá vetva
	// resolveSurvivorStatus aj obe non-lifecycle override vetvy nesú NEprázdny
	// kód). Pôvodné markery: review finding ReasonNoPositiveSurvivorSupport
	// pri UNPROVEN; review finding ReasonUnknownHypothesisStatus pri
	// UNRESOLVED; review finding ReasonEvidenceIsToolError pri UNPROVEN
	// review finding ReasonNonSurvivorHypothesisStatus pri UNRESOLVED.
	// review finding doplnil ReasonNoEffectiveSurvivors, ReasonUnbackedSurvivor
	// ReasonMultipleEffectiveSurvivors, ReasonCitationFailuresBlockProven a
	// ReasonSurvivorArithmeticProven (PROVEN). Prázdny je len pri
	// HasLifecycle=false (report bez hypotéz).
	Reason string
	// Rivals — review finding: rivals payload adjudikátora; neprázdne IBA
	// pri Status == POTENTIAL_CANDIDATE (inak nil). Nenesie životný cyklus —
	// HasLifecycle=false ho nikdy neplní.
	Rivals []PotentialRival
	// VerifierDowngrade — review finding: zúžený verdikt vznikol preto
	// že verifier failure zasiahol dôkazy SUPPORT držiteľa (nie survivor
	// aritmetika). Volajúci podľa toho skladá verdict_reason segment a
	// confidence dôvod (verifikátor musí byť pomenovaný ako príčina).
	VerifierDowngrade bool
	// QuoteSupportDowngrade — review finding: zúžený verdikt vznikol preto
	// že deterministický quote_does_not_support flag zasiahol dôkazy SUPPORT
	// držiteľa (claim s flagom = UNVERIFIED rola). Volajúci podľa toho skladá
	// segment pomenúvajúci quote-support check (nie LLM verifikátora).
	QuoteSupportDowngrade bool
	// UnverifiedRivalDowngrade —: zúžený verdikt vznikol preto, že
	// backed-but-unverified counter-claim eliminovaného rivala neznesie PROVEN
	// (držiteľ aj ostatní rivali sú v poriadku) → UNPROVEN. Volajúci podľa
	// toho skladá segment pomenúvajúci neverifikovaný protidôkaz.
	UnverifiedRivalDowngrade bool
}

// AdjudicationVerifierInput — review finding: voliteľná verifier vrstva
// vstupu adjudikátora (zero value = dnešné správanie #265 — žiadne failures).
// Verifier videl report v POST-GATE stave, preto Claims musia byť tie isté
// claimy, na ktorých verifier bežal (report.claims po gate/repair).
//
// review finding: bundle nesie aj deterministické quote-support failures
// (claim s quote_does_not_support = UNVERIFIED rola, paralela verifier
// binding) a indexy eliminácií s ne-groundovaný elimination_reason (ich COUNTER
// rola padá na UNVERIFIED; PROVEN je nemožné). Obe vrstvy sú aditívne — zero
// value drží #265/#267 správanie bajtovo identické.
type AdjudicationVerifierInput struct {
	Failures               []VerifierCitationFailure
	QuoteSupportFailures   []VerifierCitationFailure
	Claims                 []Claim
	RootCauseEvidenceIDs   []string
	UngroundedEliminations []int
	// UnverifiedEliminations —: mirror AdjudicationInput poľa —
	// indexy eliminovaných hypotéz s backed-but-unverified counter-claimom
	// (claim citovaný na eliminated_by dôkaz nesie verifier/quote-support
	// failure). Taký rival nesmie držať PROVEN ani zhodiť UNRESOLVED; jediný
	// overený SUPPORT držiteľ + taký rival = UNPROVEN. Zero value = pôvodné
	// správanie.
	UnverifiedEliminations []int
	// WeakAbsenceEliminations — #274 (review finding): mirror AdjudicationInput poľa —
	// indexy eliminácií, ktoré stoja výhradne na slabej absencii (prázdny alebo
	// jednobodový výsledok bez meraného porovnania). Taká eliminácia nesmie
	// refutovať rivala pre PROVEN; rival ostáva POTENTIAL_CANDIDATE s kill-krokom
	// (missing_role=absence_strong). Zero value = pôvodné #265/#267/#270 správanie.
	WeakAbsenceEliminations []int
}

// DeriveSurvivorVerdict — čistá B8 aritmetika. Vstup:
//   - hypotheses: report.hypotheses[] (statusy case-insensitive; eliminated_by
//     z #204 B7),
//   - verified: množina overených evidence ID (volajúci ju vlastní; review finding
//     produkčne ju dodáva jediné volanie — adaptér s D12-gate výsledkom),
//   - citationFailures: zlyhané citácie (prázdne = všetko overené),
//   - absence: evidence ID klasifikované ako ABSENCIA (bez ohľadu na
//     konkluzívnosť). Platí pre ELIMINÁCIE aj pre nové pravidlo pozitívnej
//     podpory survivora (review finding).
//   - conclusiveAbsence: PODMNOŽINA `absence` — ID, ktorých absencia je
//     KONKLUZÍVNA (citation.AbsenceKind falsifies_existence/closed_world;
//     komisia 3/3). Taká absencia smie podložiť elimináciu
//     nekonkluzívna (vacuous/partial) nikdy. review finding: kinds tečú ako DÁTA
//     (agentloop nesmie importovať citation) — klasifikáciu skladá cmd adaptér.
//     Survivor backing ju zámerne NEpoužíva (invariant I2: absence-cited
//     survivor ostáva podložený — absence report je legitímny dôkaz o stave
//     sveta). review finding: existuje JEDINÉ volanie nad plnými dátami —
//     reportSinkAdapter.applyDerivedSurvivorVerdict klasifikuje a dodá obe
//     množiny; in-loop okno v assembleFinalReport bolo zrušené (agentloop
//     nesmie importovať citation/store — D5).
//   - seeds: review finding: ID evidence riadkov, ktoré sú META/SEED
//     (produkčne len cluster_context_seed). Také ID nikdy nepodloží survivora
//     ani elimináciu a nikdy nie je decisive — statement o príčine nesmie
//     stáť na pred-seednutom kontexte. Kanonickú klasifikáciu (Tool riadku)
//     robí cmd adaptér; agentloop ju dostáva ako DÁTA (D5, žiadny import
//     citation). nil = žiadne seed ID → pôvodné správanie.
//   - toolErrors: review finding: ID evidence riadkov, ktorých uložený
//     payload je tool_error obálka (E14 záznam zlyhaného tool callu). Také
//     ID ostávajú PODLOŽENIE survivora (strict vetva unbacked sa nemení),
//     ale survivor, ktorého POZITÍVNA podpora stojí VÝHRADNE na nich,
//     nesmie uniesť PROVEN — pozerali sme sa na chybu nástroja, nie na stav
//     sveta. Verdikt je UNPROVEN + ReasonEvidenceIsToolError; zmes s reálnym
//     pozitívnym dôkazom PROVEN dosiahnuť smie (rozhodnutie B). Klasifikáciu
//     robí cmd adaptér (D5); nil/prázdna množina = správanie pred review finding.
//
// Semantika (B7/B8/B9 + requirements)
//   - eliminácia je podložená ⟺ aspoň jeden eliminated_by ID je vo verified
//     A (NIE je v absence množine ALEBO je v conclusiveAbsence množine);
//     nepodložená eliminácia sa REPAIRUJE na survivora (nie terminálny fail),
//   - survivor je podložený ⟺ aspoň jeden jeho evidence_id je vo verified
//     (IsSurvivorBacked); ktorýkoľvek NEPODLOŽENÝ survivor — statusový aj
//     repairovaná eliminácia — drží verdikt na UNRESOLVED (nemôže vygenerovať
//     UNPROVEN ani PROVEN),
//   - review finding: jediný efektívny survivor bez jediného POZITÍVNEHO (verified ∧
//     ∉ absence) dôkazu → UNPROVEN + ReasonNoPositiveSurvivorSupport
//     (absencia sama neunesie záver); prioritu majú existujúce pravidlá
//     (unbacked → UNRESOLVED, >1 survivor → UNPROVEN),
//   - review finding (fail-closed): každý status sa najprv normalizuje
//     perzistenčným slovníkom (normalizeHypothesisStatusCore) — survived →
//     ACTIVE, eliminated_all → ELIMINATED; status MIMO lifecycle množiny
//     (draft/abandoned/candidate/prázdny/…) sa NESMIE ticho ignorovať: celý
//     verdikt je UNRESOLVED + ReasonUnknownHypothesisStatus (D1 strict override
//     proti survivor-derived PROVEN/UNPROVEN). Invariant: pre len(hypotheses) >
//     0 Status nikdy nie je prázdny (0 hypotéz = pôvodný zero-diff),
//   - review finding: `known` z tej istej normalizácie rozlíši ZNÁMY status
//     mimo lifecycle (ABANDONED/REJECTED_CLAIM/UNRESOLVED) od skutočne
//     neznámeho textu — override aj HasLifecycle ostávajú rovnaké, mení sa len
//     reason marker (non_survivor_hypothesis_status vs unknown_hypothesis_status),
//   - 0 efektívnych survivorov → UNRESOLVED (nikdy PROVEN),
//   - ≥2 efektívnych survivorov → UNPROVEN (cenný nález, #208),
//   - review finding: jediný survivor bez REÁLNEHO pozitívneho dôkazu
//     (všetka pozitivita je tool_error) → UNPROVEN + ReasonEvidenceIsToolError
//     (cap, nie terminálny fail); reálny pozitívny dôkaz vedľa tool_error
//     PROVEN dosiahnuť smie,
//   - 1 survivor ∧ žiadne citation_failures ∧ ≥1 reálny pozitívny dôkaz →
//     PROVEN (+ decisive_evidence_ids).
//
// Deterministické: poradie vstupu, žiadne mapy v návrate (sortedUnique).
func DeriveSurvivorVerdict(hypotheses []Hypothesis, verified map[string]bool, citationFailures []string, absence, conclusiveAbsence, seeds, toolErrors map[string]struct{}) SurvivorVerdict {
	return deriveSurvivorVerdict(SurvivorVerdictInput{
		Hypotheses:        hypotheses,
		Verified:          verified,
		CitationFailures:  citationFailures,
		Absence:           absence,
		ConclusiveAbsence: conclusiveAbsence,
		Seeds:             seeds,
		ToolErrors:        toolErrors,
	})
}

// SurvivorVerdictInput — (sonar go:S107 hygiene): vstupné dáta
// oboch verdiktových vstupných bodov v jednom parametri namiesto ôsmich
// (limit 7). Význam polí je presne ten istý ako pri pôvodných parametroch
// DeriveSurvivorVerdict (dokumentácia vyššie); Verifier je aditívna vrstva
// review finding — zero value = pôvodné #265 správanie. Zoskupenie je
// čisto signatúrové: žiadna zmena správania, poradia vetiev ani výsledku.
type SurvivorVerdictInput struct {
	Hypotheses        []Hypothesis
	Verified          map[string]bool
	CitationFailures  []string
	Absence           map[string]struct{}
	ConclusiveAbsence map[string]struct{}
	Seeds             map[string]struct{}
	ToolErrors        map[string]struct{}
	Verifier          AdjudicationVerifierInput
}

// DeriveSurvivorVerdictWithVerifierFailures — review finding: tá istá
// survivor aritmetika, ale adjudikátor dostane verifier failures ako VSTUP
// (druhý recompute v sinku po bunke (4) kvórum tabuľky — verifier beží až po
// gate, takže rozhodnutie o PROVEN musí vidieť jeho verdikt). Aplikáciu drží
// zúžujúci write path (ApplySurvivorVerdictToReport) — nikdy nepovýši status.
// Vstup je SurvivorVerdictInput (S107); pole Verifier nesie
// verifier failures.
func DeriveSurvivorVerdictWithVerifierFailures(in SurvivorVerdictInput) SurvivorVerdict {
	return deriveSurvivorVerdict(in)
}

// deriveSurvivorVerdict — jediná implementácia oboch vstupných bodov;
// verifier vrstva je aditívna (zero value = #265 správanie).
func deriveSurvivorVerdict(in SurvivorVerdictInput) SurvivorVerdict {
	tally := newSurvivorTally(len(in.Hypotheses))
	// backed-but-unverified eliminácie sa v diagnostickom tally
	// počítajú ako repairovaný survivor s PODLOŽENÍM (backing = gate-verified
	// eliminated_by) — nikdy ako unbacked survivor (to by bol UNRESOLVED).
	tally.unverifiedEliminations = ungroundedEliminationSet(in.Verifier.UnverifiedEliminations)
	kinds := survivorEvidenceKinds{absence: in.Absence, seeds: in.Seeds, toolErrors: in.ToolErrors}
	for i := range in.Hypotheses {
		tally.addHypothesis(i, in.Hypotheses[i], in.Verified, in.Absence, in.ConclusiveAbsence, in.Seeds)
	}
	if overridden, ok := applyNonLifecycleOverride(tally.verdict, tally.nonCanonicalStatus, tally.nonSurvivorStatus); ok {
		return overridden
	}
	if !tally.verdict.HasLifecycle {
		// D4 (review finding): zero-diff výnimka je LEN report bez hypotéz (len == 0) —
		// prázdny Status, volajúci nesmie meniť root_cause.status.
		return tally.verdict
	}
	tally.verdict.EffectiveSurvivors = tally.verdict.Survivors + tally.verdict.RepairedEliminations
	tally.verdict.Status, tally.verdict.Reason, tally.verdict.DecisiveEvidenceIDs = resolveSurvivorStatus(
		tally.verdict.EffectiveSurvivors, tally.unbackedSurvivors, in.CitationFailures,
		tally.survivorEvidence, tally.backedEliminations, in.Verified, kinds,
	)
	// review finding: adjudikátor nad rolami je jediná autorita nad
	// statusom — legacy výsledok slúži ako R1 fallback (no-SUPPORT rodina)
	// a ako diagnostika tally (Survivors/RepairedEliminations ostávajú).
	adj := Adjudicate(AdjudicationInput{
		Hypotheses:              in.Hypotheses,
		Verified:                in.Verified,
		Absence:                 in.Absence,
		ConclusiveAbsence:       in.ConclusiveAbsence,
		Seeds:                   in.Seeds,
		ToolErrors:              in.ToolErrors,
		CitationFailures:        in.CitationFailures,
		SurvivorEvidence:        tally.survivorEvidence,
		BackedEliminations:      tally.backedEliminations,
		VerifierFailures:        in.Verifier.Failures,
		QuoteSupportFailures:    in.Verifier.QuoteSupportFailures,
		Claims:                  in.Verifier.Claims,
		RootCauseEvidenceIDs:    in.Verifier.RootCauseEvidenceIDs,
		UngroundedEliminations:  in.Verifier.UngroundedEliminations,
		UnverifiedEliminations:  in.Verifier.UnverifiedEliminations,
		WeakAbsenceEliminations: in.Verifier.WeakAbsenceEliminations,
	}, tally.verdict)
	tally.verdict.Status = adj.Status
	tally.verdict.Reason = adj.Reason
	tally.verdict.DecisiveEvidenceIDs = adj.DecisiveEvidenceIDs
	tally.verdict.Rivals = adj.Rivals
	tally.verdict.VerifierDowngrade = adj.VerifierDowngrade
	tally.verdict.QuoteSupportDowngrade = adj.QuoteSupportDowngrade
	tally.verdict.UnverifiedRivalDowngrade = adj.UnverifiedRivalDowngrade
	return tally.verdict
}

// survivorTally — akumulátor lifecycle priechodu DeriveSurvivorVerdict (S3776
// rozklad): drží verdikt a pomocné počítadlá, ktoré boli pôvodne
// lokálnymi premennými slučky. Metódy menia len stav akumulátora — žiadne I/O
// a žiadna zmena poradia vetiev ani výsledku. Sonar go:S3776 (limit 15) je
// dôvod rozkladu: rozhodovací switch lifecycle statusu žije v addHypothesis,
// DeriveSurvivorVerdict ostáva len slučka + override + resolve.
type survivorTally struct {
	verdict            SurvivorVerdict
	backedEliminations []Hypothesis
	survivorEvidence   []string
	unbackedSurvivors  int
	nonCanonicalStatus bool
	nonSurvivorStatus  bool
	// unverifiedEliminations —: indexy eliminácií s backed-but-
	// unverified counter-claimom (dáta z AdjudicationVerifierInput).
	unverifiedEliminations map[int]struct{}
}

// newSurvivorTally — inicializácia presne v tvare pôvodných lokálnych
// premenných DeriveSurvivorVerdict: rozhodujúci slice je non-nil prázdny
// (nil-vs-empty sémantika výstupu sa nesmie zmeniť) a backedEliminations nesie
// kapacitu počtu hypotéz.
func newSurvivorTally(capacity int) survivorTally {
	return survivorTally{
		verdict:            SurvivorVerdict{DecisiveEvidenceIDs: []string{}},
		backedEliminations: make([]Hypothesis, 0, capacity),
		survivorEvidence:   make([]string, 0),
	}
}

// addHypothesis — klasifikácia jednej hypotézy lifecycle vetvami (pôvodné telo
// slučky DeriveSurvivorVerdict, S3776 rozklad). Poradie vetiev je záväzné.
func (t *survivorTally) addHypothesis(index int, h Hypothesis, verified map[string]bool, absence, conclusiveAbsence, seeds map[string]struct{}) {
	// review finding (D2): normalizácia perzistenčným slovníkom beží PRED
	// lifecycle vetvami — survived → ACTIVE, eliminated_all → ELIMINATED.
	// review finding: `known` sa už NESMIE zahodiť — známy status mimo
	// lifecycle (ABANDONED/REJECTED_CLAIM/UNRESOLVED) dostane vlastný marker.
	status, known := normalizeHypothesisStatusCore(h.Status)
	switch status {
	case StatusActive, StatusProven:
		t.addSurvivor(h, verified, seeds)
	case hypothesisStatusEliminated:
		t.addElimination(index, h, verified, absence, conclusiveAbsence, seeds)
	default:
		// review finding (D1 strict): status mimo lifecycle množiny —
		// fail-closed nižšie. review finding: známy perzistenčný status
		// (ABANDONED/REJECTED_CLAIM/UNRESOLVED) nie je „neznámy text";
		// rozlíšenie nesie reason marker, override ostáva rovnaký.
		t.markOffLifecycle(known)
	}
}

// addSurvivor — statusový survivor (ACTIVE/SURVIVED/PROVEN): lifecycle flag,
// počet survivorov a survivor časť evidence/backing počítadiel.
func (t *survivorTally) addSurvivor(h Hypothesis, verified map[string]bool, seeds map[string]struct{}) {
	t.verdict.HasLifecycle = true
	t.verdict.Survivors++
	t.countSurvivorEvidence(h, verified, seeds)
}

// addElimination — status eliminated: podložená eliminácia vstupuje do B9
// decisive množiny, nepodložená sa REPAIRUJE na survivora (nie terminálny
// fail). Poradie je záväzné — repair vetva beží až po zlyhaní backingu.
func (t *survivorTally) addElimination(index int, h Hypothesis, verified map[string]bool, absence, conclusiveAbsence, seeds map[string]struct{}) {
	t.verdict.HasLifecycle = true
	if _, unverified := t.unverifiedEliminations[index]; unverified {
		// backed-but-unverified protidôkaz — rival sa počíta ako
		// survivor, ale s PODLOŽENÍM (eliminated_by je gate-verified), takže
		// efektívni survivori = 2 → legacy UNPROVEN; nikdy unbacked_survivor
		// UNRESOLVED (to by bol návrat k nesprávnemu fail-closed).
		t.verdict.RepairedEliminations++
		t.survivorEvidence = append(t.survivorEvidence, h.EvidenceIDs...)
		return
	}
	if IsEliminationBacked(h, verified, absence, conclusiveAbsence, seeds) {
		t.backedEliminations = append(t.backedEliminations, h)
		return
	}
	// Repair pass: nepodložená eliminácia sa stáva survivorom — jej
	// evidence_ids preto vstupujú do decisive množiny rovnako ako
	// evidence_ids statusových survivorov (inak by jediný repairovaný
	// survivor nemal v B9 žiadny dôkaz).
	t.verdict.RepairedEliminations++
	t.countSurvivorEvidence(h, verified, seeds)
}

// countSurvivorEvidence — spoločná survivor časť statusovej aj repair vetvy:
// evidence_ids do decisive množiny + strict unbacked počítadlo (nepodložený
// survivor drží verdikt na UNRESOLVED). Prírastky kopírujú pôvodné telo slučky.
func (t *survivorTally) countSurvivorEvidence(h Hypothesis, verified map[string]bool, seeds map[string]struct{}) {
	t.survivorEvidence = append(t.survivorEvidence, h.EvidenceIDs...)
	if !IsSurvivorBacked(h, verified, seeds) {
		t.unbackedSurvivors++
	}
}

// markOffLifecycle — status mimo lifecycle: známy perzistenčný status
// (ABANDONED/REJECTED_CLAIM/UNRESOLVED) nastaví non-survivor marker, neznámy
// text necháva pôvodný unknown marker. Obe vlajky číta
// applyNonLifecycleOverride (precedencia unknown > non-survivor).
func (t *survivorTally) markOffLifecycle(known bool) {
	if known {
		t.nonSurvivorStatus = true
		return
	}
	t.nonCanonicalStatus = true
}

// applyNonLifecycleOverride — review finding (D1 strict fail-closed) +
// review finding: status mimo survivor/elimination lifecycle nikdy nesmie
// vypadnúť z oboch lifecycle vetiev — celý verdikt je UNRESOLVED + stabilný
// marker (override aj proti survivor-derived PROVEN/UNPROVEN), HasLifecycle=true,
// aby volajúci verdikt aplikoval (applySurvivorVerdict /
// applyDerivedSurvivorVerdict gate na tento flag). Precedencia markerov:
// skutočne NEZNÁMY status (normalizeHypothesisStatusCore known=false) má
// prednosť — správanie mixed reportov pred review finding ostáva bez zmeny (jeden
// neznámy text = unknown_hypothesis_status). Nový non_survivor marker sa vydá
// len vtedy, keď VŠETKY off-lifecycle statusy patria známemu perzistenčnému
// slovníku (ABANDONED/REJECTED_CLAIM/UNRESOLVED). ok=false = žiadny
// off-lifecycle status, volajúci pokračuje lifecycle aritmetikou.
func applyNonLifecycleOverride(verdict SurvivorVerdict, unknown, nonSurvivor bool) (SurvivorVerdict, bool) {
	var marker string
	switch {
	case unknown:
		marker = ReasonUnknownHypothesisStatus
	case nonSurvivor:
		marker = ReasonNonSurvivorHypothesisStatus
	default:
		return verdict, false
	}
	verdict.HasLifecycle = true
	verdict.EffectiveSurvivors = verdict.Survivors + verdict.RepairedEliminations
	verdict.Status = StatusUnresolved
	verdict.Reason = marker
	return verdict, true
}

// survivorEvidenceKinds — review finding: klasifikačné množiny dôkazov pre
// statusovú vetvu. Bundle drží resolveSurvivorStatus na 7 parametroch (Sonar
// S107 limit — viac ako 7 je blocking nález) a zároveň sprístupňuje seed
// exclusion v membership checkoch. Zero value = žiadne filtre (pôvodné
// správanie). review finding: bundle nesie aj toolErrors množinu — core
// robí len membership checky, klasifikáciu skladá cmd adaptér (D5).
type survivorEvidenceKinds struct {
	absence    map[string]struct{}
	seeds      map[string]struct{}
	toolErrors map[string]struct{}
}

// resolveSurvivorStatus — statusová vetva B8 aritmetiky (extrakcia z
// DeriveSurvivorVerdict). Rozhoduje o hodnote root_cause.status z
// počtu efektívnych survivorov, nepodložených survivorov, zlyhaných citácií a
// pozitívnej podpory survivora. Poradie pravidiel je záväzné — prioritu majú
// existujúce pravidlá (0 survivorov → nepodložený → >1 → citation_failures)
// pred novým review finding pravidlom pozitívnej podpory; každý case vracia práve jednu
// kombináciu status/reason/decisive ID a rozhodnutie nemá vedľajšie efekty.
//
// Návrat: status (nikdy prázdny), reason marker (review finding: NIKDY
// prázdny — každá z 9 vetiev nesie strojový kód) a decisive evidence ID
// (neprázdne len pri PROVEN). Prázdny návrat ID je NENILOVÝ slice — rovnaká
// hodnota, akú má inicializácia SurvivorVerdict, aby extraction nezmenila
// nil-vs-empty sémantiku.
func resolveSurvivorStatus(effectiveSurvivors, unbackedSurvivors int, citationFailures, survivorEvidence []string, backedEliminations []Hypothesis, verified map[string]bool, kinds survivorEvidenceKinds) (string, string, []string) {
	switch {
	case effectiveSurvivors == 0:
		// review finding: marker aj pre vetvu bez survivorov — každá vetva
		// nesie strojový reason (AK enumeruje všetky).
		return StatusUnresolved, ReasonNoEffectiveSurvivors, []string{}
	case unbackedSurvivors > 0:
		// #204-r2: survivor bez overeného dôkazu nie je survivor — nesmie
		// držať UNPROVEN („cenný nález" pre review queue) ani PROVEN.
		// review finding: vlastný marker odlíši túto vetvu od 0 survivorov.
		return StatusUnresolved, ReasonUnbackedSurvivor, []string{}
	case effectiveSurvivors > 1:
		// review finding: marker pre „cenný nález" vetvu (review queue
		// kalibrácia sa nemení — marker je diagnostika).
		return StatusUnproven, ReasonMultipleEffectiveSurvivors, []string{}
	case len(citationFailures) > 0:
		// PROVEN blokuje neoverená citácia — rovnaký smer downgradu ako #83
		// enforceProvenCitationGate (PROVEN bez podloženia = UNRESOLVED).
		// review finding: marker pomenuje blokujúcu príčinu.
		return StatusUnresolved, ReasonCitationFailuresBlockProven, []string{}
	case !anyPositiveID(survivorEvidence, verified, kinds.absence, kinds.seeds):
		// review finding: jediný survivor podložený IBA absenciou nemá
		// pozitívny dôkaz — absencia sama neunesie záver (komisia 3/3:
		// 9f81cd52-shaped scenár → UNPROVEN s reason markerom). review finding (issue
		// #256): rovnako neunesie záver seed/meta ID (kinds.seeds).
		return StatusUnproven, ReasonNoPositiveSurvivorSupport, []string{}
	case !anyNonToolErrorPositiveID(survivorEvidence, verified, kinds.absence, kinds.seeds, kinds.toolErrors):
		// review finding (rozhodnutie B): pozitivita existuje, ale je
		// VÝHRADNE z tool_error obálok — chyba nástroja nehovorí o stave sveta
		// („nepozerali sme sa"), takže nemôže uniesť PROVEN. tool_error ostáva
		// podloženie survivora (unbacked vetva vyššie ho prijíma), preto je to
		// UNPROVEN s markerom, nie UNRESOLVED. Cap platí len pri výhradnej
		// tool_error podpore; reálny pozitívny dôkaz vedľa tool_error PROVEN
		// dosiahnuť smie. Prázdna množina = pôvodné správanie (default vetva).
		return StatusUnproven, ReasonEvidenceIsToolError, []string{}
	default:
		// review finding: aj PROVEN vetva nesie strojový marker (nezapisuje
		// sa do verdict_reason — PROVEN nemá downgrade segment).
		return StatusProven, ReasonSurvivorArithmeticProven, decisiveEvidenceIDs(survivorEvidence, backedEliminations, verified, kinds.absence, kinds.seeds)
	}
}

// ApplySurvivorVerdictToReport — review finding: JEDINÉ miesto, kde sa
// verdikt survivor aritmetiky aplikuje na report (root_cause.status + confidence
// penalty + verdict_reason + decisive_evidence_ids). Pred #263 existovali dve
// aplikácie: in-loop okno v assembleFinalReport (loop.go) a adaptérsky
// gate-backed recompute. In-loop okno pracovalo s NEúplnými dátami (absence,
// conclusiveAbsence, seeds aj toolErrors = nil a `known` nebol gate-verified),
// preto je autoritou jediné volanie nad PLNÝMI dátami v
// reportSinkAdapter.applyDerivedSurvivorVerdict (D5: agentloop nesmie
// importovať citation/store — pozri hlavičku survivor.go).
//
// ZÚŽUJÚCI kontrakt (rovnaký ako pôvodné dve aplikácie): PROVEN smie padnúť na
// UNPROVEN/UNRESOLVED, UNPROVEN na UNRESOLVED; nikdy neupgraduje a report bez
// hypotézového lifecycle (HasLifecycle=false) necháva bajtovo nezmenený
// (zero-diff pre reporty pred #204). B9 symetria: decisive_evidence_ids sa
// plnia IBA keď report ostáva PROVEN; pri PROVEN downgrade sa ČISTIA (repair
// mohol PROVEN zrušiť). Návrat true = report padol na nižší status — volajúci
// podľa toho loguje (log mená a event polia ostávajú na call site).
func ApplySurvivorVerdictToReport(report *FinalReport, verdict SurvivorVerdict) bool {
	if report == nil || !verdict.HasLifecycle {
		return false
	}
	changed := false
	switch report.RootCause.Status {
	case StatusProven:
		if verdict.Status != StatusProven {
			report.DecisiveEvidenceIDs = []string{}
			// review finding (AK-4): downgrade ide cez jediný helper (status +
			// confidence penalty + verdict_reason); segment skladá
			// survivorVerdictSegment — jediná kompozícia textu (review finding).
			// review finding: keď zúženie spôsobil verifier failure, dôvod
			// penalizácie musí pomenovať verifikátora (nie aritmetiku).
			changed = DowngradeRootCause(report, verdict.Status,
				downgradePenaltyReason("PROVEN", verdict),
				survivorVerdictSegment(verdict))
			break
		}
		report.DecisiveEvidenceIDs = verdict.DecisiveEvidenceIDs
	case StatusUnproven:
		changed = applyUnprovenVerdict(report, verdict)
	case StatusPotentialCandidate:
		// review finding: kandidát smie len klesnúť (UNPROVEN/ELIMINATED_ALL/
		// UNRESOLVED); PROVEN by bol povýšenie — odmietnuté (rank-rise refused).
		if rootCauseStatusRank(verdict.Status) < rootCauseStatusRank(StatusPotentialCandidate) {
			changed = DowngradeRootCause(report, verdict.Status,
				downgradePenaltyReason("POTENTIAL_CANDIDATE", verdict),
				survivorVerdictDowngradeSegment("POTENTIAL_CANDIDATE", verdict))
		}
	}
	applyPotentialRivals(report, verdict)
	return changed
}

// applyUnprovenVerdict — review finding: UNPROVEN-declared report smie
// prejsť na POTENTIAL_CANDIDATE výhradne cez RefineRootCause (rozpoznanie, bez
// confidence penalty) alebo klesnúť na UNRESOLVED (pôvodná #263 cesta).
func applyUnprovenVerdict(report *FinalReport, verdict SurvivorVerdict) bool {
	switch verdict.Status {
	case StatusPotentialCandidate:
		// Refine nie je downgrade — návrat false (volajúci rozlíši refine
		// porovnaním statusu pred/po; log event má adaptér).
		RefineRootCause(report, fmt.Sprintf(
			"potential candidate: single supported candidate with unrefuted rival(s) (reason=%s)", verdict.Reason))
		return false
	case StatusUnresolved:
		segment := fmt.Sprintf("survivor arithmetic: no effective survivor after elimination repair, UNPROVEN downgraded to UNRESOLVED (reason=%s)", verdict.Reason)
		if verdict.VerifierDowngrade {
			// review finding: verifier failure na kľúčovom claime je príčina.
			segment = verifierDowngradeSegment("UNPROVEN", verdict)
		} else if verdict.QuoteSupportDowngrade {
			// review finding: deterministický quote-support flag je príčina.
			segment = quoteSupportDowngradeSegment("UNPROVEN", verdict)
		}
		return DowngradeRootCause(report, StatusUnresolved,
			downgradePenaltyReason("UNPROVEN", verdict), segment)
	}
	return false
}

// applyPotentialRivals — review finding: rivals payload existuje VÝHRADNE
// na POTENTIAL_CANDIDATE reporte; každý iný stav ho čistí (nil → kľúč chýba).
func applyPotentialRivals(report *FinalReport, verdict SurvivorVerdict) {
	if report.RootCause.Status == StatusPotentialCandidate {
		// Prázdny verdict payload (napr. odmietnuté povýšenie PC→PROVEN)
		// nesmie vymazať už zapísané rivals — payload patrí stavu reportu.
		if len(verdict.Rivals) > 0 {
			report.PotentialRivals = verdict.Rivals
		}
		return
	}
	report.PotentialRivals = nil
}

// survivorVerdictSegment — review finding: jediná kompozícia verdict_reason
// segmentu pre survivor downgrade. Reason marker je vždy neprázdny
// (resolveSurvivorStatus kontrakt: každá vetva nesie strojový kód), takže
// segment nikdy neostane bez neho.
func survivorVerdictSegment(verdict SurvivorVerdict) string {
	return survivorVerdictDowngradeSegment("PROVEN", verdict)
}

// survivorVerdictDowngradeSegment — review finding: rovnaký segment pre
// downgrade z ľubovoľného deklarovaného statusu (PROVEN alebo
// POTENTIAL_CANDIDATE) — jediná kompozícia textu. review finding: ak
// zúženie spôsobil verifier failure, segment pomenúva verifikátora. review finding
// ak ho spôsobil quote_does_not_support flag, segment pomenúva
// deterministický quote-support check.
func survivorVerdictDowngradeSegment(from string, verdict SurvivorVerdict) string {
	if verdict.VerifierDowngrade {
		return verifierDowngradeSegment(from, verdict)
	}
	if verdict.QuoteSupportDowngrade {
		return quoteSupportDowngradeSegment(from, verdict)
	}
	if verdict.UnverifiedRivalDowngrade {
		return unverifiedRivalDowngradeSegment(from, verdict)
	}
	return fmt.Sprintf("survivor arithmetic: %d effective survivor(s) (%d repaired elimination(s)), %s downgraded to %s (reason=%s)",
		verdict.EffectiveSurvivors, verdict.RepairedEliminations, from, verdict.Status, verdict.Reason)
}

// verifierDowngradeSegment — review finding: verdict_reason segment, ktorý
// pomenúva verifikátora ako PRÍČINU zúženia (bunka (4) kvórum tabuľky
// nemutovala status — tento segment je forenzný dôkaz, prečo PROVEN padol).
// Coexistuje s quorum disagreement segmentom, ktorý zapísala bunka (4).
func verifierDowngradeSegment(from string, verdict SurvivorVerdict) string {
	return fmt.Sprintf("verifier downgrade: %s→%s (reason=%s, verifier failures on key claim)",
		from, verdict.Status, verdict.Reason)
}

// quoteSupportDowngradeSegment — review finding: verdict_reason segment
// ktorý pomenúva deterministický quote-support check ako PRÍČINU zúženia
// (claim s quote_does_not_support flagom = UNVERIFIED rola; paralela #267
// verifier segmentu, ale bez LLM verifikátora).
func quoteSupportDowngradeSegment(from string, verdict SurvivorVerdict) string {
	return fmt.Sprintf("quote-support downgrade: %s→%s (claim quote does not support claim text; reason=%s)",
		from, verdict.Status, verdict.Reason)
}

// unverifiedRivalDowngradeSegment —: verdict_reason segment, ktorý
// pomenúva backed-but-unverified protidôkaz eliminovaného rivala ako PRÍČINU
// zúženia (držiteľ je overený, rival má podložený ale neverifikovaný counter).
func unverifiedRivalDowngradeSegment(from string, verdict SurvivorVerdict) string {
	return fmt.Sprintf("unverified rival counter: %s→%s (eliminated rival counter-claim not verified; reason=%s)",
		from, verdict.Status, verdict.Reason)
}

// downgradePenaltyReason — review finding: confidence_reason segment
// downgrade helperu. review finding: verifier-caused downgrade ho musí
// pomenovať (kalibrácia nesmie tvrdiť "survivor aritmetika", keď rozhodol
// verifikátor). review finding: quote-support-caused downgrade pomenúva
// deterministický check.
func downgradePenaltyReason(from string, verdict SurvivorVerdict) string {
	if verdict.VerifierDowngrade {
		return fmt.Sprintf("downgrade: %s→%s (verifier)", from, verdict.Status)
	}
	if verdict.QuoteSupportDowngrade {
		return fmt.Sprintf("downgrade: %s→%s (quote-support)", from, verdict.Status)
	}
	if verdict.UnverifiedRivalDowngrade {
		return fmt.Sprintf("downgrade: %s→%s (unverified rival counter)", from, verdict.Status)
	}
	return fmt.Sprintf("downgrade: %s→%s (survivor aritmetika)", from, verdict.Status)
}

// normalizedHypothesisStatus — case-insensitive normalizácia hypothesis.status
// pre Q7 aritmetiku (model môže poslať "Active"/" eliminated "; #209 vzor).
func normalizedHypothesisStatus(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// IsSurvivingHypothesisStatus — true pre statusy, ktoré Q7 aritmetika počíta
// medzi survivorov (survived/active/proven, case-insensitive). EXPORTOVANÉ
// (pattern): D12 gate v citation balíku musí pokrývať práve
// hypotheses[].evidence_ids surviving hypotéz a nesmie mať vlastný (divergujúci)
// výklad survivor slovníka — jediný zdroj definície zostáva tu.
func IsSurvivingHypothesisStatus(status string) bool {
	switch normalizedHypothesisStatus(status) {
	case hypothesisStatusSurvived, StatusActive, StatusProven:
		return true
	}
	return false
}

// IsEliminatedHypothesisStatus — true pre eliminated status (case-insensitive).
// EXPORTOVANÉ pre D12 gate: eliminated_by eliminated hypotéz je vstup Q7/B8
// repair passu (gate-verified protidôkaz), kým jej evidence_ids D12 nekryje
// (eliminovaná hypotéza nie je survivor).
func IsEliminatedHypothesisStatus(status string) bool {
	return normalizedHypothesisStatus(status) == hypothesisStatusEliminated
}

// IsEliminationBacked — eliminácia nesie ≥1 OVERENÝ protidôkaz. Ak model
// eliminated_by NAplnil, je deklarácia autoritatívna: neoverená deklarácia sa
// NEzachraňuje fallbackom (inak by šlo gate obísť odkazom na fantómové ID).
// Prázdny eliminated_by = NIČ DECLAROVANÉ → eliminácia je NEPODLOŽENÁ (RC-F,
// review finding, §E2.7). Legacy fallback na evidence_ids sa ZRUŠIL
// pre status eliminated: prijal hocijaký overený záznam, teda aj pozitívny
// dôkaz, ktorý protidôkazom nie je (probe `backed=true`; live inv 5f37ee6e H2).
// Prázdne ID sa nikdy nepovažuje za overené.
//
// #204 rezíduum 1a (invariant I1) + review finding: kandidát na protidôkaz
// musí byť vo verified AJ MIMO absence množiny — POKIAĽ nie je v množine
// konkluzívnej absencie (falsifies_existence / closed_world). Klasifikáciu
// robí cmd adaptér (agentloop nesmie importovať citation) a dodáva obe
// množiny; bez nich (nil/nil) sa aplikuje len verified filter (absence filter
// nemá čo vylúčiť).
//
// review finding: seed/meta ID (seeds) nepodloží elimináciu ani keď je
// overené a konkluzívne — pred-seednutý kontext nie je protidôkaz. Vylučuje sa
// LEN meta/seed typ; verified absencia (review finding AK-7) ostáva platné podloženie
// nil seeds = pôvodné správanie.
//
// EXPORTOVANÉ (S3.6): cmd adaptér má mať PRESNE tú istú definíciu
// backingu ako survivor aritmetika — jediný zdroj pravdy (pattern)
// žiadna druhá implementácia v adaptéri (predtým unbackedEliminationIndexes
// nemal legacy fallback → 157 legacy eliminácií sa demovalo na survivorov a
// každý PROVEN report padal na UNPROVEN).
//
// review finding: tento predikát je TENKÝ membership check nad projekciami
// rolovej taxonómie (RoleAbsenceStrong → conclusiveAbsence, RoleAbsenceWeak →
// absence, RoleMeta → seeds); sám nič neklasifikuje.
func IsEliminationBacked(h Hypothesis, verified map[string]bool, absence, conclusiveAbsence, seeds map[string]struct{}) bool {
	if len(h.EliminatedBy) > 0 {
		return anyBackingID(h.EliminatedBy, verified, absence, conclusiveAbsence, seeds)
	}
	// RC-F (review finding, §E2.7): eliminated status BEZ deklarovaného
	// protidôkazu je NEPODLOŽENÝ. Pôvodný legacy fallback (evidence_ids ∩
	// verified) prijal hocijaký overený záznam — aj pozitívny dôkaz, ktorý
	// protidôkazom nie je (probe: `backed=true`; live inv 5f37ee6e H2 prešla
	// takto). Elimináciu bez eliminated_by rieši repair turn (E2): agent dostane
	// jeden štruktúrovaný pokus doplniť konkrétny protidôkaz; bez neho sa
	// hypotéza vráti medzi survivorov (derivačná aritmetika nižšie).
	// Survivor strana (IsSurvivorBacked) sa NEMENÍ — fallback sa ruší LEN pre
	// status eliminated.
	return false
}

// IsSurvivorBacked — survivor nesie ≥1 OVERENÝ dôkaz: aspoň jedno jeho
// evidence_id je vo verified množine (prázdne ID sa nikdy nepovažuje za
// overené). #204-r2 dopĺňa zrkadlovú polovicu k IsEliminationBacked: eliminácia
// potrebuje overený protidôkaz, survivor potrebuje overený dôkaz — bez neho nie
// je kandidát na PROVEN ani UNPROVEN (zero-evidence survivor nesmie vygenerovať
// „cenný nález" #208).
//
// review finding: meta/seed ID (seeds) survivora nepodloží — statement
// nesmie stáť na pred-seednutom kontexte. Filter je LEN kind-based: overená
// absencia survivora podloží ďalej (I2, review finding AK-7), mení sa výlučne
// vylúčenie seed ID; nil seeds = pôvodné správanie. anyVerifiedID ostáva
// kind-agnostický membership helper — filtrovanie seed ID robí tento predikát.
//
// EXPORTOVANÉ (pattern): presne tú istú definíciu musí vidieť cmd
// adaptér aj quality-replay; žiadna druhá implementácia v volajúcich.
//
// review finding: membership check nad projekciami rolovej taxonómie
// (verified os + RoleMeta → seeds); asymetria voči IsEliminationBacked
// (absence survivora podloží, I2) ostáva nezmenená.
func IsSurvivorBacked(h Hypothesis, verified map[string]bool, seeds map[string]struct{}) bool {
	if len(seeds) == 0 {
		return anyVerifiedID(h.EvidenceIDs, verified)
	}
	nonSeed := make([]string, 0, len(h.EvidenceIDs))
	for _, id := range h.EvidenceIDs {
		if _, isSeed := seeds[id]; !isSeed {
			nonSeed = append(nonSeed, id)
		}
	}
	return anyVerifiedID(nonSeed, verified)
}

// anyVerifiedID — true keď aspoň jedno neprázdne ID je vo verified množine.
func anyVerifiedID(ids []string, verified map[string]bool) bool {
	for _, id := range ids {
		if id != "" && verified[id] {
			return true
		}
	}
	return false
}

// anyBackingID — true keď aspoň jedno neprázdne ID je vo verified množine
// A ZÁROVEŇ nie je klasifikované ako NEkonkluzívna absencia (#204 rezíduum 1a
// + review finding). Reálny pozitívny dôkaz podloží vždy; absencia podloží len keď je
// v množine konkluzívnej absencie. Absencia je legitímny overený dôkaz pre
// survivora (I2), ale protidôkazom je len konkluzívna (I1) — preto vlastný
// predikát, anyVerifiedID ostáva bez filtra. review finding: seed/meta ID
// sa vylučuje PRED oboma vetvami — pred-seednutý kontext nie je protidôkaz ani
// vtedy, keď je klasifikovaný ako konkluzívna absencia.
func anyBackingID(ids []string, verified map[string]bool, absence, conclusiveAbsence, seeds map[string]struct{}) bool {
	for _, id := range ids {
		if id == "" || !verified[id] {
			continue
		}
		if _, isSeed := seeds[id]; isSeed {
			continue
		}
		if _, isAbsence := absence[id]; !isAbsence {
			return true
		}
		if _, conclusive := conclusiveAbsence[id]; conclusive {
			return true
		}
	}
	return false
}

// anyPositiveID — review finding: true keď aspoň jedno neprázdne ID je
// overené A NIE je klasifikované ako absencia (pozitívny = overený ne-absence
// dôkaz). Nové pravidlo „survivor musí mať ≥1 pozitívny dôkaz" stojí na tomto
// predikáte; konkluzívna absencia pozitívna NIE je (vyvracia, nepotvrdzuje).
// review finding: seed/meta ID tiež nie je pozitívny dôkaz — pred-seednutý
// kontext nesmie sám uniesť PROVEN.
//
// review finding: tenký membership check nad projekciami rolovej taxonómie
// (RoleSupport/RoleCounter = verified ∧ ∉ absence; RoleMeta → seeds); sám nič
// neklasifikuje.
func anyPositiveID(ids []string, verified map[string]bool, absence, seeds map[string]struct{}) bool {
	for _, id := range ids {
		if id == "" || !verified[id] {
			continue
		}
		if _, isSeed := seeds[id]; isSeed {
			continue
		}
		if _, isAbsence := absence[id]; isAbsence {
			continue
		}
		return true
	}
	return false
}

// anyNonToolErrorPositiveID — review finding: true keď aspoň jedno
// neprázdne ID je overené, NIE je absencia, NIE je seed/meta a NIE je
// tool_error obálka — teda existuje REÁLNY pozitívny dôkaz. Dopĺňa
// anyPositiveID, ktorý tool_error zámerne počíta ako pozitivitu (tool_error
// podloží survivora a nesmie spustiť strict unbacked vetvu): rozdiel medzi
// oboma predikátmi je presne stav „pozitivita je výhradne tool_error", ktorý
// resolveSurvivorStatus capuje na UNPROVEN. Prázdna toolErrors množina robí
// oba predikáty identické (pôvodné správanie pred review finding).
//
// review finding: tenký membership check nad projekciami rolovej taxonómie
// (RoleError → toolErrors, RoleMeta → seeds); sám nič neklasifikuje.
func anyNonToolErrorPositiveID(ids []string, verified map[string]bool, absence, seeds, toolErrors map[string]struct{}) bool {
	for _, id := range ids {
		if id == "" || !verified[id] {
			continue
		}
		if _, isSeed := seeds[id]; isSeed {
			continue
		}
		if _, isAbsence := absence[id]; isAbsence {
			continue
		}
		if _, isToolError := toolErrors[id]; isToolError {
			continue
		}
		return true
	}
	return false
}

// decisiveEvidenceIDs — B9: evidence_ids survivora ∪ overené eliminated_by ID
// podložených eliminácií, sort+unique. Legacy eliminácie (bez eliminated_by)
// neprispievajú ničím — ich podloženie je len kompatibilná stopa, nie
// deklarovaný protidôkaz. #204 rezíduum 1a: absence ID sa z eliminated_by vetvy
// vylučuje rovnako ako v IsEliminationBacked — „decisive" protidôkaz nesmie byť
// tvrdenie o neprítomnosti (survivor vetva zostáva bez filtra, I2). review finding
// seed/meta ID sa neuvádza ako decisive v ŽIADNEJ vetve —
// pred-seednutý kontext nie je rozhodujúci dôkaz.
func decisiveEvidenceIDs(survivorEvidence []string, eliminations []Hypothesis, verified map[string]bool, absence, seeds map[string]struct{}) []string {
	ids := make([]string, 0, len(survivorEvidence))
	for _, id := range survivorEvidence {
		if decisiveSurvivorID(id, seeds) {
			ids = append(ids, id)
		}
	}
	for i := range eliminations {
		for _, id := range eliminations[i].EliminatedBy {
			if decisiveEliminationID(id, verified, absence, seeds) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return []string{}
	}
	return sortedUnique(ids)
}

// decisiveSurvivorID — survivor vetva B9 (S3776 rozklad, review finding)
// ID je spôsobilé ako decisive práve keď je neprázdne a NIE je seed/meta.
// Survivor vetva zámerne NEFILTRUJE verified ani absenciu (I2 — overená
// absencia survivora podloží, pozitivita je riešená inde), presne ako pred
// rozkladom; poradie appendu určuje decisive zoznam, preto predikát mení len
// čitateľnosť, nie výstup.
func decisiveSurvivorID(id string, seeds map[string]struct{}) bool {
	if id == "" {
		return false
	}
	_, isSeed := seeds[id]
	return !isSeed
}

// decisiveEliminationID — eliminated_by vetva B9 (S3776 rozklad, issue
// review finding): spôsobilé práve keď je ID neprázdne, gate-verified, NIE je
// seed/meta a NIE je absencia (#204 rezíduum 1a: „decisive" protidôkaz nesmie
// byť tvrdenie o neprítomnosti). Poradie a výstup zostávajú bajtovo rovnaké
// ako v pôvodnom inline filtri.
func decisiveEliminationID(id string, verified map[string]bool, absence, seeds map[string]struct{}) bool {
	if id == "" || !verified[id] {
		return false
	}
	if _, isSeed := seeds[id]; isSeed {
		return false
	}
	_, isAbsence := absence[id]
	return !isAbsence
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
