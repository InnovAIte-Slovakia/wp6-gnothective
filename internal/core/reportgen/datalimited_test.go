package reportgen

// review finding AK-3 — data_limited politika: core testy prahov a
// poradia legov. Pred presunom žili prahy aj gate logika v cmd/gnothective
// a core ich netestoval (každá zmena prahu 7 / 0.40, dedup precedencie alebo
// monotónneho OR sa dala pokaziť bez jediného červeného core testu).
// Tabuľky pinujú: 4 legy jednotlivo, hranice 6/7 tool errorov, STRICT
// > 0.40 (presne 0.40 neflaguje), 4dp zaokrúhlenie, attempt dedup precedenciu,
// monotónny OR flagu a zero-diff bez involvementu. In-memory, bez DB a bez
// SHA-locked fixtúr (pitfall note).

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// dlReport — minimálny report bez akejkoľvek data_limited involvement.
func dlReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Confidence: 0.3, Statement: "cpu saturation on node x"},
	}
}

// dlRows — DataRow vstup so zadaným počtom tried (poradie tried zámerne
// premiešané, aby štatistika nezávisela od vstupného poradia).
func dlRows(errs, empties, oks int) []DataRow {
	rows := make([]DataRow, 0, errs+empties+oks)
	add := func(n int, tool, status string) {
		for i := 0; i < n; i++ {
			rows = append(rows, DataRow{Tool: tool, Status: status})
		}
	}
	add(oks, "prom_query", agentloop.CoverageStatusOK)
	add(errs, "db_select", agentloop.CoverageStatusError)
	add(empties, "loki_query", agentloop.CoverageStatusEmpty)
	return rows
}

// TestRowStatistics — klasifikácia riadkov: ok/empty/error sa počítajú,
// neznámy a skipped status sa ignoruje (rovnaká sada ako cmd klasifikácia
// evidenceCoverageStatus — žiadna štvrtá trieda v štatistike).
func TestRowStatistics(t *testing.T) {
	cases := []struct {
		name string
		rows []DataRow
		want RowStats
	}{
		{name: "empty_input", rows: nil, want: RowStats{}},
		{
			name: "mixed",
			rows: []DataRow{
				{Tool: "a", Status: agentloop.CoverageStatusOK},
				{Tool: "b", Status: agentloop.CoverageStatusEmpty},
				{Tool: "c", Status: agentloop.CoverageStatusError},
				{Tool: "d", Status: agentloop.CoverageStatusOK},
			},
			want: RowStats{ToolErrors: 1, Empty: 1, OK: 2},
		},
		{
			name: "unknown_and_skipped_ignored",
			rows: []DataRow{
				{Tool: "a", Status: agentloop.CoverageStatusSkipped},
				{Tool: "b", Status: "unknown-status"},
				{Tool: "c", Status: agentloop.CoverageStatusOK},
			},
			want: RowStats{OK: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RowStatistics(tc.rows); got != tc.want {
				t.Fatalf("RowStatistics = %+v, čakám %+v", got, tc.want)
			}
		})
	}
}

// TestRowStatsEmptyRate — menovateľ = ok+empty (error riadky nesú vlastný leg,
// dvojité trestanie zakázané); žiadny úspešný call → (0, false).
func TestRowStatsEmptyRate(t *testing.T) {
	cases := []struct {
		name    string
		stats   RowStats
		want    float64
		defined bool
	}{
		{name: "no_rows", stats: RowStats{}, want: 0, defined: false},
		{name: "errors_only", stats: RowStats{ToolErrors: 7}, want: 0, defined: false},
		{name: "half", stats: RowStats{Empty: 5, OK: 5}, want: 0.5, defined: true},
		{name: "exactly_0_40", stats: RowStats{Empty: 4, OK: 6}, want: 0.4, defined: true},
		{name: "errors_excluded_from_denominator", stats: RowStats{Empty: 3, OK: 2, ToolErrors: 10}, want: 0.6, defined: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, defined := tc.stats.EmptyRate()
			if defined != tc.defined {
				t.Fatalf("defined = %v, čakám %v", defined, tc.defined)
			}
			if got != tc.want {
				t.Fatalf("rate = %v, čakám %v", got, tc.want)
			}
		})
	}
}

// dataLimitedLegCase — jeden riadok tabuľky TestApplyDataLimited_Legs.
type dataLimitedLegCase struct {
	name     string
	report   agentloop.FinalReport
	in       DataLimitedInput
	wantFlag bool
	want     []agentloop.DataLimitedSource
}

// TestApplyDataLimited_Legs — každý z 4 legov samostatne + plné poradie:
// attempt (a) → heuristic (b) → tool_errors/empty_rate (c) → elimination (d).
// Poradie je súčasť kontraktu (drží dedup precedenciu), preto sa porovnáva
// celý zoznam, nie len množina mien.
func TestApplyDataLimited_Legs(t *testing.T) {
	elimReport := dlReport()
	elimReport.RootCause.EliminationReason = "loki_query nebol dostupný, node metriky chýbajú"
	elimHypReport := dlReport()
	elimHypReport.Hypotheses = []agentloop.Hypothesis{{
		ID: "H1", Text: "node pressure", Status: agentloop.HypothesisStatusEliminated,
		EliminationReason: "prom_query forwarder chýbal",
	}}

	cases := []dataLimitedLegCase{
		{
			name:     "leg_attempt",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableAttempts: []string{"k8s_read"}},
			wantFlag: true,
			want:     []agentloop.DataLimitedSource{{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt}},
		},
		{
			name:     "leg_heuristic_needs_citation_in_markdown",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "root cause unclear; `k8s_read` nebol dostupný"},
			wantFlag: true,
			want:     []agentloop.DataLimitedSource{{Name: "k8s_read", Provenance: agentloop.ProvenanceHeuristic}},
		},
		{
			name:     "leg_heuristic_without_citation_no_flag",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "all tools answered"},
			wantFlag: false,
		},
		{
			name:     "leg_tool_errors",
			report:   dlReport(),
			in:       DataLimitedInput{Rows: dlRows(MinToolErrors, 0, 3)},
			wantFlag: true,
			want: []agentloop.DataLimitedSource{{
				Name: agentloop.ProvenanceToolErrors, Provenance: agentloop.ProvenanceToolErrors, Count: MinToolErrors,
			}},
		},
		{
			name:     "leg_empty_rate",
			report:   dlReport(),
			in:       DataLimitedInput{Rows: dlRows(0, 5, 5)},
			wantFlag: true,
			want: []agentloop.DataLimitedSource{{
				Name: agentloop.ProvenanceEmptyRate, Provenance: agentloop.ProvenanceEmptyRate, Rate: 0.5,
			}},
		},
		{
			name:     "leg_elimination_root_cause",
			report:   elimReport,
			in:       DataLimitedInput{DatasourceVocabulary: []string{"loki_query"}},
			wantFlag: true,
			want: []agentloop.DataLimitedSource{{
				Name: "loki_query", Provenance: agentloop.ProvenanceEliminationDatasource,
			}},
		},
		{
			name:     "leg_elimination_hypothesis",
			report:   elimHypReport,
			in:       DataLimitedInput{DatasourceVocabulary: []string{"prom_query"}},
			wantFlag: true,
			want: []agentloop.DataLimitedSource{{
				Name: "prom_query", Provenance: agentloop.ProvenanceEliminationDatasource,
			}},
		},
		{
			name:     "all_legs_exact_order",
			report:   elimReport,
			in:       DataLimitedInput{UnavailableAttempts: []string{"db_select"}, UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "k8s_read chýbal", Rows: dlRows(MinToolErrors, 3, 4), DatasourceVocabulary: []string{"loki_query"}},
			wantFlag: true,
			want: []agentloop.DataLimitedSource{
				{Name: "db_select", Provenance: agentloop.ProvenanceAttempt},
				{Name: "k8s_read", Provenance: agentloop.ProvenanceHeuristic},
				{Name: agentloop.ProvenanceToolErrors, Provenance: agentloop.ProvenanceToolErrors, Count: MinToolErrors},
				{Name: agentloop.ProvenanceEmptyRate, Provenance: agentloop.ProvenanceEmptyRate, Rate: 0.4286},
				{Name: "loki_query", Provenance: agentloop.ProvenanceEliminationDatasource},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := tc.report
			ApplyDataLimited(&report, tc.in)
			if report.DataLimited != tc.wantFlag {
				t.Fatalf("DataLimited = %v, čakám %v (sources %+v)", report.DataLimited, tc.wantFlag, report.DataLimitedSources)
			}
			if !reflect.DeepEqual(report.DataLimitedSources, tc.want) {
				t.Fatalf("sources = %+v, čakám %+v", report.DataLimitedSources, tc.want)
			}
		})
	}
}

// TestApplyDataLimited_ToolErrorsBoundary — prah je INKLUZÍVNY: 6 zlyhaní
// (pod prahom) neflaguje, 7 (presne prah) flaguje a Count nesie skutočný
// počet, nie prah.
func TestApplyDataLimited_ToolErrorsBoundary(t *testing.T) {
	under := dlReport()
	ApplyDataLimited(&under, DataLimitedInput{Rows: dlRows(MinToolErrors-1, 0, 3)})
	if under.DataLimited || len(under.DataLimitedSources) != 0 {
		t.Fatalf("%d tool errorov: got %v / %+v, čakám false + žiadne sources",
			MinToolErrors-1, under.DataLimited, under.DataLimitedSources)
	}

	at := dlReport()
	ApplyDataLimited(&at, DataLimitedInput{Rows: dlRows(MinToolErrors, 0, 3)})
	if !at.DataLimited || len(at.DataLimitedSources) != 1 {
		t.Fatalf("%d tool errorov: got %v / %+v, čakám true + jediný zdroj",
			MinToolErrors, at.DataLimited, at.DataLimitedSources)
	}
	if src := at.DataLimitedSources[0]; src.Count != MinToolErrors {
		t.Fatalf("Count = %d, čakám %d", src.Count, MinToolErrors)
	}

	over := dlReport()
	ApplyDataLimited(&over, DataLimitedInput{Rows: dlRows(MinToolErrors+3, 0, 2)})
	if len(over.DataLimitedSources) != 1 || over.DataLimitedSources[0].Count != MinToolErrors+3 {
		t.Fatalf("nad prahom: sources = %+v, čakám Count=%d", over.DataLimitedSources, MinToolErrors+3)
	}
}

// TestApplyDataLimited_EmptyRateBoundary — prah je EXKLUZÍVNY (STRICT >):
// presne 0.40 ešte neflaguje (hranica patrí "ešte v norme"), 0.5 flaguje.
func TestApplyDataLimited_EmptyRateBoundary(t *testing.T) {
	exact := dlReport()
	ApplyDataLimited(&exact, DataLimitedInput{Rows: dlRows(0, 4, 6)}) // 4/10 = 0.40
	if exact.DataLimited || len(exact.DataLimitedSources) != 0 {
		t.Fatalf("rate presne 0.40: got %v / %+v, čakám false + žiadne sources",
			exact.DataLimited, exact.DataLimitedSources)
	}

	above := dlReport()
	ApplyDataLimited(&above, DataLimitedInput{Rows: dlRows(0, 5, 5)})
	if !above.DataLimited || len(above.DataLimitedSources) != 1 {
		t.Fatalf("rate 0.5: got %v / %+v, čakám true + jediný zdroj", above.DataLimited, above.DataLimitedSources)
	}
	if rate := above.DataLimitedSources[0].Rate; rate != 0.5 {
		t.Fatalf("Rate = %v, čakám 0.5", rate)
	}
}

// TestApplyDataLimited_RateRoundedTo4DP — report je diagnostika, nie meranie:
// 3/7 = 0.428571... sa publikuje zaokrúhlené na 4 desatinné miesta (0.4286),
// nikdy ako plný float šum.
func TestApplyDataLimited_RateRoundedTo4DP(t *testing.T) {
	report := dlReport()
	ApplyDataLimited(&report, DataLimitedInput{Rows: dlRows(0, 3, 4)}) // 3/7 = 0.42857...
	if !report.DataLimited || len(report.DataLimitedSources) != 1 {
		t.Fatalf("got %v / %+v, čakám true + jediný empty_rate zdroj", report.DataLimited, report.DataLimitedSources)
	}
	if rate := report.DataLimitedSources[0].Rate; rate != 0.4286 {
		t.Fatalf("Rate = %v, čakám 0.4286 (4dp)", rate)
	}
}

// TestApplyDataLimited_AttemptDedupPrecedence — meno sa v zozname objaví
// RAZ; skorší leg vyhráva: attempt > heuristic > elimination. Hranice slov
// platia aj pre heuristic a elimination leg ("ak8s_read" ≠ "k8s_read").
func TestApplyDataLimited_AttemptDedupPrecedence(t *testing.T) {
	reportWithElim := dlReport()
	reportWithElim.Hypotheses = []agentloop.Hypothesis{{
		ID: "H1", Text: "node pressure", Status: agentloop.HypothesisStatusEliminated,
		EliminationReason: "k8s_read nebol dostupný",
	}}
	// near-miss report: dôvod obsahuje LEN "ak8s_read" (bez hranice slova) —
	// nesmie sa zamieňať s "k8s_read".
	nearMissReport := dlReport()
	nearMissReport.Hypotheses = []agentloop.Hypothesis{{
		ID: "H1", Text: "node pressure", Status: agentloop.HypothesisStatusEliminated,
		EliminationReason: "ak8s_read nebol dostupný",
	}}

	cases := []dataLimitedLegCase{
		{
			name:     "attempt_beats_heuristic",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableAttempts: []string{"k8s_read"}, UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "k8s_read chýbal"},
			wantFlag: true,
			want:     []agentloop.DataLimitedSource{{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt}},
		},
		{
			name:     "attempt_beats_heuristic_and_elimination",
			report:   reportWithElim,
			in:       DataLimitedInput{UnavailableAttempts: []string{"k8s_read"}, UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "k8s_read chýbal", DatasourceVocabulary: []string{"k8s_read"}},
			wantFlag: true,
			want:     []agentloop.DataLimitedSource{{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt}},
		},
		{
			name:     "duplicate_attempts_collapse",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableAttempts: []string{"k8s_read", "k8s_read", ""}},
			wantFlag: true,
			want:     []agentloop.DataLimitedSource{{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt}},
		},
		{
			name:     "heuristic_word_boundary_rejects_substring",
			report:   dlReport(),
			in:       DataLimitedInput{UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "ak8s_read nie je to isté"},
			wantFlag: false,
		},
		{
			name:     "elimination_word_boundary_rejects_substring",
			report:   nearMissReport,
			in:       DataLimitedInput{DatasourceVocabulary: []string{"k8s_read"}},
			wantFlag: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := tc.report
			ApplyDataLimited(&report, tc.in)
			if report.DataLimited != tc.wantFlag {
				t.Fatalf("DataLimited = %v, čakám %v (sources %+v)", report.DataLimited, tc.wantFlag, report.DataLimitedSources)
			}
			if !reflect.DeepEqual(report.DataLimitedSources, tc.want) {
				t.Fatalf("sources = %+v, čakám %+v", report.DataLimitedSources, tc.want)
			}
		})
	}
}

// TestApplyDataLimited_MonotonicOR — review finding R-AK-1: stall cesta
// nastaví DataLimited=true ešte pred týmto krokom a ten ho nesmie zhodiť na
// false, keď beh nesplní žiadny leg. Subcase bez nových zdrojov: flag ostáva
// true a žiadny zdroj sa NEvymyslí (stall report sources nemá); subcase
// s novým legom: flag ostáva true a sources nesú práve nový zdroj.
func TestApplyDataLimited_MonotonicOR(t *testing.T) {
	stalled := dlReport()
	stalled.DataLimited = true
	stalled.VerdictReason = "stalled: step_limit"
	ApplyDataLimited(&stalled, DataLimitedInput{UnavailableTools: []string{"k8s_read"}, RenderedMarkdown: "all tools answered"})
	if !stalled.DataLimited {
		t.Fatal("stalled report: DataLimited=false, čakám true (OR monotónnosť)")
	}
	if len(stalled.DataLimitedSources) != 0 {
		t.Fatalf("stalled report bez legu: sources = %+v, čakám žiadne (nevymýšľať zdroje)", stalled.DataLimitedSources)
	}
	if stalled.VerdictReason != "stalled: step_limit" {
		t.Fatalf("VerdictReason = %q, čakám nezmenený stall dôvod", stalled.VerdictReason)
	}

	stalledWithLeg := dlReport()
	stalledWithLeg.DataLimited = true
	ApplyDataLimited(&stalledWithLeg, DataLimitedInput{UnavailableAttempts: []string{"db_select"}})
	if !stalledWithLeg.DataLimited {
		t.Fatal("stalled + leg: DataLimited=false, čakám true")
	}
	want := []agentloop.DataLimitedSource{{Name: "db_select", Provenance: agentloop.ProvenanceAttempt}}
	if !reflect.DeepEqual(stalledWithLeg.DataLimitedSources, want) {
		t.Fatalf("sources = %+v, čakám %+v", stalledWithLeg.DataLimitedSources, want)
	}
}

// TestApplyDataLimited_ZeroDiff — žiadna involvement → oba kľúče unset:
// flag false, sources nil, JSON neobsahuje ani jeden kľúč (omitempty
// zero-diff pre reporty bez dátového hladovania).
func TestApplyDataLimited_ZeroDiff(t *testing.T) {
	report := dlReport()
	ApplyDataLimited(&report, DataLimitedInput{
		UnavailableTools:     []string{"k8s_read", "db_select"},
		UnavailableAttempts:  nil,
		RenderedMarkdown:     "všetky nástroje odpovedali; žiadna zmienka",
		Rows:                 dlRows(0, 0, 5),
		DatasourceVocabulary: []string{"loki_query"},
	})
	if report.DataLimited {
		t.Fatal("DataLimited = true, čakám false (žiadna involvement)")
	}
	if report.DataLimitedSources != nil {
		t.Fatalf("DataLimitedSources = %+v, čakám nil (zero-diff)", report.DataLimitedSources)
	}
	js, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"data_limited"`, `"data_limited_sources"`} {
		if strings.Contains(string(js), key) {
			t.Fatalf("kľúč %s nesmie byť v JSON bez involvementu: %s", key, js)
		}
	}
}

// TestApplyDataLimited_NilReport — nil report je no-op (rovnaká obrana ako
// v cmd wrappery; politika sa nesmie panic-ovať na chýbajúcom vstupe).
func TestApplyDataLimited_NilReport(t *testing.T) {
	ApplyDataLimited(nil, DataLimitedInput{UnavailableAttempts: []string{"k8s_read"}, Rows: dlRows(MinToolErrors, 0, 0)})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
