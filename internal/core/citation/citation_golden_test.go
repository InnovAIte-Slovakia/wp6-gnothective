// GOLDEN citation-gate test (M3 learnings): overuje, že claim
// citujúci PRE-LOADED E-05 riadok near-verbatim prejde bránou (ratio ≥ 0.85) a
// report zostane PROVEN. Offline: in-memory fake EvidenceStore portu, žiadna DB
// ani LLM. Raw reťazce sú identické s golden seedom v
// cmd/gnothective/m3exit_check_test.go (m3Seed*Raw) — drift medzi nimi by
// rozbil e2e-reallm fuzzy match, preto sú tu ako konštanty testu.
package citation

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// Golden E-05 riadky (subset — EV1 je citovaný claimom nižšie).
const (
	goldenEV1ID  = "33333333-3333-4333-8333-333333333333"
	goldenEV1Raw = "gitaly health probe failed on gitaly-worker-3 at 2026-09-10T02:14:07Z"
	goldenEV2ID  = "44444444-4444-4444-8444-444444444444"
	goldenEV2Raw = "grpc status UNAVAILABLE code 14 reported on port 8095 after 5000ms deadline"
	goldenEV3ID  = "55555555-5555-4555-8555-555555555555"
	goldenEV3Raw = "gitaly-storage restart on gitaly-worker-3 at 2026-09-10T02:31:44Z cleared DEAD state"
)

// goldenStore — fake store s tromi pre-loaded golden riadkami.
func goldenStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{
		goldenEV1ID: []byte(goldenEV1Raw),
		goldenEV2ID: []byte(goldenEV2Raw),
		goldenEV3ID: []byte(goldenEV3Raw),
	}}
}

// TestGateGoldenNearVerbatimQuote — claim citujúci EV1 near-verbatim (agent
// dostal hint a prečítal riadok cez refetch_evidence) → PASS, ratio ≥
// DefaultThreshold, žiadny fallback downgrade (ApplyDowngrade changed=false,
// ROOT CAUSE PROVEN). requirement: porovnávacou zložkou je quoted_evidence
// snippet (doslovný fragment EV1), claim text nesie entitu svc:gitaly (entitný
// subset ⊆ EV1).
func TestGateGoldenNearVerbatimQuote(t *testing.T) {
	store := goldenStore()
	// Near-verbatim: kaze + interpunkcia sa menia, tokeny (vrátane hyphen/
	// underscore spelling) ostávajú — normalizácia dá identickú sekvenciu.
	claim := agentloop.Claim{
		Text:           "Gitaly health probe failed on gitaly-worker-3 at 2026-09-10T02:14:07Z.",
		EvidenceIDs:    []string{goldenEV1ID},
		QuotedEvidence: []string{"gitaly health probe failed on gitaly-worker-3"},
	}
	report := reportWithClaims(claim)

	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("claim citujúci golden EV1 near-verbatim musí PASS, got %+v", verdicts)
	}
	if verdicts[0].Ratio < DefaultThreshold {
		t.Fatalf("ratio = %.3f, want ≥ %.2f", verdicts[0].Ratio, DefaultThreshold)
	}
	if verdicts[0].EvidenceID != goldenEV1ID {
		t.Fatalf("evidenceID = %q, want %q", verdicts[0].EvidenceID, goldenEV1ID)
	}

	downgraded, changed := ApplyDowngrade(report, verdicts)
	if changed {
		t.Fatalf("PASS verdikt nesmie downgradovať report (changed=true, report=%+v)", downgraded)
	}
	if downgraded.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("root_cause_status = %q, want %q (žiadny downgrade)", downgraded.RootCause.Status, agentloop.StatusProven)
	}
	if len(downgraded.Claims) != 1 {
		t.Fatalf("claims = %d, want 1 (claim ostáva v claims[])", len(downgraded.Claims))
	}
}

// TestGateGoldenEv2NonQuoteFails — kontrolný negatív: claim citujúci EV1, ale
// quoted_evidence snippetom z EV2 (podobný tvar, iný obsah — grpc vs health
// probe) → ratio < prah → FAIL + ReasonExcerptMismatch. Dokazuje, že PASS
// vyššie nie je dôsledok falošnej zhody (raw ≤13 tokenov, ale rozdielne).
func TestGateGoldenEv2NonQuoteFails(t *testing.T) {
	store := goldenStore()
	report := reportWithClaims(agentloop.Claim{
		Text:           "grpc status UNAVAILABLE code 14 reported on port 8095 after 5000ms deadline",
		EvidenceIDs:    []string{goldenEV1ID}, // cituje EV1, snippet je EV2
		QuotedEvidence: []string{"grpc status UNAVAILABLE code 14"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("krížový claim (text EV2, id EV1) musí FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonExcerptMismatch {
		t.Fatalf("reason = %q, want %q", verdicts[0].Reason, ReasonExcerptMismatch)
	}
	if !strings.Contains(verdicts[0].Detail(), "below threshold") {
		t.Fatalf("detail = %q, want 'below threshold'", verdicts[0].Detail())
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
