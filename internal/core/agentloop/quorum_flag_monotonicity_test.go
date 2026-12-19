package agentloop

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// review finding (system rule 2) — flag monotonicita kvórových vetiev
// žiadna vetva nesmie vynulovať Degraded/UnverifiedClaims, ktoré nastavil
// skorší signál. Approval je explicitný upgrade stavu verdiktu (podmienka:
// žiadne citačné zlyhanie + approved), ale flag prežíva; hard reject sám
// žiadny flag nenastavuje, takže v normálnom behu (flagy false) ostáva čistý.

// TestER44VerifierApprovalPreservesDegraded — pre-set Degraded (sub-agent
// kolízia) prežíva approved verdikt aj s DegradedKind; verdict sa nastaví.
func TestER44VerifierApprovalPreservesDegraded(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}
	rep := FinalReport{Degraded: true, DegradedKind: DegradedKindQuorumChainCollision}

	loop.applyVerifierApproval(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x")

	if !rep.Degraded {
		t.Fatal("Degraded=false, čakám true (rule 2: approval nesmie vynulovať flag)")
	}
	if rep.DegradedKind != DegradedKindQuorumChainCollision {
		t.Fatalf("DegradedKind=%q, čakám %q (kind carry sa nesmie stratiť)",
			rep.DegradedKind, DegradedKindQuorumChainCollision)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictApproved)
	}
}

// TestER44VerifierApprovalCleanReportStaysClean — bez pre-set flagu approval
// ostáva čistý (žiadny Degraded, prázdny kind) — ochrana proti opačnému driftu.
func TestER44VerifierApprovalCleanReportStaysClean(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}
	rep := FinalReport{}

	loop.applyVerifierApproval(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x")

	if rep.Degraded {
		t.Fatal("Degraded=true, čakám false (žiadny predchádzajúci signál)")
	}
	if rep.DegradedKind != "" {
		t.Fatalf("DegradedKind=%q, čakám prázdne", rep.DegradedKind)
	}
}

// TestER44VerifierHardRejectPreservesFlags — hard reject (unknown_evidence)
// downgraduje status, ale prednastavené flagy (gate_unavailable / kolízia)
// prežívajú; bez pre-set flagov ostáva report bez flagu a bez review cesty.
func TestER44VerifierHardRejectPreservesFlags(t *testing.T) {
	parsed := verifierVerdictPayload{
		Verdict: verifierVerdictRejected,
		Reason:  "phantom id",
		CitationFailures: []VerifierCitationFailure{
			{ClaimIndex: 0, EvidenceID: "E7", Kind: verifierCitationKindUnknownEvidence},
		},
	}

	t.Run("prednastavené flagy prežívajú", func(t *testing.T) {
		loop := &AgentLoop{log: nopLogger{}}
		rep := FinalReport{
			RootCause:        RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9},
			Degraded:         true,
			DegradedKind:     DegradedKindQuorumChainCollision,
			UnverifiedClaims: true,
		}

		loop.applyVerifierHardReject(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x", "producer-y", parsed)

		if rep.RootCause.Status != StatusUnresolved {
			t.Fatalf("status=%q, čakám %q", rep.RootCause.Status, StatusUnresolved)
		}
		if !rep.Degraded {
			t.Fatal("Degraded=false, čakám true (rule 2: hard reject nesmie vynulovať flag)")
		}
		if rep.DegradedKind != DegradedKindQuorumChainCollision {
			t.Fatalf("DegradedKind=%q, čakám %q", rep.DegradedKind, DegradedKindQuorumChainCollision)
		}
		if !rep.UnverifiedClaims {
			t.Fatal("UnverifiedClaims=false, čakám true (skorší fail-closed signál prežíva)")
		}
	})

	t.Run("bez predchádzajúceho flagu ostáva čistý", func(t *testing.T) {
		loop := &AgentLoop{log: nopLogger{}}
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}

		loop.applyVerifierHardReject(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x", "producer-y", parsed)

		if rep.Degraded || rep.UnverifiedClaims || rep.DegradedKind != "" {
			t.Fatalf("flagy po hard rejecte: degraded=%v unverified=%v kind=%q, čakám false/false/\"\"",
				rep.Degraded, rep.UnverifiedClaims, rep.DegradedKind)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
