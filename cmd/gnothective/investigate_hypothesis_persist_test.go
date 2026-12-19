// Integračné testy E-06 perzistencie hypotéz (S3 — AK-1..AK-4).
//
// Overujú S2 zapojenie report sinku (investigate_adapters.go) nad REÁLNYM
// Postgresom (testcontainers; bez Dockera skip s dôvodom — house kultúra
// golden/seed testov) a zodpovedajú otvorené otázky S2:
//
//	AK-1 — po citation-gate downgrade claimu existuje E-06 riadok
//	       (UNRESOLVED, evidence_ids z claimu, reason = Verdict.Detail,
//	       quoted_evidence = forenzná stopa claimu — S-7/#195) a report.json
//	       nesie ten istý tvar (F-405/F-406 zhoda tabuľka↔JSON); opakovaný
//	       Save (UPDATE path) evidence_ids aj quoted_evidence zachová.
//	AK-2 — opakovaný Save tej istej investigácie je idempotentný: druhý beh
//	       prepíše hodnoty na mieste (žiadne duplicity), kratší zoznam zmaže
//	       stale ord stĺpce; report riadok ostáva 1:1 (Update, nie druhý Create).
//	AK-3 — modelom navrhnuté hypotézy sa perzistujú so svojím statusom
//	       (normalizácia na DB CHECK množinu PROVEN|ELIMINATED|UNRESOLVED,
//	       prázdny reason → NULL) a PASS citation gate ich necháva tak.
//	AK-4 — report riadok + hypotézy v JEDNEJ tx: chyba INSERTu hypotéz
//	       (fault injection trigger) vráti celú tx — report riadok nevznikne;
//	       chýbajúca investigácia (FK) → Save zlyhá a nič sa nezapíše.
//	Fallback — bez tx-kapacity (nil pool) report ostáva perzistentný a chyba
//	       hypotéz sa propaguje (dokumentovaná slabšia atomicita, S2 kontrakt).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// hpStack — prostredie jedného integračného testu: testcontainers Postgres
// s migrovanou schémou + repos nad ním.
type hpStack struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	repos store.Repos
}

// hpNewStack — docker gate + testcontainers Postgres + migrácie (rovnaký
// harness ako TestSeedClusterContextRealDB / golden replay; DSN sa nevypisuje).
func hpNewStack(t *testing.T) hpStack {
	t.Helper()
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("E-06 perzistencia vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	return hpStack{ctx: t.Context(), pool: pool, repos: store.NewRepos(pool)}
}

// hpSeedInv — problem_cluster → investigation (FK reťaz E-04; house vzor
// seedChain v investigate_adapters_seed_test.go).
func hpSeedInv(t *testing.T, ctx context.Context, repos store.Repos) pgtype.UUID {
	t.Helper()
	now := time.Now().UTC()
	clusterID, invID := store.NewID(), store.NewID()
	if err := repos.Clusters.Create(ctx, store.ProblemCluster{
		ID: clusterID, Category: "hp-test", CreatedAt: now, UpdatedAt: now,
		SharedAnchors: []byte(`[{"type":"host","value":"node-hp"}]`),
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}
	if err := repos.Investigations.Create(ctx, store.Investigation{
		ID: invID, ProblemClusterID: clusterID, State: "reported", Attempt: 1,
	}); err != nil {
		t.Fatalf("seed investigation: %v", err)
	}
	return invID
}

// hpSeedEvidence — E-05 riadok s raw_result vo validnom JSONB tvare
// (produkčná cesta jsonbSafeEvidence obaľuje text do {"text": ...}); vracia
// evidence UUID. Gate ho číta cez reálny evidenceStoreView.
func hpSeedEvidence(t *testing.T, ctx context.Context, repos store.Repos, invID pgtype.UUID, raw string) pgtype.UUID {
	t.Helper()
	evID := store.NewID()
	payload := []byte(`{"text":"` + raw + `"}`)
	if err := repos.Evidence.Create(ctx, store.Evidence{
		ID: evID, InvestigationID: invID, Tool: "hp_test_tool", Query: "hp-test",
		Ts: time.Now().UTC(), RawResult: payload, ResultHash: "hp-test-seed",
	}); err != nil {
		t.Fatalf("seed evidence: %v", err)
	}
	return evID
}

// hpNewSink — produkčný report sink s tx-kapacitou (pool) a deterministickým
// prahom (DefaultThreshold; testovací seam, rovnaký princíp ako S2 unit testy).
func hpNewSink(s hpStack) *reportSinkAdapter {
	sink := newReportSink(s.repos.Reports, s.repos.Evidence, s.repos.Hypotheses, s.pool, nilLogger())
	sink.threshold = citation.DefaultThreshold
	return sink
}

// hpCount — počet riadkov tabuľky pre investigáciu (raw SQL; table je fixný
// literál z call sites, nie vstup testu).
func hpCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string, invID pgtype.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM "+table+" WHERE investigation_id = $1", invID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestReportSinkHypothesisPersistAK1Downgrade — AK-1 (review finding #209
// D3 kontrakt): claim citujúci evidence_id, ktoré v Evidence Store neexistuje
// (platné UUID), padá v citation gate na evidence_not_found → ApplyDowngrade ho
// presunie z claims[] do rejected_claims[] (status REJECTED_CLAIM, evidence_ids
// z claimu, reason = Verdict.Detail) — NIE do hypotheses[]. E-06 riadok musí
// existovať a niesť ten istý tvar ako report.json (F-405/F-406 konzistencia
// tabuľka ↔ finálny report).
func TestReportSinkHypothesisPersistAK1Downgrade(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)

	missingEvID := store.NewID().String() // platné UUID, v evidence NEEXISTUJE
	claimText := "network latency between microservices increased sharply overnight"
	quote := "p99 latency rose from 120ms to 950ms within ten minutes"
	sink := hpNewSink(s)
	report := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "declared root cause", Confidence: 0.9},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{missingEvID},
			QuotedEvidence: []string{quote},
		}},
	}

	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("Save: %v", err)
	}

	wantReason := citation.Verdict{Reason: citation.ReasonEvidenceNotFound, EvidenceID: missingEvID}.Detail()

	rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("hypothesis riadkov = %d, očakávam 1 (downgradovaný claim)", len(rows))
	}
	row := rows[0]
	if row.Ord != 1 {
		t.Errorf("ord = %d, očakávam 1", row.Ord)
	}
	if row.Text != claimText {
		t.Errorf("text = %q, očakávam text claimu %q", row.Text, claimText)
	}
	if row.Status != agentloop.StatusRejectedClaim {
		t.Errorf("status = %q, očakávam REJECTED_CLAIM (ER-30/#209: claim nie je hypotéza)", row.Status)
	}
	if len(row.EvidenceIDs) != 1 || row.EvidenceIDs[0] != mustUUID(t, missingEvID) {
		t.Errorf("evidence_ids = %v, očakávam [%s] z claimu", row.EvidenceIDs, missingEvID)
	}
	if !row.Reason.Valid || row.Reason.String != wantReason {
		t.Errorf("reason = %+v, očakávam %q (Verdict.Detail)", row.Reason, wantReason)
	}
	// S-7 (#195): quoted_evidence prežije downgrade — forenzná stopa „prečo
	// claim zlyhal" nesmie zmiznúť pri presune claimu do hypotheses[].
	var rowQuotes []string
	if err := json.Unmarshal(row.QuotedEvidence, &rowQuotes); err != nil {
		t.Fatalf("E-06 quoted_evidence parse: %v (raw=%s)", err, row.QuotedEvidence)
	}
	if len(rowQuotes) != 1 || rowQuotes[0] != quote {
		t.Errorf("E-06 quoted_evidence = %v, očakávam [%q]", rowQuotes, quote)
	}

	rep, err := s.repos.Reports.GetByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("get report: %v", err)
	}
	if rep.RootCauseStatus != agentloop.StatusUnresolved {
		t.Errorf("report.root_cause_status = %q, očakávam UNRESOLVED (downgrade)", rep.RootCauseStatus)
	}
	var parsed agentloop.FinalReport
	if err := json.Unmarshal(rep.JSON, &parsed); err != nil {
		t.Fatalf("report.json parse: %v", err)
	}
	if len(parsed.Claims) != 0 {
		t.Errorf("report.json claims = %d, očakávam 0 (claim downgradovaný)", len(parsed.Claims))
	}
	// review finding #209 D3: downgradovaný claim patrí do rejected_claims[], hypotheses[]
	// ostáva prázdne (survivors count Q7 nesmie vidieť claim).
	if len(parsed.Hypotheses) != 0 {
		t.Fatalf("report.json hypotheses = %d, očakávam 0 (claim nie je hypotéza)", len(parsed.Hypotheses))
	}
	if len(parsed.RejectedClaims) != 1 {
		t.Fatalf("report.json rejected_claims = %d, očakávam 1", len(parsed.RejectedClaims))
	}
	h := parsed.RejectedClaims[0]
	if h.Text != row.Text || h.Status != row.Status {
		t.Errorf("F-405/F-406: report.json (text=%q, status=%q) != E-06 riadok (text=%q, status=%q)",
			h.Text, h.Status, row.Text, row.Status)
	}
	if len(h.EvidenceIDs) != 1 || h.EvidenceIDs[0] != missingEvID {
		t.Errorf("F-405/F-406: report.json evidence_ids = %v, očakávam [%s]", h.EvidenceIDs, missingEvID)
	}
	if len(h.QuotedEvidence) != 1 || h.QuotedEvidence[0] != quote {
		t.Errorf("F-405/F-406: report.json quoted_evidence = %v, očakávam [%q]", h.QuotedEvidence, quote)
	}
	if h.EliminationReason != row.Reason.String {
		t.Errorf("F-405/F-406: report.json elimination_reason = %q, očakávam %q", h.EliminationReason, row.Reason.String)
	}

	// S-7 UPDATE-path: opakovaný Save ide cez UpsertAll ON CONFLICT DO UPDATE —
	// musí prepísať (nie vyprázdniť) evidence_ids aj quoted_evidence.
	if err := sink.Save(s.ctx, invID.String(), report); err != nil {
		t.Fatalf("Save (rerun): %v", err)
	}
	rowsAfter, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses po rerun: %v", err)
	}
	if len(rowsAfter) != 1 {
		t.Fatalf("po rerun hypothesis riadkov = %d, očakávam 1 (Update na mieste)", len(rowsAfter))
	}
	after := rowsAfter[0]
	if len(after.EvidenceIDs) != 1 || after.EvidenceIDs[0] != mustUUID(t, missingEvID) {
		t.Errorf("po rerun evidence_ids = %v, očakávam [%s]", after.EvidenceIDs, missingEvID)
	}
	var afterQuotes []string
	if err := json.Unmarshal(after.QuotedEvidence, &afterQuotes); err != nil {
		t.Fatalf("po rerun quoted_evidence parse: %v", err)
	}
	if len(afterQuotes) != 1 || afterQuotes[0] != quote {
		t.Errorf("po rerun quoted_evidence = %v, očakávam [%q] (UPDATE path nezachoval forenznú stopu)", afterQuotes, quote)
	}
	if !after.Reason.Valid || after.Reason.String != wantReason {
		t.Errorf("po rerun reason = %+v, očakávam %q", after.Reason, wantReason)
	}
}

// TestReportSinkHypothesisPersistAK2Rerun — AK-2: opakovaný Save
// tej istej investigácie nesmie vytvoriť duplicity; druhý beh prepíše hodnoty
// na mieste (identita riadkov ord=1/2 ostáva), kratší zoznam zmaže stale
// ord=3; report riadok ostáva 1:1 (Update, nie druhý Create).
func TestReportSinkHypothesisPersistAK2Rerun(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	sink := hpNewSink(s)

	first := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "H1 prvý beh", Status: agentloop.StatusUnresolved},
			{ID: "H2", Text: "H2 prvý beh", Status: agentloop.StatusUnresolved},
			{ID: "H3", Text: "H3 prvý beh", Status: agentloop.StatusUnresolved},
		},
	}
	if err := sink.Save(s.ctx, invID.String(), first); err != nil {
		t.Fatalf("Save 1: %v", err)
	}
	rows1, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list po Save 1: %v", err)
	}
	if len(rows1) != 3 {
		t.Fatalf("po Save 1 riadkov = %d, očakávam 3", len(rows1))
	}

	second := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "H1 druhý beh", Status: agentloop.StatusProven},
			{ID: "H2", Text: "H2 prvý beh", Status: agentloop.StatusUnresolved},
		},
	}
	if err := sink.Save(s.ctx, invID.String(), second); err != nil {
		t.Fatalf("Save 2: %v", err)
	}
	rows2, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list po Save 2: %v", err)
	}
	if len(rows2) != 2 {
		t.Fatalf("po Save 2 riadkov = %d, očakávam 2 (žiadne duplicity, stale ord 3 zmazaný)", len(rows2))
	}
	if rows2[0].Ord != 1 || rows2[1].Ord != 2 {
		t.Errorf("ordy = [%d, %d], očakávam [1, 2]", rows2[0].Ord, rows2[1].Ord)
	}
	if rows2[0].ID != rows1[0].ID || rows2[1].ID != rows1[1].ID {
		t.Errorf("identita riadkov sa zmenila: (%v, %v) != (%v, %v)",
			rows2[0].ID, rows2[1].ID, rows1[0].ID, rows1[1].ID)
	}
	if rows2[0].Text != "H1 druhý beh" || rows2[0].Status != agentloop.StatusProven {
		t.Errorf("ord 1 = (%q, %q), očakávam (H1 druhý beh, PROVEN) — druhý beh vyhráva",
			rows2[0].Text, rows2[0].Status)
	}
	if rows2[1].Text != "H2 prvý beh" {
		t.Errorf("ord 2 text = %q, očakávam H2 prvý beh", rows2[1].Text)
	}
	if got := hpCount(t, s.ctx, s.pool, "hypothesis", invID); got != 2 {
		t.Errorf("hypothesis count = %d, očakávam 2", got)
	}
	if got := hpCount(t, s.ctx, s.pool, "report", invID); got != 1 {
		t.Errorf("report count = %d, očakávam 1 (1:1 Update, nie druhý Create)", got)
	}
}

// TestReportSinkHypothesisPersistAK3ModelHypotheses — AK-3
// modelom navrhnuté hypotézy (PROVEN, ELIMINATED_ALL, neznámy a prázdny
// status) sa perzistujú so statusom normalizovaným na DB CHECK množinu
// (PROVEN | ELIMINATED | UNRESOLVED); grounded claim prejde citation gate
// (quoted_evidence snippet ≤ head view bázy), claim ostáva v claims[] a žiadna
// claim-hypothesis sa nepridá. Prázdny elimination_reason → reason NULL.
//
// review finding: root cause NIE JE PROVEN — H3 ("weird-status") a H4
// (prázdny status) sú mimo lifecycle slovníka, takže survivor recompute v gate
// ceste je fail-closed: root_cause.status padá na UNRESOLVED + verdict_reason
// nesie unknown_hypothesis_status. Perzistenčná normalizácia hypotéz (rows)
// ostáva nezmenená — mení sa len root_cause verdikt (predtým fail-open PROVEN).
func TestReportSinkHypothesisPersistAK3ModelHypotheses(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)
	evID := hpSeedEvidence(t, s.ctx, s.repos, invID,
		"database connection pool exhausted, max connections = 100")

	sink := hpNewSink(s)
	if err := sink.Save(s.ctx, invID.String(), agentloop.FinalReport{
		// review finding AK-4: PROVEN statement musí mať vlastnú bázu (root_cause.
		// evidence_ids) — claim dôkaz je zároveň basis (produkčný report shape).
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "connection pool exhausted", Confidence: 0.95, EvidenceIDs: []string{evID.String()}},
		Claims: []agentloop.Claim{{
			Text:           "database connection pool exhausted, max connections = 100",
			EvidenceIDs:    []string{evID.String()},
			QuotedEvidence: []string{"database connection pool exhausted"},
		}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Text: "konfiguračný drift vyčerpal connection pool", Status: agentloop.StatusProven, EvidenceIDs: []string{evID.String()}},
			{ID: "H2", Text: "starý klient drží spojenia", Status: agentloop.StatusEliminatedAll, EliminationReason: "eliminated by evidence"},
			{ID: "H3", Text: "neznámy status z modelu", Status: "weird-status"},
			{ID: "H4", Text: "prázdny status z modelu", Status: ""},
		},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rep, err := s.repos.Reports.GetByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("get report: %v", err)
	}
	// review finding: nekanonické statusy H3/H4 → fail-closed UNRESOLVED
	// (predtým fail-open PROVEN; rovnaké repro ako AK-3 e2e).
	if rep.RootCauseStatus != agentloop.StatusUnresolved {
		t.Errorf("root_cause_status = %q, očakávam UNRESOLVED (nekanonický hypothesis status = fail-closed)", rep.RootCauseStatus)
	}
	var parsed agentloop.FinalReport
	if err := json.Unmarshal(rep.JSON, &parsed); err != nil {
		t.Fatalf("report.json parse: %v", err)
	}
	if !strings.Contains(parsed.VerdictReason, agentloop.ReasonUnknownHypothesisStatus) {
		t.Errorf("verdict_reason = %q, očakávam marker %q", parsed.VerdictReason, agentloop.ReasonUnknownHypothesisStatus)
	}
	if len(parsed.Claims) != 1 {
		t.Errorf("report.json claims = %d, očakávam 1 (grounded claim PASS)", len(parsed.Claims))
	}
	if len(parsed.Hypotheses) != 4 {
		t.Errorf("report.json hypotheses = %d, očakávam 4 (žiadna claim-hypothesis navyše)", len(parsed.Hypotheses))
	}

	rows, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotheses: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("hypothesis riadkov = %d, očakávam 4", len(rows))
	}
	wantStatus := []string{"PROVEN", "ELIMINATED", "UNRESOLVED", "UNRESOLVED"}
	for i, want := range wantStatus {
		if rows[i].Ord != int32(i+1) {
			t.Errorf("riadok %d: ord = %d, očakávam %d", i, rows[i].Ord, i+1)
		}
		if rows[i].Status != want {
			t.Errorf("riadok %d: status = %q, očakávam %q (normalizácia)", i, rows[i].Status, want)
		}
	}
	if rows[0].Text != "konfiguračný drift vyčerpal connection pool" {
		t.Errorf("riadok 0 text = %q, očakávam verbatim text hypotézy", rows[0].Text)
	}
	if len(rows[0].EvidenceIDs) != 1 || rows[0].EvidenceIDs[0] != evID {
		t.Errorf("riadok 0 evidence_ids = %v, očakávam [%s]", rows[0].EvidenceIDs, evID)
	}
	if !rows[1].Reason.Valid || rows[1].Reason.String != "eliminated by evidence" {
		t.Errorf("riadok 1 reason = %+v, očakávam 'eliminated by evidence'", rows[1].Reason)
	}
	if rows[2].Reason.Valid || rows[3].Reason.Valid {
		t.Errorf("riadky 2/3 reason = %+v / %+v, očakávam NULL (prázdny elimination_reason)", rows[2].Reason, rows[3].Reason)
	}
}

// TestReportSinkHypothesisPersistAK4Atomic — AK-4: report riadok
// a E-06 hypotézy sú all-or-nothing v jednej tx. Dva reálne DB faulty:
// (a) fault injection trigger zhodí INSERT hypotéz AŽ PO úspešnom INSERTe
// reportu → celá tx sa musí vrátiť (žiadny report riadok, žiadne hypotézy);
// (b) chýbajúca investigácia → FK chyba report INSERTu → Save zlyhá a nič sa
// nezapíše. Po zlyhanom Save nesmie existovať ŽIADNY čiastočný stav.
func TestReportSinkHypothesisPersistAK4Atomic(t *testing.T) {
	s := hpNewStack(t)

	t.Run("chyba zápisu hypotéz vráti celú tx", func(t *testing.T) {
		invID := hpSeedInv(t, s.ctx, s.repos)

		// Fault injection: BEFORE INSERT trigger na E-06 — report INSERT prejde,
		// UpsertAll padne; bez tx by report riadok ostal visieť.
		if _, err := s.pool.Exec(s.ctx,
			`CREATE OR REPLACE FUNCTION gnothective_test_fault_hyp_insert() RETURNS trigger AS 'BEGIN RAISE EXCEPTION ''injected hypothesis write fault''; END' LANGUAGE plpgsql`); err != nil {
			t.Fatalf("fault injection fn: %v", err)
		}
		if _, err := s.pool.Exec(s.ctx,
			`CREATE TRIGGER gnothective_test_fault_hyp BEFORE INSERT ON hypothesis FOR EACH ROW EXECUTE FUNCTION gnothective_test_fault_hyp_insert()`); err != nil {
			t.Fatalf("fault injection trigger: %v", err)
		}
		t.Cleanup(func() {
			dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, derr := s.pool.Exec(dropCtx, `DROP TRIGGER IF EXISTS gnothective_test_fault_hyp ON hypothesis`); derr != nil {
				t.Errorf("drop fault trigger: %v", derr)
			}
		})

		sink := hpNewSink(s)
		err := sink.Save(s.ctx, invID.String(), agentloop.FinalReport{
			RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved},
			Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "H1", Status: agentloop.StatusUnresolved}},
		})
		if err == nil {
			t.Fatal("Save musí zlyhať (injektovaná chyba INSERT do hypothesis)")
		}
		if !strings.Contains(err.Error(), "injected hypothesis write fault") {
			t.Fatalf("Save err = %v, očakávam injektovanú chybu zápisu hypotéz", err)
		}
		if !strings.Contains(err.Error(), "report save (tx)") {
			t.Fatalf("Save err = %v, očakávam tx cestu saveReportAndHypotheses", err)
		}
		// Kód skratuje na chybe report INSERTu — chyba z hypothesis INSERTu
		// dokazuje, že report INSERT prešiel a rollback ho musí vrátiť.
		if strings.Contains(err.Error(), "report insert") {
			t.Fatalf("Save err = %v, fault musí trafiť až zápis hypotéz (nie report INSERT)", err)
		}
		if got := hpCount(t, s.ctx, s.pool, "report", invID); got != 0 {
			t.Errorf("report riadkov = %d po zlyhanom Save, očakávam 0 (rollback)", got)
		}
		if got := hpCount(t, s.ctx, s.pool, "hypothesis", invID); got != 0 {
			t.Errorf("hypothesis riadkov = %d po zlyhanom Save, očakávam 0 (rollback)", got)
		}
	})

	t.Run("chýbajúca investigácia → FK chyba, nič sa nezapíše", func(t *testing.T) {
		orphanID := store.NewID() // investigation riadok zámerne neexistuje
		sink := hpNewSink(s)
		err := sink.Save(s.ctx, orphanID.String(), agentloop.FinalReport{
			RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved},
			Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "H1", Status: agentloop.StatusUnresolved}},
		})
		if err == nil {
			t.Fatal("Save musí zlyhať (FK investigácia neexistuje)")
		}
		if !strings.Contains(err.Error(), "report_investigation_fkey") {
			t.Fatalf("Save err = %v, očakávam FK porušenie report_investigation_fkey", err)
		}
		if got := hpCount(t, s.ctx, s.pool, "report", orphanID); got != 0 {
			t.Errorf("report riadkov = %d, očakávam 0", got)
		}
		if got := hpCount(t, s.ctx, s.pool, "hypothesis", orphanID); got != 0 {
			t.Errorf("hypothesis riadkov = %d, očakávam 0", got)
		}
	})
}

// TestReportSinkHypothesisPersistFallbackContract — fallback kontrakt bez
// tx-kapacity (nil pool, S2): report sa zapíše ako doteraz a chyba zápisu
// hypotéz sa PROPAGUJE (Save vráti chybu) — report riadok ostáva perzistentný,
// hypotézy nie (dokumentovaná slabšia atomicita; jednorazový WARN).
func TestReportSinkHypothesisPersistFallbackContract(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)

	hypFake := &fakeHypothesisRepo{upsertErr: errors.New("fake hypothesis write failed")}
	log := &captureLogger{}
	sink := newReportSink(s.repos.Reports, s.repos.Evidence, hypFake, nil, log)
	sink.threshold = citation.DefaultThreshold

	err := sink.Save(s.ctx, invID.String(), agentloop.FinalReport{
		RootCause:  agentloop.RootCause{Status: agentloop.StatusUnresolved},
		Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "H1", Status: agentloop.StatusUnresolved}},
	})
	if err == nil {
		t.Fatal("Save musí propagovať chybu hypotéz (fallback bez tx)")
	}
	if !strings.Contains(err.Error(), "hypothesis upsert (bez tx)") {
		t.Fatalf("Save err = %v, očakávam fallback vetvu bez tx", err)
	}
	if _, gErr := s.repos.Reports.GetByInvestigation(s.ctx, invID); gErr != nil {
		t.Fatalf("report musí ostať perzistentný popri zlyhaní hypotéz (dokumentovaná slabšia atomicita): %v", gErr)
	}
	if hypFake.upsertCalls != 1 {
		t.Errorf("UpsertAll volaní = %d, očakávam 1 (hypotézy sa skúsili zapísať po report riadku)", hypFake.upsertCalls)
	}
	if got := hpCount(t, s.ctx, s.pool, "hypothesis", invID); got != 0 {
		t.Errorf("hypothesis riadkov = %d, očakávam 0 (fake repo nezapisuje)", got)
	}
	if got := countWarns(log, "hypothesis_persist_without_tx"); got != 1 {
		t.Errorf("WARN hypothesis_persist_without_tx = %d, očakávam 1 (jednorazový)", got)
	}
}

// TestOnClosedAbandonsActiveHypothesesRealDB — review finding #218 nález 7 integračný
// po uzavretí investigácie (report riadok existuje → MaterializeExcerpts
// found=true) close hook prepne IBA ACTIVE hypotézy na ABANDONED s reason
// textom; PROVEN/ELIMINATED/UNRESOLVED riadky, ich ord, ID aj text ostávajú
// nezmenené. Druhý beh hooku je idempotentný (žiadna ACTIVE → žiadny upsert)
// a report.json snapshot sa neprepisuje na ABANDONED (Frozen Spec v2 D7:
// zdroj pravdy je tabuľka hypothesis, nie doručený report).
func TestOnClosedAbandonsActiveHypothesesRealDB(t *testing.T) {
	s := hpNewStack(t)
	invID := hpSeedInv(t, s.ctx, s.repos)

	// Report musí existovať pred hookom (found=true vetva = investigácia
	// ostáva closed; !found by ju reklasifikoval na failed).
	if err := s.repos.Reports.Create(s.ctx, store.Report{
		ID:              store.NewID(),
		InvestigationID: invID,
		RootCauseStatus: agentloop.StatusUnresolved,
		Confidence:      pgtype.Float8{Float64: 0.4, Valid: true},
		Markdown:        "report bez hypotéz v JSON snapshot-e",
		JSON:            []byte(`{"root_cause":{"status":"UNRESOLVED","statement":"seed"}}`),
		CreatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed report: %v", err)
	}

	activeID, provenID, elimID, unresID := store.NewID(), store.NewID(), store.NewID(), store.NewID()
	rows := []store.Hypothesis{
		{ID: activeID, Text: "H1 survivor", Status: agentloop.StatusActive},
		{ID: provenID, Text: "H2 proven", Status: agentloop.StatusProven, Reason: store.Text("pôvodný dôvod")},
		{ID: elimID, Text: "H3 eliminated", Status: agentloop.HypothesisStatusEliminated},
		{ID: unresID, Text: "H4 unresolved", Status: agentloop.StatusUnresolved},
	}
	if err := s.repos.Hypotheses.UpsertAll(s.ctx, invID, rows); err != nil {
		t.Fatalf("seed hypotézy: %v", err)
	}

	hook := onClosedMaterialize(s.repos, invLogger{log: nilLoggerSlog()})
	hook(s.ctx, invID.String())

	list, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotézy: %v", err)
	}
	if len(list) != len(rows) {
		t.Fatalf("po hooku riadkov = %d, očakávam %d", len(list), len(rows))
	}
	if list[0].Status != agentloop.StatusAbandoned {
		t.Fatalf("ACTIVE riadok = %q, očakávam ABANDONED", list[0].Status)
	}
	if list[0].Reason.String != hypothesisReasonAbandonedOnClose || !list[0].Reason.Valid {
		t.Fatalf("ABANDONED reason = %q, očakávam abandonment text", list[0].Reason.String)
	}
	for i, want := range rows {
		if list[i].ID != want.ID || list[i].Ord != int32(i+1) || list[i].Text != want.Text {
			t.Fatalf("riadok %d sa prehodil: id=%v ord=%d text=%q", i, list[i].ID, list[i].Ord, list[i].Text)
		}
	}
	if list[1].Status != agentloop.StatusProven || list[1].Reason.String != "pôvodný dôvod" {
		t.Fatalf("PROVEN riadok sa nesmie meniť: %q/%q", list[1].Status, list[1].Reason.String)
	}
	if list[2].Status != agentloop.HypothesisStatusEliminated || list[3].Status != agentloop.StatusUnresolved {
		t.Fatalf("ELIMINATED/UNRESOLVED riadky sa nesmú meniť: %q/%q", list[2].Status, list[3].Status)
	}

	// Snapshot: report.json nesie pôvodný JSON (+ materializované excerpty),
	// žiadny ABANDONED zápis; druhý beh hooku JSON nemení.
	rep1, err := s.repos.Reports.GetByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("report po hooku: %v", err)
	}
	if strings.Contains(string(rep1.JSON), agentloop.StatusAbandoned) {
		t.Fatalf("report.json nesmie niesť ABANDONED (snapshot sa nemutuje): %s", rep1.JSON)
	}
	hook(s.ctx, invID.String())
	rep2, err := s.repos.Reports.GetByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("report po druhom hooku: %v", err)
	}
	if string(rep2.JSON) != string(rep1.JSON) {
		t.Fatalf("druhý beh hooku zmenil report.json: pred=%s po=%s", rep1.JSON, rep2.JSON)
	}
	list2, err := s.repos.Hypotheses.ListByInvestigation(s.ctx, invID)
	if err != nil {
		t.Fatalf("list hypotézy po druhom hooku: %v", err)
	}
	if list2[0].Status != agentloop.StatusAbandoned {
		t.Fatalf("idempotentný re-run zmenil ABANDONED na %q", list2[0].Status)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: PROVEN fixture — root_cause.evidence_ids doplnené ako statement basis pre AK-4 decider; assertion nezmenené)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding: TestReportSinkHypothesisPersistAK3ModelHypotheses — očakávanie root_cause_status zmenené PROVEN → UNRESOLVED + verdict_reason marker unknown_hypothesis_status; H3/H4 nesú nekanonický status, fail-closed survivor recompute v gate ceste; perzistenčná normalizácia hypothesis rows nezmenená)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
