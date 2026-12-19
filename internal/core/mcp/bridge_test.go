package mcp

// Testy S5: httptest fake gateway zrkadliaci REÁLNU routing semantiku podľa
// pitfall note (server_id REQUIRED → 400; neznámy tool → 500; 429/isError/
// non-2xx → fallback trigger pre web_search; success → content join; allowlist
// rejection; kľúč nikdy v chybe; per-server cost hodnoty). Žiadny live LLM.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// gatewayResponse — konfigurácia odpovede fake gatewaye pre daný wire názov.
type gatewayResponse struct {
	status  int           // HTTP status (200 = success envelope)
	body    string        // raw body pre non-2xx
	content []contentPart // content parts pre 200
	isError bool          // isError flag pre 200
}

// fakeGateway — httptest handler zrkadliaci pitfall note routing traps.
type fakeGateway struct {
	t         *testing.T
	wantKey   string
	responses map[string]gatewayResponse
	lastReq   callRequest
	url       string
}

func newFakeGateway(t *testing.T, key string, responses map[string]gatewayResponse) *fakeGateway {
	fg := &fakeGateway{t: t, wantKey: key, responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(fg.handle))
	t.Cleanup(srv.Close)
	fg.url = srv.URL
	return fg
}

// handle — jeden endpoint /mcp-rest/tools/call; správanie podľa wire mena.
func (fg *fakeGateway) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp-rest/tools/call" {
		fg.t.Errorf("path = %s, očakávam /mcp-rest/tools/call", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Authorization Bearer <key> (nikdy ho neechovať späť).
	if got := r.Header.Get("Authorization"); got != "Bearer "+fg.wantKey {
		fg.t.Errorf("Authorization = %q, očakávam Bearer <key>", got)
	}
	var req callRequest
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		fg.t.Errorf("decode request: %v", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	fg.lastReq = req
	// REAL routing bod 1: server_id REQUIRED (400 missing_parameter aj s prefixom).
	if strings.TrimSpace(req.ServerID) == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"missing_parameter","message":"server_id is required"}}`)
		return
	}
	resp, ok := fg.responses[req.Name]
	if !ok {
		// REAL routing bod 2: neznámy/hyphenovaný tool → 500 "Tool X not found".
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"Tool `+req.Name+` not found"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.status)
	if resp.status >= 200 && resp.status < 300 {
		enc, _ := json.Marshal(callResponse{Content: resp.content, IsError: resp.isError})
		_, _ = w.Write(enc)
		return
	}
	_, _ = io.WriteString(w, resp.body)
}

// --- TestWebSearchReturnsResult (AK záväzné) -------------------------------

// TestWebSearchReturnsResult — exa 200, dve content parts → spojené "\n",
// cost = Exa.ai konštanta, wire server_id/name + arguments overené.
func TestWebSearchReturnsResult(t *testing.T) {
	key := "test-key-123"
	fg := newFakeGateway(t, key, map[string]gatewayResponse{
		WireWebSearch: {status: 200, content: []contentPart{
			{Type: "text", Text: "first part"},
			{Type: "text", Text: "second part"},
		}},
	})
	b := NewBridge(fg.url, key, AliasMap([]string{AliasExa}), NewHTTPClient(), nil)

	result, cost, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "go generics", "extra": "drop me"})
	if err != nil {
		t.Fatalf("Call error: %v", err)
	}
	if result != "first part\nsecond part" {
		t.Fatalf("result = %q, očakávam spojenie content parts cez \\n", result)
	}
	if cost != CostExaUSD {
		t.Fatalf("cost = %v, očakávam %v", cost, CostExaUSD)
	}
	// wire: server_id + name sú live-overené konštanty, nie konkatenácia.
	if fg.lastReq.ServerID != ServerExa {
		t.Fatalf("server_id = %q, očakávam %q", fg.lastReq.ServerID, ServerExa)
	}
	if fg.lastReq.Name != WireWebSearch {
		t.Fatalf("name = %q, očakávam %q", fg.lastReq.Name, WireWebSearch)
	}
	// arguments: len rozpoznané kľúče (query áno, extra nie).
	var args map[string]any
	if err := json.Unmarshal(fg.lastReq.Arguments, &args); err != nil {
		t.Fatalf("arguments nie je JSON: %v", err)
	}
	if args["query"] != "go generics" {
		t.Fatalf("args[query] = %v, očakávam go generics", args["query"])
	}
	if _, drop := args["extra"]; drop {
		t.Fatalf("args obsahuje nerozpoznaný kľúč extra (mal byť zahodený)")
	}
}

// TestWebFetchAndDocsQuery — web_fetch (jina) + docs_query (context7) success,
// cost + wire overené.
func TestWebFetchAndDocsQuery(t *testing.T) {
	key := "k"
	fg := newFakeGateway(t, key, map[string]gatewayResponse{
		WireWebFetch:  {status: 200, content: []contentPart{{Type: "text", Text: "markdown"}}},
		WireDocsQuery: {status: 200, content: []contentPart{{Type: "text", Text: "docs answer"}}},
	})
	b := NewBridge(fg.url, key, AliasMap([]string{AliasJina, AliasContext7}), NewHTTPClient(), nil)

	t.Run("web_fetch", func(t *testing.T) {
		result, cost, err := b.Call(context.Background(), ToolWebFetch, map[string]any{"url": "https://x/y"})
		if err != nil {
			t.Fatalf("Call error: %v", err)
		}
		if result != "markdown" || cost != CostJinaUSD {
			t.Fatalf("result=%q cost=%v, očakávam markdown / %v", result, cost, CostJinaUSD)
		}
		if fg.lastReq.ServerID != ServerJina || fg.lastReq.Name != WireWebFetch {
			t.Fatalf("wire server_id=%q name=%q, očakávam jina/read_url", fg.lastReq.ServerID, fg.lastReq.Name)
		}
	})
	t.Run("docs_query", func(t *testing.T) {
		result, cost, err := b.Call(context.Background(), ToolDocsQuery,
			map[string]any{"context7CompatibleLibraryID": "/gorilla/mux", "query": "router"})
		if err != nil {
			t.Fatalf("Call error: %v", err)
		}
		if result != "docs answer" || cost != CostContext7USD {
			t.Fatalf("result=%q cost=%v, očakávam docs answer / %v", result, cost, CostContext7USD)
		}
		if fg.lastReq.ServerID != ServerContext7 || fg.lastReq.Name != WireDocsQuery {
			t.Fatalf("wire server_id=%q name=%q, očakávam context7/query-docs", fg.lastReq.ServerID, fg.lastReq.Name)
		}
	})
}

// TestWebSearchQuotaErrorFallsBackToJina (AK záväzné) — 429 → jina fallback,
// marker prefix, cost = exa + jina, fallback použil DDG lite URL.
func TestWebSearchQuotaErrorFallsBackToJina(t *testing.T) {
	key := "sk-secret-key-xyz"
	fg := newFakeGateway(t, key, map[string]gatewayResponse{
		WireWebSearch: {status: 429, body: `{"error":{"type":"quota_exceeded"}}`},
		WireWebFetch:  {status: 200, content: []contentPart{{Type: "text", Text: "ddg lite results"}}},
	})
	b := NewBridge(fg.url, key, AliasMap([]string{AliasExa, AliasJina}), NewHTTPClient(), nil)

	result, cost, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "nil pointer panic"})
	if err != nil {
		t.Fatalf("Call error: fallback by mal uspieť: %v", err)
	}
	if !strings.HasPrefix(result, FallbackMarker) {
		t.Fatalf("result = %q, očakávam jina fallback marker", result)
	}
	if !strings.Contains(result, "ddg lite results") {
		t.Fatalf("result = %q, očakávam jina obsah", result)
	}
	// cost = exa + jina (per-call counting; float tolerancia, nie exact rovnosť).
	if !floatNear(cost, CostExaUSD+CostJinaUSD) {
		t.Fatalf("cost = %v, očakávam exa+jina = %v", cost, CostExaUSD+CostJinaUSD)
	}
	// fallback leg: jina read_url s DDG lite URL (url.QueryEscape(query)).
	if fg.lastReq.ServerID != ServerJina || fg.lastReq.Name != WireWebFetch {
		t.Fatalf("fallback wire server_id=%q name=%q, očakávam jina/read_url", fg.lastReq.ServerID, fg.lastReq.Name)
	}
	var args map[string]any
	if err := json.Unmarshal(fg.lastReq.Arguments, &args); err != nil {
		t.Fatalf("fallback arguments nie je JSON: %v", err)
	}
	fbURL, _ := args["url"].(string)
	const want = "https://lite.duckduckgo.com/lite/?q="
	if !strings.HasPrefix(fbURL, want) {
		t.Fatalf("fallback url = %q, očakávam prefix %q", fbURL, want)
	}
	if !strings.Contains(fbURL, "nil+pointer+panic") && !strings.Contains(fbURL, "nil%20pointer%20panic") {
		t.Fatalf("fallback url = %q, očakávam url.QueryEscape(query)", fbURL)
	}
	// kľúč NIKDY v result.
	if strings.Contains(result, "secret") {
		t.Fatalf("secret presiakol do result: %q", result)
	}
}

// TestWebSearchFallbackTriggers — fallback na 429 AJ isError AJ 500 (exa),
// table-driven.
func TestWebSearchFallbackTriggers(t *testing.T) {
	cases := []struct {
		name string
		exa  gatewayResponse
	}{
		{"429", gatewayResponse{status: 429, body: "quota"}},
		{"isError", gatewayResponse{status: 200, isError: true, content: []contentPart{{Text: "boom"}}}},
		{"500", gatewayResponse{status: 500, body: "internal"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := "k"
			fg := newFakeGateway(t, key, map[string]gatewayResponse{
				WireWebSearch: tc.exa,
				WireWebFetch:  {status: 200, content: []contentPart{{Type: "text", Text: "fb"}}},
			})
			b := NewBridge(fg.url, key, AliasMap([]string{AliasExa, AliasJina}), NewHTTPClient(), nil)
			result, _, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "x"})
			if err != nil {
				t.Fatalf("Call error: fallback mal uspieť: %v", err)
			}
			if !strings.HasPrefix(result, FallbackMarker) || !strings.Contains(result, "fb") {
				t.Fatalf("result = %q, očakávam jina fallback", result)
			}
		})
	}
}

// TestWebFetchNoFallback — web_fetch NEMÁ fallback ladder (iba web_search):
// jina 500 pre web_fetch → chyba, nie fallback.
func TestWebFetchNoFallback(t *testing.T) {
	key := "k"
	fg := newFakeGateway(t, key, map[string]gatewayResponse{
		WireWebFetch: {status: 500, body: "internal"},
	})
	b := NewBridge(fg.url, key, AliasMap([]string{AliasJina}), NewHTTPClient(), nil)
	_, _, err := b.Call(context.Background(), ToolWebFetch, map[string]any{"url": "https://x"})
	if err == nil {
		t.Fatal("web_fetch 500 → očakávam chybu (žiadny fallback)")
	}
}

// TestUnknownToolError — tool mimo matice → ErrUnknownTool.
func TestUnknownToolError(t *testing.T) {
	b := NewBridge("http://unused", "k", AliasMap([]string{AliasExa}), NewHTTPClient(), nil)
	_, _, err := b.Call(context.Background(), "loki_query", map[string]any{})
	if !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("err = %v, očakávam ErrUnknownTool", err)
	}
}

// TestServerNotAllowedError — server toola mimo GNOT_MCP_SERVERS allowlistu →
// ErrServerNotAllowed (ani bez volania gatewaye).
func TestServerNotAllowedError(t *testing.T) {
	// allowlist obsahuje iba context7; web_search (Exa.ai) nie je povolený.
	b := NewBridge("http://unused", "k", AliasMap([]string{AliasContext7}), NewHTTPClient(), nil)
	_, _, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "x"})
	if !errors.Is(err, ErrServerNotAllowed) {
		t.Fatalf("err = %v, očakávam ErrServerNotAllowed", err)
	}
}

// TestMissingServerIDReturns400 — fake gateway vráti 400 keď server_id chýba
// (mirror real routing pitfall note bod 1). Overené priamym POSTom.
func TestMissingServerIDReturns400(t *testing.T) {
	fg := newFakeGateway(t, "k", map[string]gatewayResponse{})
	reqBody, _ := json.Marshal(callRequest{Name: WireWebSearch, Arguments: json.RawMessage("{}")})
	req, perr := http.NewRequest(http.MethodPost, fg.url+"/mcp-rest/tools/call", strings.NewReader(string(reqBody)))
	if perr != nil {
		t.Fatalf("new request: %v", perr)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer k")
	client := NewHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST error: %v", err)
	}
	_ = resp.Body.Close() // errcheck: test-only, body už nie je čítaný
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (server_id required)", resp.StatusCode)
	}
}

// TestNoKeyInErrorStrings — GNOT_LITELLM_KEY sa NIKDY nedostane do textu chyby
// (transport / status / tool-error cesty).
func TestNoKeyInErrorStrings(t *testing.T) {
	key := "glpat-SUPERSECRETVALUE12345"
	cases := []struct {
		name string
		res  map[string]gatewayResponse
	}{
		{"status500", map[string]gatewayResponse{WireWebSearch: {status: 500, body: "internal"}}},
		{"isError", map[string]gatewayResponse{WireWebSearch: {status: 200, isError: true, content: []contentPart{{Text: "tool failed"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGateway(t, key, tc.res)
			b := NewBridge(fg.url, key, AliasMap([]string{AliasExa}), NewHTTPClient(), nil)
			_, _, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "x"})
			if err == nil {
				t.Fatal("očakávam chybu")
			}
			if strings.Contains(err.Error(), "SUPERSECRET") {
				t.Fatalf("kľúč presiakol do chyby: %v", err)
			}
		})
	}
	// transportná chyba (nedosiahnuteľná gateway) → tiež bez kľúča.
	b := NewBridge("http://127.0.0.1:0", key, AliasMap([]string{AliasExa}), NewHTTPClient(), nil)
	_, _, err := b.Call(context.Background(), ToolWebSearch, map[string]any{"query": "x"})
	if err == nil || !errors.Is(err, ErrMCPTransport) {
		t.Fatalf("err = %v, očakávam ErrMCPTransport", err)
	}
	if strings.Contains(err.Error(), "SUPERSECRET") {
		t.Fatalf("kľúč presiakol do transportnej chyby: %v", err)
	}
}

// TestIsMCPTool + TestAliasMap — pomocné matice.
func TestIsMCPToolAndAliasMap(t *testing.T) {
	for _, tool := range []string{ToolWebSearch, ToolWebFetch, ToolDocsQuery} {
		if !IsMCPTool(tool) {
			t.Fatalf("IsMCPTool(%q) = false, očakávam true", tool)
		}
	}
	for _, tool := range []string{"loki_query", "prom_query", "call_agent", ""} {
		if IsMCPTool(tool) {
			t.Fatalf("IsMCPTool(%q) = true, očakávam false", tool)
		}
	}
	am := AliasMap([]string{"exa", "JINA", "context7", "neznamy"})
	if am[AliasExa] != ServerExa || am["JINA"] != ServerJina || am[AliasContext7] != ServerContext7 {
		t.Fatalf("AliasMap = %v", am)
	}
	if _, ok := am["neznamy"]; ok {
		t.Fatalf("neznámy alias sa má preskočiť")
	}
	if len(AliasMap(nil)) != 0 {
		t.Fatalf("AliasMap(nil) má byť prázdna")
	}
}

// floatNear — float porovnanie s toleranciou (per-call cost sčítanie nie je
// v float64 exaktné: 0.0002 + 0.0001 = 0.00030000000000000003).
func floatNear(a, b float64) bool {
	const eps = 1e-9
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < eps
}

// Generated/modified by AI Ornith Agent v1.0, used model gti-litellm/ornith-1.0
