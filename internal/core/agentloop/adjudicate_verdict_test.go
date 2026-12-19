package agentloop

import (
	"reflect"
	"testing"
)

func TestAdjudicateReasonConstants(t *testing.T) {
	t.Parallel()
	pins := map[string]string{
		"ReasonEliminatedAllBacked": ReasonEliminatedAllBacked,
		"ReasonMultipleSupported":   ReasonMultipleSupported,
		"ReasonPotentialCandidate":  ReasonPotentialCandidate,
		"ReasonUnverifiedClaim":     ReasonUnverifiedClaim,
	}
	want := map[string]string{
		"ReasonEliminatedAllBacked": "eliminated_all_backed",
		"ReasonMultipleSupported":   "multiple_supported",
		"ReasonPotentialCandidate":  "potential_candidate",
		"ReasonUnverifiedClaim":     "unverified_claim",
	}
	for name, got := range pins {
		if got != want[name] {
			t.Fatalf("%s=%q, čakám %q (verejný verdict_reason kontrakt)", name, got, want[name])
		}
	}
	if StatusPotentialCandidate != "POTENTIAL_CANDIDATE" {
		t.Fatalf("StatusPotentialCandidate=%q, čakám presne POTENTIAL_CANDIDATE", StatusPotentialCandidate)
	}
	if PotentialRivalMissingCounter != "counter" || PotentialRivalMissingAbsenceStrong != "absence_strong" {
		t.Fatalf("missing_role kontrakt: %q / %q", PotentialRivalMissingCounter, PotentialRivalMissingAbsenceStrong)
	}
}

// TestRootCauseStatusRankRescale — review finding: PROVEN=4, PC=3, UNPROVEN/ELIM_ALL=2
// UNRESOLVED=1, neznámy=0. Rescale ×2 je záväzný (rank comparisons only).
func TestRootCauseStatusRankRescale(t *testing.T) {
	t.Parallel()
	cases := map[string]int{
		StatusProven:             4,
		StatusPotentialCandidate: 3,
		StatusUnproven:           2,
		StatusEliminatedAll:      2,
		StatusUnresolved:         1,
		"UNKNOWN":                0,
		"":                       0,
	}
	for status, want := range cases {
		if got := rootCauseStatusRank(status); got != want {
			t.Fatalf("rank(%q)=%d, čakám %d", status, got, want)
		}
	}
}

// TestAdjudicateRuleTable — rozhodovacia tabuľka R2/R1/R3/R4/R5/R6 cez
// DeriveSurvivorVerdict (adjudikátor je jediná autorita statusu).
func TestAdjudicateRuleTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		hyps     []Hypothesis
		verify   []string
		failures []string
		absence  []string
		concl    []string
		seeds    []string
		toolErr  []string
		want     SurvivorVerdict
	}{
		{
			name:   "R2: všetky hypotézy vyvrátené podloženým COUNTER → ELIMINATED_ALL",
			hyps:   []Hypothesis{{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}}, {ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}}},
			verify: []string{"ev-1", "ev-2"},
			want:   SurvivorVerdict{Status: StatusEliminatedAll, Reason: ReasonEliminatedAllBacked, HasLifecycle: true, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:    "R2: vyvrátenie konkluzívnou absenciou → ELIMINATED_ALL",
			hyps:    []Hypothesis{{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-abs"}}},
			verify:  []string{"ev-abs"},
			absence: []string{"ev-abs"},
			concl:   []string{"ev-abs"},
			want:    SurvivorVerdict{Status: StatusEliminatedAll, Reason: ReasonEliminatedAllBacked, HasLifecycle: true, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:   "R1/2: nepodložený survivor → legacy unbacked_survivor",
			hyps:   []Hypothesis{{ID: "H1", Status: StatusActive}},
			verify: []string{"ev-1"},
			want:   SurvivorVerdict{Status: StatusUnresolved, Reason: ReasonUnbackedSurvivor, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:     "R1/4: citation failures bez SUPPORT (absence-only survivor) → legacy citation_failures_block_proven",
			hyps:     []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}}},
			verify:   []string{"ev-abs"},
			failures: []string{"excerpt_mismatch"},
			absence:  []string{"ev-abs"},
			want:     SurvivorVerdict{Status: StatusUnresolved, Reason: ReasonCitationFailuresBlockProven, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:    "R1/5: absence-cited survivor bez pozitivity → legacy no_positive_survivor_support",
			hyps:    []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-abs"}}},
			verify:  []string{"ev-abs"},
			absence: []string{"ev-abs"},
			want:    SurvivorVerdict{Status: StatusUnproven, Reason: ReasonNoPositiveSurvivorSupport, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:    "R1/6: výhradne tool_error pozitivita → legacy evidence_is_tool_error",
			hyps:    []Hypothesis{{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-toolerr"}}},
			verify:  []string{"ev-toolerr"},
			toolErr: []string{"ev-toolerr"},
			want:    SurvivorVerdict{Status: StatusUnproven, Reason: ReasonEvidenceIsToolError, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{}},
		},
		{
			name: "R3: jediný SUPPORT + všetci rivali vyvrátení + 0 UNVERIFIED → PROVEN + decisive",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}},
			},
			verify: []string{"ev-1", "ev-2"},
			want:   SurvivorVerdict{Status: StatusProven, Reason: ReasonSurvivorArithmeticProven, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{"ev-1", "ev-2"}},
		},
		{
			name: "R4: jediný SUPPORT + nevyvrátený rival bez COUNTER → POTENTIAL_CANDIDATE + rivals payload (counter)",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-ghost"}},
			},
			verify: []string{"ev-1"},
			want: SurvivorVerdict{Status: StatusPotentialCandidate, Reason: ReasonPotentialCandidate, HasLifecycle: true, Survivors: 2, EffectiveSurvivors: 2, DecisiveEvidenceIDs: []string{},
				Rivals: []PotentialRival{{HypothesisID: "H2", MissingRole: PotentialRivalMissingCounter, NextStep: PotentialRivalNextStep(PotentialRivalMissingCounter)}}},
		},
		{
			name: "R5: dvaja SUPPORT držitelia → UNPROVEN + multiple_supported",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
				{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
				{ID: "H3", Status: "ELIMINATED", EliminatedBy: []string{"ev-3"}},
			},
			verify: []string{"ev-1", "ev-2", "ev-3"},
			want:   SurvivorVerdict{Status: StatusUnproven, Reason: ReasonMultipleSupported, HasLifecycle: true, Survivors: 2, EffectiveSurvivors: 2, DecisiveEvidenceIDs: []string{}},
		},
		{
			name: "R6: jediný SUPPORT s UNVERIFIED citáciou (rivali vyvrátení) → UNRESOLVED + unverified_claim",
			hyps: []Hypothesis{
				{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1", "ev-ghost"}},
				{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-2"}},
			},
			verify: []string{"ev-1", "ev-2"},
			want:   SurvivorVerdict{Status: StatusUnresolved, Reason: ReasonUnverifiedClaim, HasLifecycle: true, Survivors: 1, EffectiveSurvivors: 1, DecisiveEvidenceIDs: []string{}},
		},
		{
			name:   "R0: lifecycle override (unknown status) vyhráva pred adjudikáciou",
			hyps:   []Hypothesis{{ID: "H1", Status: "draft", EvidenceIDs: []string{"ev-1"}}},
			verify: []string{"ev-1"},
			want:   SurvivorVerdict{Status: StatusUnresolved, Reason: ReasonUnknownHypothesisStatus, HasLifecycle: true, DecisiveEvidenceIDs: []string{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DeriveSurvivorVerdict(tc.hyps, verifiedSet(tc.verify...), tc.failures,
				absenceSet(tc.absence...), absenceSet(tc.concl...), seedSet(tc.seeds...), toolErrSet(tc.toolErr...))
			if got.Status != tc.want.Status || got.Reason != tc.want.Reason || got.HasLifecycle != tc.want.HasLifecycle {
				t.Fatalf("status/reason/lifecycle=%q/%q/%v, čakám %q/%q/%v",
					got.Status, got.Reason, got.HasLifecycle, tc.want.Status, tc.want.Reason, tc.want.HasLifecycle)
			}
			if !reflect.DeepEqual(got.DecisiveEvidenceIDs, tc.want.DecisiveEvidenceIDs) {
				t.Fatalf("decisive=%v, čakám %v", got.DecisiveEvidenceIDs, tc.want.DecisiveEvidenceIDs)
			}
			if !reflect.DeepEqual(got.Rivals, tc.want.Rivals) {
				t.Fatalf("rivals=%+v, čakám %+v", got.Rivals, tc.want.Rivals)
			}
		})
	}
}

// TestUnrefutedRivalsMissingRole — deterministický výber chýbajúceho
// protidôkazu: bez COUNTER → counter; inak (defenzívna vetva pre rivala, ktorý
// má COUNTER ale nie ABSENCE_STRONG) → absence_strong. Oba next-step texty sú
// pinuté (verejný payload kontrakt).
func TestUnrefutedRivalsMissingRole(t *testing.T) {
	t.Parallel()
	rows := []adjudicationRow{
		{id: "H1", supportIDs: 1},
		{id: "H2"},
		{id: "H3", counterIDs: 1},
	}
	got := unrefutedRivals(rows, 0)
	want := []PotentialRival{
		{HypothesisID: "H2", MissingRole: PotentialRivalMissingCounter, NextStep: "contrast evidence needed (healthy/normal-state observation for the same entity)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rivals=%+v, čakám %+v", got, want)
	}
	if step := PotentialRivalNextStep(PotentialRivalMissingAbsenceStrong); step != "baseline comparison (baseline=6h, shifted control window, max 168h) or enumeration query with covered window needed" {
		t.Fatalf("absence_strong next_step=%q (verejný payload kontrakt, #274)", step)
	}
	if step := PotentialRivalNextStep("nonsense"); step != "" {
		t.Fatalf("neznáma rola musí dať prázdny next_step, dostal %q", step)
	}
}

// TestUnrefutedRivalsWeakAbsenceKillStep — #274 (review finding): rival, ktorého
// eliminácia stojí len na slabej absencii, nie je vyvrátený (weakAbsence flag),
// takže sa dostane do rivals payloadu s missing_role=absence_strong a
// kill-krokom (baseline porovnanie alebo enumerácia). Silná absencia v
// eliminated_by ho vyradí (refuted), takže sa do payloadu nedostane.
func TestUnrefutedRivalsWeakAbsenceKillStep(t *testing.T) {
	t.Parallel()
	rows := []adjudicationRow{
		{id: "H1", supportIDs: 1},
		{id: "H2", eliminated: true, weakAbsence: true},
		{id: "H3", eliminated: true, absenceStrongIDs: 1},
	}
	if rows[1].refuted() {
		t.Fatal("eliminácia na slabej absencii nesmie refutovať rivala (#274)")
	}
	got := unrefutedRivals(rows, 0)
	want := []PotentialRival{{
		HypothesisID: "H2",
		MissingRole:  PotentialRivalMissingAbsenceStrong,
		NextStep:     "baseline comparison (baseline=6h, shifted control window, max 168h) or enumeration query with covered window needed",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rivals=%+v, čakám %+v", got, want)
	}
}

// review finding — verifier failures binding: matica kind × umiestnenie
// failure (holder-evidence / statement-basis / rival-only / cudzí) × rivals
// vyvrátení/nevyvrátení × gate-unverified prítomný/neprítomný. Invariant:
// failure, ktorý sa dotkne dôkazov SUPPORT držiteľa, NIKDY nedovolí PROVEN.
func TestAdjudicateVerifierFailuresBinding(t *testing.T) {
	t.Parallel()
	holderWithUnverified := func() []string { return []string{"ev-1", "ev-2", "ev-unverified"} }
	refutedHyps := func(holderIDs []string) []Hypothesis {
		return []Hypothesis{
			{ID: "H1", Text: "koreň", Status: StatusActive, EvidenceIDs: holderIDs},
			{ID: "H2", Text: "rival", Status: "ELIMINATED", EliminatedBy: []string{"ev-c"}},
		}
	}
	openHyps := func(holderIDs []string) []Hypothesis {
		return []Hypothesis{
			{ID: "H1", Text: "koreň", Status: StatusActive, EvidenceIDs: holderIDs},
			{ID: "H2", Text: "rival", Status: StatusActive, EvidenceIDs: []string{"ev-ghost"}},
		}
	}
	claims := []Claim{
		{Text: "c0", EvidenceIDs: []string{"ev-1", "ev-2"}},
		{Text: "c1", EvidenceIDs: []string{"ev-3"}},
		{Text: "c2", DerivedFrom: []string{"ev-2"}},
		{Text: "foreign", EvidenceIDs: []string{"ev-foreign"}},
	}
	verifier := func(failures ...VerifierCitationFailure) AdjudicationVerifierInput {
		return AdjudicationVerifierInput{
			Failures:             failures,
			Claims:               claims,
			RootCauseEvidenceIDs: []string{"ev-1", "ev-2"},
		}
	}
	verified := verifiedSet("ev-1", "ev-2", "ev-3", "ev-c")
	noAbsence := func() (map[string]struct{}, map[string]struct{}, map[string]struct{}, map[string]struct{}) {
		return nil, nil, nil, nil
	}
	holderFailure := VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "ev-1", Kind: "missing_quote", Quote: ""}
	statementFailure := VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "", Kind: "statement_fact_not_in_evidence", Quote: ""}
	derivedFailure := VerifierCitationFailure{ClaimIndex: 2, EvidenceID: "ev-derived", Kind: "quote_does_not_support", Quote: "x"}
	rivalFailure := VerifierCitationFailure{ClaimIndex: 1, EvidenceID: "ev-3", Kind: "missing_quote", Quote: ""}
	foreignFailure := VerifierCitationFailure{ClaimIndex: 3, EvidenceID: "ev-foreign", Kind: "missing_quote", Quote: ""}
	outOfRange := VerifierCitationFailure{ClaimIndex: 99, EvidenceID: "ev-9", Kind: "missing_quote", Quote: ""}
	emptyIDFailure := VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "", Kind: "missing_quote", Quote: ""}

	cases := []struct {
		name             string
		hyps             []Hypothesis
		verifier         AdjudicationVerifierInput
		wantStatus       string
		wantReason       string
		wantVerifierDown bool
	}{
		{name: "baseline bez failures + vyvrátení rivali → PROVEN", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "holder-evidence failure + vyvrátení rivali → UNRESOLVED unverified_claim", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(holderFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "statement-basis failure + vyvrátení rivali → UNRESOLVED unverified_claim", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(statementFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "statement kind s cudzím evidence_id (kind má prednosť) → root báza zasiahne držiteľa", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(VerifierCitationFailure{ClaimIndex: 1, EvidenceID: "ev-3", Kind: "statement_fact_not_in_evidence"}), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "prázdne evidence_id (non-statement kind) → root báza zasiahne držiteľa", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(emptyIDFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "derived_from failure (claim 2) zasiahne držiteľa", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(derivedFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "rival-only failure → #265 sémantika (PROVEN)", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(rivalFailure), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "cudzí failure → #265 sémantika (PROVEN)", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(foreignFailure), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "claim_index mimo claims → len evidence_id, držiteľa nezasiahne", hyps: refutedHyps([]string{"ev-1", "ev-2"}), verifier: verifier(outOfRange), wantStatus: StatusProven, wantReason: ReasonSurvivorArithmeticProven},
		{name: "baseline bez failures + otvorený rival → POTENTIAL_CANDIDATE", hyps: openHyps([]string{"ev-1", "ev-2"}), verifier: verifier(), wantStatus: StatusPotentialCandidate, wantReason: ReasonPotentialCandidate},
		{name: "holder-evidence failure + otvorený rival → POTENTIAL_CANDIDATE", hyps: openHyps([]string{"ev-1", "ev-2"}), verifier: verifier(holderFailure), wantStatus: StatusPotentialCandidate, wantReason: ReasonPotentialCandidate, wantVerifierDown: true},
		{name: "statement failure + otvorený rival → POTENTIAL_CANDIDATE", hyps: openHyps([]string{"ev-1", "ev-2"}), verifier: verifier(statementFailure), wantStatus: StatusPotentialCandidate, wantReason: ReasonPotentialCandidate, wantVerifierDown: true},
		{name: "rival-only failure + otvorený rival → POTENTIAL_CANDIDATE bez verifier príčiny", hyps: openHyps([]string{"ev-1", "ev-2"}), verifier: verifier(rivalFailure), wantStatus: StatusPotentialCandidate, wantReason: ReasonPotentialCandidate},
		{name: "gate-unverified držiteľ bez failures → UNRESOLVED (pôvodná #265 cesta)", hyps: refutedHyps(holderWithUnverified()), verifier: verifier(), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim},
		{name: "gate-unverified + holder failure → UNRESOLVED s verifier príčinou", hyps: refutedHyps(holderWithUnverified()), verifier: verifier(holderFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim, wantVerifierDown: true},
		{name: "gate-unverified + rival-only failure → UNRESOLVED bez verifier príčiny", hyps: refutedHyps(holderWithUnverified()), verifier: verifier(rivalFailure), wantStatus: StatusUnresolved, wantReason: ReasonUnverifiedClaim},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			absence, conclusive, seeds, toolErrors := noAbsence()
			got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
				Hypotheses:        tc.hyps,
				Verified:          verified,
				Absence:           absence,
				ConclusiveAbsence: conclusive,
				Seeds:             seeds,
				ToolErrors:        toolErrors,
				Verifier:          tc.verifier,
			})
			if got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("status=%q reason=%q, čakám %q/%q", got.Status, got.Reason, tc.wantStatus, tc.wantReason)
			}
			if got.VerifierDowngrade != tc.wantVerifierDown {
				t.Fatalf("VerifierDowngrade=%v, čakám %v", got.VerifierDowngrade, tc.wantVerifierDown)
			}
			if tc.wantVerifierDown && got.Status == StatusProven {
				t.Fatal("AK #267: PROVEN s verifier failure na kľúčovom claime je zakázaný")
			}
		})
	}
}

// issue328Hypotheses — tvar oboch živých prípadov: 1 PROVEN držiteľ
// + 1 ELIMINATED rival s podloženým protidôkazom (eliminated_by verified).
func issue328Hypotheses(holderEvidence, counterEvidence string) []Hypothesis {
	return []Hypothesis{
		{ID: "H1", Status: StatusProven, EvidenceIDs: []string{holderEvidence}},
		{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{counterEvidence},
			EliminationReason: "external DNS resolves successfully, failure is internal-only"},
	}
}

// TestIssue328TestCaseA — AC #328: 1 PROVEN + 1 OVERENE ELIMINATED ⇒ PROVEN.
func TestIssue328TestCaseA(t *testing.T) {
	t.Parallel()
	got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses: issue328Hypotheses("ev-holder", "ev-counter"),
		Verified:   verifiedSet("ev-holder", "ev-counter"),
	})
	if got.Status != StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (TEST A: overená eliminácia)", got.Status)
	}
	if got.Reason != ReasonSurvivorArithmeticProven {
		t.Fatalf("reason=%q, čakám %q", got.Reason, ReasonSurvivorArithmeticProven)
	}
	if len(got.DecisiveEvidenceIDs) != 2 {
		t.Fatalf("decisive=%v, čakám holder ∪ counter", got.DecisiveEvidenceIDs)
	}
	if got.UnverifiedRivalDowngrade {
		t.Fatal("UnverifiedRivalDowngrade=true pri plne overenej eliminácii")
	}
}

// TestIssue328TestCaseB — AC #328: 1 PROVEN + 1 backed-but-unverified
// eliminovaný rival ⇒ UNPROVEN (NIE UNRESOLVED: držiteľ je overený, rival má
// backing; NIE PROVEN: protidôkaz nie je verifikovaný).
func TestIssue328TestCaseB(t *testing.T) {
	t.Parallel()
	failure := VerifierCitationFailure{
		ClaimIndex: 0, EvidenceID: "ev-counter", Kind: "quote_does_not_support",
		Quote: "142.250.130.101, 142.250.130.100, 142.250.130.102",
	}
	got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses: issue328Hypotheses("ev-holder", "ev-counter"),
		Verified:   verifiedSet("ev-holder", "ev-counter"),
		Verifier: AdjudicationVerifierInput{
			QuoteSupportFailures: []VerifierCitationFailure{failure},
			Claims: []Claim{{
				Text:        "External DNS works: cloud.google.com resolves to multiple A/AAAA addresses.",
				EvidenceIDs: []string{"ev-counter"},
			}},
			UnverifiedEliminations: []int{1},
		},
	})
	if got.Status != StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (TEST B: backed-but-unverified rival)", got.Status)
	}
	if got.Reason != ReasonUnverifiedRivalCounter {
		t.Fatalf("reason=%q, čakám %q", got.Reason, ReasonUnverifiedRivalCounter)
	}
	if !got.UnverifiedRivalDowngrade {
		t.Fatal("UnverifiedRivalDowngrade=false — segment nemôže pomenovať príčinu")
	}
	if len(got.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive=%v, čakám prázdne pri UNPROVEN", got.DecisiveEvidenceIDs)
	}
	if got.EffectiveSurvivors != 2 || got.RepairedEliminations != 1 {
		t.Fatalf("effective=%d repaired=%d, čakám 2/1 (demovaný rival je podložený survivor)",
			got.EffectiveSurvivors, got.RepairedEliminations)
	}
}

// TestIssue328RivalCounterFailureSharedEvidenceScoping — RCA
// rivalov counter-claim failure na dôkaze ZDIEĽANOM s držiteľom NIKDY
// neunverifikuje držiteľa (R6 sa nesmie spustiť) — verdikt je UNPROVEN
// (backed-but-unverified rival), nie UNRESOLVED.
func TestIssue328RivalCounterFailureSharedEvidenceScoping(t *testing.T) {
	t.Parallel()
	got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses: []Hypothesis{
			{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-holder", "ev-shared"}},
			{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-shared"}},
		},
		Verified: verifiedSet("ev-holder", "ev-shared"),
		Verifier: AdjudicationVerifierInput{
			QuoteSupportFailures: []VerifierCitationFailure{{
				ClaimIndex: 0, EvidenceID: "ev-shared", Kind: "quote_does_not_support",
			}},
			Claims: []Claim{{
				Text:        "External DNS works: cloud.google.com resolves to multiple A/AAAA addresses.",
				EvidenceIDs: []string{"ev-shared"},
			}},
			UnverifiedEliminations: []int{1},
		},
	})
	if got.Status == StatusUnresolved {
		t.Fatal("UNRESOLVED — rival-side failure na zdieľanom dôkaze nesmie unverifikovať držiteľa")
	}
	if got.Status != StatusUnproven || got.Reason != ReasonUnverifiedRivalCounter {
		t.Fatalf("status=%q reason=%q, čakám UNPROVEN/%s", got.Status, got.Reason, ReasonUnverifiedRivalCounter)
	}
	if got.QuoteSupportDowngrade {
		t.Fatal("QuoteSupportDowngrade=true — príčinou je rivalov protidôkaz, nie držiteľov claim")
	}
}

// TestIssue328HolderSideFailureStaysUnresolved — fail-closed sa NEMENÍ: genuine
// holder-side quote-support failure (dôkaz mimo COUNTER pozície) drží R6
// UNRESOLVED aj keď existuje unverified rival.
func TestIssue328HolderSideFailureStaysUnresolved(t *testing.T) {
	t.Parallel()
	got := DeriveSurvivorVerdictWithVerifierFailures(SurvivorVerdictInput{
		Hypotheses: issue328Hypotheses("ev-holder", "ev-counter"),
		Verified:   verifiedSet("ev-holder", "ev-counter"),
		Verifier: AdjudicationVerifierInput{
			QuoteSupportFailures: []VerifierCitationFailure{{
				ClaimIndex: 0, EvidenceID: "ev-holder", Kind: "quote_does_not_support",
			}},
			Claims: []Claim{{
				Text:        "DNS resolution of the anchor fails with no such host",
				EvidenceIDs: []string{"ev-holder"},
			}},
			UnverifiedEliminations: []int{1},
		},
	})
	if got.Status != StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (holder-side failure fail-closed)", got.Status)
	}
	if got.Reason != ReasonUnverifiedClaim {
		t.Fatalf("reason=%q, čakám %q", got.Reason, ReasonUnverifiedClaim)
	}
	if !got.QuoteSupportDowngrade {
		t.Fatal("QuoteSupportDowngrade=false pri holder-side quote failure")
	}
}

// TestUnverifiedEliminationIndexes —: čistá projekcia indexov
// eliminácií, ktorých eliminated_by dôkaz je zasiahnutý claim-scoped failure.
func TestUnverifiedEliminationIndexes(t *testing.T) {
	t.Parallel()
	hypotheses := []Hypothesis{
		{ID: "H1", Status: StatusProven, EvidenceIDs: []string{"ev-holder"}},
		{ID: "H2", Status: "ELIMINATED", EliminatedBy: []string{"ev-counter"}},
		{ID: "H3", Status: "ELIMINATED", EliminatedBy: []string{"ev-other"}},
	}
	claims := []Claim{
		{Text: "rival counter claim", EvidenceIDs: []string{"ev-counter"}},
		{Text: "unrelated claim", EvidenceIDs: []string{"ev-unrelated"}},
	}
	failures := make([]VerifierCitationFailure, 0, 2)
	failures = append(failures, VerifierCitationFailure{ClaimIndex: 0, EvidenceID: "ev-counter", Kind: "quote_does_not_support"})
	if got := UnverifiedEliminationIndexes(hypotheses, failures, claims, nil); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("indexes=%v, čakám [1]", got)
	}
	failures = append(failures, VerifierCitationFailure{ClaimIndex: 1, EvidenceID: "ev-other", Kind: "quote_does_not_support"})
	if got := UnverifiedEliminationIndexes(hypotheses, failures, claims, nil); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("indexes=%v, čakám [1 2]", got)
	}
	if got := UnverifiedEliminationIndexes(hypotheses, nil, claims, nil); got != nil {
		t.Fatalf("indexes=%v, čakám nil bez failures", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
