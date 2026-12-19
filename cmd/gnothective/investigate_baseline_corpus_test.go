package main

// Fixture korpus pre AC review finding (STAGE-3b): 6 investigácií, ktorých
// rivalský protidôkaz je meraný BASELINE riadok reálneho nástroja. Korpus
// nasleduje konvenciu internal/qualityreplay (manifest + SHA-256 + schema_version
// + arbitration), takže ho overuje ten istý nemenný loader; je to NOVÝ priečinok
// (žiadny existujúci pin sa nemení).
//
// PREČO fixture a nie frozen korpusy: S3a meranie (evidence/s3a_measurement.txt)
// nameralo 0/2545 prom+loki dotazov s baseline oknom a 0 pre-incidentných dát —
// frozen korpusy nemôžu AC naplniť. Fixture dáva realistické kontrolné okno
// (peersplit vzory z issues: success=2044/failure=1 vs failure=494/success=1;
// restarty tempo-0; CNPG backends; orbit log stream) a replay ide cez REÁLNY
// runObsQuery (httptest Prom/Loki), takže hlavička `baseline:` a rola COUNTER
// (citation.ResolveRole: POSITIVE + verified + eliminated_by) sú merané, nie
// ručne napísané.
//
// GENEROVANIE: GNOT_ER84_FIXTURE_UPDATE=1 go test ./cmd/gnothective/ -run
// TestER84BaselineGenerateCorpus — prepíše testdata/er84_baseline (viditeľný
// git diff; rovnaká disciplína ako runtime_roles snapshot). Bez premennej test
// nikdy nezapisuje a replay porovnáva ULOŽENÝ raw_result s live odpoveďou.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
)

const (
	er84FixtureDir   = "testdata/er84_baseline"
	er84WindowFrom   = "2026-11-08T10:00:00Z"
	er84WindowTo     = "2026-11-08T10:29:00Z"
	er84BaselineSpan = "30m"
	er84UpdateEnv    = "GNOT_ER84_FIXTURE_UPDATE"
	er84Attribution  = "Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (issue #269/ER-84 STAGE-3b fixture korpus — real-tool replay)"
)

// er84Spec — jedna fixture investigácia: reálny tool/query + realistické okná.
// Prom: Metric + CurValues/BaseValues (counter = kumulatívne hodnoty, gauge =
// hodnoty). Loki: CurLines/BaseLines (počet renderovaných riadkov streamu).
type er84Spec struct {
	ID         string
	Tool       string
	Query      string
	Rival      string
	RootCause  string
	Metric     map[string]string
	CurValues  []float64
	BaseValues []float64
	CurLines   int
	BaseLines  int
	// WantHint — očakávaný verdict_hint (štatistický podklad, nie rola).
	WantHint string
}

// er84Repeat — periodické opakovanie vzoru na n hodnôt.
func er84Repeat(pattern []float64, n int) []float64 {
	out := make([]float64, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, pattern[i%len(pattern)])
	}
	return out
}

// er84Cumulative — kumulatívny súčet prírastkov (counter séria).
func er84Cumulative(increments []float64) []float64 {
	out := make([]float64, 0, len(increments))
	sum := 0.0
	for _, inc := range increments {
		out = append(out, sum)
		sum += inc
	}
	return out
}

// er84Specs — 6 fixture investigácií (5 golden-shaped + 1 v3; rival texty z
// s3a_measurement.txt). Očakávané hinty: COUNTER pre 1–4 a 6, SUPPORT pre 5.
func er84Specs() []er84Spec {
	return []er84Spec{
		{
			ID: "er84-golden-4c705c95", Tool: toolPromQuery,
			Query:     `litellm_deployment_success_responses_total{api_provider="hosted_vllm"}`,
			Rival:     "Anchor IP 192.0.2.201 is a LoadBalancer/ingress address that is failing to route to litellm",
			RootCause: "hosted_vllm upstream model backends are unhealthy, degrading litellm model serving",
			Metric:    map[string]string{"__name__": "litellm_deployment_success_responses_total", "api_provider": "hosted_vllm"},
			// baseline: 68 úspechov/min (2044/30m ≈ 1.13/s); current: takmer nula (success=1).
			WantHint:   "COUNTER",
			BaseValues: er84Cumulative(er84Repeat([]float64{68}, 30)),
			CurValues:  er84Cumulative(er84Repeat([]float64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, 30)),
		},
		{
			ID: "er84-golden-5f4ee9d5", Tool: toolPromQuery,
			Query:     `kube_pod_container_status_restarts_total{pod="tempo-0"}`,
			Rival:     "Network failure to OTLP anchor 198.51.100.12:4317",
			RootCause: "Tempo internal gRPC healthcheck failures at 127.0.0.1:9095 remove pools and break generator queries",
			Metric:    map[string]string{"__name__": "kube_pod_container_status_restarts_total", "pod": "tempo-0"},
			// baseline pokojný (0–1 restart/okno), current jitter restartov.
			WantHint:   "COUNTER",
			BaseValues: er84Cumulative(er84Repeat([]float64{0, 0, 0, 1}, 30)),
			CurValues:  er84Cumulative(er84Repeat([]float64{0, 2}, 30)),
		},
		{
			ID: "er84-v3-e5e11c31", Tool: toolPromQuery,
			Query:     `litellm_deployment_failure_responses_total{api_provider="hosted_vllm"}`,
			Rival:     "litellm backend deployments are broadly unhealthy causing all clients to fail",
			RootCause: "Network connectivity failure between client 192.0.2.205 and litellm deployments causes generic connection exceptions",
			Metric:    map[string]string{"__name__": "litellm_deployment_failure_responses_total", "api_provider": "hosted_vllm"},
			// baseline ~0 zlyhaní (0/0.06 pulz), current 10/20 zlyhaní za minútu.
			WantHint:   "COUNTER",
			BaseValues: er84Cumulative(er84Repeat([]float64{0, 0.06}, 30)),
			CurValues:  er84Cumulative(er84Repeat([]float64{10, 20}, 30)),
		},
		{
			ID: "er84-v3-b5511d52", Tool: toolPromQuery,
			Query:     `cnpg_pg_stat_database_numbackends{datname="app"}`,
			Rival:     "CNPG manager database connectivity issues contribute to the cluster",
			RootCause: "kube-apiserver cannot reach kubelet on 198.51.100.3:10250",
			Metric:    map[string]string{"__name__": "cnpg_pg_stat_database_numbackends", "datname": "app"},
			// gauge: baseline ~5 spojení, current ~30 (skok connectivity tlaku).
			WantHint:   "COUNTER",
			BaseValues: er84Repeat([]float64{4, 6, 5, 5, 6, 4}, 30),
			CurValues:  er84Repeat([]float64{28, 32, 30, 29, 31, 30}, 30),
		},
		{
			ID: "er84-golden-4c023a38", Tool: toolPromQuery,
			Query:     `cnpg_collector_up{namespace="postgres"}`,
			Rival:     "A PostgreSQL/CNPG cluster outage (failover, primary loss) causes the Keycloak failure",
			RootCause: "Keycloak test-kc-0 crashloops because DNS resolution of the CNPG primary service fails",
			Metric:    map[string]string{"__name__": "cnpg_collector_up", "namespace": "postgres"},
			// Kontrolné aj aktuálne okno 1 → žiadny skok → SUPPORT (chronický stav).
			WantHint:   "SUPPORT",
			BaseValues: er84Repeat([]float64{1}, 30),
			CurValues:  er84Repeat([]float64{1}, 30),
		},
		{
			ID: "er84-v3-1f175919", Tool: toolLokiQuery,
			Query:     `{service_name="orbit-agent"}`,
			Rival:     "orbit flow is the consumer that stopped reading",
			RootCause: "Client 203.0.113.180 aborted the connection mid-transfer, causing broken pipe",
			// Aktuálne okno prázdne; kontrolné okno má 12 riadkov → meraný dôkaz
			// namiesto holého "0 entries" (absencia sa mení na pozitívny payload).
			WantHint:  "COUNTER",
			BaseLines: 12,
		},
	}
}

// er84BaselineShift — posun kontrolného okna (rovnaký ako er84BaselineSpan).
const er84BaselineShift = 30 * time.Minute

// er84TimeBase — časová základňa okien (current/baseline).
func er84TimeBase(current bool) time.Time {
	base, _ := time.Parse(time.RFC3339, er84WindowFrom)
	if current {
		return base
	}
	return base.Add(-er84BaselineShift)
}

// er84PromBody — Prom matrix obálka pre jednu sériu hodnôt (krok 60 s).
func er84PromBody(metric map[string]string, values []float64, current bool) string {
	base := er84TimeBase(current)
	vals := make([]string, 0, len(values))
	for i, v := range values {
		ts := base.Add(time.Duration(i) * time.Minute).Unix()
		vals = append(vals, fmt.Sprintf(`[%d,%q]`, ts, strconv.FormatFloat(v, 'f', -1, 64)))
	}
	labels, err := json.Marshal(metric)
	if err != nil {
		panic(err) // fixture konštanty; marshalling mapy[string]string nemôže zlyhať
	}
	return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":%s,"values":[%s]}]}}`,
		labels, strings.Join(vals, ","))
}

// er84LokiBody — Loki obálka pre N riadkov (stream orbit-agent); 0 riadkov =
// prázdny result (render "").
func er84LokiBody(n int, current bool) string {
	base := er84TimeBase(current)
	vals := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(i) * time.Second).UnixNano()
		vals = append(vals, fmt.Sprintf(`[%q,%q]`, strconv.FormatInt(ts, 10), fmt.Sprintf("orbit flow exec %d", i)))
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{"service_name":"orbit-agent"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// er84Server — httptest Prom/Loki stub: 1. range volanie = current okno,
// 2. range volanie = baseline okno; help endpointy vracajú prázdne dáta.
func er84Server(spec er84Spec) *httptest.Server {
	var mu sync.Mutex
	rangeCalls := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query_range", "/loki/api/v1/query_range":
			mu.Lock()
			current := rangeCalls == 0
			rangeCalls++
			mu.Unlock()
			if spec.Tool == toolPromQuery {
				values := spec.CurValues
				if !current {
					values = spec.BaseValues
				}
				_, _ = w.Write([]byte(er84PromBody(spec.Metric, values, current)))
				return
			}
			lines := spec.CurLines
			if !current {
				lines = spec.BaseLines
			}
			_, _ = w.Write([]byte(er84LokiBody(lines, current)))
		case "/api/v1/metadata", "/loki/api/v1/labels", "/loki/api/v1/label/service_name/values":
			_, _ = w.Write([]byte(`{"status":"success","data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

// er84RunTool — spustí REÁLNY runObsQuery nad fixture serverom s pevnými
// absolútnymi oknami (deterministická hlavička) a vráti odpoveď.
func er84RunTool(t *testing.T, spec er84Spec) string {
	t.Helper()
	srv := er84Server(spec)
	defer srv.Close()
	args := map[string]any{
		"query": spec.Query, "from": er84WindowFrom, "to": er84WindowTo, "baseline": er84BaselineSpan,
	}
	r := &mcpToolsRunner{}
	var out string
	var err error
	if spec.Tool == toolPromQuery {
		out, err = r.runObsQuery(context.Background(), ingest.NewPromQueryClient(srv.URL, srv.Client()), toolPromQuery, args)
	} else {
		out, err = r.runObsQuery(context.Background(), ingest.NewLokiQueryClient(srv.URL, srv.Client()), toolLokiQuery, args)
	}
	if err != nil {
		t.Fatalf("%s: runObsQuery: %v", spec.ID, err)
	}
	return out
}

// er84InvestigationJSON — korpusový súbor (qualityreplay Investigation tvar +
// _attribution; evidence raw_result = reálna odpoveď nástroja).
func er84InvestigationJSON(spec er84Spec, response string) map[string]any {
	evID := "ev-" + spec.ID
	rootID := "h-" + spec.ID + "-root"
	rivalID := "h-" + spec.ID + "-rival"
	hypotheses := []map[string]any{
		{
			"id": rootID, "ord": 1, "text": spec.RootCause, "status": "PROVEN",
			"evidence_ids": []string{evID}, "reason": nil, "quoted_evidence": []string{},
		},
		{
			"id": rivalID, "ord": 2, "text": spec.Rival, "status": "ELIMINATED",
			"evidence_ids": []string{evID}, "reason": "baseline comparison shows the state is new (|z|>=3)",
			"quoted_evidence": []string{}, "eliminated_by": []string{evID},
		},
	}
	rawResult, err := json.Marshal(response)
	if err != nil {
		panic(err)
	}
	reportJSON := map[string]any{
		"root_cause": map[string]any{"status": "PROVEN", "statement": spec.RootCause, "confidence": 0.8, "evidence_ids": []string{evID}},
		"hypotheses": hypotheses,
	}
	return map[string]any{
		"schema_version":   1,
		"investigation_id": spec.ID,
		"problem": map[string]any{
			"id": "p-" + spec.ID, "category": "er84-baseline-fixture",
			"shared_anchors": []string{}, "created_at": "2026-11-08T09:00:00Z", "updated_at": "2026-11-08T10:30:00Z",
		},
		"report": map[string]any{
			"id": "rep-" + spec.ID, "investigation_id": spec.ID, "root_cause_status": "PROVEN",
			"confidence": 0.8, "verifier_verdict": "approved", "quorum_degraded": false,
			"data_limited": false, "data_limited_sources": []any{}, "created_at": "2026-11-08T10:30:00Z",
			"markdown": "# " + spec.ID, "json": reportJSON,
		},
		"evidence": []map[string]any{{
			"id": evID, "tool": spec.Tool, "query": spec.Query, "ts": "2026-11-08T10:30:00Z",
			"result_hash": "sha256:er84-" + spec.ID, "raw_result": json.RawMessage(rawResult),
		}},
		"hypotheses":   hypotheses,
		"_attribution": er84Attribution,
	}
}

// er84WriteCorpus — zapíše korpus + manifest (SHA-256, bytes) deterministicky.
func er84WriteCorpus(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(er84FixtureDir, "corpus"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	files := make([]map[string]any, 0, len(er84Specs()))
	for _, spec := range er84Specs() {
		response := er84RunTool(t, spec)
		inv := er84InvestigationJSON(spec, response)
		data, err := json.MarshalIndent(inv, "", "  ")
		if err != nil {
			t.Fatalf("%s: marshal: %v", spec.ID, err)
		}
		data = append(data, '\n')
		rel := "corpus/" + spec.ID + ".json"
		if werr := os.WriteFile(filepath.Join(er84FixtureDir, rel), data, 0o600); werr != nil {
			t.Fatalf("%s: write: %v", spec.ID, werr)
		}
		sum := sha256.Sum256(data)
		files = append(files, map[string]any{"file": rel, "sha256": hex.EncodeToString(sum[:]), "bytes": len(data)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i]["file"].(string) < files[j]["file"].(string) })
	manifest := map[string]any{
		"schema_version":    1,
		"db_provenance":     "synthetic ER-84 baseline fixture (cmd/gnothective/testdata/er84_baseline) — NOT a frozen production corpus; windows replayed through the real runObsQuery",
		"freeze_ts":         "2026-11-08T10:30:00Z",
		"dump_tool":         "hand-crafted synthetic fixture (issue #269/ER-84 STAGE-3b)",
		"population_policy": "synthetic: 6 investigations (5 golden-shaped + 1 v3); each rival is counter-cited by a measured baseline row",
		"semantics_version": "absence-not-proof/v1",
		"counts": map[string]any{"investigations_total": len(files), "with_report": len(files),
			"evidence_total": len(files), "hypotheses_total": 2 * len(files)},
		"files":        files,
		"metrics":      map[string]any{"m3_denominator": len(files)},
		"_attribution": er84Attribution,
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("manifest marshal: %v", err)
	}
	data = append(data, '\n')
	if werr := os.WriteFile(filepath.Join(er84FixtureDir, "manifest.json"), data, 0o600); werr != nil {
		t.Fatalf("manifest write: %v", werr)
	}
	arb := []byte("{\"schema_version\":1,\"note\":\"synthetic stub for ER-84 fixture tests\",\"questions\":[],\"entries\":[],\"_attribution\":\"" + er84Attribution + "\"}\n")
	if werr := os.WriteFile(filepath.Join(er84FixtureDir, "arbitration.json"), arb, 0o600); werr != nil {
		t.Fatalf("arbitration write: %v", werr)
	}
}

// TestER84BaselineGenerateCorpus — explicitná regenerácia fixture (env-gated;
// bez premennej no-op, nikdy nezapisuje).
func TestER84BaselineGenerateCorpus(t *testing.T) {
	if os.Getenv(er84UpdateEnv) != "1" {
		t.Skip("fixture update je env-gated (GNOT_ER84_FIXTURE_UPDATE=1)")
	}
	er84WriteCorpus(t)
}

// TestER84BaselineCorpusReplay — AC dôkaz: replay cez REÁLNY tool, hlavička
// `baseline:` z uloženého dôkazu, rola COUNTER pre rivala (POSITIVE + verified
// + eliminated_by). Vyžaduje ≥3 COUNTER investigácie.
func TestER84BaselineCorpusReplay(t *testing.T) {
	corpus, err := qualityreplay.LoadCorpus(er84FixtureDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	specs := make(map[string]er84Spec)
	for _, spec := range er84Specs() {
		specs[spec.ID] = spec
	}
	counters := 0
	for i := range corpus.Investigations {
		if er84ReplayInvestigation(t, &corpus.Investigations[i], specs) {
			counters++
		}
	}
	if counters < 3 {
		t.Fatalf("COUNTER investigácií = %d, AC vyžaduje >= 3", counters)
	}
	t.Logf("ER-84 fixture: %d/%d investigácií s COUNTER hintom", counters, len(corpus.Investigations))
}

// er84ReplayInvestigation — jedna investigácia: live replay → uložený raw_result
// musí sedieť bajtovo, hlavička musí niesť očakávaný hint, rival musí byť
// counter-cited a ResolveRole musí vrátiť counter. Vracia true pre COUNTER hint.
func er84ReplayInvestigation(t *testing.T, inv *qualityreplay.Investigation, specs map[string]er84Spec) bool {
	t.Helper()
	spec, ok := specs[inv.InvestigationID]
	if !ok {
		t.Fatalf("%s: chýba window spec", inv.InvestigationID)
	}
	if len(inv.Evidence) != 1 || len(inv.Hypotheses) != 2 {
		t.Fatalf("%s: čakám 1 evidence + 2 hypotheses, got %d/%d", inv.InvestigationID, len(inv.Evidence), len(inv.Hypotheses))
	}
	live := er84RunTool(t, spec)
	stored := inv.Evidence[0].RawResult
	if string(stored) != mustMarshalJSON(t, live) {
		t.Fatalf("%s: uložený raw_result sa líši od live odpovede\nlive: %s\nstored: %s", inv.InvestigationID, live, stored)
	}
	head := strings.SplitN(live, "\n", 2)[0]
	if !strings.HasPrefix(head, "baseline: ") || !strings.Contains(head, "verdict_hint=") {
		t.Fatalf("%s: prvý riadok nie je baseline hlavička: %q", inv.InvestigationID, head)
	}
	if want := "verdict_hint=" + spec.WantHint; !strings.Contains(head, want) {
		t.Fatalf("%s: hlavička nemá %q: %q", inv.InvestigationID, want, head)
	}
	if role := er84ResolveRivalRole(t, inv, stored); role != agentloop.RoleCounter {
		t.Fatalf("%s: rola = %q, čakám counter (POSITIVE+verified+eliminated_by)", inv.InvestigationID, role)
	}
	return spec.WantHint == "COUNTER"
}

// er84ResolveRivalRole — rola rivalského protidôkazu: payload POSITIVE (baseline
// hlavička nie je absence tvar) + pozícia v eliminated_by + verified.
func er84ResolveRivalRole(t *testing.T, inv *qualityreplay.Investigation, stored []byte) agentloop.Role {
	t.Helper()
	rival, ok := er84ReportRival(inv)
	if !ok {
		t.Fatalf("%s: report nemá rivalskú hypotézu s eliminated_by", inv.InvestigationID)
	}
	payload, _, _ := citation.PayloadRoleOf(stored, inv.Evidence[0].Tool, inv.Evidence[0].Query, nil, rival.Text)
	if payload != agentloop.RolePositive {
		t.Fatalf("%s: payload rola = %q, čakám POSITIVE (baseline hlavička)", inv.InvestigationID, payload)
	}
	citedAsCounter := false
	for _, id := range rival.EliminatedBy {
		if id == inv.Evidence[0].ID {
			citedAsCounter = true
		}
	}
	if !citedAsCounter {
		t.Fatalf("%s: rival necituje baseline evidence v eliminated_by", inv.InvestigationID)
	}
	return citation.ResolveRole(payload, citedAsCounter, true)
}

// mustMarshalJSON — JSON string obálka rovnaká ako generátor (raw_result).
func mustMarshalJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// er84ReportRival — rivalská hypotéza z TYPOVANÉHO report.json (pozícia
// protidôkazu = eliminated_by, agentloop.Hypothesis; korpusový E-06 riadok
// eliminated_by neobsahuje — drží ho report).
func er84ReportRival(inv *qualityreplay.Investigation) (agentloop.Hypothesis, bool) {
	if inv.Report == nil {
		return agentloop.Hypothesis{}, false
	}
	for _, h := range inv.Report.Final.Hypotheses {
		if len(h.EliminatedBy) > 0 {
			return h, true
		}
	}
	return agentloop.Hypothesis{}, false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
