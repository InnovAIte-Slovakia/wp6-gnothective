package citation

// Unit testy review finding: citačné zlyhania gate viazané na IDENTITU
// claimu (index + hash obsahu), nie na snapshot evidence_id.
//
// Pokrytie Zadania:
//  1. failure nesie ClaimIndex + ClaimHash (identita), evidence_id je len
//     diagnostika,
//  2. prepis claimu (nepoužitý claim / zmenený citovaný dôkaz / zmenený
//     quote / zmenený text) → failure sa ZAHODÍ (claim sa prehodnotil),
//  4. po prečistení nezostane žiadny platný failure → prázdny zoznam pre
//     adjudikátor (verdikt sa prepočíta; žiadny blind flip na tejto vrstve).

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// er86Claim — claim fixture s identitou (text + evidence + quote).
func er86Claim(text string, evidenceIDs []string, quoted ...string) agentloop.Claim {
	return agentloop.Claim{Text: text, EvidenceIDs: evidenceIDs, QuotedEvidence: quoted}
}

// er86FailureVerdict — FAIL verdikt pre claim index s daným reasonom.
func er86FailureVerdict(index int, evidenceID, reason string) Verdict {
	return Verdict{ClaimIndex: index, Text: "claim", Pass: false, Reason: reason, EvidenceID: evidenceID}
}

func TestClaimFailuresBindToClaimIdentity(t *testing.T) {
	gated := []agentloop.Claim{
		er86Claim("prvý claim", []string{"ev-a"}, "prvý claim"),
		er86Claim("druhý claim", []string{"ev-b"}, "druhý claim"),
	}
	failures := ClaimFailures([]Verdict{
		er86FailureVerdict(0, "ev-a", ReasonExcerptMismatch),
		{ClaimIndex: 1, Text: "druhý claim", Pass: true},
	}, gated)

	if len(failures) != 1 {
		t.Fatalf("failures=%d, čakám 1 (len FAIL verdikt)", len(failures))
	}
	f := failures[0]
	if f.ClaimIndex != 0 || f.ClaimHash == "" {
		t.Fatalf("identita failure = index %d hash %q, čakám index 0 + neprázdny hash", f.ClaimIndex, f.ClaimHash)
	}
	if f.EvidenceID != "ev-a" || f.Reason != ReasonExcerptMismatch {
		t.Fatalf("diagnostika failure = %q/%q, čakám ev-a/%s", f.EvidenceID, f.Reason, ReasonExcerptMismatch)
	}
	if !strings.Contains(f.Detail, "ev-a") {
		t.Fatalf("Detail %q nemá niesť diagnostický evidence_id", f.Detail)
	}
	// Identita je deterministická: ten istý claim → ten istý hash.
	if again := claimIdentityHash(gated[0]); again != f.ClaimHash {
		t.Fatalf("claimIdentityHash nie je deterministický: %q vs %q", again, f.ClaimHash)
	}
}

func TestLiveClaimFailuresDropsUnusedClaim(t *testing.T) {
	gated := []agentloop.Claim{er86Claim("odmietnutý claim", []string{"ev-a"})}
	failures := ClaimFailures([]Verdict{er86FailureVerdict(0, "ev-a", ReasonEvidenceNotFound)}, gated)

	// ApplyDowngrade claim odstránil → finálne claims[] ho neobsahujú.
	live := LiveClaimFailures(failures, nil)
	if len(live) != 0 {
		t.Fatalf("live failures=%d po odstránení claimu, čakám 0 (failure sa musí zahodiť)", len(live))
	}
	if details := ClaimFailureDetails(live); len(details) != 0 {
		t.Fatalf("ClaimFailureDetails=%v, čakám prázdne (žiadny platný failure)", details)
	}
}

func TestLiveClaimFailuresDropsRewrittenEvidence(t *testing.T) {
	gated := []agentloop.Claim{er86Claim("ten istý text claimu", []string{"ev-a"}, "ten istý text claimu")}
	failures := ClaimFailures([]Verdict{er86FailureVerdict(0, "ev-a", ReasonExcerptMismatch)}, gated)

	// Model prepísal citovaný dôkaz (ev-a → ev-b): claim sa prehodnotil.
	finalClaims := []agentloop.Claim{er86Claim("ten istý text claimu", []string{"ev-b"}, "ten istý text claimu")}
	if live := LiveClaimFailures(failures, finalClaims); len(live) != 0 {
		t.Fatalf("live failures=%d po zmene citovaného dôkazu, čakám 0 (claim sa prehodnotil)", len(live))
	}

	// Zmena quoted_evidence má rovnaký dôsledok (identita zahŕňa quote).
	finalRequoted := []agentloop.Claim{er86Claim("ten istý text claimu", []string{"ev-a"}, "iný quote")}
	if live := LiveClaimFailures(failures, finalRequoted); len(live) != 0 {
		t.Fatalf("live failures=%d po zmene quoted_evidence, čakám 0", len(live))
	}
}

func TestLiveClaimFailuresKeepsIdenticalClaim(t *testing.T) {
	gated := []agentloop.Claim{er86Claim("claim", []string{"ev-a"}, "claim")}
	failures := ClaimFailures([]Verdict{er86FailureVerdict(0, "ev-a", ReasonExcerptMismatch)}, gated)

	// Identický claim na tom istom indexe = failure je re-konštruovateľný.
	finalClaims := []agentloop.Claim{er86Claim("claim", []string{"ev-a"}, "claim")}
	live := LiveClaimFailures(failures, finalClaims)
	if len(live) != 1 {
		t.Fatalf("live failures=%d pre identický claim, čakám 1", len(live))
	}
	if details := ClaimFailureDetails(live); len(details) != 1 || details[0] != live[0].Detail {
		t.Fatalf("ClaimFailureDetails=%v, čakám detail live failure", details)
	}
}

func TestLiveClaimFailuresDropsShiftedClaim(t *testing.T) {
	gated := []agentloop.Claim{
		er86Claim("claim A", []string{"ev-a"}),
		er86Claim("claim B", []string{"ev-b"}),
	}
	failures := ClaimFailures([]Verdict{er86FailureVerdict(1, "ev-b", ReasonExcerptMismatch)}, gated)

	// Claim B sa posunul na index 0 (claim A odstránený) — identita (index+hash)
	// nesedí; failure je pre claim, ktorý v záverečných claims[] na tom indexe
	// nie je → zahodiť (gate ho prehodnotil v aktuálnom behu).
	shifted := []agentloop.Claim{er86Claim("claim B", []string{"ev-b"})}
	if live := LiveClaimFailures(failures, shifted); len(live) != 0 {
		t.Fatalf("live failures=%d po posune indexu, čakám 0", len(live))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
