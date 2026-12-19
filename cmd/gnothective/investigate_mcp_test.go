package main

// requirement: mcpToolsRunner (agentloop.ToolRunner) — MCP-only routing, honest
// non-MCP error (nie panic), mcp_call event logging s investigation_id binding
// + fallback_used flag. Offline (httptest fake gateway, žiadny Postgres).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
)

// captureLogger — investigate.Logger zbierajúce Info/Warn/Error volania (pre
// overenie mcp_call eventu).
type captureLogger struct {
	infos  []kvEntry
	warns  []kvEntry
	errors []kvEntry
}

type kvEntry struct {
	msg string
	kv  map[string]any
}

func (c *captureLogger) Info(msg string, kv map[string]any) {
	c.infos = append(c.infos, kvEntry{msg, kv})
}
func (c *captureLogger) Warn(msg string, kv map[string]any) {
	c.warns = append(c.warns, kvEntry{msg, kv})
}
func (c *captureLogger) Error(msg string, kv map[string]any) {
	c.errors = append(c.errors, kvEntry{msg, kv})
}

// findInfo — nájde prvý Info event daného msg.
func findInfo(c *captureLogger, msg string) (kvEntry, bool) {
	for _, e := range c.infos {
		if e.msg == msg {
			return e, true
		}
	}
	return kvEntry{}, false
}

// TestMCPToolsRunnerNonMCPToolHonestError — registrovaný nástroj bez handlera
// (ani MCP, ani observability/dns) → honest error string presného tvaru (NIE
// panic), per rozhodnutie 6. k8s_read = infra-blocked (vyraďuje
// z implementácie) → ostáva referenčný "bez handlera" nástroj aj po S2.
func TestMCPToolsRunnerNonMCPToolHonestError(t *testing.T) {
	bridge := mcp.NewBridge("http://unused", "k", mcp.AliasMap([]string{mcp.AliasExa}), mcp.NewHTTPClient(), nil)
	r := &mcpToolsRunner{bridge: bridge, log: nil, investigationID: "inv-1"}
	// k8s_read — registrovaný (tools.DefaultCatalog) ale bez handlera tento beh.
	_, err := r.Run(context.Background(), "k8s_read", map[string]any{})
	if err == nil {
		t.Fatal("registrovaný nástroj bez handlera → očakávam honest error, nie nil")
	}
	want := "k8s_read not available in this deployment (demo env: read-only Loki/Prom/LiteLLM/Orbit/Zabbix)"
	if err.Error() != want {
		t.Fatalf("err = %q, očakávam %q", err.Error(), want)
	}
	// call_agent (tiež nie MCP, ani loki/prom) → rovnaký honest error pattern.
	if _, e2 := r.Run(context.Background(), "call_agent", map[string]any{}); e2 == nil {
		t.Fatal("call_agent → očakávam honest error")
	}
}

// TestMCPToolsRunnerLokiQueryRoutes — loki_query → ingest LokiQueryClient
// QueryRange (httptest fake Loki gateway) + tool_call event {tool, ok=true,
// investigation_id}. Overuje routing (rozhodnutie 2: arg contract) aj output.
func TestMCPToolsRunnerLokiQueryRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loki/api/v1/labels" { // P-1: label help fetch — prázdny tenant
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
			return
		}
		if r.URL.Path != "/loki/api/v1/query_range" {
			t.Fatalf("loki path = %q, očakávam /loki/api/v1/query_range", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("query") == "" {
			t.Fatalf("loki query param prázdny")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"stream":{},"values":[["1700000000000000000","log line A"]]}]}}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-loki",
		lokiObs: ingest.NewLokiQueryClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": "{app=\"x\"}"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "log line A") {
		t.Fatalf("result = %q, očakávam obsahovať log line A", result)
	}
	// tool_call event zalogovaný s ok=true + investigation_id.
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre loki_query")
	}
	if e.kv["tool"] != toolLokiQuery {
		t.Fatalf("tool = %v, očakávam %s", e.kv["tool"], toolLokiQuery)
	}
	if e.kv["ok"] != true {
		t.Fatalf("ok = %v, očakávam true", e.kv["ok"])
	}
	if e.kv["investigation_id"] != "inv-loki" {
		t.Fatalf("investigation_id = %v, očakávam inv-loki", e.kv["investigation_id"])
	}
}

// TestMCPToolsRunnerPromQueryRoutes — prom_query → ingest PromQueryClient
// QueryRange (httptest fake Prometheus gateway) + tool_call event.
func TestMCPToolsRunnerPromQueryRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/metadata" { // P-1: help fetch
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
			return
		}
		if r.URL.Path != "/api/v1/query_range" {
			t.Fatalf("prom path = %q, očakávam /api/v1/query_range", r.URL.Path)
		}
		if r.URL.Query().Get("query") == "" {
			t.Fatalf("prom query param prázdny")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"up"},"values":[["1700000000","1"]]}]}}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-prom",
		promObs: ingest.NewPromQueryClient(srv.URL, nil)}

	result, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "up") {
		t.Fatalf("result = %q, očakávam obsahovať label __name__/hodnotu", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre prom_query")
	}
	if e.kv["tool"] != toolPromQuery || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true", e.kv, toolPromQuery)
	}
}

// TestMCPToolsRunnerObsNilClientHonestError — nil loki/prom klient → honest
// nil-seam error (symetrický pre oba nástroje, parita s MCP nil-bridge seamom),
// NIE panic.
func TestMCPToolsRunnerObsNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-nil"}
	_, lerr := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": "{app=\"x\"}"})
	if lerr == nil {
		t.Fatal("nil loki klient → očakávam honest error, nie nil")
	}
	if want := "observability source not configured (nil client); loki_query"; lerr.Error() != want {
		t.Fatalf("loki nil err = %q, očakávam %q", lerr.Error(), want)
	}
	_, perr := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "up"})
	if perr == nil {
		t.Fatal("nil prom klient → očakávam honest error, nie nil")
	}
	if want := "observability source not configured (nil client); prom_query"; perr.Error() != want {
		t.Fatalf("prom nil err = %q, očakávam %q", perr.Error(), want)
	}
}

// TestParseObsQueryArgsDefaults — defaults: from = now-30m, to = now, limit =
// 100 (rozhodnutie 2). now injektovaný → deterministický.
func TestParseObsQueryArgsDefaults(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	query, from, to, limit, err := parseObsQueryArgs(map[string]any{"query": "up"}, now)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if query != "up" {
		t.Fatalf("query = %q, očakávam up", query)
	}
	if want := now.Add(-30 * time.Minute); !from.Equal(want) {
		t.Fatalf("from = %v, očakávam %v (now-30m)", from, want)
	}
	if !to.Equal(now) {
		t.Fatalf("to = %v, očakávam now", to)
	}
	if limit != 100 {
		t.Fatalf("limit = %d, očakávam 100 (default)", limit)
	}
}

// TestParseObsQueryArgsRelativeAndLimit — relatívny from ("45m" = ago), absolútny
// to (RFC3339), limit z float64 (JSON) + clamp (1..500: pod 1 → 1, nad 500 → 500).
func TestParseObsQueryArgsRelativeAndLimit(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)

	// relatívny from + absolútny to + limit ako JSON číslo (float64).
	q, from, to, limit, err := parseObsQueryArgs(map[string]any{
		"query": "{a=\"b\"}", "from": "45m", "to": "2026-09-30T12:00:00Z", "limit": float64(250),
	}, now)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if q != "{a=\"b\"}" {
		t.Fatalf("query = %q", q)
	}
	if want := now.Add(-45 * time.Minute); !from.Equal(want) {
		t.Fatalf("from = %v (45m ago), očakávam %v", from, want)
	}
	if !to.Equal(now) {
		t.Fatalf("to = %v, očakávam now (absolútny RFC3339)", to)
	}
	if limit != 250 {
		t.Fatalf("limit = %d, očakávam 250", limit)
	}

	// limit pod spodnú hranicou → clamp na 1.
	if _, _, _, l1, _ := parseObsQueryArgs(map[string]any{"query": "up", "limit": float64(0)}, now); l1 != 1 {
		t.Fatalf("limit(0) = %d, očakávam clamp 1", l1)
	}
	// limit nad hornou hranicou → clamp na 500.
	if _, _, _, l2, _ := parseObsQueryArgs(map[string]any{"query": "up", "limit": float64(9999)}, now); l2 != 500 {
		t.Fatalf("limit(9999) = %d, očakávam clamp 500", l2)
	}
}

// TestParseObsQueryArgsInvalid — chybné argumenty → honest error menujúci
// offending key (rozhodnutie 2).
func TestParseObsQueryArgsInvalid(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		args map[string]any
		want string // podreťazec chyby
	}{
		{"missing query", map[string]any{}, "query"},
		{"empty query", map[string]any{"query": "   "}, "query"},
		{"bad from", map[string]any{"query": "up", "from": "not-a-time"}, "from"},
		{"bad to", map[string]any{"query": "up", "to": "yesterday"}, "to"},
		{"bad limit", map[string]any{"query": "up", "limit": "abc"}, "limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, err := parseObsQueryArgs(tc.args, now)
			if err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), tc.want)
			}
		})
	}
}

// nilBridge — prázdny mcp.Bridge (žiadny povolený server), len aby pole bridge
// nebolo nil v testoch ktoré nepotrebujú MCP call.
func nilBridge() *mcp.Bridge {
	return mcp.NewBridge("http://unused", "k", mcp.AliasMap(nil), mcp.NewHTTPClient(), nil)
}

// TestMCPToolsRunnerRoutesAndLogs — MCP nástroj → bridge.Call (úspech) +
// mcp_call event s investigation_id/cost_usd/tool/fallback_used=false.
func TestMCPToolsRunnerRoutesAndLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"isError":false}`))
	}))
	defer srv.Close()

	bridge := mcp.NewBridge(srv.URL, "k", mcp.AliasMap([]string{mcp.AliasExa}), mcp.NewHTTPClient(), nil)
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: bridge, log: cl, investigationID: "inv-42"}

	result, err := r.Run(context.Background(), mcp.ToolWebSearch, map[string]any{"query": "x"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if result != "ok" {
		t.Fatalf("result = %q, očakávam ok", result)
	}
	e, ok := findInfo(cl, "mcp_call")
	if !ok {
		t.Fatal("mcp_call event nezalogovaný")
	}
	if e.kv["investigation_id"] != "inv-42" {
		t.Fatalf("investigation_id = %v, očakávam inv-42", e.kv["investigation_id"])
	}
	if e.kv["tool"] != mcp.ToolWebSearch {
		t.Fatalf("tool = %v, očakávam web_search", e.kv["tool"])
	}
	if e.kv["server"] != mcp.ServerExa {
		t.Fatalf("server = %v, očakávam Exa.ai", e.kv["server"])
	}
	if e.kv["fallback_used"] != false {
		t.Fatalf("fallback_used = %v, očakávam false", e.kv["fallback_used"])
	}
	if c, ok := e.kv["cost_usd"].(float64); !ok || c != mcp.CostExaUSD {
		t.Fatalf("cost_usd = %v (%T), očakávam %v", e.kv["cost_usd"], e.kv["cost_usd"], mcp.CostExaUSD)
	}
}

// TestMCPToolsRunnerFallbackLogsFlag — exa 429 → jina fallback → result s
// markerom + mcp_call event fallback_used=true.
func TestMCPToolsRunnerFallbackLogsFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		if req.Name == mcp.WireWebSearch {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"quota"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"fb"}],"isError":false}`))
	}))
	defer srv.Close()

	bridge := mcp.NewBridge(srv.URL, "k", mcp.AliasMap([]string{mcp.AliasExa, mcp.AliasJina}), mcp.NewHTTPClient(), nil)
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: bridge, log: cl, investigationID: "inv-7"}

	result, err := r.Run(context.Background(), mcp.ToolWebSearch, map[string]any{"query": "x"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.HasPrefix(result, mcp.FallbackMarker) {
		t.Fatalf("result = %q, očakávam fallback marker %q", result, mcp.FallbackMarker)
	}
	e, ok := findInfo(cl, "mcp_call")
	if !ok {
		t.Fatal("mcp_call event nezalogovaný")
	}
	if e.kv["fallback_used"] != true {
		t.Fatalf("fallback_used = %v, očakávam true", e.kv["fallback_used"])
	}
	// cost = exa + jina (per-call counting).
	if c, ok := e.kv["cost_usd"].(float64); !ok || c < mcp.CostExaUSD {
		t.Fatalf("cost_usd = %v, očakávam > exa cost (exa+jina fallback)", e.kv["cost_usd"])
	}
}

// compile-time: investigate.Logger je rozhranie použiteľné ako mcpToolsRunner.log.
var _ investigate.Logger = (*captureLogger)(nil)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
