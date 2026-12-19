// AK-A (M1a pre-gate, note 7345 finding 1) — dôkaz sémantického
// rozdielu: na fixture, kde POST-gate populácia (claims[] po ApplyDowngrade)
// dáva citation_integrity = 1.0, PRE-gate populácia (claims[] + odmietnuté
// claimy) musí dať < 1.0. Fixture pokrýva OBE cesty downgradu:
//  1. report.json rejected_claims[] (review finding #209 D3) — post-#209 reporty
//  2. E-06 hypotéza so statusom REJECTED_CLAIM — pre-#209 dumpy,
//
// plus dedup prípad, keď ten istý claim nesú obe miesta (nesmie sa počítať 2×).
//
// Bez build tagu: beží v `go test ./internal/qualityreplay/` (žiadny 20 MB
// korpus, len syntetické riadky v pamäti).
package qualityreplay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// akAPassQuote / akAPassClaimText — text, ktorý v mini korpuse prechádza gate
// (doslovný citát z evidence + entita svc-a prítomná v báze).
const (
	akAPassClaimText = "svc-a status=500 error=timeout"
	akAPassQuote     = "status=500 error=timeout"
	akAEvidenceText  = "2026-10-21T12:00:00Z svc-a status=500 error=timeout"
)

// akAEvidence — jedna korpusová evidence (tvar z testdata/mini: {"text": ...}).
func akAEvidence(id string) Evidence {
	raw, err := json.Marshal(map[string]string{"text": akAEvidenceText})
	if err != nil {
		panic(err)
	}
	return Evidence{
		ID:        id,
		Tool:      "loki_query",
		Query:     `{service_name="svc-a"}`,
		TS:        "2026-10-21T12:00:00Z",
		RawResult: json.RawMessage(raw),
	}
}

// akAPassingClaim — claim, ktorý gate prepustí (post-gate claims[]).
func akAPassingClaim(evID string) agentloop.Claim {
	return agentloop.Claim{
		Text:           akAPassClaimText,
		EvidenceIDs:    []string{evID},
		QuotedEvidence: []string{akAPassQuote},
	}
}

// akARejectedHypothesis — odmietnutý claim v tvare, ktorý gate odmietne
// (quoted_evidence nesedí s bázou → excerpt_mismatch).
func akARejectedHypothesis(id, text, evID string) agentloop.Hypothesis {
	return agentloop.Hypothesis{
		ID:             id,
		Text:           text,
		Status:         agentloop.StatusRejectedClaim,
		EvidenceIDs:    []string{evID},
		QuotedEvidence: []string{"zzz-nonexistent-token-absent-from-evidence"},
	}
}

// akACorpus — 2 investigácie: A nesie rejected claim v reporte (post-#209),
// B nesie rejected claim ako E-06 riadok AJ v reporte (dedup), každá má práve
// 1 claim v claims[] (post-gate populácia = 100 % PASS).
func akACorpus(t *testing.T) *Corpus {
	t.Helper()
	evAID, evBID := "ev-ak-a", "ev-ak-b"

	rejectedA := akARejectedHypothesis("claim-2", "svc-a latency p99=100ms", evAID)
	rejectedB := akARejectedHypothesis("claim-2", "svc-a restart count=7", evBID)

	invA := Investigation{
		SchemaVersion:   ManifestSchemaVersion,
		InvestigationID: "ak-a-post209",
		Report: &Report{
			ID:              "rep-ak-a",
			InvestigationID: "ak-a-post209",
			RootCauseStatus: agentloop.StatusUnresolved,
			Final: agentloop.FinalReport{
				RootCause:      agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "svc-a"},
				Claims:         []agentloop.Claim{akAPassingClaim(evAID)},
				RejectedClaims: []agentloop.Hypothesis{rejectedA},
			},
		},
		Evidence: []Evidence{akAEvidence(evAID)},
	}
	invB := Investigation{
		SchemaVersion:   ManifestSchemaVersion,
		InvestigationID: "ak-b-pre209-dedup",
		Report: &Report{
			ID:              "rep-ak-b",
			InvestigationID: "ak-b-pre209-dedup",
			RootCauseStatus: agentloop.StatusUnresolved,
			Final: agentloop.FinalReport{
				RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "svc-a"},
				Claims:    []agentloop.Claim{akAPassingClaim(evBID)},
				// Ten istý claim ako E-06 riadok nižšie → musí sa počítať raz.
				RejectedClaims: []agentloop.Hypothesis{
					{
						ID:             "claim-2",
						Text:           "svc-a restart count=7",
						Status:         agentloop.StatusRejectedClaim,
						EvidenceIDs:    []string{evBID},
						QuotedEvidence: []string{"zzz-nonexistent-token-absent-from-evidence"},
					},
				},
			},
		},
		Evidence: []Evidence{akAEvidence(evBID)},
		// Pre-#209 cesta: downgradovaný claim perzistovaný ako hypotéza.
		Hypotheses: []Hypothesis{
			{
				ID:             rejectedB.ID,
				Ord:            2,
				Text:           rejectedB.Text,
				Status:         rejectedB.Status,
				EvidenceIDs:    rejectedB.EvidenceIDs,
				QuotedEvidence: []json.RawMessage{json.RawMessage(`"zzz-nonexistent-token-absent-from-evidence"`)},
			},
		},
	}

	c := &Corpus{
		Manifest: Manifest{
			Counts: ManifestCounts{InvestigationsTotal: 2, WithReport: 2},
		},
		Investigations: []Investigation{invA, invB},
		evidenceIndex:  make(map[string]corpusEvidence),
	}
	for _, inv := range c.Investigations {
		if err := c.indexEvidence(inv); err != nil {
			t.Fatalf("indexEvidence(%s): %v", inv.InvestigationID, err)
		}
	}
	return c
}

// TestM1aPreGatePopulationAK_A — sémantický diferenciál: post-gate M1a = 1.0
// (2/2 claimy prežili gate), pre-gate M1a < 1.0 (2/4 — dva odmietnuté claimy
// nesú svoje FAIL verdikty). Presne to je chyba, ktorú note 7345 vytkol.
func TestM1aPreGatePopulationAK_A(t *testing.T) {
	c := akACorpus(t)
	res, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	m := ComputeMetrics(c, res).M1a

	// Stará (post-gate) populácia: tautologicky 100 % — dôkaz pôvodného defektu.
	if res.ClaimsTotal != 2 || res.ClaimsPass != 2 {
		t.Fatalf("post-gate replay = %d/%d, fixture má mať 2/2 (inak diferenciál nedokazuje nič)", res.ClaimsPass, res.ClaimsTotal)
	}
	// Nová (pre-gate) populácia: 2 PASS zo 4 claimov (2 odmietnuté FAILujú).
	if res.PreGateClaimsTotal != 4 || res.PreGateClaimsPass != 2 {
		t.Fatalf("pre-gate replay = %d/%d, chcem 2/4", res.PreGateClaimsPass, res.PreGateClaimsTotal)
	}
	if m.Status != StatusOK {
		t.Fatalf("M1a status = %q, chcem %q", m.Status, StatusOK)
	}
	assertRatio(t, m, 2, 4)
	if m.Value == nil || *m.Value >= 1.0 {
		t.Fatalf("M1a = %v, pre-gate populácia s odmietnutými claimmi NESMIE byť 1.0", m.Value)
	}
}

// TestPreGateClaimsDedup — ten istý odmietnutý claim v rejected_claims[] aj v
// E-06 (REJECTED_CLAIM) sa počíta raz; poradie je deterministické.
func TestPreGateClaimsDedup(t *testing.T) {
	c := akACorpus(t)
	for _, inv := range c.Investigations {
		got := preGateClaims(inv)
		want := len(inv.Report.Final.Claims) + 1
		if len(got) != want {
			t.Fatalf("%s: pre-gate claimov = %d, chcem %d (jeden odmietnutý, dedup oboch ciest)", inv.InvestigationID, len(got), want)
		}
		if len(got) == 0 || got[0].Text != akAPassClaimText {
			t.Fatalf("%s: prvý pre-gate claim musí byť claims[0] (%q), dostal %q", inv.InvestigationID, akAPassClaimText, got[0].Text)
		}
	}
}

// TestPreGateClaimsNoRejectsKeepsPostGate — report bez odmietnutých claimov:
// pre-gate populácia == claims[], dĺžky sedia (gate sa neopakuje).
func TestPreGateClaimsNoRejectsKeepsPostGate(t *testing.T) {
	c := akACorpus(t)
	inv := c.Investigations[0]
	inv.Report.Final.RejectedClaims = nil
	res := replayInvestigation(context.Background(), inv, c.EvidenceStore())
	if res.PreGateClaimsTotal != 1 || res.PreGateClaimsPass != 1 || res.PreGateClaimsFailed != 0 {
		t.Fatalf("pre-gate bez odmietnutých claimov = %d/%d (failed %d), chcem 1/1 (0)",
			res.PreGateClaimsPass, res.PreGateClaimsTotal, res.PreGateClaimsFailed)
	}
	if res.ClaimsTotal != 1 || res.ClaimsPass != 1 {
		t.Fatalf("post-gate = %d/%d, chcem 1/1", res.ClaimsPass, res.ClaimsTotal)
	}
}

// TestPreGateClaimsAbandonedDescriptive — review finding #218 nález 7: E-06 riadok so
// statusom ABANDONED (migrácia 000040) je obyčajná hypotéza — pre-gate
// rekonštrukcia claimov ho NESMIE vrátiť ako odmietnutý claim (replay statusy
// číta deskriptívne, špeciálne rozlišuje len REJECTED_CLAIM; žiadny enum
// switch case netreba). Dedup REJECTED_CLAIM riadku s rejected_claims[] ostáva.
func TestPreGateClaimsAbandonedDescriptive(t *testing.T) {
	inv := Investigation{
		InvestigationID: "inv-abandoned",
		Report: &Report{Final: agentloop.FinalReport{
			Claims:         []agentloop.Claim{{Text: "preživší claim"}},
			RejectedClaims: []agentloop.Hypothesis{{Text: "odmietnutý claim"}},
		}},
		Hypotheses: []Hypothesis{
			{ID: "H1", Ord: 1, Text: "opustená hypotéza", Status: agentloop.StatusAbandoned},
			{ID: "H2", Ord: 2, Text: "odmietnutý claim", Status: agentloop.StatusRejectedClaim},
		},
	}
	got := preGateClaims(inv)
	if len(got) != 2 {
		t.Fatalf("pre-gate claimov = %d, chcem 2 (claims[0] + rejected_claims[0]; ABANDONED sa nepočíta)", len(got))
	}
	for _, claim := range got {
		if claim.Text == "opustená hypotéza" {
			t.Fatalf("ABANDONED hypotéza sa nesmie rekonštruovať ako claim: %+v", got)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
