package agentloop

// review finding — adjudikátor: elimination_reason grounding a
// quote_does_not_support sú ZÁVÄZNÉ pre verdikt.
//
// Kotvy:
//   - AK: pre ľubovoľný report, kde elimination_reason nie je podložený
//     eliminated_by dôkazom, verdikt NIKDY nie je PROVEN (property test nižšie
//     + ApplySurvivorVerdictToReport na deklarovanom PROVEN reporte),
//   - ne-groundovaná eliminácia nemá COUNTER/ABSENCE_STRONG rolu ani globálnu
//     COUNTER pozíciu → jej hypotéza je nevyvrátiteľný (UNVERIFIED) rival,
//   - R1 legacy fallback nesmie vrátiť PROVEN, keď report nesie ne-groundovaný
//     elimináciu (guard vetva — inak by rola mimo rolovej tabuľky obišla AK),
//   - quote_does_not_support failure na claime držiteľa = UNVERIFIED rola →
//     blokuje PROVEN rovnako ako verifier failure (#267), ale príčina je
//     pomenovaná deterministickým checkom (QuoteSupportDowngrade), nie
//     verifikátorom,
//   - cudzí/rival-only quote failure verdikt nemení (#265 sémantika).

import (
	"math/rand"
	"testing"
)

// er85NoAbsence — prázdne klasifikačné množiny (rovnaký helper tvar ako
// TestAdjudicateVerifierFailuresBinding).
func er85NoAbsence() (map[string]struct{}, map[string]struct{}, map[string]struct{}, map[string]struct{}) {
	return nil, nil, nil, nil
}

// er85Derive — spoločné volanie s adjudication bundle.
func er85Derive(hyps []Hypothesis, verified map[string]bool, in AdjudicationVerifierInput) SurvivorVerdict {
	absence, conclusive, seeds, toolErrors := er85NoAbsence()
	return DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses:        hyps,
		Verified:          verified,
		Absence:           absence,
		ConclusiveAbsence: conclusive,
		Seeds:             seeds,
		ToolErrors:        toolErrors,
		Verifier:          in,
	})
}

// TestAdjudicateUngroundedElimination — rola ne-groundované eliminácie: žiadny
// COUNTER, žiadna globálna COUNTER pozícia, R1 legacy guard.
func TestAdjudicateUngroundedElimination(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		hyps       []Hypothesis
		verify     []string
		absence    []string
		conclusive []string
		ungrounded []int
		wantStatus string
		wantReason string
	}{
		{
			name: "kontrola: grounded eliminácia + jediný SUPPORT → PROVEN",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}, EliminationReason: "0 series for metric x"},
			},
			verify:     []string{"ev-1", "ev-2"},
			wantStatus: StatusProven,
			wantReason: ReasonSurvivorArithmeticProven,
		},
		{
			name: "ne-groundovaný rival → nevyvrátený rival, POTENTIAL_CANDIDATE (nikdy PROVEN)",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}, EliminationReason: "unrelated prose"},
			},
			verify:     []string{"ev-1", "ev-2"},
			ungrounded: []int{1},
			wantStatus: StatusPotentialCandidate,
			wantReason: ReasonPotentialCandidate,
		},
		{
			name: "ne-groundovaná eliminácia s konkluzívnou absenciou → ABSENCE_STRONG rola tiež padá",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-abs"}, EliminationReason: "unrelated prose"},
			},
			verify:     []string{"ev-1", "ev-abs"},
			absence:    []string{"ev-abs"},
			conclusive: []string{"ev-abs"},
			ungrounded: []int{1},
			wantStatus: StatusPotentialCandidate,
			wantReason: ReasonPotentialCandidate,
		},
		{
			name: "R2 neplatí: všetky vyvrátené okrem ne-groundovaný → nie ELIMINATED_ALL",
			hyps: []Hypothesis{
				{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}, EliminationReason: "unrelated prose"},
			},
			verify:     []string{"ev-1", "ev-2"},
			ungrounded: []int{1},
			wantStatus: StatusUnresolved,
			wantReason: ReasonNoEffectiveSurvivors,
		},
		{
			name: "R1 legacy guard: legacy by dal PROVEN, ne-groundovaná eliminácia ho nesmie vydať",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}},
				{ID: "H3", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}, EliminationReason: "unrelated prose"},
			},
			verify:     []string{"ev-1", "ev-2"},
			ungrounded: []int{2},
			wantStatus: StatusUnresolved,
			wantReason: ReasonUnverifiedClaim,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := er85Derive(tc.hyps, verifiedSet(tc.verify...), AdjudicationVerifierInput{
				UngroundedEliminations: tc.ungrounded,
			})
			if got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("status=%q reason=%q, čakám %q/%q", got.Status, got.Reason, tc.wantStatus, tc.wantReason)
			}
			if got.Status == StatusProven && len(tc.ungrounded) > 0 {
				t.Fatal("AK #270: ne-groundovaný elimination_reason nikdy nesmie vydať PROVEN")
			}
		})
	}
}

// TestAdjudicateQuoteSupportBinding — quote_does_not_support ako UNVERIFIED
// rola (paralela #267): holder/statement/rival-only/cudzí claim.
func TestAdjudicateQuoteSupportBinding(t *testing.T) {
	t.Parallel()
	refutedHyps := func() []Hypothesis {
		return []Hypothesis{
			{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1", "ev-2"}},
			{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-c"}},
		}
	}
	openHyps := func() []Hypothesis {
		return []Hypothesis{
			{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1", "ev-2"}},
			{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-ghost"}},
		}
	}
	claims := []Claim{
		{Text: "c0", EvidenceIDs: []string{"ev-1", "ev-2"}},
		{Text: "c1", EvidenceIDs: []string{"ev-c"}},
		{Text: "c2", DerivedFrom: []string{"ev-2"}},
	}
	verified := verifiedSet("ev-1", "ev-2", "ev-c")
	quote := func(failures ...VerifierCitationFailure) AdjudicationVerifierInput {
		return AdjudicationVerifierInput{QuoteSupportFailures: failures, Claims: claims}
	}
	holderFailure := VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "ev-1", Kind: "quote_does_not_support", Quote: "x"}
	rivalFailure := VerifierCitationFailure{ClaimIndex: 1, EvidenceID: "ev-c", Kind: "quote_does_not_support", Quote: "y"}
	derivedFailure := VerifierCitationFailure{ClaimIndex: 2, EvidenceID: "ev-2", Kind: "quote_does_not_support", Quote: "z"}

	cases := []struct {
		name         string
		hyps         []Hypothesis
		in           AdjudicationVerifierInput
		wantStatus   string
		wantReason   string
		wantQuoteDow bool
	}{
		{name: "bez flagov → PROVEN", hyps: refutedHyps(), in: quote(), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "flag na claime držiteľa → UNRESOLVED unverified_claim", hyps: refutedHyps(), in: quote(holderFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantQuoteDow: true},
		{name: "derived_from claim držiteľa → UNRESOLVED unverified_claim", hyps: refutedHyps(), in: quote(derivedFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantQuoteDow: true},
		{name: "rival-only flag → #265 sémantika (PROVEN)", hyps: refutedHyps(), in: quote(rivalFailure), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "flag + otvorený rival → POTENTIAL_CANDIDATE s quote-support príčinou", hyps: openHyps(), in: quote(holderFailure), wantStatus: StatusPotentialCandidate, wantReason: ReasonPotentialCandidate, wantQuoteDow: true},
		{name: "flag bez otvoreného rivala je jediná príčina (nie verifier)", hyps: refutedHyps(), in: quote(holderFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantQuoteDow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := er85Derive(tc.hyps, verified, tc.in)
			if got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("status=%q reason=%q, čakám %q/%q", got.Status, got.Reason, tc.wantStatus, tc.wantReason)
			}
			if got.QuoteSupportDowngrade != tc.wantQuoteDow {
				t.Fatalf("QuoteSupportDowngrade=%v, čakám %v", got.QuoteSupportDowngrade, tc.wantQuoteDow)
			}
			if tc.wantQuoteDow && got.VerifierDowngrade {
				t.Fatal("quote-support príčina nesmie byť označená ako verifier downgrade")
			}
			if tc.wantQuoteDow && got.Status == StatusProven {
				t.Fatal("AK #270: quote_does_not_support na kľúčovom claime nesmie vydať PROVEN")
			}
		})
	}
}

// TestApplySurvivorVerdictUngroundedEliminationNeverProven — deklarovaný
// PROVEN report: ne-groundovaná eliminácia zhodí verdikt a vyčistí decisive ID.
func TestApplySurvivorVerdictUngroundedEliminationNeverProven(t *testing.T) {
	t.Parallel()
	rep := FinalReport{
		RootCause:           RootCause{Status: StatusProven, Statement: "root", Confidence: 0.9},
		DecisiveEvidenceIDs: []string{"ev-1"},
		Hypotheses: []Hypothesis{
			{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
			{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}, EliminationReason: "unrelated prose"},
		},
	}
	verdict := er85Derive(rep.Hypotheses, verifiedSet("ev-1", "ev-2"), AdjudicationVerifierInput{UngroundedEliminations: []int{1}})
	ApplySurvivorVerdictToReport(&rep, verdict)
	if rep.RootCause.Status == StatusProven {
		t.Fatal("AK #270: PROVEN nesmie prežiť ne-groundovaný elimination_reason")
	}
	if len(rep.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne po PROVEN downgrade", rep.DecisiveEvidenceIDs)
	}
	if rep.VerdictReason == "" {
		t.Fatal("verdict_reason prázdny — downgrade musí byť forenzne čitateľný")
	}
}

// TestPropertyUngroundedEliminationNeverProven — AK #270 ako property test
// (fixný seed 20261109, 400 reportov): kedykoľvek report nesie aspoň jednu
// ne-groundovanú elimináciu, verdikt NIKDY nie je PROVEN — ani pred aplikáciou
// (adjudikátor), ani po nej (deklarovaný PROVEN report). Generátor zároveň
// overuje, že bez ne-groundovaný eliminácií PROVEN dosiahnuteľný je (inak by bol
// test vakuózny).
func TestPropertyUngroundedEliminationNeverProven(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(20261109))
	statuses := []string{StatusActive, StatusProven, "ELIMINATED", "SURVIVED"}
	provenWithoutUngrounded := 0
	for i := 0; i < 400; i++ {
		hypCount := 1 + rng.Intn(4)
		hyps := make([]Hypothesis, 0, hypCount)
		verified := make(map[string]bool)
		for h := 0; h < hypCount; h++ {
			status := statuses[rng.Intn(len(statuses))]
			evidenceIDs := er85RandomIDs(rng, 1+rng.Intn(2))
			for _, id := range evidenceIDs {
				if rng.Intn(4) > 0 {
					verified[id] = true
				}
			}
			hyp := Hypothesis{ID: "H" + string(rune('1'+h)), Status: status, EvidenceIDs: evidenceIDs}
			if status == "ELIMINATED" {
				hyp.EliminatedBy = er85RandomIDs(rng, 1+rng.Intn(2))
				hyp.EliminationReason = "reason " + hyp.EliminatedBy[0]
				for _, id := range hyp.EliminatedBy {
					verified[id] = true
				}
			}
			hyps = append(hyps, hyp)
		}
		ungrounded := er85RandomUngrounded(rng, hyps)
		in := AdjudicationVerifierInput{UngroundedEliminations: ungrounded}
		verdict := er85Derive(hyps, verified, in)
		if len(ungrounded) > 0 && verdict.Status == StatusProven {
			t.Fatalf("iteration %d: PROVEN s ne-groundovaný elimináciou %v (hyps=%+v)", i, ungrounded, hyps)
		}
		if len(ungrounded) > 0 {
			declared := FinalReport{
				RootCause:           RootCause{Status: StatusProven, Statement: "root", Confidence: 0.9},
				DecisiveEvidenceIDs: []string{"ev-x"},
				Hypotheses:          hyps,
			}
			ApplySurvivorVerdictToReport(&declared, verdict)
			if declared.RootCause.Status == StatusProven {
				t.Fatalf("iteration %d: deklarovaný PROVEN prežil ne-groundovanú elimináciu %v", i, ungrounded)
			}
		}
		if len(ungrounded) == 0 && verdict.Status == StatusProven {
			provenWithoutUngrounded++
		}
	}
	if provenWithoutUngrounded == 0 {
		t.Fatal("generátor nedosiahol ani jeden PROVEN bez ne-groundované eliminácie — property test by bol vakuózny")
	}
}

// er85RandomIDs — náhodné evidence ID z fixného poolu (deterministické pri
// danom rng stave), bez duplicít v rámci hypotézy.
func er85RandomIDs(rng *rand.Rand, n int) []string {
	pool := []string{"ev-1", "ev-2", "ev-3", "ev-4", "ev-5", "ev-6"}
	out := make([]string, 0, n)
	used := make(map[int]bool, n)
	for len(out) < n {
		idx := rng.Intn(len(pool))
		if used[idx] {
			continue
		}
		used[idx] = true
		out = append(out, pool[idx])
	}
	return out
}

// er85RandomUngrounded — indexy eliminated hypotéz označených ako ne-groundovaný
// (aspoň jedna s ~50 % pravdepodobnosťou, aby property pokryla oba svety).
func er85RandomUngrounded(rng *rand.Rand, hyps []Hypothesis) []int {
	eliminated := make([]int, 0, len(hyps))
	for i := range hyps {
		if IsEliminatedHypothesisStatus(hyps[i].Status) {
			eliminated = append(eliminated, i)
		}
	}
	if len(eliminated) == 0 || rng.Intn(2) == 0 {
		return nil
	}
	out := make([]int, 0, len(eliminated))
	for _, idx := range eliminated {
		if rng.Intn(2) == 0 {
			out = append(out, idx)
		}
	}
	if len(out) == 0 {
		out = append(out, eliminated[rng.Intn(len(eliminated))])
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
