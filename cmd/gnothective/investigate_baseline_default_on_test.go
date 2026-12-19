package main

// Testy STAGE C (Zadanie 3) — baseline porovnanie je DEFAULT-ON
// prázdny alebo JEDNOBODOVÝ výsledok loki_query/prom_query bez `baseline`
// argumentu spustí merané porovnanie s default oknom 6h (tá istá machinery ako
// explicitný opt-in: ParseObsBaseline ekvivalent → druhý query_range na
// [from-6h, to-6h] → CompareObsBaseline → `baseline:` hlavička).
//
// Zmluva (Frozen Spec STAGE C):
//   - auto-porovnanie = SÚČASŤ toho istého tool callu (žiadny nový turn),
//   - nudge `hint: compare:` sa NEskladá (payload nesie meraný `baseline:` riadok),
//   - explicitný `baseline=` opt-in je bajtovo rovnaký ako pred #274,
//   - nekonkluzívne auto-porovnanie (`hint: baseline no samples`) ostáva
//     v payloade a Stage-A klasifikátor ho číta ako SLABÚ absenciu s
//     kill-krokom (missing_role=absence_strong) — kompatibilita overená nižšie,
//   - žiadny config/env prepínač (overené testom aj čítaním zdroja).

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// obsLokiBaseLines — kontrolné okno s 12 riadkami (Poisson min. support 6 je
// splnený, |z| = 3.05 pri jednom aktuálnom riadku → COUNTER; pri nule → 3.46).
func obsLokiBaseLines() string {
	return strings.Repeat("2026-11-08T09:00:00Z | line\n", 12)
}

// TestObsBaselineDefaultOnEmptyLoki — AK STAGE C: prázdny loki výsledok BEZ
// opt-in → merané porovnanie (druhý ťah, okno 6h) a `baseline:` hlavička
// s verdict_hint=COUNTER; nudge sa neskladá; payload je merané pozitivum.
func TestObsBaselineDefaultOnEmptyLoki(t *testing.T) {
	client := &fakeBaselineClient{responses: []string{"", obsLokiBaseLines()}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
		"query": `{app="x"}`,
	})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if got := client.callCount(); got != 2 {
		t.Fatalf("calls = %d, čakám 2 (aktuálne + automatický baseline ťah)", got)
	}
	cw := client.calls
	if !cw[1].from.Equal(cw[0].from.Add(-obsBaselineDefaultWindow)) || !cw[1].to.Equal(cw[0].to.Add(-obsBaselineDefaultWindow)) {
		t.Fatalf("auto okno = %v..%v, čakám posun -%v z %v..%v",
			cw[1].from, cw[1].to, obsBaselineDefaultWindow, cw[0].from, cw[0].to)
	}
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "baseline: ") || !strings.Contains(lines[0], "verdict_hint=COUNTER") {
		t.Fatalf("prvý riadok nie je meraná baseline hlavička: %q", lines[0])
	}
	if strings.Contains(out, baselineNudgeLinePin) {
		t.Fatalf("auto-porovnanie nesmie nechať nudge riadok:\n%s", out)
	}
	if !strings.Contains(out, `0 entries for {app="x"}`) {
		t.Fatalf("absence text sa stratil:\n%s", out)
	}
	if citation.IsAbsenceLike(out) {
		t.Fatalf("meraný baseline nesmie ostať absence-like:\n%s", out)
	}
	role, _, _ := citation.PayloadRoleOf([]byte(out), toolLokiQuery, `{app="x"}`, nil, "")
	if role != agentloop.RolePositive {
		t.Fatalf("payload rola = %q, čakám POSITIVE (meraný COUNTER podklad)", role)
	}
}

// TestObsBaselineDefaultOnOnePoint — jednobodový výsledok (oba nástroje) tiež
// spúšťa automatické porovnanie; loki s 12 baseline riadkami → COUNTER,
// prom s jedinou vzorkou → nekorelovateľná séria (n/a) ale meraný riadok.
func TestObsBaselineDefaultOnOnePoint(t *testing.T) {
	const onePoint = "2026-11-08T10:00:00Z | 1 | __name__=up"

	t.Run("loki", func(t *testing.T) {
		client := &fakeBaselineClient{responses: []string{"2026-11-08T10:00:00Z | line", obsLokiBaseLines()}}
		r := &mcpToolsRunner{}
		out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{"query": `{app="x"}`})
		if err != nil {
			t.Fatalf("runObsQuery: %v", err)
		}
		if got := client.callCount(); got != 2 {
			t.Fatalf("calls = %d, čakám 2 (auto-porovnanie pri jednom bode)", got)
		}
		lines := strings.Split(out, "\n")
		if !strings.HasPrefix(lines[0], "baseline: ") || !strings.Contains(lines[0], "verdict_hint=COUNTER") {
			t.Fatalf("hlavička = %q, čakám meraný COUNTER", lines[0])
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge nesmie byť prítomný:\n%s", out)
		}
	})

	t.Run("prom", func(t *testing.T) {
		base := strings.Join([]string{
			"2026-11-08T09:00:00Z | 0 | __name__=up",
			"2026-11-08T09:01:00Z | 1 | __name__=up",
			"2026-11-08T09:02:00Z | 0 | __name__=up",
		}, "\n")
		client := &fakeBaselineClient{responses: []string{onePoint, base}}
		r := &mcpToolsRunner{}
		out, err := r.runObsQuery(context.Background(), client, toolPromQuery, map[string]any{"query": "up"})
		if err != nil {
			t.Fatalf("runObsQuery: %v", err)
		}
		if got := client.callCount(); got != 2 {
			t.Fatalf("calls = %d, čakám 2", got)
		}
		lines := strings.Split(out, "\n")
		if !strings.HasPrefix(lines[0], "baseline: ") {
			t.Fatalf("chýba meraná hlavička pri jednom bode: %q", lines[0])
		}
		if !strings.Contains(lines[0], "verdict_hint=none") {
			t.Fatalf("hlavička = %q, čakám verdict_hint=none (min. support nesplnený)", lines[0])
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge nesmie byť prítomný:\n%s", out)
		}
	})
}

// TestObsBaselineDefaultOnFilteredProm — filtrovaná prom cesta: auto-porovnanie
// ide tiež (filter sa zachováva), nula zhôd → `hint: baseline no samples`
// vnútri obálky, jeden bod → meraná hlavička.
func TestObsBaselineDefaultOnFilteredProm(t *testing.T) {
	const labels = "__name__=up,job=api"

	t.Run("no_match", func(t *testing.T) {
		client := &defaultOnNoMatchFilterClient{}
		r := &mcpToolsRunner{}
		out, err := r.runObsQueryFiltered(context.Background(), promFilterQuery{
			client: client, tool: toolPromQuery, query: "up",
			from: time.Unix(1762516800, 0), to: time.Unix(1762518600, 0),
			filter: `status_code="500"`, args: map[string]any{"query": "up", "filter": `status_code="500"`},
		})
		if err != nil {
			t.Fatalf("runObsQueryFiltered: %v", err)
		}
		if got := client.callCount(); got != 2 {
			t.Fatalf("filter volania = %d, čakám 2 (aktuálne + auto baseline)", got)
		}
		if client.filters[1] != client.filters[0] {
			t.Fatalf("filtre = %v, čakám rovnaký regexp v oboch ťahoch", client.filters)
		}
		if !citation.IsCitableEmpty([]byte(out)) {
			t.Fatalf("absencia nie je citovateľná:\n%s", out)
		}
		if !strings.Contains(out, "hint: baseline no samples ") {
			t.Fatalf("chýba tail hint o prázdnom kontrolnom okne:\n%s", out)
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("auto-porovnanie nesmie nechať nudge:\n%s", out)
		}
	})

	t.Run("one_point", func(t *testing.T) {
		cur := "2026-11-08T10:00:00Z | 1 | " + labels
		base := strings.Join([]string{
			"2026-11-08T09:00:00Z | 0 | " + labels,
			"2026-11-08T09:01:00Z | 1 | " + labels,
			"2026-11-08T09:02:00Z | 0 | " + labels,
		}, "\n")
		client := &filterCapableClient{texts: []string{cur, base}}
		r := &mcpToolsRunner{}
		out, err := r.runObsQueryFiltered(context.Background(), promFilterQuery{
			client: client, tool: toolPromQuery, query: "up",
			from: time.Unix(1762516800, 0), to: time.Unix(1762518600, 0),
			filter: "job=api", args: map[string]any{"query": "up", "filter": "job=api"},
		})
		if err != nil {
			t.Fatalf("runObsQueryFiltered: %v", err)
		}
		if len(client.calls) != 2 {
			t.Fatalf("calls = %d, čakám 2", len(client.calls))
		}
		if !strings.HasPrefix(out, "baseline: ") {
			t.Fatalf("chýba meraná hlavička:\n%s", out)
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge nesmie byť prítomný:\n%s", out)
		}
	})
}

// TestObsBaselineDefaultOnExplicitOptInParity — explicitný `baseline=6h`
// opt-in je bajtovo rovnaký ako pred #274 (hlavička + pôvodný render; žiadny
// nudge) a pri rovnakom okne sa rovná automatickej ceste.
func TestObsBaselineDefaultOnExplicitOptInParity(t *testing.T) {
	const (
		from = "2026-11-08T10:00:00Z"
		to   = "2026-11-08T10:30:00Z"
	)
	run := func(args map[string]any) (string, int) {
		client := &fakeBaselineClient{responses: []string{"", obsLokiBaseLines()}}
		r := &mcpToolsRunner{}
		out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, args)
		if err != nil {
			t.Fatalf("runObsQuery(%v): %v", args, err)
		}
		return out, client.callCount()
	}

	explicit, calls := run(map[string]any{"query": `{app="x"}`, "from": from, "to": to, "baseline": "1h"})
	if calls != 2 {
		t.Fatalf("calls = %d, čakám 2", calls)
	}
	want := "baseline: 2026-11-08T09:00:00Z..2026-11-08T09:30:00Z series=" + strconvQuoteObs(`{app="x"}`) +
		" delta=-12.000 z=-3.46 n=12 verdict_hint=COUNTER\n" +
		`0 entries for {app="x"} in from 2026-11-08T10:00:00Z to 2026-11-08T10:30:00Z`
	if explicit != want {
		t.Fatalf("explicit opt-in output = %q\nwant %q", explicit, want)
	}

	auto, acalls := run(map[string]any{"query": `{app="x"}`, "from": from, "to": to})
	if acalls != 2 {
		t.Fatalf("auto calls = %d, čakám 2", acalls)
	}
	explicit6h, _ := run(map[string]any{"query": `{app="x"}`, "from": from, "to": to, "baseline": "6h"})
	if auto != explicit6h {
		t.Fatalf("auto (default 6h) != explicit baseline=6h:\nauto     %q\nexplicit %q", auto, explicit6h)
	}
}

// strconvQuoteObs — %q tvar série (jediný producent je ObsBaselineStat.Line,
// ktorý series renderuje cez %q; test drží rovnaký tvar bez duplikácie formátu).
func strconvQuoteObs(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestObsBaselineDefaultOnInconclusiveWeakAbsence — nekonkluzívne automatické
// porovnanie (`hint: baseline no samples`) ostáva v payloade a Stage-A
// klasifikátor ho číta ako SLABÚ absenciu: report nesmie byť PROVEN, rival
// nesie kill-krok missing_role=absence_strong (baseline porovnanie alebo
// enumerácia), absence diagnostika má empty_without_comparison.
//
// Fixtúra je W3 tvar: absence dotaz + okno sú totožné s
// investigate_er88_absence_strength_test.go — líši sa len pôvod payloadu
// (reálny runObsQuery s default-on porovnaním, nie ručne skladaná obálka).
func TestObsBaselineDefaultOnInconclusiveWeakAbsence(t *testing.T) {
	client := &fakeBaselineClient{responses: []string{"", ""}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
		"query": er88AbsenceQuery,
		"from":  "2026-11-10T07:00:00Z",
		"to":    "2026-11-10T07:30:00Z",
	})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if got := client.callCount(); got != 2 {
		t.Fatalf("calls = %d, čakám 2 (auto-porovnanie prebehlo)", got)
	}
	if !strings.Contains(out, "hint: baseline no samples ") {
		t.Fatalf("nekonkluzívne porovnanie musí nechať meraný hint:\n%s", out)
	}
	if strings.Contains(out, baselineNudgeLinePin) {
		t.Fatalf("nudge nesmie byť prítomný:\n%s", out)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("absencia po nekonkluzívnom porovnaní musí ostať citovateľná:\n%s", out)
	}

	sink := er88Sink(t,
		er88EvidenceRow(t, er88HolderID, toolLokiQuery, er88LiveQuery, er88HolderRaw),
		er88EvidenceRow(t, er88AbsenceID, toolLokiQuery, er88AbsenceQuery, out),
	)
	gateOut, _, _ := sink.gateDraftVerdicts(context.Background(), er88InvestID, er88Report(er88AbsenceID))
	if gateOut.RootCause.Status == agentloop.StatusProven {
		t.Fatalf("slabá absencia (nekonkluzívne porovnanie) nesmie podporiť PROVEN; reason=%q", gateOut.VerdictReason)
	}
	if len(gateOut.PotentialRivals) != 1 {
		t.Fatalf("potential_rivals=%+v, čakám 1 rivala s kill-krokom", gateOut.PotentialRivals)
	}
	rival := gateOut.PotentialRivals[0]
	if rival.MissingRole != agentloop.PotentialRivalMissingAbsenceStrong {
		t.Fatalf("missing_role=%q, čakám %q", rival.MissingRole, agentloop.PotentialRivalMissingAbsenceStrong)
	}
	if !strings.Contains(rival.NextStep, "baseline=6h") || !strings.Contains(rival.NextStep, "enumeration query") {
		t.Fatalf("kill-krok = %q, čaká sa baseline porovnanie alebo enumerácia", rival.NextStep)
	}
	if !strings.Contains(absenceDiagnosticJSON(t, gateOut), "empty_without_comparison") {
		t.Fatalf("absence_kinds=%s neobsahuje empty_without_comparison (Stage-A kompatibilita)", absenceDiagnosticJSON(t, gateOut))
	}
}

// TestObsBaselineDefaultOnNoConfigKnob — default-on porovnanie nemá config/env
// prepínač: (1) aj s podozrivými GNOT_ premennými sa správa rovnako,
// (2) zdroj auto-run cesty neobsahuje čítanie prostredia (Getenv/config).
func TestObsBaselineDefaultOnNoConfigKnob(t *testing.T) {
	for _, kv := range [][2]string{
		{"GNOT_BASELINE_DEFAULT_ON", "off"},
		{"GNOT_OBS_BASELINE_COMPARE", "disabled"},
		{"GNOT_BASELINE_DEFAULT_WINDOW", "1h"},
	} {
		t.Setenv(kv[0], kv[1])
	}
	client := &fakeBaselineClient{responses: []string{"", obsLokiBaseLines()}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{"query": `{app="x"}`})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if got := client.callCount(); got != 2 {
		t.Fatalf("calls = %d, čakám 2 (env nesmie vypnúť porovnanie)", got)
	}
	if !strings.HasPrefix(out, "baseline: ") {
		t.Fatalf("env nesmie zmeniť payload:\n%s", out)
	}

	src, rerr := os.ReadFile("investigate_baseline.go")
	if rerr != nil {
		t.Fatalf("read investigate_baseline.go: %v", rerr)
	}
	if strings.Contains(string(src), "Getenv") || strings.Contains(string(src), `"os"`) {
		t.Fatalf("auto-run cesta nesmie čítať env/config (nájdené v investigate_baseline.go)")
	}
}

// defaultOnNoMatchFilterClient — filtrovaný prom stub pre nulový počet zhôd:
// QueryRangeFilter vždy vráti 0 zhodných sérií (aktuálne aj kontrolné okno),
// zaznamenáva promql + filter + okná pre dôkaz druhého ťahu.
type defaultOnNoMatchFilterClient struct {
	mu      sync.Mutex
	calls   []timeWindow
	filters []string
}

// QueryRange — nevyžaduje sa na filtrovanej ceste, ale musí splniť obsQuerier.
func (f *defaultOnNoMatchFilterClient) QueryRange(_ context.Context, query string, from, to time.Time, limit int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, timeWindow{query: query, from: from, to: to, limit: limit})
	return "", nil
}

// QueryRangeFilter — nulový počet zhôd (prázdny Text) pre oba ťahy.
func (f *defaultOnNoMatchFilterClient) QueryRangeFilter(_ context.Context, promql string, from, to time.Time, limit int, filter *regexp.Regexp) (ingest.PromFilterResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, timeWindow{query: promql, from: from, to: to, limit: limit})
	f.filters = append(f.filters, filter.String())
	return ingest.PromFilterResult{Text: "", TotalSeries: 3, MatchedSeries: 0}, nil
}

// callCount — počet filtrovaných volaní.
func (f *defaultOnNoMatchFilterClient) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
