package main

// AK-1(a) (P-1 S3): DETERMINISTICKÝ test polarity — prom_query
// výsledok nesie `metric help: litellm_deployment_state: … 0 = healthy …` z
// live-shaped /api/v1/metadata. Query tvary sú REÁLNE z frozen fixture
// 70f5bcb8 (ev[11]/[12]/[16]/[18]): value 0 série (healthy), zero-series
// `== 1` counter-proof a zero-series hosted_vllm selector. Fixture sa NEMENÍ
// (pitfall note) — test používa len jej query stringy. Offline httptest
// (žiadny live prometheus-app.example.com).
//
// Neinverzia MODELU nie je deterministicky testovateľná; test dokazuje, že
// správny help text je vo výsledku prítomný a citovateľný (vstup pre lead aj
// verifiera), čo je jediná deterministická časť AK-1.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// promHelpProdText — help text z live Promethea (research_facts U3, 2026-10-22).
const promHelpProdText = "LLM Deployment Analytics - The state of the deployment: 0 = healthy, 1 = partial outage, 2 = complete outage"

// promHelpServer — fake Prom: query_range matrix podľa query tvaru + metadata
// s prod-shaped help textom (kód/telo nastaviteľné pre fail-soft vetvu).
type promHelpServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	metaCode int
	metaBody string
	metaQ    url.Values
}

func newPromHelpServer(t *testing.T) *promHelpServer {
	t.Helper()
	s := &promHelpServer{
		metaCode: http.StatusOK,
		metaBody: `{"status":"success","data":{"litellm_deployment_state":[{"type":"gauge","unit":"","help":"` + promHelpProdText + `"}]}}`,
	}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/metadata":
			s.mu.Lock()
			s.metaQ = r.URL.Query()
			code, body := s.metaCode, s.metaBody
			s.mu.Unlock()
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		case "/api/v1/query_range":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(promHelpMatrix(r.URL.Query().Get("query"))))
		default:
			if strings.HasPrefix(r.URL.Path, "/api/v1/label/") && strings.HasSuffix(r.URL.Path, "/values") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"success","data":["mistral-small-3.2-24b-Instruct-AWQ-W4A16"]}`))
				return
			}
			t.Errorf("neočakávaná prom cesta %q", r.URL.Path)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// promHelpMatrix — matrix odpoveď: zero-series pre `== 1` counter-proof a pre
// hosted_vllm selector (ako fixture 70f5bcb8 ev[12]/[16]); inak 2 vzorky
// hodnoty 0 (healthy populácia, ev[14]/[18]).
func promHelpMatrix(query string) string {
	if strings.Contains(query, "== 1") || strings.Contains(query, "hosted_vllm") {
		return `{"status":"success","data":{"resultType":"matrix","result":[]}}`
	}
	return `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"litellm_deployment_state","litellm_model_name":"mistral-small-3.2-24b-Instruct-AWQ-W4A16"},"values":[[1729512420,"0"],[1729512480,"0"]]}]}}`
}

func (s *promHelpServer) params() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.metaQ
}

func (s *promHelpServer) setMetadata(code int, body string) {
	s.mu.Lock()
	s.metaCode, s.metaBody = code, body
	s.mu.Unlock()
}

// helpRunner — runner s reálnym PromQueryClientom nad fake serverom.
func helpRunner(srv *promHelpServer) *mcpToolsRunner {
	return &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-ak1-metric-help",
		promObs: ingest.NewPromQueryClient(srv.srv.URL, nil),
	}
}

// TestAK1_PromQueryCarriesMetricHelpPolarity — hodnota 0 + prod help text
// (0 = healthy) v tom istom výsledku; help je na TAILI (prežíva obe orezania).
func TestAK1_PromQueryCarriesMetricHelpPolarity(t *testing.T) {
	srv := newPromHelpServer(t)
	r := helpRunner(srv)

	const query = `litellm_deployment_state{litellm_model_name=~".*mistral-small.*"}`
	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": query, "limit": 50})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	if !strings.Contains(out, "| 0 |") {
		t.Fatalf("výsledok nemá vzorky s hodnotou 0:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_deployment_state: ") {
		t.Fatalf("výsledok nemá metric help riadok:\n%s", out)
	}
	if !strings.Contains(out, "0 = healthy") {
		t.Fatalf("help nemá polaritu 0 = healthy:\n%s", out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, "metric help: litellm_deployment_state: ") {
		t.Fatalf("help nie je na taili (posledný riadok = %q)", last)
	}
	q := srv.params()
	if got := q.Get("metric"); got != "^(litellm_deployment_state)$" {
		t.Errorf("metric pattern = %q, očakávam anchored ^(litellm_deployment_state)$", got)
	}
	if got := q.Get("limit"); got != "1" {
		t.Errorf("limit = %q, očakávam 1 (počet mien)", got)
	}
	if got := q.Get("limit_per_metric"); got != "1" {
		t.Errorf("limit_per_metric = %q, očakávam 1", got)
	}
}

// TestAK1_CounterProofZeroSeriesCarriesHelp — `== 1` counter-proof (fixture
// ev[16], 0 sérií) musí niesť polaritu V TEXTE citovateľnej obálky: inak model
// nemá proti čomu overiť, že 0 = healthy (a že == 1 nie je dôkaz unhealthy).
func TestAK1_CounterProofZeroSeriesCarriesHelp(t *testing.T) {
	srv := newPromHelpServer(t)
	r := helpRunner(srv)

	for _, query := range []string{
		`litellm_deployment_state{litellm_model_name=~".*mistral-small.*"} == 1`,
		`litellm_deployment_state{litellm_model_name=~"hosted_vllm/mistral-small.*"}`,
	} {
		t.Run(query, func(t *testing.T) {
			out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": query})
			if err != nil {
				t.Fatalf("prom_query: %v", err)
			}
			if !strings.Contains(out, `"empty":true`) {
				t.Fatalf("zero-series výsledok nie je citovateľná obálka:\n%s", out)
			}
			if !strings.Contains(out, "0 series for ") {
				t.Fatalf("chýba absence veta:\n%s", out)
			}
			if !strings.Contains(out, "metric help: litellm_deployment_state: ") {
				t.Fatalf("counter-proof nemá metric help:\n%s", out)
			}
			if !strings.Contains(out, "0 = healthy") {
				t.Fatalf("counter-proof help nemá polaritu 0 = healthy:\n%s", out)
			}
			if !citation.IsCitableEmpty([]byte(out)) {
				t.Fatal("obálka s help textom musí zostať citovateľná (IsCitableEmpty)")
			}
		})
	}
}

// TestAK1_UnknownMetricHelpUnavailable — neznáma metrika (metadata ju nepozná)
// → explicitné "(unavailable)" (model nesmie hádať význam).
func TestAK1_UnknownMetricHelpUnavailable(t *testing.T) {
	srv := newPromHelpServer(t)
	r := helpRunner(srv)

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "totally_unknown_metric"})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	if !strings.Contains(out, "metric help: totally_unknown_metric: (unavailable)") {
		t.Fatalf("chýba (unavailable) fallback:\n%s", out)
	}
}

// TestAK1_MetadataFailureFailSoft — metadata server 500 → všetky mená
// "(unavailable)", výsledok query ostáva platný (metadata nikdy nezhodia tool).
func TestAK1_MetadataFailureFailSoft(t *testing.T) {
	srv := newPromHelpServer(t)
	r := helpRunner(srv)
	srv.setMetadata(http.StatusInternalServerError, "boom")

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": "litellm_deployment_state"})
	if err != nil {
		t.Fatalf("metadata 500 nesmie zabiť query: %v", err)
	}
	if !strings.Contains(out, `| 0 |`) {
		t.Fatalf("sériové vzorky chýbajú:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_deployment_state: (unavailable)") {
		t.Fatalf("chýba (unavailable) pri zlyhanom fetchi:\n%s", out)
	}
}

// TestAK1_FilteredAbsenceCarriesHelp — filtrovaná cesta (runObsQueryFiltered)
// pri nule zhôd: absence forma nesie help polarity v obálke.
func TestAK1_FilteredAbsenceCarriesHelp(t *testing.T) {
	srv := newPromHelpServer(t)
	r := helpRunner(srv)

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{
		"query":  "litellm_deployment_state",
		"filter": `litellm_model_name="no-such-model"`,
	})
	if err != nil {
		t.Fatalf("prom_query filter: %v", err)
	}
	if !strings.Contains(out, "none matched filter") {
		t.Fatalf("chýba absence veta filtra:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_deployment_state: ") || !strings.Contains(out, "0 = healthy") {
		t.Fatalf("absence forma nemá help s polaritou:\n%s", out)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatal("absence forma s help textom musí zostať citovateľná")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
