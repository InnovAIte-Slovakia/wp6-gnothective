package main

// requirement (I2; v1.1 semantic amendment I9): data_limited —
// deterministická detekcia: pokusy o unavailable tool (fact (b)) ∪ citáty
// mien v renderovanom texte ∩ unavailable set behu (fact (c) je od v1.1
// plnohodnotný zdroj flagu — flag := len(sources) > 0; citát mimo setu sa
// ignoruje). Pokrytie: runner akumulátor (record/getter/súbeh), set⇄note
// parita, reportSinkAdapter applyDataLimited (flag z pokusov aj citátov
// v (a), citát mimo (a) bez efektu, dedup precedence, zero-diff),
// word-boundary hrany a runner→sink integrácia. Bez DB a LLM (in-memory
// fakey z investigate_adapters_test.go / investigate_mcp_test.go).

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/reportgen"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// dataLimitedRunner — runner bez reálneho MCP servera (unavailable vetva Run
// nevyžaduje bridge call; nil bridge len drží pole non-nil v štruktúre).
func dataLimitedRunner(invID string) *mcpToolsRunner {
	return &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: invID}
}

// TestUnavailableAttemptSet_RecordsAtUnavailableBranch: Run na registrovanom
// nástroji bez handlera → honest error + záznam (fact (b) — LEN táto vetva);
// handled nástroj s nil klientom (loki_query) → nil-seam error, ŽIADNY záznam.
func TestUnavailableAttemptSet_RecordsAtUnavailableBranch(t *testing.T) {
	r := dataLimitedRunner("inv-dl-rec")
	if got := r.unavailableAttemptSet(); len(got) != 0 {
		t.Fatalf("čerstvý runner: set = %v, čakám prázdny", got)
	}
	_, err := r.Run(context.Background(), "k8s_read", nil)
	if err == nil || !strings.HasPrefix(err.Error(), "k8s_read not available in this deployment") {
		t.Fatalf("k8s_read: err = %v, čakám honest unavailable error (meno nástroja prvé)", err)
	}
	if _, err = r.Run(context.Background(), "db_select", nil); err == nil {
		t.Fatal("db_select: čakám honest unavailable error")
	}
	if _, err = r.Run(context.Background(), "loki_query", nil); err == nil {
		t.Fatal("loki_query bez klienta: čakám nil-seam error (handled vetva)")
	}
	got := r.unavailableAttemptSet()
	if len(got) != 2 || got[0] != "db_select" || got[1] != "k8s_read" {
		t.Fatalf("set = %v, čakám [db_select k8s_read] (zoradené, bez loki_query)", got)
	}
}

// TestUnavailableAttemptSet_ConcurrentRecordsRaceSafe: súbežné Run volania +
// priame záznamy + súbežné čítanie → set úplný; data race odhalí balíkový
// beh s -race (checkpoint).
func TestUnavailableAttemptSet_ConcurrentRecordsRaceSafe(t *testing.T) {
	r := dataLimitedRunner("inv-dl-race")
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		switch i % 3 {
		case 0:
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = r.Run(context.Background(), "k8s_read", nil) }()
		case 1:
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = r.Run(context.Background(), "db_select", nil) }()
		default:
			wg.Add(1)
			go func() { defer wg.Done(); r.recordUnavailableAttempt("zabbix_api") }()
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = r.unavailableAttemptSet()
		}
	}()
	wg.Wait()
	got := r.unavailableAttemptSet()
	if len(got) != 3 || got[0] != "db_select" || got[1] != "k8s_read" || got[2] != "zabbix_api" {
		t.Fatalf("concurrent set = %v, čakám 3 zoradené mená", got)
	}
}

// TestUnavailableToolSetForRun_MatchesNote: set = presne menná množina pinned
// očakávania note (unavailableExpected v investigate_unavailable_test.go,
// NEMENENÝ) a note ju obsahuje verbatim (join ", ") — set⇄note bez driftu;
// naviac env-gated shrink parita + nil registry no-op.
func TestUnavailableToolSetForRun_MatchesNote(t *testing.T) {
	reg := tools.NewCatalog()
	set := unavailableToolSetForRun(reg, nil)
	if strings.Join(set, ", ") != strings.Join(unavailableExpected, ", ") {
		t.Fatalf("set = %v, čakám pinned unavailableExpected %v", set, unavailableExpected)
	}
	if note := unavailableToolsNote(reg, nil); !strings.Contains(note, strings.Join(set, ", ")) {
		t.Fatalf("note neobsahuje set verbatim:\n%s", note)
	}
	for _, name := range unavailableToolSetForRun(reg, map[string]bool{"harbor_api": true}) {
		if name == "harbor_api" {
			t.Fatal("harbor_api nakonfigurovaný → nesmie byť v set (parita s note)")
		}
	}
	if got := unavailableToolSetForRun(nil, nil); got != nil {
		t.Fatalf("nil registry → nil set, dostal %v", got)
	}
}

// TestContainsToolNameWordBoundary — hrany slov (RE2 \b): okolie medzery,
// čiarky, zátvorky, backticku = zhoda; "ak8s_read"/"k8s_readx" = NEzhoda.
// Pinuje reportgen.ContainsToolNameWordBoundary (review finding #231: predikát sa
// presunul s heuristickým legom do core — jedna pravda, žiadna kópia).
func TestContainsToolNameWordBoundary(t *testing.T) {
	for _, s := range []string{"cite k8s_read here", "`k8s_read`", "source k8s_read, then", "(k8s_read)"} {
		if !reportgen.ContainsToolNameWordBoundary(s, "k8s_read") {
			t.Fatalf("%q: čakám zhodu na hranici slov", s)
		}
	}
	for _, s := range []string{"ak8s_read", "k8s_readx", "xk8s_readx", "", "no mentions"} {
		if reportgen.ContainsToolNameWordBoundary(s, "k8s_read") {
			t.Fatalf("%q: čakám nezhodu (hranice slov)", s)
		}
	}
}

// dataLimitedSink — sink s fake report repo + per-run meranie: attempts=nil
// simuluje staré wiringy bez accessora (zero-diff); unavailable = menná
// množina pre heuristický sken.
func dataLimitedSink(attempts []string, unavailable []string) (*fakeReportRepo, *reportSinkAdapter) {
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	if attempts != nil {
		a := attempts
		sink.unavailableAttempts = func() []string { return a }
	}
	sink.unavailableTools = unavailable
	return repo, sink
}

// saveDataLimitedReport — Save cez sink + vráť perzistovaný report.json.
func saveDataLimitedReport(t *testing.T, repo *fakeReportRepo, sink *reportSinkAdapter, rep agentloop.FinalReport) []byte {
	t.Helper()
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Save nezapísal report (lastCreate nil)")
	}
	return repo.lastCreate.JSON
}

// dataLimitedReport — minimálny report bez citácií toolov v texte.
func dataLimitedReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Confidence: 0.3, Statement: "cpu saturation on node x"},
	}
}

// TestReportSinkDataLimited_AttemptFlag: ≥1 pokus → data_limited=true +
// sources s provenance "attempt"; report.json validuje voči schéme.
func TestReportSinkDataLimited_AttemptFlag(t *testing.T) {
	repo, sink := dataLimitedSink([]string{"k8s_read"}, []string{"k8s_read", "db_select"})
	js := saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.DataLimited {
		t.Fatalf("DataLimited = false, čakám true (1 pokus); json: %s", js)
	}
	if len(got.DataLimitedSources) != 1 || got.DataLimitedSources[0].Name != "k8s_read" || got.DataLimitedSources[0].Provenance != agentloop.ProvenanceAttempt {
		t.Fatalf("sources = %+v, čakám [k8s_read/attempt]", got.DataLimitedSources)
	}
	if err := reportgen.ValidateReport(js); err != nil {
		t.Fatalf("report s data_limited musí validovať: %v", err)
	}
}

// TestReportSinkDataLimited_NoInvolvementZeroDiff: bez pokusov (nil accessor =
// staré wiringy) a bez citácií → OBA kľúče absentné (omitempty zero-diff).
func TestReportSinkDataLimited_NoInvolvementZeroDiff(t *testing.T) {
	repo, sink := dataLimitedSink(nil, []string{"k8s_read", "db_select"})
	js := saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	if strings.Contains(string(js), `"data_limited_sources"`) {
		t.Fatalf("žiadna involvement → kľúč data_limited_sources nesmie byť: %s", js)
	}
	if strings.Contains(string(js), `"data_limited":`) {
		t.Fatalf("žiadna involvement → kľúč data_limited nesmie byť: %s", js)
	}
}

// TestReportSinkDataLimited_CiteInSetHeuristicFlags: v1.1 PRIMÁRNY prípad
// (nahrádza v1.0 "cite-only ⇒ false"): citácia mena V (a) bez pokusu → flag
// TRUE, sources = [{name, heuristic}], JSON emituje OBA kľúče. Dôvod
// amendácie: 0/54 pokusov v živej prevádzke (I8) — citát v rámci
// (a) je dokázateľná trieda dátového hladovania.
func TestReportSinkDataLimited_CiteInSetHeuristicFlags(t *testing.T) {
	repo, sink := dataLimitedSink(nil, []string{"k8s_read", "db_select"})
	rep := dataLimitedReport()
	rep.RootCause.Statement = "root cause unclear; k8s_read nebol dostupný, dáta chýbajú"
	js := saveDataLimitedReport(t, repo, sink, rep)
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.DataLimited {
		t.Fatalf("DataLimited = false, čakám true (citát v (a) flag zapína — v1.1); json: %s", js)
	}
	if len(got.DataLimitedSources) != 1 || got.DataLimitedSources[0].Name != "k8s_read" || got.DataLimitedSources[0].Provenance != agentloop.ProvenanceHeuristic {
		t.Fatalf("sources = %+v, čakám [k8s_read/heuristic]", got.DataLimitedSources)
	}
	if !strings.Contains(string(js), `"data_limited":true`) {
		t.Fatalf("cite-in-(a) → kľúč data_limited=true musí byť: %s", js)
	}
	if err := reportgen.ValidateReport(js); err != nil {
		t.Fatalf("report s data_limited musí validovať: %v", err)
	}
}

// TestReportSinkDataLimited_CiteOutsideSetIgnored: citácie mien MIMO (a)
// ("kubectl" nie je registrovaný nástroj; "prom_query" má handler = handled,
// teda v (a) nie je) → flag false, oba kľúče absentné — validácia, že prienik
// s unavailable setom je reálny (nie text-only detekcia).
func TestReportSinkDataLimited_CiteOutsideSetIgnored(t *testing.T) {
	repo, sink := dataLimitedSink(nil, []string{"k8s_read", "db_select"})
	rep := dataLimitedReport()
	rep.RootCause.Statement = "kubectl context missing; prom_query forwarder ok"
	js := saveDataLimitedReport(t, repo, sink, rep)
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.DataLimited || len(got.DataLimitedSources) != 0 {
		t.Fatalf("citácie mimo (a): got %v / %+v, čakám false + žiadne sources", got.DataLimited, got.DataLimitedSources)
	}
	if strings.Contains(string(js), `"data_limited_sources"`) {
		t.Fatalf("citácia mimo (a) → kľúč data_limited_sources nesmie byť: %s", js)
	}
	if strings.Contains(string(js), `"data_limited":`) {
		t.Fatalf("citácia mimo (a) → kľúč data_limited nesmie byť: %s", js)
	}
}

// TestReportSinkDataLimited_AttemptWinsDedup: pokus + citácia toho istého mena
// → JEDEN záznam, provenance "attempt" vyhráva; druhá citácia (db_select,
// v (a)) ide ako "heuristic" (v1.1: obe vetvy sú zdroje flagu — dedup
// precedence sa nemení).
func TestReportSinkDataLimited_AttemptWinsDedup(t *testing.T) {
	repo, sink := dataLimitedSink([]string{"k8s_read"}, []string{"k8s_read", "db_select"})
	rep := dataLimitedReport()
	rep.RootCause.Statement = "k8s_read attempt recorded; db_select cited too"
	js := saveDataLimitedReport(t, repo, sink, rep)
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.DataLimited {
		t.Fatalf("DataLimited = false, čakám true; json: %s", js)
	}
	if len(got.DataLimitedSources) != 2 {
		t.Fatalf("sources = %+v, čakám 2 (dedup podľa mena)", got.DataLimitedSources)
	}
	if got.DataLimitedSources[0].Name != "k8s_read" || got.DataLimitedSources[0].Provenance != agentloop.ProvenanceAttempt {
		t.Fatalf("sources[0] = %+v, čakám k8s_read/attempt (attempt vyhráva)", got.DataLimitedSources[0])
	}
	if got.DataLimitedSources[1].Name != "db_select" || got.DataLimitedSources[1].Provenance != agentloop.ProvenanceHeuristic {
		t.Fatalf("sources[1] = %+v, čakám db_select/heuristic", got.DataLimitedSources[1])
	}
}

// TestReportSinkDataLimited_RunnerIntegration (AK-4, D6): reálny
// runner zapíše pokus cez Run → accessor → sink Save → flag true + sources
// z pokusu; error nesie explicitné nasadenové vymedzenie s menom nástroja
// PRVÝM (agent odlíši "nástroj tu neexistuje" od "nemal som dáta").
func TestReportSinkDataLimited_RunnerIntegration(t *testing.T) {
	r := dataLimitedRunner("inv-dl-integ")
	_, err := r.Run(context.Background(), "k8s_read", nil)
	if err == nil {
		t.Fatal("k8s_read: čakám unavailable error")
	}
	const wantErr = "k8s_read not available in this deployment (demo env: read-only Loki/Prom/LiteLLM/Orbit/Zabbix)"
	if err.Error() != wantErr {
		t.Fatalf("err = %q, čakám %q", err.Error(), wantErr)
	}
	repo, sink := dataLimitedSink(r.unavailableAttemptSet(), []string{"db_select", "k8s_read"})
	js := saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.DataLimited || len(got.DataLimitedSources) != 1 || got.DataLimitedSources[0].Name != "k8s_read" || got.DataLimitedSources[0].Provenance != agentloop.ProvenanceAttempt {
		t.Fatalf("integrácia: got %+v / %+v, čakám true + [k8s_read/attempt]", got.DataLimited, got.DataLimitedSources)
	}
}

// --- I3: perzistovaný riadok = report.json (write-through parita) ----------

// TestReportSinkDataLimited_RowWriteThroughParity: pokus → Create riadok
// nesie DataLimited=true a DataLimitedSources BYTE-IDENTICKÉ s poľom
// v report.json (oba sa marshallujú z tej istej hodnoty FinalReport po
// applyDataLimited — dokument a stĺpce sa nemôžu rozísť).
func TestReportSinkDataLimited_RowWriteThroughParity(t *testing.T) {
	repo, sink := dataLimitedSink([]string{"k8s_read"}, []string{"k8s_read", "db_select"})
	js := saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	row := repo.lastCreate
	if row == nil {
		t.Fatal("Save nezapísal report (lastCreate nil)")
	}
	var doc agentloop.FinalReport
	if err := json.Unmarshal(js, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if !row.DataLimited || !doc.DataLimited {
		t.Fatalf("flag: row=%v doc=%v, čakám true/true", row.DataLimited, doc.DataLimited)
	}
	docSources, err := json.Marshal(doc.DataLimitedSources)
	if err != nil {
		t.Fatalf("marshal doc sources: %v", err)
	}
	if string(row.DataLimitedSources) != string(docSources) {
		t.Fatalf("row sources %s != document sources %s (write-through parita)", row.DataLimitedSources, docSources)
	}
}

// TestReportSinkDataLimited_RowZeroInvolvement: žiadna involvement → riadok
// DataLimited=false + sources '[]' (tvar NOT NULL DEFAULT '[]'::jsonb;
// dokument kľúč nemá — omitempty zero-diff zostáva).
func TestReportSinkDataLimited_RowZeroInvolvement(t *testing.T) {
	repo, sink := dataLimitedSink(nil, []string{"k8s_read", "db_select"})
	_ = saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	row := repo.lastCreate
	if row == nil {
		t.Fatal("Save nezapísal report (lastCreate nil)")
	}
	if row.DataLimited {
		t.Fatal("row.DataLimited = true, čakám false")
	}
	if string(row.DataLimitedSources) != "[]" {
		t.Fatalf("row sources = %s, čakám []", row.DataLimitedSources)
	}
}

// TestReportSinkDataLimited_RowUpdatePath: existujúci report → Update vetva
// nesie tiež data_limited polia (nielen Create cesta).
func TestReportSinkDataLimited_RowUpdatePath(t *testing.T) {
	repo := &fakeReportRepo{existing: &store.Report{
		ID: store.NewID(), InvestigationID: store.NewID(),
		RootCauseStatus: agentloop.StatusUnresolved, Markdown: "x",
	}}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	sink.unavailableAttempts = func() []string { return []string{"db_select"} }
	if err := sink.Save(context.Background(), store.NewID().String(), dataLimitedReport()); err != nil {
		t.Fatalf("Save (update): %v", err)
	}
	row := repo.lastUpdate
	if row == nil {
		t.Fatal("Save nezapísal report (lastUpdate nil)")
	}
	if !row.DataLimited {
		t.Fatal("row.DataLimited = false, čakám true (update vetva)")
	}
	if string(row.DataLimitedSources) != `[{"name":"db_select","provenance":"attempt"}]` {
		t.Fatalf("row sources = %s, čakám [db_select/attempt]", row.DataLimitedSources)
	}
}

// --- review finding (#218 nález 1/AK-1): nové legy data_limited ----------------------

// Datené tvary evidence riadkov pre nové legy: tool_error obálka (E14),
// necitovateľné prázdno ({}), bežný text. Seed riadky v testoch zámerne nesú
// prázdnu obálku — ak by sa započítali, empty-rate by sa umelo dvihol.
const (
	dlToolErrorRaw = `{"type":"tool_error","tool":"db_select","query":"q","class":"error","ts":"2026-10-27T00:00:00Z","error":"boom"}`
	dlEmptyRaw     = `{}`
	dlOKRaw        = `plain evidence text`
)

// dlRows — evidence snapshot so zadaným počtom tried (+ seed riadky).
func dlRows(errs, empties, oks, seeds int) []store.Evidence {
	rows := make([]store.Evidence, 0, errs+empties+oks+seeds)
	for i := 0; i < seeds; i++ {
		rows = append(rows, store.Evidence{Tool: clusterContextSeedTool, RawResult: []byte(dlEmptyRaw)})
	}
	add := func(n int, tool, raw string) {
		for i := 0; i < n; i++ {
			rows = append(rows, store.Evidence{Tool: tool, RawResult: []byte(raw)})
		}
	}
	add(errs, "db_select", dlToolErrorRaw)
	add(empties, "loki_query", dlEmptyRaw)
	add(oks, "prom_query", dlOKRaw)
	return rows
}

// dataLimitedSinkWithRows — sink s evidence snapshot (nové legy čítajú riadky).
func dataLimitedSinkWithRows(rows []store.Evidence, unavailable []string) (*fakeReportRepo, *reportSinkAdapter) {
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{rows: rows}, nil, nil, nilLogger())
	sink.unavailableTools = unavailable
	return repo, sink
}

// decodeDataLimited — perzistovaný report.json → dekódovaný FinalReport.
func decodeDataLimited(t *testing.T, js []byte) agentloop.FinalReport {
	t.Helper()
	var got agentloop.FinalReport
	if err := json.Unmarshal(js, &got); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	return got
}

// TestReportSinkDataLimited_ToolErrorsLeg — review finding AK-1(a): ≥7 E14 tool-error
// riadkov zapína flag so zdrojom tool_errors/count; 6 (pod prahom) necháva
// oba kľúče absentné (žiadny iný leg).
func TestReportSinkDataLimited_ToolErrorsLeg(t *testing.T) {
	repo, sink := dataLimitedSinkWithRows(dlRows(7, 0, 3, 0), nil)
	got := decodeDataLimited(t, saveDataLimitedReport(t, repo, sink, dataLimitedReport()))
	if !got.DataLimited {
		t.Fatalf("7 tool errorov → DataLimited=false, čakám true; json: %s", repo.lastCreate.JSON)
	}
	if len(got.DataLimitedSources) != 1 {
		t.Fatalf("sources = %+v, čakám jediný tool_errors záznam", got.DataLimitedSources)
	}
	src := got.DataLimitedSources[0]
	if src.Name != agentloop.ProvenanceToolErrors || src.Provenance != agentloop.ProvenanceToolErrors || src.Count != reportgen.MinToolErrors {
		t.Fatalf("source = %+v, čakám tool_errors/tool_errors count=%d", src, reportgen.MinToolErrors)
	}
	if err := reportgen.ValidateReport(repo.lastCreate.JSON); err != nil {
		t.Fatalf("report s tool_errors zdrojom musí validovať: %v", err)
	}

	repo6, sink6 := dataLimitedSinkWithRows(dlRows(reportgen.MinToolErrors-1, 0, 3, 0), nil)
	js6 := saveDataLimitedReport(t, repo6, sink6, dataLimitedReport())
	got6 := decodeDataLimited(t, js6)
	if got6.DataLimited || len(got6.DataLimitedSources) != 0 {
		t.Fatalf("6 tool errorov (pod prahom): got %v / %+v, čakám false + žiadne sources", got6.DataLimited, got6.DataLimitedSources)
	}
	if strings.Contains(string(js6), `"data_limited"`) {
		t.Fatalf("pod prahom → kľúč data_limited nesmie byť: %s", js6)
	}
}

// TestReportSinkDataLimited_EmptyRateLeg — review finding AK-1(b): podiel prázdnych
// reálnych tool výsledkov nad 40 % zapína flag; presne 40 % (<= prah) nie.
func TestReportSinkDataLimited_EmptyRateLeg(t *testing.T) {
	repo, sink := dataLimitedSinkWithRows(dlRows(0, 5, 5, 0), nil) // 5/10 = 0.5
	got := decodeDataLimited(t, saveDataLimitedReport(t, repo, sink, dataLimitedReport()))
	if !got.DataLimited {
		t.Fatalf("empty-rate 0.5 → DataLimited=false, čakám true; json: %s", repo.lastCreate.JSON)
	}
	if len(got.DataLimitedSources) != 1 {
		t.Fatalf("sources = %+v, čakám jediný empty_rate záznam", got.DataLimitedSources)
	}
	src := got.DataLimitedSources[0]
	if src.Name != agentloop.ProvenanceEmptyRate || src.Provenance != agentloop.ProvenanceEmptyRate || src.Rate != 0.5 {
		t.Fatalf("source = %+v, čakám empty_rate/empty_rate rate=0.5", src)
	}

	repo4, sink4 := dataLimitedSinkWithRows(dlRows(0, 4, 6, 0), nil) // 4/10 = 0.4 (nie > prah)
	got4 := decodeDataLimited(t, saveDataLimitedReport(t, repo4, sink4, dataLimitedReport()))
	if got4.DataLimited || len(got4.DataLimitedSources) != 0 {
		t.Fatalf("empty-rate 0.4 (<= prah): got %v / %+v, čakám false + žiadne sources", got4.DataLimited, got4.DataLimitedSources)
	}
}

// TestReportSinkDataLimited_EmptyRateExcludesSeedRows — review finding AK-1(b) TRAP
// cluster_context_seed riadky nie sú tool výsledky — nesmú vstúpiť do
// menovateľa ani čitateľa. 10 prázdnych seedov + 1 prázdny reálny z 4 by bez
// vylúčenia dalo 11/14 = 0.79 (flag true); správne je 1/4 = 0.25 (false).
func TestReportSinkDataLimited_EmptyRateExcludesSeedRows(t *testing.T) {
	repo, sink := dataLimitedSinkWithRows(dlRows(0, 1, 3, 10), nil)
	got := decodeDataLimited(t, saveDataLimitedReport(t, repo, sink, dataLimitedReport()))
	if got.DataLimited || len(got.DataLimitedSources) != 0 {
		t.Fatalf("seed riadky nesmú vstúpiť do empty-rate: got %v / %+v (čakám false + žiadne sources)",
			got.DataLimited, got.DataLimitedSources)
	}
}

// TestReportSinkDataLimited_EliminationDatasourceLeg — review finding AK-1(c)
// eliminačný dôvod menuje datasource z ohraničeného slovníka
// (toolDatasourceVocabulary = deployment source registry) → zdroj
// elimination_datasource; slovo mimo slovníka ani meno bez hranice slova
// neflaguje. Test používa HANDLED nástroj (loki_query) — mená z unavailable
// setu zachytí skôr heuristický leg (renderovaný text ∩ unavailableTools),
// takže elimination leg je pozorovateľný práve mimo tohto setu.
func TestReportSinkDataLimited_EliminationDatasourceLeg(t *testing.T) {
	rep := dataLimitedReport()
	rep.Hypotheses = []agentloop.Hypothesis{{
		ID: "H1", Text: "node pressure", Status: "ELIMINATED",
		EliminationReason: "loki_query nebol dostupný, node metriky chýbajú",
	}}
	repo, sink := dataLimitedSinkWithRows(nil, []string{"k8s_read"})
	sink.datasourceVocabulary = []string{"loki_query"}
	got := decodeDataLimited(t, saveDataLimitedReport(t, repo, sink, rep))
	if !got.DataLimited {
		t.Fatalf("eliminácia menuje loki_query → DataLimited=false, čakám true; json: %s", repo.lastCreate.JSON)
	}
	if len(got.DataLimitedSources) != 1 || got.DataLimitedSources[0].Name != "loki_query" ||
		got.DataLimitedSources[0].Provenance != agentloop.ProvenanceEliminationDatasource {
		t.Fatalf("sources = %+v, čakám [loki_query/elimination_datasource]", got.DataLimitedSources)
	}

	repUnknown := dataLimitedReport()
	repUnknown.Hypotheses = []agentloop.Hypothesis{{
		ID: "H1", Text: "node pressure", Status: "ELIMINATED",
		EliminationReason: "kubectl context missing; ak8s_read bez hranice slova",
	}}
	repoU, sinkU := dataLimitedSinkWithRows(nil, []string{"k8s_read"})
	sinkU.datasourceVocabulary = []string{"k8s_read"}
	gotU := decodeDataLimited(t, saveDataLimitedReport(t, repoU, sinkU, repUnknown))
	if gotU.DataLimited || len(gotU.DataLimitedSources) != 0 {
		t.Fatalf("slovo mimo slovníka / bez hranice: got %v / %+v, čakám false + žiadne sources",
			gotU.DataLimited, gotU.DataLimitedSources)
	}
}

// TestReportSinkDataLimited_NewSourcesParity — review finding AK-1: write-through
// parita JSON ⇄ SQL drží aj pre nové zdroje (riadok nesie BYTE-IDENTICKÝ
// marshaled zoznam ako dokument) a dokument validuje schémou.
func TestReportSinkDataLimited_NewSourcesParity(t *testing.T) {
	rows := append(dlRows(7, 0, 3, 2), dlRows(0, 3, 1, 0)...) // tool_errors + empty_rate (0.75)
	repo, sink := dataLimitedSinkWithRows(rows, nil)
	js := saveDataLimitedReport(t, repo, sink, dataLimitedReport())
	row := repo.lastCreate
	if row == nil {
		t.Fatal("Save nezapísal report (lastCreate nil)")
	}
	var doc agentloop.FinalReport
	if err := json.Unmarshal(js, &doc); err != nil {
		t.Fatalf("unmarshal report.json: %v", err)
	}
	if !row.DataLimited || !doc.DataLimited {
		t.Fatalf("flag: row=%v doc=%v, čakám true/true", row.DataLimited, doc.DataLimited)
	}
	docSources, err := json.Marshal(doc.DataLimitedSources)
	if err != nil {
		t.Fatalf("marshal doc sources: %v", err)
	}
	if string(row.DataLimitedSources) != string(docSources) {
		t.Fatalf("row sources %s != document sources %s (write-through parita)", row.DataLimitedSources, docSources)
	}
	if err := reportgen.ValidateReport(js); err != nil {
		t.Fatalf("report s novými zdrojmi musí validovať: %v", err)
	}
}

// --- review finding (#217) R-AK-1: stall × applyDataLimited cez reálnu Save cestu -----

// dlStalledReport — tvar reportu, ktorý synthesizeReport skladá na stall ceste
// (review finding D2, loop.go): DataLimited=true + verdict_reason "stalled: <reason>" +
// degraded budget-exhaust. Fixtúra drží tento tvar, aby bolo overiteľné, že ho
// applyDataLimited nesmie vymazať.
func dlStalledReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:     agentloop.StatusUnresolved,
			Confidence: 0.3,
			Statement:  "Report generated from accumulated evidence after step limit; analysis is partial.",
		},
		Degraded:      true,
		DegradedKind:  agentloop.DegradedKindBudgetExhausted,
		DataLimited:   true,
		VerdictReason: "stalled: " + string(investigate.StallReasonStepLimit),
	}
}

// TestReportSinkDataLimited_StalledFlagMonotonic — review finding R-AK-1
// note 7943 reprodukcia (zero-trust audit) cez REÁLNU reportSinkAdapter.Save
// cestu — fake sink z assertStallReportSurfaced (agentloop) túto vetvu
// nepokrýva. Stalled report prichádza s DataLimited=true; ak na behu nesplní
// žiadny data-limited leg, pôvodný overwrite `len(sources) > 0` flag vymazal
// (subcase a: 0 riadkov, b: 3/8 prázdnych pod prahom 0.40). Fix = OR: flag
// prežije. Subcase c (6/14 nad prahom) flag zapína aj samotný empty_rate leg —
// kontrola, že OR leg nezakrýva a sources nesú práve ten jeden zdroj.
func TestReportSinkDataLimited_StalledFlagMonotonic(t *testing.T) {
	cases := []struct {
		name        string
		rows        []store.Evidence
		wantSources int
	}{
		{name: "no_rows", rows: nil, wantSources: 0},
		{name: "empty_3_of_8", rows: dlRows(0, 3, 5, 0), wantSources: 0},
		{name: "empty_6_of_14", rows: dlRows(0, 6, 8, 0), wantSources: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, sink := dataLimitedSinkWithRows(tc.rows, []string{"k8s_read", "db_select"})
			got := decodeDataLimited(t, saveDataLimitedReport(t, repo, sink, dlStalledReport()))
			if !got.DataLimited {
				t.Fatalf("stalled report: DataLimited=false, čakám true (OR monotónnosť); json: %s", repo.lastCreate.JSON)
			}
			if len(got.DataLimitedSources) != tc.wantSources {
				t.Fatalf("sources = %+v, čakám %d", got.DataLimitedSources, tc.wantSources)
			}
			if !repo.lastCreate.DataLimited {
				t.Fatal("riadok reportu: DataLimited=false, čakám true (write-through parita)")
			}
			if err := reportgen.ValidateReport(repo.lastCreate.JSON); err != nil {
				t.Fatalf("stalled report s data_limited musí validovať: %v", err)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
