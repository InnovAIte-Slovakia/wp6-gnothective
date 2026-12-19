package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// Kanonické tool mená korpusových fixtures (S1192: jeden zdroj v novom kóde).
const (
	akToolProm = "prom_query"
	akToolLoki = "loki_query"
)

// akFixture — stavebnica evidence riadkov fixture: symbolické meno → UUID +
// plný uložený raw s tool/query stopou (kontext klasifikátora).
type akFixture struct {
	t    *testing.T
	rows []store.Evidence
	ids  map[string]string
}

// newAKFixture — prázdna fixture.
func newAKFixture(t *testing.T) *akFixture {
	t.Helper()
	return &akFixture{t: t, ids: map[string]string{}}
}

// add — pridá riadok pod symbolickým menom a vráti jeho UUID (stabilné pre
// jeden test).
func (f *akFixture) add(name, tool, query, raw string) string {
	f.t.Helper()
	id, ok := f.ids[name]
	if !ok {
		id = store.NewID().String()
		f.ids[name] = id
	}
	f.rows = append(f.rows, store.Evidence{ID: mustUUID(f.t, id), Tool: tool, Query: query, RawResult: []byte(raw)})
	return id
}

// akAbsenceEnvelope — kanonická absence obálka (storage choke point).
func akAbsenceEnvelope(text string) string {
	return fmt.Sprintf(`{"text":%q,"empty":true}`, text)
}

// akEliminated — eliminovaná hypotéza s jedným eliminated_by ID a textom
// (text určuje HypothesisKind klasifikácie).
func akEliminated(id, text, evidenceID string) agentloop.Hypothesis {
	return agentloop.Hypothesis{ID: id, Status: agentloop.HypothesisStatusEliminated, Text: text, EliminatedBy: []string{evidenceID}}
}

// akClassified — spustí klasifikáciu a vráti triedu+reason kandidáta.
func akClassified(t *testing.T, rows []store.Evidence, id string, hypotheses []agentloop.Hypothesis) (citation.AbsenceKind, string) {
	t.Helper()
	repo := &mapEvidenceRepo{rows: rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	absence := sink.classifyEliminationAbsence(context.Background(), store.NewID().String(), hypotheses)
	if !absence.ok {
		t.Fatal("klasifikácia absence nedostupná (ok=false), čakám ok=true")
	}
	class, found := absence.diagnostics[id]
	if !found {
		t.Fatalf("kandidát %s sa nekvalifikoval (%d diagnostics)", id, len(absence.diagnostics))
	}
	return class.kind, class.reason
}

// TestClassifyEliminationAbsenceKinds — kontext assembly (tool/query/kind/
// anchor/domain/window) na korpusových tvaroch rodín nástrojov.
func TestClassifyEliminationAbsenceKinds(t *testing.T) {
	cases := []struct {
		name       string
		build      func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis)
		want       citation.AbsenceKind
		wantReason string
	}{
		{
			// b9a233d9-shape: prom metric 0 series; podmet minio pozorovaný
			// pozitívnym logom (anchor cez metric prefix), doména aktívna.
			name: "prom_minio_metric_falsifies_existence",
			build: func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis) {
				f := newAKFixture(t)
				ev := f.add("minio", akToolProm, `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`,
					akAbsenceEnvelope(`0 series for sum(rate(minio_s3_requests_errors_total[5m])) by (api)`))
				f.add("minio-logs", akToolLoki, `{app="minio"}`, survivorRepairRaw)
				return f.rows, ev, []agentloop.Hypothesis{akEliminated("H-minio", "MinIO metrics expose the error rate", ev)}
			},
			want: citation.AbsenceFalsifiesExistence,
		},
		{
			// f05959e3-shape: loki 0 entries na anchor IP; IP pozorovaná
			// pozitívnym prom riadkom → existenciu vyvracia.
			name: "loki_anchor_ip_falsifies_existence",
			build: func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis) {
				f := newAKFixture(t)
				ev := f.add("ip", akToolLoki, `{app=~".+"} |= "198.51.100.12"`,
					akAbsenceEnvelope(`0 entries for {app=~".+"} |= "198.51.100.12" in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`))
				f.add("ip-observed", akToolProm,
					`kube_service_status_load_balancer_ingress{namespace="observability",ip="198.51.100.12"}`,
					survivorRepairRaw)
				return f.rows, ev, []agentloop.Hypothesis{akEliminated("H-ip", "The anchor IP appears in application logs as a connection error", ev)}
			},
			want: citation.AbsenceFalsifiesExistence,
		},
		{
			// cd4d2a87-shape: loki |= názov nástroja pri origin hypotéze →
			// nemá zrkadlo tvrdenia (vacuous), aj keď je „podmet" pozorovaný.
			name: "loki_tool_name_literal_vacuous",
			build: func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis) {
				f := newAKFixture(t)
				ev := f.add("scanner", akToolLoki, `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`,
					akAbsenceEnvelope(`0 entries for {app="gitlab-gitlab-runner"} |= "regex-error-scanner" in from 2026-10-21T12:20:00Z to 2026-10-22T01:00:00Z`))
				f.add("scanner-base", akToolLoki, `{app="gitlab-gitlab-runner"} |= "regex-error-scanner"`, survivorRepairRaw)
				return f.rows, ev, []agentloop.Hypothesis{akEliminated("H-scan", "The scanner errors originate in the gitlab-gitlab-runner component", ev)}
			},
			want: citation.AbsenceVacuous,
		},
		{
			// dc5566b5-shape litellm — review finding: prázdne logy sú
			// HEDGE notice („no DB backend or empty window"): text sám
			// deklaruje nepozorovateľnosť domény, takže absencia NIE JE
			// protidôkaz — partial (pred #241 tu bolo falsifies_existence,
			// čo bol reportovaný defekt: health/metrics riadok aktivoval
			// rodinovú doménu aj pre logs).
			name: "litellm_logs_hedge_notice_partial",
			build: func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis) {
				f := newAKFixture(t)
				ev := f.add("logs-empty", "litellm_api", `{"resource":"logs"}`,
					akAbsenceEnvelope(citation.AbsenceLiteLLMLogsEmpty))
				f.add("logs-base", "litellm_api", `{"limit":100,"resource":"metrics"}`, survivorRepairRaw)
				return f.rows, ev, []agentloop.Hypothesis{akEliminated("H-logs", "litellm application logs contain the error signature for this cluster", ev)}
			},
			want: citation.AbsencePartial,
		},
		{
			// dc5566b5-shape orbit: prázdna história behov flowu pre hypotézu
			// o zlyhaní behu; existencia flowu pozorovaná inými dôkazmi.
			name: "orbit_empty_run_history_falsifies_existence",
			build: func(t *testing.T) ([]store.Evidence, string, []agentloop.Hypothesis) {
				f := newAKFixture(t)
				ev := f.add("orbit-empty", "orbit_executions", `{"flow":"litellm"}`,
					akAbsenceEnvelope(citation.AbsenceOrbitEmptyRunHistoryPrefix+"litellm"))
				f.add("orbit-base", "orbit_env_summary", `{}`, survivorRepairRaw)
				// dc5566b5: existencia litellm podmetu je pozorovaná litellm
				// API dôkazom (anchor flowu "litellm" → anchorActive).
				f.add("litellm-base", "litellm_api", `{"limit":100,"resource":"metrics"}`, survivorRepairRaw)
				return f.rows, ev, []agentloop.Hypothesis{akEliminated("H-orbit", "An Orbit flow execution failure explains the cluster", ev)}
			},
			want: citation.AbsenceFalsifiesExistence,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, id, hyps := tc.build(t)
			kind, reason := akClassified(t, rows, id, hyps)
			if kind != tc.want {
				t.Fatalf("kind=%q reason=%q, čakám %q", kind, reason, tc.want)
			}
			if reason == "" {
				t.Fatal("reason je prázdny — report.absence_kinds[] vyžaduje stabilný marker")
			}
		})
	}
}

// TestClassifyEliminationAbsenceConclusiveSetSplit — množine all/conclusive
// musia byť konzistentné s triedami: konkluzívna trieda ide do OBOCH, vacuous
// len do all (nikdy nepodloží elimináciu).
func TestClassifyEliminationAbsenceConclusiveSetSplit(t *testing.T) {
	f := newAKFixture(t)
	evConc := f.add("conc", akToolProm, `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`,
		akAbsenceEnvelope(`0 series for sum(rate(minio_s3_requests_errors_total[5m])) by (api)`))
	evVac := f.add("vac", akToolProm, `kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*"}`,
		akAbsenceEnvelope(`0 series for kube_pod_container_status_restarts_total{pod=~".*csi-snapshotter.*"}`))
	f.add("base", akToolLoki, `{app="minio"}`, survivorRepairRaw)

	hyps := []agentloop.Hypothesis{
		akEliminated("H1", "MinIO metrics expose the error rate", evConc),
		akEliminated("H2", "The CSI snapshotter pod is crashing/restarting", evVac),
	}
	repo := &mapEvidenceRepo{rows: f.rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95
	absence := sink.classifyEliminationAbsence(context.Background(), store.NewID().String(), hyps)
	if !absence.ok {
		t.Fatal("ok=false, čakám ok=true")
	}
	if _, ok := absence.all[evConc]; !ok {
		t.Fatalf("all neobsahuje konkluzívne ID %s", evConc)
	}
	if _, ok := absence.conclusive[evConc]; !ok {
		t.Fatalf("conclusive neobsahuje %s (falsifies_existence)", evConc)
	}
	if _, ok := absence.all[evVac]; !ok {
		t.Fatalf("all neobsahuje vacuous ID %s", evVac)
	}
	if _, ok := absence.conclusive[evVac]; ok {
		t.Fatalf("conclusive OBSAHUJE vacuous ID %s — vacuous nesmie podložiť elimináciu", evVac)
	}
}

// TestApplyAbsenceKindDiagnosticsSorted — report-only diagnostika:
// deterministické poradie (sort evidence ID), tool/kind/reason vyplnené,
// prázdna klasifikácia = pole zostáva nil (zero-diff pre reporty bez absence).
func TestApplyAbsenceKindDiagnosticsSorted(t *testing.T) {
	absence := eliminationAbsence{diagnostics: map[string]absenceClass{
		"ev-z": {tool: akToolLoki, kind: citation.AbsenceVacuous, reason: "no_mirror_tool_name_literal"},
		"ev-a": {tool: akToolProm, kind: citation.AbsenceFalsifiesExistence, reason: "existence_claim_observed"},
		"ev-m": {tool: akToolLoki, kind: citation.AbsencePartial, reason: "window_does_not_cover"},
	}}
	out := applyAbsenceKindDiagnostics(agentloop.FinalReport{}, absence)
	if len(out.AbsenceKinds) != 3 {
		t.Fatalf("absence_kinds=%d, čakám 3", len(out.AbsenceKinds))
	}
	wantOrder := []string{"ev-a", "ev-m", "ev-z"}
	for i, want := range wantOrder {
		got := out.AbsenceKinds[i]
		if got.EvidenceID != want {
			t.Fatalf("absence_kinds[%d].evidence_id=%q, čakám %q (sorted)", i, got.EvidenceID, want)
		}
		if got.Kind == "" || got.Reason == "" || got.Tool == "" {
			t.Fatalf("absence_kinds[%d]=%+v, čakám tool+kind+reason", i, got)
		}
	}
	if got := out.AbsenceKinds[0]; got.Kind != string(citation.AbsenceFalsifiesExistence) {
		t.Fatalf("absence_kinds[0].kind=%q, čakám %q", got.Kind, citation.AbsenceFalsifiesExistence)
	}

	empty := applyAbsenceKindDiagnostics(agentloop.FinalReport{}, eliminationAbsence{})
	if empty.AbsenceKinds != nil {
		t.Fatalf("absence_kinds=%v, čakám nil (zero-diff bez absence)", empty.AbsenceKinds)
	}
}

// TestGateDraftSurvivorOnlyAbsenceNotPositive — review finding AK-1/AK-2/
// AK-3: absence citovaná LEN survivorom musí byť klasifikovaná ako absencia
// (kandidáti klasifikácie zahŕňajú evidence_ids surviving hypotéz), takže
// pravidlo „survivor musí mať ≥1 pozitívny dôkaz" nezaberie len v reportoch
// s elimináciami. Obe vetvy (s elimináciou aj bez) → UNPROVEN + reason marker;
// zdravý survivor s reálnym pozitívnym dôkazom ostáva PROVEN (žiadna demócia).
func TestGateDraftSurvivorOnlyAbsenceNotPositive(t *testing.T) {
	f := newAKFixture(t)
	evAbs := f.add("payments-empty", akToolLoki, `{app="payments"}`,
		akAbsenceEnvelope(`0 entries for {app="payments"} in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`))
	evPos := f.add("payments-logs", akToolLoki, `{app="payments"}`, survivorRepairRaw)
	evCounter := f.add("counter", akToolLoki, `{app="event-exporter"}`, survivorRepairRaw)

	absenceSurvivor := agentloop.Hypothesis{
		ID: "H-surv-abs", Status: agentloop.HypothesisStatusSurvivedInput,
		Text: "payments service stopped emitting logs", EvidenceIDs: []string{evAbs},
	}
	healthySurvivor := agentloop.Hypothesis{
		ID: "H-surv-pos", Status: agentloop.HypothesisStatusSurvivedInput,
		Text: "checkout-api timeout after retry budget exhausted", EvidenceIDs: []string{evPos},
	}
	// Podložená eliminácia: eliminated_by je overený reálny protidôkaz, takže
	// repair pass ju nemá čo demovať — vetva „s elimináciami".
	backedElimination := agentloop.Hypothesis{
		ID: "H-elim", Status: agentloop.HypothesisStatusEliminated,
		Text: "The event-exporter pod is crash-looping", EliminatedBy: []string{evCounter},
	}

	cases := []struct {
		name       string
		hypotheses []agentloop.Hypothesis
		claims     []agentloop.Claim
		wantStatus string
		wantReason string
	}{
		{
			name:       "absence-only survivor, nula eliminácií → UNPROVEN",
			hypotheses: []agentloop.Hypothesis{absenceSurvivor},
			claims:     []agentloop.Claim{absenceBackingAbsenceClaim(evAbs)},
			wantStatus: agentloop.StatusUnproven,
			wantReason: agentloop.ReasonNoPositiveSurvivorSupport,
		},
		{
			name:       "absence-only survivor + podložená eliminácia → UNPROVEN",
			hypotheses: []agentloop.Hypothesis{absenceSurvivor, backedElimination},
			claims:     []agentloop.Claim{absenceBackingAbsenceClaim(evAbs), passingClaim(evCounter)},
			wantStatus: agentloop.StatusUnproven,
			wantReason: agentloop.ReasonNoPositiveSurvivorSupport,
		},
		{
			name:       "zdravý survivor s pozitívnym dôkazom → PROVEN",
			hypotheses: []agentloop.Hypothesis{healthySurvivor},
			claims:     []agentloop.Claim{passingClaim(evPos)},
			wantStatus: agentloop.StatusProven,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &mapEvidenceRepo{rows: f.rows}
			sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
			sink.threshold = 0.95
			report := agentloop.FinalReport{
				RootCause:  agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{tc.hypotheses[0].EvidenceIDs[0]}},
				Hypotheses: tc.hypotheses,
				Claims:     tc.claims,
			}
			gated, _, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), report)
			if got := gated.RootCause.Status; got != tc.wantStatus {
				t.Fatalf("status=%q, čakám %q (verdict_reason=%q)", got, tc.wantStatus, gated.VerdictReason)
			}
			if tc.wantReason != "" && !strings.Contains(gated.VerdictReason, tc.wantReason) {
				t.Fatalf("verdict_reason=%q neobsahuje reason marker %q", gated.VerdictReason, tc.wantReason)
			}
			if tc.wantStatus != agentloop.StatusProven {
				if len(gated.DecisiveEvidenceIDs) != 0 {
					t.Fatalf("decisive_evidence_ids=%v, čakám prázdne pri %s", gated.DecisiveEvidenceIDs, tc.wantStatus)
				}
				// AK-3: absence klasifikovaná na survivorskom dôkaze musí byť
				// viditeľná v report.absence_kinds[].
				kinds := map[string]string{}
				for _, d := range gated.AbsenceKinds {
					kinds[d.EvidenceID] = d.Kind
				}
				if kinds[evAbs] == "" {
					t.Fatalf("absence_kinds neobsahuje survivorské absence ID %s (AK-3)", evAbs)
				}
			}
		})
	}
}

// absenceUnflaggedMetrics — metriky nad ManualReader (counter sa čítа po gate).
func absenceUnflaggedMetrics(t *testing.T) (*telemetry.Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	m, err := telemetry.NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("er50-absence-unflagged-test"))
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	return m, reader
}

// TestAbsenceUnflaggedMetricCountsDetection — AK-4: adaptér pripočíta 1 na
// každú detekciu; nil Metrics = tichý no-op (nil-seam kultúra).
func TestAbsenceUnflaggedMetricCountsDetection(t *testing.T) {
	m, reader := absenceUnflaggedMetrics(t)
	rec := newAbsenceUnflaggedMetric(m)
	rec.RecordAbsenceUnflagged(t.Context())
	rec.RecordAbsenceUnflagged(t.Context())
	if got := counterSum(t, reader, telemetry.MetricAbsenceUnflaggedTotal); got != 2 {
		t.Fatalf("%s=%d, čakám 2", telemetry.MetricAbsenceUnflaggedTotal, got)
	}
	newAbsenceUnflaggedMetric(nil).RecordAbsenceUnflagged(t.Context()) // no-op
}

// absenceBackingRaw — citovateľná prázdna obálka (absence report, empty=true).
const absenceBackingRaw = `{"text":"0 entries for {app=\"gnotheia\"} in from 1h","empty":true}`

// absenceBackingFixture — dva dôkazy: reálna báza (evOK — verbatim claim) +
// citable-empty obálka (evAbs — absence claim).
func absenceBackingFixture(t *testing.T) (*reportSinkAdapter, string, string) {
	t.Helper()
	evOK := store.NewID().String()
	evAbs := store.NewID().String()
	repo := &mapEvidenceRepo{rows: []store.Evidence{
		{ID: mustUUID(t, evOK), RawResult: []byte(survivorRepairRaw)},
		{ID: mustUUID(t, evAbs), RawResult: []byte(absenceBackingRaw)},
	}}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95 // determinizmus: prah nezávislý od env test runnera
	return sink, evOK, evAbs
}

// absenceBackingAbsenceClaim — claim nad absence obálkou, ktorý claim gate
// prepustí (PASS) — práve preto sa absence ID dostane do verified množiny.
func absenceBackingAbsenceClaim(evAbs string) agentloop.Claim {
	return agentloop.Claim{
		Text:           "no loki entries in window for selector app=gnotheia — absence confirms the loss",
		EvidenceIDs:    []string{evAbs},
		QuotedEvidence: []string{"0 entries for"},
	}
}

// absenceBackingAssertChain — kontrola, že test meria zamýšľanú cestu: absence
// ID MUSÍ byť gate-verified (PASS claim) a eliminácia MUSÍ byť repairovaná na
// survivora s markerom elimination_not_backed.
func absenceBackingAssertChain(t *testing.T, gated agentloop.FinalReport, verdicts []citation.Verdict, evAbs string) {
	t.Helper()
	absPass := false
	for _, v := range verdicts {
		if v.EvidenceID == evAbs && v.Pass {
			absPass = true
		}
	}
	if !absPass {
		t.Fatalf("test je nevalidný: PASS claim na citable-empty obálku %s sa nenašiel", evAbs)
	}
	if gated.Hypotheses[1].Status != agentloop.HypothesisStatusSurvivedInput {
		t.Fatalf("H2 status=%q, čakám %q (absence-backed eliminácia = repair)", gated.Hypotheses[1].Status, agentloop.HypothesisStatusSurvivedInput)
	}
	if !strings.Contains(gated.VerdictReason, reasonEliminationNotBacked) {
		t.Fatalf("verdict_reason=%q, čakám marker %q", gated.VerdictReason, reasonEliminationNotBacked)
	}
}

// TestGateDraftAbsenceBackedEliminationExplicitBranch — explicitná vetva:
// eliminated_by obsahuje absence ID; reálne overené evidence_id hypotézy
// (evOK v evidence_ids) NESMIE cross-satisfy explicitnú deklaráciu (inak by
// šlo gate obísť) → repair → UNPROVEN.
func TestGateDraftAbsenceBackedEliminationExplicitBranch(t *testing.T) {
	sink, evOK, evAbs := absenceBackingFixture(t)
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evOK}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H-surv", Status: "survived", EvidenceIDs: []string{evOK}},
			{ID: "H-elim", Status: "eliminated", EvidenceIDs: []string{evOK}, EliminatedBy: []string{evAbs}},
		},
		Claims: []agentloop.Claim{
			passingClaim(evOK),
			absenceBackingAbsenceClaim(evAbs),
		},
	}

	gated, passed, verdicts := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if !passed {
		t.Fatalf("passed=false, čakám true (oba claimy PASS); verdict_reason=%q", gated.VerdictReason)
	}
	absenceBackingAssertChain(t, gated, verdicts, evAbs)
	if gated.RootCause.Status != agentloop.StatusUnproven {
		t.Fatalf("status=%q, čakám UNPROVEN (explicitná absence deklarácia sa nedá cross-satisfy)", gated.RootCause.Status)
	}
}

// er59AbsenceText — absence text v tvare reálneho prázdneho log výsledku
// (rovnaký tvar ako er57ConclusiveLogsText, iný podmet).
const er59AbsenceText = `0 entries for event-exporter logs in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`

// er59AbsenceClaim — claim nad absence obálkou, ktorý claim gate prepustí
// (quote je byte-verbatim v uloženom raw). Musí PASS, aby test meral
// fail-closed vetvu survivor recompute, nie claim FAIL.
func er59AbsenceClaim(evidAbs string) agentloop.Claim {
	return agentloop.Claim{
		Text:           "no event-exporter log entries arrived in the window, so the missing logs explain the incident",
		EvidenceIDs:    []string{evidAbs},
		QuotedEvidence: []string{"0 entries for event-exporter logs"},
	}
}

// TestGateDraftUnknownHypothesisStatusFailClosed — AK-3: hypotéza
// so statusom "draft" (mimo {survived, active, proven} ∪ {eliminated}) nesmie
// obísť lifecycle — post-gate root_cause.status NIE JE PROVEN (očakávane
// UNRESOLVED) a verdict_reason nesie stabilný marker unknown_hypothesis_status.
// Pred/po je merané na tom istom reporte: model-set PROVEN pred gate-om,
// UNRESOLVED po ňom.
func TestGateDraftUnknownHypothesisStatusFailClosed(t *testing.T) {
	f := newAKFixture(t)
	evAbs := f.add("draft-absence", akToolLoki, `{app="event-exporter"}`, akAbsenceEnvelope(er59AbsenceText))
	repo := &mapEvidenceRepo{rows: f.rows}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, nilLogger())
	sink.threshold = 0.95

	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, EvidenceIDs: []string{evAbs}},
		Hypotheses: []agentloop.Hypothesis{
			{
				ID:          "H1",
				Status:      "draft",
				Text:        "event-exporter logs contain the error signature",
				EvidenceIDs: []string{evAbs},
			},
		},
		Claims: []agentloop.Claim{er59AbsenceClaim(evAbs)},
	}
	// PRED: model deklaroval PROVEN — presne fail-open vstup z.
	if rep.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("pred gate-om status=%q, čakám modelom deklarovaný PROVEN", rep.RootCause.Status)
	}

	gated, passed, _ := sink.gateDraftVerdicts(context.Background(), store.NewID().String(), rep)
	if !passed {
		t.Fatalf("passed=false, čakám true (claim PASS; downgrade nesmie byť artefakt claim FAILu); verdict_reason=%q", gated.VerdictReason)
	}
	// PO: fail-closed — nekanonický status nikdy nesmie nechať modelom
	// deklarovaný PROVEN (AK-3: status ≠ PROVEN).
	if gated.RootCause.Status == agentloop.StatusProven {
		t.Fatalf("po gate-i status=PROVEN, čakám fail-closed (nekanonický hypothesis status); verdict_reason=%q", gated.VerdictReason)
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("po gate-i status=%q, čakám UNRESOLVED (fail-closed vetva)", gated.RootCause.Status)
	}
	if !strings.Contains(gated.VerdictReason, agentloop.ReasonUnknownHypothesisStatus) {
		t.Fatalf("verdict_reason=%q neobsahuje marker %q", gated.VerdictReason, agentloop.ReasonUnknownHypothesisStatus)
	}
	if len(gated.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne (final status nie je PROVEN)", gated.DecisiveEvidenceIDs)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
