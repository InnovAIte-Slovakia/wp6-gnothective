package main

// (review finding D4): tail-keep orezanie obs toolov → Material.Truncated
// + agent-viditeľný elision marker. Dôkaz: fake Prom/Loki httptest servery
// (žiadna sieť) → reálny mcpToolsRunner beh → uložený raw_result → material()
// (rovnaká cesta ako citation gate). review finding D2 (S5): loki/prom
// UKLADAJÚ PLNÝ dôkaz (handler posiela render limit 0) — marker sa v stored
// raw_result už neobjaví; hlavička ostáva jediná provenance orezania pre
// bounded vetvu (prompt reuse), ktorú pinuje TestObsBoundedRender_TruncatedProvenance.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// promSamples — Prom matrix odpoveď s n vzorkami jednej série.
func promSamples(n int) string {
	vals := make([]string, 0, n)
	for i := 0; i < n; i++ {
		vals = append(vals, fmt.Sprintf(`[%d,"%d"]`, 1725290478+int64(i)*60, i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// lokiSamples — Loki streams odpoveď s n [ts, line] pármi jedného streamu.
func lokiSamples(n int) string {
	vals := make([]string, 0, n)
	for i := 0; i < n; i++ {
		vals = append(vals, fmt.Sprintf(`["%d","line-%d"]`, int64(1725290478900000000)+int64(i), i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{"service_name":"orbit-agent"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// fakeObsServer — httptest server pre konkrétnu query_range cestu; metadata
// endpoint (P-1) vracia prázdnu data mapu → help "(unavailable)"
// riadok na taili (nemení truncation geometriu nad ním).
func fakeObsServer(t *testing.T, path, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/metadata" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
			return
		}
		if r.URL.Path == "/loki/api/v1/labels" {
			// P-1 residual item 4: label help fetch — prázdny tenant
			// (žiadny `label help:` riadok; geometria orezania nad ním sa nemení).
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
			return
		}
		if r.URL.Path != path {
			t.Errorf("path = %q, očakávam %q", r.URL.Path, path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

// materialTruncated — materializácia dôkazu TOU ISTOU cestou ako citation
// gate (evidenceStoreView.material).
func materialTruncated(tool, query string, raw []byte) bool {
	return (evidenceStoreView{}).material(store.Evidence{
		Tool: tool, Query: query, RawResult: raw,
	}).Truncated
}

// TestObsStoredFullProm — review finding D2: >100 vzoriek pri limit arg 100
// → uložený dôkaz nesie VŠETKY vzorky (handler posiela render limit 0), žiadny
// elision marker; orezanie patrí prompt renderu (S8). Material.Truncated je
// preto false pre marker a true len z key-line geometrie (>50 riadkov) — nie
// z tail-keepu (nezávislé mechanizmy).
func TestObsStoredFullProm(t *testing.T) {
	const n = 101
	srv := fakeObsServer(t, "/api/v1/query_range", promSamples(n))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-full-prom",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "limit": 100})
	if err != nil {
		t.Fatalf("prom_query error: %v", err)
	}
	if textutil.TailKeepTruncated(out) || strings.Contains(out, textutil.TruncationFlagLinePrefix) {
		t.Fatalf("uložený dôkaz nesie marker orezania (dôkaz musí byť plný):\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	data := make([]string, 0, n)
	for _, ln := range lines {
		if strings.Contains(ln, " | ") {
			data = append(data, ln)
		}
	}
	if len(data) != n {
		t.Fatalf("uložených vzoriek = %d, chcelo sa %d (plný dôkaz; help blok sa nepočíta)", len(data), n)
	}
	if !strings.Contains(data[0], " | 0 | ") || !strings.Contains(data[n-1], " | 100 | ") {
		t.Fatalf("chýba prvá alebo posledná vzorka (dôkaz nie je plný):\n%s", out)
	}
	wrapped, merr := json.Marshal(map[string]string{"text": out})
	if merr != nil {
		t.Fatalf("envelope marshal: %v", merr)
	}
	if textutil.TailKeepTruncated(textutil.EnvelopeText(string(wrapped))) {
		t.Fatal("JSON obálka plného dôkazu nesie tail-keep hlavičku")
	}
}

// TestObsTailKeepProm_UnderLimitNotTruncated — AK-5 replay (2): bez orezania
// → žiadny marker, Material.Truncated=false. Fixture musí byť pod AJ tool
// limitom (100), AJ head-view stropom gate bázy (agentloop.DefaultLineTruncate
// = 50) — inak by Truncated=true pochádzal z key-line geometrie, nie z
// tail-keepu (nezávislé mechanizmy, obe majú byť pravdivé).
func TestObsTailKeepProm_UnderLimitNotTruncated(t *testing.T) {
	srv := fakeObsServer(t, "/api/v1/query_range", promSamples(10))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-notrunc-prom",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up", "limit": 100})
	if err != nil {
		t.Fatalf("prom_query error: %v", err)
	}
	if strings.HasPrefix(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("≤limit výstup nesmie mať elision marker:\n%s", out)
	}
	if materialTruncated(toolPromQuery, "up", []byte(out)) {
		t.Fatal("Material.Truncated=true pre neorezaný prom výstup")
	}
}

// TestObsStoredFullLoki — review finding D2: loki >100 riadkov pri limit arg
// 100 → uložený dôkaz nesie VŠETKY riadky, žiadny elision marker; orezanie
// patrí prompt renderu (S8).
func TestObsStoredFullLoki(t *testing.T) {
	const n = 101
	srv := fakeObsServer(t, "/loki/api/v1/query_range", lokiSamples(n))
	defer srv.Close()
	r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-full-loki",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	logql := `{service_name="orbit-agent"}`
	out, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": logql, "limit": 100})
	if err != nil {
		t.Fatalf("loki_query error: %v", err)
	}
	if textutil.TailKeepTruncated(out) || strings.Contains(out, textutil.TruncationFlagLinePrefix) {
		t.Fatalf("uložený dôkaz nesie marker orezania (dôkaz musí byť plný):\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	data := make([]string, 0, n)
	for _, ln := range lines {
		if strings.Contains(ln, " | ") {
			data = append(data, ln)
		}
	}
	if len(data) != n {
		t.Fatalf("uložených riadkov = %d, chcelo sa %d (plný dôkaz; help blok sa nepočíta)", len(data), n)
	}
	if !strings.Contains(data[0], "line-0") || !strings.Contains(data[n-1], "line-100") {
		t.Fatalf("chýba prvý alebo posledný riadok (dôkaz nie je plný):\n%s", out)
	}
}

// TestObsBoundedRender_TruncatedProvenance — bounded vetva (limit > 0, prompt
// reuse) stále nesie zmrazenú review finding hlavičku + JSON príznak, takže
// materializácia vie orezanie rozpoznať (Material.Truncated=true) — jediná
// provenance orezania je hlavička (orezané riadky sa do store nezapíšu).
func TestObsBoundedRender_TruncatedProvenance(t *testing.T) {
	srv := fakeObsServer(t, "/api/v1/query_range", promSamples(5))
	defer srv.Close()
	c := ingest.NewPromQueryClient(srv.URL, nil)

	now := time.Now()
	out, err := c.QueryRange(context.Background(), "up", now.Add(-time.Hour), now, 2)
	if err != nil {
		t.Fatalf("bounded QueryRange error: %v", err)
	}
	if !strings.HasPrefix(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("bounded vetva nemá elision marker:\n%s", out)
	}
	if !strings.Contains(out, textutil.TruncationFlagLinePrefix) || !strings.Contains(out, "3 najstarších orezaných") {
		t.Fatalf("bounded vetva nemá JSON príznak/počet orezaných:\n%s", out)
	}
	if !materialTruncated(toolPromQuery, "up", []byte(out)) {
		t.Fatal("Material.Truncated=false pre bounded prom render (provenance orezania sa stratila)")
	}
}

// TestMetricsBoundedRender_TruncatedFlag — AK-5 replay (5): S2 metrics bounded
// render (renderLiteLLMMetrics) ide do materializácie rovnakou cestou →
// >limit riadkov = marker + Material.Truncated=true; ≤limit = false.
func TestMetricsBoundedRender_TruncatedFlag(t *testing.T) {
	raw := "sample-a\nsample-b\nsample-c"
	bounded := renderLiteLLMMetrics(raw, 2)
	if !strings.HasPrefix(bounded, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("metrics bounded render bez markeru:\n%s", bounded)
	}
	if !materialTruncated(toolLiteLLMApi, "", []byte(bounded)) {
		t.Fatal("Material.Truncated=false pre orezaný metrics render")
	}
	full := renderLiteLLMMetrics(raw, 3)
	if strings.HasPrefix(full, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("≤limit metrics render nesmie mať marker:\n%s", full)
	}
	if materialTruncated(toolLiteLLMApi, "", []byte(full)) {
		t.Fatal("Material.Truncated=true pre neorezaný metrics render")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
