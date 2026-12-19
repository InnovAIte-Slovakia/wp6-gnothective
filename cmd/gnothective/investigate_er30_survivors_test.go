// Integračné testy review finding — E-06 statusy hypotéz nad REÁLNYM
// Postgresom (testcontainers; reuse hp harnessu z investigate_hypothesis_persist_test.go).
//
// Pokrýva:
//
//	AK-2 — survivor parita: count(E-06 status='ACTIVE') == count(report.json
//	       hypotheses[].status ≈ 'active') pre ten istý beh; REJECTED_CLAIM sa
//	       nezapočítava medzi survivors na žiadnej strane; rovnaká parita pre
//	       ELIMINATED a PROVEN.
//	AK-3 — claimy zamietnuté citation gate NIE sú v hypotheses[] (report.json),
//	       sú v rejected_claims[] a v E-06 nesú status REJECTED_CLAIM (nie
//	       UNRESOLVED) — survivors count ich nevidí.
//	AK-1 — dva deterministické behy s realistickou zmesou statusov (lowercase
//	       active/proven/eliminated z promptu + case varianty) → E-06 nesie
//	       reálne statusy, nie plošné UNRESOLVED (pôvodný defekt 75/75).
//	D2  — migrácia 000034: CHECK hypothesis_status_check prijíma ACTIVE aj
//	       REJECTED_CLAIM, neznámy status padá na 23514 (up/down cyklus celej
//	       schémy pokrýva internal/store TestMigrateDownToZeroThenReUp).
//	Idempotencia — opakovaný Save toho istého reportu: rovnaký počet riadkov,
//	       rovnaké statusy aj ord (žiadne duplicity).
package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// er30StatusCounts — počet E-06 riadkov podľa statusu.
func er30StatusCounts(rows []store.Hypothesis) map[string]int {
	out := make(map[string]int, len(rows))
	for i := range rows {
		out[rows[i].Status]++
	}
	return out
}

// er30ReportActive — počet report.json hypotéz so statusom ~ want
// (case-insensitive + trim — report.json nesie status modelu pred normalizáciou).
func er30ReportCount(parsed agentloop.FinalReport, want string) int {
	n := 0
	for i := range parsed.Hypotheses {
		if strings.EqualFold(strings.TrimSpace(parsed.Hypotheses[i].Status), want) {
			n++
		}
	}
	return n
}

// er30LoadReport — report.json (jsonb) → agentloop.FinalReport.
func er30LoadReport(t *testing.T, reps store.ReportRepository, invID pgtype.UUID) agentloop.FinalReport {
	t.Helper()
	rep, err := reps.GetByInvestigation(t.Context(), invID)
	if err != nil {
		t.Fatalf("get report: %v", err)
	}
	var parsed agentloop.FinalReport
	if err := json.Unmarshal(rep.JSON, &parsed); err != nil {
		t.Fatalf("report.json parse: %v", err)
	}
	return parsed
}

// er30AssertParity — AK-2: E-06 count(status) == report.json count(status),
// pre ACTIVE/ELIMINATED/PROVEN aj REJECTED_CLAIM.
func er30AssertParity(t *testing.T, counts map[string]int, parsed agentloop.FinalReport) {
	t.Helper()
	for _, status := range []string{agentloop.StatusActive, "ELIMINATED", agentloop.StatusProven} {
		if got, want := counts[status], er30ReportCount(parsed, status); got != want {
			t.Errorf("AK-2 parita %s: E-06=%d, report.json=%d", status, got, want)
		}
	}
	if got, want := counts[agentloop.StatusRejectedClaim], len(parsed.RejectedClaims); got != want {
		t.Errorf("AK-2 parita REJECTED_CLAIM: E-06=%d, rejected_claims=%d", got, want)
	}
}

// TestER30SurvivorParityAK2 — plný report s realistickou zmesou: lowercase
// statusy z promptu (active/proven/eliminated), case varianty, jeden claim
// zamietnutý citation gate (neexistujúce evidence_id) → rejected_claims[].
// Asertuje AK-2 paritu, AK-3 oddelenie a idempotenciu opakovaného Save.
func TestER30SurvivorParityAK2(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	evID := hpSeedEvidence(t, s.ctx, s.repos, invID,
		"database connection pool exhausted, max connections = 100")
	missingEvID := store.NewID().String()
	sink := hpNewSink(s)

	rejectedText := "deployment rollout v2.31 introduced the connection leak"
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Statement: "connection pool exhausted", Confidence: 0.8},
		Claims: []agentloop.Claim{
			{
				Text:           "database connection pool exhausted, max connections = 100",
				EvidenceIDs:    []string{evID.String()},
				QuotedEvidence: []string{"database connection pool exhausted"},
			},
			{
				Text:           rejectedText,
				EvidenceIDs:    []string{missingEvID},
				QuotedEvidence: []string{"connection leak introduced at 03:12"},
			},
		},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "konfiguračný drift vyčerpal connection pool", Status: "active", EvidenceIDs: []string{evID.String()}},
			{ID: "H2", Text: "starý klient drží spojenia", Status: "Active"},
			{ID: "H3", Text: "deployment leak", Status: "proven"},
			// Q7/B8: eliminácia musí deklarovať gate-verifikovaný
			// protidôkaz (eliminated_by) — inak ju repair pass demuje na
			// survivora. Fixture preto cituje reálne seednuté evidence.
			{ID: "H4", Text: "memory pressure na DB node", Status: "eliminated", EliminationReason: "protidôkaz v metrics", EliminatedBy: []string{evID.String()}},
			{ID: "H5", Text: "sieťová latencia", Status: "unresolved"},
		},
	}
	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses: %v", err)
	}
	// 5 hypotéz + 1 rejected claim; rejected je POSLEDNÝ (ord H+1).
	if len(rows) != 6 {
		t.Fatalf("E-06 riadkov = %d, očakávam 6 (5 hypotéz + 1 rejected claim)", len(rows))
	}
	if rows[5].Status != agentloop.StatusRejectedClaim || rows[5].Text != rejectedText {
		t.Errorf("posledný riadok = (%q, %q), očakávam rejected claim (%q, REJECTED_CLAIM)",
			rows[5].Text, rows[5].Status, rejectedText)
	}
	if rows[5].Ord != 6 {
		t.Errorf("rejected claim ord = %d, očakávam 6 (za hypotézami)", rows[5].Ord)
	}
	for i := range rows {
		if rows[i].Ord != int32(i+1) {
			t.Errorf("riadok %d: ord = %d, očakávam %d", i, rows[i].Ord, i+1)
		}
	}

	counts := er30StatusCounts(rows)
	want := map[string]int{
		agentloop.StatusActive:        2,
		agentloop.StatusProven:        1,
		"ELIMINATED":                  1,
		agentloop.StatusUnresolved:    1,
		agentloop.StatusRejectedClaim: 1,
	}
	for status, n := range want {
		if counts[status] != n {
			t.Errorf("E-06 status %s = %d, očakávam %d (real statuses, nie plošné UNRESOLVED)", status, counts[status], n)
		}
	}

	parsed := er30LoadReport(t, s.repos.Reports, invID)
	if len(parsed.Hypotheses) != 5 {
		t.Fatalf("report.json hypotheses = %d, očakávam 5 (rejected claim NIE je hypotéza)", len(parsed.Hypotheses))
	}
	if len(parsed.RejectedClaims) != 1 || parsed.RejectedClaims[0].Text != rejectedText {
		t.Fatalf("report.json rejected_claims = %+v, očakávam 1 so textom rejected claimu", parsed.RejectedClaims)
	}
	er30AssertParity(t, counts, parsed)

	// AK-3: rejected claim nesmie byť v hypotheses[] ani medzi survivors.
	for i := range parsed.Hypotheses {
		if parsed.Hypotheses[i].Text == rejectedText {
			t.Errorf("AK-3: rejected claim je v report.json hypotheses[] (%+v)", parsed.Hypotheses[i])
		}
	}
	if counts[agentloop.StatusActive] != 2 {
		t.Errorf("AK-3: survivors (ACTIVE) = %d, očakávam 2 (rejected claim sa nepočíta)", counts[agentloop.StatusActive])
	}
	// AK-3 v E-06: žiadny citation-gate zamietnutý riadok nesmie mať UNRESOLVED.
	for i := range rows {
		if rows[i].Reason.Valid && strings.HasPrefix(rows[i].Reason.String, "citation gate:") &&
			rows[i].Status != agentloop.StatusRejectedClaim {
			t.Errorf("AK-3: citation-gate riadok ord=%d má status %q, očakávam REJECTED_CLAIM", rows[i].Ord, rows[i].Status)
		}
	}

	// Idempotencia: opakovaný Save toho istého reportu → rovnaké riadky.
	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("Save (rerun): %v", err)
	}
	again, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses po rerun: %v", err)
	}
	if len(again) != len(rows) {
		t.Fatalf("po rerun riadkov = %d, očakávam %d (žiadne duplicity)", len(again), len(rows))
	}
	for i := range again {
		if again[i].Status != rows[i].Status || again[i].Text != rows[i].Text || again[i].Ord != rows[i].Ord {
			t.Errorf("po rerun riadok %d = (%q, %q, ord %d), prvý beh (%q, %q, ord %d)",
				i, again[i].Text, again[i].Status, again[i].Ord, rows[i].Text, rows[i].Status, rows[i].Ord)
		}
	}
}

// TestER30AK1TwoRunsRealStatuses — AK-1 deterministický: dva rôzne realistické
// behy (fixture A: lowercase active/proven/eliminated bez claimov; fixture B:
// zmes case variantov + claim zamietnutý gate) → E-06 obsahuje reálne statusy,
// nie UNRESOLVED pre všetko.
func TestER30AK1TwoRunsRealStatuses(t *testing.T) {
	s := hpNewStack(t)
	cases := []struct {
		name string
		hyps []agentloop.Hypothesis
		// claims bez quoted evidence → gate FAIL (neoveriteľný claim)
		rejectClaim bool
		// eliminatedByEvidence — Q7/B8: eliminovaná hypotéza
		// potrebuje gate-verified protidôkaz; bez neho ju repair pass demuje
		// na survivora (ACTIVE), takže by sa stratila pokrytá normalizácia
		// case-variantného "Eliminated".
		eliminatedByEvidence bool
		want                 map[string]int
	}{
		{
			name: "beh A — lowercase statusy z promptu",
			hyps: []agentloop.Hypothesis{
				{ID: "H1", Text: "konfiguračný drift", Status: "active"},
				{ID: "H2", Text: "deployment leak", Status: "proven"},
				{ID: "H3", Text: "sieťová latencia", Status: "eliminated", EliminationReason: "protidôkaz"},
			},
			want: map[string]int{agentloop.StatusActive: 1, agentloop.StatusProven: 1, "ELIMINATED": 1},
		},
		{
			name: "beh B — case varianty + rejected claim",
			hyps: []agentloop.Hypothesis{
				{ID: "H1", Text: "aktívna hypotéza", Status: "ACTIVE"},
				{ID: "H2", Text: "vylúčená hypotéza", Status: "Eliminated", EliminationReason: "protidôkaz"},
				{ID: "H3", Text: "otvorená hypotéza", Status: " unresolved "},
			},
			rejectClaim:          true,
			eliminatedByEvidence: true,
			want:                 map[string]int{agentloop.StatusActive: 1, "ELIMINATED": 1, agentloop.StatusUnresolved: 1, agentloop.StatusRejectedClaim: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invID := hpSeedInv(t, s.ctx, s.repos)
			sink := hpNewSink(s)
			hyps := append([]agentloop.Hypothesis(nil), tc.hyps...)
			if tc.eliminatedByEvidence {
				// Beh A nemá claims → gate short-circuit; beh B gate beží a
				// elimináciu podoprie reálne seednuté evidence (usable raw).
				evID := hpSeedEvidence(t, s.ctx, s.repos, invID,
					"database connection pool exhausted, max connections = 100")
				hyps[1].EliminatedBy = []string{evID.String()}
			}
			report := agentloop.FinalReport{
				RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved},
				Hypotheses: hyps,
			}
			if tc.rejectClaim {
				report.Claims = []agentloop.Claim{{
					Text:           "claim bez overiteľnej citácie",
					EvidenceIDs:    []string{store.NewID().String()},
					QuotedEvidence: []string{"nesedí so žiadnym dôkazom"},
				}}
			}
			if err := sink.Save(s.ctx, invID.String(), report); err != nil {
				t.Fatalf("Save: %v", err)
			}
			rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
			if err != nil {
				t.Fatalf("list hypotheses: %v", err)
			}
			counts := er30StatusCounts(rows)
			for status, n := range tc.want {
				if counts[status] != n {
					t.Errorf("E-06 status %s = %d, očakávam %d (riadky: %+v)", status, counts[status], n, counts)
				}
			}
			if counts[agentloop.StatusUnresolved] == len(rows) {
				t.Fatalf("AK-1: všetky riadky UNRESOLVED (pôvodný defekt 75/75) — normalizácia nefunguje: %+v", counts)
			}
			er30AssertParity(t, counts, er30LoadReport(t, s.repos.Reports, invID))
		})
	}
}

// TestER30MigrationConstraint000034 — D2: schéma testovacieho zásobníka je na
// najnovšej migrácii (hpNewStack = startGoldenSchema → migrate up) a CHECK
// hypothesis_status_check prijíma ACTIVE aj REJECTED_CLAIM (000034) a
// ABANDONED (000040, review finding #218 nález 7); neznámy status padá na 23514
// (check_violation). Down/up cyklus celej schémy pokrýva internal/store
// TestMigrateDownToZeroThenReUp.
func TestER30MigrationConstraint000034(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)

	var def string
	if err := s.pool.QueryRow(s.ctx,
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'hypothesis_status_check'`).Scan(&def); err != nil {
		t.Fatalf("constraint hypothesis_status_check: %v", err)
	}
	for _, want := range []string{agentloop.StatusActive, agentloop.StatusRejectedClaim, agentloop.StatusAbandoned} {
		if !strings.Contains(def, want) {
			t.Errorf("CHECK definícia %q neobsahuje %q (migrácia 000034/000040 neprebehla)", def, want)
		}
	}

	insert := func(ord int32, status string) error {
		_, err := s.pool.Exec(s.ctx,
			`INSERT INTO hypothesis (id, investigation_id, ord, "text", status) VALUES ($1, $2, $3, $4, $5)`,
			store.NewID(), invID, ord, "migrácia 000034/000040", status)
		return err
	}
	if err := insert(1, agentloop.StatusActive); err != nil {
		t.Errorf("INSERT status ACTIVE zlyhal (CHECK nerozšírený): %v", err)
	}
	if err := insert(2, agentloop.StatusRejectedClaim); err != nil {
		t.Errorf("INSERT status REJECTED_CLAIM zlyhal (CHECK nerozšírený): %v", err)
	}
	if err := insert(3, agentloop.StatusAbandoned); err != nil {
		t.Errorf("INSERT status ABANDONED zlyhal (migrácia 000040 nerozšírila CHECK): %v", err)
	}
	err := insert(4, "BOGUS")
	if err == nil {
		t.Fatal("INSERT neznámeho statusu prešiel — CHECK nefunguje")
	}
	if !strings.Contains(err.Error(), "23514") {
		t.Errorf("neznámy status: err = %v, očakávam check_violation 23514", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
