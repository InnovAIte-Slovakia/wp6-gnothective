package qualityreplay

import (
	"math/rand"
	"os"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// TestAdjudicationPatterns265 — päť vzorov rozhodnutia adjudikátora, každý
// overený cez produkčný DeriveSurvivorVerdict + ApplySurvivorVerdictToReport
// (žiadna druhá implementácia).
func TestAdjudicationPatterns265(t *testing.T) {
	t.Parallel()
	t.Run("single supporter + open rival → POTENTIAL_CANDIDATE s rivals payloadom", adjudicationPatternSingleSupporter)
	t.Run("absence-only survivor (fb3d8896 pattern) → UNPROVEN no_positive_survivor_support", adjudicationPatternAbsenceOnly)
	t.Run("PROVEN-declared + open rival → POTENTIAL_CANDIDATE downgrade s penalizáciou", adjudicationPatternProvenDowngrade)
	t.Run("multi-supporter → UNPROVEN multiple_supported", adjudicationPatternMultipleSupported)
	t.Run("unverified-claim → UNRESOLVED unverified_claim", adjudicationPatternUnverifiedClaim)
}

// adjudicationPatternSingleSupporter — jeden SUPPORT držiteľ + otvorený rival
// → PC s rivals payloadom; refine bez penalizácie.
func adjudicationPatternSingleSupporter(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{
		{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-support"}},
		{ID: "H2", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-unverified"}},
	}
	verdict := agentloop.DeriveSurvivorVerdict(hyps, map[string]bool{"ev-support": true}, nil, nil, nil, nil, nil)
	if verdict.Status != agentloop.StatusPotentialCandidate || verdict.Reason != agentloop.ReasonPotentialCandidate {
		t.Fatalf("status/reason=%q/%q, čakám PC/potential_candidate", verdict.Status, verdict.Reason)
	}
	if len(verdict.Rivals) != 1 || verdict.Rivals[0].HypothesisID != "H2" ||
		verdict.Rivals[0].MissingRole != agentloop.PotentialRivalMissingCounter ||
		verdict.Rivals[0].NextStep == "" {
		t.Fatalf("rivals=%+v, čakám H2/missing counter/next_step", verdict.Rivals)
	}
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Confidence: 0.9}}
	agentloop.ApplySurvivorVerdictToReport(&rep, verdict)
	if rep.RootCause.Status != agentloop.StatusPotentialCandidate || len(rep.PotentialRivals) != 1 {
		t.Fatalf("report status=%q rivals=%+v", rep.RootCause.Status, rep.PotentialRivals)
	}
	if rep.ConfidenceAdjusted || rep.RootCause.Confidence != 0.9 {
		t.Fatalf("refine nesmie penalizovať confidence: %v adjusted=%v", rep.RootCause.Confidence, rep.ConfidenceAdjusted)
	}
}

// adjudicationPatternAbsenceOnly — fb3d8896 vzor: survivor podložený len
// absenciou → UNPROVEN no_positive_survivor_support.
func adjudicationPatternAbsenceOnly(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{{ID: "H1", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-absence"}}}
	verdict := agentloop.DeriveSurvivorVerdict(hyps, map[string]bool{"ev-absence": true}, nil,
		map[string]struct{}{"ev-absence": {}}, nil, nil, nil)
	if verdict.Status != agentloop.StatusUnproven || verdict.Reason != agentloop.ReasonNoPositiveSurvivorSupport {
		t.Fatalf("status/reason=%q/%q, čakám UNPROVEN/no_positive_survivor_support", verdict.Status, verdict.Reason)
	}
}

// adjudicationPatternProvenDowngrade — PROVEN-declared + otvorený rival → PC
// downgrade s confidence penalty a rivals payloadom.
func adjudicationPatternProvenDowngrade(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{
		{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-support"}},
		{ID: "H2", Status: agentloop.StatusActive},
	}
	verdict := agentloop.DeriveSurvivorVerdict(hyps, map[string]bool{"ev-support": true}, nil, nil, nil, nil, nil)
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9}}
	if !agentloop.ApplySurvivorVerdictToReport(&rep, verdict) {
		t.Fatal("PROVEN→PC musí byť downgrade (návrat true)")
	}
	if rep.RootCause.Status != agentloop.StatusPotentialCandidate || !rep.ConfidenceAdjusted {
		t.Fatalf("status=%q adjusted=%v, čakám PC + penalizáciu", rep.RootCause.Status, rep.ConfidenceAdjusted)
	}
	if len(rep.PotentialRivals) != 1 {
		t.Fatalf("rivals=%+v, čakám payload aj pri downgrade", rep.PotentialRivals)
	}
}

// adjudicationPatternMultipleSupported — dvaja SUPPORT držitelia → UNPROVEN
// multiple_supported.
func adjudicationPatternMultipleSupported(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{
		{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-1"}},
		{ID: "H2", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-2"}},
	}
	verdict := agentloop.DeriveSurvivorVerdict(hyps, map[string]bool{"ev-1": true, "ev-2": true}, nil, nil, nil, nil, nil)
	if verdict.Status != agentloop.StatusUnproven || verdict.Reason != agentloop.ReasonMultipleSupported {
		t.Fatalf("status/reason=%q/%q, čakám UNPROVEN/multiple_supported", verdict.Status, verdict.Reason)
	}
}

// adjudicationPatternUnverifiedClaim — jediný SUPPORT držiteľ s neverifikovanou
// citáciou → UNRESOLVED unverified_claim.
func adjudicationPatternUnverifiedClaim(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-support", "ev-ghost"}}}
	verdict := agentloop.DeriveSurvivorVerdict(hyps, map[string]bool{"ev-support": true}, nil, nil, nil, nil, nil)
	if verdict.Status != agentloop.StatusUnresolved || verdict.Reason != agentloop.ReasonUnverifiedClaim {
		t.Fatalf("status/reason=%q/%q, čakám UNRESOLVED/unverified_claim", verdict.Status, verdict.Reason)
	}
}

// verifierBindingFixture — PROVEN-declared report: jeden SUPPORT držiteľ
// (ev-key) + vyvrátený rival (COUNTER ev-counter) = R3 PROVEN bez failures.
func verifierBindingFixture() ([]agentloop.Hypothesis, map[string]bool) {
	hyps := []agentloop.Hypothesis{
		{ID: "H-key", Text: "koreň je timeout", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-key", "ev-key-2"}},
		{ID: "H-rival", Text: "rival", Status: "ELIMINATED", EliminatedBy: []string{"ev-counter"}},
	}
	verified := map[string]bool{"ev-key": true, "ev-key-2": true, "ev-counter": true}
	return hyps, verified
}

// verifierBindingClaims — claimy tak, ako ich videl verifier (claim 0 = kľúčový
// claim držiteľa, claim 1 = cudzí claim).
func verifierBindingClaims() []agentloop.Claim {
	return []agentloop.Claim{
		{Text: "timeout na hoste X", EvidenceIDs: []string{"ev-key", "ev-key-2"}},
		{Text: "cudzí claim", EvidenceIDs: []string{"ev-foreign"}},
	}
}

// TestAdjudicationPatterns267 — štyri vzory zúženia verifierom, každý cez
// produkčný DeriveSurvivorVerdictWithVerifierFailures +
// ApplySurvivorVerdictToReport (žiadna druhá implementácia).
func TestAdjudicationPatterns267(t *testing.T) {
	t.Parallel()
	t.Run("f6ca4b61 vzor: statement failure na PROVEN reporte → UNRESOLVED + verifier segment", adjudicationVerifierPatternStatementKeyClaim)
	t.Run("claim-scoped failure na kľúčovom claime → UNRESOLVED unverified_claim", adjudicationVerifierPatternClaimScoped)
	t.Run("kľúčový failure + otvorený rival → POTENTIAL_CANDIDATE s rivals payloadom", adjudicationVerifierPatternOpenRival)
	t.Run("cudzí failure → verdikt bez zmeny (zero-diff #265 sémantika)", adjudicationVerifierPatternForeignNoChange)
}

// adjudicationVerifierPatternStatementKeyClaim — f6ca4b61 vzor: PROVEN-declared
// report, verifier failure kind statement_fact_not_in_evidence (root-cause
// báza pretne držiteľa) → status NIE PROVEN, verdict_reason pomenúva
// verifikátora, Degraded/UnverifiedClaims ostávajú (review-queue metadata).
func adjudicationVerifierPatternStatementKeyClaim(t *testing.T) {
	t.Parallel()
	hyps, verified := verifierBindingFixture()
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   verified,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures: []agentloop.VerifierCitationFailure{{
				ClaimIndex: 0, EvidenceID: "", Kind: "statement_fact_not_in_evidence", Quote: "",
			}},
			Claims:               verifierBindingClaims(),
			RootCauseEvidenceIDs: []string{"ev-key", "ev-key-2"},
		},
	})
	if verdict.Status != agentloop.StatusUnresolved || verdict.Reason != agentloop.ReasonUnverifiedClaim {
		t.Fatalf("status/reason=%q/%q, čakám UNRESOLVED/unverified_claim", verdict.Status, verdict.Reason)
	}
	if !verdict.VerifierDowngrade {
		t.Fatal("VerifierDowngrade musí byť true (príčina = verifikátor)")
	}
	rep := agentloop.FinalReport{
		RootCause:        agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9},
		VerifierVerdict:  agentloop.VerifierVerdictDegraded,
		Degraded:         true,
		DegradedKind:     agentloop.DegradedKindVerifierDegraded,
		UnverifiedClaims: true,
		VerdictReason:    "quorum disagreement: degraded (citation failures)",
	}
	if !agentloop.ApplySurvivorVerdictToReport(&rep, verdict) {
		t.Fatal("PROVEN→UNRESOLVED sa musí aplikovať")
	}
	if rep.RootCause.Status == agentloop.StatusProven {
		t.Fatal("AK #267: report nesmie ostať PROVEN s verifier failure na kľúčovom claime")
	}
	if !strings.Contains(rep.VerdictReason, "verifier downgrade: PROVEN→UNRESOLVED") {
		t.Fatalf("verdict_reason=%q nepomenúva verifikátora", rep.VerdictReason)
	}
	if !strings.Contains(rep.VerdictReason, "quorum disagreement:") {
		t.Fatalf("verdict_reason=%q stratil quorum disagreement segment", rep.VerdictReason)
	}
	if !rep.Degraded || !rep.UnverifiedClaims || rep.VerifierVerdict != agentloop.VerifierVerdictDegraded {
		t.Fatalf("review-queue metadata sa nesmie meniť: degraded=%v unverified=%v verdict=%q",
			rep.Degraded, rep.UnverifiedClaims, rep.VerifierVerdict)
	}
}

// adjudicationVerifierPatternClaimScoped — failure nesie evidence_id kľúčového
// claimu (claim-scoped mapovanie) → držiteľ neverifikovaný, R6.
func adjudicationVerifierPatternClaimScoped(t *testing.T) {
	t.Parallel()
	hyps, verified := verifierBindingFixture()
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   verified,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures: []agentloop.VerifierCitationFailure{{
				ClaimIndex: 0, EvidenceID: "ev-key", Kind: "quote_does_not_support", Quote: "timeout",
			}},
			Claims: verifierBindingClaims(),
		},
	})
	if verdict.Status != agentloop.StatusUnresolved || verdict.Reason != agentloop.ReasonUnverifiedClaim {
		t.Fatalf("status/reason=%q/%q, čakám UNRESOLVED/unverified_claim", verdict.Status, verdict.Reason)
	}
}

// adjudicationVerifierPatternOpenRival — kľúčový failure + nevyvrátený rival:
// R4 vyhráva (POTENTIAL_CANDIDATE) a rivals payload sa musí dostať na report.
func adjudicationVerifierPatternOpenRival(t *testing.T) {
	t.Parallel()
	hyps := []agentloop.Hypothesis{
		{ID: "H-key", Text: "koreň", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-key"}},
		{ID: "H-rival", Text: "rival", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-ghost"}},
	}
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   map[string]bool{"ev-key": true},
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures: []agentloop.VerifierCitationFailure{{
				ClaimIndex: 0, EvidenceID: "ev-key", Kind: "missing_quote", Quote: "",
			}},
			Claims: []agentloop.Claim{{Text: "koreň", EvidenceIDs: []string{"ev-key"}}},
		},
	})
	if verdict.Status != agentloop.StatusPotentialCandidate || verdict.Reason != agentloop.ReasonPotentialCandidate {
		t.Fatalf("status/reason=%q/%q, čakám PC/potential_candidate", verdict.Status, verdict.Reason)
	}
	if !verdict.VerifierDowngrade || len(verdict.Rivals) != 1 || verdict.Rivals[0].HypothesisID != "H-rival" {
		t.Fatalf("VerifierDowngrade=%v rivals=%+v", verdict.VerifierDowngrade, verdict.Rivals)
	}
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9}}
	if !agentloop.ApplySurvivorVerdictToReport(&rep, verdict) {
		t.Fatal("PROVEN→PC sa musí aplikovať")
	}
	if rep.RootCause.Status != agentloop.StatusPotentialCandidate || len(rep.PotentialRivals) != 1 {
		t.Fatalf("report status=%q rivals=%+v, čakám PC + rivals payload", rep.RootCause.Status, rep.PotentialRivals)
	}
	if !strings.Contains(rep.VerdictReason, "verifier downgrade: PROVEN→POTENTIAL_CANDIDATE") {
		t.Fatalf("verdict_reason=%q nepomenúva verifikátora", rep.VerdictReason)
	}
}

// adjudicationVerifierPatternForeignNoChange — cudzí failure (mimo držiteľa)
// nemení verdikt ani write path: PROVEN ostáva, žiadny segment, žiadna
// penalizácia.
func adjudicationVerifierPatternForeignNoChange(t *testing.T) {
	t.Parallel()
	hyps, verified := verifierBindingFixture()
	verdict := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   verified,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures: []agentloop.VerifierCitationFailure{{
				ClaimIndex: 1, EvidenceID: "ev-foreign", Kind: "missing_quote", Quote: "",
			}},
			Claims:               verifierBindingClaims(),
			RootCauseEvidenceIDs: []string{"ev-key", "ev-key-2"},
		},
	})
	if verdict.Status != agentloop.StatusProven || verdict.Reason != agentloop.ReasonSurvivorArithmeticProven {
		t.Fatalf("status/reason=%q/%q, čakám PROVEN/survivor_arithmetic_proven", verdict.Status, verdict.Reason)
	}
	if verdict.VerifierDowngrade {
		t.Fatal("cudzí failure nesmie nastaviť VerifierDowngrade")
	}
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Confidence: 0.9}}
	if agentloop.ApplySurvivorVerdictToReport(&rep, verdict) {
		t.Fatal("PROVEN→PROVEN nesmie byť downgrade")
	}
	if rep.VerdictReason != "" || rep.ConfidenceAdjusted {
		t.Fatalf("cudzí failure nesmie zapísať dôvod/penalizáciu: %q adjusted=%v", rep.VerdictReason, rep.ConfidenceAdjusted)
	}
}

// verifierBindingStatusRank — lokálna kópia poradia statusov pre property
// invariant (narrowing: výsledok nikdy nesmie byť vyššie než baseline).
func verifierBindingStatusRank(status string) int {
	switch status {
	case agentloop.StatusProven:
		return 4
	case agentloop.StatusPotentialCandidate:
		return 3
	case agentloop.StatusUnproven, agentloop.StatusEliminatedAll:
		return 2
	case agentloop.StatusUnresolved:
		return 1
	}
	return 0
}

// TestVerifierBindingProperty — seeded property loop (fixný seed, 200
// generovaných prípadov): (a) keď baseline (bez failures) je PROVEN a failure
// zasiahne dôkazy držiteľa, výsledok NIKDY nie je PROVEN; (b) cudzí failure
// verdikt nemeni (narrowing + zero-diff sémantika #265).
func TestVerifierBindingProperty(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(20261108))
	provenBaselines := 0
	for i := 0; i < 200; i++ {
		provenBaselines += verifierBindingPropertyIteration(t, rng, i)
	}
	if provenBaselines < 100 {
		t.Fatalf("property loop: len %d/200 PROVEN baseline prípadov — generátor nemá silu overiť invariant", provenBaselines)
	}
	t.Logf("property loop: 200 generovaných prípadov, %d PROVEN baseline (failure na kľúčovom claime → nikdy PROVEN)", provenBaselines)
}

// verifierBindingPropertyIteration — jedno kolo property loopu: (a) kľúčový
// failure nikdy nenechá PROVEN baseline, (b) cudzí failure zachová baseline,
// (c) narrowing (výsledok nikdy vyššie). Vráti 1, keď baseline bol PROVEN.
func verifierBindingPropertyIteration(t *testing.T, rng *rand.Rand, i int) int {
	t.Helper()
	hyps, verified := verifierBindingPropertyCase(rng)
	base := agentloop.DeriveSurvivorVerdict(hyps, verified, nil, nil, nil, nil, nil)
	claims := verifierBindingPropertyClaims(hyps)
	rootCauseIDs := append([]string{}, hyps[0].EvidenceIDs...)
	got := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   verified,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures:             []agentloop.VerifierCitationFailure{verifierBindingPropertyFailure(rng, hyps[0].EvidenceIDs[0])},
			Claims:               claims,
			RootCauseEvidenceIDs: rootCauseIDs,
		},
	})
	proven := 0
	if base.Status == agentloop.StatusProven {
		proven = 1
		if got.Status == agentloop.StatusProven {
			t.Fatalf("iterácia %d: PROVEN baseline + failure na kľúčovom claime nesmie ostať PROVEN (hyps=%+v)", i, hyps)
		}
	}
	foreign := agentloop.DeriveSurvivorVerdictWithVerifierFailures(agentloop.SurvivorVerdictInput{
		Hypotheses: hyps,
		Verified:   verified,
		Verifier: agentloop.AdjudicationVerifierInput{
			Failures: []agentloop.VerifierCitationFailure{{ClaimIndex: 9, EvidenceID: "ev-foreign", Kind: "missing_quote"}},
			Claims:   claims,
		},
	})
	if foreign.Status != base.Status || foreign.Reason != base.Reason {
		t.Fatalf("iterácia %d: cudzí failure zmenil verdikt %q/%q → %q/%q", i, base.Status, base.Reason, foreign.Status, foreign.Reason)
	}
	if verifierBindingStatusRank(got.Status) > verifierBindingStatusRank(base.Status) {
		t.Fatalf("iterácia %d: narrowing porušené %q → %q", i, base.Status, got.Status)
	}
	return proven
}

// verifierBindingPropertyFailure — striedavo claim-scoped / statement-level
// failure na kľúčový dôkaz držiteľa (obe vetvy touch-setu).
func verifierBindingPropertyFailure(rng *rand.Rand, keyEvidence string) agentloop.VerifierCitationFailure {
	if rng.Intn(2) == 0 {
		return agentloop.VerifierCitationFailure{ClaimIndex: 0, EvidenceID: keyEvidence, Kind: "missing_quote"}
	}
	return agentloop.VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "", Kind: "statement_fact_not_in_evidence"}
}

// verifierBindingPropertyCase — generátor: hypotéza 0 je držiteľ s overenými
// dôkazmi; ďalšie hypotézy sú buď vyvrátené (verifikovaný COUNTER), alebo
// nevyvrátené s neoverenými (ghost) dôkazmi. Všetky varianty sú deterministické
// pre fixný seed.
func verifierBindingPropertyCase(rng *rand.Rand) ([]agentloop.Hypothesis, map[string]bool) {
	nEvidence := 1 + rng.Intn(3)
	holderIDs := make([]string, nEvidence)
	verified := make(map[string]bool, nEvidence*3)
	for i := range holderIDs {
		holderIDs[i] = "ev-key-" + string(rune('a'+i))
		verified[holderIDs[i]] = true
	}
	hyps := []agentloop.Hypothesis{{
		ID: "H-key", Text: "koreň", Status: agentloop.StatusProven, EvidenceIDs: holderIDs,
	}}
	extra := rng.Intn(3)
	for i := 0; i < extra; i++ {
		if rng.Intn(2) == 0 {
			counter := "ev-counter-" + string(rune('a'+i))
			verified[counter] = true
			hyps = append(hyps, agentloop.Hypothesis{ID: "H-elim-" + string(rune('a'+i)), Status: "ELIMINATED", EliminatedBy: []string{counter}})
			continue
		}
		hyps = append(hyps, agentloop.Hypothesis{ID: "H-open-" + string(rune('a'+i)), Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-ghost-" + string(rune('a'+i))}})
	}
	return hyps, verified
}

// verifierBindingPropertyClaims — claim 0 nesie dôkazy držiteľa (claim-scoped
// mapovanie failure → touch-set), ostatné claimy sú cudzie.
func verifierBindingPropertyClaims(hyps []agentloop.Hypothesis) []agentloop.Claim {
	return []agentloop.Claim{
		{Text: "kľúčový claim", EvidenceIDs: append([]string{}, hyps[0].EvidenceIDs...)},
		{Text: "cudzí claim", EvidenceIDs: []string{"ev-foreign"}},
	}
}

// ak2CorpusDir — verzovaný korpus (cesta v package).
const ak2CorpusDir = "../../tools/claim-audit/golden"

// currentBehaviorFixtures — 12 reportov, ktorých report.json má ≥2 survivory (probe S2:
// PROVEN → UNPROVEN) + 2 chránené single-survivor reporty, ktoré musia zostať
// PROVEN (AK-1/AK-6 kontroly). Plné UUID (prefix z evidence dokumentu
// resolve-nutý voči corpus/). #204-r2: dva z dvanástich reportov (97d2592a,
// d5960a43) majú po repair passe zero-evidence survivora → survivor backing ich
// drží na UNRESOLVED, nie UNPROVEN (locked strict semantika). #232: a6f52b7d
// nie je chránený PROVEN — PROVEN tu vyplýva z narrowing-only modelu bez
// absence klasifikácie (viď komentár pri fixture a arbitration entry).
// currentBehaviorFixture — jeden korpusový fixture s očakávaným narrow-nutým
// statusom (BEHAVIORÁLNA expectácia aktuálneho modelu, nie pravdivostné
// tvrdenie o verdikte).
type currentBehaviorFixture struct {
	id   string
	want string
}

var currentBehaviorFixtures = []currentBehaviorFixture{
	// 10 flipov PROVEN → UNPROVEN (S2 probe, evidence/s2-survivor-flip-probe.md;
	// všetci efektívni survivori majú overený evidence_id).
	{"03351c8d-7ed1-dbb6-2a47-944e6c17b3cf", agentloop.StatusUnproven},
	{"1522dada-b965-1cba-831d-26e9ea6f6ecd", agentloop.StatusUnproven},
	{"4c023a38-89b9-820f-9a46-cdc81a0d11f3", agentloop.StatusUnproven},
	{"4c705c95-4e19-f638-ece7-df066438821c", agentloop.StatusUnproven},
	{"6a130a36-e7d8-d18d-d7fd-7c8e9f6334ca", agentloop.StatusUnproven},
	{"99b60e4e-f903-3dc3-d7fa-36025cad620b", agentloop.StatusUnproven},
	{"c34c391b-2c48-27ed-4da2-2c6c6c5fc8a4", agentloop.StatusUnproven},
	{"d1f0aa1e-9afd-1578-418c-56be5d140ea3", agentloop.StatusUnproven},
	{"ea34e867-bc49-7c07-de31-ede14226f069", agentloop.StatusUnproven},
	{"f45d845b-20fc-d88b-3d43-6575c2071cb2", agentloop.StatusUnproven},
	// #204-r2 flips UNPROVEN → UNRESOLVED: eliminácia bez elaborátu
	// (evidence_ids=0, eliminated_by=0) sa repairuje na survivora bez dôkazu —
	// unbacked survivor nesmie držať UNPROVEN (zero-evidence residual, note 7500).
	// review finding (#265) re-pin: adjudikátor R5 (≥2 SUPPORT držitelia) má prednosť
	// pred legacy unbacked vetvou — verdikt je UNPROVEN multiple_supported, takže
	// declared UNPROVEN ostáva UNPROVEN (laterálny rank; žiadny downgrade).
	{"97d2592a-d71f-7f01-fa81-5d79b2ec0fd8", agentloop.StatusUnproven},
	{"d5960a43-f350-bfd2-1ca8-af3e3606420a", agentloop.StatusUnproven},
	// známy false positive držaný ako behaviorálny guard; arbitráž: true_proven=false (814e83c8).
	// RC-F (review finding, §E2.7): jeho PROVEN stál výhradne na
	// odstránenom legacy fallbacke (obe eliminácie bez eliminated_by, evidence_ids
	// overené) — narrowing model ho preto vracia na UNPROVEN, čo je v súlade
	// s arbitrážou (false positive nemá byť PROVEN). Marker string vyššie ostáva
	// (pin TestMarkersMatchArbitrationData).
	// review finding (#265) re-pin: R4 — práve jeden SUPPORT držiteľ + repairovaní
	// rivali bez COUNTER protidôkazu → POTENTIAL_CANDIDATE (rozpoznaný kandidát,
	// stále nie PROVEN — arbitráž ostáva v platnosti).
	{"814e83c8-707f-e2ca-cb80-288f8dca3842", agentloop.StatusPotentialCandidate},
	// a6f52b7d: arbitrovaný verdikt (#232) je true_proven=false. Pred RC-F
	// v tomto modeli vychádza PROVEN (absence=nil) — po RC-F, ktorý
	// zrušil legacy fallback, padá aj tu na UNPROVEN: rovnaký smer ako
	// autoritatívny runtime mirror (runtime_partition_ak_test.go).
	// review finding (#265) re-pin: R4 → POTENTIAL_CANDIDATE (jeden podložený kandidát
	// nevyvrátený rival; nikdy PROVEN).
	{"a6f52b7d-b65d-a9c2-2517-2aa093450990", agentloop.StatusPotentialCandidate},
}

// TestAK2SurvivorFlipCorpus — Q7/B8 survivor aritmetika nad reálnym korpusom:
// každý flip musí po zúžujúcom gate (rovnaké pravidlo ako applySurvivorVerdict)
// skončiť UNPROVEN (11 vrátane RC-F 814e83c8) alebo UNRESOLVED (2 zero-evidence
// repairovaní survivori, #204-r2); chránený zostáva a6f52b7d (PROVEN v tomto
// narrowing modeli bez absence klasifikácie) — RC-F ho však zbavil fallbacku,
// takže aj on padá na UNPROVEN.
func TestAK2SurvivorFlipCorpus(t *testing.T) {
	if _, err := os.Stat(ak2CorpusDir); err != nil {
		t.Skipf("korpus %s nie je dostupný (%v) — AK-2 corpus test preskočený", ak2CorpusDir, err)
	}
	corpus, err := LoadCorpus(ak2CorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	byID := make(map[string]Investigation, len(corpus.Investigations))
	for _, inv := range corpus.Investigations {
		byID[inv.InvestigationID] = inv
	}
	for _, tc := range currentBehaviorFixtures {
		currentBehaviorAssertFixture(t, byID, tc)
	}
}

// currentBehaviorAssertFixture — jeden fixture (Sonar S3776: kognitívna
// komplexita testu aj helpera ≤15; fixture zoznam ostáva jediným zdrojom
// očakávaní aktuálneho modelu).
func currentBehaviorAssertFixture(t *testing.T, byID map[string]Investigation, tc currentBehaviorFixture) {
	t.Helper()
	inv, ok := byID[tc.id]
	if !ok {
		t.Fatalf("%s: investigácia chýba v korpuse (fixture drift)", tc.id)
	}
	if inv.Report == nil {
		t.Fatalf("%s: report chýba (fixture drift)", tc.id)
	}
	// #204 rezíduum 1a: absence=nil je ZÁMER — tento test zrkadlí in-loop
	// `known` okno (loop.applySurvivorVerdict), kde absence klasifikácia
	// neexistuje (agentloop nesmie importovať citation); autoritatívne zúženie
	// s absence množinou meria runtime_partition_ak_test.go.
	// review finding: seeds=nil je ZÁMER — tento test zrkadlí in-loop
	// `known` okno (loop.applySurvivorVerdict), ktoré podľa D5 posiela nil
	// absence AJ seeds (agentloop nesmie importovať citation/store); seed-aware
	// autoritatívne zúženie meria runtime_partition_ak_test.go cez
	// akRuntimeSeeds (rovnaký adaptér mirror ako produkcia).
	verdict := agentloop.DeriveSurvivorVerdict(inv.Report.Final.Hypotheses, ak2VerifiedIDs(inv), nil, nil, nil, nil, nil)
	if !verdict.HasLifecycle {
		t.Fatalf("%s: HasLifecycle=false, čakám hypotézový lifecycle", tc.id)
	}
	if got := ak2Narrow(inv.Report.Final.RootCause.Status, verdict); got != tc.want {
		// Errorf (nie Fatalf): fixture drift sa hlási pre VŠETKY zmenené piny
		// v jednom behu — re-pin je potom jeden auditovateľný krok.
		t.Errorf("%s: narrowed=%q (derived=%q survivors=%d repaired=%d), čakám %q",
			tc.id, got, verdict.Status, verdict.EffectiveSurvivors, verdict.RepairedEliminations, tc.want)
	}
}

// ak2VerifiedIDs — overená množina = evidence ID investigácie (nechýba: ""
// ID sa nepočíta; zrkadlí cmd adaptérové gateVerifiedEvidenceIDs).
func ak2VerifiedIDs(inv Investigation) map[string]bool {
	verified := make(map[string]bool, len(inv.Evidence))
	for _, ev := range inv.Evidence {
		if ev.ID != "" {
			verified[ev.ID] = true
		}
	}
	return verified
}

// ak2Narrow — narrowing-only pravidlo applySurvivorVerdict (agentloop):
// modelom deklarovaný PROVEN sa nahradí odvodeným statusom; UNPROVEN padá na
// UNRESOLVED len keď odvodený je UNRESOLVED; inak bez zmeny (nikdy upgrade).
func ak2Narrow(declared string, verdict agentloop.SurvivorVerdict) string {
	// review finding: narrowing nie je druhý výklad — použije ten istý
	// produkčný write-path helper ako adaptér (refine UNPROVEN→PC, rank
	// odmietnutia, laterálne zápisy).
	rep := agentloop.FinalReport{RootCause: agentloop.RootCause{Status: declared}}
	agentloop.ApplySurvivorVerdictToReport(&rep, verdict)
	return rep.RootCause.Status
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
