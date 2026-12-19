package main

// review finding — fail-closed absencia pre neregistrované rodiny
// end-to-end dôkaz na adaptérovej ceste (jediný klasifikačný core
// citation.PayloadRoleOf → projekcia eliminationAbsence → survivor aritmetika).
//
// AK-1: zabbix_problems s prázdnotovým textom bez kanonického tvaru
// („no data found for host payments-api in the requested window") → slabá
// absencia (partial); survivor s jediným takýmto dôkazom NIE JE PROVEN.
// AK-2: reálny obsah z tej istej rodiny („host payments-api reports 3 open
// problems") zostáva pozitívnym dôkazom — žiadny prestrel.
// AK-3: counter gnothective_absence_unclassified_total{tool} počíta
// neklasifikované prípady per tool; #234 unflagged counter sa NEMENÍ.

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// er60ToolZabbix — neregistrovaná rodina z (probe P8h).
const er60ToolZabbix = "zabbix_problems"

// er60UnclassifiedRaw — prázdnotový text neregistrovanej rodiny (uložená
// single-key textová obálka bez flagu empty, ako ju zapíše tool adaptér).
const er60UnclassifiedRaw = `{"text":"no data found for host payments-api in the requested window"}`

// er60UnclassifiedClaim — claim nad prázdnotovým textom; quote je byte-verbatim
// v uloženom raw, takže claim gate ho prepustí (PASS) — test tak meria
// fail-closed vetvu survivor aritmetiky, nie claim FAIL.
func er60UnclassifiedClaim(evid string) agentloop.Claim {
	return agentloop.Claim{
		Text:           "no data found for host payments-api in the requested window",
		EvidenceIDs:    []string{evid},
		QuotedEvidence: []string{"no data found for host payments-api"},
	}
}

// TestGateDraftUnclassifiedAbsenceNotPositive — AK-1: survivor s jediným
// dôkazom z neregistrovanej rodiny (prázdnotový text) → slabá absencia, takže
// „survivor musí mať ≥1 pozitívny dôkaz" zaberie: UNPROVEN s reason markerom,
// absence_kinds nesie kind=partial + reason unclassified_absence_text.
// Pred #244 ten istý vstup dosiahol PROVEN (fail-open).
func TestGateDraftUnclassifiedAbsenceNotPositive(t *testing.T) {
	f := newAKFixture(t)
	evAbs := f.add("zabbix-empty", er60ToolZabbix, "problem.get host payments-api", er60UnclassifiedRaw)

	repo := &mapEvidenceRepo{rows: f.rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evAbs}},
		Hypotheses: []agentloop.Hypothesis{{
			ID:          "H-surv-unclassified",
			Status:      agentloop.HypothesisStatusSurvivedInput,
			Text:        "payments-api stopped reporting to Zabbix",
			EvidenceIDs: []string{evAbs},
		}},
		Claims: []agentloop.Claim{er60UnclassifiedClaim(evAbs)},
	}
	// PRED: model deklaroval PROVEN — presne fail-open vstup z.
	if rep.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("pred gate-om status=%q, čakám modelom deklarovaný PROVEN", rep.RootCause.Status)
	}

	gated, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if !passed {
		t.Fatalf("passed=false, čakám true (claim PASS; downgrade nesmie byť artefakt claim FAILu); verdict_reason=%q", gated.VerdictReason)
	}
	if gated.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám %q (fail-closed: neregistrovaná absencia nepodloží PROVEN); verdict_reason=%q",
			gated.RootCause.Status, agentloop.StatusUnproven, gated.VerdictReason)
	}
	if !strings.Contains(gated.VerdictReason, agentloop.ReasonNoPositiveSurvivorSupport) {
		t.Fatalf("verdict_reason=%q neobsahuje marker %q", gated.VerdictReason, agentloop.ReasonNoPositiveSurvivorSupport)
	}
	if len(gated.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne (final status nie je PROVEN)", gated.DecisiveEvidenceIDs)
	}
	kind, reason, tool := er60AbsenceKindEntry(t, gated.AbsenceKinds, evAbs)
	if kind != string(citation.AbsencePartial) {
		t.Fatalf("absence_kinds.kind=%q, čakám %q", kind, citation.AbsencePartial)
	}
	if reason != citation.AbsenceReasonUnclassifiedAbsenceText {
		t.Fatalf("absence_kinds.reason=%q, čakám %q", reason, citation.AbsenceReasonUnclassifiedAbsenceText)
	}
	if tool != er60ToolZabbix {
		t.Fatalf("absence_kinds.tool=%q, čakám %q", tool, er60ToolZabbix)
	}
}

// TestGateDraftUnclassifiedAbsenceKeepsRealContentPositive — AK-2: reálny
// obsah z TEJ ISTEJ neregistrovanej rodiny (merateľný obsah „3 open problems")
// zostáva pozitívnym dôkazom → PROVEN bez zmeny.
func TestGateDraftUnclassifiedAbsenceKeepsRealContentPositive(t *testing.T) {
	const realRaw = `{"text":"host payments-api reports 3 open problems"}`
	f := newAKFixture(t)
	evPos := f.add("zabbix-real", er60ToolZabbix, "problem.get host payments-api", realRaw)

	repo := &mapEvidenceRepo{rows: f.rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evPos}},
		Hypotheses: []agentloop.Hypothesis{{
			ID:          "H-surv-real",
			Status:      agentloop.HypothesisStatusSurvivedInput,
			Text:        "payments-api reports open problems in Zabbix",
			EvidenceIDs: []string{evPos},
		}},
		Claims: []agentloop.Claim{{
			Text:           "host payments-api reports 3 open problems",
			EvidenceIDs:    []string{evPos},
			QuotedEvidence: []string{"reports 3 open problems"},
		}},
	}

	gated, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if !passed {
		t.Fatalf("passed=false, čakám true; verdict_reason=%q", gated.VerdictReason)
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (reálny obsah sa nesmie demovať); verdict_reason=%q",
			gated.RootCause.Status, gated.VerdictReason)
	}
	for _, d := range gated.AbsenceKinds {
		if d.EvidenceID == evPos {
			t.Fatalf("absence_kinds obsahuje pozitívny dôkaz %s (kind=%q reason=%q) — prestrel heuristiky",
				evPos, d.Kind, d.Reason)
		}
	}
}

// TestClassifyEliminationAbsenceUnclassifiedCounter — AK-3: counter
// gnothective_absence_unclassified_total{tool} počíta neklasifikované prípady
// podľa toolu; #234 unflagged counter (kanonický text bez flagu) sa nemení.
func TestClassifyEliminationAbsenceUnclassifiedCounter(t *testing.T) {
	f := newAKFixture(t)
	evZabbix := f.add("zabbix-empty", er60ToolZabbix, "problem.get host payments-api", er60UnclassifiedRaw)
	const otherTool = "custom_probe"
	evOther := f.add("custom-empty", otherTool, "probe host checkout-api",
		`{"text":"nothing was returned by the endpoint"}`)
	evCanonical := f.add("canonical", akToolLoki, `{app="payments"}`,
		akAbsenceEnvelope(`0 entries for {app="payments"} in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`))

	reader := sdkmetric.NewManualReader()
	m, err := telemetry.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("er60-unclassified-test"))
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	repo := &mapEvidenceRepo{rows: f.rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	sink.metrics = m

	hyps := []agentloop.Hypothesis{
		akEliminated("H-zabbix", "payments-api stopped reporting to Zabbix", evZabbix),
		akEliminated("H-custom", "checkout-api probe returned an empty body", evOther),
		akEliminated("H-canonical", "loki logs contain payments errors", evCanonical),
	}
	absence := sink.classifyEliminationAbsence(context.Background(), store.NewID().String(), hyps)
	if !absence.ok {
		t.Fatal("ok=false, čakám ok=true")
	}
	byTool := er60CounterByTool(t, reader, telemetry.MetricAbsenceUnclassifiedTotal)
	if got := byTool[er60ToolZabbix]; got != 1 {
		t.Fatalf("%s{tool=%s}=%d, čakám 1 (všetky série: %v)", telemetry.MetricAbsenceUnclassifiedTotal, er60ToolZabbix, got, byTool)
	}
	if got := byTool[otherTool]; got != 1 {
		t.Fatalf("%s{tool=%s}=%d, čakám 1 (všetky série: %v)", telemetry.MetricAbsenceUnclassifiedTotal, otherTool, got, byTool)
	}
	if len(byTool) != 2 {
		t.Fatalf("série counteru=%v, čakám práve 2 tool labely (kanonický text sa nepočíta)", byTool)
	}
	// #234 unflagged counter meria IBA kanonický text bez flagu — sémantika sa
	// nesmie zliať s #244 (kanonická obálka s empty:true sa nepočíta vôbec).
	if got := counterSum(t, reader, telemetry.MetricAbsenceUnflaggedTotal); got != 0 {
		t.Fatalf("%s=%d, čakám 0 (žiadny kanonický text bez flagu v scene)", telemetry.MetricAbsenceUnflaggedTotal, got)
	}
	// Kanonická absencia ostáva klasifikovaná vlastnou cestou (žiadny
	// unclassified marker) — fail-closed vetva sa jej nedotkla.
	if class, found := absence.diagnostics[evCanonical]; !found || class.reason == citation.AbsenceReasonUnclassifiedAbsenceText {
		t.Fatalf("kanonický dôkaz %s: class=%+v found=%v, čakám vlastnú klasifikáciu bez unclassified markeru", evCanonical, class, found)
	}
}

// er60AbsenceKindEntry — nájde absence_kinds záznam pre evidence ID.
func er60AbsenceKindEntry(t *testing.T, kinds []agentloop.AbsenceKindDiagnostic, evid string) (string, string, string) {
	t.Helper()
	for _, d := range kinds {
		if d.EvidenceID == evid {
			return d.Kind, d.Reason, d.Tool
		}
	}
	t.Fatalf("absence_kinds neobsahuje %s (%d záznamov)", evid, len(kinds))
	return "", "", ""
}

// er60CounterByTool — suma counteru per hodnota labelu tool (ManualReader).
func er60CounterByTool(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != name {
				continue
			}
			h, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", name, met.Data)
			}
			for _, dp := range h.DataPoints {
				tool, _ := dp.Attributes.Value(attribute.Key("tool"))
				if tool.AsString() == "" {
					t.Fatalf("%s: séria bez labelu tool (atribúty=%v)", name, dp.Attributes.ToSlice())
				}
				out[tool.AsString()] += dp.Value
			}
		}
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
