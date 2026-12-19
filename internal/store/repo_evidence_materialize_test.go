// Store testy requirement evidence materializácie (F-401, DS-02, DS-08).
// Harness main_test.go: requirePool skip bez Dockera; withTx izoluje v
// transakcii (rollback na konci), takže sesterské testy sa nenavzájom nevidia.
//
// AK: "report prežije expiráciu evidence" — materializuj excerpt →
// zmaž evidence staršiu ako 90 dní → report.json si stále drží excerpt.
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// newReport — pomocný report (1:1 k investigácii, E-07). JSON je počiatočný
// obsah report."json" (test overí, že materializácia je MERGE, nie OVERWRITE).
func newReport(ctx context.Context, t *testing.T, repos store.Repos, invID pgtype.UUID, initialJSON string) store.Report {
	t.Helper()
	rep := store.Report{
		ID: store.NewID(), InvestigationID: invID,
		RootCauseStatus: "PROVEN", Confidence: store.F8(0.9),
		Markdown:        "## Verdikt",
		JSON:            []byte(initialJSON),
		VerifierVerdict: store.Text("approved"),
		QuorumDegraded:  false,
		CreatedAt:       testTime(0),
	}
	if err := repos.Reports.Create(ctx, rep); err != nil {
		t.Fatalf("create report: %v", err)
	}
	return rep
}

// decodeReportDoc — report."json" → map (jsonb vracia kanonický JSON).
func decodeReportDoc(t *testing.T, rep store.Report) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(rep.JSON, &doc); err != nil {
		t.Fatalf("report.json nie je platný JSON objekt (%s): %v", rep.JSON, err)
	}
	return doc
}

// excerptsOf — vyber pole evidence_excerpts z dekódovaného report.docu.
func excerptsOf(t *testing.T, doc map[string]any) []map[string]any {
	t.Helper()
	raw, ok := doc["evidence_excerpts"]
	if !ok {
		t.Fatalf("report.json neobsahuje kľúč evidence_excerpts: %v", doc)
	}
	arr, ok := raw.([]any)
	if !ok {
		t.Fatalf("evidence_excerpts nie je pole: %T", raw)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("evidence_excerpts položka nie je objekt: %T", e)
		}
		out = append(out, m)
	}
	return out
}

// sameJSON — hlboké porovnanie dvoch JSON dokumentov (normalizované, bez ohľadu
// na poradie kľúčov / medzery po jsonb kanonizácii).
func sameJSON(a, b []byte) bool {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// === (i) materializácia: report.json dostane evidence_excerpts (hash+excerpt) ===

func TestEvidenceMaterializePopulatesReport(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		// Počiatočný report.json s nezmyselným kľúčom — musí ostať zachovaný
		// (dôkaz: JSONB merge prepíše IBA evidence_excerpts).
		rep := newReport(ctx, t, repos, inv.ID, `{"budget_used":{"tool_calls":3,"tokens":100}}`)

		ev := store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
			Query: `{app="orders"}`, Ts: testTime(0),
			RawResult: []byte(`{"lines":[1,2,3]}`), ResultHash: "sha256:abc123",
		}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}

		found, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("materialize: %w", err)
		}
		if !found {
			return fmt.Errorf("reportFound = false, pritom report existuje")
		}

		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get report: %w", err)
		}
		doc := decodeReportDoc(t, got)

		// ostatný kľúč zachovaný (merge, nie overwrite celého dokumentu).
		bu, ok := doc["budget_used"].(map[string]any)
		if !ok {
			return fmt.Errorf("budget_used kľúč zmizol (overwrite?): %v", doc["budget_used"])
		}
		if got := bu["tool_calls"]; got != float64(3) {
			return fmt.Errorf("budget_used.tool_calls = %v, want 3", got)
		}

		exs := excerptsOf(t, doc)
		if len(exs) != 1 {
			return fmt.Errorf("excerpty = %d, want 1", len(exs))
		}
		e := exs[0]
		if e["result_hash"] != "sha256:abc123" {
			return fmt.Errorf("excerpt.result_hash = %v, want sha256:abc123", e["result_hash"])
		}
		if e["tool"] != "loki_query" {
			return fmt.Errorf("excerpt.tool = %v", e["tool"])
		}
		if e["query"] != `{app="orders"}` {
			return fmt.Errorf("excerpt.query = %v", e["query"])
		}
		if e["evidence_id"] != ev.ID.String() {
			return fmt.Errorf("excerpt.evidence_id = %v, want %v", e["evidence_id"], ev.ID)
		}
		if trunc, _ := e["excerpt_truncated"].(bool); trunc {
			return fmt.Errorf("excerpt_truncated = true pri malom raw (cap nedosiahnutý)")
		}
		// excerpt je verbatim kópia raw_result.
		exObj, ok := e["excerpt"].(map[string]any)
		if !ok {
			return fmt.Errorf("excerpt nie je objekt: %T", e["excerpt"])
		}
		if !reflect.DeepEqual(exObj, map[string]any{"lines": []any{float64(1), float64(2), float64(3)}}) {
			return fmt.Errorf("excerpt obsah = %v, want {lines:[1,2,3]}", exObj)
		}
		return nil
	})
}

// === (ii) idempotentný re-run: druhý beh rovnaký výsledok ===

func TestEvidenceMaterializeIdempotent(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := newReport(ctx, t, repos, inv.ID, `{}`)

		if err := repos.Evidence.Create(ctx, store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "zabbix_query",
			Query: "host=gw-1", Ts: testTime(0),
			RawResult: []byte(`{"state":"PROBLEM"}`), ResultHash: "sha256:z1",
		}); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}

		if _, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID); err != nil {
			return fmt.Errorf("materialize #1: %w", err)
		}
		first, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get po #1: %w", err)
		}

		if _, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID); err != nil {
			return fmt.Errorf("materialize #2: %w", err)
		}
		second, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get po #2: %w", err)
		}

		if !sameJSON(first.JSON, second.JSON) {
			return fmt.Errorf("re-run nie je idempotentný:\n  #1 %s\n  #2 %s", first.JSON, second.JSON)
		}
		// a stále práve 1 excerpt (nie zduplikovaný append).
		if n := len(excerptsOf(t, decodeReportDoc(t, second))); n != 1 {
			return fmt.Errorf("excerpty po re-run = %d, want 1 (merge nesmie duplikovať)", n)
		}
		return nil
	})
}

// === (iii) bez reportu: reportFound=false, žiadna chyba (idempotentný skip) ===

func TestEvidenceMaterializeNoReport(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		// evidence ANO, report ŽIADNY (1:1 väzba E-07 nenaplnená — requirement poradie).
		if err := repos.Evidence.Create(ctx, store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
			Query: "q", Ts: testTime(0),
			RawResult: []byte(`{"ok":true}`), ResultHash: "sha256:norep",
		}); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}

		found, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("materialize bez reportu musí byť skip bez chyby: %w", err)
		}
		if found {
			return fmt.Errorf("reportFound = true, pritom report neexistuje")
		}
		return nil
	})
}

// === (iv) AK: report prežije expiráciu evidence (self-contained) ===.
func TestEvidenceMaterializeSurvivesRetention(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := newReport(ctx, t, repos, inv.ID, `{"root_cause_status":"PROVEN"}`)

		// evidence STARÁ 100 dní (retencia 90 dní ju zásobuje).
		oldTs := testTime(-100 * 24 * time.Hour)
		ev := store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
			Query: `{app="orders"}`, Ts: oldTs,
			RawResult: []byte(`{"lines":["evidence-obsah"]}`), ResultHash: "sha256:old",
		}
		if err := repos.Evidence.Create(ctx, ev); err != nil {
			return fmt.Errorf("create evidence: %w", err)
		}

		// 1) materializuj excerpt PRI otváraní reportu (pred retenciou).
		if _, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID); err != nil {
			return fmt.Errorf("materialize: %w", err)
		}

		// 2) retention job (CronJob gnot-retention): zmaž evidence staršie 90 dní.
		cutoff := testTime(-90 * 24 * time.Hour)
		deleted, err := repos.Evidence.DeleteOlderThan(ctx, cutoff, 1000)
		if err != nil {
			return fmt.Errorf("DeleteOlderThan: %w", err)
		}
		if deleted < 1 {
			return fmt.Errorf("DeleteOlderThan neodstránil starú evidence (deleted=%d)", deleted)
		}
		// evidence riadok je preč (overené na tejto investigácii → čisté).
		left, err := repos.Evidence.ListByInvestigation(ctx, inv.ID)
		if err != nil {
			return fmt.Errorf("list evidence po retencii: %w", err)
		}
		if len(left) != 0 {
			return fmt.Errorf("evidence riadky prežili retenciu: %d", len(left))
		}

		// 3) report.json SI STÁLE DRŽÍ excerpt → self-contained (AK).
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get report po retencii: %w", err)
		}
		exs := excerptsOf(t, decodeReportDoc(t, got))
		if len(exs) != 1 {
			return fmt.Errorf("report po retencii nemá excerpt (self-contained AK): %d", len(exs))
		}
		e := exs[0]
		if e["result_hash"] != "sha256:old" {
			return fmt.Errorf("excerpt.result_hash = %v, want sha256:old", e["result_hash"])
		}
		if e["tool"] != "loki_query" {
			return fmt.Errorf("excerpt.tool = %v, want loki_query", e["tool"])
		}
		exObj, ok := e["excerpt"].(map[string]any)
		if !ok {
			return fmt.Errorf("excerpt nie je objekt: %T", e["excerpt"])
		}
		if !reflect.DeepEqual(exObj, map[string]any{"lines": []any{"evidence-obsah"}}) {
			return fmt.Errorf("excerpt obsah sa nerovná originálu: %v", exObj)
		}
		return nil
	})
}

// === (v) 32 KB excerpt cap: raw ≤ 256 KB (CHECK), excerpt orezaný + príznak ===.
func TestEvidenceMaterializeExcerptCap(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)
		rep := newReport(ctx, t, repos, inv.ID, `{}`)

		// raw_result > 32 KB excerpt cap, ale ≤ 256 KB CHECK strop (DB CHECK
		// octet_length(raw_result::text) <= 262144 z migrácie 000006).
		big := make([]byte, 40*1024, 40*1024+2) // ~40 KB > 32 KB cap (+2 rezerva na `"}` append)
		for i := range big {
			big[i] = 'x'
		}
		raw := append([]byte(`{"blob":"`), append(big, []byte(`"}`)...)...)
		if len(raw) <= 32*1024 || len(raw) > 262144 {
			return fmt.Errorf("testové dáta mimo okno (32 KB, 256 KB]: len=%d", len(raw))
		}

		if err := repos.Evidence.Create(ctx, store.Evidence{
			ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
			Query: `{app="big"}`, Ts: testTime(0),
			RawResult: raw, ResultHash: "sha256:big40k",
		}); err != nil {
			return fmt.Errorf("create veľká evidence: %w", err)
		}

		if _, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID); err != nil {
			return fmt.Errorf("materialize: %w", err)
		}
		got, err := repos.Reports.Get(ctx, rep.ID)
		if err != nil {
			return fmt.Errorf("get report: %w", err)
		}
		exs := excerptsOf(t, decodeReportDoc(t, got))
		if len(exs) != 1 {
			return fmt.Errorf("excerpty = %d, want 1", len(exs))
		}
		e := exs[0]
		// príznak truncácie nastavený (raw prekročilo 32 KB cap).
		if trunc, _ := e["excerpt_truncated"].(bool); !trunc {
			return fmt.Errorf("excerpt_truncated = false pri 40 KB raw (cap 32 KB)")
		}
		// excerpt je platná JSON obálka s kľúčom _truncated_head (head zachovaný).
		exObj, ok := e["excerpt"].(map[string]any)
		if !ok {
			return fmt.Errorf("truncovaný excerpt nie je platný JSON objekt: %T (%v)", e["excerpt"], e["excerpt"])
		}
		head, ok := exObj["_truncated_head"].(string)
		if !ok {
			return fmt.Errorf("excerpt._truncated_head chýba / nie je reťazec: %v", exObj)
		}
		if len(head) == 0 {
			return fmt.Errorf("excerpt._truncated_head je prázdny (head neuložený)")
		}
		// excerpt je OREZANÝ oproti plnému raw_result.
		if len(head) >= len(raw) {
			return fmt.Errorf("excerpt nie je orezaný: head=%d raw=%d", len(head), len(raw))
		}
		// result_hash ostáva verbatim odtlačok CELÉHO raw (fingerprint celku).
		if e["result_hash"] != "sha256:big40k" {
			return fmt.Errorf("result_hash = %v, want sha256:big40k", e["result_hash"])
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
