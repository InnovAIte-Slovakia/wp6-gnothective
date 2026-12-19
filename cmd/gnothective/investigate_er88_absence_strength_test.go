package main

// #274 review finding — „prázdny výsledok nie je konkluzívna absencia": e2e dôkaz
// (reportSinkAdapter.gateDraftVerdicts → citation gate → survivor_repair →
// adjudikátor), že eliminácia stojaca na SLABEJ absencii nesmie vyradiť rivala
// pre PROVEN.
//
// Fixtúra je SYNTETICKÁ REPLIKA tvaru W3 (live rameno, build 9a6a93b —
// rameno nie je v repe, viď research_facts/2026-11-10-001.md U10); texty sú
// VERBATIM z
//   - elimination_reason: „No error/fail/refused/timeout/unreachable entries in
//     istio-ingressgateway",
//   - evidence: `0 entries for {app="istio-ingressgateway"} |~
//     "error|fail|refused|timeout|unreachable"` + echo okna 30 min,
//   - `hint: empty — cause=no_data_window …` + `hint: compare: add baseline=6h …`.
//
// Ruling 2026-11-10 (orchestrátor, zosúladené s review finding #269 pinmi) — mapovanie
// meraného porovnania na silu absencie:
//   - verdict_hint=COUNTER (|z|>=3, splnený min. support) ⇒ SILNÁ: kontrolné
//     okno overuje formuláciu dotazu (N>0), incidentné je meraná nula
//     s významnou odchýlkou — #274 Zadanie 1 „0 of N s overeným N",
//   - verdict_hint=SUPPORT ⇒ SLABÁ (žiadny významný rozdiel; formulácia
//     nesedela ani v kontrolnom okne) — kill-krok enumerácia,
//   - verdict_hint=none / `hint: baseline no samples` / `baseline: unavailable`
//     ⇒ SLABÁ (chýba overené N),
//   - enumerančný tvar (count by / 0 of N) ⇒ SILNÁ (existujúce closed_world),
//   - čistý prázdny/jednobodový výsledok ⇒ SLABÁ (#274 Zadanie 1/2).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// er88RivalHypothesis — text eliminovaného rivala (W3): pomenúva selhávací
	// signál a entitu, takže E3 predikát je splnený (kind = absence_of_failure
	// cez marker „failing").
	er88RivalHypothesis = "istio-ingressgateway is failing and emitting errors"
	// er88ElimReason — VERBATIM elimination_reason z W3 reportu.
	er88ElimReason = "No error/fail/refused/timeout/unreachable entries in istio-ingressgateway"
	// er88HolderRaw — pozitívny dôkaz držiteľa (iná hypotéza, ten istý komponent):
	// healthz 200 dokazuje, že stream žije a entita je pozorovaná.
	er88HolderRaw = `{"stream":"istio-ingressgateway","line":"203.0.113.7 - - \"GET /healthz HTTP/1.1\" 200 0 3"}`
	// er88HolderClaim — claim držiteľa (doslovný citát dôkazu).
	er88HolderClaim = "203.0.113.7 GET /healthz HTTP/1.1 200"
	// er88AbsenceQuery — VERBATIM dotaz z W3 (selector app + signal regex).
	er88AbsenceQuery = `{app="istio-ingressgateway"} |~ "error|fail|refused|timeout|unreachable"`
	// er88LiveQuery — liveness dotaz toho istého selectora (E3 StreamLive).
	er88LiveQuery = `{app="istio-ingressgateway"} |= "error"`
	// er88AbsenceBody — VERBATIM telo absence textu z W3 + echo okna.
	er88AbsenceBody = citation.AbsenceLokiZeroRowsPrefix + er88AbsenceQuery +
		" in from 2026-11-10T07:00:00Z to 2026-11-10T07:30:00Z"
	// er88W3Hints — VERBATIM hint riadky z W3 reportu (discovery metadata).
	er88W3Hints = "\n" + citation.HintLinePrefix + "empty — cause=no_data_window (widen from/to (default 30m may hide slow activity))" +
		"\n" + citation.HintLinePrefix + "compare: add baseline=6h to the same query (shifted control window, max 168h)"
	// er88BaselineHeadFmt — produkčný tvar ingest.ObsBaselineStat.Line()
	// (hlavička + verdict_hint); %s = verdict.
	er88BaselineHeadFmt = `baseline: 2026-11-10T06:30:00Z..2026-11-10T07:00:00Z series="%s" delta=-12.000 z=-3.46 n=12 verdict_hint=%s`
)

// er88IDs — fixné evidence/hypothesis identifikátory (deterministické, UUID).
const (
	er88HolderID  = "01a17e10-1111-7000-8000-000000000001"
	er88AbsenceID = "01a17e10-2222-7000-8000-000000000002"
	er88InvestID  = "01a17e10-3333-7000-8000-000000000003"
)

// er88EvidenceRow — store.Evidence riadok s tool/query stopou (kontextová
// klasifikácia potrebuje obe: ListByInvestigation ich nesie, Get payload).
func er88EvidenceRow(t *testing.T, id, tool, query, raw string) store.Evidence {
	t.Helper()
	return store.Evidence{
		ID:              mustUUID(t, id),
		Tool:            tool,
		Query:           query,
		RawResult:       []byte(raw),
		InvestigationID: mustUUID(t, er88InvestID),
	}
}

// er88Sink — sink nad dôkazmi v OBOCH projekciách (rows pre kontextový index,
// byID pre grounding/Get) — bez toho by StreamLive/EntityExists boli vždy false
// a fixtúra by nemerala E3 vetvu.
func er88Sink(t *testing.T, rows ...store.Evidence) *reportSinkAdapter {
	t.Helper()
	repo := &fakeEvidenceRepo{
		rows: rows,
		byID: make(map[pgtype.UUID]store.Evidence, len(rows)),
	}
	for _, row := range rows {
		repo.byID[row.ID] = row
	}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, &captureLogger{})
	sink.threshold = 0.95
	return sink
}

// er88AbsencePayload — citovateľná prázdna obálka s telom + hintmi (W3 tvar).
func er88AbsencePayload() string {
	return citableEmptyEnvelope(er88AbsenceBody + er88W3Hints)
}

// er88Report — PROVEN deklarovaný modelom: držiteľ H1 (pozitívny dôkaz) +
// rival H2 eliminovaný jediným absence dôkazom (eliminatedBy).
func er88Report(eliminatedBy string) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   er88HolderClaim,
			Confidence:  0.9,
			EvidenceIDs: []string{er88HolderID},
		},
		Claims: []agentloop.Claim{{
			Text:           er88HolderClaim,
			EvidenceIDs:    []string{er88HolderID},
			QuotedEvidence: []string{er88HolderRaw},
		}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "istio-ingressgateway is healthy and serving traffic", Status: agentloop.StatusActive, EvidenceIDs: []string{er88HolderID}},
			{ID: "H2", Text: er88RivalHypothesis, Status: "eliminated", EliminatedBy: []string{eliminatedBy}, EliminationReason: er88ElimReason},
		},
	}
}

// TestER88W3ShapeNotProven — AK #274: report s istio-ingressgateway nesmie byť
// PROVEN, keď je rival vyradený prázdnym výsledkom. Očakávaný stav:
// POTENTIAL_CANDIDATE (existujúci mechanizmus review finding) s rivalom, ktorý nesie
// konkrétny kill-krok (missing_role=absence_strong: baseline porovnanie alebo
// enumerácia). Žiadny nový status, žiadny nový turn.
func TestER88W3ShapeNotProven(t *testing.T) {
	sink := er88Sink(t,
		er88EvidenceRow(t, er88HolderID, toolLokiQuery, er88LiveQuery, er88HolderRaw),
		er88EvidenceRow(t, er88AbsenceID, toolLokiQuery, er88AbsenceQuery, er88AbsencePayload()),
	)
	out, _, _ := sink.gateDraftVerdicts(context.Background(), er88InvestID, er88Report(er88AbsenceID))

	if out.RootCause.Status == agentloop.StatusProven {
		t.Fatal("AK #274: W3-shaped report nesmie zostať PROVEN — prázdny výsledok nie je konkluzívna absencia")
	}
	if out.RootCause.Status != agentloop.StatusPotentialCandidate {
		t.Fatalf("status=%q, čakám %q (rival ostáva nevyvrátený, #274 Zadanie 2)", out.RootCause.Status, agentloop.StatusPotentialCandidate)
	}
	// AK #274: každý nevyzdvihnutý rival nesie konkrétny kill-krok.
	if len(out.PotentialRivals) != 1 {
		t.Fatalf("potential_rivals=%+v, čakám 1 rivala (H2)", out.PotentialRivals)
	}
	rival := out.PotentialRivals[0]
	if rival.HypothesisID != "H2" {
		t.Fatalf("rival.HypothesisID=%q, čakám H2", rival.HypothesisID)
	}
	if rival.MissingRole != agentloop.PotentialRivalMissingAbsenceStrong {
		t.Fatalf("missing_role=%q, čakám %q (weak absence → potrebné merané porovnanie/enumerácia)", rival.MissingRole, agentloop.PotentialRivalMissingAbsenceStrong)
	}
	if !strings.Contains(rival.NextStep, "baseline=6h") || !strings.Contains(rival.NextStep, "enumeration query") {
		t.Fatalf("next_step=%q, čaká sa baseline porovnanie alebo enumerácia", rival.NextStep)
	}
	// Žiadny nový status v slovenskom zmysle: status musí byť z existujúcej
	// množiny (POTENTIAL_CANDIDATE je jediný povolený „nový" stav od #265).
	if out.RootCause.Status != agentloop.StatusPotentialCandidate && out.RootCause.Status != agentloop.StatusUnresolved &&
		out.RootCause.Status != agentloop.StatusUnproven && out.RootCause.Status != agentloop.StatusEliminatedAll {
		t.Fatalf("status=%q je mimo existujúcej množiny (žiadny nový status, #274 AK)", out.RootCause.Status)
	}
	// Forenzný segment pomenúva príčinu (weak absence nemôže podložiť COUNTER).
	if !strings.Contains(out.VerdictReason, "weak absence") {
		t.Fatalf("verdict_reason=%q nepomenúva slabú absenciu", out.VerdictReason)
	}
	// Absence diagnostika nesie reason marker chýbajúceho porovnania.
	if !strings.Contains(absenceDiagnosticJSON(t, out), "empty_without_comparison") {
		t.Fatalf("absence_kinds=%s neobsahuje empty_without_comparison", absenceDiagnosticJSON(t, out))
	}
}

// TestER88MeasuredCounterBaselineAllowsProven — variant (a) podľa rulingu:
// baseline hlavička s verdict_hint=COUNTER (overené N v kontrolnom okne +
// meraná odchýlka) = SILNÁ absencia → rival vyvrátený → PROVEN je prípustný.
func TestER88MeasuredCounterBaselineAllowsProven(t *testing.T) {
	payload := buildBaselinePayload(ingest.ObsBaselineVerdictCounter, er88AbsenceBody+er88W3Hints)
	sink := er88Sink(t,
		er88EvidenceRow(t, er88HolderID, toolLokiQuery, er88LiveQuery, er88HolderRaw),
		er88EvidenceRow(t, er88AbsenceID, toolLokiQuery, er88AbsenceQuery, payload),
	)
	out, _, _ := sink.gateDraftVerdicts(context.Background(), er88InvestID, er88Report(er88AbsenceID))
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (merané COUNTER porovnanie je silná absencia); reason=%q", out.RootCause.Status, out.VerdictReason)
	}
	if len(out.DecisiveEvidenceIDs) == 0 {
		t.Fatalf("decisive_evidence_ids prázdne pri PROVEN")
	}
	if len(out.PotentialRivals) != 0 {
		t.Fatalf("potential_rivals=%+v, čakám prázdne pri PROVEN", out.PotentialRivals)
	}
}

// TestER88MeasuredSupportBaselineStaysWeak — variant (b) podľa rulingu:
// verdict_hint=SUPPORT (žiadny významný rozdiel) absenciu nepotvrdzuje →
// slabá forma → report NIE JE PROVEN a rival nesie kill-krok.
func TestER88MeasuredSupportBaselineStaysWeak(t *testing.T) {
	payload := buildBaselinePayload(ingest.ObsBaselineVerdictSupport, er88AbsenceBody+er88W3Hints)
	sink := er88Sink(t,
		er88EvidenceRow(t, er88HolderID, toolLokiQuery, er88LiveQuery, er88HolderRaw),
		er88EvidenceRow(t, er88AbsenceID, toolLokiQuery, er88AbsenceQuery, payload),
	)
	out, _, _ := sink.gateDraftVerdicts(context.Background(), er88InvestID, er88Report(er88AbsenceID))
	if out.RootCause.Status == agentloop.StatusProven {
		t.Fatalf("SUPPORT baseline nesmie podporiť PROVEN (status=%q)", out.RootCause.Status)
	}
	if len(out.PotentialRivals) != 1 || out.PotentialRivals[0].MissingRole != agentloop.PotentialRivalMissingAbsenceStrong {
		t.Fatalf("potential_rivals=%+v, čakám 1 rivala s missing_role=absence_strong", out.PotentialRivals)
	}
	if !strings.Contains(absenceDiagnosticJSON(t, out), "baseline_no_significant_deviation") {
		t.Fatalf("absence_kinds=%s neobsahuje baseline_no_significant_deviation", absenceDiagnosticJSON(t, out))
	}
}

// TestER88BaselineNoSamplesStaysWeak — variant (c): pokus o porovnanie bez
// vzoriek (`hint: baseline no samples`) = žiadne signál → slabá absencia.
func TestER88BaselineNoSamplesStaysWeak(t *testing.T) {
	payload := citableEmptyEnvelope(er88AbsenceBody + er88W3Hints + "\n" + citation.HintLinePrefix + "baseline no samples 2026-11-10T06:30:00Z..2026-11-10T07:00:00Z")
	sink := er88Sink(t,
		er88EvidenceRow(t, er88HolderID, toolLokiQuery, er88LiveQuery, er88HolderRaw),
		er88EvidenceRow(t, er88AbsenceID, toolLokiQuery, er88AbsenceQuery, payload),
	)
	out, _, _ := sink.gateDraftVerdicts(context.Background(), er88InvestID, er88Report(er88AbsenceID))
	if out.RootCause.Status == agentloop.StatusProven {
		t.Fatalf("baseline no samples nesmie podporiť PROVEN (status=%q)", out.RootCause.Status)
	}
	if len(out.PotentialRivals) != 1 || out.PotentialRivals[0].MissingRole != agentloop.PotentialRivalMissingAbsenceStrong {
		t.Fatalf("potential_rivals=%+v, čakám 1 rivala s missing_role=absence_strong", out.PotentialRivals)
	}
}

// buildBaselinePayload — produkčný tvar meranej baseline: hlavička `baseline:`
// s verdict_hint + telo absence (obsBaselineHead skladá `<head>\n<text>`).
// Verdict aj series sa dosadzujú do formátu hlavičky (jeden zdroj tvaru).
func buildBaselinePayload(verdict, body string) string {
	head := fmt.Sprintf(er88BaselineHeadFmt, er88AbsenceQuery, verdict)
	return head + "\n" + body
}

// absenceDiagnosticJSON — absence_kinds[] serializované pre substring asserty.
func absenceDiagnosticJSON(t *testing.T, report agentloop.FinalReport) string {
	t.Helper()
	data, err := json.Marshal(report.AbsenceKinds)
	if err != nil {
		t.Fatalf("absence_kinds marshal: %v", err)
	}
	return string(data)
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
