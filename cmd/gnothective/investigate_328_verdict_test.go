package main

// investigate_328_verdict_test.go — end-to-end (reportSinkAdapter
// gateDraftVerdicts, fakeEvidenceRepo, žiadna DB): oba mechanizmy RCA.
//
//  1. Tvar živého prípadu 57a0d43b: 1 PROVEN držiteľ + 1 ELIMINATED rival,
//     ktorého counter-claim cituje dôkaz ZDIEĽANÝ s držiteľom a jeho citát je
//     zoznam IP adries (claim abstrahuje "multiple A/AAAA addresses"). Pred
//     fixom: quote-support flag → holder UNVERIFIED → UNRESOLVED. Po fixe:
//     R-c summary tolerancia (tolerant-pass, NIE flag) + rival-side failure
//     scoping → PROVEN.
//  2. Viditeľnosť rejectu: keď flag verdikt naozaj zúžil, verdict_reason nesie
//     per-claim segment s claim_index/evidence_id/kind/reason (AC #328).

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// issue328LokiRaw — dôkaz držiteľa (claim[0] quote je verbatim podreťazec).
const issue328LokiRaw = `level=error msg="getaddrinfo ENOTFOUND observability.example.local" component=exporter`

// issue328DNSRaw — zdieľaný dôkaz držiteľa AJ rivalovho counter-claimu.
// Obsahuje host aj IP zoznam, takže claim[1] prejde entitný aj excerpt gate
// (presne ako v živom behu — flag vzniká len na PASS claime).
const issue328DNSRaw = `dns_resolve cloud.google.com -> 142.250.130.101, 142.250.130.100, 142.250.130.102`

// TestIssue328LiveCaseShapeProven — AC #328: 1 PROVEN + 1 overene ELIMINATED
// (counter-claim cite na zdieľaný dôkaz) ⇒ PROVEN, tolerant-pass merateľný,
// žiadny quote-support failure flag.
func TestIssue328LiveCaseShapeProven(t *testing.T) {
	holderID := "01a2173c-14c2-7e93-be53-4ce4ac48384a"
	sharedID := "01a21739-b8a8-7feb-9f79-e95da34cddb8"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, holderID, issue328LokiRaw),
		er85EvidenceRow(t, sharedID, issue328DNSRaw),
	)
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   "Cluster-internal DNS fails to resolve observability.example.local.",
			Confidence:  0.9,
			EvidenceIDs: []string{holderID, sharedID},
		},
		Claims: []agentloop.Claim{
			{
				Text:           "The incident pod logs 'getaddrinfo ENOTFOUND observability.example.local' repeatedly.",
				EvidenceIDs:    []string{holderID},
				QuotedEvidence: []string{"getaddrinfo ENOTFOUND observability.example.local"},
			},
			{
				Text:           "External DNS works: cloud.google.com resolves to multiple A/AAAA addresses.",
				EvidenceIDs:    []string{sharedID},
				QuotedEvidence: []string{"142.250.130.101, 142.250.130.100, 142.250.130.102"},
			},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: agentloop.StatusProven, EvidenceIDs: []string{holderID, sharedID}},
			{
				ID: "H2", Status: "eliminated", EliminatedBy: []string{sharedID},
				EliminationReason: "cloud.google.com resolves successfully to 142.250.130.101 etc., so external DNS resolution is healthy; the failure is internal-only.",
			},
		},
	}

	out, passed, verdicts := sink.gateDraftVerdicts(context.Background(), "inv-328-case1", report)
	if !passed {
		t.Fatalf("passed=false; verdicts=%+v", verdicts)
	}
	for _, v := range verdicts {
		if !v.Pass {
			t.Fatalf("claim %d FAIL: %s", v.ClaimIndex, v.Reason)
		}
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (issue #328: 1 PROVEN + overená eliminácia)", out.RootCause.Status)
	}
	if out.QuoteSupportFlags != nil {
		t.Fatalf("quote_support_flags=%+v, čakám nil (R-c tolerancia, žiadny failure)", out.QuoteSupportFlags)
	}
	if len(out.QuoteSupportTolerances) != 1 {
		t.Fatalf("quote_support_tolerances=%+v, čakám 1 tolerant-pass záznam", out.QuoteSupportTolerances)
	}
	tol := out.QuoteSupportTolerances[0]
	if tol.Kind != citation.QuoteSupportKindSummaryTolerated || tol.ClaimIndex != 1 {
		t.Fatalf("tolerance=%+v, čakám kind=%s claim_index=1", tol, citation.QuoteSupportKindSummaryTolerated)
	}
	if strings.Contains(out.VerdictReason, "quote-support") {
		t.Fatalf("verdict_reason=%q, quote-support sa nesmie objaviť pri PROVEN bez flagu", out.VerdictReason)
	}
}

// TestIssue328QuoteSupportRejectReasonVisible — AC #328: keď quote-support
// flag verdikt zúžil, verdict_reason nesie per-claim dôvod rejectu
// (claim_index + evidence_id + kind + overlap počty).
func TestIssue328QuoteSupportRejectReasonVisible(t *testing.T) {
	supportID := "01a16212-7e5c-72ad-9c54-01f60981861b"
	counterID := "01a16212-91c7-7ab9-a979-82f22cfd51af"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, supportID, er85SupportRaw),
		er85EvidenceRow(t, counterID, er85CounterRaw),
	)
	report := er85Report(supportID, counterID,
		"minio state RUNNING disk online heal complete", er85FabricatedClaim, er85SupportRaw)

	out, passed, _ := sink.gateDraftVerdicts(context.Background(), "inv-328-reason", report)
	if !passed {
		t.Fatal("passed=false, čakám true")
	}
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED", out.RootCause.Status)
	}
	wantParts := []string{
		"quote-support claim rejected",
		"claim_index=0",
		"evidence_id=" + supportID,
		"kind=" + citation.QuoteSupportKindDoesNotSupport,
		"reason=sharedAnchors=",
	}
	for _, part := range wantParts {
		if !strings.Contains(out.VerdictReason, part) {
			t.Fatalf("verdict_reason=%q neobsahuje %q", out.VerdictReason, part)
		}
	}
	if !strings.Contains(out.VerdictReason, "tokenOverlap=") {
		t.Fatalf("verdict_reason=%q neobsahuje overlap počty", out.VerdictReason)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
