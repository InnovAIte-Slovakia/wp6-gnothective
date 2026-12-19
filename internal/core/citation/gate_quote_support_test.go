package citation

// I2 (requirements): GateReport-level testy quote-support flagov.
// Overujú WIRING kontrakt, nie samotnú check semantiku (tú kryje
// quote_support_test.go): flag sa objaví na PASS claime, ktorého citát je
// doslovný (prejde excerpt prahom) ale claim nepodopiera; FAIL claim sa
// NIKDY neflaguje (nesie silnejší failure verdikt); podporený PASS claim flag
// nemá; Gate() návratový tvar (Claims only) zostáva nezmenený.

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// qsGateRaw — použiteľná verbatim báza (14 tokenov; krátke raw = celé head view).
const qsGateRaw = "checkout latency spiked after deploy rollback of payment retries exhausted upstream gateway"

// qsGateQuote — doslovný snippet z qsGateRaw (prejde excerpt prahom 0.95),
// zámerne nesúvisiaci s claim textami, ktoré ho citujú.
const qsGateQuote = "checkout latency spiked after deploy rollback"

// qsGateEvidenceID — jediný dôkaz fixture reportu.
const qsGateEvidenceID = "qs-pass"

// qsGateReport — non-PROVEN report s tromi claimami (index = kontrakt flagu):
//
//	0: PASS, citát claim nepodopiera → MUSÍ byť flagovaný;
//	1: FAIL number_mismatch (45000 chýba v báze), citát tiež nepodopiera →
//	   NESMIE byť flagovaný (filter PASS-only; inak by test neoveril filter);
//	2: PASS, citát claim podopiera → NESMIE byť flagovaný.
func qsGateReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "unresolved"},
		Claims: []agentloop.Claim{
			{
				Text:           "the system became unresponsive following routine configuration change",
				EvidenceIDs:    []string{qsGateEvidenceID},
				QuotedEvidence: []string{qsGateQuote},
			},
			{
				Text:           "the cache layer silently dropped 45000 warm entries",
				EvidenceIDs:    []string{qsGateEvidenceID},
				QuotedEvidence: []string{qsGateQuote},
			},
			{
				Text:           "checkout latency spiked after deploy rollback",
				EvidenceIDs:    []string{qsGateEvidenceID},
				QuotedEvidence: []string{qsGateQuote},
			},
		},
	}
}

func qsGateStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{qsGateEvidenceID: []byte(qsGateRaw)}}
}

// TestGateReportQuoteSupportFlagOnly — flag vzniká len na PASS claime, verdikty
// (a teda status cesta) zostávajú nedotknuté.
func TestGateReportQuoteSupportFlagOnly(t *testing.T) {
	res, err := GateReport(context.Background(), qsGateReport(), qsGateStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if len(res.Claims) != 3 {
		t.Fatalf("verdikty=%d, čakám 3", len(res.Claims))
	}
	// Flag-only kontrakt: passage claimov sa NEMENIA (PASS/PASS/FAIL podľa
	// deterministického gate, nie podľa quote-support flagu).
	wantPass := []bool{true, false, true}
	for i, want := range wantPass {
		if res.Claims[i].Pass != want {
			t.Fatalf("claim[%d].Pass=%v, čakám %v (reason=%q)", i, res.Claims[i].Pass, want, res.Claims[i].Reason)
		}
	}
	if res.Claims[1].Reason != ReasonNumberMismatch {
		t.Fatalf("claim[1].Reason=%q, čakám %q", res.Claims[1].Reason, ReasonNumberMismatch)
	}
	// Presne jeden flag: index 0. FAIL claim (1) filtrovaný, podporený claim (2)
	// check neflaguje.
	if len(res.QuoteSupportFlags) != 1 {
		t.Fatalf("flagy=%+v, čakám presne 1", res.QuoteSupportFlags)
	}
	flag := res.QuoteSupportFlags[0]
	if flag.ClaimIndex != 0 {
		t.Fatalf("flag.ClaimIndex=%d, čakám 0", flag.ClaimIndex)
	}
	if flag.Kind != QuoteSupportKindDoesNotSupport {
		t.Fatalf("flag.Kind=%q, čakám %q", flag.Kind, QuoteSupportKindDoesNotSupport)
	}
	if flag.EvidenceID != qsGateEvidenceID {
		t.Fatalf("flag.EvidenceID=%q, čakám %q", flag.EvidenceID, qsGateEvidenceID)
	}
	if flag.Quote != qsGateQuote {
		t.Fatalf("flag.Quote=%q, čakám %q", flag.Quote, qsGateQuote)
	}
	if !strings.Contains(flag.Reason, "tokenOverlap=0") {
		t.Fatalf("flag.Reason=%q neobsahuje tokenOverlap=0", flag.Reason)
	}
}

// TestGateReturnShapeUnchanged — Gate() (replay kontrakt) vracia LEN claim
// verdikty; pridané quote-support flagy sa do jeho návratu nesmú premietnuť.
func TestGateReturnShapeUnchanged(t *testing.T) {
	got, err := Gate(context.Background(), qsGateReport(), qsGateStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("Gate verdikty=%d, čakám 3 (návratový tvar sa nesmie zmeniť)", len(got))
	}
	if !got[0].Pass || got[1].Pass || !got[2].Pass {
		t.Fatalf("Gate passage=%v/%v/%v, čakám true/false/true", got[0].Pass, got[1].Pass, got[2].Pass)
	}
}

// TestGateReportQuoteSupportNoFlagsNil — report bez podozrenia → nil slice
// (report.json kľúč chýba; omitempty parita).
func TestGateReportQuoteSupportNoFlagsNil(t *testing.T) {
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "unresolved"},
		Claims: []agentloop.Claim{{
			Text:           "checkout latency spiked after deploy rollback",
			EvidenceIDs:    []string{qsGateEvidenceID},
			QuotedEvidence: []string{qsGateQuote},
		}},
	}
	res, err := GateReport(context.Background(), report, qsGateStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if res.QuoteSupportFlags != nil {
		t.Fatalf("flagy=%+v, čakám nil", res.QuoteSupportFlags)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
