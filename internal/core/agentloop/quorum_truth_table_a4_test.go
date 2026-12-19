// A3+A4 testy (review finding): citation_failures[] parse a JEDINÁ tabuľka pravdy
// mapovania verifier verdiktu (D2). Table-driven nad skriptovanými fakeLLM
// odpoveďami — každá bunka tabuľky má vlastný case; metric label sa overuje
// proti bounded setu {approved,rejected,degraded} a NULL row sa nepočíta.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// testPhantomEvidenceID — UUID, ktorý v EVIDENCE EXCERPTS nikdy neexistuje
// (AK-3: phantom evidence ID = halucinácia → hard reject).
const testPhantomEvidenceID = "01900000-0000-7000-8000-0000000000ff"

// testForeignEvidenceID — UUID, ktorý nie je evidence row žiadneho claimu
// (R-P2: objection s cudzou/neexistujúcou row nesie vlastný dôkaz = false).
const testForeignEvidenceID = "01900000-0000-7000-8000-0000000000ee"

// verifierJSON — verifier odpoveď s voliteľným citation_failures[] (raw JSON
// pole; "" = kľúč sa neemituje → legacy tvar odpovede).
func verifierJSON(verdict, reason, failures string) LLMResponse {
	body := `{"verdict":"` + verdict + `","reason":"` + reason + `"`
	if failures != "" {
		body += `,"citation_failures":` + failures
	}
	body += `}`
	return resp(body, 40, 40)
}

// verifierUnknownEvidence — AK-3 hard-reject odpoveď (phantom evidence_id).
func verifierUnknownEvidence() LLMResponse {
	return verifierJSON(verifierVerdictRejected, "phantom evidence id",
		`[{"claim_index":0,"evidence_id":"`+testPhantomEvidenceID+`","kind":"`+verifierCitationKindUnknownEvidence+`","quote":""}]`)
}

// testCitationFailures — dve ZNÁME citačné zlyhania (žiadne unknown_evidence).
const testCitationFailures = `[{"claim_index":0,"evidence_id":"` + testValidEvidenceID + `","kind":"missing_quote","quote":""},` +
	`{"claim_index":0,"evidence_id":"` + testValidEvidenceID + `","kind":"number_not_in_quote","quote":"42"}]`

// TestQuorumTruthTable_A4 — bunky (1)-(6) tabuľky pravdy. Každý case overuje
// report shape, metric label (práve jedno RecordVerdict alebo žiadne pri NULL)
// a prítomnosť očakávaných WARN správ.
func TestQuorumTruthTable_A4(t *testing.T) {
	cases := []struct {
		name           string
		verifier       LLMResponse
		wantStatus     string
		wantVerdict    string
		wantDegraded   bool
		wantKind       string
		wantUnverified bool
		wantWarns      []string
		wantMetric     []string
		wantReason     []string
		wantCaveat     []string
		wantFailures   int
	}{
		{
			name:         "cell2 approved bez failures → approved",
			verifier:     verifierJSON(verifierVerdictApproved, "ok", ""),
			wantStatus:   StatusProven,
			wantVerdict:  verifierVerdictApproved,
			wantDegraded: false,
			wantMetric:   []string{verifierVerdictApproved},
		},
		{
			name:           "cell3 rejected bez failures → unsupported rejection degraded",
			verifier:       verifierRejected(),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierUnsupportedRejection,
			wantUnverified: true,
			wantWarns:      []string{"unsupported_rejection"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantReason:     []string{"quorum disagreement (classification=degraded)", "objection without citation_failures"},
		},
		{
			// R-P2 prípad (i): objection nesie evidence_id VLASTNÉHO claimu →
			// strojová ownership kontrola prejde, bunka (4) sa nemení.
			name:           "cell4 rejected s known failures → degraded + failures summary",
			verifier:       verifierJSON(verifierVerdictRejected, "citácie nesedia", testCitationFailures),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierDegraded,
			wantUnverified: true,
			wantWarns:      []string{"quorum_disagreement"},
			wantMetric:     []string{verifierVerdictDegraded},
			// review finding (Zadanie 4): poznámka bunky (4) ide do caveats[].
			wantCaveat:   []string{"quorum disagreement (classification=degraded)", "2 citation failure(s)", "claim_index=0 kind=missing_quote"},
			wantFailures: 2,
		},
		{
			name:           "cell6 approved s failures → tabuľka je pravda + verdict_mismatch",
			verifier:       verifierJSON(verifierVerdictApproved, "ok", testCitationFailures),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierDegraded,
			wantUnverified: true,
			wantWarns:      []string{"verdict_mismatch", "quorum_disagreement"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantCaveat:     []string{"2 citation failure(s)"},
			wantFailures:   2,
		},
		{
			// R-P2 prípad (ii): objection bez evidence_id → unsupported
			// objection degrade (nie hard fail, nie contradicting evidence).
			name: "rp2 objection bez evidence_id → unsupported objection degraded",
			verifier: verifierJSON(verifierVerdictRejected, "claim nemá citáciu",
				`[{"claim_index":0,"evidence_id":"","kind":"missing_quote","quote":""}]`),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierUnsupportedRejection,
			wantUnverified: true,
			wantWarns:      []string{"unsupported_objection_no_evidence"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantReason:     []string{"objection without its own evidence_id (claim_index=0 evidence_id=(missing))"},
		},
		{
			// R-P2 prípad (iii): evidence_id sa neresolvuje na row claimu
			// (cudzia/neexistujúca row) → unsupported objection degrade.
			name: "rp2 objection s cudzím evidence_id → unsupported objection degraded",
			verifier: verifierJSON(verifierVerdictRejected, "citácia nesedí",
				`[{"claim_index":0,"evidence_id":"`+testForeignEvidenceID+`","kind":"quote_does_not_support","quote":"x"}]`),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierUnsupportedRejection,
			wantUnverified: true,
			wantWarns:      []string{"unsupported_objection_no_evidence"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantReason:     []string{"objection without its own evidence_id (claim_index=0 evidence_id=" + testForeignEvidenceID + ")"},
		},
		{
			// R-P2: claim_index mimo claims → objection neukazuje na claim,
			// ktorý by dôkaz vlastnil → unsupported objection degrade.
			name: "rp2 objection s claim_index mimo claims → unsupported objection degraded",
			verifier: verifierJSON(verifierVerdictRejected, "citácia nesedí",
				`[{"claim_index":7,"evidence_id":"`+testValidEvidenceID+`","kind":"missing_quote","quote":""}]`),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierUnsupportedRejection,
			wantUnverified: true,
			wantWarns:      []string{"unsupported_objection_no_evidence"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantReason:     []string{"objection without its own evidence_id (claim_index=7"},
		},
		{
			// R-P2: KAŽDÝ objection musí niesť vlastný dôkaz — jeden validný
			// failure nestačí, keď druhý je bez evidence_id.
			name: "rp2 mix valid + bez evidence_id → unsupported objection degraded",
			verifier: verifierJSON(verifierVerdictRejected, "mix",
				`[{"claim_index":0,"evidence_id":"`+testValidEvidenceID+`","kind":"missing_quote","quote":""},`+
					`{"claim_index":0,"evidence_id":"","kind":"number_not_in_quote","quote":"42"}]`),
			wantStatus:     StatusProven,
			wantVerdict:    verifierVerdictDegraded,
			wantDegraded:   true,
			wantKind:       DegradedKindVerifierUnsupportedRejection,
			wantUnverified: true,
			wantWarns:      []string{"unsupported_objection_no_evidence"},
			wantMetric:     []string{verifierVerdictDegraded},
			wantReason:     []string{"objection without its own evidence_id (claim_index=0 evidence_id=(missing))"},
		},
		{
			name:           "cell5 rejected s unknown_evidence → hard reject UNRESOLVED",
			verifier:       verifierUnknownEvidence(),
			wantStatus:     StatusUnresolved,
			wantVerdict:    verifierVerdictRejected,
			wantDegraded:   false,
			wantUnverified: false,
			wantWarns:      []string{"quorum_disagreement"},
			wantMetric:     []string{verifierVerdictRejected},
			wantReason:     []string{"unknown evidence ids", testPhantomEvidenceID},
			// #204 note 8341 item 4: hard reject zrkadlí parsed citation
			// failures do report metadata (forenzná stopa phantom ID).
			wantFailures: 1,
		},
		{
			name:           "cell5 approved s unknown_evidence → hard reject + verdict_mismatch",
			verifier:       verifierJSON(verifierVerdictApproved, "ok", `[{"claim_index":0,"evidence_id":"`+testPhantomEvidenceID+`","kind":"`+verifierCitationKindUnknownEvidence+`","quote":""}]`),
			wantStatus:     StatusUnresolved,
			wantVerdict:    verifierVerdictRejected,
			wantDegraded:   false,
			wantUnverified: false,
			wantWarns:      []string{"verdict_mismatch", "quorum_disagreement"},
			wantMetric:     []string{verifierVerdictRejected},
			wantReason:     []string{"unknown evidence ids"},
			wantFailures:   1,
		},
		{
			name:         "cell1 parse fail → verifierFailed, NULL verdict sa nepočíta",
			verifier:     resp(`{bad json`, 40, 40),
			wantStatus:   StatusProven,
			wantVerdict:  "",
			wantDegraded: true,
			wantKind:     DegradedKindVerifierFailed,
			wantWarns:    []string{"quorum_verifier_failed"},
			wantReason:   []string{"quorum verifier failed: parse: verdict="},
		},
		{
			name:         "cell1 unknown verdict → verifierFailed, NULL verdict sa nepočíta",
			verifier:     verifierJSON("maybe", "hmm", ""),
			wantStatus:   StatusProven,
			wantVerdict:  "",
			wantDegraded: true,
			wantKind:     DegradedKindVerifierFailed,
			wantWarns:    []string{"quorum_verifier_failed"},
			wantReason:   []string{"quorum verifier failed: parse: verdict=maybe"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeSink{}
			rec := &fakeVerdictRecorder{}
			logger := &captureLogger{}
			loop := NewAgentLoop(Config{
				LLMClient:               &fakeLLM{responses: []LLMResponse{provenFinalReportResp(), tc.verifier}},
				ToolRunner:              &fakeToolRunner{},
				EvidenceRecorder:        &fakeRecorder{},
				EvidenceFetcher:         &fakeFetcher{raw: []byte("raw evidence excerpt pre " + testValidEvidenceID)},
				ReportSink:              sink,
				Logger:                  logger,
				ModelChains:             quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
				VerifierVerdictRecorder: rec,
			})
			out := loop.Run(context.Background(), baseInput())
			if out.Err != nil {
				t.Fatalf("Err=%v, čakám nil", out.Err)
			}
			rep := sink.reports[0]
			if rep.RootCause.Status != tc.wantStatus {
				t.Fatalf("RootCause.Status=%q, čakám %q", rep.RootCause.Status, tc.wantStatus)
			}
			if rep.VerifierVerdict != tc.wantVerdict {
				t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, tc.wantVerdict)
			}
			if rep.Degraded != tc.wantDegraded {
				t.Fatalf("Degraded=%v, čakám %v", rep.Degraded, tc.wantDegraded)
			}
			if rep.DegradedKind != tc.wantKind {
				t.Fatalf("DegradedKind=%q, čakám %q", rep.DegradedKind, tc.wantKind)
			}
			if rep.UnverifiedClaims != tc.wantUnverified {
				t.Fatalf("UnverifiedClaims=%v, čakám %v", rep.UnverifiedClaims, tc.wantUnverified)
			}
			// R-P2: unsupported bunky failures NEzrkadlia (objection bez
			// vlastného dôkazu nie je contradicting evidence pre review queue);
			// #204 note 8341 item 4: hard reject (bunka 5) failures ZRKADLÍ.
			if len(rep.CitationFailures) != tc.wantFailures {
				t.Fatalf("CitationFailures=%d, čakám %d", len(rep.CitationFailures), tc.wantFailures)
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(rep.VerdictReason, want) {
					t.Fatalf("VerdictReason=%q neobsahuje %q", rep.VerdictReason, want)
				}
			}
			// review finding: caveats[] nesú periférne/degradované poznámky, ktoré
			// verdikt neposunuli; verdict_reason zostáva bez nich.
			caveats := strings.Join(rep.Caveats, " | ")
			for _, want := range tc.wantCaveat {
				if !strings.Contains(caveats, want) {
					t.Fatalf("Caveats=%v neobsahujú %q", rep.Caveats, want)
				}
			}
			if len(rec.verdicts) != len(tc.wantMetric) {
				t.Fatalf("RecordVerdict=%v, čakám %v", rec.verdicts, tc.wantMetric)
			}
			for i := range tc.wantMetric {
				if rec.verdicts[i] != tc.wantMetric[i] {
					t.Fatalf("RecordVerdict[%d]=%q, čakám %q", i, rec.verdicts[i], tc.wantMetric[i])
				}
			}
			for _, msg := range tc.wantWarns {
				if logger.findWarn(msg) == nil {
					t.Fatalf("chýba WARN %q (zachytené: %+v)", msg, logger.warns)
				}
			}
		})
	}
}

// TestVerifierCitationFailuresFillSet — (note 8341 item 4): fill-set
// poľa FinalReport.CitationFailures. Hard reject (bunka 5) zrkadlí parsed
// failures (forenzná stopa phantom ID) a NEMENÍ flagy; degraded cesta (bunka 4)
// ostáva bez zmeny; approved cesta pole necháva nil (omitempty → serializácia
// starých reportov je byte-identická).
func TestVerifierCitationFailuresFillSet(t *testing.T) {
	loop := &AgentLoop{log: nopLogger{}}

	t.Run("hard reject zrkadlí failures, flagy ostávajú false", func(t *testing.T) {
		parsed := verifierVerdictPayload{
			Verdict: verifierVerdictRejected,
			Reason:  "phantom",
			CitationFailures: []VerifierCitationFailure{
				{ClaimIndex: 0, EvidenceID: testPhantomEvidenceID, Kind: verifierCitationKindUnknownEvidence},
			},
		}
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r", Confidence: 0.9}}

		loop.applyVerifierHardReject(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x", "producer-y", parsed)

		if len(rep.CitationFailures) != 1 || rep.CitationFailures[0].EvidenceID != testPhantomEvidenceID {
			t.Fatalf("CitationFailures=%+v, čakám zrkadlené phantom ID", rep.CitationFailures)
		}
		if rep.Degraded || rep.UnverifiedClaims || rep.DegradedKind != "" {
			t.Fatalf("flagy po hard rejecte: degraded=%v unverified=%v kind=%q, čakám false/false/\"\"",
				rep.Degraded, rep.UnverifiedClaims, rep.DegradedKind)
		}
	})

	t.Run("approved necháva nil", func(t *testing.T) {
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r"}}

		loop.applyVerifierApproval(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x")

		if rep.CitationFailures != nil {
			t.Fatalf("CitationFailures=%+v, čakám nil (omitempty serializácia bez poľa)", rep.CitationFailures)
		}
	})

	t.Run("degraded zrkadlí failures (nezmenené)", func(t *testing.T) {
		parsed := verifierVerdictPayload{
			Verdict: verifierVerdictRejected,
			Reason:  "citácie nesedia",
			CitationFailures: []VerifierCitationFailure{
				{ClaimIndex: 0, EvidenceID: testValidEvidenceID, Kind: "missing_quote"},
			},
		}
		rep := FinalReport{RootCause: RootCause{Status: StatusProven, Statement: "r"}}

		loop.applyVerifierDegraded(context.Background(), investigate.ExecutionInput{}, &rep, "verifier-x", "producer-y", parsed)

		if len(rep.CitationFailures) != 1 || !rep.UnverifiedClaims {
			t.Fatalf("CitationFailures=%+v unverified=%v, čakám 1 failure + flag", rep.CitationFailures, rep.UnverifiedClaims)
		}
	})
}

// TestParseVerifierVerdict_A3CitationFailures — A3 parse matica: nový formát
// (všetky polia + trimming), starý formát (bez citation_failures → nil slice,
// žiadna chyba) a malformed JSON (zero payload → conformance guard).
func TestParseVerifierVerdict_A3CitationFailures(t *testing.T) {
	newFormat := `{"verdict":" rejected ","reason":" cite ","citation_failures":[` +
		`{"claim_index":2,"evidence_id":" ev-9 ","kind":" missing_quote ","quote":" q "},` +
		`{"claim_index":0,"evidence_id":"ev-1","kind":"unknown_evidence","quote":""}]}`
	p := parseVerifierVerdict(newFormat)
	if p.Verdict != verifierVerdictRejected || p.Reason != "cite" {
		t.Fatalf("payload=(%q,%q), čakám rejected/cite", p.Verdict, p.Reason)
	}
	if len(p.CitationFailures) != 2 {
		t.Fatalf("citation_failures=%d, čakám 2", len(p.CitationFailures))
	}
	got := p.CitationFailures[0]
	if got.ClaimIndex != 2 || got.EvidenceID != "ev-9" || got.Kind != "missing_quote" || got.Quote != "q" {
		t.Fatalf("failure[0]=%+v, čakám trimované polia (2, ev-9, missing_quote, q)", got)
	}
	if !hasUnknownEvidenceFailure(p.CitationFailures) {
		t.Fatal("unknown_evidence sa musí detekovať")
	}
	if ids := unknownEvidenceIDs(p.CitationFailures); len(ids) != 1 || ids[0] != "ev-1" {
		t.Fatalf("unknownEvidenceIDs=%v, čakám [ev-1]", ids)
	}
	if summary := citationFailureSummary(p.CitationFailures); !strings.Contains(summary, "2 citation failure(s)") {
		t.Fatalf("summary=%q, čakám počet 2", summary)
	}

	// Starý formát: kľúč chýba → nil slice, žiadna chyba (backward compat).
	old := parseVerifierVerdict(`{"verdict":"approved","reason":"ok"}`)
	if old.CitationFailures != nil {
		t.Fatalf("legacy odpoveď musí mať nil citation_failures: %+v", old.CitationFailures)
	}
	if old.Verdict != verifierVerdictApproved {
		t.Fatalf("legacy verdict=%q", old.Verdict)
	}

	// Malformed JSON → zero payload (caller ide conformance-guard vetvou).
	if bad := parseVerifierVerdict(`{bad`); bad.Verdict != "" || bad.CitationFailures != nil {
		t.Fatalf("malformed payload=%+v, čakám zero", bad)
	}
}

// TestClaimOwnsEvidence_RP2 — R-P2 rezíduum (#205 note 7344 item 3): ownership
// matica čistej funkcie (bez LLM) — vlastná evidence row claimu = true; prázdne
// ID, negatívny claim_index, claim mimo claims, claim bez evidencie a cudzia /
// neexistujúca row = false (objection neunesie vlastný dôkaz).
func TestClaimOwnsEvidence_RP2(t *testing.T) {
	report := &FinalReport{Claims: []Claim{
		{EvidenceIDs: []string{testValidEvidenceID}},
		{},
	}}
	cases := []struct {
		name string
		f    VerifierCitationFailure
		want bool
	}{
		{"vlastná evidence row claimu", VerifierCitationFailure{ClaimIndex: 0, EvidenceID: testValidEvidenceID}, true},
		{"prázdne evidence_id", VerifierCitationFailure{ClaimIndex: 0, EvidenceID: ""}, false},
		{"claim bez evidencie", VerifierCitationFailure{ClaimIndex: 1, EvidenceID: testValidEvidenceID}, false},
		{"cudzia row claimu", VerifierCitationFailure{ClaimIndex: 0, EvidenceID: testForeignEvidenceID}, false},
		{"negatívny claim_index", VerifierCitationFailure{ClaimIndex: -1, EvidenceID: testValidEvidenceID}, false},
		{"claim_index mimo claims", VerifierCitationFailure{ClaimIndex: 7, EvidenceID: testValidEvidenceID}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claimOwnsEvidence(report, tc.f); got != tc.want {
				t.Fatalf("claimOwnsEvidence(%+v)=%v, čakám %v", tc.f, got, tc.want)
			}
		})
	}
	if detail := objectionEvidenceMissing(nil, report); detail != "" {
		t.Fatalf("objectionEvidenceMissing(nil)=%q, čakám prázdny detail", detail)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
