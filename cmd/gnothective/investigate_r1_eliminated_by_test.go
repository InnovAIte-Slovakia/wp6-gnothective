// R1 (Q7/B7) — eliminated_by perzistencia (migrácia 000038) nad
// REÁLNYM Postgresom (testcontainers; hp harness z investigate_hypothesis_persist_test.go).
//
// Pokrýva:
//
//	R1-1 — roundtrip: eliminovaná hypotéza s eliminated_by=[2 gate-verified ID]
//	       prejde report sinkom (Save) a E-06 riadok vráti tie isté ID v tom
//	       istom poradí; report.json nesie rovnaký tvar (F-405/F-406 parita).
//	       Opakovaný Save (UpsertAll path) pole zachová.
//	R1-2 — prázdny EliminatedBy (nil) → stĺpec eliminated_by je '{}' (nikdy
//	       NULL) a zápis nespadne (NOT NULL DEFAULT '{}'); neskorší zápis s
//	       hodnotou + návrat na prázdno nemení ostatné stĺpce (no-regression).
package main

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// r1AssertUUIDs — presná zhoda UUID polí (poradie je súčasť kontraktu).
func r1AssertUUIDs(t *testing.T, label string, got, want []pgtype.UUID) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, očakávam %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s[%d] = %v, očakávam %v", label, i, got[i], want[i])
		}
	}
}

// TestR1EliminatedByRoundtripDB — R1-1: Save → E-06 eliminated_by = vstup;
// report.json parita; opakovaný Save pole nezahodí.
func TestR1EliminatedByRoundtripDB(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	refuteA := hpSeedEvidence(t, s.ctx, s.repos, invID, "0 series for metric == N")
	refuteB := hpSeedEvidence(t, s.ctx, s.repos, invID, "0 entries for selector app=gitaly")
	support := hpSeedEvidence(t, s.ctx, s.repos, invID, "gitaly-0 | state=RUNNING | anchor=192.0.2.21")

	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "survivor hypothesis open", Confidence: 0.4},
		Hypotheses: []agentloop.Hypothesis{{
			ID:                "H1",
			Text:              "anchor IP is held by a gitaly pod",
			Status:            "eliminated",
			EvidenceIDs:       []string{support.String(), refuteA.String(), refuteB.String()},
			EliminatedBy:      []string{refuteA.String(), refuteB.String()},
			EliminationReason: "0 series for metric == N",
		}},
	}
	sink := hpNewSink(s)
	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("Save: %v", err)
	}

	wantEliminated := []pgtype.UUID{refuteA, refuteB}
	rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("hypothesis riadkov = %d, očakávam 1", len(rows))
	}
	r1AssertUUIDs(t, "E-06 eliminated_by", rows[0].EliminatedBy, wantEliminated)
	r1AssertUUIDs(t, "E-06 evidence_ids", rows[0].EvidenceIDs, []pgtype.UUID{support, refuteA, refuteB})

	rep, err := s.repos.Reports.GetByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("get report: %v", err)
	}
	var parsed agentloop.FinalReport
	if err := json.Unmarshal(rep.JSON, &parsed); err != nil {
		t.Fatalf("report.json parse: %v", err)
	}
	if len(parsed.Hypotheses) != 1 {
		t.Fatalf("report.json hypotheses = %d, očakávam 1", len(parsed.Hypotheses))
	}
	if got, want := parsed.Hypotheses[0].EliminatedBy, []string{refuteA.String(), refuteB.String()}; len(got) != len(want) {
		t.Fatalf("F-405/F-406: report.json eliminated_by = %v, očakávam %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("F-405/F-406: report.json eliminated_by[%d] = %q, očakávam %q", i, got[i], want[i])
			}
		}
	}

	// Idempotencia: druhý Save (UpsertAll) pole zachová, nič nezduplikuje.
	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("druhý Save: %v", err)
	}
	rows, err = s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses po druhom Save: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("po druhom Save riadkov = %d, očakávam 1", len(rows))
	}
	r1AssertUUIDs(t, "E-06 eliminated_by po druhom Save", rows[0].EliminatedBy, wantEliminated)
}

// TestR1EliminatedByEmptyDefaultNoRegression — R1-2: nil EliminatedBy →
// '{}' (nie NULL), zápis bez chyby; hodnota → prázdno nemení ostatné stĺpce.
func TestR1EliminatedByEmptyDefaultNoRegression(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	evID := hpSeedEvidence(t, s.ctx, s.repos, invID, "entries=1 for selector app=gitaly")

	base := store.Hypothesis{
		ID:              store.NewID(),
		InvestigationID: invID,
		Text:            "hypothesis without eliminated_by",
		Status:          agentloop.StatusActive,
		EvidenceIDs:     []pgtype.UUID{evID},
		QuotedEvidence:  nil,
		Reason:          store.NullText(),
	}
	if err := s.repos.Hypotheses.UpsertAll(s.ctx, invID, []store.Hypothesis{base}); err != nil {
		t.Fatalf("UpsertAll (nil eliminated_by): %v", err)
	}

	// Raw SQL: stĺpec musí byť ne-NULL prázdne pole (NOT NULL DEFAULT '{}').
	var isNull bool
	var cardinality int
	if err := s.pool.QueryRow(s.ctx,
		`SELECT eliminated_by IS NULL, cardinality(eliminated_by) FROM hypothesis WHERE investigation_id = $1`,
		invID).Scan(&isNull, &cardinality); err != nil {
		t.Fatalf("raw eliminated_by select: %v", err)
	}
	if isNull {
		t.Fatalf("eliminated_by je NULL, očakávam '{}' (NOT NULL DEFAULT)")
	}
	if cardinality != 0 {
		t.Fatalf("eliminated_by cardinality = %d, očakávam 0", cardinality)
	}

	rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list po UpsertAll: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("riadkov = %d, očakávam 1", len(rows))
	}
	if len(rows[0].EliminatedBy) != 0 {
		t.Fatalf("read-back eliminated_by = %v, očakávam prázdne", rows[0].EliminatedBy)
	}

	// Zápis s hodnotou na tom istom ord: eliminated_by sa naplní, ostatné stĺpce
	// ostávajú (text/status/evidence_ids sa nemenia).
	withElim := base
	withElim.EliminatedBy = []pgtype.UUID{evID}
	if err := s.repos.Hypotheses.UpsertAll(s.ctx, invID, []store.Hypothesis{withElim}); err != nil {
		t.Fatalf("UpsertAll (eliminated_by set): %v", err)
	}
	rows, err = s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list po druhom UpsertAll: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("riadkov = %d, očakávam 1 (žiadna duplicita)", len(rows))
	}
	r1AssertUUIDs(t, "eliminated_by po naplnení", rows[0].EliminatedBy, []pgtype.UUID{evID})
	if rows[0].Text != base.Text || rows[0].Status != base.Status {
		t.Fatalf("regresia stĺpcov: text=%q status=%q", rows[0].Text, rows[0].Status)
	}
	r1AssertUUIDs(t, "evidence_ids po naplnení", rows[0].EvidenceIDs, []pgtype.UUID{evID})

	// Návrat na prázdno (nil) nesmie spadnúť na NOT NULL.
	base.ID = withElim.ID
	if err := s.repos.Hypotheses.UpsertAll(s.ctx, invID, []store.Hypothesis{base}); err != nil {
		t.Fatalf("UpsertAll (návrat na nil eliminated_by): %v", err)
	}
	rows, err = s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list po treťom UpsertAll: %v", err)
	}
	if len(rows) != 1 || len(rows[0].EliminatedBy) != 0 {
		t.Fatalf("po návrate na nil: riadkov=%d eliminated_by=%v, očakávam 1/prázdne", len(rows), rows[0].EliminatedBy)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
