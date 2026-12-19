package citation

// #244 follow-up (audit 2026-11-25, ZERO-TRUST-WAVES-BD §F8): gate a
// adjudikácia MUSIA používať tú istú heuristiku neklasifikovanej absencie.
// PayloadRoleOf (role.go) od #244 klasifikuje „no data found for host X" z
// neregistrovanej rodiny ako ABSENCE_WEAK/partial/unclassified_absence_text,
// ale absenceBackingVerdict (surface_gate.go) poznal len IsCitableEmpty a
// IsAbsenceLike — neklasifikovaný prázdnotový text teda prešiel gate ako
// PASS=gate-verified verbatim dôkaz (fail-open divergence; komentár
// role.go:80 „heuristika je zdieľaná gate aj adjudikáciou" neplatil).
//
// RED: neklasifikovaný absence text na eliminated_by ⇒ FAIL absence_backing
// s AbsenceReason=unclassified_absence_text + unflagged recorder sa počíta.

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// unclassifiedAbsenceRaw — prázdnotový text z NEREGISTROVANEJ rodiny
// (absence_forms.go register nepozná „no data found for host …"): absence
// marker prítomný, žiadna číslica (žiadny merateľný obsah), nie kanonický
// tvar ⇒ IsUnclassifiedAbsenceText=true, IsAbsenceLike=false.
// POZOR: hostname bez číslic — číslica v texte = merateľný obsah a
// heuristika ho (správne) neklasifikuje ako absenciu.
const unclassifiedAbsenceRaw = `{"text":"no data found for host payments-db-primary in the requested window"}`

// unclassifiedAbsenceEvID — evidence ID nesúce neklasifikovanú absenciu.
const unclassifiedAbsenceEvID = "eb-absence-unclassified"

// unclassifiedAbsenceStore — fixture store len s neklasifikovanou absenciou.
func unclassifiedAbsenceStore() *fakeStore {
	return &fakeStore{data: map[string][]byte{
		unclassifiedAbsenceEvID: []byte(unclassifiedAbsenceRaw),
	}}
}

// TestGateEvidenceIDsUnclassifiedAbsenceFailClosed — neklasifikovaný
// prázdnotový text na eliminated_by NESMIE podložiť elimináciu (rovnaké
// pravidlo ako adjudikácia #244): FAIL absence_backing, kind=partial,
// reason=unclassified_absence_text, unflagged recorder inkrementovaný.
//
// RED vlastnosť (prečo fixture spoľahlivo dokazuje fail-open): gate
// NEMATCHUJE surface text hypotézy — surfaceHypElim je len hypothesisID;
// verbatim cesta je hasVerbatimSnippet(mat.Raw), čisto payload-interná.
// Fixture raw teda na staršej (pre-fix) verzii prechádza cez snippet vetvu
// ako PASS (pre-fix priebeh: pass=true), po fixe FAILuje na absence_backing
// — jediný rozdiel je nová IsUnclassifiedAbsenceText vetva.
func TestGateEvidenceIDsUnclassifiedAbsenceFailClosed(t *testing.T) {
	ids := []string{unclassifiedAbsenceEvID}
	rec := &countingAbsenceRecorder{}

	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, ids, unclassifiedAbsenceStore(), rec)
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdikty=%d, čakám 1", len(verdicts))
	}
	v := verdicts[0]
	if v.Pass {
		t.Fatalf("eliminated_by: pass=%v, čakám FAIL — neklasifikovaná absencia nesmie podložiť elimináciu (parita s PayloadRoleOf)", v.Pass)
	}
	if v.Reason != ReasonAbsenceBacking {
		t.Fatalf("reason=%q, čakám %q", v.Reason, ReasonAbsenceBacking)
	}
	if v.AbsenceReason != AbsenceReasonUnclassifiedAbsenceText {
		t.Fatalf("absence_reason=%q, čakám %q (rovnaký reason ako adjudikácia)", v.AbsenceReason, AbsenceReasonUnclassifiedAbsenceText)
	}
	if v.AbsenceKind != AbsencePartial {
		t.Fatalf("absence_kind=%q, čakám %q", v.AbsenceKind, AbsencePartial)
	}
	if rec.n != 1 {
		t.Fatalf("recorder=%d, čakám 1 — obídenie kanonického klasifikačného kanála sa počíta (merateľnosť počítadla unflagged)", rec.n)
	}
}

// TestGateEvidenceIDsUnclassifiedAbsenceOtherSurfacesPass — na
// root_cause/hypothesis povrchu ostáva správanie nezmenené (absence
// nemá na iných povrchoch sémantiku; rozhoduje štandardná snippet cesta).
func TestGateEvidenceIDsUnclassifiedAbsenceOtherSurfacesPass(t *testing.T) {
	ids := []string{unclassifiedAbsenceEvID}
	rec := &countingAbsenceRecorder{}
	for _, surface := range []string{SurfaceRootCause, SurfaceHypothesis} {
		verdicts, err := GateEvidenceIDs(context.Background(), surface, -1, "", ids, unclassifiedAbsenceStore(), rec)
		if err != nil {
			t.Fatalf("%s: GateEvidenceIDs: %v", surface, err)
		}
		if len(verdicts) != 1 {
			t.Fatalf("%s: verdikty=%d, čakám 1", surface, len(verdicts))
		}
		if verdicts[0].AbsenceReason != "" || verdicts[0].AbsenceKind != "" {
			t.Fatalf("%s: absence kind/reason=%q/%q, čakám prázdne (žiadna absence sémantika mimo eliminated_by)", surface, verdicts[0].AbsenceKind, verdicts[0].AbsenceReason)
		}
		// Audit #244 kolo 2: názov testu sľubuje Pass — asertuj ho (inak
		// by FAIL z akejkoľvek inej príčiny prešiel nepovšimnutute).
		if !verdicts[0].Pass {
			t.Fatalf("%s: pass=false, čakám true — mimo eliminated_by rozhoduje štandardná snippet cesta (hasVerbatimSnippet)", surface)
		}
		if verdicts[0].Reason == ReasonAbsenceBacking {
			t.Fatalf("%s: reason=%q — absence_backing sa nesmie vyskytnúť mimo eliminated_by", surface, verdicts[0].Reason)
		}
	}
	if rec.n != 0 {
		t.Fatalf("recorder=%d, čakám 0 (unflagged sa počíta len na eliminated_by)", rec.n)
	}
}

// TestGateEvidenceIDsUnclassifiedAbsenceRealContentPasses — anti-démovací
// pin (AK-2, audit #244 kolo 2): reálny obsah s merateľným obsahom (číslica)
// na eliminated_by NEDOSTANE absence sémantiku — heuristika nedemuje na
// samotnom markery. „found 3 problems …" obsahuje „no data found" rodinu
// markerov? Nie — ale obsahuje číslicu aj štruktúru; kontrola je dvojitá:
// (a) text bez markeru s číslicami, (b) text S markerom „not found" A
// číslicami („host not found, 3 retries") — oba musia ostať POSITIVE.
func TestGateEvidenceIDsUnclassifiedAbsenceRealContentPasses(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"číslica = merateľný obsah", `{"text":"found 3 problems for host payments-db-primary in the requested window"}`},
		{"marker + číslica = reálny obsah, nie absencia", `{"text":"host payments-db-primary not found, 3 retries pending"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &fakeStore{data: map[string][]byte{unclassifiedAbsenceEvID: []byte(c.raw)}}
			rec := &countingAbsenceRecorder{}
			verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{unclassifiedAbsenceEvID}, st, rec)
			if err != nil {
				t.Fatalf("GateEvidenceIDs: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdikty=%d, čakám 1", len(verdicts))
			}
			v := verdicts[0]
			if !v.Pass {
				t.Fatalf("pass=false reason=%q absence=%q/%q — reálny obsah s číslicou nesmie byť demovaný na absenciu (AK-2)", v.Reason, v.AbsenceKind, v.AbsenceReason)
			}
			if v.AbsenceKind != "" || v.AbsenceReason != "" {
				t.Fatalf("absence kind/reason=%q/%q, čakám prázdne — žiadna absence klasifikácia pre merateľný obsah", v.AbsenceKind, v.AbsenceReason)
			}
			if rec.n != 0 {
				t.Fatalf("recorder=%d, čakám 0 — unflagged sa počíta len pre absence-like payloady", rec.n)
			}
		})
	}
}

// TestGateAdjudicationParityUnclassifiedAbsence — PRIAMY paritný invariant
// (audit #244 kolo 2): gate a adjudikácia MUSIA vrátiť rovnakú triedu
// absencie a reason nad IDENTICKÝM raw vstupom. Toto je jadro fixu —
// komentár role.go „zdieľaná heuristika, jeden výklad, obe vrstvy" tu
// dostáva vynútiteľný dôkaz (pred fixom gate vrátil kind/reason prázdne
// a pass=true — divergencia).
func TestGateAdjudicationParityUnclassifiedAbsence(t *testing.T) {
	raw := []byte(unclassifiedAbsenceRaw)

	// Vrstva 1: adjudikácia (PayloadRoleOf) — akýkoľvek neseedový,
	// nemeraný tool; raw nie je kanonický ani citovateľne prázdny.
	role, kind, reason := PayloadRoleOf(raw, "zabbix_query", "payments-db-primary", nil, "")
	if role != agentloop.RoleAbsenceWeak {
		t.Fatalf("PayloadRoleOf role=%q, čakám %q (neklasifikovaná absencia = slabá absencia)", role, agentloop.RoleAbsenceWeak)
	}

	// Vrstva 2: gate (GateEvidenceIDs na eliminated_by).
	rec := &countingAbsenceRecorder{}
	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{unclassifiedAbsenceEvID}, unclassifiedAbsenceStore(), rec)
	if err != nil {
		t.Fatalf("GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdikty=%d, čakám 1", len(verdicts))
	}
	v := verdicts[0]
	// PARITA: rovnaký kind + reason z oboch vrstiev nad tým istým raw.
	if v.AbsenceKind != kind {
		t.Fatalf("parita kind: gate=%q vs adjudikácia=%q — vrstvy sa rozhodli rôzne nad rovnakým payloadom", v.AbsenceKind, kind)
	}
	if v.AbsenceReason != reason {
		t.Fatalf("parita reason: gate=%q vs adjudikácia=%q — vrstvy sa rozhodli rôzne nad rovnakým payloadom", v.AbsenceReason, reason)
	}
	if reason != AbsenceReasonUnclassifiedAbsenceText {
		t.Fatalf("reason=%q, čakám %q (obe vrstvy musia hlásiť unclassified_absence_text)", reason, AbsenceReasonUnclassifiedAbsenceText)
	}
}

// TestGateAdjudicationParityRealAndEmpty — doplnok paritného invariantu
// (audit #244 kolo 3): (a) reálny obsah bez markerov aj číslic — obe vrstvy
// vrátia prázdne absence kind/reason (adjudikácia POSITIVE, gate na
// eliminated_by PASS); (b) IsEmptyEvidence payload („[]") — OUTCOME parita:
// obe vrstvy ho odmietnu ako dôkaz (adjudikácia slabá absencia, gate FAIL
// no_usable_evidence — reason label sa SMIE líšiť, verdict nie; prečo gate
// nepridáva IsEmptyEvidence vetvu: [] / null / "" nemajú verbatim snippet,
// takže outcome parita platí cez štandardnú cestu a label parita by bola
// redundantná klasifikácia).
func TestGateAdjudicationParityRealAndEmpty(t *testing.T) {
	t.Run("reálny obsah bez markeru a číslice — obe vrstvy pozitívne", func(t *testing.T) {
		raw := []byte(`{"text":"host payments-db-primary is healthy and responding"}`)
		role, kind, reason := PayloadRoleOf(raw, "zabbix_query", "payments-db-primary", nil, "")
		if role != agentloop.RolePositive || kind != AbsenceNone || reason != "" {
			t.Fatalf("adjudikácia: role/kind/reason=%q/%q/%q, čakám POSITIVE/prázdne — text bez markeru aj číslice je reálny obsah", role, kind, reason)
		}
		st := &fakeStore{data: map[string][]byte{unclassifiedAbsenceEvID: raw}}
		rec := &countingAbsenceRecorder{}
		verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{unclassifiedAbsenceEvID}, st, rec)
		if err != nil {
			t.Fatalf("GateEvidenceIDs: %v", err)
		}
		if len(verdicts) != 1 {
			t.Fatalf("verdikty=%d, čakám 1", len(verdicts))
		}
		v := verdicts[0]
		if !v.Pass || v.AbsenceKind != "" || v.AbsenceReason != "" {
			t.Fatalf("gate: pass=%v absence=%q/%q, čakám true/prázdne (parita s POSITIVE adjudikáciou)", v.Pass, v.AbsenceKind, v.AbsenceReason)
		}
		if rec.n != 0 {
			t.Fatalf("recorder=%d, čakám 0", rec.n)
		}
	})
	t.Run("IsEmptyEvidence payload — outcome parita (obe vrstvy odmietnu)", func(t *testing.T) {
		raw := []byte(`[]`)
		role, kind, _ := PayloadRoleOf(raw, "zabbix_query", "q", nil, "")
		if role != agentloop.RoleAbsenceWeak || kind == AbsenceNone {
			t.Fatalf("adjudikácia: role=%q kind=%q, čakám absencia (IsEmptyEvidence ⇒ slabá absencia, nie POSITIVE)", role, kind)
		}
		st := &fakeStore{data: map[string][]byte{unclassifiedAbsenceEvID: raw}}
		rec := &countingAbsenceRecorder{}
		verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, surfaceHypElim, []string{unclassifiedAbsenceEvID}, st, rec)
		if err != nil {
			t.Fatalf("GateEvidenceIDs: %v", err)
		}
		if len(verdicts) != 1 {
			t.Fatalf("verdikty=%d, čakám 1", len(verdicts))
		}
		v := verdicts[0]
		if v.Pass {
			t.Fatalf("gate: pass=true pre prázdne pole (JSON []) — prázdny payload NESMIE podložiť elimináciu (outcome parita s adjudikáciou)")
		}
	})
}

// Generated/modified by AI Hermes, used model glm-5.3
