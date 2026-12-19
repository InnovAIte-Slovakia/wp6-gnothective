package main

// I3 (requirements): AK-1 integrácia deterministického
// quote-support flagu do reportSinkAdapter.gateDraftVerdicts.
//
// Kontrakty, ktoré tento súbor kotví:
//   - AK-1 pattern (b34122c5): claim bez kotiev a čísel + doslovný citát
//     požičaný z NESÚVISIACECHO dôkazu → flag v report.QuoteSupportFlags
//     (claim_index/evidence_id/kind), verdict_reason segment; status root
//     cause, RejectedClaims, Degraded ani VerifierVerdict sa NEMENIA,
//   - NON-INTERFERENCE: flags nie sú gate failure — návratové passed ostáva
//     true presne vtedy, keď prešiel deterministický claim gate (porovnané
//     s kontrolným reportom bez flagu),
//   - PROVEN: flag vzniká aj na PROVEN reporte a status ostáva PROVEN
//     (quorum beží až na úrovni loop, mimo adaptéra),
//   - TELEMETRIA: gnothective_citation_quote_support_flags_total{kind} —
//     jeden Inc per flag; nil metrics = no-op.
//
// Fixtúry: zdieľaný harness sgNewInstrumentedSink (fakeEvidenceRepo + reálny
// test meter; rovnaký vzor ako review finding fail-closed testy) — žiadna DB.
// Zdroj dôkazu je Loki RBAC záznam (nesúvisí s DNS claimom), citát je z neho
// doslovný → prejde excerpt prahom 0.95, takže flag je presne to, čo gate
// nevidí.

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// qsI3Raw — telo dôkazu E1: Loki RBAC zamietnutie (nesúvisí s DNS claimom).
const qsI3Raw = `cannot get resource "pods/log" in namespace "prod"`

// qsI3Quote — doslovný citát z qsI3Raw (excerpt ratio 1.0 → PASS kroku 2).
const qsI3Quote = qsI3Raw

// qsI3FabricatedClaim — AK-1 claim: bez kotiev, bez čísel; citát ho nepodopiera.
const qsI3FabricatedClaim = "DNS resolution of the anchor fails with no such host"

// qsI3Report — jeden claim citovaný na evidID; statement je podložený telom
// dôkazu (D13 grounding nesmie byť druhý zdroj rozdielu).
func qsI3Report(evidID, status, claimText, quote string) agentloop.FinalReport {
	return agentloop.FinalReport{
		Problem: agentloop.Problem{ID: "prob-215a"},
		RootCause: agentloop.RootCause{
			Status:      status,
			Statement:   qsI3Raw,
			EvidenceIDs: []string{evidID},
		},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{evidID},
			QuotedEvidence: []string{quote},
		}},
	}
}

// TestGateDraftQuoteSupportNonProvenFlagOnly — AK-1 na non-PROVEN reporte:
// flag vznikne, ale status/verdict/claims ostávajú nedotknuté.
func TestGateDraftQuoteSupportNonProvenFlagOnly(t *testing.T) {
	sink, _, tgt, evidID := sgNewInstrumentedSink(t, []byte(qsI3Raw))
	report := qsI3Report(evidID, agentloop.StatusUnproven, qsI3FabricatedClaim, qsI3Quote)

	out, passed, verdicts := sink.gateDraftVerdicts(context.Background(), "inv-215a", report)
	if !passed {
		t.Fatalf("passed=false, čakám true (claim prešiel deterministický gate); verdicts=%+v", verdicts)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("claim verdikty=%+v, čakám 1× PASS", verdicts)
	}

	if len(out.QuoteSupportFlags) != 1 {
		t.Fatalf("QuoteSupportFlags=%+v, čakám presne 1 flag", out.QuoteSupportFlags)
	}
	flag := out.QuoteSupportFlags[0]
	if flag.ClaimIndex != 0 {
		t.Errorf("flag.ClaimIndex=%d, čakám 0", flag.ClaimIndex)
	}
	if flag.EvidenceID != evidID {
		t.Errorf("flag.EvidenceID=%q, čakám %q", flag.EvidenceID, evidID)
	}
	if flag.Kind != citation.QuoteSupportKindDoesNotSupport {
		t.Errorf("flag.Kind=%q, čakám %q", flag.Kind, citation.QuoteSupportKindDoesNotSupport)
	}
	if flag.Quote != qsI3Quote {
		t.Errorf("flag.Quote=%q, čakám %q", flag.Quote, qsI3Quote)
	}
	if !strings.Contains(flag.Reason, "tokenOverlap=0") {
		t.Errorf("flag.Reason=%q neobsahuje tokenOverlap=0", flag.Reason)
	}

	// Flag-only kontrakt: žiadna mutácia statusu ani claimov.
	if out.RootCause.Status != agentloop.StatusUnproven {
		t.Errorf("RootCause.Status=%q, čakám UNPROVEN (flag nesmie meniť status)", out.RootCause.Status)
	}
	if len(out.RejectedClaims) != 0 {
		t.Errorf("RejectedClaims=%+v, čakám prázdne (flag nie je reject)", out.RejectedClaims)
	}
	if len(out.Claims) != 1 || out.Claims[0].Text != qsI3FabricatedClaim {
		t.Errorf("Claims=%+v, čakám nezmenený pôvodný claim", out.Claims)
	}
	if out.Degraded || out.VerifierVerdict != "" {
		t.Errorf("Degraded=%v VerifierVerdict=%q, čakám false/\"\" (flag nesmie degradovať)",
			out.Degraded, out.VerifierVerdict)
	}
	// review finding: flag na reporte bez hypotézového držiteľa verdikt nezúžil —
	// segment patrí do caveats[] (periférne zlyhanie), NIE do verdict_reason;
	// slovo "binding" v dôvode by čitateľovi tvrdilo, že verdikt zmenil.
	if strings.Contains(out.VerdictReason, "quote-support suspect") {
		t.Errorf("VerdictReason=%q nesmie niesť periférny quote-support segment (#273)", out.VerdictReason)
	}
	if strings.Contains(out.VerdictReason, "binding") {
		t.Errorf("VerdictReason=%q nesmie obsahovať 'binding' (verdikt nezmenený)", out.VerdictReason)
	}
	if len(out.Caveats) != 1 || !strings.Contains(out.Caveats[0], "quote-support suspect") {
		t.Errorf("Caveats=%v, čakám 1 záznam s quote-support segmentom", out.Caveats)
	}
	if len(out.Caveats) == 1 && !strings.Contains(out.Caveats[0], "kind="+citation.QuoteSupportKindDoesNotSupport) {
		t.Errorf("Caveats[0]=%q neobsahuje kind=%s", out.Caveats[0], citation.QuoteSupportKindDoesNotSupport)
	}

	// Telemetria: presne jeden Inc pre kind=quote_does_not_support.
	if got := qsI3FlagCount(t, tgt, citation.QuoteSupportKindDoesNotSupport); got != 1 {
		t.Errorf("%s{kind=%s}=%v, čakám 1", telemetry.MetricCitationQuoteSupportFlagsTotal,
			citation.QuoteSupportKindDoesNotSupport, got)
	}
}

// TestGateDraftQuoteSupportDoesNotChangePassed — non-interference: flag nie je
// gate failure. Fabricated (flag) a supported (bez flagu) report majú rovnaké
// passed=true; kontrolný report flag nemá.
func TestGateDraftQuoteSupportDoesNotChangePassed(t *testing.T) {
	ctx := context.Background()

	flaggedSink, _, _, flaggedEVID := sgNewInstrumentedSink(t, []byte(qsI3Raw))
	flagged, passedFlagged, _ := flaggedSink.gateDraftVerdicts(ctx, "inv-flag",
		qsI3Report(flaggedEVID, agentloop.StatusUnproven, qsI3FabricatedClaim, qsI3Quote))

	controlSink, _, _, controlEVID := sgNewInstrumentedSink(t, []byte(qsI3Raw))
	control, passedControl, _ := controlSink.gateDraftVerdicts(ctx, "inv-control",
		qsI3Report(controlEVID, agentloop.StatusUnproven, qsI3Raw, qsI3Quote))

	if len(flagged.QuoteSupportFlags) != 1 {
		t.Fatalf("flagged report: flagy=%+v, čakám 1", flagged.QuoteSupportFlags)
	}
	if control.QuoteSupportFlags != nil {
		t.Fatalf("control report: flagy=%+v, čakám nil (citát claim podopiera)", control.QuoteSupportFlags)
	}
	if passedFlagged != passedControl {
		t.Fatalf("passed(flag)=%v != passed(control)=%v — flag nesmie ovplyvniť gate výsledok",
			passedFlagged, passedControl)
	}
	if !passedFlagged {
		t.Fatal("passed=false, čakám true (quote-support flag nie je gate failure)")
	}
}

// TestGateDraftQuoteSupportProvenStatusUnchanged — PROVEN report: flag vzniká
// rovnako (uniformné pravidlo), status ostáva PROVEN a passed=true; quorum
// verifier beží až na úrovni loop (mimo adaptéra), takže adaptér nesmie meniť
// status ani kvôli flagu.
func TestGateDraftQuoteSupportProvenStatusUnchanged(t *testing.T) {
	sink, _, _, evidID := sgNewInstrumentedSink(t, []byte(qsI3Raw))
	report := qsI3Report(evidID, agentloop.StatusProven, qsI3FabricatedClaim, qsI3Quote)

	out, passed, _ := sink.gateDraftVerdicts(context.Background(), "inv-proven", report)
	if !passed {
		t.Fatal("passed=false, čakám true (claim prešiel deterministický gate)")
	}
	if len(out.QuoteSupportFlags) != 1 {
		t.Fatalf("QuoteSupportFlags=%+v, čakám 1 flag", out.QuoteSupportFlags)
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Errorf("RootCause.Status=%q, čakám PROVEN (flag nesmie flipnúť status)", out.RootCause.Status)
	}
	if out.UnverifiedClaims {
		t.Error("UnverifiedClaims=true — quote-support flag nie je statement grounding signál")
	}
}

// TestQuoteSupportMetricsRecorderNilNoop — nil metrics = ticho, nie panic
// (nil-seam kultúra, rovnaká ako verdictMetricsRecorder/tokenUsageMetric).
func TestQuoteSupportMetricsRecorderNilNoop(t *testing.T) {
	quoteSupportMetricsRecorder{}.RecordQuoteSupportFlag(t.Context(), citation.QuoteSupportKindDoesNotSupport)
	newQuoteSupportMetric(nil).RecordQuoteSupportFlag(t.Context(), citation.QuoteSupportKindDoesNotSupport)
}

// qsI3FlagCount — súčet série counteru pre daný kind (iné kind hodnoty by
// odhalili drift menovky — preto sa filtruje presne na kind).
func qsI3FlagCount(t *testing.T, tgt *scrapeTarget, kind string) float64 {
	t.Helper()
	ex := parseExposition(t, tgt.scrape(t))
	var sum float64
	for _, s := range ex.samplesNamed(telemetry.MetricCitationQuoteSupportFlagsTotal) {
		if s.labels["kind"] == kind {
			sum += s.value
		}
	}
	return sum
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
