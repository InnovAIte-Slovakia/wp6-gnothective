package main

// requirement S3: orbit_executions/orbit_env_summary handlery
// mcpToolsRunnera — routing na ingest.OrbitClient (reálne cesty
// /agents/executions/{flow} a /agents/environment-summary, NO auth per
// §3.5), nil-seam honest error, arg kontrakt (flow required non-empty
// pre executions; env_summary bez argumentov), tolerantný parse LIVE tvaru
// env-summary (sourceName/sourceContext/vitality/state/errorRate/anomalyRate —
// NIE ingest DTO EnvironmentSummary pre requirement sync) a tool_call event
// {tool, ok, investigation_id}. Issue #253 D2/D6 (S4): uložený dôkaz je PLNÝ
// — všetky zdroje/execúcie/findings, plný prompt, žiadny 512 B strop ani
// "…(+N)"; orezanie patrí prompt-side renderu. Offline (httptest fake Orbit,
// žiadna sieť).

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// orbitHandlerExecJSON — live-shape executions odpoveď (probe 2026-10-21,
// requirement): executedAt/flowName/windowFrom/windowTo + findings s
// kľúčmi severity/description/evidence. Dve execúcie; prvá s dlhým promptom
// (D2: ukladá sa PLNÝ, nie excerpt) a dvoma findings (D6: oba sa
// renderujú — pôvodný render kreslil len prvý), druhá bez findings s krátkym
// promptom. Kľúče timestamp/flow z pôvodného DTO by regresiu neodhalili —
// fixture musí mať reálny tvar API.
func orbitHandlerExecJSON() string {
	longPrompt := strings.Repeat("analyzuj okno a navalaj korelacie ", 60) // >200 runeov
	return `[
	  {"flowName":"regex-error-scanner","status":"ANOMALIES_FOUND",
	   "windowFrom":"2026-10-21T14:00:20Z","windowTo":"2026-10-21T14:05:20Z",
	   "executedAt":"2026-10-21T14:05:31Z","executedAtMillis":1761055531000,
	   "summary":"3 pattern(s) matched in 498 log lines",
	   "findings":[{"severity":"high","description":"Log line contains ERROR keyword (37 match(es))",
	               "evidence":"[2026-10-21T14:05:11Z] component=gitlab-shell subcomponent=gitlab-shell msg=\"Internal API error\" status=404"},
	               {"severity":"medium","description":"Timeout or deadline exceeded detected (3 match(es))"}],
	   "prompt":"` + longPrompt + `"},
	  {"flowName":"prometheus_node_health","status":"failed","executedAt":"2026-10-21T15:05:00Z",
	   "findings":[],"prompt":"kratky prompt"}
	]`
}

// TestMCPToolsRunnerOrbitExecutionsRoutes — orbit_executions →
// OrbitClient.RenderExecutions: reálna cesta /agents/executions/{flow},
// Accept: application/json, ŽIADNY Authorization (§3.5), PLNÝ
// uložený výstup (ts | flow | status | window | findings=N | všetky finding
// identity | plný prompt) + tool_call event. AK-2 (requirement): každý
// riadok začína reálnym timestampom; D6: renderujú sa VŠETKY
// findings (live fixture má 2).
func TestMCPToolsRunnerOrbitExecutionsRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/executions/regex-error-scanner" {
			t.Fatalf("orbit path = %q, očakávam /api/agents/executions/regex-error-scanner", r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Fatalf("Accept = %q, očakávam application/json", r.Header.Get("Accept"))
		}
		if h := r.Header.Get("Authorization"); h != "" {
			t.Fatalf("Authorization poslaný (%q) — Orbit API je bez auth (docs/01 §3.5)", h)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(orbitHandlerExecJSON()))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-orbit",
		orbitObs: ingest.NewOrbitClient(srv.URL+"/api", nil)}

	result, err := r.Run(context.Background(), toolOrbitExecutions, map[string]any{"flow": "regex-error-scanner"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{
		"2026-10-21T14:05:31Z", "regex-error-scanner", "ANOMALIES_FOUND",
		"window=2026-10-21T14:00:20Z..2026-10-21T14:05:20Z",
		"findings=2", "finding=high: Log line contains ERROR keyword (37 match(es))",
		"component=gitlab-shell",
		"prompt=", "kratky prompt", "prometheus_node_health", "findings=0",
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("result neobsahuje %q:\n%s", want, result)
		}
	}
	// AK-2: timestamp je prvý segment KAŽDÉHO riadku (incidentné okno sa dá
	// spojiť s problem_instance len takto).
	for _, ln := range strings.Split(result, "\n") {
		if !strings.HasPrefix(ln, "2026-10-21T") {
			t.Fatalf("riadok nezačína timestampom (AK-2): %q", ln)
		}
	}
	// D2: prompt je uložený PLNÝ (fixture má 60 opakovaní frázy
	// žiadny excerpt strop) a D6: renderujú sa OBA findings.
	if n := strings.Count(result, "analyzuj okno a navalaj korelacie"); n != 60 {
		t.Fatalf("plný prompt má %d/60 fráz (excerpt strop ostal?):\n%s", n, result)
	}
	if !strings.Contains(result, "Timeout or deadline exceeded") {
		t.Fatalf("druhý finding sa NERENDERUJE (D6 data loss):\n%s", result)
	}
	assertOrbitNoTruncationMarkers(t, result)

	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre orbit_executions")
	}
	if e.kv["tool"] != toolOrbitExecutions || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-orbit" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-orbit", e.kv, toolOrbitExecutions)
	}
}

// TestMCPToolsRunnerOrbitExecutionsEmpty — `[]` (live tvar, overený probe
// 2026-10-13) = normálny prázdny výsledok, NIE chyba; ok=true. Od S-C
// (requirement, trieda V) sa nulový výstup serializuje ako citovateľná
// prázdna forma {"text":"empty run history for <flow>","empty":true}.
func TestMCPToolsRunnerOrbitExecutionsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-empty",
		orbitObs: ingest.NewOrbitClient(srv.URL+"/api", nil)}

	result, err := r.Run(context.Background(), toolOrbitExecutions, map[string]any{"flow": "prometheus_node_health"})
	if err != nil {
		t.Fatalf("prázdny zoznam musí byť prázdny výsledok, nie chyba: %v", err)
	}
	const want = `{"text":"empty run history for prometheus_node_health","empty":true}`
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

// TestMCPToolsRunnerOrbitExecutionsArgs — flow required non-empty (chyba
// menuje key, pred akýmkoľvek HTTP callom).
func TestMCPToolsRunnerOrbitExecutionsArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-oargs",
		orbitObs: ingest.NewOrbitClient("http://127.0.0.1:1", nil)}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing flow", map[string]any{}, "flow"},
		{"empty flow", map[string]any{"flow": "   "}, "flow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.Run(context.Background(), toolOrbitExecutions, tc.args); err == nil {
				t.Fatalf("očakávam chybu pre %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), tc.want)
			}
		})
	}
}

// TestMCPToolsRunnerOrbitEnvSummaryRoutes — orbit_env_summary →
// RenderEnvironmentSummary: reálna cesta /agents/environment-summary, ŽIADNY
// Authorization, kompaktné per-source riadky LIVE tvaru (sourceName |
// sourceContext | state | vitality=N | errorRate=R | anomalyRate=R) s
// tolerantným parse extra polí (lastFinding sa NERENDERUJE — 94 KB live
// odpoveď musí vyjsť bounded) + tool_call event.
func TestMCPToolsRunnerOrbitEnvSummaryRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/environment-summary" {
			t.Fatalf("orbit path = %q, očakávam /api/agents/environment-summary", r.URL.Path)
		}
		if h := r.Header.Get("Authorization"); h != "" {
			t.Fatalf("Authorization poslaný (%q) — Orbit API je bez auth (docs/01 §3.5)", h)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sources":[
		  {"sourceName":"tempo","sourceContext":"observability","vitality":0,
		   "state":"SILENT","errorRate":0.8857142857142857,"anomalyRate":0.7058823529411765,
		   "lastFinding":"TOTO SA NESMIE RENDEROVAT","topPattern":"tiez nie","labels":{"a":"b"}},
		  {"sourceName":"kube-apiserver","sourceContext":"kube-system","vitality":2,
		   "state":"NOISY","errorRate":1,"anomalyRate":0.5}
		]}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-env",
		orbitObs: ingest.NewOrbitClient(srv.URL+"/api", nil)}

	// issue body WINS: env_summary nemá povinné argumenty (žiadne).
	result, err := r.Run(context.Background(), toolOrbitEnvSummary, map[string]any{})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	for _, want := range []string{
		"tempo | observability | SILENT | vitality=0 | errorRate=0.886 | anomalyRate=0.706",
		"kube-apiserver | kube-system | NOISY | vitality=2 | errorRate=1 | anomalyRate=0.5",
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("result neobsahuje %q:\n%s", want, result)
		}
	}
	for _, forbidden := range []string{"TOTO SA NESMIE RENDEROVAT", "tiez nie"} {
		if strings.Contains(result, forbidden) {
			t.Fatalf("nekonečne dlhé pole %q preteká do výstupu (bounding zlyhal):\n%s", forbidden, result)
		}
	}
	assertOrbitNoTruncationMarkers(t, result)

	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["tool"] != toolOrbitEnvSummary || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-env" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-env", e.kv, toolOrbitEnvSummary)
	}
}

// TestMCPToolsRunnerOrbitEnvSummaryFull — D2: 150 zdrojov (nad
// bývalý strop 100) sa uloží VŠETKÝCH — 150 riadkov, žiadna tail-keep
// hlavička ani JSON príznak; orezanie patrí prompt-side renderu.
func TestMCPToolsRunnerOrbitEnvSummaryFull(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"sources":[`)
	for i := 0; i < 150; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"sourceName":"src-%03d","state":"NOISY","vitality":1,"errorRate":0.5,"anomalyRate":0.25}`, i)
	}
	sb.WriteString(`]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sb.String()))
	}))
	defer srv.Close()

	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-bound",
		orbitObs: ingest.NewOrbitClient(srv.URL+"/api", nil)}
	result, err := r.Run(context.Background(), toolOrbitEnvSummary, map[string]any{})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if n := len(strings.Split(result, "\n")); n != 150 {
		t.Fatalf("riadkov = %d, očakávam 150 (všetky zdroje):\n%s", n, result)
	}
	for _, want := range []string{"src-000", "src-049", "src-050", "src-149"} {
		if !strings.Contains(result, want) {
			t.Fatalf("uložený dôkaz stratil zdroj %q", want)
		}
	}
	assertOrbitNoTruncationMarkers(t, result)
}

// TestMCPToolsRunnerOrbitNilClientHonestError — nil orbit klient → honest
// nil-seam error per-tool pinned tvarom ("orbit source not configured"), NIE
// panic (parita s loki/prom/tempo, samostatný text — orbit nie je
// observability vrstva).
func TestMCPToolsRunnerOrbitNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-onil"}
	for tool, want := range map[string]string{
		toolOrbitExecutions: "orbit source not configured (nil client); orbit_executions",
		toolOrbitEnvSummary: "orbit source not configured (nil client); orbit_env_summary",
	} {
		_, err := r.Run(context.Background(), tool, map[string]any{"flow": "f"})
		if err == nil {
			t.Fatalf("nil klient pre %s → očakávam honest error", tool)
		}
		if err.Error() != want {
			t.Fatalf("%s nil err = %q, očakávam %q", tool, err.Error(), want)
		}
	}
}

// TestOrbitQueryClientForEmptyNil — prázdna/blank ORBIT_API_BASE → nil klient
// (nil-seam parita s lokiQueryClientFor/tempoQueryClientFor); neprázdna →
// klient.
func TestOrbitQueryClientForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := orbitQueryClientFor(blank); got != nil {
			t.Fatalf("orbitQueryClientFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := orbitQueryClientFor("http://orbit-dev.local/api"); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// assertOrbitNoTruncationMarkers — uložený dôkaz (D2) nesie žiadny
// marker orezania: žiadna review finding tail-keep hlavička, žiadny JSON príznak a
// žiadny "…" excerpt marker (dôkaz pri zbere sa neorezáva).
func assertOrbitNoTruncationMarkers(t *testing.T, out string) {
	t.Helper()
	for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix, "…"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("uložený dôkaz obsahuje marker orezania %q:\n%s", forbidden, out)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
