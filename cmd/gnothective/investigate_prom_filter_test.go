package main

// (review finding D5): prom_query filter + citovateľná absence forma.
// Filter = regexp nad textovou reprezentáciou série (formatPromLabels, k=v).
// Nula zhôd → deterministická veta "query <X> returned <N> series, none
// matched filter <Y>" v house envelope tvare; N = série PRED filtrom.
// Offline httptest fake Prom (žiadna sieť).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// promSeriesFixture — matrix odpoveď s apiN sériami job=api a dbN sériami
// job=db (každá jedna vzorka) — spolu apiN+dbN sérií.
func promSeriesFixture(apiN, dbN int) string {
	series := make([]string, 0, apiN+dbN)
	for i := 0; i < apiN+dbN; i++ {
		job := "api"
		if i >= apiN {
			job = "db"
		}
		series = append(series, fmt.Sprintf(
			`{"metric":{"__name__":"up","job":%q,"instance":"i-%03d"},"values":[[1725290478,"1"]]}`,
			job, i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[%s]}}`,
		strings.Join(series, ","))
}

// promFilterServer — fake Prom server s fixtúrou apiN+dbN sérií; /api/v1/metadata
// (P-1) vracia prázdnu data mapu = neznáma menina → help
// "(unavailable)" riadok na taili (metadata nikdy nezhodí query).
func promFilterServer(t *testing.T, apiN, dbN int) *httptest.Server {
	t.Helper()
	body := promSeriesFixture(apiN, dbN)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/metadata" {
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
			return
		}
		if r.URL.Path != "/api/v1/query_range" {
			t.Errorf("path = %q, očakávam /api/v1/query_range", r.URL.Path)
		}
		_, _ = w.Write([]byte(body))
	}))
}

// TestPromQueryFilter_NoMatchCitableAbsence — AK-5 replay (1): 150 sérií,
// filter nematchuje nič → presná veta s verbatim query + filter + N=150,
// citovateľná obálka (nie holé prázdno), Record ju uloží VERBATIM.
func TestPromQueryFilter_NoMatchCitableAbsence(t *testing.T) {
	srv := promFilterServer(t, 100, 50)
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-prom-filter-none",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	const filter = `status_code="500"`
	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "filter": filter})
	if err != nil {
		t.Fatalf("prom_query filter error: %v", err)
	}
	// STAGE C: prázdny filter výsledok spúšťa AUTOMATICKÉ merané
	// porovnanie s default oknom 6h (filter sa zachováva); kontrolné okno je
	// prázdne → meraný tail hint namiesto pôvodného nudge riadku.
	const base = `query up returned 150 series, none matched filter status_code="500"`
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	if !strings.HasPrefix(env.Text, base+"\n") {
		t.Fatalf("text obálky = %q, čakám prefix %q", env.Text, base)
	}
	if !strings.Contains(env.Text, "\nmetric help: up: (unavailable)") {
		t.Fatalf("text obálky nemá metric help riadok: %q", env.Text)
	}
	if !strings.Contains(env.Text, citation.HintLinePrefix+"baseline no samples ") {
		t.Fatalf("chýba meraný tail hint auto-porovnania: %q", env.Text)
	}
	if strings.Contains(out, baselineNudgeLinePin) {
		t.Fatalf("nudge sa nesmie skladať pri auto-porovnaní: %q", out)
	}
	want := out
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatal("absence forma musí byť citovateľná (IsCitableEmpty)")
	}
	// Storage choke point: verbatim (kanonický stamp by zahodil bázu).
	stored, serr := jsonbSafeEvidence([]byte(out))
	if serr != nil {
		t.Fatalf("jsonbSafeEvidence: %v", serr)
	}
	if string(stored) != want {
		t.Fatalf("stored = %q, want verbatim %q", stored, want)
	}
	repo := &fakeEvidenceRepo{}
	rec := newEvidenceRecorder(repo, nil, store.NewID().String(), nilLogger())
	if _, err := rec.Record(context.Background(), toolPromQuery, "up", time.Now(), []byte(out)); err != nil {
		t.Fatalf("Record: %v", err)
	}
	hintFree := citableEmptyEnvelope(base + "\nmetric help: up: (unavailable)")
	if got := repo.last; got == nil || string(got.RawResult) != want {
		t.Fatalf("RawResult = %v, want verbatim formu", got)
	} else if got.ResultHash != hexSum([]byte(hintFree)) {
		t.Fatalf("result_hash = %s, očakávam hash hint-free formy %s", got.ResultHash, hexSum([]byte(hintFree)))
	}
}

// TestPromQueryFilter_SubsetOnlyMatchingSeries — AK-5 replay (2): filter
// job=api → len zhodné série (žiadna job=db vzorka), bez obálky.
func TestPromQueryFilter_SubsetOnlyMatchingSeries(t *testing.T) {
	srv := promFilterServer(t, 100, 50)
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-prom-filter-subset",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "filter": "job=api", "limit": 500})
	if err != nil {
		t.Fatalf("prom_query filter error: %v", err)
	}
	if strings.Contains(out, `"empty":true`) {
		t.Fatalf("subset výsledok nesmie byť absence obálka:\n%s", out)
	}
	if strings.Contains(out, "job=db") {
		t.Fatalf("výstup obsahuje nematchujúcu sériu job=db:\n%s", out)
	}
	// 100 sériových riadkov + 1 TAIL help riadok (P-1).
	lines := strings.Split(out, "\n")
	if len(lines) != 101 {
		t.Fatalf("riadkov = %d, očakávam 101 (100 sérií + help)", len(lines))
	}
	for _, ln := range lines[:100] {
		if !strings.Contains(ln, "job=api") {
			t.Fatalf("riadok bez job=api: %q", ln)
		}
	}
	if !strings.HasPrefix(lines[100], "metric help: up: ") {
		t.Fatalf("posledný riadok = %q, očakávam metric help na taili", lines[100])
	}
}

// TestPromQueryFilter_NoFilterRegression — AK-5 replay (3): bez filtra sa
// správanie nemení (plný bounded render, žiadna obálka).
func TestPromQueryFilter_NoFilterRegression(t *testing.T) {
	srv := promFilterServer(t, 100, 50)
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-prom-nofilter",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "limit": 500})
	if err != nil {
		t.Fatalf("prom_query error: %v", err)
	}
	if strings.Contains(out, `"empty":true`) {
		t.Fatalf("bez filtra nesmie vzniknúť obálka:\n%s", out)
	}
	if strings.HasPrefix(out, "[limit:") {
		t.Fatalf("limit 500 > 150 nesmie orezať:\n%s", out)
	}
	// 150 sériových riadkov + 1 TAIL help riadok (P-1).
	if lines := strings.Split(out, "\n"); len(lines) != 151 {
		t.Fatalf("riadkov = %d, očakávam 151 (150 sérií + help)", len(lines))
	}
}

// TestPromQueryFilter_InvalidRegexpError — AK-5 replay (4): neplatný regexp
// = honest hard error menujúci filter (nikdy tiché prázdno).
func TestPromQueryFilter_InvalidRegexpError(t *testing.T) {
	srv := promFilterServer(t, 1, 0)
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-prom-filter-bad",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	_, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "filter": "["})
	if err == nil {
		t.Fatal("neplatný regexp musí vrátiť chybu")
	}
	if !strings.Contains(err.Error(), "filter") || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("err = %v, očakávam menovanie filtra + regexp problém", err)
	}
}

// TestPromQueryFilter_AbsenceFormIsCitableEnvelope — AK-5 replay (5): forma
// spĺňa IsCitableEmpty (≥1 token) a má house envelope tvar {"text":...,
// "empty":true} → absenceOverride ju môže použiť ako bázu (rovnaký kontrakt
// ako loki/prom zero-row formy).
func TestPromQueryFilter_AbsenceFormIsCitableEnvelope(t *testing.T) {
	form := promAbsenceCitableForm("rate(http_requests_total[5m]) > 0", 42, `job="missing"`)
	const want = `{"text":"query rate(http_requests_total[5m]) > 0 returned 42 series, none matched filter job=\"missing\"","empty":true}`
	if form != want {
		t.Fatalf("form = %q\nwant  %q", form, want)
	}
	if !citation.IsCitableEmpty([]byte(form)) {
		t.Fatal("forma musí spĺňať IsCitableEmpty")
	}
	if got, err := jsonbSafeEvidence([]byte(form)); err != nil || string(got) != form {
		t.Fatalf("jsonbSafeEvidence = %q, %v — want verbatim", got, err)
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: TestPromQueryFilter_NoMatchCitableAbsence — prázdny filter výsledok spúšťa auto-porovnanie (filter zachovaný), obálka nesie meraný tail hint namiesto nudge; RawResult verbatim, hash hint-free)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
