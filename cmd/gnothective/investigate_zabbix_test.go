package main

// requirement S5; key auth requirement: zabbix_api handler mcpToolsRunnera
// — routing na ingest.ZabbixClient (JSON-RPC api_jsonrpc.php; read-only
// allowlist 6 metód; ZABBIX_API_KEY → Bearer na každé volanie, user/pass →
// user.login + token cache; problem.get host enrichment cez follow-up
// host.get), nil-seam honest error ("zabbix source not configured (nil
// client)"), arg kontrakt (method voliteľný, default problem.get; params
// objekt passthrough bounded), env-gated advertisement (zabbixFor;
// ZABBIX_BASE_URL + KEY alebo USER+PASS) a tool_call event {tool, ok,
// investigation_id}. Offline (httptest fake Zabbix, žiadna sieť).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// zabbixTestStub — JSON-RPC stub pre handler testy: zachytáva metódy/cesty/
// Auth/params; login → tok-N, problem.get → problemResult (alebo injektovaná
// chyba), ostatné get metódy → getResult. Mutex (race-clean).
type zabbixTestStub struct {
	srv *httptest.Server

	mu            sync.Mutex
	calls         []string
	paths         []string
	authBy        map[string]string
	paramsBy      map[string]string
	logins        int
	problemResult string
	problemErr    string
	getResult     string
}

func newZabbixTestStub(t *testing.T) *zabbixTestStub {
	t.Helper()
	z := &zabbixTestStub{
		authBy:        map[string]string{},
		paramsBy:      map[string]string{},
		problemResult: `[]`,
		getResult:     `[]`,
	}
	z.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		z.mu.Lock()
		z.calls = append(z.calls, req.Method)
		z.paths = append(z.paths, r.URL.Path)
		z.authBy[req.Method] = r.Header.Get("Authorization")
		z.paramsBy[req.Method] = string(req.Params)
		var payload string
		switch {
		case req.Method == "user.login":
			z.logins++
			payload = `{"jsonrpc":"2.0","result":"tok-` + strconv.Itoa(z.logins) + `","id":1}`
		case req.Method == "problem.get" && z.problemErr != "":
			payload = `{"jsonrpc":"2.0","error":` + z.problemErr + `,"id":1}`
		case req.Method == "problem.get":
			payload = `{"jsonrpc":"2.0","result":` + z.problemResult + `,"id":1}`
		default:
			payload = `{"jsonrpc":"2.0","result":` + z.getResult + `,"id":1}`
		}
		z.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(z.srv.Close)
	return z
}

func (z *zabbixTestStub) callList() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.calls...)
}

func (z *zabbixTestStub) pathList() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string(nil), z.paths...)
}

func (z *zabbixTestStub) auth(method string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.authBy[method]
}

func (z *zabbixTestStub) params(method string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.paramsBy[method]
}

// TestMCPToolsRunnerZabbixProblemGetDefaultRoutes — bez method → default
// problem.get; JSON-RPC tok login→problem.get→host.get (enrichment mená
// hostov), Bearer na authed volaniach, kompaktný výstup + tool_call event.
func TestMCPToolsRunnerZabbixProblemGetDefaultRoutes(t *testing.T) {
	z := newZabbixTestStub(t)
	z.problemResult = `[{"eventid":"1","name":"High ICMP ping response time","severity":"3","clock":"1700000000","hosts":[{"hostid":"10084"}]}]`
	z.getResult = `[{"hostid":"10084","host":"gw-1"}]`

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-zabbix",
		zabbixObs: ingest.NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)}

	result, err := r.Run(context.Background(), toolZabbixApi, map[string]any{})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "host=gw-1") || !strings.Contains(result, "name=High ICMP ping response time") {
		t.Fatalf("result neobsahuje enrichment:\n%s", result)
	}
	for _, p := range z.pathList() {
		if p != "/api_jsonrpc.php" {
			t.Fatalf("path = %q, očakávam /api_jsonrpc.php", p)
		}
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"user.login", "problem.get", "host.get"}) {
		t.Fatalf("calls = %v, očakávam login→problem.get→host.get", calls)
	}
	if got := z.auth("problem.get"); got != "Bearer tok-1" {
		t.Fatalf("problem.get Authorization = %q, očakávam Bearer tok-1", got)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre zabbix_api")
	}
	if e.kv["tool"] != toolZabbixApi || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-zabbix" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-zabbix", e.kv, toolZabbixApi)
	}
}

// TestMCPToolsRunnerZabbixMethodRoutes — method=host.get → priamy JSON-RPC
// call (bez enrichmentu), kompaktné k=v riadky + tool_call ok.
func TestMCPToolsRunnerZabbixMethodRoutes(t *testing.T) {
	z := newZabbixTestStub(t)
	z.getResult = `[{"hostid":"10084","host":"gw-1","status":"0"}]`

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-zabbixh",
		zabbixObs: ingest.NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)}

	result, err := r.Run(context.Background(), toolZabbixApi, map[string]any{"method": "host.get"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "hostid=10084") {
		t.Fatalf("result neobsahuje host riadok:\n%s", result)
	}
	if calls := z.callList(); !slices.Equal(calls, []string{"user.login", "host.get"}) {
		t.Fatalf("calls = %v, očakávam login→host.get (žiadny enrichment)", calls)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerZabbixParamsPassthrough — params objekt sa posiela do
// JSON-RPC (issue body: params passthrough bounded); chýbajúci limit sa
// injektuje z limit argu (default 100).
func TestMCPToolsRunnerZabbixParamsPassthrough(t *testing.T) {
	z := newZabbixTestStub(t)
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-zabbixp",
		zabbixObs: ingest.NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)}

	_, err := r.Run(context.Background(), toolZabbixApi, map[string]any{
		"method": "trigger.get",
		"params": map[string]any{"triggerids": []any{"15112"}},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	p := z.params("trigger.get")
	if !strings.Contains(p, "15112") {
		t.Fatalf("trigger.get params = %q, očakávam passthrough triggerids", p)
	}
	if !strings.Contains(p, `"limit":100`) {
		t.Fatalf("trigger.get params = %q, očakávam injektovaný default limit 100", p)
	}
}

// TestMCPToolsRunnerZabbixArgs — arg kontrakt pred akýmkoľvek HTTP callom:
// params neobjekt menuje "params"; write metóda je rejectnutá allowlistom
// klienta (menuje metódu); method ne-string menuje "method".
func TestMCPToolsRunnerZabbixArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-zabbixa",
		zabbixObs: ingest.NewZabbixClient("http://127.0.0.1:1", "user-dummy", "pass-dummy", "", nil)}
	ctx := context.Background()

	if _, err := r.Run(ctx, toolZabbixApi, map[string]any{"params": "nope"}); err == nil || !strings.Contains(err.Error(), "params") {
		t.Fatalf("params neobjekt → err = %v, očakávam zmienku o params", err)
	}
	if _, err := r.Run(ctx, toolZabbixApi, map[string]any{"method": "host.create"}); err == nil || !strings.Contains(err.Error(), "host.create") {
		t.Fatalf("write metóda → err = %v, očakávam zmienku o host.create (read-only allowlist)", err)
	}
	if _, err := r.Run(ctx, toolZabbixApi, map[string]any{"method": 5}); err == nil || !strings.Contains(err.Error(), "method") {
		t.Fatalf("method ne-string → err = %v, očakávam zmienku o method", err)
	}
}

// TestMCPToolsRunnerZabbixNilClientHonestError — nil zabbix klient → honest
// nil-seam error per-tool pinned tvarom ("zabbix source not configured"), NIE
// panic (parita s loki/prom/tempo/orbit/harbor/argocd/gitlab/litellm).
func TestMCPToolsRunnerZabbixNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-zabbixnil"}
	_, err := r.Run(context.Background(), toolZabbixApi, map[string]any{})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	const want = "zabbix source not configured (nil client); zabbix_api"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// TestMCPToolsRunnerZabbixFailureLogsNotOk — JSON-RPC failure (non-auth) →
// honest error + tool_call event s ok=false.
func TestMCPToolsRunnerZabbixFailureLogsNotOk(t *testing.T) {
	z := newZabbixTestStub(t)
	z.problemErr = `{"code":-32500,"message":"Application error.","data":"zabbix server is not running"}`

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-zabbixf",
		zabbixObs: ingest.NewZabbixClient(z.srv.URL, "user-dummy", "pass-dummy", "", nil)}

	_, err := r.Run(context.Background(), toolZabbixApi, map[string]any{"method": "problem.get"})
	if err == nil {
		t.Fatal("JSON-RPC failure → očakávam honest error")
	}
	if !strings.Contains(err.Error(), "Application error") {
		t.Fatalf("err = %q, očakávam telo JSON-RPC chyby", err.Error())
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != false {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=false", e.kv)
	}
}

// TestZabbixForEmptyNil — prázdna/blank ZABBIX_BASE_URL → nil klient (nil-seam
// + env-gated advertisement). AK-3 (requirement): zabbix_api sa inzeruje
// IFF ZABBIX_API_KEY nastavený ALEBO (ZABBIX_USER+ZABBIX_PASS nastavené) —
// prázdne credentials → nil klient (tool sa NEinzeruje); key-only aj
// user+pass → klient; obe → klient (key vyhráva, WARN rieši klient).
func TestZabbixForEmptyNil(t *testing.T) {
	const base = "https://zabbix.example.com"
	for _, blank := range []string{"", "   "} {
		if got := zabbixFor(blank, "zabbix-user-dummy", "zabbix-pass-dummy", ""); got != nil {
			t.Fatalf("zabbixFor(baseURL=%q) = %v, očakávam nil", blank, got)
		}
	}
	// AK-3: žiadne credentials (key aj user/pass prázdne) → nil klient.
	if got := zabbixFor(base, "", "", ""); got != nil {
		t.Fatalf("bez credentials = %v, očakávam nil (tool sa neinzeruje)", got)
	}
	// Čiastočné credentials (user bez pass) → nil klient (iff KEY alebo USER+PASS).
	if got := zabbixFor(base, "zabbix-user-dummy", "", ""); got != nil {
		t.Fatalf("user bez pass = %v, očakávam nil", got)
	}
	// user+pass bez key → klient (user/pass cesta).
	if got := zabbixFor(base, "zabbix-user-dummy", "zabbix-pass-dummy", ""); got == nil {
		t.Fatal("user+pass bez key → očakávam klienta")
	}
	// key-only → klient (key cesta).
	if got := zabbixFor(base, "", "", "zabbix-api-key-dummy"); got == nil {
		t.Fatal("key-only → očakávam klienta")
	}
	// obe credentials → klient (key má prioritu; jednorazový WARN rieši klient).
	if got := zabbixFor(base, "zabbix-user-dummy", "zabbix-pass-dummy", "zabbix-api-key-dummy"); got == nil {
		t.Fatal("obe credentials → očakávam klienta (key priorita)")
	}
}

// TestEnvGatedToolClientsConfigured_Zabbix — AK-7 wiring: zabbix-only → presne
// {zabbix_api}; harbor+argocd+gitlab+zabbix → všetky štyri mená (množina je
// build-all-present).
func TestEnvGatedToolClientsConfigured_Zabbix(t *testing.T) {
	e := &investigationExecutor{}
	e.zabbixObs = ingest.NewZabbixClient("http://zabbix.test", "u", "p", "", nil)
	got := e.envGatedToolClientsConfigured()
	if len(got) != 1 || !got[toolZabbixApi] {
		t.Fatalf("so zabbix klientom = %v, čakám presne {%s:true}", got, toolZabbixApi)
	}
	e.harborObs = ingest.NewHarborClient("http://harbor.test", "", nil)
	e.argocdObs = ingest.NewArgoCDClient("http://argocd.test", "", nil)
	e.gitlabObs = ingest.NewGitLabSearchClient("http://gitlab.test", "", nil)
	got = e.envGatedToolClientsConfigured()
	if len(got) != 4 || !got[toolZabbixApi] || !got[toolHarborApi] || !got[toolArgoCDApi] || !got[toolGitLabCodeSearch] {
		t.Fatalf("so všetkými env-gated klientmi = %v, čakám presne 4 mená", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
