package citation

// review finding (AK-1/AK-2/AK-4) — surface gate cesta: absence klasifikácia
// nezávislá od empty flagu. Kanonický absence text BEZ flagu na eliminated_by
// → FAIL absence_backing (predtým ho hasVerbatimSnippet pustil ako verbatim
// dôkaz), na root_cause/surviving ostáva citovateľné tvrdenie o absencii.
// Unflagged detekcia sa počíta cez AbsenceUnflaggedRecorder seam (AK-4);
// flagovaná kanonická obálka sa NEpočíta (metric = obídenie kanála).

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// absenceUnflaggedEnvelope — kanonický absence text BEZ flagu: presne tvar,
// ktorý vznikne obalením plain stringu do single-key obálky (jsonbSafeEvidence
// non-JSON vetva), teda obídenie write choke pointu, ktoré #234 reportuje.
const absenceUnflaggedEnvelope = `{"text":"0 entries for {app=\"checkout\"} in from 1h"}`

// absenceUnflaggedEvID — evidence ID nesúce unflagged absence obálku.
const absenceUnflaggedEvID = "eb-absence-unflagged"

// absenceUnflaggedEmbeddedEvID — AK-2: reálny obsah, ktorý absence text len
// obsahuje (súčasť väčšej správy).
const absenceUnflaggedEmbeddedEvID = "eb-absence-embedded"

// absenceUnflaggedEmbeddedRaw — reálny content s absence textom ako súčasťou
// väčšej správy (token floor aj ratio sú splnené — PASS ako verbatim dôkaz).
const absenceUnflaggedEmbeddedRaw = `checked litellm logs: 0 entries for pod=api-7d9f in the last hour, retried with wider window`

// countingAbsenceRecorder — AbsenceUnflaggedRecorder seam fixture (AK-4).
type countingAbsenceRecorder struct{ n int }

func (r *countingAbsenceRecorder) RecordAbsenceUnflagged(context.Context) { r.n++ }

// absenceUnflaggedStore — fixture store: unflagged absence + reálny obsah s
// absence textom ako súčasťou väčšej správy + flagovaná kanonická obálka.
func absenceUnflaggedStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{
		absenceUnflaggedEvID:         []byte(absenceUnflaggedEnvelope),
		absenceUnflaggedEmbeddedEvID: []byte(absenceUnflaggedEmbeddedRaw),
		absenceEvID:                  []byte(absenceCitableEmptyEnvelope),
	}}
}

// TestGateEvidenceIDsUnflaggedAbsenceBackingMatrix — AK-1: unflagged absence
// na eliminated_by = FAIL absence_backing (predtým PASS cez verbatim snippet),
// root_cause/surviving = PASS (absence je citovateľné tvrdenie, I2).
func TestGateEvidenceIDsUnflaggedAbsenceBackingMatrix(t *testing.T) {
	ids := []string{absenceUnflaggedEvID}
	rec := &countingAbsenceRecorder{}
	for _, surface := range []string{SurfaceRootCause, SurfaceHypothesis} {
		verdicts, err := GateEvidenceIDs(context.Background(), surface, -1, "", ids, absenceUnflaggedStore(), rec)
		if err != nil {
			t.Fatalf("%s: GateEvidenceIDs: %v", surface, err)
		}
		if len(verdicts) != 1 || !verdicts[0].Pass {
			t.Fatalf("%s: verdikty=%+v, čakám PASS (absence je citovateľná)", surface, verdicts)
		}
	}
	if rec.n != 0 {
		t.Fatalf("recorder=%d, čakám 0 (metric sa počíta len na eliminated_by — AK-1 nemá na iných povrchoch absence sémantiku)", rec.n)
	}

	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, ids, absenceUnflaggedStore(), rec)
	if err != nil {
		t.Fatalf("eliminated_by: GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("eliminated_by: verdikty=%+v, čakám FAIL (AK-1: unflagged absencia nesmie podložiť elimináciu)", verdicts)
	}
	if verdicts[0].Reason != ReasonAbsenceBacking {
		t.Fatalf("eliminated_by: reason=%q, čakám %q", verdicts[0].Reason, ReasonAbsenceBacking)
	}
	if rec.n != 1 {
		t.Fatalf("recorder=%d, čakám 1 (AK-4: unflagged detekcia sa počíta)", rec.n)
	}
}

// TestGateReportUnflaggedAbsenceBackedEliminationFails — integračná cesta
// GateReport: eliminovaná hypotéza s unflagged absence v eliminated_by nesie
// FAIL absence_backing a recorder dostane práve jednu observáciu.
func TestGateReportUnflaggedAbsenceBackedEliminationFails(t *testing.T) {
	report := agentloop.FinalReport{
		Hypotheses: []agentloop.Hypothesis{
			{ID: surfaceHypElim, Status: agentloop.HypothesisStatusEliminated, EliminatedBy: []string{absenceUnflaggedEvID}},
		},
	}
	rec := &countingAbsenceRecorder{}
	res, err := GateReport(context.Background(), report, absenceUnflaggedStore(), DefaultThreshold, rec)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if v := surfaceVerdict(t, res, SurfaceEliminatedBy, surfaceHypElim, absenceUnflaggedEvID); v.Pass || v.Reason != ReasonAbsenceBacking {
		t.Fatalf("eliminated_by: pass=%v reason=%q, čakám FAIL %q", v.Pass, v.Reason, ReasonAbsenceBacking)
	}
	if rec.n != 1 {
		t.Fatalf("recorder=%d, čakám 1 (AK-4)", rec.n)
	}
}

// TestGateEvidenceIDsEmbeddedAbsenceTextPasses — AK-2: reálny obsah s absence
// textom ako súčasťou väčšej správy ostáva dôkaz — eliminated_by PASS a
// recorder 0 (klasifikácia ho ako absenciu nevidí).
func TestGateEvidenceIDsEmbeddedAbsenceTextPasses(t *testing.T) {
	rec := &countingAbsenceRecorder{}
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim,
		[]string{absenceUnflaggedEmbeddedEvID}, absenceUnflaggedStore(), rec)
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("verdikty=%+v, čakám PASS (AK-2: reálny obsah ostáva verbatim dôkaz)", verdicts)
	}
	if rec.n != 0 {
		t.Fatalf("recorder=%d, čakám 0 (AK-2: reálny obsah nie je absence-like)", rec.n)
	}
}

// TestGateEvidenceIDsFlaggedAbsenceNotCounted — kanonická cesta (empty:true)
// drží pôvodný FAIL absence_backing, ale NEpočíta sa: metric meria obídenie
// write kanála (unflagged), nie legitímne absence reporty.
func TestGateEvidenceIDsFlaggedAbsenceNotCounted(t *testing.T) {
	rec := &countingAbsenceRecorder{}
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim,
		[]string{absenceEvID}, absenceUnflaggedStore(), rec)
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass || verdicts[0].Reason != ReasonAbsenceBacking {
		t.Fatalf("verdikty=%+v, čakám FAIL %q", verdicts, ReasonAbsenceBacking)
	}
	if rec.n != 0 {
		t.Fatalf("recorder=%d, čakám 0 (flagovaná obálka = kanonická cesta, žiadny obchádzkový signál)", rec.n)
	}
}

// TestGateEvidenceIDsLiteLLMEmptyNoticeBackingMatrix — review finding
// AK-1/AK-2/AK-4): tri prázdne hlášky litellm klienta bez príznaku empty=true
// (single-key obálka = obídenie write choke pointu) nesú ABSENCIU dôkazu —
// na eliminated_by musia FAILovať s absence_backing a každá detekcia ide do
// gnothective_absence_unflagged_total; reálny litellm obsah (deployment health
// riadok) ostáva PASS bez observácie.
func TestGateEvidenceIDsLiteLLMEmptyNoticeBackingMatrix(t *testing.T) {
	fixtures := []struct{ id, raw string }{
		{"eb-litellm-logs-empty", `{"text":"no data (no DB backend or empty window)"}`},
		{"eb-litellm-no-match", `{"text":"no deployments match (api_base=https://a.example/v1, model=glm-5.3-flash)"}`},
		{"eb-litellm-cold", `{"text":"no per-deployment samples (cold counters or per-deployment metrics disabled)"}`},
	}
	for _, tc := range fixtures {
		rec := &countingAbsenceRecorder{}
		store := &fakeStore{data: map[string][]byte{tc.id: []byte(tc.raw)}}
		verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{tc.id}, store, rec)
		if err != nil {
			t.Fatalf("%s: GateEvidenceIDs: %v", tc.id, err)
		}
		if len(verdicts) != 1 || verdicts[0].Pass || verdicts[0].Reason != ReasonAbsenceBacking {
			t.Fatalf("%s: verdikty=%+v, čakám FAIL %q (litellm prázdna hláška nesmie podložiť elimináciu)", tc.id, verdicts, ReasonAbsenceBacking)
		}
		if rec.n != 1 {
			t.Fatalf("%s: recorder=%d, čakám 1 (AK-4: litellm absence_unflagged sa počíta)", tc.id, rec.n)
		}
	}

	const realID = "eb-litellm-real-health"
	realRaw := `{"text":"glm-5.3-flash | api_base=https://a.example/v1 | state=1 | success=3 | failure=0 | cooled_down=0"}`
	rec := &countingAbsenceRecorder{}
	store := &fakeStore{data: map[string][]byte{realID: []byte(realRaw)}}
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{realID}, store, rec)
	if err != nil {
		t.Fatalf("real content: GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("real content: verdikty=%+v, čakám PASS (AK-2: reálny litellm obsah ostáva protidôkaz)", verdicts)
	}
	if rec.n != 0 {
		t.Fatalf("real content: recorder=%d, čakám 0 (AK-2: reálny obsah nie je absence-like)", rec.n)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
