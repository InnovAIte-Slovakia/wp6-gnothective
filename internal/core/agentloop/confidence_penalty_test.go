// review finding (#218 nález 6/AK-6): confidence penalty on downgrade — unit testy.
// Každý deterministický downgrade verdiktu musí znížiť modelom pridelenú
// confidence (inak UNPROVEN 0,9 prežije downgrade — defekt cyklu 6) a zapísať
// dôvod; PROVEN-zachovávajúce cesty nesmú penalizovať.
package agentloop

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// assertPenalized — spoločné asserty penalizovaného reportu.
func assertPenalized(t *testing.T, got FinalReport, wantConfidence float64, wantReasons ...string) {
	t.Helper()
	if math.Abs(got.RootCause.Confidence-wantConfidence) > 1e-9 {
		t.Fatalf("confidence=%v, čakám %v", got.RootCause.Confidence, wantConfidence)
	}
	if !got.ConfidenceAdjusted {
		t.Fatal("confidence_adjusted=false, čakám true")
	}
	for _, want := range wantReasons {
		if !strings.Contains(got.ConfidenceReason, want) {
			t.Fatalf("confidence_reason=%q neobsahuje %q", got.ConfidenceReason, want)
		}
	}
}

// assertNotPenalized — PROVEN-zachovávajúca cesta: confidence aj anotácia bez zmeny.
func assertNotPenalized(t *testing.T, got FinalReport, wantConfidence float64) {
	t.Helper()
	if got.RootCause.Confidence != wantConfidence {
		t.Fatalf("confidence=%v, čakám nezmenenú %v", got.RootCause.Confidence, wantConfidence)
	}
	if got.ConfidenceAdjusted {
		t.Fatal("confidence_adjusted=true, čakám false (žiadny downgrade)")
	}
	if got.ConfidenceReason != "" {
		t.Fatalf("confidence_reason=%q, čakám prázdny", got.ConfidenceReason)
	}
}

// TestApplyConfidencePenalty — helper: násobenie faktorom, floor, akumulácia
// dôvodov pri viacnásobnom downgrade, nil report = no-op.
func TestApplyConfidencePenalty(t *testing.T) {
	cases := []struct {
		name           string
		start          float64
		reasons        []string
		wantConfidence float64
		wantReason     string
	}{
		{
			name:           "jeden downgrade",
			start:          0.9,
			reasons:        []string{"downgrade: quorum hard reject"},
			wantConfidence: 0.9 * confidenceDowngradeFactor,
			wantReason:     "downgrade: quorum hard reject",
		},
		{
			name:           "dva downgrady sa násobia, dôvody sa akumulujú",
			start:          0.9,
			reasons:        []string{"downgrade: phantom hypotéza", "downgrade: PROVEN bez citácií"},
			wantConfidence: 0.9 * confidenceDowngradeFactor * confidenceDowngradeFactor,
			wantReason:     "downgrade: phantom hypotéza; downgrade: PROVEN bez citácií",
		},
		{
			name:           "floor 0.05",
			start:          0.055,
			reasons:        []string{"downgrade: quorum hard reject"},
			wantConfidence: confidencePenaltyFloor,
			wantReason:     "downgrade: quorum hard reject",
		},
		{
			name:           "pod floor sa confidence nezvýši",
			start:          0.02,
			reasons:        []string{"downgrade: quorum hard reject"},
			wantConfidence: 0.02 * confidenceDowngradeFactor,
			wantReason:     "downgrade: quorum hard reject",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: tc.start}}
			for _, reason := range tc.reasons {
				applyConfidencePenalty(&rep, reason)
			}
			assertPenalized(t, rep, tc.wantConfidence, tc.wantReason)
			if rep.ConfidenceReason != tc.wantReason {
				t.Fatalf("confidence_reason=%q, čakám %q", rep.ConfidenceReason, tc.wantReason)
			}
		})
	}
	t.Run("nil report = no-op", func(t *testing.T) {
		applyConfidencePenalty(nil, "downgrade: quorum hard reject")
	})
}

// TestDowngradeRootCause — review finding (AK-4 + pravidlo 5): jediný
// downgrade helper robí status + applyConfidencePenalty + verdict_reason v
// jednom kroku a je zúžujúci (nikdy neupgraduje, neprepíše rovnaký status).
func TestDowngradeRootCause(t *testing.T) {
	t.Run("PROVEN → UNRESOLVED penalizuje a appenduje segment", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}
		if !DowngradeRootCause(&rep, StatusUnresolved, "downgrade: test", "segment one") {
			t.Fatal("downgrade=false, čakám true")
		}
		if rep.RootCause.Status != StatusUnresolved {
			t.Fatalf("status=%q, čakám %q", rep.RootCause.Status, StatusUnresolved)
		}
		assertPenalized(t, rep, 0.9*confidenceDowngradeFactor, "downgrade: test")
		if rep.VerdictReason != "segment one" {
			t.Fatalf("verdict_reason=%q, čakám %q", rep.VerdictReason, "segment one")
		}
	})

	t.Run("prázdny segment nechá verdict_reason nedotknutý", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}, VerdictReason: "existing"}
		if !DowngradeRootCause(&rep, StatusUnresolved, "downgrade: test", "") {
			t.Fatal("downgrade=false, čakám true")
		}
		if rep.VerdictReason != "existing" {
			t.Fatalf("verdict_reason=%q, čakám zachovaný %q", rep.VerdictReason, "existing")
		}
	})

	t.Run("upgrade refused", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusUnresolved, Statement: "r", Confidence: 0.9}}
		if DowngradeRootCause(&rep, StatusProven, "downgrade: test", "segment") {
			t.Fatal("downgrade=true pri upgrade, čakám false")
		}
		if rep.RootCause.Status != StatusUnresolved {
			t.Fatalf("status=%q, čakám nezmenený %q", rep.RootCause.Status, StatusUnresolved)
		}
		assertNotPenalized(t, rep, 0.9)
		if rep.VerdictReason != "" {
			t.Fatalf("verdict_reason=%q, čakám prázdny", rep.VerdictReason)
		}
	})

	t.Run("rovnaký status refused", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusUnproven, Statement: "r", Confidence: 0.9}}
		if DowngradeRootCause(&rep, StatusUnproven, "downgrade: test", "segment") {
			t.Fatal("downgrade=true pri nezmenenom stave, čakám false")
		}
		assertNotPenalized(t, rep, 0.9)
	})

	t.Run("nil report a prázdny cieľ = no-op", func(t *testing.T) {
		if DowngradeRootCause(nil, StatusUnresolved, "downgrade: test", "segment") {
			t.Fatal("nil report: downgrade=true, čakám false")
		}
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}
		if DowngradeRootCause(&rep, "", "downgrade: test", "segment") {
			t.Fatal("prázdny cieľ: downgrade=true, čakám false")
		}
		assertNotPenalized(t, rep, 0.9)
	})
}

// TestConfidencePenaltyQuorumHardReject — A4 bunka (5): unknown evidence ID →
// PROVEN→UNRESOLVED downgrade musí znížiť confidence + zapísať dôvod.
func TestConfidencePenaltyQuorumHardReject(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}
	rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}
	parsed := verifierVerdictPayload{
		Verdict: verifierVerdictRejected,
		Reason:  "phantom id",
		CitationFailures: []VerifierCitationFailure{
			{ClaimIndex: 0, EvidenceID: "E7", Kind: verifierCitationKindUnknownEvidence},
		},
	}
	loop.applyVerifierHardReject(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x", "producer-y", parsed)
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, StatusUnresolved)
	}
	assertPenalized(t, rep, 0.9*confidenceDowngradeFactor, "downgrade: quorum hard reject")
}

// TestConfidencePenaltyPhantomDemotion — phantom-only claimy sa demujú na
// rejected_claims; penalizácia je RAZ za report (N phantómov ≠ N-násobné
// násobenie confidence), validované claimy nepenalizujú.
func TestConfidencePenaltyPhantomDemotion(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}

	t.Run("phantom-only claimy → penalizácia raz + jeden dôvod", func(t *testing.T) {
		rep := FinalReport{
			RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
			Claims: []Claim{
				{Text: "a", EvidenceIDs: []string{"E1"}},
				{Text: "b", EvidenceIDs: []string{"E2"}},
			},
		}
		loop.enforceClaimIDContract(&rep, map[string]bool{}, "inv-phantom")
		assertPenalized(t, rep, 0.9*confidenceDowngradeFactor, "downgrade: phantom hypotéza")
		if strings.Count(rep.ConfidenceReason, "downgrade: phantom hypotéza") != 1 {
			t.Fatalf("confidence_reason=%q, čakám práve jeden phantom segment", rep.ConfidenceReason)
		}
	})

	t.Run("validované claimy → bez penalizácie", func(t *testing.T) {
		rep := FinalReport{
			RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
			Claims:    []Claim{{Text: "a", EvidenceIDs: []string{"ev-1"}}},
		}
		loop.enforceClaimIDContract(&rep, map[string]bool{"ev-1": true}, "inv-ok")
		assertNotPenalized(t, rep, 0.9)
	})
}

// TestConfidencePenaltyProvenWithoutCitations — #83 gate: PROVEN bez jedinej
// citácie → UNRESOLVED + penalizácia; PROVEN s citáciou sa NESMIE penalizovať.
func TestConfidencePenaltyProvenWithoutCitations(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}

	t.Run("PROVEN bez citácií → penalizácia", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}
		loop.enforceProvenCitationGate(&rep, "inv-nocite")
		if rep.RootCause.Status != StatusUnresolved {
			t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, StatusUnresolved)
		}
		assertPenalized(t, rep, 0.9*confidenceDowngradeFactor, "downgrade: PROVEN bez citácií")
	})

	t.Run("PROVEN s citáciou → bez zmeny", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9, EvidenceIDs: []string{"ev-1"}}}
		loop.enforceProvenCitationGate(&rep, "inv-cite")
		if rep.RootCause.Status != StatusProven {
			t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, StatusProven)
		}
		assertNotPenalized(t, rep, 0.9)
	})
}

// TestConfidencePenaltySurvivorArithmetic — Q7/B8 zúžujúci gate: každý prechod
// na nižší verdikt penalizuje (PROVEN→UNPROVEN aj UNPROVEN→UNRESOLVED); stav
// bez downgradu (PROVEN zostáva PROVEN) nepenalizuje.
func TestConfidencePenaltySurvivorArithmetic(t *testing.T) {
	proven2Survivors := []Hypothesis{
		{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
		{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
	}
	noSurvivors := []Hypothesis{{ID: "H1", Status: "ELIMINATED", EliminatedBy: []string{"ev-1"}}}
	unbackedSurvivor := []Hypothesis{{ID: "H1", Status: StatusActive}}
	oneSurvivor := []Hypothesis{{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}}}

	cases := []struct {
		name        string
		status      string
		hypotheses  []Hypothesis
		known       map[string]bool
		wantStatus  string
		wantPenalty bool
		wantReason  string
	}{
		{
			name:        "PROVEN + 2 survivori → UNPROVEN",
			status:      StatusProven,
			hypotheses:  proven2Survivors,
			known:       map[string]bool{"ev-1": true, "ev-2": true},
			wantStatus:  StatusUnproven,
			wantPenalty: true,
			wantReason:  "downgrade: PROVEN→UNPROVEN (survivor aritmetika)",
		},
		{
			// review finding (#265): 0 survivorov s podloženým protidôkazom je teraz
			// ELIMINATED_ALL (R2) — rank 2 = UNPROVEN rank 2, takže laterálny
			// zápis je odmietnutý (žiadny downgrade ani penalizácia). Penalizačnú
			// vetvu UNPROVEN→UNRESOLVED drží nepodložený survivor (legacy R1).
			name:        "UNPROVEN + nepodložený survivor → UNRESOLVED",
			status:      StatusUnproven,
			hypotheses:  unbackedSurvivor,
			known:       map[string]bool{"ev-1": true},
			wantStatus:  StatusUnresolved,
			wantPenalty: true,
			wantReason:  "downgrade: UNPROVEN→UNRESOLVED (survivor aritmetika)",
		},
		{
			name:        "UNPROVEN + všetko vyvrátené → zostáva UNPROVEN (R2 laterálny rank, bez penalizácie)",
			status:      StatusUnproven,
			hypotheses:  noSurvivors,
			known:       map[string]bool{"ev-1": true},
			wantStatus:  StatusUnproven,
			wantPenalty: false,
		},
		{
			name:        "PROVEN + 1 survivor → zostáva PROVEN (žiadny downgrade)",
			status:      StatusProven,
			hypotheses:  oneSurvivor,
			known:       map[string]bool{"ev-1": true},
			wantStatus:  StatusProven,
			wantPenalty: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := FinalReport{
				RootCause:  RootCause{Status: tc.status, Statement: "r", Confidence: 0.9},
				Hypotheses: tc.hypotheses,
			}
			// review finding: aplikáciu verdiktu robí jediný helper
			// (pôvodné in-loop okno bolo zrušené).
			verdict := DeriveSurvivorVerdict(tc.hypotheses, tc.known, nil, nil, nil, nil, nil)
			ApplySurvivorVerdictToReport(&rep, verdict)
			if rep.RootCause.Status != tc.wantStatus {
				t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, tc.wantStatus)
			}
			if !tc.wantPenalty {
				assertNotPenalized(t, rep, 0.9)
				return
			}
			assertPenalized(t, rep, 0.9*confidenceDowngradeFactor, tc.wantReason)
		})
	}
}

// TestConfidencePenaltyDoubleDowngrade — report downgradovaný dvakrát v jednom
// behu (PROVEN→UNPROVEN survivor aritmetikou, potom UNPROVEN→UNRESOLVED):
// confidence sa násobí dvakrát, oba dôvody ostávajú v confidence_reason.
func TestConfidencePenaltyDoubleDowngrade(t *testing.T) {
	rep := FinalReport{
		RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
		Hypotheses: []Hypothesis{
			{ID: "H1", Status: StatusActive, EvidenceIDs: []string{"ev-1"}},
			{ID: "H2", Status: StatusActive, EvidenceIDs: []string{"ev-2"}},
		},
	}
	known := map[string]bool{"ev-1": true, "ev-2": true}
	// review finding: verdikt sa počíta raz nad plnými dátami a aplikuje
	// jediným helperom; dva rôzne behy nad zmenenými hypotézami ostávajú
	// platným dvojitým downgrade scenárom (penalizácia sa násobí per downgrade).
	ApplySurvivorVerdictToReport(&rep, DeriveSurvivorVerdict(rep.Hypotheses, known, nil, nil, nil, nil, nil))
	if rep.RootCause.Status != StatusUnproven {
		t.Fatalf("prvý downgrade: status=%q, čakám %q", rep.RootCause.Status, StatusUnproven)
	}
	// Druhý downgrade: UNPROVEN → jediný survivor bez overeného dôkazu (strict
	// unbacked vetva R1) — ELIMINATED_ALL (R2) by bol laterálny rank (2 = 2) a
	// DowngradeRootCause ho odmietne.
	rep.Hypotheses = []Hypothesis{{ID: "H1", Status: StatusActive}}
	ApplySurvivorVerdictToReport(&rep, DeriveSurvivorVerdict(rep.Hypotheses, known, nil, nil, nil, nil, nil))
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("druhý downgrade: status=%q, čakám %q", rep.RootCause.Status, StatusUnresolved)
	}
	assertPenalized(t, rep, 0.9*confidenceDowngradeFactor*confidenceDowngradeFactor,
		"downgrade: PROVEN→UNPROVEN (survivor aritmetika)",
		"downgrade: UNPROVEN→UNRESOLVED (survivor aritmetika)")
}

// TestConfidencePenaltyVerifierApproval — PROVEN-zachovávajúca cesta kvóra
// (approved) nesmie penalizovať: confidence aj anotácia bez zmeny.
func TestConfidencePenaltyVerifierApproval(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}
	rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}
	loop.applyVerifierApproval(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x")
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("root_cause.status=%q, čakám %q", rep.RootCause.Status, StatusProven)
	}
	assertNotPenalized(t, rep, 0.9)
}

// TestSynthesizeReportConfidenceAnnotation — syntetizovaný report (budget/turn/
// wall exhaust) nesie kalibrovanú konštantu 0.3 (žiadne ďalšie násobenie) +
// anotáciu pôvodu hodnoty.
func TestSynthesizeReportConfidenceAnnotation(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}, limits: investigate.DefaultBudgetLimits()}
	guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
	guard.Begin(time.Now())
	rep := loop.synthesizeReport(guard, []string{"finding"}, []string{"ev-1"}, "budget exhausted", nil)
	if rep.RootCause.Confidence != 0.3 {
		t.Fatalf("confidence=%v, čakám kalibrovanú konštantu 0.3", rep.RootCause.Confidence)
	}
	if !rep.ConfidenceAdjusted {
		t.Fatal("confidence_adjusted=false, čakám true (syntetický report nie je modelová confidence)")
	}
	if !strings.Contains(rep.ConfidenceReason, "budget vyčerpaný") {
		t.Fatalf("confidence_reason=%q neobsahuje dôvod budget exhaust", rep.ConfidenceReason)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
