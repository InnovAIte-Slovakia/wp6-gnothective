package main

// Testy baseline/compare orkesTRÁCIE (review finding STAGE-3b, test plán S3a
// §6 body 5–7 a 11): honest arg chyby, zachovanie kanonickej absencie, prevod
// absencie na meraný pozitívny payload, graceful degradácia pri zlyhaní
// druhého ťahu, bajtová parita BEZ baseline argumentu a httptest dôkaz dvoch
// query_range ťahov s posunutým oknom (LogQL nemá offset — nástroj počíta
// absolútne from/to).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// fakeBaselineClient — sekvenčný obsQuerier stub: i-té volanie vráti i-tý text
// (alebo i-tu chybu). Zaznamenáva volania pre tvrdenia o druhom ťahu.
type fakeBaselineClient struct {
	mu        sync.Mutex
	responses []string
	errs      map[int]error
	calls     []timeWindow
}

// timeWindow — zaznamenané argumenty jedného QueryRange volania.
type timeWindow struct {
	query string
	from  time.Time
	to    time.Time
	limit int
}

// QueryRange — sekvenčná odpoveď podľa poradia volania.
func (f *fakeBaselineClient) QueryRange(_ context.Context, query string, from, to time.Time, limit int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.calls)
	f.calls = append(f.calls, timeWindow{query: query, from: from, to: to, limit: limit})
	if err, ok := f.errs[i]; ok {
		return "", err
	}
	if i < len(f.responses) {
		return f.responses[i], nil
	}
	return "", nil
}

// callCount — počet zaznamenaných volaní.
func (f *fakeBaselineClient) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// promMatrixBody — Prom /api/v1/query_range matrix odpoveď s N vzorkami kroku
// 60 s; hodnoty = index (counter-like rast).
func promMatrixBody(metric string, n int) string {
	vals := make([]string, 0, n)
	const base = int64(1762516800) // 2026-11-08T10:00:00Z
	for i := 0; i < n; i++ {
		vals = append(vals, fmt.Sprintf(`[%d,"%d"]`, base+int64(i)*60, i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"%s"},"values":[%s]}]}}`,
		metric, strings.Join(vals, ","))
}

// lokiRangeBody — Loki /loki/api/v1/query_range odpoveď s N riadkami v jednom
// streame (stream labely sa v renderi nestrácajú do textu).
func lokiRangeBody(n int) string {
	vals := make([]string, 0, n)
	const base = int64(1762516800000000000) // 2026-11-08T10:00:00Z (ns)
	for i := 0; i < n; i++ {
		vals = append(vals, fmt.Sprintf(`["%d","line %d"]`, base+int64(i), i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{"service_name":"svc-a"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// TestRunObsQuery_BaselineInvalidArg — neplatné/veľké baseline → honest tool
// error menujúci kľúč (žiadny druhý ťah, žiadna degradácia).
func TestRunObsQuery_BaselineInvalidArg(t *testing.T) {
	for _, baseline := range []string{"abc", "169h", "-5m", "0s", ""} {
		t.Run(baseline, func(t *testing.T) {
			client := &fakeBaselineClient{responses: []string{"2026-11-08T10:00:00Z | line"}}
			r := &mcpToolsRunner{}
			_, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
				"query": `{app="x"}`, "baseline": baseline,
			})
			if err == nil || !strings.Contains(err.Error(), "tool arg invalid: baseline:") {
				t.Fatalf("err = %v, čakám tool arg invalid: baseline", err)
			}
			if client.callCount() != 1 {
				t.Fatalf("calls = %d, čakám 1 (chyba argumentu pred druhým ťahom)", client.callCount())
			}
		})
	}
}

// TestRunObsQuery_NoBaselineDefaultOn — STAGE C (VEDOMÁ ZMENA
// SPRÁVANIA, nahrádza pôvodný TestRunObsQuery_NoBaselineByteParity z #269):
// bez `baseline` argumentu už prázdny ani jednobodový výsledok NIE JE verbatim.
// Prázdny/jednobodový tvar spustí AUTOMATICKÉ merané porovnanie s default oknom
// obsBaselineDefaultWindow (6h) — dva ťahy; payload nesie `baseline:` hlavičku
// (kontrolné okno s dátami) alebo `hint: baseline no samples` (kontrolné okno
// prázdne) a nudge `hint: compare:` sa neskladá. Viacbodový výsledok ostáva
// verbatim s jediným ťahom (meranie nemá čo pridať).
func TestRunObsQuery_NoBaselineDefaultOn(t *testing.T) {
	r := &mcpToolsRunner{}

	t.Run("viacbodovy_verbatim", func(t *testing.T) {
		raw := "2026-11-08T10:00:00Z | line\n2026-11-08T10:01:00Z | line 2"
		client := &fakeBaselineClient{responses: []string{raw}}
		out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{"query": `{app="x"}`})
		if err != nil {
			t.Fatalf("runObsQuery: %v", err)
		}
		if out != raw {
			t.Fatalf("output = %q, čakám verbatim render bez druhého ťahu", out)
		}
		if got := client.callCount(); got != 1 {
			t.Fatalf("calls = %d, čakám 1", got)
		}
	})

	t.Run("jeden_bod_auto_porovnanie", func(t *testing.T) {
		const raw = "2026-11-08T10:00:00Z | line"
		client := &fakeBaselineClient{responses: []string{raw, ""}}
		out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{"query": `{app="x"}`})
		if err != nil {
			t.Fatalf("runObsQuery: %v", err)
		}
		if got := client.callCount(); got != 2 {
			t.Fatalf("calls = %d, čakám 2 (auto baseline ťah)", got)
		}
		if !strings.HasPrefix(out, raw+"\n"+citation.HintLinePrefix+"baseline no samples ") {
			t.Fatalf("jeden bod nemá meraný tail hint:\n%s", out)
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní:\n%s", out)
		}
	})

	t.Run("prazdny_auto_porovnanie", func(t *testing.T) {
		client := &fakeBaselineClient{responses: []string{""}}
		out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{"query": `{app="x"}`})
		if err != nil {
			t.Fatalf("runObsQuery: %v", err)
		}
		if got := client.callCount(); got != 2 {
			t.Fatalf("calls = %d, čakám 2", got)
		}
		if !citation.IsCitableEmpty([]byte(out)) {
			t.Fatalf("prázdna odpoveď stratila citovateľnú absence formu: %q", out)
		}
		if !strings.Contains(out, "0 entries for") {
			t.Fatalf("prázdna odpoveď nemá kanonický absence text: %q", out)
		}
		if !strings.Contains(out, citation.HintLinePrefix+"baseline no samples ") {
			t.Fatalf("auto-porovnanie nemá meraný tail hint: %q", out)
		}
		if strings.Contains(out, baselineNudgeLinePin) {
			t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní: %q", out)
		}
	})
}

// TestRunObsQuery_BaselineBothWindowsEmpty — kontrolné okno bez vzoriek a
// kanonická absencia → absencia OSTATNE kanonická, meraný hint ide do TAIL.
func TestRunObsQuery_BaselineBothWindowsEmpty(t *testing.T) {
	client := &fakeBaselineClient{responses: []string{"", ""}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
		"query": `{app="x"}`, "baseline": "1h",
	})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if client.callCount() != 2 {
		t.Fatalf("calls = %d, čakám 2", client.callCount())
	}
	cw := client.calls
	if !cw[1].from.Equal(cw[0].from.Add(-time.Hour)) || !cw[1].to.Equal(cw[0].to.Add(-time.Hour)) {
		t.Fatalf("druhé okno = %v..%v, čakám posun -1h z %v..%v", cw[1].from, cw[1].to, cw[0].from, cw[0].to)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("absencia nie je citovateľná: %q", out)
	}
	if !strings.Contains(out, "hint: baseline no samples ") {
		t.Fatalf("chýba tail hint o prázdnom baseline: %q", out)
	}
	if strings.Contains(out, "verdict_hint=") {
		t.Fatalf("prázdny baseline nesmie predstierať meraný riadok: %q", out)
	}
}

// TestRunObsQuery_BaselineTurnsAbsencePositive — aktuálne okno prázdne, baseline
// merateľný → hlavička `baseline:` + pôvodný absence text; payload je POSITIVE
// (role.go: prvý riadok nie je absence tvar), teda môže podložiť COUNTER rolu.
func TestRunObsQuery_BaselineTurnsAbsencePositive(t *testing.T) {
	client := &fakeBaselineClient{responses: []string{"", strings.Repeat("2026-11-08T09:00:00Z | line\n", 12)}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
		"query": `{app="x"}`, "baseline": "1h",
	})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "baseline: ") || !strings.Contains(lines[0], "verdict_hint=COUNTER") {
		t.Fatalf("prvý riadok nie je meraná baseline hlavička: %q", lines[0])
	}
	if !strings.Contains(out, `0 entries for {app="x"}`) {
		t.Fatalf("absence text sa stratil: %q", out)
	}
	if citation.IsAbsenceLike(out) {
		t.Fatalf("meraný baseline nesmie ostať absence-like: %q", out)
	}
	role, _, _ := citation.PayloadRoleOf([]byte(out), toolLokiQuery, `{app="x"}`, nil, "")
	if role != agentloop.RolePositive {
		t.Fatalf("payload rola = %q, čakám POSITIVE", role)
	}
}

// TestRunObsQuery_BaselineDegraded — zlyhanie druhého ťahu NESMIE zlyhať
// nástroj; poznámka je viditeľná (hlavička pri pozitívnom, hint tail pri absencii).
func TestRunObsQuery_BaselineDegraded(t *testing.T) {
	statusErr := errors.New(`ingest: loki query: status "error"`)

	positive := &fakeBaselineClient{responses: []string{"2026-11-08T10:00:00Z | line"}, errs: map[int]error{1: statusErr}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), positive, toolLokiQuery, map[string]any{
		"query": `{app="x"}`, "baseline": "1h",
	})
	if err != nil {
		t.Fatalf("degradácia nesmie vrátiť chybu: %v", err)
	}
	if !strings.HasPrefix(out, "baseline: unavailable (status)\n") {
		t.Fatalf("chýba degradačná hlavička: %q", out)
	}
	if !strings.Contains(out, "2026-11-08T10:00:00Z | line") {
		t.Fatalf("pôvodný výsledok sa stratil: %q", out)
	}

	absence := &fakeBaselineClient{responses: []string{""}, errs: map[int]error{1: statusErr}}
	out, err = r.runObsQuery(context.Background(), absence, toolLokiQuery, map[string]any{
		"query": `{app="x"}`, "baseline": "1h",
	})
	if err != nil {
		t.Fatalf("degradácia absencie nesmie vrátiť chybu: %v", err)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("absencia po degradácii nie je citovateľná: %q", out)
	}
	if !strings.Contains(out, "hint: baseline unavailable (status)") {
		t.Fatalf("chýba degradačný hint: %q", out)
	}
}

// filterCapableClient — fake pre filtrovanú prom cestu (QueryRange +
// QueryRangeFilter); zaznamenáva promql a filter oboch ťahov.
type filterCapableClient struct {
	mu      sync.Mutex
	texts   []string
	calls   []timeWindow
	filters []string
}

// QueryRange — nevyžaduje sa na filtrovanej ceste, ale musí splniť obsQuerier.
func (f *filterCapableClient) QueryRange(_ context.Context, query string, from, to time.Time, limit int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, timeWindow{query: query, from: from, to: to, limit: limit})
	return "", nil
}

// QueryRangeFilter — filtrovaná odpoveď podľa poradia volania.
func (f *filterCapableClient) QueryRangeFilter(_ context.Context, promql string, from, to time.Time, limit int, filter *regexp.Regexp) (ingest.PromFilterResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.calls)
	f.calls = append(f.calls, timeWindow{query: promql, from: from, to: to, limit: limit})
	f.filters = append(f.filters, filter.String())
	text := ""
	if i < len(f.texts) {
		text = f.texts[i]
	}
	return ingest.PromFilterResult{Text: text, TotalSeries: 1, MatchedSeries: 1}, nil
}

// TestRunObsQuery_BaselineFilteredProm — prom_query filter + baseline: oba ťahy
// idú filtrovanou cestou s rovnakým regexpom, hlavička je meraná.
func TestRunObsQuery_BaselineFilteredProm(t *testing.T) {
	const labels = "__name__=x_total,job=api"
	cur := strings.Join([]string{
		"2026-11-08T10:00:00Z | 0 | " + labels,
		"2026-11-08T10:01:00Z | 60 | " + labels,
		"2026-11-08T10:02:00Z | 150 | " + labels,
		"2026-11-08T10:03:00Z | 210 | " + labels,
	}, "\n")
	base := strings.Join([]string{
		"2026-11-08T09:00:00Z | 0 | " + labels,
		"2026-11-08T09:01:00Z | 1 | " + labels,
		"2026-11-08T09:02:00Z | 2 | " + labels,
		"2026-11-08T09:03:00Z | 3 | " + labels,
	}, "\n")
	client := &filterCapableClient{texts: []string{cur, base}}
	r := &mcpToolsRunner{}
	out, err := r.runObsQuery(context.Background(), client, toolPromQuery, map[string]any{
		"query": "x_total", "filter": "job=api", "baseline": "1h",
	})
	if err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if len(client.calls) != 2 {
		t.Fatalf("calls = %d, čakám 2 (aktuálne + baseline)", len(client.calls))
	}
	if client.filters[0] != "job=api" || client.filters[1] != "job=api" {
		t.Fatalf("filtre = %v, čakám rovnaký regexp v oboch ťahoch", client.filters)
	}
	if !strings.HasPrefix(out, "baseline: ") || !strings.Contains(out, "verdict_hint=COUNTER") {
		t.Fatalf("hlavička nie je meraná: %q", out)
	}
	if !client.calls[1].from.Equal(client.calls[0].from.Add(-time.Hour)) {
		t.Fatalf("druhé okno nie je posunuté o hodinu")
	}
}

// TestRunObsQuery_BaselineSecondCallURLShiftProm — httptest dôkaz dvoch
// query_range ťahov: druhý je [from-d, to-d], query aj limit zachované, žiadny
// `offset` parameter (Prom ho nepozná).
func TestRunObsQuery_BaselineSecondCallURLShiftProm(t *testing.T) {
	var mu sync.Mutex
	var ranges []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query_range":
			mu.Lock()
			ranges = append(ranges, r.URL.Query())
			mu.Unlock()
			_, _ = w.Write([]byte(promMatrixBody("http_requests_total", 3)))
		case "/api/v1/metadata":
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := ingest.NewPromQueryClient(srv.URL, srv.Client())
	r := &mcpToolsRunner{}
	if _, err := r.runObsQuery(context.Background(), client, toolPromQuery, map[string]any{
		"query": "http_requests_total", "baseline": "1h",
	}); err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if len(ranges) != 2 {
		t.Fatalf("query_range volania = %d, čakám 2", len(ranges))
	}
	start0, _ := strconv.ParseInt(ranges[0].Get("start"), 10, 64)
	end0, _ := strconv.ParseInt(ranges[0].Get("end"), 10, 64)
	start1, _ := strconv.ParseInt(ranges[1].Get("start"), 10, 64)
	end1, _ := strconv.ParseInt(ranges[1].Get("end"), 10, 64)
	if start1 != start0-3600 || end1 != end0-3600 {
		t.Fatalf("druhé okno start/end = %d/%d, čakám %d/%d", start1, end1, start0-3600, end0-3600)
	}
	for i, q := range ranges {
		if q.Get("query") != "http_requests_total" || q.Get("step") == "" {
			t.Fatalf("volanie %d stratilo query/step: %v", i, q)
		}
		if _, has := q["offset"]; has {
			t.Fatalf("volanie %d posiela offset (Prom query_range ho nepodporuje)", i)
		}
	}
}

// TestRunObsQuery_BaselineSecondCallURLShiftLoki — Loki vetva: dva ťahy,
// absolútne start/end posunuté o -d (ns), žiadny `offset` parameter.
func TestRunObsQuery_BaselineSecondCallURLShiftLoki(t *testing.T) {
	var mu sync.Mutex
	var ranges []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loki/api/v1/query_range":
			mu.Lock()
			ranges = append(ranges, r.URL.Query())
			mu.Unlock()
			_, _ = w.Write([]byte(lokiRangeBody(3)))
		case "/loki/api/v1/labels", "/loki/api/v1/label/service_name/values":
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := ingest.NewLokiQueryClient(srv.URL, srv.Client())
	r := &mcpToolsRunner{}
	if _, err := r.runObsQuery(context.Background(), client, toolLokiQuery, map[string]any{
		"query": `{service_name="svc-a"}`, "baseline": "1h",
	}); err != nil {
		t.Fatalf("runObsQuery: %v", err)
	}
	if len(ranges) != 2 {
		t.Fatalf("query_range volania = %d, čakám 2", len(ranges))
	}
	start0, _ := strconv.ParseInt(ranges[0].Get("start"), 10, 64)
	end0, _ := strconv.ParseInt(ranges[0].Get("end"), 10, 64)
	start1, _ := strconv.ParseInt(ranges[1].Get("start"), 10, 64)
	end1, _ := strconv.ParseInt(ranges[1].Get("end"), 10, 64)
	const shift = int64(time.Hour)
	if start1 != start0-shift || end1 != end0-shift {
		t.Fatalf("druhé okno start/end = %d/%d, čakám %d/%d", start1, end1, start0-shift, end0-shift)
	}
	for i, q := range ranges {
		if _, has := q["offset"]; has {
			t.Fatalf("volanie %d posiela offset (LogQL query_range ho nepodporuje)", i)
		}
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: TestRunObsQuery_NoBaselineByteParity → TestRunObsQuery_NoBaselineDefaultOn — prázdny/jednobodový tvar už nie je verbatim (auto merané porovnanie), viacbodový ostáva verbatim; vedomá zmena správania podľa #274 Zadanie 3)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
