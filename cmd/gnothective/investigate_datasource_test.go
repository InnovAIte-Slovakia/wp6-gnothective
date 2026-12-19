// Testy requirement — cmd adaptér datasource kontextu
// investigationExecutor.dataSourceContextFor (Loki /labels + /label/<n>/values →
// EN blok do prvej user správy) + soft-fail degradácia (AK-3). Offline
// (httptest stub Loki + scripted LLM), žiadna sieť, žiadna DB. Vzor:
// investigate_mcp_test.go (httptest stub), investigate_runner_test.go (scripted
// LLM + montáž executora); AK-3 closed-listener vzor main_workers_db_test.go.
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// dsFinalReport — minimálny skript konca behu (jedna odpoveď leada).
const dsFinalReport = `{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`

// dsCaptureLLM — offline agentloop.LLMClient so zachytávaním requestov (prvá
// user správa = prompt kontrakt) + skript odpovedí (vyčerpaný skript = chyba,
// rovnaký princíp ako ct8ScriptedLLM).
type dsCaptureLLM struct {
	mu   sync.Mutex
	reqs []agentloop.LLMRequest
	resp []string
	i    int
}

func (l *dsCaptureLLM) Complete(_ context.Context, req agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, req)
	if l.i >= len(l.resp) {
		return agentloop.LLMResponse{}, fmt.Errorf("ds: neočakávaný LLM call %d (skript vyčerpaný)", l.i)
	}
	r := l.resp[l.i]
	l.i++
	return agentloop.LLMResponse{Content: r}, nil
}

func (l *dsCaptureLLM) CompleteWithFallback(ctx context.Context, _ []string,
	req agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	resp, err := l.Complete(ctx, req)
	return resp, "", err
}

// dsFirstUser — content prvej user správy prvého requestu.
func dsFirstUser(t *testing.T, llm *dsCaptureLLM) string {
	t.Helper()
	llm.mu.Lock()
	defer llm.mu.Unlock()
	if len(llm.reqs) == 0 {
		t.Fatal("LLM nedostal žiaden request")
	}
	for _, m := range llm.reqs[0].Messages {
		if m.Role == "user" {
			return m.Content
		}
	}
	t.Fatal("prvý request nemá user správu")
	return ""
}

// dsLokiServer — stub Loki: presné JSON telá podľa path (ostatné → 404).
// /labels a /label/<n>/values telá sa podávajú NEsortované — render musí
// zoradiť sám (deterministický prompt).
func dsLokiServer(t *testing.T, bodies map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// dsExecutor — montáž investigationExecutor pre datasource testy (fake evidence/
// report repozitáre, žiadna DB). lokiObs sa nastavuje v jednotlivých testoch.
func dsExecutor(t *testing.T, llm agentloop.LLMClient) *investigationExecutor {
	t.Helper()
	return &investigationExecutor{
		llm:          llm,
		repos:        store.Repos{Evidence: &fakeEvidenceRepo{}, Reports: &fakeReportRepo{}},
		alloc:        newInvestigateSlotAllocator(ct8Cfg(), nil),
		log:          invLogger{log: discardLogger()},
		tokenBudget:  100000,
		chains:       modelconfig.Load(os.LookupEnv).Map(),
		toolRegistry: tools.NewCatalog(),
	}
}

// dsInput — UUID investigation/cluster (ReportSink.Save parsuje UUID — reťazec
// by zhodil zápis a out.Err by nebol nil z nesprávneho dôvodu).
func dsInput() investigate.ExecutionInput {
	return investigate.ExecutionInput{
		InvestigationID: store.NewID().String(),
		ClusterID:       store.NewID().String(),
		Attempt:         1,
	}
}

// TestDataSourceContextFor_RendersLokiInventoryInPrompt (AK-1): stub Loki
// s labelmi + hodnotami ⇒ Run vyplní Config.DataSourceContext a prvá user
// správa nesie DATASOURCE CONTEXT s ≥1 reálnym labelom, príkladmi LogQL
// z reálnych hodnôt a anti-wildcard pravidlom.
func TestDataSourceContextFor_RendersLokiInventoryInPrompt(t *testing.T) {
	srv := dsLokiServer(t, map[string]string{
		"/loki/api/v1/labels":                    `{"status":"success","data":["service_name","namespace"]}`,
		"/loki/api/v1/label/service_name/values": `{"status":"success","data":["orbit-agent","gitaly"]}`,
		"/loki/api/v1/label/namespace/values":    `{"status":"success","data":["prod"]}`,
	})
	llm := &dsCaptureLLM{resp: []string{dsFinalReport}}
	exec := dsExecutor(t, llm)
	exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

	out := exec.Run(t.Context(), dsInput())
	if out.Err != nil {
		t.Fatalf("Run Err=%v, čakal nil (datasource kontext nesmie zhodiť beh)", out.Err)
	}

	first := dsFirstUser(t, llm)
	for _, want := range []string{
		"DATASOURCE CONTEXT",
		"- Available Loki labels: namespace, service_name",
		"- service_name values: gitaly, orbit-agent",
		"- namespace values: prod",
		`- Example LogQL: {service_name="gitaly"} | logfmt | level="error"`,
		`- Example LogQL: {namespace="prod", service_name="gitaly"} | logfmt`,
		`- Example LogQL: {service_name="orbit-agent"} |= "timeout"`,
		"never use empty wildcard selectors",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
}

// TestDataSourceContextFor_LokiDownDegradesAndRunContinues (AK-3): zatvorený
// listener (vzor main_workers_db_test.go) ⇒ dataSourceContextFor vráti ""
// (soft-fail + WARN), prompt ostane bez sekcie a investigácia dobehne
// s out.Err == nil (degradácia, nie fatal).
func TestDataSourceContextFor_LokiDownDegradesAndRunContinues(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()

	llm := &dsCaptureLLM{resp: []string{dsFinalReport}}
	cl := &captureLogger{}
	exec := dsExecutor(t, llm)
	exec.log = cl
	exec.lokiObs = ingest.NewLokiQueryClient(closed.URL, nil)

	// (a) adaptér priamo: nedostupný Loki → "" (žiadna chyba von).
	if got := exec.dataSourceContextFor(t.Context(), ""); got != "" {
		t.Fatalf("dataSourceContextFor pri nedostupnom Loki = %q, chcelo sa \"\"", got)
	}
	foundWarn := false
	for _, w := range cl.warns {
		if strings.HasPrefix(w.msg, "datasource context:") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Errorf("soft-fail musí WARN-ovať (degradácia pozorovateľná), warns=%v", cl.warns)
	}

	// (b) plný beh: prompt bez sekcie + beh dobehne.
	out := exec.Run(t.Context(), dsInput())
	if out.Err != nil {
		t.Fatalf("Run Err=%v, čakal nil (AK-3: Loki down nesmie zablokovať investigáciu)", out.Err)
	}
	if first := dsFirstUser(t, llm); strings.Contains(first, "DATASOURCE CONTEXT") {
		t.Fatalf("degradovaný prompt nesmie niesť datasource sekciu:\n%s", first)
	}
}

// TestDataSourceContextFor_EmptyLabelsIsByteIdenticalNoOp: Loki beží, ale vracia
// prázdny zoznam labelov → "" → prompt byte-identický s behom bez Loki klienta
// (nil klient; produkčná cesta lokiQueryClientFor("")). No-op guarantee na cmd
// úrovni (testuje sa CELÝ prvý LLM request, nielen user správa).
func TestDataSourceContextFor_EmptyLabelsIsByteIdenticalNoOp(t *testing.T) {
	srv := dsLokiServer(t, map[string]string{
		"/loki/api/v1/labels": `{"status":"success","data":[]}`,
	})
	llmEmpty := &dsCaptureLLM{resp: []string{dsFinalReport}}
	llmNil := &dsCaptureLLM{resp: []string{dsFinalReport}}
	execEmpty := dsExecutor(t, llmEmpty)
	execEmpty.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
	execNil := dsExecutor(t, llmNil)
	execNil.lokiObs = lokiQueryClientFor("") // produkčná nil cesta (prázdna baseURL)
	if execNil.lokiObs != nil {
		t.Fatal("prázdna baseURL musí dať nil klienta")
	}

	in := dsInput()
	if out := execEmpty.Run(t.Context(), in); out.Err != nil {
		t.Fatalf("Run (empty tenant) Err=%v, čakal nil", out.Err)
	}
	if out := execNil.Run(t.Context(), in); out.Err != nil {
		t.Fatalf("Run (nil klient) Err=%v, čakal nil", out.Err)
	}
	if first := dsFirstUser(t, llmEmpty); strings.Contains(first, "DATASOURCE CONTEXT") {
		t.Fatalf("prázdne labely nesmú renderovať sekciu:\n%s", first)
	}

	llmEmpty.mu.Lock()
	llmNil.mu.Lock()
	defer llmEmpty.mu.Unlock()
	defer llmNil.mu.Unlock()
	if !reflect.DeepEqual(llmEmpty.reqs[0], llmNil.reqs[0]) {
		t.Fatalf("no-op porušený: prázdny datasource kontext zmenil prompt\nempty: %+v\nnil:   %+v",
			llmEmpty.reqs[0], llmNil.reqs[0])
	}
}

// TestDataSourceContextFor_CapsAndSoftLimit — stropy bloku (requirement): ≤20 labelov
// ≤10 hodnôt na label, celý blok ≤2 KB (soft — RULE riadok ostáva celý aj po
// skrátení zoznamov).
func TestDataSourceContextFor_CapsAndSoftLimit(t *testing.T) {
	t.Run("label strop 20", func(t *testing.T) {
		labels := make([]string, 0, 25)
		for i := 0; i < 25; i++ {
			labels = append(labels, fmt.Sprintf("label_%02d", i))
		}
		srv := dsLokiServer(t, map[string]string{
			"/loki/api/v1/labels": fmt.Sprintf(`{"status":"success","data":%s}`, dsJSON(labels)),
		})
		exec := dsExecutor(t, &dsCaptureLLM{})
		exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

		block := exec.dataSourceContextFor(t.Context(), "")
		if strings.Contains(block, "label_24") || !strings.Contains(block, "label_19") {
			t.Errorf("label strop: blok musí mať presne 20 labelov (label_00..19):\n%s", block)
		}
		if !strings.Contains(block, "never use empty wildcard selectors") {
			t.Errorf("RULE riadok musí byť vždy v bloku:\n%s", block)
		}
	})

	t.Run("hodnotový strop 10", func(t *testing.T) {
		values := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			values = append(values, fmt.Sprintf("v%02d", i))
		}
		srv := dsLokiServer(t, map[string]string{
			"/loki/api/v1/labels":                    `{"status":"success","data":["service_name"]}`,
			"/loki/api/v1/label/service_name/values": fmt.Sprintf(`{"status":"success","data":%s}`, dsJSON(values)),
		})
		exec := dsExecutor(t, &dsCaptureLLM{})
		exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

		block := exec.dataSourceContextFor(t.Context(), "")
		if strings.Contains(block, "v10") || !strings.Contains(block, "v09") {
			t.Errorf("hodnotový strop: blok musí mať presne 10 hodnôt (v00..v09):\n%s", block)
		}
	})

	t.Run("2KB soft cap orezáva zoznamy, nikdy RULE", func(t *testing.T) {
		huge := make([]string, 0, 10)
		for i := 0; i < 10; i++ {
			huge = append(huge, strings.Repeat("x", 400))
		}
		srv := dsLokiServer(t, map[string]string{
			"/loki/api/v1/labels":                    `{"status":"success","data":["service_name"]}`,
			"/loki/api/v1/label/service_name/values": fmt.Sprintf(`{"status":"success","data":%s}`, dsJSON(huge)),
		})
		exec := dsExecutor(t, &dsCaptureLLM{})
		exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

		block := exec.dataSourceContextFor(t.Context(), "")
		if len(block) > maxDataSourceContextBytes {
			t.Errorf("blok %d bajtov > soft cap %d", len(block), maxDataSourceContextBytes)
		}
		if !strings.Contains(block, "never use empty wildcard selectors") {
			t.Errorf("RULE riadok sa nesmie orezať:\n%s", block)
		}
		if !strings.Contains(block, "- Available Loki labels: service_name") {
			t.Errorf("hlavička + labely musia ostať:\n%s", block)
		}
	})
}

// dsJSON — []string → JSON pole (test fixture pre stub telá).
func dsJSON(items []string) string {
	parts := make([]string, 0, len(items))
	for _, s := range items {
		parts = append(parts, fmt.Sprintf("%q", s))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// dsLokiCountingServer — stub Loki s počítadlom VŠETKÝCH requestov (TTL cache
// testy: koľkokrát sa reálne šlo na Loki). Počítadlo atomické (server gorutina
// vs test gorutina, race-clean). Jeden úspešný probe = 3 requesty (labels +
// service_name values + namespace values).
func dsLokiCountingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/loki/api/v1/labels":
			_, _ = w.Write([]byte(`{"status":"success","data":["namespace","service_name"]}`))
		case "/loki/api/v1/label/service_name/values":
			_, _ = w.Write([]byte(`{"status":"success","data":["gitaly","orbit-agent"]}`))
		case "/loki/api/v1/label/namespace/values":
			_, _ = w.Write([]byte(`{"status":"success","data":["prod"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestDataSourceCache_TTLServesRepeatedCallsFromCache — dva behy v rámci TTL:
// Loki sa kontaktuje presne RAZ (F-311 „cache s TTL"; in-memory cache je
// zdieľaná cez executor singleton = naprieč behmi).
func TestDataSourceCache_TTLServesRepeatedCallsFromCache(t *testing.T) {
	srv, hits := dsLokiCountingServer(t)
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

	first := exec.dataSourceContextFor(t.Context(), "")
	if first == "" {
		t.Fatal("prvý probe musí vyprodukovať blok")
	}
	second := exec.dataSourceContextFor(t.Context(), "")
	if second != first {
		t.Fatalf("druhé volanie (fresh cache) musí dať identický blok:\nfirst:  %q\nsecond: %q", first, second)
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("Loki requestov = %d, chcelo sa 3 (jeden probe: labels + service_name + namespace)", got)
	}
}

// TestDataSourceCache_ExpiryRefetches — po expirácii TTL sa inventár obnoví
// refetchom (injectnuteľný clock, žiadny time.Sleep — vzor JWKS cache).
func TestDataSourceCache_ExpiryRefetches(t *testing.T) {
	srv, hits := dsLokiCountingServer(t)
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	exec.dsCache.clock = func() time.Time { return now } // seam (nil → time.Now)

	if got := exec.dataSourceContextFor(t.Context(), ""); got == "" {
		t.Fatal("prvý probe musí vyprodukovať blok")
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("po prvom probe requestov = %d, chcelo sa 3", got)
	}
	// V rámci TTL → cache hit (žiadny nový request).
	_ = exec.dataSourceContextFor(t.Context(), "")
	if got := hits.Load(); got != 3 {
		t.Fatalf("v rámci TTL requestov = %d, chcelo sa 3 (cache hit)", got)
	}
	// Za TTL → refetch.
	now = now.Add(dataSourceCacheTTL + time.Second)
	if got := exec.dataSourceContextFor(t.Context(), ""); got == "" {
		t.Fatal("po expirácii musí refetch vyprodukovať blok")
	}
	if got := hits.Load(); got != 6 {
		t.Errorf("po expirácii requestov = %d, chcelo sa 6 (druhý probe)", got)
	}
}

// TestDataSourceCache_FreshCacheServesWhenLokiDown — fresh cache + nedostupný
// Loki → sekcia sa servíruje z cache (norm-literal: cache platí svoj TTL);
// degradačná veta „pri výpadku sa sekcia vynechá" platí pre studenú/expirovanú
// cache (viď ExpiredCacheNeverServesStaleOnError).
func TestDataSourceCache_FreshCacheServesWhenLokiDown(t *testing.T) {
	srv, _ := dsLokiCountingServer(t)
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

	first := exec.dataSourceContextFor(t.Context(), "")
	if first == "" {
		t.Fatal("prvý probe musí vyprodukovať blok")
	}
	srv.Close() // Loki padol; cache ostáva fresh (TTL 5 min)
	second := exec.dataSourceContextFor(t.Context(), "")
	if second != first {
		t.Fatalf("fresh cache musí servírovať blok aj pri padnutom Loki:\nfirst:  %q\nsecond: %q", first, second)
	}
}

// TestDataSourceCache_ExpiredCacheNeverServesStaleOnError — expirovaná cache +
// Loki down → "" (nikdy stale; norm-literal degradácia, AK-3 byte-identické).
func TestDataSourceCache_ExpiredCacheNeverServesStaleOnError(t *testing.T) {
	srv, _ := dsLokiCountingServer(t)
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	exec.dsCache.clock = func() time.Time { return now }

	if got := exec.dataSourceContextFor(t.Context(), ""); got == "" {
		t.Fatal("prvý probe musí vyprodukovať blok")
	}
	srv.Close()
	now = now.Add(dataSourceCacheTTL + time.Second) // expirácia
	if got := exec.dataSourceContextFor(t.Context(), ""); got != "" {
		t.Fatalf("expirovaná cache + Loki down musí dať \"\" (žiadny stale), dostali sme %q", got)
	}
}

// --- requirement S2: anchor ranking service_name hodnôt ---

// dsRankServer — stub Loki pre ranking testy: label service_name s hodnotami
// podanými v tomto poradí (render si ich triedi/radí sám — poradie Lokiho nie
// je kontrakt). Bez namespace (ranking testy sa zameriavajú na service_name).
func dsRankServer(t *testing.T, values []string) *httptest.Server {
	t.Helper()
	return dsLokiServer(t, map[string]string{
		"/loki/api/v1/labels":                    `{"status":"success","data":["service_name"]}`,
		"/loki/api/v1/label/service_name/values": fmt.Sprintf(`{"status":"success","data":%s}`, dsJSON(values)),
	})
}

// dsExecutorWithAnchors — dsExecutor + fake Clusters/Problems: klaster nesie
// sharedAnchors, voliteľný jeden člen nesie memberAnchors (oba zdroje anchor
// tokenov z produkčnej cesty anchorTokensFor). Vráti executora + string id
// klastra (pre volanie dataSourceContextFor).
func dsExecutorWithAnchors(t *testing.T, llm agentloop.LLMClient, sharedAnchors, memberAnchors []byte) (*investigationExecutor, string) {
	t.Helper()
	clusterID := store.NewID()
	problems := newFakeProblems()
	clusters := newFakeClusters()
	if err := clusters.Create(t.Context(), store.ProblemCluster{
		ID: clusterID, Category: "k8s", SharedAnchors: sharedAnchors,
	}); err != nil {
		t.Fatalf("fake clusters Create: %v", err)
	}
	if len(memberAnchors) > 0 {
		instID := store.NewID()
		if err := problems.Create(t.Context(), store.ProblemInstance{
			ID: instID, Fingerprint: "fp-" + instID.String(), Anchors: memberAnchors,
		}); err != nil {
			t.Fatalf("fake problems Create: %v", err)
		}
		if err := clusters.AddMember(t.Context(), store.ClusterMember{
			ClusterID: clusterID, ProblemInstanceID: instID,
		}); err != nil {
			t.Fatalf("fake clusters AddMember: %v", err)
		}
	}
	exec := dsExecutor(t, llm)
	exec.repos.Clusters = clusters
	exec.repos.Problems = problems
	return exec, clusterID.String()
}

// TestDataSourceContextFor_RanksServiceNameByAnchors (requirement S2
// CR-187-2 P1 acceptance c): service_name hodnoty sa pred stropom 10 RADIA
// podľa relevancie voči anchorom klastra (SharedAnchors + členské Anchors) —
// long-tail služby (alfabeticky za prvými 10 / za argocd) prežijú strop a idú
// prvé. Bez dát o klastri = byte-identický abecedný blok (pôvodné správanie).
// Determinizmus: tie isté vstupy → identické poradie (nezávisle od poradia,
// v akom hodnoty vrátil Loki).
func TestDataSourceContextFor_RanksServiceNameByAnchors(t *testing.T) {
	t.Run("anchor csi-snapshotter: long-tail služby pred abecedným headom", func(t *testing.T) {
		srv := dsRankServer(t, []string{
			"orbit-agent", "gitaly", "argocd-server",
			"longhorn-system-csi-snapshotter", "kube-system-csi-snapshotter",
			"argocd-application-controller",
		})
		exec, clusterID := dsExecutorWithAnchors(t, &dsCaptureLLM{},
			[]byte(`[{"type":"svc","value":"csi-snapshotter"}]`),
			[]byte(`[{"type":"svc","value":"orbit-agent"}]`))
		exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

		block := exec.dataSourceContextFor(t.Context(), clusterID)
		want := "- service_name values: orbit-agent, kube-system-csi-snapshotter, longhorn-system-csi-snapshotter, argocd-application-controller, argocd-server, gitaly\n"
		if !strings.Contains(block, want) {
			t.Fatalf("anchor ranking nezoradil service_name podľa relevancie:\nchcelo sa %q\nblok:\n%s", want, block)
		}
		// Long-tail (alfabeticky AŽ za argocd) musí byť v bloku PRED argocd.
		li, ai := strings.Index(block, "longhorn-system-csi-snapshotter"), strings.Index(block, "argocd-application-controller")
		if li < 0 || ai < 0 || li > ai {
			t.Fatalf("longhorn (idx %d) musí byť pred argocd (idx %d):\n%s", li, ai, block)
		}
	})

	t.Run("strop 10 sa aplikuje až po rankingu", func(t *testing.T) {
		srv := dsRankServer(t, []string{
			"aa01", "aa02", "aa03", "aa04", "aa05", "aa06",
			"aa07", "aa08", "aa09", "aa10",
			"longhorn-system-csi-snapshotter", "zz-tail",
		})
		// Anchor len z členskej inštancie (SharedAnchors prázdne) — pokrýva
		// member vetvu anchorTokensFor.
		exec, clusterID := dsExecutorWithAnchors(t, &dsCaptureLLM{}, nil,
			[]byte(`[{"type":"k8s","value":"csi-snapshotter"}]`))
		exec.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)

		block := exec.dataSourceContextFor(t.Context(), clusterID)
		if !strings.Contains(block, "longhorn-system-csi-snapshotter") {
			t.Fatalf("long-tail služba (alfabeticky 11.) musí prežiť strop po rankingu:\n%s", block)
		}
		if strings.Contains(block, "aa10") || strings.Contains(block, "zz-tail") {
			t.Fatalf("strop 10 musí orezať najslabšie skórované hodnoty (aa10/zz-tail):\n%s", block)
		}
		li, ai := strings.Index(block, "longhorn-system-csi-snapshotter"), strings.Index(block, "aa01")
		if li < 0 || ai < 0 || li > ai {
			t.Fatalf("longhorn (idx %d) musí byť pred aa01 (idx %d):\n%s", li, ai, block)
		}
	})

	t.Run("bez dát o klastri = byte-identický abecedný blok", func(t *testing.T) {
		srv, _ := dsLokiCountingServer(t) // fixture: gitaly, orbit-agent, prod
		want := "DATASOURCE CONTEXT (observability inventory for this investigation)\n" +
			"- Available Loki labels: namespace, service_name\n" +
			"- service_name values: gitaly, orbit-agent\n" +
			"- namespace values: prod\n" +
			"- Example LogQL: {service_name=\"gitaly\"} | logfmt | level=\"error\"\n" +
			"- Example LogQL: {namespace=\"prod\", service_name=\"gitaly\"} | logfmt\n" +
			"- Example LogQL: {service_name=\"orbit-agent\"} |= \"timeout\"\n" +
			"- RULE: never use empty wildcard selectors like {job=~\".+\"} — every LogQL selector must name at least one concrete label value.\n"

		// (a) prázdny clusterID + nil repo (cesta bez klastrových dát)
		execNilRepos := dsExecutor(t, &dsCaptureLLM{})
		execNilRepos.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
		if got := execNilRepos.dataSourceContextFor(t.Context(), ""); got != want {
			t.Fatalf("bez klastra musí byť blok byte-identický s abecedným.\ngot:  %q\nwant: %q", got, want)
		}
		// (b) platný clusterID, klaster bez anchorov a členov
		execEmptyCluster, emptyID := dsExecutorWithAnchors(t, &dsCaptureLLM{}, nil, nil)
		execEmptyCluster.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
		if got := execEmptyCluster.dataSourceContextFor(t.Context(), emptyID); got != want {
			t.Fatalf("klaster bez anchorov musí dať abecedný blok.\ngot:  %q\nwant: %q", got, want)
		}
		// (c) neplatný clusterID (soft-fail ParseUUID)
		if got := execEmptyCluster.dataSourceContextFor(t.Context(), "not-a-uuid"); got != want {
			t.Fatalf("neplatný clusterID musí dať abecedný blok.\ngot:  %q\nwant: %q", got, want)
		}
		// (d) nečitateľné anchory (rozbité JSONB) = žiadne tokeny
		execBadAnchors, badID := dsExecutorWithAnchors(t, &dsCaptureLLM{}, []byte("{not-json"), nil)
		execBadAnchors.lokiObs = ingest.NewLokiQueryClient(srv.URL, nil)
		if got := execBadAnchors.dataSourceContextFor(t.Context(), badID); got != want {
			t.Fatalf("nečitateľné anchory musia dať abecedný blok.\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("rovnaké vstupy = identické poradie (determinizmus)", func(t *testing.T) {
		values := []string{"orbit-agent", "gitaly", "argocd-server", "longhorn-system-csi-snapshotter", "kube-system-csi-snapshotter"}
		reversed := make([]string, 0, len(values))
		for i := len(values) - 1; i >= 0; i-- {
			reversed = append(reversed, values[i])
		}
		shared := []byte(`[{"type":"svc","value":"csi-snapshotter"}]`)
		member := []byte(`[{"type":"svc","value":"orbit-agent"}]`)

		srvA := dsRankServer(t, values)
		execA, idA := dsExecutorWithAnchors(t, &dsCaptureLLM{}, shared, member)
		execA.lokiObs = ingest.NewLokiQueryClient(srvA.URL, nil)

		srvB := dsRankServer(t, reversed) // Loki vráti iné poradie — blok musí byť ten istý
		execB, idB := dsExecutorWithAnchors(t, &dsCaptureLLM{}, shared, member)
		execB.lokiObs = ingest.NewLokiQueryClient(srvB.URL, nil)

		first := execA.dataSourceContextFor(t.Context(), idA)
		second := execA.dataSourceContextFor(t.Context(), idA) // cache cesta (fresh cache)
		other := execB.dataSourceContextFor(t.Context(), idB)
		if first != second || first != other {
			t.Fatalf("determinizmus porušený:\nA1: %q\nA2: %q\nB:  %q", first, second, other)
		}
	})
}

// TestRankServiceNameValues_DeterministicOrder — jednotka rankingu (issue
// requirement S2): totálne poradie skóre DESC → abecedne ASC, strop 10 až po
// rankingu, fallback bez tokenov = abecedne, case-insensitive tokeny, vstup sa
// NEMENÍ (cache ostáva raw) a opakované volanie dáva identický výsledok.
func TestRankServiceNameValues_DeterministicOrder(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		tokens []string
		want   []string
	}{
		{
			name:   "presná zhoda pred containmentom, zvyšok abecedne",
			values: []string{"a-gitaly", "gitaly", "orbit-agent"},
			tokens: []string{"gitaly"},
			want:   []string{"gitaly", "a-gitaly", "orbit-agent"},
		},
		{
			name:   "containment pred segmentovým prienikom",
			values: []string{"system-csi", "csi-snapshotter-x", "argocd"},
			tokens: []string{"csi-snapshotter"},
			want:   []string{"csi-snapshotter-x", "system-csi", "argocd"},
		},
		{
			name:   "token sa case-folduje a trimuje",
			values: []string{"b-svc", "gitaly"},
			tokens: []string{" GITALY "},
			want:   []string{"gitaly", "b-svc"},
		},
		{
			name:   "bez tokenov = abecedne",
			values: []string{"c", "a", "b"},
			tokens: nil,
			want:   []string{"a", "b", "c"},
		},
		{
			name:   "strop 10 po rankingu",
			values: []string{"v00", "v01", "v02", "v03", "v04", "v05", "v06", "v07", "v08", "v09", "v10", "v11"},
			tokens: nil,
			want:   []string{"v00", "v01", "v02", "v03", "v04", "v05", "v06", "v07", "v08", "v09"},
		},
		{
			name:   "prázdny vstup = nil",
			values: nil,
			tokens: []string{"x"},
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]string(nil), tc.values...)
			got := rankServiceNameValues(tc.values, tc.tokens)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("rankServiceNameValues = %v, chcelo sa %v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.values, orig) {
				t.Fatalf("vstup sa nesmie meniť (cache raw): %v → %v", orig, tc.values)
			}
			if again := rankServiceNameValues(tc.values, tc.tokens); !reflect.DeepEqual(got, again) {
				t.Fatalf("determinizmus: prvý beh %v, druhý %v", got, again)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
