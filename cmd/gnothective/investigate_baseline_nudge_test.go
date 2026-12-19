package main

// Testy note 10866 (STAGE C nudge) + STAGE C (default-on
// porovnanie): prázdny alebo JEDNOBODOVÝ výsledok loki_query/prom_query už
// nudge `hint: compare:` NENESIE — od #274 Zadanie 3 sa rovnaký tvar rieši
// AUTOMATICKÝM meraným porovnaním (default okno 6h), takže payload nesie
// `baseline:` hlavičku alebo `hint: baseline no samples`. Nudge text ostáva
// jediným producentom (pin nižšie) pre historické payloady; matica drží
// zvyšné kontrakty (počet ťahov, citovateľnosť, stropy, determinizmus).
//
// Matrica: empty → auto (bez nudge), one-point → auto (bez nudge), ≥2 points →
// verbatim (1 ťah), baseline-param-used → meraný ťah; prom aj loki; filtrovaná
// prom cesta.

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// baselineNudgeLinePin — EXACT očakávaný nudge riadok (wording pin: konkrétne
// okno baseline=6h + validný strop 168h z ParseObsBaseline).
const baselineNudgeLinePin = "hint: compare: add baseline=6h to the same query (shifted control window, max 168h)"

// obsNudgeCase — jeden riadok matice (raw výsledok + baseline argument).
type obsNudgeCase struct {
	name          string
	tool          string
	raw           string
	extra         map[string]any
	wantCalls     int
	wantHead      bool
	wantNoSamples bool
	wantEnvelope  bool
}

// obsNudgeCases — matrica pre oba nástroje.
func obsNudgeCases(t *testing.T) []obsNudgeCase {
	t.Helper()
	out := make([]obsNudgeCase, 0, 8)
	for _, tool := range []string{toolPromQuery, toolLokiQuery} {
		out = append(out,
			// Prázdny aj jednobodový tvar: auto-porovnanie (2 ťahy), nudge sa
			// neskladá — prázdne kontrolné okno → `hint: baseline no samples`.
			obsNudgeCase{name: tool + "/empty", tool: tool, raw: "", wantCalls: 2, wantNoSamples: true, wantEnvelope: true},
			obsNudgeCase{name: tool + "/one_point", tool: tool, raw: "2026-11-08T10:00:00Z | 1 | __name__=up", wantCalls: 2, wantHead: true},
			// Viacbodový tvar: meranie nemá čo pridať → jediný ťah, verbatim.
			obsNudgeCase{name: tool + "/two_points", tool: tool, raw: "2026-11-08T10:00:00Z | 1\n2026-11-08T10:01:00Z | 2", wantCalls: 1},
			// Explicitný opt-in: meraný ťah (2 volania), hlavička, nikdy nudge.
			obsNudgeCase{
				name: tool + "/baseline_used_one_point", tool: tool,
				raw:       "2026-11-08T10:00:00Z | 1",
				extra:     map[string]any{"baseline": "1h"},
				wantCalls: 2,
				wantHead:  true,
			},
		)
	}
	return out
}

// TestObsDefaultOnSupersedesNudgeMatrix — STAGE C: nudge
// `hint: compare:` sa už NESKLADÁ pre žiadny obs tvar, ktorý ho predtým niesol
// (prázdny aj jednobodový) — nahradilo ho DEFAULT-ON merané porovnanie
// (`baseline:` hlavička alebo `hint: baseline no samples`). Matrica drží
// zvyšné kontrakty: počet ťahov, citovateľnosť obálky, blokové stropy
// a determinitu payloadu.
func TestObsDefaultOnSupersedesNudgeMatrix(t *testing.T) {
	for _, tc := range obsNudgeCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": `{app="x"}`}
			for k, v := range tc.extra {
				args[k] = v
			}
			// Baseline cesta potrebuje druhý ťah — rovnaký raw (deterministické).
			client := &fakeBaselineClient{responses: []string{tc.raw, tc.raw}}
			r := &mcpToolsRunner{}
			out, err := r.runObsQuery(context.Background(), client, tc.tool, args)
			if err != nil {
				t.Fatalf("runObsQuery: %v", err)
			}
			if strings.Contains(out, baselineNudgeLinePin) {
				t.Fatalf("obs payload nesie nudge (od #274 STAGE C nesmie):\n%s", out)
			}
			if tc.wantHead && !strings.HasPrefix(out, "baseline: ") {
				t.Fatalf("chýba meraná baseline hlavička:\n%s", out)
			}
			if tc.wantNoSamples && !strings.Contains(out, citation.HintLinePrefix+"baseline no samples ") {
				t.Fatalf("chýba hint o prázdnom kontrolnom okne:\n%s", out)
			}
			if tc.wantEnvelope {
				if !citation.IsCitableEmpty([]byte(out)) {
					t.Fatalf("prázdny výsledok nie je citovateľná obálka:\n%s", out)
				}
				var env citableEmptyPayload
				if err := json.Unmarshal([]byte(out), &env); err != nil {
					t.Fatalf("obálka sa nedá parsovať: %v", err)
				}
				if len(env.Text) > hintTotalMaxBytes {
					t.Fatalf("text prázdnej formy %d B > strop %d B", len(env.Text), hintTotalMaxBytes)
				}
				if block := obsHintBlock(env.Text); len(block) > hintBlockMaxBytes {
					t.Fatalf("hint blok %d B > strop %d B", len(block), hintBlockMaxBytes)
				}
			} else if citation.IsCitableEmpty([]byte(out)) {
				t.Fatalf("pozitívny výsledok nesmie byť prázdna obálka: %q", out)
			}
			if got := client.callCount(); got != tc.wantCalls {
				t.Fatalf("calls = %d, čakám %d", got, tc.wantCalls)
			}
		})
	}
}

// obsHintBlock — hint časť textu (riadky s prefixom) pre blokový strop.
func obsHintBlock(text string) string {
	lines := make([]string, 0, 4)
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, citation.HintLinePrefix) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// TestObsBaselineNudgeExactWording — pin presného tvaru nudge riadku (prefix +
// konkrétne okno + strop) a determinizmus dvoch behov. Od #274 STAGE C riadok
// už do obs payloadu nevchádza (auto-porovnanie ho nahradilo, viď maticu
// vyššie); pin drží jediného producenta textu pre prípadný historický payload.
func TestObsBaselineNudgeExactWording(t *testing.T) {
	if got := obsBaselineNudgeLine(); got != baselineNudgeLinePin {
		t.Fatalf("nudge riadok = %q\nwant %q", got, baselineNudgeLinePin)
	}
	client := &fakeBaselineClient{responses: []string{""}}
	r := &mcpToolsRunner{}
	first, err := r.runObsQuery(context.Background(), client, toolPromQuery, map[string]any{"query": "up"})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	second, err := r.runObsQuery(context.Background(), &fakeBaselineClient{responses: []string{""}}, toolPromQuery, map[string]any{"query": "up"})
	if err != nil {
		t.Fatalf("runObsQuery (2): %v", err)
	}
	if first != second {
		t.Fatalf("nudge nie je deterministický:\n1: %s\n2: %s", first, second)
	}
}

// fakeFilterClient — prom filtračný stub (promSeriesFilterQuerier): pevný
// PromFilterResult + zaznamenané volania.
type fakeFilterClient struct {
	fakeBaselineClient
	result ingest.PromFilterResult
}

// QueryRangeFilter — vráti predvolený výsledok (bez I/O).
func (f *fakeFilterClient) QueryRangeFilter(_ context.Context, _ string, _, _ time.Time, _ int, _ *regexp.Regexp) (ingest.PromFilterResult, error) {
	return f.result, nil
}

// TestObsFilteredDefaultOnNoNudge — filtrovaná prom cesta po #274 STAGE C:
// nula zhôd aj jeden bod spúšťajú automatické porovnanie (filter sa zachováva)
// a nudge sa NESKLADÁ; nula zhôd nesie meraný tail hint, jeden bod hlavičku,
// explicitný opt-in hlavičku.
func TestObsFilteredDefaultOnNoNudge(t *testing.T) {
	cases := []struct {
		name          string
		result        ingest.PromFilterResult
		args          map[string]any
		wantHead      bool
		wantNoSamples bool
	}{
		{name: "no_match", result: ingest.PromFilterResult{TotalSeries: 3, MatchedSeries: 0}, wantNoSamples: true},
		{name: "one_point", result: ingest.PromFilterResult{TotalSeries: 1, MatchedSeries: 1, Text: "2026-11-08T10:00:00Z | 1 | __name__=up"}, wantHead: true},
		{name: "baseline_used", result: ingest.PromFilterResult{TotalSeries: 1, MatchedSeries: 1, Text: "2026-11-08T10:00:00Z | 1"}, args: map[string]any{"baseline": "1h"}, wantHead: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeFilterClient{result: tc.result}
			client.responses = []string{"2026-11-08T10:00:00Z | 1"}
			r := &mcpToolsRunner{}
			out, err := r.runObsQueryFiltered(context.Background(), promFilterQuery{
				client: client, tool: toolPromQuery, query: "up",
				from: time.Unix(1762516800, 0), to: time.Unix(1762518600, 0),
				filter: `status_code="500"`, args: tc.args,
			})
			if err != nil {
				t.Fatalf("runObsQueryFiltered: %v", err)
			}
			if strings.Contains(out, baselineNudgeLinePin) {
				t.Fatalf("filtrovaná cesta nesie nudge (od #274 STAGE C nesmie):\n%s", out)
			}
			if tc.wantHead && !strings.HasPrefix(out, "baseline: ") {
				t.Fatalf("chýba meraná baseline hlavička:\n%s", out)
			}
			if tc.wantNoSamples && !strings.Contains(out, citation.HintLinePrefix+"baseline no samples ") {
				t.Fatalf("chýba hint o prázdnom kontrolnom okne:\n%s", out)
			}
		})
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: nudge sa už neskladá — prázdny/jednobodový tvar rieši default-on merané porovnanie (baseline: hlavička / hint: baseline no samples); matica prepísaná na počet ťahov + meraný payload, filtrovaná cesta rovnako)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
