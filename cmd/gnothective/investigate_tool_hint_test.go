package main

// D3/D4 (review finding) testy: zabbix prázdny výsledok = citovateľná
// obálka s PRÁVE JEDNÝM hint riadkom; hint blok je deterministický, bounded
// (≤600 B blok, ≤1200 B text, try ≤200 B, ≤3 kandidáti, ≤4 kľúče × 3
// príklady), NIKDY na isError cestách ani bez klienta, NIKDY nový JSON kľúč
// (IsCitableEmpty musí prejsť) a NIKDY nevstupuje do result_hash.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// hintTestHelpLine — `label help:` riadok presne v tvare buildObsHelpBlock.
func hintTestHelpLine(key string, values ...string) string {
	return "\n" + labelHelpLinePrefix + key + ": " + hintAtoiString(len(values)) +
		" values, e.g. " + strings.Join(values, hintExampleSep)
}

// hintAtoiString — int → decimal bez fmt importu v testoch (S1192: žiadne
// opakované "%d" literály).
func hintAtoiString(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// TestHintRenderDeterministic — dva rendery rovnakého plánu sú bajtovo
// identické a každý riadok nesie hint: prefix.
func TestHintRenderDeterministic(t *testing.T) {
	plan := emptyHintPlan{
		cause:      hintCauseBadLabelValue,
		labels:     []hintLabel{{key: "job", values: []string{"api", "web"}, total: 2, complete: true}},
		didYouMean: []hintCandidate{{name: "api", bucket: hintBucketPrefix, total: 2}, {name: "web", bucket: hintBucketEdit1, total: 1}},
		window:     hintNoDataWindowText,
		try:        `up{job="api"}`,
	}
	first := renderHintBlock(plan, `up{job="apii"}`)
	second := renderHintBlock(plan, `up{job="apii"}`)
	if first != second {
		t.Fatalf("hint blok nie je deterministický:\n1: %q\n2: %q", first, second)
	}
	if !strings.HasPrefix(first, "\n"+citation.HintLinePrefix) {
		t.Fatalf("hint blok nemá tail prefix: %q", first)
	}
	for _, line := range strings.Split(strings.TrimPrefix(first, "\n"), "\n") {
		if !strings.HasPrefix(line, citation.HintLinePrefix) {
			t.Fatalf("riadok bez hint prefixu: %q", line)
		}
	}
	// deterministické poradie kandidátov: total desc → meno asc.
	if !strings.Contains(first, hintDidYouMeanPrefix+"api (prefix), web (edit1)") {
		t.Fatalf("kandidáti nie sú v deterministickom poradí: %q", first)
	}
}

// TestHintEnvelopeStaysCitableEmpty — hint ide VÝHRADNE dovnútra textu;
// obálka ostáva 2-kľúčová a IsCitableEmpty ju prijme.
func TestHintEnvelopeStaysCitableEmpty(t *testing.T) {
	hint := renderHintBlock(emptyHintPlan{cause: hintCauseNoDataWindow, window: hintNoDataWindowText}, `up{job="api"}`)
	out := citableEmptyEnvelope(citation.AbsencePromZeroSeriesPrefix + `up{job="api"}` + hint + hintTestHelpLine("job", "api"))
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("obálka s hintom nie je citovateľná:\n%s", out)
	}
	if !citation.IsEmptyEvidence([]byte(out)) {
		t.Fatalf("obálka s hintom nie je prázdna evidence:\n%s", out)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	if len(env) != 2 {
		t.Fatalf("obálka má %d kľúčov, očakávam presne 2 (text+empty): %v", len(env), env)
	}
	if !strings.Contains(env["text"].(string), citation.HintLinePrefix) {
		t.Fatal("hint nie je vnútri textu")
	}
}

// TestHintAbsentOnErrorPaths — isError cesty (HTTP 500, JSON-RPC error,
// timeout) NIKDY nenesú hint (handler vráti chybu skôr, než sa hint skladá).
func TestHintAbsentOnErrorPaths(t *testing.T) {
	t.Run("obs 5xx", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"status":"error","error":"boom"}`))
		}))
		t.Cleanup(srv.Close)
		r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-hint-obs-err",
			promObs: ingest.NewPromQueryClient(srv.URL, nil)}
		out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": `up{job="api"}`})
		if err == nil {
			t.Fatalf("5xx musí vrátiť chybu, out=%q", out)
		}
		if strings.Contains(out, citation.HintLinePrefix) {
			t.Fatalf("isError cesta nesie hint: %q", out)
		}
	})
	t.Run("zabbix JSON-RPC error", func(t *testing.T) {
		z := newZabbixTestStub(t)
		z.problemErr = `{"code":-32500,"message":"Application error.","data":"boom"}`
		r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-hint-zbx-err",
			zabbixObs: ingest.NewZabbixClient(z.srv.URL, "u", "p", "", nil)}
		out, err := r.Run(context.Background(), toolZabbixApi, map[string]any{})
		if err == nil {
			t.Fatalf("JSON-RPC error musí vrátiť chybu, out=%q", out)
		}
		if strings.Contains(out, citation.HintLinePrefix) {
			t.Fatalf("isError cesta nesie hint: %q", out)
		}
	})
	t.Run("obs timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-hint-obs-timeout",
			promObs: ingest.NewPromQueryClient(srv.URL, nil)}
		out, err := r.Run(ctx, toolPromQuery, map[string]any{"query": `up{job="api"}`})
		if err == nil {
			t.Fatalf("timeout musí vrátiť chybu, out=%q", out)
		}
		if strings.Contains(out, citation.HintLinePrefix) {
			t.Fatalf("timeout cesta nesie hint: %q", out)
		}
	})
}

// TestHintEnvGatedWithoutClient — env-gated nástroj bez klienta nemá odkiaľ
// získať výsledok (nil-seam honest error) → žiadny hint.
func TestHintEnvGatedWithoutClient(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-hint-noclient"}
	out, err := r.Run(context.Background(), toolZabbixApi, map[string]any{})
	if err == nil {
		t.Fatalf("nil klient musí vrátiť honest error, out=%q", out)
	}
	if strings.Contains(out, citation.HintLinePrefix) {
		t.Fatalf("bez klienta vznikol hint: %q", out)
	}
}

// TestHintCaps — maximalistický plán: blok ≤600 B, text ≤1200 B, try ≤200 B,
// ≤3 kandidáti, ≤4 label kľúče × 3 príklady.
func TestHintCaps(t *testing.T) {
	long := strings.Repeat("v", 60)
	labels := make([]hintLabel, 0, 8)
	for i := 0; i < 8; i++ {
		labels = append(labels, hintLabel{
			key:      "key" + hintAtoiString(i),
			values:   []string{long + "a", long + "b", long + "c", long + "d", long + "e"},
			total:    5,
			complete: false,
		})
	}
	cands := make([]hintCandidate, 0, 10)
	for i := 0; i < 10; i++ {
		cands = append(cands, hintCandidate{name: long + hintAtoiString(i), bucket: hintBucketPrefix, total: i})
	}
	block := renderHintBlock(emptyHintPlan{
		cause:      hintCauseBadLabelValue,
		labels:     labels,
		didYouMean: cands,
		window:     hintNoDataWindowText,
		try:        strings.Repeat("q", 1000),
	}, strings.Repeat("t", 5000))
	if len(block) > hintBlockMaxBytes {
		t.Fatalf("hint blok %d B > strop %d B", len(block), hintBlockMaxBytes)
	}
	help := strings.Repeat("h", obsHelpBlockMaxBytes)
	if len(block)+len(help) > hintTotalMaxBytes {
		t.Fatalf("text hint+help %d B > tvrdý strop %d B", len(block)+len(help), hintTotalMaxBytes)
	}
	var sawTry bool
	for _, line := range strings.Split(strings.TrimPrefix(block, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, hintTryPrefix):
			sawTry = true
			if len(strings.TrimPrefix(line, hintTryPrefix)) > hintTryMaxBytes {
				t.Fatalf("try riadok %d B > strop %d B", len(line), hintTryMaxBytes)
			}
		case strings.HasPrefix(line, hintDidYouMeanPrefix):
			if got := len(strings.Split(strings.TrimPrefix(line, hintDidYouMeanPrefix), hintExampleSep)); got > hintMaxCandidates {
				t.Fatalf("kandidátov %d > strop %d", got, hintMaxCandidates)
			}
		case strings.HasPrefix(line, hintLabelsPrefix):
			parts := strings.Split(strings.TrimPrefix(line, hintLabelsPrefix), hintLabelSep)
			if len(parts) > hintMaxLabelKeys {
				t.Fatalf("label kľúčov %d > strop %d", len(parts), hintMaxLabelKeys)
			}
			for _, p := range parts {
				vals := strings.Split(strings.SplitN(p, hintKeyValueSep, 2)[1], hintExampleSep)
				if len(vals) > hintMaxLabelExamples {
					t.Fatalf("príkladov %d > strop %d", len(vals), hintMaxLabelExamples)
				}
			}
		}
	}
	if sawTry && len(block) > hintBlockMaxBytes {
		t.Fatal("try riadok prekročil blokový strop")
	}
}

// TestHintCauseCoverage — jeden test na každú hodnotu uzavretého cause enumu.
func TestHintCauseCoverage(t *testing.T) {
	help := hintTestHelpLine("job", "api")
	cases := []struct {
		name    string
		signals emptyHintSignals
		want    hintCause
		ok      bool
	}{
		{
			name:    "unknown_target",
			signals: emptyHintSignals{Tool: toolPromQuery, Query: `up{job="api"}`, TargetUnknown: true},
			want:    hintCauseUnknownTarget,
			ok:      true,
		},
		{
			name:    "bad_label_value",
			signals: emptyHintSignals{Tool: toolPromQuery, Query: `up{job="apii"}`, Help: help},
			want:    hintCauseBadLabelValue,
			ok:      true,
		},
		{
			name:    "no_data_window",
			signals: emptyHintSignals{Tool: toolPromQuery, Query: `up{job="api"}`, Help: help},
			want:    hintCauseNoDataWindow,
			ok:      true,
		},
		{
			name:    "no_label_match",
			signals: emptyHintSignals{Tool: toolPromQuery, Query: `up{pod="p1",job="api"}`, Help: help},
			want:    hintCauseNoLabelMatch,
			ok:      true,
		},
		{
			name:    "unsupported_query",
			signals: emptyHintSignals{Tool: toolPromQuery, Query: `up{job="api"} |= "boom"`, Unsupported: true},
			want:    hintCauseUnsupportedQuery,
			ok:      true,
		},
	}
	wantCauses := map[hintCause]bool{
		hintCauseUnknownTarget: true, hintCauseBadLabelValue: true,
		hintCauseNoDataWindow: true, hintCauseNoLabelMatch: true, hintCauseUnsupportedQuery: true,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := planEmptyHint(tc.signals)
			if ok != tc.ok {
				t.Fatalf("ok = %v, čakám %v", ok, tc.ok)
			}
			if plan.cause != tc.want {
				t.Fatalf("cause = %q, čakám %q", plan.cause, tc.want)
			}
			if !wantCauses[tc.want] {
				t.Fatalf("%q nie je v uzavretom cause enume", tc.want)
			}
			block := renderHintBlock(plan, tc.signals.Query)
			if !strings.Contains(block, "cause="+string(tc.want)) {
				t.Fatalf("blok nemá cause=%s: %q", tc.want, block)
			}
		})
	}
}

// TestHintNoDiscoveryNoHint — bez discovery dát (žiadny selector alebo prázdny
// help blok) sa hint NEskladá — existujúce prázdne formy ostávajú Δ=0.
func TestHintNoDiscoveryNoHint(t *testing.T) {
	for _, tc := range []emptyHintSignals{
		{Tool: toolPromQuery, Query: "up"},
		{Tool: toolPromQuery, Query: `up{job="api"}`},
		{Tool: toolLokiQuery, Query: `{app="x"}`},
	} {
		if plan, ok := planEmptyHint(tc); ok || plan.cause != "" {
			t.Fatalf("bez discovery dát vznikol hint (ok=%v cause=%q)", ok, plan.cause)
		}
	}
}

// TestObsEmptyCarriesHint — prázdny prom_query so selectorom nesie hint blok
// PRED `label help:` (label help ostáva posledný riadok); determinizmus dvoch
// behov nad tým istým fake stavom.
func TestObsEmptyCarriesHint(t *testing.T) {
	s := newPromDiscoveryServer(t)
	query := `http_requests_total{job="api"}`
	first, err := d1Runner(s).Run(context.Background(), toolPromQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	if !citation.IsCitableEmpty([]byte(first)) {
		t.Fatalf("výstup nie je citovateľná prázdna obálka:\n%s", first)
	}
	if !strings.Contains(first, citation.HintLinePrefix+"empty — cause="+string(hintCauseNoDataWindow)) {
		t.Fatalf("chýba hint cause riadok:\n%s", first)
	}
	if !strings.Contains(first, hintWindowPrefix) {
		t.Fatalf("chýba window riadok:\n%s", first)
	}
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(first), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	text := strings.TrimRight(env.Text, "\n")
	lines := strings.Split(text, "\n")
	// STAGE C: automatické merané porovnanie pridáva na koniec
	// meraný outcome hint (`hint: baseline no samples …`) — rovnaké poradie
	// ako explicitný baseline opt-in od #269 (outcome hint za help blokom).
	// `label help:` tak ostáva posledným DISCOVERY riadkom.
	if last := lines[len(lines)-1]; strings.HasPrefix(last, citation.HintLinePrefix+"baseline ") {
		lines = lines[:len(lines)-1]
	} else {
		t.Fatalf("chýba meraný baseline tail hint (default-on): %q", last)
	}
	if got := lines[len(lines)-1]; !strings.HasPrefix(got, labelHelpLinePrefix) {
		t.Fatalf("label help nie je posledný discovery riadok textu (posledný = %q)", got)
	}
	second, err := d1Runner(s).Run(context.Background(), toolPromQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("prom_query (2): %v", err)
	}
	if first != second {
		t.Fatalf("hint blok nie je deterministický:\n1: %s\n2: %s", first, second)
	}
}

// TestObsEmptyHintDidYouMean — preklep v hodnote labelu → did_you_mean
// s bucketom + JEDEN opravený dotaz v try riadku.
func TestObsEmptyHintDidYouMean(t *testing.T) {
	s := newPromDiscoveryServer(t)
	out, err := d1Runner(s).Run(context.Background(), toolPromQuery, map[string]any{"query": `up{job="apii"}`})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	if !strings.Contains(out, citation.HintLinePrefix+"empty — cause="+string(hintCauseBadLabelValue)) {
		t.Fatalf("chýba cause=bad_label_value:\n%s", out)
	}
	if !strings.Contains(out, hintDidYouMeanPrefix+"api (prefix)") {
		t.Fatalf("chýba did_you_mean s bucketom:\n%s", out)
	}
	if !strings.Contains(env.Text, hintTryPrefix+`up{job="api"}`) {
		t.Fatalf("chýba jediný opravený dotaz:\n%s", env.Text)
	}
	if strings.Count(env.Text, citation.HintLinePrefix+"try: ") != 1 {
		t.Fatalf("try riadkov musí byť práve 1:\n%s", env.Text)
	}
}

// TestZabbixEmptyCarriesHintEnvelope — D3: prázdny zabbix výsledok = rovnaká
// citovateľná obálka ako citableEmptyEnvelope + PRÁVE JEDEN hint riadok.
func TestZabbixEmptyCarriesHintEnvelope(t *testing.T) {
	z := newZabbixTestStub(t) // default result `[]`
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-d3",
		zabbixObs: ingest.NewZabbixClient(z.srv.URL, "u", "p", "", nil)}

	out, err := r.Run(context.Background(), toolZabbixApi, map[string]any{})
	if err != nil {
		t.Fatalf("zabbix_api: %v", err)
	}
	if want := citableEmptyEnvelope(zabbixEmptyHint(zabbixMethodProblemGet)); out != want {
		t.Fatalf("zabbix prázdny výsledok = %q\nwant %q", out, want)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("zabbix obálka nie je citovateľná:\n%s", out)
	}
	var env citableEmptyPayload
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("obálka sa nedá parsovať: %v", err)
	}
	if !env.Empty {
		t.Fatal("obálka nemá empty=true")
	}
	lines := strings.Split(env.Text, "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], citation.HintLinePrefix) {
		t.Fatalf("očakávam práve jeden hint riadok, got %d: %q", len(lines), env.Text)
	}
	if !strings.Contains(env.Text, "cause="+string(hintCauseNoDataWindow)) {
		t.Fatalf("hint nemá cause=no_data_window: %q", env.Text)
	}
}

// hintTestUUID — platné investigation UUID pre Record testy.
func hintTestUUID(t *testing.T) string {
	t.Helper()
	return store.NewID().String()
}

// TestHintResultHashExcludesHint — ten istý prázdny výsledok s hintom aj bez
// neho má IDENTICKÝ result_hash; uložený raw_result hint zachová (dôkaz pre
// agenta), len odtlačok je hint-free.
func TestHintResultHashExcludesHint(t *testing.T) {
	base := citation.AbsencePromZeroSeriesPrefix + `up{job="api"}`
	without := citableEmptyEnvelope(base)
	with := citableEmptyEnvelope(base + renderHintBlock(emptyHintPlan{
		cause:  hintCauseNoDataWindow,
		labels: []hintLabel{{key: "job", values: []string{"api"}, total: 1, complete: true}},
		window: hintNoDataWindowText,
	}, `up{job="api"}`))

	hashOf := func(t *testing.T, payload string) (string, string) {
		t.Helper()
		repo := &fakeEvidenceRepo{}
		rec := newEvidenceRecorder(repo, nil, hintTestUUID(t), nilLogger())
		if _, err := rec.Record(context.Background(), toolPromQuery, `up{job="api"}`, time.Now(), []byte(payload)); err != nil {
			t.Fatalf("Record: %v", err)
		}
		if repo.last == nil {
			t.Fatal("Record neuložil evidence riadok")
		}
		return repo.last.ResultHash, string(repo.last.RawResult)
	}
	hashWithout, storedWithout := hashOf(t, without)
	hashWith, storedWith := hashOf(t, with)
	if hashWith != hashWithout {
		t.Fatalf("result_hash sa líši podľa hintu: s hintom %s, bez %s", hashWith, hashWithout)
	}
	if want := agentloop.HashEvidence([]byte(without)); hashWith != want {
		t.Fatalf("result_hash = %s, očakávam hash hint-free payloadu %s", hashWith, want)
	}
	if storedWith != with || storedWithout != without {
		t.Fatal("uložený raw_result sa nesmie meniť (hint ostáva verbatim)")
	}
}

// TestZabbixEmptyHintOtherMethod — iná metóda než problem.get nesie vlastný
// deterministický hint riadok (menuje metódu, žiadny problem.get text).
func TestZabbixEmptyHintOtherMethod(t *testing.T) {
	line := zabbixEmptyHint("host.get")
	if !strings.HasPrefix(line, citation.HintLinePrefix) {
		t.Fatalf("hint nemá prefix: %q", line)
	}
	if !strings.Contains(line, "host.get") || strings.Contains(line, zabbixMethodProblemGet) {
		t.Fatalf("hint neopisuje metódu host.get: %q", line)
	}
	if !strings.Contains(line, "cause="+string(hintCauseNoDataWindow)) {
		t.Fatalf("hint nemá cause: %q", line)
	}
}

// TestHintUnsupportedSignals — syntaktické signály unsupported_query.
func TestHintUnsupportedSignals(t *testing.T) {
	if !hintUnsupportedQuery(toolPromQuery, `up{job="api"} |= "boom"`) {
		t.Fatal("prom query s LogQL pipe nemá unsupported signál")
	}
	if !hintUnsupportedQuery(toolLokiQuery, `count by (pod) (rate({app="x"}[5m]))`) {
		t.Fatal("loki query s PromQL count by nemá unsupported signál")
	}
	if hintUnsupportedQuery(toolPromQuery, `up{job="api"}`) || hintUnsupportedQuery(toolLokiQuery, `{app="x"}`) {
		t.Fatal("platné query nesmú mať unsupported signál")
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (STAGE C: TestObsEmptyCarriesHint — meraný baseline outcome hint je posledný riadok (rovnaké poradie ako explicitný baseline od #269), label help ostáva posledný discovery riadok)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
