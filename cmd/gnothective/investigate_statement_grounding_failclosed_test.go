package main

// review finding S2 — fail-closed konzumácia D13 statement groundingu v
// reportSinkAdapter:
//
//   - AK-2 counter gnothective_statement_grounding_skipped_total{reason=
//     basis_truncated}: počíta skip VIEW-groundingu (orezaný view → plné
//     uložené raw) bez ohľadu na status root cause aj bez ohľadu na to, či sa
//     tokeny z plného raw recoverli; netruncated grounding counter nezvyšuje,
//   - UnverifiedClaims (degraded bunka A4) IBA pri PROVEN: unverified tokeny
//     (DS-08 head-obálka) nastavia flag + verdict_reason segment a NIKDY
//     neflipnú status; ne-PROVEN statusy dostanú len WARN,
//   - review_queue seam: report s UnverifiedClaims zo STATEMENT groundingu
//     (žiadne citation failures) zakladá disputed_proven riadok s objectionom
//     z verdict_reason a prázdnym contradicting_evidence_ids (builder musí
//     tolerovať neprítomnosť citation failures — review finding S2 overenie).
//
// Fixtúry sú čisté (fakeEvidenceRepo, žiadna DB): truncated view vzniká
// reálnou geometriou citation.BuildMaterial (head 50 riadkov ∪ key-line okná)
// — token je za head hranicou, DS-08 obálka je validný viacriadkový JSON s
// `_truncated`+`payload_head`.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// sgFixedNow — deterministický čas pre review_queue TTL asserty.
var sgFixedNow = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

// sgReviewQueueStub — non-nil reviewQueue seam (reviewQueueRow ho len testuje
// na nil; zápisové metódy sa v tomto súbore nevolajú). Embedding rozhrania drží
// stub bez 7 metód (žiadny druhý zdroj správania).
type sgReviewQueueStub struct{ store.ReviewQueueRepository }

// sgNewInstrumentedSink — sink nad jedným dôkazom s metrikami z reálneho
// testovacieho metra (rovnaký vzor ako investigate_verdict_wiring_test.go).
func sgNewInstrumentedSink(t *testing.T, raw []byte) (*reportSinkAdapter, *captureLogger, *scrapeTarget, string) {
	t.Helper()
	evidID := store.NewID().String()
	evRepo := &fakeEvidenceRepo{last: &store.Evidence{
		ID:        mustUUID(t, evidID),
		RawResult: raw,
	}}
	log := &captureLogger{}
	tgt := newBareTarget(t)
	m, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	sink := newReportSink(&fakeReportRepo{}, evRepo, nil, nil, log)
	sink.threshold = 0.95
	sink.metrics = m
	sink.now = func() time.Time { return sgFixedNow }
	return sink, log, tgt, evidID
}

// sgSkippedCount — súčet série counteru pre reason=basis_truncated (chýbajúca
// family = 0; iné reason hodnoty sa nepočítajú, aby test videl aj drift labelu).
func sgSkippedCount(t *testing.T, tgt *scrapeTarget) float64 {
	t.Helper()
	ex := parseExposition(t, tgt.scrape(t))
	var sum float64
	for _, s := range ex.samplesNamed(telemetry.MetricStatementGroundingSkippedTotal) {
		if s.labels["reason"] == telemetry.StatementGroundingSkipBasisTruncated {
			sum += s.value
		}
	}
	return sum
}

// sgTruncatedPlainRaw — 60 riadkov plain textu; token na poslednom riadku je ZA
// head stropom (50) a bez anchorov (prázdna query) ho key-line view neprinesie
// → Material.Truncated=true, plné uložené raw ho však obsahuje.
func sgTruncatedPlainRaw() []byte {
	lines := make([]string, 0, 60)
	for i := 0; i < 59; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d filler without payload", i))
	}
	lines = append(lines, "sustained ingest latency 4321 ms")
	return []byte(strings.Join(lines, "\n"))
}

// sgStoredEnvelopeRaw — DS-08 head-obálka uloženého raw_resultu (validný JSON
// objekt `_truncated`+`payload_head`) s viac ako 50 riadkami, takže aj jej VIEW
// je orezaný → grounding sa pokúsi dotiahnuť plné raw, ktoré je obálka
// (originál nezvratne preč) → chýbajúce tokeny sú unverified, nie nepodložené.
func sgStoredEnvelopeRaw(t *testing.T) []byte {
	t.Helper()
	head := make([]string, 0, 56)
	for i := 0; i < 56; i++ {
		head = append(head, fmt.Sprintf("head line %02d", i))
	}
	env := struct {
		Truncated     bool     `json:"_truncated"`
		OriginalBytes int      `json:"original_bytes"`
		PayloadHead   string   `json:"payload_head"`
		HeadLines     []string `json:"head_lines"`
	}{
		Truncated:     true,
		OriginalBytes: 1048576,
		PayloadHead:   "head of original payload",
		HeadLines:     head,
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return raw
}

// sgProvenReport — PROVEN report s jedným citovaným dôkazom + problem id
// (WARN polia).
func sgProvenReport(evidID, statement string) agentloop.FinalReport {
	return agentloop.FinalReport{
		Problem: agentloop.Problem{ID: "prob-er36"},
		RootCause: agentloop.RootCause{
			Status: agentloop.StatusProven, Statement: statement, EvidenceIDs: []string{evidID},
		},
	}
}

// sgWarns — počet WARN eventov daného msg.
func sgWarns(log *captureLogger, msg string) []kvEntry {
	var out []kvEntry
	for _, e := range log.warns {
		if e.msg == msg {
			out = append(out, e)
		}
	}
	return out
}

// TestStatementGroundingBasisTruncatedCountsSkip — AK-2: orezaný VIEW bázy
// (token za head hranicou) → counter +1 pri KAŽDOM stave root cause a bez
// ohľadu na to, či sa token z plného raw recoveroval. Recovered PROVEN ostáva
// PROVEN; nerecovered PROVEN flipuje na UNRESOLVED (counter sa počíta aj tak —
// meraný jav je skip VIEW-groundingu, nie verdikt).
func TestStatementGroundingBasisTruncatedCountsSkip(t *testing.T) {
	cases := []struct {
		name      string
		status    string
		statement string
		wantFlip  bool
	}{
		{
			name:      "recovered token, PROVEN ostáva",
			status:    agentloop.StatusProven,
			statement: "Ingest latency held at 4321 ms for the whole window.",
			wantFlip:  false,
		},
		{
			name:      "nerecovered token, PROVEN flipuje",
			status:    agentloop.StatusProven,
			statement: "Ingest latency held at 5555 ms for the whole window.",
			wantFlip:  true,
		},
		{
			name:      "nerecovered token, ne-PROVEN bez flipu",
			status:    agentloop.StatusUnresolved,
			statement: "Ingest latency held at 5555 ms for the whole window.",
			wantFlip:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink, log, tgt, evidID := sgNewInstrumentedSink(t, sgTruncatedPlainRaw())
			rep := sgProvenReport(evidID, tc.statement)
			rep.RootCause.Status = tc.status

			out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)

			wantStatus := tc.status
			if tc.wantFlip {
				wantStatus = agentloop.StatusUnresolved
			}
			if out.RootCause.Status != wantStatus {
				t.Fatalf("status=%q, čakám %q", out.RootCause.Status, wantStatus)
			}
			if out.UnverifiedClaims {
				t.Fatal("UnverifiedClaims=true, čakám false (báza nie je DS-08 obálka)")
			}
			if got := sgSkippedCount(t, tgt); got != 1 {
				t.Fatalf("%s{reason=%s} = %v, čakám 1 (skip VIEW-groundingu)",
					telemetry.MetricStatementGroundingSkippedTotal,
					telemetry.StatementGroundingSkipBasisTruncated, got)
			}
			if warns := sgWarns(log, "statement_grounding_basis_unverified"); len(warns) != 0 {
				t.Fatalf("unverified WARN=%d, čakám 0 (plné raw token buď mal, alebo nemal — nie unverified)", len(warns))
			}
		})
	}
}

// TestStatementGroundingUnverifiedNoTruncatedBasisNotCounted — kontrola
// protismeru: grounding nad NEorezanou bázou counter nezvyšuje (aj keď flipuje).
func TestStatementGroundingUnverifiedNoTruncatedBasisNotCounted(t *testing.T) {
	sink, _, tgt, evidID := sgNewInstrumentedSink(t, []byte("queue depth peaked at 17"))
	rep := sgProvenReport(evidID, "Queue depth peaked at 5555 for the window.")

	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (nepodložené číslo, enforce)", out.RootCause.Status)
	}
	if got := sgSkippedCount(t, tgt); got != 0 {
		t.Fatalf("counter=%v, čakám 0 (žiadny truncation skip)", got)
	}
}

// TestStatementGroundingUnverifiedSetsFlagProven — review finding: DS-08 obálka +
// chýbajúci token + PROVEN → UnverifiedClaims=true, verdict_reason nesie
// statement_unverified, WARN statement_grounding_basis_unverified s počtom,
// status ostáva PROVEN (žiadny flip) — a counter skipu sa počíta (obálka sa
// dotiahla cez truncation cestu).
func TestStatementGroundingUnverifiedSetsFlagProven(t *testing.T) {
	sink, log, tgt, evidID := sgNewInstrumentedSink(t, sgStoredEnvelopeRaw(t))
	rep := sgProvenReport(evidID, "p99 latency peaked at 31415 ms on the ingest path.")

	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)

	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (unverified sa NIKDY neflipuje)", out.RootCause.Status)
	}
	if out.RootCause.EliminationReason != "" {
		t.Fatalf("elimination_reason=%q, čakám prázdne", out.RootCause.EliminationReason)
	}
	if !out.UnverifiedClaims {
		t.Fatal("UnverifiedClaims=false, čakám true (degradovaná bunka A4)")
	}
	if !strings.Contains(out.VerdictReason, "statement_unverified") {
		t.Fatalf("verdict_reason=%q, čakám segment s statement_unverified", out.VerdictReason)
	}
	warns := sgWarns(log, "statement_grounding_basis_unverified")
	if len(warns) != 1 {
		t.Fatalf("statement_grounding_basis_unverified WARN=%d, čakám 1", len(warns))
	}
	if got := warns[0].kv["unverified_count"]; got != 1 {
		t.Fatalf("unverified_count=%v, čakám 1 (token 31415)", got)
	}
	if got := warns[0].kv["problem_id"]; got != "prob-er36" {
		t.Fatalf("problem_id=%v, čakám prob-er36", got)
	}
	if got := sgSkippedCount(t, tgt); got != 1 {
		t.Fatalf("counter=%v, čakám 1 (DS-08 obálka = truncation cesta)", got)
	}
}

// TestStatementGroundingUnverifiedNonProvenWarnOnly — ne-PROVEN status: flag je
// PROVEN-only semantika → žiadny UnverifiedClaims, žiadny verdict_reason
// segment, ale WARN aj counter (skip VIEW-groundingu) sa dejú.
func TestStatementGroundingUnverifiedNonProvenWarnOnly(t *testing.T) {
	sink, log, tgt, evidID := sgNewInstrumentedSink(t, sgStoredEnvelopeRaw(t))
	rep := sgProvenReport(evidID, "p99 latency peaked at 31415 ms on the ingest path.")
	rep.RootCause.Status = agentloop.StatusUnresolved

	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)

	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (bez zmeny)", out.RootCause.Status)
	}
	if out.UnverifiedClaims {
		t.Fatal("UnverifiedClaims=true, čakám false (flag je PROVEN-only)")
	}
	if out.VerdictReason != "" {
		t.Fatalf("verdict_reason=%q, čakám prázdne (non-PROVEN = len WARN)", out.VerdictReason)
	}
	if warns := sgWarns(log, "statement_grounding_basis_unverified"); len(warns) != 1 {
		t.Fatalf("unverified WARN=%d, čakám 1", len(warns))
	}
	if got := sgSkippedCount(t, tgt); got != 1 {
		t.Fatalf("counter=%v, čakám 1 (počíta sa bez ohľadu na status)", got)
	}
}

// TestReviewQueueRowFromStatementUnverified — review finding S2 (review_queue seam)
// UnverifiedClaims nastavený STATEMENT groundingom (citation failures
// neexistujú) musí vyrobiť zmysluplný disputed_proven riadok: objection z
// verdict_reason (náš segment), žiadne contradicting evidence ID (builder
// toleruje prázdne pole — reviewTextArray → NULL), TTL 7 dní.
func TestReviewQueueRowFromStatementUnverified(t *testing.T) {
	sink, _, _, evidID := sgNewInstrumentedSink(t, sgStoredEnvelopeRaw(t))
	sink.reviewQueue = sgReviewQueueStub{}
	rep := sgProvenReport(evidID, "p99 latency peaked at 31415 ms on the ingest path.")

	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)
	if !out.UnverifiedClaims {
		t.Fatal("predpoklad testu: statement grounding má nastaviť UnverifiedClaims")
	}

	row := sink.reviewQueueRow(mustUUID(t, store.NewID().String()), out)
	if row == nil {
		t.Fatal("reviewQueueRow=nil, čakám disputed_proven riadok")
	}
	if row.Kind != store.ReviewKindDisputedProven {
		t.Fatalf("kind=%q, čakám %q", row.Kind, store.ReviewKindDisputedProven)
	}
	if !row.VerifierObjection.Valid || !strings.Contains(row.VerifierObjection.String, "statement_unverified") {
		t.Fatalf("objection=%v, čakám verdict_reason segment s statement_unverified", row.VerifierObjection)
	}
	if len(row.ContradictingEvidenceIDs) != 0 {
		t.Fatalf("contradicting_evidence_ids=%v, čakám prázdne (citation failures neexistujú)", row.ContradictingEvidenceIDs)
	}
	if len(row.Survivors) != 0 {
		t.Fatalf("survivors=%s, čakám NULL pre disputed_proven", row.Survivors)
	}
	if want := sgFixedNow.Add(store.ReviewDisputeTTL); !row.ExpiresAt.Valid || !row.ExpiresAt.Time.Equal(want) {
		t.Fatalf("expires_at=%v, čakám %v (created_at + 7d)", row.ExpiresAt, want)
	}
}

// sgMissingBasisCount — série counteru pre reason=missing_basis (review finding, issue
// #228, rule 4); iné reason hodnoty sa nepočítajú, aby test videl aj drift
// labelu.
func sgMissingBasisCount(t *testing.T, tgt *scrapeTarget) float64 {
	t.Helper()
	ex := parseExposition(t, tgt.scrape(t))
	var sum float64
	for _, s := range ex.samplesNamed(telemetry.MetricStatementGroundingSkippedTotal) {
		if s.labels["reason"] == telemetry.StatementGroundingSkipMissingBasis {
			sum += s.value
		}
	}
	return sum
}

// TestER44StatementGroundingMissingBasisHasConsumer — review finding (rule
// 4): Grounding.MissingBasis mal zapisovateľa, ale žiadneho konzumenta.
// Konzument = counter gnothective_statement_grounding_skipped_total{reason=
// missing_basis} + WARN statement_grounding_basis_missing s forenznými ids.
// Fail-open A pravidlo sa NEMENÍ: statement podložený zvyšnými bázami ostáva
// PROVEN, UnverifiedClaims=false, verdict_reason prázdny.
func TestER44StatementGroundingMissingBasisHasConsumer(t *testing.T) {
	sink, log, tgt, evidID := sgNewInstrumentedSink(t, []byte("p99 latency peaked at 31415 ms on the ingest path."))
	unknownID := store.NewID().String()
	rep := sgProvenReport(evidID, "p99 latency peaked at 31415 ms on the ingest path.")
	rep.RootCause.EvidenceIDs = append(rep.RootCause.EvidenceIDs, unknownID)

	out := sink.applyStatementGrounding(context.Background(), store.NewID().String(), rep, statementGroundingEnforce)

	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (A pravidlo je fail-open)", out.RootCause.Status)
	}
	if out.UnverifiedClaims {
		t.Fatal("UnverifiedClaims=true, čakám false (chýbajúca báza nie je D13 unverified)")
	}
	if out.VerdictReason != "" {
		t.Fatalf("verdict_reason=%q, čakám prázdne", out.VerdictReason)
	}
	if got := sgMissingBasisCount(t, tgt); got != 1 {
		t.Fatalf("counter reason=missing_basis=%v, čakám 1 (konzument poľa MissingBasis)", got)
	}
	if got := sgSkippedCount(t, tgt); got != 0 {
		t.Fatalf("counter reason=basis_truncated=%v, čakám 0", got)
	}
	warns := sgWarns(log, "statement_grounding_basis_missing")
	if len(warns) != 1 {
		t.Fatalf("statement_grounding_basis_missing WARN=%d, čakám 1", len(warns))
	}
	if got := warns[0].kv["missing_count"]; got != 1 {
		t.Fatalf("missing_count=%v, čakám 1", got)
	}
	if got := warns[0].kv["evidence_ids"]; got != unknownID {
		t.Fatalf("evidence_ids=%v, čakám %s", got, unknownID)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
