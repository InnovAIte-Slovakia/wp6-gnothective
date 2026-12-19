// Testy hrán replay cesty (M1a pre-gate, MR !220 QG new_coverage)
// report_missing, gate error (fail-loud konzervatívny FAIL), pre-gate gate
// error (chyba store len pri odmietnutom claimе), E-06 REJECTED_CLAIM
// rekonštrukcia s quotedStrings, quotedStrings konverzia jsonb poľa a
// lookup miss. Bez času a bez siete — všetko in-memory, deterministické.
package qualityreplay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// failingStore — citation.EvidenceStore, ktorý vždy zlyhá (simulácia nedostupného
// store). Gate musí chybu propagovať, replay ju musí klasifikovať ako FAIL.
type failingStore struct {
	err error
}

var _ citation.EvidenceStore = failingStore{}

func (s failingStore) Get(context.Context, string) (citation.Material, bool, error) {
	return citation.Material{}, false, s.err
}

func (s failingStore) GetGroundingRaw(context.Context, string) ([]byte, bool, bool, error) {
	return nil, false, false, s.err
}

// selectiveFailStore — zlyhá LEN pre jedno evidence id (rejected claim), ostatné
// deleguje na reálny korpusový store. Tak sa dostane post-gate gate PASS a
// pre-gate gate ERROR v jednom behu.
type selectiveFailStore struct {
	base   citation.EvidenceStore
	failID string
	err    error
}

func (s selectiveFailStore) Get(ctx context.Context, id string) (citation.Material, bool, error) {
	if id == s.failID {
		return citation.Material{}, false, s.err
	}
	return s.base.Get(ctx, id)
}

func (s selectiveFailStore) GetGroundingRaw(ctx context.Context, id string) ([]byte, bool, bool, error) {
	return s.base.GetGroundingRaw(ctx, id)
}

// TestReplayNilContext — nil context je chyba (fail-loud, žiadny tichý beh).
func TestReplayNilContext(t *testing.T) {
	c := &Corpus{}
	// SA1012 zámer: nil context je predmet testu (fail-loud guard), nie produkčné volanie.
	res, err := c.Replay(nil) //nolint:staticcheck // nil context je predmet testu
	if err == nil {
		t.Fatalf("Replay(nil) musí vrátiť chybu, dostal %+v", res)
	}
	if res != nil {
		t.Fatalf("Replay(nil) musí vrátiť nil výsledok, dostal %+v", res)
	}
	if !strings.Contains(err.Error(), "nil context") {
		t.Fatalf("chyba %q neobsahuje 'nil context'", err)
	}
}

// TestReplayReportMissingCountsGateError — investigácia bez reportu: replay ju
// nesmie ticho preskočiť — GateError=report_missing a GateErrorCount sa počíta
// (Replay agreguje chyby pre metrics.json).
func TestReplayReportMissingCountsGateError(t *testing.T) {
	c := &Corpus{Investigations: []Investigation{{InvestigationID: "edge-no-report"}}}
	res, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if res.GateErrorCount != 1 {
		t.Fatalf("GateErrorCount = %d, chcem 1 (report_missing sa musí počítať)", res.GateErrorCount)
	}
	if len(res.Investigations) != 1 {
		t.Fatalf("investigations = %d, chcem 1", len(res.Investigations))
	}
	ir := res.Investigations[0]
	if ir.GateError != "report_missing" {
		t.Fatalf("GateError = %q, chcem report_missing", ir.GateError)
	}
	if ir.ClaimsFailed != ir.ClaimsTotal || ir.PreGateClaimsFailed != ir.PreGateClaimsTotal {
		t.Fatalf("chybový replay musí mať všetky claimy FAIL: post=%d/%d pre=%d/%d",
			ir.ClaimsFailed, ir.ClaimsTotal, ir.PreGateClaimsFailed, ir.PreGateClaimsTotal)
	}
}

// TestReplayInvestigationGateErrorFailsAll — chyba store počas gate: žiadny
// verdikt, všetky claimy FAIL (konzervatívny smer, nikdy falošný PASS).
func TestReplayInvestigationGateErrorFailsAll(t *testing.T) {
	inv := Investigation{
		InvestigationID: "edge-gate-error",
		Report: &Report{Final: agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "svc-a"},
			Claims: []agentloop.Claim{
				akAPassingClaim("ev-ok"),
				{Text: "svc-a restart count=7", EvidenceIDs: []string{"ev-ok"}},
			},
		}},
	}
	ir := replayInvestigation(context.Background(), inv, failingStore{err: errors.New("store down")})
	if !strings.Contains(ir.GateError, "store down") {
		t.Fatalf("GateError = %q, musí niesť príčinu store chyby", ir.GateError)
	}
	if ir.ClaimsTotal != 2 || ir.ClaimsPass != 0 || ir.ClaimsFailed != 2 {
		t.Fatalf("claims pass/total = %d/%d (failed %d), chcem 0/2 (2)",
			ir.ClaimsPass, ir.ClaimsTotal, ir.ClaimsFailed)
	}
	if len(ir.Verdicts) != 0 {
		t.Fatalf("chybový gate nesmie vyrobiť verdikty: %+v", ir.Verdicts)
	}
	if ir.PreGateClaimsPass != 0 || ir.PreGateClaimsFailed != 2 {
		t.Fatalf("pre-gate pri gate chybe = %d pass / %d fail, chcem 0/2",
			ir.PreGateClaimsPass, ir.PreGateClaimsFailed)
	}
}

// TestReplayPreGateErrorOnlyRejectedEvidence — post-gate gate prejde (claims[]
// cite ev-ok), pre-gate replay zlyhá na evidence odmietnutého claimu: pre-gate
// počty sú všetko FAIL a GateError nesie prefix "pre_gate: " (pôvodná post-gate
// chyba sa neprepisuje).
func TestReplayPreGateErrorOnlyRejectedEvidence(t *testing.T) {
	c := &Corpus{evidenceIndex: make(map[string]corpusEvidence)}
	if err := c.indexEvidence(Investigation{
		InvestigationID: "seed",
		Evidence:        []Evidence{akAEvidence("ev-ok")},
	}); err != nil {
		t.Fatalf("indexEvidence: %v", err)
	}
	inv := Investigation{
		InvestigationID: "edge-pregate-error",
		Report: &Report{Final: agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "svc-a"},
			Claims:    []agentloop.Claim{akAPassingClaim("ev-ok")},
			RejectedClaims: []agentloop.Hypothesis{{
				ID:             "claim-2",
				Text:           "svc-a latency p99=100ms",
				Status:         agentloop.StatusRejectedClaim,
				EvidenceIDs:    []string{"ev-broken"},
				QuotedEvidence: []string{"zzz-nonexistent-token"},
			}},
		}},
	}
	store := selectiveFailStore{base: c.EvidenceStore(), failID: "ev-broken", err: errors.New("store down")}
	ir := replayInvestigation(context.Background(), inv, store)

	if ir.ClaimsTotal != 1 || ir.ClaimsPass != 1 || ir.ClaimsFailed != 0 {
		t.Fatalf("post-gate = %d/%d (failed %d), chcem 1/1 (0)",
			ir.ClaimsPass, ir.ClaimsTotal, ir.ClaimsFailed)
	}
	if ir.PreGateClaimsTotal != 2 || ir.PreGateClaimsPass != 0 || ir.PreGateClaimsFailed != 2 {
		t.Fatalf("pre-gate = %d/%d (failed %d), chcem 0/2 (2)",
			ir.PreGateClaimsPass, ir.PreGateClaimsTotal, ir.PreGateClaimsFailed)
	}
	if !strings.HasPrefix(ir.GateError, "pre_gate: ") {
		t.Fatalf("GateError = %q, musí mať prefix 'pre_gate: '", ir.GateError)
	}
	if !strings.Contains(ir.GateError, "store down") {
		t.Fatalf("GateError = %q, musí niesť príčinu store chyby", ir.GateError)
	}
}

// TestPreGateClaimsNilReport — investigácia bez reportu nemá pre-gate populáciu.
func TestPreGateClaimsNilReport(t *testing.T) {
	if got := preGateClaims(Investigation{InvestigationID: "x"}); got != nil {
		t.Fatalf("preGateClaims bez reportu = %+v, chcem nil", got)
	}
}

// TestPreGateClaimsRejectedHypothesisQuoted — pre-#209 cesta: E-06 riadok so
// statusom REJECTED_CLAIM (mimo rejected_claims[]) sa rekonštruuje ako claim;
// quoted_evidence (jsonb pole) sa dekóduje cez quotedStrings — ne-reťazcový
// element sa preskočí.
func TestPreGateClaimsRejectedHypothesisQuoted(t *testing.T) {
	inv := Investigation{
		InvestigationID: "edge-pregate-e06",
		Report: &Report{Final: agentloop.FinalReport{
			RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "svc-a"},
			Claims:    []agentloop.Claim{akAPassingClaim("ev-ok")},
		}},
		Hypotheses: []Hypothesis{
			// Iný status = nie je odmietnutý claim → ignoruje sa.
			{ID: "survivor", Text: "svc-a je zdravé", Status: agentloop.StatusActive, EvidenceIDs: []string{"ev-ok"}},
			{
				ID:             "e06-1",
				Text:           "svc-a restart count=7",
				Status:         agentloop.StatusRejectedClaim,
				EvidenceIDs:    []string{"ev-ok"},
				QuotedEvidence: []json.RawMessage{json.RawMessage(`"quoted text"`), json.RawMessage(`7`)},
			},
		},
	}
	got := preGateClaims(inv)
	if len(got) != 2 {
		t.Fatalf("pre-gate claimov = %d, chcem 2 (claims[] + E-06 rejected)", len(got))
	}
	if got[0].Text != akAPassClaimText {
		t.Fatalf("poradie: prvý claim = %q, chcem %q", got[0].Text, akAPassClaimText)
	}
	if got[1].Text != "svc-a restart count=7" {
		t.Fatalf("E-06 claim text = %q", got[1].Text)
	}
	wantQuotes := []string{"quoted text"}
	if len(got[1].QuotedEvidence) != len(wantQuotes) || got[1].QuotedEvidence[0] != wantQuotes[0] {
		t.Fatalf("quoted_evidence = %v, chcem %v (ne-reťazcový element sa preskakuje)", got[1].QuotedEvidence, wantQuotes)
	}
}

// TestQuotedStrings — jsonb pole raw hodnôt: prázdny vstup = nil, reťazce sa
// zachovajú v poradí, ne-reťazcové hodnoty sa preskočia.
func TestQuotedStrings(t *testing.T) {
	tests := []struct {
		name string
		raw  []json.RawMessage
		want []string
	}{
		{name: "nil", raw: nil, want: nil},
		{name: "prazdne", raw: []json.RawMessage{}, want: nil},
		{
			name: "mix",
			raw: []json.RawMessage{
				json.RawMessage(`"alpha"`),
				json.RawMessage(`42`),
				json.RawMessage(`{"k":"v"}`),
				json.RawMessage(`"beta"`),
			},
			want: []string{"alpha", "beta"},
		},
		{
			// POZOR: `null` NIE je chyba pri unmarshale do string (nechá ""),
			// preto sú ne-reťazcové prípady bool a číslo (tie chybu vrátia).
			name: "iba_ne-retezce",
			raw:  []json.RawMessage{json.RawMessage(`true`), json.RawMessage(`false`)},
			want: []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := quotedStrings(tc.raw)
			if len(got) != len(tc.want) {
				t.Fatalf("quotedStrings(%v) = %v, chcem %v", tc.raw, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("quotedStrings(%v)[%d] = %q, chcem %q", tc.raw, i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestClaimsNilReport — bez reportu nie sú claimy (prázdny, nie panic).
func TestClaimsNilReport(t *testing.T) {
	if got := (Investigation{InvestigationID: "x"}).claims(); got != nil {
		t.Fatalf("claims bez reportu = %+v, chcem nil", got)
	}
}

// TestInvestigationReplayMiss — lookup neexistujúceho investigation_id vráti
// false + zero value (metriky sa nesmú trafiť do cudzieho replayu).
func TestInvestigationReplayMiss(t *testing.T) {
	res := &ReplayResult{Investigations: []InvestigationReplay{{InvestigationID: "a", ClaimsTotal: 3}}}
	if _, ok := res.InvestigationReplay("a"); !ok {
		t.Fatalf("lookup existujúceho id musí vrátiť true")
	}
	got, ok := res.InvestigationReplay("missing")
	if ok {
		t.Fatalf("lookup neexistujúceho id musí vrátiť false")
	}
	if got.InvestigationID != "" || got.ClaimsTotal != 0 {
		t.Fatalf("miss musí vrátiť zero value, dostal %+v", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
