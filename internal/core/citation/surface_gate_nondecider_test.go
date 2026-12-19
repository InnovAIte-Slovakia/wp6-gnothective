package citation

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// absenceCitableEmptyEnvelope — absence report (requirement citable form): tool
// zbehol, nič nevrátil; storage obálka s príznakom empty=true.
const absenceCitableEmptyEnvelope = `{"text":"0 entries for {app=\"checkout\"} in from 1h","empty":true}`

// absenceEvID — evidence ID nesúce absence report vo fixture store.
const absenceEvID = "eb-absence"

// absenceBackingStore — fixture store: absence report + kanonický prázdny stamp.
func absenceBackingStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{
		absenceEvID:    []byte(absenceCitableEmptyEnvelope),
		surfaceEvEmpty: []byte(surfaceEmptyEnvelope),
	}}
}

// TestGateEvidenceIDsAbsenceBackingMatrix — matica povrch × obálka:
// citable-empty PASSuje na root_cause aj surviving hypothesis (requirement absencia
// je citovateľné tvrdenie), ale na eliminated_by FAILuje s dôvodom
// absence_backing (neprítomnosť dôkazu nie je protidôkaz).
func TestGateEvidenceIDsAbsenceBackingMatrix(t *testing.T) {
	ids := []string{absenceEvID}
	for _, surface := range []string{SurfaceRootCause, SurfaceHypothesis} {
		verdicts, err := GateEvidenceIDs(context.Background(), surface, -1, "", ids, absenceBackingStore())
		if err != nil {
			t.Fatalf("%s: GateEvidenceIDs: %v", surface, err)
		}
		if len(verdicts) != 1 || !verdicts[0].Pass {
			t.Fatalf("%s: verdikty=%+v, čakám PASS (T-937: absencia je citovateľná)", surface, verdicts)
		}
	}

	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, ids, absenceBackingStore())
	if err != nil {
		t.Fatalf("eliminated_by: GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("eliminated_by: verdikty=%+v, čakám FAIL (#204 1b: absencia nesmie podložiť elimináciu)", verdicts)
	}
	if verdicts[0].Reason != ReasonAbsenceBacking {
		t.Fatalf("eliminated_by: reason=%q, čakám %q", verdicts[0].Reason, ReasonAbsenceBacking)
	}
	if d := verdicts[0].Detail(); !strings.Contains(d, "cannot back elimination") {
		t.Fatalf("eliminated_by: Detail()=%q, čakám forenzný popis FAIL dôvodu", d)
	}
}

// TestGateReportAbsenceBackedEliminationFails — integračná cesta GateReport:
// eliminovaná hypotéza s eliminated_by = absence report nesie FAIL verdikt
// absence_backing, kým root_cause s tou istou obálkou ostáva PASS.
func TestGateReportAbsenceBackedEliminationFails(t *testing.T) {
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{absenceEvID}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: surfaceHypElim, Status: agentloop.HypothesisStatusEliminated, EliminatedBy: []string{absenceEvID}},
		},
	}
	res, err := GateReport(context.Background(), report, absenceBackingStore(), DefaultThreshold)
	if err != nil {
		t.Fatalf("GateReport: %v", err)
	}
	if v := surfaceVerdict(t, res, SurfaceRootCause, "", absenceEvID); !v.Pass {
		t.Fatalf("root_cause: pass=%v reason=%q, čakám PASS (absence report je citovateľný)", v.Pass, v.Reason)
	}
	if v := surfaceVerdict(t, res, SurfaceEliminatedBy, surfaceHypElim, absenceEvID); v.Pass || v.Reason != ReasonAbsenceBacking {
		t.Fatalf("eliminated_by: pass=%v reason=%q, čakám FAIL %q", v.Pass, v.Reason, ReasonAbsenceBacking)
	}
}

// TestGateEvidenceIDsCanonicalStampEliminatedByUnchanged — hranica D12-C1
// nedotknutá: kanonický prázdny stamp na eliminated_by nesie pôvodný dôvod
// no_usable_evidence, NIE absence_backing (nový dôvod kryje výhradne
// citovateľnú absence obálku).
func TestGateEvidenceIDsCanonicalStampEliminatedByUnchanged(t *testing.T) {
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{surfaceEvEmpty}, absenceBackingStore())
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass || verdicts[0].Reason != ReasonNoUsableEvidence {
		t.Fatalf("kanonický stamp: verdikty=%+v, čakám FAIL %q (D12-C1 hranica nezmenená)", verdicts, ReasonNoUsableEvidence)
	}
}

// akGateAbsenceText — kanonický loki absence text (echo okna, reálne tvary z
// korpusu tools/claim-audit/golden; review finding registry odvodené formy).
const akGateAbsenceText = `0 entries for {app="checkout"} in from 2026-10-21T14:20:00Z to 2026-10-21T16:55:00Z`

// Fixture evidence ID jedného povrchového gate behu (S1192: žiadne duplicitné
// literály v novom kóde).
const (
	akGateEvConclusive = "eb-ak-conclusive"
	akGateEvClosedWord = "eb-ak-closed-world"
	akGateEvVacuous    = "eb-ak-vacuous"
	akGateEvPartial    = "eb-ak-partial"
	akGateEvNoContext  = "eb-ak-no-context"
)

// akGateStore — store so štyrmi kanonickými absence obálkami (jedna per
// klasifikačný výsledok) a jednou reálnou verbatim bázou.
func akGateStore() *fakeStore {
	envelope := []byte(fmt.Sprintf(`{"text":%q,"empty":true}`, akGateAbsenceText))
	return &fakeStore{data: map[string][]byte{
		akGateEvConclusive: envelope,
		akGateEvClosedWord: envelope,
		akGateEvVacuous:    envelope,
		akGateEvPartial:    envelope,
		akGateEvNoContext:  envelope,
		surfaceEvRC:        []byte(surfaceRaw),
	}}
}

// TestGateEvidenceIDsLegacyNoDecider — back-compat: bez decidera (GateReport /
// GateEvidenceIDs pred review finding) je KAŽDÁ absencia FAIL absence_backing. Klasifikácia
// nesie konzervatívny fallback partial + reason no_classifier_context (decider
// nemá kontext → nic nekonkluduje), takže Detail() vysvetlí PREČO.
func TestGateEvidenceIDsLegacyNoDecider(t *testing.T) {
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{akGateEvConclusive}, akGateStore())
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("verdikty=%+v, čakám FAIL (legacy: absencia nikdy nepodloží)", verdicts)
	}
	if verdicts[0].Reason != ReasonAbsenceBacking {
		t.Fatalf("reason=%q, čakám %q", verdicts[0].Reason, ReasonAbsenceBacking)
	}
	if verdicts[0].AbsenceKind != AbsencePartial {
		t.Fatalf("absence_kind=%q, čakám %q (nil decider = konzervatívny partial)", verdicts[0].AbsenceKind, AbsencePartial)
	}
	if !strings.Contains(verdicts[0].Detail(), absenceReasonNoClassifier) {
		t.Fatalf("Detail()=%q, čakám reason marker %q", verdicts[0].Detail(), absenceReasonNoClassifier)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
