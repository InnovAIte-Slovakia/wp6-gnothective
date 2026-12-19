package citation

// D12 (review finding, item 12) — testy povrchovej gate: root_cause
// evidence_ids, surviving hypotheses evidence_ids, eliminated_by eliminated
// hypotéz. Kľúčové hrany: existencia + verbatim snippet presence, eliminated
// hypotéza svoje evidence_ids NEMÁ kryté (nie je survivor), prázdne zoznamy
// no-op, Gate návratový tvar nezmenený (Claims only), cielený GateEvidenceIDs
// pass (vstup invariantu finálnych survivorov v cmd adaptéri).

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// surfaceRaw — použiteľná verbatim báza (13 tokenov; key-line view krátkeho
// raw == raw, žiadne skryté okno).
const surfaceRaw = "timeout exceeded for service checkout-api after 30000ms retry budget exhausted upstream"

// surfaceEmptyEnvelope — kanonický syntakticky prázdny stamp (IsEmptyEvidence).
const surfaceEmptyEnvelope = `{"text":"","empty":true}`

// Fixture identifikátory reused naprieč testami (S1192: nový kód nesmie
// obsahovať duplicitné literály).
const (
	surfaceEvRC        = "rc-1"
	surfaceEvHypSurv   = "hy-1"
	surfaceEvHypActive = "hy-2"
	surfaceEvElim      = "eb-1"
	surfaceEvPhantom   = "phantom-elim"
	surfaceEvMissing   = "missing-id"
	surfaceEvEmpty     = "empty-id"
	surfaceHypElim     = "h-elim"
	surfaceSurvived    = "survived"
)

// surfaceFixtureReport — root_cause + traja hypotézoví kandidáti (survived,
// ACTIVE, eliminated s eliminated_by a fantómovým evidence_id).
func surfaceFixtureReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			EvidenceIDs: []string{surfaceEvRC},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "h-survived", Status: surfaceSurvived, EvidenceIDs: []string{surfaceEvHypSurv}},
			{ID: "h-active", Status: agentloop.StatusActive, EvidenceIDs: []string{surfaceEvHypActive}},
			{ID: surfaceHypElim, Status: "eliminated", EvidenceIDs: []string{surfaceEvPhantom}, EliminatedBy: []string{surfaceEvElim}},
		},
	}
}

func surfaceFixtureStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{
		surfaceEvRC:        []byte(surfaceRaw),
		surfaceEvHypSurv:   []byte(surfaceRaw),
		surfaceEvHypActive: []byte(surfaceRaw),
		surfaceEvElim:      []byte(surfaceRaw),
	}}
}

// surfaceVerdict — nájdi verdikt podľa (surface, hypothesisID, evidenceID).
func surfaceVerdict(t *testing.T, res GateResult, surface, hypothesisID, evidenceID string) SurfaceVerdict {
	t.Helper()
	for _, v := range res.Surfaces {
		if v.Surface == surface && v.HypothesisID == hypothesisID && v.EvidenceID == evidenceID {
			return v
		}
	}
	t.Fatalf("verdikt (%s, %s, %s) chýba v %+v", surface, hypothesisID, evidenceID, res.Surfaces)
	return SurfaceVerdict{}
}

// TestGateReportSurfacesPassAndScope — základy D12: root_cause + surviving
// hypotézy PASS; eliminated hypotéza svoje evidence_ids NEMÁ kryté (phantom-elim
// sa nesmie objaviť), eliminated_by kryté je (B8 vstup).
func TestGateReportSurfacesPassAndScope(t *testing.T) {
	res, err := GateReport(context.Background(), surfaceFixtureReport(), surfaceFixtureStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	for _, tc := range []struct{ surface, hyp, evID string }{
		{SurfaceRootCause, "", surfaceEvRC},
		{SurfaceHypothesis, "h-survived", surfaceEvHypSurv},
		{SurfaceHypothesis, "h-active", surfaceEvHypActive},
		{SurfaceEliminatedBy, surfaceHypElim, surfaceEvElim},
	} {
		v := surfaceVerdict(t, res, tc.surface, tc.hyp, tc.evID)
		if !v.Pass || v.Reason != "" {
			t.Fatalf("%s/%s/%s: pass=%v reason=%q, čakám PASS bez reasonu", tc.surface, tc.hyp, tc.evID, v.Pass, v.Reason)
		}
	}
	for _, v := range res.Surfaces {
		if v.EvidenceID == surfaceEvPhantom {
			t.Fatalf("eliminated hypotéza má kryté evidence_ids: %+v (D12 kryje len surviving)", v)
		}
	}
	// cielený pass (invariant option (a)): verdikt nesie index aj identitu.
	targeted, err := GateEvidenceIDs(context.Background(), SurfaceHypothesis, 2, surfaceHypElim,
		[]string{surfaceEvPhantom, surfaceEvHypSurv, surfaceEvHypSurv}, surfaceFixtureStore())
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(targeted) != 2 {
		t.Fatalf("cielený pass vrátil %d verdiktov, čakám 2 (duplicita sa overí raz)", len(targeted))
	}
	if targeted[0].HypothesisIndex != 2 || targeted[0].HypothesisID != surfaceHypElim || targeted[0].Pass {
		t.Fatalf("cielený verdict[0] = %+v, čakám FAIL s indexom 2 / id %s", targeted[0], surfaceHypElim)
	}
	if targeted[1].EvidenceID != surfaceEvHypSurv || !targeted[1].Pass {
		t.Fatalf("cielený verdict[1] = %+v, čakám PASS pre %s", targeted[1], surfaceEvHypSurv)
	}
}

// TestGateReportSurfaceFailures — missing ID → evidence_not_found (zdieľaný
// slovník claim cesty; AK-3 hard reject NIKDY nekalibrovaný). Kanonický
// prázdny stamp na root_cause je D12-C1 absence record → PASS (kalibrácia
// S3.6); nesmie však prejsť na eliminated_by (absencia nie je protidôkaz,
// item 15).
func TestGateReportSurfaceFailures(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		surfaceEvEmpty: []byte(surfaceEmptyEnvelope),
	}}
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, EvidenceIDs: []string{surfaceEvMissing, surfaceEvEmpty}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "h1", Status: surfaceSurvived, EvidenceIDs: []string{"missing-hy"}},
			{ID: "h2", Status: "eliminated", EliminatedBy: []string{surfaceEvEmpty}},
		},
	}
	res, err := GateReport(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if v := surfaceVerdict(t, res, SurfaceRootCause, "", surfaceEvMissing); v.Pass || v.Reason != ReasonEvidenceNotFound {
		t.Fatalf("missing-id: pass=%v reason=%q, čakám FAIL %q", v.Pass, v.Reason, ReasonEvidenceNotFound)
	}
	if v := surfaceVerdict(t, res, SurfaceRootCause, "", surfaceEvEmpty); !v.Pass || v.Reason != "" {
		t.Fatalf("empty-id (root_cause): pass=%v reason=%q, čakám PASS (D12-C1 absence record)", v.Pass, v.Reason)
	}
	if v := surfaceVerdict(t, res, SurfaceEliminatedBy, "h2", surfaceEvEmpty); v.Pass || v.Reason != ReasonNoUsableEvidence {
		t.Fatalf("empty-id (eliminated_by): pass=%v reason=%q, čakám FAIL %q (absencia nesmie podložiť elimináciu)", v.Pass, v.Reason, ReasonNoUsableEvidence)
	}
	if v := surfaceVerdict(t, res, SurfaceHypothesis, "h1", "missing-hy"); v.Pass || v.Reason != ReasonEvidenceNotFound {
		t.Fatalf("missing-hy: pass=%v reason=%q, čakám FAIL %q", v.Pass, v.Reason, ReasonEvidenceNotFound)
	}
	if got := surfaceVerdict(t, res, SurfaceRootCause, "", surfaceEvMissing).Detail(); got == "" {
		t.Fatal("Detail() prázdny pre FAIL verdikt")
	}
}

// TestGateEvidenceIDsSurfaceCalibration — D12-C2 (S3.6): krátke reálne telá
// (pod claim token floorom) sú na povrchu PRÍTOMNÉ → PASS; whitespace-only
// telo zostáva FAIL no_usable_evidence. D12-C1: absence record PASS na
// root_cause/hypothesis.
func TestGateEvidenceIDsSurfaceCalibration(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"bool-body":   []byte("true"),
		"label-body":  []byte(`{"text":"alert\nlog"}`),
		"space-body":  []byte("   "),
		"empty-stamp": []byte(surfaceEmptyEnvelope),
	}}
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceRootCause, -1, "",
		[]string{"bool-body", "label-body", "space-body", "empty-stamp"}, store)
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	want := map[string]bool{"bool-body": true, "label-body": true, "space-body": false, "empty-stamp": true}
	for _, v := range verdicts {
		if v.Pass != want[v.EvidenceID] {
			t.Fatalf("%s: pass=%v reason=%q, čakám pass=%v", v.EvidenceID, v.Pass, v.Reason, want[v.EvidenceID])
		}
		if !v.Pass && v.Reason != ReasonNoUsableEvidence {
			t.Fatalf("%s: reason=%q, čakám %q", v.EvidenceID, v.Reason, ReasonNoUsableEvidence)
		}
	}
}

// TestGateReportEmptyListsNoop — prázdne evidence_ids (root_cause aj hypotézy)
// = žiadne povrchové verdikty, žiadny store call; Gate (kompatibilný vstup)
// vracia len claim verdikty — povrchová časť nemení jeho tvar.
func TestGateReportEmptyListsNoop(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{}}
	report := agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusProven},
		Hypotheses: []agentloop.Hypothesis{{ID: "h1", Status: surfaceSurvived}},
	}
	res, err := GateReport(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if len(res.Surfaces) != 0 || len(res.Claims) != 0 {
		t.Fatalf("surfaces=%d claims=%d, čakám 0/0 (no-op)", len(res.Surfaces), len(res.Claims))
	}
	if store.fetchCnt != 0 {
		t.Fatalf("fetchCnt=%d, čakám 0 (prázdne zoznamy = žiadny store call)", store.fetchCnt)
	}

	claimVerdicts, err := Gate(context.Background(), surfaceFixtureReport(), surfaceFixtureStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(claimVerdicts) != 0 {
		t.Fatalf("Gate vrátil %d verdiktov, čakám 0 claimov (povrchy Gate nevracia)", len(claimVerdicts))
	}
}

// TestGateReportStoreErrorPropagates — store chyba na povrchu = gate nemôže
// validovať → error (rovnaká zmluva ako claim cesta; volajúci gate neaplikuje).
func TestGateReportStoreErrorPropagates(t *testing.T) {
	store := &fakeStore{
		data:   map[string][]byte{surfaceEvRC: []byte(surfaceRaw)},
		errFor: map[string]error{surfaceEvRC: errSurfaceStoreDown},
	}
	if _, err := GateReport(context.Background(), agentloop.FinalReport{
		RootCause: agentloop.RootCause{EvidenceIDs: []string{surfaceEvRC}},
	}, store, DefaultThreshold); err == nil {
		t.Fatal("GateReport err=nil, čakám store chybu (gate nemôže validovať)")
	}
}

// errSurfaceStoreDown — deterministická store chyba pre test propagácie.
var errSurfaceStoreDown = &surfaceStoreError{}

type surfaceStoreError struct{}

func (*surfaceStoreError) Error() string { return "store down" }

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (S5b: S1192 — 9 skupín fixture identifikátorov/statusov do constov, správanie nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
