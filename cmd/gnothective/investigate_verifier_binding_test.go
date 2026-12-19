package main

// review finding — A4 bunka (4) end-to-end: verifier verdikt je VSTUP
// adjudikátora. Skriptovaný tvar bunky (4) (VerifierVerdict=degraded +
// CitationFailures, status PROVEN, CitationGateDone=true ako v loop ceste) ide
// cez reálny adaptérový Save/prepareReport; po druhom recompute nesmie ostať
// PROVEN, keď failure zasiahne kľúčový claim držiteľa. Bunka (4) metadata
// (degraded/unverified_claims/verifier_verdict/quorum_degraded) sa NESMÚ meniť
// — ostávajú review-queue kontraktom (#208/#228).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// vfCell4Report — skriptovaná bunka (4): PROVEN report s verifier failures.
// claim 0 je kľúčový claim držiteľa (ev-key), claim 1 je cudzí (ev-foreign).
func vfCell4Report(failures []agentloop.VerifierCitationFailure) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   "koreň je timeout na hoste X",
			Confidence:  0.9,
			EvidenceIDs: []string{"ev-key", "ev-key-2"},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H-key", Text: "koreň je timeout", Status: agentloop.StatusProven, EvidenceIDs: []string{"ev-key", "ev-key-2"}},
			{ID: "H-rival", Text: "rival", Status: "ELIMINATED", EliminatedBy: []string{"ev-counter"}},
		},
		Claims: []agentloop.Claim{
			{Text: "timeout na hoste X", EvidenceIDs: []string{"ev-key", "ev-key-2"}},
			{Text: "cudzí claim", EvidenceIDs: []string{"ev-foreign"}},
		},
		VerifierVerdict:  agentloop.VerifierVerdictDegraded,
		Degraded:         true,
		DegradedKind:     agentloop.DegradedKindVerifierDegraded,
		UnverifiedClaims: true,
		CitationFailures: failures,
		VerdictReason:    "quorum disagreement: degraded (citation failures)",
		CitationGateDone: true,
	}
}

// vfSaveReport — Save cez fake repo (bez DB), vráti uložený riadok.
func vfSaveReport(t *testing.T, rep agentloop.FinalReport) store.Report {
	t.Helper()
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Save nezapísal riadok (Create)")
	}
	return *repo.lastCreate
}

// TestVerifierBindingCell4NeverProven — AK #267: kľúčový verifier failure
// (claim-scoped) zhodí PROVEN na UNRESOLVED a verdict_reason pomenuje
// verifikátora; bunka (4) metadata ostávajú.
func TestVerifierBindingCell4NeverProven(t *testing.T) {
	t.Parallel()
	rep := vfCell4Report([]agentloop.VerifierCitationFailure{{
		ClaimIndex: 0, EvidenceID: "ev-key", Kind: "quote_does_not_support", Quote: "timeout",
	}})
	row := vfSaveReport(t, rep)
	if row.RootCauseStatus == agentloop.StatusProven {
		t.Fatalf("status=%q, AK #267: PROVEN s verifier failure na kľúčovom claime je zakázaný", row.RootCauseStatus)
	}
	if row.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (rivali vyvrátení, držiteľ neverifikovaný)", row.RootCauseStatus)
	}
	if !strings.Contains(string(row.JSON), "verifier downgrade: PROVEN→UNRESOLVED") {
		t.Fatalf("report.json neobsahuje verifier segment: %s", string(row.JSON))
	}
	// Bunka (4) metadata sa nesmú meniť (review-queue kontrakt).
	if !row.VerifierVerdict.Valid || row.VerifierVerdict.String != agentloop.VerifierVerdictDegraded {
		t.Fatalf("verifier_verdict=%+v, čakám degraded", row.VerifierVerdict)
	}
	if !row.QuorumDegraded {
		t.Fatal("quorum_degraded musí ostať true (WARN/kolóna sa nemení)")
	}
	if !strings.Contains(string(row.JSON), `"unverified_claims":true`) {
		t.Fatalf("unverified_claims musí ostať true: %s", string(row.JSON))
	}
}

// TestVerifierBindingCell4StatementFailure — f6ca4b61 vzor na adaptérovej
// úrovni: statement-level failure (root-cause báza) pretne držiteľa → nie
// PROVEN, segment pomenúva verifikátora.
func TestVerifierBindingCell4StatementFailure(t *testing.T) {
	t.Parallel()
	rep := vfCell4Report([]agentloop.VerifierCitationFailure{{
		ClaimIndex: 0, EvidenceID: "", Kind: "statement_fact_not_in_evidence", Quote: "",
	}})
	row := vfSaveReport(t, rep)
	if row.RootCauseStatus != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED", row.RootCauseStatus)
	}
	if !strings.Contains(string(row.JSON), "verifier downgrade: PROVEN→UNRESOLVED") {
		t.Fatalf("report.json neobsahuje verifier segment: %s", string(row.JSON))
	}
}

// TestVerifierBindingCell4RivalsPayload — refine cesta sinku: UNPROVEN report
// bunky (4) s nevyvráteným rivalom (jeho dôkaz je META seed — nikdy SUPPORT)
// prejde na POTENTIAL_CANDIDATE a nesie rivals payload. PROVEN→PC je z
// konzistentného PROVEN reportu nedosiahnuteľné (R3 vyžaduje všetkých rivalov
// vyvrátených), preto refine vetva; PC + verifier segment z PROVEN kryje
// qualityreplay pattern test.
func TestVerifierBindingCell4RivalsPayload(t *testing.T) {
	t.Parallel()
	seedID := store.NewID().String()
	rep := vfCell4Report([]agentloop.VerifierCitationFailure{{
		ClaimIndex: 0, EvidenceID: "ev-key", Kind: "missing_quote", Quote: "",
	}})
	rep.RootCause.Status = agentloop.StatusUnproven
	rep.Hypotheses[1] = agentloop.Hypothesis{ID: "H-open", Text: "otvorený rival", Status: agentloop.StatusActive, EvidenceIDs: []string{seedID}}
	repo := &fakeReportRepo{}
	evidence := &fakeEvidenceRepo{rows: []store.Evidence{{
		ID: mustUUID(t, seedID), Tool: agentloop.ClusterContextSeedTool, RawResult: []byte(`{"seed":true}`),
	}}}
	sink := newReportSink(repo, evidence, nil, nil, nilLogger())
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Save nezapísal riadok (Create)")
	}
	row := *repo.lastCreate
	if row.RootCauseStatus != agentloop.StatusPotentialCandidate {
		t.Fatalf("status=%q, čakám POTENTIAL_CANDIDATE (R4 refine)", row.RootCauseStatus)
	}
	if !strings.Contains(string(row.JSON), `"potential_rivals"`) {
		t.Fatalf("report.json nemá rivals payload: %s", string(row.JSON))
	}
}

// TestVerifierBindingCell4ForeignFailureUnchanged — cudzí failure nemení nič:
// status ostáva PROVEN, žiadny verifier segment, decision IDs nezmenené.
func TestVerifierBindingCell4ForeignFailureUnchanged(t *testing.T) {
	t.Parallel()
	rep := vfCell4Report([]agentloop.VerifierCitationFailure{{
		ClaimIndex: 1, EvidenceID: "ev-foreign", Kind: "missing_quote", Quote: "",
	}})
	row := vfSaveReport(t, rep)
	if row.RootCauseStatus != agentloop.StatusProven {
		t.Fatalf("status=%q, čudzí failure nesmie meniť verdikt", row.RootCauseStatus)
	}
	if strings.Contains(string(row.JSON), "verifier downgrade") {
		t.Fatalf("report.json nesmie obsahovať verifier segment: %s", string(row.JSON))
	}
	var payload map[string]any
	if err := json.Unmarshal(row.JSON, &payload); err != nil {
		t.Fatalf("report.json nie je validný JSON: %v", err)
	}
	if payload["root_cause"].(map[string]any)["status"] != agentloop.StatusProven {
		t.Fatalf("report.json status=%v, čakám PROVEN", payload["root_cause"].(map[string]any)["status"])
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
