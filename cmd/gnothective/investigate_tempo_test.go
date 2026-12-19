package main

// requirement S2: tempo_trace/tempo_search handlery mcpToolsRunnera —
// routing (TraceByID/Search/Tags/TagValues), nil-seam honest error, arg
// kontrakt (traceID required; query required; limit default 100 clamp 1..500),
// tool_call event {tool, ok, investigation_id}. Offline (httptest fake Tempo,
// žiadna sieť).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// tempoHandlerTraceJSON — protojson trace (jeden batch, service.name=litellm,
// span postgres 4 ms) — live shape.
const tempoHandlerTraceJSON = `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"litellm"}}]},"scopeSpans":[{"spans":[{"name":"postgres","spanId":"aa","startTimeUnixNano":"1791920654860163072","endTimeUnixNano":"1791920654864163072","status":{"code":"STATUS_CODE_OK"}}]}]}]}`

// tempoHandlerSearchJSON — live shape search odpovede.
const tempoHandlerSearchJSON = `{"traces":[{"traceID":"aaa","rootServiceName":"frontend","rootTraceName":"/cart","startTimeUnixNano":"1634727903545000000","durationMs":611}],"metrics":{"inspectedTraces":3100}}`

// TestMCPToolsRunnerTempoTraceRoutes — tempo_trace → TempoClient.TraceByID
// (httptest fake Tempo; path + Accept: application/json) + tool_call event.
func TestMCPToolsRunnerTempoTraceRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/traces/abc123" {
			t.Fatalf("tempo path = %q, očakávam /api/traces/abc123", r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Fatalf("Accept = %q, očakávam application/json", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(tempoHandlerTraceJSON))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-tempo",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolTempoTrace, map[string]any{"traceID": "abc123"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "postgres") || !strings.Contains(result, "litellm") {
		t.Fatalf("result = %q, očakávam span summary", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre tempo_trace")
	}
	if e.kv["tool"] != toolTempoTrace || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-tempo" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-tempo", e.kv, toolTempoTrace)
	}
}

// TestMCPToolsRunnerTempoTraceNotFoundEmpty — 404 = neexistujúci trace =
// normálny prázdny výsledok, NIE chyba; ok=true. Od S-C
// (requirement, trieda V) sa nulový výstup serializuje ako citovateľná
// prázdna forma {"text":"0 spans for <traceID>","empty":true}.
func TestMCPToolsRunnerTempoTraceNotFoundEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-404",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolTempoTrace, map[string]any{"traceID": "deadbeef"})
	if err != nil {
		t.Fatalf("404 musí byť prázdny výsledok, nie chyba: %v", err)
	}
	const want = `{"text":"0 spans for deadbeef","empty":true}`
	if result != want {
		t.Fatalf("result = %q, očakávam citovateľnú formu %q", result, want)
	}
	if !citation.IsCitableEmpty([]byte(result)) {
		t.Fatal("forma musí byť citovateľná (IsCitableEmpty, S-C trieda V)")
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerTempoTraceArgs — traceID required non-empty; limit
// invalid → honest error menujúci key (pred akýmkoľvek HTTP callom).
func TestMCPToolsRunnerTempoTraceArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-args",
		tempoObs: ingest.NewTempoClient("http://127.0.0.1:1", nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing traceID", map[string]any{}, "traceID"},
		{"empty traceID", map[string]any{"traceID": "   "}, "traceID"},
		{"bad limit", map[string]any{"traceID": "abc", "limit": "abc"}, "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Run(context.Background(), toolTempoTrace, tc.args); err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), tc.want)
			}
		})
	}
}

// TestMCPToolsRunnerTempoSearchRoutes — tempo_search → Search (TraceQL query +
// limit param) + tool_call event.
func TestMCPToolsRunnerTempoSearchRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/search/tags" { // P-1: tag help fetch — žiadne tagy
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"scopes":[],"metrics":{}}`))
			return
		}
		if r.URL.Path != "/api/search" {
			t.Fatalf("tempo path = %q, očakávam /api/search", r.URL.Path)
		}
		if r.URL.Query().Get("query") == "" {
			t.Fatalf("search query param prázdny")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(tempoHandlerSearchJSON))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-search",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": "service.name=frontend && duration>1s"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "aaa") || !strings.Contains(result, "frontend") {
		t.Fatalf("result = %q, očakávam trace summary", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["tool"] != toolTempoSearch || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true", e.kv, toolTempoSearch)
	}
}

// TestMCPToolsRunnerTempoSearchLimitClamp — limit nad 500 → clamp 500 (server
// vidí limit=500); default 100.
func TestMCPToolsRunnerTempoSearchLimitClamp(t *testing.T) {
	var gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// P-1: tag help fetch ide na /api/v2/search/tags — limit sa
		// meria LEN na search ceste (inak by ho prepísal help request).
		if r.URL.Path == "/api/search" {
			gotLimit = r.URL.Query().Get("limit")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"traces":[],"metrics":{}}`))
	}))
	defer srv.Close()

	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-clamp",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}
	if _, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": "{}", "limit": float64(9999)}); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if gotLimit != "500" {
		t.Fatalf("limit = %q, očakávam clamp 500", gotLimit)
	}
	if _, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": "{}"}); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if gotLimit != "100" {
		t.Fatalf("limit = %q, očakávam default 100", gotLimit)
	}
}

// TestMCPToolsRunnerTempoSearchTagsMode — tags=true → tag names; tag=<name> →
// tag values (operácie). P-1: klient ide v2-first
// (/api/v2/search/tags, /api/v2/search/tag/<t>/values) — v1 cesty sa pri
// funkčnom v2 nesmú volať (fallback patrí len 404/neznámemu tvaru).
func TestMCPToolsRunnerTempoSearchTagsMode(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/search/tags":
			_, _ = w.Write([]byte(`{"scopes":[{"name":"resource","tags":["service.name","db.system"]}],"metrics":{}}`))
		case "/api/v2/search/tag/service.name/values":
			_, _ = w.Write([]byte(`{"tagValues":[{"type":"string","value":"litellm"}],"metrics":{}}`))
		case "/api/v2/search/tag/db.system/values":
			_, _ = w.Write([]byte(`{"tagValues":[],"metrics":{}}`))
		default:
			t.Errorf("neočakávaná cesta %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-tags",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}

	out, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"tags": true})
	if err != nil {
		t.Fatalf("Run (tags) error: %v", err)
	}
	if !strings.Contains(out, "service.name") || !strings.Contains(out, "db.system") {
		t.Fatalf("tags výstup = %q", out)
	}
	out, err = r.Run(context.Background(), toolTempoSearch, map[string]any{"tag": "service.name"})
	if err != nil {
		t.Fatalf("Run (tag values) error: %v", err)
	}
	if !strings.Contains(out, "litellm") {
		t.Fatalf("tag values výstup = %q", out)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawTags, sawValues bool
	for _, p := range paths {
		if strings.HasPrefix(p, "/api/search") {
			t.Fatalf("v1 cesta sa volala pri funkčnom v2: %v", paths)
		}
		switch p {
		case "/api/v2/search/tags":
			sawTags = true
		case "/api/v2/search/tag/service.name/values":
			sawValues = true
		}
	}
	if !sawTags || !sawValues {
		t.Fatalf("paths = %v, očakávam v2 tag names aj values", paths)
	}
}

// TestMCPToolsRunnerTempoSearchEmptyCitableForms — S-C (requirement
// trieda V): prázdny výsledok každého tempo_search módu → deterministická
// citovateľná prázdna forma (query mód "0 spans for <query>", tag mód
// "tag <L> has no values", tags mód "tag has no values" — zoznam mien nemá
// žiadne L). Neprázdny výsledok ostáva nezmenený (žiadna obálka).
func TestMCPToolsRunnerTempoSearchEmptyCitableForms(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/search":
			_, _ = w.Write([]byte(`{"traces":[],"metrics":{}}`))
		// P-1: v2-first tag endpoints (help fetch) — prázdne
		// množiny → žiadny `tag help:` riadok, exact tvary foriem ostávajú.
		case "/api/v2/search/tag/service.name/values", "/api/search/tag/service.name/values":
			_, _ = w.Write([]byte(`{"tagValues":[],"metrics":{}}`))
		case "/api/v2/search/tags", "/api/search/tags":
			_, _ = w.Write([]byte(`{"scopes":[],"tagNames":[],"metrics":{}}`))
		default:
			t.Errorf("neočakávaná cesta %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sc-tempo",
		tempoObs: ingest.NewTempoClient(srv.URL, nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "query mód → 0 spans for <query>",
			args: map[string]any{"query": "service.name=frontend && duration>1s"},
			want: `{"text":"0 spans for service.name=frontend && duration>1s","empty":true}`,
		},
		{
			name: "tag mód → tag <L> has no values",
			args: map[string]any{"tag": "service.name"},
			want: `{"text":"tag service.name has no values","empty":true}`,
		},
		{
			name: "tags mód → tag has no values (bez mena)",
			args: map[string]any{"tags": true},
			want: `{"text":"tag has no values","empty":true}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := r.Run(context.Background(), toolTempoSearch, tc.args)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out != tc.want {
				t.Fatalf("out = %q\nwant  %q", out, tc.want)
			}
			if !citation.IsCitableEmpty([]byte(out)) {
				t.Fatal("forma musí byť citovateľná (IsCitableEmpty, S-C trieda V)")
			}
		})
	}

	// Neprázdny negatív: výsledok so spanmi ostáva plain render bez obálky.
	srvNonEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(tempoHandlerSearchJSON))
	}))
	defer srvNonEmpty.Close()
	rne := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sc-tempo-ne",
		tempoObs: ingest.NewTempoClient(srvNonEmpty.URL, nil)}
	out, err := rne.Run(context.Background(), toolTempoSearch, map[string]any{"query": "service.name=frontend"})
	if err != nil {
		t.Fatalf("Run (neprázdny): %v", err)
	}
	if out == "" || strings.Contains(out, `"empty":true`) || citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("neprázdny výsledok = %q, očakávam plain render bez obálky", out)
	}
}

// TestMCPToolsRunnerTempoSearchArgErrors — query required keď nejde o
// tags/tag mód; neboolské tags → honest error.
func TestMCPToolsRunnerTempoSearchArgErrors(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-sargs",
		tempoObs: ingest.NewTempoClient("http://127.0.0.1:1", nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing query", map[string]any{}, "query"},
		{"empty query", map[string]any{"query": "  "}, "query"},
		{"bad tags", map[string]any{"tags": "yes"}, "tags"},
		{"bad limit", map[string]any{"query": "{}", "limit": "abc"}, "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Run(context.Background(), toolTempoSearch, tc.args); err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), tc.want)
			}
		})
	}
}

// TestMCPToolsRunnerTempoNilClientHonestError — nil tempo klient → honest
// nil-seam error (parita s loki/prom), NIE panic.
func TestMCPToolsRunnerTempoNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-nil"}
	for tool, want := range map[string]string{
		toolTempoTrace:  "observability source not configured (nil client); tempo_trace",
		toolTempoSearch: "observability source not configured (nil client); tempo_search",
	} {
		_, err := r.Run(context.Background(), tool, map[string]any{"traceID": "abc", "query": "{}"})
		if err == nil {
			t.Fatalf("nil klient pre %s → očakávam honest error", tool)
		}
		if err.Error() != want {
			t.Fatalf("%s nil err = %q, očakávam %q", tool, err.Error(), want)
		}
	}
}

// TestTempoQueryClientForEmptyNil — prázdna/blank TEMPO_BASE_URL → nil klient
// (nil-seam parita s lokiQueryClientFor); neprázdna → klient.
func TestTempoQueryClientForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := tempoQueryClientFor(blank); got != nil {
			t.Fatalf("tempoQueryClientFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := tempoQueryClientFor("http://tempo.local:3200"); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
